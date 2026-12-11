package scanner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	solanago "github.com/gagliardetto/solana-go"
	"github.com/shopspring/decimal"
	"github.com/xssnick/tonutils-go/address"

	bcommon "neuroarb/internal/blockchain/common"
	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/blockchain/evm/contracts"
	"neuroarb/internal/blockchain/evm/dex"
	"neuroarb/internal/blockchain/solana"
	solanadex "neuroarb/internal/blockchain/solana/dex"
	"neuroarb/internal/blockchain/ton"
	tondex "neuroarb/internal/blockchain/ton/dex"
	"neuroarb/internal/config"
	"neuroarb/internal/detector"
	"neuroarb/internal/limits"
	"neuroarb/internal/state"
	"neuroarb/internal/storage/postgres"
	"neuroarb/internal/streaming"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"

	"golang.org/x/time/rate"
)

// TON address constants for cross-DEX normalization
const (
	// tonNativeAddr is the canonical native TON address used by DeDust
	tonNativeAddr = "EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c"
	// stonfiPTONAddr is the pTON (proxy TON) address used by STON.fi
	stonfiPTONAddr = "EQCM3B12QK1e4yZSf8GtBRT0aLMNyEsBc_DhVfRRtOEffLez"
)

var (
	v3PoolCreatedTopic      = crypto.Keccak256Hash([]byte("PoolCreated(address,address,uint24,int24,address)"))
	algebraPoolCreatedTopic = crypto.Keccak256Hash([]byte("PoolCreated(address,address,address)"))
	algebraPoolTopic        = crypto.Keccak256Hash([]byte("Pool(address,address,address)"))
	v2PairCreatedTopic      = crypto.Keccak256Hash([]byte("PairCreated(address,address,address,uint256)"))
)

// normalizeTONNativeAddr replaces STON.fi pTON address with canonical native TON address.
// This ensures cross-DEX pair matching works (DeDust uses native, STON.fi uses pTON).
func normalizeTONNativeAddr(addr string) string {
	if addr == stonfiPTONAddr {
		return tonNativeAddr
	}
	return addr
}

// toSTONfiAddr converts canonical native TON address to STON.fi pTON address for API queries.
func toSTONfiAddr(addr string) string {
	if addr == tonNativeAddr {
		return stonfiPTONAddr
	}
	return addr
}

// tokenCacheKey builds a cache key for token symbols/decimals.
// Only EVM addresses (0x...) are lowercased — they are case-insensitive hex.
// TON (Base64) and Solana (Base58) addresses are case-sensitive and preserved.
func tokenCacheKey(chain, addr string) string {
	if strings.HasPrefix(addr, "0x") || strings.HasPrefix(addr, "0X") {
		return strings.ToLower(chain + ":" + addr)
	}
	return chain + ":" + addr
}

// parseTONAddress parses a TON address string into an address.Address
func parseTONAddress(addrStr string) (*address.Address, error) {
	return address.ParseAddr(addrStr)
}

func isRateLimitError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "429") ||
		strings.Contains(msg, "rate limit") ||
		strings.Contains(msg, "limit reached") ||
		strings.Contains(msg, "too many requests") ||
		strings.Contains(msg, "limit exceeded")
}

func minUint64(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}

// truncAddr safely truncates a token address for logging.
// Prevents index-out-of-bounds panic on short addresses.
func truncAddr(addr string, maxLen int) string {
	if len(addr) <= maxLen {
		return addr
	}
	return addr[:maxLen] + "..."
}

// Event signatures
var (
	// Uniswap V2 Sync event
	syncEventSig = crypto.Keccak256Hash([]byte("Sync(uint112,uint112)"))
	// Uniswap V2 Swap event
	swapV2EventSig = crypto.Keccak256Hash([]byte("Swap(address,uint256,uint256,uint256,uint256,address)"))
	// Uniswap V3 Swap event
	swapV3EventSig = crypto.Keccak256Hash([]byte("Swap(address,address,int256,int256,uint160,uint128,int24)"))
)

// Scanner handles real-time data ingestion from blockchain
type Scanner struct {
	config *config.Config

	// Blockchain clients
	tonClient    *ton.TONClient
	evmClients   map[string]*evm.EVMClient
	solanaClient *solana.SolanaClient

	// DEX clients (written during init, read-only after Start)
	tonDEXes    map[string]tondex.DEXClient
	evmDEXes    map[string]map[string]dex.DEXClient // INIT-ONLY: do NOT write after Start()
	solanaDEXes map[string]solanadex.DEXClient

	// TON real-time scanner (uses TransactionWatcher via LiteClient)
	tonScanner *TONScanner

	// StreamManager for QuickNode Streams (push-based events)
	streamManager *streaming.StreamManager

	// State manager
	state *state.StateManager

	// Detector for registering arbitrage pairs
	detector *detector.Detector

	// PostgreSQL pool cache (instant startup)
	poolRepo   *postgres.PoolRepository
	poolWriter *postgres.PoolWriter

	// Scan targets
	targets      map[string][]*ScanTarget
	targetsIndex map[string]*ScanTarget // O(1) lookup: chain:poolAddr -> target
	targetsMu    sync.RWMutex
	targetCount  int

	// Token decimals cache (avoid hardcoded decimals)
	decimalsCache   map[string]uint8 // key: chain:tokenAddress
	decimalsCacheMu sync.RWMutex

	// Token symbol cache: "chain:address" -> "USDT"
	symbolsCache   map[string]string
	symbolsCacheMu sync.RWMutex

	// Event channels
	priceUpdates    chan *PriceUpdate
	reservesUpdates chan *ReservesUpdate
	gasUpdates      chan *GasUpdate
	swapEvents      chan *SwapEvent

	// Subscriptions
	subscriptions   map[string]ethereum.Subscription
	subscriptionsMu sync.Mutex

	// Stats
	stats   ScannerStats
	statsMu sync.RWMutex

	// Discovery status
	discovery   DiscoveryStatus
	discoveryMu sync.RWMutex

	// Status broadcast channel (for WebSocket)
	statusBroadcast chan *ScannerStatus

	// DeDust token pairs with original case-sensitive addresses
	dedustPairs   [][2]string
	dedustPairsMu sync.RWMutex

	// Pool discovery callback for Brain integration
	onPoolDiscovered func(chain, address, dex, token0, token1 string, liquidity decimal.Decimal)
	poolCallbackMu   sync.RWMutex

	// Swap data callback for Brain ML integration
	onSwapData func(chain, dex, pool, token0, token1 string, reserve0, reserve1 *big.Int, token0Dec, token1Dec int, blockNum uint64, txHash string)
	swapDataMu sync.RWMutex

	// Yellowstone active flag: when true, skip individual Solana WS subscriptions
	// because Yellowstone programSubscribe handles all account updates.
	yellowstoneActive atomic.Bool

	// Dynamic pool discovery from live Sync events.
	// Instead of scanning first N pairs by index (which misses popular pairs on large DEXes),
	// we learn pools dynamically: any Sync event from an unknown pool triggers token query +
	// cross-DEX lookup. This feeds both direct arb (same pair on 2+ DEXes) and triangular arb
	// (token graph enrichment). Filters (liquidity, slippage, spread) are applied by detector.
	discoveredPools sync.Map      // "chain:poolAddr" → struct{} — prevents re-querying
	discoverySem    chan struct{} // limits concurrent discovery goroutines (RPC rate control)
	discoveredCount atomic.Int64  // total discovered pools counter

	// Rate limiters for RPC calls (replaces time.Sleep in hot paths)
	batchRateLimiter     *rate.Limiter // EVM batch polling: limits batches/sec
	discoveryRateLimiter *rate.Limiter // Pool discovery RPC calls: limits req/sec
	tonAPIRateLimiter    *rate.Limiter // TON REST API calls: limits req/sec
	tonMetadataLimiter   *rate.Limiter // TonAPI jetton metadata lookups: max 2 req/sec
	tonSymbolLimiter     *rate.Limiter // TonAPI symbol resolution: max 3 req/sec
	jupiterSymbolLimiter *rate.Limiter // Jupiter token API: max 5 req/sec

	// Set of tokens where symbol lookup already failed (avoid repeated HTTP calls)
	symbolNotFound sync.Map // "chain:address" -> struct{}

	// HTTP client for symbol resolution (short timeout)
	symbolHTTPClient *http.Client

	// CoinGecko native token price cache (replaces hardcoded $2500 ETH etc.)
	nativePriceCache     sync.Map      // currency → cachedNativePrice{price, fetchedAt}
	coinGeckoRateLimiter *rate.Limiter // max 1 req/3s (free tier limit)

	// Honeypot/tax token filter: returns true if token is unsafe (skip pool)
	honeypotChecker   func(chain, token string) bool
	honeypotCheckerMu sync.RWMutex

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	running atomic.Bool
}

// NewScanner creates a new scanner instance
func NewScanner(
	cfg *config.Config,
	tonClient *ton.TONClient,
	evmClients map[string]*evm.EVMClient,
	solanaClient *solana.SolanaClient,
	stateManager *state.StateManager,
) *Scanner {
	ctx, cancel := context.WithCancel(context.Background())
	delayMs := limits.Get().Scanner.Discovery.RateDelayMs
	if delayMs <= 0 {
		delayMs = 100
	}

	s := &Scanner{
		config:          cfg,
		tonClient:       tonClient,
		evmClients:      evmClients,
		solanaClient:    solanaClient,
		state:           stateManager,
		tonDEXes:        make(map[string]tondex.DEXClient),
		evmDEXes:        make(map[string]map[string]dex.DEXClient),
		solanaDEXes:     make(map[string]solanadex.DEXClient),
		targets:         make(map[string][]*ScanTarget),
		targetsIndex:    make(map[string]*ScanTarget, 100000), // O(1) lookup pre-allocated
		decimalsCache:   make(map[string]uint8, 1000),         // Pre-allocate for known tokens
		symbolsCache:    make(map[string]string, 500),         // Pre-allocate for known symbols
		priceUpdates:    make(chan *PriceUpdate, 50000),       // Large enough for all pools per scan cycle
		reservesUpdates: make(chan *ReservesUpdate, 2000),     // Reduced from 10000
		gasUpdates:      make(chan *GasUpdate, 500),           // Reduced from 1000
		swapEvents:      make(chan *SwapEvent, 2000),          // Reduced from 10000
		subscriptions:   make(map[string]ethereum.Subscription),
		statusBroadcast: make(chan *ScannerStatus, 50), // Reduced from 100
		discovery: DiscoveryStatus{
			Phase:         "idle",
			ChainProgress: make(map[string]*ChainDiscovery),
		},
		ctx:    ctx,
		cancel: cancel,
		// Rate limiters: replace time.Sleep with controlled rate limiting
		batchRateLimiter:     rate.NewLimiter(rate.Every(50*time.Millisecond), 1), // ~20 batches/sec
		discoveryRateLimiter: rate.NewLimiter(rate.Every(time.Duration(delayMs)*time.Millisecond), 1),
		tonAPIRateLimiter:    rate.NewLimiter(rate.Every(50*time.Millisecond), 1), // ~20 req/sec for TON APIs
		tonMetadataLimiter:   rate.NewLimiter(rate.Limit(2), 1),                   // max 2 req/sec for TonAPI jetton metadata
		tonSymbolLimiter:     rate.NewLimiter(rate.Limit(3), 1),                   // max 3 req/sec for TonAPI symbol resolution
		jupiterSymbolLimiter: rate.NewLimiter(rate.Limit(5), 1),                   // max 5 req/sec for Jupiter token API
		symbolHTTPClient: &http.Client{
			Timeout: 5 * time.Second,
		},
		coinGeckoRateLimiter: rate.NewLimiter(rate.Every(3*time.Second), 1), // CoinGecko free tier: 1 req/3s
	}

	// Pre-populate known token decimals for common tokens
	s.initKnownDecimals()

	// Pre-populate known token symbols for common tokens
	s.initKnownSymbols()

	// Initialize dynamic discovery semaphore: max 2 concurrent discovery goroutines.
	// Each goroutine does ~3-7 RPC calls (token0, token1, getPair per DEX).
	// Dynamic discovery concurrency: 10 goroutines for faster pool discovery.
	// RPC rate limiting is handled by provider layer (QuickNode 25rps + Alchemy 25rps).
	semSize := limits.Get().Scanner.Discovery.Semaphore
	if semSize <= 0 {
		semSize = 2
	}
	s.discoverySem = make(chan struct{}, semSize)
	for i := 0; i < semSize; i++ {
		s.discoverySem <- struct{}{}
	}

	return s
}

// initKnownDecimals pre-populates known token decimals
// Avoid hardcoded 18 decimals - many tokens have different decimals
func (s *Scanner) initKnownDecimals() {
	// BSC tokens
	s.decimalsCache["bsc:0x55d398326f99059ff775485246999027b3197955"] = 18 // USDT
	s.decimalsCache["bsc:0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d"] = 18 // USDC
	s.decimalsCache["bsc:0xe9e7cea3dedca5984780bafc599bd69add087d56"] = 18 // BUSD
	s.decimalsCache["bsc:0xbb4cdb9cbd36b01bd1cbaebf2de08d9173bc095c"] = 18 // WBNB
	s.decimalsCache["bsc:0x7130d2a12b9bcbfae4f2634d864a1ee1ce3ead9c"] = 18 // BTCB
	s.decimalsCache["bsc:0x2170ed0880ac9a755fd29b2688956bd959f933f8"] = 18 // ETH

	// Arbitrum tokens
	s.decimalsCache["arbitrum:0xfd086bc7cd5c481dcc9c85ebe478a1c0b69fcbb9"] = 6  // USDT (6 decimals!)
	s.decimalsCache["arbitrum:0xaf88d065e77c8cc2239327c5edb3a432268e5831"] = 6  // USDC (6 decimals!)
	s.decimalsCache["arbitrum:0xff970a61a04b1ca14834a43f5de4533ebddb5cc8"] = 6  // USDC.e (6 decimals!)
	s.decimalsCache["arbitrum:0x82af49447d8a07e3bd95bd0d56f35241523fbab1"] = 18 // WETH
	s.decimalsCache["arbitrum:0x2f2a2543b76a4166549f7aab2e75bef0aefc5b0f"] = 8  // WBTC (8 decimals!)
	s.decimalsCache["arbitrum:0xda10009cbd5d07dd0cecc66161fc93d7c9000da1"] = 18 // DAI

	// Base tokens
	s.decimalsCache["base:0x833589fcd6edb6e08f4c7c32d4f71b54bda02913"] = 6  // USDC
	s.decimalsCache["base:0xd9aaec86b65d86f6a7b5b1b0c42ffa531710b6ca"] = 6  // USDbC
	s.decimalsCache["base:0x4200000000000000000000000000000000000006"] = 18 // WETH
	s.decimalsCache["base:0x50c5725949a6f0c72e6c4a641f24049a917db0cb"] = 18 // DAI
	s.decimalsCache["base:0x2ae3f1ec7f1f5012cfeab0185bfc7aa3cf0dec22"] = 18 // cbETH
	s.decimalsCache["base:0xc1cba3fcea344f92d9239c08c0568f6f2f0ee452"] = 18 // wstETH
	s.decimalsCache["base:0xcbb7c0000ab88b473b1f5afd9ef808440eed33bf"] = 8  // cbBTC
	s.decimalsCache["base:0x940181a94a35a4569e4529a3cdfb74e38fd98631"] = 18 // AERO
	s.decimalsCache["base:0x4ed4e862860bed51a9570b96d89af5e1b0efefed"] = 18 // DEGEN
	s.decimalsCache["base:0x0b3e328455c4059eeb9e3f84b5543f74e24e7e1b"] = 18 // VIRTUAL
	s.decimalsCache["base:0xfde4c96c8593536e31f229ea8f37b2ada2699bb2"] = 6  // USDT

	// Avalanche C-Chain tokens
	s.decimalsCache["avalanche:0xb31f66aa3c1e785363f0875a1b74e27b85fd66c7"] = 18 // WAVAX
	s.decimalsCache["avalanche:0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e"] = 6  // USDC
	s.decimalsCache["avalanche:0x9702230a8ea53601f5cd2dc00fdbc13d4df4a8c7"] = 6  // USDT
	s.decimalsCache["avalanche:0xa7d7079b0fead91f3e65f86e8915cb59c1a4c664"] = 6  // USDC.e
	s.decimalsCache["avalanche:0xc7198437980c041c805a1edcba50c1ce5db95118"] = 6  // USDT.e
	s.decimalsCache["avalanche:0x49d5c2bdffac6ce2bfdb6640f4f80f226bc10bab"] = 18 // WETH.e
	s.decimalsCache["avalanche:0x50b7545627a5162f82a992c33b87adc75187b218"] = 8  // WBTC.e
	s.decimalsCache["avalanche:0xd586e7f844cea2f87f50152665bcbc2c279d8d70"] = 18 // DAI.e
	s.decimalsCache["avalanche:0x6e84a6216ea6dacc71ee8e6b0a5b7322eebc0fdd"] = 18 // JOE
	s.decimalsCache["avalanche:0x63a72806098bd3d9520cc43356dd78afe5d386d9"] = 18 // AAVE

	// TON tokens (jettons) - most have 9 decimals, but some differ
	// TON native coin and most jettons use 9 decimals
	s.decimalsCache["ton:EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c"] = 9 // TON (native)
	s.decimalsCache["ton:EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs"] = 6 // USDT on TON (6 decimals!)
	s.decimalsCache["ton:EQB-MPwrd1G6WKNkLz_VnV6WqBDd142KMQv-g1O-8QUA3728"] = 6 // USDC on TON (6 decimals!)
	s.decimalsCache["ton:EQAvlWFDxGF2lXm67y4yzC17wYKD9A0guwPkMs1gOsM__NOT"] = 9 // NOT
	s.decimalsCache["ton:EQCvxJy4eG8hyHBFsZ7DUdtfLLgJKEL6LfC5bUq3s3NE4BtR"] = 9 // STON
	s.decimalsCache["ton:EQBlqsm144Dq6SjbPI4jjZvA1hqTIP3CvHovbIfW_t-SCALE"] = 9 // SCALE
	s.decimalsCache["ton:EQDTqZ0_XHRdW1g5fvvXc_Lfx3L1ysQJ4zglL4e7BnN5cPbQ"] = 9 // JETTON
	s.decimalsCache["ton:EQCM3B12QK1e4yZSf8GtBRT0aLMNyEsBc_DhVfRRtOEffLez"] = 9 // pTON (STON.fi wrapped)

	logger.Info("Initialized known token decimals cache",
		logger.Int("count", len(s.decimalsCache)),
	)
}

// initKnownSymbols pre-populates known token symbols for common tokens.
// Provides human-readable names immediately without RPC calls.
func (s *Scanner) initKnownSymbols() {
	// BSC tokens
	s.symbolsCache["bsc:0x55d398326f99059ff775485246999027b3197955"] = "USDT"
	s.symbolsCache["bsc:0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d"] = "USDC"
	s.symbolsCache["bsc:0xe9e7cea3dedca5984780bafc599bd69add087d56"] = "BUSD"
	s.symbolsCache["bsc:0xbb4cdb9cbd36b01bd1cbaebf2de08d9173bc095c"] = "WBNB"
	s.symbolsCache["bsc:0x7130d2a12b9bcbfae4f2634d864a1ee1ce3ead9c"] = "BTCB"
	s.symbolsCache["bsc:0x2170ed0880ac9a755fd29b2688956bd959f933f8"] = "ETH"
	s.symbolsCache["bsc:0x1d2f0da169ceb9fc7b3144628db156f3f6c60dbe"] = "XRP"
	s.symbolsCache["bsc:0x0e09fabb73bd3ade0a17ecc321fd13a19e81ce82"] = "CAKE"
	s.symbolsCache["bsc:0x1af3f329e8be154074d8769d1ffa4ee058b1dbc3"] = "DAI"

	// Arbitrum tokens
	s.symbolsCache["arbitrum:0xfd086bc7cd5c481dcc9c85ebe478a1c0b69fcbb9"] = "USDT"
	s.symbolsCache["arbitrum:0xaf88d065e77c8cc2239327c5edb3a432268e5831"] = "USDC"
	s.symbolsCache["arbitrum:0xff970a61a04b1ca14834a43f5de4533ebddb5cc8"] = "USDC.e"
	s.symbolsCache["arbitrum:0x82af49447d8a07e3bd95bd0d56f35241523fbab1"] = "WETH"
	s.symbolsCache["arbitrum:0x2f2a2543b76a4166549f7aab2e75bef0aefc5b0f"] = "WBTC"
	s.symbolsCache["arbitrum:0xda10009cbd5d07dd0cecc66161fc93d7c9000da1"] = "DAI"
	s.symbolsCache["arbitrum:0x912ce59144191c1204e64559fe8253a0e49e6548"] = "ARB"
	s.symbolsCache["arbitrum:0x5979d7b546e38e414f7e9822514be443a4800529"] = "wstETH"

	// TON tokens (jettons)
	s.symbolsCache["ton:EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c"] = "TON"
	s.symbolsCache["ton:EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs"] = "USDT"
	s.symbolsCache["ton:EQB-MPwrd1G6WKNkLz_VnV6WqBDd142KMQv-g1O-8QUA3728"] = "USDC"
	s.symbolsCache["ton:EQBynBO23ywHy_CgarY9NK9FTz0yDsG82PtcbSTQgGoXwiuA"] = "USDC"
	s.symbolsCache["ton:EQAvlWFDxGF2lXm67y4yzC17wYKD9A0guwPkMs1gOsM__NOT"] = "NOT"
	s.symbolsCache["ton:EQBlqsm144Dq6SjbPI4jjZvA1hqTIP3CvHovbIfW_t-SCALE"] = "SCALE"
	s.symbolsCache["ton:EQCvxJy4eG8hyHBFsZ7DUdtfLLgJKEL6LfC5bUq3s3NE4BtR"] = "STON"
	s.symbolsCache["ton:EQCM3B12QK1e4yZSf8GtBRT0aLMNyEsBc_DhVfRRtOEffLez"] = "pTON"
	s.symbolsCache["ton:EQDTqZ0_XHRdW1g5fvvXc_Lfx3L1ysQJ4zglL4e7BnN5cPbQ"] = "JETTON"
	s.symbolsCache["ton:EQA2kCVNwVsil2EM2mB0SkXytxCqWFXf9tAemCt4S0f-iGcc"] = "RAFF"
	s.symbolsCache["ton:EQBl3gg6AAh8XH0VJ6fVPb7v6uNr6Fj7bMYhnAW7K0YQ-J68"] = "KINGY"
	s.symbolsCache["ton:EQD-cvR0Nz6XAyRBvbhz-abTrRC6sI5tvHvvpeQraV9UAAD7"] = "CATI"
	s.symbolsCache["ton:EQCzR0xHq1aa-gtKdDsZTIYN1L5ASDbnNzSDzBeBzRta9ay6"] = "GRAM"
	s.symbolsCache["ton:EQBhI4NZ7wI257QnPpY6SI9wZmFTX-8nEqyMAvapaynBu8Z5"] = "DFC"
	s.symbolsCache["ton:EQDjlHCmMGzlU04l7Dk2opXmPcOqV05-uXfPcccotmBSCoJW"] = "STON"
	s.symbolsCache["ton:EQBpGe02gfS7GRYRfX3WVWbAYQOf7XhemeWQaWya-VX1VdSO"] = "HMSTR"
	s.symbolsCache["ton:EQD0KpcRMh-sKO2z5-vOjgvFjTT58tO-2Nmvxqg5ocFQFtWz"] = "PUNK"
	s.symbolsCache["ton:EQBxVlCHfactHMnPj-yp-5hZkb4r7txhjwx02rNDNlQSTc0g"] = "JETTON"
	s.symbolsCache["ton:EQC_1YoM8RBixN95lz7odcF3Vrkc_N8Ne7gQi7Abtlet_Efi"] = "DUREV"
	s.symbolsCache["ton:EQDgCGCHnkPl3FlFSg3fy2GzFi9Xmr4SCMmM8A0lLljB-YAp"] = "FISH"
	s.symbolsCache["ton:EQClhGSBB-HW1-RNrnK43bub3MdykbMBMlHM0dS4mOi0t7A0"] = "UP"
	s.symbolsCache["ton:EQCTp5cUTMCg2KkwEYGbVPRJx79sEWbX3XixC7QFIfgn_JUP"] = "WALL"

	// Base tokens
	s.symbolsCache["base:0x4200000000000000000000000000000000000006"] = "WETH"
	s.symbolsCache["base:0x833589fcd6edb6e08f4c7c32d4f71b54bda02913"] = "USDC"
	s.symbolsCache["base:0xd9aaec86b65d86f6a7b5b1b0c42ffa531710b6ca"] = "USDbC"
	s.symbolsCache["base:0x50c5725949a6f0c72e6c4a641f24049a917db0cb"] = "DAI"
	s.symbolsCache["base:0x2ae3f1ec7f1f5012cfeab0185bfc7aa3cf0dec22"] = "cbETH"
	s.symbolsCache["base:0xc1cba3fcea344f92d9239c08c0568f6f2f0ee452"] = "wstETH"
	s.symbolsCache["base:0xcbb7c0000ab88b473b1f5afd9ef808440eed33bf"] = "cbBTC"
	s.symbolsCache["base:0x940181a94a35a4569e4529a3cdfb74e38fd98631"] = "AERO"
	s.symbolsCache["base:0x4ed4e862860bed51a9570b96d89af5e1b0efefed"] = "DEGEN"
	s.symbolsCache["base:0x532f27101965dd16442e59d40670faf5ebb142e4"] = "BRETT"
	s.symbolsCache["base:0x0b3e328455c4059eeb9e3f84b5543f74e24e7e1b"] = "VIRTUAL"
	s.symbolsCache["base:0xfde4c96c8593536e31f229ea8f37b2ada2699bb2"] = "USDT"

	// Avalanche C-Chain tokens
	s.symbolsCache["avalanche:0xb31f66aa3c1e785363f0875a1b74e27b85fd66c7"] = "WAVAX"
	s.symbolsCache["avalanche:0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e"] = "USDC"
	s.symbolsCache["avalanche:0x9702230a8ea53601f5cd2dc00fdbc13d4df4a8c7"] = "USDT"
	s.symbolsCache["avalanche:0xa7d7079b0fead91f3e65f86e8915cb59c1a4c664"] = "USDC.e"
	s.symbolsCache["avalanche:0xc7198437980c041c805a1edcba50c1ce5db95118"] = "USDT.e"
	s.symbolsCache["avalanche:0x49d5c2bdffac6ce2bfdb6640f4f80f226bc10bab"] = "WETH.e"
	s.symbolsCache["avalanche:0x50b7545627a5162f82a992c33b87adc75187b218"] = "WBTC.e"
	s.symbolsCache["avalanche:0xd586e7f844cea2f87f50152665bcbc2c279d8d70"] = "DAI.e"
	s.symbolsCache["avalanche:0x6e84a6216ea6dacc71ee8e6b0a5b7322eebc0fdd"] = "JOE"
	s.symbolsCache["avalanche:0x63a72806098bd3d9520cc43356dd78afe5d386d9"] = "AAVE"

	// Solana tokens
	s.symbolsCache["solana:So11111111111111111111111111111111111111112"] = "SOL"
	s.symbolsCache["solana:Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB"] = "USDT"
	s.symbolsCache["solana:EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"] = "USDC"
	s.symbolsCache["solana:7vfCXTUXx5WJV5JADk17DUJ4ksgau7utNKj4b963voxs"] = "WETH"
	s.symbolsCache["solana:mSoLzYCxHdYgdzU16g5QSh3i5K3z3KZK7ytfqcJm7So"] = "mSOL"
	s.symbolsCache["solana:7dHbWXmci3dT8UFYWYZweBLXgycu7Y3iL6trKn1Y7ARj"] = "stSOL"
	s.symbolsCache["solana:DezXAZ8z7PnrnRJjz3wXBoRgixCa6xjnB7YaB1pPB263"] = "BONK"
	s.symbolsCache["solana:EKpQGSJtjMFqKZ9KQanSqYXRcF8fBopzLHYxdM65zcjm"] = "WIF"
	s.symbolsCache["solana:JUPyiwrYJFskUPiHa7hkeR8VUtAeFoSYbKedZNsDvCN"] = "JUP"
	s.symbolsCache["solana:HZ1JovNiVvGrGNiiYvEozEVgZ58xaU3RKwX8eACQBCt3"] = "PYTH"
	s.symbolsCache["solana:rndrizKT3MK1iimdxRdWabcF7Zg7AR5T4nud4EkHBof"] = "RNDR"
	s.symbolsCache["solana:hntyVP6YFm1Hg25TN9WGLqM12b8TQmcknKrdu1oxWux"] = "HNT"
	s.symbolsCache["solana:4k3Dyjzvzp8eMZWUXbBCjEvwSkkk59S5iCNLY3QrkX6R"] = "RAY"
	s.symbolsCache["solana:SRMuApVNdxXokk5GT7XD5cUUgXMBCoAz2LHeuAoKWRt"] = "SRM"
	s.symbolsCache["solana:J1toso1uCk3RLmjorhTtrVwY9HJ7X8V9yYac6Y7kGCPn"] = "JitoSOL"
	s.symbolsCache["solana:27G8MtK7VtTcCHkpASjSDdkWWYfoqT6ggEuKidVJidD4"] = "JLP"
	s.symbolsCache["solana:CbBTcf3aa2kLZSNqB8EYQDmUq6GRo9JMXZHVM3K2djh5"] = "cbBTC"

	logger.Info("Initialized known token symbols cache",
		logger.Int("count", len(s.symbolsCache)),
	)
}

// GetTokenSymbol returns human-readable symbol for a token address.
// Returns cached symbol if available, otherwise tries RPC/HTTP lookup for all chains.
// Falls back to truncated address if lookup fails.
func (s *Scanner) GetTokenSymbol(chain, address string) string {
	key := tokenCacheKey(chain, address)

	s.symbolsCacheMu.RLock()
	if sym, ok := s.symbolsCache[key]; ok {
		s.symbolsCacheMu.RUnlock()
		return sym
	}
	s.symbolsCacheMu.RUnlock()

	// Check if we already failed to resolve this token (avoid repeated lookups)
	if _, notFound := s.symbolNotFound.Load(key); notFound {
		if len(address) > 8 {
			return address[:8] + "..."
		}
		return address
	}

	// On-demand RPC lookup for EVM tokens (0x... addresses)
	if strings.HasPrefix(address, "0x") || strings.HasPrefix(address, "0X") {
		if client, ok := s.evmClients[chain]; ok {
			ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
			sym, err := client.GetTokenSymbol(ctx, address)
			cancel()
			if err == nil && sym != "" {
				s.CacheTokenSymbol(chain, address, sym)
				logger.Debug("Symbol resolved via RPC",
					logger.String("chain", chain),
					logger.String("address", address),
					logger.String("symbol", sym),
				)
				return sym
			}
			if err != nil {
				logger.Debug("Symbol RPC lookup failed",
					logger.String("chain", chain),
					logger.String("address", address),
					logger.Err(err),
				)
			}
		}
		// Mark as not found so we don't retry RPC for the same address
		s.symbolNotFound.Store(key, struct{}{})
		if len(address) > 8 {
			return address[:8] + "..."
		}
		return address
	}

	// TON tokens (EQ... or UQ... addresses) — resolve via TonAPI HTTP
	if strings.HasPrefix(address, "EQ") || strings.HasPrefix(address, "UQ") {
		sym := s.resolveTokenSymbolHTTP(chain, address)
		if sym != "" {
			return sym
		}
		// Mark as not found to avoid repeated lookups
		s.symbolNotFound.Store(key, struct{}{})
		if len(address) > 8 {
			return address[:8] + "..."
		}
		return address
	}

	// Solana tokens (base58 encoded, typically 32-44 chars)
	if chain == "solana" && len(address) >= 32 && len(address) <= 44 {
		sym := s.resolveTokenSymbolHTTP(chain, address)
		if sym != "" {
			return sym
		}
		// Mark as not found to avoid repeated lookups
		s.symbolNotFound.Store(key, struct{}{})
		if len(address) > 8 {
			return address[:8] + "..."
		}
		return address
	}

	// Unknown address format fallback
	if len(address) > 8 {
		return address[:8] + "..."
	}
	return address
}

// resolveTokenSymbolHTTP resolves a token symbol via HTTP APIs for non-EVM chains.
// For TON: uses TonAPI (tonapi.io/v2/jettons/{address} -> .metadata.symbol)
// For Solana: uses Jupiter API (tokens.jup.ag/token/{address} -> .symbol)
// Returns empty string if resolution fails.
func (s *Scanner) resolveTokenSymbolHTTP(chain, address string) string {
	switch chain {
	case "ton":
		return s.resolveTONSymbol(address)
	case "solana":
		return s.resolveSolanaSymbol(address)
	default:
		return ""
	}
}

