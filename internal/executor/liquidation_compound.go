package executor

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/pkg/logger"
)

// LIQUIDATION MODULE — Compound Fork Monitor (Venus on BSC, Benqi on Avalanche)
//
// Both Venus and Benqi are forks of Compound V2 with identical interfaces:
// - Comptroller: getAllMarkets(), getAccountLiquidity(), closeFactorMantissa()
// - vToken/qiToken: underlying(), borrowBalanceStored(), balanceOf(), decimals()
// - Oracle: getUnderlyingPrice()
//
// This file implements a shared CompoundForkMonitor that works for both protocols.

// CompoundForkMonitor tracks borrowers on a Compound-fork protocol.
type CompoundForkMonitor struct {
	protocol    LendingProtocol
	chain       string
	evmClient   *evm.EVMClient
	comptroller common.Address
	oracle      common.Address

	// All markets (vTokens / qiTokens)
	markets   []LendingMarket
	marketsMu sync.RWMutex

	// Underlying → vToken lookup for fast access
	underlyingToMarket map[common.Address]common.Address

	// Parsed ABIs
	comptrollerABI abi.ABI
	vTokenABI      abi.ABI
	oracleABI      abi.ABI

	// Protocol parameters (read once from chain)
	closeFactor          *big.Int // 50% = 0.5e18
	liquidationIncentive *big.Int // e.g. 1.08e18 (8% bonus for Venus)

	// Native market address (vBNB or qiAVAX) — requires special handling
	nativeMarket common.Address

	// Pre-screening parameters (shared, updated by LiquidationMonitor)
	preScreen *PreScreenParams

	// Speculative: attempt liquidation when shortfall=0 but liquidity < this USD threshold.
	// Low liquidity means the position is near-liquidatable — oracle update may push it over.
	// eth_call reverts are free. Set from config speculative_hf_threshold mapped to USD.
	speculativeLiquidityUSD decimal.Decimal

	// Cache last shortfall/liquidity from GetBorrowerDetails Multicall3 batch
	// to avoid duplicate RPC in FindLiquidationOpportunity.
	lastCheckMu   sync.RWMutex
	lastShortfall *big.Int
	lastLiquidity *big.Int
}

// NewCompoundForkMonitor creates a new Compound-fork monitor.
func NewCompoundForkMonitor(
	protocol LendingProtocol,
	chain string,
	client *evm.EVMClient,
	comptrollerAddr, oracleAddr common.Address,
	nativeMarketAddr common.Address,
) (*CompoundForkMonitor, error) {
	comptrollerABI, err := abi.JSON(strings.NewReader(VenusComptrollerABI))
	if err != nil {
		return nil, fmt.Errorf("parse comptroller ABI: %w", err)
	}

	vTokenABI, err := abi.JSON(strings.NewReader(VTokenABI))
	if err != nil {
		return nil, fmt.Errorf("parse vToken ABI: %w", err)
	}

	oracleABI, err := abi.JSON(strings.NewReader(VenusOracleABI))
	if err != nil {
		return nil, fmt.Errorf("parse oracle ABI: %w", err)
	}

	return &CompoundForkMonitor{
		protocol:           protocol,
		chain:              chain,
		evmClient:          client,
		comptroller:        comptrollerAddr,
		oracle:             oracleAddr,
		nativeMarket:       nativeMarketAddr,
		underlyingToMarket: make(map[common.Address]common.Address),
		comptrollerABI:     comptrollerABI,
		vTokenABI:          vTokenABI,
		oracleABI:          oracleABI,
	}, nil
}

