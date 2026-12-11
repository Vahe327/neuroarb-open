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

// LIQUIDATION MODULE — Aave V3 Monitor (Avalanche)
//
// Aave V3 provides getUserAccountData(user) which returns health factor directly.
// healthFactor < 1e18 means the position is liquidatable.
//
// Key differences from Compound fork:
// - Health factor is a first-class return value (no need to derive from shortfall)
// - liquidationCall() is on the Pool contract directly (not on individual tokens)
// - Liquidation bonus is per-reserve (not global like Venus)

// AaveV3Monitor tracks borrowers on Aave V3.
type AaveV3Monitor struct {
	protocol     LendingProtocol
	chain        string
	evmClient    *evm.EVMClient
	pool         common.Address // Aave V3 Pool
	dataProvider common.Address // Aave V3 PoolDataProvider (for per-reserve config)

	// All Aave reserves (assets)
	reserves   []AaveReserve
	reservesMu sync.RWMutex

	// Oracle prices per asset (USD, 8 decimals from Aave oracle)
	oraclePrices          map[common.Address]*big.Int
	oraclePricesMu        sync.RWMutex
	oracleAddr            common.Address // Aave V3 price oracle
	oraclePricesUpdatedAt time.Time      // track when oracle prices were last refreshed
	// oracleCache removed — unused dead code (per-token cache replaced by bulk refresh with timestamp TTL)

	// Flash loan premium (e.g. 5 = 0.05%)
	flashLoanPremiumBps uint64

	// Parsed ABIs
	poolABI         abi.ABI
	dataProviderABI abi.ABI

	// Pre-screening parameters (shared, updated by LiquidationMonitor)
	preScreen *PreScreenParams

	// Speculative HF threshold: attempt liquidation when 1.0 <= HF < this value.
	// Oracle latency means on-chain HF lags; a position at HF=1.002 may already be
	// underwater by the time our TX lands. Set from config (default 1.003).
	speculativeHF decimal.Decimal
}

// AaveReserve describes a single reserve (asset) on Aave V3.
type AaveReserve struct {
	Asset                   common.Address
	Symbol                  string
	Decimals                uint8
	LiquidationBonusBps     uint16 // e.g. 500 = 5% (10500 in Aave raw = 105%, so bonus = 5%)
	LiquidationThresholdBps uint16 // e.g. 8250 = 82.5%
	BorrowingEnabled        bool
	UsageAsCollateral       bool
	IsActive                bool
	IsFrozen                bool
}

// NewAaveV3Monitor creates a new Aave V3 borrower monitor.
// protocol and chain must be specified explicitly to support multiple deployments
// (e.g. Aave V3 on Avalanche vs Aave V3 fork on BSC).
func NewAaveV3Monitor(
	client *evm.EVMClient,
	poolAddr common.Address,
	dataProviderAddr common.Address,
	protocol LendingProtocol,
	chain string,
) (*AaveV3Monitor, error) {
	poolABI, err := abi.JSON(strings.NewReader(AaveV3PoolPartialABI))
	if err != nil {
		return nil, fmt.Errorf("parse aave pool ABI: %w", err)
	}

	dpABI, err := abi.JSON(strings.NewReader(AaveV3DataProviderABI))
	if err != nil {
		return nil, fmt.Errorf("parse aave data provider ABI: %w", err)
	}

	return &AaveV3Monitor{
		protocol:     protocol,
		chain:        chain,
		evmClient:    client,
		pool:         poolAddr,
		dataProvider: dataProviderAddr,
		oraclePrices: make(map[common.Address]*big.Int),
		// oracleCache removed — was dead code
		poolABI:         poolABI,
		dataProviderABI: dpABI,
	}, nil
}

// HasReserve checks if a token is in the loaded reserves list (i.e., supported by this Aave deployment).
func (am *AaveV3Monitor) HasReserve(token common.Address) bool {
	am.reservesMu.RLock()
	defer am.reservesMu.RUnlock()
	for _, r := range am.reserves {
		if r.Asset == token {
			return true
		}
	}
	return false
}

// Pool returns the Aave V3 pool address.
func (am *AaveV3Monitor) Pool() common.Address {
	return am.pool
}

// FlashLoanPremiumBps returns the flash loan premium in basis points.
func (am *AaveV3Monitor) FlashLoanPremiumBps() uint64 {
	return am.flashLoanPremiumBps
}

// parseReserveConfigV31 manually decodes getReserveConfigurationData for Aave V3.1,
// which removed the stableBorrowRateEnabled field (9 outputs instead of 10).
// Layout: decimals(uint256) | ltv(uint256) | liqThreshold(uint256) | liqBonus(uint256) |
//
//	reserveFactor(uint256) | usageAsCollateral(bool) | borrowingEnabled(bool) |
//	isActive(bool) | isFrozen(bool)
func (am *AaveV3Monitor) parseReserveConfigV31(data []byte, reserve *AaveReserve) bool {
	if len(data) < 288 { // 9 * 32
		return false
	}
	// Each field is 32 bytes, left-padded
	decimals := new(big.Int).SetBytes(data[0:32])
	// ltv at [32:64] — not needed
	liqThreshold := new(big.Int).SetBytes(data[64:96])
	liqBonus := new(big.Int).SetBytes(data[96:128])
	// reserveFactor at [128:160] — not needed

	reserve.Decimals = uint8(decimals.Uint64())
	reserve.LiquidationThresholdBps = uint16(liqThreshold.Uint64())
	if liqBonus.Uint64() > 10000 {
		reserve.LiquidationBonusBps = uint16(liqBonus.Uint64() - 10000)
	}

	// Booleans: uint256 where 0=false, 1=true
	usageAsCollateral := new(big.Int).SetBytes(data[160:192])
	borrowingEnabled := new(big.Int).SetBytes(data[192:224])
	isActive := new(big.Int).SetBytes(data[224:256])
	isFrozen := new(big.Int).SetBytes(data[256:288])

	reserve.UsageAsCollateral = usageAsCollateral.Sign() > 0
	reserve.BorrowingEnabled = borrowingEnabled.Sign() > 0
	reserve.IsActive = isActive.Sign() > 0
	reserve.IsFrozen = isFrozen.Sign() > 0

	return true
}