// resolveTONSymbol resolves a TON jetton symbol via TonAPI.
// Tries jetton metadata first, falls back to account name for non-jetton tokens.
func (s *Scanner) resolveTONSymbol(address string) string {
	// Rate limit TonAPI calls
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()

	if err := s.tonSymbolLimiter.Wait(ctx); err != nil {
		return ""
	}

	// Try jetton metadata endpoint first
	url := "https://tonapi.io/v2/jettons/" + address
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return ""
	}

	resp, err := s.symbolHTTPClient.Do(req)
	if err != nil {
		logger.Debug("TonAPI jetton lookup failed",
			logger.String("address", address),
			logger.Err(err),
		)
		return s.resolveTONAccountName(address)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusOK {
		var result struct {
			Metadata struct {
				Symbol string `json:"symbol"`
			} `json:"metadata"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&result); err == nil && result.Metadata.Symbol != "" {
			sym := result.Metadata.Symbol
			s.CacheTokenSymbol("ton", address, sym)
			logger.Debug("TON symbol resolved via TonAPI jetton endpoint",
				logger.String("address", address),
				logger.String("symbol", sym),
			)
			return sym
		}
	}

	// Jetton endpoint failed/returned no symbol, try account endpoint
	return s.resolveTONAccountName(address)
}

// resolveTONAccountName tries to get a token name from the TonAPI accounts endpoint
// as a fallback for non-jetton TON tokens.
func (s *Scanner) resolveTONAccountName(address string) string {
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()

	if err := s.tonSymbolLimiter.Wait(ctx); err != nil {
		return ""
	}

	url := "https://tonapi.io/v2/accounts/" + address
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return ""
	}

	resp, err := s.symbolHTTPClient.Do(req)
	if err != nil {
		logger.Debug("TonAPI account lookup failed",
			logger.String("address", address),
			logger.Err(err),
		)
		return ""
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return ""
	}

	var result struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err == nil && result.Name != "" {
		sym := result.Name
		s.CacheTokenSymbol("ton", address, sym)
		logger.Debug("TON symbol resolved via TonAPI account endpoint",
			logger.String("address", address),
			logger.String("symbol", sym),
		)
		return sym
	}

	return ""
}

// resolveSolanaSymbol resolves a Solana token symbol via Jupiter Token API.
func (s *Scanner) resolveSolanaSymbol(address string) string {
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()

	if err := s.jupiterSymbolLimiter.Wait(ctx); err != nil {
		return ""
	}

	url := "https://tokens.jup.ag/token/" + address
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return ""
	}

	resp, err := s.symbolHTTPClient.Do(req)
	if err != nil {
		logger.Debug("Jupiter token lookup failed",
			logger.String("address", address),
			logger.Err(err),
		)
		return ""
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return ""
	}

	var result struct {
		Symbol string `json:"symbol"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err == nil && result.Symbol != "" {
		sym := result.Symbol
		s.CacheTokenSymbol("solana", address, sym)
		logger.Debug("Solana symbol resolved via Jupiter API",
			logger.String("address", address),
			logger.String("symbol", sym),
		)
		return sym
	}

	return ""
}

// symbolResolverLoop runs as a background goroutine, periodically resolving
// token symbols for targets that only have truncated addresses.
// It collects unresolved tokens from targets, resolves via appropriate API
// (TON -> TonAPI, Solana -> Jupiter, EVM -> RPC), rate limited, max 50 per cycle.
func (s *Scanner) symbolResolverLoop() {
	defer s.wg.Done()

	// Wait 15s for initial pool discovery before first resolution cycle
	// Use NewTimer instead of time.After to avoid timer leak on ctx cancel
	startupTimer := time.NewTimer(15 * time.Second)
	select {
	case <-s.ctx.Done():
		startupTimer.Stop()
		return
	case <-startupTimer.C:
	}

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		s.resolveUnknownSymbols()

		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// resolveUnknownSymbols collects tokens without resolved symbols from targets
// and resolves them via HTTP/RPC APIs. Max 50 resolutions per cycle.
func (s *Scanner) resolveUnknownSymbols() {
	const maxPerCycle = 50

	// Collect unresolved tokens from targets
	type tokenToResolve struct {
		chain   string
		address string
	}
	var unresolved []tokenToResolve

	s.targetsMu.RLock()
	for chain, targets := range s.targets {
		for _, t := range targets {
			if len(unresolved) >= maxPerCycle*2 { // collect more than needed, we'll filter
				break
			}
			// Check token0
			if t.Token0 != "" {
				key := tokenCacheKey(chain, t.Token0)
				// Skip if already in not-found set
				if _, notFound := s.symbolNotFound.Load(key); notFound {
					continue
				}
				s.symbolsCacheMu.RLock()
				sym, cached := s.symbolsCache[key]
				s.symbolsCacheMu.RUnlock()
				// If not cached, or cached as truncated address (contains "...")
				if !cached || (len(sym) > 3 && strings.HasSuffix(sym, "...")) {
					unresolved = append(unresolved, tokenToResolve{chain: chain, address: t.Token0})
				}
			}
			// Check token1
			if t.Token1 != "" {
				key := tokenCacheKey(chain, t.Token1)
				if _, notFound := s.symbolNotFound.Load(key); notFound {
					continue
				}
				s.symbolsCacheMu.RLock()
				sym, cached := s.symbolsCache[key]
				s.symbolsCacheMu.RUnlock()
				if !cached || (len(sym) > 3 && strings.HasSuffix(sym, "...")) {
					unresolved = append(unresolved, tokenToResolve{chain: chain, address: t.Token1})
				}
			}
		}
	}
	s.targetsMu.RUnlock()

	if len(unresolved) == 0 {
		return
	}

	// Deduplicate
	seen := make(map[string]struct{}, len(unresolved))
	var unique []tokenToResolve
	for _, tok := range unresolved {
		key := tokenCacheKey(tok.chain, tok.address)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		unique = append(unique, tok)
		if len(unique) >= maxPerCycle {
			break
		}
	}

	resolved := 0
	for _, tok := range unique {
		select {
		case <-s.ctx.Done():
			return
		default:
		}

		sym := ""

		// EVM tokens
		if strings.HasPrefix(tok.address, "0x") || strings.HasPrefix(tok.address, "0X") {
			if client, ok := s.evmClients[tok.chain]; ok {
				ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
				resolved, err := client.GetTokenSymbol(ctx, tok.address)
				cancel()
				if err == nil && resolved != "" {
					sym = resolved
				}
			}
		} else {
			// TON or Solana: use HTTP resolver
			sym = s.resolveTokenSymbolHTTP(tok.chain, tok.address)
		}

		if sym != "" {
			s.CacheTokenSymbol(tok.chain, tok.address, sym)
			resolved++
		} else {
			// Mark as not found to stop retrying
			key := tokenCacheKey(tok.chain, tok.address)
			s.symbolNotFound.Store(key, struct{}{})
		}
	}

	if resolved > 0 {
		logger.Info("Background symbol resolver completed",
			logger.Int("resolved", resolved),
			logger.Int("attempted", len(unique)),
		)
	}
}

// cacheWellKnownSymbols pre-populates the symbols cache with well-known native/wrapped tokens
// so they display correctly in UI from the start without RPC calls.
func (s *Scanner) cacheWellKnownSymbols() {
	wellKnown := map[string]map[string]string{
		"bsc": {
			"0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c": "WBNB",
			"0x55d398326f99059fF775485246999027B3197955": "USDT",
			"0xe9e7CEA3DedcA5984780Bafc599bD69ADd087D56": "BUSD",
			"0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d": "USDC",
			"0x2170Ed0880ac9A755fd29B2688956BD959F933F8": "ETH",
			"0x7130d2A12B9BCbFAe4f2634d864A1Ee1Ce3Ead9c": "BTCB",
			"0x1D2F0da169ceB9fC7B3144628dB156f3F6c60dBE": "XRP",
			"0x0E09FaBB73Bd3Ade0a17ECC321fD13a19e81cE82": "CAKE",
		},
		"arbitrum": {
			"0x82aF49447D8a07e3bd95BD0d56f35241523fBab1": "WETH",
			"0xFF970A61A04b1cA14834A43f5dE4533eBDDB5CC8": "USDC.e",
			"0xaf88d065e77c8cC2239327C5EDb3A432268e5831": "USDC",
			"0xFd086bC7CD5C481DCC9C85ebE478A1C0b69FCbb9": "USDT",
			"0x2f2a2543B76A4166549F7aaB2e75Bef0aeFc5B0f": "WBTC",
			"0xDA10009cBd5D07dd0CeCc66161FC93D7c9000da1": "DAI",
			"0x912CE59144191C1204E64559FE8253a0e49E6548": "ARB",
		},
		"polygon": {
			"0x0d500B1d8E8eF31E21C99d1Db9A6444d3ADf1270": "WMATIC",
			"0x2791Bca1f2de4661ED88A30C99A7a9449Aa84174": "USDC.e",
			"0x3c499c542cEF5E3811e1192ce70d8cC03d5c3359": "USDC",
			"0xc2132D05D31c914a87C6611C10748AEb04B58e8F": "USDT",
			"0x7ceB23fD6bC0adD59E62ac25578270cFf1b9f619": "WETH",
		},
		"avalanche": {
			"0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7": "WAVAX",
			"0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E": "USDC",
			"0x9702230A8Ea53601f5cD2dc00fDBc13d4dF4A8c7": "USDT",
			"0xA7D7079b0FEaD91F3e65f86E8915Cb59c1a4C664": "USDC.e",
			"0xc7198437980c041c805A1EDcbA50c1Ce5db95118": "USDT.e",
			"0x49D5c2BdFfac6CE2BFdB6640F4F80f226bc10bAB": "WETH.e",
			"0x50b7545627a5162F82A992c33b87aDc75187B218": "WBTC.e",
			"0xd586E7F844cEa2F87f50152665BCbc2C279D8d70": "DAI.e",
			"0x6e84a6216eA6dACC71eE8E6b0a5B7322EEbC0fDd": "JOE",
			"0x63a72806098Bd3D9520cC43356dD78afe5D386D9": "AAVE",
		},
		"optimism": {
			"0x4200000000000000000000000000000000000006": "WETH",
			"0x0b2C639c533813f4Aa9D7837CAf62653d097Ff85": "USDC",
			"0x7F5c764cBc14f9669B88837ca1490cCa17c31607": "USDC.e",
			"0x94b008aA00579c1307B0EF2c499aD98a8ce58e58": "USDT",
			"0x4200000000000000000000000000000000000042": "OP",
		},
		"base": {
			"0x4200000000000000000000000000000000000006": "WETH",
			"0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913": "USDC",
			"0xd9aAEc86B65D86f6A7B5B1b0c42FFA531710b6CA": "USDbC",
			"0x50c5725949A6F0c72E6C4a641F24049A917DB0Cb": "DAI",
			"0x2Ae3F1Ec7F1F5012CFEab0185bfc7aa3cf0DEc22": "cbETH",
			"0xc1CBa3fCea344f92D9239c08C0568f6F2F0ee452": "wstETH",
			"0xcbB7C0000aB88B473b1f5aFd9ef808440eed33Bf": "cbBTC",
			"0x940181a94A35A4569E4529A3CDFb74e38FD98631": "AERO",
			"0x4ed4E862860beD51a9570b96d89aF5E1B0Efefed": "DEGEN",
			"0x532f27101965dd16442E59d40670FaF5eBB142E4": "BRETT",
			"0x0b3e328455c4059EEb9e3f84b5543F74E24e7E1b": "VIRTUAL",
			"0xfde4C96c8593536E31F229EA8f37b2ADa2699bb2": "USDT",
		},
		"solana": {
			"So11111111111111111111111111111111111111112":  "SOL",
			"EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v": "USDC",
			"Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB": "USDT",
			"mSoLzYCxHdYgdzU16g5QSh3i5K3z3KZK7ytfqcJm7So":  "mSOL",
			"J1toso1uCk3RLmjorhTtrVwY9HJ7X8V9yYac6Y7kGCPn": "JitoSOL",
			"7vfCXTUXx5WJV5JADk17DUJ4ksgau7utNKj4b963voxs": "WETH",
			"27G8MtK7VtTcCHkpASjSDdkWWYfoqT6ggEuKidVJidD4": "JLP",
			"CbBTcf3aa2kLZSNqB8EYQDmUq6GRo9JMXZHVM3K2djh5": "cbBTC",
			"DezXAZ8z7PnrnRJjz3wXBoRgixCa6xjnB7YaB1pPB263": "BONK",
			"EKpQGSJtjMFqKZ9KQanSqYXRcF8fBopzLHYxdM65zcjm": "WIF",
			"JUPyiwrYJFskUPiHa7hkeR8VUtAeFoSYbKedZNsDvCN":  "JUP",
			"HZ1JovNiVvGrGNiiYvEozEVgZ58xaU3RKwX8eACQBCt3": "PYTH",
			"rndrizKT3MK1iimdxRdWabcF7Zg7AR5T4nud4EkHBof":  "RNDR",
			"hntyVP6YFm1Hg25TN9WGLqM12b8TQmcknKrdu1oxWux":  "HNT",
			"4k3Dyjzvzp8eMZWUXbBCjEvwSkkk59S5iCNLY3QrkX6R": "RAY",
			"SRMuApVNdxXokk5GT7XD5cUUgXMBCoAz2LHeuAoKWRt":  "SRM",
		},
		"ton": {
			"EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c": "TON",
			"EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs": "USDT",
			"EQBynBO23ywHy_CgarY9NK9FTz0yDsG82PtcbSTQgGoXwiuA": "jUSDT",
			"EQB-MPwrd1G6WKNkLz_VnV6WqBDd_9BAoR8ige0IWuApQg0i": "jUSDC",
			"EQBX6K9aXVl3nXhf1WifFgP2LgiDvt1Sere-_b2o_cQ_qiGu": "BOLT",
			"EQAvlWFDxGF2lXm67y4yzC17wYKD9A0guwPkMs1gOsM__NOT": "NOT",
			"EQCHXX3W3lu1gHFkcGXVuU1AeRayrAHajgw1GBvE5IxMAJOR": "MAJOR",
			"EQBLk9dYEwZLMuRLTgsasGqnzCIKg65ypwqZrozIpQ4icle2": "SCALE",
			"EQD6ixDKV3pegpJu2758s62OrwXk00ml71wn7o5uzHU19BPt": "DOGS",
			"EQCzR0xHq1aa-gtKdDsZTIYN1L5ASDbnNzSDzBeBzRta9ay6": "GRAM",
			"EQBhI4NZ7wI257QnPpY6SI9wZmFTX-8nEqyMAvapaynBu8Z5": "DFC",
			"EQDjlHCmMGzlU04l7Dk2opXmPcOqV05-uXfPcccotmBSCoJW": "STON",
			"EQBpGe02gfS7GRYRfX3WVWbAYQOf7XhemeWQaWya-VX1VdSO": "HMSTR",
			"EQD0KpcRMh-sKO2z5-vOjgvFjTT58tO-2Nmvxqg5ocFQFtWz": "PUNK",
			"EQBxVlCHfactHMnPj-yp-5hZkb4r7txhjwx02rNDNlQSTc0g": "JETTON",
			"EQC_1YoM8RBixN95lz7odcF3Vrkc_N8Ne7gQi7Abtlet_Efi": "DUREV",
			"EQDgCGCHnkPl3FlFSg3fy2GzFi9Xmr4SCMmM8A0lLljB-YAp": "FISH",
			"EQClhGSBB-HW1-RNrnK43bub3MdykbMBMlHM0dS4mOi0t7A0": "UP",
			"EQCTp5cUTMCg2KkwEYGbVPRJx79sEWbX3XixC7QFIfgn_JUP": "WALL",
		},
	}

	count := 0
	for chain, tokens := range wellKnown {
		for addr, sym := range tokens {
			s.CacheTokenSymbol(chain, addr, sym)
			count++
		}
	}
	logger.Info("Pre-cached well-known token symbols", logger.Int("count", count))
}

// CacheTokenSymbol stores a token symbol in the cache for future lookups.
func (s *Scanner) CacheTokenSymbol(chain, address, symbol string) {
	if symbol == "" {
		return
	}
	key := tokenCacheKey(chain, address)

	s.symbolsCacheMu.Lock()
	s.symbolsCache[key] = symbol
	s.symbolsCacheMu.Unlock()
}

// getTokenDecimals returns token decimals with caching
// Fetch real decimals from blockchain instead of hardcoding
func (s *Scanner) getTokenDecimals(chain, tokenAddr string) uint8 {
	key := tokenCacheKey(chain, tokenAddr)

	// Check cache first
	s.decimalsCacheMu.RLock()
	if decimals, ok := s.decimalsCache[key]; ok {
		s.decimalsCacheMu.RUnlock()
		return decimals
	}
	s.decimalsCacheMu.RUnlock()

	// Determine default based on chain
	var decimals uint8
	switch chain {
	case "ton":
		decimals = 9 // TON jettons typically use 9 decimals
	default:
		decimals = 18 // EVM tokens typically use 18 decimals
	}

	// Try to fetch from blockchain for EVM chains
	if client, ok := s.evmClients[chain]; ok {
		if err := s.discoveryRateLimiter.Wait(s.ctx); err != nil {
			return decimals
		}
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		dec, err := client.GetTokenDecimals(ctx, tokenAddr)
		cancel()

		if err != nil {
			logger.Debug("Failed to get token decimals, using chain default",
				logger.String("chain", chain),
				logger.String("token", tokenAddr),
				logger.Int("default", int(decimals)),
				logger.Err(err),
			)
		} else {
			decimals = dec
		}
	}

	// Cache the result (with eviction if cache is too large)
	s.decimalsCacheMu.Lock()
	if len(s.decimalsCache) >= maxDecimalsCache {
		// Evict ~20% of entries (random eviction via map iteration order)
		evictCount := maxDecimalsCache / 5
		for k := range s.decimalsCache {
			if evictCount <= 0 {
				break
			}
			delete(s.decimalsCache, k)
			evictCount--
		}
	}
	s.decimalsCache[key] = decimals
	s.decimalsCacheMu.Unlock()

	return decimals
}

// SetDetector sets the detector for registering arbitrage pairs
func (s *Scanner) SetDetector(d *detector.Detector) {
	s.detector = d
}

// SetStreamManager sets the StreamManager for push-based event streaming.
// When set, the scanner uses streaming as primary data source for EVM chains,
// falling back to WS subscriptions and polling if streaming is unavailable.
func (s *Scanner) SetStreamManager(sm *streaming.StreamManager) {
	s.streamManager = sm
}

// SetYellowstoneActive marks that Yellowstone is handling Solana account streaming.
// When active, the scanner skips individual AccountSubscribe calls per pool
// because Yellowstone's programSubscribe receives ALL program account updates.
func (s *Scanner) SetYellowstoneActive(active bool) {
	s.yellowstoneActive.Store(active)
}

// HandleStreamEvent processes a streaming event from QuickNode Streams.
// This is called by the StreamManager's handler and provides the fastest
// path for price updates — bypassing polling entirely.
func (s *Scanner) HandleStreamEvent(event *streaming.StreamEvent) error {
	if event == nil {
		return nil
	}

	switch event.EventType {
	case streaming.EventTypeSync:
		if event.Reserve0 == nil || event.Reserve1 == nil {
			return nil
		}

		poolAddr := strings.ToLower(event.Pool.Hex())

		// O(1) lookup for target info (token addresses, decimals)
		indexKey := event.Chain + ":" + poolAddr
		s.targetsMu.RLock()
		target := s.targetsIndex[indexKey]
		s.targetsMu.RUnlock()

		if target != nil {
			// Known pool — update state directly with full token info
			s.state.SetReservesByTokens(
				event.Chain, target.DEX, poolAddr,
				target.Token0, target.Token1,
				event.Reserve0, event.Reserve1,
				target.Token0Dec, target.Token1Dec,
			)

			s.updateStats(func(stats *ScannerStats) {
				stats.SyncEvents++
				stats.LastUpdateTime = time.Now()
			})
		} else {
			// Unknown pool — still update reserves by pool address for discovery
			s.state.UpdateReservesFromStream(
				event.Chain, event.DEX, poolAddr,
				event.Reserve0, event.Reserve1, event.BlockNum,
			)
		}

	case streaming.EventTypeSwap:
		s.updateStats(func(stats *ScannerStats) {
			stats.SwapEvents++
		})
	}

	return nil
}

// SetPoolDiscoveryCallback sets callback for when pools are discovered (for Brain integration)
func (s *Scanner) SetPoolDiscoveryCallback(cb func(chain, address, dex, token0, token1 string, liquidity decimal.Decimal)) {
	s.poolCallbackMu.Lock()
	defer s.poolCallbackMu.Unlock()
	s.onPoolDiscovered = cb
}

// notifyPoolDiscovered calls the pool discovery callback if set
// NOTE: Calls synchronously to avoid goroutine explosion with 80K+ pools
func (s *Scanner) notifyPoolDiscovered(chain, address, dex, token0, token1 string, liquidity decimal.Decimal) {
	s.poolCallbackMu.RLock()
	cb := s.onPoolDiscovered
	s.poolCallbackMu.RUnlock()

	if cb != nil {
		// Call synchronously - no goroutine needed, callback is fast
		cb(chain, address, dex, token0, token1, liquidity)
	}
}

// SetSwapDataCallback registers a callback that is invoked for every processed
// swap / sync event with the latest reserve snapshot. Used by Brain ML to build
// training datasets from live on-chain data.
func (s *Scanner) SetSwapDataCallback(cb func(chain, dex, pool, token0, token1 string, reserve0, reserve1 *big.Int, token0Dec, token1Dec int, blockNum uint64, txHash string)) {
	s.swapDataMu.Lock()
	defer s.swapDataMu.Unlock()
	s.onSwapData = cb
}

// fireSwapCallback invokes the swap data callback if one is registered.
// NOTE: Calls synchronously — callback must be fast or offload to a channel.
func (s *Scanner) fireSwapCallback(chain, dex, pool, token0, token1 string, reserve0, reserve1 *big.Int, token0Dec, token1Dec int, blockNum uint64, txHash string) {
	s.swapDataMu.RLock()
	cb := s.onSwapData
	s.swapDataMu.RUnlock()
	if cb != nil {
		cb(chain, dex, pool, token0, token1, reserve0, reserve1, token0Dec, token1Dec, blockNum, txHash)
	}
}

// InitDEXClients initializes DEX clients
func (s *Scanner) InitDEXClients() error {
	// Initialize TON DEXes
	if s.tonClient != nil && s.config.Chains.TON.Enabled {
		api, err := s.tonClient.GetAPI()
		if err != nil {
			logger.Warn("Failed to get TON API", logger.Err(err))
		} else {
			// STON.fi
			stonfi, err := tondex.NewSTONfiClient(api, &s.config.Chains.TON.DEX.STONfi)
			if err != nil {
				logger.Warn("Failed to initialize STON.fi client", logger.Err(err))
			} else {
				s.tonDEXes["stonfi"] = stonfi
			}

			// DeDust
			dedust, err := tondex.NewDedustClient(api, &s.config.Chains.TON.DEX.Dedust)
			if err != nil {
				logger.Warn("Failed to initialize DeDust client", logger.Err(err))
			} else {
				s.tonDEXes["dedust"] = dedust
			}
		}

		logger.Info("TON DEX clients initialized",
			logger.Int("count", len(s.tonDEXes)),
		)
	}

	// Initialize EVM DEXes
	for chain, client := range s.evmClients {
		// Avalanche arb handled by Rust bot — skip DEX init for arb scanning
		if chain == "avalanche" {
			continue
		}

		s.evmDEXes[chain] = make(map[string]dex.DEXClient)

		// Create multi-DEX router
		router := dex.NewMultiDEXRouter(client)

		// Initialize DEXes based on chain configuration
		var chainCfg *config.EVMChainConfig
		switch chain {
		case "bsc":
			chainCfg = &s.config.Chains.BSC.EVMChainConfig
		case "arbitrum":
			chainCfg = &s.config.Chains.Arbitrum
		case "base":
			chainCfg = &s.config.Chains.Base
		default:
			continue
		}

		// Add PancakeSwap (BSC) - check both Router and RouterV2 fields
		pancakeRouter := chainCfg.DEX.PancakeSwap.Router
		if pancakeRouter == "" {
			pancakeRouter = chainCfg.DEX.PancakeSwap.RouterV2
		}
		pancakeFactory := chainCfg.DEX.PancakeSwap.Factory
		if pancakeFactory == "" {
			pancakeFactory = chainCfg.DEX.PancakeSwap.FactoryV2
		}
		if pancakeRouter != "" && pancakeFactory != "" {
			routerAddr := ethcommon.HexToAddress(pancakeRouter)
			factoryAddr := ethcommon.HexToAddress(pancakeFactory)
			pancake, err := dex.NewUniswapV2Client(client, "pancakeswap", routerAddr, factoryAddr, chainCfg.DEX.PancakeSwap.Fee)
			if err != nil {
				logger.Warn("Failed to initialize PancakeSwap client", logger.Err(err))
			} else {
				router.AddDEX("pancakeswap", pancake)
				s.evmDEXes[chain]["pancakeswap"] = pancake
				logger.Info("PancakeSwap client initialized",
					logger.String("chain", chain),
					logger.String("router", pancakeRouter),
					logger.String("factory", pancakeFactory),
				)
			}
		}

		// Add BiSwap (BSC) - check both Router and RouterV2 fields
		biswapRouter := chainCfg.DEX.BiSwap.Router
		if biswapRouter == "" {
			biswapRouter = chainCfg.DEX.BiSwap.RouterV2
		}
		biswapFactory := chainCfg.DEX.BiSwap.Factory
		if biswapFactory == "" {
			biswapFactory = chainCfg.DEX.BiSwap.FactoryV2
		}
		if biswapRouter != "" && biswapFactory != "" {
			routerAddr := ethcommon.HexToAddress(biswapRouter)
			factoryAddr := ethcommon.HexToAddress(biswapFactory)
			biswap, err := dex.NewUniswapV2Client(client, "biswap", routerAddr, factoryAddr, chainCfg.DEX.BiSwap.Fee)
			if err != nil {
				logger.Warn("Failed to initialize BiSwap client", logger.Err(err))
			} else {
				router.AddDEX("biswap", biswap)
				s.evmDEXes[chain]["biswap"] = biswap
				logger.Info("BiSwap client initialized",
					logger.String("chain", chain),
					logger.String("router", biswapRouter),
					logger.String("factory", biswapFactory),
				)
			}
		}

		// Add SushiSwap - check both Router and RouterV2 fields
		sushiRouter := chainCfg.DEX.SushiSwap.Router
		if sushiRouter == "" {
			sushiRouter = chainCfg.DEX.SushiSwap.RouterV2
		}
		sushiFactory := chainCfg.DEX.SushiSwap.Factory
		if sushiFactory == "" {
			sushiFactory = chainCfg.DEX.SushiSwap.FactoryV2
		}
		if sushiRouter != "" && sushiFactory != "" {
			routerAddr := ethcommon.HexToAddress(sushiRouter)
			factoryAddr := ethcommon.HexToAddress(sushiFactory)
			sushi, err := dex.NewUniswapV2Client(client, "sushiswap", routerAddr, factoryAddr, chainCfg.DEX.SushiSwap.Fee)
			if err != nil {
				logger.Warn("Failed to initialize SushiSwap client", logger.Err(err))
			} else {
				router.AddDEX("sushiswap", sushi)
				s.evmDEXes[chain]["sushiswap"] = sushi
				logger.Info("SushiSwap client initialized",
					logger.String("chain", chain),
					logger.String("router", sushiRouter),
					logger.String("factory", sushiFactory),
				)
			}
		}

		// Add ApeSwap (BSC)
		apeRouter := chainCfg.DEX.ApeSwap.Router
		if apeRouter == "" {
			apeRouter = chainCfg.DEX.ApeSwap.RouterV2
		}
		apeFactory := chainCfg.DEX.ApeSwap.Factory
		if apeFactory == "" {
			apeFactory = chainCfg.DEX.ApeSwap.FactoryV2
		}
		if apeRouter != "" && apeFactory != "" {
			routerAddr := ethcommon.HexToAddress(apeRouter)
			factoryAddr := ethcommon.HexToAddress(apeFactory)
			ape, err := dex.NewUniswapV2Client(client, "apeswap", routerAddr, factoryAddr, chainCfg.DEX.ApeSwap.Fee)
			if err != nil {
				logger.Warn("Failed to initialize ApeSwap client", logger.Err(err))
			} else {
				router.AddDEX("apeswap", ape)
				s.evmDEXes[chain]["apeswap"] = ape
				logger.Info("ApeSwap client initialized", logger.String("chain", chain))
			}
		}

		// Add MDEX (BSC)
		mdexRouter := chainCfg.DEX.MDEX.Router
		if mdexRouter == "" {
			mdexRouter = chainCfg.DEX.MDEX.RouterV2
		}
		mdexFactory := chainCfg.DEX.MDEX.Factory
		if mdexFactory == "" {
			mdexFactory = chainCfg.DEX.MDEX.FactoryV2
		}
		if mdexRouter != "" && mdexFactory != "" {
			routerAddr := ethcommon.HexToAddress(mdexRouter)
			factoryAddr := ethcommon.HexToAddress(mdexFactory)
			mdex, err := dex.NewUniswapV2Client(client, "mdex", routerAddr, factoryAddr, chainCfg.DEX.MDEX.Fee)
			if err != nil {
				logger.Warn("Failed to initialize MDEX client", logger.Err(err))
			} else {
				router.AddDEX("mdex", mdex)
				s.evmDEXes[chain]["mdex"] = mdex
				logger.Info("MDEX client initialized", logger.String("chain", chain))
			}
		}

		// Add BabySwap (BSC)
		babyRouter := chainCfg.DEX.BabySwap.Router
		if babyRouter == "" {
			babyRouter = chainCfg.DEX.BabySwap.RouterV2
		}
		babyFactory := chainCfg.DEX.BabySwap.Factory
		if babyFactory == "" {
			babyFactory = chainCfg.DEX.BabySwap.FactoryV2
		}
		if babyRouter != "" && babyFactory != "" {
			routerAddr := ethcommon.HexToAddress(babyRouter)
			factoryAddr := ethcommon.HexToAddress(babyFactory)
			baby, err := dex.NewUniswapV2Client(client, "babyswap", routerAddr, factoryAddr, chainCfg.DEX.BabySwap.Fee)
			if err != nil {
				logger.Warn("Failed to initialize BabySwap client", logger.Err(err))
			} else {
				router.AddDEX("babyswap", baby)
				s.evmDEXes[chain]["babyswap"] = baby
				logger.Info("BabySwap client initialized", logger.String("chain", chain))
			}
		}

		// Add Camelot (Arbitrum)
		camelotRouter := chainCfg.DEX.Camelot.Router
		if camelotRouter == "" {
			camelotRouter = chainCfg.DEX.Camelot.RouterV2
		}
		camelotFactory := chainCfg.DEX.Camelot.Factory
		if camelotFactory == "" {
			camelotFactory = chainCfg.DEX.Camelot.FactoryV2
		}
		if camelotRouter != "" && camelotFactory != "" {
			routerAddr := ethcommon.HexToAddress(camelotRouter)
			factoryAddr := ethcommon.HexToAddress(camelotFactory)
			camelot, err := dex.NewUniswapV2Client(client, "camelot", routerAddr, factoryAddr, chainCfg.DEX.Camelot.Fee)
			if err != nil {
				logger.Warn("Failed to initialize Camelot client", logger.Err(err))
			} else {
				router.AddDEX("camelot", camelot)
				s.evmDEXes[chain]["camelot"] = camelot
				logger.Info("Camelot client initialized", logger.String("chain", chain))
			}
		}

		// Add Zyber (Arbitrum)
		zyberRouter := chainCfg.DEX.Zyber.Router
		if zyberRouter == "" {
			zyberRouter = chainCfg.DEX.Zyber.RouterV2
		}
		zyberFactory := chainCfg.DEX.Zyber.Factory
		if zyberFactory == "" {
			zyberFactory = chainCfg.DEX.Zyber.FactoryV2
		}
		if zyberRouter != "" && zyberFactory != "" {
			routerAddr := ethcommon.HexToAddress(zyberRouter)
			factoryAddr := ethcommon.HexToAddress(zyberFactory)
			zyber, err := dex.NewUniswapV2Client(client, "zyber", routerAddr, factoryAddr, chainCfg.DEX.Zyber.Fee)
			if err != nil {
				logger.Warn("Failed to initialize Zyber client", logger.Err(err))
			} else {
				router.AddDEX("zyber", zyber)
				s.evmDEXes[chain]["zyber"] = zyber
				logger.Info("Zyber client initialized", logger.String("chain", chain))
			}
		}

		// Add TraderJoe (Arbitrum)
		tjRouter := chainCfg.DEX.TraderJoe.Router
		if tjRouter == "" {
			tjRouter = chainCfg.DEX.TraderJoe.RouterV2
		}
		tjFactory := chainCfg.DEX.TraderJoe.Factory
		if tjFactory == "" {
			tjFactory = chainCfg.DEX.TraderJoe.FactoryV2
		}
		if tjRouter != "" && tjFactory != "" {
			routerAddr := ethcommon.HexToAddress(tjRouter)
			factoryAddr := ethcommon.HexToAddress(tjFactory)
			tj, err := dex.NewUniswapV2Client(client, "traderjoe", routerAddr, factoryAddr, chainCfg.DEX.TraderJoe.Fee)
			if err != nil {
				logger.Warn("Failed to initialize TraderJoe client", logger.Err(err))
			} else {
				router.AddDEX("traderjoe", tj)
				s.evmDEXes[chain]["traderjoe"] = tj
				logger.Info("TraderJoe client initialized", logger.String("chain", chain))
			}
		}

		// Add Uniswap V3 (Arbitrum)
		if chainCfg.DEX.Uniswap.RouterV3 != "" {
			routerAddr := ethcommon.HexToAddress(chainCfg.DEX.Uniswap.RouterV3)
			factoryAddr := ethcommon.HexToAddress(chainCfg.DEX.Uniswap.FactoryV3)
			quoterAddr := ethcommon.HexToAddress(chainCfg.DEX.Uniswap.QuoterV3)
			uni3, err := dex.NewUniswapV3Client(client, "uniswap_v3", routerAddr, factoryAddr, quoterAddr)
			if err != nil {
				logger.Warn("Failed to initialize Uniswap V3 client", logger.Err(err))
			} else {
				router.AddDEX("uniswap_v3", uni3)
				s.evmDEXes[chain]["uniswap_v3"] = uni3
			}
		}

		logger.Info("EVM DEX clients initialized",
			logger.String("chain", chain),
			logger.Int("count", len(s.evmDEXes[chain])),
		)
	}

	// Initialize Solana DEXes
	if s.solanaClient != nil && s.config.Chains.Solana.Enabled {
		// Raydium
		raydiumCfg := &s.config.Chains.Solana.DEX.Raydium
		if raydiumCfg.ProgramID != "" {
			raydium, err := solanadex.NewRaydiumClient(s.solanaClient)
			if err != nil {
				logger.Warn("Failed to initialize Raydium client", logger.Err(err))
			} else {
				s.solanaDEXes["raydium"] = raydium
				logger.Info("Raydium client initialized",
					logger.String("program_id", raydiumCfg.ProgramID),
					logger.Int("pools", len(raydiumCfg.Pools)),
				)
			}
		}

		// Orca
		orcaCfg := &s.config.Chains.Solana.DEX.Orca
		if orcaCfg.ProgramID != "" {
			orca, err := solanadex.NewOrcaClient(s.solanaClient)
			if err != nil {
				logger.Warn("Failed to initialize Orca client", logger.Err(err))
			} else {
				s.solanaDEXes["orca"] = orca
				logger.Info("Orca client initialized",
					logger.String("program_id", orcaCfg.ProgramID),
					logger.Int("pools", len(orcaCfg.Pools)),
				)
			}
		}

		// Jupiter/Meteora
		jupiterCfg := &s.config.Chains.Solana.DEX.Jupiter
		logger.Debug("Jupiter config loaded",
			logger.String("program_id", jupiterCfg.ProgramID),
			logger.String("dlmm_program_id", jupiterCfg.DLMMProgramID),
		)
		if jupiterCfg.ProgramID != "" {
			jupiter, err := solanadex.NewJupiterClient(s.solanaClient)
			if err != nil {
				logger.Warn("Failed to initialize Jupiter client", logger.Err(err))
			} else {
				s.solanaDEXes["jupiter"] = jupiter
				logger.Info("Jupiter/Meteora client initialized",
					logger.String("program_id", jupiterCfg.ProgramID),
					logger.Int("pools", len(jupiterCfg.Pools)),
				)
			}
		}

		logger.Info("Solana DEX clients initialized",
			logger.Int("count", len(s.solanaDEXes)),
		)
	}

	return nil
}

// InitDEXClientsFromRegistry initializes DEX clients for all EVM chains
// using the ChainRegistry. This MERGES with config-based InitDEXClients,
// adding DEXes from the registry that weren't already registered.
func (s *Scanner) InitDEXClientsFromRegistry() {
	for chainName, client := range s.evmClients {
		// Avalanche arb handled by Rust bot — skip DEX init for arb scanning
		if chainName == "avalanche" {
			continue
		}
		dexConfigs := contracts.GetDEXConfigsByName(chainName)
		if len(dexConfigs) == 0 {
			continue
		}

		// Ensure DEX map exists for this chain
		if s.evmDEXes[chainName] == nil {
			s.evmDEXes[chainName] = make(map[string]dex.DEXClient)
		}

		router := dex.NewMultiDEXRouter(client)

		addedCount := 0
		for dexID, cfg := range dexConfigs {
			// Skip DEXes already registered by InitDEXClients (avoid duplicates)
			if _, exists := s.evmDEXes[chainName][dexID]; exists {
				continue
			}

			var dexClient dex.DEXClient
			var err error

			switch cfg.Type {
			case "v2":
				dexClient, err = dex.NewUniswapV2Client(
					client, dexID,
					cfg.Router, cfg.Factory,
					cfg.Fee,
				)

			case "solidly":
				// Solidly forks (Chronos, Ramses, Velodrome) use same pair ABI as UniV2.
				// Factory uses allPoolsLength()/allPools() — already auto-detected by UniswapV2Client.
				dexClient, err = dex.NewUniswapV2Client(
					client, dexID,
					cfg.Router, cfg.Factory,
					cfg.Fee,
				)

			case "v3":
				if limits.Get().Scanner.Discovery.SkipV3Pools {
					logger.Info("Skipping V3 DEX (skip_v3_pools=true)",
						logger.String("chain", chainName), logger.String("dex", dexID))
					continue
				}
				dexClient, err = dex.NewUniswapV3Client(
					client, dexID,
					cfg.Router, cfg.Factory, cfg.Quoter,
				)

			case "algebra":
				if limits.Get().Scanner.Discovery.SkipV3Pools {
					logger.Info("Skipping Algebra DEX (skip_v3_pools=true)",
						logger.String("chain", chainName), logger.String("dex", dexID))
					continue
				}
				dexClient, err = dex.NewAlgebraClient(
					client, dexID,
					cfg.Router, cfg.Factory, cfg.Quoter,
				)

			case "lb":
				dexClient, err = dex.NewTraderJoeLBClient(
					client, dexID,
					cfg.Router, cfg.Factory, cfg.Quoter,
				)

			case "balancer":
				dexClient, err = dex.NewBalancerV3Client(
					client, dexID,
					cfg.Router, cfg.Factory, cfg.Quoter,
				)

			case "fluid":
				dexClient, err = dex.NewFluidClient(
					client, dexID,
					cfg.Factory, cfg.Quoter,
				)

			default:
				logger.Debug("Skipping unsupported DEX type",
					logger.String("chain", chainName),
					logger.String("dex", dexID),
					logger.String("type", cfg.Type),
				)
				continue
			}

			if err != nil {
				logger.Warn("Failed to init DEX from registry",
					logger.String("chain", chainName),
					logger.String("dex", dexID),
					logger.String("type", cfg.Type),
					logger.Err(err),
				)
				continue
			}

			router.AddDEX(dexID, dexClient)
			s.evmDEXes[chainName][dexID] = dexClient
			addedCount++
		}

		if addedCount > 0 {
			logger.Info("DEX clients added from registry",
				logger.String("chain", chainName),
				logger.Int("added", addedCount),
				logger.Int("total", len(s.evmDEXes[chainName])),
			)
		}
	}
}

// Start starts the scanner
func (s *Scanner) Start() error {
	if s.running.Load() {
		return fmt.Errorf("scanner already running")
	}

	logger.Info("Starting scanner")

	// Initialize DEX clients (config-based for BSC/Arbitrum)
	if err := s.InitDEXClients(); err != nil {
		return fmt.Errorf("failed to init DEX clients: %w", err)
	}

	// Initialize DEX clients from ChainRegistry for all additional chains
	s.InitDEXClientsFromRegistry()

	// Pre-cache well-known token symbols (native/wrapped tokens for all EVM chains)
	s.cacheWellKnownSymbols()

	s.running.Store(true)

	// Load cached pools from PostgreSQL (instant startup — no need to wait for factory scan)
	if loaded := s.LoadPoolsFromDB(); loaded > 0 {
		logger.Info("Scan targets pre-loaded from PostgreSQL",
			logger.Int("pools", loaded),
		)
	}

	// Start periodic pool cache saver (every 5 min + on shutdown)
	s.startPoolCacheSaver()

	// Start diagnostic logging goroutine
	s.wg.Add(1)
	go s.diagnosticLoop()

	// Start background symbol resolver (resolves TON/Solana/EVM tokens periodically)
	s.wg.Add(1)
	go s.symbolResolverLoop()

	// Auto-discover pools from DEX factories (async to not block API startup)
	// Track autoDiscoverPools in WaitGroup to prevent goroutine leak
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.autoDiscoverPools()
	}()

	// Start event processor
	s.wg.Add(1)
	go s.processEvents()

	// Start EVM scanners
	for chain, client := range s.evmClients {
		// Avalanche arbitrage is handled by the Rust bot.
		// Go only provides Avalanche EVM client for liquidation — skip arb scanning.
		if chain == "avalanche" {
			logger.Info("Skipping general scanner for Avalanche — arb handled by Rust bot, Go does liquidation only",
				logger.String("chain", chain),
			)
			s.wg.Add(1)
			go s.trackGasPrice(chain, client)
			continue
		}

		// BSC uses dedicated onchain executor with mempool scanner —
		// skip general scanner to avoid duplicate scanning and stale opportunity reports.
		if chain == "bsc" {
			logger.Info("Skipping general scanner for BSC — handled by onchain executor + mempool",
				logger.String("chain", chain),
			)
			// Only run gas price tracker for BSC (needed by executor)
			s.wg.Add(1)
			go s.trackGasPrice(chain, client)
			continue
		}

		// Always run polling as last-resort fallback
		s.wg.Add(1)
		go s.scanEVMChain(chain, client)

		// If streaming is active for this chain, skip WS subscription
		// (streaming provides faster push-based updates)
		if s.streamManager != nil && s.streamManager.IsStreaming(chain) {
			logger.Info("Using QuickNode Streams for chain (skipping WS subscription)",
				logger.String("chain", chain),
			)
		} else {
			// Fall back to WS SubscribeFilterLogs
			s.wg.Add(1)
			go s.subscribeToEVMEvents(chain, client)
		}

		// Gas price tracker
		s.wg.Add(1)
		go s.trackGasPrice(chain, client)
	}

	// Start TON scanner with real-time TransactionWatcher (not HTTP polling)
	if s.tonClient != nil && len(s.tonDEXes) > 0 {
		// Get STON.fi and DeDust clients
		var stonfiClient *tondex.STONfiClient
		var dedustClient *tondex.DedustClient

		if client, ok := s.tonDEXes["stonfi"]; ok {
			if c, ok := client.(*tondex.STONfiClient); ok {
				stonfiClient = c
			}
		}
		if client, ok := s.tonDEXes["dedust"]; ok {
			if c, ok := client.(*tondex.DedustClient); ok {
				dedustClient = c
			}
		}

		// Create TON scanner with TransactionWatcher
		s.tonScanner = NewTONScanner(s.tonClient, stonfiClient, dedustClient, &s.config.Chains.TON)

		// Start TON scanner
		if err := s.tonScanner.Start(s.ctx); err != nil {
			logger.Error("Failed to start TON scanner", logger.Err(err))
		} else {
			// Process TON scanner updates in separate goroutine
			s.wg.Add(1)
			go s.processTONScannerUpdates()
			logger.Info("TON real-time scanner started (TransactionWatcher mode)")
		}

		// Also run HTTP API polling as fallback for additional pools discovery
		s.wg.Add(1)
		go s.scanTONChain()
	}

	// Start Solana scanner
	if s.solanaClient != nil && len(s.solanaDEXes) > 0 {
		s.wg.Add(1)
		go s.scanSolanaChain()
	}

	logger.Info("Scanner started")
	return nil
}

// diagnosticLoop logs comprehensive diagnostics every 60 seconds
func (s *Scanner) diagnosticLoop() {
	defer s.wg.Done()

	// Wait 30s for startup before first diagnostic
	// Use NewTimer instead of time.After to avoid timer leak on ctx cancel
	diagTimer := time.NewTimer(30 * time.Second)
	select {
	case <-s.ctx.Done():
		diagTimer.Stop()
		return
	case <-diagTimer.C:
	}

	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for {
		s.logDiagnostics()

		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// logDiagnostics outputs a comprehensive report of scanner state
func (s *Scanner) logDiagnostics() {
	// 1. Chains and DEXes
	chainDEXes := make(map[string][]string)
	chainPools := make(map[string]int)

	for chain, dexes := range s.evmDEXes {
		names := make([]string, 0, len(dexes))
		for name := range dexes {
			names = append(names, name)
		}
		chainDEXes[chain] = names
	}
	if len(s.tonDEXes) > 0 {
		names := make([]string, 0, len(s.tonDEXes))
		for name := range s.tonDEXes {
			names = append(names, name)
		}
		chainDEXes["ton"] = names
	}
	if len(s.solanaDEXes) > 0 {
		names := make([]string, 0, len(s.solanaDEXes))
		for name := range s.solanaDEXes {
			names = append(names, name)
		}
		chainDEXes["solana"] = names
	}

	// Count pools per chain
	s.targetsMu.RLock()
	for chain, targets := range s.targets {
		chainPools[chain] = len(targets)
	}
	s.targetsMu.RUnlock()

	// 2. Symbols cache size
	s.symbolsCacheMu.RLock()
	symbolsCacheSize := len(s.symbolsCache)
	s.symbolsCacheMu.RUnlock()

	// 3. Stats
	stats := s.GetStats()

	// 4. Total price/reserves counts (from state)
	totalPrices := 0
	totalReserves := 0
	if s.state != nil {
		totalPrices = s.state.GetPriceCountTotal()
		totalReserves = s.state.GetReservesCountTotal()
	}

	// 5. Log per-chain summary
	for chain, dexes := range chainDEXes {
		pools := chainPools[chain]

		status := "NO_POOLS"
		if pools > 0 {
			status = "ACTIVE"
		}

		// Check if we have an RPC client for this chain
		hasRPC := false
		if chain == "ton" {
			hasRPC = s.tonClient != nil
		} else if chain == "solana" {
			hasRPC = s.solanaClient != nil
		} else {
			_, hasRPC = s.evmClients[chain]
		}

		logger.Info("DIAG: Chain status",
			logger.String("chain", chain),
			logger.String("status", status),
			logger.Bool("has_rpc", hasRPC),
			logger.Int("dexes", len(dexes)),
			logger.Any("dex_names", dexes),
			logger.Int("pools", pools),
		)
	}

	// 6. Overall scanner stats
	logger.Info("DIAG: Scanner overview",
		logger.Uint64("price_updates_total", stats.PriceUpdates),
		logger.Uint64("reserves_updates_total", stats.ReservesUpdates),
		logger.Uint64("sync_events_total", stats.SyncEvents),
		logger.Uint64("swap_events_total", stats.SwapEvents),
		logger.Uint64("errors_total", stats.Errors),
		logger.Int("pools_monitored", stats.PoolsMonitored),
		logger.Int("total_prices", totalPrices),
		logger.Int("total_reserves", totalReserves),
		logger.Int("symbols_cached", symbolsCacheSize),
		logger.Bool("yellowstone_active", s.yellowstoneActive.Load()),
	)

	// 7. Discovery status
	s.discoveryMu.RLock()
	phase := s.discovery.Phase
	totalDiscPools := s.discovery.TotalPools
	commonPairs := s.discovery.CommonPairs
	totalRoutes := s.discovery.TotalRoutes
	detectorPairs := s.discovery.DetectorPairs
	s.discoveryMu.RUnlock()

	logger.Info("DIAG: Discovery",
		logger.String("phase", phase),
		logger.Int("total_pools", totalDiscPools),
		logger.Int("common_pairs", commonPairs),
		logger.Int("total_routes", totalRoutes),
		logger.Int("detector_pairs", detectorPairs),
	)
}

// Stop stops the scanner
func (s *Scanner) Stop() error {
	if !s.running.Load() {
		return nil
	}

	logger.Info("Stopping scanner")

	s.running.Store(false)
	s.cancel()

	// Stop TON real-time scanner
	if s.tonScanner != nil {
		s.tonScanner.Stop()
		logger.Info("TON real-time scanner stopped")
	}

	// Unsubscribe from all events
	s.subscriptionsMu.Lock()
	for id, sub := range s.subscriptions {
		sub.Unsubscribe()
		delete(s.subscriptions, id)
	}
	s.subscriptionsMu.Unlock()

	// Wait for all goroutines to finish BEFORE closing channels
	// (prevents panic on send-to-closed-channel)
	s.wg.Wait()

	// Now safe to close channels — no goroutines are sending
	close(s.priceUpdates)
	close(s.reservesUpdates)
	close(s.gasUpdates)
	close(s.swapEvents)

	logger.Info("Scanner stopped")
	return nil
}

// scanEVMChain continuously scans an EVM chain.
// Full scan runs every 30 seconds as a backup — real-time updates come from
// Sync/Swap events via subscribeToEVMEvents (sub-second latency).
func (s *Scanner) scanEVMChain(chain string, client *evm.EVMClient) {
	defer s.wg.Done()

	logger.Info("Starting EVM chain scanner",
		logger.String("chain", chain),
	)

	// Initial full scan immediately on startup
	s.scanEVMPools(chain, client)

	// Subsequent full scans every 30 seconds (events fill the gaps)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.scanEVMPools(chain, client)
		}
	}
}

// Batch scanning constants (legacy fallback values; prefer limits config)
const (
	EVMBatchSize     = 200   // Pools per batch (increased for multicall)
	EVMWorkerCount   = 20    // Concurrent workers per chain
	EVMBatchDelayMs  = 10    // Delay between batches (ms)
	maxDecimalsCache = 10000 // Max entries in token decimals cache
)

// RPC call timeout for price/reserve queries
const rpcCallTimeout = 10 * time.Second

// priceUpdatePool reduces GC pressure from frequent PriceUpdate allocations
var priceUpdatePool = sync.Pool{
	New: func() interface{} {
		return &PriceUpdate{}
	},
}

// scanEVMPools scans all pools on an EVM chain using Multicall3 batch reserves fetching.
// All pools are grouped by DEX type and fetched in a single batched multicall,
// drastically reducing the number of RPC calls (200 pools per eth_call instead of 1).
// Falls back to scanEVMPoolsLegacy on multicall failure.
func (s *Scanner) scanEVMPools(chain string, client *evm.EVMClient) {
	s.targetsMu.RLock()
	targets := s.targets[chain]
	s.targetsMu.RUnlock()

	if len(targets) == 0 {
		return
	}

	// Build batch targets for multicall
	mcBatch := limits.Get().Scanner.EVM.MulticallBatchSize
	if mcBatch <= 0 {
		mcBatch = 200
	}

	batchTargets := make([]dex.BatchTarget, 0, len(targets))
	targetMap := make(map[ethcommon.Address]*ScanTarget, len(targets))

	for _, t := range targets {
		poolAddr := ethcommon.HexToAddress(t.PoolAddr)
		dexType := s.getDEXType(chain, t.DEX)

		batchTargets = append(batchTargets, dex.BatchTarget{
			PoolAddr:  poolAddr,
			DEXType:   dexType,
			Token0:    ethcommon.HexToAddress(t.Token0),
			Token1:    ethcommon.HexToAddress(t.Token1),
			Token0Dec: t.Token0Dec,
			Token1Dec: t.Token1Dec,
			Fee:       s.getDEXFee(chain, t.DEX),
		})
		targetMap[poolAddr] = t
	}

	ctx, cancel := context.WithTimeout(s.ctx, 60*time.Second)
	defer cancel()

	results, err := dex.BatchGetReserves(ctx, client, batchTargets, mcBatch)
	if err != nil {
		logger.Warn("Multicall scanEVMPools failed, falling back to legacy",
			logger.String("chain", chain),
			logger.Err(err),
		)
		s.scanEVMPoolsLegacy(chain, client)
		return
	}

	// Send updates through channel (async, no mutex contention in scanner goroutine).
	// LB pools with bin data: write directly to state to ensure ActiveBinReserve is preserved.
	updated := 0
	lbBins := 0
	now := time.Now()
	for poolAddr, reserves := range results {
		t := targetMap[poolAddr]
		if t == nil {
			continue
		}

		bReserves := &bcommon.Reserves{
			Reserve0:          reserves.Reserve0,
			Reserve1:          reserves.Reserve1,
			Fee:               reserves.Fee,
			Timestamp:         reserves.Timestamp,
			ActiveBinReserve0: reserves.ActiveBinReserve0,
			ActiveBinReserve1: reserves.ActiveBinReserve1,
			SqrtPriceX96:      reserves.SqrtPriceX96,
			TickLiquidity:     reserves.TickLiquidity,
			TokensReversed:    reserves.TokensReversed,
		}

		var price decimal.Decimal
		if reserves.IsLB && reserves.ActiveId != nil && reserves.ActiveId.Sign() > 0 && reserves.BinStep > 0 {
			price = calculateLBPrice(reserves.ActiveId, reserves.BinStep, t.Token0Dec, t.Token1Dec)
		} else {
			price = s.calculatePrice(bReserves, t.Token0Dec, t.Token1Dec)
		}

		// LB pools with bin data: write directly (critical for detector accuracy)
		if bReserves.ActiveBinReserve0 != nil || bReserves.ActiveBinReserve1 != nil {
			s.state.SetPriceDecimal(chain, t.DEX, t.Token0, t.Token1, price)
			bReserves.PoolAddress = t.PoolAddr
			bReserves.Timestamp = now
			s.state.SetReservesDirect(chain, t.DEX, t.PoolAddr,
				t.Token0, t.Token1, bReserves, t.Token0Dec, t.Token1Dec)
			lbBins++
			updated++
			continue
		}

		// All other pools: send through channel (async, processed by processEvents)
		update := priceUpdatePool.Get().(*PriceUpdate)
		update.Chain = chain
		update.DEX = t.DEX
		update.Pool = t.PoolAddr
		update.Token0 = t.Token0
		update.Token1 = t.Token1
		update.Token0Dec = t.Token0Dec
		update.Token1Dec = t.Token1Dec
		update.Price = price
		update.Reserves = bReserves
		update.Timestamp = now

		select {
		case s.priceUpdates <- update:
			updated++
		default:
			// Channel full — write directly as fallback
			s.state.SetPriceDecimal(chain, t.DEX, t.Token0, t.Token1, price)
			if bReserves.SqrtPriceX96 != nil && bReserves.SqrtPriceX96.Sign() > 0 {
				// V3/Algebra pool — preserve V3 data
				bReserves.PoolAddress = t.PoolAddr
				bReserves.Timestamp = now
				s.state.SetReservesDirect(chain, t.DEX, t.PoolAddr,
					t.Token0, t.Token1, bReserves, t.Token0Dec, t.Token1Dec)
			} else if bReserves.Fee > 0 {
				s.state.SetReservesByTokensWithFee(chain, t.DEX, t.PoolAddr,
					t.Token0, t.Token1, bReserves.Reserve0, bReserves.Reserve1,
					t.Token0Dec, t.Token1Dec, bReserves.Fee)
			} else {
				s.state.SetReservesByTokens(chain, t.DEX, t.PoolAddr,
					t.Token0, t.Token1, bReserves.Reserve0, bReserves.Reserve1,
					t.Token0Dec, t.Token1Dec)
			}
			updated++
			priceUpdatePool.Put(update)
		}
	}

	elapsed := time.Since(now)
	if updated > 0 {
		s.updateStats(func(stats *ScannerStats) {
			stats.PriceUpdates += uint64(updated)
			stats.ReservesUpdates += uint64(updated)
			stats.LastUpdateTime = now
		})
	}

	logger.Info("scanEVMPools completed",
		logger.String("chain", chain),
		logger.Int("targets", len(targets)),
		logger.Int("results", len(results)),
		logger.Int("updated", updated),
		logger.Int("lb_with_bins", lbBins),
		logger.String("elapsed", elapsed.String()),
	)
}

// Legacy code below for reference - keeping structure for compatibility
func (s *Scanner) scanEVMPoolsLegacy(chain string, client *evm.EVMClient) {
	s.targetsMu.RLock()
	targets := s.targets[chain]
	s.targetsMu.RUnlock()

	if len(targets) == 0 {
		return
	}

	startTime := time.Now()
	var updated int

	for _, target := range targets {
		if !s.running.Load() {
			return
		}

		dexClient, ok := s.evmDEXes[chain][target.DEX]
		if !ok {
			continue
		}

		// Convert pool address string to common.Address
		poolAddr := ethcommon.HexToAddress(target.PoolAddr)

		// Get reserves (with timeout to prevent goroutine hanging)
		rpcCtx, rpcCancel := context.WithTimeout(s.ctx, rpcCallTimeout)
		dexReserves, err := dexClient.GetReserves(rpcCtx, poolAddr)
		rpcCancel()
		if err != nil {
			logger.Debug("Failed to get reserves",
				logger.String("chain", chain),
				logger.String("pool", target.PoolAddr),
				logger.Err(err),
			)
			continue
		}

		// Convert to common reserves type.
		// GetReserves returns reserves in on-chain token order (token0 < token1 by address).
		// If our ScanTarget has tokens in different order, swap reserves to match.
		r0, r1 := dexReserves.Reserve0, dexReserves.Reserve1
		if !strings.EqualFold(target.Token0, dexReserves.Token0.Hex()) {
			r0, r1 = r1, r0
		}
		reserves := &bcommon.Reserves{
			Reserve0:  r0,
			Reserve1:  r1,
			Timestamp: dexReserves.Timestamp,
		}

		// Calculate price
		price := s.calculatePrice(reserves, target.Token0Dec, target.Token1Dec)

		// Send update — use pool to reduce GC pressure (thousands of updates/sec)
		update := priceUpdatePool.Get().(*PriceUpdate)
		update.Chain = chain
		update.DEX = target.DEX
		update.Pool = target.PoolAddr
		update.Token0 = target.Token0
		update.Token1 = target.Token1
		update.Token0Dec = target.Token0Dec
		update.Token1Dec = target.Token1Dec
		update.Price = price
		update.Reserves = reserves
		update.Timestamp = time.Now()

		// Never silently drop price updates - this is critical for arbitrage!
		// Use non-blocking send with logging instead of silent drop
		select {
		case s.priceUpdates <- update:
			updated++
		default:
			// Channel full - return to pool before retry
			priceUpdatePool.Put(update)
			// Log warning and try to drain oldest update
			logger.Warn("Price update channel full, potential data loss",
				logger.String("chain", chain),
				logger.String("dex", target.DEX),
				logger.String("pool", target.PoolAddr),
				logger.Int("channel_cap", cap(s.priceUpdates)),
			)
		}
	}

	latency := time.Since(startTime)
	s.updateStats(func(stats *ScannerStats) {
		stats.PriceUpdates += uint64(updated)
		stats.LastUpdateTime = time.Now()
		stats.AverageLatency = (stats.AverageLatency + latency) / 2
	})

	metrics.Get().ScanLatency.WithLabelValues(chain).Observe(latency.Seconds())
}

// subscribeToEVMEvents subscribes to real-time Sync events.
// Strategy: newHeads WS subscription (works on ALL providers) + eth_getLogs per block.
// This is more compatible than eth_subscribe("logs") which many free WS providers block.
// Fallback: HTTP reserves polling when WS is completely unavailable.
func (s *Scanner) subscribeToEVMEvents(chain string, client *evm.EVMClient) {
	defer s.wg.Done()

	for {
		if !s.running.Load() {
			return
		}
		select {
		case <-s.ctx.Done():
			return
		default:
		}

		// Try newHeads WS subscription (universally supported by all WS providers)
		wsClient, err := client.GetPool().GetWebSocketClient()
		if err != nil {
			// No WS at all — poll reserves via HTTP
			logger.Info("No WS available, polling reserves via HTTP",
				logger.String("chain", chain),
				logger.Err(err),
			)
			s.pollReservesLoop(chain, client)
			client.ReconnectWebSocket()
			continue
		}

		headers := make(chan *ethtypes.Header, 50)
		sub, err := wsClient.SubscribeNewHead(s.ctx, headers)
		if err != nil {
			logger.Warn("Failed to subscribe to newHeads, will retry",
				logger.String("chain", chain),
				logger.Err(err),
			)
			s.pollReservesLoop(chain, client)
			client.ReconnectWebSocket()
			continue
		}

		logger.Info("Subscribed to newHeads via WS",
			logger.String("chain", chain),
		)

		// Process new blocks — fetch Sync events per block
		shouldRetry := s.processNewHeads(chain, client, sub, headers)
		if !shouldRetry {
			return
		}

		logger.Info("NewHeads subscription dropped, will reconnect",
			logger.String("chain", chain),
		)
		client.ReconnectWebSocket()

		// Backoff before retrying to prevent tight reconnect loops
		// when WS drops immediately after connecting.
		// Use NewTimer instead of time.After to avoid timer leak in loop
		reconnTimer := time.NewTimer(3 * time.Second)
		select {
		case <-s.ctx.Done():
			reconnTimer.Stop()
			return
		case <-reconnTimer.C:
		}
	}
}

// blockSkipInterval returns how many blocks to skip between getLogs calls for a chain.
// Fast chains (Arbitrum ~0.25s, Polygon ~2s) need more skipping to avoid rate limits.
// Free WS providers (publicnode.com) have ~600 req/60s per IP.
func blockSkipInterval(chain string) uint64 {
	return limits.Get().Scanner.BlockSkipFor(chain)
}

// processNewHeads handles new block headers from WS.
// For each block: fetches Sync events via eth_getLogs (filtered by registered pool addresses).
// Skips blocks on fast chains to stay within provider rate limits.
func (s *Scanner) processNewHeads(chain string, client *evm.EVMClient, sub ethereum.Subscription, headers chan *ethtypes.Header) bool {
	blockCounter := uint64(0)
	discoveryCounter := 0
	skip := blockSkipInterval(chain)
	isLocal := client.HasLocalNode()
	var lastProcessedBlock uint64

	for {
		select {
		case <-s.ctx.Done():
			return false

		case err := <-sub.Err():
			if err != nil {
				logger.Error("NewHeads subscription error",
					logger.String("chain", chain),
					logger.Err(err),
				)
				if !s.running.Load() {
					return false
				}
				return true // retry
			}
			return false

		case header := <-headers:
			blockCounter++
			if blockCounter%skip != 0 {
				continue // skip this block to save RPC quota
			}

			blockNum := header.Number.Uint64()

			// Log every 100th processed block for diagnostics
			processedBlocks := blockCounter / skip
			if processedBlocks%100 == 1 {
				targets := s.GetTargets(chain)
				logger.Info("processNewHeads: processing block",
					logger.String("chain", chain),
					logger.Uint64("block", blockNum),
					logger.Uint64("total_received", blockCounter),
					logger.Uint64("processed", processedBlocks),
					logger.Int("targets", len(targets)),
					logger.Bool("local_node", isLocal),
				)
			}

			// For local nodes: no safety lag, query the latest block directly.
			// For remote RPCs: apply a small lag to account for node sync delays.
			var safeToBlock uint64
			if isLocal {
				safeToBlock = blockNum
			} else {
				safeToBlock = blockNum
				if safeToBlock > 5 {
					safeToBlock -= 5
				}
			}

			// Query from the last processed block to avoid gaps.
			// For local node: query all blocks since last processed (no gaps).
			// For remote: limit range to avoid rate limits.
			fromBlock := safeToBlock
			if lastProcessedBlock > 0 && lastProcessedBlock < safeToBlock {
				fromBlock = lastProcessedBlock + 1
			}
			maxRange := uint64(50) // local node can handle larger ranges
			if !isLocal {
				maxRange = 10
			}
			if safeToBlock-fromBlock+1 > maxRange {
				fromBlock = safeToBlock - maxRange + 1
			}
			lastProcessedBlock = safeToBlock

			targets := s.GetTargets(chain)
			if len(targets) > 0 {
				s.fetchSyncEventsForRange(chain, client, fromBlock, safeToBlock, targets)
			}

			// Every 30th processed block: unfiltered discovery query
			discoveryCounter++
			if discoveryCounter%30 == 0 {
				s.fetchDiscoverySyncEvents(chain, client, safeToBlock)
			}
		}
	}
}

// fetchSyncEventsForRange fetches V2 Sync + V3 Swap events for a block range.
// Strategy: topic-only query (no address filter) to catch ALL Sync/Swap events,
// then client-side filter to registered pools. Falls back to batched address
// queries if topic-only is rejected by the RPC provider.
func (s *Scanner) fetchSyncEventsForRange(chain string, client *evm.EVMClient, fromBlock, toBlock uint64, targets []*ScanTarget) {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()

	ethClient, err := client.GetPool().GetClient()
	if err != nil {
		logger.Warn("fetchSyncEventsForRange: failed to get WS client from pool",
			logger.String("chain", chain),
			logger.Uint64("from_block", fromBlock),
			logger.Uint64("to_block", toBlock),
			logger.Err(err),
		)
		return
	}

	// Build quick lookup for registered pool addresses
	registeredPools := make(map[ethcommon.Address]struct{}, len(targets))
	for _, t := range targets {
		registeredPools[ethcommon.HexToAddress(t.PoolAddr)] = struct{}{}
	}

	topics := [][]ethcommon.Hash{{syncEventSig, swapV3EventSig}}

	// Strategy 1: Topic-only query (no address filter) — works on most RPCs
	// Catches ALL Sync/Swap events in the block range, we filter client-side.
	query := ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(fromBlock),
		ToBlock:   new(big.Int).SetUint64(toBlock),
		Topics:    topics,
	}

	allLogs, filterErr := ethClient.FilterLogs(ctx, query)
	if filterErr == nil {
		// Filter to registered pools only
		processed := 0
		for _, log := range allLogs {
			if _, ok := registeredPools[log.Address]; !ok {
				continue
			}
			if len(log.Topics) == 0 {
				continue
			}
			switch log.Topics[0] {
			case syncEventSig:
				s.handleSyncEvent(chain, log)
				processed++
			case swapV3EventSig:
				s.handleV3SwapEvent(chain, log)
				processed++
			}
		}
		if processed > 0 {
			logger.Info("fetchSyncEventsForRange: processed events",
				logger.String("chain", chain),
				logger.Uint64("from", fromBlock),
				logger.Uint64("to", toBlock),
				logger.Int("total_events", len(allLogs)),
				logger.Int("registered_events", processed),
			)
		}
		return
	}

	// Strategy 2: Batched address queries (fallback for restrictive RPCs)
	const batchSize = 10
	offset := int(fromBlock) % len(targets)
	maxBatches := 6 // 6 × 10 = 60 addresses per call
	if len(targets) <= batchSize {
		maxBatches = 1
	}

	for batch := 0; batch < maxBatches; batch++ {
		start := (offset + batch*batchSize) % len(targets)
		end := start + batchSize
		if end > len(targets) {
			end = len(targets)
		}

		addresses := make([]ethcommon.Address, 0, batchSize)
		for i := start; i < end; i++ {
			addresses = append(addresses, ethcommon.HexToAddress(targets[i].PoolAddr))
		}

		batchQuery := ethereum.FilterQuery{
			FromBlock: new(big.Int).SetUint64(fromBlock),
			ToBlock:   new(big.Int).SetUint64(toBlock),
			Addresses: addresses,
			Topics:    topics,
		}

		logs, batchErr := ethClient.FilterLogs(ctx, batchQuery)
		if batchErr != nil {
			continue
		}

		for _, log := range logs {
			if len(log.Topics) == 0 {
				continue
			}
			switch log.Topics[0] {
			case syncEventSig:
				s.handleSyncEvent(chain, log)
			case swapV3EventSig:
				s.handleV3SwapEvent(chain, log)
			}
		}
	}
}

// fetchDiscoverySyncEvents fetches ALL Sync events for a single block (no address filter).
// Used for dynamic pool discovery. Only runs every ~10 blocks to avoid rate limits.
func (s *Scanner) fetchDiscoverySyncEvents(chain string, client *evm.EVMClient, blockNum uint64) {
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()

	ethClient, err := client.GetPool().GetClient()
	if err != nil {
		logger.Warn("fetchDiscoverySyncEvents: failed to get WS client from pool",
			logger.String("chain", chain),
			logger.Uint64("block", blockNum),
			logger.Err(err),
		)
		return
	}

	blockBig := new(big.Int).SetUint64(blockNum)
	query := ethereum.FilterQuery{
		FromBlock: blockBig,
		ToBlock:   blockBig,
		Topics:    [][]ethcommon.Hash{{syncEventSig}},
	}

	logs, err := ethClient.FilterLogs(ctx, query)
	if err != nil {
		// Rate limited or not supported — skip silently
		return
	}

	for _, log := range logs {
		s.handleSyncEvent(chain, log)
	}
}

// pollReservesLoop polls getReserves() for all registered targets via Multicall3 (HTTP RPC).
// This is the fallback when WS is unavailable. Works on any RPC endpoint because
// getReserves() is a simple eth_call (not eth_getLogs which free RPCs rate-limit).
// Runs for 60 seconds then returns so the caller can retry WS.
func (s *Scanner) pollReservesLoop(chain string, client *evm.EVMClient) {
	lim := limits.Get().Scanner.Polling
	pollInterval := lim.Interval
	wsRetryAfter := lim.WSRetryAfter
	batchSize := lim.BatchSize

	wsRetryTimer := time.NewTimer(wsRetryAfter)
	defer wsRetryTimer.Stop()

	pollTicker := time.NewTicker(pollInterval)
	defer pollTicker.Stop()

	pollCount := 0
	updatedTotal := 0

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-wsRetryTimer.C:
			logger.Info("Reserves polling timeout, will try WS again",
				logger.String("chain", chain),
				logger.Int("polls_done", pollCount),
				logger.Int("updates_total", updatedTotal),
			)
			return
		case <-pollTicker.C:
			if !s.running.Load() {
				return
			}
			updated := s.pollReservesOnce(chain, batchSize, pollCount)
			updatedTotal += updated
			pollCount++
			if pollCount%12 == 0 { // log every ~60s
				logger.Info("Reserves polling active",
					logger.String("chain", chain),
					logger.Int("polls", pollCount),
					logger.Int("updates_total", updatedTotal),
				)
			}
		}
	}
}

