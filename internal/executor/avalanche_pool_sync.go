package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"golang.org/x/time/rate"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/limits"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
)

//  AVALANCHE POOL SYNCER — Discover on-chain pools and register them in FlashBot
//
//  Same architecture as Base/Arbitrum PoolSyncer but with Avalanche C-Chain
//  tokens and DEXes. Reuses the same ABI JSON constants from arbitrum_pool_sync.go.
//
//  Supported DEXes: TraderJoe V2, Pangolin, SushiSwap, Uniswap V2/V3,
//                   TraderJoe LB v2.2

// AvalanchePoolSyncer handles discovering and registering pools in the FlashBot
// contract on Avalanche C-Chain.
type AvalanchePoolSyncer struct {
	evmClient    *evm.EVMClient
	contractAddr common.Address
	contractABI  abi.ABI

	// Known DEX factories on Avalanche
	factories []DEXFactory

	// Discovered pools (not yet registered)
	discovered   map[common.Address]DiscoveredPool
	discoveredMu sync.Mutex

	// Already registered pools (in contract)
	registered   map[common.Address]bool
	registeredMu sync.RWMutex

	// Rate limiting for RPC calls
	limiter *rate.Limiter

	// Config
	maxPoolsToRegister int
	batchSize          int

	// Wallet for signing txs
	wallet  *evm.Wallet
	chainID *big.Int

	// Decimals cache
	decimalsCache   map[common.Address]uint8
	decimalsCacheMu sync.RWMutex

	// Pool → factory name mapping (ALL pools, including already-registered).
	// Used by GetPoolDEXName() to resolve specific DEX names for cross-DEX pair detection.
	poolToFactory   map[common.Address]string
	poolToFactoryMu sync.RWMutex

	// Honeypot check callback — returns true if token is honeypot (should be skipped).
	// Set via SetHoneypotChecker. If nil, no filtering is done.
	// Protected by honeypotCheckerMu to avoid data race on function pointer.
	honeypotChecker   func(chain, token string) bool
	honeypotCheckerMu sync.RWMutex

	// Last sync duration tracking (atomic for concurrent read/write safety — )
	lastSyncDuration atomic.Int64 // stores time.Duration as int64 nanoseconds

	// After initial registration completes, no new pools are written to the contract.
	// This prevents TX nonce conflicts and gas spending that would interfere with trading.
	initialSyncDone atomic.Bool

	// Factory ABI cache (parsed once)
	v2FactoryABI      abi.ABI
	v3FactoryABI      abi.ABI
	solidlyFactoryABI abi.ABI // Solidly/Pharaoh: allPoolsLength/allPools
	lbFactoryABI      abi.ABI // Trader Joe Liquidity Book
	v2PairABI         abi.ABI
	lbPairABI         abi.ABI
	erc20ABI          abi.ABI
	getReservesABI    abi.ABI
}

// Avalanche C-Chain base tokens used for pool filtering.
// Includes all tokens available for flash loans via Balancer V2 (0% fee) and Aave V3 (0.05%).
// Only pools containing at least one of these are worth registering.
var avalancheBaseTokens = []common.Address{
	// Balancer V2 core tokens (0% flash loan fee)
	common.HexToAddress("0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7"), // WAVAX
	common.HexToAddress("0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E"), // USDC (native)
	common.HexToAddress("0x9702230A8Ea53601f5cD2dc00fDBc13d4dF4A8c7"), // USDT (native)
	common.HexToAddress("0xA7D7079b0FEaD91F3e65f86E8915Cb59c1a4C664"), // USDC.e (bridged)
	common.HexToAddress("0xc7198437980c041c805A1EDcbA50c1Ce5db95118"), // USDT.e (bridged)
	common.HexToAddress("0x49D5c2BdFfac6CE2BFdB6640F4F80f226bc10bAB"), // WETH.e
	common.HexToAddress("0x50b7545627a5162F82A992c33b87aDc75187B218"), // WBTC.e
	common.HexToAddress("0xd586E7F844cEa2F87f50152665BCbc2C279D8d70"), // DAI.e
	common.HexToAddress("0x2b2C81e08f1Af8835a78Bb2A90AE924ACE0eA4bE"), // sAVAX
	common.HexToAddress("0x152b9d0FdC40C096DE345fB23cB0BE50E2D82ac3"), // BTC.b
	common.HexToAddress("0x6e84a6216eA6dACC71eE8E6b0a5B7322EEbC0fDd"), // JOE
	// Aave V3 reserves (0.05% flash loan fee)
	common.HexToAddress("0x5947BB275c521040051D82396192181b413227A3"), // LINK.e
	common.HexToAddress("0x63a72806098Bd3D9520cC43356dD78afe5D386D9"), // AAVE.e
	common.HexToAddress("0xd24C2Ad096400B6FBcd2ad8B24E7acBc21A1da64"), // FRAX
	common.HexToAddress("0x5c49b268c9841AFF1Cc3B0a418ff5c3442ee3F3b"), // MAI (miMATIC)
	common.HexToAddress("0x152b9d0FdC40C096757F570A51E494bd4b943E50"), // BTC.b (Aave)
	common.HexToAddress("0x00000000eFE302BEAA2b3e6e1b18d08D69a9012a"), // GHO
	common.HexToAddress("0xFc421ad3c883Bf9e7c4f42de845c4e4405799E73"), // ggAVAX
	common.HexToAddress("0xc891EB4CbdEFf6e073e859e987815Ed1505c2ACD"), // EUR.e
	common.HexToAddress("0x5d3a1Ff2b6BAb83b63cd9AD0787074081a52ef34"), // USDe
	common.HexToAddress("0x211Cc4DD073734dA055fbf44a2b4667d5E5fE5d2"), // sUSDe
	common.HexToAddress("0x7BfD4Ca2a6CF3a3FDDd645D10B323031afE47ff0"), // AUSD
	common.HexToAddress("0xed88639a91a4466CF937051d730EF66440e581CD"), // LUSD
	common.HexToAddress("0x2F6F07CDcf3588944Bf4C42aC74ff24bF56e7590"), // STG
	common.HexToAddress("0x8729438EB15e2C8B576fCc6AeCdA6A148776C0F5"), // QI (BENQI) —
	common.HexToAddress("0x421107b060a54513da063ca47d06ad43fd9e83bd"), // COQ
	common.HexToAddress("0xd402427e513ad925d7ce45be603ef60722f129ef"), // SHRAP
	common.HexToAddress("0xFE6B19286851da0BCedC41ad8e10f6f045ae5337"), // SOL (Portal)
	common.HexToAddress("0xd501281565bf7789224523144Fe5D98e8B28f267"), // 1INCH.e
	common.HexToAddress("0x98443B96EA4b0858FDF3219Cd13e98C7A4690588"), // BAT.e
	common.HexToAddress("0x19860CCB0A68fd4213aB9D8266F7bBf05A8dDe98"), // BUSD.e
	common.HexToAddress("0xc3048E19E76CB9a3Aa9d77D8C03c29Fc906e2437"), // COMP.e
	common.HexToAddress("0x249848BeCA43aC405b8102Ec90Dd5F22CA513c06"), // CRV.e
	common.HexToAddress("0x8a0cAc13c7da965a312f08ea4229c37869e85cB9"), // GRT.e
	common.HexToAddress("0x88128d5119ECA09615381831F0203913044376C6"), // MKR.e
	common.HexToAddress("0x54bd19b6FAd6DC0437A674998a59D441805f1171"), // SNX.e
	common.HexToAddress("0x376232309c40518C6AF3770882f7D51227BCBC18"), // SUSHI.e
	common.HexToAddress("0x29072D78Aca7DCdb2897ee06341b27728795Eb35"), // YFI.e
	common.HexToAddress("0x595A7967f0373FB27548385837ad7FD82f777B9d"), // ZRX.e
	common.HexToAddress("0x9C4A94011003b9df994830eF5364d9baCC544B61"), // BUSD (Native)
}

// Additional common tokens for V3 pair enumeration on Avalanche.
// Extended beyond the original 19 to capture more V3 pool combinations.
// Includes all base tokens, DeFi governance tokens, and liquid staking derivatives.
var avalancheCommonTokens = []common.Address{
	// Core stablecoins & native
	common.HexToAddress("0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7"), // WAVAX
	common.HexToAddress("0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E"), // USDC (native)
	common.HexToAddress("0x9702230A8Ea53601f5cD2dc00fDBc13d4dF4A8c7"), // USDT (native)
	common.HexToAddress("0xA7D7079b0FEaD91F3e65f86E8915Cb59c1a4C664"), // USDC.e (bridged)
	common.HexToAddress("0xc7198437980c041c805A1EDcbA50c1Ce5db95118"), // USDT.e (bridged)
	common.HexToAddress("0xd586E7F844cEa2F87f50152665BCbc2C279D8d70"), // DAI.e

	// Major bridged assets
	common.HexToAddress("0x49D5c2BdFfac6CE2BFdB6640F4F80f226bc10bAB"), // WETH.e
	common.HexToAddress("0x50b7545627a5162F82A992c33b87aDc75187B218"), // WBTC.e
	common.HexToAddress("0x152b9d0FdC40C096DE345fB23cB0BE50E2D82ac3"), // BTC.b
	common.HexToAddress("0x5947BB275c521040051D82396192181b413227A3"), // LINK.e
	common.HexToAddress("0x63a72806098Bd3D9520cC43356dD78afe5D386D9"), // AAVE.e

	// Liquid staking derivatives
	common.HexToAddress("0x2b2C81e08f1Af8835a78Bb2A90AE924ACE0eA4bE"), // sAVAX (Benqi staked AVAX)
	common.HexToAddress("0xFc421ad3c883Bf9e7c4f42de845c4e4405799E73"), // ggAVAX (GoGoPool)

	// DeFi governance tokens
	common.HexToAddress("0x6e84a6216eA6dACC71eE8E6b0a5B7322EEbC0fDd"), // JOE (TraderJoe)
	common.HexToAddress("0x8729438EB15e2C8B576fCc6AeCdA6A148776C0F5"), // QI (BENQI)
	common.HexToAddress("0x60781C2586D68229fde47564546784ab3fACA982"), // PNG (Pangolin)
	common.HexToAddress("0x59414b3089ce2AF0010e7523Dea7E2b35d776ec7"), // YAK (Yield Yak)

	// Stablecoins & algorithmic stables
	common.HexToAddress("0x130966628846BFd36ff31a822705796e8cb8C18D"), // MIM (Magic Internet Money)
	common.HexToAddress("0xd24C2Ad096400B6FBcd2ad8B24E7acBc21A1da64"), // FRAX
	common.HexToAddress("0x5c49b268c9841AFF1Cc3B0a418ff5c3442ee3F3b"), // MAI (miMATIC)
	common.HexToAddress("0x5d3a1Ff2b6BAb83b63cd9AD0787074081a52ef34"), // USDe
	common.HexToAddress("0x211Cc4DD073734dA055fbf44a2b4667d5E5fE5d2"), // sUSDe
	common.HexToAddress("0x7BfD4Ca2a6CF3a3FDDd645D10B323031afE47ff0"), // AUSD
	common.HexToAddress("0x00000000eFE302BEAA2b3e6e1b18d08D69a9012a"), // GHO (Aave)
	common.HexToAddress("0xc891EB4CbdEFf6e073e859e987815Ed1505c2ACD"), // EUR.e

	// Other ecosystem tokens with significant V3 liquidity
	common.HexToAddress("0xCE1bFFBD5374Dac86a2893119683F4911a2F7814"), // SPELL (Abracadabra)
	common.HexToAddress("0xc38f41A296A4493Ff429F1238e030924A1542e50"), // SNOB (Snowball)

	// Additional ecosystem tokens for broader V3 discovery
	common.HexToAddress("0xec3492a2508DDa4De0694C084E0e076e10498e75"), // AVAI (Orca stablecoin)
	common.HexToAddress("0x264c1383EA520f73dd837F915ef3a732e204a493"), // BIN (TraderJoe bin token)
	common.HexToAddress("0x214DB107654fF987AD859F34125307783fC8e387"), // FXS (Frax Share)
	common.HexToAddress("0x1C20E891Bab6b1727d14Da358FAe2984Ed9B59EB"), // TUSD
	common.HexToAddress("0xe896CDeaAC9615145c0cA09C8Cd5C25bced6384c"), // PTP (Platypus)
	common.HexToAddress("0x22d4002028f537599bE9f666d1c4Fa138522f9c8"), // PTP (Platypus V2)
	common.HexToAddress("0x57319d41F71E81F3c65F2a47CA4e001EbAFd4F33"), // XJoe (staked JOE)
	common.HexToAddress("0x47EB6F7525C1aA999FBC9ee92715F5231eB1241D"), // GMX
	common.HexToAddress("0x62edc0692BD897D2295872a9FFCac5425011c661"), // GMX (old)
	common.HexToAddress("0xb279f8DD152B99Ec1D84A489D32c35bC0C7F5674"), // STEAK (SteakHut)
	common.HexToAddress("0x111111111111ed1D73f860F57b2798b683f2d325"), // YUSD (YetiFinance)
	common.HexToAddress("0x77777777777d4554c39223C354A05825b2E8Faa3"), // YETI (YetiFinance)
	common.HexToAddress("0xed88639a91a4466CF937051d730EF66440e581CD"), // LUSD
	common.HexToAddress("0x2F6F07CDcf3588944Bf4C42aC74ff24bF56e7590"), // STG
	common.HexToAddress("0x421107b060a54513da063ca47d06ad43fd9e83bd"), // COQ
	common.HexToAddress("0xd402427e513ad925d7ce45be603ef60722f129ef"), // SHRAP
	common.HexToAddress("0xFE6B19286851da0BCedC41ad8e10f6f045ae5337"), // SOL (Portal)
	common.HexToAddress("0xB09FE1613fE03E7361319d2a43eDc17422f36B09"), // BOG (Bogged)
	common.HexToAddress("0x4Bfc90322dD638F81F034517359BD447f8E0235a"), // NCASH (Netcoincapital)
	common.HexToAddress("0xd1c3f94DE7e5B45fa4eDBBA472491a9f4B166FC4"), // XAVA (Avalaunch)
	common.HexToAddress("0x346A59146b9b4a77100D369a3d18E8007A9F46a6"), // AVAI (Stablevault)
	common.HexToAddress("0xf693248F96Fe03422FEa95aC0aFbBBc4a8FdD172"), // TUS (Treasure Under Sea)
	common.HexToAddress("0xA32608e873F9DdEF944B24798db69d80Bbb4d1ed"), // CRA (Crabada)
	common.HexToAddress("0x8F47416CaE600bccF9530E9F3aeaA06bdD1Caa79"), // THOR (THORSwap)
	common.HexToAddress("0x1f1E7c893855525b303f99bDF5c3c05Be09ca251"), // SYN (Synapse)
	common.HexToAddress("0xaBC9547B534519fF73921b1FBA6E672b5f58D083"), // wMEMO (Wonderland)
	common.HexToAddress("0x0da67235dD5787D67955420C84ca1cEcd4E5Bb3b"), // wMEMO (old)
	common.HexToAddress("0x321E7092a180BB43555132ec53AaA65a5bF84251"), // gOHM (Olympus)
	common.HexToAddress("0xCDEB1dB923a64EBe8f90fF1c09AF7d30b94BC0C0"), // COQ (Coq Inu)
	common.HexToAddress("0x420FcA0121DC28039145E4d0abF589bd8e23a955"), // COQINU
	common.HexToAddress("0x6121191018BAf067c6Dc6B18D42329447a164F05"), // PEFI (Penguin Finance)
	common.HexToAddress("0xd501281565bf7789224523144Fe5D98e8B28f267"), // 1INCH.e
	common.HexToAddress("0x98443B96EA4b0858FDF3219Cd13e98C7A4690588"), // BAT.e
	common.HexToAddress("0x19860CCB0A68fd4213aB9D8266F7bBf05A8dDe98"), // BUSD.e
	common.HexToAddress("0xc3048E19E76CB9a3Aa9d77D8C03c29Fc906e2437"), // COMP.e
	common.HexToAddress("0x249848BeCA43aC405b8102Ec90Dd5F22CA513c06"), // CRV.e
	common.HexToAddress("0x8a0cAc13c7da965a312f08ea4229c37869e85cB9"), // GRT.e
	common.HexToAddress("0x88128d5119ECA09615381831F0203913044376C6"), // MKR.e
	common.HexToAddress("0x54bd19b6FAd6DC0437A674998a59D441805f1171"), // SNX.e
	common.HexToAddress("0x376232309c40518C6AF3770882f7D51227BCBC18"), // SUSHI.e
	common.HexToAddress("0x29072D78Aca7DCdb2897ee06341b27728795Eb35"), // YFI.e
	common.HexToAddress("0x595A7967f0373FB27548385837ad7FD82f777B9d"), // ZRX.e
	common.HexToAddress("0x9C4A94011003b9df994830eF5364d9baCC544B61"), // BUSD (Native)
}

// maxAvalancheTotalRegistered — no hard cap; register all flash-loan-eligible pools.
// Contract storage on Avalanche is cheap. The only limit is gas for registration TXs
// which at 0.1 gwei costs ~1 AVAX for 57K pools.
const maxAvalancheTotalRegistered = 500_000

// knownAvalancheDecimals maps well-known Avalanche token addresses to their decimals.
var knownAvalancheDecimals = map[common.Address]uint8{
	common.HexToAddress("0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7"): 18, // WAVAX
	common.HexToAddress("0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E"): 6,  // USDC
	common.HexToAddress("0x9702230A8Ea53601f5cD2dc00fDBc13d4dF4A8c7"): 6,  // USDT
	common.HexToAddress("0xA7D7079b0FEaD91F3e65f86E8915Cb59c1a4C664"): 6,  // USDC.e
	common.HexToAddress("0xc7198437980c041c805A1EDcbA50c1Ce5db95118"): 6,  // USDT.e
	common.HexToAddress("0x49D5c2BdFfac6CE2BFdB6640F4F80f226bc10bAB"): 18, // WETH.e
	common.HexToAddress("0x50b7545627a5162F82A992c33b87aDc75187B218"): 8,  // WBTC.e
	common.HexToAddress("0xd586E7F844cEa2F87f50152665BCbc2C279D8d70"): 18, // DAI.e
	common.HexToAddress("0x6e84a6216eA6dACC71eE8E6b0a5B7322EEbC0fDd"): 18, // JOE
	common.HexToAddress("0x63a72806098Bd3D9520cC43356dD78afe5D386D9"): 18, // AAVE
	common.HexToAddress("0x152b9d0FdC40C096DE345fB23cB0BE50E2D82ac3"): 8,  // BTC.b
	common.HexToAddress("0x2b2C81e08f1Af8835a78Bb2A90AE924ACE0eA4bE"): 18, // sAVAX
}

