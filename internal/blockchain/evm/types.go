package evm

import (
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"
)

// ChainID constants
const (
	ChainIDBSC      int64 = 56
	ChainIDArbitrum int64 = 42161
	ChainIDEthereum int64 = 1
)

// Standard token decimals
const (
	Decimals18 = 18
	Decimals8  = 8
	Decimals6  = 6
)

// Default gas limits
const (
	GasLimitTransfer      uint64 = 21000
	GasLimitERC20Transfer uint64 = 65000
	GasLimitSwap          uint64 = 250000
	GasLimitApprove       uint64 = 50000
)

// AccountState represents EVM account state
type AccountState struct {
	Address common.Address `json:"address"`
	Balance *big.Int       `json:"balance"`
	Nonce   uint64         `json:"nonce"`
	Code    []byte         `json:"code,omitempty"`
}

// TokenInfo represents ERC20 token information
type TokenInfo struct {
	Address     common.Address `json:"address"`
	Name        string         `json:"name"`
	Symbol      string         `json:"symbol"`
	Decimals    uint8          `json:"decimals"`
	TotalSupply *big.Int       `json:"total_supply,omitempty"`
}

// PoolReserves represents DEX pool reserves
type PoolReserves struct {
	Token0         common.Address `json:"token0"`
	Token1         common.Address `json:"token1"`
	Reserve0       *big.Int       `json:"reserve0"`
	Reserve1       *big.Int       `json:"reserve1"`
	BlockTimestamp uint32         `json:"block_timestamp_last"`
	PoolAddress    common.Address `json:"pool_address"`
	Fee            int            `json:"fee"` // basis points
	UpdatedAt      time.Time      `json:"updated_at"`
}

// SwapParams represents parameters for a swap
type SwapParams struct {
	TokenIn      common.Address   `json:"token_in"`
	TokenOut     common.Address   `json:"token_out"`
	AmountIn     *big.Int         `json:"amount_in"`
	MinAmountOut *big.Int         `json:"min_amount_out"`
	Recipient    common.Address   `json:"recipient"`
	Deadline     *big.Int         `json:"deadline"`
	Path         []common.Address `json:"path,omitempty"`
	DEX          string           `json:"dex"`
}

// SwapResult represents the result of a swap
type SwapResult struct {
	TxHash       common.Hash    `json:"tx_hash"`
	AmountIn     *big.Int       `json:"amount_in"`
	AmountOut    *big.Int       `json:"amount_out"`
	TokenIn      common.Address `json:"token_in"`
	TokenOut     common.Address `json:"token_out"`
	GasUsed      uint64         `json:"gas_used"`
	GasPrice     *big.Int       `json:"gas_price"`
	EffectiveGas *big.Int       `json:"effective_gas"`
	Status       TxStatus       `json:"status"`
	BlockNumber  uint64         `json:"block_number"`
	Error        string         `json:"error,omitempty"`
	ExecutedAt   time.Time      `json:"executed_at"`
}

// SwapEstimate represents an estimated swap result
type SwapEstimate struct {
	AmountOut   *big.Int         `json:"amount_out"`
	PriceImpact decimal.Decimal  `json:"price_impact_percent"`
	GasEstimate uint64           `json:"gas_estimate"`
	Route       []common.Address `json:"route"`
	Fee         *big.Int         `json:"fee"`
}

// TxStatus represents transaction status
type TxStatus string

const (
	TxStatusPending   TxStatus = "pending"
	TxStatusConfirmed TxStatus = "confirmed"
	TxStatusFailed    TxStatus = "failed"
)

// PendingTx represents a pending transaction
type PendingTx struct {
	Hash     common.Hash    `json:"hash"`
	Nonce    uint64         `json:"nonce"`
	GasPrice *big.Int       `json:"gas_price"`
	GasLimit uint64         `json:"gas_limit"`
	To       common.Address `json:"to"`
	Value    *big.Int       `json:"value"`
	Data     []byte         `json:"data"`
	SentAt   time.Time      `json:"sent_at"`
	Chain    string         `json:"chain"`
}

// SwapEvent represents a decoded swap event
type SwapEvent struct {
	TxHash     common.Hash    `json:"tx_hash"`
	LogIndex   uint           `json:"log_index"`
	Pair       common.Address `json:"pair"`
	Sender     common.Address `json:"sender"`
	Recipient  common.Address `json:"recipient"`
	Amount0In  *big.Int       `json:"amount0_in"`
	Amount1In  *big.Int       `json:"amount1_in"`
	Amount0Out *big.Int       `json:"amount0_out"`
	Amount1Out *big.Int       `json:"amount1_out"`
	Timestamp  time.Time      `json:"timestamp"`
}

// SyncEvent represents a decoded Sync event
type SyncEvent struct {
	TxHash    common.Hash    `json:"tx_hash"`
	LogIndex  uint           `json:"log_index"`
	Pair      common.Address `json:"pair"`
	Reserve0  *big.Int       `json:"reserve0"`
	Reserve1  *big.Int       `json:"reserve1"`
	Timestamp time.Time      `json:"timestamp"`
}

