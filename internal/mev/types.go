package mev

import (
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

// CEX-DEX MEV Bot Types
//
// Tracks Binance WebSocket prices and compares with on-chain DEX reserves
// to detect mispriced pools. Executes arbitrage via ArbitrumFlashBot contract.

// CEXPrice holds a real-time price from Binance bookTicker stream.
type CEXPrice struct {
	Symbol      string          // Binance symbol: "ETHUSDT"
	Price       decimal.Decimal // Mid price: (bid + ask) / 2
	BidPrice    decimal.Decimal // Best bid
	AskPrice    decimal.Decimal // Best ask
	BidQty      decimal.Decimal // Bid quantity
	AskQty      decimal.Decimal // Ask quantity
	Timestamp   time.Time       // When received from Binance
	EventTimeMs int64           // Binance server timestamp (unix ms); 0 if unavailable
}

// CEXPriceStore is a thread-safe store for the latest CEX prices.
type CEXPriceStore struct {
	mu     sync.RWMutex
	prices map[string]*CEXPrice // symbol (uppercase) -> latest price
}

// NewCEXPriceStore creates an empty price store.
func NewCEXPriceStore() *CEXPriceStore {
	return &CEXPriceStore{
		prices: make(map[string]*CEXPrice, 16),
	}
}

// Update stores a new price atomically.
func (s *CEXPriceStore) Update(price *CEXPrice) {
	s.mu.Lock()
	s.prices[price.Symbol] = price
	s.mu.Unlock()
}

// Get retrieves the latest price for a symbol.
func (s *CEXPriceStore) Get(symbol string) (*CEXPrice, bool) {
	s.mu.RLock()
	p, ok := s.prices[symbol]
	s.mu.RUnlock()
	if !ok {
		return nil, false
	}
	// Return copy to prevent data race on read
	cp := *p
	return &cp, true
}

// GetAll returns a snapshot of all prices.
func (s *CEXPriceStore) GetAll() map[string]*CEXPrice {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make(map[string]*CEXPrice, len(s.prices))
	for k, v := range s.prices {
		cp := *v
		result[k] = &cp
	}
	return result
}

// TokenMapping maps a Binance symbol to on-chain token addresses on Arbitrum.
type TokenMapping struct {
	BinanceSymbol string         // e.g., "ETHUSDT"
	BaseToken     common.Address // e.g., WETH on Arbitrum
	QuoteToken    common.Address // e.g., USDC on Arbitrum
	BaseDecimals  uint8          // e.g., 18 for WETH
	QuoteDecimals uint8          // e.g., 6 for USDC
	BaseSymbol    string         // e.g., "WETH" for logging
}

// Well-known Arbitrum token addresses for CEX-DEX mapping
var (
	mevWETH = common.HexToAddress("0x82aF49447D8a07e3bd95BD0d56f35241523fBab1")
	mevUSDC = common.HexToAddress("0xaf88d065e77c8cC2239327C5EDb3A432268e5831")
	mevWBTC = common.HexToAddress("0x2f2a2543B76A4166549F7AaB2e75Bef0aefC5B0f")
	mevARB  = common.HexToAddress("0x912CE59144191C1204E64559FE8253a0e49E6548")
	mevLINK = common.HexToAddress("0xf97f4df75117a78c1A5a0DBb814Af92458539FB4")
	mevGMX  = common.HexToAddress("0xfc5A1A6EB076a2C7aD06eD22C90d7E710E35ad0a")
	mevUSDT = common.HexToAddress("0xFd086bC7CD5C481DCC9C85ebE478A1C0b69FCbb9")
)

// DefaultTokenMappings returns the default Binance->Arbitrum token mappings.
func DefaultTokenMappings() []*TokenMapping {
	return []*TokenMapping{
		{
			BinanceSymbol: "ETHUSDT",
			BaseToken:     mevWETH,
			QuoteToken:    mevUSDC,
			BaseDecimals:  18,
			QuoteDecimals: 6,
			BaseSymbol:    "WETH",
		},
		{
			BinanceSymbol: "BTCUSDT",
			BaseToken:     mevWBTC,
			QuoteToken:    mevUSDC,
			BaseDecimals:  8,
			QuoteDecimals: 6,
			BaseSymbol:    "WBTC",
		},
		{
			BinanceSymbol: "ARBUSDT",
			BaseToken:     mevARB,
			QuoteToken:    mevUSDC,
			BaseDecimals:  18,
			QuoteDecimals: 6,
			BaseSymbol:    "ARB",
		},
		{
			BinanceSymbol: "LINKUSDT",
			BaseToken:     mevLINK,
			QuoteToken:    mevUSDC,
			BaseDecimals:  18,
			QuoteDecimals: 6,
			BaseSymbol:    "LINK",
		},
		{
			BinanceSymbol: "GMXUSDT",
			BaseToken:     mevGMX,
			QuoteToken:    mevUSDC,
			BaseDecimals:  18,
			QuoteDecimals: 6,
			BaseSymbol:    "GMX",
		},
	}
}

// CEXDEXSpread represents a detected price discrepancy between CEX and a DEX pool.
type CEXDEXSpread struct {
	Mapping     *TokenMapping   // Which token pair
	CEXPrice    decimal.Decimal // Binance mid price in USDT
	DEXPrice    decimal.Decimal // Calculated from pool reserves in quote token
	SpreadPct   decimal.Decimal // (CEX - DEX) / DEX * 100; positive = DEX underpriced
	SpreadBps   int             // Spread in basis points
	PoolIndex   uint64          // Pool index in ArbitrumFlashBot contract
	PoolAddress common.Address  // Pool contract address
	PoolType    uint8           // 0=V2, 1=V3, 2=Solidly, 3=Algebra, 4=LB
	ZeroForOne  bool            // Swap direction: true = token0->token1
	Fee         uint32          // Pool fee in bps
	Timestamp   time.Time       // When spread was detected
}

// SwapStep represents a single swap step for the ArbitrumFlashBot contract.
type SwapStep struct {
	PoolIndex    *big.Int // Pool index in contract registry
	ZeroForOne   bool     // true: token0->token1, false: token1->token0
	AmountOutMin *big.Int // Minimum output (slippage protection)
}

// MEVOpportunity represents a confirmed, executable CEX-DEX arbitrage opportunity.
type MEVOpportunity struct {
	ID             string          // UUID
	Spread         *CEXDEXSpread   // The detected spread that triggered this
	CounterSpread  *CEXDEXSpread   // Counter-pool spread (sell side)
	FlashToken     common.Address  // Token to flash loan (usually USDC)
	FlashAmount    *big.Int        // Flash loan amount in raw units
	Steps          []SwapStep      // Route: buy on cheap pool -> sell on expensive pool
	ExpectedProfit decimal.Decimal // Net profit in USD after gas
	ProfitBps      int             // Profit in basis points of flash amount
	GasEstimate    uint64          // Estimated gas units
	GasCostUSD     decimal.Decimal // Estimated gas cost in USD
	Route          string          // Human-readable: "USDC->WETH(pool42)->USDC(pool87)"
	DetectedAt     time.Time       // When opportunity was found
}

// MEVStats tracks CEX-DEX MEV module performance.
type MEVStats struct {
	mu sync.RWMutex

	CEXUpdatesReceived  atomic.Uint64
	SpreadsDetected     atomic.Uint64
	OpportunitiesFound  atomic.Uint64
	ExecutionsAttempted atomic.Uint64
	ExecutionsSucceeded atomic.Uint64
	ExecutionsFailed    atomic.Uint64
	SimulationsFailed   atomic.Uint64

	TotalProfitUSD   decimal.Decimal // Protected by mu
	TotalGasCostUSD  decimal.Decimal // Protected by mu
	AverageSpreadPct decimal.Decimal // Protected by mu

	LastCEXUpdate   atomic.Int64 // unix nano
	LastOpportunity atomic.Int64 // unix nano
	LastExecution   atomic.Int64 // unix nano

	BinanceConnected atomic.Bool
}

// GetSnapshot returns a copy of the mutable stats fields.
func (s *MEVStats) GetSnapshot() (profitUSD, gasCostUSD, avgSpread decimal.Decimal) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.TotalProfitUSD, s.TotalGasCostUSD, s.AverageSpreadPct
}

