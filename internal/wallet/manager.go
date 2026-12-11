package wallet

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/shopspring/decimal"

	"neuroarb/internal/config"
	"neuroarb/pkg/logger"
)

var (
	ErrWalletNotFound      = errors.New("wallet not found")
	ErrInsufficientBalance = errors.New("insufficient balance")
	ErrInvalidChain        = errors.New("invalid chain")
	ErrWalletLocked        = errors.New("wallet locked")
)

// Manager manages all wallets across chains
type Manager struct {
	config *config.Config

	// Components
	keystore       *Keystore
	balanceTracker *BalanceTracker
	gasTracker     *GasTracker

	// Loaded wallets
	evmWallets map[ChainType]*EVMWallet
	tonWallet  *TONWallet

	// State
	locked bool
	mu     sync.RWMutex

	// Statistics
	stats *WalletStats

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewManager creates a new wallet manager
func NewManager(cfg *config.Config, oracle PriceOracle) (*Manager, error) {
	ctx, cancel := context.WithCancel(context.Background())

	// Initialize keystore
	keystorePath := cfg.GetKeystorePath()
	keystore, err := NewKeystore(keystorePath)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to initialize keystore: %w", err)
	}

	// Initialize balance tracker
	balanceTracker := NewBalanceTracker(oracle)

	// Initialize gas tracker with config values (decimal.Decimal)
	gasTracker, err := NewGasTracker(oracle, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(cfg.Trading.MaxGasPriceGwei),
		AutoAdjust:      true,
	})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to initialize gas tracker: %w", err)
	}

	m := &Manager{
		config:         cfg,
		keystore:       keystore,
		balanceTracker: balanceTracker,
		gasTracker:     gasTracker,
		evmWallets:     make(map[ChainType]*EVMWallet),
		locked:         true,
		stats: &WalletStats{
			BalancesByChain: make(map[ChainType]decimal.Decimal),
		},
		ctx:    ctx,
		cancel: cancel,
	}

	logger.Info("Wallet manager initialized",
		logger.String("keystore_path", keystorePath),
	)

	return m, nil
}

// Unlock unlocks all wallets with the encryption key
func (m *Manager) Unlock(encryptionKey []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Load BSC wallet if enabled
	if m.config.Chains.BSC.Enabled {
		if err := m.loadEVMWallet(ChainTypeBSC, m.config.Chains.BSC.Wallet.Address, encryptionKey); err != nil {
			logger.Warn("Failed to load BSC wallet",
				logger.Err(err),
			)
		}
	}

	// Load Arbitrum wallet if enabled
	if m.config.Chains.Arbitrum.Enabled {
		if err := m.loadEVMWallet(ChainTypeArbitrum, m.config.Chains.Arbitrum.Wallet.Address, encryptionKey); err != nil {
			logger.Warn("Failed to load Arbitrum wallet",
				logger.Err(err),
			)
		}
	}

	// Load Base wallet if enabled
	if m.config.Chains.Base.Enabled {
		if err := m.loadEVMWallet(ChainTypeBase, m.config.Chains.Base.Wallet.Address, encryptionKey); err != nil {
			logger.Warn("Failed to load Base wallet",
				logger.Err(err),
			)
		}
	}

	// Load TON wallet if enabled
	if m.config.Chains.TON.Enabled {
		if err := m.loadTONWallet(m.config.Chains.TON.Wallet.Address, encryptionKey); err != nil {
			logger.Warn("Failed to load TON wallet",
				logger.Err(err),
			)
		}
	}

	m.locked = false

	logger.Info("Wallet manager unlocked",
		logger.Int("evm_wallets", len(m.evmWallets)),
		logger.Bool("ton_wallet", m.tonWallet != nil),
	)

	return nil
}

// loadEVMWallet loads an EVM wallet from keystore
func (m *Manager) loadEVMWallet(chain ChainType, address string, password []byte) error {
	privateKey, err := m.keystore.LoadEVMKey(chain, address, password)
	if err != nil {
		return fmt.Errorf("failed to load EVM key: %w", err)
	}

	m.evmWallets[chain] = &EVMWallet{
		chain:      chain,
		address:    crypto.PubkeyToAddress(privateKey.PublicKey),
		privateKey: privateKey,
	}

	logger.Info("EVM wallet loaded",
		logger.String("chain", string(chain)),
		logger.String("address", address),
	)

	return nil
}

// loadTONWallet loads a TON wallet from keystore
func (m *Manager) loadTONWallet(address string, password []byte) error {
	privateKey, err := m.keystore.LoadTONKey(ChainTypeTON, address, password)
	if err != nil {
		return fmt.Errorf("failed to load TON key: %w", err)
	}

	m.tonWallet = &TONWallet{
		chain:      ChainTypeTON,
		privateKey: privateKey,
	}

	logger.Info("TON wallet loaded",
		logger.String("address", address),
	)

	return nil
}