// autoDiscoverDataProvider reads Pool → ADDRESSES_PROVIDER → getPoolDataProvider
// to find the correct PoolDataProvider that matches the pool deployment.
func (am *AaveV3Monitor) autoDiscoverDataProvider(ctx context.Context) error {
	// Step 1: Pool.ADDRESSES_PROVIDER()
	providerResult, err := am.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &am.pool,
		Data: liqSelectorAddressesProvider,
	})
	if err != nil || len(providerResult) < 32 {
		return fmt.Errorf("ADDRESSES_PROVIDER call: %w", err)
	}
	providerAddr := common.BytesToAddress(providerResult[12:32])

	// Step 2: AddressesProvider.getPoolDataProvider() → selector 0xe860accb
	dpSelector := []byte{0xe8, 0x60, 0xac, 0xcb}
	dpResult, err := am.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &providerAddr,
		Data: dpSelector,
	})
	if err != nil || len(dpResult) < 32 {
		return fmt.Errorf("getPoolDataProvider call: %w", err)
	}
	discoveredDP := common.BytesToAddress(dpResult[12:32])

	if discoveredDP == (common.Address{}) {
		return fmt.Errorf("getPoolDataProvider returned zero address")
	}

	if discoveredDP != am.dataProvider {
		logger.Info("[LIQUIDATION-AAVE] discovered correct DataProvider (was mismatched!)",
			logger.String("chain", am.chain),
			logger.String("old_dp", am.dataProvider.Hex()),
			logger.String("new_dp", discoveredDP.Hex()),
			logger.String("pool", am.pool.Hex()[:14]),
		)
		am.dataProvider = discoveredDP
	}
	return nil
}