// AddProfit safely adds profit and gas cost.
func (s *MEVStats) AddProfit(profit, gasCost decimal.Decimal) {
	s.mu.Lock()
	s.TotalProfitUSD = s.TotalProfitUSD.Add(profit)
	s.TotalGasCostUSD = s.TotalGasCostUSD.Add(gasCost)
	s.mu.Unlock()
}

// poolEntry holds pre-indexed pool data for fast lookup.
type poolEntry struct {
	PoolIndex  uint64
	PoolAddr   common.Address
	PoolType   uint8
	ZeroForOne bool // Is base token == token0?
	Fee        uint32
	Decimals0  uint8
	Decimals1  uint8
}

// Well-known Base chain token addresses for CEX-DEX mapping
var (
	baseMevWETH = common.HexToAddress("0x4200000000000000000000000000000000000006")
	baseMevUSDC = common.HexToAddress("0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913")
)

// DefaultBaseTokenMappings returns Binance->Base token mappings.
// Base has fewer liquid CEX-tracked pairs than Arbitrum.
func DefaultBaseTokenMappings() []*TokenMapping {
	return []*TokenMapping{
		{
			BinanceSymbol: "ETHUSDT",
			BaseToken:     baseMevWETH,
			QuoteToken:    baseMevUSDC,
			BaseDecimals:  18,
			QuoteDecimals: 6,
			BaseSymbol:    "WETH",
		},
		{
			BinanceSymbol: "BTCUSDT",
			BaseToken:     common.HexToAddress("0xcbB7C0000aB88B473b1f5aFd9ef808440eed33Bf"),
			QuoteToken:    baseMevUSDC,
			BaseDecimals:  8,
			QuoteDecimals: 6,
			BaseSymbol:    "cbBTC",
		},
		{
			BinanceSymbol: "CBETHUSDT",
			BaseToken:     common.HexToAddress("0x2Ae3F1Ec7F1F5012CFEab0185bfc7aa3cf0DEc22"),
			QuoteToken:    baseMevUSDC,
			BaseDecimals:  18,
			QuoteDecimals: 6,
			BaseSymbol:    "cbETH",
		},
	}
}

// tokenPairKey is a composite key for token pair lookups.
type tokenPairKey struct {
	Token0 common.Address
	Token1 common.Address
}