// pollReservesOnce fetches reserves for ALL registered pools using Multicall3 batching.
// Falls back to the legacy sequential method if multicall fails.
func (s *Scanner) pollReservesOnce(chain string, batchSize int, pollCount int) int {
	targets := s.GetTargets(chain)
	if len(targets) == 0 {
		return 0
	}

	evmClient, ok := s.evmClients[chain]
	if !ok {
		return s.pollReservesOnceLegacy(chain, batchSize, pollCount)
	}

	mcBatch := limits.Get().Scanner.EVM.MulticallBatchSize
	if mcBatch <= 0 {
		mcBatch = 200
	}

	// Build batch targets
	batchTargets := make([]dex.BatchTarget, 0, len(targets))
	targetMap := make(map[ethcommon.Address]*ScanTarget, len(targets))

	for _, t := range targets {
		poolAddr := ethcommon.HexToAddress(t.PoolAddr)
		dexType := s.getDEXType(chain, t.DEX)

		batchTargets = append(batchTargets, dex.BatchTarget{
			PoolAddr:  poolAddr,
			DEXType:   dexType,
			Token0:    ethcommon.HexToAddress(t.Token0),
			Token1:    ethcommon.HexToAddress(t.Token1),
			Token0Dec: t.Token0Dec,
			Token1Dec: t.Token1Dec,
			Fee:       s.getDEXFee(chain, t.DEX),
		})
		targetMap[poolAddr] = t
	}

	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()

	results, err := dex.BatchGetReserves(ctx, evmClient, batchTargets, mcBatch)
	if err != nil {
		return s.pollReservesOnceLegacy(chain, batchSize, pollCount)
	}

	updated := 0
	for poolAddr, reserves := range results {
		t := targetMap[poolAddr]
		if t == nil {
			continue
		}

		if reserves.Reserve0 != nil && reserves.Reserve1 != nil &&
			reserves.Reserve0.Sign() > 0 && reserves.Reserve1.Sign() > 0 {
			if reserves.ActiveBinReserve0 != nil || reserves.ActiveBinReserve1 != nil {
				// LB pool with bin-level data — use SetReservesDirect to preserve ActiveBinReserve
				bRes := &bcommon.Reserves{
					Reserve0:          reserves.Reserve0,
					Reserve1:          reserves.Reserve1,
					PoolAddress:       t.PoolAddr,
					Fee:               reserves.Fee,
					Timestamp:         reserves.Timestamp,
					ActiveBinReserve0: reserves.ActiveBinReserve0,
					ActiveBinReserve1: reserves.ActiveBinReserve1,
				}
				s.state.SetReservesDirect(chain, t.DEX, t.PoolAddr,
					t.Token0, t.Token1, bRes, t.Token0Dec, t.Token1Dec)
			} else if reserves.SqrtPriceX96 != nil && reserves.SqrtPriceX96.Sign() > 0 {
				// V3/Algebra pool — use SetReservesDirect to preserve V3 data
				bRes := &bcommon.Reserves{
					Reserve0:       reserves.Reserve0,
					Reserve1:       reserves.Reserve1,
					PoolAddress:    t.PoolAddr,
					Fee:            reserves.Fee,
					Timestamp:      reserves.Timestamp,
					SqrtPriceX96:   reserves.SqrtPriceX96,
					TickLiquidity:  reserves.TickLiquidity,
					TokensReversed: reserves.TokensReversed,
				}
				s.state.SetReservesDirect(chain, t.DEX, t.PoolAddr,
					t.Token0, t.Token1, bRes, t.Token0Dec, t.Token1Dec)
			} else if reserves.Fee > 0 {
				s.state.SetReservesByTokensWithFee(chain, t.DEX, t.PoolAddr,
					t.Token0, t.Token1, reserves.Reserve0, reserves.Reserve1,
					t.Token0Dec, t.Token1Dec, reserves.Fee)
			} else {
				s.state.SetReservesByTokens(chain, t.DEX, t.PoolAddr,
					t.Token0, t.Token1, reserves.Reserve0, reserves.Reserve1,
					t.Token0Dec, t.Token1Dec)
			}
			updated++
		}
	}
	return updated
}