// LoadReserves reads the list of reserves and their configuration from Aave V3.
func (am *AaveV3Monitor) LoadReserves(ctx context.Context) error {
	start := time.Now()

	// 0. Auto-discover correct PoolDataProvider from the pool's AddressesProvider.
	// This fixes mismatched data provider addresses between different Aave deployments.
	if err := am.autoDiscoverDataProvider(ctx); err != nil {
		logger.Warn("[LIQUIDATION-AAVE] auto-discover data provider failed, using configured address",
			logger.String("chain", am.chain),
			logger.String("data_provider", am.dataProvider.Hex()[:14]),
			logger.Err(err))
	}

	// 1. Call Pool.getReservesList()
	callData := make([]byte, 4)
	copy(callData, liqSelectorGetReservesList)

	result, err := am.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &am.pool,
		Data: callData,
	})
	if err != nil {
		return fmt.Errorf("getReservesList call failed: %w", err)
	}

	outputs, err := am.poolABI.Unpack("getReservesList", result)
	if err != nil {
		return fmt.Errorf("unpack getReservesList: %w", err)
	}

	if len(outputs) == 0 {
		return fmt.Errorf("getReservesList returned empty")
	}

	assetAddrs, ok := outputs[0].([]common.Address)
	if !ok {
		return fmt.Errorf("getReservesList: unexpected type %T", outputs[0])
	}

	// 2. Batch read reserve configs via Multicall3:
	//    For each asset: dataProvider.getReserveConfigurationData(asset), decimals(), symbol()
	calls := make([]evm.Multicall3Call, 0, len(assetAddrs)*3)
	for _, asset := range assetAddrs {
		// getReserveConfigurationData(asset)
		configCallData, err := am.dataProviderABI.Pack("getReserveConfigurationData", asset)
		if err != nil {
			continue
		}
		calls = append(calls, evm.Multicall3Call{
			Target:       am.dataProvider,
			AllowFailure: true,
			CallData:     configCallData,
		})

		// decimals via ERC20 (use selector directly)
		decCallData := make([]byte, 4)
		copy(decCallData, liqSelectorDecimals)
		calls = append(calls, evm.Multicall3Call{
			Target:       asset,
			AllowFailure: true,
			CallData:     decCallData,
		})

		// symbol() via ERC20
		symCallData := make([]byte, 4)
		copy(symCallData, liqSelectorSymbol)
		calls = append(calls, evm.Multicall3Call{
			Target:       asset,
			AllowFailure: true,
			CallData:     symCallData,
		})
	}

	mcCtx, mcCancel := context.WithTimeout(ctx, 15*time.Second)
	defer mcCancel()

	results, err := evm.Multicall3Aggregate(mcCtx, am.evmClient, calls, 50)
	if err != nil {
		return fmt.Errorf("multicall reserve configs: %w", err)
	}

	// 3. Parse results (3 calls per asset: config, decimals, symbol)
	reserves := make([]AaveReserve, 0, len(assetAddrs))

	for i, asset := range assetAddrs {
		baseIdx := i * 3
		if baseIdx+2 >= len(results) {
			break
		}

		reserve := AaveReserve{
			Asset: asset,
		}

		// getReserveConfigurationData — supports both V3 (10 fields, 320 bytes) and V3.1 (9 fields, 288 bytes).
		// V3.1 removed stableBorrowRateEnabled field.
		configParsed := false
		if !results[baseIdx].Success || len(results[baseIdx].ReturnData) < 288 {
			logger.Debug("[LIQUIDATION-AAVE] config call failed for reserve",
				logger.String("chain", am.chain),
				logger.String("asset", asset.Hex()[:14]),
				logger.Bool("success", results[baseIdx].Success),
				logger.Int("data_len", len(results[baseIdx].ReturnData)),
			)
		}
		if results[baseIdx].Success && len(results[baseIdx].ReturnData) >= 288 {
			// Try V3 ABI first (10 fields)
			decoded, err := am.dataProviderABI.Unpack("getReserveConfigurationData", results[baseIdx].ReturnData)
			if err == nil && len(decoded) >= 10 {
				// V3 format: (decimals, ltv, liquidationThreshold, liquidationBonus, reserveFactor,
				//              usageAsCollateralEnabled, borrowingEnabled, stableBorrowRateEnabled, isActive, isFrozen)
				if d, ok := decoded[0].(*big.Int); ok {
					reserve.Decimals = uint8(d.Uint64())
				}
				if lt, ok := decoded[2].(*big.Int); ok {
					reserve.LiquidationThresholdBps = uint16(lt.Uint64())
				}
				if lb, ok := decoded[3].(*big.Int); ok {
					if lb.Uint64() > 10000 {
						reserve.LiquidationBonusBps = uint16(lb.Uint64() - 10000)
					}
				}
				if uc, ok := decoded[5].(bool); ok {
					reserve.UsageAsCollateral = uc
				}
				if be, ok := decoded[6].(bool); ok {
					reserve.BorrowingEnabled = be
				}
				if ia, ok := decoded[8].(bool); ok {
					reserve.IsActive = ia
				}
				if frozen, ok := decoded[9].(bool); ok {
					reserve.IsFrozen = frozen
				}
				configParsed = true
			}
			// V3.1 fallback: raw ABI decode without stableBorrowRateEnabled
			if !configParsed {
				configParsed = am.parseReserveConfigV31(results[baseIdx].ReturnData, &reserve)
			}
		}
		if !configParsed {
			// Last resort: read decimals from ERC20 call
			if results[baseIdx+1].Success && len(results[baseIdx+1].ReturnData) >= 32 {
				dec := new(big.Int).SetBytes(results[baseIdx+1].ReturnData[:32])
				reserve.Decimals = uint8(dec.Uint64())
			}
			reserve.IsActive = true // Assume active
		}

		// symbol() — ABI-encoded string
		if results[baseIdx+2].Success && len(results[baseIdx+2].ReturnData) >= 64 {
			// Standard ABI: offset(32) + length(32) + data
			data := results[baseIdx+2].ReturnData
			offset := new(big.Int).SetBytes(data[0:32]).Uint64()
			if offset+32 <= uint64(len(data)) {
				strLen := new(big.Int).SetBytes(data[offset : offset+32]).Uint64()
				if offset+32+strLen <= uint64(len(data)) && strLen <= 32 {
					reserve.Symbol = string(data[offset+32 : offset+32+strLen])
				}
			}
		}

		// Include all active reserves (even frozen). Frozen status can change.
		// FindLiquidationOpportunity skips frozen reserves at evaluation time.
		if reserve.IsActive {
			reserves = append(reserves, reserve)
		}
	}

	am.reservesMu.Lock()
	am.reserves = reserves
	am.reservesMu.Unlock()

	// Load oracle address and flash loan premium
	if err := am.loadOracleAndPremium(ctx); err != nil {
		logger.Warn("[LIQUIDATION] Aave V3 oracle/premium load failed (will retry on price refresh)",
			logger.String("chain", am.chain),
			logger.Err(err))
	}

	// Initial oracle price load
	if am.oracleAddr != (common.Address{}) {
		if err := am.RefreshOraclePrices(ctx); err != nil {
			logger.Warn("[LIQUIDATION] Aave V3 initial price load failed",
				logger.String("chain", am.chain),
				logger.Err(err))
		}
	}

	elapsed := time.Since(start)
	// Build summary of reserves for log
	var symbols []string
	for _, r := range reserves {
		symbols = append(symbols, fmt.Sprintf("%s(bonus=%dbps)", r.Symbol, r.LiquidationBonusBps))
	}

	logger.Info("[LIQUIDATION] Aave V3 reserves loaded",
		logger.String("reserves_detail", strings.Join(symbols, ", ")),
		logger.String("chain", am.chain),
		logger.String("pool", am.pool.Hex()[:14]),
		logger.Int("total_reserves", len(reserves)),
		logger.Int("total_from_pool", len(assetAddrs)),
		logger.Uint64("flash_premium_bps", am.flashLoanPremiumBps),
		logger.String("oracle", am.oracleAddr.Hex()[:14]),
		logger.Int64("load_ms", elapsed.Milliseconds()),
	)

	return nil
}