// GasPrice represents gas price information
type GasPrice struct {
	Low       *big.Int  `json:"low"`
	Average   *big.Int  `json:"average"`
	High      *big.Int  `json:"high"`
	BaseFee   *big.Int  `json:"base_fee,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// RPCInfo represents RPC endpoint information
type RPCInfo struct {
	URL         string        `json:"url"`
	ChainID     int64         `json:"chain_id"`
	Latency     time.Duration `json:"latency"`
	Healthy     bool          `json:"healthy"`
	BlockHeight uint64        `json:"block_height"`
	LastCheck   time.Time     `json:"last_check"`
	IsWebSocket bool          `json:"is_websocket"`
}

// Transaction represents a transaction to be sent
type Transaction struct {
	To        common.Address `json:"to"`
	Value     *big.Int       `json:"value"`
	Data      []byte         `json:"data"`
	GasLimit  uint64         `json:"gas_limit"`
	GasPrice  *big.Int       `json:"gas_price,omitempty"`
	GasTip    *big.Int       `json:"gas_tip,omitempty"`
	GasFeeCap *big.Int       `json:"gas_fee_cap,omitempty"`
	Nonce     uint64         `json:"nonce"`
}

// DEXInfo represents DEX information
type DEXInfo struct {
	Name    string         `json:"name"`
	Type    DEXType        `json:"type"`
	Router  common.Address `json:"router"`
	Factory common.Address `json:"factory"`
	Fee     int            `json:"fee"` // basis points
	ChainID int64          `json:"chain_id"`
}

// DEXType represents the type of DEX
type DEXType string

const (
	DEXTypeUniswapV2 DEXType = "uniswap_v2"
	DEXTypeUniswapV3 DEXType = "uniswap_v3"
)

// PoolConfig represents configuration for a pool to monitor
type PoolConfig struct {
	Address common.Address `json:"address"`
	Token0  common.Address `json:"token0"`
	Token1  common.Address `json:"token1"`
	DEX     string         `json:"dex"`
	Fee     int            `json:"fee"`
}

// TransactionReceipt wraps types.Receipt with additional fields
type TransactionReceipt struct {
	*types.Receipt
	Timestamp time.Time `json:"timestamp"`
	GasCost   *big.Int  `json:"gas_cost"`
}

// Event topic signatures
var (
	// Uniswap V2 events
	SwapEventSignature = common.HexToHash("0xd78ad95fa46c994b6551d0da85fc275fe613ce37657fb8d5e3d130840159d822")
	SyncEventSignature = common.HexToHash("0x1c411e9a96e071241c2f21f7726b17ae89e3cab4c78be50e062b03a9fffbbad1")

	// ERC20 events
	TransferEventSignature = common.HexToHash("0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef")
	ApprovalEventSignature = common.HexToHash("0x8c5be1e5ebec7d5bd14f71427d1e84f3dd0314c0f7b2291e5b200ac8c7c3b925")
)

// Common addresses
var (
	ZeroAddress = common.Address{}

	// WETH/WBNB addresses
	WETHArbitrum = common.HexToAddress("0x82aF49447D8a07e3bd95BD0d56f35241523fBab1")
	WBNBBsc      = common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c")

	// USDT addresses
	USDTBsc      = common.HexToAddress("0x55d398326f99059fF775485246999027B3197955")
	USDTArbitrum = common.HexToAddress("0xFd086bC7CD5C481DCC9C85ebE478A1C0b69FCbb9")

	// USDC addresses
	USDCBsc      = common.HexToAddress("0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d")
	USDCArbitrum = common.HexToAddress("0xaf88d065e77c8cC2239327C5EDb3A432268e5831")
)

// MaxUint256 is the maximum value for uint256
var MaxUint256 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

// NonceManager manages nonces for transactions (thread-safe with mutex)
type NonceManager struct {
	mu      sync.Mutex
	address common.Address
	nonce   uint64
	pending map[uint64]time.Time
}

// NewNonceManager creates a new nonce manager
func NewNonceManager(address common.Address, startNonce uint64) *NonceManager {
	return &NonceManager{
		address: address,
		nonce:   startNonce,
		pending: make(map[uint64]time.Time),
	}
}

// GetNonce returns the next available nonce (thread-safe)
func (nm *NonceManager) GetNonce() uint64 {
	nm.mu.Lock()
	defer nm.mu.Unlock()

	nonce := nm.nonce
	nm.nonce++
	nm.pending[nonce] = time.Now()
	return nonce
}

// ConfirmNonce confirms that a nonce was used (thread-safe)
func (nm *NonceManager) ConfirmNonce(nonce uint64) {
	nm.mu.Lock()
	defer nm.mu.Unlock()

	delete(nm.pending, nonce)
}

// ResetNonce resets the nonce to a specific value (thread-safe)
func (nm *NonceManager) ResetNonce(nonce uint64) {
	nm.mu.Lock()
	defer nm.mu.Unlock()

	nm.nonce = nonce
	nm.pending = make(map[uint64]time.Time)
}

// CurrentNonce returns the current nonce value (thread-safe)
func (nm *NonceManager) CurrentNonce() uint64 {
	nm.mu.Lock()
	defer nm.mu.Unlock()

	return nm.nonce
}
