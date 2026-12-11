package evm

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	"neuroarb/internal/config"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
	"neuroarb/pkg/utils"
)

var (
	ErrInvalidAddress    = errors.New("invalid address")
	ErrTransactionFailed = errors.New("transaction failed")
	ErrInsufficientFunds = errors.New("insufficient funds")
	ErrNonceTooLow       = errors.New("nonce too low")
)

// EVMClient is the main client for EVM blockchain operations
type EVMClient struct {
	pool         *RPCPool
	chainID      *big.Int
	chainName    string
	wallet       *Wallet
	nonceManager *NonceManager

	// Dedicated sequencer client for direct TX submission (bypasses load balancers)
	sequencerClient *ethclient.Client
	sequencerURL    string
}

// NewEVMClient creates a new EVM client
func NewEVMClient(cfg *config.EVMChainConfig, chainName string) (*EVMClient, error) {
	// Include ws_primary in backup list so it gets added to the RPC pool
	backups := cfg.RPC.Backup
	if cfg.RPC.WSPrimary != "" {
		backups = append([]string{cfg.RPC.WSPrimary}, backups...)
	}
	pool, err := NewRPCPoolWithIPC(cfg.ChainID, chainName, cfg.RPC.Primary, backups, cfg.RPC.IPC)
	if err != nil {
		return nil, fmt.Errorf("failed to create RPC pool: %w", err)
	}

	client := &EVMClient{
		pool:      pool,
		chainID:   big.NewInt(cfg.ChainID),
		chainName: chainName,
	}

	// Connect to dedicated sequencer endpoint if configured (Arbitrum direct TX submission)
	if cfg.RPC.SequencerURL != "" {
		if seqErr := client.connectSequencer(cfg.RPC.SequencerURL); seqErr != nil {
			logger.Warn("Failed to connect to sequencer, will use regular RPC for TX",
				logger.String("chain", chainName),
				logger.String("sequencer", cfg.RPC.SequencerURL),
				logger.Err(seqErr),
			)
		}
	}

	logger.Info("EVM client initialized",
		logger.String("chain", chainName),
		logger.Int64("chain_id", cfg.ChainID),
		logger.Bool("sequencer_direct", client.sequencerClient != nil),
	)

	return client, nil
}

// NewEVMClientFromProvider creates a new EVM client using ProviderManager URLs.
// chainID is fetched from chain_registry, URLs come from ProviderManager.
func NewEVMClientFromProvider(chainName string, chainID int64, primaryHTTP, primaryWS string, backupHTTPs []string) (*EVMClient, error) {
	pool, err := NewRPCPoolFromProvider(chainID, chainName, primaryHTTP, primaryWS, backupHTTPs)
	if err != nil {
		return nil, fmt.Errorf("create provider RPC pool for %s: %w", chainName, err)
	}

	client := &EVMClient{
		pool:      pool,
		chainID:   big.NewInt(chainID),
		chainName: chainName,
	}

	logger.Info("EVM client initialized from provider",
		logger.String("chain", chainName),
		logger.Int64("chain_id", chainID),
	)

	return client, nil
}

// connectSequencer establishes a dedicated connection to the chain sequencer.
// The sequencer endpoint accepts transactions directly, bypassing load balancers,
// which gives the lowest possible latency for TX submission.
func (c *EVMClient) connectSequencer(url string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	seqClient, err := ethclient.DialContext(ctx, url)
	if err != nil {
		return fmt.Errorf("dial sequencer: %w", err)
	}

	// Verify chain ID matches
	seqChainID, err := seqClient.ChainID(ctx)
	if err != nil {
		seqClient.Close()
		return fmt.Errorf("sequencer chain ID check: %w", err)
	}

	if seqChainID.Cmp(c.chainID) != 0 {
		seqClient.Close()
		return fmt.Errorf("sequencer chain ID mismatch: got %s, want %s", seqChainID, c.chainID)
	}

	c.sequencerClient = seqClient
	c.sequencerURL = url
	logger.Info("Sequencer direct connection established",
		logger.String("chain", c.chainName),
		logger.String("url", maskURL(url)),
	)
	return nil
}

