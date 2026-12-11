package solana

import (
	"context"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	bin "github.com/gagliardetto/binary"
	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/token"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/ws"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

// SolanaClient is the main Solana blockchain client
type SolanaClient struct {
	pool          *RPCPool
	wallet        *Wallet
	subscriptions map[string]*AccountSubscription
	subsMu        sync.RWMutex
	ctx           context.Context
	cancel        context.CancelFunc
	closed        atomic.Bool
}

// AccountSubscription tracks a WebSocket subscription
type AccountSubscription struct {
	Pubkey   solana.PublicKey
	Sub      *ws.AccountSubscription
	Updates  chan *AccountUpdate
	cancel   context.CancelFunc
	closed   atomic.Bool
	wsClient *ws.Client // tracks which pooled WS connection this subscription uses
}

// NewSolanaClient creates a new Solana client
func NewSolanaClient(ctx context.Context, primaryHTTP, primaryWS string, backupURLs []string) (*SolanaClient, error) {
	pool, err := NewRPCPool(ctx, primaryHTTP, primaryWS, backupURLs)
	if err != nil {
		return nil, fmt.Errorf("failed to create RPC pool: %w", err)
	}

	clientCtx, cancel := context.WithCancel(ctx)

	client := &SolanaClient{
		pool:          pool,
		subscriptions: make(map[string]*AccountSubscription),
		ctx:           clientCtx,
		cancel:        cancel,
	}

	logger.Info("Solana client initialized")
	return client, nil
}

// SetWallet sets the wallet for the client
func (c *SolanaClient) SetWallet(wallet *Wallet) {
	c.wallet = wallet
}

// GetBalance returns the SOL balance in lamports
func (c *SolanaClient) GetBalance(ctx context.Context, pubkey solana.PublicKey) (uint64, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return 0, fmt.Errorf("get client: %w", err)
	}

	start := time.Now()
	balance, err := client.GetBalance(ctx, pubkey, rpc.CommitmentFinalized)
	latency := time.Since(start)

	metrics.Get().RecordRPCLatency("solana", "get_balance", latency)

	if err != nil {
		return 0, fmt.Errorf("get balance for %s: %w", pubkey, err)
	}

	return balance.Value, nil
}

// GetTokenBalance returns SPL token balance
func (c *SolanaClient) GetTokenBalance(ctx context.Context, tokenAccount solana.PublicKey) (*big.Int, uint8, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, 0, fmt.Errorf("get client: %w", err)
	}

	start := time.Now()
	result, err := client.GetTokenAccountBalance(ctx, tokenAccount, rpc.CommitmentFinalized)
	latency := time.Since(start)

	metrics.Get().RecordRPCLatency("solana", "get_token_balance", latency)

	if err != nil {
		return nil, 0, fmt.Errorf("get token balance for %s: %w", tokenAccount, err)
	}

	balance := new(big.Int)
	balance.SetString(result.Value.Amount, 10)

	return balance, result.Value.Decimals, nil
}

// GetAccountInfo returns account information
func (c *SolanaClient) GetAccountInfo(ctx context.Context, pubkey solana.PublicKey) (*rpc.Account, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, fmt.Errorf("get client: %w", err)
	}

	start := time.Now()
	result, err := client.GetAccountInfo(ctx, pubkey)
	latency := time.Since(start)

	metrics.Get().RecordRPCLatency("solana", "get_account_info", latency)

	if err != nil {
		return nil, fmt.Errorf("get account info for %s: %w", pubkey, err)
	}

	if result == nil || result.Value == nil {
		return nil, fmt.Errorf("account %s not found", pubkey)
	}

	return result.Value, nil
}

// GetMultipleAccounts returns multiple account information in a single call
func (c *SolanaClient) GetMultipleAccounts(ctx context.Context, pubkeys []solana.PublicKey) ([]*rpc.Account, error) {
	if len(pubkeys) == 0 {
		return nil, nil
	}

	client, err := c.pool.GetClient()
	if err != nil {
		return nil, fmt.Errorf("get client: %w", err)
	}

	start := time.Now()
	result, err := client.GetMultipleAccounts(ctx, pubkeys...)
	latency := time.Since(start)

	metrics.Get().RecordRPCLatency("solana", "get_multiple_accounts", latency)

	if err != nil {
		return nil, fmt.Errorf("get multiple accounts: %w", err)
	}

	return result.Value, nil
}