// pollReservesOnceLegacy is the sequential fallback for pollReservesOnce.
func (s *Scanner) pollReservesOnceLegacy(chain string, batchSize int, pollCount int) int {
	targets := s.GetTargets(chain)
	if len(targets) == 0 {
		return 0
	}

	dexClients := s.evmDEXes[chain]
	if len(dexClients) == 0 {
		return 0
	}

	offset := (pollCount * batchSize) % len(targets)
	end := offset + batchSize
	if end > len(targets) {
		end = len(targets)
	}

	updated := 0
	for i := offset; i < end; i++ {
		target := targets[i]

		dclient, ok := dexClients[target.DEX]
		if !ok {
			continue
		}

		ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
		reserves, err := dclient.GetReserves(ctx, ethcommon.HexToAddress(target.PoolAddr))
		cancel()
		if err != nil {
			continue
		}

		if reserves.Reserve0 != nil && reserves.Reserve1 != nil &&
			reserves.Reserve0.Sign() > 0 && reserves.Reserve1.Sign() > 0 {
			// GetReserves returns reserves in on-chain order (token0 < token1).
			// If our ScanTarget has tokens in different order, swap reserves.
			r0, r1 := reserves.Reserve0, reserves.Reserve1
			if !strings.EqualFold(target.Token0, reserves.Token0.Hex()) {
				r0, r1 = r1, r0
			}
			s.state.SetReservesByTokens(chain, target.DEX, target.PoolAddr,
				target.Token0, target.Token1, r0, r1,
				target.Token0Dec, target.Token1Dec)
			updated++
		}
	}
	return updated
}

// getDEXType maps a DEX name string to the corresponding dex.DEXType.
// Uses the DEXClient from the evmDEXes map if available, otherwise infers from the name.
func (s *Scanner) getDEXType(chain, dexName string) dex.DEXType {
	if dexClients, ok := s.evmDEXes[chain]; ok {
		if dc, ok := dexClients[dexName]; ok {
			return dc.GetType()
		}
	}
	// Heuristic fallback based on name
	lower := strings.ToLower(dexName)
	switch {
	case strings.Contains(lower, "v3") || strings.Contains(lower, "pancakeswap_v3"):
		return dex.DEXTypeUniswapV3
	case strings.Contains(lower, "algebra"):
		return dex.DEXTypeAlgebra
	case strings.Contains(lower, "lb") || strings.Contains(lower, "traderjoe_lb"):
		return dex.DEXTypeLB
	default:
		return dex.DEXTypeUniswapV2
	}
}

// getDEXFee returns the fee in basis points for a given DEX.
func (s *Scanner) getDEXFee(chain, dexName string) int {
	lower := strings.ToLower(dexName)
	switch {
	case strings.Contains(lower, "pancakeswap_v3"):
		return 2500 // 0.25% default for PCS V3
	case strings.Contains(lower, "v3"):
		return 3000 // 0.3% default for Uni V3
	case strings.Contains(lower, "traderjoe_lb"):
		return 0 // LB fees are variable
	default:
		return 30 // 0.3% for V2 DEXes
	}
}

// processSubscriptionEvents handles events from an active subscription.
// Returns true if the caller should retry the subscription.
func (s *Scanner) processSubscriptionEvents(chain string, sub ethereum.Subscription, logs chan ethtypes.Log) bool {
	for {
		select {
		case <-s.ctx.Done():
			return false

		case err := <-sub.Err():
			if err != nil {
				logger.Error("Subscription error",
					logger.String("chain", chain),
					logger.Err(err),
				)
				if !s.running.Load() {
					return false
				}
				return true // retry
			}
			return false // sub closed without error

		case log := <-logs:
			s.handleSyncEvent(chain, log)
		}
	}
}

// handleSyncEvent processes a Sync event
func (s *Scanner) handleSyncEvent(chain string, log ethtypes.Log) {
	if len(log.Topics) < 1 || log.Topics[0] != syncEventSig {
		return
	}

	// Decode reserves from data
	if len(log.Data) < 64 {
		return
	}

	reserve0 := new(big.Int).SetBytes(log.Data[:32])
	reserve1 := new(big.Int).SetBytes(log.Data[32:64])

	poolAddr := log.Address.Hex()

	// O(1) lookup using index instead of O(n) linear scan
	indexKey := chain + ":" + strings.ToLower(poolAddr)
	s.targetsMu.RLock()
	target := s.targetsIndex[indexKey]
	s.targetsMu.RUnlock()

	if target == nil {
		// Dynamic discovery: learn new pools from live Sync events.
		// If a pool emits Sync, it has liquidity and trading activity.
		s.maybeDiscoverPool(chain, poolAddr, reserve0, reserve1)
		return
	}

	update := &SyncEvent{
		Chain:       chain,
		DEX:         target.DEX,
		Pool:        poolAddr,
		Reserve0:    reserve0.String(),
		Reserve1:    reserve1.String(),
		BlockNumber: log.BlockNumber,
		TxHash:      log.TxHash.Hex(),
		Timestamp:   time.Now(),
	}

	s.updateStats(func(stats *ScannerStats) {
		stats.SyncEvents++
	})

	// Sync events emit reserves in on-chain order (token0 < token1 by address).
	// If our ScanTarget has tokens in different order, swap reserves to match.
	r0, r1 := reserve0, reserve1
	if strings.ToLower(target.Token0) > strings.ToLower(target.Token1) {
		r0, r1 = r1, r0
	}

	// Update reserves AND price in state for immediate detector pickup
	s.state.SetReservesByTokens(chain, target.DEX, poolAddr, target.Token0, target.Token1, r0, r1, target.Token0Dec, target.Token1Dec)

	// Calculate and update price from new reserves (enables instant detection)
	bReserves := &bcommon.Reserves{
		Reserve0: r0,
		Reserve1: r1,
	}
	price := s.calculatePrice(bReserves, target.Token0Dec, target.Token1Dec)
	if price.IsPositive() {
		s.state.SetPriceDecimal(chain, target.DEX, target.Token0, target.Token1, price)
	}

	// Forward swap data to Brain ML for training dataset collection
	s.fireSwapCallback(chain, target.DEX, poolAddr, target.Token0, target.Token1, r0, r1, int(target.Token0Dec), int(target.Token1Dec), log.BlockNumber, log.TxHash.Hex())

	logger.Debug("Sync event processed",
		logger.String("chain", chain),
		logger.String("pool", poolAddr),
		logger.String("reserve0", update.Reserve0),
		logger.String("reserve1", update.Reserve1),
	)
}

// handleV3SwapEvent processes a Uniswap V3 Swap event to update pool price.
// V3 Swap data: amount0(int256), amount1(int256), sqrtPriceX96(uint160), liquidity(uint128), tick(int24)
func (s *Scanner) handleV3SwapEvent(chain string, log ethtypes.Log) {
	if len(log.Topics) < 1 || log.Topics[0] != swapV3EventSig {
		return
	}
	if len(log.Data) < 160 {
		return
	}

	// Decode sqrtPriceX96 (bytes 64-96) and liquidity (bytes 96-128) from event data
	sqrtPriceX96 := new(big.Int).SetBytes(log.Data[64:96])
	liquidity := new(big.Int).SetBytes(log.Data[96:128])

	if sqrtPriceX96.Sign() <= 0 || liquidity.Sign() <= 0 {
		return
	}

	poolAddr := log.Address.Hex()

	// O(1) lookup using index
	indexKey := chain + ":" + strings.ToLower(poolAddr)
	s.targetsMu.RLock()
	target := s.targetsIndex[indexKey]
	s.targetsMu.RUnlock()

	if target == nil {
		return // V3 pools discovered via V2 Sync cross-DEX queries
	}

	// Compute virtual reserves: r0 = L * 2^96 / sqrtP, r1 = L * sqrtP / 2^96
	// These are in on-chain order (token0 < token1 by address).
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)
	r0 := new(big.Int).Mul(liquidity, q96)
	r0.Div(r0, sqrtPriceX96)
	r1 := new(big.Int).Mul(liquidity, sqrtPriceX96)
	r1.Div(r1, q96)

	// If our ScanTarget has tokens in different order from on-chain, swap reserves.
	if strings.ToLower(target.Token0) > strings.ToLower(target.Token1) {
		r0, r1 = r1, r0
	}

	s.updateStats(func(stats *ScannerStats) {
		stats.SyncEvents++
	})

	// Store reserves with V3-specific data (sqrtPriceX96, liquidity) for detector V3 math.
	// SqrtPriceX96 is always in canonical on-chain order (regardless of target token order).
	tokensReversed := strings.ToLower(target.Token0) > strings.ToLower(target.Token1)
	bReserves := &bcommon.Reserves{
		Reserve0:       r0,
		Reserve1:       r1,
		PoolAddress:    poolAddr,
		SqrtPriceX96:   new(big.Int).Set(sqrtPriceX96),
		TickLiquidity:  new(big.Int).Set(liquidity),
		TokensReversed: tokensReversed,
		Timestamp:      time.Now(),
	}
	s.state.SetReservesDirect(chain, target.DEX, poolAddr, target.Token0, target.Token1, bReserves, target.Token0Dec, target.Token1Dec)

	// Calculate and update price from new virtual reserves
	price := s.calculatePrice(bReserves, target.Token0Dec, target.Token1Dec)
	if price.IsPositive() {
		s.state.SetPriceDecimal(chain, target.DEX, target.Token0, target.Token1, price)
	}

	// Forward swap data to Brain ML for training dataset collection
	s.fireSwapCallback(chain, target.DEX, poolAddr, target.Token0, target.Token1, r0, r1, int(target.Token0Dec), int(target.Token1Dec), log.BlockNumber, log.TxHash.Hex())

	logger.Debug("V3 Swap event processed",
		logger.String("chain", chain),
		logger.String("dex", target.DEX),
		logger.String("pool", poolAddr),
		logger.String("sqrtPriceX96", sqrtPriceX96.String()),
		logger.String("liquidity", liquidity.String()),
	)
}

// Dynamic Pool Discovery from Live Sync Events
//
// Instead of scanning first N pairs by index (which misses popular pairs on
// large DEXes like PancakeSwap with 2.3M pairs), we discover pools dynamically:
//
// 1. WS subscription receives ALL Sync events (no address filter)
// 2. Unknown pool → query token0()/token1() from pool contract
// 3. Cross-reference ALL DEX factories on this chain for getPair(token0, token1)
// 4. If 2+ DEXes have the pair → direct arbitrage opportunity
// 5. Every discovered pair enriches the token graph → triangular arbitrage
// 6. Detector applies all filters: min liquidity, slippage, spread, profit, gas
//
// Rate-limited via semaphore (5 concurrent discovery goroutines).

// maybeDiscoverPool tries to discover a new pool from a live Sync event.
// Non-blocking: launches a rate-limited goroutine for RPC queries.
func (s *Scanner) maybeDiscoverPool(chain, poolAddr string, reserve0, reserve1 *big.Int) {
	// Skip empty pools (zero reserves = no liquidity)
	if reserve0.Sign() <= 0 || reserve1.Sign() <= 0 {
		return
	}

	// Deduplicate: skip if already discovered or being discovered
	key := chain + ":" + strings.ToLower(poolAddr)
	if _, loaded := s.discoveredPools.LoadOrStore(key, struct{}{}); loaded {
		return
	}

	// Respect configured discovery max pools (0 = unlimited)
	if maxPools := limits.Get().Scanner.Discovery.MaxPools; maxPools > 0 {
		if s.discoveredCount.Add(1) > int64(maxPools) {
			s.discoveredCount.Add(-1)
			s.discoveredPools.Delete(key)
			return
		}
	} else {
		s.discoveredCount.Add(1)
	}

	// Acquire discovery semaphore (non-blocking to avoid stalling event processing)
	select {
	case <-s.discoverySem:
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() { s.discoverySem <- struct{}{} }()
			s.discoverPoolTokens(chain, poolAddr, reserve0, reserve1)
		}()
	default:
		// All discovery slots busy — will retry on next Sync event from this pool
		s.discoveredPools.Delete(key)
		s.discoveredCount.Add(-1)
	}
}

// discoverPoolTokens queries a pool's tokens and finds the same pair across all DEXes.
// Called in a rate-limited goroutine from maybeDiscoverPool.
func (s *Scanner) discoverPoolTokens(chain, poolAddr string, reserve0, reserve1 *big.Int) {
	dexClients := s.evmDEXes[chain]
	if len(dexClients) == 0 {
		return
	}

	// Find any V2 client on this chain to call token0()/token1() on the pool contract.
	// All V2 pairs use the same ABI, so any V2 client works.
	var anyV2 *dex.UniswapV2Client
	for _, dc := range dexClients {
		if v2, ok := dc.(*dex.UniswapV2Client); ok {
			anyV2 = v2
			break
		}
	}
	if anyV2 == nil {
		return
	}

	// Query token0() and token1() from the pool contract
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	token0, token1, err := anyV2.GetPairTokens(ctx, ethcommon.HexToAddress(poolAddr))
	cancel()
	if err != nil {
		logger.Debug("Discovery: failed to get pool tokens",
			logger.String("chain", chain),
			logger.String("pool", poolAddr),
			logger.Err(err),
		)
		return
	}

	// Get token decimals (fetches from chain if not cached)
	token0Dec := s.getTokenDecimals(chain, token0.Hex())
	token1Dec := s.getTokenDecimals(chain, token1.Hex())

	// Normalize pair key: Uniswap V2 always stores token0 < token1,
	// but normalize as safety net for non-standard forks.
	t0, t1 := token0.Hex(), token1.Hex()
	if strings.ToLower(t0) > strings.ToLower(t1) {
		t0, t1 = t1, t0
		token0Dec, token1Dec = token1Dec, token0Dec // Swap decimals with tokens
	}

	// Query ALL DEX factories (V2 AND V3) on this chain for the token pair.
	// Uses the DEXClient interface: both V2 and V3 implement GetPairAddress().
	poolsByDEX := make(map[string]string) // dexName → poolAddr
	v3Pools := make(map[string]bool)      // track which discovered pools are V3
	for dexName, dc := range dexClients {
		// For V3 DEXes, try all fee tiers (100/500/3000/10000)
		if v3Client, ok := dc.(*dex.UniswapV3Client); ok {
			feeTiers := []uint32{100, 500, 3000, 10000}
			for _, fee := range feeTiers {
				ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
				pairAddr, err := v3Client.GetPoolAddress(ctx, token0, token1, fee)
				cancel()
				if err != nil || pairAddr == (ethcommon.Address{}) {
					continue
				}
				poolsByDEX[dexName] = pairAddr.Hex()
				v3Pools[dexName] = true

				discKey := chain + ":" + strings.ToLower(pairAddr.Hex())
				s.discoveredPools.Store(discKey, struct{}{})
			}
			continue
		}

		ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
		pairAddr, err := dc.GetPairAddress(ctx, token0, token1)
		cancel()
		if err != nil || pairAddr == (ethcommon.Address{}) {
			continue // pair doesn't exist on this DEX — normal
		}

		poolsByDEX[dexName] = pairAddr.Hex()
		if dc.GetType() == dex.DEXTypeUniswapV3 {
			v3Pools[dexName] = true
		}

		// Mark this pool as discovered too (avoid re-querying on future Sync events)
		discKey := chain + ":" + strings.ToLower(pairAddr.Hex())
		s.discoveredPools.Store(discKey, struct{}{})
	}

	if len(poolsByDEX) == 0 {
		return
	}

	// Fetch and cache token symbols for EVM tokens (for display in UI)
	if evmClient, ok := s.evmClients[chain]; ok {
		symCtx, symCancel := context.WithTimeout(s.ctx, 3*time.Second)
		if sym0, err := evmClient.GetTokenSymbol(symCtx, t0); err == nil && sym0 != "" {
			s.CacheTokenSymbol(chain, t0, sym0)
		}
		symCancel()
		symCtx2, symCancel2 := context.WithTimeout(s.ctx, 3*time.Second)
		if sym1, err := evmClient.GetTokenSymbol(symCtx2, t1); err == nil && sym1 != "" {
			s.CacheTokenSymbol(chain, t1, sym1)
		}
		symCancel2()
	}

	// Register all found pools as scan targets (so future events are processed)
	dexList := make([]string, 0, len(poolsByDEX))
	for dexName, pAddr := range poolsByDEX {
		dexList = append(dexList, dexName)

		target := &ScanTarget{
			Chain:     chain,
			DEX:       dexName,
			PoolAddr:  pAddr,
			Token0:    t0,
			Token1:    t1,
			Token0Dec: token0Dec,
			Token1Dec: token1Dec,
			IsV3:      v3Pools[dexName],
			Fee:       uint32(dexClients[dexName].GetFee()),
		}
		s.AddTarget(target)
	}

	// Register with detector for BOTH direct and triangular arbitrage.
	// Direct arb: detector compares prices across DEXes in the pair (needs 2+ DEXes).
	// Triangular arb: every pair enriches the token graph for cycle detection (even 1 DEX).
	// All filters (min liquidity, slippage, spread, profit) are applied by detector.
	if s.detector != nil {
		tokenPair := &detector.TokenPair{
			Token0:    t0,
			Token1:    t1,
			Token0Dec: token0Dec,
			Token1Dec: token1Dec,
			DEXes:     dexList,
			MinSpread: decimal.NewFromFloat(0.3),
		}
		s.detector.AddPair(chain, tokenPair)
	}

	// Fetch reserves for ALL pools immediately (not just the triggering one).
	// Pools on less active DEXes may rarely emit events, so without this
	// the detector would never see their prices and miss arbitrage opportunities.
	// Uses DEXClient interface: works for both V2 and V3.
	for dexName, pAddr := range poolsByDEX {
		if strings.EqualFold(pAddr, poolAddr) && !v3Pools[dexName] {
			// Use reserves from the Sync event (already decoded, no extra RPC)
			s.state.SetReservesByTokens(chain, dexName, pAddr, t0, t1, reserve0, reserve1, token0Dec, token1Dec)
			continue
		}
		// Rate control between RPC calls to stay under provider rate limits
		if err := s.discoveryRateLimiter.Wait(s.ctx); err != nil {
			return // context cancelled
		}

		dclient, ok := dexClients[dexName]
		if !ok {
			continue
		}
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		reserves, err := dclient.GetReserves(ctx, ethcommon.HexToAddress(pAddr))
		cancel()
		if err != nil {
			logger.Debug("Discovery: failed to fetch reserves",
				logger.String("chain", chain),
				logger.String("dex", dexName),
				logger.String("pool", pAddr),
				logger.Err(err),
			)
			continue
		}
		if reserves.Reserve0 != nil && reserves.Reserve1 != nil && reserves.Reserve0.Sign() > 0 && reserves.Reserve1.Sign() > 0 {
			s.state.SetReservesByTokens(chain, dexName, pAddr, t0, t1, reserves.Reserve0, reserves.Reserve1, token0Dec, token1Dec)
		}
	}

	// Notify Brain about all discovered pools
	for dexName, pAddr := range poolsByDEX {
		s.notifyPoolDiscovered(chain, pAddr, dexName, t0, t1, decimal.NewFromInt(10000))
	}

	// Update discovery stats
	s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
		d.TotalPools += len(poolsByDEX)
		if len(poolsByDEX) >= 2 {
			d.CommonPairs++
		}
	})

	arbType := "triangular-only"
	if len(poolsByDEX) >= 2 {
		arbType = "direct+triangular"
	}
	logger.Info("Dynamic pool discovery",
		logger.String("chain", chain),
		logger.String("type", arbType),
		logger.String("token0", t0),
		logger.String("token1", t1),
		logger.Int("dex_count", len(poolsByDEX)),
		logger.Any("dexes", dexList),
	)
}

// trackGasPrice tracks gas prices for a chain
func (s *Scanner) trackGasPrice(chain string, client *evm.EVMClient) {
	defer s.wg.Done()

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			evmGasPrice, err := client.GetGasPrices(s.ctx)
			if err != nil {
				logger.Debug("Failed to get gas price",
					logger.String("chain", chain),
					logger.Err(err),
				)
				continue
			}

			// Convert to common.GasPrice
			gasPrice := &bcommon.GasPrice{
				Chain:     bcommon.ChainType(chain),
				Low:       evmGasPrice.Low,
				Average:   evmGasPrice.Average,
				High:      evmGasPrice.High,
				Standard:  evmGasPrice.Average.Uint64(),
				Timestamp: evmGasPrice.Timestamp,
			}

			// Calculate StandardUSD (using native token price estimation)
			nativePrice := s.getNativeTokenPrice(chain)
			// Standard in wei, convert to gwei then to USD per gas unit
			// Formula: (gas price in wei / 1e9) = gwei, then (gwei * native price / 1e9) = USD per gas unit
			standardGwei := decimal.NewFromInt(int64(gasPrice.Standard)).Div(decimal.NewFromInt(1e9))
			gasPrice.StandardUSD = standardGwei.Mul(nativePrice).Div(decimal.NewFromInt(1e9))

			logger.Debug("Gas price calculated",
				logger.String("chain", chain),
				logger.Any("standard_wei", gasPrice.Standard),
				logger.String("native_price_usd", nativePrice.String()),
				logger.String("standard_usd_per_gas", gasPrice.StandardUSD.String()),
			)

			// Update state
			s.state.SetGasPrice(chain, gasPrice)

			// Update metrics
			// Use decimal for gas price conversion, only convert to float64
			// at the Prometheus boundary (Prometheus API requires float64)
			gasPriceGweiDec := decimal.NewFromInt(int64(gasPrice.Standard)).Div(decimal.NewFromInt(1e9))
			gasPriceGweiFloat, _ := gasPriceGweiDec.Float64()
			metrics.Get().GasPrice.WithLabelValues(chain).Set(gasPriceGweiFloat)

			s.updateStats(func(stats *ScannerStats) {
				stats.GasUpdates++
			})
		}
	}
}

// cachedNativePrice holds a cached CoinGecko price with timestamp.
type cachedNativePrice struct {
	price     decimal.Decimal
	fetchedAt time.Time
}

// coinGeckoIDs maps native currency symbols to CoinGecko API IDs.
var coinGeckoIDs = map[string]string{
	"ETH":   "ethereum",
	"BNB":   "binancecoin",
	"MATIC": "matic-network",
	"AVAX":  "avalanche-2",
	"FTM":   "fantom",
	"S":     "sonic",
	"CELO":  "celo",
	"MNT":   "mantle",
	"SOL":   "solana",
	"TON":   "the-open-network",
}

