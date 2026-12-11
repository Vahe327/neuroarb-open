package handlers

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/ton/wallet"
	"github.com/xssnick/tonutils-go/tvm/cell"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/blockchain/ton"
	"neuroarb/internal/config"
	"neuroarb/internal/keyvault"
	"neuroarb/internal/state"
	"neuroarb/internal/storage/postgres"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
)

// WalletsHandler handles wallet-related API endpoints
type WalletsHandler struct {
	postgres     *postgres.Client
	stateManager *state.StateManager
	config       *config.Config
	tonClient    *ton.TONClient
	evmClients   map[string]*evm.EVMClient

	// In-memory wallet storage; keys are held encrypted
	wallets map[string]*WalletData
	mu      sync.RWMutex
}

// SetTONClient sets the TON client for wallet operations
func (h *WalletsHandler) SetTONClient(client *ton.TONClient) {
	h.tonClient = client
}

// SetEVMClients sets the EVM clients for wallet operations
func (h *WalletsHandler) SetEVMClients(clients map[string]*evm.EVMClient) {
	h.evmClients = clients
}

// WalletData represents wallet data in memory
type WalletData struct {
	Chain     string    `json:"chain"`
	Address   string    `json:"address"`
	IsCreated bool      `json:"isCreated"`
	SealedKey string    `json:"-"`
	CreatedAt time.Time `json:"createdAt"`
}

// WalletResponse is the API response for wallet info
type WalletResponse struct {
	Chain      string `json:"chain"`
	Address    string `json:"address"`
	IsCreated  bool   `json:"isCreated"`
	Balance    string `json:"balance"`
	BalanceUsd string `json:"balanceUsd"`
}

// CreateWalletRequest is the request to create a wallet
type CreateWalletRequest struct {
	Chain string `json:"chain" binding:"required"`
}

// ImportWalletRequest is the request to import a wallet
type ImportWalletRequest struct {
	Chain      string `json:"chain" binding:"required"`
	PrivateKey string `json:"privateKey" binding:"required"`
}

// WithdrawRequest is the request to withdraw tokens
type WithdrawRequest struct {
	Chain     string `json:"chain" binding:"required"`
	Token     string `json:"token" binding:"required"`
	Amount    string `json:"amount" binding:"required"`
	ToAddress string `json:"toAddress" binding:"required"`
}

// WithdrawResponse is the response for withdrawal
type WithdrawResponse struct {
	ID        string    `json:"id"`
	TxHash    string    `json:"txHash"`
	Chain     string    `json:"chain"`
	Token     string    `json:"token"`
	Amount    string    `json:"amount"`
	ToAddress string    `json:"toAddress"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"createdAt"`
}

// NewWalletsHandler creates a new wallets handler
func NewWalletsHandler(pgClient *postgres.Client, stateManager *state.StateManager, cfg *config.Config) *WalletsHandler {
	h := &WalletsHandler{
		postgres:     pgClient,
		stateManager: stateManager,
		config:       cfg,
		wallets:      make(map[string]*WalletData),
	}

	// Load wallets from config — these are the real wallets the bot uses.
	// Only populate chains that have a non-empty wallet address in config.
	type chainAddr struct {
		chain   string
		address string
	}
	configWallets := []chainAddr{
		{"bsc", cfg.Chains.BSC.Wallet.Address},
		{"avalanche", cfg.Chains.Avalanche.Wallet.Address},
		{"sonic", cfg.Chains.Sonic.Wallet.Address},
		{"arbitrum", cfg.Chains.Arbitrum.Wallet.Address},
	}
	// TON, Base, Solana — add if address is configured
	if cfg.Chains.TON.Wallet.Address != "" {
		configWallets = append(configWallets, chainAddr{"ton", cfg.Chains.TON.Wallet.Address})
	}
	if cfg.Chains.Base.Wallet.Address != "" {
		configWallets = append(configWallets, chainAddr{"base", cfg.Chains.Base.Wallet.Address})
	}

	for _, cw := range configWallets {
		if cw.address != "" {
			h.wallets[cw.chain] = &WalletData{
				Chain:     cw.chain,
				Address:   cw.address,
				IsCreated: true,
			}
			// Also propagate to StateManager so /balances can see it
			if stateManager != nil {
				stateManager.SetWalletAddress(cw.chain, cw.address)
			}
		}
	}

	// Load existing wallets from DB (may override config or add new ones)
	h.loadWalletsFromDB()

	return h
}

