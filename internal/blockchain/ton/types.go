package ton

import (
	"math/big"
	"time"

	"github.com/shopspring/decimal"
	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

// TON specific constants
const (
	// TON native token decimals
	TONDecimals = 9

	// Default gas amount for transactions
	DefaultGasAmount = 100000000 // 0.1 TON

	// Jetton transfer gas
	JettonTransferGas = 50000000 // 0.05 TON

	// Swap gas amounts
	SwapGasAmount = 300000000 // 0.3 TON

	// Forward amount for jetton transfers
	ForwardAmount = 1 // 0.000000001 TON (minimum)
)

// Message operation codes
const (
	// Standard opcodes
	OpTransfer         = 0x0f8a7ea5 // Jetton transfer
	OpTransferNotify   = 0x7362d09c // Jetton transfer notification
	OpBurn             = 0x595f07bc // Jetton burn
	OpInternalTransfer = 0x178d4519 // Internal transfer

	// STON.fi opcodes
	OpStonfiSwap       = 0x25938561 // STON.fi swap
	OpStonfiProvideLiq = 0xfcf9e58f // STON.fi provide liquidity

	// DeDust opcodes
	OpDedustSwap    = 0xe3a0d482 // DeDust swap
	OpDedustDeposit = 0x95db9d39 // DeDust deposit
)

// AccountState represents TON account state
type AccountState struct {
	Address    *address.Address `json:"address"`
	Balance    *big.Int         `json:"balance"`
	Status     AccountStatus    `json:"status"`
	LastTxLT   uint64           `json:"last_tx_lt"`
	LastTxHash []byte           `json:"last_tx_hash"`
	Data       []byte           `json:"data"`
	Code       []byte           `json:"code"`
}

// AccountStatus represents account status
type AccountStatus string

const (
	AccountStatusActive   AccountStatus = "active"
	AccountStatusUninit   AccountStatus = "uninit"
	AccountStatusFrozen   AccountStatus = "frozen"
	AccountStatusNonExist AccountStatus = "nonexist"
)

// JettonWallet represents a jetton wallet
type JettonWallet struct {
	Address      *address.Address `json:"address"`
	Balance      *big.Int         `json:"balance"`
	OwnerAddress *address.Address `json:"owner_address"`
	JettonMaster *address.Address `json:"jetton_master"`
}

// JettonMaster represents a jetton master contract
type JettonMaster struct {
	Address      *address.Address `json:"address"`
	TotalSupply  *big.Int         `json:"total_supply"`
	Mintable     bool             `json:"mintable"`
	AdminAddress *address.Address `json:"admin_address"`
	Content      *JettonContent   `json:"content"`
}

// JettonContent represents jetton metadata
type JettonContent struct {
	Name        string `json:"name"`
	Symbol      string `json:"symbol"`
	Decimals    int    `json:"decimals"`
	Description string `json:"description"`
	Image       string `json:"image"`
}

// PoolReserves represents DEX pool reserves
type PoolReserves struct {
	Token0       *address.Address `json:"token0"`
	Token1       *address.Address `json:"token1"`
	Reserve0     *big.Int         `json:"reserve0"`
	Reserve1     *big.Int         `json:"reserve1"`
	TotalSupply  *big.Int         `json:"total_supply"`
	Fee          int              `json:"fee"` // basis points
	CollectedFee *big.Int         `json:"collected_fee"`
	UpdatedAt    time.Time        `json:"updated_at"`
}

// SwapParams represents parameters for a swap on TON DEX
type SwapParams struct {
	PoolAddress  *address.Address `json:"pool_address"`
	TokenIn      *address.Address `json:"token_in"`
	TokenOut     *address.Address `json:"token_out"`
	AmountIn     *big.Int         `json:"amount_in"`
	MinAmountOut *big.Int         `json:"min_amount_out"`
	Recipient    *address.Address `json:"recipient"`
	QueryID      uint64           `json:"query_id"`
	Deadline     time.Time        `json:"deadline"`
}

// SwapResult represents the result of a swap
type SwapResult struct {
	TxHash     []byte    `json:"tx_hash"`
	TxLT       uint64    `json:"tx_lt"`
	AmountIn   *big.Int  `json:"amount_in"`
	AmountOut  *big.Int  `json:"amount_out"`
	TokenIn    string    `json:"token_in"`
	TokenOut   string    `json:"token_out"`
	GasUsed    *big.Int  `json:"gas_used"`
	Status     TxStatus  `json:"status"`
	Error      string    `json:"error,omitempty"`
	ExecutedAt time.Time `json:"executed_at"`
}

// TxStatus represents transaction status
type TxStatus string

const (
	TxStatusPending   TxStatus = "pending"
	TxStatusConfirmed TxStatus = "confirmed"
	TxStatusFailed    TxStatus = "failed"
)

// Message represents a TON message
type Message struct {
	To        *address.Address `json:"to"`
	Amount    *big.Int         `json:"amount"`
	Body      *cell.Cell       `json:"body"`
	StateInit *tlb.StateInit   `json:"state_init,omitempty"`
	Bounce    bool             `json:"bounce"`
}

// LiteserverInfo represents liteserver connection info
type LiteserverInfo struct {
	Host       string        `json:"host"`
	PublicKey  string        `json:"public_key"`
	Latency    time.Duration `json:"latency"`
	Healthy    bool          `json:"healthy"`
	BlockSeqno uint32        `json:"block_seqno"`
	LastCheck  time.Time     `json:"last_check"`
}

// TransactionInfo represents transaction information
type TransactionInfo struct {
	Hash      []byte     `json:"hash"`
	LT        uint64     `json:"lt"`
	Account   string     `json:"account"`
	Success   bool       `json:"success"`
	ExitCode  int32      `json:"exit_code"`
	TotalFees *big.Int   `json:"total_fees"`
	InMsg     *MsgInfo   `json:"in_msg"`
	OutMsgs   []*MsgInfo `json:"out_msgs"`
	Timestamp time.Time  `json:"timestamp"`
}

// MsgInfo represents message information
type MsgInfo struct {
	Source      string   `json:"source"`
	Destination string   `json:"destination"`
	Value       *big.Int `json:"value"`
	Opcode      uint32   `json:"opcode"`
	Body        []byte   `json:"body"`
}

// WalletVersion represents TON wallet version
type WalletVersion string

const (
	WalletV3R1     WalletVersion = "v3r1"
	WalletV3R2     WalletVersion = "v3r2"
	WalletV4R1     WalletVersion = "v4r1"
	WalletV4R2     WalletVersion = "v4r2"
	WalletHighload WalletVersion = "highload"
)

// WalletConfig represents wallet configuration
type WalletConfig struct {
	Version     WalletVersion `json:"version"`
	WorkchainID int8          `json:"workchain_id"`
	Subwallet   uint32        `json:"subwallet"`
}

// EstimateResult represents fee estimation result
type EstimateResult struct {
	GasFee     *big.Int `json:"gas_fee"`
	ForwardFee *big.Int `json:"forward_fee"`
	StorageFee *big.Int `json:"storage_fee"`
	TotalFee   *big.Int `json:"total_fee"`
}

// PoolInfo represents general pool information
type PoolInfo struct {
	Address     *address.Address `json:"address"`
	DEX         string           `json:"dex"`
	Token0      *JettonContent   `json:"token0"`
	Token1      *JettonContent   `json:"token1"`
	Reserve0    *big.Int         `json:"reserve0"`
	Reserve1    *big.Int         `json:"reserve1"`
	TotalSupply *big.Int         `json:"total_supply"`
	Fee         int              `json:"fee"`
	TVL         decimal.Decimal  `json:"tvl_usd"`
}