// fetchNativePriceFromCoinGecko fetches real-time price from CoinGecko API with caching (10 min TTL).
func (s *Scanner) fetchNativePriceFromCoinGecko(currency string) (decimal.Decimal, error) {
	// Check cache first (10 min TTL)
	if cached, ok := s.nativePriceCache.Load(currency); ok {
		cp := cached.(cachedNativePrice)
		if time.Since(cp.fetchedAt) < 10*time.Minute {
			return cp.price, nil
		}
	}

	geckoID, ok := coinGeckoIDs[currency]
	if !ok {
		return decimal.Zero, fmt.Errorf("no CoinGecko ID for currency %s", currency)
	}

	// Rate limit
	if err := s.coinGeckoRateLimiter.Wait(s.ctx); err != nil {
		return decimal.Zero, fmt.Errorf("CoinGecko rate limiter: %w", err)
	}

	url := fmt.Sprintf("https://api.coingecko.com/api/v3/simple/price?ids=%s&vs_currencies=usd", geckoID)
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return decimal.Zero, fmt.Errorf("create request: %w", err)
	}

	resp, err := s.symbolHTTPClient.Do(req)
	if err != nil {
		return decimal.Zero, fmt.Errorf("CoinGecko request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return decimal.Zero, fmt.Errorf("CoinGecko HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if err != nil {
		return decimal.Zero, fmt.Errorf("read body: %w", err)
	}

	// Parse CoinGecko price using json.Number -> decimal.NewFromString
	// Avoids float64 intermediate which loses precision for prices like 0.000001234.
	// Parse: {"ethereum":{"usd":2500.0}}
	var result map[string]map[string]json.Number
	if err := json.Unmarshal(body, &result); err != nil {
		return decimal.Zero, fmt.Errorf("parse JSON: %w", err)
	}

	prices, ok := result[geckoID]
	if !ok {
		return decimal.Zero, fmt.Errorf("no %s in CoinGecko response", geckoID)
	}
	usdPriceNum, ok := prices["usd"]
	if !ok {
		return decimal.Zero, fmt.Errorf("no USD price for %s", geckoID)
	}
	price, err := decimal.NewFromString(usdPriceNum.String())
	if err != nil {
		return decimal.Zero, fmt.Errorf("parse USD price decimal for %s: %w", geckoID, err)
	}
	if price.Sign() <= 0 {
		return decimal.Zero, fmt.Errorf("non-positive USD price for %s: %s", geckoID, price.String())
	}

	// Cache the result
	s.nativePriceCache.Store(currency, cachedNativePrice{
		price:     price,
		fetchedAt: time.Now(),
	})

	logger.Info("Fetched native token price from CoinGecko",
		logger.String("currency", currency),
		logger.String("price_usd", price.String()),
	)

	return price, nil
}

// getNativeTokenPrice returns native token price in USD (for gas cost estimation only).
// Priority: 1) DEX real-time prices → 2) CoinGecko API (cached 10min) → 3) hardcoded fallback.
func (s *Scanner) getNativeTokenPrice(chain string) decimal.Decimal {
	// Look up wrapped native token from ChainRegistry
	chainInfo := contracts.GetChainInfo(chain)
	if chainInfo == nil {
		return decimal.NewFromInt(1)
	}

	nativeToken := chainInfo.WrappedNative.Hex()
	if nativeToken == "" || s.state == nil {
		return decimal.NewFromInt(1)
	}

	// TIER 1: Real-time DEX prices (best source)
	stableTokens := make([]string, 0, len(chainInfo.StableCoins))
	for _, addr := range chainInfo.StableCoins {
		stableTokens = append(stableTokens, addr.Hex())
	}
	dexNames := make([]string, 0, len(chainInfo.DEXes))
	for dexID := range chainInfo.DEXes {
		dexNames = append(dexNames, dexID)
	}

	// TIER 1: CoinGecko API with caching (10 min TTL) — most reliable source.
	// DEX prices can be inverted (USDC/WAVAX vs WAVAX/USDC) or decimal-unadjusted,
	// causing gas estimates to be 100x-1e12x off. CoinGecko is always correctly formatted.
	geckoPrice, err := s.fetchNativePriceFromCoinGecko(chainInfo.NativeCurrency)
	if err == nil && geckoPrice.IsPositive() {
		s.state.SetNativeTokenPrice(chain, geckoPrice)
		return geckoPrice
	}

	// TIER 2: DEX prices (fallback if CoinGecko unavailable)
	for _, stable := range stableTokens {
		for _, dexName := range dexNames {
			price, found := s.state.GetPriceFloat(chain, dexName, nativeToken, stable)
			if found && price > 0 {
				// Sanity check: DEX price must be reasonable (not inverted or decimal-unadjusted).
				if price < 0.01 || price > 1_000_000 {
					continue
				}
				result := decimal.NewFromFloat(price)
				s.state.SetNativeTokenPrice(chain, result)
				return result
			}
		}
	}

	// TIER 3: Hardcoded fallback (LAST RESORT, for gas estimation only)
	var fallback decimal.Decimal
	switch chainInfo.NativeCurrency {
	case "BNB":
		fallback = decimal.NewFromInt(600)
	case "ETH":
		fallback = decimal.NewFromInt(2500)
	case "MATIC":
		fallback = decimal.RequireFromString("0.5")
	case "AVAX":
		fallback = decimal.NewFromInt(25)
	case "FTM":
		fallback = decimal.RequireFromString("0.3")
	case "S":
		fallback = decimal.RequireFromString("0.5")
	case "CELO":
		fallback = decimal.RequireFromString("0.5")
	case "MNT":
		fallback = decimal.RequireFromString("0.5")
	default:
		fallback = decimal.NewFromInt(1)
	}

	logger.Warn("Using hardcoded fallback native price (CoinGecko + DEX both unavailable)",
		logger.String("chain", chain),
		logger.String("native_currency", chainInfo.NativeCurrency),
		logger.String("fallback_usd", fallback.String()),
	)
	return fallback
}

// processTONScannerUpdates processes real-time updates from TONScanner (TransactionWatcher)
// This is the PRIMARY source of TON price data - much faster than HTTP API polling
func (s *Scanner) processTONScannerUpdates() {
	defer s.wg.Done()

	if s.tonScanner == nil {
		logger.Warn("TON scanner is nil, cannot process updates")
		return
	}

	updates := s.tonScanner.GetUpdates()
	logger.Info("Started processing TON real-time updates from TransactionWatcher")

	for {
		select {
		case <-s.ctx.Done():
			logger.Info("Stopping TON scanner updates processor")
			return

		case update, ok := <-updates:
			if !ok {
				logger.Warn("TON scanner updates channel closed")
				return
			}

			// Update state with price
			s.state.SetPriceDecimal(update.Chain, update.DEX, update.Token0, update.Token1, update.Price)

			// Update reserves if available (from pool cache in TONScanner)
			if s.tonScanner != nil {
				poolAddr, err := parseTONAddress(update.Pool)
				if err == nil {
					reserve0, reserve1 := s.tonScanner.GetPoolReserves(poolAddr)
					if !reserve0.IsZero() && !reserve1.IsZero() {
						// Use cached decimals instead of hardcoded 9,9
						// USDT/USDC on TON use 6 decimals, not 9
						token0Dec := s.getTokenDecimals("ton", update.Token0)
						token1Dec := s.getTokenDecimals("ton", update.Token1)
						s.state.SetReservesByTokens(
							update.Chain, update.DEX, update.Pool,
							update.Token0, update.Token1,
							reserve0.BigInt(), reserve1.BigInt(),
							token0Dec, token1Dec,
						)

						// Forward swap data to Brain ML for training dataset collection
						s.fireSwapCallback("ton", update.DEX, update.Pool, update.Token0, update.Token1, reserve0.BigInt(), reserve1.BigInt(), int(token0Dec), int(token1Dec), update.BlockNum, "")
					}
				}
			}

			// Update stats
			s.updateStats(func(stats *ScannerStats) {
				stats.PriceUpdates++
				stats.LastUpdateTime = time.Now()
			})

			// Safe token truncation for logging
			token0Log := update.Token0
			if len(token0Log) > 16 {
				token0Log = token0Log[:16] + "..."
			}
			token1Log := update.Token1
			if len(token1Log) > 16 {
				token1Log = token1Log[:16] + "..."
			}

			logger.Debug("TON real-time price update processed",
				logger.String("dex", update.DEX),
				logger.String("token0", token0Log),
				logger.String("token1", token1Log),
				logger.String("price", update.Price.String()),
				logger.Uint64("block", update.BlockNum),
			)

			// Return to pool after processing to reduce GC pressure
			priceUpdatePool.Put(update)
		}
	}
}

// scanTONChain handles TON pool discovery and passes pools to TONScanner for real-time monitoring
// ARCHITECTURE:
// 1. First run: Discovery via HTTP API, pass pools to TONScanner
// 2. TONScanner monitors pools in real-time via LiteClient (primary)
// 3. This function runs discovery periodically for NEW pools only (every 5 min)
func (s *Scanner) scanTONChain() {
	defer s.wg.Done()

	logger.Info("Starting TON chain scanner (discovery mode)")

	// First: Do initial discovery and pass pools to TONScanner
	s.discoverAndSetTONPools()

	// After initial discovery, run periodically for NEW pools (every 5 minutes)
	discoveryTicker := time.NewTicker(5 * time.Minute)
	defer discoveryTicker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-discoveryTicker.C:
			// Periodic discovery for new pools
			s.discoverAndSetTONPools()
		}
	}
}

// discoverAndSetTONPools discovers TON pools via HTTP API and passes them to TONScanner
func (s *Scanner) discoverAndSetTONPools() {
	logger.Info("TON pool discovery started")

	// Collect DeDust pools with full info
	dedustPools := s.discoverDedustPoolsWithInfo()

	// Collect ALL STON.fi pools via API
	stonfiPools := s.discoverAllSTONfiPools()

	// Pass pools to TONScanner for real-time monitoring with full token info
	if s.tonScanner != nil {
		// Convert to scanner format
		var dedustData []DedustPoolData
		for _, p := range dedustPools {
			dedustData = append(dedustData, DedustPoolData{
				Address:       p.Address,
				Token0Address: p.Token0,
				Token1Address: p.Token1,
				Reserve0:      p.Reserve0,
				Reserve1:      p.Reserve1,
				Price:         p.Price,
			})
		}

		var stonfiData []STONfiPoolData
		for _, p := range stonfiPools {
			stonfiData = append(stonfiData, STONfiPoolData{
				Address:       p.Address,
				Token0Address: p.Token0,
				Token1Address: p.Token1,
				Reserve0:      p.Reserve0,
				Reserve1:      p.Reserve1,
				Price:         p.Price,
			})
		}

		s.tonScanner.SetDedustPoolsFromAPI(dedustData)
		s.tonScanner.SetSTONfiPoolsFromAPI(stonfiData)

		logger.Info("TON pools passed to real-time scanner with full token info",
			logger.Int("stonfi", len(stonfiPools)),
			logger.Int("dedust", len(dedustPools)),
		)
	}

	// Also update prices in state for immediate availability
	s.scanTONPools()
}

// TONPoolInfo holds pool info for BlockWatcher registration
type TONPoolInfo struct {
	Address  string
	Token0   string
	Token1   string
	Reserve0 decimal.Decimal
	Reserve1 decimal.Decimal
	Price    decimal.Decimal
}

// discoverDedustPoolsWithInfo discovers DeDust pools with full token info
func (s *Scanner) discoverDedustPoolsWithInfo() []TONPoolInfo {
	// Increased timeout from 30s to 120s — DeDust API returns ~23MB (48K+ pools)
	ctx, cancel := context.WithTimeout(s.ctx, 120*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", "https://api.dedust.io/v2/pools", nil)
	if err != nil {
		return nil
	}

	resp, err := tonAPIClient.Do(req)
	if err != nil {
		logger.Debug("DeDust API request failed", logger.Err(err))
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil
	}

	// DeDust API returns ~23MB (48K+ pools), increase limit from 10MB to 50MB
	body, err := io.ReadAll(io.LimitReader(resp.Body, 50*1024*1024)) // 50MB limit for DeDust
	if err != nil {
		return nil
	}

	var pools []DedustPool
	if err := json.Unmarshal(body, &pools); err != nil {
		logger.Warn("Failed to parse DeDust pools in discoverDedustPoolsWithInfo",
			logger.Int("body_size", len(body)),
			logger.Err(err),
		)
		return nil
	}

	var result []TONPoolInfo
	nativeTONAddr := "EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c"
	seenPairs := make(map[string]bool)
	var newPairs [][2]string

	for _, pool := range pools {
		if len(pool.Assets) < 2 || len(pool.Reserves) < 2 || pool.Address == "" {
			continue
		}

		reserve0, errR0 := decimal.NewFromString(pool.Reserves[0])
		if errR0 != nil {
			logger.Warn("Failed to parse DeDust reserve0",
				logger.String("pool", pool.Address),
				logger.String("raw_value", pool.Reserves[0]),
				logger.Err(errR0),
			)
			continue
		}
		reserve1, errR1 := decimal.NewFromString(pool.Reserves[1])
		if errR1 != nil {
			logger.Warn("Failed to parse DeDust reserve1",
				logger.String("pool", pool.Address),
				logger.String("raw_value", pool.Reserves[1]),
				logger.Err(errR1),
			)
			continue
		}
		if reserve0.IsZero() || reserve1.IsZero() {
			continue
		}

		var token0Addr, token1Addr string
		if pool.Assets[0].Type == "native" {
			token0Addr = nativeTONAddr
		} else {
			token0Addr = pool.Assets[0].Address
		}
		if pool.Assets[1].Type == "native" {
			token1Addr = nativeTONAddr
		} else {
			token1Addr = pool.Assets[1].Address
		}

		if token0Addr == "" || token1Addr == "" {
			continue
		}

		price := reserve1.Div(reserve0)

		// Update price in state
		if price.IsPositive() {
			s.state.SetPriceDecimal("ton", "dedust", token0Addr, token1Addr, price)
			s.state.SetReservesByTokens("ton", "dedust", pool.Address,
				token0Addr, token1Addr,
				reserve0.BigInt(), reserve1.BigInt(),
				s.getTokenDecimals("ton", token0Addr), s.getTokenDecimals("ton", token1Addr))
		}

		result = append(result, TONPoolInfo{
			Address:  pool.Address,
			Token0:   token0Addr,
			Token1:   token1Addr,
			Reserve0: reserve0,
			Reserve1: reserve1,
			Price:    price,
		})

		// Cache token symbols from DeDust metadata
		if pool.Assets[0].Type == "native" {
			s.CacheTokenSymbol("ton", token0Addr, "TON")
		} else if pool.Assets[0].Metadata != nil && pool.Assets[0].Metadata.Symbol != "" {
			s.CacheTokenSymbol("ton", token0Addr, pool.Assets[0].Metadata.Symbol)
		}
		if pool.Assets[1].Type == "native" {
			s.CacheTokenSymbol("ton", token1Addr, "TON")
		} else if pool.Assets[1].Metadata != nil && pool.Assets[1].Metadata.Symbol != "" {
			s.CacheTokenSymbol("ton", token1Addr, pool.Assets[1].Metadata.Symbol)
		}

		// Store pair for cross-DEX arbitrage
		pairKey := token0Addr + "_" + token1Addr
		if token1Addr < token0Addr {
			pairKey = token1Addr + "_" + token0Addr
		}
		if !seenPairs[pairKey] {
			seenPairs[pairKey] = true
			newPairs = append(newPairs, [2]string{token0Addr, token1Addr})
		}
	}

	if len(newPairs) > 0 {
		s.dedustPairsMu.Lock()
		s.dedustPairs = newPairs
		s.dedustPairsMu.Unlock()
	}

	logger.Info("DeDust pools discovered with full info", logger.Int("count", len(result)))
	return result
}

// discoverAllSTONfiPools discovers ALL STON.fi pools via API
func (s *Scanner) discoverAllSTONfiPools() []TONPoolInfo {
	ctx, cancel := context.WithTimeout(s.ctx, 120*time.Second)
	defer cancel()

	logger.Info("Fetching ALL STON.fi pools...")
	req, err := http.NewRequestWithContext(ctx, "GET", "https://api.ston.fi/v1/pools", nil)
	if err != nil {
		logger.Warn("Failed to create STON.fi request", logger.Err(err))
		return nil
	}
	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		logger.Warn("Failed to fetch STON.fi pools", logger.Err(err))
		return nil
	}
	defer resp.Body.Close()

	// Read full body first, then unmarshal (json.NewDecoder fails on large responses with timeouts)
	body, err := io.ReadAll(io.LimitReader(resp.Body, 50*1024*1024)) // 50MB limit
	if err != nil {
		logger.Warn("Failed to read STON.fi response", logger.Err(err))
		return nil
	}
	logger.Info("STON.fi response received", logger.Int("bytes", len(body)))

	var poolsResp STONfiPoolsResponse
	if err := json.Unmarshal(body, &poolsResp); err != nil {
		logger.Warn("Failed to parse STON.fi pools", logger.Err(err), logger.Int("body_size", len(body)))
		return nil
	}

	var result []TONPoolInfo
	for _, pool := range poolsResp.Pools {
		if pool.Deprecated {
			continue
		}

		reserve0, errR0 := decimal.NewFromString(pool.Reserve0)
		if errR0 != nil {
			continue
		}
		reserve1, errR1 := decimal.NewFromString(pool.Reserve1)
		if errR1 != nil {
			continue
		}
		if reserve0.IsZero() || reserve1.IsZero() {
			continue
		}

		// Normalize pTON → native TON for cross-DEX matching with DeDust
		token0 := normalizeTONNativeAddr(pool.Token0Address)
		token1 := normalizeTONNativeAddr(pool.Token1Address)

		price := reserve1.Div(reserve0)

		// Update price in state with normalized addresses
		if price.IsPositive() {
			s.state.SetPriceDecimal("ton", "stonfi", token0, token1, price)
			s.state.SetReservesByTokens("ton", "stonfi", pool.Address,
				token0, token1,
				reserve0.BigInt(), reserve1.BigInt(),
				s.getTokenDecimals("ton", token0), s.getTokenDecimals("ton", token1))
		}

		result = append(result, TONPoolInfo{
			Address:  pool.Address,
			Token0:   token0,
			Token1:   token1,
			Reserve0: reserve0,
			Reserve1: reserve1,
			Price:    price,
		})
	}

	logger.Info("STON.fi pools discovered", logger.Int("count", len(result)))
	return result
}

// discoverDedustPools discovers DeDust pools and returns their addresses
func (s *Scanner) discoverDedustPools() []string {
	// Increased timeout from 30s to 120s — DeDust API returns ~23MB (48K+ pools)
	ctx, cancel := context.WithTimeout(s.ctx, 120*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", "https://api.dedust.io/v2/pools", nil)
	if err != nil {
		return nil
	}

	resp, err := tonAPIClient.Do(req)
	if err != nil {
		logger.Debug("DeDust API request failed", logger.Err(err))
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil
	}

	// DeDust API returns ~23MB (48K+ pools), increase limit from 10MB to 50MB
	body, err := io.ReadAll(io.LimitReader(resp.Body, 50*1024*1024)) // 50MB limit for DeDust
	if err != nil {
		return nil
	}

	var pools []DedustPool
	if err := json.Unmarshal(body, &pools); err != nil {
		logger.Warn("Failed to parse DeDust pools in discoverDedustPools",
			logger.Int("body_size", len(body)),
			logger.Err(err),
		)
		return nil
	}

	// Collect pool addresses with sufficient liquidity
	var addrs []string
	nativeTONAddr := "EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c"
	seenPairs := make(map[string]bool)
	var newPairs [][2]string

	for _, pool := range pools {
		if len(pool.Assets) < 2 || len(pool.Reserves) < 2 || pool.Address == "" {
			continue
		}

		reserve0, errR0 := decimal.NewFromString(pool.Reserves[0])
		if errR0 != nil {
			logger.Warn("Failed to parse DeDust reserve0 for scanning",
				logger.String("pool", pool.Address),
				logger.String("raw_value", pool.Reserves[0]),
				logger.Err(errR0),
			)
			continue
		}
		reserve1, errR1 := decimal.NewFromString(pool.Reserves[1])
		if errR1 != nil {
			logger.Warn("Failed to parse DeDust reserve1 for scanning",
				logger.String("pool", pool.Address),
				logger.String("raw_value", pool.Reserves[1]),
				logger.Err(errR1),
			)
			continue
		}
		if reserve0.IsZero() || reserve1.IsZero() {
			continue
		}

		// Get token addresses
		var token0Addr, token1Addr string
		if pool.Assets[0].Type == "native" {
			token0Addr = nativeTONAddr
		} else {
			token0Addr = pool.Assets[0].Address
		}
		if pool.Assets[1].Type == "native" {
			token1Addr = nativeTONAddr
		} else {
			token1Addr = pool.Assets[1].Address
		}

		if token0Addr == "" || token1Addr == "" {
			continue
		}

		// Update price in state
		price := reserve1.Div(reserve0)
		if price.IsPositive() {
			s.state.SetPriceDecimal("ton", "dedust", token0Addr, token1Addr, price)
			s.state.SetReservesByTokens("ton", "dedust", pool.Address,
				token0Addr, token1Addr,
				reserve0.BigInt(), reserve1.BigInt(),
				s.getTokenDecimals("ton", token0Addr), s.getTokenDecimals("ton", token1Addr))
		}

		addrs = append(addrs, pool.Address)

		// Cache token symbols from DeDust metadata
		if pool.Assets[0].Type == "native" {
			s.CacheTokenSymbol("ton", token0Addr, "TON")
		} else if pool.Assets[0].Metadata != nil && pool.Assets[0].Metadata.Symbol != "" {
			s.CacheTokenSymbol("ton", token0Addr, pool.Assets[0].Metadata.Symbol)
		}
		if pool.Assets[1].Type == "native" {
			s.CacheTokenSymbol("ton", token1Addr, "TON")
		} else if pool.Assets[1].Metadata != nil && pool.Assets[1].Metadata.Symbol != "" {
			s.CacheTokenSymbol("ton", token1Addr, pool.Assets[1].Metadata.Symbol)
		}

		// Store pair for STON.fi cross-check
		pairKey := token0Addr + "_" + token1Addr
		if token1Addr < token0Addr {
			pairKey = token1Addr + "_" + token0Addr
		}
		if !seenPairs[pairKey] {
			seenPairs[pairKey] = true
			newPairs = append(newPairs, [2]string{token0Addr, token1Addr})
		}
	}

	// Update global pairs list for STON.fi
	if len(newPairs) > 0 {
		s.dedustPairsMu.Lock()
		s.dedustPairs = newPairs
		s.dedustPairsMu.Unlock()
	}

	logger.Info("DeDust pools discovered", logger.Int("count", len(addrs)))
	return addrs
}

// discoverSTONfiPools discovers STON.fi pools matching DeDust pairs
func (s *Scanner) discoverSTONfiPools(dedustAddrs []string) []string {
	pairs := s.getDedustTokenPairs()
	if len(pairs) == 0 {
		return nil
	}

	var addrs []string
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 10) // Rate limit

	// Limit to top pairs for real-time monitoring
	maxPairs := 100
	if len(pairs) < maxPairs {
		maxPairs = len(pairs)
	}

	for i := 0; i < maxPairs; i++ {
		pair := pairs[i]
		sem <- struct{}{}
		wg.Add(1)

		go func(token0, token1 string) {
			defer wg.Done()
			defer func() { <-sem }()

			pool := s.fetchSTONfiPoolForPair(token0, token1)
			if pool != nil && !pool.Deprecated && pool.Address != "" {
				reserve0, errR0 := decimal.NewFromString(pool.Reserve0)
				if errR0 != nil {
					logger.Warn("Failed to parse STONfi discovery reserve0",
						logger.String("pool", pool.Address),
						logger.String("raw_value", pool.Reserve0),
						logger.Err(errR0),
					)
					return
				}
				reserve1, errR1 := decimal.NewFromString(pool.Reserve1)
				if errR1 != nil {
					logger.Warn("Failed to parse STONfi discovery reserve1",
						logger.String("pool", pool.Address),
						logger.String("raw_value", pool.Reserve1),
						logger.Err(errR1),
					)
					return
				}

				if !reserve0.IsZero() && !reserve1.IsZero() {
					// Normalize pTON → native TON for cross-DEX matching
					t0 := normalizeTONNativeAddr(pool.Token0Address)
					t1 := normalizeTONNativeAddr(pool.Token1Address)
					price := reserve1.Div(reserve0)
					if price.IsPositive() {
						s.state.SetPriceDecimal("ton", "stonfi", t0, t1, price)
						s.state.SetReservesByTokens("ton", "stonfi", pool.Address,
							t0, t1,
							reserve0.BigInt(), reserve1.BigInt(),
							s.getTokenDecimals("ton", t0), s.getTokenDecimals("ton", t1))
					}

					mu.Lock()
					addrs = append(addrs, pool.Address)
					mu.Unlock()
				}
			}
		}(pair[0], pair[1])

		if err := s.tonAPIRateLimiter.Wait(s.ctx); err != nil {
			break // context cancelled
		}
	}

	wg.Wait()
	logger.Info("STON.fi pools discovered", logger.Int("count", len(addrs)))
	return addrs
}

// scanTONPools scans TON DEX pools using REST APIs to avoid rate limiting
// REST batch updates avoid the 429 errors of per-pool on-chain calls.
func (s *Scanner) scanTONPools() {
	// Use REST APIs instead of on-chain calls to avoid rate limiting
	// STON.fi and DeDust APIs return ALL pools in one request

	var wg sync.WaitGroup

	// Scan STON.fi via API
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.updateSTONfiPricesViaAPI()
	}()

	// Scan DeDust via API
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.updateDedustPricesViaAPI()
	}()

	wg.Wait()
}

// updateSTONfiPricesViaAPI updates STON.fi prices only for pairs that exist in DeDust
// This avoids downloading 10MB+ of all pools and focuses on arbitrage-relevant pairs
func (s *Scanner) updateSTONfiPricesViaAPI() {
	// Get unique token pairs from DeDust state
	dedustPairs := s.getDedustTokenPairs()
	if len(dedustPairs) == 0 {
		logger.Debug("No DeDust pairs found, skipping STON.fi update")
		return
	}

	logger.Info("Checking STON.fi pools for DeDust pairs", logger.Int("pairs_to_check", len(dedustPairs)))

	var updated int
	var checked int
	var wg sync.WaitGroup
	var mu sync.Mutex

	// Rate limiter: max 10 concurrent requests, 100ms delay between batches
	sem := make(chan struct{}, 10)

	for _, pair := range dedustPairs {
		if s.ctx.Err() != nil {
			break
		}

		sem <- struct{}{} // Acquire slot
		wg.Add(1)

		go func(token0, token1 string) {
			defer wg.Done()
			defer func() { <-sem }() // Release slot

			// Query STON.fi for this specific pair
			pool := s.fetchSTONfiPoolForPair(token0, token1)
			if pool != nil && !pool.Deprecated {
				reserve0, errR0 := decimal.NewFromString(pool.Reserve0)
				if errR0 != nil {
					logger.Warn("Failed to parse STONfi cross-check reserve0",
						logger.String("pool", pool.Address),
						logger.String("raw_value", pool.Reserve0),
						logger.Err(errR0),
					)
					return
				}
				reserve1, errR1 := decimal.NewFromString(pool.Reserve1)
				if errR1 != nil {
					logger.Warn("Failed to parse STONfi cross-check reserve1",
						logger.String("pool", pool.Address),
						logger.String("raw_value", pool.Reserve1),
						logger.Err(errR1),
					)
					return
				}

				if !reserve0.IsZero() && !reserve1.IsZero() {
					price := reserve1.Div(reserve0)
					if price.IsPositive() {
						// Normalize pTON → native TON for cross-DEX matching
						t0 := normalizeTONNativeAddr(pool.Token0Address)
						t1 := normalizeTONNativeAddr(pool.Token1Address)
						s.state.SetPriceDecimal("ton", "stonfi", t0, t1, price)
						s.state.SetReservesByTokens("ton", "stonfi", pool.Address,
							t0, t1,
							reserve0.BigInt(), reserve1.BigInt(),
							s.getTokenDecimals("ton", t0), s.getTokenDecimals("ton", t1))
						// Feed swap data to ML pipeline (STON.fi polling path)
						s.fireSwapCallback("ton", "stonfi", pool.Address,
							t0, t1,
							reserve0.BigInt(), reserve1.BigInt(),
							int(s.getTokenDecimals("ton", t0)), int(s.getTokenDecimals("ton", t1)),
							0, "")

						mu.Lock()
						updated++
						mu.Unlock()
					}
				}
			}

			mu.Lock()
			checked++
			mu.Unlock()
		}(pair[0], pair[1])

		// Rate-limited delay to avoid API throttling
		if err := s.tonAPIRateLimiter.Wait(s.ctx); err != nil {
			break // context cancelled
		}
	}

	wg.Wait()

	logger.Info("STON.fi prices updated for DeDust pairs",
		logger.Int("checked", checked),
		logger.Int("updated", updated))

	if updated > 0 {
		s.updateStats(func(stats *ScannerStats) {
			stats.PriceUpdates += uint64(updated)
		})
	}
}

// getDedustTokenPairs returns unique token pairs from DeDust with original addresses
func (s *Scanner) getDedustTokenPairs() [][2]string {
	s.dedustPairsMu.RLock()
	defer s.dedustPairsMu.RUnlock()

	if len(s.dedustPairs) == 0 {
		return nil
	}

	// Return up to 500 pairs
	limit := 500
	if len(s.dedustPairs) < limit {
		limit = len(s.dedustPairs)
	}

	result := make([][2]string, limit)
	copy(result, s.dedustPairs[:limit])
	return result
}

// fetchSTONfiPoolForPair fetches a STON.fi pool for a specific token pair
func (s *Scanner) fetchSTONfiPoolForPair(token0, token1 string) *STONfiPool {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()

	// STON.fi endpoint: /v1/pools/by_market/{asset0}/{asset1}
	// Convert native TON address to STON.fi's pTON address for API queries
	url := fmt.Sprintf("https://api.ston.fi/v1/pools/by_market/%s/%s", toSTONfiAddr(token0), toSTONfiAddr(token1))

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil
	}

	resp, err := tonAPIClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode == 429 {
		// Rate limited, skip this pair
		return nil
	}

	if resp.StatusCode != 200 {
		// No pool found or error
		return nil
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024)) // 10MB limit
	if err != nil {
		return nil
	}

	// Response is array of pools for this pair
	var poolsResp STONfiPoolsResponse
	if err := json.Unmarshal(body, &poolsResp); err != nil {
		// Try direct pool response
		var pool STONfiPool
		if err := json.Unmarshal(body, &pool); err != nil {
			return nil
		}
		return &pool
	}

	if len(poolsResp.Pools) > 0 {
		return &poolsResp.Pools[0]
	}

	return nil
}