// loadWalletsFromDB loads wallets from database
func (h *WalletsHandler) loadWalletsFromDB() {
	if h.postgres == nil {
		return
	}

	if keyvault.Configured() {
		migrated, err := h.postgres.EncryptPlaintextWalletKeys()
		if err != nil {
			logger.Error("Failed to encrypt stored wallet keys", logger.Err(err))
		} else if migrated > 0 {
			logger.Info("Encrypted stored wallet keys", logger.Int("count", migrated))
		}
	}

	wallets, err := h.postgres.GetWallets()
	if err != nil {
		logger.Warn("Failed to load wallets from DB", logger.Err(err))
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	for _, w := range wallets {
		if w.EncryptedKey != "" && !keyvault.IsSealed(w.EncryptedKey) {
			logger.Error("Wallet key is stored unencrypted and cannot be used; set "+keyvault.PassphraseEnv+" and restart",
				logger.String("chain", w.Chain))
		}

		h.wallets[w.Chain] = &WalletData{
			Chain:     w.Chain,
			Address:   w.Address,
			IsCreated: true,
			SealedKey: w.EncryptedKey,
			CreatedAt: w.CreatedAt,
		}

		// Update StateManager so balances API can see the wallet immediately
		if h.stateManager != nil {
			h.stateManager.SetWalletAddress(w.Chain, w.Address)
		}
	}

	logger.Info("Loaded wallets from DB", logger.Int("count", len(wallets)))
}

// GetWallets returns all wallets
func (h *WalletsHandler) GetWallets(c *gin.Context) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	wallets := make([]WalletResponse, 0, len(h.wallets))
	for _, w := range h.wallets {
		balance, balanceUsd := h.getWalletBalance(w.Chain, w.Address)
		wallets = append(wallets, WalletResponse{
			Chain:      w.Chain,
			Address:    w.Address,
			IsCreated:  w.IsCreated,
			Balance:    balance,
			BalanceUsd: balanceUsd,
		})
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    gin.H{"wallets": wallets},
		Time:    time.Now(),
	})
}

// GetWalletByChain returns wallet for specific chain
func (h *WalletsHandler) GetWalletByChain(c *gin.Context) {
	chain := c.Param("chain")
	chain = strings.ToLower(chain)

	h.mu.RLock()
	w, exists := h.wallets[chain]
	h.mu.RUnlock()

	if !exists {
		c.JSON(http.StatusNotFound, Response{
			Success: false,
			Error:   "Chain not supported",
			Time:    time.Now(),
		})
		return
	}

	balance, balanceUsd := h.getWalletBalance(w.Chain, w.Address)

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data: gin.H{
			"wallet": WalletResponse{
				Chain:      w.Chain,
				Address:    w.Address,
				IsCreated:  w.IsCreated,
				Balance:    balance,
				BalanceUsd: balanceUsd,
			},
		},
		Time: time.Now(),
	})
}

// canStoreKeys refuses key storage without encryption or a database.
func (h *WalletsHandler) canStoreKeys(c *gin.Context) bool {
	var reason string
	switch {
	case !keyvault.Configured():
		reason = "Wallet keys cannot be stored: " + keyvault.PassphraseEnv + " is not set"
	case h.postgres == nil:
		reason = "Wallet keys cannot be stored: database unavailable"
	default:
		return true
	}
	c.JSON(http.StatusServiceUnavailable, Response{Success: false, Error: reason, Time: time.Now()})
	return false
}

