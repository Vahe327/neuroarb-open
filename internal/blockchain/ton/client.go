package ton

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/liteclient"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/ton"
	"github.com/xssnick/tonutils-go/tvm/cell"

	"neuroarb/internal/config"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
	"neuroarb/pkg/utils"
)

var (
	ErrInvalidAddress    = errors.New("invalid address")
	ErrAccountNotFound   = errors.New("account not found")
	ErrTransactionFailed = errors.New("transaction failed")
)

// TONClient is the main client for TON blockchain operations
type TONClient struct {
	pool   *LiteserverPool
	wallet *Wallet
	config *config.TONConfig
}

// NewTONClient creates a new TON client
func NewTONClient(cfg *config.TONConfig) (*TONClient, error) {
	pool, err := NewLiteserverPool(cfg.Liteservers)
	if err != nil {
		return nil, fmt.Errorf("failed to create liteserver pool: %w", err)
	}

	client := &TONClient{
		pool:   pool,
		config: cfg,
	}

	logger.Info("TON client initialized",
		logger.Int("liteservers", len(cfg.Liteservers)),
	)

	return client, nil
}

// GetPool returns the liteserver pool
func (c *TONClient) GetPool() *LiteserverPool {
	return c.pool
}

// GetLitePool returns the underlying liteclient connection pool for direct use
func (c *TONClient) GetLitePool() *liteclient.ConnectionPool {
	if c.pool == nil {
		return nil
	}
	client, err := c.pool.GetClient()
	if err != nil {
		return nil
	}
	return client
}

// GetAPI returns the TON API client
func (c *TONClient) GetAPI() (ton.APIClientWrapped, error) {
	return c.pool.GetAPI()
}

// SetWallet sets the wallet for the client
func (c *TONClient) SetWallet(wallet *Wallet) {
	c.wallet = wallet
}

// GetWallet returns the wallet
func (c *TONClient) GetWallet() *Wallet {
	return c.wallet
}

// GetBalance returns the TON balance for an address
func (c *TONClient) GetBalance(ctx context.Context, addr string) (*big.Int, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency("ton", "get_balance", time.Since(start))
	}()

	parsedAddr, err := address.ParseAddr(addr)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidAddress, err.Error())
	}

	api, err := c.pool.GetAPI()
	if err != nil {
		return nil, err
	}

	master, err := api.GetMasterchainInfo(ctx)
	if err != nil {
		metrics.Get().RecordRPCError("ton", "get_balance", "rpc_error")
		return nil, err
	}

	account, err := api.GetAccount(ctx, master, parsedAddr)
	if err != nil {
		metrics.Get().RecordRPCError("ton", "get_balance", "account_error")
		return nil, err
	}

	if !account.IsActive {
		return big.NewInt(0), nil
	}

	return account.State.Balance.Nano(), nil
}

// GetJettonBalance returns the jetton token balance for a wallet
func (c *TONClient) GetJettonBalance(ctx context.Context, walletAddr, jettonMaster string) (*big.Int, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency("ton", "get_jetton_balance", time.Since(start))
	}()

	wallet, err := address.ParseAddr(walletAddr)
	if err != nil {
		return nil, fmt.Errorf("%w: wallet address: %s", ErrInvalidAddress, err.Error())
	}

	master, err := address.ParseAddr(jettonMaster)
	if err != nil {
		return nil, fmt.Errorf("%w: jetton master: %s", ErrInvalidAddress, err.Error())
	}

	api, err := c.pool.GetAPI()
	if err != nil {
		return nil, err
	}

	// Get jetton wallet address
	jettonWalletAddr, err := c.GetJettonWalletAddress(ctx, master, wallet)
	if err != nil {
		return nil, err
	}

	// Get jetton wallet data
	jettonWallet, err := c.GetJettonWalletData(ctx, jettonWalletAddr)
	if err != nil {
		// Wallet might not exist yet (balance = 0)
		if errors.Is(err, ErrAccountNotFound) {
			return big.NewInt(0), nil
		}
		return nil, err
	}

	_ = api // Avoid unused variable
	return jettonWallet.Balance, nil
}

// GetJettonWalletAddress gets the jetton wallet address for an owner
func (c *TONClient) GetJettonWalletAddress(ctx context.Context, jettonMaster, owner *address.Address) (*address.Address, error) {
	api, err := c.pool.GetAPI()
	if err != nil {
		return nil, err
	}

	masterInfo, err := api.GetMasterchainInfo(ctx)
	if err != nil {
		return nil, err
	}

	// Build the cell with owner address
	ownerCell := cell.BeginCell().
		MustStoreAddr(owner).
		EndCell()

	// Call get_wallet_address method
	result, err := api.RunGetMethod(ctx, masterInfo, jettonMaster, "get_wallet_address", ownerCell.BeginParse())
	if err != nil {
		return nil, fmt.Errorf("failed to get wallet address: %w", err)
	}

	// recover from Must* panics on unexpected pool data
	var walletAddr *address.Address
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("failed to parse wallet address result: %v", r)
			}
		}()
		walletAddr = result.MustSlice(0).MustLoadAddr()
	}()
	if err != nil {
		return nil, err
	}
	if walletAddr == nil || len(walletAddr.String()) == 0 {
		return nil, errors.New("invalid wallet address returned")
	}

	return walletAddr, nil
}

