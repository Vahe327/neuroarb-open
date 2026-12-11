package executor

import (
	"context"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/config"
)

// CONTRACT INTEGRATION TESTS — simulate liquidation through real deployed
// contracts via eth_call on local nodes. No gas spent.
//
// Run: INTEGRATION=1 go test -v -run TestContract -timeout 120s ./internal/executor/

// chainSetup holds everything needed to test a chain's liquidation contract.
type chainSetup struct {
	name     string
	rpc      string
	chainID  int64
	contract common.Address // liquidation bot contract
	pool     common.Address // Aave V3 pool
	dp       common.Address // data provider
	proto    LendingProtocol
	protoID  uint8          // for contract call
	wallet   common.Address // owner/caller
}

var testChains = []chainSetup{
	{
		name:     "sonic",
		rpc:      "http://127.0.0.1:18545",
		chainID:  146,
		contract: common.HexToAddress("0x2222222222222222222222222222222222222222"),
		pool:     liqAaveV3PoolSonic,
		dp:       liqAaveV3DataProviderSonic,
		proto:    ProtocolAaveV3Sonic,
		protoID:  LiqProtocolAaveV3,
	},
	{
		name:     "avalanche",
		rpc:      "http://localhost:9650/ext/bc/C/rpc",
		chainID:  43114,
		contract: common.HexToAddress("0x3333333333333333333333333333333333333333"),
		pool:     liqAaveV3PoolAvax,
		dp:       liqAaveV3DataProviderAvax,
		proto:    ProtocolAaveV3,
		protoID:  LiqProtocolAaveV3,
	},
	{
		name:     "bsc",
		rpc:      "http://127.0.0.1:8545",
		chainID:  56,
		contract: common.HexToAddress("0x4444444444444444444444444444444444444444"),
		pool:     common.HexToAddress("0x6807dc923806fE8Fd134338EABCA509979a7e0cB"),
		dp:       common.HexToAddress("0xc90Df74A7c16245c5F5C5870327Ceb38Fe5d5328"),
		proto:    ProtocolAaveV3OfficialBSC,
		protoID:  LiqProtocolAaveV3,
	},
}

func newClient(t *testing.T, rpc string, chainID int64) *evm.EVMClient {
	t.Helper()
	c, err := evm.NewEVMClient(&config.EVMChainConfig{
		ChainID: chainID,
		RPC:     config.RPCConfig{Primary: rpc},
	}, "test")
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	return c
}

func parseLiqBotABI(t *testing.T) abi.ABI {
	t.Helper()
	a, err := abi.JSON(strings.NewReader(LiquidationBotABI))
	if err != nil {
		t.Fatalf("parse ABI: %v", err)
	}
	return a
}

// TEST 1: Contract health — owner(), paused(), totalLiquidations(), totalProfit()

func TestContract_Health_AllChains(t *testing.T) {
	if os.Getenv("INTEGRATION") == "" {
		t.Skip("set INTEGRATION=1")
	}

	botABI := parseLiqBotABI(t)

	for _, c := range testChains {
		t.Run(c.name, func(t *testing.T) {
			client := newClient(t, c.rpc, c.chainID)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			contract := c.contract

			// Check code exists
			code, err := client.CallContract(ctx, ethereum.CallMsg{
				To:   &contract,
				Data: []byte{0x8d, 0xa5, 0xcb, 0x5b}, // owner()
			})
			if err != nil {
				t.Fatalf("owner() call failed: %v", err)
			}
			if len(code) < 32 {
				t.Fatalf("owner() returned %d bytes", len(code))
			}

			// Parse owner
			ownerAddr := common.BytesToAddress(code[12:32])
			t.Logf("Owner: %s", ownerAddr.Hex())

			// paused()
			pausedData, _ := botABI.Pack("paused")
			res, err := client.CallContract(ctx, ethereum.CallMsg{To: &contract, Data: pausedData})
			if err == nil && len(res) >= 32 {
				paused := new(big.Int).SetBytes(res).Sign() > 0
				t.Logf("Paused: %v", paused)
				if paused {
					t.Error("CONTRACT IS PAUSED — liquidations will not execute!")
				}
			}

			// totalLiquidations()
			tlData, _ := botABI.Pack("totalLiquidations")
			res, err = client.CallContract(ctx, ethereum.CallMsg{To: &contract, Data: tlData})
			if err == nil && len(res) >= 32 {
				total := new(big.Int).SetBytes(res)
				t.Logf("Total liquidations: %d", total.Int64())
			}

			// totalProfit()
			tpData, _ := botABI.Pack("totalProfit")
			res, err = client.CallContract(ctx, ethereum.CallMsg{To: &contract, Data: tpData})
			if err == nil && len(res) >= 32 {
				profit := new(big.Int).SetBytes(res)
				t.Logf("Total profit (wei): %s", profit.String())
			}

			// Store wallet for later tests
			c.wallet = ownerAddr
		})
	}
}