// storeWallet encrypts and persists a key. The caller holds h.mu.
func (h *WalletsHandler) storeWallet(c *gin.Context, chain, address, privateKeyHex string) bool {
	sealed, err := keyvault.Seal(chain, address, privateKeyHex)
	if err == nil {
		err = h.postgres.SaveWallet(chain, address, sealed)
	}
	if err != nil {
		logger.Error("Failed to store wallet", logger.String("chain", chain), logger.Err(err))
		c.JSON(http.StatusInternalServerError, Response{
			Success: false,
			Error:   "Failed to store wallet",
			Time:    time.Now(),
		})
		return false
	}

	h.wallets[chain] = &WalletData{
		Chain:     chain,
		Address:   address,
		IsCreated: true,
		SealedKey: sealed,
		CreatedAt: time.Now(),
	}
	if h.stateManager != nil {
		h.stateManager.SetWalletAddress(chain, address)
	}
	return true
}

// CreateWallet creates a new wallet for a chain
func (h *WalletsHandler) CreateWallet(c *gin.Context) {
	var req CreateWalletRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, Response{
			Success: false,
			Error:   "Invalid request: " + err.Error(),
			Time:    time.Now(),
		})
		return
	}

	chain := strings.ToLower(req.Chain)

	// Validate chain
	if chain != "ton" && chain != "bsc" && chain != "arbitrum" && chain != "base" && chain != "solana" && chain != "avalanche" && chain != "sonic" {
		c.JSON(http.StatusBadRequest, Response{
			Success: false,
			Error:   "Unsupported chain: " + chain,
			Time:    time.Now(),
		})
		return
	}

	if !h.canStoreKeys(c) {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	// Check if already exists
	if w, exists := h.wallets[chain]; exists && w.IsCreated {
		c.JSON(http.StatusConflict, Response{
			Success: false,
			Error:   "Wallet already exists for chain: " + chain,
			Time:    time.Now(),
		})
		return
	}

	// Generate new wallet based on chain type
	var address, privateKeyHex string
	var err error

	if chain == "ton" {
		// TON uses ed25519, generate 32 bytes
		// Generate TON wallet using tonutils-go
		tonAddr, tonPrivKey, err := generateTONWallet(h.tonClient)
		if err != nil {
			c.JSON(http.StatusInternalServerError, Response{
				Success: false,
				Error:   "Failed to generate TON wallet: " + err.Error(),
				Time:    time.Now(),
			})
			return
		}
		address = tonAddr
		privateKeyHex = tonPrivKey
	} else {
		// EVM chains (BSC, Arbitrum)
		address, privateKeyHex, err = generateEVMWallet()
		if err != nil {
			c.JSON(http.StatusInternalServerError, Response{
				Success: false,
				Error:   "Failed to generate wallet: " + err.Error(),
				Time:    time.Now(),
			})
			return
		}
	}

	if !h.storeWallet(c, chain, address, privateKeyHex) {
		return
	}

	logger.Info("Wallet created",
		logger.String("chain", chain),
		logger.String("address", address),
	)

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data: gin.H{
			"wallet": WalletResponse{
				Chain:      chain,
				Address:    address,
				IsCreated:  true,
				Balance:    "0",
				BalanceUsd: "0",
			},
		},
		Time: time.Now(),
	})
}

// ImportWallet imports an existing wallet
func (h *WalletsHandler) ImportWallet(c *gin.Context) {
	var req ImportWalletRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, Response{
			Success: false,
			Error:   "Invalid request: chain and privateKey are required",
			Time:    time.Now(),
		})
		return
	}

	chain := strings.ToLower(req.Chain)
	privateKeyHex := strings.TrimPrefix(req.PrivateKey, "0x")

	// Validate chain
	if chain != "ton" && chain != "bsc" && chain != "arbitrum" && chain != "base" && chain != "solana" && chain != "avalanche" && chain != "sonic" {
		c.JSON(http.StatusBadRequest, Response{
			Success: false,
			Error:   "Unsupported chain: " + chain,
			Time:    time.Now(),
		})
		return
	}

	// Derive address from private key
	var address string
	var err error

	if chain == "ton" {
		// Derive TON address from private key using tonutils-go
		address, err = deriveTONAddress(h.tonClient, privateKeyHex)
		if err != nil {
			c.JSON(http.StatusBadRequest, Response{
				Success: false,
				Error:   "Invalid TON private key",
				Time:    time.Now(),
			})
			return
		}
	} else {
		// EVM chains
		address, err = deriveEVMAddress(privateKeyHex)
		if err != nil {
			c.JSON(http.StatusBadRequest, Response{
				Success: false,
				Error:   "Invalid private key",
				Time:    time.Now(),
			})
			return
		}
	}

	if !h.canStoreKeys(c) {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if !h.storeWallet(c, chain, address, privateKeyHex) {
		return
	}

	logger.Info("Wallet imported",
		logger.String("chain", chain),
		logger.String("address", address),
	)

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data: gin.H{
			"wallet": WalletResponse{
				Chain:      chain,
				Address:    address,
				IsCreated:  true,
				Balance:    "0",
				BalanceUsd: "0",
			},
		},
		Time: time.Now(),
	})
}