// Avalanche Token Config (JSON-based, mirrors BSC pattern)

// avalancheTokenEntry represents a single token in the JSON config.
type avalancheTokenEntry struct {
	Address  string `json:"address"`
	Symbol   string `json:"symbol"`
	Decimals uint8  `json:"decimals"`
}

// avalancheTokenTier represents a tier of tokens.
type avalancheTokenTier struct {
	Description string                `json:"description"`
	Tokens      []avalancheTokenEntry `json:"tokens"`
}

// avalancheTokenConfig is the top-level JSON structure.
type avalancheTokenConfig struct {
	Description string                        `json:"description"`
	Tiers       map[string]avalancheTokenTier `json:"tiers"`
}

// avalancheLoadedTokens holds tokens loaded from JSON, organized by tier.
// Populated once by loadAvalancheTokens(). Falls back to hardcoded avalancheCommonTokens.
type avalancheLoadedTokens struct {
	tier1 []common.Address // core: always, no honeypot check
	tier2 []common.Address // high-tvl: always, no honeypot check
	tier3 []common.Address // mid-cap: honeypot check required
	all   []common.Address // tier1 + tier2 + tier3 combined
	// decimals map for fast lookup (avoids on-chain decimals() calls)
	decimals map[common.Address]uint8
}

// loadAvalancheTokens loads the token list from configs/avalanche_tokens.json.
// Returns nil on failure (caller should use hardcoded fallback).
func loadAvalancheTokens(configPath string) *avalancheLoadedTokens {
	data, err := os.ReadFile(configPath)
	if err != nil {
		logger.Warn("[Avalanche] Failed to read token config, using hardcoded fallback",
			logger.String("path", configPath),
			logger.Err(err),
		)
		return nil
	}

	var cfg avalancheTokenConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		logger.Warn("[Avalanche] Failed to parse token config, using hardcoded fallback",
			logger.String("path", configPath),
			logger.Err(err),
		)
		return nil
	}

	result := &avalancheLoadedTokens{
		decimals: make(map[common.Address]uint8, 128),
	}

	parseTier := func(tierName string) []common.Address {
		tier, ok := cfg.Tiers[tierName]
		if !ok {
			return nil
		}
		addrs := make([]common.Address, 0, len(tier.Tokens))
		for _, t := range tier.Tokens {
			addr := common.HexToAddress(t.Address)
			addrs = append(addrs, addr)
			if t.Decimals > 0 {
				result.decimals[addr] = t.Decimals
			}
		}
		return addrs
	}

	result.tier1 = parseTier("tier1")
	result.tier2 = parseTier("tier2")
	result.tier3 = parseTier("tier3")

	// Build combined list
	result.all = make([]common.Address, 0, len(result.tier1)+len(result.tier2)+len(result.tier3))
	result.all = append(result.all, result.tier1...)
	result.all = append(result.all, result.tier2...)
	result.all = append(result.all, result.tier3...)

	// Deduplicate
	seen := make(map[common.Address]struct{}, len(result.all))
	deduped := make([]common.Address, 0, len(result.all))
	for _, a := range result.all {
		if _, dup := seen[a]; !dup {
			seen[a] = struct{}{}
			deduped = append(deduped, a)
		}
	}
	result.all = deduped

	logger.Info("[Avalanche] Loaded token list from config",
		logger.String("path", configPath),
		logger.Int("tier1", len(result.tier1)),
		logger.Int("tier2", len(result.tier2)),
		logger.Int("tier3", len(result.tier3)),
		logger.Int("total", len(result.all)),
	)

	return result
}

