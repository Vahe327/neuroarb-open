package scanner

import (
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/internal/blockchain/common"
)

// PriceUpdate represents a price update event
type PriceUpdate struct {
	Chain     string           `json:"chain"`
	DEX       string           `json:"dex"`
	Pool      string           `json:"pool"`
	Token0    string           `json:"token0"`
	Token1    string           `json:"token1"`
	Token0Dec uint8            `json:"token0_dec"`
	Token1Dec uint8            `json:"token1_dec"`
	Price     decimal.Decimal  `json:"price"`
	Reserves  *common.Reserves `json:"reserves"`
	Timestamp time.Time        `json:"timestamp"`
	BlockNum  uint64           `json:"block_num"`
}

// ReservesUpdate represents a reserves update event
type ReservesUpdate struct {
	Chain     string           `json:"chain"`
	DEX       string           `json:"dex"`
	Pool      string           `json:"pool"`
	Reserves  *common.Reserves `json:"reserves"`
	Timestamp time.Time        `json:"timestamp"`
	BlockNum  uint64           `json:"block_num"`
}

// GasUpdate represents a gas price update event (EVM chains)
type GasUpdate struct {
	Chain       string          `json:"chain"`
	GasPrice    uint64          `json:"gas_price"`    // Wei
	BaseFee     uint64          `json:"base_fee"`     // Wei (EIP-1559)
	PriorityFee uint64          `json:"priority_fee"` // Wei (EIP-1559)
	GasPriceUSD decimal.Decimal `json:"gas_price_usd"`
	Timestamp   time.Time       `json:"timestamp"`
}

// TONGasUpdate represents a gas/fee update for TON chains
type TONGasUpdate struct {
	Token0       string    `json:"token0"`
	Token1       string    `json:"token1"`
	EstimatedGas string    `json:"estimated_gas"`
	GasBudget    string    `json:"gas_budget"`
	ResolverName string    `json:"resolver_name"`
	Timestamp    time.Time `json:"timestamp"`
}

// BlockUpdate represents a new block event
type BlockUpdate struct {
	Chain     string    `json:"chain"`
	Number    uint64    `json:"number"`
	Hash      string    `json:"hash"`
	Timestamp time.Time `json:"timestamp"`
}

// SwapEvent represents a swap event from DEX
type SwapEvent struct {
	Chain       string    `json:"chain"`
	DEX         string    `json:"dex"`
	Pool        string    `json:"pool"`
	TxHash      string    `json:"tx_hash"`
	Sender      string    `json:"sender"`
	Recipient   string    `json:"recipient"`
	TokenIn     string    `json:"token_in"`
	TokenOut    string    `json:"token_out"`
	AmountIn    string    `json:"amount_in"`
	AmountOut   string    `json:"amount_out"`
	BlockNumber uint64    `json:"block_number"`
	Timestamp   time.Time `json:"timestamp"`
}

// SyncEvent represents a sync event (reserves update)
type SyncEvent struct {
	Chain       string    `json:"chain"`
	DEX         string    `json:"dex"`
	Pool        string    `json:"pool"`
	Reserve0    string    `json:"reserve0"`
	Reserve1    string    `json:"reserve1"`
	BlockNumber uint64    `json:"block_number"`
	TxHash      string    `json:"tx_hash"`
	Timestamp   time.Time `json:"timestamp"`
}

// MintEvent represents a liquidity mint event
type MintEvent struct {
	Chain       string    `json:"chain"`
	DEX         string    `json:"dex"`
	Pool        string    `json:"pool"`
	Sender      string    `json:"sender"`
	Amount0     string    `json:"amount0"`
	Amount1     string    `json:"amount1"`
	BlockNumber uint64    `json:"block_number"`
	TxHash      string    `json:"tx_hash"`
	Timestamp   time.Time `json:"timestamp"`
}

// BurnEvent represents a liquidity burn event
type BurnEvent struct {
	Chain       string    `json:"chain"`
	DEX         string    `json:"dex"`
	Pool        string    `json:"pool"`
	Sender      string    `json:"sender"`
	To          string    `json:"to"`
	Amount0     string    `json:"amount0"`
	Amount1     string    `json:"amount1"`
	BlockNumber uint64    `json:"block_number"`
	TxHash      string    `json:"tx_hash"`
	Timestamp   time.Time `json:"timestamp"`
}

