package common

import (
	"context"
	"math/big"

	"github.com/shopspring/decimal"
)

// BlockchainClient defines the interface for blockchain clients
type BlockchainClient interface {
	// GetBalance returns the native token balance for an address
	GetBalance(ctx context.Context, address string) (*big.Int, error)

	// GetTokenBalance returns the token balance for a wallet
	GetTokenBalance(ctx context.Context, token, wallet string) (*big.Int, error)

	// GetAccountState returns the account state
	GetAccountState(ctx context.Context, address string) (*AccountState, error)

	// SendTransaction sends a transaction and returns the hash
	SendTransaction(ctx context.Context, tx interface{}) (string, error)

	// GetTransactionStatus returns the status of a transaction
	GetTransactionStatus(ctx context.Context, txHash string) (*TxStatusResult, error)

	// GetGasPrice returns current gas prices
	GetGasPrice(ctx context.Context) (*GasPrice, error)

	// GetBlockHeight returns the current block height
	GetBlockHeight(ctx context.Context) (uint64, error)

	// IsHealthy returns true if the client is healthy
	IsHealthy() bool

	// Close closes the client connection
	Close() error
}

// TxStatusResult represents detailed transaction status
type TxStatusResult struct {
	Hash        string   `json:"hash"`
	Status      TxStatus `json:"status"`
	BlockNumber uint64   `json:"block_number,omitempty"`
	GasUsed     uint64   `json:"gas_used,omitempty"`
	Error       string   `json:"error,omitempty"`
}

// DEXClient defines the interface for DEX clients
type DEXClient interface {
	// GetName returns the DEX name
	GetName() string

	// GetType returns the DEX type
	GetType() DEXType

	// GetPoolAddress returns the pool address for a token pair
	GetPoolAddress(ctx context.Context, token0, token1 string) (string, error)

	// GetReserves returns the reserves for a pool
	GetReserves(ctx context.Context, poolAddress string) (*Reserves, error)

	// GetPrice returns the price of tokenIn in terms of tokenOut
	GetPrice(ctx context.Context, tokenIn, tokenOut string, amountIn *big.Int) (*big.Int, error)

	// EstimateSwap estimates the result of a swap
	EstimateSwap(ctx context.Context, params *SwapParams) (*SwapEstimate, error)

	// BuildSwapTx builds a swap transaction
	BuildSwapTx(ctx context.Context, params *SwapParams) (interface{}, error)

	// GetFee returns the DEX fee in basis points
	GetFee() int
}

// WalletManager defines the interface for wallet management
type WalletManager interface {
	// GetAddress returns the wallet address for a chain
	GetAddress(chain ChainType) (string, error)

	// Sign signs data with the wallet's private key
	Sign(chain ChainType, data []byte) ([]byte, error)

	// GetBalance returns all balances for a chain
	GetBalances(ctx context.Context, chain ChainType) (map[string]*Balance, error)

	// GetBalance returns the balance of a specific token
	GetBalance(ctx context.Context, chain ChainType, token string) (*Balance, error)

	// IsLoaded returns true if the wallet is loaded
	IsLoaded(chain ChainType) bool
}

// PriceOracle defines the interface for price oracles
type PriceOracle interface {
	// GetPrice returns the USD price of a token
	GetPrice(ctx context.Context, chain ChainType, token string) (decimal.Decimal, error)

	// GetPrices returns USD prices for multiple tokens
	GetPrices(ctx context.Context, chain ChainType, tokens []string) (map[string]decimal.Decimal, error)

	// Subscribe subscribes to price updates
	Subscribe(ctx context.Context, chain ChainType, tokens []string) (<-chan *Price, error)
}

// Scanner defines the interface for blockchain scanners
type Scanner interface {
	// Start starts the scanner
	Start(ctx context.Context) error

	// Stop stops the scanner
	Stop() error

	// GetUpdates returns the channel for price updates
	GetUpdates() <-chan *PriceUpdate

	// IsRunning returns true if the scanner is running
	IsRunning() bool
}

// TransactionExecutor defines the interface for transaction execution
type TransactionExecutor interface {
	// Execute executes a swap
	Execute(ctx context.Context, params *SwapParams) (*SwapResult, error)

	// Simulate simulates a swap without executing
	Simulate(ctx context.Context, params *SwapParams) (*SwapEstimate, error)

	// GetPendingTransactions returns pending transactions
	GetPendingTransactions() []*Transaction
}

// ConnectionPool defines the interface for connection pools
type ConnectionPool interface {
	// GetConnection returns a healthy connection
	GetConnection() (interface{}, error)

	// GetFastest returns the connection with lowest latency
	GetFastest() (interface{}, error)

	// GetHealthy returns all healthy connections
	GetHealthy() []interface{}

	// AddConnection adds a new connection to the pool
	AddConnection(conn interface{}) error

	// RemoveConnection removes a connection from the pool
	RemoveConnection(conn interface{}) error

	// HealthCheck performs health check on all connections
	HealthCheck(ctx context.Context) error

	// Close closes all connections
	Close() error
}

// NonceManager defines the interface for nonce management
type NonceManager interface {
	// GetNext returns the next nonce for an address
	GetNext(chain ChainType, address string) (uint64, error)

	// Confirm confirms that a nonce was used successfully
	Confirm(chain ChainType, address string, nonce uint64)

	// Release releases a nonce back to the pool (for failed transactions)
	Release(chain ChainType, address string, nonce uint64)

	// Reset resets the nonce tracker for an address
	Reset(chain ChainType, address string) error

	// SyncWithChain synchronizes nonces with the blockchain
	SyncWithChain(ctx context.Context, chain ChainType, address string) error
}

// EventSubscriber defines the interface for event subscription
type EventSubscriber interface {
	// Subscribe subscribes to events
	Subscribe(ctx context.Context, filter interface{}) (<-chan interface{}, error)

	// Unsubscribe unsubscribes from events
	Unsubscribe() error

	// IsSubscribed returns true if currently subscribed
	IsSubscribed() bool
}

// TransactionMonitor defines the interface for transaction monitoring
type TransactionMonitor interface {
	// Track starts tracking a transaction
	Track(chain ChainType, txHash string) (<-chan *TxStatusResult, error)

	// GetStatus returns the current status of a transaction
	GetStatus(chain ChainType, txHash string) (*TxStatusResult, error)

	// StopTracking stops tracking a transaction
	StopTracking(chain ChainType, txHash string)
}

// GasOracle defines the interface for gas price oracles
type GasOracle interface {
	// GetGasPrice returns current gas prices
	GetGasPrice(ctx context.Context, chain ChainType) (*GasPrice, error)

	// EstimateGasCost estimates gas cost for a transaction type
	EstimateGasCost(ctx context.Context, chain ChainType, txType string) (*big.Int, error)

	// Subscribe subscribes to gas price updates
	Subscribe(ctx context.Context, chain ChainType) (<-chan *GasPrice, error)
}

// TokenList defines the interface for token lists
type TokenList interface {
	// GetToken returns token info by address
	GetToken(chain ChainType, address string) (*Token, error)

	// GetTokenBySymbol returns token info by symbol
	GetTokenBySymbol(chain ChainType, symbol string) (*Token, error)

	// GetAllTokens returns all tokens for a chain
	GetAllTokens(chain ChainType) ([]*Token, error)

	// IsWhitelisted returns true if the token is whitelisted
	IsWhitelisted(chain ChainType, address string) bool

	// AddToken adds a token to the list
	AddToken(token *Token) error
}