// resolveAvalancheTokenConfigPath tries multiple paths to find the config file.
func resolveAvalancheTokenConfigPath() string {
	candidates := []string{
		"configs/avalanche_tokens.json",
		filepath.Join("..", "configs", "avalanche_tokens.json"),
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return candidates[0] // fallback to first
}

// AvalanchePoolSyncStats holds statistics for pool synchronization.
type AvalanchePoolSyncStats struct {
	TotalDiscovered int
	TotalRegistered int
	ByFactory       map[string]int
	LastSyncTime    time.Time
	SyncDuration    time.Duration
}

// NewAvalanchePoolSyncer creates a new AvalanchePoolSyncer with Avalanche DEX factories.
func NewAvalanchePoolSyncer(
	evmClient *evm.EVMClient,
	contractAddr common.Address,
	wallet *evm.Wallet,
	chainID *big.Int,
) (*AvalanchePoolSyncer, error) {
	// Parse the FlashBot contract ABI
	contractABI, err := abi.JSON(strings.NewReader(ArbitrumFlashBotABI))
	if err != nil {
		return nil, fmt.Errorf("parse FlashBot contract ABI for Avalanche: %w", err)
	}

	// Parse factory ABIs (reuse JSON constants from arbitrum_pool_sync.go)
	v2Fabi, err := abi.JSON(strings.NewReader(v2FactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse V2 factory ABI for Avalanche: %w", err)
	}
	v3Fabi, err := abi.JSON(strings.NewReader(v3FactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse V3 factory ABI for Avalanche: %w", err)
	}
	lbFabi, err := abi.JSON(strings.NewReader(lbFactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse LB factory ABI for Avalanche: %w", err)
	}
	solidlyFabi, err := abi.JSON(strings.NewReader(solidlyFactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse Solidly factory ABI for Avalanche: %w", err)
	}
	v2Pabi, err := abi.JSON(strings.NewReader(v2PairABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse V2 pair ABI for Avalanche: %w", err)
	}
	lbPabi, err := abi.JSON(strings.NewReader(lbPairABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse LB pair ABI for Avalanche: %w", err)
	}
	erc20Abi, err := abi.JSON(strings.NewReader(erc20ABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse ERC20 ABI for Avalanche: %w", err)
	}

	// ABI for querying V2 pair reserves during liquidity-based discovery
	const getReservesABIJSON = `[{"inputs":[],"name":"getReserves","outputs":[{"type":"uint112"},{"type":"uint112"},{"type":"uint32"}],"stateMutability":"view","type":"function"}]`
	reservesAbi, err := abi.JSON(strings.NewReader(getReservesABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse getReserves ABI for Avalanche: %w", err)
	}

	s := &AvalanchePoolSyncer{
		evmClient:    evmClient,
		contractAddr: contractAddr,
		contractABI:  contractABI,
		wallet:       wallet,
		chainID:      chainID,

		discovered:    make(map[common.Address]DiscoveredPool),
		registered:    make(map[common.Address]bool),
		poolToFactory: make(map[common.Address]string, 65536),
		decimalsCache: make(map[common.Address]uint8),

		limiter:            rate.NewLimiter(rate.Limit(20), 3), // 20 req/sec, burst 3
		maxPoolsToRegister: 200_000,
		batchSize:          50,

		v2FactoryABI:      v2Fabi,
		v3FactoryABI:      v3Fabi,
		solidlyFactoryABI: solidlyFabi,
		lbFactoryABI:      lbFabi,
		v2PairABI:         v2Pabi,
		lbPairABI:         lbPabi,
		erc20ABI:          erc20Abi,
		getReservesABI:    reservesAbi,
	}

	// Avalanche DEX factories (verified addresses from chain_registry + official deployments)
	s.factories = []DEXFactory{
		// V2-compatible DEXes (PoolType=0)
		{Name: "traderjoe_v2_avax", Address: common.HexToAddress("0x9Ad6C38BE94206cA50bb0d90783181662f0Cfa10"), PoolType: 0, Fee: 30},
		{Name: "pangolin", Address: common.HexToAddress("0xefa94DE7a4656D787667C749f7E1223D71E9FD88"), PoolType: 0, Fee: 30},
		{Name: "sushiswap_avax", Address: common.HexToAddress("0xc35DADB65012eC5796536bD9864eD8773aBc74C4"), PoolType: 0, Fee: 30},
		{Name: "uniswap_v2_avax", Address: common.HexToAddress("0x9e5A52f57b3038F1B8EeE45F28b3C1967e22799C"), PoolType: 0, Fee: 30},

		// V3-compatible DEXes (PoolType=1, IsV3=true)
		// Each V3 factory has a corresponding quoter in v3FactoryToQuoter map (avalanche_onchain.go)
		{Name: "uniswap_v3_avax", Address: common.HexToAddress("0x740b1c1de25031C31FF4fC9A62f554A55cdC1baD"), PoolType: 1, IsV3: true, FeeTiers: []uint32{100, 500, 3000, 10000}},
		{Name: "pancakeswap_v3_avax", Address: common.HexToAddress("0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865"), PoolType: 1, IsV3: true, FeeTiers: []uint32{100, 500, 2500, 10000}},
		{Name: "sushiswap_v3_avax", Address: common.HexToAddress("0x3e603C14aF37EBdaD31709C4f848Fc6aD5BEc715"), PoolType: 1, IsV3: true, FeeTiers: []uint32{100, 500, 3000, 10000}},

		// KyberSwap Elastic (V3-compatible, PoolType=1)
		{Name: "kyberswap_elastic_avax", Address: common.HexToAddress("0xC7a590291e07B9fe9E64b86c58fD8fC764308C4A"), PoolType: 1, IsV3: true, FeeTiers: []uint32{8, 10, 40, 300, 1000}},

		// Solidly fork (PoolType=2) — uses allPoolsLength/allPools
		{Name: "pharaoh_avax", Address: common.HexToAddress("0xAAA16c016BF556fcD620328f0759252E29b1AB57"), PoolType: 2, Fee: 30},

		// Trader Joe Liquidity Book factories (PoolType=4)
		// Multi-bin simulation is implemented in simLBSwap(); single-bin fallback uses calcLBFeeBps().
		// V2.2 is the latest and most active; V2.0/V2.1 still hold legacy pools with liquidity.
		{Name: "traderjoe_lb_v22_avax", Address: common.HexToAddress("0xb43120c4745967fa9b93E79C149E66B0f2D6Fe0c"), PoolType: 4, Fee: 0},
		{Name: "traderjoe_lb_v21_avax", Address: common.HexToAddress("0x8e42f2F4101563bF679975178e880FD87d3eFd4e"), PoolType: 4, Fee: 0},
		{Name: "traderjoe_lb_v20_avax", Address: common.HexToAddress("0x6E77932A92582f504FF6c4BdbCef7Da6c198aEEf"), PoolType: 4, Fee: 0},
	}

	return s, nil
}

// SyncPools is the main synchronization function for Avalanche pools.
// It loads existing registrations, discovers new pools, filters, and registers them.
// Factories are discovered in parallel using goroutines; individual discovery methods
// use Multicall3 batching to minimize RPC round-trips.
func (s *AvalanchePoolSyncer) SyncPools(ctx context.Context) error {
	startTime := time.Now()

	// Upgrade rate limiter for local/IPC nodes (no external rate limit needed).
	if s.evmClient.HasLocalNode() {
		s.limiter = rate.NewLimiter(rate.Inf, 0)
		logger.Info("Avalanche: local node detected, rate limiter disabled")
	}

	logger.Info("Avalanche pool sync started",
		logger.String("contract", s.contractAddr.Hex()),
		logger.Int("factories", len(s.factories)),
	)

	// Step 1: Load already-registered pools from contract
	existingPools, err := s.loadRegisteredPools(ctx)
	if err != nil {
		logger.Warn("Failed to load registered pools from Avalanche contract, starting fresh",
			logger.Err(err),
		)
	} else {
		s.registeredMu.Lock()
		for _, p := range existingPools {
			s.registered[p.Pool] = true
		}
		s.registeredMu.Unlock()

		// Populate poolToFactory for registered pools loaded from contract.
		// Without this, GetPoolDEXName() returns "" for all registered pools until factory
		// discovery runs (step 2). Provide a generic type-based name as a fallback;
		// factory discovery will overwrite with specific names (e.g., "pangolin", "traderjoe_v2_avax").
		s.poolToFactoryMu.Lock()
		populatedCount := 0
		for _, p := range existingPools {
			if _, exists := s.poolToFactory[p.Pool]; !exists {
				s.poolToFactory[p.Pool] = poolTypeToGenericName(p.PoolType)
				populatedCount++
			}
		}
		s.poolToFactoryMu.Unlock()

		logger.Info("Loaded registered pools from Avalanche contract",
			logger.Int("count", len(existingPools)),
			logger.Int("factory_mapped", populatedCount),
		)
	}

	s.registeredMu.RLock()
	currentRegistered := len(s.registered)
	s.registeredMu.RUnlock()

	if currentRegistered >= maxAvalancheTotalRegistered {
		logger.Warn("Avalanche: maximum registered pools reached, skipping discovery",
			logger.Int("registered", currentRegistered),
			logger.Int("max", maxAvalancheTotalRegistered),
		)
		return nil
	}

	// Step 2: Load expanded token config from JSON (with hardcoded fallback)
	configPath := resolveAvalancheTokenConfigPath()
	loadedTokens := loadAvalancheTokens(configPath)
	if loadedTokens != nil {
		// Seed decimals cache from JSON to avoid on-chain calls
		s.decimalsCacheMu.Lock()
		for addr, dec := range loadedTokens.decimals {
			s.decimalsCache[addr] = dec
		}
		s.decimalsCacheMu.Unlock()
	}

	// Step 3: Discover pools from all factories in parallel
	type factoryResult struct {
		pools []DiscoveredPool
		name  string
		err   error
	}

	results := make(chan factoryResult, len(s.factories))
	var wg sync.WaitGroup

	for _, factory := range s.factories {
		wg.Add(1)
		go func(f DEXFactory) {
			defer wg.Done()
			var pools []DiscoveredPool
			var discErr error

			switch {
			case f.PoolType == 4:
				pools, discErr = s.discoverLBPoolsExpanded(ctx, f, loadedTokens)
			case f.IsV3:
				if limits.Get().Scanner.Discovery.SkipV3Pools {
					logger.Info("Skipping V3 factory (skip_v3_pools=true)",
						logger.String("factory", f.Name))
					return
				}
				pools, discErr = s.discoverV3PoolsExpanded(ctx, f, loadedTokens)
			case f.PoolType == 0:
				pools, discErr = s.discoverV2Pools(ctx, f)
			case f.PoolType == 2:
				// Solidly/Pharaoh: uses allPoolsLength/allPools instead of allPairsLength/allPairs
				pools, discErr = s.discoverSolidlyPools(ctx, f)
			default:
				logger.Warn("Avalanche: unknown factory type, skipping",
					logger.String("factory", f.Name),
					logger.Int("pool_type", int(f.PoolType)),
				)
				return
			}
			results <- factoryResult{pools: pools, name: f.Name, err: discErr}
		}(factory)
	}

	go func() { wg.Wait(); close(results) }()

	// Collect results from all factories
	totalDiscovered := 0
	for res := range results {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if res.err != nil {
			logger.Warn("Avalanche: factory discovery failed, continuing with others",
				logger.String("factory", res.name),
				logger.Err(res.err),
			)
			continue
		}

		// Record factory name for ALL pools (including already-registered).
		// This is critical for cross-DEX pair detection — without it,
		// all V2 pools get the generic "uniswap_v2" name and different DEXes
		// (Pangolin, SushiSwap, TraderJoe V1) look like the same DEX.
		s.poolToFactoryMu.Lock()
		for _, p := range res.pools {
			s.poolToFactory[p.Pool] = p.Factory
		}
		s.poolToFactoryMu.Unlock()

		// Add discovered pools to registration queue (deduplicate, skip registered)
		added := 0
		s.discoveredMu.Lock()
		s.registeredMu.RLock()
		for _, p := range res.pools {
			if s.registered[p.Pool] {
				continue
			}
			if _, exists := s.discovered[p.Pool]; exists {
				continue
			}
			s.discovered[p.Pool] = p
			added++
		}
		s.registeredMu.RUnlock()
		s.discoveredMu.Unlock()

		totalDiscovered += added
		logger.Info("Avalanche: discovered pools from factory",
			logger.String("factory", res.name),
			logger.Int("found", len(res.pools)),
			logger.Int("new", added),
			logger.Int("factory_mapped", len(res.pools)),
		)
	}

	s.poolToFactoryMu.RLock()
	factoryMapped := len(s.poolToFactory)
	s.poolToFactoryMu.RUnlock()

	logger.Info("Avalanche pool discovery complete",
		logger.Int("total_discovered", totalDiscovered),
		logger.Int("factory_mapped_pools", factoryMapped),
		logger.String("duration", time.Since(startTime).String()),
	)

	// Step 3: Filter and register
	s.discoveredMu.Lock()
	toRegister := make([]DiscoveredPool, 0, len(s.discovered))
	for _, p := range s.discovered {
		if len(toRegister) >= s.maxPoolsToRegister {
			break
		}
		toRegister = append(toRegister, p)
	}
	s.discoveredMu.Unlock()

	if len(toRegister) == 0 {
		logger.Info("Avalanche: no new pools to register")
		return nil
	}

	// Atomically check capacity AND reserve slots under a single write lock.
	// The previous had a TOCTOU race: RLock → read count → RUnlock → register.
	// Between the unlock and registerPoolsWithFallback, another goroutine could pass the
	// same check and register, exceeding the maxAvalancheTotalRegistered limit.
	// Now we hold a write lock to read the count AND pre-mark pools as registered (reserved),
	// ensuring no concurrent goroutine can double-book capacity.
	s.registeredMu.Lock()
	freshRegistered := len(s.registered)
	remaining := maxAvalancheTotalRegistered - freshRegistered
	if remaining <= 0 {
		s.registeredMu.Unlock()
		logger.Warn("Avalanche: no remaining capacity after re-check",
			logger.Int("registered", freshRegistered),
			logger.Int("max", maxAvalancheTotalRegistered),
		)
		return nil
	}
	if len(toRegister) > remaining {
		toRegister = toRegister[:remaining]
	}
	// Pre-reserve slots: mark pools as registered so concurrent callers see reduced capacity.
	// If registerPoolsWithFallback fails for some pools, the verification step below
	// () will remove pools not confirmed on-chain.
	for _, p := range toRegister {
		s.registered[p.Pool] = true
	}
	s.registeredMu.Unlock()

	logger.Info("Avalanche: registering new pools in contract",
		logger.Int("count", len(toRegister)),
	)

	registered := s.registerPoolsWithFallback(ctx, toRegister)

	// Verify registration by re-loading pools from the contract.
	// Ensures pools were actually added on-chain (not just marked locally).
	if registered > 0 {
		verifyCtx, verifyCancel := context.WithTimeout(ctx, 15*time.Second)
		verifiedPools, verifyErr := s.loadRegisteredPools(verifyCtx)
		verifyCancel()
		if verifyErr != nil {
			logger.Warn("Avalanche: failed to verify pool registration",
				logger.Err(verifyErr),
			)
		} else {
			verifiedSet := make(map[common.Address]bool, len(verifiedPools))
			for _, p := range verifiedPools {
				verifiedSet[p.Pool] = true
			}
			// Remove from registered map any pools not confirmed on-chain
			s.registeredMu.Lock()
			removed := 0
			for addr := range s.registered {
				if !verifiedSet[addr] {
					delete(s.registered, addr)
					removed++
				}
			}
			s.registeredMu.Unlock()
			if removed > 0 {
				logger.Warn("Avalanche: removed locally-registered pools not found on-chain",
					logger.Int("removed", removed),
					logger.Int("verified_on_chain", len(verifiedPools)),
				)
			}
		}
	}

	// Remove successfully registered pools from discovered
	s.discoveredMu.Lock()
	s.registeredMu.RLock()
	for addr := range s.discovered {
		if s.registered[addr] {
			delete(s.discovered, addr)
		}
	}
	s.registeredMu.RUnlock()
	s.discoveredMu.Unlock()

	s.registeredMu.RLock()
	finalCount := len(s.registered)
	s.registeredMu.RUnlock()

	syncDur := time.Since(startTime)
	s.lastSyncDuration.Store(int64(syncDur))

	logger.Info("Avalanche pool sync complete",
		logger.Int("total_registered", finalCount),
		logger.Int("newly_registered", registered),
		logger.String("total_duration", syncDur.String()),
	)

	return nil
}

// GetAllPools returns all registered pools from the Avalanche contract.
func (s *AvalanchePoolSyncer) GetAllPools(ctx context.Context) ([]OnchainPoolInfo, error) {
	return s.loadRegisteredPools(ctx)
}

// poolTypeToGenericName maps a PoolType uint8 to a generic DEX type name.
// Used as a fallback when loading registered pools from the contract, where the
// specific factory name is unknown. Factory discovery will overwrite with specific names.
func poolTypeToGenericName(poolType uint8) string {
	switch poolType {
	case 0:
		return "uniswap_v2" // Generic V2 (could be Pangolin, SushiSwap, TraderJoe V1, etc.)
	case 1:
		return "uniswap_v3" // Generic V3 (could be Uniswap V3, PancakeSwap V3, SushiSwap V3, etc.)
	case 2:
		return "solidly" // Solidly fork (Pharaoh, etc.)
	case 3:
		return "algebra" // Algebra-type (Zyberswap, etc.)
	case 4:
		return "traderjoe_lb" // Trader Joe Liquidity Book
	case 5:
		return "balancer_v3" // Balancer V3
	default:
		return "unknown"
	}
}

// GetPoolDEXName returns the DEX factory name for a given pool address.
// First checks poolToFactory (covers ALL pools including registered), then discovered map.
// Returns "" if the pool was not found in either map.
func (s *AvalanchePoolSyncer) GetPoolDEXName(poolAddr common.Address) string {
	// Check poolToFactory first (includes ALL pools from factory discovery)
	s.poolToFactoryMu.RLock()
	if name, ok := s.poolToFactory[poolAddr]; ok {
		s.poolToFactoryMu.RUnlock()
		return name
	}
	s.poolToFactoryMu.RUnlock()

	// Fallback to discovered map (for pools found via event listening)
	s.discoveredMu.Lock()
	defer s.discoveredMu.Unlock()
	if dp, ok := s.discovered[poolAddr]; ok {
		return dp.Factory
	}
	return ""
}

// GetStats returns pool sync statistics.
func (s *AvalanchePoolSyncer) GetStats() AvalanchePoolSyncStats {
	s.registeredMu.RLock()
	regCount := len(s.registered)
	s.registeredMu.RUnlock()

	s.discoveredMu.Lock()
	discCount := len(s.discovered)

	byFactory := make(map[string]int)
	for _, p := range s.discovered {
		byFactory[p.Factory]++
	}
	s.discoveredMu.Unlock()

	return AvalanchePoolSyncStats{
		TotalDiscovered: discCount,
		TotalRegistered: regCount,
		ByFactory:       byFactory,
		LastSyncTime:    time.Now(),
		SyncDuration:    time.Duration(s.lastSyncDuration.Load()),
	}
}

// loadRegisteredPools queries the Avalanche contract for all existing pools.
func (s *AvalanchePoolSyncer) loadRegisteredPools(ctx context.Context) ([]OnchainPoolInfo, error) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return nil, fmt.Errorf("rate limit wait: %w", err)
	}

	countData, err := s.contractABI.Pack("getPoolCount")
	if err != nil {
		return nil, fmt.Errorf("pack getPoolCount: %w", err)
	}

	countOut, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &s.contractAddr,
		Data: countData,
	})
	if err != nil {
		return nil, fmt.Errorf("call getPoolCount: %w", err)
	}

	countResults, err := s.contractABI.Methods["getPoolCount"].Outputs.Unpack(countOut)
	if err != nil {
		return nil, fmt.Errorf("unpack getPoolCount: %w", err)
	}
	if len(countResults) == 0 {
		return nil, fmt.Errorf("getPoolCount returned empty result")
	}

	poolCountBig, ok := countResults[0].(*big.Int)
	if !ok {
		return nil, fmt.Errorf("getPoolCount result is not *big.Int")
	}

	poolCount := poolCountBig.Uint64()
	if poolCount == 0 {
		return nil, nil
	}

	logger.Info("Avalanche contract has registered pools",
		logger.Uint64("count", poolCount),
	)

	var allPools []OnchainPoolInfo
	batchSize := uint64(200)
	failedBatches := 0

	for offset := uint64(0); offset < poolCount; offset += batchSize {
		if ctx.Err() != nil {
			break
		}

		end := offset + batchSize
		if end > poolCount {
			end = poolCount
		}

		indices := make([]*big.Int, 0, end-offset)
		for i := offset; i < end; i++ {
			indices = append(indices, new(big.Int).SetUint64(i))
		}

		batchData, err := s.contractABI.Pack("getPoolBatch", indices)
		if err != nil {
			logger.Warn("Avalanche: failed to pack getPoolBatch, skipping batch",
				logger.Uint64("offset", offset),
				logger.Err(err),
			)
			failedBatches++
			continue
		}

		// Retry up to 3 times with exponential backoff
		var batchOut []byte
		var callErr error
		for attempt := 0; attempt < 3; attempt++ {
			if attempt > 0 {
				backoff := time.Duration(attempt*attempt) * 500 * time.Millisecond
				time.Sleep(backoff)
			}

			batchCtx, batchCancel := context.WithTimeout(ctx, 15*time.Second)
			if waitErr := s.limiter.Wait(batchCtx); waitErr != nil {
				batchCancel()
				callErr = waitErr
				continue
			}

			batchOut, callErr = s.evmClient.CallContract(batchCtx, ethereum.CallMsg{
				To:   &s.contractAddr,
				Data: batchData,
			})
			batchCancel()
			if callErr == nil {
				break
			}
		}
		if callErr != nil {
			logger.Warn("Avalanche: getPoolBatch failed after retries, skipping batch",
				logger.Uint64("offset", offset),
				logger.Err(callErr),
			)
			failedBatches++
			continue
		}

		batchResults, err := s.contractABI.Methods["getPoolBatch"].Outputs.Unpack(batchOut)
		if err != nil {
			logger.Warn("Avalanche: failed to unpack getPoolBatch, skipping batch",
				logger.Uint64("offset", offset),
				logger.Err(err),
			)
			failedBatches++
			continue
		}

		if len(batchResults) == 0 {
			continue
		}

		poolInfos, err := s.decodePoolInfoArray(batchResults[0], offset)
		if err != nil {
			logger.Warn("Avalanche: failed to decode pool batch, skipping",
				logger.Uint64("offset", offset),
				logger.Err(err),
			)
			failedBatches++
			continue
		}

		allPools = append(allPools, poolInfos...)

		// Progress logging every 50 batches
		if (offset/batchSize)%50 == 0 && offset > 0 {
			logger.Info("Avalanche: loading registered pools progress",
				logger.Uint64("offset", offset),
				logger.Uint64("total", poolCount),
				logger.Int("loaded", len(allPools)),
				logger.Int("failed_batches", failedBatches),
			)
		}
	}

	if failedBatches > 0 {
		logger.Warn("Avalanche: some batches failed during pool load (partial load)",
			logger.Int("loaded", len(allPools)),
			logger.Uint64("total", poolCount),
			logger.Int("failed_batches", failedBatches),
		)
	}

	return allPools, nil
}

// decodePoolInfoArray decodes the ABI-returned pool info structs for Avalanche.
func (s *AvalanchePoolSyncer) decodePoolInfoArray(raw interface{}, startIndex uint64) ([]OnchainPoolInfo, error) {
	infos, ok := raw.([]struct {
		Pool      common.Address `json:"pool"`
		PoolType  uint8          `json:"poolType"`
		Token0    common.Address `json:"token0"`
		Token1    common.Address `json:"token1"`
		Decimals0 uint8          `json:"decimals0"`
		Decimals1 uint8          `json:"decimals1"`
		Fee       *big.Int       `json:"fee"`
		Active    bool           `json:"active"`
	})
	if !ok {
		return nil, fmt.Errorf("unexpected type for pool info array: %T", raw)
	}

	result := make([]OnchainPoolInfo, 0, len(infos))
	skippedJunk := 0
	for i, info := range infos {
		// Filter out scam/junk pools where token address equals pool address
		// or tokens are identical. These pools have fake reserves and cause reverts like
		// "Joe: TRANSFER_FAILED" because the "token" is actually a pool contract (not ERC20).
		zeroAddr := common.Address{}
		if info.Token0 == info.Pool || info.Token1 == info.Pool {
			skippedJunk++
			continue
		}
		if info.Token0 == info.Token1 {
			skippedJunk++
			continue
		}
		if info.Token0 == zeroAddr || info.Token1 == zeroAddr {
			skippedJunk++
			continue
		}
		if info.Pool == zeroAddr {
			skippedJunk++
			continue
		}

		fee := uint32(0)
		if info.Fee != nil {
			fee = uint32(info.Fee.Uint64())
		}

		// Undo double-conversion for V3/Algebra pool fees stored in contract.
		// Valid V3 fees: 100 (0.01%), 500 (0.05%), 2500 (0.25%), 3000 (0.3%), 10000 (1%).
		// Any fee above 10000 for V3/Algebra is stored multiplied by 100.
		if (info.PoolType == 1 || info.PoolType == 3) && fee > 10000 {
			fee = fee / 100
		}

		result = append(result, OnchainPoolInfo{
			Index:     startIndex + uint64(i),
			Pool:      info.Pool,
			PoolType:  info.PoolType,
			Token0:    info.Token0,
			Token1:    info.Token1,
			Decimals0: info.Decimals0,
			Decimals1: info.Decimals1,
			Fee:       fee,
			Active:    info.Active,
		})
	}

	if skippedJunk > 0 {
		logger.Warn("Avalanche: filtered junk pools (token==pool or token0==token1)",
			logger.Int("skipped", skippedJunk),
			logger.Uint64("batch_start", startIndex),
		)
	}

	return result, nil
}

// V2 Pool Discovery (Multicall3 batched)

// discoverV2Pools discovers pools from a V2 factory on Avalanche using Multicall3 batching.
// Phase 1: batch allPairs(i) to get pair addresses.
// Phase 2: batch token0() + token1() for all pair addresses.
// Phase 3: batch getReserves() for liquidity check on non-base-token pools.
// Phase 4: getTokenDecimals with cache.
func (s *AvalanchePoolSyncer) discoverV2Pools(ctx context.Context, factory DEXFactory) ([]DiscoveredPool, error) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return nil, fmt.Errorf("rate limit for %s allPairsLength: %w", factory.Name, err)
	}

	lengthData, err := s.v2FactoryABI.Pack("allPairsLength")
	if err != nil {
		return nil, fmt.Errorf("pack allPairsLength for %s: %w", factory.Name, err)
	}

	factoryAddr := factory.Address
	lengthOut, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &factoryAddr,
		Data: lengthData,
	})
	if err != nil {
		return nil, fmt.Errorf("call allPairsLength on %s: %w", factory.Name, err)
	}

	lengthResults, err := s.v2FactoryABI.Methods["allPairsLength"].Outputs.Unpack(lengthOut)
	if err != nil {
		return nil, fmt.Errorf("unpack allPairsLength for %s: %w", factory.Name, err)
	}
	if len(lengthResults) == 0 {
		return nil, nil
	}

	totalPairsBig, ok := lengthResults[0].(*big.Int)
	if !ok {
		return nil, fmt.Errorf("allPairsLength result is not *big.Int for %s", factory.Name)
	}

	totalPairs := totalPairsBig.Uint64()
	if totalPairs == 0 {
		return nil, nil
	}

	// Read V2 pair cap from limits.yaml (configurable). 0 = no limit (scan all).
	maxPairs := limits.Get().Scanner.Avalanche.V2MaxPairs
	if maxPairs > 0 && totalPairs > maxPairs {
		logger.Info("Avalanche: factory has more pairs than scan limit",
			logger.String("factory", factory.Name),
			logger.Uint64("total", totalPairs),
			logger.Uint64("scanning", maxPairs),
		)
		totalPairs = maxPairs
	}

	logger.Info("Avalanche: scanning V2 factory (multicall)",
		logger.String("factory", factory.Name),
		logger.Uint64("pairs_to_scan", totalPairs),
	)

	const mcBatchSize = 200

	// Phase 1: Batch allPairs(i) to get pair addresses
	allPairsCalls := make([]evm.Multicall3Call, 0, totalPairs)
	for i := uint64(0); i < totalPairs; i++ {
		data, packErr := s.v2FactoryABI.Pack("allPairs", new(big.Int).SetUint64(i))
		if packErr != nil {
			continue
		}
		allPairsCalls = append(allPairsCalls, evm.Multicall3Call{
			Target:       factory.Address,
			AllowFailure: true,
			CallData:     data,
		})
	}

	allPairsResults, err := evm.Multicall3Aggregate(ctx, s.evmClient, allPairsCalls, mcBatchSize)
	if err != nil {
		return nil, fmt.Errorf("multicall allPairs for %s: %w", factory.Name, err)
	}

	// Parse pair addresses from results
	var pairAddrs []common.Address
	for _, r := range allPairsResults {
		if !r.Success || len(r.ReturnData) < 32 {
			continue
		}
		results, unpackErr := s.v2FactoryABI.Methods["allPairs"].Outputs.Unpack(r.ReturnData)
		if unpackErr != nil || len(results) == 0 {
			continue
		}
		addr, addrOk := results[0].(common.Address)
		if !addrOk || addr == (common.Address{}) {
			continue
		}
		// Skip already registered pools early
		s.registeredMu.RLock()
		alreadyRegistered := s.registered[addr]
		s.registeredMu.RUnlock()
		if alreadyRegistered {
			continue
		}
		pairAddrs = append(pairAddrs, addr)
	}

	if len(pairAddrs) == 0 {
		return nil, nil
	}

	logger.Debug("Avalanche V2: fetched pair addresses",
		logger.String("factory", factory.Name),
		logger.Int("pairs", len(pairAddrs)),
	)

	// Phase 2: Batch token0() + token1() for all pair addresses
	// 2 calls per pair: token0() and token1()
	tokenCalls := make([]evm.Multicall3Call, 0, len(pairAddrs)*2)
	token0Data, err := s.v2PairABI.Pack("token0")
	if err != nil {
		return nil, fmt.Errorf("pack token0: %w", err)
	}
	token1Data, err := s.v2PairABI.Pack("token1")
	if err != nil {
		return nil, fmt.Errorf("pack token1: %w", err)
	}

	for _, pairAddr := range pairAddrs {
		tokenCalls = append(tokenCalls,
			evm.Multicall3Call{Target: pairAddr, AllowFailure: true, CallData: token0Data},
			evm.Multicall3Call{Target: pairAddr, AllowFailure: true, CallData: token1Data},
		)
	}

	tokenResults, err := evm.Multicall3Aggregate(ctx, s.evmClient, tokenCalls, mcBatchSize)
	if err != nil {
		return nil, fmt.Errorf("multicall token0/token1 for %s: %w", factory.Name, err)
	}

	// Parse token pairs
	type v2PairData struct {
		pool   common.Address
		token0 common.Address
		token1 common.Address
	}
	var validPairs []v2PairData

	for idx, pairAddr := range pairAddrs {
		r0 := tokenResults[idx*2]
		r1 := tokenResults[idx*2+1]
		if !r0.Success || !r1.Success || len(r0.ReturnData) < 32 || len(r1.ReturnData) < 32 {
			continue
		}
		t0Results, t0Err := s.v2PairABI.Methods["token0"].Outputs.Unpack(r0.ReturnData)
		t1Results, t1Err := s.v2PairABI.Methods["token1"].Outputs.Unpack(r1.ReturnData)
		if t0Err != nil || t1Err != nil || len(t0Results) == 0 || len(t1Results) == 0 {
			continue
		}
		t0, t0ok := t0Results[0].(common.Address)
		t1, t1ok := t1Results[0].(common.Address)
		if !t0ok || !t1ok || t0 == (common.Address{}) || t1 == (common.Address{}) {
			continue
		}
		validPairs = append(validPairs, v2PairData{pool: pairAddr, token0: t0, token1: t1})
	}

	if len(validPairs) == 0 {
		return nil, nil
	}

	// Phase 3: Batch getReserves() for non-base-token pools
	baseTokenSet := makeAvalancheBaseTokenSet()
	reservesData, err := s.getReservesABI.Pack("getReserves")
	if err != nil {
		return nil, fmt.Errorf("pack getReserves: %w", err)
	}

	// Identify which pairs need reserves check (no base token)
	type reserveCheck struct {
		pairIdx int
		callIdx int // index into reserves multicall results
	}
	var reserveCalls []evm.Multicall3Call
	var reserveChecks []reserveCheck

	for idx, pd := range validPairs {
		hasBase := isAvalancheBaseToken(pd.token0, baseTokenSet) || isAvalancheBaseToken(pd.token1, baseTokenSet)
		if !hasBase {
			reserveChecks = append(reserveChecks, reserveCheck{pairIdx: idx, callIdx: len(reserveCalls)})
			reserveCalls = append(reserveCalls, evm.Multicall3Call{
				Target:       pd.pool,
				AllowFailure: true,
				CallData:     reservesData,
			})
		}
	}

	// Execute reserves multicall if needed
	skipPool := make(map[int]bool) // index into validPairs -> skip
	if len(reserveCalls) > 0 {
		reserveResults, reserveErr := evm.Multicall3Aggregate(ctx, s.evmClient, reserveCalls, mcBatchSize)
		if reserveErr != nil {
			logger.Warn("Avalanche V2: reserves multicall failed, skipping non-base pools",
				logger.String("factory", factory.Name),
				logger.Err(reserveErr),
			)
			// Mark all non-base pools for skip
			for _, rc := range reserveChecks {
				skipPool[rc.pairIdx] = true
			}
		} else {
			for _, rc := range reserveChecks {
				r := reserveResults[rc.callIdx]
				if !r.Success || len(r.ReturnData) < 64 {
					skipPool[rc.pairIdx] = true
					continue
				}
				outputs, unpackErr := s.getReservesABI.Methods["getReserves"].Outputs.Unpack(r.ReturnData)
				if unpackErr != nil || len(outputs) < 2 {
					skipPool[rc.pairIdx] = true
					continue
				}
				r0, ok0 := outputs[0].(*big.Int)
				r1, ok1 := outputs[1].(*big.Int)
				if !ok0 || !ok1 {
					skipPool[rc.pairIdx] = true
					continue
				}
				pd := validPairs[rc.pairIdx]
				dec0, _ := s.getTokenDecimals(ctx, pd.token0)
				if dec0 == 0 {
					dec0 = 18
				}
				dec1, _ := s.getTokenDecimals(ctx, pd.token1)
				if dec1 == 0 {
					dec1 = 18
				}
				reserves := &PoolReserves{Reserve0: r0, Reserve1: r1}
				if !hasMinimumLiquidity(reserves, dec0, dec1) {
					skipPool[rc.pairIdx] = true
				}
			}
		}
	}

	// Phase 4: Build final pool list with decimals
	var pools []DiscoveredPool
	for idx, pd := range validPairs {
		if skipPool[idx] {
			continue
		}

		dec0, err := s.getTokenDecimals(ctx, pd.token0)
		if err != nil {
			dec0 = 18
		}
		dec1, err := s.getTokenDecimals(ctx, pd.token1)
		if err != nil {
			dec1 = 18
		}

		pools = append(pools, DiscoveredPool{
			Pool:      pd.pool,
			PoolType:  factory.PoolType,
			Token0:    pd.token0,
			Token1:    pd.token1,
			Decimals0: dec0,
			Decimals1: dec1,
			Fee:       factory.Fee,
			Factory:   factory.Name,
		})
	}

	logger.Info("Avalanche V2: multicall discovery complete",
		logger.String("factory", factory.Name),
		logger.Int("valid_pairs", len(validPairs)),
		logger.Int("pools_accepted", len(pools)),
	)

	return pools, nil
}

// Solidly Pool Discovery

// discoverSolidlyPools discovers pools from a Solidly/Pharaoh factory on Avalanche.
// Solidly factories use allPoolsLength/allPools instead of allPairsLength/allPairs.
func (s *AvalanchePoolSyncer) discoverSolidlyPools(ctx context.Context, factory DEXFactory) ([]DiscoveredPool, error) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return nil, fmt.Errorf("rate limit for %s allPoolsLength: %w", factory.Name, err)
	}

	lengthData, err := s.solidlyFactoryABI.Pack("allPoolsLength")
	if err != nil {
		return nil, fmt.Errorf("pack allPoolsLength for %s: %w", factory.Name, err)
	}

	factoryAddr := factory.Address
	lengthOut, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &factoryAddr,
		Data: lengthData,
	})
	if err != nil {
		return nil, fmt.Errorf("call allPoolsLength on %s: %w", factory.Name, err)
	}

	lengthResults, err := s.solidlyFactoryABI.Methods["allPoolsLength"].Outputs.Unpack(lengthOut)
	if err != nil {
		return nil, fmt.Errorf("unpack allPoolsLength for %s: %w", factory.Name, err)
	}
	if len(lengthResults) == 0 {
		return nil, nil
	}

	totalPoolsBig, ok := lengthResults[0].(*big.Int)
	if !ok {
		return nil, fmt.Errorf("allPoolsLength result is not *big.Int for %s", factory.Name)
	}

	totalPools := totalPoolsBig.Uint64()
	if totalPools == 0 {
		return nil, nil
	}

	maxPools := uint64(5000)
	if totalPools > maxPools {
		logger.Info("Avalanche: Solidly factory has more pools than scan limit",
			logger.String("factory", factory.Name),
			logger.Uint64("total", totalPools),
			logger.Uint64("scanning", maxPools),
		)
		totalPools = maxPools
	}

	logger.Info("Avalanche: scanning Solidly factory",
		logger.String("factory", factory.Name),
		logger.Uint64("pools_to_scan", totalPools),
	)

	baseTokenSet := makeAvalancheBaseTokenSet()
	var pools []DiscoveredPool
	errCount := 0
	const maxConsecutiveErrors = 10

	for i := uint64(0); i < totalPools; i++ {
		if ctx.Err() != nil {
			return pools, ctx.Err()
		}

		pairCtx, pairCancel := context.WithTimeout(ctx, 10*time.Second)
		if err := s.limiter.Wait(pairCtx); err != nil {
			pairCancel()
			return pools, fmt.Errorf("rate limit for Solidly pool %d: %w", i, err)
		}

		poolData, err := s.solidlyFactoryABI.Pack("allPools", new(big.Int).SetUint64(i))
		if err != nil {
			pairCancel()
			errCount++
			if errCount >= maxConsecutiveErrors {
				break
			}
			continue
		}

		poolOut, err := s.evmClient.CallContract(pairCtx, ethereum.CallMsg{
			To:   &factoryAddr,
			Data: poolData,
		})
		pairCancel()
		if err != nil {
			errCount++
			if errCount >= maxConsecutiveErrors {
				logger.Warn("Avalanche: too many errors scanning Solidly factory, stopping",
					logger.String("factory", factory.Name),
					logger.Uint64("stopped_at", i),
					logger.Err(err),
				)
				break
			}
			continue
		}

		poolResults, err := s.solidlyFactoryABI.Methods["allPools"].Outputs.Unpack(poolOut)
		if err != nil || len(poolResults) == 0 {
			errCount++
			continue
		}

		poolAddr, ok := poolResults[0].(common.Address)
		if !ok || poolAddr == (common.Address{}) {
			continue
		}
		errCount = 0

		// Get token0 and token1 from the pool
		token0, err := s.callAddressGetter(ctx, poolAddr, s.v2PairABI, "token0")
		if err != nil {
			continue
		}
		token1, err := s.callAddressGetter(ctx, poolAddr, s.v2PairABI, "token1")
		if err != nil {
			continue
		}

		// Filter: require at least one base token
		if !isAvalancheBaseToken(token0, baseTokenSet) && !isAvalancheBaseToken(token1, baseTokenSet) {
			continue
		}

		dec0, err := s.getTokenDecimals(ctx, token0)
		if err != nil {
			dec0 = 18
		}
		dec1, err := s.getTokenDecimals(ctx, token1)
		if err != nil {
			dec1 = 18
		}

		pools = append(pools, DiscoveredPool{
			Pool:      poolAddr,
			PoolType:  factory.PoolType,
			Token0:    token0,
			Token1:    token1,
			Decimals0: dec0,
			Decimals1: dec1,
			Fee:       factory.Fee,
			Factory:   factory.Name,
		})
	}

	logger.Info("Avalanche: Solidly factory discovery complete",
		logger.String("factory", factory.Name),
		logger.Int("pools_accepted", len(pools)),
	)

	return pools, nil
}