// GetJettonWalletData gets jetton wallet data
func (c *TONClient) GetJettonWalletData(ctx context.Context, walletAddr *address.Address) (*JettonWallet, error) {
	api, err := c.pool.GetAPI()
	if err != nil {
		return nil, err
	}

	masterInfo, err := api.GetMasterchainInfo(ctx)
	if err != nil {
		return nil, err
	}

	account, err := api.GetAccount(ctx, masterInfo, walletAddr)
	if err != nil {
		return nil, err
	}

	if !account.IsActive {
		return nil, ErrAccountNotFound
	}

	// Call get_wallet_data method
	result, err := api.RunGetMethod(ctx, masterInfo, walletAddr, "get_wallet_data")
	if err != nil {
		return nil, fmt.Errorf("failed to get wallet data: %w", err)
	}

	// recover from Must* panics on unexpected data
	var balance *big.Int
	var ownerAddr *address.Address
	var jettonMasterAddr *address.Address
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("failed to parse wallet data result: %v", r)
			}
		}()
		balance = result.MustInt(0)
		ownerAddr = result.MustSlice(1).MustLoadAddr()
		jettonMasterAddr = result.MustSlice(2).MustLoadAddr()
	}()
	if err != nil {
		return nil, err
	}

	return &JettonWallet{
		Address:      walletAddr,
		Balance:      balance,
		OwnerAddress: ownerAddr,
		JettonMaster: jettonMasterAddr,
	}, nil
}

// GetAccountState returns the account state for an address
func (c *TONClient) GetAccountState(ctx context.Context, addr string) (*AccountState, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency("ton", "get_account_state", time.Since(start))
	}()

	parsedAddr, err := address.ParseAddr(addr)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidAddress, err.Error())
	}

	api, err := c.pool.GetAPI()
	if err != nil {
		return nil, err
	}

	master, err := api.GetMasterchainInfo(ctx)
	if err != nil {
		return nil, err
	}

	account, err := api.GetAccount(ctx, master, parsedAddr)
	if err != nil {
		return nil, err
	}

	state := &AccountState{
		Address: parsedAddr,
		Balance: big.NewInt(0),
		Status:  AccountStatusNonExist,
	}

	if account.IsActive {
		state.Balance = account.State.Balance.Nano()
		state.Status = AccountStatusActive
		state.LastTxLT = account.LastTxLT
		state.LastTxHash = account.LastTxHash
	}

	return state, nil
}

// SendTransaction sends a transaction
func (c *TONClient) SendTransaction(ctx context.Context, msg *Message) (string, error) {
	if c.wallet == nil {
		return "", errors.New("wallet not set")
	}

	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency("ton", "send_transaction", time.Since(start))
	}()

	// Build external message
	extMsg, err := c.wallet.BuildTransfer(ctx, msg.To, msg.Amount, msg.Body, msg.Bounce)
	if err != nil {
		return "", fmt.Errorf("failed to build transfer: %w", err)
	}

	api, err := c.pool.GetAPI()
	if err != nil {
		return "", err
	}

	// Send with retry
	var txHash string
	err = utils.RetryWithBackoff(ctx, 3, 500*time.Millisecond, func(ctx context.Context) error {
		if err := txgate.Check(); err != nil {
			return err
		}
		err := api.SendExternalMessage(ctx, extMsg)
		if err != nil {
			return err
		}
		// Use body hash as transaction identifier
		if extMsg.Body != nil {
			txHash = hex.EncodeToString(extMsg.Body.Hash())
		} else {
			txHash = fmt.Sprintf("tx_%d", time.Now().UnixNano())
		}
		return nil
	})

	if err != nil {
		metrics.Get().RecordRPCError("ton", "send_transaction", "send_error")
		return "", fmt.Errorf("%w: %s", ErrTransactionFailed, err.Error())
	}

	logger.Info("Transaction sent",
		logger.String("hash", txHash),
		logger.String("to", msg.To.String()),
	)

	return txHash, nil
}

// GetPoolReserves gets reserves for a DEX pool
func (c *TONClient) GetPoolReserves(ctx context.Context, poolAddr string) (*PoolReserves, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency("ton", "get_pool_reserves", time.Since(start))
	}()

	parsedAddr, err := address.ParseAddr(poolAddr)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidAddress, err.Error())
	}

	api, err := c.pool.GetAPI()
	if err != nil {
		return nil, err
	}

	masterInfo, err := api.GetMasterchainInfo(ctx)
	if err != nil {
		return nil, err
	}

	// Call get_pool_data method (common for both STON.fi and DeDust)
	result, err := api.RunGetMethod(ctx, masterInfo, parsedAddr, "get_pool_data")
	if err != nil {
		return nil, fmt.Errorf("failed to get pool data: %w", err)
	}

	// recover from Must* panics on unexpected pool data
	var reserves *PoolReserves
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("failed to parse pool data: %v", r)
			}
		}()
		reserve0 := result.MustInt(0)
		reserve1 := result.MustInt(1)

		reserves = &PoolReserves{
			Reserve0:  reserve0,
			Reserve1:  reserve1,
			UpdatedAt: time.Now(),
		}

		// Try to get additional data
		if len(result.AsTuple()) > 2 {
			reserves.Token0 = result.MustSlice(2).MustLoadAddr()
		}
		if len(result.AsTuple()) > 3 {
			reserves.Token1 = result.MustSlice(3).MustLoadAddr()
		}
	}()
	if err != nil {
		return nil, err
	}

	return reserves, nil
}