// GetSlot returns the current slot
func (c *SolanaClient) GetSlot(ctx context.Context) (uint64, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return 0, fmt.Errorf("get client: %w", err)
	}

	return client.GetSlot(ctx, rpc.CommitmentFinalized)
}

// SubscribeAccount subscribes to account changes via WebSocket
func (c *SolanaClient) SubscribeAccount(ctx context.Context, pubkey solana.PublicKey) (<-chan *AccountUpdate, error) {
	pubkeyStr := pubkey.String()

	c.subsMu.Lock()
	// Check if already subscribed
	if existing, ok := c.subscriptions[pubkeyStr]; ok {
		c.subsMu.Unlock()
		return existing.Updates, nil
	}
	c.subsMu.Unlock()

	// Get WebSocket client (increments subscription count in pool)
	wsClient, err := c.pool.GetWSClient()
	if err != nil {
		return nil, fmt.Errorf("get ws client: %w", err)
	}

	// Create subscription
	sub, err := wsClient.AccountSubscribe(pubkey, rpc.CommitmentConfirmed)
	if err != nil {
		// Release the WS subscription slot since AccountSubscribe failed
		c.pool.ReleaseWSSubscription(wsClient)
		return nil, fmt.Errorf("subscribe to account %s: %w", pubkey, err)
	}

	subCtx, cancel := context.WithCancel(ctx)
	updates := make(chan *AccountUpdate, AccountUpdateBufferSize)

	subscription := &AccountSubscription{
		Pubkey:   pubkey,
		Sub:      sub,
		Updates:  updates,
		cancel:   cancel,
		wsClient: wsClient,
	}

	c.subsMu.Lock()
	c.subscriptions[pubkeyStr] = subscription
	c.subsMu.Unlock()

	// Start goroutine to process updates
	go c.processAccountUpdates(subCtx, subscription)

	logger.Debug("Subscribed to account",
		logger.String("pubkey", pubkeyStr),
	)

	return updates, nil
}

// processAccountUpdates processes WebSocket account updates
func (c *SolanaClient) processAccountUpdates(ctx context.Context, sub *AccountSubscription) {
	defer func() {
		sub.closed.Store(true)
		close(sub.Updates)
		sub.Sub.Unsubscribe()

		// Release the WS subscription slot in the pool
		if sub.wsClient != nil {
			c.pool.ReleaseWSSubscription(sub.wsClient)
		}

		c.subsMu.Lock()
		delete(c.subscriptions, sub.Pubkey.String())
		c.subsMu.Unlock()

		logger.Debug("Account subscription closed",
			logger.String("pubkey", sub.Pubkey.String()),
		)
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.ctx.Done():
			return
		case result, ok := <-sub.Sub.Response():
			if !ok {
				// Channel closed, attempt reconnect
				if err := c.reconnectSubscription(sub); err != nil {
					logger.Error("Failed to reconnect subscription",
						logger.String("pubkey", sub.Pubkey.String()),
						logger.Err(err),
					)
					return
				}
				continue
			}

			update := &AccountUpdate{
				Pubkey:    sub.Pubkey,
				Data:      result.Value.Data.GetBinary(),
				Owner:     result.Value.Owner,
				Lamports:  result.Value.Lamports,
				Slot:      result.Context.Slot,
				Timestamp: time.Now(),
			}

			select {
			case sub.Updates <- update:
				metrics.Get().IncrementCounter("solana_account_updates", map[string]string{
					"pubkey": sub.Pubkey.String()[:8],
				})
			default:
				// Channel full, drop oldest
				select {
				case <-sub.Updates:
					sub.Updates <- update
				default:
				}
				logger.Warn("Account update channel full, dropped update",
					logger.String("pubkey", sub.Pubkey.String()),
				)
			}

		case err, ok := <-sub.Sub.Err():
			if !ok {
				return
			}
			logger.Error("Account subscription error",
				logger.String("pubkey", sub.Pubkey.String()),
				logger.Err(err),
			)

			// Attempt reconnect
			if reconnErr := c.reconnectSubscription(sub); reconnErr != nil {
				logger.Error("Failed to reconnect after error",
					logger.Err(reconnErr),
				)
				return
			}
		}
	}
}