// V3 Pool Discovery (Multicall3 batched)

// discoverV3Pools discovers pools from a V3 factory on Avalanche using Multicall3 batching.
// All (tokenA, tokenB, fee) combinations are collected into a single multicall batch.
func (s *AvalanchePoolSyncer) discoverV3Pools(ctx context.Context, factory DEXFactory, tokens []common.Address) ([]DiscoveredPool, error) {
	if len(factory.FeeTiers) == 0 {
		return nil, nil
	}

	logger.Info("Avalanche: scanning V3 factory (multicall)",
		logger.String("factory", factory.Name),
		logger.Int("token_count", len(tokens)),
		logger.Int("fee_tiers", len(factory.FeeTiers)),
	)

	const mcBatchSize = 200

	// Build all getPool queries upfront
	type v3Query struct {
		tokenA, tokenB common.Address
		fee            uint32
	}

	var queries []v3Query
	for i := 0; i < len(tokens); i++ {
		for j := i + 1; j < len(tokens); j++ {
			for _, fee := range factory.FeeTiers {
				queries = append(queries, v3Query{tokenA: tokens[i], tokenB: tokens[j], fee: fee})
			}
		}
	}

	if len(queries) == 0 {
		return nil, nil
	}

	logger.Debug("Avalanche V3: querying pool combinations",
		logger.String("factory", factory.Name),
		logger.Int("queries", len(queries)),
	)

	// Batch all getPool calls through multicall
	calls := make([]evm.Multicall3Call, 0, len(queries))
	for _, q := range queries {
		data, packErr := s.v3FactoryABI.Pack("getPool", q.tokenA, q.tokenB, big.NewInt(int64(q.fee)))
		if packErr != nil {
			continue
		}
		calls = append(calls, evm.Multicall3Call{
			Target:       factory.Address,
			AllowFailure: true,
			CallData:     data,
		})
	}

	results, err := evm.Multicall3Aggregate(ctx, s.evmClient, calls, mcBatchSize)
	if err != nil {
		return nil, fmt.Errorf("multicall getPool for %s: %w", factory.Name, err)
	}

	// Parse results and build pools
	var pools []DiscoveredPool
	seen := make(map[common.Address]bool)

	for idx, r := range results {
		if idx >= len(queries) {
			break
		}
		if !r.Success || len(r.ReturnData) < 32 {
			continue
		}

		unpacked, unpackErr := s.v3FactoryABI.Methods["getPool"].Outputs.Unpack(r.ReturnData)
		if unpackErr != nil || len(unpacked) == 0 {
			continue
		}

		poolAddr, addrOk := unpacked[0].(common.Address)
		if !addrOk || poolAddr == (common.Address{}) {
			continue
		}

		// Deduplicate (same pool can appear for different token orderings)
		if seen[poolAddr] {
			continue
		}
		seen[poolAddr] = true

		q := queries[idx]

		dec0, decErr := s.getTokenDecimals(ctx, q.tokenA)
		if decErr != nil {
			dec0 = 18
		}
		dec1, decErr := s.getTokenDecimals(ctx, q.tokenB)
		if decErr != nil {
			dec1 = 18
		}

		// Canonical token ordering (use bytes.Compare for deterministic ordering,
		// not Hex() which returns checksummed mixed-case strings)
		t0, t1, d0, d1 := q.tokenA, q.tokenB, dec0, dec1
		if bytes.Compare(q.tokenA.Bytes(), q.tokenB.Bytes()) > 0 {
			t0, t1, d0, d1 = q.tokenB, q.tokenA, dec1, dec0
		}

		pools = append(pools, DiscoveredPool{
			Pool:      poolAddr,
			PoolType:  factory.PoolType,
			Token0:    t0,
			Token1:    t1,
			Decimals0: d0,
			Decimals1: d1,
			Fee:       q.fee,
			Factory:   factory.Name,
		})
	}

	logger.Info("Avalanche V3: multicall discovery complete",
		logger.String("factory", factory.Name),
		logger.Int("queries", len(queries)),
		logger.Int("pools_found", len(pools)),
	)

	return pools, nil
}

// Expanded V3 Pool Discovery (3-phase, JSON token list)

// discoverV3PoolsExpanded discovers V3 pools using the expanded JSON token list.
// Phase 1: tier1 × tier1 — all pairs of core tokens (C(14,2) × feeTiers)
// Phase 2: tier2 × tier1 — each tier2 token paired with every tier1 token
// Phase 3: tier3 × tier1 — each tier3 token paired with every tier1 token (honeypot-checked)
// Falls back to discoverV3Pools(avalancheCommonTokens) if JSON config not available.
func (s *AvalanchePoolSyncer) discoverV3PoolsExpanded(ctx context.Context, factory DEXFactory, loaded *avalancheLoadedTokens) ([]DiscoveredPool, error) {
	if len(factory.FeeTiers) == 0 {
		return nil, nil
	}

	if loaded == nil {
		// Fallback to hardcoded list
		return s.discoverV3Pools(ctx, factory, avalancheCommonTokens)
	}

	logger.Info("Avalanche: expanded V3 discovery",
		logger.String("factory", factory.Name),
		logger.Int("tier1", len(loaded.tier1)),
		logger.Int("tier2", len(loaded.tier2)),
		logger.Int("tier3", len(loaded.tier3)),
		logger.Int("fee_tiers", len(factory.FeeTiers)),
	)

	type v3Query struct {
		tokenA, tokenB common.Address
		fee            uint32
	}

	seen := make(map[common.Address]bool)
	var allPools []DiscoveredPool

	// Helper: build queries for a set of token pairs × fee tiers
	buildQueries := func(pairs [][2]common.Address) []v3Query {
		queries := make([]v3Query, 0, len(pairs)*len(factory.FeeTiers))
		for _, p := range pairs {
			for _, fee := range factory.FeeTiers {
				queries = append(queries, v3Query{tokenA: p[0], tokenB: p[1], fee: fee})
			}
		}
		return queries
	}

	// Helper: execute batch of queries and return discovered pools
	executeQueries := func(queries []v3Query, phase string) ([]DiscoveredPool, error) {
		if len(queries) == 0 {
			return nil, nil
		}

		const mcBatchSize = 200

		calls := make([]evm.Multicall3Call, 0, len(queries))
		for _, q := range queries {
			data, packErr := s.v3FactoryABI.Pack("getPool", q.tokenA, q.tokenB, big.NewInt(int64(q.fee)))
			if packErr != nil {
				continue
			}
			calls = append(calls, evm.Multicall3Call{
				Target:       factory.Address,
				AllowFailure: true,
				CallData:     data,
			})
		}

		results, err := evm.Multicall3Aggregate(ctx, s.evmClient, calls, mcBatchSize)
		if err != nil {
			return nil, fmt.Errorf("multicall getPool %s %s: %w", factory.Name, phase, err)
		}

		var pools []DiscoveredPool
		for idx, r := range results {
			if idx >= len(queries) {
				break
			}
			if !r.Success || len(r.ReturnData) < 32 {
				continue
			}

			unpacked, unpackErr := s.v3FactoryABI.Methods["getPool"].Outputs.Unpack(r.ReturnData)
			if unpackErr != nil || len(unpacked) == 0 {
				continue
			}

			poolAddr, addrOk := unpacked[0].(common.Address)
			if !addrOk || poolAddr == (common.Address{}) {
				continue
			}

			if seen[poolAddr] {
				continue
			}
			seen[poolAddr] = true

			q := queries[idx]

			// Try loaded decimals first, then on-chain
			dec0 := s.getDecimalsFromLoaded(loaded, q.tokenA)
			dec1 := s.getDecimalsFromLoaded(loaded, q.tokenB)

			// Canonical token ordering
			t0, t1, d0, d1 := q.tokenA, q.tokenB, dec0, dec1
			if bytes.Compare(q.tokenA.Bytes(), q.tokenB.Bytes()) > 0 {
				t0, t1, d0, d1 = q.tokenB, q.tokenA, dec1, dec0
			}

			pools = append(pools, DiscoveredPool{
				Pool:      poolAddr,
				PoolType:  factory.PoolType,
				Token0:    t0,
				Token1:    t1,
				Decimals0: d0,
				Decimals1: d1,
				Fee:       q.fee,
				Factory:   factory.Name,
			})
		}

		logger.Info("Avalanche V3 expanded: phase complete",
			logger.String("factory", factory.Name),
			logger.String("phase", phase),
			logger.Int("queries", len(queries)),
			logger.Int("pools_found", len(pools)),
		)

		return pools, nil
	}

	// Phase 1: tier1 × tier1 (all combinations)
	var phase1Pairs [][2]common.Address
	for i := 0; i < len(loaded.tier1); i++ {
		for j := i + 1; j < len(loaded.tier1); j++ {
			phase1Pairs = append(phase1Pairs, [2]common.Address{loaded.tier1[i], loaded.tier1[j]})
		}
	}
	p1Pools, err := executeQueries(buildQueries(phase1Pairs), "tier1×tier1")
	if err != nil {
		logger.Warn("Avalanche V3 expanded: phase 1 failed, continuing",
			logger.String("factory", factory.Name),
			logger.Err(err),
		)
	}
	allPools = append(allPools, p1Pools...)

	// Phase 2: tier2 × tier1 (each tier2 paired with every tier1)
	tier1Set := make(map[common.Address]struct{}, len(loaded.tier1))
	for _, t := range loaded.tier1 {
		tier1Set[t] = struct{}{}
	}

	var phase2Pairs [][2]common.Address
	for _, t2 := range loaded.tier2 {
		if _, isTier1 := tier1Set[t2]; isTier1 {
			continue // already covered in phase 1
		}
		for _, t1 := range loaded.tier1 {
			phase2Pairs = append(phase2Pairs, [2]common.Address{t2, t1})
		}
	}
	p2Pools, err := executeQueries(buildQueries(phase2Pairs), "tier2×tier1")
	if err != nil {
		logger.Warn("Avalanche V3 expanded: phase 2 failed, continuing",
			logger.String("factory", factory.Name),
			logger.Err(err),
		)
	}
	allPools = append(allPools, p2Pools...)

	// Phase 3: tier3 × tier1 (honeypot-filtered)
	var phase3Pairs [][2]common.Address
	tier2Set := make(map[common.Address]struct{}, len(loaded.tier2))
	for _, t := range loaded.tier2 {
		tier2Set[t] = struct{}{}
	}

	for _, t3 := range loaded.tier3 {
		if _, isTier1 := tier1Set[t3]; isTier1 {
			continue
		}
		if _, isTier2 := tier2Set[t3]; isTier2 {
			continue
		}
		// Honeypot check for tier3 tokens
		if s.isHoneypotToken(t3) {
			continue
		}
		for _, t1 := range loaded.tier1 {
			phase3Pairs = append(phase3Pairs, [2]common.Address{t3, t1})
		}
	}
	p3Pools, err := executeQueries(buildQueries(phase3Pairs), "tier3×tier1")
	if err != nil {
		logger.Warn("Avalanche V3 expanded: phase 3 failed, continuing",
			logger.String("factory", factory.Name),
			logger.Err(err),
		)
	}
	allPools = append(allPools, p3Pools...)

	logger.Info("Avalanche V3 expanded: all phases complete",
		logger.String("factory", factory.Name),
		logger.Int("total_pools", len(allPools)),
		logger.Int("phase1", len(p1Pools)),
		logger.Int("phase2", len(p2Pools)),
		logger.Int("phase3", len(p3Pools)),
	)

	return allPools, nil
}