// SetSequencerURL connects to a sequencer endpoint at runtime.
func (c *EVMClient) SetSequencerURL(url string) error {
	return c.connectSequencer(url)
}

// HasSequencer returns true if a direct sequencer connection is available.
func (c *EVMClient) HasSequencer() bool {
	return c.sequencerClient != nil
}

// HasLocalNode returns true if the RPC pool has an IPC or localhost connection.
func (c *EVMClient) HasLocalNode() bool {
	return c.pool.HasLocalNode()
}

// SendTransactionViaEndpoint sends a signed transaction via a specific RPC endpoint.
// Used for private/MEV-protected RPCs (e.g., Flashbots Protect).
// The endpoint connection is created and closed within this call.
func (c *EVMClient) SendTransactionViaEndpoint(ctx context.Context, tx *types.Transaction, endpoint string) (common.Hash, error) {
	if err := txgate.Check(); err != nil {
		return common.Hash{}, err
	}

	dialCtx, dialCancel := context.WithTimeout(ctx, 5*time.Second)
	defer dialCancel()

	privClient, err := ethclient.DialContext(dialCtx, endpoint)
	if err != nil {
		return common.Hash{}, fmt.Errorf("dial private RPC %s: %w", maskURL(endpoint), err)
	}
	defer privClient.Close()

	if err := txgate.Check(); err != nil {
		return common.Hash{}, err
	}
	if sendErr := privClient.SendTransaction(ctx, tx); sendErr != nil {
		return common.Hash{}, fmt.Errorf("send via private RPC %s: %w", maskURL(endpoint), sendErr)
	}

	logger.Info("Transaction sent via private RPC",
		logger.String("chain", c.chainName),
		logger.String("hash", tx.Hash().Hex()),
		logger.String("endpoint", maskURL(endpoint)),
	)

	return tx.Hash(), nil
}

// GetPool returns the RPC pool
func (c *EVMClient) GetPool() *RPCPool {
	return c.pool
}

// ReconnectWebSocket forces reconnection of any broken WebSocket connections in the pool.
func (c *EVMClient) ReconnectWebSocket() {
	c.pool.ReconnectWebSocket()
}

// GetClient returns an ethclient
func (c *EVMClient) GetClient() (*ethclient.Client, error) {
	return c.pool.GetClient()
}

// GetChainID returns the chain ID
func (c *EVMClient) GetChainID() *big.Int {
	return c.chainID
}

// GetChainName returns the chain name
func (c *EVMClient) GetChainName() string {
	return c.chainName
}

// SetWallet sets the wallet for the client
func (c *EVMClient) SetWallet(wallet *Wallet) {
	c.wallet = wallet
}

// GetWallet returns the wallet
func (c *EVMClient) GetWallet() *Wallet {
	return c.wallet
}

// SetNonceManager sets the nonce manager
func (c *EVMClient) SetNonceManager(nm *NonceManager) {
	c.nonceManager = nm
}

// GetBalance returns the native token balance for an address
func (c *EVMClient) GetBalance(ctx context.Context, address common.Address) (*big.Int, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.chainName, "get_balance", time.Since(start))
	}()

	client, err := c.pool.GetClient()
	if err != nil {
		return nil, err
	}

	balance, err := client.BalanceAt(ctx, address, nil)
	if err != nil {
		metrics.Get().RecordRPCError(c.chainName, "get_balance", "rpc_error")
		return nil, err
	}

	return balance, nil
}