// LoadMarkets reads all markets from the Comptroller and loads their metadata.
func (cm *CompoundForkMonitor) LoadMarkets(ctx context.Context) error {
	start := time.Now()

	// 1. Call comptroller.getAllMarkets() to get all vToken addresses
	callData := make([]byte, 4)
	copy(callData, liqSelectorGetAllMarkets)

	result, err := cm.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &cm.comptroller,
		Data: callData,
	})
	if err != nil {
		return fmt.Errorf("getAllMarkets call failed: %w", err)
	}

	outputs, err := cm.comptrollerABI.Unpack("getAllMarkets", result)
	if err != nil {
		return fmt.Errorf("unpack getAllMarkets: %w", err)
	}

	if len(outputs) == 0 {
		return fmt.Errorf("getAllMarkets returned empty")
	}

	marketAddrs, ok := outputs[0].([]common.Address)
	if !ok {
		return fmt.Errorf("getAllMarkets: unexpected type %T", outputs[0])
	}

	// 2. Batch read market info via Multicall3:
	//    For each market: underlying(), decimals(), symbol()
	//    For comptroller: markets(address) → (isListed, collateralFactor, isComped)
	calls := make([]evm.Multicall3Call, 0, len(marketAddrs)*4)

	for _, mkt := range marketAddrs {
		addr := mkt

		// underlying() — skip for native market (vBNB/qiAVAX has no underlying)
		underlyingCallData := make([]byte, 4)
		copy(underlyingCallData, liqSelectorUnderlying)
		calls = append(calls, evm.Multicall3Call{
			Target:       addr,
			AllowFailure: true, // vBNB has no underlying()
			CallData:     underlyingCallData,
		})

		// decimals()
		decimalsCallData := make([]byte, 4)
		copy(decimalsCallData, liqSelectorDecimals)
		calls = append(calls, evm.Multicall3Call{
			Target:       addr,
			AllowFailure: true,
			CallData:     decimalsCallData,
		})

		// symbol()
		symbolCallData := make([]byte, 4)
		copy(symbolCallData, liqSelectorSymbol)
		calls = append(calls, evm.Multicall3Call{
			Target:       addr,
			AllowFailure: true,
			CallData:     symbolCallData,
		})

		// comptroller.markets(address) → (isListed, collateralFactor, isComped)
		marketsCallData := make([]byte, 4+32)
		copy(marketsCallData, liqSelectorMarkets)
		copy(marketsCallData[4:], common.LeftPadBytes(addr.Bytes(), 32))
		calls = append(calls, evm.Multicall3Call{
			Target:       cm.comptroller,
			AllowFailure: true,
			CallData:     marketsCallData,
		})
	}

	mcCtx, mcCancel := context.WithTimeout(ctx, 15*time.Second)
	defer mcCancel()

	results, err := evm.Multicall3Aggregate(mcCtx, cm.evmClient, calls, 50)
	if err != nil {
		return fmt.Errorf("multicall3 market info: %w", err)
	}

	// 3. Parse results (4 calls per market)
	markets := make([]LendingMarket, 0, len(marketAddrs))
	underlyingMap := make(map[common.Address]common.Address, len(marketAddrs))

	for i, mktAddr := range marketAddrs {
		baseIdx := i * 4
		if baseIdx+3 >= len(results) {
			break
		}

		market := LendingMarket{
			MarketAddress: mktAddr,
		}

		// underlying
		if mktAddr == cm.nativeMarket {
			// Native market: underlying is WBNB or WAVAX
			market.IsNativeMarket = true
			if cm.chain == "bsc" {
				market.Underlying = liqWBNB
			} else {
				market.Underlying = liqWAVAX
			}
		} else if results[baseIdx].Success && len(results[baseIdx].ReturnData) >= 32 {
			market.Underlying = common.BytesToAddress(results[baseIdx].ReturnData[12:32])
		} else {
			continue // Skip markets where underlying() failed
		}

		// decimals
		if results[baseIdx+1].Success && len(results[baseIdx+1].ReturnData) >= 32 {
			dec := new(big.Int).SetBytes(results[baseIdx+1].ReturnData[:32])
			market.Decimals = uint8(dec.Uint64())
		} else {
			market.Decimals = 8 // vToken default
		}

		// symbol
		if results[baseIdx+2].Success && len(results[baseIdx+2].ReturnData) >= 64 {
			decoded, err := cm.vTokenABI.Unpack("symbol", results[baseIdx+2].ReturnData)
			if err == nil && len(decoded) > 0 {
				market.Symbol, _ = decoded[0].(string)
			}
		}

		// markets(address) → (isListed, collateralFactor, isComped)
		if results[baseIdx+3].Success && len(results[baseIdx+3].ReturnData) >= 96 {
			data := results[baseIdx+3].ReturnData
			isListed := new(big.Int).SetBytes(data[0:32]).Sign() > 0
			collFactor := new(big.Int).SetBytes(data[32:64])

			market.IsListed = isListed
			market.CollateralFactorMantissa = collFactor
		}

		if market.IsListed {
			markets = append(markets, market)
			underlyingMap[market.Underlying] = mktAddr
		}
	}

	// 4. Phase 2: read underlying ERC20 decimals for each market
	if len(markets) > 0 {
		decCalls := make([]evm.Multicall3Call, len(markets))
		for i, mkt := range markets {
			decCallData := make([]byte, 4)
			copy(decCallData, liqSelectorDecimals)
			decCalls[i] = evm.Multicall3Call{
				Target:       mkt.Underlying,
				AllowFailure: true,
				CallData:     decCallData,
			}
		}

		mc2Ctx, mc2Cancel := context.WithTimeout(ctx, 10*time.Second)
		defer mc2Cancel()

		decResults, decErr := evm.Multicall3Aggregate(mc2Ctx, cm.evmClient, decCalls, 50)
		if decErr != nil {
			logger.Warn("[LIQUIDATION] Underlying decimals batch failed, using defaults",
				logger.String("protocol", cm.protocol.String()),
				logger.Err(decErr))
		} else {
			for i := range markets {
				if i < len(decResults) && decResults[i].Success && len(decResults[i].ReturnData) >= 32 {
					d := new(big.Int).SetBytes(decResults[i].ReturnData[:32])
					markets[i].UnderlyingDecimals = uint8(d.Uint64())
				} else {
					markets[i].UnderlyingDecimals = 18 // Default: most tokens are 18 decimals
				}
			}
		}
	}

	// 5. Read protocol parameters: closeFactorMantissa, liquidationIncentiveMantissa
	if err := cm.loadProtocolParams(ctx); err != nil {
		return fmt.Errorf("load protocol params: %w", err)
	}

	cm.marketsMu.Lock()
	cm.markets = markets
	cm.underlyingToMarket = underlyingMap
	cm.marketsMu.Unlock()

	elapsed := time.Since(start)
	logger.Info("[LIQUIDATION] Markets loaded",
		logger.String("protocol", cm.protocol.String()),
		logger.String("chain", cm.chain),
		logger.Int("total_markets", len(markets)),
		logger.Int64("load_ms", elapsed.Milliseconds()),
	)

	return nil
}