// reconnectSubscription attempts to reconnect a subscription
func (c *SolanaClient) reconnectSubscription(sub *AccountSubscription) error {
	// First reconnect the WebSocket
	if err := c.pool.ReconnectWS(); err != nil {
		return fmt.Errorf("reconnect ws: %w", err)
	}

	// Get new WS client
	wsClient, err := c.pool.GetWSClient()
	if err != nil {
		return fmt.Errorf("get ws client: %w", err)
	}

	// Resubscribe
	newSub, err := wsClient.AccountSubscribe(sub.Pubkey, rpc.CommitmentConfirmed)
	if err != nil {
		return fmt.Errorf("resubscribe: %w", err)
	}

	sub.Sub = newSub

	logger.Info("Subscription reconnected",
		logger.String("pubkey", sub.Pubkey.String()),
	)

	return nil
}

// UnsubscribeAccount unsubscribes from account updates
func (c *SolanaClient) UnsubscribeAccount(pubkey solana.PublicKey) {
	pubkeyStr := pubkey.String()

	c.subsMu.Lock()
	sub, ok := c.subscriptions[pubkeyStr]
	if ok {
		sub.cancel()
		delete(c.subscriptions, pubkeyStr)
	}
	c.subsMu.Unlock()
}

// SubscribeMultipleAccounts subscribes to multiple accounts
func (c *SolanaClient) SubscribeMultipleAccounts(ctx context.Context, pubkeys []solana.PublicKey) (<-chan *AccountUpdate, error) {
	merged := make(chan *AccountUpdate, AccountUpdateBufferSize)

	var wg sync.WaitGroup
	errChan := make(chan error, len(pubkeys))

	for _, pk := range pubkeys {
		wg.Add(1)
		go func(pubkey solana.PublicKey) {
			defer wg.Done()

			updates, err := c.SubscribeAccount(ctx, pubkey)
			if err != nil {
				errChan <- fmt.Errorf("subscribe %s: %w", pubkey, err)
				return
			}

			// Forward updates to merged channel
			go func() {
				for update := range updates {
					select {
					case merged <- update:
					case <-ctx.Done():
						return
					}
				}
			}()
		}(pk)
	}

	// Wait for all subscriptions to be set up
	wg.Wait()

	// Check for errors
	close(errChan)
	for err := range errChan {
		if err != nil {
			return nil, err
		}
	}

	return merged, nil
}

// GetTokenAccountsByOwner returns all token accounts owned by address
func (c *SolanaClient) GetTokenAccountsByOwner(ctx context.Context, owner solana.PublicKey) ([]token.Account, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, fmt.Errorf("get client: %w", err)
	}

	start := time.Now()
	result, err := client.GetTokenAccountsByOwner(
		ctx,
		owner,
		&rpc.GetTokenAccountsConfig{
			ProgramId: &token.ProgramID,
		},
		&rpc.GetTokenAccountsOpts{
			Commitment: rpc.CommitmentFinalized,
		},
	)
	latency := time.Since(start)

	metrics.Get().RecordRPCLatency("solana", "get_token_accounts_by_owner", latency)

	if err != nil {
		return nil, fmt.Errorf("get token accounts for %s: %w", owner, err)
	}

	accounts := make([]token.Account, 0, len(result.Value))
	for _, acc := range result.Value {
		var tokenAcc token.Account
		decoder := bin.NewBinDecoder(acc.Account.Data.GetBinary())
		if err := tokenAcc.UnmarshalWithDecoder(decoder); err != nil {
			continue // Skip invalid accounts
		}
		accounts = append(accounts, tokenAcc)
	}

	return accounts, nil
}

// SendTransaction sends a transaction
func (c *SolanaClient) SendTransaction(ctx context.Context, tx *solana.Transaction) (solana.Signature, error) {
	if c.wallet == nil {
		return solana.Signature{}, fmt.Errorf("wallet not set")
	}

	client, err := c.pool.GetClient()
	if err != nil {
		return solana.Signature{}, fmt.Errorf("get client: %w", err)
	}

	if err := txgate.Check(); err != nil {
		return solana.Signature{}, err
	}

	start := time.Now()
	sig, err := client.SendTransaction(ctx, tx)
	latency := time.Since(start)

	metrics.Get().RecordRPCLatency("solana", "send_transaction", latency)

	if err != nil {
		return solana.Signature{}, fmt.Errorf("send transaction: %w", err)
	}

	logger.Info("Transaction sent",
		logger.String("signature", sig.String()),
	)

	return sig, nil
}

