package common

import (
	"math/big"
	"time"

	"github.com/shopspring/decimal"
)

// ChainType represents the blockchain type
type ChainType string

const (
	ChainTON      ChainType = "ton"
	ChainBSC      ChainType = "bsc"
	ChainArbitrum ChainType = "arbitrum"
	ChainSolana   ChainType = "solana"
)

// Token represents a token on any chain
type Token struct {
	Address  string    `json:"address"`
	Symbol   string    `json:"symbol"`
	Name     string    `json:"name"`
	Decimals int       `json:"decimals"`
	Chain    ChainType `json:"chain"`
	LogoURI  string    `json:"logo_uri,omitempty"`
}

// Pool represents a liquidity pool
type Pool struct {
	Address   string          `json:"address"`
	Token0    *Token          `json:"token0"`
	Token1    *Token          `json:"token1"`
	DEX       string          `json:"dex"`
	Chain     ChainType       `json:"chain"`
	Fee       int             `json:"fee"` // Fee in basis points (e.g., 30 = 0.3%)
	Reserve0  *big.Int        `json:"reserve0"`
	Reserve1  *big.Int        `json:"reserve1"`
	TVL       decimal.Decimal `json:"tvl_usd"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// Reserves represents pool reserves
type Reserves struct {
	Reserve0    *big.Int  `json:"reserve0"`
	Reserve1    *big.Int  `json:"reserve1"`
	PoolAddress string    `json:"pool_address,omitempty"` // Pool/pair contract address
	Fee         int       `json:"fee,omitempty"`          // Pool fee in basis points (V3/Algebra/LB)
	Timestamp   time.Time `json:"timestamp"`
	// LB-specific: sum of reserves in bins near active bin (actual tradeable liquidity).
	// For non-LB pools these are nil — use Reserve0/Reserve1 instead.
	ActiveBinReserve0 *big.Int `json:"active_bin_reserve0,omitempty"`
	ActiveBinReserve1 *big.Int `json:"active_bin_reserve1,omitempty"`
	// V3/Algebra-specific: concentrated liquidity parameters.
	// When populated, detector uses V3 math instead of V2 constant-product.
	SqrtPriceX96  *big.Int `json:"sqrt_price_x96,omitempty"`
	TickLiquidity *big.Int `json:"tick_liquidity,omitempty"`
	// TokensReversed is true when ScanTarget's Token0 > Token1 by address,
	// meaning the token order is reversed relative to on-chain canonical order.
	// SqrtPriceX96 is always stored in canonical on-chain order.
	// Used by detector V3 math to determine swap direction.
	TokensReversed bool `json:"tokens_reversed,omitempty"`
}

// Price represents a token price
type Price struct {
	Token     string          `json:"token"`
	PriceUSD  decimal.Decimal `json:"price_usd"`
	DEX       string          `json:"dex"`
	Chain     ChainType       `json:"chain"`
	Timestamp time.Time       `json:"timestamp"`
}

// Balance represents a wallet balance
type Balance struct {
	Token      string          `json:"token"`
	Symbol     string          `json:"symbol"`
	Amount     *big.Int        `json:"amount"`
	Balance    *big.Int        `json:"balance"` // Alias for Amount
	Decimals   int             `json:"decimals"`
	Chain      ChainType       `json:"chain"`
	Price      decimal.Decimal `json:"price"`       // Token price in USD
	BalanceUsd decimal.Decimal `json:"balance_usd"` // Balance value in USD
}

// GasPrice represents gas price information
type GasPrice struct {
	Chain       ChainType       `json:"chain"`
	Low         *big.Int        `json:"low"`
	Average     *big.Int        `json:"average"`
	High        *big.Int        `json:"high"`
	Standard    uint64          `json:"standard"`     // Standard gas price in wei
	StandardUSD decimal.Decimal `json:"standard_usd"` // Standard gas price in USD (per gas unit)
	Timestamp   time.Time       `json:"timestamp"`
}

// Transaction represents a generic transaction
type Transaction struct {
	Hash      string    `json:"hash"`
	Chain     ChainType `json:"chain"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	Value     *big.Int  `json:"value"`
	Data      []byte    `json:"data"`
	GasLimit  uint64    `json:"gas_limit"`
	GasPrice  *big.Int  `json:"gas_price"`
	Nonce     uint64    `json:"nonce"`
	Status    TxStatus  `json:"status"`
	Timestamp time.Time `json:"timestamp"`
}

// TxStatus represents transaction status
type TxStatus string

const (
	TxStatusPending   TxStatus = "pending"
	TxStatusConfirmed TxStatus = "confirmed"
	TxStatusFailed    TxStatus = "failed"
)