// WaitForTransaction waits for a transaction to be confirmed
func (c *TONClient) WaitForTransaction(ctx context.Context, addr *address.Address, lt uint64, hash []byte, timeout time.Duration) (*TransactionInfo, error) {
	api, err := c.pool.GetAPI()
	if err != nil {
		return nil, err
	}

	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		master, err := api.GetMasterchainInfo(ctx)
		if err != nil {
			time.Sleep(time.Second)
			continue
		}

		// Get transactions
		txs, err := api.ListTransactions(ctx, addr, 1, lt, hash)
		if err != nil {
			time.Sleep(time.Second)
			continue
		}

		_ = master

		for _, tx := range txs {
			if tx.LT > lt {
				return c.parseTransaction(tx), nil
			}
		}

		time.Sleep(2 * time.Second)
	}

	return nil, errors.New("transaction not confirmed within timeout")
}

// parseTransaction parses a transaction into TransactionInfo
func (c *TONClient) parseTransaction(tx *tlb.Transaction) *TransactionInfo {
	info := &TransactionInfo{
		LT:        tx.LT,
		Account:   hex.EncodeToString(tx.AccountAddr),
		Success:   true, // Default to true, will be updated based on description
		TotalFees: tx.TotalFees.Coins.Nano(),
		Timestamp: time.Unix(int64(tx.Now), 0),
		OutMsgs:   make([]*MsgInfo, 0),
	}

	// Parse in message
	if tx.IO.In != nil {
		info.InMsg = &MsgInfo{
			Destination: hex.EncodeToString(tx.AccountAddr),
		}
		// Try to get internal message info
		if tx.IO.In.MsgType == tlb.MsgTypeInternal {
			intMsg := tx.IO.In.AsInternal()
			if intMsg != nil {
				info.InMsg.Source = intMsg.SrcAddr.String()
				info.InMsg.Value = intMsg.Amount.Nano()
			}
		}
	}

	// Parse out messages
	if tx.IO.Out != nil && tx.OutMsgCount > 0 {
		// Iterate over the out messages list using the provided methods
		messages, err := tx.IO.Out.ToSlice()
		if err == nil {
			for _, msg := range messages {
				outMsg := &MsgInfo{}
				if msg.MsgType == tlb.MsgTypeInternal {
					intMsg := msg.AsInternal()
					if intMsg != nil {
						outMsg.Destination = intMsg.DstAddr.String()
						outMsg.Value = intMsg.Amount.Nano()
					}
				}
				info.OutMsgs = append(info.OutMsgs, outMsg)
			}
		}
	}

	return info
}

// EstimateFee estimates the fee for a transaction
func (c *TONClient) EstimateFee(ctx context.Context, msg *Message) (*EstimateResult, error) {
	// TON fee estimation is complex and depends on computation
	// This provides a reasonable estimate based on message type

	gasFee := big.NewInt(DefaultGasAmount)
	forwardFee := big.NewInt(ForwardAmount)
	storageFee := big.NewInt(0)

	// Adjust based on body complexity
	if msg.Body != nil {
		bodyBits := msg.Body.BitsSize()
		bodyCells := msg.Body.RefsNum()

		// More complex bodies cost more
		gasFee = new(big.Int).Add(gasFee, big.NewInt(int64(bodyBits/8)))
		forwardFee = new(big.Int).Add(forwardFee, big.NewInt(int64(bodyCells)*1000))
	}

	totalFee := new(big.Int).Add(gasFee, forwardFee)
	totalFee = new(big.Int).Add(totalFee, storageFee)

	return &EstimateResult{
		GasFee:     gasFee,
		ForwardFee: forwardFee,
		StorageFee: storageFee,
		TotalFee:   totalFee,
	}, nil
}

// GetCurrentBlockSeqno returns the current masterchain block seqno
func (c *TONClient) GetCurrentBlockSeqno(ctx context.Context) (uint32, error) {
	api, err := c.pool.GetAPI()
	if err != nil {
		return 0, err
	}

	master, err := api.GetMasterchainInfo(ctx)
	if err != nil {
		return 0, err
	}

	return master.SeqNo, nil
}

// IsHealthy returns true if the client has healthy connections
func (c *TONClient) IsHealthy() bool {
	return len(c.pool.GetHealthy()) > 0
}

// Close closes the client and all connections
func (c *TONClient) Close() error {
	return c.pool.Close()
}