// loadProtocolParams reads closeFactor and liquidationIncentive from the comptroller.
func (cm *CompoundForkMonitor) loadProtocolParams(ctx context.Context) error {
	// Batch: closeFactorMantissa() + liquidationIncentiveMantissa()
	calls := []evm.Multicall3Call{
		{
			Target:       cm.comptroller,
			AllowFailure: false,
			CallData:     liqSelectorCloseFactorMantissa,
		},
		{
			Target:       cm.comptroller,
			AllowFailure: false,
			CallData:     liqSelectorLiquidationIncentive,
		},
	}

	results, err := evm.Multicall3Aggregate(ctx, cm.evmClient, calls, 50)
	if err != nil {
		return fmt.Errorf("multicall protocol params: %w", err)
	}

	if len(results) >= 2 {
		if results[0].Success && len(results[0].ReturnData) >= 32 {
			cm.closeFactor = new(big.Int).SetBytes(results[0].ReturnData[:32])
		}
		if results[1].Success && len(results[1].ReturnData) >= 32 {
			cm.liquidationIncentive = new(big.Int).SetBytes(results[1].ReturnData[:32])
		}
	}

	if cm.closeFactor == nil || cm.closeFactor.Sign() == 0 {
		cm.closeFactor = big.NewInt(5e17) // Default 50%
	}
	if cm.liquidationIncentive == nil || cm.liquidationIncentive.Sign() == 0 {
		cm.liquidationIncentive = big.NewInt(108e16) // Default 108% (8% bonus)
	}

	logger.Info("[LIQUIDATION] Protocol parameters loaded",
		logger.String("protocol", cm.protocol.String()),
		logger.String("close_factor", cm.closeFactor.String()),
		logger.String("liq_incentive", cm.liquidationIncentive.String()),
	)

	return nil
}

// ScanBorrowerHealth checks the health of multiple borrowers via Multicall3.
// Returns a map of borrower address → updated position (only for borrowers with shortfall or low liquidity).
func (cm *CompoundForkMonitor) ScanBorrowerHealth(
	ctx context.Context,
	borrowers []common.Address,
	blockNum uint64,
) (liquidatable []*BorrowerPosition, atRisk []*BorrowerPosition, err error) {
	if len(borrowers) == 0 {
		return nil, nil, nil
	}

	// Build Multicall3 calls: getAccountLiquidity(borrower) for each
	calls := make([]evm.Multicall3Call, len(borrowers))
	for i, addr := range borrowers {
		callData := make([]byte, 4+32)
		copy(callData, liqSelectorGetAccountLiquidity)
		copy(callData[4:], common.LeftPadBytes(addr.Bytes(), 32))

		calls[i] = evm.Multicall3Call{
			Target:       cm.comptroller,
			AllowFailure: true,
			CallData:     callData,
		}
	}

	mcCtx, mcCancel := context.WithTimeout(ctx, 5*time.Second)
	defer mcCancel()

	results, err := evm.Multicall3Aggregate(mcCtx, cm.evmClient, calls, 50)
	if err != nil {
		return nil, nil, fmt.Errorf("multicall getAccountLiquidity: %w", err)
	}

	now := time.Now()

	for i, res := range results {
		if !res.Success || len(res.ReturnData) < 96 {
			continue
		}

		data := res.ReturnData
		errCode := new(big.Int).SetBytes(data[0:32])
		liquidity := new(big.Int).SetBytes(data[32:64])
		shortfall := new(big.Int).SetBytes(data[64:96])

		if errCode.Sign() != 0 {
			continue // Error from comptroller
		}

		pos := &BorrowerPosition{
			Address:          borrowers[i],
			Protocol:         cm.protocol,
			Chain:            cm.chain,
			Shortfall:        shortfall,
			Liquidity:        liquidity,
			LastScannedAt:    now,
			LastScannedBlock: blockNum,
		}

		// liquidity=0 AND shortfall=0 → account has no active positions (closed/empty).
		// Demote to COLD + HF=999 so these stop being scanned every block.
		if liquidity.Sign() == 0 && shortfall.Sign() == 0 {
			pos.HealthFactor = decimal.NewFromInt(999)
			pos.Tier = BorrowerTierCold
			atRisk = append(atRisk, pos)
			continue
		}

		// shortfall > 0 → liquidatable (HF < 1.0)
		// Dust shortfall < $1 — mark as scanned (HF=999) so BorrowerMap gets updated
		// Compound shortfall is in 1e18 scale (USD mantissa)
		minShortfall := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil) // $1 in 1e18
		if shortfall.Sign() > 0 && shortfall.Cmp(minShortfall) < 0 {
			pos.HealthFactor = decimal.NewFromInt(999)
			pos.Tier = BorrowerTierCold
			atRisk = append(atRisk, pos)
			continue
		}

		// Better HF estimate from shortfall magnitude
		if shortfall.Sign() > 0 {
			shortfallUSD := decimal.NewFromBigInt(shortfall, -18)
			// Use NewFromInt/RequireFromString instead of NewFromFloat
			if shortfallUSD.GreaterThan(decimal.NewFromInt(1000)) {
				pos.HealthFactor = decimal.RequireFromString("0.85") // Large shortfall
			} else if shortfallUSD.GreaterThan(decimal.NewFromInt(100)) {
				pos.HealthFactor = decimal.RequireFromString("0.92")
			} else {
				pos.HealthFactor = decimal.RequireFromString("0.98")
			}
			pos.Tier = BorrowerTierHot
			liquidatable = append(liquidatable, pos)
		} else {
			// Estimate HF from liquidity relative to a reference.
			// Low liquidity → higher risk, but < $10 is dust → COLD (never profitable).
			liqUSD := decimal.NewFromBigInt(liquidity, -18) // 1e18 scale
			if liqUSD.LessThan(decimal.NewFromInt(10)) {    // < $10 liquidity = dust
				pos.HealthFactor = decimal.NewFromInt(999)
				pos.Tier = BorrowerTierCold
				atRisk = append(atRisk, pos)
			} else if liqUSD.LessThan(decimal.NewFromInt(100)) { // $10-100
				pos.HealthFactor = decimal.RequireFromString("1.05")
				pos.Tier = BorrowerTierWarm // WARM not HOT — scans every 10 blocks
				atRisk = append(atRisk, pos)
			} else if liqUSD.LessThan(decimal.NewFromInt(1000)) { // $100-1000
				pos.HealthFactor = decimal.RequireFromString("1.10")
				pos.Tier = BorrowerTierWarm
				atRisk = append(atRisk, pos)
			} else {
				// High liquidity > $1000 — healthy, COLD tier
				pos.HealthFactor = decimal.RequireFromString("1.50")
				pos.Tier = BorrowerTierCold
				atRisk = append(atRisk, pos)
			}
		}
	}

	return liquidatable, atRisk, nil
}