// ScannerConfig holds scanner configuration
type ScannerConfig struct {
	// Polling interval for chains without WebSocket
	PollingInterval time.Duration

	// Number of blocks to look back for events
	BlocksBack uint64

	// Maximum concurrent requests
	MaxConcurrency int

	// Batch size for fetching reserves
	BatchSize int

	// Enable mempool scanning
	EnableMempool bool

	// Filter tokens by minimum liquidity
	MinLiquidityUSD decimal.Decimal
}

// ScannerStats holds scanner statistics
type ScannerStats struct {
	PriceUpdates      uint64        `json:"price_updates"`
	ReservesUpdates   uint64        `json:"reserves_updates"`
	GasUpdates        uint64        `json:"gas_updates"`
	BlockUpdates      uint64        `json:"block_updates"`
	SwapEvents        uint64        `json:"swap_events"`
	SyncEvents        uint64        `json:"sync_events"`
	Errors            uint64        `json:"errors"`
	LastUpdateTime    time.Time     `json:"last_update_time"`
	AverageLatency    time.Duration `json:"average_latency"`
	PoolsMonitored    int           `json:"pools_monitored"`
	TokensMonitored   int           `json:"tokens_monitored"`
	ActiveConnections int           `json:"active_connections"`
}

// DiscoveryStatus holds the current discovery progress
type DiscoveryStatus struct {
	Phase         string                     `json:"phase"` // "idle", "discovering", "scanning", "complete"
	CurrentChain  string                     `json:"current_chain,omitempty"`
	CurrentDEX    string                     `json:"current_dex,omitempty"`
	ChainProgress map[string]*ChainDiscovery `json:"chain_progress"`
	TotalPools    int                        `json:"total_pools"`
	CommonPairs   int                        `json:"common_pairs"`
	TotalRoutes   int                        `json:"total_routes"`
	DetectorPairs int                        `json:"detector_pairs"`
	StartedAt     time.Time                  `json:"started_at"`
	LastUpdate    time.Time                  `json:"last_update"`
	Message       string                     `json:"message,omitempty"`
}

// ChainDiscovery holds discovery progress for a chain
type ChainDiscovery struct {
	Chain       string                   `json:"chain"`
	DEXes       map[string]*DEXDiscovery `json:"dexes"`
	TotalPools  int                      `json:"total_pools"`
	CommonPairs int                      `json:"common_pairs"`
	Status      string                   `json:"status"` // "pending", "discovering", "complete", "error"
	Error       string                   `json:"error,omitempty"`
}

// DEXDiscovery holds discovery progress for a DEX
type DEXDiscovery struct {
	DEX           string   `json:"dex"`
	PoolsFound    int      `json:"pools_found"`
	HoneypotPools int      `json:"honeypot_pools"`
	ActivePools   int      `json:"active_pools"`
	Status        string   `json:"status"` // "pending", "discovering", "complete", "error"
	Error         string   `json:"error,omitempty"`
	TopPairs      []string `json:"top_pairs,omitempty"`
}

// ScannerStatus is the full status returned by GetStatus
type ScannerStatus struct {
	Running          bool                    `json:"running"`
	Stats            ScannerStats            `json:"stats"`
	Discovery        DiscoveryStatus         `json:"discovery"`
	ActiveChains     []string                `json:"active_chains"`
	DEXesByChain     map[string][]string     `json:"dexes_by_chain"`
	LastPriceUpdates map[string]*PriceUpdate `json:"last_price_updates,omitempty"`
}

// PoolFilter defines criteria for filtering pools
type PoolFilter struct {
	MinLiquidityUSD decimal.Decimal
	MaxLiquidityUSD decimal.Decimal
	MinVolume24h    decimal.Decimal
	TokenWhitelist  []string
	TokenBlacklist  []string
	DEXWhitelist    []string
	DEXBlacklist    []string
}

// ScanTarget defines a target for scanning
type ScanTarget struct {
	Chain       string
	DEX         string
	PoolAddr    string
	Token0      string
	Token1      string
	Token0Dec   uint8
	Token1Dec   uint8
	IsV3        bool
	Fee         uint32 // For V3 pools
	TickSpacing int32  // For V3 pools
}

// EventSubscription represents a subscription to blockchain events
type EventSubscription struct {
	ID        string
	Chain     string
	EventType string
	Filter    interface{}
	Handler   func(interface{})
}
