package executor

import (
	"math/big"
	"sync"

	"github.com/ethereum/go-ethereum/common"

	"neuroarb/pkg/logger"
)

//  BSC FLASH LOAN — Provider selection for flash loan sources on BSC
//
//  BSC has 6 flash loan providers, ordered by fee (cheapest first):
//    1. PancakeSwap V3 flash()      — 0% fee
//    2. DODO V2 flashLoan()         — 0% fee
//    3. BiSwap flash swap            — 0.1% fee
//    4. PancakeSwap V2 flash swap    — 0.25% fee
//    5. Thena flash                  — variable fee
//    6. AAVE V3 flashLoanSimple()    — 0.05% fee
//
//  Selection logic: iterate providers by priority, check if token has
//  sufficient liquidity, return first match.

// BSCFlashSourceType identifies the flash loan provider on BSC.
type BSCFlashSourceType uint8

const (
	BSCFlashPCSV3  BSCFlashSourceType = 0 // PancakeSwap V3 flash()
	BSCFlashPCSV2  BSCFlashSourceType = 1 // PancakeSwap V2 flash swap
	BSCFlashDODO   BSCFlashSourceType = 2 // DODO V2 flashLoan()
	BSCFlashBiSwap BSCFlashSourceType = 3 // BiSwap flash swap
	BSCFlashThena  BSCFlashSourceType = 4 // Thena flash
	BSCFlashAAVE   BSCFlashSourceType = 5 // AAVE V3 flashLoanSimple()
)

// BSCFlashProvider describes a flash loan source on BSC.
type BSCFlashProvider struct {
	Name     string
	Source   BSCFlashSourceType
	Priority int            // lower = preferred
	FeeBps   uint64         // fee in basis points (0 = free, 25 = 0.25%)
	Address  common.Address // factory/pool/vault address
}

// bscFlashProviders is the ordered list of flash loan providers on BSC.
// Order = priority (cheapest first).
var bscFlashProviders = []BSCFlashProvider{
	{
		Name:     "PancakeSwap V3",
		Source:   BSCFlashPCSV3,
		Priority: 1,
		FeeBps:   0,                                                                 // free
		Address:  common.HexToAddress("0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865"), // PCS V3 Factory
	},
	{
		Name:     "DODO V2",
		Source:   BSCFlashDODO,
		Priority: 2,
		FeeBps:   0,                                                                 // free
		Address:  common.HexToAddress("0xafe0A75DFFb395eaaBd0a7E1BBbd0b11f8609eeF"), // DODO DPP Factory
	},
	{
		Name:     "BiSwap",
		Source:   BSCFlashBiSwap,
		Priority: 3,
		FeeBps:   10,                                                                // 0.1%
		Address:  common.HexToAddress("0x858E3312ed3A876947EA49d572A7C42DE08af7EE"), // BiSwap Factory
	},
	{
		Name:     "PancakeSwap V2",
		Source:   BSCFlashPCSV2,
		Priority: 4,
		FeeBps:   25,                                                                // 0.25%
		Address:  common.HexToAddress("0xcA143Ce32Fe78f1f7019d7d551a6402fC5350c73"), // PCS V2 Factory
	},
	{
		Name:     "Thena",
		Source:   BSCFlashThena,
		Priority: 5,
		FeeBps:   30,                                                                // actual Thena pool fee (most pools use 30 bps)
		Address:  common.HexToAddress("0xAFD89d21BdB66d00817d4153E055830B1c2B3970"), // Thena V1 Factory
	},
	{
		Name:     "AAVE V3",
		Source:   BSCFlashAAVE,
		Priority: 6,
		FeeBps:   5,                                                                 // 0.05%
		Address:  common.HexToAddress("0x6807dc923806fE8Fd134338EABCA509979a7e0cB"), // AAVE V3 Pool
	},
}

// BSCFlashLoanManager manages flash loan provider selection and liquidity tracking.
type BSCFlashLoanManager struct {
	mu        sync.RWMutex
	liquidity map[BSCFlashSourceType]map[common.Address]*big.Int       // source → token → max amount
	poolAddrs map[BSCFlashSourceType]map[common.Address]common.Address // source → token → best pool address
}