// Lock locks all wallets and zeros private key memory
func (m *Manager) Lock() {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Clear private keys from memory by zeroing before nil assignment
	for _, wallet := range m.evmWallets {
		wallet.mu.Lock()
		if wallet.privateKey != nil {
			// Zero the private key D value in memory before clearing the reference
			wallet.privateKey.D.SetUint64(0)
			wallet.privateKey = nil
		}
		wallet.mu.Unlock()
	}

	if m.tonWallet != nil {
		m.tonWallet.mu.Lock()
		if m.tonWallet.privateKey != nil {
			// Zero the TON ed25519 key bytes before clearing
			for i := range m.tonWallet.privateKey {
				m.tonWallet.privateKey[i] = 0
			}
			m.tonWallet.privateKey = nil
		}
		m.tonWallet.mu.Unlock()
	}

	m.locked = true

	logger.Info("Wallet manager locked")
}

// IsLocked returns whether the wallet manager is locked
func (m *Manager) IsLocked() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.locked
}

// GetEVMWallet returns an EVM wallet for a chain
func (m *Manager) GetEVMWallet(chain ChainType) (*EVMWallet, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if m.locked {
		return nil, ErrWalletLocked
	}

	wallet, ok := m.evmWallets[chain]
	if !ok {
		return nil, ErrWalletNotFound
	}

	return wallet, nil
}

// GetTONWallet returns the TON wallet
func (m *Manager) GetTONWallet() (*TONWallet, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if m.locked {
		return nil, ErrWalletLocked
	}

	if m.tonWallet == nil {
		return nil, ErrWalletNotFound
	}

	return m.tonWallet, nil
}

// GetAddress returns the address for a chain
func (m *Manager) GetAddress(chain ChainType) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if chain == ChainTypeTON {
		if m.tonWallet == nil {
			return "", ErrWalletNotFound
		}
		if m.tonWallet.address == nil {
			return "", ErrWalletNotFound
		}
		return m.tonWallet.address.String(), nil
	}

	wallet, ok := m.evmWallets[chain]
	if !ok {
		return "", ErrWalletNotFound
	}

	return wallet.address.Hex(), nil
}

// GetPrivateKey returns the private key for signing (EVM)
func (m *Manager) GetPrivateKey(chain ChainType) (*ecdsa.PrivateKey, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if m.locked {
		return nil, ErrWalletLocked
	}

	wallet, ok := m.evmWallets[chain]
	if !ok {
		return nil, ErrWalletNotFound
	}

	return wallet.privateKey, nil
}

// GetTONPrivateKey returns the TON private key for signing
func (m *Manager) GetTONPrivateKey() ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if m.locked {
		return nil, ErrWalletLocked
	}

	if m.tonWallet == nil {
		return nil, ErrWalletNotFound
	}

	return m.tonWallet.privateKey, nil
}

// UpdateBalance updates a token balance
func (m *Manager) UpdateBalance(chain ChainType, token, symbol string, decimals int, balance *big.Int) error {
	return m.balanceTracker.UpdateBalance(chain, token, symbol, decimals, balance)
}

// GetBalance returns a token balance
func (m *Manager) GetBalance(chain ChainType, token string) (*Balance, bool) {
	return m.balanceTracker.GetBalance(chain, token)
}

// GetAllBalances returns all balances
func (m *Manager) GetAllBalances() map[ChainType][]*Balance {
	return m.balanceTracker.GetAllBalances()
}

// GetTotalUSD returns total balance in USD (decimal.Decimal)
func (m *Manager) GetTotalUSD() decimal.Decimal {
	return m.balanceTracker.GetTotalUSD()
}

// HasSufficientBalance checks if there's sufficient balance
func (m *Manager) HasSufficientBalance(chain ChainType, token string, amount *big.Int) bool {
	return m.balanceTracker.HasSufficientBalance(chain, token, amount)
}

// UpdateGasPrice updates gas price for a chain
func (m *Manager) UpdateGasPrice(chain ChainType, gasPrice *big.Int, baseFee, priorityFee *big.Int) error {
	return m.gasTracker.UpdateGasPrice(chain, gasPrice, baseFee, priorityFee)
}

// GetGasPrice returns current gas price for a chain
func (m *Manager) GetGasPrice(chain ChainType) (*big.Int, error) {
	return m.gasTracker.GetGasPrice(chain)
}

// GetGasInfo returns gas info for a chain
func (m *Manager) GetGasInfo(chain ChainType) (*GasInfo, bool) {
	return m.gasTracker.GetGasInfo(chain)
}

// EstimateGasCost estimates gas cost (decimal.Decimal for USD)
func (m *Manager) EstimateGasCost(chain ChainType, gasLimit uint64) (*big.Int, decimal.Decimal, error) {
	return m.gasTracker.EstimateGasCost(chain, gasLimit)
}

// IsGasPriceAcceptable checks if current gas price is acceptable
func (m *Manager) IsGasPriceAcceptable(chain ChainType) bool {
	return m.gasTracker.IsGasPriceAcceptable(chain)
}