// GetTokenBalance returns the ERC20 token balance for a wallet
func (c *EVMClient) GetTokenBalance(ctx context.Context, token, wallet common.Address) (*big.Int, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.chainName, "get_token_balance", time.Since(start))
	}()

	client, err := c.pool.GetClient()
	if err != nil {
		return nil, err
	}

	// ERC20 balanceOf(address) = 0x70a08231
	data := append(
		common.Hex2Bytes("70a08231"),
		common.LeftPadBytes(wallet.Bytes(), 32)...,
	)

	msg := ethereum.CallMsg{
		To:   &token,
		Data: data,
	}

	result, err := client.CallContract(ctx, msg, nil)
	if err != nil {
		metrics.Get().RecordRPCError(c.chainName, "get_token_balance", "call_error")
		return nil, err
	}

	if len(result) == 0 {
		return big.NewInt(0), nil
	}

	return new(big.Int).SetBytes(result), nil
}

// GetTokenName returns the name of an ERC20 token
func (c *EVMClient) GetTokenName(ctx context.Context, token string) (string, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return "", err
	}

	tokenAddr := common.HexToAddress(token)

	// ERC20 name() = 0x06fdde03
	data := common.Hex2Bytes("06fdde03")

	msg := ethereum.CallMsg{
		To:   &tokenAddr,
		Data: data,
	}

	result, err := client.CallContract(ctx, msg, nil)
	if err != nil {
		return "", err
	}

	if len(result) < 64 {
		return "", nil
	}

	// Decode string from ABI encoding
	return decodeABIString(result), nil
}

// GetTokenSymbol returns the symbol of an ERC20 token
func (c *EVMClient) GetTokenSymbol(ctx context.Context, token string) (string, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return "", err
	}

	tokenAddr := common.HexToAddress(token)

	// ERC20 symbol() = 0x95d89b41
	data := common.Hex2Bytes("95d89b41")

	msg := ethereum.CallMsg{
		To:   &tokenAddr,
		Data: data,
	}

	result, err := client.CallContract(ctx, msg, nil)
	if err != nil {
		return "", err
	}

	if len(result) < 64 {
		return "", nil
	}

	return decodeABIString(result), nil
}

// GetTokenDecimals returns the decimals of an ERC20 token
func (c *EVMClient) GetTokenDecimals(ctx context.Context, token string) (uint8, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return 0, err
	}

	tokenAddr := common.HexToAddress(token)

	// ERC20 decimals() = 0x313ce567
	data := common.Hex2Bytes("313ce567")

	msg := ethereum.CallMsg{
		To:   &tokenAddr,
		Data: data,
	}

	result, err := client.CallContract(ctx, msg, nil)
	if err != nil {
		return 0, err
	}

	if len(result) == 0 {
		return 18, nil // Default to 18 decimals
	}

	// Decimals is returned as uint8 in a 32-byte slot
	decimals := new(big.Int).SetBytes(result)
	return uint8(decimals.Uint64()), nil
}

// decodeABIString decodes an ABI-encoded string
func decodeABIString(data []byte) string {
	if len(data) < 64 {
		return ""
	}

	// First 32 bytes is offset, second 32 bytes is length
	offset := new(big.Int).SetBytes(data[:32]).Uint64()
	if offset >= uint64(len(data)) {
		// Try direct encoding (some tokens don't follow ABI)
		return string(trimNullBytes(data))
	}

	if offset+32 > uint64(len(data)) {
		return ""
	}

	length := new(big.Int).SetBytes(data[offset : offset+32]).Uint64()
	if offset+32+length > uint64(len(data)) {
		length = uint64(len(data)) - offset - 32
	}

	return string(trimNullBytes(data[offset+32 : offset+32+length]))
}

// trimNullBytes removes trailing null bytes from a byte slice
func trimNullBytes(data []byte) []byte {
	for i := len(data) - 1; i >= 0; i-- {
		if data[i] != 0 {
			return data[:i+1]
		}
	}
	return nil
}