// NewBSCFlashLoanManager creates a new flash loan manager.
func NewBSCFlashLoanManager() *BSCFlashLoanManager {
	m := &BSCFlashLoanManager{
		liquidity: make(map[BSCFlashSourceType]map[common.Address]*big.Int),
		poolAddrs: make(map[BSCFlashSourceType]map[common.Address]common.Address),
	}
	// Initialize liquidity maps for each provider
	for _, p := range bscFlashProviders {
		m.liquidity[p.Source] = make(map[common.Address]*big.Int)
		m.poolAddrs[p.Source] = make(map[common.Address]common.Address)
	}
	return m
}

// UpdateLiquidity updates the available flash loan liquidity for a provider + token.
func (m *BSCFlashLoanManager) UpdateLiquidity(source BSCFlashSourceType, token common.Address, amount *big.Int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.liquidity[source] == nil {
		m.liquidity[source] = make(map[common.Address]*big.Int)
	}
	m.liquidity[source][token] = new(big.Int).Set(amount)
}

// UpdateLiquidityWithPool updates liquidity AND tracks the specific pool address for flash loans.
func (m *BSCFlashLoanManager) UpdateLiquidityWithPool(source BSCFlashSourceType, token common.Address, amount *big.Int, poolAddr common.Address) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.liquidity[source] == nil {
		m.liquidity[source] = make(map[common.Address]*big.Int)
	}
	if m.poolAddrs[source] == nil {
		m.poolAddrs[source] = make(map[common.Address]common.Address)
	}
	// Only update if this pool has more liquidity than current best
	if cur, ok := m.liquidity[source][token]; !ok || amount.Cmp(cur) > 0 {
		m.liquidity[source][token] = new(big.Int).Set(amount)
		m.poolAddrs[source][token] = poolAddr
	}
}

// GetLiquidity returns the available flash loan amount for a provider + token.
func (m *BSCFlashLoanManager) GetLiquidity(source BSCFlashSourceType, token common.Address) *big.Int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if tokens, ok := m.liquidity[source]; ok {
		if amount, ok := tokens[token]; ok {
			return new(big.Int).Set(amount)
		}
	}
	return big.NewInt(0)
}

// BSCFlashSelection holds the selected provider and the specific pool address.
type BSCFlashSelection struct {
	Provider  *BSCFlashProvider
	PoolAddr  common.Address // specific pool address for flash loan (required by BSCFlashArb)
	Available *big.Int       // available liquidity
}

// SelectBestFlashProvider selects the best flash loan provider for a given token and amount.
// Iterates providers by priority (cheapest first), returns first with sufficient liquidity.
func (m *BSCFlashLoanManager) SelectBestFlashProvider(token common.Address, amount *big.Int) *BSCFlashProvider {
	sel := m.SelectBestFlash(token, amount)
	return sel.Provider
}

// SelectBestFlash selects the best flash loan provider with pool address resolution.
func (m *BSCFlashLoanManager) SelectBestFlash(token common.Address, amount *big.Int) BSCFlashSelection {
	m.mu.RLock()
	defer m.mu.RUnlock()

	for i := range bscFlashProviders {
		provider := &bscFlashProviders[i]
		if tokens, ok := m.liquidity[provider.Source]; ok {
			if available, ok := tokens[token]; ok && available.Cmp(amount) >= 0 {
				poolAddr := provider.Address // default: factory/vault address
				if pools, ok := m.poolAddrs[provider.Source]; ok {
					if pa, ok := pools[token]; ok && pa != (common.Address{}) {
						poolAddr = pa
					}
				}
				return BSCFlashSelection{
					Provider:  provider,
					PoolAddr:  poolAddr,
					Available: new(big.Int).Set(available),
				}
			}
		}
	}

	// Fallback to AAVE only if token is a supported AAVE V3 asset.
	// AAVE V3 on BSC supports limited tokens (WBNB, USDT, USDC, BUSD, WETH, BTCB, etc).
	// Sending a flash loan for unsupported token = guaranteed revert = wasted gas.
	if isAAVEBSCSupportedToken(token) {
		logger.Debug("[BSC] Falling back to AAVE V3 for flash loan",
			logger.String("token", token.Hex()),
			logger.String("amount", amount.String()),
		)
		aaveProvider := &bscFlashProviders[5] // AAVE V3
		return BSCFlashSelection{
			Provider: aaveProvider,
			PoolAddr: aaveProvider.Address,
		}
	}

	// No provider has liquidity AND token not in AAVE — use cheapest free provider as fallback.
	// The TX will likely fail, but at least won't waste AAVE-specific gas.
	logger.Warn("[BSC] No flash provider with sufficient liquidity (token not in AAVE either)",
		logger.String("token", token.Hex()),
		logger.String("amount", amount.String()),
	)
	return BSCFlashSelection{
		Provider: &bscFlashProviders[0], // PCS V3 (0% fee, best default)
		PoolAddr: bscFlashProviders[0].Address,
	}
}