// getDecimalsFromLoaded resolves decimals from loaded config, then knownAvalancheDecimals, then on-chain.
func (s *AvalanchePoolSyncer) getDecimalsFromLoaded(loaded *avalancheLoadedTokens, token common.Address) uint8 {
	if loaded != nil {
		if d, ok := loaded.decimals[token]; ok {
			return d
		}
	}
	if d, ok := knownAvalancheDecimals[token]; ok {
		return d
	}
	// Fall back to on-chain call (cached internally)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	d, err := s.getTokenDecimals(ctx, token)
	if err != nil {
		return 18 // safe default
	}
	return d
}

// LB Pool Discovery (Multicall3 batched)

// discoverLBPools discovers pools from a TraderJoe LB factory on Avalanche using Multicall3 batching.
// Phase 1: batch getLBPairAtIndex(i) to get pair addresses.
// Phase 2: batch getTokenX() + getTokenY() for all pair addresses.
// Phase 3: filter by base tokens and get decimals.
func (s *AvalanchePoolSyncer) discoverLBPools(ctx context.Context, factory DEXFactory) ([]DiscoveredPool, error) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return nil, fmt.Errorf("rate limit for %s: %w", factory.Name, err)
	}

	lengthData, err := s.lbFactoryABI.Pack("getNumberOfLBPairs")
	if err != nil {
		return nil, fmt.Errorf("pack getNumberOfLBPairs for %s: %w", factory.Name, err)
	}

	factoryAddr := factory.Address
	lengthOut, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &factoryAddr,
		Data: lengthData,
	})
	if err != nil {
		return nil, fmt.Errorf("call getNumberOfLBPairs on %s: %w", factory.Name, err)
	}

	lengthResults, err := s.lbFactoryABI.Methods["getNumberOfLBPairs"].Outputs.Unpack(lengthOut)
	if err != nil {
		return nil, fmt.Errorf("unpack getNumberOfLBPairs for %s: %w", factory.Name, err)
	}
	if len(lengthResults) == 0 {
		return nil, nil
	}

	totalPairsBig, ok := lengthResults[0].(*big.Int)
	if !ok {
		return nil, fmt.Errorf("getNumberOfLBPairs result is not *big.Int for %s", factory.Name)
	}

	totalPairs := totalPairsBig.Uint64()
	if totalPairs == 0 {
		return nil, nil
	}

	// Read LB pair cap from limits.yaml (configurable). 0 = no limit.
	maxPairs := limits.Get().Scanner.Avalanche.LBMaxPairs
	if maxPairs > 0 && totalPairs > maxPairs {
		logger.Info("Avalanche: LB factory has more pairs than scan limit",
			logger.String("factory", factory.Name),
			logger.Uint64("total", totalPairs),
			logger.Uint64("scanning", maxPairs),
		)
		totalPairs = maxPairs
	}

	logger.Info("Avalanche: scanning LB factory (multicall)",
		logger.String("factory", factory.Name),
		logger.Uint64("pairs_to_scan", totalPairs),
	)

	const mcBatchSize = 200

	// Phase 1: Batch getLBPairAtIndex(i) to get pair addresses
	indexCalls := make([]evm.Multicall3Call, 0, totalPairs)
	for i := uint64(0); i < totalPairs; i++ {
		data, packErr := s.lbFactoryABI.Pack("getLBPairAtIndex", new(big.Int).SetUint64(i))
		if packErr != nil {
			continue
		}
		indexCalls = append(indexCalls, evm.Multicall3Call{
			Target:       factory.Address,
			AllowFailure: true,
			CallData:     data,
		})
	}

	indexResults, err := evm.Multicall3Aggregate(ctx, s.evmClient, indexCalls, mcBatchSize)
	if err != nil {
		return nil, fmt.Errorf("multicall getLBPairAtIndex for %s: %w", factory.Name, err)
	}

	// Parse pair addresses
	var pairAddrs []common.Address
	for _, r := range indexResults {
		if !r.Success || len(r.ReturnData) < 32 {
			continue
		}
		unpacked, unpackErr := s.lbFactoryABI.Methods["getLBPairAtIndex"].Outputs.Unpack(r.ReturnData)
		if unpackErr != nil || len(unpacked) == 0 {
			continue
		}
		addr, addrOk := unpacked[0].(common.Address)
		if !addrOk || addr == (common.Address{}) {
			continue
		}
		pairAddrs = append(pairAddrs, addr)
	}

	if len(pairAddrs) == 0 {
		return nil, nil
	}

	logger.Debug("Avalanche LB: fetched pair addresses",
		logger.String("factory", factory.Name),
		logger.Int("pairs", len(pairAddrs)),
	)

	// Phase 2: Batch getTokenX() + getTokenY() for all pair addresses
	tokenXData, err := s.lbPairABI.Pack("getTokenX")
	if err != nil {
		return nil, fmt.Errorf("pack getTokenX: %w", err)
	}
	tokenYData, err := s.lbPairABI.Pack("getTokenY")
	if err != nil {
		return nil, fmt.Errorf("pack getTokenY: %w", err)
	}

	tokenCalls := make([]evm.Multicall3Call, 0, len(pairAddrs)*2)
	for _, pairAddr := range pairAddrs {
		tokenCalls = append(tokenCalls,
			evm.Multicall3Call{Target: pairAddr, AllowFailure: true, CallData: tokenXData},
			evm.Multicall3Call{Target: pairAddr, AllowFailure: true, CallData: tokenYData},
		)
	}

	tokenResults, err := evm.Multicall3Aggregate(ctx, s.evmClient, tokenCalls, mcBatchSize)
	if err != nil {
		return nil, fmt.Errorf("multicall getTokenX/getTokenY for %s: %w", factory.Name, err)
	}

	// Phase 3: Filter by base tokens and build pools
	baseTokenSet := makeAvalancheBaseTokenSet()
	var pools []DiscoveredPool

	for idx, pairAddr := range pairAddrs {
		rX := tokenResults[idx*2]
		rY := tokenResults[idx*2+1]
		if !rX.Success || !rY.Success || len(rX.ReturnData) < 32 || len(rY.ReturnData) < 32 {
			continue
		}

		tXResults, tXErr := s.lbPairABI.Methods["getTokenX"].Outputs.Unpack(rX.ReturnData)
		tYResults, tYErr := s.lbPairABI.Methods["getTokenY"].Outputs.Unpack(rY.ReturnData)
		if tXErr != nil || tYErr != nil || len(tXResults) == 0 || len(tYResults) == 0 {
			continue
		}

		tokenX, txOk := tXResults[0].(common.Address)
		tokenY, tyOk := tYResults[0].(common.Address)
		if !txOk || !tyOk || tokenX == (common.Address{}) || tokenY == (common.Address{}) {
			continue
		}

		// Filter by base tokens for LB pools
		if !isAvalancheBaseToken(tokenX, baseTokenSet) && !isAvalancheBaseToken(tokenY, baseTokenSet) {
			continue
		}

		decX, decErr := s.getTokenDecimals(ctx, tokenX)
		if decErr != nil {
			decX = 18
		}
		decY, decErr := s.getTokenDecimals(ctx, tokenY)
		if decErr != nil {
			decY = 18
		}

		pools = append(pools, DiscoveredPool{
			Pool:      pairAddr,
			PoolType:  factory.PoolType,
			Token0:    tokenX,
			Token1:    tokenY,
			Decimals0: decX,
			Decimals1: decY,
			Fee:       0, // LB: fee depends on bin, set to 0
			Factory:   factory.Name,
		})
	}

	logger.Info("Avalanche LB: multicall discovery complete",
		logger.String("factory", factory.Name),
		logger.Int("total_pairs", len(pairAddrs)),
		logger.Int("pools_accepted", len(pools)),
	)

	return pools, nil
}

// Expanded LB Pool Discovery (brute-force + index enumeration)

// lbBinSteps are common bin steps for TraderJoe Liquidity Book pools.
var lbBinSteps = []uint64{1, 2, 5, 10, 15, 20, 25, 50, 100}

// getLBPairInfoABIJSON is the ABI for getLBPairInformation(tokenX, tokenY, binStep).
// Returns tuple(uint16 binStep, address LBPair, bool createdByOwner, bool ignoredForRouting).
const getLBPairInfoABIJSON = `[{"inputs":[{"name":"tokenX","type":"address"},{"name":"tokenY","type":"address"},{"name":"binStep","type":"uint256"}],"name":"getLBPairInformation","outputs":[{"components":[{"name":"binStep","type":"uint16"},{"name":"LBPair","type":"address"},{"name":"createdByOwner","type":"bool"},{"name":"ignoredForRouting","type":"bool"}],"name":"","type":"tuple"}],"stateMutability":"view","type":"function"}]`

// discoverLBPoolsExpanded combines index enumeration + brute-force getLBPairInformation.
// Method 1: existing discoverLBPools (index-based, catches everything up to LBMaxPairs)
// Method 2: brute-force token×baseToken×binStep (catches pairs beyond LBMaxPairs cap)
func (s *AvalanchePoolSyncer) discoverLBPoolsExpanded(ctx context.Context, factory DEXFactory, loaded *avalancheLoadedTokens) ([]DiscoveredPool, error) {
	// Method 1: index enumeration (existing)
	indexPools, err := s.discoverLBPools(ctx, factory)
	if err != nil {
		logger.Warn("Avalanche LB expanded: index enumeration failed, continuing with brute-force",
			logger.String("factory", factory.Name),
			logger.Err(err),
		)
	}

	if loaded == nil {
		// No JSON config — just return index results
		return indexPools, nil
	}

	// Method 2: brute-force via getLBPairInformation
	lbInfoABI, err := abi.JSON(strings.NewReader(getLBPairInfoABIJSON))
	if err != nil {
		logger.Warn("Avalanche LB expanded: failed to parse getLBPairInformation ABI",
			logger.Err(err),
		)
		return indexPools, nil
	}

	// Build token→baseToken×binStep queries
	type lbQuery struct {
		tokenA, tokenB common.Address
		binStep        uint64
	}

	tier1Set := make(map[common.Address]struct{}, len(loaded.tier1))
	for _, t := range loaded.tier1 {
		tier1Set[t] = struct{}{}
	}

	var queries []lbQuery
	allTokens := loaded.all

	for _, token := range allTokens {
		for _, base := range loaded.tier1 {
			if token == base {
				continue
			}
			for _, bs := range lbBinSteps {
				queries = append(queries, lbQuery{tokenA: token, tokenB: base, binStep: bs})
			}
		}
	}

	if len(queries) == 0 {
		return indexPools, nil
	}

	logger.Info("Avalanche LB expanded: brute-force phase",
		logger.String("factory", factory.Name),
		logger.Int("queries", len(queries)),
		logger.Int("tokens", len(allTokens)),
		logger.Int("bin_steps", len(lbBinSteps)),
	)

	const mcBatchSize = 200

	calls := make([]evm.Multicall3Call, 0, len(queries))
	for _, q := range queries {
		data, packErr := lbInfoABI.Pack("getLBPairInformation", q.tokenA, q.tokenB, new(big.Int).SetUint64(q.binStep))
		if packErr != nil {
			continue
		}
		calls = append(calls, evm.Multicall3Call{
			Target:       factory.Address,
			AllowFailure: true,
			CallData:     data,
		})
	}

	results, err := evm.Multicall3Aggregate(ctx, s.evmClient, calls, mcBatchSize)
	if err != nil {
		logger.Warn("Avalanche LB expanded: brute-force multicall failed",
			logger.String("factory", factory.Name),
			logger.Err(err),
		)
		return indexPools, nil
	}

	// Collect pools from index enumeration for dedup
	seen := make(map[common.Address]bool, len(indexPools))
	for _, p := range indexPools {
		seen[p.Pool] = true
	}

	baseTokenSet := makeAvalancheBaseTokenSet()
	var bruteForcePools []DiscoveredPool

	for idx, r := range results {
		if idx >= len(queries) {
			break
		}
		if !r.Success || len(r.ReturnData) < 128 {
			continue
		}

		// Parse tuple: (uint16 binStep, address LBPair, bool createdByOwner, bool ignoredForRouting)
		// Each field is 32 bytes. LBPair is at offset 32, last 20 bytes of that word.
		unpacked, unpackErr := lbInfoABI.Methods["getLBPairInformation"].Outputs.Unpack(r.ReturnData)
		if unpackErr != nil || len(unpacked) == 0 {
			continue
		}

		// The result is a struct — use reflection to extract LBPair field
		// go-ethereum returns structs as anonymous struct types
		lbPairAddr := extractLBPairFromTuple(r.ReturnData)
		if lbPairAddr == (common.Address{}) {
			continue
		}

		if seen[lbPairAddr] {
			continue
		}
		seen[lbPairAddr] = true

		q := queries[idx]

		// Filter: at least one token must be a base token
		if !isAvalancheBaseToken(q.tokenA, baseTokenSet) && !isAvalancheBaseToken(q.tokenB, baseTokenSet) {
			continue
		}

		decA := s.getDecimalsFromLoaded(loaded, q.tokenA)
		decB := s.getDecimalsFromLoaded(loaded, q.tokenB)

		bruteForcePools = append(bruteForcePools, DiscoveredPool{
			Pool:      lbPairAddr,
			PoolType:  factory.PoolType,
			Token0:    q.tokenA,
			Token1:    q.tokenB,
			Decimals0: decA,
			Decimals1: decB,
			Fee:       0, // LB: fee depends on bin
			Factory:   factory.Name,
		})
	}

	logger.Info("Avalanche LB expanded: brute-force complete",
		logger.String("factory", factory.Name),
		logger.Int("index_pools", len(indexPools)),
		logger.Int("bruteforce_new", len(bruteForcePools)),
	)

	// Combine both methods
	allPools := make([]DiscoveredPool, 0, len(indexPools)+len(bruteForcePools))
	allPools = append(allPools, indexPools...)
	allPools = append(allPools, bruteForcePools...)
	return allPools, nil
}

// extractLBPairFromTuple extracts the LBPair address from raw ABI-encoded tuple.
// Tuple layout: [uint16 binStep (32 bytes), address LBPair (32 bytes), bool, bool]
// The address is in the second 32-byte word, last 20 bytes.
func extractLBPairFromTuple(data []byte) common.Address {
	if len(data) < 64 {
		return common.Address{}
	}
	// Second word (bytes 32-64), address in last 20 bytes (bytes 44-64)
	return common.BytesToAddress(data[32:64])
}

// Pool Registration