// TEST 2: Find underwater borrower and simulate liquidation via real contract

func TestContract_SimulateLiquidation_AllChains(t *testing.T) {
	if os.Getenv("INTEGRATION") == "" {
		t.Skip("set INTEGRATION=1")
	}

	botABI := parseLiqBotABI(t)

	for _, c := range testChains {
		t.Run(c.name, func(t *testing.T) {
			client := newClient(t, c.rpc, c.chainID)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			// 1. Load reserves
			monitor, err := NewAaveV3Monitor(client, c.pool, c.dp, c.proto, c.name)
			if err != nil {
				t.Fatalf("monitor: %v", err)
			}
			if err := monitor.LoadReserves(ctx); err != nil {
				t.Fatalf("LoadReserves: %v", err)
			}

			reserves := monitor.GetReserves()
			t.Logf("Loaded %d reserves", len(reserves))

			// Verify reserves are healthy — at least SOME reserves must have non-zero liqBonus
			bonusCount := 0
			for _, r := range reserves {
				if r.LiquidationBonusBps > 0 {
					bonusCount++
				}
			}
			if bonusCount == 0 {
				t.Fatalf("BLOCKING: 0/%d reserves have liqBonus — DP is wrong", len(reserves))
			}
			t.Logf("  %d/%d reserves have non-zero liqBonus", bonusCount, len(reserves))

			// 2. Find an underwater borrower by scanning known borrowers from pool events
			monitor.speculativeHF = decimal.RequireFromString("1.05")
			ps := &PreScreenParams{}
			ps.Set(decimal.NewFromFloat(0.001), decimal.NewFromFloat(0.001))
			monitor.preScreen = ps

			// Get some borrowers from recent Borrow events
			borrowers := findRecentBorrowers(t, client, c.pool, c.chainID)
			if len(borrowers) == 0 {
				t.Skip("no borrowers found in recent events")
			}
			t.Logf("Found %d unique borrowers from events", len(borrowers))

			// 3. Check HF for each borrower, find underwater ones
			var bestOpp *LiquidationOpportunity
			maxRepay := decimal.NewFromInt(100000)

			checked := 0
			for _, borrower := range borrowers {
				if checked >= 50 { // limit
					break
				}
				checked++

				opp, err := monitor.FindLiquidationOpportunity(ctx, borrower, maxRepay)
				if err != nil || opp == nil {
					continue
				}

				t.Logf("  ⚡ Liquidatable: %s — debt=%s $%s, coll=%s $%s, profit=$%s",
					borrower.Hex()[:14], opp.DebtSymbol, opp.RepayAmountUSD.StringFixed(2),
					opp.CollSymbol, opp.CollAmountUSD.StringFixed(2),
					opp.NetProfitUSD.StringFixed(4))

				if bestOpp == nil || opp.NetProfitUSD.GreaterThan(bestOpp.NetProfitUSD) {
					bestOpp = opp
				}
			}

			if bestOpp == nil {
				t.Log("No liquidatable positions found — all borrowers are safe")
				t.Skip("nothing to simulate")
			}

			// 4. Find DEX pool for collateral → debt swap
			dexPool, feeBps, zeroForOne := findDEXPool(t, client, c.name, bestOpp.CollToken, bestOpp.DebtToken)
			if dexPool == (common.Address{}) {
				// Same-token liquidation doesn't need a DEX pool
				if !bestOpp.SameToken {
					t.Skip("no DEX pool found for collateral sale")
				}
			}

			// 5. Find flash loan source
			flashSource, flashPool := findFlashSource(t, client, c.name, bestOpp.DebtToken, c.pool)

			// 6. Get contract owner for eth_call from
			ownerData, _ := botABI.Pack("owner")
			ownerRes, err := client.CallContract(ctx, ethereum.CallMsg{To: &c.contract, Data: ownerData})
			if err != nil || len(ownerRes) < 32 {
				t.Fatalf("cannot read owner: %v", err)
			}
			owner := common.BytesToAddress(ownerRes[12:32])

			// 7. Build executeLiquidation calldata
			deadline := new(big.Int).SetInt64(time.Now().Add(5 * time.Minute).Unix())

			params := LiquidationParamsInput{
				Protocol:             c.protoID,
				Borrower:             bestOpp.Borrower,
				DebtToken:            bestOpp.DebtToken,
				DebtMarket:           bestOpp.DebtMarket,
				RepayAmount:          bestOpp.RepayAmount,
				CollateralMarket:     c.pool,
				CollateralToken:      bestOpp.CollToken,
				DexPool:              dexPool,
				CollateralZeroForOne: zeroForOne,
				DexFeeBps:            big.NewInt(int64(feeBps)),
				MinProfit:            big.NewInt(0), // 0 for simulation
				Deadline:             deadline,
				FlashSource:          flashSource,
				FlashPool:            flashPool,
			}

			calldata, err := botABI.Pack("executeLiquidation", params)
			if err != nil {
				t.Fatalf("pack executeLiquidation: %v", err)
			}

			t.Logf("Simulating liquidation via contract %s...", c.contract.Hex()[:14])
			t.Logf("  Borrower: %s, Debt: %s ($%s), Coll: %s ($%s)",
				bestOpp.Borrower.Hex()[:14],
				bestOpp.DebtSymbol, bestOpp.RepayAmountUSD.StringFixed(2),
				bestOpp.CollSymbol, bestOpp.CollAmountUSD.StringFixed(2))
			t.Logf("  DEX: %s (fee=%dbps), Flash: source=%d pool=%s",
				dexPool.Hex()[:14], feeBps, flashSource, flashPool.Hex()[:14])

			// 8. eth_call simulation
			contract := c.contract
			simResult, err := client.CallContract(ctx, ethereum.CallMsg{
				From: owner,
				To:   &contract,
				Data: calldata,
				Gas:  3000000, // generous gas limit for simulation
			})

			if err != nil {
				// Parse revert reason
				t.Logf("  ❌ REVERTED: %v", err)
				t.Logf("  This means the liquidation would fail on-chain")
				analyzeRevertReason(t, err)
			} else {
				// Parse profit
				if len(simResult) >= 32 {
					profit := new(big.Int).SetBytes(simResult[:32])
					t.Logf("  ✅ SUCCESS! Simulated profit: %s wei", profit.String())

					// Convert to USD (rough: use debt token price)
					price, ok := monitor.GetOraclePrice(bestOpp.DebtToken)
					if ok && price.IsPositive() {
						profitDec := decimal.NewFromBigInt(profit, -int32(bestOpp.DebtDecimals))
						profitUSD := profitDec.Mul(price)
						t.Logf("  ✅ Profit: ~$%s", profitUSD.StringFixed(4))
					}
				}
			}
		})
	}
}