// GetAccountState returns the account state
func (c *EVMClient) GetAccountState(ctx context.Context, address common.Address) (*AccountState, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, err
	}

	balance, err := client.BalanceAt(ctx, address, nil)
	if err != nil {
		return nil, err
	}

	nonce, err := client.PendingNonceAt(ctx, address)
	if err != nil {
		return nil, err
	}

	code, err := client.CodeAt(ctx, address, nil)
	if err != nil {
		return nil, err
	}

	return &AccountState{
		Address: address,
		Balance: balance,
		Nonce:   nonce,
		Code:    code,
	}, nil
}

// SendTransaction sends a signed transaction.
// If a direct sequencer connection is available, TX goes there first (lowest latency).
// Falls back to regular RPC pool if sequencer fails or is not configured.
func (c *EVMClient) SendTransaction(ctx context.Context, tx *types.Transaction) (common.Hash, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.chainName, "send_transaction", time.Since(start))
	}()

	if err := txgate.Check(); err != nil {
		return common.Hash{}, err
	}

	// Try sequencer first (direct, no load balancer, lowest latency)
	if c.sequencerClient != nil {
		seqErr := c.sequencerClient.SendTransaction(ctx, tx)
		if seqErr == nil {
			logger.Info("Transaction sent via sequencer",
				logger.String("chain", c.chainName),
				logger.String("hash", tx.Hash().Hex()),
				logger.String("latency", time.Since(start).String()),
			)
			return tx.Hash(), nil
		}
		// Sequencer failed — fall back to regular RPC pool
		logger.Warn("Sequencer TX failed, falling back to RPC pool",
			logger.String("chain", c.chainName),
			logger.Err(seqErr),
		)
	}

	// Fallback: regular RPC pool with retry
	client, err := c.pool.GetClient()
	if err != nil {
		return common.Hash{}, err
	}

	err = utils.RetryWithBackoff(ctx, 3, 500*time.Millisecond, func(ctx context.Context) error {
		if err := txgate.Check(); err != nil {
			return err
		}
		return client.SendTransaction(ctx, tx)
	})

	if err != nil {
		metrics.Get().RecordRPCError(c.chainName, "send_transaction", "send_error")
		return common.Hash{}, fmt.Errorf("%w: %s", ErrTransactionFailed, err.Error())
	}

	logger.Info("Transaction sent via RPC pool",
		logger.String("chain", c.chainName),
		logger.String("hash", tx.Hash().Hex()),
	)

	return tx.Hash(), nil
}

// SendTransactionDirect sends a signed transaction once through the RPC pool,
// without sequencer routing or retries.
func (c *EVMClient) SendTransactionDirect(ctx context.Context, tx *types.Transaction) error {
	client, err := c.pool.GetClient()
	if err != nil {
		return err
	}
	if err := txgate.Check(); err != nil {
		return err
	}
	return client.SendTransaction(ctx, tx)
}

