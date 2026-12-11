package contracts

import (
	"strings"

	"github.com/ethereum/go-ethereum/common"
)

// ChainID constants
const (
	ChainIDBSC      int64 = 56
	ChainIDArbitrum int64 = 42161
	ChainIDEthereum int64 = 1
)

// DEX addresses for BSC
var BSCAddresses = struct {
	// PancakeSwap
	PancakeRouterV2  common.Address
	PancakeFactoryV2 common.Address
	PancakeRouterV3  common.Address
	PancakeFactoryV3 common.Address
	PancakeQuoterV3  common.Address

	// BiSwap
	BiSwapRouter  common.Address
	BiSwapFactory common.Address

	// WBNB
	WBNB common.Address

	// Multicall3
	Multicall3 common.Address
}{
	PancakeRouterV2:  common.HexToAddress("0x10ED43C718714eb63d5aA57B78B54704E256024E"),
	PancakeFactoryV2: common.HexToAddress("0xcA143Ce32Fe78f1f7019d7d551a6402fC5350c73"),
	PancakeRouterV3:  common.HexToAddress("0x13f4EA83D0bd40E75C8222255bc855a974568Dd4"),
	PancakeFactoryV3: common.HexToAddress("0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865"),
	PancakeQuoterV3:  common.HexToAddress("0xB048Bbc1Ee6b733FFfCFb9e9CeF7375518e25997"),

	BiSwapRouter:  common.HexToAddress("0x3a6d8cA21D1CF76F653A67577FA0D27453350dD8"),
	BiSwapFactory: common.HexToAddress("0x858E3312ed3A876947EA49d572A7C42DE08af7EE"),

	WBNB: common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c"),

	Multicall3: common.HexToAddress("0xcA11bde05977b3631167028862bE2a173976CA11"),
}

// DEX addresses for Arbitrum
var ArbitrumAddresses = struct {
	// Uniswap V3
	UniswapRouterV3  common.Address
	UniswapFactoryV3 common.Address
	UniswapQuoterV3  common.Address

	// SushiSwap
	SushiRouter  common.Address
	SushiFactory common.Address

	// Camelot
	CamelotRouter  common.Address
	CamelotFactory common.Address

	// WETH
	WETH common.Address

	// Multicall3
	Multicall3 common.Address
}{
	UniswapRouterV3:  common.HexToAddress("0xE592427A0AEce92De3Edee1F18E0157C05861564"),
	UniswapFactoryV3: common.HexToAddress("0x1F98431c8aD98523631AE4a59f267346ea31F984"),
	UniswapQuoterV3:  common.HexToAddress("0xb27308f9F90D607463bb33eA1BeBb41C27CE5AB6"),

	SushiRouter:  common.HexToAddress("0x1b02dA8Cb0d097eB8D57A175b88c7D8b47997506"),
	SushiFactory: common.HexToAddress("0xc35DADB65012eC5796536bD9864eD8773aBc74C4"),

	CamelotRouter:  common.HexToAddress("0xc873fEcbd354f5A56E00E710B90EF4201db2448d"),
	CamelotFactory: common.HexToAddress("0x6EcCab422D763aC031210895C81787E87B43A652"),

	WETH: common.HexToAddress("0x82aF49447D8a07e3bd95BD0d56f35241523fBab1"),

	Multicall3: common.HexToAddress("0xcA11bde05977b3631167028862bE2a173976CA11"),
}

// Ethereum addresses (for reference)
var EthereumAddresses = struct {
	// Uniswap V2
	UniswapRouterV2  common.Address
	UniswapFactoryV2 common.Address

	// Uniswap V3
	UniswapRouterV3  common.Address
	UniswapFactoryV3 common.Address
	UniswapQuoterV3  common.Address

	// SushiSwap
	SushiRouter  common.Address
	SushiFactory common.Address

	// WETH
	WETH common.Address

	// Multicall3
	Multicall3 common.Address
}{
	UniswapRouterV2:  common.HexToAddress("0x7a250d5630B4cF539739dF2C5dAcb4c659F2488D"),
	UniswapFactoryV2: common.HexToAddress("0x5C69bEe701ef814a2B6a3EDD4B1652CB9cc5aA6f"),

	UniswapRouterV3:  common.HexToAddress("0xE592427A0AEce92De3Edee1F18E0157C05861564"),
	UniswapFactoryV3: common.HexToAddress("0x1F98431c8aD98523631AE4a59f267346ea31F984"),
	UniswapQuoterV3:  common.HexToAddress("0xb27308f9F90D607463bb33eA1BeBb41C27CE5AB6"),

	SushiRouter:  common.HexToAddress("0xd9e1cE17f2641f24aE83637ab66a2cca9C378B9F"),
	SushiFactory: common.HexToAddress("0xC0AEe478e3658e2610c5F7A4A2E1777cE9e4f2Ac"),

	WETH: common.HexToAddress("0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2"),

	Multicall3: common.HexToAddress("0xcA11bde05977b3631167028862bE2a173976CA11"),
}

// DEXConfig holds DEX configuration
type DEXConfig struct {
	Name        string
	Router      common.Address
	Factory     common.Address
	Quoter      common.Address
	Type        string // "v2" or "v3"
	Fee         int    // basis points for v2, or varies for v3
	DeployBlock uint64 // Factory deploy block (0 = scan from latest - defaultLookback)
}