// TEST 3: Flash loan availability — can we flash borrow each reserve token?

func TestContract_FlashLoanAvailability_AllChains(t *testing.T) {
	if os.Getenv("INTEGRATION") == "" {
		t.Skip("set INTEGRATION=1")
	}

	for _, c := range testChains {
		t.Run(c.name, func(t *testing.T) {
			client := newClient(t, c.rpc, c.chainID)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			monitor, err := NewAaveV3Monitor(client, c.pool, c.dp, c.proto, c.name)
			if err != nil {
				t.Fatalf("monitor: %v", err)
			}
			if err := monitor.LoadReserves(ctx); err != nil {
				t.Fatalf("LoadReserves: %v", err)
			}

			reserves := monitor.GetReserves()

			// Step 1: Get aToken addresses via getReserveData(asset) for each reserve.
			// Aave V3 Pool.getReserveData selector = 0x35ea6a75
			// Returns struct where aTokenAddress is at word index 8 (offset 256 bytes).
			getReserveDataSel := []byte{0x35, 0xea, 0x6a, 0x75}
			balOfSel := []byte{0x70, 0xa0, 0x82, 0x31} // balanceOf(address)

			totalLiquidity := decimal.Zero

			for _, r := range reserves {
				// Get aToken address from pool.getReserveData(asset)
				pool := c.pool
				rdCall := make([]byte, 4+32)
				copy(rdCall, getReserveDataSel)
				copy(rdCall[4:], common.LeftPadBytes(r.Asset.Bytes(), 32))

				rdRes, err := client.CallContract(ctx, ethereum.CallMsg{To: &pool, Data: rdCall})
				if err != nil || len(rdRes) < 288 {
					t.Logf("  %s: getReserveData failed (len=%d): %v", r.Symbol, len(rdRes), err)
					continue
				}

				// aTokenAddress at word 8 (bytes 256-288)
				aToken := common.BytesToAddress(rdRes[256+12 : 288])
				if aToken == (common.Address{}) {
					t.Errorf("  %s: aToken is zero address", r.Symbol)
					continue
				}

				// Step 2: Check available liquidity = underlying.balanceOf(aToken)
				// This is the actual amount available for flash loans.
				tokenAddr := r.Asset
				balCall := make([]byte, 4+32)
				copy(balCall, balOfSel)
				copy(balCall[4:], common.LeftPadBytes(aToken.Bytes(), 32))

				balRes, err := client.CallContract(ctx, ethereum.CallMsg{To: &tokenAddr, Data: balCall})
				if err != nil || len(balRes) < 32 {
					t.Logf("  %s: balanceOf(aToken) failed: %v", r.Symbol, err)
					continue
				}

				bal := new(big.Int).SetBytes(balRes)
				balDec := decimal.NewFromBigInt(bal, -int32(r.Decimals))

				// Get USD price for total liquidity calc
				price, hasPrice := monitor.GetOraclePrice(r.Asset)
				usdVal := decimal.Zero
				if hasPrice && price.IsPositive() {
					usdVal = balDec.Mul(price)
					totalLiquidity = totalLiquidity.Add(usdVal)
				}

				status := "✓"
				if bal.Sign() == 0 {
					status = "✗ ZERO"
				}
				if !r.BorrowingEnabled {
					status += " (no-borrow)"
				}

				t.Logf("  %s %s: %s tokens ($%s) — aToken=%s",
					status, r.Symbol, balDec.StringFixed(2), usdVal.StringFixed(0), aToken.Hex()[:14])

				if bal.Sign() == 0 && r.BorrowingEnabled {
					t.Errorf("  %s: ZERO liquidity — flash loans will fail!", r.Symbol)
				}
			}

			t.Logf("  Total flash-loanable liquidity: $%s", totalLiquidity.StringFixed(0))
		})
	}
}