// SendTransactionSync sends a signed transaction using eth_sendRawTransactionSync (Base Flashblocks).
// This method blocks until the transaction is preconfirmed (~200ms) and returns the receipt immediately.
// Falls back to standard SendTransaction + polling if the RPC doesn't support this method.
func (c *EVMClient) SendTransactionSync(ctx context.Context, tx *types.Transaction) (common.Hash, *types.Receipt, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.chainName, "send_transaction_sync", time.Since(start))
	}()

	// Encode signed tx to raw bytes
	rawTx, err := tx.MarshalBinary()
	if err != nil {
		return common.Hash{}, nil, fmt.Errorf("marshal tx: %w", err)
	}

	rawHex := "0x" + fmt.Sprintf("%x", rawTx)

	// Try eth_sendRawTransactionSync (Base-specific, returns receipt immediately)
	client, rpcErr := c.pool.GetClient()
	if rpcErr != nil {
		return common.Hash{}, nil, fmt.Errorf("get client: %w", rpcErr)
	}

	if err := txgate.Check(); err != nil {
		return common.Hash{}, nil, err
	}

	var receiptResult map[string]interface{}
	callErr := client.Client().CallContext(ctx, &receiptResult, "eth_sendRawTransactionSync", rawHex)

	if callErr != nil {
		// Fallback: method not supported → use standard send + wait
		logger.Debug("eth_sendRawTransactionSync not supported, falling back to standard send",
			logger.String("chain", c.chainName),
			logger.Err(callErr),
		)
		hash, sendErr := c.SendTransaction(ctx, tx)
		if sendErr != nil {
			return common.Hash{}, nil, sendErr
		}
		receipt, waitErr := c.WaitForReceipt(ctx, hash, 10*time.Second)
		if waitErr != nil {
			return hash, nil, waitErr
		}
		return hash, receipt, nil
	}

	txHash := tx.Hash()
	logger.Info("Transaction preconfirmed via eth_sendRawTransactionSync",
		logger.String("chain", c.chainName),
		logger.String("hash", txHash.Hex()),
		logger.String("latency", time.Since(start).String()),
	)

	// Parse the receipt from the sync response
	receipt, parseErr := c.WaitForReceipt(ctx, txHash, 5*time.Second)
	if parseErr != nil {
		// TX was preconfirmed but we can't parse the receipt — still a success
		logger.Warn("Preconfirmed but receipt parse failed, polling for receipt",
			logger.String("hash", txHash.Hex()),
			logger.Err(parseErr),
		)
		return txHash, nil, nil
	}

	return txHash, receipt, nil
}

// WaitForReceipt waits for a transaction receipt
func (c *EVMClient) WaitForReceipt(ctx context.Context, txHash common.Hash, timeout time.Duration) (*types.Receipt, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, err
	}

	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			receipt, err := client.TransactionReceipt(ctx, txHash)
			if err != nil {
				if err.Error() == "not found" {
					continue
				}
				return nil, err
			}
			return receipt, nil
		}
	}

	return nil, errors.New("transaction receipt timeout")
}

// SubscribeToLogs subscribes to contract events
func (c *EVMClient) SubscribeToLogs(ctx context.Context, filter ethereum.FilterQuery, ch chan<- types.Log) (ethereum.Subscription, error) {
	client, err := c.pool.GetWebSocketClient()
	if err != nil {
		return nil, err
	}

	sub, err := client.SubscribeFilterLogs(ctx, filter, ch)
	if err != nil {
		return nil, fmt.Errorf("failed to subscribe to logs: %w", err)
	}

	return sub, nil
}

// EstimateGas estimates gas for a transaction
func (c *EVMClient) EstimateGas(ctx context.Context, msg ethereum.CallMsg) (uint64, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return 0, err
	}

	gas, err := client.EstimateGas(ctx, msg)
	if err != nil {
		return 0, err
	}

	// Add 20% buffer
	return gas * 120 / 100, nil
}

// GetGasPrice returns the current gas price
func (c *EVMClient) GetGasPrice(ctx context.Context) (*big.Int, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, err
	}

	return client.SuggestGasPrice(ctx)
}

// GetGasTipCap returns the suggested gas tip cap for EIP-1559
func (c *EVMClient) GetGasTipCap(ctx context.Context) (*big.Int, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, err
	}

	return client.SuggestGasTipCap(ctx)
}

// GetBaseFee returns the base fee from the latest block
func (c *EVMClient) GetBaseFee(ctx context.Context) (*big.Int, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, err
	}

	header, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, err
	}

	if header.BaseFee == nil {
		return nil, errors.New("chain does not support EIP-1559")
	}

	return header.BaseFee, nil
}

// GetGasPrices returns low, average, and high gas prices
func (c *EVMClient) GetGasPrices(ctx context.Context) (*GasPrice, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, err
	}

	suggested, err := client.SuggestGasPrice(ctx)
	if err != nil {
		return nil, err
	}

	// Calculate low, average, high
	low := new(big.Int).Mul(suggested, big.NewInt(80))
	low = low.Div(low, big.NewInt(100))

	high := new(big.Int).Mul(suggested, big.NewInt(120))
	high = high.Div(high, big.NewInt(100))

	gasPrice := &GasPrice{
		Low:       low,
		Average:   suggested,
		High:      high,
		Timestamp: time.Now(),
	}

	// Try to get base fee
	header, err := client.HeaderByNumber(ctx, nil)
	if err == nil && header.BaseFee != nil {
		gasPrice.BaseFee = header.BaseFee
	}

	return gasPrice, nil
}