// loadOracleAndPremium reads the price oracle address and flash loan premium from the pool.
func (am *AaveV3Monitor) loadOracleAndPremium(ctx context.Context) error {
	// Multicall3: ADDRESSES_PROVIDER() + FLASHLOAN_PREMIUM_TOTAL()
	calls := []evm.Multicall3Call{
		{
			Target:       am.pool,
			AllowFailure: true,
			CallData:     liqSelectorAddressesProvider,
		},
		{
			Target:       am.pool,
			AllowFailure: true,
			CallData:     liqSelectorFlashLoanPremiumTotal,
		},
	}

	results, err := evm.Multicall3Aggregate(ctx, am.evmClient, calls, 50)
	if err != nil {
		return fmt.Errorf("multicall oracle+premium: %w", err)
	}

	// Parse ADDRESSES_PROVIDER → then getPriceOracle()
	if len(results) >= 1 && results[0].Success && len(results[0].ReturnData) >= 32 {
		providerAddr := common.BytesToAddress(results[0].ReturnData[12:32])

		// Call provider.getPriceOracle()
		oracleResult, err := am.evmClient.CallContract(ctx, ethereum.CallMsg{
			To:   &providerAddr,
			Data: liqSelectorGetPriceOracle,
		})
		if err == nil && len(oracleResult) >= 32 {
			am.oracleAddr = common.BytesToAddress(oracleResult[12:32])
		}
	}

	// Parse FLASHLOAN_PREMIUM_TOTAL (uint128, typically 5 = 0.05%)
	if len(results) >= 2 && results[1].Success && len(results[1].ReturnData) >= 32 {
		premium := new(big.Int).SetBytes(results[1].ReturnData[:32])
		am.flashLoanPremiumBps = premium.Uint64()
	}
	if am.flashLoanPremiumBps == 0 {
		am.flashLoanPremiumBps = 5 // Aave V3 default: 5 bps (0.05%)
	}

	return nil
}

// RefreshOraclePrices loads current oracle prices for all reserves.
// Called periodically and before opportunity evaluation.
func (am *AaveV3Monitor) RefreshOraclePrices(ctx context.Context) error {
	if am.oracleAddr == (common.Address{}) {
		return fmt.Errorf("oracle address not set")
	}

	am.reservesMu.RLock()
	reserves := make([]AaveReserve, len(am.reserves))
	copy(reserves, am.reserves)
	am.reservesMu.RUnlock()

	if len(reserves) == 0 {
		return nil
	}

	// Build ABI-encoded call: getAssetsPrices(address[])
	// Manual encoding: selector + offset(32) + length(32) + addresses(N*32)
	numAssets := len(reserves)
	callData := make([]byte, 4+32+32+numAssets*32)
	copy(callData[0:4], liqSelectorGetAssetsPrices)
	// Offset to array data = 32
	big.NewInt(32).FillBytes(callData[4:36])
	// Array length
	big.NewInt(int64(numAssets)).FillBytes(callData[36:68])
	// Array elements
	for i, res := range reserves {
		copy(callData[68+i*32:68+i*32+32], common.LeftPadBytes(res.Asset.Bytes(), 32))
	}

	oracleAddr := am.oracleAddr
	result, err := am.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &oracleAddr,
		Data: callData,
	})
	if err != nil {
		return fmt.Errorf("getAssetsPrices call failed: %w", err)
	}

	// Result: offset(32) + length(32) + prices(N*32)
	if len(result) < 64 {
		return fmt.Errorf("getAssetsPrices result too short: %d bytes", len(result))
	}

	arrLen := new(big.Int).SetBytes(result[32:64]).Int64()
	if arrLen != int64(numAssets) {
		return fmt.Errorf("getAssetsPrices returned %d prices, expected %d", arrLen, numAssets)
	}

	am.oraclePricesMu.Lock()
	for i, res := range reserves {
		offset := 64 + i*32
		if offset+32 > len(result) {
			break
		}
		price := new(big.Int).SetBytes(result[offset : offset+32])
		if price.Sign() > 0 {
			am.oraclePrices[res.Asset] = price
		}
	}
	am.oraclePricesUpdatedAt = time.Now() // track staleness
	am.oraclePricesMu.Unlock()

	return nil
}

// GetOraclePrice returns the oracle price for a token in USD (8 decimals).
func (am *AaveV3Monitor) GetOraclePrice(token common.Address) (decimal.Decimal, bool) {
	am.oraclePricesMu.RLock()
	price, ok := am.oraclePrices[token]
	am.oraclePricesMu.RUnlock()
	if !ok || price == nil || price.Sign() == 0 {
		return decimal.Zero, false
	}
	// Aave oracle returns price in 8 decimals (USD)
	return decimal.NewFromBigInt(price, -8), true
}

// GetFlashLoanPremiumBps returns the flash loan premium in basis points.
func (am *AaveV3Monitor) GetFlashLoanPremiumBps() uint64 {
	return am.flashLoanPremiumBps
}

// OracleAddress returns the Aave V3 price oracle address.
func (am *AaveV3Monitor) OracleAddress() common.Address {
	return am.oracleAddr
}

// PoolAddress returns the Aave V3 Pool contract address.
func (am *AaveV3Monitor) PoolAddress() common.Address {
	return am.pool
}

// Protocol returns the lending protocol enum for this monitor.
func (am *AaveV3Monitor) Protocol() LendingProtocol {
	return am.protocol
}

// GetReserves returns the loaded reserves list.
func (am *AaveV3Monitor) GetReserves() []AaveReserve {
	am.reservesMu.RLock()
	defer am.reservesMu.RUnlock()
	out := make([]AaveReserve, len(am.reserves))
	copy(out, am.reserves)
	return out
}