// TEST 4: DEX pool discovery — verify we can find swap routes for all pairs

func TestContract_DEXRoutes_Sonic(t *testing.T) {
	if os.Getenv("INTEGRATION") == "" {
		t.Skip("set INTEGRATION=1")
	}

	client := newClient(t, "http://127.0.0.1:18545", 146)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// All Sonic reserve tokens
	tokens := []struct {
		symbol string
		addr   common.Address
	}{
		{"wS", liqWS},
		{"USDC", liqUSDCSonic},
		{"WETH", liqWETHSonic},
		{"stS", liqStSSonic},
	}

	factories := liqFactoriesForChain("sonic")

	for i := 0; i < len(tokens); i++ {
		for j := i + 1; j < len(tokens); j++ {
			tokenA := tokens[i]
			tokenB := tokens[j]

			found := false
			for _, f := range factories {
				pool := findPairOnFactory(ctx, client, f.Addr, tokenA.addr, tokenB.addr, f.Solidly)
				if pool != (common.Address{}) {
					t.Logf("  %s/%s: ✓ pool=%s (factory=%s, fee=%dbps)",
						tokenA.symbol, tokenB.symbol, pool.Hex()[:14],
						f.Addr.Hex()[:14], uint16(f.Fee))
					found = true
					break
				}
			}

			if !found {
				t.Logf("  %s/%s: ✗ no V2 pool found", tokenA.symbol, tokenB.symbol)
			}
		}
	}
}