// GetDepositAddress returns the deposit address for a chain
func (h *WalletsHandler) GetDepositAddress(c *gin.Context) {
	chain := strings.ToLower(c.Param("chain"))

	h.mu.RLock()
	w, exists := h.wallets[chain]
	h.mu.RUnlock()

	if !exists {
		c.JSON(http.StatusNotFound, Response{
			Success: false,
			Error:   "Chain not supported",
			Time:    time.Now(),
		})
		return
	}

	if !w.IsCreated {
		c.JSON(http.StatusNotFound, Response{
			Success: false,
			Error:   "Wallet not created for chain: " + chain,
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data: gin.H{
			"address": w.Address,
			"chain":   chain,
		},
		Time: time.Now(),
	})
}

// Withdraw initiates a token withdrawal
func (h *WalletsHandler) Withdraw(c *gin.Context) {
	var req WithdrawRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, Response{
			Success: false,
			Error:   "Invalid request: " + err.Error(),
			Time:    time.Now(),
		})
		return
	}

	chain := strings.ToLower(req.Chain)

	h.mu.RLock()
	w, exists := h.wallets[chain]
	h.mu.RUnlock()

	if !exists || !w.IsCreated {
		c.JSON(http.StatusNotFound, Response{
			Success: false,
			Error:   "Wallet not found for chain: " + chain,
			Time:    time.Now(),
		})
		return
	}

	// Validate amount
	amount, err := decimal.NewFromString(req.Amount)
	if err != nil || amount.LessThanOrEqual(decimal.Zero) {
		c.JSON(http.StatusBadRequest, Response{
			Success: false,
			Error:   "Invalid amount",
			Time:    time.Now(),
		})
		return
	}

	logger.Info("Withdrawal requested",
		logger.String("chain", chain),
		logger.String("token", req.Token),
		logger.String("amount", req.Amount),
		logger.String("to", req.ToAddress),
	)

	if err := txgate.Check(); err != nil {
		c.JSON(http.StatusConflict, Response{
			Success: false,
			Error:   "Withdrawal blocked: " + err.Error(),
			Time:    time.Now(),
		})
		return
	}

	// Execute withdrawal based on chain
	var txHash string
	var withdrawErr error

	ctx := context.Background()

	if chain == "ton" {
		txHash, withdrawErr = h.executeTONWithdrawal(ctx, w, req.Token, amount, req.ToAddress)
	} else {
		txHash, withdrawErr = h.executeEVMWithdrawal(ctx, chain, w, req.Token, amount, req.ToAddress)
	}

	if withdrawErr != nil {
		logger.Error("Withdrawal failed",
			logger.String("chain", chain),
			logger.Err(withdrawErr),
		)
		c.JSON(http.StatusInternalServerError, Response{
			Success: false,
			Error:   "Withdrawal failed: " + withdrawErr.Error(),
			Time:    time.Now(),
		})
		return
	}

	// Save withdrawal to database
	var withdrawalID int64
	if h.postgres != nil {
		var saveErr error
		withdrawalID, saveErr = h.postgres.SaveWithdrawal(chain, req.Token, amount.String(), req.ToAddress)
		if saveErr != nil {
			logger.Warn("Failed to save withdrawal to DB", logger.Err(saveErr))
		} else {
			// Update with tx hash
			if err := h.postgres.UpdateWithdrawal(withdrawalID, txHash, "completed", ""); err != nil {
				logger.Warn("Failed to update withdrawal status", logger.Err(err))
			}
		}
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data: gin.H{
			"withdrawal": WithdrawResponse{
				ID:        fmt.Sprintf("%d", withdrawalID),
				Chain:     chain,
				Token:     req.Token,
				Amount:    req.Amount,
				ToAddress: req.ToAddress,
				TxHash:    txHash,
				Status:    "completed",
				CreatedAt: time.Now(),
			},
		},
		Time: time.Now(),
	})
}