// ScanBorrowerHealth checks the health of multiple borrowers via Multicall3.
// Uses Pool.getUserAccountData(user) which returns health factor directly.
func (am *AaveV3Monitor) ScanBorrowerHealth(
	ctx context.Context,
	borrowers []common.Address,
	blockNum uint64,
) (liquidatable []*BorrowerPosition, atRisk []*BorrowerPosition, err error) {
	if len(borrowers) == 0 {
		return nil, nil, nil
	}

	// Build Multicall3 calls: getUserAccountData(borrower)
	calls := make([]evm.Multicall3Call, len(borrowers))
	for i, addr := range borrowers {
		callData := make([]byte, 4+32)
		copy(callData, liqSelectorGetUserAccountData)
		copy(callData[4:], common.LeftPadBytes(addr.Bytes(), 32))

		calls[i] = evm.Multicall3Call{
			Target:       am.pool,
			AllowFailure: true,
			CallData:     callData,
		}
	}

	mcCtx, mcCancel := context.WithTimeout(ctx, 5*time.Second)
	defer mcCancel()

	results, err := evm.Multicall3Aggregate(mcCtx, am.evmClient, calls, 50)
	if err != nil {
		return nil, nil, fmt.Errorf("multicall getUserAccountData: %w", err)
	}

	now := time.Now()
	one18 := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil) // 1e18

	for i, res := range results {
		if !res.Success || len(res.ReturnData) < 192 {
			continue
		}

		data := res.ReturnData
		// Returns: (totalCollateralBase, totalDebtBase, availableBorrowsBase,
		//           currentLiquidationThreshold, ltv, healthFactor)
		// All in 1e8 base currency (USD) except healthFactor which is 1e18

		totalCollateral := new(big.Int).SetBytes(data[0:32])
		totalDebt := new(big.Int).SetBytes(data[32:64])
		healthFactor := new(big.Int).SetBytes(data[160:192])

		// Skip if no debt or dust debt < $1 (Aave uses 1e8 base currency = USD)
		// Mark as HF=999 (scanned, empty) so BorrowerMap gets updated and frontend doesn't show HF=0.
		minDebtBase := big.NewInt(1_0000_0000) // $1 in 1e8
		if totalDebt.Cmp(minDebtBase) < 0 {
			atRisk = append(atRisk, &BorrowerPosition{
				Address:          borrowers[i],
				Protocol:         am.protocol,
				Chain:            am.chain,
				HealthFactor:     decimal.NewFromInt(999),
				Tier:             BorrowerTierCold,
				LastScannedAt:    now,
				LastScannedBlock: blockNum,
			})
			continue
		}

		// Convert to decimal (Aave uses 1e8 for USD values)
		collUSD := decimal.NewFromBigInt(totalCollateral, -8)
		debtUSD := decimal.NewFromBigInt(totalDebt, -8)
		hf := decimal.NewFromBigInt(healthFactor, -18)

		pos := &BorrowerPosition{
			Address:          borrowers[i],
			Protocol:         am.protocol,
			Chain:            am.chain,
			HealthFactor:     hf,
			TotalCollUSD:     collUSD,
			TotalDebtUSD:     debtUSD,
			LastScannedAt:    now,
			LastScannedBlock: blockNum,
		}

		// healthFactor < 1e18 → liquidatable
		if healthFactor.Cmp(one18) < 0 {
			pos.Tier = BorrowerTierHot
			liquidatable = append(liquidatable, pos)
		} else if hf.LessThan(decimal.RequireFromString("1.05")) {
			pos.Tier = BorrowerTierHot
			atRisk = append(atRisk, pos)
		} else if hf.LessThan(decimal.RequireFromString("1.20")) {
			pos.Tier = BorrowerTierWarm
			atRisk = append(atRisk, pos)
		} else {
			pos.Tier = BorrowerTierCold
			atRisk = append(atRisk, pos)
		}
	}

	return liquidatable, atRisk, nil
}