// GetBorrowerDetails reads per-market borrow + supply balances for a borrower.
// Also includes fresh getAccountLiquidity check in the same Multicall3 batch
// (saves 1 RPC round-trip vs separate shortfall check).
// Returns hasShortfall=false if borrower is no longer underwater.
func (cm *CompoundForkMonitor) GetBorrowerDetails(
	ctx context.Context,
	borrower common.Address,
) (debts []MarketPosition, collaterals []MarketPosition, err error) {
	cm.marketsMu.RLock()
	markets := cm.markets
	cm.marketsMu.RUnlock()

	if len(markets) == 0 {
		return nil, nil, fmt.Errorf("no markets loaded")
	}

	// Merge shortfall check into Multicall3 batch — first call is getAccountLiquidity
	shortfallCallData := make([]byte, 4+32)
	copy(shortfallCallData, liqSelectorGetAccountLiquidity)
	copy(shortfallCallData[4:], common.LeftPadBytes(borrower.Bytes(), 32))

	// Multicall3: [0]=shortfall, then for each market: borrowBalanceCurrent + balanceOf + exchangeRateStored
	calls := make([]evm.Multicall3Call, 0, 1+len(markets)*3)
	calls = append(calls, evm.Multicall3Call{
		Target:       cm.comptroller,
		AllowFailure: true,
		CallData:     shortfallCallData,
	})
	for _, mkt := range markets {
		// borrowBalanceCurrent(borrower) — includes accrued interest
		borrowCallData := make([]byte, 4+32)
		copy(borrowCallData, liqSelectorBorrowBalanceCurrent)
		copy(borrowCallData[4:], common.LeftPadBytes(borrower.Bytes(), 32))
		calls = append(calls, evm.Multicall3Call{
			Target:       mkt.MarketAddress,
			AllowFailure: true,
			CallData:     borrowCallData,
		})

		// balanceOf(borrower) — supply balance in cTokens
		balCallData := make([]byte, 4+32)
		copy(balCallData, liqSelectorBalanceOf)
		copy(balCallData[4:], common.LeftPadBytes(borrower.Bytes(), 32))
		calls = append(calls, evm.Multicall3Call{
			Target:       mkt.MarketAddress,
			AllowFailure: true,
			CallData:     balCallData,
		})

		// exchangeRateStored() — to convert cToken balance to underlying
		exchangeCallData := make([]byte, 4)
		copy(exchangeCallData, liqSelectorExchangeRateStored)
		calls = append(calls, evm.Multicall3Call{
			Target:       mkt.MarketAddress,
			AllowFailure: true,
			CallData:     exchangeCallData,
		})
	}

	mcCtx, mcCancel := context.WithTimeout(ctx, 5*time.Second)
	defer mcCancel()

	results, err := evm.Multicall3Aggregate(mcCtx, cm.evmClient, calls, 50)
	if err != nil {
		return nil, nil, fmt.Errorf("multicall borrower details: %w", err)
	}

	// Cache shortfall/liquidity from first result (getAccountLiquidity)
	// ALWAYS parse markets — shortfall can flip between scan and evaluate due to oracle latency.
	// Let FindLiquidationOpportunity decide profitability from actual balances/prices.
	if len(results) > 0 && results[0].Success && len(results[0].ReturnData) >= 96 {
		shortfall := new(big.Int).SetBytes(results[0].ReturnData[64:96])
		liquidity := new(big.Int).SetBytes(results[0].ReturnData[32:64])
		// Cache shortfall/liquidity for FindLiquidationOpportunity to reuse
		cm.lastCheckMu.Lock()
		cm.lastShortfall = new(big.Int).Set(shortfall)
		cm.lastLiquidity = new(big.Int).Set(liquidity)
		cm.lastCheckMu.Unlock()
	}

	// Parse ALL markets unconditionally — never early-exit on shortfall=0
	// Skip first result (shortfall), market data starts at index 1
	for i, mkt := range markets {
		baseIdx := 1 + i*3 // +1 for shortfall call at index 0
		if baseIdx+2 >= len(results) {
			break
		}

		// Borrow balance (already in underlying units)
		// ABI-encoded uint256 = first 32 bytes of ReturnData
		var borrowBal *big.Int
		if results[baseIdx].Success && len(results[baseIdx].ReturnData) >= 32 {
			borrowBal = new(big.Int).SetBytes(results[baseIdx].ReturnData[:32])
		}

		// Supply balance (in cToken units)
		var supplyBal *big.Int
		if results[baseIdx+1].Success && len(results[baseIdx+1].ReturnData) >= 32 {
			supplyBal = new(big.Int).SetBytes(results[baseIdx+1].ReturnData[:32])
		}

		// Exchange rate stored as mantissa with precision:
		//   10^(18 - cTokenDecimals + underlyingDecimals)
		// Compound docs: exchangeRate = (getCash + totalBorrows - reserves) / totalSupply
		// scaled by 10^(18 - 8 + underlyingDecimals) for 8-decimal cTokens.
		var exchangeRate *big.Int
		if results[baseIdx+2].Success && len(results[baseIdx+2].ReturnData) >= 32 {
			exchangeRate = new(big.Int).SetBytes(results[baseIdx+2].ReturnData[:32])
		}

		// Use underlying decimals (not cToken decimals) for USD conversions
		udec := mkt.UnderlyingDecimals
		if udec == 0 {
			udec = 18 // fallback
		}

		if borrowBal != nil && borrowBal.Sign() > 0 {
			debts = append(debts, MarketPosition{
				Market:            mkt.MarketAddress,
				Underlying:        mkt.Underlying,
				Symbol:            mkt.Symbol,
				Decimals:          udec,
				BalanceUnderlying: borrowBal,
			})
		}

		if supplyBal != nil && supplyBal.Sign() > 0 {
			// Convert cToken balance to underlying amount via exchange rate.
			// Formula: underlyingBalance = cTokenBalance * exchangeRate / 10^(18 - cTokenDecimals + underlyingDecimals)
			// For Venus vUSDT (8 dec cToken, 18 dec USDT): divisor = 10^(18 - 8 + 18) = 10^28
			// For Venus vBNB  (8 dec cToken, 18 dec WBNB): divisor = 10^28
			// For Benqi qiUSDC (8 dec cToken, 6 dec USDC): divisor = 10^(18 - 8 + 6) = 10^16
			underlyingBal := supplyBal
			if exchangeRate != nil && exchangeRate.Sign() > 0 {
				cTokenDec := int64(mkt.Decimals)
				if cTokenDec == 0 {
					cTokenDec = 8 // cToken default
				}
				exponent := int64(18) - cTokenDec + int64(udec)
				divisor := new(big.Int).Exp(big.NewInt(10), big.NewInt(exponent), nil)
				underlyingBal = new(big.Int).Mul(supplyBal, exchangeRate)
				underlyingBal = new(big.Int).Div(underlyingBal, divisor)
			}
			collaterals = append(collaterals, MarketPosition{
				Market:            mkt.MarketAddress,
				Underlying:        mkt.Underlying,
				Symbol:            mkt.Symbol,
				Decimals:          udec,
				BalanceUnderlying: underlyingBal,
			})
		}
	}

	return debts, collaterals, nil
}