// registerPoolsWithFallback registers pools in batches with fallback on Avalanche.
// Strategy: try batch of batchSize -> if fail -> try each pool individually.
// Returns the total number of successfully registered pools.
func (s *AvalanchePoolSyncer) registerPoolsWithFallback(ctx context.Context, pools []DiscoveredPool) int {
	if err := txgate.Check(); err != nil {
		logger.Info("Pool registration skipped", logger.Int("pools", len(pools)), logger.Err(err))
		return 0
	}
	if len(pools) == 0 {
		return 0
	}

	// Incremental registration: new pools discovered at runtime are registered
	// on each sync cycle. The s.registered map prevents re-registration.

	// Filter out already registered
	s.registeredMu.RLock()
	var unregistered []DiscoveredPool
	for _, p := range pools {
		if !s.registered[p.Pool] {
			unregistered = append(unregistered, p)
		}
	}
	s.registeredMu.RUnlock()

	if len(unregistered) == 0 {
		logger.Info("Avalanche: all pools already registered")
		return 0
	}

	// No gas budget limit — at 0.1 gwei actual gas price, registering all
	// flash-loan-eligible pools (~57K) costs ~1 AVAX. The wallet has 3.99 AVAX.
	const maxTotalGasBudget = uint64(0) // 0 = unlimited
	var totalGasUsed uint64
	totalRegistered := 0
	batchSuccess := 0
	batchFail := 0
	singleSuccess := 0
	singleFail := 0

	for batchStart := 0; batchStart < len(unregistered); batchStart += s.batchSize {
		if ctx.Err() != nil {
			break
		}

		if maxTotalGasBudget > 0 && totalGasUsed >= maxTotalGasBudget {
			logger.Warn("Avalanche: gas budget exhausted for pool registration",
				logger.Uint64("total_gas_used", totalGasUsed),
				logger.Int("registered_so_far", totalRegistered),
				logger.Int("remaining", len(unregistered)-batchStart),
			)
			break
		}

		batchEnd := batchStart + s.batchSize
		if batchEnd > len(unregistered) {
			batchEnd = len(unregistered)
		}
		batch := unregistered[batchStart:batchEnd]

		// Try batch registration first
		gasUsed, err := s.registerBatchSafe(ctx, batch)
		if err == nil {
			batchSuccess++
			totalGasUsed += gasUsed
			totalRegistered += len(batch)

			s.registeredMu.Lock()
			for _, p := range batch {
				s.registered[p.Pool] = true
			}
			s.registeredMu.Unlock()

			// Progress logging
			if batchSuccess%10 == 0 || batchStart+s.batchSize >= len(unregistered) {
				logger.Info("Avalanche: pool registration progress",
					logger.Int("registered", totalRegistered),
					logger.Int("remaining", len(unregistered)-batchEnd),
					logger.Int("batch_ok", batchSuccess),
					logger.Int("batch_fail", batchFail),
				)
			}

			// EIP-1559 cooldown: pause between batches to let baseFee decay.
			// Without this, rapid TX submission fills blocks and escalates gas price.
			// Interval is configurable via limits.yaml (scanner.avalanche.registration_interval_ms),
			// fallback to 5000ms if not set.
			regIntervalMs := limits.Get().Scanner.Avalanche.RegistrationIntervalMs
			if regIntervalMs <= 0 {
				regIntervalMs = 5000
			}
			time.Sleep(time.Duration(regIntervalMs) * time.Millisecond)
			continue
		}

		// Batch failed -> try each pool individually
		batchFail++
		logger.Info("Avalanche: batch failed, trying individual registration",
			logger.Int("batch_start", batchStart),
			logger.Int("batch_size", len(batch)),
			logger.Err(err),
		)

		for _, pool := range batch {
			if ctx.Err() != nil {
				break
			}
			if maxTotalGasBudget > 0 && totalGasUsed >= maxTotalGasBudget {
				break
			}

			gasUsed, regErr := s.registerBatchSafe(ctx, []DiscoveredPool{pool})
			if regErr != nil {
				singleFail++
				logger.Debug("Avalanche: invalid pool skipped",
					logger.String("pool", pool.Pool.Hex()),
					logger.String("factory", pool.Factory),
					logger.Err(regErr),
				)
				continue
			}

			singleSuccess++
			totalGasUsed += gasUsed
			totalRegistered++

			s.registeredMu.Lock()
			s.registered[pool.Pool] = true
			s.registeredMu.Unlock()
		}
	}

	logger.Info("Avalanche: pool registration batch finished",
		logger.Int("total_registered", totalRegistered),
		logger.Int("batch_ok", batchSuccess),
		logger.Int("batch_fail", batchFail),
		logger.Int("single_ok", singleSuccess),
		logger.Int("single_fail", singleFail),
		logger.Uint64("total_gas", totalGasUsed),
	)

	return totalRegistered
}

// registerBatchSafe sends a registerPoolBatch transaction on Avalanche.
// Returns (gasUsed, error). Uses 2x gas buffer to prevent OutOfGas.
func (s *AvalanchePoolSyncer) registerBatchSafe(ctx context.Context, batch []DiscoveredPool) (uint64, error) {
	if s.wallet == nil {
		return 0, fmt.Errorf("wallet not configured for Avalanche pool registration")
	}

	// Build the PoolInfo[] array for the ABI call
	type ContractPoolInfo struct {
		Pool      common.Address
		PoolType  uint8
		Token0    common.Address
		Token1    common.Address
		Decimals0 uint8
		Decimals1 uint8
		Fee       *big.Int
		Active    bool
	}

	infos := make([]ContractPoolInfo, len(batch))
	for i, p := range batch {
		infos[i] = ContractPoolInfo{
			Pool:      p.Pool,
			PoolType:  p.PoolType,
			Token0:    p.Token0,
			Token1:    p.Token1,
			Decimals0: p.Decimals0,
			Decimals1: p.Decimals1,
			Fee:       big.NewInt(int64(p.Fee)),
			Active:    true,
		}
	}

	// Use registerPoolBatch for batches, registerPool for singles
	var callData []byte
	var packErr error
	if len(batch) == 1 {
		callData, packErr = s.contractABI.Pack("registerPool", infos[0])
	} else {
		callData, packErr = s.contractABI.Pack("registerPoolBatch", infos)
	}
	if packErr != nil {
		return 0, fmt.Errorf("pack register call: %w", packErr)
	}

	// Estimate gas first (FREE simulation via eth_call)
	txCtx, txCancel := context.WithTimeout(ctx, 15*time.Second)
	defer txCancel()

	if err := s.limiter.Wait(txCtx); err != nil {
		return 0, fmt.Errorf("rate limit: %w", err)
	}

	from := s.wallet.Address()
	callMsg := ethereum.CallMsg{
		From: from,
		To:   &s.contractAddr,
		Data: callData,
	}

	gasEstimate, err := s.evmClient.EstimateGas(txCtx, callMsg)
	if err != nil {
		return 0, fmt.Errorf("estimateGas (%d pools): %w", len(batch), err)
	}

	// 2x gas buffer
	gasLimit := gasEstimate * 2
	if gasLimit > 30_000_000 {
		gasLimit = 30_000_000
	}

	// Sanity check: if estimated gas per pool > 500K, something is wrong
	gasPerPool := gasEstimate / uint64(len(batch))
	if gasPerPool > 500_000 {
		return 0, fmt.Errorf("gas per pool too high: %d (estimate %d for %d pools)", gasPerPool, gasEstimate, len(batch))
	}

	// Build + sign + send transaction
	tx := &evm.Transaction{
		To:       s.contractAddr,
		Value:    big.NewInt(0),
		Data:     callData,
		GasLimit: gasLimit,
	}

	nonce, err := s.evmClient.GetPendingNonce(txCtx, from)
	if err != nil {
		return 0, fmt.Errorf("get nonce: %w", err)
	}
	tx.Nonce = nonce

	built, err := s.evmClient.BuildTransaction(txCtx, tx)
	if err != nil {
		return 0, fmt.Errorf("build transaction: %w", err)
	}

	signed, err := s.wallet.SignTransaction(built)
	if err != nil {
		return 0, fmt.Errorf("sign transaction: %w", err)
	}

	txHash, err := s.evmClient.SendTransaction(txCtx, signed)
	if err != nil {
		return 0, fmt.Errorf("send tx: %w", err)
	}

	logger.Info("Avalanche pool registration tx sent",
		logger.String("tx", txHash.Hex()),
		logger.Int("pools", len(batch)),
		logger.Uint64("gas_limit", gasLimit),
		logger.Uint64("gas_estimate", gasEstimate),
	)

	// Wait for confirmation
	confirmCtx, confirmCancel := context.WithTimeout(ctx, 60*time.Second)
	defer confirmCancel()

	receipt, err := s.evmClient.WaitForReceipt(confirmCtx, txHash, 60*time.Second)
	if err != nil {
		return 0, fmt.Errorf("tx not confirmed: %w", err)
	}

	if receipt.Status == 0 {
		return 0, fmt.Errorf("tx reverted: %s (gas_used=%d, gas_limit=%d)", txHash.Hex(), receipt.GasUsed, gasLimit)
	}

	return receipt.GasUsed, nil
}

// Token Decimals

// getTokenDecimals queries the ERC20 decimals() function with caching on Avalanche.
func (s *AvalanchePoolSyncer) getTokenDecimals(ctx context.Context, token common.Address) (uint8, error) {
	// Check cache first
	s.decimalsCacheMu.RLock()
	if dec, ok := s.decimalsCache[token]; ok {
		s.decimalsCacheMu.RUnlock()
		return dec, nil
	}
	s.decimalsCacheMu.RUnlock()

	// Check well-known Avalanche decimals
	if dec, ok := knownAvalancheDecimals[token]; ok {
		s.decimalsCacheMu.Lock()
		s.decimalsCache[token] = dec
		s.decimalsCacheMu.Unlock()
		return dec, nil
	}

	// Query on-chain
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return 0, fmt.Errorf("rate limit for decimals: %w", err)
	}

	data, err := s.erc20ABI.Pack("decimals")
	if err != nil {
		return 0, fmt.Errorf("pack decimals: %w", err)
	}

	out, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &token,
		Data: data,
	})
	if err != nil {
		return 0, fmt.Errorf("call decimals on %s: %w", token.Hex(), err)
	}

	results, err := s.erc20ABI.Methods["decimals"].Outputs.Unpack(out)
	if err != nil {
		return 0, fmt.Errorf("unpack decimals for %s: %w", token.Hex(), err)
	}
	if len(results) == 0 {
		return 18, nil // default
	}

	dec, ok := results[0].(uint8)
	if !ok {
		return 18, nil // default
	}

	// Cache it (evict if too many)
	s.decimalsCacheMu.Lock()
	if len(s.decimalsCache) < 10000 {
		s.decimalsCache[token] = dec
	}
	s.decimalsCacheMu.Unlock()

	return dec, nil
}

// Reserves Query

// getPoolReserves queries getReserves() on a V2 pool to check liquidity on Avalanche.
// Returns nil if the pool cannot be queried (V3 pools, broken pools, etc).
func (s *AvalanchePoolSyncer) getPoolReserves(ctx context.Context, poolAddr common.Address) (*PoolReserves, error) {
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return nil, fmt.Errorf("rate limit for getReserves on %s: %w", poolAddr.Hex(), err)
	}

	data, err := s.getReservesABI.Pack("getReserves")
	if err != nil {
		return nil, fmt.Errorf("pack getReserves for %s: %w", poolAddr.Hex(), err)
	}

	result, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &poolAddr,
		Data: data,
	})
	if err != nil {
		return nil, fmt.Errorf("call getReserves on %s: %w", poolAddr.Hex(), err)
	}

	outputs, err := s.getReservesABI.Methods["getReserves"].Outputs.Unpack(result)
	if err != nil {
		return nil, fmt.Errorf("unpack getReserves for %s: %w", poolAddr.Hex(), err)
	}
	if len(outputs) < 2 {
		return nil, fmt.Errorf("getReserves for %s: expected 2+ outputs, got %d", poolAddr.Hex(), len(outputs))
	}

	r0, ok0 := outputs[0].(*big.Int)
	r1, ok1 := outputs[1].(*big.Int)
	if !ok0 || !ok1 {
		return nil, fmt.Errorf("getReserves for %s: unexpected types r0=%T r1=%T", poolAddr.Hex(), outputs[0], outputs[1])
	}

	return &PoolReserves{Reserve0: r0, Reserve1: r1}, nil
}

// Pool Ranking

// rankPoolsByLiquidity sorts pools by estimated reserve value (base token weighted).
// Pools with higher liquidity in base tokens are ranked higher.
func (s *AvalanchePoolSyncer) rankPoolsByLiquidity(ctx context.Context, pools []DiscoveredPool) []DiscoveredPool {
	if len(pools) == 0 {
		return pools
	}

	baseTokenSet := makeAvalancheBaseTokenSet()

	type rankedPool struct {
		pool    DiscoveredPool
		weight  *big.Int
		hasBase bool
	}

	ranked := make([]rankedPool, 0, len(pools))

	for _, p := range pools {
		hasBase := isAvalancheBaseToken(p.Token0, baseTokenSet) || isAvalancheBaseToken(p.Token1, baseTokenSet)

		// Try to get reserves for V2 pools to estimate liquidity
		weight := big.NewInt(1) // default weight
		if p.PoolType == 0 {
			reserves, err := s.getPoolReserves(ctx, p.Pool)
			if err == nil && reserves != nil {
				// Normalize both reserves to 18 decimals before summing.
				// Without normalization, high-decimal tokens dominate ranking.
				e18 := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
				r0Norm := new(big.Int).Set(reserves.Reserve0)
				if p.Decimals0 > 0 && p.Decimals0 < 18 {
					scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(18-p.Decimals0)), nil)
					r0Norm.Mul(r0Norm, scale)
				} else if p.Decimals0 > 18 {
					scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(p.Decimals0-18)), nil)
					r0Norm.Div(r0Norm, scale)
				}
				r1Norm := new(big.Int).Set(reserves.Reserve1)
				if p.Decimals1 > 0 && p.Decimals1 < 18 {
					scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(18-p.Decimals1)), nil)
					r1Norm.Mul(r1Norm, scale)
				} else if p.Decimals1 > 18 {
					scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(p.Decimals1-18)), nil)
					r1Norm.Div(r1Norm, scale)
				}
				_ = e18 // keep for clarity
				weight = new(big.Int).Add(r0Norm, r1Norm)
			}
		}

		// Base token pools get a 10x boost
		if hasBase {
			weight = new(big.Int).Mul(weight, big.NewInt(10))
		}

		ranked = append(ranked, rankedPool{
			pool:    p,
			weight:  weight,
			hasBase: hasBase,
		})
	}

	// Sort by weight descending (simple insertion sort for stability)
	for i := 1; i < len(ranked); i++ {
		for j := i; j > 0 && ranked[j].weight.Cmp(ranked[j-1].weight) > 0; j-- {
			ranked[j], ranked[j-1] = ranked[j-1], ranked[j]
		}
	}

	result := make([]DiscoveredPool, len(ranked))
	for i, r := range ranked {
		result[i] = r.pool
	}

	return result
}

// Existing Pools Query

// getExistingPools queries the contract for already registered pool addresses.
func (s *AvalanchePoolSyncer) getExistingPools(ctx context.Context) (map[common.Address]bool, error) {
	pools, err := s.loadRegisteredPools(ctx)
	if err != nil {
		return nil, fmt.Errorf("load registered pools: %w", err)
	}

	existing := make(map[common.Address]bool, len(pools))
	for _, p := range pools {
		existing[p.Pool] = true
	}

	return existing, nil
}

// DB Pool Sync

// SyncFromDBPools loads pool data from the DB and registers them in the Avalanche contract.
// This is faster than factory discovery because pools are already known from the scanner.
func (s *AvalanchePoolSyncer) SyncFromDBPools(ctx context.Context, dbPools []DBPool) error {
	if len(dbPools) == 0 {
		return fmt.Errorf("no DB pools provided")
	}

	logger.Info("Avalanche pool sync from DB started",
		logger.String("contract", s.contractAddr.Hex()),
		logger.Int("db_pools", len(dbPools)),
	)

	// Step 1: Load already-registered pools from contract
	existingPools, err := s.loadRegisteredPools(ctx)
	if err != nil {
		logger.Warn("Failed to load registered Avalanche pools, starting fresh", logger.Err(err))
	} else {
		s.registeredMu.Lock()
		for _, p := range existingPools {
			s.registered[p.Pool] = true
		}
		s.registeredMu.Unlock()

		// Populate poolToFactory for registered pools (same as SyncPools).
		s.poolToFactoryMu.Lock()
		for _, p := range existingPools {
			if _, exists := s.poolToFactory[p.Pool]; !exists {
				s.poolToFactory[p.Pool] = poolTypeToGenericName(p.PoolType)
			}
		}
		s.poolToFactoryMu.Unlock()

		logger.Info("Loaded existing registered Avalanche pools", logger.Int("count", len(existingPools)))
	}

	// Step 2: Convert DB pools to DiscoveredPool, filter valid ones
	baseSet := make(map[common.Address]bool, len(avalancheBaseTokens))
	for _, t := range avalancheBaseTokens {
		baseSet[t] = true
	}

	zeroAddr := common.Address{}
	var toRegister []DiscoveredPool
	skippedZero := 0
	skippedSame := 0
	skippedDex := 0
	skippedBase := 0
	skippedHoneypot := 0

	s.registeredMu.RLock()
	for _, dp := range dbPools {
		if !common.IsHexAddress(dp.PoolAddress) || !common.IsHexAddress(dp.Token0Address) || !common.IsHexAddress(dp.Token1Address) {
			continue
		}

		poolAddr := common.HexToAddress(dp.PoolAddress)
		if s.registered[poolAddr] {
			continue
		}

		token0 := common.HexToAddress(dp.Token0Address)
		token1 := common.HexToAddress(dp.Token1Address)

		if poolAddr == zeroAddr || token0 == zeroAddr || token1 == zeroAddr {
			skippedZero++
			continue
		}

		if token0 == token1 {
			skippedSame++
			continue
		}

		// Skip pools containing honeypot tokens.
		// Base/whitelisted tokens are NEVER checked — they are guaranteed good.
		// Only check non-base tokens against honeypot checker.
		t0isBase := baseSet[token0]
		t1isBase := baseSet[token1]
		if !t0isBase && s.isHoneypotToken(token0) {
			skippedHoneypot++
			continue
		}
		if !t1isBase && s.isHoneypotToken(token1) {
			skippedHoneypot++
			continue
		}

		poolType, known := avalancheDexNameToPoolType(dp.DEX)
		if !known {
			skippedDex++
			continue
		}

		dec0 := uint8(dp.Token0Decimals)
		dec1 := uint8(dp.Token1Decimals)
		// Use known decimals map before defaulting to 18.
		// USDC/USDT are 6 decimals; defaulting to 18 causes 1e12 mismatch in reserve calculations.
		if dec0 == 0 {
			if knownDec, ok := knownAvalancheDecimals[token0]; ok {
				dec0 = knownDec
			} else {
				dec0 = 18
			}
		}
		if dec1 == 0 {
			if knownDec, ok := knownAvalancheDecimals[token1]; ok {
				dec1 = knownDec
			} else {
				dec1 = 18
			}
		}

		// Accept pools with at least one base token (guaranteed good).
		// For non-base-token pools from DB: accept if they have known decimals.
		if !baseSet[token0] && !baseSet[token1] {
			if dp.Token0Decimals == 0 && dp.Token1Decimals == 0 {
				skippedBase++
				continue
			}
		}

		fee := uint32(dp.FeeBps)
		if poolType == 1 || poolType == 3 {
			// V3/Algebra: DB may store either bps (30) or raw V3 fee tier (3000).
			// The liquidity filter stores raw fee tier (3000); the discovery service stores bps (30).
			// V3 graph simulation and contract expect hundredths of bps (3000 = 0.3%).
			// Detect: if value ≤ 200, it's bps — convert. If > 200, it's already V3 scale.
			if fee > 0 && fee <= 200 {
				fee = fee * 100 // bps → V3 scale (30 → 3000)
			}
			if fee == 0 {
				fee = 3000 // default 0.3% for V3
			}
		} else {
			// V2/Solidly/LB use bps natively
			if fee == 0 {
				fee = 30 // default 0.3% for V2
			}
		}

		toRegister = append(toRegister, DiscoveredPool{
			Pool:      poolAddr,
			PoolType:  poolType,
			Token0:    token0,
			Token1:    token1,
			Decimals0: dec0,
			Decimals1: dec1,
			Fee:       fee,
			Factory:   dp.DEX,
		})

		if len(toRegister) >= maxAvalancheTotalRegistered {
			break
		}
	}
	s.registeredMu.RUnlock()

	logger.Info("Filtered Avalanche DB pools for registration",
		logger.Int("total_db", len(dbPools)),
		logger.Int("to_register", len(toRegister)),
		logger.Int("skipped_zero_addr", skippedZero),
		logger.Int("skipped_same_tokens", skippedSame),
		logger.Int("skipped_unknown_dex", skippedDex),
		logger.Int("skipped_no_base_token", skippedBase),
		logger.Int("skipped_honeypot", skippedHoneypot),
	)

	if len(toRegister) == 0 {
		logger.Info("No new Avalanche pools to register from DB")
		return nil
	}

	// Step 3: Register with retry-per-pool strategy
	registered := s.registerPoolsWithFallback(ctx, toRegister)

	s.registeredMu.RLock()
	finalCount := len(s.registered)
	s.registeredMu.RUnlock()

	logger.Info("Avalanche pool sync from DB complete",
		logger.Int("total_in_contract", finalCount),
		logger.Int("newly_registered", registered),
		logger.Int("attempted", len(toRegister)),
	)

	return nil
}

