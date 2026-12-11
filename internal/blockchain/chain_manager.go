package blockchain

import (
	"context"
	"fmt"
	"sync"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/blockchain/evm/contracts"
	"neuroarb/internal/blockchain/solana"
	"neuroarb/internal/provider"
	"neuroarb/pkg/logger"

	"go.uber.org/zap"
)

// ChainManager manages lazy initialization of blockchain clients across all chains.
// Clients are created on first access and cached for the lifetime of the manager.
type ChainManager struct {
	providerMgr *provider.ProviderManager
	ctx         context.Context

	evmClients   map[string]*evm.EVMClient
	solanaClient *solana.SolanaClient

	mu sync.Mutex
}

// NewChainManager creates a new ChainManager.
func NewChainManager(ctx context.Context, providerMgr *provider.ProviderManager) *ChainManager {
	return &ChainManager{
		providerMgr: providerMgr,
		ctx:         ctx,
		evmClients:  make(map[string]*evm.EVMClient),
	}
}

// GetEVMClient returns an EVMClient for the given chain, creating it lazily if needed.
func (cm *ChainManager) GetEVMClient(chainName string) (*evm.EVMClient, error) {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	// Return cached client.
	if client, ok := cm.evmClients[chainName]; ok {
		return client, nil
	}

	// Look up chain info from the registry.
	chainInfo := contracts.GetChainInfo(chainName)
	if chainInfo == nil {
		return nil, fmt.Errorf("unknown chain: %s", chainName)
	}

	// Get provider endpoints.
	primaryHTTP := cm.providerMgr.GetPrimaryHTTP(chainName)
	if primaryHTTP == "" {
		return nil, fmt.Errorf("no RPC endpoint configured for chain %s", chainName)
	}

	primaryWS := cm.providerMgr.GetPrimaryWS(chainName)
	backupHTTPs := cm.providerMgr.GetBackupHTTPs(chainName)

	// Create client.
	client, err := evm.NewEVMClientFromProvider(
		chainName,
		chainInfo.ChainID,
		primaryHTTP,
		primaryWS,
		backupHTTPs,
	)
	if err != nil {
		return nil, fmt.Errorf("create EVM client for %s: %w", chainName, err)
	}

	cm.evmClients[chainName] = client

	logger.Info("EVM client initialized lazily",
		zap.String("chain", chainName),
		zap.Int64("chain_id", chainInfo.ChainID),
	)

	return client, nil
}

// GetSolanaClient returns the Solana client, creating it lazily if needed.
func (cm *ChainManager) GetSolanaClient() (*solana.SolanaClient, error) {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	if cm.solanaClient != nil {
		return cm.solanaClient, nil
	}

	primaryHTTP := cm.providerMgr.GetSolanaPrimaryHTTP()
	if primaryHTTP == "" {
		return nil, fmt.Errorf("no Solana RPC endpoint configured")
	}

	primaryWS := cm.providerMgr.GetSolanaPrimaryWS()

	// Gather backup HTTP URLs from provider endpoints.
	sp := cm.providerMgr.GetSolanaProviders()
	var backupHTTPs []string
	if sp != nil && sp.Providers != nil {
		for _, ep := range sp.Providers.Endpoints {
			if ep.HTTPURL != "" && ep.HTTPURL != primaryHTTP {
				backupHTTPs = append(backupHTTPs, ep.HTTPURL)
			}
		}
	}

	client, err := solana.NewSolanaClient(cm.ctx, primaryHTTP, primaryWS, backupHTTPs)
	if err != nil {
		return nil, fmt.Errorf("create Solana client: %w", err)
	}

	cm.solanaClient = client

	logger.Info("Solana client initialized lazily")

	return client, nil
}

// GetEnabledEVMChains returns chain names that have at least one configured provider endpoint.
func (cm *ChainManager) GetEnabledEVMChains() []string {
	return cm.providerMgr.GetConfiguredEVMChains()
}

// GetAllEVMClients returns all currently initialized EVM clients.
func (cm *ChainManager) GetAllEVMClients() map[string]*evm.EVMClient {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	result := make(map[string]*evm.EVMClient, len(cm.evmClients))
	for k, v := range cm.evmClients {
		result[k] = v
	}
	return result
}

// InitializeChain eagerly initializes a specific EVM chain client.
func (cm *ChainManager) InitializeChain(chainName string) error {
	_, err := cm.GetEVMClient(chainName)
	return err
}

// InitializeAllConfigured eagerly initializes all chains that have provider endpoints.
func (cm *ChainManager) InitializeAllConfigured() error {
	chains := cm.GetEnabledEVMChains()
	for _, chain := range chains {
		if err := cm.InitializeChain(chain); err != nil {
			logger.Warn("Failed to initialize chain, will retry lazily",
				zap.String("chain", chain),
				zap.Error(err),
			)
		}
	}

	// Initialize Solana if configured.
	if cm.providerMgr.GetSolanaPrimaryHTTP() != "" {
		if _, err := cm.GetSolanaClient(); err != nil {
			logger.Warn("Failed to initialize Solana client, will retry lazily",
				zap.Error(err),
			)
		}
	}

	return nil
}

// Close closes all blockchain clients.
func (cm *ChainManager) Close() {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	for name, client := range cm.evmClients {
		if err := client.Close(); err != nil {
			logger.Error("Failed to close EVM client",
				zap.String("chain", name),
				zap.Error(err),
			)
		}
	}
	cm.evmClients = make(map[string]*evm.EVMClient)

	if cm.solanaClient != nil {
		if err := cm.solanaClient.Close(); err != nil {
			logger.Error("Failed to close Solana client",
				zap.Error(err),
			)
		}
		cm.solanaClient = nil
	}

	logger.Info("ChainManager closed")
}