// executeTONWithdrawal executes withdrawal on TON
func (h *WalletsHandler) executeTONWithdrawal(ctx context.Context, w *WalletData, token string, amount decimal.Decimal, toAddress string) (string, error) {
	if h.tonClient == nil {
		return "", fmt.Errorf("TON client not initialized")
	}

	api, err := h.tonClient.GetAPI()
	if err != nil {
		return "", fmt.Errorf("failed to get TON API: %w", err)
	}

	// Get wallet from private key
	privateKeyBytes, err := openWalletKey(w)
	if err != nil {
		return "", err
	}

	privateKey := ed25519.PrivateKey(privateKeyBytes)
	tonWallet, err := wallet.FromPrivateKey(api, privateKey, wallet.V4R2)
	if err != nil {
		return "", fmt.Errorf("failed to load wallet: %w", err)
	}

	// Convert amount to nano (9 decimals for TON)
	amountNano := amount.Mul(decimal.NewFromInt(1e9)).BigInt()

	// For native TON transfer
	if token == "TON" || token == "native" || token == "" {
		// Parse destination address
		destAddr, err := address.ParseAddr(toAddress)
		if err != nil {
			return "", fmt.Errorf("invalid destination address: %w", err)
		}

		// Simple TON transfer
		err = tonWallet.Send(ctx, wallet.SimpleMessage(
			destAddr,
			tlb.FromNanoTON(amountNano),
			nil,
		), true)
		if err != nil {
			return "", fmt.Errorf("transfer failed: %w", err)
		}
		// Generate tx hash from wallet address and timestamp
		txHash := fmt.Sprintf("%s:%d", w.Address, time.Now().UnixNano())
		return txHash, nil
	}

	// For Jetton transfers
	// Token is the jetton master contract address
	jettonMaster, err := address.ParseAddr(token)
	if err != nil {
		return "", fmt.Errorf("invalid jetton address: %w", err)
	}

	destAddr, err := address.ParseAddr(toAddress)
	if err != nil {
		return "", fmt.Errorf("invalid destination address: %w", err)
	}

	// Get jetton wallet address for our wallet
	walletAddr := tonWallet.WalletAddress()
	jettonWalletAddr, err := h.getJettonWalletAddress(ctx, api, jettonMaster, walletAddr)
	if err != nil {
		return "", fmt.Errorf("failed to get jetton wallet: %w", err)
	}

	// Build jetton transfer message
	// op::transfer = 0xf8a7ea5
	queryID := uint64(time.Now().UnixNano())
	forwardAmount := big.NewInt(1) // 1 nano TON for notification

	transferBody := cell.BeginCell().
		MustStoreUInt(0xf8a7ea5, 32).     // op::transfer
		MustStoreUInt(queryID, 64).       // query_id
		MustStoreBigCoins(amountNano).    // amount
		MustStoreAddr(destAddr).          // destination
		MustStoreAddr(walletAddr).        // response_destination
		MustStoreBoolBit(false).          // no custom_payload
		MustStoreBigCoins(forwardAmount). // forward_ton_amount
		MustStoreBoolBit(false).          // no forward_payload
		EndCell()

	// Send transfer to jetton wallet with gas
	gasAmount := tlb.FromNanoTON(big.NewInt(100000000)) // 0.1 TON for gas

	err = tonWallet.Send(ctx, wallet.SimpleMessage(
		jettonWalletAddr,
		gasAmount,
		transferBody,
	), true)
	if err != nil {
		return "", fmt.Errorf("jetton transfer failed: %w", err)
	}

	txHash := fmt.Sprintf("%s:%d", w.Address, time.Now().UnixNano())
	return txHash, nil
}