// CalculateFlashFee calculates the flash loan fee for a given provider and amount.
func CalculateBSCFlashFee(provider *BSCFlashProvider, amount *big.Int) *big.Int {
	if provider.FeeBps == 0 {
		return big.NewInt(0)
	}
	// Thena callback uses: repayment = amount * 10000 / (10000 - feeBps) + 1
	// So fee = amount * feeBps / (10000 - feeBps) + 1
	if provider.Source == BSCFlashThena {
		numerator := new(big.Int).Mul(amount, big.NewInt(int64(provider.FeeBps)))
		denominator := big.NewInt(int64(10000 - provider.FeeBps))
		fee := new(big.Int).Div(numerator, denominator)
		fee.Add(fee, big.NewInt(1)) // +1 for rounding up
		return fee
	}
	// Standard formula for other providers: fee = amount * feeBps / 10000
	fee := new(big.Int).Mul(amount, big.NewInt(int64(provider.FeeBps)))
	fee.Div(fee, big.NewInt(10000))
	return fee
}

// isAAVEBSCSupportedToken checks if a token is in AAVE V3 BSC reserves.
// Hardcoded list of AAVE V3 BSC supported assets (as of 2026-02).
// This prevents sending flash loan requests for unsupported tokens (guaranteed revert).
func isAAVEBSCSupportedToken(token common.Address) bool {
	// AAVE V3 BSC supported assets (from getReservesList)
	aaveBSCTokens := map[common.Address]bool{
		common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c"): true, // WBNB
		common.HexToAddress("0x55d398326f99059fF775485246999027B3197955"): true, // USDT
		common.HexToAddress("0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d"): true, // USDC
		common.HexToAddress("0xe9e7CEA3DedcA5984780Bafc599bD69ADd087D56"): true, // BUSD
		common.HexToAddress("0x2170Ed0880ac9A755fd29B2688956BD959F933F8"): true, // WETH
		common.HexToAddress("0x7130d2A12B9BCbFAe4f2634d864A1Ee1Ce3Ead9c"): true, // BTCB
		common.HexToAddress("0x0E09FaBB73Bd3Ade0a17ECC321fD13a19e81cE82"): true, // CAKE
		common.HexToAddress("0x1AF3F329e8BE154074D8769D1FFa4eE058B1DBc3"): true, // DAI
		common.HexToAddress("0x3EE2200Efb3400fAbB9AacF31297cBdD1d435D47"): true, // ADA
		common.HexToAddress("0x7083609fCE4d1d8Dc0C979AAb8c869Ea2C873402"): true, // DOT
		common.HexToAddress("0xF8A0BF9cF54Bb92F17374d9e9A321E6a111a51bD"): true, // LINK
	}
	return aaveBSCTokens[token]
}

// GetProviderBySource returns the flash provider configuration for a given source type.
func GetBSCFlashProviderBySource(source BSCFlashSourceType) *BSCFlashProvider {
	for i := range bscFlashProviders {
		if bscFlashProviders[i].Source == source {
			return &bscFlashProviders[i]
		}
	}
	return nil
}
