package wallet

import (
	"crypto/ecdsa"
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
	"github.com/xssnick/tonutils-go/address"
)

// ChainType represents the blockchain type
type ChainType string

const (
	ChainTypeTON      ChainType = "ton"
	ChainTypeBSC      ChainType = "bsc"
	ChainTypeArbitrum ChainType = "arbitrum"
	ChainTypeBase     ChainType = "base"
)

// WalletType represents the wallet type
type WalletType string

const (
	WalletTypeEVM WalletType = "evm"
	WalletTypeTON WalletType = "ton"
)

// WalletInfo contains wallet information
type WalletInfo struct {
	Chain       ChainType  `json:"chain"`
	Type        WalletType `json:"type"`
	Address     string     `json:"address"`
	IsEncrypted bool       `json:"is_encrypted"`
	CreatedAt   time.Time  `json:"created_at"`
}

// Balance represents a token balance (USD values as decimal.Decimal)
type Balance struct {
	Chain     ChainType       `json:"chain"`
	Token     string          `json:"token"`
	Symbol    string          `json:"symbol"`
	Decimals  int             `json:"decimals"`
	Balance   *big.Int        `json:"balance"`
	ValueUSD  decimal.Decimal `json:"value_usd"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// GasInfo represents gas information for a chain (USD/gwei values as decimal.Decimal)
type GasInfo struct {
	Chain        ChainType       `json:"chain"`
	GasPrice     *big.Int        `json:"gas_price"`
	GasPriceGwei decimal.Decimal `json:"gas_price_gwei"`
	BaseFee      *big.Int        `json:"base_fee,omitempty"`
	PriorityFee  *big.Int        `json:"priority_fee,omitempty"`
	GasLimit     uint64          `json:"gas_limit"`
	EstimatedUSD decimal.Decimal `json:"estimated_usd"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

// KeystoreEntry represents an encrypted key entry
type KeystoreEntry struct {
	Chain          ChainType `json:"chain"`
	Address        string    `json:"address"`
	EncryptedKey   []byte    `json:"encrypted_key"`
	Salt           []byte    `json:"salt"`
	Nonce          []byte    `json:"nonce"`
	KeyDerivation  string    `json:"key_derivation"`  // argon2id
	EncryptionAlgo string    `json:"encryption_algo"` // aes-256-gcm
	CreatedAt      time.Time `json:"created_at"`
}

// EVMWallet represents an EVM wallet
type EVMWallet struct {
	chain      ChainType
	address    common.Address
	privateKey *ecdsa.PrivateKey
	mu         sync.RWMutex
}

// TONWallet represents a TON wallet
type TONWallet struct {
	chain      ChainType
	address    *address.Address
	privateKey []byte // ed25519 private key
	mu         sync.RWMutex
}

// TransferParams represents parameters for a token transfer
type TransferParams struct {
	Chain          ChainType
	Token          string   // token address or "native" for native token
	To             string   // recipient address
	Amount         *big.Int // amount in smallest units
	GasLimit       uint64   // optional, 0 for auto
	GasPrice       *big.Int // optional, nil for auto
	MaxFeePerGas   *big.Int // for EIP-1559
	MaxPriorityFee *big.Int // for EIP-1559
}

// TransferResult represents the result of a transfer
type TransferResult struct {
	Chain     ChainType `json:"chain"`
	TxHash    string    `json:"tx_hash"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	Token     string    `json:"token"`
	Amount    *big.Int  `json:"amount"`
	GasUsed   uint64    `json:"gas_used"`
	GasCost   *big.Int  `json:"gas_cost"`
	Status    TxStatus  `json:"status"`
	Error     string    `json:"error,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// TxStatus represents transaction status
type TxStatus string

const (
	TxStatusPending   TxStatus = "pending"
	TxStatusConfirmed TxStatus = "confirmed"
	TxStatusFailed    TxStatus = "failed"
)

// BalanceUpdate represents a balance update event
type BalanceUpdate struct {
	Chain      ChainType
	Token      string
	OldBalance *big.Int
	NewBalance *big.Int
	Reason     string
	Timestamp  time.Time
}

// GasUpdate represents a gas price update event
type GasUpdate struct {
	Chain     ChainType
	OldPrice  *big.Int
	NewPrice  *big.Int
	Timestamp time.Time
}

// WalletStats contains wallet statistics (USD values as decimal.Decimal)
type WalletStats struct {
	TotalBalanceUSD   decimal.Decimal               `json:"total_balance_usd"`
	BalancesByChain   map[ChainType]decimal.Decimal `json:"balances_by_chain"`
	TotalTransactions int64                         `json:"total_transactions"`
	SuccessfulTxs     int64                         `json:"successful_txs"`
	FailedTxs         int64                         `json:"failed_txs"`
	TotalGasSpentUSD  decimal.Decimal               `json:"total_gas_spent_usd"`
	LastActivityAt    time.Time                     `json:"last_activity_at"`
}

// ManagerConfig contains wallet manager configuration
type ManagerConfig struct {
	EncryptionKey         []byte
	KeystorePath          string
	BalanceUpdateInterval time.Duration
	GasUpdateInterval     time.Duration
	EnableAutoGas         bool
	MaxGasPriceGwei       decimal.Decimal
}