// getJettonWalletAddress gets the jetton wallet address for an owner
func (h *WalletsHandler) getJettonWalletAddress(ctx context.Context, api interface{}, jettonMaster, owner *address.Address) (*address.Address, error) {
	// Call get_wallet_address on jetton master
	tonAPI, ok := api.(interface {
		GetMasterchainInfo(ctx context.Context) (interface{}, error)
		RunGetMethod(ctx context.Context, block interface{}, addr *address.Address, method string, params ...interface{}) (interface {
			MustSlice(int) interface{ MustLoadAddr() *address.Address }
		}, error)
	})
	if !ok {
		return nil, fmt.Errorf("invalid API type")
	}

	master, err := tonAPI.GetMasterchainInfo(ctx)
	if err != nil {
		return nil, err
	}

	// Build owner cell
	ownerCell := cell.BeginCell().MustStoreAddr(owner).EndCell()

	result, err := tonAPI.RunGetMethod(ctx, master, jettonMaster, "get_wallet_address", ownerCell.BeginParse())
	if err != nil {
		return nil, fmt.Errorf("failed to get wallet address: %w", err)
	}

	return result.MustSlice(0).MustLoadAddr(), nil
}

// executeEVMWithdrawal executes withdrawal on EVM chains (BSC, Arbitrum)
func (h *WalletsHandler) executeEVMWithdrawal(ctx context.Context, chain string, w *WalletData, token string, amount decimal.Decimal, toAddress string) (string, error) {
	// Get EVM client for this chain
	client, ok := h.evmClients[chain]
	if !ok || client == nil {
		return "", fmt.Errorf("EVM client not initialized for chain: %s", chain)
	}

	privateKeyBytes, err := openWalletKey(w)
	if err != nil {
		return "", err
	}

	// Get chain ID
	chainID := client.GetChainID()

	signer, err := evm.NewWalletFromPrivateKey(hex.EncodeToString(privateKeyBytes), chainID)
	if err != nil {
		return "", fmt.Errorf("failed to parse private key")
	}

	fromAddress := signer.Address()
	toAddr := common.HexToAddress(toAddress)

	// Get nonce
	nonce, err := client.GetPendingNonce(ctx, fromAddress)
	if err != nil {
		return "", fmt.Errorf("failed to get nonce: %w", err)
	}

	// EIP-1559 gas parameters
	baseFee, err := client.GetBaseFee(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get base fee: %w", err)
	}

	gasTipCap, err := client.GetGasTipCap(ctx)
	if err != nil {
		// Fallback tip: 1.5 gwei
		gasTipCap = big.NewInt(1_500_000_000)
	}

	// gasFeeCap = baseFee * 2 + gasTipCap
	gasFeeCap := new(big.Int).Mul(baseFee, big.NewInt(2))
	gasFeeCap.Add(gasFeeCap, gasTipCap)

	// Native token transfer (ETH/BNB)
	if token == "" || strings.EqualFold(token, "native") || strings.EqualFold(token, "ETH") || strings.EqualFold(token, "BNB") {
		// Convert amount to wei (18 decimals)
		amountWei := amount.Mul(decimal.NewFromInt(1e18)).BigInt()

		gasLimit := uint64(21000) // Standard ETH transfer

		tx := types.NewTx(&types.DynamicFeeTx{
			ChainID:   chainID,
			Nonce:     nonce,
			GasTipCap: gasTipCap,
			GasFeeCap: gasFeeCap,
			Gas:       gasLimit,
			To:        &toAddr,
			Value:     amountWei,
		})

		signedTx, err := signer.SignTransaction(tx)
		if err != nil {
			return "", fmt.Errorf("failed to sign transaction: %w", err)
		}

		txHash, err := client.SendTransaction(ctx, signedTx)
		if err != nil {
			return "", fmt.Errorf("failed to send transaction: %w", err)
		}

		return txHash.Hex(), nil
	}

	// ERC20 token transfer
	tokenAddr := common.HexToAddress(token)

	// Get token decimals (default to 18)
	decimals := 18
	// In production, call decimals() on the token contract

	// Convert amount based on decimals
	multiplier := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	amountBig := amount.BigInt()
	amountWithDecimals := new(big.Int).Mul(amountBig, multiplier)

	// Build ERC20 transfer data
	// transfer(address,uint256) = 0xa9059cbb
	transferFnSignature := []byte("transfer(address,uint256)")
	hash := crypto.Keccak256Hash(transferFnSignature)
	methodID := hash[:4]

	paddedAddress := common.LeftPadBytes(toAddr.Bytes(), 32)
	paddedAmount := common.LeftPadBytes(amountWithDecimals.Bytes(), 32)

	var data []byte
	data = append(data, methodID...)
	data = append(data, paddedAddress...)
	data = append(data, paddedAmount...)

	// Estimate gas
	gasLimit := uint64(100000) // Default for ERC20 transfer

	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   chainID,
		Nonce:     nonce,
		GasTipCap: gasTipCap,
		GasFeeCap: gasFeeCap,
		Gas:       gasLimit,
		To:        &tokenAddr,
		Value:     big.NewInt(0),
		Data:      data,
	})

	signedTx, err := signer.SignTransaction(tx)
	if err != nil {
		return "", fmt.Errorf("failed to sign transaction: %w", err)
	}

	txHash, err := client.SendTransaction(ctx, signedTx)
	if err != nil {
		return "", fmt.Errorf("failed to send transaction: %w", err)
	}

	return txHash.Hex(), nil
}