// GetPrices reads oracle prices for the given vToken markets via Multicall3.
// Returns a map of vToken address → price in USD (1e18 scale).
func (cm *CompoundForkMonitor) GetPrices(
	ctx context.Context,
	marketAddrs []common.Address,
) (map[common.Address]*big.Int, error) {
	if len(marketAddrs) == 0 {
		return nil, nil
	}

	calls := make([]evm.Multicall3Call, len(marketAddrs))
	for i, mkt := range marketAddrs {
		callData := make([]byte, 4+32)
		copy(callData, liqSelectorGetUnderlyingPrice)
		copy(callData[4:], common.LeftPadBytes(mkt.Bytes(), 32))
		calls[i] = evm.Multicall3Call{
			Target:       cm.oracle,
			AllowFailure: true,
			CallData:     callData,
		}
	}

	mcCtx, mcCancel := context.WithTimeout(ctx, 5*time.Second)
	defer mcCancel()

	results, err := evm.Multicall3Aggregate(mcCtx, cm.evmClient, calls, 50)
	if err != nil {
		return nil, fmt.Errorf("multicall oracle prices: %w", err)
	}

	prices := make(map[common.Address]*big.Int, len(marketAddrs))
	for i, res := range results {
		if res.Success && len(res.ReturnData) >= 32 {
			price := new(big.Int).SetBytes(res.ReturnData[:32])
			if price.Sign() > 0 {
				prices[marketAddrs[i]] = price
			}
		}
	}

	return prices, nil
}