// FindLiquidationOpportunity evaluates a liquidatable borrower and returns the best opportunity.
// For Aave V3, we need to find which reserves the borrower is using as debt and collateral.
func (am *AaveV3Monitor) FindLiquidationOpportunity(
	ctx context.Context,
	borrower common.Address,
	maxRepayUSD decimal.Decimal,
) (*LiquidationOpportunity, error) {
	am.reservesMu.RLock()
	reserves := make([]AaveReserve, len(am.reserves))
	copy(reserves, am.reserves)
	am.reservesMu.RUnlock()

	if len(reserves) == 0 {
		return nil, fmt.Errorf("no reserves loaded")
	}

	// Note: P2-30 oracle staleness check removed — RefreshOraclePrices() at step 2
	// always fetches fresh on-chain prices. Pre-check was blocking ALL evaluations
	// when the oracle event subscription is unavailable.

	// 1. Batch read per-reserve balances for this borrower via Multicall3
	//    dataProvider.getUserReserveData(asset, user) for each reserve
	calls := make([]evm.Multicall3Call, len(reserves))
	for i, res := range reserves {
		callData, err := am.dataProviderABI.Pack("getUserReserveData", res.Asset, borrower)
		if err != nil {
			calls[i] = evm.Multicall3Call{AllowFailure: true}
			continue
		}
		calls[i] = evm.Multicall3Call{
			Target:       am.dataProvider,
			AllowFailure: true,
			CallData:     callData,
		}
	}

	mcCtx, mcCancel := context.WithTimeout(ctx, 5*time.Second)
	defer mcCancel()

	results, err := evm.Multicall3Aggregate(mcCtx, am.evmClient, calls, 50)
	if err != nil {
		return nil, fmt.Errorf("multicall user reserve data: %w", err)
	}

	// Parse into debt and collateral lists
	type reserveBalance struct {
		reserve    AaveReserve
		aTokenBal  *big.Int // collateral (supply)
		stableDebt *big.Int
		varDebt    *big.Int
		totalDebt  *big.Int // stable + variable
	}

	var debts, collaterals []reserveBalance
	var skippedInactive, skippedDecode, skippedShort int

	for i, res := range results {
		if i >= len(reserves) {
			continue
		}
		if !res.Success || len(res.ReturnData) < 288 {
			if !res.Success {
				skippedInactive++
			} else {
				skippedShort++
			}
			continue
		}

		decoded, err := am.dataProviderABI.Unpack("getUserReserveData", res.ReturnData)
		if err != nil || len(decoded) < 9 {
			skippedDecode++
			continue
		}

		aTokenBal, _ := decoded[0].(*big.Int)
		stableDebt, _ := decoded[1].(*big.Int)
		varDebt, _ := decoded[2].(*big.Int)

		if aTokenBal == nil {
			aTokenBal = big.NewInt(0)
		}
		if stableDebt == nil {
			stableDebt = big.NewInt(0)
		}
		if varDebt == nil {
			varDebt = big.NewInt(0)
		}

		totalDebt := new(big.Int).Add(stableDebt, varDebt)

		rb := reserveBalance{
			reserve:    reserves[i],
			aTokenBal:  aTokenBal,
			stableDebt: stableDebt,
			varDebt:    varDebt,
			totalDebt:  totalDebt,
		}

		// Aave V3 liquidationCall() does not check the frozen flag: freezing only blocks
		// supply() and borrow(), so frozen reserves must be included.

		if totalDebt.Sign() > 0 {
			debts = append(debts, rb)
		}
		// Only count as collateral if usageAsCollateralEnabled == true.
		// getUserReserveData returns usageAsCollateralEnabled as the 9th field (index 8).
		// If the user has opted out of using this asset as collateral,
		// liquidationCall() would revert → skip it.
		usageAsCollateral, _ := decoded[8].(bool)
		if aTokenBal.Sign() > 0 && usageAsCollateral {
			collaterals = append(collaterals, rb)
		}
	}

	if len(debts) == 0 || len(collaterals) == 0 {
		logger.Warn("[LIQUIDATION-AAVE] no debts or collaterals found for borrower",
			logger.String("borrower", borrower.Hex()),
			logger.String("chain", am.chain),
			logger.Int("reserves", len(reserves)),
			logger.Int("debts", len(debts)),
			logger.Int("collaterals", len(collaterals)),
			logger.Int("skipped_inactive", skippedInactive),
			logger.Int("skipped_decode", skippedDecode),
			logger.Int("skipped_short", skippedShort),
		)
		return nil, nil
	}

	// 2. Refresh oracle prices with 200ms TTL cache — skip if recently fetched.
	// Multiple evaluations in the same block reuse cached prices (saves ~30-80ms).
	am.oraclePricesMu.RLock()
	pricesFresh := time.Since(am.oraclePricesUpdatedAt) <= 200*time.Millisecond
	am.oraclePricesMu.RUnlock()
	if !pricesFresh {
		if refreshErr := am.RefreshOraclePrices(ctx); refreshErr != nil {
			return nil, fmt.Errorf("refresh oracle prices: %w", refreshErr)
		}
	}

	// 3. Read borrower's current health factor for close factor determination
	hfCallData := make([]byte, 4+32)
	copy(hfCallData, liqSelectorGetUserAccountData)
	copy(hfCallData[4:], common.LeftPadBytes(borrower.Bytes(), 32))

	hfResult, hfErr := am.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &am.pool,
		Data: hfCallData,
	})
	if hfErr != nil {
		return nil, fmt.Errorf("getUserAccountData for HF: %w", hfErr)
	}

	// Aave V3.1 close factor: 100% for ALL HF < 1.0 (updated from V3.0's 0.95 threshold).
	// Conservative: use 100% close factor for all liquidatable positions.
	closeFactor := decimal.NewFromInt(1)
	closeFactorIsFull := true // V3.1: 100% for all HF < 1.0
	isSpeculative := false    // true when 1.0 <= HF < speculative threshold
	if len(hfResult) >= 192 {
		hfBig := new(big.Int).SetBytes(hfResult[160:192])
		borrowerHF := decimal.NewFromBigInt(hfBig, -18)

		// Fresh HF check: if borrower's HF >= speculative threshold, skip.
		// If HF is between 1.0 and speculative threshold (default 1.003), we STILL attempt
		// liquidation — oracle latency means on-chain HF lags real HF. By the time our TX
		// lands, the oracle may have updated and HF drops below 1.0.
		// The eth_call simulation will revert if HF is truly safe — no gas wasted.
		one := decimal.NewFromInt(1)
		specThreshold := am.speculativeHF
		if specThreshold.IsZero() {
			specThreshold = decimal.RequireFromString("1.003") // fallback: 0.3% margin for oracle latency
		}
		if !borrowerHF.IsPositive() || borrowerHF.GreaterThanOrEqual(specThreshold) {
			logger.Info("[LIQUIDATION-AAVE] fresh HF above spec threshold, skipping",
				logger.String("borrower", borrower.Hex()[:14]),
				logger.String("chain", am.chain),
				logger.String("fresh_hf", borrowerHF.StringFixed(6)),
				logger.String("spec_threshold", specThreshold.StringFixed(4)),
			)
			return nil, nil // HF above speculative threshold — truly safe
		}

		// Mark as speculative if HF >= 1.0 (on-chain not yet liquidatable, but close)
		if borrowerHF.GreaterThanOrEqual(one) {
			isSpeculative = true
		}

		// V3.1: close factor is always 100% for HF < 1.0 (already set above).
		// For speculative positions (HF >= 1.0), use 50% as conservative default.
		if isSpeculative {
			closeFactor = decimal.RequireFromString("0.50")
			closeFactorIsFull = false
		}
	} else {
		logger.Warn("[LIQUIDATION-AAVE] getUserAccountData returned < 192 bytes, cannot parse HF",
			logger.String("borrower", borrower.Hex()),
			logger.Int("resultLen", len(hfResult)))
		return nil, nil
	}

	// Flash fee estimate for initial screening (real fee recalculated in evaluateAndQueue)
	// Use conservative max (DEX V2 = 30 bps) to avoid filtering profitable opps
	flashFeePct := liqMaxFlashFeeEstimate

	// Chain-specific gas estimate from real gasCache + native token price.
	// Fallback to conservative hardcode if preScreen not yet initialized.
	estGas := decimal.RequireFromString("0.50")
	minProfitPreScreen := decimal.RequireFromString("0.50")
	if am.preScreen != nil {
		psGas, psMinProfit := am.preScreen.Get()
		if psGas.IsPositive() {
			estGas = psGas
		}
		if psMinProfit.IsPositive() {
			minProfitPreScreen = psMinProfit
		}
	}

	var bestOpp *LiquidationOpportunity

	for _, debt := range debts {
		// Oracle price for debt token (USD, 8 decimal precision from Aave oracle)
		debtPriceUSD, ok := am.GetOraclePrice(debt.reserve.Asset)
		if !ok || debtPriceUSD.IsZero() {
			continue // No oracle price — skip this debt token
		}

		// Debt value in USD = debtAmount * oraclePrice
		debtAmountDec := decimal.NewFromBigInt(debt.totalDebt, -int32(debt.reserve.Decimals))
		debtValueUSD := debtAmountDec.Mul(debtPriceUSD)

		// Skip dust debt below $1 — not worth gas
		if debtValueUSD.LessThan(decimal.NewFromInt(1)) {
			continue
		}

		// Aave V3.1 dust exception: if total debt for this reserve < $2000,
		// protocol allows 100% close factor to prevent leftover micro-positions.
		// MIN_BASE_MAX_CLOSE_FACTOR_THRESHOLD = 2000 USD
		debtCloseFactor := closeFactor
		if !closeFactorIsFull && debtValueUSD.LessThan(decimal.NewFromInt(2000)) {
			debtCloseFactor = decimal.NewFromInt(1) // 100% for dust positions
		}

		// Max repay in USD = debtValueUSD * closeFactor, capped by maxRepayUSD
		maxRepayValueUSD := debtValueUSD.Mul(debtCloseFactor)
		if maxRepayValueUSD.GreaterThan(maxRepayUSD) {
			maxRepayValueUSD = maxRepayUSD
		}

		for _, coll := range collaterals {
			// Same-token liquidations allowed — profit comes from liquidation bonus.
			// No DEX swap needed when collateral == debt (contract handles this).
			if coll.reserve.LiquidationBonusBps == 0 {
				continue
			}

			// Oracle price for collateral token (USD)
			collPriceUSD, ok := am.GetOraclePrice(coll.reserve.Asset)
			if !ok || collPriceUSD.IsZero() {
				continue
			}

			// Collateral value in USD
			collAmountDec := decimal.NewFromBigInt(coll.aTokenBal, -int32(coll.reserve.Decimals))
			collValueUSD := collAmountDec.Mul(collPriceUSD)

			bonusPct := decimal.NewFromInt(int64(coll.reserve.LiquidationBonusBps)).
				Div(decimal.NewFromInt(10000))
			liqBonus := decimal.NewFromInt(1).Add(bonusPct)

			// Cap repay by available collateral: maxSeize = repay * bonus
			maxSeizeUSD := maxRepayValueUSD.Mul(liqBonus)
			actualRepayUSD := maxRepayValueUSD
			if maxSeizeUSD.GreaterThan(collValueUSD) {
				actualRepayUSD = collValueUSD.Div(liqBonus)
			}

			// Gross profit = repayUSD * bonusPct
			grossProfit := actualRepayUSD.Mul(bonusPct)

			// Costs (all in USD)
			estFlashFee := actualRepayUSD.Mul(flashFeePct)
			// No DEX slippage for same-token liquidations (no swap needed)
			isSameToken := coll.reserve.Asset == debt.reserve.Asset
			estSlippage := decimal.Zero
			if !isSameToken {
				estSlippage = actualRepayUSD.Mul(decimal.RequireFromString("0.003")) // 0.3% DEX slippage
			}

			netProfit := grossProfit.Sub(estFlashFee).Sub(estGas).Sub(estSlippage)

			if netProfit.LessThan(minProfitPreScreen) {
				continue
			}

			if bestOpp == nil || netProfit.GreaterThan(bestOpp.NetProfitUSD) {
				// Calculate repayAmount in debt token units from USD ratio
				repayRatio := actualRepayUSD.Div(debtValueUSD)
				repayAmount := decimal.NewFromBigInt(debt.totalDebt, 0).Mul(repayRatio).BigInt()

				// Calculate collateral amount in native token units
				seizeUSD := actualRepayUSD.Mul(liqBonus)
				collRatio := seizeUSD.Div(collValueUSD)
				collAmount := decimal.NewFromBigInt(coll.aTokenBal, 0).Mul(collRatio).BigInt()

				bestOpp = &LiquidationOpportunity{
					Borrower:         borrower,
					Protocol:         am.protocol,
					Chain:            am.chain,
					DebtMarket:       am.pool,
					DebtToken:        debt.reserve.Asset,
					DebtSymbol:       debt.reserve.Symbol,
					DebtDecimals:     debt.reserve.Decimals,
					RepayAmount:      repayAmount,
					RepayAmountUSD:   actualRepayUSD,
					CollMarket:       am.pool,
					CollToken:        coll.reserve.Asset,
					CollSymbol:       coll.reserve.Symbol,
					CollDecimals:     coll.reserve.Decimals,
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

	if bestOpp == nil {
		logger.Warn("[LIQUIDATION-AAVE] all debt-coll pairs below minProfit",
			logger.String("borrower", borrower.Hex()[:14]),
			logger.String("chain", am.chain),
			logger.Int("debts", len(debts)),
			logger.Int("collaterals", len(collaterals)),
			logger.String("minProfitPreScreen", minProfitPreScreen.StringFixed(4)),
			logger.String("estGas", estGas.StringFixed(4)),
			logger.Bool("speculative", isSpeculative),
		)
	}

	if bestOpp != nil && isSpeculative {
		bestOpp.Speculative = true
	}

	return bestOpp, nil
}

// DiscoverBorrowers subscribes to Borrow events on the Aave V3 Pool.
// Runs as a goroutine — feeds discovered borrowers into the provided channel.
func (am *AaveV3Monitor) DiscoverBorrowers(
	ctx context.Context,
	borrowerCh chan<- DiscoveredBorrower,
) {
	topics := [][]common.Hash{{liqTopicAaveBorrow, liqTopicAaveRepay, liqTopicAaveLiquidation}}
	backoff := 5 * time.Second
	maxBackoff := 2 * time.Minute

	for {
		// Subscribe to Aave V3 Borrow + Repay + LiquidationCall events
		logsCh := make(chan types.Log, 1000)
		query := ethereum.FilterQuery{
			Addresses: []common.Address{am.pool},
			Topics:    topics,
		}

		sub, err := am.evmClient.SubscribeToLogs(ctx, query, logsCh)
		if err != nil {
			logger.Error("[LIQUIDATION] Aave V3 event subscription failed, retrying",
				logger.String("chain", am.chain),
				logger.String("backoff", backoff.String()),
				logger.Err(err))
			select {
			case <-time.After(backoff):
				if backoff < maxBackoff {
					backoff = backoff * 2
				}
				continue
			case <-ctx.Done():
				return
			}
		}

		backoff = 5 * time.Second // Reset on successful subscription
		logger.Info("[LIQUIDATION] Aave V3 borrower event subscription started",
			logger.String("chain", am.chain),
			logger.String("pool", am.pool.Hex()))

		am.discoverBorrowersLoop(ctx, borrowerCh, sub, logsCh)
		sub.Unsubscribe()

		// Check if context is done before reconnecting
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
			if backoff < maxBackoff {
				backoff = backoff * 2
			}
		}
	}
}

// discoverBorrowersLoop processes events until subscription error or context cancellation.
func (am *AaveV3Monitor) discoverBorrowersLoop(
	ctx context.Context,
	borrowerCh chan<- DiscoveredBorrower,
	sub ethereum.Subscription,
	logsCh chan types.Log,
) {
	for {
		select {
		case <-ctx.Done():
			return

		case err := <-sub.Err():
			logger.Warn("[LIQUIDATION] Aave V3 subscription error, will reconnect",
				logger.String("chain", am.chain),
				logger.Err(err))
			return

		case vLog := <-logsCh:
			if len(vLog.Topics) < 3 {
				continue
			}

			switch vLog.Topics[0] {
			case liqTopicAaveBorrow:
				// Borrow(address indexed reserve, address user, address indexed onBehalfOf, ...)
				// onBehalfOf is Topics[2] (the actual borrower)
				borrower := common.BytesToAddress(vLog.Topics[2].Bytes())
				select {
				case borrowerCh <- DiscoveredBorrower{borrower, am.protocol}:
				default:
				}

			case liqTopicAaveRepay:
				// Repay(address indexed reserve, address indexed user, ...)
				user := common.BytesToAddress(vLog.Topics[2].Bytes())
				select {
				case borrowerCh <- DiscoveredBorrower{user, am.protocol}:
				default:
				}

			case liqTopicAaveLiquidation:
				// LiquidationCall(address indexed collateral, address indexed debt, address indexed user, ...)
				// LiquidationCall has 4 topics (sig + 3 indexed), need bounds check
				if len(vLog.Topics) < 4 {
					continue
				}
				user := common.BytesToAddress(vLog.Topics[3].Bytes())
				select {
				case borrowerCh <- DiscoveredBorrower{user, am.protocol}:
				default:
				}
			}
		}
	}
}

// LoadHistoricalBorrowers scans past Borrow events on Aave V3 Pool.
func (am *AaveV3Monitor) LoadHistoricalBorrowers(
	ctx context.Context,
	fromBlock, toBlock uint64,
	maxBorrowers int,
) ([]common.Address, error) {
	seen := make(map[common.Address]struct{}, maxBorrowers)
	borrowers := make([]common.Address, 0, maxBorrowers)

	const chunkSize = uint64(200000) // large chunks for local node (4x faster)

	ethClient, err := am.evmClient.GetClient()
	if err != nil {
		return nil, fmt.Errorf("get eth client: %w", err)
	}

	for blockStart := fromBlock; blockStart < toBlock; blockStart += chunkSize {
		if len(borrowers) >= maxBorrowers {
			break
		}

		blockEnd := blockStart + chunkSize - 1
		if blockEnd > toBlock {
			blockEnd = toBlock
		}

		logs, err := ethClient.FilterLogs(ctx, ethereum.FilterQuery{
			FromBlock: new(big.Int).SetUint64(blockStart),
			ToBlock:   new(big.Int).SetUint64(blockEnd),
			Addresses: []common.Address{am.pool},
			Topics:    [][]common.Hash{{liqTopicAaveBorrow}},
		})
		if err != nil {
			logger.Debug("[LIQUIDATION] Aave historical log query failed, skipping chunk",
				logger.Uint64("from", blockStart),
				logger.Uint64("to", blockEnd),
				logger.Err(err))
			continue
		}

		for _, log := range logs {
			if len(log.Topics) >= 3 {
				borrower := common.BytesToAddress(log.Topics[2].Bytes())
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

	logger.Info("[LIQUIDATION] Aave V3 historical borrowers loaded",
		logger.Int("borrowers", len(borrowers)),
		logger.Uint64("from_block", fromBlock),
		logger.Uint64("to_block", toBlock),
	)

	return borrowers, nil
}