// updateDedustPricesViaAPI updates DeDust prices using REST API (batch, no rate limit issues)
func (s *Scanner) updateDedustPricesViaAPI() {
	// Increased timeout from 30s to 120s — DeDust API returns ~23MB (48K+ pools)
	ctx, cancel := context.WithTimeout(s.ctx, 120*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", "https://api.dedust.io/v2/pools", nil)
	if err != nil {
		return
	}

	resp, err := tonAPIClient.Do(req)
	if err != nil {
		logger.Debug("DeDust API request failed", logger.Err(err))
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == 429 {
		logger.Warn("DeDust API rate limited (429), will retry next cycle")
		return
	}

	if resp.StatusCode != 200 {
		logger.Debug("DeDust API error", logger.Int("status", resp.StatusCode))
		return
	}

	// DeDust API returns ~23MB (48K+ pools), increase limit from 10MB to 50MB
	body, err := io.ReadAll(io.LimitReader(resp.Body, 50*1024*1024)) // 50MB limit for DeDust
	if err != nil {
		return
	}

	var pools []DedustPool
	if err := json.Unmarshal(body, &pools); err != nil {
		logger.Debug("Failed to decode DeDust response",
			logger.Int("body_size", len(body)),
			logger.Err(err),
		)
		return
	}

	logger.Info("DeDust pools received for price update", logger.Int("count", len(pools)))

	nativeTONAddr := "EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c"
	var updated int

	// Collect unique pairs with original addresses for STON.fi cross-check
	seenPairs := make(map[string]bool)
	var newPairs [][2]string

	for _, pool := range pools {
		if len(pool.Assets) < 2 || len(pool.Reserves) < 2 {
			continue
		}

		reserve0, errR0 := decimal.NewFromString(pool.Reserves[0])
		if errR0 != nil {
			logger.Warn("Failed to parse DeDust price update reserve0",
				logger.String("pool", pool.Address),
				logger.String("raw_value", pool.Reserves[0]),
				logger.Err(errR0),
			)
			continue
		}
		reserve1, errR1 := decimal.NewFromString(pool.Reserves[1])
		if errR1 != nil {
			logger.Warn("Failed to parse DeDust price update reserve1",
				logger.String("pool", pool.Address),
				logger.String("raw_value", pool.Reserves[1]),
				logger.Err(errR1),
			)
			continue
		}
		if reserve0.IsZero() || reserve1.IsZero() {
			continue
		}

		// Get token addresses (preserve original case!)
		var token0Addr, token1Addr string
		if pool.Assets[0].Type == "native" {
			token0Addr = nativeTONAddr
		} else {
			token0Addr = pool.Assets[0].Address
		}
		if pool.Assets[1].Type == "native" {
			token1Addr = nativeTONAddr
		} else {
			token1Addr = pool.Assets[1].Address
		}

		if token0Addr == "" || token1Addr == "" {
			continue
		}

		// Calculate and update price
		price := reserve1.Div(reserve0)
		if price.IsPositive() {
			s.state.SetPriceDecimal("ton", "dedust", token0Addr, token1Addr, price)
			s.state.SetReservesByTokens("ton", "dedust", pool.Address,
				token0Addr, token1Addr,
				reserve0.BigInt(), reserve1.BigInt(),
				s.getTokenDecimals("ton", token0Addr), s.getTokenDecimals("ton", token1Addr))
			// Feed swap data to ML pipeline (DeDust polling path)
			s.fireSwapCallback("ton", "dedust", pool.Address,
				token0Addr, token1Addr,
				reserve0.BigInt(), reserve1.BigInt(),
				int(s.getTokenDecimals("ton", token0Addr)), int(s.getTokenDecimals("ton", token1Addr)),
				0, "")
			updated++

			// Cache token symbols from DeDust metadata
			if pool.Assets[0].Type == "native" {
				s.CacheTokenSymbol("ton", token0Addr, "TON")
			} else if pool.Assets[0].Metadata != nil && pool.Assets[0].Metadata.Symbol != "" {
				s.CacheTokenSymbol("ton", token0Addr, pool.Assets[0].Metadata.Symbol)
			}
			if pool.Assets[1].Type == "native" {
				s.CacheTokenSymbol("ton", token1Addr, "TON")
			} else if pool.Assets[1].Metadata != nil && pool.Assets[1].Metadata.Symbol != "" {
				s.CacheTokenSymbol("ton", token1Addr, pool.Assets[1].Metadata.Symbol)
			}

			// Store pair with original addresses for STON.fi lookup
			pairKey := token0Addr + "_" + token1Addr
			if token1Addr < token0Addr {
				pairKey = token1Addr + "_" + token0Addr
			}
			if !seenPairs[pairKey] {
				seenPairs[pairKey] = true
				newPairs = append(newPairs, [2]string{token0Addr, token1Addr})
			}
		}
	}

	// Update global pairs list for STON.fi cross-check
	if len(newPairs) > 0 {
		s.dedustPairsMu.Lock()
		s.dedustPairs = newPairs
		s.dedustPairsMu.Unlock()
		logger.Debug("Stored DeDust pairs for STON.fi lookup", logger.Int("count", len(newPairs)))
	}

	if updated > 0 {
		logger.Info("DeDust prices updated", logger.Int("count", updated))
		s.updateStats(func(stats *ScannerStats) {
			stats.PriceUpdates += uint64(updated)
		})
	} else {
		logger.Debug("DeDust: no prices updated from pools")
	}
}

// processEvents processes incoming events
func (s *Scanner) processEvents() {
	defer s.wg.Done()

	for {
		select {
		case <-s.ctx.Done():
			return

		case update, ok := <-s.priceUpdates:
			if !ok {
				return
			}
			s.state.SetPriceDecimal(update.Chain, update.DEX, update.Token0, update.Token1, update.Price)
			if update.Reserves != nil {
				if update.Reserves.ActiveBinReserve0 != nil || update.Reserves.ActiveBinReserve1 != nil {
					// LB pool with bin-level data — store the full struct to preserve ActiveBinReserve fields
					update.Reserves.PoolAddress = update.Pool
					update.Reserves.Timestamp = time.Now()
					s.state.SetReservesDirect(update.Chain, update.DEX, update.Pool,
						update.Token0, update.Token1,
						update.Reserves, update.Token0Dec, update.Token1Dec)
				} else if update.Reserves.SqrtPriceX96 != nil && update.Reserves.SqrtPriceX96.Sign() > 0 {
					// V3/Algebra pool — store the full struct to preserve V3 concentrated liquidity data
					update.Reserves.PoolAddress = update.Pool
					update.Reserves.Timestamp = time.Now()
					s.state.SetReservesDirect(update.Chain, update.DEX, update.Pool,
						update.Token0, update.Token1,
						update.Reserves, update.Token0Dec, update.Token1Dec)
				} else if update.Reserves.Fee > 0 {
					s.state.SetReservesByTokensWithFee(update.Chain, update.DEX, update.Pool,
						update.Token0, update.Token1,
						update.Reserves.Reserve0, update.Reserves.Reserve1,
						update.Token0Dec, update.Token1Dec, update.Reserves.Fee)
				} else {
					s.state.SetReservesByTokens(update.Chain, update.DEX, update.Pool,
						update.Token0, update.Token1,
						update.Reserves.Reserve0, update.Reserves.Reserve1,
						update.Token0Dec, update.Token1Dec)
				}
				// Feed swap data to ML pipeline (polling path)
				s.fireSwapCallback(update.Chain, update.DEX, update.Pool,
					update.Token0, update.Token1,
					update.Reserves.Reserve0, update.Reserves.Reserve1,
					int(update.Token0Dec), int(update.Token1Dec), update.BlockNum, "")
			}
			// Zero ALL fields before returning to pool
			// to prevent data corruption on reuse (stale Chain/DEX/Token/Price values)
			update.Chain = ""
			update.DEX = ""
			update.Pool = ""
			update.Token0 = ""
			update.Token1 = ""
			update.Token0Dec = 0
			update.Token1Dec = 0
			update.Price = decimal.Zero
			update.Reserves = nil
			update.Timestamp = time.Time{}
			update.BlockNum = 0
			priceUpdatePool.Put(update)

		case update, ok := <-s.gasUpdates:
			if !ok {
				return
			}
			_ = update // Already handled in trackGasPrice
		}
	}
}

// AddTarget adds a scan target
func (s *Scanner) AddTarget(target *ScanTarget) {
	s.targetsMu.Lock()
	defer s.targetsMu.Unlock()

	// Build index key for O(1) lookup
	indexKey := target.Chain + ":" + strings.ToLower(target.PoolAddr)

	// Skip if already exists (prevent duplicates)
	if _, exists := s.targetsIndex[indexKey]; exists {
		return
	}

	// Respect configured max targets (0 = unlimited)
	maxTargets := limits.Get().Scanner.Discovery.MaxTargets
	if maxTargets > 0 && s.targetCount >= maxTargets {
		logger.Warn("Max scan targets reached, skipping new target",
			logger.String("chain", target.Chain),
			logger.String("pool", target.PoolAddr),
			logger.Int("max", maxTargets),
		)
		return
	}

	s.targets[target.Chain] = append(s.targets[target.Chain], target)
	s.targetsIndex[indexKey] = target
	s.targetCount++

	// Rate-limit: log every 1000th target to avoid log spam
	if s.targetCount%1000 == 0 {
		logger.Info("Scan targets milestone",
			logger.String("chain", target.Chain),
			logger.Int("total_targets", s.targetCount),
		)
	}
}

// RemoveTarget removes a scan target
func (s *Scanner) RemoveTarget(chain, pool string) {
	s.targetsMu.Lock()
	defer s.targetsMu.Unlock()

	// Remove from index
	indexKey := chain + ":" + strings.ToLower(pool)
	delete(s.targetsIndex, indexKey)

	targets := s.targets[chain]
	for i, t := range targets {
		if t.PoolAddr == pool {
			s.targets[chain] = append(targets[:i], targets[i+1:]...)
			s.targetCount--
			break
		}
	}
}

// GetTargets returns all targets for a chain
func (s *Scanner) GetTargets(chain string) []*ScanTarget {
	s.targetsMu.RLock()
	defer s.targetsMu.RUnlock()

	targets := s.targets[chain]
	result := make([]*ScanTarget, len(targets))
	copy(result, targets)
	return result
}

// RemoveTargetsByToken removes all scan targets that contain the given token address.
// Returns the number of targets removed.
func (s *Scanner) RemoveTargetsByToken(chain, token string) int {
	s.targetsMu.Lock()
	defer s.targetsMu.Unlock()

	tokenLower := strings.ToLower(token)
	targets := s.targets[chain]
	removed := 0
	kept := make([]*ScanTarget, 0, len(targets))

	for _, t := range targets {
		if strings.EqualFold(t.Token0, tokenLower) || strings.EqualFold(t.Token1, tokenLower) {
			// Remove from index
			indexKey := chain + ":" + strings.ToLower(t.PoolAddr)
			delete(s.targetsIndex, indexKey)
			removed++
		} else {
			kept = append(kept, t)
		}
	}

	if removed > 0 {
		s.targets[chain] = kept
		s.targetCount -= removed
		logger.Info("Removed targets by token",
			logger.String("chain", chain),
			logger.String("token", token),
			logger.Int("removed", removed),
		)
	}
	return removed
}

// GetTargetDEXName returns the DEX name for a pool address from scan targets.
// Returns empty string if the pool is not found.
func (s *Scanner) GetTargetDEXName(chain, poolAddr string) string {
	s.targetsMu.RLock()
	defer s.targetsMu.RUnlock()

	indexKey := chain + ":" + strings.ToLower(poolAddr)
	if target, ok := s.targetsIndex[indexKey]; ok {
		return target.DEX
	}
	return ""
}

// GetStats returns scanner statistics
func (s *Scanner) GetStats() ScannerStats {
	s.statsMu.RLock()
	defer s.statsMu.RUnlock()

	stats := s.stats
	stats.PoolsMonitored = s.targetCount
	return stats
}

type poolRegisterFn func(token0, token1, pool ethcommon.Address)

func parseV3PoolCreated(log ethtypes.Log) (ethcommon.Address, ethcommon.Address, ethcommon.Address, bool) {
	if len(log.Topics) < 3 || len(log.Data) < 64 {
		return ethcommon.Address{}, ethcommon.Address{}, ethcommon.Address{}, false
	}
	token0 := ethcommon.BytesToAddress(log.Topics[1].Bytes()[12:32])
	token1 := ethcommon.BytesToAddress(log.Topics[2].Bytes()[12:32])
	pool := ethcommon.BytesToAddress(log.Data[32:64])
	if token0 == (ethcommon.Address{}) || token1 == (ethcommon.Address{}) || pool == (ethcommon.Address{}) {
		return ethcommon.Address{}, ethcommon.Address{}, ethcommon.Address{}, false
	}
	return token0, token1, pool, true
}

func parseAlgebraPoolCreated(log ethtypes.Log) (ethcommon.Address, ethcommon.Address, ethcommon.Address, bool) {
	if len(log.Topics) < 3 {
		return ethcommon.Address{}, ethcommon.Address{}, ethcommon.Address{}, false
	}
	token0 := ethcommon.BytesToAddress(log.Topics[1].Bytes()[12:32])
	token1 := ethcommon.BytesToAddress(log.Topics[2].Bytes()[12:32])
	var pool ethcommon.Address
	if len(log.Topics) >= 4 {
		pool = ethcommon.BytesToAddress(log.Topics[3].Bytes()[12:32])
	} else if len(log.Data) >= 32 {
		pool = ethcommon.BytesToAddress(log.Data[12:32])
	}
	if token0 == (ethcommon.Address{}) || token1 == (ethcommon.Address{}) || pool == (ethcommon.Address{}) {
		return ethcommon.Address{}, ethcommon.Address{}, ethcommon.Address{}, false
	}
	return token0, token1, pool, true
}

func parseV2PairCreated(log ethtypes.Log) (ethcommon.Address, ethcommon.Address, ethcommon.Address, bool) {
	if len(log.Topics) < 3 || len(log.Data) < 64 {
		return ethcommon.Address{}, ethcommon.Address{}, ethcommon.Address{}, false
	}
	token0 := ethcommon.BytesToAddress(log.Topics[1].Bytes()[12:32])
	token1 := ethcommon.BytesToAddress(log.Topics[2].Bytes()[12:32])
	pair := ethcommon.BytesToAddress(log.Data[12:32])
	if token0 == (ethcommon.Address{}) || token1 == (ethcommon.Address{}) || pair == (ethcommon.Address{}) {
		return ethcommon.Address{}, ethcommon.Address{}, ethcommon.Address{}, false
	}
	return token0, token1, pair, true
}

func (s *Scanner) enumerateFactoryPoolsByEvents(
	ctx context.Context,
	chain, dexName string,
	factory ethcommon.Address,
	topics []ethcommon.Hash,
	parse func(ethtypes.Log) (ethcommon.Address, ethcommon.Address, ethcommon.Address, bool),
	register poolRegisterFn,
	startBlock ...uint64,
) (int, error) {
	client, ok := s.evmClients[chain]
	if !ok {
		return 0, fmt.Errorf("no EVM client for chain %s", chain)
	}
	ethClient, err := client.GetClient()
	if err != nil {
		return 0, err
	}

	latest, err := ethClient.BlockNumber(ctx)
	if err != nil {
		return 0, err
	}

	rangeSize := limits.Get().Scanner.Discovery.EventRangeSize
	if rangeSize == 0 {
		rangeSize = 5000
	}
	minRange := limits.Get().Scanner.Discovery.EventRangeMin
	if minRange == 0 {
		minRange = 500
	}
	maxRetries := limits.Get().Scanner.Discovery.EventMaxRetries
	if maxRetries <= 0 {
		maxRetries = 5
	}

	// Determine scan start block:
	// 1. If explicit startBlock provided, use it
	// 2. Otherwise use latest - 5M (~2 weeks on Arbitrum, ~17 days on BSC)
	scanFrom := uint64(0)
	if len(startBlock) > 0 && startBlock[0] > 0 {
		scanFrom = startBlock[0]
	}
	if scanFrom == 0 {
		const defaultLookback = 5_000_000
		if latest > defaultLookback {
			scanFrom = latest - defaultLookback
		}
	}
	if scanFrom > latest {
		scanFrom = 0
	}

	logger.Info("Factory event scan range",
		logger.String("chain", chain),
		logger.String("dex", dexName),
		logger.Uint64("from_block", scanFrom),
		logger.Uint64("latest_block", latest),
		logger.Uint64("range", latest-scanFrom),
	)

	discovered := 0
	processedRanges := 0
	for from := scanFrom; from <= latest; {
		to := minUint64(from+rangeSize-1, latest)

		retries := 0
		backoff := time.Duration(0)
		for {
			if err := s.discoveryRateLimiter.Wait(ctx); err != nil {
				return discovered, err
			}

			logs, err := ethClient.FilterLogs(ctx, ethereum.FilterQuery{
				FromBlock: big.NewInt(int64(from)),
				ToBlock:   big.NewInt(int64(to)),
				Addresses: []ethcommon.Address{factory},
				Topics:    [][]ethcommon.Hash{topics},
			})
			if err != nil {
				retries++
				if isRateLimitError(err) && rangeSize > minRange {
					rangeSize = rangeSize / 2
					if rangeSize < minRange {
						rangeSize = minRange
					}
				}
				if isRateLimitError(err) {
					backoff = backoff*2 + time.Duration(retries*retries)*200*time.Millisecond
					if backoff > 10*time.Second {
						backoff = 10 * time.Second
					}
				} else {
					backoff = time.Duration(retries*retries) * 200 * time.Millisecond
					if backoff > 5*time.Second {
						backoff = 5 * time.Second
					}
				}
				time.Sleep(backoff)
				if retries <= maxRetries {
					continue
				}
				return discovered, fmt.Errorf("factory log scan failed (%s/%s) range %d-%d: %w", chain, dexName, from, to, err)
			}

			for _, lg := range logs {
				t0, t1, pool, ok := parse(lg)
				if !ok {
					continue
				}
				register(t0, t1, pool)
				discovered++
				if discovered%5000 == 0 {
					logger.Info("Factory discovery progress",
						logger.String("chain", chain),
						logger.String("dex", dexName),
						logger.Int("pools", discovered),
					)
				}
			}

			processedRanges++
			if processedRanges%50 == 0 || to == latest {
				logger.Info("Factory scan progress",
					logger.String("chain", chain),
					logger.String("dex", dexName),
					logger.Uint64("from", from),
					logger.Uint64("to", to),
					logger.Uint64("latest", latest),
					logger.Int("pools", discovered),
				)
			}

			// Gradually increase range size after successful calls
			if rangeSize < 20000 {
				rangeSize += 500
			}
			break
		}

		from = to + 1
	}

	return discovered, nil
}

func (s *Scanner) enumerateLBPools(
	ctx context.Context,
	chain, dexName string,
	client *dex.TraderJoeLBClient,
	register poolRegisterFn,
) (int, error) {
	total, err := client.GetNumberOfLBPairs(ctx)
	if err != nil {
		return 0, err
	}
	if total <= 0 {
		return 0, nil
	}

	discovered := 0
	maxRetries := 5
	for i := int64(0); i < total; i++ {
		retries := 0
		for {
			if err := s.discoveryRateLimiter.Wait(ctx); err != nil {
				return discovered, err
			}
			pairAddr, err := client.GetLBPairAtIndex(ctx, i)
			if err != nil {
				retries++
				if isRateLimitError(err) {
					backoff := time.Duration(retries*retries) * 200 * time.Millisecond
					if backoff > 5*time.Second {
						backoff = 5 * time.Second
					}
					time.Sleep(backoff)
					if retries <= maxRetries {
						continue
					}
				}
				return discovered, fmt.Errorf("LB pair index %d failed: %w", i, err)
			}

			if pairAddr == (ethcommon.Address{}) {
				break
			}

			t0, t1, err := client.GetPairTokens(ctx, pairAddr)
			if err != nil {
				retries++
				if isRateLimitError(err) {
					backoff := time.Duration(retries*retries) * 200 * time.Millisecond
					if backoff > 5*time.Second {
						backoff = 5 * time.Second
					}
					time.Sleep(backoff)
					if retries <= maxRetries {
						continue
					}
				}
				return discovered, fmt.Errorf("LB pair tokens failed (index %d): %w", i, err)
			}

			register(t0, t1, pairAddr)
			discovered++
			break
		}
	}

	return discovered, nil
}

// autoDiscoverPools discovers pools from ALL DEX types: V2 factories, V3 factories,
// Algebra, LB, Balancer, Fluid. No artificial limits — scans everything.
func (s *Scanner) autoDiscoverPools() {
	logger.Info("Starting FULL auto-discovery of ALL pools (V2+V3+Algebra+LB+Balancer+Fluid)")

	// Initialize discovery status
	s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
		d.Phase = "discovering"
		d.StartedAt = time.Now()
		d.Message = "Discovering ALL pools from ALL DEX factories..."
		d.ChainProgress = make(map[string]*ChainDiscovery)
	})

	discoveryTimeout := limits.Get().Scanner.Timeouts.PoolDiscovery
	if discoveryTimeout <= 0 {
		discoveryTimeout = 10 * time.Minute
	}

	var totalDiscoveredMu sync.Mutex
	totalDiscovered := 0

	// pairKey -> list of DEXes and pool addresses
	type pairInfo struct {
		dexes     []string
		poolAddrs []string
	}
	// chain -> (pairKey -> pairInfo) with mutex
	var pairsMu sync.Mutex
	pairsByChain := make(map[string]map[string]*pairInfo)
	maxPoolsPerDEX := limits.Get().Scanner.Discovery.MaxPoolsPerDEX
	poolsPerDEX := make(map[string]map[string]int)
	var poolsPerDEXMu sync.Mutex

	// Helper to register a discovered pool
	registerPool := func(chain, dexName, poolAddr, token0, token1 string) {
		if maxPoolsPerDEX > 0 {
			poolsPerDEXMu.Lock()
			perChain := poolsPerDEX[chain]
			if perChain == nil {
				perChain = make(map[string]int)
				poolsPerDEX[chain] = perChain
			}
			if perChain[dexName] >= maxPoolsPerDEX {
				poolsPerDEXMu.Unlock()
				logger.Debug("Max pools reached for DEX",
					logger.String("chain", chain),
					logger.String("dex", dexName),
					logger.String("pool", poolAddr),
				)
				return
			}
			perChain[dexName]++
			poolsPerDEXMu.Unlock()
		}
		token0Dec := s.getTokenDecimals(chain, token0)
		token1Dec := s.getTokenDecimals(chain, token1)

		target := &ScanTarget{
			Chain:     chain,
			DEX:       dexName,
			PoolAddr:  poolAddr,
			Token0:    token0,
			Token1:    token1,
			Token0Dec: token0Dec,
			Token1Dec: token1Dec,
		}
		s.AddTarget(target)
		s.notifyPoolDiscovered(chain, poolAddr, dexName, token0, token1, decimal.NewFromInt(10000))

		totalDiscoveredMu.Lock()
		totalDiscovered++
		totalDiscoveredMu.Unlock()

		// Build normalized pair key (lower address first)
		t0, t1 := token0, token1
		if strings.ToLower(t0) > strings.ToLower(t1) {
			t0, t1 = t1, t0
		}
		pairKey := strings.ToLower(t0 + "_" + t1)

		pairsMu.Lock()
		if pairsByChain[chain] == nil {
			pairsByChain[chain] = make(map[string]*pairInfo)
		}
		if pairsByChain[chain][pairKey] == nil {
			pairsByChain[chain][pairKey] = &pairInfo{dexes: []string{}, poolAddrs: []string{}}
		}
		pairsByChain[chain][pairKey].dexes = append(pairsByChain[chain][pairKey].dexes, dexName)
		pairsByChain[chain][pairKey].poolAddrs = append(pairsByChain[chain][pairKey].poolAddrs, poolAddr)
		pairsMu.Unlock()
	}

	// Initialize chain progress
	for chain := range s.evmDEXes {
		pairsMu.Lock()
		pairsByChain[chain] = make(map[string]*pairInfo)
		pairsMu.Unlock()
		chainCopy := chain
		s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
			d.ChainProgress[chainCopy] = &ChainDiscovery{
				Chain:  chainCopy,
				DEXes:  make(map[string]*DEXDiscovery),
				Status: "discovering",
			}
		})
	}

	// Phase 1: V2 factory enumeration — scan ALL pairs (no limits, no liquidity filter)
	logger.Info("Phase 1: V2 factory full enumeration")

	var wg sync.WaitGroup
	phase1Sem := make(chan struct{}, limits.Get().Scanner.Discovery.Semaphore)
	if cap(phase1Sem) == 0 {
		phase1Sem = make(chan struct{}, 2)
	}
	for chain, dexClients := range s.evmDEXes {
		for dexName, dexClient := range dexClients {
			v2Client, ok := dexClient.(*dex.UniswapV2Client)
			if !ok {
				continue
			}

			s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
				if d.ChainProgress[chain] != nil {
					d.ChainProgress[chain].DEXes[dexName] = &DEXDiscovery{DEX: dexName, Status: "discovering"}
				}
			})

			wg.Add(1)
			phase1Sem <- struct{}{}
			go func(chain, dexName string, v2Client *dex.UniswapV2Client) {
				defer wg.Done()
				defer func() { <-phase1Sem }()

				logger.Info("V2 discovery starting (factory events)",
					logger.String("chain", chain),
					logger.String("dex", dexName),
				)

				ctx, cancel := context.WithTimeout(s.ctx, discoveryTimeout)
				count, err := s.enumerateFactoryPoolsByEvents(
					ctx, chain, dexName, v2Client.GetFactoryAddress(),
					[]ethcommon.Hash{v2PairCreatedTopic},
					parseV2PairCreated,
					func(t0, t1, pool ethcommon.Address) {
						registerPool(chain, dexName, pool.Hex(), t0.Hex(), t1.Hex())
					},
				)
				cancel()

				if err != nil || count == 0 {
					if err != nil {
						logger.Warn("V2 event discovery failed, falling back to index scan",
							logger.String("chain", chain),
							logger.String("dex", dexName),
							logger.Err(err),
						)
					} else {
						logger.Info("V2 event discovery found 0 pools (may have different event topic), falling back to index scan",
							logger.String("chain", chain),
							logger.String("dex", dexName),
						)
					}
					ctx, cancel := context.WithTimeout(s.ctx, discoveryTimeout)
					pairs, err2 := v2Client.DiscoverTopPairs(ctx, 0, decimal.Zero)
					cancel()
					if err2 != nil {
						logger.Warn("V2 fallback index scan failed",
							logger.String("chain", chain),
							logger.String("dex", dexName),
							logger.Err(err2),
						)
						s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
							if d.ChainProgress[chain] != nil && d.ChainProgress[chain].DEXes[dexName] != nil {
								d.ChainProgress[chain].DEXes[dexName].Status = "error"
								d.ChainProgress[chain].DEXes[dexName].Error = err2.Error()
							}
						})
						return
					}
					for _, pair := range pairs {
						registerPool(chain, dexName, pair.PairAddress.Hex(), pair.Token0.Hex(), pair.Token1.Hex())
					}
					count = len(pairs)
				}

				s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
					if d.ChainProgress[chain] != nil && d.ChainProgress[chain].DEXes[dexName] != nil {
						d.ChainProgress[chain].DEXes[dexName].PoolsFound = count
						d.ChainProgress[chain].DEXes[dexName].Status = "complete"
					}
					if d.ChainProgress[chain] != nil {
						d.ChainProgress[chain].TotalPools += count
					}
					d.TotalPools += count
				})

				logger.Info("V2 discovery complete",
					logger.String("chain", chain),
					logger.String("dex", dexName),
					logger.Int("pools", count),
				)
			}(chain, dexName, v2Client)
		}
	}
	wg.Wait()

	totalDiscoveredMu.Lock()
	v2Total := totalDiscovered
	totalDiscoveredMu.Unlock()
	logger.Info("Phase 1 complete: V2 factory scan", logger.Int("total_v2", v2Total))

	// Phase 2: V3 + Algebra + LB enumeration via factory events / indices
	// No token pair probing (avoids combinatorial explosion)
	logger.Info("Phase 2: V3/Algebra/LB factory enumeration")

	var phase2Wg sync.WaitGroup
	phase2Sem := make(chan struct{}, limits.Get().Scanner.Discovery.Semaphore)
	if cap(phase2Sem) == 0 {
		phase2Sem = make(chan struct{}, 2)
	}

	for chain, dexClients := range s.evmDEXes {
		for dexName, dc := range dexClients {
			switch client := dc.(type) {
			case *dex.UniswapV3Client:
				s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
					if d.ChainProgress[chain] != nil {
						d.ChainProgress[chain].DEXes[dexName] = &DEXDiscovery{DEX: dexName, Status: "discovering"}
					}
				})
				phase2Wg.Add(1)
				phase2Sem <- struct{}{}
				go func(chain, dexName string, client *dex.UniswapV3Client) {
					defer phase2Wg.Done()
					defer func() { <-phase2Sem }()
					ctx, cancel := context.WithTimeout(s.ctx, discoveryTimeout)
					defer cancel()

					count, err := s.enumerateFactoryPoolsByEvents(
						ctx, chain, dexName, client.GetFactoryAddress(),
						[]ethcommon.Hash{v3PoolCreatedTopic},
						parseV3PoolCreated,
						func(t0, t1, pool ethcommon.Address) {
							registerPool(chain, dexName, pool.Hex(), t0.Hex(), t1.Hex())
						},
					)
					if err != nil {
						logger.Warn("V3 factory event scan failed",
							logger.String("chain", chain),
							logger.String("dex", dexName),
							logger.Err(err),
						)
						s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
							if d.ChainProgress[chain] != nil && d.ChainProgress[chain].DEXes[dexName] != nil {
								d.ChainProgress[chain].DEXes[dexName].Status = "error"
								d.ChainProgress[chain].DEXes[dexName].Error = err.Error()
							}
						})
						return
					}
					s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
						if d.ChainProgress[chain] != nil && d.ChainProgress[chain].DEXes[dexName] != nil {
							d.ChainProgress[chain].DEXes[dexName].PoolsFound = count
							d.ChainProgress[chain].DEXes[dexName].Status = "complete"
						}
						if d.ChainProgress[chain] != nil {
							d.ChainProgress[chain].TotalPools += count
						}
						d.TotalPools += count
					})
				}(chain, dexName, client)

			case *dex.AlgebraClient:
				s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
					if d.ChainProgress[chain] != nil {
						d.ChainProgress[chain].DEXes[dexName] = &DEXDiscovery{DEX: dexName, Status: "discovering"}
					}
				})
				phase2Wg.Add(1)
				phase2Sem <- struct{}{}
				go func(chain, dexName string, client *dex.AlgebraClient) {
					defer phase2Wg.Done()
					defer func() { <-phase2Sem }()
					ctx, cancel := context.WithTimeout(s.ctx, discoveryTimeout)
					defer cancel()

					count, err := s.enumerateFactoryPoolsByEvents(
						ctx, chain, dexName, client.GetFactoryAddress(),
						[]ethcommon.Hash{algebraPoolCreatedTopic, algebraPoolTopic},
						parseAlgebraPoolCreated,
						func(t0, t1, pool ethcommon.Address) {
							registerPool(chain, dexName, pool.Hex(), t0.Hex(), t1.Hex())
						},
					)
					if err != nil {
						logger.Warn("Algebra factory event scan failed",
							logger.String("chain", chain),
							logger.String("dex", dexName),
							logger.Err(err),
						)
						s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
							if d.ChainProgress[chain] != nil && d.ChainProgress[chain].DEXes[dexName] != nil {
								d.ChainProgress[chain].DEXes[dexName].Status = "error"
								d.ChainProgress[chain].DEXes[dexName].Error = err.Error()
							}
						})
						return
					}
					s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
						if d.ChainProgress[chain] != nil && d.ChainProgress[chain].DEXes[dexName] != nil {
							d.ChainProgress[chain].DEXes[dexName].PoolsFound = count
							d.ChainProgress[chain].DEXes[dexName].Status = "complete"
						}
						if d.ChainProgress[chain] != nil {
							d.ChainProgress[chain].TotalPools += count
						}
						d.TotalPools += count
					})
				}(chain, dexName, client)

			case *dex.TraderJoeLBClient:
				s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
					if d.ChainProgress[chain] != nil {
						d.ChainProgress[chain].DEXes[dexName] = &DEXDiscovery{DEX: dexName, Status: "discovering"}
					}
				})
				phase2Wg.Add(1)
				phase2Sem <- struct{}{}
				go func(chain, dexName string, client *dex.TraderJoeLBClient) {
					defer phase2Wg.Done()
					defer func() { <-phase2Sem }()
					ctx, cancel := context.WithTimeout(s.ctx, discoveryTimeout)
					defer cancel()

					count, err := s.enumerateLBPools(ctx, chain, dexName, client, func(t0, t1, pool ethcommon.Address) {
						registerPool(chain, dexName, pool.Hex(), t0.Hex(), t1.Hex())
					})
					if err != nil {
						logger.Warn("LB factory enumeration failed",
							logger.String("chain", chain),
							logger.String("dex", dexName),
							logger.Err(err),
						)
						s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
							if d.ChainProgress[chain] != nil && d.ChainProgress[chain].DEXes[dexName] != nil {
								d.ChainProgress[chain].DEXes[dexName].Status = "error"
								d.ChainProgress[chain].DEXes[dexName].Error = err.Error()
							}
						})
						return
					}
					s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
						if d.ChainProgress[chain] != nil && d.ChainProgress[chain].DEXes[dexName] != nil {
							d.ChainProgress[chain].DEXes[dexName].PoolsFound = count
							d.ChainProgress[chain].DEXes[dexName].Status = "complete"
						}
						if d.ChainProgress[chain] != nil {
							d.ChainProgress[chain].TotalPools += count
						}
						d.TotalPools += count
					})
				}(chain, dexName, client)
			}
		}
	}

	phase2Wg.Wait()

	totalDiscoveredMu.Lock()
	phase2Total := totalDiscovered - v2Total
	totalDiscoveredMu.Unlock()
	logger.Info("Phase 2 complete: V3/Algebra/LB enumeration", logger.Int("new_pools", phase2Total))

	// Phase 3: Direct pool enumeration for Balancer V3 and Fluid
	// These DEXes have dedicated enumeration methods.
	logger.Info("Phase 3: Balancer V3 + Fluid factory enumeration")

	for chain, dexClients := range s.evmDEXes {
		for dexName, dc := range dexClients {
			switch client := dc.(type) {
			case *dex.FluidClient:
				logger.Info("Discovering Fluid pools", logger.String("chain", chain))
				ctx, cancel := context.WithTimeout(s.ctx, discoveryTimeout)
				pools, err := client.GetAllPools(ctx)
				cancel()
				if err != nil {
					logger.Warn("Fluid pool discovery failed", logger.String("chain", chain), logger.Err(err))
					continue
				}

				for _, poolAddr := range pools {
					ctx2, cancel2 := context.WithTimeout(s.ctx, 5*time.Second)
					t0, t1, err := client.GetPoolConstants(ctx2, poolAddr)
					cancel2()
					if err != nil {
						continue
					}
					registerPool(chain, dexName, poolAddr.Hex(), t0.Hex(), t1.Hex())
				}
				logger.Info("Fluid pools discovered", logger.String("chain", chain), logger.Int("pools", len(pools)))

			case *dex.BalancerV3Client:
				logger.Info("Discovering Balancer V3 pools", logger.String("chain", chain))
				ctx, cancel := context.WithTimeout(s.ctx, discoveryTimeout)
				pools, err := client.DiscoverPools(ctx)
				cancel()
				if err != nil {
					logger.Warn("Balancer V3 pool discovery failed", logger.String("chain", chain), logger.Err(err))
					continue
				}

				for _, pool := range pools {
					registerPool(chain, dexName, pool.PoolAddress.Hex(), pool.Token0.Hex(), pool.Token1.Hex())
				}
				logger.Info("Balancer V3 pools discovered", logger.String("chain", chain), logger.Int("pools", len(pools)))
			}
		}
	}

	totalDiscoveredMu.Lock()
	grandTotal := totalDiscovered
	totalDiscoveredMu.Unlock()
	logger.Info("All pool discoveries completed (Phase 1-3)", logger.Int("total_pools", grandTotal))

	// Register pairs that exist on multiple DEXes with detector
	if s.detector != nil {
		registeredPairs := 0
		pairsMu.Lock()
		for chain, pairs := range pairsByChain {
			for pairKey, info := range pairs {
				if len(info.dexes) >= 2 {
					// This pair exists on multiple DEXes - can be used for arbitrage!
					tokens := strings.Split(pairKey, "_")
					if len(tokens) == 2 {
						// Get real token decimals instead of hardcoding 18
						token0Dec := s.getTokenDecimals(chain, tokens[0])
						token1Dec := s.getTokenDecimals(chain, tokens[1])

						tokenPair := &detector.TokenPair{
							Token0:    tokens[0],
							Token1:    tokens[1],
							Token0Dec: token0Dec,
							Token1Dec: token1Dec,
							DEXes:     info.dexes,
							MinSpread: decimal.NewFromFloat(0.3), // 0.3% minimum spread (more sensitive)
						}
						s.detector.AddPair(chain, tokenPair)
						registeredPairs++

						logger.Debug("Registered arbitrage pair",
							logger.String("chain", chain),
							logger.String("token0", truncAddr(tokens[0], 10)),
							logger.String("token1", truncAddr(tokens[1], 10)),
							logger.Any("dexes", info.dexes),
						)
					}
				}
			}
		}
		pairsMu.Unlock()

		logger.Info("Registered arbitrage pairs with detector",
			logger.Int("count", registeredPairs),
		)

		// Update common pairs count
		s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
			d.CommonPairs = registeredPairs
			d.Message = fmt.Sprintf("Found %d arbitrage pairs", registeredPairs)
		})

		// Dynamic discovery from live Sync events handles all remaining pairs.
		// Instead of scanning first N pairs by index (which misses popular pairs
		// on large DEXes), we learn pools from actual trading activity.
		logger.Info("Dynamic pool discovery active — pools discovered from live Sync events",
			logger.Int("registered_from_config", registeredPairs),
		)
		s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
			d.Message = fmt.Sprintf("Dynamic discovery active. %d pairs from config, more from live Sync events.", registeredPairs)
		})
	}

	// Discover TON pools in parallel
	// Track discoverTONPools in WaitGroup to prevent goroutine leak
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.discoverTONPools()
	}()

	// Final status update
	totalDiscoveredMu.Lock()
	finalTotal := totalDiscovered
	totalDiscoveredMu.Unlock()

	s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
		d.Phase = "scanning"
		d.CurrentChain = ""
		d.CurrentDEX = ""
		d.Message = fmt.Sprintf("Discovery complete. Monitoring %d pools, %d arbitrage pairs", finalTotal, d.CommonPairs)
	})

	logger.Info("Auto-discovery completed",
		logger.Int("total_pools", finalTotal),
	)
}