// FindLiquidationOpportunity evaluates a liquidatable borrower and returns the best opportunity.
// Returns nil if no profitable liquidation is found.
func (cm *CompoundForkMonitor) FindLiquidationOpportunity(
	ctx context.Context,
	borrower common.Address,
	maxRepayUSD decimal.Decimal,
) (*LiquidationOpportunity, error) {
	// Fresh shortfall check is now merged into GetBorrowerDetails Multicall3 batch
	// (saves 1 RPC round-trip — shortfall + per-market data in single Multicall3).
	// GetBorrowerDetails returns nil,nil,nil if borrower is no longer underwater
	// (unless speculative: low liquidity passes through).

	// 1. Get per-market positions (includes fresh shortfall check)
	debts, collaterals, err := cm.GetBorrowerDetails(ctx, borrower)
	if err != nil {
		return nil, fmt.Errorf("get borrower details: %w", err)
	}
	if len(debts) == 0 || len(collaterals) == 0 {
		return nil, nil // Nothing to liquidate
	}

	// 2. Get oracle prices for all involved markets
	allMarkets := make([]common.Address, 0, len(debts)+len(collaterals))
	for _, d := range debts {
		allMarkets = append(allMarkets, d.Market)
	}
	for _, c := range collaterals {
		allMarkets = append(allMarkets, c.Market)
	}

	prices, err := cm.GetPrices(ctx, allMarkets)
	if err != nil {
		return nil, fmt.Errorf("get prices: %w", err)
	}

	// 3. Calculate USD values
	for i := range debts {
		price, ok := prices[debts[i].Market]
		if !ok || price.Sign() == 0 {
			continue
		}
		// Venus price is in 1e(36-decimals) scale → USD value = balance * price / 1e36
		debts[i].ValueUSD = cm.calcValueUSD(debts[i].BalanceUnderlying, price, debts[i].Decimals)
	}

	for i := range collaterals {
		price, ok := prices[collaterals[i].Market]
		if !ok || price.Sign() == 0 {
			continue
		}
		// For supply: cToken balance needs exchange rate conversion
		// Simplified: assume exchange rate ~ 1e(18+underlying_decimals-8) for approximation
		// More accurate: read exchangeRateStored, but for opportunity detection this is sufficient
		collaterals[i].ValueUSD = cm.calcValueUSD(collaterals[i].BalanceUnderlying, price, collaterals[i].Decimals)
	}

	// 4. Find best (debt, collateral) pair — maximize profit
	closeFactor := decimal.NewFromBigInt(cm.closeFactor, -18)       // e.g. 0.50
	liqBonus := decimal.NewFromBigInt(cm.liquidationIncentive, -18) // e.g. 1.08

	// Chain-specific gas estimate from real gasCache + native token price.
	// Fallback to conservative hardcode if preScreen not yet initialized.
	estGas := decimal.RequireFromString("0.50")
	minProfitPreScreen := decimal.NewFromInt(1) // conservative fallback
	if cm.preScreen != nil {
		psGas, psMinProfit := cm.preScreen.Get()
		if psGas.IsPositive() {
			estGas = psGas
		}
		if psMinProfit.IsPositive() {
			minProfitPreScreen = psMinProfit
		}
	}

	var bestOpp *LiquidationOpportunity

	for _, debt := range debts {
		if debt.ValueUSD.IsZero() {
			continue
		}
		// Skip dust debt below $1 — not worth gas
		if debt.ValueUSD.LessThan(decimal.NewFromInt(1)) {
			continue
		}

		// Max repay = debt * closeFactor, capped by maxRepayUSD
		maxRepayForDebt := debt.ValueUSD.Mul(closeFactor)
		if maxRepayForDebt.GreaterThan(maxRepayUSD) {
			maxRepayForDebt = maxRepayUSD
		}

		for _, coll := range collaterals {
			if coll.ValueUSD.IsZero() {
				continue
			}
			// Same-token liquidations allowed — profit comes from liquidation bonus.
			// No DEX swap needed when collateral == debt (contract handles this).

			// Max collateral seizeable = repayUSD * liqBonus
			// Cap by available collateral
			maxSeizeUSD := maxRepayForDebt.Mul(liqBonus)
			actualRepayUSD := maxRepayForDebt
			if maxSeizeUSD.GreaterThan(coll.ValueUSD) {
				// Reduce repay to match available collateral
				actualRepayUSD = coll.ValueUSD.Div(liqBonus)
			}

			if actualRepayUSD.LessThan(decimal.NewFromInt(1)) {
				continue // Too small to be profitable
			}

			// Gross profit estimate = repay * (liqBonus - 1)
			grossProfit := actualRepayUSD.Mul(liqBonus.Sub(decimal.NewFromInt(1)))

			// Flash fee estimate for initial screening (real fee recalculated in evaluateAndQueue)
			// Use conservative max (DEX V2 = 30 bps) to avoid filtering profitable opps
			estFlashFee := actualRepayUSD.Mul(liqMaxFlashFeeEstimate)
			// No DEX slippage for same-token liquidations (no swap needed)
			isSameToken := coll.Underlying == debt.Underlying
			estSlippage := decimal.Zero
			if !isSameToken {
				estSlippage = actualRepayUSD.Mul(decimal.RequireFromString("0.003")) // 0.3% DEX slippage
			}

			netProfit := grossProfit.Sub(estFlashFee).Sub(estGas).Sub(estSlippage)

			// Skip pairs where estimated profit below min threshold (matches Aave pre-screen)
			if netProfit.LessThan(minProfitPreScreen) {
				continue
			}

			if bestOpp == nil || netProfit.GreaterThan(bestOpp.NetProfitUSD) {
				// Calculate repayAmount in native token units
				repayAmount := cm.usdToTokenAmount(actualRepayUSD, debt.BalanceUnderlying, debt.ValueUSD)

				// Calculate collateral amount in native token units
				seizeUSD := actualRepayUSD.Mul(liqBonus)
				collAmount := cm.usdToTokenAmount(seizeUSD, coll.BalanceUnderlying, coll.ValueUSD)

				bestOpp = &LiquidationOpportunity{
					Borrower:         borrower,
					Protocol:         cm.protocol,
					Chain:            cm.chain,
					DebtMarket:       debt.Market,
					DebtToken:        debt.Underlying,
					DebtSymbol:       debt.Symbol,
					DebtDecimals:     debt.Decimals,
					RepayAmount:      repayAmount,
					RepayAmountUSD:   actualRepayUSD,
					CollMarket:       coll.Market,
					CollToken:        coll.Underlying,
					CollSymbol:       coll.Symbol,
					CollDecimals:     coll.Decimals,
					CollAmount:       collAmount,
					CollAmountUSD:    actualRepayUSD.Mul(liqBonus),
					LiquidationBonus: liqBonus,
					FlashFeeUSD:      estFlashFee,
					GasCostUSD:       estGas,
					DexSlippageUSD:   estSlippage,
					SameToken:        isSameToken,
					NetProfitUSD:     netProfit,
					DetectedAt:       time.Now(),
				}
			}
		}
	}

	// Mark as speculative if shortfall=0 but we still found a profitable opportunity.
	// This happens when oracle latency causes shortfall to flip between scan and evaluate.
	// NEVER drop the opportunity — let eth_call simulation decide if it's actually liquidatable.
	if bestOpp != nil {
		cm.lastCheckMu.RLock()
		sf := cm.lastShortfall
		cm.lastCheckMu.RUnlock()
		if sf != nil && sf.Sign() <= 0 {
			bestOpp.Speculative = true
		}
	}

	return bestOpp, nil
}