// SyncV3Pools discovers V3 pools from ALL V3 factories and registers
// any that are not yet in the contract. Called after SyncFromDBPools.
func (s *AvalanchePoolSyncer) SyncV3Pools(ctx context.Context) error {
	if limits.Get().Scanner.Discovery.SkipV3Pools {
		logger.Info("V3 pool sync disabled (skip_v3_pools=true)")
		return nil
	}
	// Collect ALL V3 factories
	var v3Factories []DEXFactory
	for _, f := range s.factories {
		if f.IsV3 {
			v3Factories = append(v3Factories, f)
		}
	}
	if len(v3Factories) == 0 {
		logger.Info("Avalanche: no V3 factories configured, skipping V3 sync")
		return nil
	}

	// Load expanded token config
	configPath := resolveAvalancheTokenConfigPath()
	loadedTokens := loadAvalancheTokens(configPath)

	var allDiscovered []DiscoveredPool
	for _, factory := range v3Factories {
		tokenCount := len(avalancheCommonTokens)
		if loadedTokens != nil {
			tokenCount = len(loadedTokens.all)
		}
		logger.Info("Avalanche: scanning V3 factory for sync",
			logger.String("factory", factory.Name),
			logger.Int("tokens", tokenCount),
			logger.Int("fee_tiers", len(factory.FeeTiers)),
		)

		discovered, err := s.discoverV3PoolsExpanded(ctx, factory, loadedTokens)
		if err != nil {
			logger.Warn("Avalanche: V3 factory scan failed, continuing",
				logger.String("factory", factory.Name),
				logger.String("error", err.Error()),
			)
			continue
		}

		logger.Info("Avalanche: V3 factory scan complete",
			logger.String("factory", factory.Name),
			logger.Int("pools_found", len(discovered)),
		)
		allDiscovered = append(allDiscovered, discovered...)
	}

	if len(allDiscovered) == 0 {
		logger.Info("Avalanche: no V3 pools found across all factories")
		return nil
	}

	// Filter out already-registered pools
	s.registeredMu.RLock()
	var toRegister []DiscoveredPool
	for _, p := range allDiscovered {
		if !s.registered[p.Pool] {
			toRegister = append(toRegister, p)
		}
	}
	s.registeredMu.RUnlock()

	if len(toRegister) == 0 {
		logger.Info("Avalanche: all V3 pools already registered",
			logger.Int("discovered", len(allDiscovered)),
		)
		return nil
	}

	logger.Info("Avalanche: registering V3 pools",
		logger.Int("discovered", len(allDiscovered)),
		logger.Int("new", len(toRegister)),
	)

	registered := s.registerPoolsWithFallback(ctx, toRegister)

	logger.Info("Avalanche V3 pool sync complete",
		logger.Int("registered", registered),
		logger.Int("attempted", len(toRegister)),
	)

	return nil
}

// Helper functions

// callAddressGetter calls a no-arg function returning address on a contract (Avalanche).
func (s *AvalanchePoolSyncer) callAddressGetter(ctx context.Context, target common.Address, parsedABI abi.ABI, methodName string) (common.Address, error) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return common.Address{}, fmt.Errorf("rate limit for %s: %w", methodName, err)
	}

	data, err := parsedABI.Pack(methodName)
	if err != nil {
		return common.Address{}, fmt.Errorf("pack %s: %w", methodName, err)
	}

	out, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &target,
		Data: data,
	})
	if err != nil {
		return common.Address{}, fmt.Errorf("call %s on %s: %w", methodName, target.Hex(), err)
	}

	results, err := parsedABI.Methods[methodName].Outputs.Unpack(out)
	if err != nil {
		return common.Address{}, fmt.Errorf("unpack %s: %w", methodName, err)
	}
	if len(results) == 0 {
		return common.Address{}, fmt.Errorf("%s returned empty", methodName)
	}

	addr, ok := results[0].(common.Address)
	if !ok {
		return common.Address{}, fmt.Errorf("%s result is not address", methodName)
	}
	return addr, nil
}

// makeAvalancheBaseTokenSet creates a set from avalancheBaseTokens for O(1) lookup.
func makeAvalancheBaseTokenSet() map[common.Address]struct{} {
	set := make(map[common.Address]struct{}, len(avalancheBaseTokens))
	for _, t := range avalancheBaseTokens {
		set[t] = struct{}{}
	}
	return set
}

// SetHoneypotChecker sets a callback that returns true if a token is a known honeypot.
// Used to skip registering pools with honeypot tokens.
func (s *AvalanchePoolSyncer) SetHoneypotChecker(fn func(chain, token string) bool) {
	s.honeypotCheckerMu.Lock()
	s.honeypotChecker = fn
	s.honeypotCheckerMu.Unlock()
}

// isHoneypotToken checks if a token is a known honeypot using the checker callback.
func (s *AvalanchePoolSyncer) isHoneypotToken(token common.Address) bool {
	s.honeypotCheckerMu.RLock()
	fn := s.honeypotChecker
	s.honeypotCheckerMu.RUnlock()
	if fn == nil {
		return false
	}
	return fn("avalanche", strings.ToLower(token.Hex()))
}

// QueryLBBaseFactors fetches baseFactor from getStaticFeeParameters() for all LB pools
// in the given pool list. Returns a map of poolIndex -> baseFactor.
// This is used to compute the real LB fee: feeBps = baseFactor * binStep / 10000.
// QueryLBBaseFactors fetches baseFactor for all LB pools using Multicall3.
// Returns map of poolIndex -> baseFactor (uint16).
func (s *AvalanchePoolSyncer) QueryLBBaseFactors(ctx context.Context, pools []OnchainPoolInfo) map[uint64]uint16 {
	result := make(map[uint64]uint16)

	// Collect LB pools
	type lbPool struct {
		Pool  common.Address
		Index uint64
	}
	var lbPools []lbPool
	for _, pool := range pools {
		if pool.PoolType == 4 && pool.Active {
			lbPools = append(lbPools, lbPool{Pool: pool.Pool, Index: pool.Index})
		}
	}
	if len(lbPools) == 0 {
		return result
	}

	// Parse Multicall3 ABI
	multicall3ABI, err := abi.JSON(strings.NewReader(`[{"inputs":[{"components":[{"name":"target","type":"address"},{"name":"allowFailure","type":"bool"},{"name":"callData","type":"bytes"}],"name":"calls","type":"tuple[]"}],"name":"aggregate3","outputs":[{"components":[{"name":"success","type":"bool"},{"name":"returnData","type":"bytes"}],"name":"returnData","type":"tuple[]"}],"stateMutability":"payable","type":"function"}]`))
	if err != nil {
		logger.Error("Avalanche: failed to parse multicall3 ABI (baseFactors)", logger.Err(err))
		return result
	}
	multicall3Addr := common.HexToAddress("0xcA11bde05977b3631167028862bE2a173976CA11")

	// Pre-encode getStaticFeeParameters calldata
	feeParamsData, err := s.lbPairABI.Pack("getStaticFeeParameters")
	if err != nil {
		logger.Error("Avalanche: failed to pack getStaticFeeParameters", logger.Err(err))
		return result
	}

	const batchSize = 300 // pools per multicall

	for batchStart := 0; batchStart < len(lbPools); batchStart += batchSize {
		batchEnd := batchStart + batchSize
		if batchEnd > len(lbPools) {
			batchEnd = len(lbPools)
		}
		batch := lbPools[batchStart:batchEnd]

		type call struct {
			Target       common.Address
			AllowFailure bool
			CallData     []byte
		}
		calls := make([]call, 0, len(batch))
		for _, p := range batch {
			calls = append(calls, call{Target: p.Pool, AllowFailure: true, CallData: feeParamsData})
		}

		mcData, packErr := multicall3ABI.Pack("aggregate3", calls)
		if packErr != nil {
			continue
		}

		if err := s.limiter.Wait(ctx); err != nil {
			break
		}

		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		mcOut, callErr := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
			To:   &multicall3Addr,
			Data: mcData,
		})
		cancel()
		if callErr != nil {
			logger.Warn("Avalanche: multicall error (baseFactors)", logger.Err(callErr))
			continue
		}

		mcResults, unpackErr := multicall3ABI.Methods["aggregate3"].Outputs.Unpack(mcOut)
		if unpackErr != nil || len(mcResults) == 0 {
			continue
		}

		resultsSlice, ok := mcResults[0].([]struct {
			Success    bool   `json:"success"`
			ReturnData []byte `json:"returnData"`
		})
		if !ok {
			continue
		}

		for i, p := range batch {
			if i >= len(resultsSlice) {
				break
			}
			res := resultsSlice[i]
			if !res.Success || len(res.ReturnData) < 32 {
				continue
			}

			// getStaticFeeParameters returns (uint16 baseFactor, ...)
			// baseFactor is the first uint16 in the first 32-byte slot
			bfBig := new(big.Int).SetBytes(res.ReturnData[:32])
			bf := uint16(bfBig.Uint64())
			if bf > 0 {
				result[p.Index] = bf
			}
		}
	}

	if len(result) > 0 {
		logger.Info("Avalanche: fetched LB baseFactor via multicall",
			logger.Int("count", len(result)),
		)
	}

	return result
}

// QueryLBBinData fetches multi-bin reserves for all LB pools using Multicall3.
// Batches getBin()/getActiveId()/getBinStep() calls into multicall aggregate3,
// reducing ~64K individual RPC calls to ~40-80 batched multicalls.
// Returns map of poolIndex -> *LBBinData.
func (s *AvalanchePoolSyncer) QueryLBBinData(ctx context.Context, pools []OnchainPoolInfo, binsPerSide int) map[uint64]*LBBinData {
	if binsPerSide <= 0 {
		binsPerSide = 7 // ±7 bins = 15 total per pool (enough for most swaps)
	}

	result := make(map[uint64]*LBBinData)

	// Collect LB pools
	type lbPoolInfo struct {
		Pool  common.Address
		Index uint64
	}
	var lbPools []lbPoolInfo
	for _, pool := range pools {
		if pool.PoolType == 4 && pool.Active {
			lbPools = append(lbPools, lbPoolInfo{Pool: pool.Pool, Index: pool.Index})
		}
	}

	logger.Info("Avalanche: starting LB bin data fetch (multicall)",
		logger.Int("lb_pools", len(lbPools)),
		logger.Int("bins_per_side", binsPerSide),
	)
	if len(lbPools) == 0 {
		return result
	}

	// Parse Multicall3 ABI
	multicall3ABI, err := abi.JSON(strings.NewReader(`[{"inputs":[{"components":[{"name":"target","type":"address"},{"name":"allowFailure","type":"bool"},{"name":"callData","type":"bytes"}],"name":"calls","type":"tuple[]"}],"name":"aggregate3","outputs":[{"components":[{"name":"success","type":"bool"},{"name":"returnData","type":"bytes"}],"name":"returnData","type":"tuple[]"}],"stateMutability":"payable","type":"function"}]`))
	if err != nil {
		logger.Error("Avalanche: failed to parse multicall3 ABI", logger.Err(err))
		return result
	}
	multicall3Addr := common.HexToAddress("0xcA11bde05977b3631167028862bE2a173976CA11")

	// Pre-encode calldata for getActiveId and getBinStep (same for all pools)
	getActiveIdData, err := s.lbPairABI.Pack("getActiveId")
	if err != nil {
		logger.Error("Avalanche: failed to pack getActiveId", logger.Err(err))
		return result
	}
	getBinStepData, err := s.lbPairABI.Pack("getBinStep")
	if err != nil {
		logger.Error("Avalanche: failed to pack getBinStep", logger.Err(err))
		return result
	}

	// PHASE 1: Batch fetch getActiveId + getBinStep for all LB pools
	// Each pool needs 2 calls, batch 200 pools per multicall = 400 sub-calls
	const phase1BatchSize = 200 // pools per multicall batch
	type phase1Result struct {
		ActiveID uint32
		BinStep  uint16
	}
	phase1 := make(map[uint64]*phase1Result) // poolIndex -> result

	startPhase1 := time.Now()
	for batchStart := 0; batchStart < len(lbPools); batchStart += phase1BatchSize {
		batchEnd := batchStart + phase1BatchSize
		if batchEnd > len(lbPools) {
			batchEnd = len(lbPools)
		}
		batch := lbPools[batchStart:batchEnd]

		// Build multicall calls: [getActiveId, getBinStep] per pool
		type call struct {
			Target       common.Address
			AllowFailure bool
			CallData     []byte
		}
		calls := make([]call, 0, len(batch)*2)
		for _, p := range batch {
			calls = append(calls, call{Target: p.Pool, AllowFailure: true, CallData: getActiveIdData})
			calls = append(calls, call{Target: p.Pool, AllowFailure: true, CallData: getBinStepData})
		}

		// Encode multicall
		mcData, packErr := multicall3ABI.Pack("aggregate3", calls)
		if packErr != nil {
			logger.Warn("Avalanche: multicall pack error (phase1)", logger.Err(packErr))
			continue
		}

		if err := s.limiter.Wait(ctx); err != nil {
			break
		}

		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		mcOut, callErr := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
			To:   &multicall3Addr,
			Data: mcData,
		})
		cancel()

		if callErr != nil {
			logger.Warn("Avalanche: multicall call error (phase1)",
				logger.Err(callErr),
				logger.Int("batch_start", batchStart),
			)
			continue
		}

		// Decode multicall results
		mcResults, unpackErr := multicall3ABI.Methods["aggregate3"].Outputs.Unpack(mcOut)
		if unpackErr != nil || len(mcResults) == 0 {
			logger.Warn("Avalanche: multicall unpack error (phase1)", logger.Err(unpackErr))
			continue
		}

		type mcReturnData struct {
			Success    bool
			ReturnData []byte
		}

		// aggregate3 returns []struct{bool,bytes}
		resultsSlice, ok := mcResults[0].([]struct {
			Success    bool   `json:"success"`
			ReturnData []byte `json:"returnData"`
		})
		if !ok {
			logger.Warn("Avalanche: multicall type assertion failed (phase1)")
			continue
		}

		// Parse pairs: [activeId, binStep] per pool
		for i, p := range batch {
			activeIdIdx := i * 2
			binStepIdx := i*2 + 1
			if activeIdIdx >= len(resultsSlice) || binStepIdx >= len(resultsSlice) {
				continue
			}

			activeIdRes := resultsSlice[activeIdIdx]
			binStepRes := resultsSlice[binStepIdx]

			if !activeIdRes.Success || !binStepRes.Success {
				continue
			}
			if len(activeIdRes.ReturnData) < 32 || len(binStepRes.ReturnData) < 32 {
				continue
			}

			// Decode activeId (uint24 packed in uint256)
			activeID := new(big.Int).SetBytes(activeIdRes.ReturnData[len(activeIdRes.ReturnData)-32:])
			// Decode binStep (uint16 packed in uint256)
			bsVal := new(big.Int).SetBytes(binStepRes.ReturnData[len(binStepRes.ReturnData)-32:])
			bs := uint16(bsVal.Uint64())
			if bs == 0 {
				continue
			}

			phase1[p.Index] = &phase1Result{
				ActiveID: uint32(activeID.Uint64()),
				BinStep:  bs,
			}
		}
	}

	logger.Info("Avalanche: phase1 (activeId+binStep) done",
		logger.Int("pools_ok", len(phase1)),
		logger.Int("total_lb", len(lbPools)),
		logger.String("elapsed", time.Since(startPhase1).Round(time.Millisecond).String()),
	)

	// PHASE 2: Batch fetch getBin() for bins around active ID
	// Batch up to 500 getBin calls per multicall
	const phase2BatchSize = 500 // getBin calls per multicall

	type binCallMeta struct {
		PoolIndex uint64
		BinID     uint32
	}

	// Build all getBin calls
	var allBinCalls []struct {
		Target       common.Address
		AllowFailure bool
		CallData     []byte
	}
	var allBinMeta []binCallMeta

	for _, p := range lbPools {
		pr, ok := phase1[p.Index]
		if !ok {
			continue
		}

		startBin := int64(pr.ActiveID) - int64(binsPerSide)
		if startBin < 0 {
			startBin = 0
		}
		endBin := int64(pr.ActiveID) + int64(binsPerSide)
		if endBin > 16777215 {
			endBin = 16777215
		}

		for binID := uint32(startBin); binID <= uint32(endBin); binID++ {
			getBinData, packErr := s.lbPairABI.Pack("getBin", new(big.Int).SetUint64(uint64(binID)))
			if packErr != nil {
				continue
			}

			allBinCalls = append(allBinCalls, struct {
				Target       common.Address
				AllowFailure bool
				CallData     []byte
			}{
				Target:       p.Pool,
				AllowFailure: true,
				CallData:     getBinData,
			})
			allBinMeta = append(allBinMeta, binCallMeta{
				PoolIndex: p.Index,
				BinID:     binID,
			})
		}
	}

	logger.Info("Avalanche: phase2 getBin calls prepared",
		logger.Int("total_calls", len(allBinCalls)),
		logger.Int("batches", (len(allBinCalls)+phase2BatchSize-1)/phase2BatchSize),
	)

	// Intermediate storage per pool
	type poolAccum struct {
		ActiveID uint32
		BinStep  uint16
		Bins     map[uint32]*LBBinReserves
		TotalX   *big.Int
		TotalY   *big.Int
	}
	poolAccums := make(map[uint64]*poolAccum)
	for idx, pr := range phase1 {
		poolAccums[idx] = &poolAccum{
			ActiveID: pr.ActiveID,
			BinStep:  pr.BinStep,
			Bins:     make(map[uint32]*LBBinReserves),
			TotalX:   new(big.Int),
			TotalY:   new(big.Int),
		}
	}

	startPhase2 := time.Now()
	binsLoaded := 0

	for batchStart := 0; batchStart < len(allBinCalls); batchStart += phase2BatchSize {
		batchEnd := batchStart + phase2BatchSize
		if batchEnd > len(allBinCalls) {
			batchEnd = len(allBinCalls)
		}

		batchCalls := allBinCalls[batchStart:batchEnd]
		batchMeta := allBinMeta[batchStart:batchEnd]

		mcData, packErr := multicall3ABI.Pack("aggregate3", batchCalls)
		if packErr != nil {
			logger.Warn("Avalanche: multicall pack error (phase2)", logger.Err(packErr))
			continue
		}

		if err := s.limiter.Wait(ctx); err != nil {
			break
		}

		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		mcOut, callErr := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
			To:   &multicall3Addr,
			Data: mcData,
		})
		cancel()

		if callErr != nil {
			logger.Warn("Avalanche: multicall call error (phase2)",
				logger.Err(callErr),
				logger.Int("batch_start", batchStart),
			)
			continue
		}

		mcResults, unpackErr := multicall3ABI.Methods["aggregate3"].Outputs.Unpack(mcOut)
		if unpackErr != nil || len(mcResults) == 0 {
			continue
		}

		resultsSlice, ok := mcResults[0].([]struct {
			Success    bool   `json:"success"`
			ReturnData []byte `json:"returnData"`
		})
		if !ok {
			continue
		}

		for i, meta := range batchMeta {
			if i >= len(resultsSlice) {
				break
			}
			res := resultsSlice[i]
			if !res.Success || len(res.ReturnData) < 64 {
				continue
			}

			// Decode getBin return: (uint128 binReserveX, uint128 binReserveY)
			resX := new(big.Int).SetBytes(res.ReturnData[:32])
			resY := new(big.Int).SetBytes(res.ReturnData[32:64])

			if resX.Sign() == 0 && resY.Sign() == 0 {
				continue
			}

			acc := poolAccums[meta.PoolIndex]
			if acc == nil {
				continue
			}

			acc.Bins[meta.BinID] = &LBBinReserves{
				BinID:    meta.BinID,
				ReserveX: resX,
				ReserveY: resY,
			}
			acc.TotalX.Add(acc.TotalX, resX)
			acc.TotalY.Add(acc.TotalY, resY)
			binsLoaded++
		}
	}

	// Build final results
	for idx, acc := range poolAccums {
		if len(acc.Bins) == 0 {
			continue
		}
		result[idx] = &LBBinData{
			ActiveID:  acc.ActiveID,
			BinStep:   acc.BinStep,
			Bins:      acc.Bins,
			TotalResX: acc.TotalX,
			TotalResY: acc.TotalY,
		}
	}

	logger.Info("Avalanche: LB bin data loaded via multicall",
		logger.Int("pools_with_bins", len(result)),
		logger.Int("total_bins", binsLoaded),
		logger.String("phase1_elapsed", time.Since(startPhase1).Round(time.Millisecond).String()),
		logger.String("phase2_elapsed", time.Since(startPhase2).Round(time.Millisecond).String()),
		logger.String("total_elapsed", time.Since(startPhase1).Round(time.Millisecond).String()),
	)

	return result
}