// GetWithdrawals returns withdrawal history
func (h *WalletsHandler) GetWithdrawals(c *gin.Context) {
	chain := c.Query("chain")

	if h.postgres == nil {
		c.JSON(http.StatusOK, Response{
			Success: true,
			Data: gin.H{
				"withdrawals": []WithdrawResponse{},
			},
			Time: time.Now(),
		})
		return
	}

	// Get withdrawals from database (limit 100)
	records, err := h.postgres.GetWithdrawals(chain, 100)
	if err != nil {
		logger.Error("Failed to get withdrawals", logger.Err(err))
		c.JSON(http.StatusInternalServerError, Response{
			Success: false,
			Error:   "Failed to get withdrawal history",
			Time:    time.Now(),
		})
		return
	}

	// Convert to response format
	withdrawals := make([]WithdrawResponse, 0, len(records))
	for _, r := range records {
		withdrawals = append(withdrawals, WithdrawResponse{
			ID:        fmt.Sprintf("%d", r.ID),
			Chain:     r.Chain,
			Token:     r.Token,
			Amount:    r.Amount,
			ToAddress: r.ToAddress,
			TxHash:    r.TxHash,
			Status:    r.Status,
			CreatedAt: r.CreatedAt,
		})
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data: gin.H{
			"withdrawals": withdrawals,
		},
		Time: time.Now(),
	})
}

// Helper functions

// openWalletKey decrypts the stored key of a wallet for signing.
func openWalletKey(w *WalletData) ([]byte, error) {
	if w.SealedKey == "" {
		return nil, fmt.Errorf("no stored key for chain %s", w.Chain)
	}
	privateKeyHex, err := keyvault.Open(w.Chain, w.Address, w.SealedKey)
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(privateKeyHex)
	if err != nil {
		return nil, fmt.Errorf("stored key for chain %s is not valid hex", w.Chain)
	}
	return key, nil
}

// generateEVMWallet generates a new EVM wallet
func generateEVMWallet() (address string, privateKeyHex string, err error) {
	privateKey, err := ecdsa.GenerateKey(crypto.S256(), rand.Reader)
	if err != nil {
		return "", "", fmt.Errorf("failed to generate key: %w", err)
	}

	privateKeyBytes := crypto.FromECDSA(privateKey)
	privateKeyHex = hex.EncodeToString(privateKeyBytes)

	publicKey := privateKey.Public()
	publicKeyECDSA, ok := publicKey.(*ecdsa.PublicKey)
	if !ok {
		return "", "", fmt.Errorf("failed to get public key")
	}

	address = crypto.PubkeyToAddress(*publicKeyECDSA).Hex()

	return address, privateKeyHex, nil
}