// SwapParams represents parameters for a swap
type SwapParams struct {
	Chain        ChainType `json:"chain"`
	DEX          string    `json:"dex"`
	TokenIn      string    `json:"token_in"`
	TokenOut     string    `json:"token_out"`
	AmountIn     *big.Int  `json:"amount_in"`
	MinAmountOut *big.Int  `json:"min_amount_out"`
	Recipient    string    `json:"recipient"`
	Deadline     time.Time `json:"deadline"`
	Path         []string  `json:"path,omitempty"`
}

// SwapResult represents the result of a swap
type SwapResult struct {
	TxHash     string          `json:"tx_hash"`
	AmountIn   *big.Int        `json:"amount_in"`
	AmountOut  *big.Int        `json:"amount_out"`
	TokenIn    string          `json:"token_in"`
	TokenOut   string          `json:"token_out"`
	GasCost    *big.Int        `json:"gas_cost"`
	Slippage   decimal.Decimal `json:"slippage_percent"`
	Status     TxStatus        `json:"status"`
	Error      string          `json:"error,omitempty"`
	ExecutedAt time.Time       `json:"executed_at"`
}

// SwapEstimate represents an estimated swap result
type SwapEstimate struct {
	AmountOut   *big.Int        `json:"amount_out"`
	PriceImpact decimal.Decimal `json:"price_impact_percent"`
	GasEstimate uint64          `json:"gas_estimate"`
	Route       []string        `json:"route"`
}

// AccountState represents account/wallet state
type AccountState struct {
	Address  string    `json:"address"`
	Chain    ChainType `json:"chain"`
	Balance  *big.Int  `json:"balance"`
	Nonce    uint64    `json:"nonce"`
	IsActive bool      `json:"is_active"`
}

// SwapEvent represents a decoded swap event
type SwapEvent struct {
	TxHash     string    `json:"tx_hash"`
	LogIndex   uint      `json:"log_index"`
	Pool       string    `json:"pool"`
	Sender     string    `json:"sender"`
	Recipient  string    `json:"recipient"`
	Amount0In  *big.Int  `json:"amount0_in"`
	Amount1In  *big.Int  `json:"amount1_in"`
	Amount0Out *big.Int  `json:"amount0_out"`
	Amount1Out *big.Int  `json:"amount1_out"`
	Timestamp  time.Time `json:"timestamp"`
}

// PriceUpdate represents a price update event
type PriceUpdate struct {
	Chain     ChainType       `json:"chain"`
	Pair      string          `json:"pair"`
	DEX       string          `json:"dex"`
	Price     decimal.Decimal `json:"price"`
	Reserve0  *big.Int        `json:"reserve0"`
	Reserve1  *big.Int        `json:"reserve1"`
	Timestamp time.Time       `json:"timestamp"`
}

// PoolConfig represents configuration for a pool to monitor
type PoolConfig struct {
	Address string `json:"address"`
	Token0  string `json:"token0"`
	Token1  string `json:"token1"`
	DEX     string `json:"dex"`
	Fee     int    `json:"fee"`
}

// DEXInfo represents DEX information
type DEXInfo struct {
	Name           string    `json:"name"`
	Chain          ChainType `json:"chain"`
	Type           DEXType   `json:"type"`
	RouterAddress  string    `json:"router_address"`
	FactoryAddress string    `json:"factory_address"`
	Fee            int       `json:"fee"` // Default fee in basis points
}

// DEXType represents the type of DEX
type DEXType string

const (
	DEXTypeUniswapV2 DEXType = "uniswap_v2"
	DEXTypeUniswapV3 DEXType = "uniswap_v3"
	DEXTypeSTONfi    DEXType = "stonfi"
	DEXTypeDedust    DEXType = "dedust"
	DEXTypeRaydium   DEXType = "raydium"
	DEXTypeOrca      DEXType = "orca"
)

// TokenPair represents a trading pair
type TokenPair struct {
	Token0 *Token `json:"token0"`
	Token1 *Token `json:"token1"`
}

// String returns string representation of TokenPair
func (tp *TokenPair) String() string {
	return tp.Token0.Symbol + "/" + tp.Token1.Symbol
}

// ContractInfo represents smart contract information
type ContractInfo struct {
	Address      string    `json:"address"`
	Chain        ChainType `json:"chain"`
	Name         string    `json:"name"`
	Verified     bool      `json:"verified"`
	Creator      string    `json:"creator"`
	CreatedAt    time.Time `json:"created_at"`
	BytecodeHash string    `json:"bytecode_hash"`
}

// RPCHealth represents RPC endpoint health status
type RPCHealth struct {
	URL         string        `json:"url"`
	Chain       ChainType     `json:"chain"`
	Healthy     bool          `json:"healthy"`
	Latency     time.Duration `json:"latency"`
	BlockHeight uint64        `json:"block_height"`
	LastCheck   time.Time     `json:"last_check"`
}