// isAvalancheBaseToken checks if a token is in the Avalanche base token set.
func isAvalancheBaseToken(token common.Address, baseSet map[common.Address]struct{}) bool {
	_, ok := baseSet[token]
	return ok
}

//  EVENT-BASED POOL DISCOVERY
//
//  Subscribe to PairCreated/PoolCreated events from known V2 factories via
//  WebSocket. This allows immediate discovery of new pools instead of waiting
//  for the next full sync cycle (which can take minutes).

// SubscribeNewPools listens for PairCreated/PoolCreated/LBPairCreated events from all known factories.
// New pools are added to the discovered map for the next sync registration cycle.
// If WebSocket subscription fails, falls back to periodic FilterLogs polling.
// Should be called in a goroutine after initial sync completes.
func (s *AvalanchePoolSyncer) SubscribeNewPools(ctx context.Context) {
	// Subscribe to ALL factory event types, not just V2 PairCreated.
	// V2: PairCreated(address indexed token0, address indexed token1, address pair, uint)
	pairCreatedTopic := common.HexToHash("0x0d3648bd0f6ba80134a33ba9275ac585d9d315f0ad8355cddefde31afa28d0e9")
	// V3: PoolCreated(address indexed token0, address indexed token1, uint24 indexed fee, int24 tickSpacing, address pool)
	poolCreatedV3Topic := common.HexToHash("0x783cca1c0412dd0d695e784568c96da2e9c22ff989357a2e8b1d9b2b4e6b7118")
	// TraderJoe LB: LBPairCreated(address indexed tokenX, address indexed tokenY, uint256 indexed binStep, address LBPair, uint256 pid)
	lbPairCreatedTopic := common.HexToHash("0x2c8d104b27c6b7f4492571f3f4b4b3230348b4eed1d260a5c4e14b73c825e70a")

	// Collect all factory addresses for the subscription filter
	factoryAddrs := make([]common.Address, 0, len(s.factories))
	factoryNameMap := make(map[common.Address]DEXFactory, len(s.factories))
	for _, f := range s.factories {
		factoryAddrs = append(factoryAddrs, f.Address)
		factoryNameMap[f.Address] = f
	}

	query := ethereum.FilterQuery{
		Addresses: factoryAddrs,
		Topics:    [][]common.Hash{{pairCreatedTopic, poolCreatedV3Topic, lbPairCreatedTopic}},
	}

	logsCh := make(chan types.Log, 64)
	sub, err := s.evmClient.SubscribeToLogs(ctx, query, logsCh)
	if err != nil {
		logger.Warn("Failed to subscribe to PairCreated events, falling back to polling",
			logger.Err(err),
		)
		s.pollNewPools(ctx, []common.Hash{pairCreatedTopic, poolCreatedV3Topic, lbPairCreatedTopic}, factoryAddrs, factoryNameMap)
		return
	}
	defer sub.Unsubscribe()

	logger.Info("Avalanche: subscribed to PairCreated events",
		logger.Int("factories", len(factoryAddrs)),
	)

	for {
		select {
		case <-ctx.Done():
			return
		case err := <-sub.Err():
			logger.Warn("PairCreated subscription error, falling back to polling",
				logger.Err(err),
			)
			// Fall back to polling on subscription failure
			s.pollNewPools(ctx, []common.Hash{pairCreatedTopic, poolCreatedV3Topic, lbPairCreatedTopic}, factoryAddrs, factoryNameMap)
			return
		case vLog := <-logsCh:
			if len(vLog.Topics) == 0 {
				continue
			}
			switch vLog.Topics[0] {
			case pairCreatedTopic:
				s.handlePairCreatedLog(vLog, factoryNameMap)
			case poolCreatedV3Topic:
				s.handlePoolCreatedV3Log(vLog, factoryNameMap)
			case lbPairCreatedTopic:
				s.handleLBPairCreatedLog(vLog, factoryNameMap)
			}
		}
	}
}

// pollNewPools is a fallback for subscribeNewPools when WebSocket subscription
// is unavailable. Polls FilterLogs every 30 seconds for PairCreated/PoolCreated/LBPairCreated events.
func (s *AvalanchePoolSyncer) pollNewPools(
	ctx context.Context,
	eventTopics []common.Hash,
	factoryAddrs []common.Address,
	factoryNameMap map[common.Address]DEXFactory,
) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	// Track last polled block to avoid reprocessing
	var lastBlock uint64

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pool := s.evmClient.GetPool()
			if pool == nil {
				continue
			}
			client, err := pool.GetClient()
			if err != nil {
				logger.Debug("pollNewPools: failed to get client", logger.Err(err))
				continue
			}

			header, err := client.HeaderByNumber(ctx, nil)
			if err != nil {
				logger.Debug("pollNewPools: failed to get latest block", logger.Err(err))
				continue
			}

			currentBlock := header.Number.Uint64()
			if lastBlock == 0 {
				// Start from 15 blocks ago (~30s on Avalanche)
				if currentBlock > 15 {
					lastBlock = currentBlock - 15
				}
			}
			if currentBlock <= lastBlock {
				continue
			}

			query := ethereum.FilterQuery{
				FromBlock: new(big.Int).SetUint64(lastBlock + 1),
				ToBlock:   new(big.Int).SetUint64(currentBlock),
				Addresses: factoryAddrs,
				Topics:    [][]common.Hash{eventTopics},
			}

			logs, err := client.FilterLogs(ctx, query)
			if err != nil {
				logger.Debug("pollNewPools: FilterLogs failed", logger.Err(err))
				continue
			}

			// dispatch by event topic
			pairCreatedTopic := eventTopics[0]
			poolCreatedV3Topic := eventTopics[1]
			lbPairCreatedTopic := eventTopics[2]
			for _, vLog := range logs {
				if len(vLog.Topics) == 0 {
					continue
				}
				switch vLog.Topics[0] {
				case pairCreatedTopic:
					s.handlePairCreatedLog(vLog, factoryNameMap)
				case poolCreatedV3Topic:
					s.handlePoolCreatedV3Log(vLog, factoryNameMap)
				case lbPairCreatedTopic:
					s.handleLBPairCreatedLog(vLog, factoryNameMap)
				}
			}

			lastBlock = currentBlock
		}
	}
}

// handlePairCreatedLog parses a PairCreated event log and adds the pool to discovered.
func (s *AvalanchePoolSyncer) handlePairCreatedLog(vLog types.Log, factoryNameMap map[common.Address]DEXFactory) {
	// PairCreated has 3 topics: [event_sig, token0, token1] and pair address in data
	if len(vLog.Topics) < 3 || len(vLog.Data) < 32 {
		return
	}

	token0 := common.BytesToAddress(vLog.Topics[1].Bytes())
	token1 := common.BytesToAddress(vLog.Topics[2].Bytes())
	pairAddr := common.BytesToAddress(vLog.Data[:32])

	factory, ok := factoryNameMap[vLog.Address]
	if !ok {
		return
	}

	logger.Info("New pool discovered via PairCreated event",
		logger.String("factory", factory.Name),
		logger.String("token0", token0.Hex()),
		logger.String("token1", token1.Hex()),
		logger.String("pair", pairAddr.Hex()),
		logger.Uint64("block", vLog.BlockNumber),
	)

	s.addDiscoveredPool(token0, token1, pairAddr, factory)
}

// handlePoolCreatedV3Log parses a V3 PoolCreated event and adds the pool to discovered.
// PoolCreated(address indexed token0, address indexed token1, uint24 indexed fee, int24 tickSpacing, address pool)
func (s *AvalanchePoolSyncer) handlePoolCreatedV3Log(vLog types.Log, factoryNameMap map[common.Address]DEXFactory) {
	// V3 PoolCreated has 4 topics: [event_sig, token0, token1, fee] and (tickSpacing, pool) in data
	if len(vLog.Topics) < 4 || len(vLog.Data) < 64 {
		return
	}

	token0 := common.BytesToAddress(vLog.Topics[1].Bytes())
	token1 := common.BytesToAddress(vLog.Topics[2].Bytes())
	// Pool address is in data[32:64] (second word, after tickSpacing)
	poolAddr := common.BytesToAddress(vLog.Data[32:64])

	factory, ok := factoryNameMap[vLog.Address]
	if !ok {
		return
	}

	logger.Info("New V3 pool discovered via PoolCreated event",
		logger.String("factory", factory.Name),
		logger.String("token0", token0.Hex()),
		logger.String("token1", token1.Hex()),
		logger.String("pool", poolAddr.Hex()),
		logger.Uint64("block", vLog.BlockNumber),
	)

	s.addDiscoveredPool(token0, token1, poolAddr, factory)
}

// handleLBPairCreatedLog parses a TraderJoe LB LBPairCreated event and adds the pool to discovered.
// LBPairCreated(address indexed tokenX, address indexed tokenY, uint256 indexed binStep, address LBPair, uint256 pid)
func (s *AvalanchePoolSyncer) handleLBPairCreatedLog(vLog types.Log, factoryNameMap map[common.Address]DEXFactory) {
	// LBPairCreated has 4 topics: [event_sig, tokenX, tokenY, binStep] and (LBPair, pid) in data
	if len(vLog.Topics) < 4 || len(vLog.Data) < 32 {
		return
	}

	tokenX := common.BytesToAddress(vLog.Topics[1].Bytes())
	tokenY := common.BytesToAddress(vLog.Topics[2].Bytes())
	// LBPair address is the first 32-byte word in data
	lbPairAddr := common.BytesToAddress(vLog.Data[:32])

	factory, ok := factoryNameMap[vLog.Address]
	if !ok {
		return
	}

	logger.Info("New LB pool discovered via LBPairCreated event",
		logger.String("factory", factory.Name),
		logger.String("tokenX", tokenX.Hex()),
		logger.String("tokenY", tokenY.Hex()),
		logger.String("pair", lbPairAddr.Hex()),
		logger.Uint64("block", vLog.BlockNumber),
	)

	s.addDiscoveredPool(tokenX, tokenY, lbPairAddr, factory)
}

// addDiscoveredPool adds a newly discovered pool to the discovered map.
// It checks base token eligibility, honeypot status, and deduplicates against already-registered pools.
func (s *AvalanchePoolSyncer) addDiscoveredPool(token0, token1, pairAddr common.Address, factory DEXFactory) {
	// Check if at least one token is a base token (worth flash-loaning)
	baseSet := make(map[common.Address]struct{}, len(avalancheBaseTokens))
	for _, t := range avalancheBaseTokens {
		baseSet[t] = struct{}{}
	}
	t0isBase := isAvalancheBaseToken(token0, baseSet)
	t1isBase := isAvalancheBaseToken(token1, baseSet)
	if !t0isBase && !t1isBase {
		return
	}

	// Check honeypot status for non-base tokens during pool discovery.
	// Base/whitelisted tokens are guaranteed safe — only check non-base tokens.
	if !t0isBase && s.isHoneypotToken(token0) {
		logger.Debug("Skipping discovered pool — token0 is honeypot",
			logger.String("pair", pairAddr.Hex()),
			logger.String("token0", token0.Hex()),
			logger.String("factory", factory.Name),
		)
		return
	}
	if !t1isBase && s.isHoneypotToken(token1) {
		logger.Debug("Skipping discovered pool — token1 is honeypot",
			logger.String("pair", pairAddr.Hex()),
			logger.String("token1", token1.Hex()),
			logger.String("factory", factory.Name),
		)
		return
	}

	// Check if already registered
	s.registeredMu.RLock()
	if s.registered[pairAddr] {
		s.registeredMu.RUnlock()
		return
	}
	s.registeredMu.RUnlock()

	// Resolve decimals (use cache or known values)
	dec0 := knownAvalancheDecimals[token0]
	dec1 := knownAvalancheDecimals[token1]
	if dec0 == 0 {
		dec0 = 18 // default
	}
	if dec1 == 0 {
		dec1 = 18 // default
	}

	pool := DiscoveredPool{
		Pool:      pairAddr,
		PoolType:  factory.PoolType,
		Token0:    token0,
		Token1:    token1,
		Decimals0: dec0,
		Decimals1: dec1,
		Fee:       factory.Fee,
		Factory:   factory.Name,
	}

	s.discoveredMu.Lock()
	if _, exists := s.discovered[pairAddr]; !exists {
		s.discovered[pairAddr] = pool
		logger.Info("Pool added to discovery queue via event",
			logger.String("pair", pairAddr.Hex()),
			logger.String("factory", factory.Name),
		)
	}
	s.discoveredMu.Unlock()
}

// avalancheDexNameToPoolType maps Avalanche DEX names to contract PoolType enum.
//
//	0=V2, 1=V3, 4=LB
func avalancheDexNameToPoolType(dex string) (uint8, bool) {
	dex = strings.ToLower(dex)
	switch {
	// V2-style AMMs
	case dex == "traderjoe_v2_avax" || dex == "traderjoe" || dex == "traderjoe_v2" ||
		dex == "pangolin" || dex == "sushiswap_avax" || dex == "sushiswap" ||
		dex == "uniswap_v2_avax" || dex == "uniswap_v2":
		return 0, true
	// V3-style concentrated liquidity
	case dex == "uniswap_v3_avax" || dex == "uniswap_v3" ||
		dex == "kyberswap_elastic_avax" || dex == "kyberswap_elastic" ||
		dex == "pancakeswap_v3_avax" || dex == "sushiswap_v3_avax":
		return 1, true
	// Solidly (ve(3,3))
	case dex == "pharaoh_avax" || dex == "pharaoh":
		return 2, true
	// LiquidityBook
	case dex == "traderjoe_lb_avax" || dex == "traderjoe_lb":
		return 4, true
	default:
		// Also try the global mapper as fallback
		return dexNameToPoolType(dex)
	}
}