// deriveEVMAddress derives address from private key hex
func deriveEVMAddress(privateKeyHex string) (string, error) {
	privateKeyHex = strings.TrimPrefix(privateKeyHex, "0x")

	privateKeyBytes, err := hex.DecodeString(privateKeyHex)
	if err != nil {
		return "", fmt.Errorf("invalid hex: %w", err)
	}

	privateKey, err := crypto.ToECDSA(privateKeyBytes)
	if err != nil {
		return "", fmt.Errorf("invalid private key: %w", err)
	}

	publicKey := privateKey.Public()
	publicKeyECDSA, ok := publicKey.(*ecdsa.PublicKey)
	if !ok {
		return "", fmt.Errorf("failed to get public key")
	}

	return crypto.PubkeyToAddress(*publicKeyECDSA).Hex(), nil
}

// getWalletBalance gets balance from state manager (native token balance string, total USD)
func (h *WalletsHandler) getWalletBalance(chain, addr string) (string, string) {
	if h.stateManager == nil || addr == "" {
		return "0", "0"
	}

	balances := h.stateManager.GetAllBalances(chain)
	if len(balances) == 0 {
		return "0", "0"
	}

	totalUsd := decimal.Zero
	nativeBalanceStr := "0"
	gasToken := getGasToken(chain)

	for tokenAddr, info := range balances {
		totalUsd = totalUsd.Add(info.BalanceUsd)
		if tokenAddr == gasToken || info.Symbol == gasToken {
			if info.Balance != nil {
				// Convert raw balance (big.Int) to human-readable using decimals
				nativeBalanceStr = decimal.NewFromBigInt(info.Balance, -int32(info.Decimals)).String()
			}
		}
	}

	return nativeBalanceStr, totalUsd.StringFixed(2)
}

// generateTONWallet generates a new TON wallet using tonutils-go
func generateTONWallet(tonClient *ton.TONClient) (address string, privateKeyHex string, err error) {
	if tonClient == nil {
		return "", "", fmt.Errorf("TON client not initialized")
	}

	api, err := tonClient.GetAPI()
	if err != nil {
		return "", "", fmt.Errorf("failed to get TON API: %w", err)
	}

	// Generate seed and create wallet
	seed := wallet.NewSeed()
	w, err := wallet.FromSeed(api, seed, wallet.V4R2)
	if err != nil {
		return "", "", fmt.Errorf("failed to create wallet: %w", err)
	}

	// Get address
	walletAddr := w.WalletAddress()
	address = walletAddr.String()

	// Get private key bytes and encode to hex
	privateKey := w.PrivateKey()
	privateKeyHex = hex.EncodeToString(privateKey)

	return address, privateKeyHex, nil
}

// deriveTONAddress derives TON address from private key hex
func deriveTONAddress(tonClient *ton.TONClient, privateKeyHex string) (string, error) {
	if tonClient == nil {
		return "", fmt.Errorf("TON client not initialized")
	}

	// Decode private key
	privateKeyBytes, err := hex.DecodeString(privateKeyHex)
	if err != nil {
		return "", fmt.Errorf("invalid hex: %w", err)
	}

	if len(privateKeyBytes) != ed25519.PrivateKeySize {
		return "", fmt.Errorf("invalid private key length: expected %d, got %d", ed25519.PrivateKeySize, len(privateKeyBytes))
	}

	api, err := tonClient.GetAPI()
	if err != nil {
		return "", fmt.Errorf("failed to get TON API: %w", err)
	}

	// Create wallet from private key
	privateKey := ed25519.PrivateKey(privateKeyBytes)
	w, err := wallet.FromPrivateKey(api, privateKey, wallet.V4R2)
	if err != nil {
		return "", fmt.Errorf("failed to create wallet: %w", err)
	}

	return w.WalletAddress().String(), nil
}