// GetStats returns wallet statistics
func (m *Manager) GetStats() *WalletStats {
	m.mu.RLock()
	defer m.mu.RUnlock()

	stats := &WalletStats{
		TotalBalanceUSD:   m.balanceTracker.GetTotalUSD(),
		BalancesByChain:   make(map[ChainType]decimal.Decimal),
		TotalTransactions: m.stats.TotalTransactions,
		SuccessfulTxs:     m.stats.SuccessfulTxs,
		FailedTxs:         m.stats.FailedTxs,
		TotalGasSpentUSD:  m.stats.TotalGasSpentUSD,
		LastActivityAt:    m.stats.LastActivityAt,
	}

	for chain := range m.evmWallets {
		stats.BalancesByChain[chain] = m.balanceTracker.GetTotalUSDByChain(chain)
	}

	if m.tonWallet != nil {
		stats.BalancesByChain[ChainTypeTON] = m.balanceTracker.GetTotalUSDByChain(ChainTypeTON)
	}

	return stats
}

// RecordTransaction records a transaction for statistics (decimal.Decimal)
func (m *Manager) RecordTransaction(success bool, gasCostUSD decimal.Decimal) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.stats.TotalTransactions++
	if success {
		m.stats.SuccessfulTxs++
	} else {
		m.stats.FailedTxs++
	}
	m.stats.TotalGasSpentUSD = m.stats.TotalGasSpentUSD.Add(gasCostUSD)
	m.stats.LastActivityAt = time.Now()
}

// Start starts background tasks
func (m *Manager) Start() error {
	// Start balance update loop
	m.wg.Add(1)
	go m.balanceUpdateLoop()

	// Start gas update loop
	m.wg.Add(1)
	go m.gasUpdateLoop()

	logger.Info("Wallet manager started")
	return nil
}

// balanceUpdateLoop periodically refreshes balance USD values
func (m *Manager) balanceUpdateLoop() {
	defer m.wg.Done()

	interval := m.config.Trading.BalanceUpdateInterval
	if interval == 0 {
		logger.Error("BalanceUpdateInterval not configured - this is a configuration error")
		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			if err := m.balanceTracker.RefreshUSDValues(m.ctx); err != nil {
				logger.Debug("Failed to refresh balance USD values",
					logger.Err(err),
				)
			}
		}
	}
}

// gasUpdateLoop periodically logs gas info
func (m *Manager) gasUpdateLoop() {
	defer m.wg.Done()

	interval := m.config.Trading.GasUpdateInterval
	if interval == 0 {
		logger.Error("GasUpdateInterval not configured - this is a configuration error")
		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			// Just log current gas prices
			for chain, info := range m.gasTracker.GetAllGasInfo() {
				logger.Debug("Current gas price",
					logger.String("chain", string(chain)),
					logger.String("gwei", info.GasPriceGwei.String()),
					logger.String("estimated_usd", info.EstimatedUSD.String()),
				)
			}
		}
	}
}

// Stop stops the wallet manager
func (m *Manager) Stop() error {
	m.cancel()
	m.wg.Wait()

	// Lock wallets
	m.Lock()

	// Close components
	if m.keystore != nil {
		m.keystore.Close()
	}
	if m.balanceTracker != nil {
		m.balanceTracker.Close()
	}
	if m.gasTracker != nil {
		m.gasTracker.Close()
	}

	logger.Info("Wallet manager stopped")
	return nil
}

// ImportEVMKey imports an EVM private key
func (m *Manager) ImportEVMKey(chain ChainType, privateKeyHex string, password []byte) (string, error) {
	privateKey, err := crypto.HexToECDSA(privateKeyHex)
	if err != nil {
		return "", fmt.Errorf("invalid private key: %w", err)
	}

	address := crypto.PubkeyToAddress(privateKey.PublicKey)

	if err := m.keystore.StoreEVMKey(chain, privateKey, password); err != nil {
		return "", fmt.Errorf("failed to store key: %w", err)
	}

	return address.Hex(), nil
}

// ImportTONKey imports a TON private key
func (m *Manager) ImportTONKey(address string, privateKey []byte, password []byte) error {
	return m.keystore.StoreTONKey(ChainTypeTON, address, privateKey, password)
}

// ListWallets returns all wallet addresses
func (m *Manager) ListWallets() []WalletInfo {
	return m.keystore.ListKeys()
}

// GetEVMAddress returns EVM address as common.Address
func (m *Manager) GetEVMAddress(chain ChainType) (common.Address, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	wallet, ok := m.evmWallets[chain]
	if !ok {
		return common.Address{}, ErrWalletNotFound
	}

	return wallet.address, nil
}

// BalanceUpdateChan returns the balance update channel
func (m *Manager) BalanceUpdateChan() <-chan *BalanceUpdate {
	return m.balanceTracker.UpdateChan()
}

// GasUpdateChan returns the gas update channel
func (m *Manager) GasUpdateChan() <-chan *GasUpdate {
	return m.gasTracker.UpdateChan()
}