// HELPERS

// findRecentBorrowers reads recent Borrow events from Aave pool.
func findRecentBorrowers(t *testing.T, client *evm.EVMClient, pool common.Address, chainID int64) []common.Address {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Get current block
	blockData, err := client.CallContract(ctx, ethereum.CallMsg{})
	_ = blockData
	_ = err

	// Borrow event: topic0 = keccak256("Borrow(address,address,address,uint256,uint8,uint256,uint16)")
	// = 0xb3d084820fb1a9decffb176436bd02558d15fac9b0ddfed8c465bc7359d7dce0
	borrowTopic := common.HexToHash("0xb3d084820fb1a9decffb176436bd02558d15fac9b0ddfed8c465bc7359d7dce0")

	// Calculate fromBlock: ~1 day of blocks
	var blocksPerDay int64
	switch chainID {
	case 56:
		blocksPerDay = 28800
	case 43114:
		blocksPerDay = 43200
	case 146:
		blocksPerDay = 86400
	default:
		blocksPerDay = 28800
	}

	// Get current block number via eth_blockNumber equivalent
	// Use a sentinel call to get block info
	currentBlockHex, err := callRPCBlockNumber(client, ctx)
	if err != nil {
		t.Logf("Cannot get block number: %v", err)
		return nil
	}

	fromBlock := new(big.Int).Sub(currentBlockHex, big.NewInt(blocksPerDay))
	if fromBlock.Sign() < 0 {
		fromBlock = big.NewInt(0)
	}

	// Use the pool's evm client to get logs
	ethClient, err := client.GetClient()
	if err != nil {
		t.Logf("Cannot get eth client: %v", err)
		return nil
	}

	logs, err := ethClient.FilterLogs(ctx, ethereum.FilterQuery{
		FromBlock: fromBlock,
		ToBlock:   currentBlockHex,
		Addresses: []common.Address{pool},
		Topics:    [][]common.Hash{{borrowTopic}},
	})
	if err != nil {
		t.Logf("FilterLogs: %v", err)
		return nil
	}

	// Extract unique borrowers (topic2 = onBehalfOf = actual borrower)
	seen := make(map[common.Address]bool)
	var result []common.Address
	for _, log := range logs {
		if len(log.Topics) < 3 {
			continue
		}
		borrower := common.BytesToAddress(log.Topics[2].Bytes())
		if !seen[borrower] {
			seen[borrower] = true
			result = append(result, borrower)
		}
	}

	return result
}

// callRPCBlockNumber gets the current block number.
func callRPCBlockNumber(client *evm.EVMClient, ctx context.Context) (*big.Int, error) {
	ethClient, err := client.GetClient()
	if err != nil {
		return nil, err
	}
	block, err := ethClient.BlockNumber(ctx)
	if err != nil {
		return nil, err
	}
	return new(big.Int).SetUint64(block), nil
}

// findDEXPool finds a V2 DEX pool for tokenA/tokenB.
func findDEXPool(t *testing.T, client *evm.EVMClient, chain string, tokenA, tokenB common.Address) (common.Address, uint16, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	factories := liqFactoriesForChain(chain)
	for _, f := range factories {
		pool := findPairOnFactory(ctx, client, f.Addr, tokenA, tokenB, f.Solidly)
		if pool != (common.Address{}) {
			// Determine zeroForOne
			zeroForOne := tokenA.Hex() < tokenB.Hex() // collateral is token0 if it sorts first
			return pool, uint16(f.Fee), zeroForOne
		}
	}

	return common.Address{}, 0, false
}