// GetBlockNumber returns the current block number
func (c *EVMClient) GetBlockNumber(ctx context.Context) (uint64, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return 0, err
	}

	return client.BlockNumber(ctx)
}

// GetBlock returns a block by number
func (c *EVMClient) GetBlock(ctx context.Context, number *big.Int) (*types.Block, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, err
	}

	return client.BlockByNumber(ctx, number)
}

// CallContract executes a contract call against the latest confirmed block.
func (c *EVMClient) CallContract(ctx context.Context, msg ethereum.CallMsg) ([]byte, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, err
	}

	return client.CallContract(ctx, msg, nil)
}

// CallContractAtBlock executes a contract call against a specific block number.
// If blockNumber is nil, behaves like CallContract (uses "latest").
func (c *EVMClient) CallContractAtBlock(ctx context.Context, msg ethereum.CallMsg, blockNumber *big.Int) ([]byte, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, err
	}

	return client.CallContract(ctx, msg, blockNumber)
}

// CallContractPending executes a contract call against the pending (flashblock) state.
// Always goes through the PRIMARY RPC (local node) for minimum latency and freshest state.
// On Base with Flashblocks, "pending" returns state as of the latest 200ms sub-block.
// Falls back to "latest" if pending is not supported.
func (c *EVMClient) CallContractPending(ctx context.Context, msg ethereum.CallMsg) ([]byte, error) {
	client, err := c.pool.GetPrimaryClient()
	if err != nil {
		// Fallback to any healthy client
		client, err = c.pool.GetClient()
		if err != nil {
			return nil, err
		}
	}

	result, err := client.CallContract(ctx, msg, big.NewInt(-1)) // -1 = pending
	if err != nil {
		// Some nodes don't support pending — fallback to latest
		if strings.Contains(err.Error(), "pending") || strings.Contains(err.Error(), "unsupported") {
			return client.CallContract(ctx, msg, nil)
		}
		return nil, err
	}

	return result, nil
}

// EstimateGasPending estimates gas using the pending block state (local node).
// Returns more accurate gas estimates on Flashblocks nodes.
func (c *EVMClient) EstimateGasPending(ctx context.Context, msg ethereum.CallMsg) (uint64, error) {
	client, err := c.pool.GetPrimaryClient()
	if err != nil {
		client, err = c.pool.GetClient()
		if err != nil {
			return 0, err
		}
	}

	return client.EstimateGas(ctx, msg)
}

// GetLogs fetches logs matching a filter
func (c *EVMClient) GetLogs(ctx context.Context, filter ethereum.FilterQuery) ([]types.Log, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, err
	}

	return client.FilterLogs(ctx, filter)
}

// GetPendingNonce returns the pending nonce for an address
func (c *EVMClient) GetPendingNonce(ctx context.Context, address common.Address) (uint64, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return 0, err
	}

	return client.PendingNonceAt(ctx, address)
}

// GetAllowance returns the ERC20 allowance for owner to spend tokens
func (c *EVMClient) GetAllowance(ctx context.Context, token string, owner common.Address, spender string) (*big.Int, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, err
	}

	tokenAddr := common.HexToAddress(token)
	spenderAddr := common.HexToAddress(spender)

	// allowance(address owner, address spender) = 0xdd62ed3e
	data := append(
		common.Hex2Bytes("dd62ed3e"),
		common.LeftPadBytes(owner.Bytes(), 32)...,
	)
	data = append(data, common.LeftPadBytes(spenderAddr.Bytes(), 32)...)

	msg := ethereum.CallMsg{
		To:   &tokenAddr,
		Data: data,
	}

	result, err := client.CallContract(ctx, msg, nil)
	if err != nil {
		return nil, err
	}

	if len(result) == 0 {
		return big.NewInt(0), nil
	}

	return new(big.Int).SetBytes(result), nil
}