// TON DEX API Types

// STONfiPool represents a pool from STON.fi API
type STONfiPool struct {
	Address       string `json:"address"`
	Token0Address string `json:"token0_address"`
	Token1Address string `json:"token1_address"`
	Reserve0      string `json:"reserve0"`
	Reserve1      string `json:"reserve1"`
	LpFee         string `json:"lp_fee"`
	ProtocolFee   string `json:"protocol_fee"`
	Apy1d         string `json:"apy_1d"`
	Apy7d         string `json:"apy_7d"`
	Apy30d        string `json:"apy_30d"`
	LpTotalSupply string `json:"lp_total_supply"`
	Deprecated    bool   `json:"deprecated"`
}

// STONfiPoolsResponse represents the API response from STON.fi
type STONfiPoolsResponse struct {
	Pools []STONfiPool `json:"pool_list"`
}

// STONfiAsset represents an asset from STON.fi API
type STONfiAsset struct {
	ContractAddress string `json:"contract_address"`
	Symbol          string `json:"symbol"`
	DisplayName     string `json:"display_name"`
	Decimals        int    `json:"decimals"`
}

// STONfiAssetsResponse represents the assets API response
type STONfiAssetsResponse struct {
	Assets []STONfiAsset `json:"asset_list"`
}

// DedustAsset represents an asset in DeDust pool
type DedustAsset struct {
	Type     string `json:"type"` // "native" or "jetton"
	Address  string `json:"address,omitempty"`
	Metadata *struct {
		Name     string `json:"name"`
		Symbol   string `json:"symbol"`
		Decimals int    `json:"decimals"`
	} `json:"metadata,omitempty"`
}

// DedustPool represents a pool from DeDust API
type DedustPool struct {
	Address     string        `json:"address"`
	Type        string        `json:"type"` // "volatile" or "stable"
	Assets      []DedustAsset `json:"assets"`
	Reserves    []string      `json:"reserves"`
	TotalSupply string        `json:"totalSupply"`
	TradeFee    string        `json:"tradeFee"`
}

// httpClient with timeout for API calls (larger timeout for big responses)
var tonAPIClient = &http.Client{
	Timeout: 240 * time.Second, // 4 minutes for large API responses like STON.fi pools
}

// Popular TON jettons for pool discovery
var popularTONJettons = []struct {
	address string
	symbol  string
}{
	{"EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs", "USDT"},
	{"EQBynBO23ywHy_CgarY9NK9FTz0yDsG82PtcbSTQgGoXwiuA", "USDC"},
	{"EQAvlWFDxGF2lXm67y4yzC17wYKD9A0guwPkMs1gOsM__NOT", "NOT"},
	{"EQBlqsm144Dq6SjbPI4jjZvA1hqTIP3CvHovbIfW_t-SCALE", "SCALE"},
	{"EQCM3B12QK1e4yZSf8GtBRT0aLMNyEsBc_DhVfRRtOEffLez", "pTON"},
	{"EQA2kCVNwVsil2EM2mB0SkXytxCqWFXf9tAemCt4S0f-iGcc", "RAFF"},
	{"EQBl3gg6AAh8XH0VJ6fVPb7v6uNr6Fj7bMYhnAW7K0YQ-J68", "KINGY"},
	{"EQD-cvR0Nz6XAyRBvbhz-abTrRC6sI5tvHvvpeQraV9UAAD7", "CATI"},
}

// discoverTONPools discovers pools on TON DEXes using REST APIs
func (s *Scanner) discoverTONPools() {
	logger.Info("Starting TON pool discovery via REST APIs")

	s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
		d.ChainProgress["ton"] = &ChainDiscovery{
			Chain:  "ton",
			DEXes:  make(map[string]*DEXDiscovery),
			Status: "discovering",
		}
	})

	var wg sync.WaitGroup
	var tonPoolsMu sync.Mutex
	tonPoolsDiscovered := 0
	tonCommonPairs := 0

	// Map to track pools found per pair across DEXes
	type tonPairInfo struct {
		dexes     []string
		poolAddrs []string
	}
	tonPairs := make(map[string]*tonPairInfo)

	// 1. Discover STON.fi pools via API
	s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
		d.ChainProgress["ton"].DEXes["stonfi"] = &DEXDiscovery{
			DEX:    "stonfi",
			Status: "discovering",
		}
	})

	wg.Add(1)
	go func() {
		defer wg.Done()
		poolsFound := 0

		// Use large timeout for STON.fi (38000+ pools = large JSON)
		stonfiClient := &http.Client{
			Timeout: 180 * time.Second, // Large timeout for 38000+ pools
		}

		logger.Info("Fetching STON.fi pools...")
		resp, err := stonfiClient.Get("https://api.ston.fi/v1/pools")
		if err != nil {
			logger.Warn("Failed to fetch STON.fi pools (will continue with DeDust only)", logger.Err(err))
			s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
				if d.ChainProgress["ton"] != nil && d.ChainProgress["ton"].DEXes["stonfi"] != nil {
					d.ChainProgress["ton"].DEXes["stonfi"].Status = "error"
					d.ChainProgress["ton"].DEXes["stonfi"].Error = err.Error()
				}
			})
			return
		}
		defer resp.Body.Close()

		// Read full body first then unmarshal (streaming decoder fails on large responses)
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 50*1024*1024)) // 50MB limit
		if readErr != nil {
			logger.Warn("Failed to read STON.fi response", logger.Err(readErr), logger.Int("partial_bytes", len(body)))
			s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
				if d.ChainProgress["ton"] != nil && d.ChainProgress["ton"].DEXes["stonfi"] != nil {
					d.ChainProgress["ton"].DEXes["stonfi"].Status = "error"
					d.ChainProgress["ton"].DEXes["stonfi"].Error = readErr.Error()
				}
			})
			return
		}
		logger.Info("STON.fi response received for discovery", logger.Int("bytes", len(body)))

		var poolsResp STONfiPoolsResponse
		if err := json.Unmarshal(body, &poolsResp); err != nil {
			logger.Warn("Failed to parse STON.fi pools", logger.Err(err), logger.Int("body_size", len(body)))
			s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
				if d.ChainProgress["ton"] != nil && d.ChainProgress["ton"].DEXes["stonfi"] != nil {
					d.ChainProgress["ton"].DEXes["stonfi"].Status = "error"
					d.ChainProgress["ton"].DEXes["stonfi"].Error = err.Error()
				}
			})
			return
		}

		logger.Info("Fetched STON.fi pools", logger.Int("count", len(poolsResp.Pools)))

		// Limit pools but keep enough for arbitrage
		const maxPoolsPerTONDEX = 100000 // No practical limit - load all available pools

		for _, pool := range poolsResp.Pools {
			// LIMIT CHECK
			if poolsFound >= maxPoolsPerTONDEX {
				break
			}

			if pool.Deprecated {
				continue
			}
			// Only track pools with good liquidity
			reserve0, errR0 := decimal.NewFromString(pool.Reserve0)
			if errR0 != nil {
				logger.Warn("Failed to parse STONfi target reserve0",
					logger.String("pool", pool.Address),
					logger.String("raw_value", pool.Reserve0),
					logger.Err(errR0),
				)
				continue
			}
			reserve1, errR1 := decimal.NewFromString(pool.Reserve1)
			if errR1 != nil {
				logger.Warn("Failed to parse STONfi target reserve1",
					logger.String("pool", pool.Address),
					logger.String("raw_value", pool.Reserve1),
					logger.Err(errR1),
				)
				continue
			}
			if reserve0.IsZero() || reserve1.IsZero() {
				continue
			}

			poolsFound++

			// Normalize pTON → native TON for cross-DEX matching with DeDust
			token0 := normalizeTONNativeAddr(pool.Token0Address)
			token1 := normalizeTONNativeAddr(pool.Token1Address)

			target := &ScanTarget{
				Chain:     "ton",
				DEX:       "stonfi",
				PoolAddr:  pool.Address,
				Token0:    token0,
				Token1:    token1,
				Token0Dec: s.getTokenDecimals("ton", token0),
				Token1Dec: s.getTokenDecimals("ton", token1),
			}
			s.AddTarget(target)

			// Notify Brain about discovered pool (for node creation)
			liquidity := reserve0.Add(reserve1)
			s.notifyPoolDiscovered("ton", pool.Address, "stonfi", token0, token1, liquidity)

			// Calculate and set price from API reserves (no on-chain call needed)
			price := reserve1.Div(reserve0)
			if price.IsPositive() {
				s.state.SetPriceDecimal("ton", "stonfi", token0, token1, price)
				s.state.SetReservesByTokens("ton", "stonfi", pool.Address,
					token0, token1,
					reserve0.BigInt(), reserve1.BigInt(),
					s.getTokenDecimals("ton", token0), s.getTokenDecimals("ton", token1))
			}

			// Track for arbitrage detection with normalized addresses
			pairKey := token0 + "_" + token1
			tonPoolsMu.Lock()
			if tonPairs[pairKey] == nil {
				tonPairs[pairKey] = &tonPairInfo{}
			}
			tonPairs[pairKey].dexes = append(tonPairs[pairKey].dexes, "stonfi")
			tonPairs[pairKey].poolAddrs = append(tonPairs[pairKey].poolAddrs, pool.Address)
			tonPoolsMu.Unlock()
		}

		tonPoolsMu.Lock()
		tonPoolsDiscovered += poolsFound
		tonPoolsMu.Unlock()

		s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
			if d.ChainProgress["ton"] != nil && d.ChainProgress["ton"].DEXes["stonfi"] != nil {
				d.ChainProgress["ton"].DEXes["stonfi"].PoolsFound = poolsFound
				d.ChainProgress["ton"].DEXes["stonfi"].Status = "complete"
			}
			if d.ChainProgress["ton"] != nil {
				d.ChainProgress["ton"].TotalPools += poolsFound
			}
			d.TotalPools += poolsFound
		})

		logger.Info("STON.fi pools discovered via API", logger.Int("pools", poolsFound))
	}()

	// 2. Discover DeDust pools via API
	s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
		d.ChainProgress["ton"].DEXes["dedust"] = &DEXDiscovery{
			DEX:    "dedust",
			Status: "discovering",
		}
	})

	wg.Add(1)
	go func() {
		defer wg.Done()
		poolsFound := 0

		// Use context-aware request with 120s timeout for DeDust's ~23MB response
		dedustCtx, dedustCancel := context.WithTimeout(s.ctx, 120*time.Second)
		defer dedustCancel()
		dedustReq, reqErr := http.NewRequestWithContext(dedustCtx, "GET", "https://api.dedust.io/v2/pools", nil)
		if reqErr != nil {
			logger.Error("Failed to create DeDust request", logger.Err(reqErr))
			return
		}
		resp, err := tonAPIClient.Do(dedustReq)
		if err != nil {
			logger.Error("Failed to fetch DeDust pools", logger.Err(err))
			s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
				if d.ChainProgress["ton"] != nil && d.ChainProgress["ton"].DEXes["dedust"] != nil {
					d.ChainProgress["ton"].DEXes["dedust"].Status = "error"
					d.ChainProgress["ton"].DEXes["dedust"].Error = err.Error()
				}
			})
			return
		}
		defer resp.Body.Close()

		// DeDust API returns ~23MB (48K+ pools), increase limit from 10MB to 50MB
		body, err := io.ReadAll(io.LimitReader(resp.Body, 50*1024*1024)) // 50MB limit for DeDust
		if err != nil {
			logger.Error("Failed to read DeDust response", logger.Err(err))
			return
		}

		var pools []DedustPool
		if err := json.Unmarshal(body, &pools); err != nil {
			logger.Error("Failed to parse DeDust pools", logger.Err(err))
			return
		}

		logger.Info("Fetched DeDust pools", logger.Int("count", len(pools)))

		// Native TON address constant
		nativeTONAddr := "EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c"

		// Limit pools but keep enough for arbitrage
		const maxPoolsPerTONDEX = 100000 // No practical limit - load all available pools

		for _, pool := range pools {
			// LIMIT CHECK
			if poolsFound >= maxPoolsPerTONDEX {
				break
			}

			if len(pool.Assets) < 2 || len(pool.Reserves) < 2 {
				continue
			}
			// Only track pools with reserves
			reserve0, errR0 := decimal.NewFromString(pool.Reserves[0])
			if errR0 != nil {
				logger.Warn("Failed to parse DeDust target reserve0",
					logger.String("pool", pool.Address),
					logger.String("raw_value", pool.Reserves[0]),
					logger.Err(errR0),
				)
				continue
			}
			reserve1, errR1 := decimal.NewFromString(pool.Reserves[1])
			if errR1 != nil {
				logger.Warn("Failed to parse DeDust target reserve1",
					logger.String("pool", pool.Address),
					logger.String("raw_value", pool.Reserves[1]),
					logger.Err(errR1),
				)
				continue
			}
			if reserve0.IsZero() || reserve1.IsZero() {
				continue
			}

			// Get token addresses from asset objects
			var token0Addr, token1Addr string
			if pool.Assets[0].Type == "native" {
				token0Addr = nativeTONAddr
			} else {
				token0Addr = pool.Assets[0].Address
			}
			if pool.Assets[1].Type == "native" {
				token1Addr = nativeTONAddr
			} else {
				token1Addr = pool.Assets[1].Address
			}

			if token0Addr == "" || token1Addr == "" {
				continue
			}

			poolsFound++
			// Use real token decimals from cache instead of hardcoded 9
			target := &ScanTarget{
				Chain:     "ton",
				DEX:       "dedust",
				PoolAddr:  pool.Address,
				Token0:    token0Addr,
				Token1:    token1Addr,
				Token0Dec: s.getTokenDecimals("ton", token0Addr),
				Token1Dec: s.getTokenDecimals("ton", token1Addr),
			}
			s.AddTarget(target)

			// Notify Brain about discovered pool (for node creation)
			liquidity := reserve0.Add(reserve1)
			s.notifyPoolDiscovered("ton", pool.Address, "dedust", token0Addr, token1Addr, liquidity)

			// Calculate and set price from API reserves (no on-chain call needed)
			price := reserve1.Div(reserve0)
			if price.IsPositive() {
				s.state.SetPriceDecimal("ton", "dedust", token0Addr, token1Addr, price)
				s.state.SetReservesByTokens("ton", "dedust", pool.Address,
					token0Addr, token1Addr,
					reserve0.BigInt(), reserve1.BigInt(),
					s.getTokenDecimals("ton", token0Addr), s.getTokenDecimals("ton", token1Addr))
			}

			// Cache token symbols from DeDust metadata
			if pool.Assets[0].Type == "native" {
				s.CacheTokenSymbol("ton", token0Addr, "TON")
			} else if pool.Assets[0].Metadata != nil && pool.Assets[0].Metadata.Symbol != "" {
				s.CacheTokenSymbol("ton", token0Addr, pool.Assets[0].Metadata.Symbol)
			}
			if pool.Assets[1].Type == "native" {
				s.CacheTokenSymbol("ton", token1Addr, "TON")
			} else if pool.Assets[1].Metadata != nil && pool.Assets[1].Metadata.Symbol != "" {
				s.CacheTokenSymbol("ton", token1Addr, pool.Assets[1].Metadata.Symbol)
			}

			// Track for arbitrage detection
			pairKey := token0Addr + "_" + token1Addr
			tonPoolsMu.Lock()
			if tonPairs[pairKey] == nil {
				tonPairs[pairKey] = &tonPairInfo{}
			}
			tonPairs[pairKey].dexes = append(tonPairs[pairKey].dexes, "dedust")
			tonPairs[pairKey].poolAddrs = append(tonPairs[pairKey].poolAddrs, pool.Address)
			tonPoolsMu.Unlock()
		}

		tonPoolsMu.Lock()
		tonPoolsDiscovered += poolsFound
		tonPoolsMu.Unlock()

		s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
			if d.ChainProgress["ton"] != nil && d.ChainProgress["ton"].DEXes["dedust"] != nil {
				d.ChainProgress["ton"].DEXes["dedust"].PoolsFound = poolsFound
				d.ChainProgress["ton"].DEXes["dedust"].Status = "complete"
			}
			if d.ChainProgress["ton"] != nil {
				d.ChainProgress["ton"].TotalPools += poolsFound
			}
			d.TotalPools += poolsFound
		})

		logger.Info("DeDust pools discovered via API", logger.Int("pools", poolsFound))
	}()

	wg.Wait()

	// Register common pairs for arbitrage
	if s.detector != nil {
		for pairKey, info := range tonPairs {
			if len(info.dexes) >= 2 {
				tokens := strings.Split(pairKey, "_")
				if len(tokens) == 2 {
					// Use real token decimals from cache
					tokenPair := &detector.TokenPair{
						Token0:    tokens[0],
						Token1:    tokens[1],
						Token0Dec: s.getTokenDecimals("ton", tokens[0]),
						Token1Dec: s.getTokenDecimals("ton", tokens[1]),
						DEXes:     info.dexes,
						MinSpread: decimal.NewFromFloat(0.3),
					}
					s.detector.AddPair("ton", tokenPair)
					tonCommonPairs++
				}
			}
		}

		if tonCommonPairs > 0 {
			s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
				d.CommonPairs += tonCommonPairs
				if d.ChainProgress["ton"] != nil {
					d.ChainProgress["ton"].CommonPairs = tonCommonPairs
				}
			})
		}
	}

	s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
		if d.ChainProgress["ton"] != nil {
			d.ChainProgress["ton"].Status = "complete"
		}
	})

	logger.Info("TON pool discovery completed",
		logger.Int("total_pools", tonPoolsDiscovered),
		logger.Int("common_pairs", tonCommonPairs),
	)
}

// discoverCommonPairs finds pairs that exist on multiple DEXes within the same chain
func (s *Scanner) discoverCommonPairs() {
	if s.detector == nil {
		return
	}

	logger.Info("Starting broader pair discovery to find common pairs")

	// For each chain, get pairs from all DEXes and find overlaps
	for chain, dexClients := range s.evmDEXes {
		// Collect all pairs from all DEXes on this chain
		// Map: pairKey (token0_token1 normalized) -> map[dexName]poolAddr
		allPairs := make(map[string]map[string]string) // pairKey -> dexName -> poolAddr
		pairTokens := make(map[string][2]string)       // pairKey -> [token0, token1]

		for dexName, dexClient := range dexClients {
			// Support V2, LB, and other pool types for pair discovery
			switch client := dexClient.(type) {
			case *dex.UniswapV2Client:
				// V2: enumerate via allPairsLength + allPairs(index)
				ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
				totalPairs, err := client.GetAllPairsLength(ctx)
				cancel()

				if err != nil {
					logger.Warn("Failed to get V2 pairs count",
						logger.String("chain", chain),
						logger.String("dex", dexName),
						logger.Err(err),
					)
					continue
				}

				maxToScan := totalPairs
				if maxToScan > 10000 {
					maxToScan = 10000
				}

				logger.Info("Scanning V2 pairs for common discovery",
					logger.String("chain", chain),
					logger.String("dex", dexName),
					logger.Uint64("total", totalPairs),
					logger.Uint64("scanning", maxToScan),
				)

				for i := uint64(0); i < maxToScan; i++ {
					ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
					pairAddr, err := client.GetPairByIndex(ctx, i)
					cancel()
					if err != nil {
						continue
					}

					ctx, cancel = context.WithTimeout(s.ctx, 5*time.Second)
					token0, token1, err := client.GetPairTokens(ctx, pairAddr)
					cancel()
					if err != nil {
						continue
					}

					t0, t1 := token0.Hex(), token1.Hex()
					if strings.ToLower(t0) > strings.ToLower(t1) {
						t0, t1 = t1, t0
					}
					pairKey := strings.ToLower(t0) + "_" + strings.ToLower(t1)

					if allPairs[pairKey] == nil {
						allPairs[pairKey] = make(map[string]string)
						pairTokens[pairKey] = [2]string{t0, t1}
					}
					allPairs[pairKey][dexName] = pairAddr.Hex()
				}

			case *dex.TraderJoeLBClient:
				// LB: enumerate via getNumberOfLBPairs + getLBPairAtIndex
				ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
				totalPairs, err := client.GetNumberOfLBPairs(ctx)
				cancel()

				if err != nil {
					logger.Warn("Failed to get LB pairs count",
						logger.String("chain", chain),
						logger.String("dex", dexName),
						logger.Err(err),
					)
					continue
				}

				maxToScan := totalPairs
				if maxToScan > 10000 {
					maxToScan = 10000
				}

				logger.Info("Scanning LB pairs for common discovery",
					logger.String("chain", chain),
					logger.String("dex", dexName),
					logger.Int64("total", totalPairs),
					logger.Int64("scanning", maxToScan),
				)

				for i := int64(0); i < maxToScan; i++ {
					ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
					pairAddr, err := client.GetLBPairAtIndex(ctx, i)
					cancel()
					if err != nil {
						continue
					}

					ctx, cancel = context.WithTimeout(s.ctx, 5*time.Second)
					token0, token1, err := client.GetPairTokens(ctx, pairAddr)
					cancel()
					if err != nil {
						continue
					}

					t0, t1 := token0.Hex(), token1.Hex()
					if strings.ToLower(t0) > strings.ToLower(t1) {
						t0, t1 = t1, t0
					}
					pairKey := strings.ToLower(t0) + "_" + strings.ToLower(t1)

					if allPairs[pairKey] == nil {
						allPairs[pairKey] = make(map[string]string)
						pairTokens[pairKey] = [2]string{t0, t1}
					}
					allPairs[pairKey][dexName] = pairAddr.Hex()
				}

			default:
				// V3/Algebra/etc. don't support factory-based pair enumeration by index;
				// they are discovered via token pair probing in the pool syncer.
				continue
			}

			logger.Debug("Scanned DEX pairs",
				logger.String("chain", chain),
				logger.String("dex", dexName),
				logger.Int("unique_pairs_so_far", len(allPairs)),
			)
		}

		// Find pairs that exist on multiple DEXes
		commonCount := 0
		for pairKey, dexes := range allPairs {
			if len(dexes) >= 2 {
				tokens := pairTokens[pairKey]
				dexList := make([]string, 0, len(dexes))
				for dexName := range dexes {
					dexList = append(dexList, dexName)
				}

				// Get real token decimals instead of hardcoding 18
				token0Dec := s.getTokenDecimals(chain, tokens[0])
				token1Dec := s.getTokenDecimals(chain, tokens[1])

				tokenPair := &detector.TokenPair{
					Token0:    tokens[0],
					Token1:    tokens[1],
					Token0Dec: token0Dec,
					Token1Dec: token1Dec,
					DEXes:     dexList,
					MinSpread: decimal.NewFromFloat(0.3),
				}
				s.detector.AddPair(chain, tokenPair)
				commonCount++

				logger.Info("Found common arbitrage pair",
					logger.String("chain", chain),
					logger.String("token0", truncAddr(tokens[0], 10)),
					logger.String("token1", truncAddr(tokens[1], 10)),
					logger.Any("dexes", dexList),
				)

				// Add scan targets for this pair
				for dexName, poolAddr := range dexes {
					target := &ScanTarget{
						Chain:     chain,
						DEX:       dexName,
						PoolAddr:  poolAddr,
						Token0:    tokens[0],
						Token1:    tokens[1],
						Token0Dec: token0Dec,
						Token1Dec: token1Dec,
					}
					s.AddTarget(target)
					// Notify Brain about discovered pool
					s.notifyPoolDiscovered(chain, poolAddr, dexName, tokens[0], tokens[1], decimal.NewFromInt(10000))
				}
			}
		}

		logger.Info("Common pairs discovery completed for chain",
			logger.String("chain", chain),
			logger.Int("total_unique_pairs", len(allPairs)),
			logger.Int("common_pairs", commonCount),
		)

		// Update discovery status with common pairs count for this chain
		if commonCount > 0 {
			s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
				d.CommonPairs += commonCount
				if cp, ok := d.ChainProgress[chain]; ok {
					cp.CommonPairs = commonCount
				}
				d.Message = fmt.Sprintf("Found %d common arbitrage pairs on %s", commonCount, chain)
			})
		}
	}
}

// discoverCommonPairsParallel finds pairs that exist on multiple DEXes using parallel scanning
func (s *Scanner) discoverCommonPairsParallel() {
	if s.detector == nil {
		return
	}

	logger.Info("Starting FAST parallel broader pair discovery")

	var wg sync.WaitGroup
	var pairsMu sync.Mutex

	// For each chain, collect all pairs in parallel
	type chainPairs struct {
		allPairs   map[string]map[string]string // pairKey -> dexName -> poolAddr
		pairTokens map[string][2]string         // pairKey -> [token0, token1]
	}

	chainResults := make(map[string]*chainPairs)

	for chain := range s.evmDEXes {
		chainResults[chain] = &chainPairs{
			allPairs:   make(map[string]map[string]string),
			pairTokens: make(map[string][2]string),
		}
	}

	// Parallel scan of all DEXes (V2 + LB)
	for chain, dexClients := range s.evmDEXes {
		for dexName, dexClient := range dexClients {
			// Support both UniswapV2 and TraderJoeLB clients
			// in parallel discovery.
			switch client := dexClient.(type) {
			case *dex.UniswapV2Client:
				wg.Add(1)
				go func(chain, dexName string, v2Client *dex.UniswapV2Client) {
					defer wg.Done()

					ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
					totalPairs, err := v2Client.GetAllPairsLength(ctx)
					cancel()

					if err != nil {
						logger.Warn("Failed to get V2 pairs count",
							logger.String("chain", chain),
							logger.String("dex", dexName),
							logger.Err(err),
						)
						return
					}

					maxToScan := uint64(10000)
					if totalPairs < maxToScan {
						maxToScan = totalPairs
					}

					logger.Info("Fast scanning V2 pairs",
						logger.String("chain", chain),
						logger.String("dex", dexName),
						logger.Uint64("total", totalPairs),
						logger.Uint64("scanning", maxToScan),
					)

					batchSize := uint64(50)
					workerLimit := 2

					for batchStart := uint64(0); batchStart < maxToScan; batchStart += batchSize {
						if !s.running.Load() {
							return
						}

						batchEnd := batchStart + batchSize
						if batchEnd > maxToScan {
							batchEnd = maxToScan
						}

						var batchWg sync.WaitGroup
						semaphore := make(chan struct{}, workerLimit)

						for i := batchStart; i < batchEnd; i++ {
							batchWg.Add(1)
							semaphore <- struct{}{}

							go func(idx uint64) {
								defer batchWg.Done()
								defer func() { <-semaphore }()

								ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
								pairAddr, err := v2Client.GetPairByIndex(ctx, idx)
								cancel()

								if err != nil {
									return
								}

								ctx, cancel = context.WithTimeout(s.ctx, 3*time.Second)
								token0, token1, err := v2Client.GetPairTokens(ctx, pairAddr)
								cancel()

								if err != nil {
									return
								}

								t0, t1 := token0.Hex(), token1.Hex()
								if strings.ToLower(t0) > strings.ToLower(t1) {
									t0, t1 = t1, t0
								}
								pairKey := strings.ToLower(t0) + "_" + strings.ToLower(t1)

								pairsMu.Lock()
								cr := chainResults[chain]
								if cr.allPairs[pairKey] == nil {
									cr.allPairs[pairKey] = make(map[string]string)
									cr.pairTokens[pairKey] = [2]string{t0, t1}
								}
								cr.allPairs[pairKey][dexName] = pairAddr.Hex()
								pairsMu.Unlock()
							}(i)
						}

						batchWg.Wait()

						if err := s.batchRateLimiter.Wait(s.ctx); err != nil {
							return
						}
					}

					pairsMu.Lock()
					logger.Debug("V2 DEX pairs scanned",
						logger.String("chain", chain),
						logger.String("dex", dexName),
						logger.Int("unique_pairs", len(chainResults[chain].allPairs)),
					)
					pairsMu.Unlock()
				}(chain, dexName, client)

			case *dex.TraderJoeLBClient:
				wg.Add(1)
				go func(chain, dexName string, lbClient *dex.TraderJoeLBClient) {
					defer wg.Done()

					ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
					totalPairs, err := lbClient.GetNumberOfLBPairs(ctx)
					cancel()

					if err != nil {
						logger.Warn("Failed to get LB pairs count",
							logger.String("chain", chain),
							logger.String("dex", dexName),
							logger.Err(err),
						)
						return
					}

					maxToScan := int64(10000)
					if totalPairs < maxToScan {
						maxToScan = totalPairs
					}

					logger.Info("Fast scanning LB pairs",
						logger.String("chain", chain),
						logger.String("dex", dexName),
						logger.Int64("total", totalPairs),
						logger.Int64("scanning", maxToScan),
					)

					batchSize := int64(50)
					workerLimit := 2

					for batchStart := int64(0); batchStart < maxToScan; batchStart += batchSize {
						if !s.running.Load() {
							return
						}

						batchEnd := batchStart + batchSize
						if batchEnd > maxToScan {
							batchEnd = maxToScan
						}

						var batchWg sync.WaitGroup
						semaphore := make(chan struct{}, workerLimit)

						for i := batchStart; i < batchEnd; i++ {
							batchWg.Add(1)
							semaphore <- struct{}{}

							go func(idx int64) {
								defer batchWg.Done()
								defer func() { <-semaphore }()

								ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
								pairAddr, err := lbClient.GetLBPairAtIndex(ctx, idx)
								cancel()

								if err != nil {
									return
								}

								ctx, cancel = context.WithTimeout(s.ctx, 3*time.Second)
								token0, token1, err := lbClient.GetPairTokens(ctx, pairAddr)
								cancel()

								if err != nil {
									return
								}

								t0, t1 := token0.Hex(), token1.Hex()
								if strings.ToLower(t0) > strings.ToLower(t1) {
									t0, t1 = t1, t0
								}
								pairKey := strings.ToLower(t0) + "_" + strings.ToLower(t1)

								pairsMu.Lock()
								cr := chainResults[chain]
								if cr.allPairs[pairKey] == nil {
									cr.allPairs[pairKey] = make(map[string]string)
									cr.pairTokens[pairKey] = [2]string{t0, t1}
								}
								cr.allPairs[pairKey][dexName] = pairAddr.Hex()
								pairsMu.Unlock()
							}(i)
						}

						batchWg.Wait()

						if err := s.batchRateLimiter.Wait(s.ctx); err != nil {
							return
						}
					}

					pairsMu.Lock()
					logger.Debug("LB DEX pairs scanned",
						logger.String("chain", chain),
						logger.String("dex", dexName),
						logger.Int("unique_pairs", len(chainResults[chain].allPairs)),
					)
					pairsMu.Unlock()
				}(chain, dexName, client)

			default:
				continue
			}
		}
	}

	// Wait for all parallel scans to complete
	wg.Wait()
	logger.Info("All parallel scans completed")

	// Process results and find common pairs
	totalCommonPairs := 0
	for chain, cr := range chainResults {
		commonCount := 0
		for pairKey, dexes := range cr.allPairs {
			if len(dexes) >= 2 {
				tokens := cr.pairTokens[pairKey]
				dexList := make([]string, 0, len(dexes))
				for dexName := range dexes {
					dexList = append(dexList, dexName)
				}

				// Get real token decimals instead of hardcoding 18
				token0Dec := s.getTokenDecimals(chain, tokens[0])
				token1Dec := s.getTokenDecimals(chain, tokens[1])

				tokenPair := &detector.TokenPair{
					Token0:    tokens[0],
					Token1:    tokens[1],
					Token0Dec: token0Dec,
					Token1Dec: token1Dec,
					DEXes:     dexList,
					MinSpread: decimal.NewFromFloat(0.3),
				}
				s.detector.AddPair(chain, tokenPair)
				commonCount++

				logger.Info("Found common arbitrage pair",
					logger.String("chain", chain),
					logger.String("token0", truncAddr(tokens[0], 10)),
					logger.String("token1", truncAddr(tokens[1], 10)),
					logger.Any("dexes", dexList),
				)

				// Add scan targets for this pair
				for dexName, poolAddr := range dexes {
					target := &ScanTarget{
						Chain:     chain,
						DEX:       dexName,
						PoolAddr:  poolAddr,
						Token0:    tokens[0],
						Token1:    tokens[1],
						Token0Dec: token0Dec,
						Token1Dec: token1Dec,
					}
					s.AddTarget(target)
					// Notify Brain about discovered pool
					s.notifyPoolDiscovered(chain, poolAddr, dexName, tokens[0], tokens[1], decimal.NewFromInt(10000))
				}
			}
		}

		if commonCount > 0 {
			totalCommonPairs += commonCount
			chainCopy := chain
			s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
				d.CommonPairs += commonCount
				if cp, ok := d.ChainProgress[chainCopy]; ok {
					cp.CommonPairs = commonCount
				}
				d.Message = fmt.Sprintf("Found %d common arbitrage pairs on %s", commonCount, chainCopy)
			})
		}

		logger.Info("Parallel common pairs discovery completed for chain",
			logger.String("chain", chain),
			logger.Int("total_unique_pairs", len(cr.allPairs)),
			logger.Int("common_pairs", commonCount),
		)
	}

	logger.Info("Parallel broader discovery completed",
		logger.Int("total_common_pairs", totalCommonPairs),
	)
}