// DiscoverBorrowers subscribes to Borrow events on all markets to discover borrower addresses.
// Runs as a goroutine — feeds discovered borrowers into the provided channel.
func (cm *CompoundForkMonitor) DiscoverBorrowers(
	ctx context.Context,
	borrowerCh chan<- DiscoveredBorrower,
) {
	cm.marketsMu.RLock()
	marketAddrs := make([]common.Address, len(cm.markets))
	for i, m := range cm.markets {
		marketAddrs[i] = m.MarketAddress
	}
	cm.marketsMu.RUnlock()

	if len(marketAddrs) == 0 {
		logger.Warn("[LIQUIDATION] No markets loaded, cannot discover borrowers",
			logger.String("protocol", cm.protocol.String()))
		return
	}

	// Subscribe to Borrow + RepayBorrow + LiquidateBorrow events on all markets
	topics := [][]common.Hash{{liqTopicBorrow, liqTopicRepayBorrow, liqTopicLiquidateBorrow}}

	logsCh := make(chan types.Log, 1000)
	query := ethereum.FilterQuery{
		Addresses: marketAddrs,
		Topics:    topics,
	}

	// Retry initial subscription with exponential backoff instead of giving up.
	var sub ethereum.Subscription
	retryDelay := 5 * time.Second
	for {
		var subErr error
		sub, subErr = cm.evmClient.SubscribeToLogs(ctx, query, logsCh)
		if subErr == nil {
			break
		}
		logger.Error("[LIQUIDATION] Event subscription failed, retrying",
			logger.String("protocol", cm.protocol.String()),
			logger.Err(subErr),
			logger.String("retry_in", retryDelay.String()))
		select {
		case <-ctx.Done():
			return
		case <-time.After(retryDelay):
		}
		if retryDelay < 60*time.Second {
			retryDelay *= 2
		}
	}
	defer func() { sub.Unsubscribe() }()

	logger.Info("[LIQUIDATION] Borrower event subscription started",
		logger.String("protocol", cm.protocol.String()),
		logger.Int("markets", len(marketAddrs)))

	for {
		select {
		case <-ctx.Done():
			return

		case err := <-sub.Err():
			logger.Warn("[LIQUIDATION] Event subscription error, will reconnect in-place",
				logger.String("protocol", cm.protocol.String()),
				logger.Err(err))
			sub.Unsubscribe()
			// Retry loop with exponential backoff (same goroutine, no leak)
			retryDelay := 5 * time.Second
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(retryDelay):
				}
				newSub, newErr := cm.resubscribeEvents(ctx, logsCh)
				if newErr != nil {
					logger.Warn("[LIQUIDATION] Reconnect failed, retrying",
						logger.String("protocol", cm.protocol.String()),
						logger.Err(newErr))
					if retryDelay < 60*time.Second {
						retryDelay *= 2
					}
					continue
				}
				sub = newSub
				retryDelay = 5 * time.Second
				logger.Info("[LIQUIDATION] Event subscription reconnected",
					logger.String("protocol", cm.protocol.String()))
				break
			}
			continue

		case vLog := <-logsCh:
			if len(vLog.Topics) < 1 {
				continue
			}

			switch vLog.Topics[0] {
			case liqTopicBorrow:
				// Borrow(address borrower, uint256 borrowAmount, ...)
				// borrower is in the event data (not indexed in Venus)
				if len(vLog.Data) >= 32 {
					borrower := common.BytesToAddress(vLog.Data[12:32])
					select {
					case borrowerCh <- DiscoveredBorrower{borrower, cm.protocol}:
					default:
						// Channel full, skip
					}
				}

			case liqTopicRepayBorrow:
				// RepayBorrow(address payer, address borrower, ...)
				if len(vLog.Data) >= 64 {
					borrower := common.BytesToAddress(vLog.Data[44:64])
					select {
					case borrowerCh <- DiscoveredBorrower{borrower, cm.protocol}:
					default:
					}
				}

			case liqTopicLiquidateBorrow:
				// LiquidateBorrow — someone already liquidated this borrower
				// Still track them (their position changed)
				if len(vLog.Data) >= 64 {
					borrower := common.BytesToAddress(vLog.Data[44:64])
					select {
					case borrowerCh <- DiscoveredBorrower{borrower, cm.protocol}:
					default:
					}
				}
			}
		}
	}
}

// resubscribeEvents creates a new event subscription for borrower discovery.
func (cm *CompoundForkMonitor) resubscribeEvents(ctx context.Context, logsCh chan types.Log) (ethereum.Subscription, error) {
	cm.marketsMu.RLock()
	marketAddrs := make([]common.Address, len(cm.markets))
	for i, m := range cm.markets {
		marketAddrs[i] = m.MarketAddress
	}
	cm.marketsMu.RUnlock()

	topics := [][]common.Hash{{liqTopicBorrow, liqTopicRepayBorrow, liqTopicLiquidateBorrow}}
	query := ethereum.FilterQuery{
		Addresses: marketAddrs,
		Topics:    topics,
	}
	return cm.evmClient.SubscribeToLogs(ctx, query, logsCh)
}