// GetTransactionReceipt returns the receipt for a transaction hash
func (c *EVMClient) GetTransactionReceipt(ctx context.Context, txHash string) (*types.Receipt, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, err
	}

	hash := common.HexToHash(txHash)
	return client.TransactionReceipt(ctx, hash)
}

// GetTransactionByHash returns a transaction by hash
func (c *EVMClient) GetTransactionByHash(ctx context.Context, hash common.Hash) (*types.Transaction, bool, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, false, err
	}

	return client.TransactionByHash(ctx, hash)
}

// IsHealthy returns true if the client has healthy connections
func (c *EVMClient) IsHealthy() bool {
	return len(c.pool.GetHealthy()) > 0
}

// GetRawClient returns the underlying ethclient for direct use
func (c *EVMClient) GetRawClient() *ethclient.Client {
	// Get a healthy client from the pool
	healthy := c.pool.GetHealthy()
	if len(healthy) == 0 {
		return nil
	}
	return healthy[0].Client
}

// Close closes the client and all connections
func (c *EVMClient) Close() error {
	return c.pool.Close()
}

// BuildTransaction builds an unsigned transaction
func (c *EVMClient) BuildTransaction(ctx context.Context, tx *Transaction) (*types.Transaction, error) {
	gasPrice, err := c.GetGasPrice(ctx)
	if err != nil {
		return nil, err
	}

	if tx.GasPrice == nil {
		tx.GasPrice = gasPrice
	}

	if tx.GasLimit == 0 {
		msg := ethereum.CallMsg{
			From:  c.wallet.Address(),
			To:    &tx.To,
			Value: tx.Value,
			Data:  tx.Data,
		}
		tx.GasLimit, err = c.EstimateGas(ctx, msg)
		if err != nil {
			return nil, err
		}
	}

	// Try EIP-1559 transaction if supported
	baseFee, err := c.GetBaseFee(ctx)
	if err == nil && baseFee != nil {
		gasTip, tipErr := c.GetGasTipCap(ctx)
		if tipErr != nil || gasTip == nil {
			logger.Debug("Failed to get gas tip cap, using default",
				logger.String("chain", c.chainName),
				logger.Err(tipErr),
			)
			gasTip = big.NewInt(1000000000) // 1 gwei default
		}

		gasFeeCap := new(big.Int).Add(baseFee, gasTip)
		gasFeeCap = new(big.Int).Mul(gasFeeCap, big.NewInt(2)) // 2x base fee

		return types.NewTx(&types.DynamicFeeTx{
			ChainID:   c.chainID,
			Nonce:     tx.Nonce,
			GasTipCap: gasTip,
			GasFeeCap: gasFeeCap,
			Gas:       tx.GasLimit,
			To:        &tx.To,
			Value:     tx.Value,
			Data:      tx.Data,
		}), nil
	}

	// Fall back to legacy transaction
	return types.NewTx(&types.LegacyTx{
		Nonce:    tx.Nonce,
		GasPrice: tx.GasPrice,
		Gas:      tx.GasLimit,
		To:       &tx.To,
		Value:    tx.Value,
		Data:     tx.Data,
	}), nil
}

// BatchCallContract executes multiple contract calls in a single RPC request using Multicall3.
// Calls are automatically split into batches of batchSize to avoid gas limits.
// Falls back gracefully: if a batch fails, those results are marked as failed (Success=false).
func (c *EVMClient) BatchCallContract(ctx context.Context, calls []Multicall3Call, batchSize int) ([]Multicall3Result, error) {
	return Multicall3Aggregate(ctx, c, calls, batchSize)
}