// GetDEXConfigs returns DEX configurations for a chain
func GetDEXConfigs(chainID int64) map[string]DEXConfig {
	switch chainID {
	case ChainIDBSC:
		return map[string]DEXConfig{
			"pancakeswap_v2": {
				Name:    "PancakeSwap V2",
				Router:  BSCAddresses.PancakeRouterV2,
				Factory: BSCAddresses.PancakeFactoryV2,
				Type:    "v2",
				Fee:     25, // 0.25%
			},
			"biswap": {
				Name:    "BiSwap",
				Router:  BSCAddresses.BiSwapRouter,
				Factory: BSCAddresses.BiSwapFactory,
				Type:    "v2",
				Fee:     10, // 0.1%
			},
		}
	case ChainIDArbitrum:
		return map[string]DEXConfig{
			"uniswap_v3": {
				Name:    "Uniswap V3",
				Router:  ArbitrumAddresses.UniswapRouterV3,
				Factory: ArbitrumAddresses.UniswapFactoryV3,
				Quoter:  ArbitrumAddresses.UniswapQuoterV3,
				Type:    "v3",
				Fee:     0, // varies per pool
			},
			"sushiswap": {
				Name:    "SushiSwap",
				Router:  ArbitrumAddresses.SushiRouter,
				Factory: ArbitrumAddresses.SushiFactory,
				Type:    "v2",
				Fee:     30, // 0.3%
			},
			"camelot": {
				Name:    "Camelot",
				Router:  ArbitrumAddresses.CamelotRouter,
				Factory: ArbitrumAddresses.CamelotFactory,
				Type:    "v2",
				Fee:     30, // varies
			},
		}
	case ChainIDAvalanche:
		// Delegate to ChainRegistry which has full Avalanche DEX configs
		return GetDEXConfigsByName("avalanche")
	case ChainIDBase:
		// Delegate to ChainRegistry which has full Base DEX configs
		return GetDEXConfigsByName("base")
	default:
		return nil
	}
}

// GetWrappedNative returns the wrapped native token address for a chain
func GetWrappedNative(chainID int64) common.Address {
	switch chainID {
	case ChainIDBSC:
		return BSCAddresses.WBNB
	case ChainIDArbitrum:
		return ArbitrumAddresses.WETH
	case ChainIDEthereum:
		return EthereumAddresses.WETH
	case ChainIDAvalanche:
		info := GetChainInfo("avalanche")
		if info != nil {
			return info.WrappedNative
		}
		return common.HexToAddress("0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7")
	case ChainIDBase:
		info := GetChainInfo("base")
		if info != nil {
			return info.WrappedNative
		}
		return common.HexToAddress("0x4200000000000000000000000000000000000006")
	default:
		return common.Address{}
	}
}

// GetMulticall3 returns the Multicall3 address for a chain
func GetMulticall3(chainID int64) common.Address {
	// Multicall3 has the same address on all chains
	return common.HexToAddress("0xcA11bde05977b3631167028862bE2a173976CA11")
}

// IsWrappedNative checks if an address is the wrapped native token
func IsWrappedNative(chainID int64, address common.Address) bool {
	return address == GetWrappedNative(chainID)
}

// UniswapV3FeeTiers defines common fee tiers for Uniswap V3
var UniswapV3FeeTiers = []uint32{
	100,   // 0.01%
	500,   // 0.05%
	3000,  // 0.3%
	10000, // 1%
}

// GetRouterAddress returns the router address string for a chain and DEX.
// It first checks the hardcoded GetDEXConfigs, then falls back to ChainRegistry
// which has 35+ chains and 17+ DEXes per major chain.
func GetRouterAddress(chain, dex string) string {
	// Step 1: Try hardcoded GetDEXConfigs (legacy path for bsc/arbitrum/ethereum)
	var chainID int64
	switch chain {
	case "bsc":
		chainID = ChainIDBSC
	case "arbitrum":
		chainID = ChainIDArbitrum
	case "ethereum":
		chainID = ChainIDEthereum
	}

	if chainID != 0 {
		configs := GetDEXConfigs(chainID)
		if configs != nil {
			// Try exact match in hardcoded configs
			if cfg, ok := configs[dex]; ok {
				return cfg.Router.Hex()
			}

			// Try partial match in hardcoded configs
			for name, cfg := range configs {
				if strings.Contains(strings.ToLower(name), strings.ToLower(dex)) {
					return cfg.Router.Hex()
				}
			}
		}
	}

	// Step 2: Fall back to ChainRegistry (covers all 35+ chains and all DEXes)
	registryDEXes := GetDEXConfigsByName(chain)
	if registryDEXes == nil {
		return ""
	}

	// Try exact match in ChainRegistry
	if cfg, ok := registryDEXes[dex]; ok {
		if cfg.Router != (common.Address{}) {
			return cfg.Router.Hex()
		}
	}

	// Try partial match in ChainRegistry
	dexLower := strings.ToLower(dex)
	for name, cfg := range registryDEXes {
		if strings.Contains(strings.ToLower(name), dexLower) {
			if cfg.Router != (common.Address{}) {
				return cfg.Router.Hex()
			}
		}
	}

	return ""
}

// GetRouterAddressCommon returns the router address as common.Address
func GetRouterAddressCommon(chain, dex string) common.Address {
	addr := GetRouterAddress(chain, dex)
	if addr == "" {
		return common.Address{}
	}
	return common.HexToAddress(addr)
}