// findPairOnFactory calls getPair(tokenA, tokenB) on a factory.
func findPairOnFactory(ctx context.Context, client *evm.EVMClient, factory, tokenA, tokenB common.Address, solidly bool) common.Address {
	var callData []byte
	if solidly {
		// Solidly: getPair(address,address,bool) — false for volatile
		callData = make([]byte, 4+32*3)
		copy(callData, []byte{0x6b, 0x48, 0xf4, 0x2e}) // getPair(address,address,bool)
		copy(callData[4:], common.LeftPadBytes(tokenA.Bytes(), 32))
		copy(callData[36:], common.LeftPadBytes(tokenB.Bytes(), 32))
		// stable = false (volatile) → leave last 32 bytes as zero
	} else {
		// Uniswap V2 style: getPair(address,address)
		callData = make([]byte, 4+32*2)
		copy(callData, []byte{0xe6, 0xa4, 0x39, 0x05}) // getPair(address,address)
		copy(callData[4:], common.LeftPadBytes(tokenA.Bytes(), 32))
		copy(callData[36:], common.LeftPadBytes(tokenB.Bytes(), 32))
	}

	result, err := client.CallContract(ctx, ethereum.CallMsg{
		To:   &factory,
		Data: callData,
	})
	if err != nil || len(result) < 32 {
		return common.Address{}
	}

	pair := common.BytesToAddress(result[12:32])
	if pair == (common.Address{}) {
		return common.Address{}
	}
	return pair
}

// findFlashSource determines the best flash loan source for a token.
func findFlashSource(t *testing.T, client *evm.EVMClient, chain string, token common.Address, aavePool common.Address) (uint8, common.Address) {
	t.Helper()

	// For all chains: Aave V3 pool is the primary flash source
	// Just verify the token has liquidity in the pool
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	balSelector := []byte{0x70, 0xa0, 0x82, 0x31} // balanceOf(address)
	callData := make([]byte, 4+32)
	copy(callData, balSelector)
	copy(callData[4:], common.LeftPadBytes(aavePool.Bytes(), 32))

	res, err := client.CallContract(ctx, ethereum.CallMsg{
		To:   &token,
		Data: callData,
	})
	if err == nil && len(res) >= 32 {
		bal := new(big.Int).SetBytes(res)
		if bal.Sign() > 0 {
			return LiqFlashAAVE, aavePool
		}
	}

	// Sonic fallback: BEETS Vault
	if chain == "sonic" {
		return LiqFlashBalancer, liqSonicBEETSVault
	}

	return LiqFlashAAVE, aavePool
}

// analyzeRevertReason parses common liquidation revert codes.
func analyzeRevertReason(t *testing.T, err error) {
	t.Helper()
	errStr := err.Error()

	switch {
	case strings.Contains(errStr, "913a5aad"):
		// Aave error codes
		if strings.Contains(errStr, "0000000000000000000000000000000000000000000000000000000000000003") {
			t.Log("  → Aave error 3: HEALTH_FACTOR_NOT_BELOW_THRESHOLD (borrower is safe)")
		} else if strings.Contains(errStr, "0000000000000000000000000000000000000000000000000000000000000024") {
			t.Log("  → Aave error 36: COLLATERAL_CANNOT_BE_LIQUIDATED")
		} else if strings.Contains(errStr, "0000000000000000000000000000000000000000000000000000000000000026") {
			t.Log("  → Aave error 38: SPECIFIED_CURRENCY_NOT_BORROWED_BY_USER")
		}
	case strings.Contains(errStr, "not owner"):
		t.Log("  → Contract requires owner() to call executeLiquidation")
	case strings.Contains(errStr, "paused"):
		t.Log("  → Contract is paused")
	case strings.Contains(errStr, "insufficient"):
		t.Log("  → Insufficient flash loan liquidity")
	case strings.Contains(errStr, "deadline"):
		t.Log("  → Deadline expired")
	case strings.Contains(errStr, "context canceled"):
		t.Log("  → RPC timeout")
	default:
		t.Logf("  → Unknown revert: %s", errStr[:min(200, len(errStr))])
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