// LoadHistoricalBorrowers scans past Borrow events to seed the borrower list.
// Uses eth_getLogs with pagination to avoid hitting RPC limits.
func (cm *CompoundForkMonitor) LoadHistoricalBorrowers(
	ctx context.Context,
	fromBlock, toBlock uint64,
	maxBorrowers int,
) ([]common.Address, error) {
	cm.marketsMu.RLock()
	marketAddrs := make([]common.Address, len(cm.markets))
	for i, m := range cm.markets {
		marketAddrs[i] = m.MarketAddress
	}
	cm.marketsMu.RUnlock()

	if len(marketAddrs) == 0 {
		return nil, fmt.Errorf("no markets loaded")
	}

	seen := make(map[common.Address]struct{}, maxBorrowers)
	borrowers := make([]common.Address, 0, maxBorrowers)

	// Scan in chunks of 200000 blocks (local node handles large ranges)
	const chunkSize = uint64(200000)

	for blockStart := fromBlock; blockStart < toBlock; blockStart += chunkSize {
		if len(borrowers) >= maxBorrowers {
			break
		}

		blockEnd := blockStart + chunkSize - 1
		if blockEnd > toBlock {
			blockEnd = toBlock
		}

		ethClient, clientErr := cm.evmClient.GetClient()
		if clientErr != nil {
			logger.Debug("[LIQUIDATION] Failed to get eth client for historical logs",
				logger.Err(clientErr))
			continue
		}
		logs, err := ethClient.FilterLogs(ctx, ethereum.FilterQuery{
			FromBlock: new(big.Int).SetUint64(blockStart),
			ToBlock:   new(big.Int).SetUint64(blockEnd),
			Addresses: marketAddrs,
			Topics:    [][]common.Hash{{liqTopicBorrow}},
		})
		if err != nil {
			logger.Debug("[LIQUIDATION] Historical log query failed, skipping chunk",
				logger.String("protocol", cm.protocol.String()),
				logger.Uint64("from", blockStart),
				logger.Uint64("to", blockEnd),
				logger.Err(err))
			continue
		}

		for _, log := range logs {
			if len(log.Data) >= 32 {
				borrower := common.BytesToAddress(log.Data[12:32])
				if _, exists := seen[borrower]; !exists {
					seen[borrower] = struct{}{}
					borrowers = append(borrowers, borrower)
					if len(borrowers) >= maxBorrowers {
						break
					}
				}
			}
		}
	}

	logger.Info("[LIQUIDATION] Historical borrowers loaded",
		logger.String("protocol", cm.protocol.String()),
		logger.Int("borrowers", len(borrowers)),
		logger.Uint64("from_block", fromBlock),
		logger.Uint64("to_block", toBlock),
	)

	return borrowers, nil
}

// GetMarkets returns a copy of the current markets list.
func (cm *CompoundForkMonitor) GetMarkets() []LendingMarket {
	cm.marketsMu.RLock()
	defer cm.marketsMu.RUnlock()
	result := make([]LendingMarket, len(cm.markets))
	copy(result, cm.markets)
	return result
}

// OracleAddress returns the protocol oracle address.
func (cm *CompoundForkMonitor) OracleAddress() common.Address {
	return cm.oracle
}

// ComptrollerAddress returns the comptroller (Unitroller) address.
func (cm *CompoundForkMonitor) ComptrollerAddress() common.Address {
	return cm.comptroller
}

// Protocol returns the lending protocol enum for this monitor.
func (cm *CompoundForkMonitor) Protocol() LendingProtocol {
	return cm.protocol
}

// UnderlyingForMarket returns the underlying token address for a given vToken/qiToken.
// Returns zero address if the market is not known.
func (cm *CompoundForkMonitor) UnderlyingForMarket(marketAddr common.Address) common.Address {
	cm.marketsMu.RLock()
	defer cm.marketsMu.RUnlock()
	for _, m := range cm.markets {
		if m.MarketAddress == marketAddr {
			return m.Underlying
		}
	}
	return common.Address{}
}

// Internal helpers

// calcValueUSD converts a token amount + oracle price to USD.
// Venus oracle returns price in 1e(36-decimals) scale.
// USD = amount * price / 1e36
func (cm *CompoundForkMonitor) calcValueUSD(amount, price *big.Int, decimals uint8) decimal.Decimal {
	if amount == nil || price == nil || amount.Sign() == 0 || price.Sign() == 0 {
		return decimal.Zero
	}

	// Venus/Compound oracle: price is in 1e(36-decimals) scale
	// valueUSD = amount * price / 1e36
	// Use decimal arithmetic to preserve fractional USD (big.Int.Div truncates)
	product := new(big.Int).Mul(amount, price)
	return decimal.NewFromBigInt(product, -36)
}

// usdToTokenAmount converts a USD value back to token amount.
func (cm *CompoundForkMonitor) usdToTokenAmount(targetUSD decimal.Decimal, totalBalance *big.Int, totalValueUSD decimal.Decimal) *big.Int {
	if totalValueUSD.IsZero() || totalBalance == nil || totalBalance.Sign() == 0 {
		return big.NewInt(0)
	}

	// ratio = targetUSD / totalValueUSD
	ratio := targetUSD.Div(totalValueUSD)

	// amount = totalBalance * ratio
	balDec := decimal.NewFromBigInt(totalBalance, 0)
	amountDec := balDec.Mul(ratio)

	return amountDec.BigInt()
}