// WaitForConfirmation waits for transaction confirmation
func (c *SolanaClient) WaitForConfirmation(ctx context.Context, sig solana.Signature, timeout time.Duration) error {
	client, err := c.pool.GetClient()
	if err != nil {
		return fmt.Errorf("get client: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("confirmation timeout for %s", sig)
		case <-ticker.C:
			status, err := client.GetSignatureStatuses(ctx, false, sig)
			if err != nil {
				continue
			}

			if len(status.Value) > 0 && status.Value[0] != nil {
				if status.Value[0].Err != nil {
					return fmt.Errorf("transaction failed: %v", status.Value[0].Err)
				}
				if status.Value[0].ConfirmationStatus == rpc.ConfirmationStatusFinalized {
					return nil
				}
			}
		}
	}
}

// IsHealthy returns true if the client has healthy connections
func (c *SolanaClient) IsHealthy() bool {
	return len(c.pool.GetHealthy()) > 0
}

// GetStats returns client statistics
func (c *SolanaClient) GetStats() map[string]interface{} {
	stats := c.pool.GetStats()

	c.subsMu.RLock()
	stats["active_subscriptions"] = len(c.subscriptions)
	c.subsMu.RUnlock()

	return stats
}

// GetProgramAccounts returns all accounts owned by a program with optional filters
func (c *SolanaClient) GetProgramAccounts(ctx context.Context, programID solana.PublicKey, dataSize uint64) ([]solana.PublicKey, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, fmt.Errorf("get client: %w", err)
	}

	start := time.Now()

	// Build filters - filter by data size to get only pool accounts
	filters := []rpc.RPCFilter{
		{
			DataSize: dataSize,
		},
	}

	opts := &rpc.GetProgramAccountsOpts{
		Filters:    filters,
		Commitment: rpc.CommitmentConfirmed,
	}

	result, err := client.GetProgramAccountsWithOpts(ctx, programID, opts)
	latency := time.Since(start)

	metrics.Get().RecordRPCLatency("solana", "get_program_accounts", latency)

	if err != nil {
		return nil, fmt.Errorf("get program accounts for %s: %w", programID, err)
	}

	pubkeys := make([]solana.PublicKey, len(result))
	for i, acc := range result {
		pubkeys[i] = acc.Pubkey
	}

	logger.Info("Got program accounts",
		logger.String("program", programID.String()[:16]),
		logger.Int("count", len(pubkeys)),
		logger.Duration("latency", latency),
	)

	return pubkeys, nil
}

// GetProgramAccountsWithData returns all accounts with their data
func (c *SolanaClient) GetProgramAccountsWithData(ctx context.Context, programID solana.PublicKey, dataSize uint64, limit int) (rpc.GetProgramAccountsResult, error) {
	client, err := c.pool.GetClient()
	if err != nil {
		return nil, fmt.Errorf("get client: %w", err)
	}

	start := time.Now()

	filters := []rpc.RPCFilter{
		{
			DataSize: dataSize,
		},
	}

	opts := &rpc.GetProgramAccountsOpts{
		Filters:    filters,
		Commitment: rpc.CommitmentConfirmed,
	}

	result, err := client.GetProgramAccountsWithOpts(ctx, programID, opts)
	latency := time.Since(start)

	metrics.Get().RecordRPCLatency("solana", "get_program_accounts_with_data", latency)

	if err != nil {
		return nil, fmt.Errorf("get program accounts with data: %w", err)
	}

	// Limit results if specified
	if limit > 0 && len(result) > limit {
		result = result[:limit]
	}

	logger.Info("Got program accounts with data",
		logger.String("program", programID.String()[:16]),
		logger.Int("count", len(result)),
		logger.Duration("latency", latency),
	)

	return result, nil
}

// Close closes the client and all subscriptions
func (c *SolanaClient) Close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}

	c.cancel()

	// Close all subscriptions
	c.subsMu.Lock()
	for _, sub := range c.subscriptions {
		sub.cancel()
	}
	c.subscriptions = make(map[string]*AccountSubscription)
	c.subsMu.Unlock()

	// Close pool
	if err := c.pool.Close(); err != nil {
		return fmt.Errorf("close pool: %w", err)
	}

	logger.Info("Solana client closed")
	return nil
}