// calculatePrice calculates price from reserves
func (s *Scanner) calculatePrice(reserves *bcommon.Reserves, dec0, dec1 uint8) decimal.Decimal {
	if reserves == nil || reserves.Reserve0 == nil || reserves.Reserve1 == nil {
		return decimal.Zero
	}

	if reserves.Reserve0.Sign() == 0 {
		return decimal.Zero
	}

	r0 := decimal.NewFromBigInt(reserves.Reserve0, 0)
	r1 := decimal.NewFromBigInt(reserves.Reserve1, 0)

	// Normalize to same decimals
	if dec0 != dec1 {
		if dec0 > dec1 {
			factor := decimal.New(1, int32(dec0-dec1))
			r1 = r1.Mul(factor)
		} else {
			factor := decimal.New(1, int32(dec1-dec0))
			r0 = r0.Mul(factor)
		}
	}

	return r1.Div(r0)
}

// calculateLBPrice computes the correct price for a TraderJoe LB (Liquidity Book) pool.
// Formula: price = (1 + binStep/10000) ^ (activeId - 2^23) * 10^(dec0-dec1)
// Returns price of token0 in units of token1 (human-readable).
func calculateLBPrice(activeId *big.Int, binStep uint16, dec0, dec1 uint8) decimal.Decimal {
	if activeId == nil || activeId.Sign() <= 0 || binStep == 0 {
		return decimal.Zero
	}
	// base = 1 + binStep/10000
	base := decimal.NewFromInt(1).Add(decimal.NewFromInt(int64(binStep)).Div(decimal.NewFromInt(10000)))
	exponent := activeId.Int64() - 8388608 // 2^23

	// price_raw = base^exponent (using repeated squaring)
	var price decimal.Decimal
	if exponent == 0 {
		price = decimal.NewFromInt(1)
	} else if exponent > 0 {
		price = decimalPow(base, exponent)
	} else {
		price = decimal.NewFromInt(1).Div(decimalPow(base, -exponent))
	}

	// Adjust for decimals: price_human = price_raw * 10^(dec0 - dec1)
	decDiff := int32(dec0) - int32(dec1)
	if decDiff != 0 {
		price = price.Mul(decimal.New(1, decDiff))
	}
	return price
}

// decimalPow computes base^exp using repeated squaring for decimal.Decimal.
func decimalPow(base decimal.Decimal, exp int64) decimal.Decimal {
	if exp == 0 {
		return decimal.NewFromInt(1)
	}
	result := decimal.NewFromInt(1)
	b := base
	e := exp
	for e > 0 {
		if e%2 == 1 {
			result = result.Mul(b)
		}
		b = b.Mul(b)
		e /= 2
	}
	return result
}

// updateStats safely updates scanner statistics
func (s *Scanner) updateStats(updater func(*ScannerStats)) {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	updater(&s.stats)
}

// GetStatus returns the full scanner status
func (s *Scanner) GetStatus() *ScannerStatus {
	s.statsMu.RLock()
	stats := s.stats
	s.statsMu.RUnlock()

	// Deep copy discovery status to avoid race conditions
	s.discoveryMu.RLock()
	discovery := DiscoveryStatus{
		Phase:         s.discovery.Phase,
		CurrentChain:  s.discovery.CurrentChain,
		CurrentDEX:    s.discovery.CurrentDEX,
		TotalPools:    s.discovery.TotalPools,
		CommonPairs:   s.discovery.CommonPairs,
		StartedAt:     s.discovery.StartedAt,
		LastUpdate:    s.discovery.LastUpdate,
		Message:       s.discovery.Message,
		ChainProgress: make(map[string]*ChainDiscovery, len(s.discovery.ChainProgress)),
	}
	// Deep copy ChainProgress map
	for chain, cp := range s.discovery.ChainProgress {
		if cp == nil {
			continue
		}
		cpCopy := &ChainDiscovery{
			Chain:       cp.Chain,
			TotalPools:  cp.TotalPools,
			CommonPairs: cp.CommonPairs,
			Status:      cp.Status,
			Error:       cp.Error,
			DEXes:       make(map[string]*DEXDiscovery, len(cp.DEXes)),
		}
		// Deep copy DEXes map
		for dexName, dd := range cp.DEXes {
			if dd == nil {
				continue
			}
			topPairs := make([]string, len(dd.TopPairs))
			copy(topPairs, dd.TopPairs)
			cpCopy.DEXes[dexName] = &DEXDiscovery{
				DEX:           dd.DEX,
				PoolsFound:    dd.PoolsFound,
				HoneypotPools: dd.HoneypotPools,
				ActivePools:   dd.ActivePools,
				Status:        dd.Status,
				Error:         dd.Error,
				TopPairs:      topPairs,
			}
		}
		discovery.ChainProgress[chain] = cpCopy
	}
	s.discoveryMu.RUnlock()

	s.targetsMu.RLock()
	poolCount := 0
	for _, targets := range s.targets {
		poolCount += len(targets)
	}
	s.targetsMu.RUnlock()

	stats.PoolsMonitored = poolCount

	// Use on-chain pool count if larger (on-chain executor tracks all registered pools)
	if discovery.TotalPools > stats.PoolsMonitored {
		stats.PoolsMonitored = discovery.TotalPools
	}

	// Propagate CommonPairs to chain level if not already set
	for _, cp := range discovery.ChainProgress {
		if cp.CommonPairs == 0 && discovery.CommonPairs > 0 {
			cp.CommonPairs = discovery.CommonPairs
		}
	}

	// Build active chains list
	activeChains := make([]string, 0)
	for chain := range s.evmClients {
		activeChains = append(activeChains, chain)
	}
	if s.tonClient != nil {
		activeChains = append(activeChains, "ton")
	}
	if s.solanaClient != nil {
		activeChains = append(activeChains, "solana")
	}

	// Build DEXes by chain map
	dexesByChain := make(map[string][]string)
	for chain, dexes := range s.evmDEXes {
		dexesByChain[chain] = make([]string, 0, len(dexes))
		for dexName := range dexes {
			dexesByChain[chain] = append(dexesByChain[chain], dexName)
		}
	}
	if len(s.tonDEXes) > 0 {
		dexesByChain["ton"] = make([]string, 0, len(s.tonDEXes))
		for dexName := range s.tonDEXes {
			dexesByChain["ton"] = append(dexesByChain["ton"], dexName)
		}
	}
	if len(s.solanaDEXes) > 0 {
		dexesByChain["solana"] = make([]string, 0, len(s.solanaDEXes))
		for dexName := range s.solanaDEXes {
			dexesByChain["solana"] = append(dexesByChain["solana"], dexName)
		}
	}

	return &ScannerStatus{
		Running:      s.running.Load(),
		Stats:        stats,
		Discovery:    discovery,
		ActiveChains: activeChains,
		DEXesByChain: dexesByChain,
	}
}

// StatusBroadcastChan returns the channel for status broadcasts
func (s *Scanner) StatusBroadcastChan() <-chan *ScannerStatus {
	return s.statusBroadcast
}

// broadcastStatus sends the current status to the broadcast channel
func (s *Scanner) broadcastStatus() {
	status := s.GetStatus()
	select {
	case s.statusBroadcast <- status:
	default:
		// Channel full, skip
	}
}

// updateDiscoveryStatus updates the discovery status
func (s *Scanner) updateDiscoveryStatus(updater func(*DiscoveryStatus)) {
	s.discoveryMu.Lock()
	updater(&s.discovery)
	s.discovery.LastUpdate = time.Now()
	s.discoveryMu.Unlock()
	s.broadcastStatus()
}

// Solana DEX program IDs and data sizes
const (
	RaydiumAMMV4ProgramID = "675kPX9MHTjS2zt1qfr1NYHuzeLXfQM9H24wFSUt1Mp8"
	RaydiumAMMV4DataSize  = 752
	OrcaWhirlpoolProgram  = "whirLbMiicVdio4qvUfM5KAg6Ct8VwpYzGff3uctyCc"
	OrcaWhirlpoolDataSize = 653
	// Minimum liquidity threshold in lamports (roughly $1000 worth)
	MinLiquidityLamports = 5_000_000_000 // 5 SOL
)

// scanSolanaChain scans the Solana blockchain for price updates using WebSocket subscriptions
func (s *Scanner) scanSolanaChain() {
	defer s.wg.Done()

	logger.Info("Starting Solana chain scanner with on-chain pool discovery",
		logger.Int("dexes", len(s.solanaDEXes)),
	)

	// Initialize chain progress for Solana
	s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
		d.ChainProgress["solana"] = &ChainDiscovery{
			Chain:  "solana",
			DEXes:  make(map[string]*DEXDiscovery),
			Status: "discovering",
		}
		for dexName := range s.solanaDEXes {
			d.ChainProgress["solana"].DEXes[dexName] = &DEXDiscovery{
				DEX:    dexName,
				Status: "discovering",
			}
		}
	})

	// Discover pools on-chain for each DEX
	discoveredPools := s.discoverSolanaPools()

	if len(discoveredPools) == 0 {
		logger.Warn("No Solana pools discovered, scanner will be inactive")
		s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
			if d.ChainProgress["solana"] != nil {
				d.ChainProgress["solana"].Status = "error"
			}
		})
		return
	}

	// If Yellowstone is active, it handles ALL Solana account updates via programSubscribe.
	// No need for individual per-pool AccountSubscribe WS connections.
	if s.yellowstoneActive.Load() {
		logger.Info("Yellowstone active, skipping individual Solana WS subscriptions",
			logger.Int("pools_discovered", countDiscoveredPools(discoveredPools)),
		)
		s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
			if d.ChainProgress["solana"] != nil {
				d.ChainProgress["solana"].Status = "yellowstone"
			}
		})
		// Wait for context cancellation — Yellowstone handles the updates
		<-s.ctx.Done()
		logger.Info("Solana scanner stopping (Yellowstone mode)")
		return
	}

	// Subscribe to discovered pools via WebSocket for each DEX
	var wg sync.WaitGroup
	for dexName, pools := range discoveredPools {
		if dexClient, ok := s.solanaDEXes[dexName]; ok {
			wg.Add(1)
			go func(name string, client solanadex.DEXClient, poolList []solanago.PublicKey) {
				defer wg.Done()
				s.subscribeSolanaDEXPools(name, client, poolList)
			}(dexName, dexClient, pools)
		}
	}

	// Wait for context cancellation
	<-s.ctx.Done()
	logger.Info("Solana scanner stopping")

	// Wait for all subscriptions to close
	wg.Wait()
}

// countDiscoveredPools returns the total number of discovered pools across all DEXes.
func countDiscoveredPools(pools map[string][]solanago.PublicKey) int {
	total := 0
	for _, p := range pools {
		total += len(p)
	}
	return total
}

// discoverSolanaPools discovers all pools on Solana DEXes via on-chain data
func (s *Scanner) discoverSolanaPools() map[string][]solanago.PublicKey {
	result := make(map[string][]solanago.PublicKey)

	if s.solanaClient == nil {
		logger.Error("Solana client not available for pool discovery")
		return result
	}

	logger.Info("Starting Solana on-chain pool discovery")

	var wg sync.WaitGroup
	var mu sync.Mutex

	// Discover Raydium AMM V4 pools
	if _, ok := s.solanaDEXes["raydium"]; ok {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pools := s.discoverRaydiumPools()
			if len(pools) > 0 {
				mu.Lock()
				result["raydium"] = pools
				mu.Unlock()
			}
		}()
	}

	// Discover Orca Whirlpool pools
	if _, ok := s.solanaDEXes["orca"]; ok {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pools := s.discoverOrcaPools()
			if len(pools) > 0 {
				mu.Lock()
				result["orca"] = pools
				mu.Unlock()
			}
		}()
	}

	// Discover Jupiter/Meteora pools
	if _, ok := s.solanaDEXes["jupiter"]; ok {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pools := s.discoverJupiterPools()
			if len(pools) > 0 {
				mu.Lock()
				result["jupiter"] = pools
				mu.Unlock()
			}
		}()
	}

	wg.Wait()

	totalPools := 0
	for dex, pools := range result {
		totalPools += len(pools)
		logger.Info("Discovered Solana pools",
			logger.String("dex", dex),
			logger.Int("count", len(pools)),
		)
	}

	s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
		if d.ChainProgress["solana"] != nil {
			d.ChainProgress["solana"].TotalPools = totalPools
			d.ChainProgress["solana"].Status = "complete"
			d.TotalPools += totalPools
		}
	})

	return result
}

// RaydiumPoolInfo represents a pool from Raydium API
type RaydiumPoolInfo struct {
	ID         string  `json:"id"`
	BaseMint   string  `json:"baseMint"`
	QuoteMint  string  `json:"quoteMint"`
	LpMint     string  `json:"lpMint"`
	BaseVault  string  `json:"baseVault"`
	QuoteVault string  `json:"quoteVault"`
	TVL        float64 `json:"tvl"`
	Volume24h  float64 `json:"volume24h"`
}

// RaydiumAPIResponse represents response from Raydium API
type RaydiumAPIResponse struct {
	Success bool              `json:"success"`
	Data    []RaydiumPoolInfo `json:"data"`
}

// discoverRaydiumPools discovers Raydium pools via REST API, then subscribes via WebSocket
func (s *Scanner) discoverRaydiumPools() []solanago.PublicKey {
	s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
		if d.ChainProgress["solana"] != nil && d.ChainProgress["solana"].DEXes["raydium"] != nil {
			d.ChainProgress["solana"].DEXes["raydium"].Status = "discovering"
		}
	})

	logger.Info("Discovering Raydium pools via REST API")

	var pools []solanago.PublicKey
	var lastErr error
	seenPools := make(map[string]bool) // Dedup pool addresses across pages

	client := &http.Client{Timeout: 60 * time.Second}

	// Phase 1: Try v3 API pages (sorted by liquidity to get high-TVL AMM V4 pools)
	v3Pages := []string{
		"https://api-v3.raydium.io/pools/info/list?poolType=standard&poolSortField=liquidity&sortType=desc&pageSize=500&page=1",
		"https://api-v3.raydium.io/pools/info/list?poolType=standard&poolSortField=liquidity&sortType=desc&pageSize=500&page=2",
	}

	for _, endpoint := range v3Pages {
		req, err := http.NewRequestWithContext(s.ctx, "GET", endpoint, nil)
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("User-Agent", "NeuroArb/1.0")
		req.Header.Set("Accept", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			logger.Debug("Raydium v3 API request failed",
				logger.String("endpoint", endpoint),
				logger.Err(err),
			)
			lastErr = err
			continue
		}

		if resp.StatusCode != 200 {
			resp.Body.Close()
			lastErr = fmt.Errorf("raydium v3 status code: %d", resp.StatusCode)
			continue
		}

		body, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}

		var v3Resp struct {
			Success bool `json:"success"`
			Data    struct {
				Data []struct {
					ID  string  `json:"id"`
					TVL float64 `json:"tvl"`
				} `json:"data"`
				HasNextPage bool `json:"hasNextPage"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &v3Resp); err == nil && v3Resp.Success && len(v3Resp.Data.Data) > 0 {
			pagePools := 0
			for _, pool := range v3Resp.Data.Data {
				if pool.TVL < 1000 { // Skip low liquidity pools
					continue
				}
				if seenPools[pool.ID] {
					continue
				}
				pk, err := solanago.PublicKeyFromBase58(pool.ID)
				if err == nil {
					pools = append(pools, pk)
					seenPools[pool.ID] = true
					pagePools++
				}
			}
			logger.Info("Raydium v3 API page fetched",
				logger.String("endpoint", endpoint),
				logger.Int("pools_this_page", pagePools),
				logger.Int("total_so_far", len(pools)),
				logger.Bool("has_next_page", v3Resp.Data.HasNextPage),
			)
			// If no more pages, stop fetching
			if !v3Resp.Data.HasNextPage {
				break
			}
		}
	}

	if len(pools) > 0 {
		logger.Info("Raydium pools discovered via v3 API",
			logger.Int("count", len(pools)),
		)
	} else {
		// Phase 2: Fallback to v2 API
		logger.Info("Raydium v3 API returned 0 pools, trying v2 fallback")
		v2Endpoint := "https://api.raydium.io/v2/main/pairs"
		req, err := http.NewRequestWithContext(s.ctx, "GET", v2Endpoint, nil)
		if err != nil {
			lastErr = err
		} else {
			req.Header.Set("User-Agent", "NeuroArb/1.0")
			req.Header.Set("Accept", "application/json")

			resp, err := client.Do(req)
			if err != nil {
				logger.Debug("Raydium v2 API request failed", logger.Err(err))
				lastErr = err
			} else {
				if resp.StatusCode == 200 {
					body, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
					resp.Body.Close()
					if err == nil {
						var v2Resp []struct {
							AmmID     string  `json:"ammId"`
							Liquidity float64 `json:"liquidity"`
						}
						if err := json.Unmarshal(body, &v2Resp); err == nil && len(v2Resp) > 0 {
							for _, pool := range v2Resp {
								if pool.Liquidity < 1000 {
									continue
								}
								pk, err := solanago.PublicKeyFromBase58(pool.AmmID)
								if err == nil {
									pools = append(pools, pk)
								}
							}
							if len(pools) > 0 {
								logger.Info("Raydium pools discovered via v2 API",
									logger.Int("count", len(pools)),
								)
							}
						}
					}
				} else {
					resp.Body.Close()
					lastErr = fmt.Errorf("raydium v2 status code: %d", resp.StatusCode)
				}
			}
		}
	}

	if len(pools) == 0 {
		logger.Warn("Failed to discover Raydium pools via API, error:", logger.Err(lastErr))
		s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
			if d.ChainProgress["solana"] != nil && d.ChainProgress["solana"].DEXes["raydium"] != nil {
				d.ChainProgress["solana"].DEXes["raydium"].Status = "error"
				if lastErr != nil {
					d.ChainProgress["solana"].DEXes["raydium"].Error = lastErr.Error()
				}
			}
		})
		return nil
	}

	// Limit pools
	if maxPools := limits.Get().Scanner.Solana.MaxPoolsPerDEX; len(pools) > maxPools {
		pools = pools[:maxPools]
	}

	s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
		if d.ChainProgress["solana"] != nil && d.ChainProgress["solana"].DEXes["raydium"] != nil {
			d.ChainProgress["solana"].DEXes["raydium"].PoolsFound = len(pools)
			d.ChainProgress["solana"].DEXes["raydium"].Status = "complete"
		}
	})

	logger.Info("Raydium pools ready for WebSocket subscription",
		logger.Int("count", len(pools)),
	)

	return pools
}

// discoverOrcaPools discovers Orca Whirlpool pools via REST API, then subscribes via WebSocket
func (s *Scanner) discoverOrcaPools() []solanago.PublicKey {
	s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
		if d.ChainProgress["solana"] != nil && d.ChainProgress["solana"].DEXes["orca"] != nil {
			d.ChainProgress["solana"].DEXes["orca"].Status = "discovering"
		}
	})

	logger.Info("Discovering Orca Whirlpool pools via REST API")

	var pools []solanago.PublicKey
	var lastErr error

	client := &http.Client{Timeout: 60 * time.Second}

	// Orca Whirlpool API v2 (2026)
	endpoints := []string{
		"https://api.orca.so/v2/solana/pools?sortBy=tvl&sortDirection=desc&size=200",
	}

	for _, endpoint := range endpoints {
		req, err := http.NewRequestWithContext(s.ctx, "GET", endpoint, nil)
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("User-Agent", "NeuroArb/1.0")
		req.Header.Set("Accept", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			logger.Debug("Orca API request failed",
				logger.String("endpoint", endpoint),
				logger.Err(err),
			)
			lastErr = err
			continue
		}

		if resp.StatusCode != 200 {
			resp.Body.Close()
			lastErr = fmt.Errorf("status code: %d", resp.StatusCode)
			continue
		}

		body, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}

		// Try to parse Orca API v2 response format
		var orcaV2 struct {
			Data []struct {
				Address string `json:"address"`
				TvlUsdc string `json:"tvlUsdc"` // TVL as string
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &orcaV2); err == nil && len(orcaV2.Data) > 0 {
			for _, pool := range orcaV2.Data {
				// Parse TVL from string
				tvl, errTvl := decimal.NewFromString(pool.TvlUsdc)
				if errTvl != nil {
					logger.Debug("Failed to parse Orca TVL",
						logger.String("pool", pool.Address),
						logger.String("raw_value", pool.TvlUsdc),
						logger.Err(errTvl),
					)
					continue
				}
				if tvl.LessThan(decimal.NewFromInt(1000)) { // Skip low liquidity
					continue
				}
				pk, err := solanago.PublicKeyFromBase58(pool.Address)
				if err == nil {
					pools = append(pools, pk)
				}
			}
			if len(pools) > 0 {
				logger.Info("Orca pools discovered via v2 API",
					logger.Int("count", len(pools)),
				)
				break
			}
		}

		// Try legacy Whirlpool list response format
		var whirlpools struct {
			Whirlpools []struct {
				Address   string  `json:"address"`
				TVL       float64 `json:"tvl"`
				Volume24h float64 `json:"volume24h"`
			} `json:"whirlpools"`
		}
		if err := json.Unmarshal(body, &whirlpools); err == nil && len(whirlpools.Whirlpools) > 0 {
			for _, pool := range whirlpools.Whirlpools {
				if pool.TVL < 1000 {
					continue
				}
				pk, err := solanago.PublicKeyFromBase58(pool.Address)
				if err == nil {
					pools = append(pools, pk)
				}
			}
			if len(pools) > 0 {
				logger.Info("Orca pools discovered via Whirlpool API",
					logger.Int("count", len(pools)),
				)
				break
			}
		}
	}

	if len(pools) == 0 {
		logger.Warn("Failed to discover Orca pools via API", logger.Err(lastErr))
		s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
			if d.ChainProgress["solana"] != nil && d.ChainProgress["solana"].DEXes["orca"] != nil {
				d.ChainProgress["solana"].DEXes["orca"].Status = "error"
				if lastErr != nil {
					d.ChainProgress["solana"].DEXes["orca"].Error = lastErr.Error()
				}
			}
		})
		return nil
	}

	// Limit pools
	if maxPools := limits.Get().Scanner.Solana.MaxPoolsPerDEX; len(pools) > maxPools {
		pools = pools[:maxPools]
	}

	s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
		if d.ChainProgress["solana"] != nil && d.ChainProgress["solana"].DEXes["orca"] != nil {
			d.ChainProgress["solana"].DEXes["orca"].PoolsFound = len(pools)
			d.ChainProgress["solana"].DEXes["orca"].Status = "complete"
		}
	})

	logger.Info("Orca pools ready for WebSocket subscription",
		logger.Int("count", len(pools)),
	)

	return pools
}

// discoverJupiterPools discovers Jupiter/Meteora pools via REST API, then subscribes via WebSocket
func (s *Scanner) discoverJupiterPools() []solanago.PublicKey {
	s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
		if d.ChainProgress["solana"] != nil && d.ChainProgress["solana"].DEXes["jupiter"] != nil {
			d.ChainProgress["solana"].DEXes["jupiter"].Status = "discovering"
		}
	})

	logger.Info("Discovering Jupiter/Meteora pools via REST API")

	var pools []solanago.PublicKey
	var lastErr error

	client := &http.Client{Timeout: 120 * time.Second}

	// Meteora DLMM API - paginated endpoint sorted by TVL
	endpoints := []string{
		"https://dlmm-api.meteora.ag/pair/all_with_pagination?page=0&limit=500&sort_key=tvl&order_by=desc",
	}

	for _, endpoint := range endpoints {
		req, err := http.NewRequestWithContext(s.ctx, "GET", endpoint, nil)
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("User-Agent", "NeuroArb/1.0")
		req.Header.Set("Accept", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			logger.Debug("Jupiter/Meteora API request failed",
				logger.String("endpoint", endpoint),
				logger.Err(err),
			)
			lastErr = err
			continue
		}

		if resp.StatusCode != 200 {
			resp.Body.Close()
			lastErr = fmt.Errorf("status code: %d", resp.StatusCode)
			continue
		}

		body, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}

		// Parse Meteora DLMM paginated response: {"pairs": [...], "total": N}
		var dlmmResponse struct {
			Pairs []struct {
				Address        string  `json:"address"`
				Name           string  `json:"name"`
				MintX          string  `json:"mint_x"`
				MintY          string  `json:"mint_y"`
				Liquidity      string  `json:"liquidity"`
				TradeVolume24h float64 `json:"trade_volume_24h"`
				CurrentPrice   float64 `json:"current_price"`
				IsBlacklisted  bool    `json:"is_blacklisted"`
				Hide           bool    `json:"hide"`
			} `json:"pairs"`
			Total int `json:"total"`
		}
		if err := json.Unmarshal(body, &dlmmResponse); err == nil && len(dlmmResponse.Pairs) > 0 {
			for _, pair := range dlmmResponse.Pairs {
				if pair.Address == "" || pair.IsBlacklisted || pair.Hide {
					continue
				}
				// Parse liquidity from string and filter
				liq, errLiq := decimal.NewFromString(pair.Liquidity)
				if errLiq != nil {
					continue
				}
				// Skip pools with low liquidity (< $100) and no volume
				if liq.LessThan(decimal.NewFromFloat(100)) && pair.TradeVolume24h < 100 {
					continue
				}
				pk, err := solanago.PublicKeyFromBase58(pair.Address)
				if err == nil {
					pools = append(pools, pk)
				}
			}
			if len(pools) > 0 {
				logger.Info("Meteora DLMM pools discovered",
					logger.Int("count", len(pools)),
					logger.Int("total_available", dlmmResponse.Total),
				)
				break
			}
		}
	}

	if len(pools) == 0 {
		logger.Warn("Failed to discover Meteora pools via API", logger.Err(lastErr))
		s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
			if d.ChainProgress["solana"] != nil && d.ChainProgress["solana"].DEXes["jupiter"] != nil {
				d.ChainProgress["solana"].DEXes["jupiter"].Status = "error"
				if lastErr != nil {
					d.ChainProgress["solana"].DEXes["jupiter"].Error = lastErr.Error()
				}
			}
		})
		return nil
	}

	// Limit pools
	if maxPools := limits.Get().Scanner.Solana.MaxPoolsPerDEX; len(pools) > maxPools {
		pools = pools[:maxPools]
	}

	s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
		if d.ChainProgress["solana"] != nil && d.ChainProgress["solana"].DEXes["jupiter"] != nil {
			d.ChainProgress["solana"].DEXes["jupiter"].PoolsFound = len(pools)
			d.ChainProgress["solana"].DEXes["jupiter"].Status = "complete"
		}
	})

	logger.Info("Jupiter/Meteora pools ready for WebSocket subscription",
		logger.Int("count", len(pools)),
	)

	return pools
}

// subscribeSolanaDEXPools subscribes to discovered pools via WebSocket
func (s *Scanner) subscribeSolanaDEXPools(dexName string, client solanadex.DEXClient, pools []solanago.PublicKey) {
	if len(pools) == 0 {
		logger.Debug("No pools to subscribe for Solana DEX", logger.String("dex", dexName))
		return
	}

	// Subscribe to pool updates via WebSocket
	updates, err := client.SubscribePoolUpdates(s.ctx, pools)
	if err != nil {
		logger.Error("Failed to subscribe to Solana pool updates",
			logger.String("dex", dexName),
			logger.Err(err),
		)
		// Update discovery status with error
		dexNameCopy := dexName
		s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
			if d.ChainProgress["solana"] != nil {
				if d.ChainProgress["solana"].DEXes[dexNameCopy] == nil {
					d.ChainProgress["solana"].DEXes[dexNameCopy] = &DEXDiscovery{DEX: dexNameCopy}
				}
				d.ChainProgress["solana"].DEXes[dexNameCopy].Status = "error"
				d.ChainProgress["solana"].DEXes[dexNameCopy].Error = err.Error()
			}
		})
		return
	}

	logger.Info("Subscribed to Solana DEX pools via WebSocket",
		logger.String("dex", dexName),
		logger.Int("pools", len(pools)),
	)

	// Update discovery status - subscribed successfully
	dexNameCopy := dexName
	poolCount := len(pools)
	s.updateDiscoveryStatus(func(d *DiscoveryStatus) {
		if d.ChainProgress["solana"] != nil {
			if d.ChainProgress["solana"].DEXes[dexNameCopy] == nil {
				d.ChainProgress["solana"].DEXes[dexNameCopy] = &DEXDiscovery{DEX: dexNameCopy}
			}
			d.ChainProgress["solana"].DEXes[dexNameCopy].PoolsFound = poolCount
			d.ChainProgress["solana"].DEXes[dexNameCopy].Status = "complete"
			d.ChainProgress["solana"].TotalPools += poolCount
			d.ChainProgress["solana"].Status = "scanning"
		}
	})

	// Process updates from WebSocket
	updateCount := 0
	for {
		select {
		case <-s.ctx.Done():
			return
		case update, ok := <-updates:
			if !ok {
				logger.Warn("Solana pool updates channel closed",
					logger.String("dex", dexName),
				)
				return
			}

			// Update state with new price data
			tokenA := update.TokenA.String()
			tokenB := update.TokenB.String()
			poolAddr := update.Pool.String()

			if update.Price.IsPositive() {
				s.state.SetPriceDecimal("solana", dexName, tokenA, tokenB, update.Price)
				s.state.SetReservesByTokens("solana", dexName, poolAddr,
					tokenA, tokenB,
					update.ReserveA, update.ReserveB,
					update.DecimalsA, update.DecimalsB)

				updateCount++
				if updateCount%100 == 0 {
					logger.Debug("Solana WebSocket updates received",
						logger.String("dex", dexName),
						logger.Int("count", updateCount),
					)
				}

				// Update stats
				s.statsMu.Lock()
				s.stats.PriceUpdates++
				s.stats.LastUpdateTime = time.Now()
				s.statsMu.Unlock()
			}
		}
	}
}

// RecordArbitrageOpportunity records that an arbitrage opportunity was found on TON
// This boosts the pool's priority score for SSE monitoring via AdaptivePoolSelector
func (s *Scanner) RecordArbitrageOpportunity(
	poolAddr *address.Address,
	token0, token1 *address.Address,
	dex string,
	profitPercent float64,
) {
	if s.tonScanner != nil {
		s.tonScanner.RecordArbitrageOpportunity(poolAddr, token0, token1, dex, profitPercent)
	}
}

// GetTopArbitragePools returns TON pools with highest arbitrage activity
func (s *Scanner) GetTopArbitragePools(n int) []*ton.PoolScore {
	if s.tonScanner != nil {
		return s.tonScanner.GetTopArbitragePools(n)
	}
	return nil
}

// GetPoolSelectorStats returns TON adaptive pool selector statistics
func (s *Scanner) GetPoolSelectorStats() map[string]interface{} {
	if s.tonScanner != nil {
		return s.tonScanner.GetPoolSelectorStats()
	}
	return nil
}
