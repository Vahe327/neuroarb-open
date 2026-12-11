package app

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/ethereum/go-ethereum/common"

	"neuroarb/internal/adapters"
	"neuroarb/internal/api"
	"neuroarb/internal/api/auth"
	"neuroarb/internal/api/handlers"
	"neuroarb/internal/api/middleware"
	"neuroarb/internal/benchmark"
	"neuroarb/internal/blockchain"
	bcommon "neuroarb/internal/blockchain/common"
	"neuroarb/internal/blockchain/evm"
	evmcontracts "neuroarb/internal/blockchain/evm/contracts"
	"neuroarb/internal/blockchain/solana"
	"neuroarb/internal/blockchain/ton"
	"neuroarb/internal/brain"
	"neuroarb/internal/config"
	"neuroarb/internal/detector"
	"neuroarb/internal/discovery"
	"neuroarb/internal/executor"
	"neuroarb/internal/executor/keeper"
	"neuroarb/internal/flags"
	"neuroarb/internal/interfaces"
	"neuroarb/internal/memory"
	"neuroarb/internal/mev"
	"neuroarb/internal/models"
	"neuroarb/internal/provider"
	"neuroarb/internal/risk"
	"neuroarb/internal/sandbox"
	"neuroarb/internal/scanner"
	"neuroarb/internal/security"
	"neuroarb/internal/services"
	"neuroarb/internal/state"
	"neuroarb/internal/storage/clickhouse"
	"neuroarb/internal/storage/postgres"
	redisStorage "neuroarb/internal/storage/redis"
	"neuroarb/internal/streaming"
	"neuroarb/internal/telegram"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"

	"go.uber.org/zap"
)

// swapBatcher collects swap events and sends them in batches to Brain ML.
type swapBatcher struct {
	mlClient *brain.MLClient
	ch       chan brain.SwapMLData
	logger   *zap.Logger
}

func newSwapBatcher(mlClient *brain.MLClient, lgr *zap.Logger) *swapBatcher {
	return &swapBatcher{
		mlClient: mlClient,
		ch:       make(chan brain.SwapMLData, 5000),
		logger:   lgr,
	}
}

func (b *swapBatcher) Add(swap brain.SwapMLData) {
	select {
	case b.ch <- swap:
	default:
		// Drop oldest if full — ML can tolerate missing data
	}
}

func (b *swapBatcher) Run(ctx context.Context) {
	batch := make([]brain.SwapMLData, 0, 200)
	ticker := time.NewTicker(200 * time.Millisecond) // faster data delivery to ML
	defer ticker.Stop()

	flush := func() {
		if len(batch) == 0 {
			return
		}
		toSend := make([]brain.SwapMLData, len(batch))
		copy(toSend, batch)
		batch = batch[:0]

		processed, err := b.mlClient.FeedSwapData(ctx, toSend)
		if err != nil {
			b.logger.Debug("FeedSwapData error", zap.Error(err))
			return
		}
		if processed > 0 {
			b.logger.Debug("Fed swap data to ML",
				zap.Int32("processed", processed),
				zap.Int("sent", len(toSend)))
		}
	}

	for {
		select {
		case <-ctx.Done():
			flush()
			return
		case swap := <-b.ch:
			batch = append(batch, swap)
			if len(batch) >= 200 {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

// Ensure App implements interfaces.Application
var _ interfaces.Application = (*App)(nil)

// App is the main application orchestrator
type App struct {
	config *config.Config

	// Multi-provider infrastructure
	providerMgr       *provider.ProviderManager
	chainManager      *blockchain.ChainManager
	streamManager     *streaming.StreamManager
	yellowstoneClient *streaming.YellowstoneClient

	// Blockchain clients
	tonClient    *ton.TONClient
	evmClients   map[string]*evm.EVMClient
	solanaClient *solana.SolanaClient

	// Core services
	state              *state.StateManager
	scanner            *scanner.Scanner
	detector           *detector.Detector
	executor           *executor.Executor
	executionLoop      *executor.ExecutionLoop
	arbitrumOnchain    *executor.ArbitrumOnchainExecutor
	mevExecutor        *mev.MEVExecutor
	baseOnchain        *executor.BaseOnchainExecutor
	baseMevExecutor    *mev.MEVExecutor
	avalancheOnchain   *executor.AvalancheOnchainExecutor
	bscOnchain         *executor.BSCOnchainExecutor
	sonicOnchain       *executor.SonicOnchainExecutor
	liquidationMonitor *executor.LiquidationMonitor
	keeperManager      *keeper.KeeperManager
	riskManager        *risk.Manager
	security           *security.Checker
	apiServer          *api.Server

	// Storage
	redis        *redisStorage.Client
	clickhouse   *clickhouse.Client
	postgres     *postgres.Client
	tradeStorage *clickhouse.TradeStorage

	// V2 Discovery (PostgreSQL-based)
	poolDiscovery   *discovery.PoolDiscoveryWorker
	priorityScanner *discovery.PriorityScanner
	tokenApprover   *services.TokenDiscoveryApprover
	poolRepo        *postgres.PoolRepository
	poolWriter      *postgres.PoolWriter
	pairRepo        *postgres.ArbitragePairRepository
	tokenCheckRepo  *postgres.TokenCheckRepository

	// Balance syncer (fetches wallet balances from blockchain)
	balanceSyncer *services.BalanceSyncer

	// Token icon caching
	iconRepo    *postgres.IconRepository
	iconFetcher *services.IconFetcher

	// Neural Brain System
	brain            *brain.Brain
	brainIntegration *brain.BrainIntegration
	mlClient         *brain.MLClient
	brainMLCmd       *exec.Cmd
	swapBatcher      *swapBatcher
	shortTermMemory  *memory.ShortTermMemory
	midTermMemory    *memory.MidTermMemory
	longTermMemory   *memory.LongTermMemory
	consolidation    *memory.ConsolidationEngine
	sandbox          *sandbox.Sandbox
	evmSimulator     *sandbox.EVMSimulator
	tonSimulator     *sandbox.TONSimulator
	flagsManager     *flags.FlagsManager

	// Benchmark latency tracker
	benchTracker *benchmark.Tracker

	// Telegram alerting bot
	telegramBot *telegram.Bot

	// Metrics server reference for graceful shutdown
	metricsServer *http.Server

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// State
	running atomic.Bool
	paused  atomic.Bool

	// Startup time
	startTime time.Time

	// Brain birth time (persisted across restarts so maturity survives)
	brainBirthTime time.Time
}

// NewApp creates a new application instance
func NewApp(cfg *config.Config) (*App, error) {
	ctx, cancel := context.WithCancel(context.Background())

	app := &App{
		config:     cfg,
		evmClients: make(map[string]*evm.EVMClient),
		ctx:        ctx,
		cancel:     cancel,
	}

	return app, nil
}

// Start starts the application
func (a *App) Start() error {
	logger.Info("Starting NeuroArb application",
		logger.String("environment", a.config.App.Environment),
		logger.String("mode", a.config.Trading.Mode),
	)

	a.startTime = time.Now()

	// The gate must be configured before any component can send.
	gatePath := txgate.DefaultPath()
	if gatePath == "" {
		logger.Warn("No home directory: stops are not persisted and external bots stay blocked")
	}
	if err := txgate.Init(a.config.Trading.Mode, gatePath); err != nil {
		logger.Error("Transaction gate initialization", logger.Err(err))
	}
	if err := txgate.Check(); err != nil {
		logger.Warn("Transactions are blocked", logger.Err(err))
	}

	// Initialize components in order
	if err := a.initStorage(); err != nil {
		return fmt.Errorf("failed to initialize storage: %w", err)
	}

	if err := a.initState(); err != nil {
		return fmt.Errorf("failed to initialize state: %w", err)
	}

	if err := a.initBlockchainClients(); err != nil {
		return fmt.Errorf("failed to initialize blockchain clients: %w", err)
	}

	if err := a.initCoreServices(); err != nil {
		return fmt.Errorf("failed to initialize core services: %w", err)
	}

	// Initialize Neural Brain System
	if err := a.initNeuralBrain(); err != nil {
		return fmt.Errorf("failed to initialize neural brain: %w", err)
	}

	// Initialize benchmark latency tracker
	a.benchTracker = benchmark.NewTracker()
	logger.Info("Benchmark tracker initialized")

	if err := a.initAPIServer(); err != nil {
		return fmt.Errorf("failed to initialize API server: %w", err)
	}

	// Register benchmark endpoint on API server
	a.apiServer.SetBenchmarkTracker(a.benchTracker)

	// Store metrics server reference for graceful shutdown
	if a.config.Metrics.Enabled {
		a.metricsServer = metrics.StartServer(a.config.Metrics.Port)
		logger.Info("Metrics server started",
			logger.Int("port", a.config.Metrics.Port),
		)
	}

	// Initialize Telegram bot for real-time alerts
	if a.config.Telegram.Enabled {
		tgBot, tgErr := telegram.NewBot(a.config)
		if tgErr != nil {
			logger.Warn("Telegram bot init failed (alerts disabled)",
				logger.Err(tgErr),
			)
		} else {
			a.telegramBot = tgBot
			go tgBot.Start()
			logger.Info("Telegram bot started")
		}
	}

	// Start core services
	if err := a.startCoreServices(); err != nil {
		return fmt.Errorf("failed to start core services: %w", err)
	}

	// Start API server
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		if err := a.apiServer.Start(); err != nil {
			logger.Error("API server error", logger.Err(err))
		}
	}()
	logger.Info("API server starting", logger.Int("port", a.config.API.Port))

	a.running.Store(true)

	// Start main processing loop
	a.wg.Add(1)
	go a.mainLoop()

	// Start periodic benchmark stats logger (every 5 min)
	if a.benchTracker != nil {
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			ticker := time.NewTicker(5 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-a.ctx.Done():
					return
				case <-ticker.C:
					a.benchTracker.LogStats(logger.Get())
				}
			}
		}()
	}

	logger.Info("NeuroArb application started successfully")

	return nil
}

// initStorage initializes storage connections
func (a *App) initStorage() error {
	// Initialize Redis
	encryptionKey := a.config.GetEncryptionKey()

	redisClient, err := redisStorage.NewClient(&a.config.Storage.Redis, encryptionKey)
	if err != nil {
		logger.Warn("Failed to connect to Redis, continuing without cache",
			logger.Err(err),
		)
	} else {
		a.redis = redisClient
		logger.Info("Redis client initialized")
	}

	// Initialize ClickHouse
	chClient, err := clickhouse.NewClient(&a.config.Storage.ClickHouse)
	if err != nil {
		logger.Warn("Failed to connect to ClickHouse, continuing without analytics",
			logger.Err(err),
		)
	} else {
		a.clickhouse = chClient

		// Run migrations
		if err := chClient.Migrate(a.ctx); err != nil {
			logger.Warn("Failed to run ClickHouse migrations",
				logger.Err(err),
			)
		}

		// Initialize trade storage
		tradeStorage, err := clickhouse.NewTradeStorage(chClient)
		if err != nil {
			logger.Warn("Failed to initialize trade storage", logger.Err(err))
		} else {
			a.tradeStorage = tradeStorage
			logger.Info("Trade storage initialized")
		}
	}

	// Initialize PostgreSQL for settings, users, pools, and arbitrage pairs
	pgClient, err := postgres.NewClient(&a.config.Storage.Postgres)
	if err != nil {
		logger.Warn("Failed to connect to PostgreSQL",
			logger.Err(err),
		)
	} else {
		a.postgres = pgClient
		logger.Info("PostgreSQL client initialized")

		// Initialize V2 repositories for pool discovery
		a.poolRepo = postgres.NewPoolRepository(pgClient.DB())
		a.poolWriter = postgres.NewPoolWriter(a.poolRepo)
		a.poolWriter.Start()
		a.pairRepo = postgres.NewArbitragePairRepository(pgClient.DB())
		a.tokenCheckRepo = postgres.NewTokenCheckRepository(pgClient.DB())
		logger.Info("PostgreSQL V2 repositories initialized (pools, arbitrage_pairs, token_checks)")
	}

	return nil
}

// initState initializes the state manager
func (a *App) initState() error {
	var redisClient *redis.Client
	if a.redis != nil {
		redisClient = a.redis.GetRaw()
	}

	a.state = state.NewStateManager(redisClient)
	logger.Info("State manager initialized")

	return nil
}

// initBlockchainClients initializes blockchain clients
func (a *App) initBlockchainClients() error {
	// Initialize TON client if enabled (TON uses its own LiteClient, not ProviderManager)
	if a.config.Chains.TON.Enabled {
		tonClient, err := ton.NewTONClient(&a.config.Chains.TON)
		if err != nil {
			logger.Warn("Failed to create TON client", logger.Err(err))
		} else {
			a.tonClient = tonClient
			logger.Info("TON client initialized")
		}
	}
	// Load TON wallet from env (for real trading)
	if a.tonClient != nil && a.tonClient.GetWallet() == nil {
		tonPrivKey := os.Getenv("TON_WALLET_PRIVATE_KEY")
		if tonPrivKey != "" {
			api, apiErr := a.tonClient.GetAPI()
			if apiErr != nil {
				logger.Error("Failed to get TON API for wallet init", logger.Err(apiErr))
			} else {
				tonWallet, walletErr := ton.NewWalletFromPrivateKeyHex(tonPrivKey, api)
				if walletErr != nil {
					logger.Error("Failed to load TON wallet from env", logger.Err(walletErr))
				} else {
					a.tonClient.SetWallet(tonWallet)
					logger.Info("TON wallet loaded from TON_WALLET_PRIVATE_KEY",
						logger.String("address", tonWallet.AddressString()),
					)
				}
			}
		}
	}

	// Build set of enabled EVM chains from config (used to filter provider)
	allowedEVM := make(map[string]bool)
	for name := range a.config.Chains.GetAllEVMChains() {
		allowedEVM[name] = true
	}
	// If providers.only_evm_chains is set, restrict provider manager to these chains
	if len(a.config.Providers.OnlyEVMChains) > 0 {
		restricted := make(map[string]bool)
		for _, name := range a.config.Providers.OnlyEVMChains {
			restricted[name] = true
		}
		allowedEVM = restricted
	}
	allowedNames := make([]string, 0, len(allowedEVM))
	for name := range allowedEVM {
		allowedNames = append(allowedNames, name)
	}
	logger.Info("Enabled EVM chains from config",
		zap.Int("count", len(allowedEVM)),
		zap.Strings("chains", allowedNames),
	)

	// Initialize ProviderManager (QuickNode + GetBlock + Chainstack from env vars)
	providerMgr, err := provider.NewProviderManager(a.ctx, allowedEVM)
	if err != nil {
		logger.Warn("Failed to create provider manager, falling back to config-based RPC",
			logger.Err(err),
		)
	} else {
		a.providerMgr = providerMgr
		providerMgr.StartHealthChecks()
		logger.Info("Provider manager initialized with health checks")

		// Create ChainManager for lazy EVM/Solana client initialization
		a.chainManager = blockchain.NewChainManager(a.ctx, providerMgr)
	}

	// Initialize EVM clients via ChainManager (provider-based) or fallback to config
	if a.chainManager != nil {
		// Provider already filtered — only enabled chains remain
		enabledChains := a.chainManager.GetEnabledEVMChains()
		for _, chainName := range enabledChains {
			client, err := a.chainManager.GetEVMClient(chainName)
			if err != nil {
				logger.Warn("Failed to create EVM client from provider",
					logger.String("chain", chainName),
					logger.Err(err),
				)
				continue
			}
			a.evmClients[chainName] = client
		}

		// Remove chains disabled in config (ProviderManager doesn't check config.enabled)
		if !a.config.Chains.Base.Enabled {
			if _, ok := a.evmClients["base"]; ok {
				delete(a.evmClients, "base")
				logger.Info("Base disabled in config, removed from active clients")
			}
		}

		// Initialize Solana via ChainManager if configured
		if a.providerMgr.GetSolanaPrimaryHTTP() != "" {
			solClient, err := a.chainManager.GetSolanaClient()
			if err != nil {
				logger.Warn("Failed to create Solana client from provider", logger.Err(err))
			} else {
				a.solanaClient = solClient
			}
		}
	}

	// BSC: ALWAYS use config when IPC is available (local node has priority over provider)
	if a.config.Chains.BSC.Enabled && (a.config.Chains.BSC.RPC.IPC != "" || a.config.Chains.BSC.RPC.Primary != "") {
		bscClient, err := evm.NewEVMClient(&a.config.Chains.BSC.EVMChainConfig, "bsc")
		if err != nil {
			logger.Warn("Failed to create BSC client from config", logger.Err(err))
		} else {
			a.evmClients["bsc"] = bscClient
			if a.state != nil {
				a.state.SetChainConnected("bsc", true)
			}
			logger.Info("BSC client initialized from config (local node)")
		}
	}

	// Fallback: Initialize Arbitrum from config if not already initialized via provider
	if _, ok := a.evmClients["arbitrum"]; !ok && a.config.Chains.Arbitrum.Enabled && a.config.Chains.Arbitrum.RPC.Primary != "" {
		arbClient, err := evm.NewEVMClient(&a.config.Chains.Arbitrum, "arbitrum")
		if err != nil {
			logger.Warn("Failed to create Arbitrum client from config", logger.Err(err))
		} else {
			a.evmClients["arbitrum"] = arbClient
			logger.Info("Arbitrum client initialized from config fallback")
		}
	}

	// Base: ALWAYS use config (local node has priority over provider)
	if a.config.Chains.Base.Enabled && a.config.Chains.Base.RPC.Primary != "" {
		baseClient, err := evm.NewEVMClient(&a.config.Chains.Base, "base")
		if err != nil {
			logger.Warn("Failed to create Base client from config", logger.Err(err))
		} else {
			a.evmClients["base"] = baseClient
			logger.Info("Base client initialized from config (local node)")
		}
	}

	// Avalanche: create EVM client if chain enabled OR liquidation needs it
	if (a.config.Chains.Avalanche.Enabled || a.config.Liquidation.AvalancheEnabled) && a.config.Chains.Avalanche.RPC.Primary != "" {
		avaxClient, err := evm.NewEVMClient(&a.config.Chains.Avalanche, "avalanche")
		if err != nil {
			logger.Warn("Failed to create Avalanche client from config", logger.Err(err))
		} else {
			a.evmClients["avalanche"] = avaxClient
			if a.state != nil {
				a.state.SetChainConnected("avalanche", true)
			}
			logger.Info("Avalanche client initialized from config (local node)")
		}
	}

	// Initialize Sonic client if enabled
	if a.config.Chains.Sonic.Enabled && a.config.Chains.Sonic.RPC.Primary != "" {
		sonicClient, err := evm.NewEVMClient(&a.config.Chains.Sonic, "sonic")
		if err != nil {
			logger.Warn("Failed to create Sonic client from config", logger.Err(err))
		} else {
			a.evmClients["sonic"] = sonicClient
			if a.state != nil {
				a.state.SetChainConnected("sonic", true)
			}
			logger.Info("Sonic client initialized from config (local node)")
		}
	}

	// Load BSC wallet from env (for flash loan gas + on-chain execution)
	if bscClient, ok := a.evmClients["bsc"]; ok && bscClient.GetWallet() == nil {
		bscPrivKey := os.Getenv("BSC_WALLET_PRIVATE_KEY")
		if bscPrivKey != "" {
			bscWallet, walletErr := evm.NewWalletFromPrivateKey(bscPrivKey, bscClient.GetChainID())
			if walletErr != nil {
				logger.Error("Failed to load BSC wallet from env", logger.Err(walletErr))
			} else {
				bscClient.SetWallet(bscWallet)
				logger.Info("BSC wallet loaded from BSC_WALLET_PRIVATE_KEY",
					logger.String("address", bscWallet.Address().Hex()),
				)
			}
		}
	}

	// Load Arbitrum wallet from env (for flash loan gas + honeypot scanner calls)
	if arbClient, ok := a.evmClients["arbitrum"]; ok && arbClient.GetWallet() == nil {
		arbPrivKey := os.Getenv("ARB_WALLET_PRIVATE_KEY")
		if arbPrivKey != "" {
			arbWallet, walletErr := evm.NewWalletFromPrivateKey(arbPrivKey, arbClient.GetChainID())
			if walletErr != nil {
				logger.Error("Failed to load Arbitrum wallet from env", logger.Err(walletErr))
			} else {
				arbClient.SetWallet(arbWallet)
				logger.Info("Arbitrum wallet loaded from ARB_WALLET_PRIVATE_KEY",
					logger.String("address", arbWallet.Address().Hex()),
				)
			}
		}
	}

	// Load Base wallet from env (for flash loan gas + on-chain execution)
	if baseClient, ok := a.evmClients["base"]; ok && baseClient.GetWallet() == nil {
		basePrivKey := os.Getenv("BASE_WALLET_PRIVATE_KEY")
		if basePrivKey != "" {
			baseWallet, walletErr := evm.NewWalletFromPrivateKey(basePrivKey, baseClient.GetChainID())
			if walletErr != nil {
				logger.Error("Failed to load Base wallet from env", logger.Err(walletErr))
			} else {
				baseClient.SetWallet(baseWallet)
				logger.Info("Base wallet loaded from BASE_WALLET_PRIVATE_KEY",
					logger.String("address", baseWallet.Address().Hex()),
				)
			}
		}
	}

	// Load Avalanche wallet from env (for flash loan gas + on-chain execution)
	if avaxClient, ok := a.evmClients["avalanche"]; ok && avaxClient.GetWallet() == nil {
		avaxPrivKey := os.Getenv("AVALANCHE_WALLET_PRIVATE_KEY")
		if avaxPrivKey != "" {
			avaxWallet, walletErr := evm.NewWalletFromPrivateKey(avaxPrivKey, avaxClient.GetChainID())
			if walletErr != nil {
				logger.Error("Failed to load Avalanche wallet from env", logger.Err(walletErr))
			} else {
				avaxClient.SetWallet(avaxWallet)
				logger.Info("Avalanche wallet loaded from AVALANCHE_WALLET_PRIVATE_KEY",
					logger.String("address", avaxWallet.Address().Hex()),
				)
			}
		}
	}

	// Load Sonic wallet from env (for liquidation bot)
	if sonicClient, ok := a.evmClients["sonic"]; ok && sonicClient.GetWallet() == nil {
		sonicPrivKey := os.Getenv("SONIC_WALLET_PRIVATE_KEY")
		if sonicPrivKey != "" {
			sonicWallet, walletErr := evm.NewWalletFromPrivateKey(sonicPrivKey, sonicClient.GetChainID())
			if walletErr != nil {
				logger.Error("Failed to load Sonic wallet from env", logger.Err(walletErr))
			} else {
				sonicClient.SetWallet(sonicWallet)
				logger.Info("Sonic wallet loaded from SONIC_WALLET_PRIVATE_KEY",
					logger.String("address", sonicWallet.Address().Hex()),
				)
			}
		}
	}

	// Connect Arbitrum sequencer for direct TX submission (bypasses load balancers)
	if arbClient, ok := a.evmClients["arbitrum"]; ok && !arbClient.HasSequencer() {
		seqURL := a.config.Chains.Arbitrum.RPC.SequencerURL
		if seqURL != "" {
			if seqErr := arbClient.SetSequencerURL(seqURL); seqErr != nil {
				logger.Warn("Failed to connect to Arbitrum sequencer",
					logger.String("url", seqURL),
					logger.Err(seqErr),
				)
			}
		}
	}

	// Connect Base sequencer for direct TX submission (bypasses load balancers)
	if baseClient, ok := a.evmClients["base"]; ok && !baseClient.HasSequencer() {
		// Try legacy Base config first, then dynamic EVM config
		baseCfg, hasCfg := a.config.Chains.GetEVMChainConfig("base")
		if hasCfg && baseCfg.RPC.SequencerURL != "" {
			if seqErr := baseClient.SetSequencerURL(baseCfg.RPC.SequencerURL); seqErr != nil {
				logger.Warn("Failed to connect to Base sequencer",
					logger.String("url", baseCfg.RPC.SequencerURL),
					logger.Err(seqErr),
				)
			}
		} else {
			// Hardcoded fallback — Base mainnet sequencer is always at this URL
			const baseSequencerURL = "https://mainnet-sequencer.base.org"
			if seqErr := baseClient.SetSequencerURL(baseSequencerURL); seqErr != nil {
				logger.Warn("Failed to connect to Base sequencer (fallback)",
					logger.String("url", baseSequencerURL),
					logger.Err(seqErr),
				)
			}
		}
	}

	// Fallback: Initialize Solana from config if not already initialized via provider
	if a.solanaClient == nil && a.config.Chains.Solana.Enabled && a.config.Chains.Solana.RPC.Primary != "" {
		solanaClient, err := solana.NewSolanaClient(
			a.ctx,
			a.config.Chains.Solana.RPC.Primary,
			a.config.Chains.Solana.RPC.WSPrimary,
			a.config.Chains.Solana.RPC.Backup,
		)
		if err != nil {
			logger.Warn("Failed to create Solana client from config", logger.Err(err))
		} else {
			a.solanaClient = solanaClient
			logger.Info("Solana client initialized from config fallback")
		}
	}

	// Initialize StreamManager for QuickNode Streams (push-based price updates)
	if a.config.Streaming.Enabled {
		a.streamManager = streaming.NewStreamManager(
			a.ctx,
			streaming.StreamHandlerFunc(func(event *streaming.StreamEvent) error {
				// Forward stream events to state manager for price updates.
				// The scanner will pick up these updates via the state.
				if a.state != nil && event.Reserve0 != nil && event.Reserve1 != nil {
					a.state.UpdateReservesFromStream(
						event.Chain,
						event.DEX,
						event.Pool.Hex(),
						event.Reserve0,
						event.Reserve1,
						event.BlockNum,
					)
				}
				return nil
			}),
			a.config.Streaming.ReconnectInterval,
			a.config.Streaming.MaxReconnectAttempts,
		)

		// Start streams for all configured EVM chains
		var chainNames []string
		for name := range a.evmClients {
			chainNames = append(chainNames, name)
		}
		a.streamManager.StartAllConfigured(chainNames)
	}

	// Initialize Yellowstone client for Solana streaming (Raydium + Orca)
	if a.config.Streaming.Enabled && a.config.Streaming.Yellowstone.Enabled && a.state != nil {
		ysEndpoint := os.Getenv("QUICKNODE_YELLOWSTONE_ENDPOINT")
		ysToken := os.Getenv("QUICKNODE_YELLOWSTONE_TOKEN")

		if ysEndpoint != "" && ysToken != "" {
			handler := streaming.YellowstoneHandlerFunc(func(update *streaming.SolanaAccountUpdate) error {
				return a.handleYellowstoneUpdate(update)
			})

			a.yellowstoneClient = streaming.NewYellowstoneClient(
				a.ctx,
				ysEndpoint,
				ysToken,
				a.config.Streaming.Yellowstone.CommitmentLevel,
				handler,
				a.config.Streaming.ReconnectInterval,
				a.config.Streaming.MaxReconnectAttempts,
			)

			// Subscribe to Raydium AMM V4 and Orca Whirlpool programs
			programIDs := []string{
				"675kPX9MHTjS2zt1qfr1NYHuzeLXfQM9H24wFSUt1Mp8", // Raydium AMM V4
				"whirLbMiicVdio4qvUfM5KAg6Ct8VwpYzGff3uctyCc",  // Orca Whirlpool
			}

			if err := a.yellowstoneClient.Start(programIDs); err != nil {
				logger.Warn("Failed to start Yellowstone client",
					logger.Err(err),
				)
				a.yellowstoneClient = nil
			} else {
				logger.Info("Yellowstone client started for Solana streaming",
					logger.Int("programs", len(programIDs)),
				)
			}
		} else {
			logger.Info("Yellowstone disabled: QUICKNODE_YELLOWSTONE_ENDPOINT or TOKEN not set")
		}
	}

	logger.Info("Blockchain clients initialized",
		logger.Int("evm_chains", len(a.evmClients)),
		logger.Bool("solana", a.solanaClient != nil),
		logger.Bool("ton", a.tonClient != nil),
		logger.Bool("streaming", a.streamManager != nil),
		logger.Bool("yellowstone", a.yellowstoneClient != nil),
	)

	return nil
}

// initCoreServices initializes core trading services
func (a *App) initCoreServices() error {
	// Initialize security checker (with batch scanner if repos available)
	a.security = security.NewChecker(a.config, a.evmClients, a.poolRepo, a.tokenCheckRepo)
	logger.Info("Security checker initialized")

	// Initialize scanner for price feeds
	a.scanner = scanner.NewScanner(a.config, a.tonClient, a.evmClients, a.solanaClient, a.state)
	logger.Info("Price scanner initialized")

	// Initialize risk manager
	a.riskManager = risk.NewManager(a.config, a.state)

	// Wire ClickHouse persistence for daily stats
	if a.clickhouse != nil {
		riskStorage, riskStorageErr := clickhouse.NewRiskStatsStorage(a.clickhouse)
		if riskStorageErr != nil {
			logger.Error("Failed to init risk stats storage, daily stats will be memory-only",
				logger.Err(riskStorageErr),
			)
		} else {
			persistence := adapters.NewRiskPersistenceAdapter(
				// save closure: risk.PersistentDailyState -> clickhouse.RiskDailyState
				func(ctx context.Context, state *risk.PersistentDailyState) error {
					return riskStorage.SaveState(ctx, &clickhouse.RiskDailyState{
						Date:              state.Date,
						TradesExecuted:    state.TradesExecuted,
						TradesSuccessful:  state.TradesSuccessful,
						TradesFailed:      state.TradesFailed,
						VolumeUSD:         state.VolumeUSD,
						ProfitUSD:         state.ProfitUSD,
						LossUSD:           state.LossUSD,
						NetPnLUSD:         state.NetPnLUSD,
						GasCostUSD:        state.GasCostUSD,
						WinRate:           state.WinRate,
						ConsecutiveLosses: state.ConsecutiveLosses,
						ConsecutiveWins:   state.ConsecutiveWins,
						PeakPnL:           state.PeakPnL,
						Drawdown:          state.Drawdown,
						MaxDrawdown:       state.MaxDrawdown,
						CircuitBreakerOn:  state.CircuitBreakerOn,
						CircuitBreakerEnd: state.CircuitBreakerEnd,
					})
				},
				// load closure: clickhouse.RiskDailyState -> risk.PersistentDailyState
				func(ctx context.Context) (*risk.PersistentDailyState, error) {
					ch, err := riskStorage.LoadTodayState(ctx)
					if err != nil || ch == nil {
						return nil, err
					}
					return &risk.PersistentDailyState{
						Date:              ch.Date,
						TradesExecuted:    ch.TradesExecuted,
						TradesSuccessful:  ch.TradesSuccessful,
						TradesFailed:      ch.TradesFailed,
						VolumeUSD:         ch.VolumeUSD,
						ProfitUSD:         ch.ProfitUSD,
						LossUSD:           ch.LossUSD,
						NetPnLUSD:         ch.NetPnLUSD,
						GasCostUSD:        ch.GasCostUSD,
						WinRate:           ch.WinRate,
						ConsecutiveLosses: ch.ConsecutiveLosses,
						ConsecutiveWins:   ch.ConsecutiveWins,
						PeakPnL:           ch.PeakPnL,
						Drawdown:          ch.Drawdown,
						MaxDrawdown:       ch.MaxDrawdown,
						CircuitBreakerOn:  ch.CircuitBreakerOn,
						CircuitBreakerEnd: ch.CircuitBreakerEnd,
					}, nil
				},
			)
			a.riskManager.SetPersistence(persistence)
			logger.Info("Risk manager persistence enabled (ClickHouse)")
		}
	}
	logger.Info("Risk manager initialized")

	// Initialize detector
	det := detector.NewDetector(a.config, a.state)
	if a.tradeStorage != nil {
		storageAdapter := adapters.NewOpportunityStorageAdapter(a.tradeStorage)
		det.SetStorage(storageAdapter)
	}
	// Connect security checker to detector for honeypot filtering
	if a.security != nil {
		securityAdapter := adapters.NewSecurityAdapter(a.security)
		det.SetSecurityChecker(securityAdapter)
	}
	a.detector = det
	logger.Info("Opportunity detector initialized")

	// NOTE: permanent blacklist checker is connected below after avalancheOnchain is created (line ~1006).

	// Connect scanner to detector for arbitrage pair registration
	if a.scanner != nil && a.detector != nil {
		a.scanner.SetDetector(a.detector)
	}

	// Wire honeypot deactivation: when batch scanner finds a honeypot,
	// remove its pools from scanner targets and detector pairs
	if a.security != nil && a.scanner != nil && a.detector != nil {
		a.security.SetPoolsDeactivatedHandler(func(chain, token string) {
			removedTargets := a.scanner.RemoveTargetsByToken(chain, token)
			removedPairs := a.detector.RemovePairsByToken(chain, token)
			// Propagate to Avalanche executor's permanent blacklist
			if chain == "avalanche" && a.avalancheOnchain != nil {
				a.avalancheOnchain.BlacklistTokenExternal(token)
			}
			// Propagate to BSC executor's permanent blacklist
			if chain == "bsc" && a.bscOnchain != nil {
				a.bscOnchain.BlacklistTokenExternal(token)
			}
			// Persist to DB: mark all pools containing this token as honeypot
			if a.poolRepo != nil {
				go func() {
					dbCtx, dbCancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer dbCancel()
					affected, dbErr := a.poolRepo.MarkPoolsByTokenAsHoneypot(dbCtx, chain, token, "runtime_honeypot_detection", 0, 0)
					if dbErr != nil {
						logger.Warn("Failed to mark pools as honeypot in DB",
							logger.String("chain", chain),
							logger.String("token", token),
							logger.Err(dbErr),
						)
					} else if affected > 0 {
						logger.Info("Marked pools as honeypot in DB",
							logger.String("chain", chain),
							logger.String("token", token),
							logger.Int64("affected_pools", affected),
						)
					}
				}()
			}
			if removedTargets > 0 || removedPairs > 0 {
				logger.Info("Honeypot/tax token removed from scanning",
					logger.String("chain", chain),
					logger.String("token", token),
					logger.Int("targets_removed", removedTargets),
					logger.Int("pairs_removed", removedPairs),
				)
			}
		})
	}

	// Initialize executor (sandbox=nil at this point, set later in initNeuralBrain via SetSandbox)
	exec, err := executor.NewExecutor(a.config, a.state, a.tonClient, a.evmClients, nil)
	if err != nil {
		logger.Warn("Failed to initialize executor", logger.Err(err))
	} else {
		a.executor = exec
		logger.Info("Trade executor initialized")

		// Pre-seed contract approval caches to avoid on-chain RPC calls during trades.
		// The configure_arbitrum_contract script already approved all routers/tokens at startup,
		// so we just need to tell the cache about them.
		for chain := range a.config.Executor.ContractAddresses {
			exec.PreloadContractApprovals(chain)
		}
	}

	// Initialize Arbitrum on-chain executor (block-by-block flash arbitrage)
	if a.config.Executor.Mode == config.ExecutorModeOnchain && a.executor != nil {
		contractAddr := a.config.Executor.ArbitrumFlashBotAddress
		if contractAddr != "" {
			onchain, err := executor.NewArbitrumOnchainExecutor(a.executor, contractAddr, a.config)
			if err != nil {
				logger.Warn("Failed to initialize Arbitrum on-chain executor", logger.Err(err))
			} else {
				a.arbitrumOnchain = onchain
				if a.benchTracker != nil {
					onchain.SetBenchmarkTracker(a.benchTracker)
				}
				logger.Info("Arbitrum on-chain executor initialized",
					logger.String("contract", contractAddr),
				)
			}
		} else {
			logger.Warn("Executor mode is 'onchain' but arbitrum_flash_bot_address is not set")
		}
	}

	// Initialize Base on-chain executor (block-by-block flash arbitrage on Base L2)
	if a.config.Executor.Mode == config.ExecutorModeOnchain && a.executor != nil {
		baseContractAddr := a.config.Executor.BaseFlashBotAddress
		if baseContractAddr != "" {
			baseOnchain, err := executor.NewBaseOnchainExecutor(a.executor, baseContractAddr, a.config)
			if err != nil {
				logger.Warn("Failed to initialize Base on-chain executor", logger.Err(err))
			} else {
				a.baseOnchain = baseOnchain
				if a.benchTracker != nil {
					baseOnchain.SetBenchmarkTracker(a.benchTracker)
				}
				logger.Info("Base on-chain executor initialized",
					logger.String("contract", baseContractAddr),
				)
			}
		} else {
			// Warn instead of Info so operators notice missing config in onchain mode
			logger.Warn("Base on-chain executor DISABLED: base_flash_bot_address not set in config. " +
				"Deploy the FlashBot contract and set BASE_FLASH_BOT_ADDRESS in .env to enable Base execution.")
		}
	}

	// Initialize Avalanche on-chain executor (block-by-block flash arbitrage on Avalanche C-Chain)
	// DISABLED: Avalanche arbitrage is handled by the Rust bot.
	// Go only provides Avalanche EVM client for liquidation.
	if false && a.config.Executor.Mode == config.ExecutorModeOnchain && a.executor != nil {
		avaxContractAddr := a.config.Executor.AvalancheFlashBotAddress
		if avaxContractAddr != "" {
			// Validate that the flash bot contract is actually deployed on Avalanche C-Chain.
			// The configured address may be a copy-paste from another chain (e.g. Base).
			// If not deployed, all executions will revert, wasting gas.
			contractDeployed := false
			if avaxEVMClient, ok := a.evmClients["avalanche"]; ok && avaxEVMClient != nil {
				ethClient, clientErr := avaxEVMClient.GetClient()
				if clientErr != nil {
					logger.Error("Avalanche flash bot validation: failed to get EVM client",
						logger.String("contract", avaxContractAddr),
						logger.Err(clientErr),
					)
				} else {
					codeCtx, codeCancel := context.WithTimeout(context.Background(), 10*time.Second)
					code, codeErr := ethClient.CodeAt(codeCtx, common.HexToAddress(avaxContractAddr), nil)
					codeCancel()
					if codeErr != nil {
						logger.Error("Avalanche flash bot validation: eth_getCode RPC call failed — cannot verify contract deployment",
							logger.String("contract", avaxContractAddr),
							logger.Err(codeErr),
						)
					} else if len(code) == 0 {
						logger.Error("CRITICAL: Avalanche flash bot contract has NO CODE at configured address — "+
							"contract is NOT deployed on Avalanche C-Chain. All executions will revert! "+
							"Deploy the contract or update avalanche_flash_bot_address in config.",
							logger.String("contract", avaxContractAddr),
						)
					} else {
						contractDeployed = true
						logger.Info("Avalanche flash bot contract verified: code present on-chain",
							logger.String("contract", avaxContractAddr),
							logger.Int("code_size", len(code)),
						)
					}
				}
			} else {
				logger.Warn("Avalanche flash bot validation: no EVM client available — skipping contract deployment check",
					logger.String("contract", avaxContractAddr),
				)
			}

			avaxOnchain, err := executor.NewAvalancheOnchainExecutor(a.executor, avaxContractAddr, a.config)
			if err != nil {
				logger.Warn("Failed to initialize Avalanche on-chain executor", logger.Err(err))
			} else {
				if !contractDeployed {
					logger.Warn("Avalanche on-chain executor initialized but contract deployment NOT verified — "+
						"executions may revert. Check avalanche_flash_bot_address config.",
						logger.String("contract", avaxContractAddr),
					)
				}
				a.avalancheOnchain = avaxOnchain
				// Wire AvalancheOnchainExecutor to regular Executor
				// so detector opportunities in onchain mode get forwarded
				a.executor.SetAvalancheOnchain(avaxOnchain)
				// Wire honeypot detection: when executor detects honeypot tokens during
				// detector-forwarded opportunity execution, remove them from detector + scanner.
				if a.detector != nil {
					avaxOnchain.SetHoneypotDetectedHandler(func(chain string, tokenAddrs []string) {
						for _, addr := range tokenAddrs {
							removed := a.detector.RemovePairsByToken(chain, addr)
							if removed > 0 {
								logger.Info("Honeypot detected by executor — removed from detector",
									logger.String("chain", chain),
									logger.String("token", addr),
									logger.Int("pairs_removed", removed),
								)
							}
							if a.scanner != nil {
								a.scanner.RemoveTargetsByToken(chain, addr)
							}
						}
					})
				}
				if a.benchTracker != nil {
					avaxOnchain.SetBenchmarkTracker(a.benchTracker)
				}
				// Connect permanent blacklist from onchain executor to detector.
				// Must be done HERE (not earlier) because a.avalancheOnchain is nil until line ~984.
				if a.detector != nil {
					a.detector.SetTokenBlacklistChecker(func(chain, token string) bool {
						return avaxOnchain.IsTokenBlacklisted(token)
					})
				}

				logger.Info("Avalanche on-chain executor initialized",
					logger.String("contract", avaxContractAddr),
					logger.Bool("contract_verified", contractDeployed),
				)
			}
		} else {
			// Warn instead of Info so operators notice missing config in onchain mode
			logger.Warn("Avalanche on-chain executor DISABLED: avalanche_flash_bot_address not set in config. " +
				"Deploy the FlashBot contract and set AVALANCHE_FLASH_BOT_ADDRESS in .env to enable Avalanche execution.")
		}
	}

	// Initialize BSC on-chain executor (block-by-block flash arbitrage on BSC)
	if a.config.Chains.BSC.Enabled && a.config.Executor.Mode == config.ExecutorModeOnchain && a.executor != nil {
		bscContractAddr := a.config.Executor.BSCFlashBotAddress
		if bscContractAddr != "" {
			bscOnchain, err := executor.NewBSCOnchainExecutor(a.executor, bscContractAddr, a.config)
			if err != nil {
				logger.Warn("Failed to initialize BSC on-chain executor", logger.Err(err))
			} else {
				a.bscOnchain = bscOnchain
				a.executor.SetBSCOnchain(bscOnchain)

				// Wire comprehensive token safety checker — blocks honeypots, high-tax tokens,
				// tokens that can't buy/sell, and low safety score tokens.
				if a.security != nil {
					bscOnchain.SetTokenSafetyChecker(func(chain, token string) (bool, string) {
						result, found := a.security.CheckTokenFast(chain, token)
						if !found {
							// Block unknown tokens until honeypot scanner checks them.
							// Was: return false (safe) → allowed honeypots to execute before scan.
							return true, "unknown_not_scanned"
						}
						// Use comprehensive IsSafe: honeypot + tax + canBuy/canSell + safetyScore
						if a.security.IsSafe(result) {
							return false, "" // Token is safe
						}
						// Build detailed reason
						if result.IsHoneypot {
							return true, "honeypot"
						}
						if !result.CanBuy {
							return true, "cannot_buy"
						}
						if !result.CanSell {
							return true, "cannot_sell"
						}
						if result.BuyTax.GreaterThan(decimal.NewFromFloat(5)) {
							return true, fmt.Sprintf("high_buy_tax:%s%%", result.BuyTax.StringFixed(1))
						}
						if result.SellTax.GreaterThan(decimal.NewFromFloat(5)) {
							return true, fmt.Sprintf("high_sell_tax:%s%%", result.SellTax.StringFixed(1))
						}
						return true, "low_safety_score"
					})
				}

				// Wire token tax callback — low-tax tokens feed tax into simulation
				if a.security != nil {
					a.security.SetOnTokenTaxDetected(func(chain, token string, buyTaxBps, sellTaxBps uint16) {
						if chain == "bsc" && a.bscOnchain != nil {
							a.bscOnchain.SetTokenTax(token, buyTaxBps, sellTaxBps)
						}
					})
				}

				logger.Info("BSC on-chain executor initialized",
					logger.String("contract", bscContractAddr),
				)
			}
		} else {
			logger.Info("BSC on-chain executor DISABLED: bsc_flash_bot_address not set in config")
		}
	}

	// Initialize Sonic on-chain executor (block-by-block flash arbitrage on Sonic)
	// DISABLED: Sonic arbitrage is handled by the Rust bot.
	// Go only provides Sonic EVM client for liquidation.
	if false && a.config.Chains.Sonic.Enabled && a.config.Executor.Mode == config.ExecutorModeOnchain && a.executor != nil {
		sonicContractAddr := a.config.Executor.SonicFlashBotAddress
		if sonicContractAddr != "" {
			sonicOnchain, err := executor.NewSonicOnchainExecutor(a.executor, sonicContractAddr, a.config)
			if err != nil {
				logger.Warn("Failed to initialize Sonic on-chain executor", logger.Err(err))
			} else {
				a.sonicOnchain = sonicOnchain
				a.executor.SetSonicOnchain(sonicOnchain)
				logger.Info("Sonic on-chain executor initialized",
					logger.String("contract", sonicContractAddr),
				)
			}
		} else {
			logger.Info("Sonic on-chain executor DISABLED: sonic_flash_bot_address not set in config")
		}
	}

	// Initialize Liquidation Monitor (lending protocol liquidation on BSC + Avalanche)
	if a.config.Liquidation.Enabled && a.config.Executor.Mode == config.ExecutorModeOnchain && a.executor != nil {
		liqMonitor, err := executor.NewLiquidationMonitor(a.executor, a.config)
		if err != nil {
			logger.Warn("[LIQUIDATION] Failed to initialize liquidation monitor", logger.Err(err))
		} else {
			a.liquidationMonitor = liqMonitor
			logger.Info("[LIQUIDATION] Monitor initialized",
				logger.Bool("bsc", a.config.Liquidation.BSCEnabled),
				logger.Bool("avalanche", a.config.Liquidation.AvalancheEnabled),
			)
		}
	}

	// Create and start execution loop (automated flash loan trading)
	if a.config.ExecutionLoop.Enabled && a.executor != nil {
		a.executionLoop = executor.NewExecutionLoop(
			a.executor,
			a.state,
			a.mlClient, // may be nil
			a.config.Executor.ContractAddresses,
		)

		// Balancer flash-loan token cache (prevents invalid flash token selection)
		if a.poolRepo != nil && a.postgres != nil {
			tokenRepo := postgres.NewBalancerTokenRepository(a.postgres.DB())
			cache := services.NewBalancerTokenCache(a.poolRepo, tokenRepo, time.Minute)
			balancerChains := []string{"arbitrum"}
			if a.config.Chains.Base.Enabled {
				balancerChains = append(balancerChains, "base")
			}
			if a.config.Chains.Avalanche.Enabled {
				balancerChains = append(balancerChains, "avalanche")
			}
			cache.Start(context.Background(), balancerChains)
			a.executionLoop.SetBalancerTokenCache(cache)
		}

		// Apply config
		a.executionLoop.SetConfig(
			decimal.NewFromFloat(a.config.ExecutionLoop.MinProfitUSD),
			decimal.NewFromFloat(a.config.ExecutionLoop.MaxDailyGasLossUSD),
			a.config.ExecutionLoop.CircuitBreakerMax,
			a.config.ExecutionLoop.CircuitBreakerPause,
			decimal.NewFromFloat(a.config.ExecutionLoop.MaxFlashAmountUSD),
			decimal.NewFromFloat(a.config.ExecutionLoop.MinFlashAmountUSD),
		)

		// Register execution callback on detector
		if a.detector != nil {
			a.detector.SetExecutionCallback(func(opp *detector.Opportunity) {
				a.executionLoop.Submit(opp)
			})
		}

		a.executionLoop.SetTradingMode(txgate.Mode())
		a.executionLoop.Start()

		// TokenDiscoveryApprover DISABLED — approvals now happen only during trade execution
		// to avoid wasting gas on approve txs when there are no profitable opportunities.
		// if a.poolRepo != nil {
		// 	a.tokenApprover = services.NewTokenDiscoveryApprover(a.poolRepo, a.executor, 5*time.Minute)
		// 	a.tokenApprover.Start(context.Background(), "arbitrum")
		// }

		// Count active chains
		activeChains := 0
		for _, addr := range a.config.Executor.ContractAddresses {
			if addr != "" {
				activeChains++
			}
		}
		logger.Info("Execution loop started",
			logger.Int("active_chains", activeChains),
			logger.String("min_profit_usd", decimal.NewFromFloat(a.config.ExecutionLoop.MinProfitUSD).String()),
			logger.String("mode", func() string {
				if activeChains > 0 {
					return "LIVE TRADING"
				}
				return "DRY RUN (no contract addresses)"
			}()),
		)
	}

	// Initialize V2 Pool Discovery (PostgreSQL-based)
	if a.poolRepo != nil && a.pairRepo != nil {
		a.poolDiscovery = discovery.NewPoolDiscoveryWorker(a.config, a.poolRepo, a.pairRepo)
		if a.poolWriter != nil {
			a.poolDiscovery.SetPoolWriter(a.poolWriter)
		}
		a.priorityScanner = discovery.NewPriorityScanner(a.config, a.poolRepo, a.pairRepo)
		logger.Info("V2 Pool Discovery and Priority Scanner initialized")
	}

	// Initialize Balance Syncer (fetches wallet balances from blockchain)
	a.balanceSyncer = services.NewBalanceSyncer(
		a.postgres,
		a.state,
		a.tonClient,
		a.evmClients,
	)
	// Connect Redis for balance caching (fast reads)
	if a.redis != nil {
		a.balanceSyncer.SetRedisClient(a.redis.GetRaw())
	}
	logger.Info("Balance syncer initialized")

	return nil
}

// initNeuralBrain initializes the neural brain system
func (a *App) initNeuralBrain() error {
	logger.Info("Initializing Neural Brain System...")

	// Initialize Short-term Memory (RAM with TTL)
	shortTermConfig := &memory.ShortTermConfig{
		DefaultTTL:      30 * time.Minute,
		CleanupInterval: 5 * time.Minute,
		MaxPrices:       1000000,
		MaxTrades:       100000,
		MaxArbitrages:   50000,
	}
	a.shortTermMemory = memory.NewShortTermMemory(shortTermConfig)
	a.shortTermMemory.Start(a.ctx)
	logger.Info("Short-term memory initialized")

	// Initialize Mid-term Memory (PostgreSQL) if postgres is available
	if a.postgres != nil {
		midTermConfig := &memory.MidTermConfig{
			RetentionDays: 7,
			CleanupHour:   3,
			BatchSize:     1000,
			QueryTimeout:  30 * time.Second,
		}
		a.midTermMemory = memory.NewMidTermMemory(a.postgres.DB(), midTermConfig)
		if err := a.midTermMemory.Initialize(a.ctx); err != nil {
			logger.Warn("Failed to initialize mid-term memory", logger.Err(err))
		} else {
			logger.Info("Mid-term memory initialized")
		}
	}

	// Initialize Long-term Memory (ClickHouse)
	if a.clickhouse != nil {
		longTermConfig := &memory.LongTermConfig{
			BatchSize:    1000,
			QueryTimeout: 60 * time.Second,
		}
		a.longTermMemory = memory.NewLongTermMemory(a.clickhouse.GetDB(), longTermConfig)
		if a.longTermMemory != nil {
			if err := a.longTermMemory.Initialize(a.ctx); err != nil {
				logger.Warn("Failed to initialize long-term memory", logger.Err(err))
				a.longTermMemory = nil // Disable if failed
			} else {
				logger.Info("Long-term memory initialized (ClickHouse)")
			}
		}
	}

	// Initialize Memory Consolidation Engine
	if a.shortTermMemory != nil && a.midTermMemory != nil {
		consolidationConfig := &memory.ConsolidationConfig{
			ShortToMidInterval:           5 * time.Minute,
			MidToLongInterval:            1 * time.Hour,
			PriceBatchSize:               10000,
			TradeBatchSize:               1000,
			ArbitrageBatchSize:           500,
			NodeBatchSize:                500,
			EnablePriceConsolidation:     true,
			EnableTradeConsolidation:     true,
			EnableArbitrageConsolidation: true,
			EnableNodeConsolidation:      true,
		}
		a.consolidation = memory.NewConsolidationEngine(a.shortTermMemory, a.midTermMemory, a.longTermMemory, consolidationConfig)
		if err := a.consolidation.Start(a.ctx); err != nil {
			logger.Warn("Failed to start consolidation engine", logger.Err(err))
		} else {
			logger.Info("Memory consolidation engine initialized")
		}
	}

	// Initialize Brain Configuration
	// NOTE: LearningRate, DecayRate etc. are float64 in brain.BrainConfig.
	// These are non-financial neural network tuning params, not money values.
	// Financial fields (MaxTradeUSD, MinProfitUSD, MaxSlippagePct) use decimal.Decimal correctly.

	// Load persisted birth time (so maturity stage survives restarts)
	birthTimePath := "data/brain_birth.json"
	brainBirthTime, btErr := brain.LoadBirthTime(birthTimePath)
	if btErr != nil {
		logger.Warn("Failed to load brain birth time, using current time", logger.Err(btErr))
	}
	if brainBirthTime.IsZero() {
		brainBirthTime = time.Now()
		if saveErr := brain.SaveBirthTime(birthTimePath, brainBirthTime); saveErr != nil {
			logger.Warn("Failed to save brain birth time", logger.Err(saveErr))
		} else {
			logger.Info("Brain birth time saved (first run)", logger.String("birth_time", brainBirthTime.String()))
		}
	} else {
		logger.Info("Brain birth time loaded from file",
			logger.String("birth_time", brainBirthTime.String()),
			logger.Float64("age_hours", time.Since(brainBirthTime).Hours()),
		)
	}

	// Store birth time in App for persistence on shutdown
	a.brainBirthTime = brainBirthTime

	brainConfig := &brain.BrainConfig{
		MaturityStage:    brain.GetMaturityFromAge(brainBirthTime),
		BirthTime:        brainBirthTime,
		LearningRate:     0.05,
		DecayRate:        0.001,
		LifeForceDecay:   0.001,
		BirthThreshold:   0.7,
		DeathThreshold:   0.1,
		MaxNodes:         100000,
		MaxConnections:   500000,
		MaxTradeUSD:      a.config.Trading.MaxTradeUSD,
		MinProfitUSD:     a.config.Trading.MinProfitUSDDecimal(),
		MaxSlippagePct:   a.config.Trading.MaxSlippagePctDecimal(),
		AutoTradeEnabled: false,
		SimulationOnly:   true, // Start in simulation mode
	}

	// Create default user flags
	userFlags := &brain.UserFlags{
		MaxTradeUSD:     a.config.Trading.MaxTradeUSD,
		MaxDailyLossUSD: a.config.Trading.MaxDailyLossUSD,
		SwapAccessLevel: int(flags.SwapAccessApprove), // Require approval
	}

	// Create Brain
	a.brain = brain.NewBrain(brainConfig, userFlags)
	if err := a.brain.Start(a.ctx); err != nil {
		logger.Warn("Failed to start brain", logger.Err(err))
	} else {
		logger.Info("Neural Brain started")
	}

	// Create Brain Integration layer
	a.brainIntegration = brain.NewBrainIntegration(a.brain)

	// Start Python Brain ML process (skip if already running via start.sh)
	if _, err := os.Stat("/tmp/neuroarb_brain.sock"); err != nil {
		// Socket doesn't exist — start brain_ml ourselves
		if startErr := a.startBrainML(a.ctx); startErr != nil {
			logger.Warn("Failed to start Brain ML Python process, continuing without ML",
				logger.Err(startErr),
			)
		}
	} else {
		logger.Info("Brain ML socket already exists, skipping internal startup (managed by start.sh)")
	}

	// Create ML Client (gRPC connection to Python Brain ML)
	mlLogger := logger.NewNamed("ml_client")
	a.mlClient = brain.NewMLClient("/tmp/neuroarb_brain.sock", "localhost:50051", mlLogger)

	// Connect to ML service (non-blocking, uses graceful degradation if unavailable)
	if err := a.mlClient.Connect(a.ctx); err != nil {
		logger.Warn("Failed to connect ML client, ML features degraded",
			logger.Err(err),
		)
	} else {
		logger.Info("ML client connected to Brain ML Python process",
			logger.Bool("connected", a.mlClient.IsConnected()),
		)
	}

	// Initialize swap batcher for feeding swap data to ML
	if a.mlClient != nil {
		a.swapBatcher = newSwapBatcher(a.mlClient, logger.NewNamed("swap_batcher"))
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			a.swapBatcher.Run(a.ctx)
		}()
		logger.Info("Swap batcher started for ML swap data feeding")
	}

	// Initialize Sandbox for trade simulation
	sandboxConfig := &sandbox.SandboxConfig{
		MaxConcurrentSims:  10,
		SimTimeout:         30 * time.Second,
		MaxQueueSize:       1000,
		RequireValidation:  true,
		MaxSlippageAllowed: decimal.NewFromFloat(5.0),
		MinProfitRequired:  decimal.NewFromFloat(1.0),
		GasPriceMultiplier: decimal.NewFromFloat(1.1),
		GasLimitMultiplier: decimal.NewFromFloat(1.2),
		CacheResults:       true,
		CacheTTL:           5 * time.Second,
	}
	a.sandbox = sandbox.NewSandbox(sandboxConfig)
	if err := a.sandbox.Start(a.ctx); err != nil {
		logger.Warn("Failed to start sandbox", logger.Err(err))
	} else {
		logger.Info("Sandbox initialized")
	}

	// Wire sandbox to executor (executor created before sandbox in init order)
	if a.executor != nil && a.sandbox != nil {
		a.executor.SetSandbox(a.sandbox)
	}

	// Initialize EVM Simulator (needs state manager for reserve lookups)
	a.evmSimulator = sandbox.NewEVMSimulator(a.state)
	// Register EVM clients with simulator
	for chain, client := range a.evmClients {
		a.evmSimulator.RegisterClient(chain, client.GetRawClient())
		logger.Debug("Registered EVM client with simulator", logger.String("chain", chain))
	}
	// Register EVM simulator with sandbox for all configured EVM chains
	for chain := range a.evmClients {
		a.sandbox.RegisterSimulator(chain, a.evmSimulator)
	}
	// Register routers from ChainRegistry for each EVM chain
	routersRegistered := 0
	for chain := range a.evmClients {
		dexConfigs := evmcontracts.GetDEXConfigsByName(chain)
		if len(dexConfigs) == 0 {
			continue
		}
		// Prefer the first V2 router; fall back to any non-zero router
		var selectedRouter common.Address
		for _, cfg := range dexConfigs {
			if cfg.Type == "v2" && cfg.Router != (common.Address{}) {
				selectedRouter = cfg.Router
				break
			}
		}
		if selectedRouter == (common.Address{}) {
			for _, cfg := range dexConfigs {
				if cfg.Router != (common.Address{}) {
					selectedRouter = cfg.Router
					break
				}
			}
		}
		if selectedRouter != (common.Address{}) {
			a.evmSimulator.RegisterRouter(chain, selectedRouter)
			routersRegistered++
			logger.Debug("Registered sandbox router from ChainRegistry",
				logger.String("chain", chain),
				logger.String("router", selectedRouter.Hex()),
			)
		}
	}
	logger.Info("EVM Simulator initialized",
		logger.Int("chains", len(a.evmClients)),
		logger.Int("routers_registered", routersRegistered),
	)

	// Initialize TON Simulator if TON client is available
	if a.tonClient != nil {
		pool := a.tonClient.GetLitePool()
		api, apiErr := a.tonClient.GetAPI()
		if pool != nil && api != nil && apiErr == nil {
			a.tonSimulator = sandbox.NewTONSimulator(pool, api, a.state)
			// Set TonAPI key if available
			if a.config.Chains.TON.TonAPIKey != "" {
				a.tonSimulator.SetTonAPIKey(a.config.Chains.TON.TonAPIKey)
			}
			a.sandbox.RegisterSimulator("ton", a.tonSimulator)
			logger.Info("TON Simulator initialized")
		}
	}

	// Initialize Flags Manager (HARD LIMITS)
	if a.postgres != nil {
		a.flagsManager = flags.NewFlagsManager(a.postgres.DB())
		// Set default limits from config
		currentFlags := a.flagsManager.GetFlags()
		currentFlags.MaxTradeUSD = a.config.Trading.MaxTradeUSD
		currentFlags.MaxDailyLossUSD = a.config.Trading.MaxDailyLossUSD
		currentFlags.SwapAccessLevel = flags.SwapAccessApprove // Require approval by default
		if err := a.flagsManager.UpdateFlags(a.ctx, currentFlags, "system"); err != nil {
			logger.Warn("Failed to update default flags", logger.Err(err))
		}
		logger.Info("Flags Manager initialized (HARD LIMITS)")
	}

	// Connect Brain to Detector for opportunity evaluation
	if a.detector != nil && a.brainIntegration != nil {
		a.connectBrainToDetector()
	}

	// Connect Brain to Executor for learning from trades
	if a.executor != nil && a.brainIntegration != nil {
		a.connectBrainToExecutor()
	}

	// Connect trade persistence to ClickHouse
	if a.executor != nil && a.tradeStorage != nil {
		a.connectTradePersistence()
	}

	// Connect Brain to StateManager for learning from price changes
	if a.state != nil && a.brainIntegration != nil {
		a.connectBrainToPriceUpdates()
	}

	// Connect Brain to Scanner for registering discovered pools
	logger.Info("Checking scanner-brain connection",
		logger.Bool("scanner_nil", a.scanner == nil),
		logger.Bool("brainIntegration_nil", a.brainIntegration == nil),
	)
	if a.scanner != nil && a.brainIntegration != nil {
		a.connectBrainToScanner()
	}

	// Wire scanner swap events to ML batcher
	if a.swapBatcher != nil && a.scanner != nil {
		a.scanner.SetSwapDataCallback(func(chain, dex, pool, token0, token1 string, reserve0, reserve1 *big.Int, token0Dec, token1Dec int, blockNum uint64, txHash string) {
			// Calculate price from reserves
			price := decimal.Zero
			r1 := decimal.NewFromBigInt(reserve1, 0)
			if r1.IsPositive() {
				price = decimal.NewFromBigInt(reserve0, 0).Div(r1)
			}

			// Get gas price for this chain
			gasPriceGwei := decimal.Zero
			if a.state != nil {
				if gp, ok := a.state.GetGasPrice(chain); ok && gp != nil && gp.Average != nil {
					// Convert wei to gwei
					gasPriceGwei = decimal.NewFromBigInt(gp.Average, 0).Div(decimal.NewFromInt(1_000_000_000))
				}
			}

			// Get native token price for this chain
			nativeTokenPriceUSD := a.getNativeTokenPriceForChain(chain)

			// Calculate amount in USD (use reserve0 as proxy for amount, multiply by price relative to native)
			amountInUSD := decimal.Zero
			reserveA := decimal.NewFromBigInt(reserve0, 0)
			if price.IsPositive() && nativeTokenPriceUSD.IsPositive() {
				// amountA in token terms * price gives relative value, then convert via native price
				amountInUSD = reserveA.Mul(nativeTokenPriceUSD)
				if token0Dec > 0 {
					amountInUSD = amountInUSD.Shift(int32(-token0Dec))
				}
			}

			a.swapBatcher.Add(brain.SwapMLData{
				Chain:               chain,
				DEX:                 dex,
				PoolAddress:         pool,
				TokenA:              token0,
				TokenB:              token1,
				AmountA:             reserveA,
				AmountB:             decimal.NewFromBigInt(reserve1, 0),
				ReserveA:            reserveA,
				ReserveB:            decimal.NewFromBigInt(reserve1, 0),
				Price:               price,
				GasPriceGwei:        gasPriceGwei,
				Pair:                token0 + "/" + token1,
				BlockNumber:         int64(blockNum),
				TxHash:              txHash,
				TimestampMs:         time.Now().UnixMilli(),
				AmountInUSD:         amountInUSD,
				NativeTokenPriceUSD: nativeTokenPriceUSD,
			})
		})
		logger.Info("Scanner swap data callback wired to ML batcher")
	}

	// Connect ML client to Detector and Executor for training data
	if a.mlClient != nil && a.detector != nil {
		a.connectMLToDetector()
	}
	if a.mlClient != nil && a.executor != nil {
		a.connectMLToExecutor()
	}

	logger.Info("Neural Brain System fully initialized",
		logger.Bool("ml_connected", a.mlClient != nil && a.mlClient.IsConnected()),
	)
	return nil
}

// connectBrainToDetector connects brain evaluation to detector
func (a *App) connectBrainToDetector() {
	// Set callback for when detector finds opportunity
	a.detector.SetBrainEvaluator(func(opp *detector.Opportunity) (bool, string) {
		// Get pools, DEXes and token path from opportunity
		pools := opp.Pools()
		dexes := opp.DEXes()
		tokenPath := opp.TokenPath()

		// Convert detector opportunity to brain opportunity data
		brainOpp := &brain.OpportunityData{
			ID:             opp.ID,
			Chain:          opp.Chain,
			Type:           string(opp.Type),
			Pools:          pools,
			DEXes:          dexes,
			TokenPath:      tokenPath,
			AmountIn:       opp.AmountIn(),
			ExpectedProfit: opp.ExpectedProfit(),
			GasCost:        opp.GasCost(),
		}

		// Learn from this opportunity regardless of execution decision
		// Brain learns patterns from all detected opportunities
		a.brainIntegration.LearnFromOpportunity(&brain.OpportunityLearningData{
			ID:             opp.ID,
			Chain:          opp.Chain,
			Type:           string(opp.Type),
			Pools:          pools,
			DEXes:          dexes,
			TokenPath:      tokenPath,
			SpreadPct:      opp.SpreadPercent(),
			ExpectedProfit: opp.ExpectedProfit(),
			LiquidityUSD:   opp.LiquidityUSD(),
			IsViable:       opp.ExpectedProfit().GreaterThan(opp.GasCost()), // Viable if profit > gas
			WasExecuted:    false,                                           // Will be updated by executor
			Timestamp:      time.Now(),
		})

		// Send new opportunity to ML for training (non-blocking, graceful degradation)
		if a.mlClient != nil && a.mlClient.IsConnected() {
			mlOpp := &brain.OpportunityMLData{
				Key:                opp.Key,
				Chain:              opp.Chain,
				Type:               string(opp.Type),
				Tokens:             opp.Tokens,
				DEXes:              dexes,
				SpreadPct:          opp.SpreadPercent(),
				EstimatedProfitUSD: opp.ExpectedProfit(),
				LiquidityUSD:       opp.LiquidityUSD(),
				GasPriceGwei:       decimal.NewFromInt(int64(opp.GasPrice)),
				TimestampMs:        opp.DetectedAt.UnixMilli(),
				IsExpired:          false,
			}
			// Fire and forget (TrainOnOpportunity handles errors internally with circuit breaker)
			go a.mlClient.TrainOnOpportunity(a.ctx, mlOpp)
			// Also run ML evaluation (non-blocking) to train prediction models
			// This ensures V1 models (phantom_detector, profit_predictor, risk_assessor, timing_model)
			// get predictions for ALL opportunities, not just those passing simulation
			go func() {
				evalCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_, _ = a.mlClient.EvaluateOpportunity(evalCtx, mlOpp)
			}()
		}

		// Bounds checks for pools, dexes, tokenPath lengths
		if len(pools) == 0 || len(dexes) < len(pools) || len(tokenPath) < len(pools)+1 {
			logger.Debug("Opportunity has invalid path lengths",
				logger.String("opp_id", opp.ID),
				logger.Int("pools", len(pools)),
				logger.Int("dexes", len(dexes)),
				logger.Int("tokenPath", len(tokenPath)),
			)
			return false, fmt.Sprintf("invalid path lengths: pools=%d dexes=%d tokenPath=%d", len(pools), len(dexes), len(tokenPath))
		}

		// Security check: fast cache/whitelist/blacklist first, then API with tight timeout
		if a.security != nil {
			for _, tkn := range tokenPath {
				if tkn == "" {
					continue
				}
				// Step 1: Fast check (cache/whitelist/blacklist) — instant, no API
				if fastResult, found := a.security.CheckTokenFast(opp.Chain, tkn); found {
					if fastResult.IsHoneypot {
						logger.Warn("Token is honeypot (fast check), rejecting",
							logger.String("opp_id", opp.ID),
							logger.String("chain", opp.Chain),
							logger.String("token", tkn),
							logger.Int("safety_score", fastResult.SafetyScore),
						)
						if a.mlClient != nil && a.mlClient.IsConnected() {
							go a.mlClient.TrainOnSimulation(a.ctx, &brain.SimulationMLData{
								OpportunityKey:     opp.Key,
								Chain:              opp.Chain,
								Tokens:             opp.Tokens,
								DEXes:              dexes,
								WouldSucceed:       false,
								SimulatedProfitUSD: decimal.Zero,
								ErrorMessage:       fmt.Sprintf("honeypot detected: %s (score=%d)", tkn, fastResult.SafetyScore),
								TimestampMs:        time.Now().UnixMilli(),
							})
						}
						return false, fmt.Sprintf("honeypot token detected: %s (checked by %s)", tkn, fastResult.CheckedBy)
					}
					// Known safe — continue to next token
					continue
				}

				// Step 2: Not in cache — try full check with 1s timeout (won't block pipeline)
				secCtx, secCancel := context.WithTimeout(a.ctx, 1*time.Second)
				checkResult, checkErr := a.security.CheckToken(secCtx, opp.Chain, tkn)
				secCancel()
				if checkErr == nil && checkResult != nil && checkResult.IsHoneypot {
					logger.Warn("Token is honeypot (API check), rejecting",
						logger.String("opp_id", opp.ID),
						logger.String("chain", opp.Chain),
						logger.String("token", tkn),
						logger.Int("safety_score", checkResult.SafetyScore),
					)
					if a.mlClient != nil && a.mlClient.IsConnected() {
						go a.mlClient.TrainOnSimulation(a.ctx, &brain.SimulationMLData{
							OpportunityKey:     opp.Key,
							Chain:              opp.Chain,
							Tokens:             opp.Tokens,
							DEXes:              dexes,
							WouldSucceed:       false,
							SimulatedProfitUSD: decimal.Zero,
							ErrorMessage:       fmt.Sprintf("honeypot detected: %s (score=%d)", tkn, checkResult.SafetyScore),
							TimestampMs:        time.Now().UnixMilli(),
						})
					}
					return false, fmt.Sprintf("honeypot token detected: %s (checked by %s)", tkn, checkResult.CheckedBy)
				}
				// If timeout/error → assume safe for now, background scan will catch it
				if checkErr != nil {
					logger.Debug("Security check timeout/error, allowing token",
						logger.String("chain", opp.Chain),
						logger.String("token", tkn),
						logger.Err(checkErr),
					)
				}
			}
		}

		// First, check sandbox simulation
		if a.sandbox != nil && a.flagsManager != nil {
			userFlags := a.flagsManager.GetFlags()
			if userFlags.RequireSimulation {
				// Build swap path from opportunity
				var swapPath []sandbox.SwapStep
				for i, pool := range pools {
					step := sandbox.SwapStep{
						PoolAddress: pool,
						DEX:         dexes[i],
						TokenIn:     tokenPath[i],
						TokenOut:    tokenPath[i+1],
					}
					swapPath = append(swapPath, step)
				}

				// Determine AmountIn in RAW token units (not USD)
				amountInRaw := decimal.Zero
				var tokenInDecimals uint8
				tokenInPriceUSD := decimal.Zero

				if opp.OptimalAmountIn != nil && opp.OptimalAmountIn.Sign() > 0 {
					amountInRaw = decimal.NewFromBigInt(opp.OptimalAmountIn, 0)
				}

				// Get token decimals and price from first leg
				if len(opp.Path) > 0 && opp.Path[0] != nil {
					tokenInDecimals = opp.Path[0].TokenInDec
				}

				// Derive token price from USD/RAW ratio if we have both
				if !amountInRaw.IsZero() && !opp.OptimalAmountInUSD.IsZero() && tokenInDecimals > 0 {
					divisor := decimal.New(1, int32(tokenInDecimals))
					amountInNorm := amountInRaw.Div(divisor) // e.g., 100000000 / 10^6 = 100 USDT
					if !amountInNorm.IsZero() {
						tokenInPriceUSD = opp.OptimalAmountInUSD.Div(amountInNorm) // e.g., $100 / 100 = $1
					}
				}

				// Fallback: if OptimalAmountIn is nil, use USD as-is (will be inaccurate but won't crash)
				if amountInRaw.IsZero() {
					amountInRaw = opp.AmountIn()
				}

				simReq := &sandbox.SimulationRequest{
					ID:              opp.ID,
					Type:            sandbox.SimTypeArbitrage,
					Chain:           opp.Chain,
					AmountIn:        amountInRaw,
					AmountInUSD:     opp.OptimalAmountInUSD,
					TokenInDecimals: tokenInDecimals,
					TokenInPriceUSD: tokenInPriceUSD,
					TokenIn:         tokenPath[0],
					TokenOut:        tokenPath[len(tokenPath)-1],
					Path:            swapPath,
				}

				simResult, err := a.sandbox.MustSimulate(a.ctx, simReq)
				if err != nil {
					logger.Debug("Simulation failed",
						logger.String("opp_id", opp.ID),
						logger.Err(err),
					)
					return false, fmt.Sprintf("simulation failed: %v", err)
				}

				if !simResult.WouldBeSuccess {
					return false, fmt.Sprintf("simulation indicates failure: %s", simResult.ErrorMessage)
				}

				// Learn from simulation
				a.brainIntegration.LearnFromSimulation(&brain.SimulationData{
					PathID:            opp.ID,
					ExpectedProfit:    simResult.NetProfit,
					EstimatedGas:      simResult.GasCostUSD,
					EstimatedSlippage: simResult.Slippage,
					WouldBeSuccess:    simResult.WouldBeSuccess,
					BlockNumber:       simResult.BlockNumber,
					Timestamp:         time.Now(),
				})

				// Forward simulation to Python ML for V2 model training
				if a.mlClient != nil && a.mlClient.IsConnected() {
					go func() {
						simErr := a.mlClient.TrainOnSimulation(a.ctx, &brain.SimulationMLData{
							OpportunityKey:     opp.Key,
							Chain:              opp.Chain,
							Tokens:             opp.Tokens,
							DEXes:              dexes,
							WouldSucceed:       simResult.WouldBeSuccess,
							SimulatedProfitUSD: simResult.NetProfit,
							SimulatedSlippage:  simResult.Slippage,
							SimulatedGas:       simResult.GasCostUSD,
							ErrorMessage:       simResult.ErrorMessage,
							TimestampMs:        time.Now().UnixMilli(),
						})
						if simErr != nil {
							logger.Debug("ML TrainOnSimulation failed",
								logger.String("opp_id", opp.ID),
								logger.Err(simErr),
							)
						}
					}()
				}
			}
		}

		// Check flags (HARD LIMITS)
		if a.flagsManager != nil {
			// Get slippage estimate (default 1% if not calculated)
			slippagePct := decimal.NewFromFloat(1.0)

			validation := a.flagsManager.ValidateTrade(
				opp.Chain,
				dexes[0],
				tokenPath[0],
				tokenPath[len(tokenPath)-1],
				opp.AmountIn(),
				slippagePct,
			)
			if !validation.Allowed {
				return false, validation.Reason
			}
		}

		// Brain is in observe-only mode: evaluate for learning but never block.
		result, err := a.brainIntegration.EvaluateOpportunity(a.ctx, brainOpp)
		if err != nil {
			logger.Debug("Brain evaluation failed (observe-only)",
				logger.String("opp_id", opp.ID),
				logger.Err(err),
			)
		} else if !result.ShouldExecute {
			logger.Debug("Brain would veto (observe-only, proceeding)",
				logger.String("opp_id", opp.ID),
				logger.String("reason", result.Reason),
				logger.Float64("brain_score", result.BrainScore),
			)
		}

		return true, "brain observe-only"
	})

	logger.Info("Brain connected to Detector for opportunity evaluation")
}

// connectBrainToExecutor connects brain learning to executor
func (a *App) connectBrainToExecutor() {
	// Set callback for when executor completes a trade
	a.executor.SetTradeCallback(func(trade *executor.TradeResult) {
		// Learn from trade execution
		tradeData := &brain.TradeExecutionData{
			ID:             trade.ID,
			PathID:         trade.PathID,
			Chain:          trade.Chain,
			Pools:          trade.Pools,
			DEXes:          trade.DEXes,
			TokenPath:      trade.TokenPath,
			AmountIn:       trade.AmountIn,
			AmountOut:      trade.AmountOut,
			ExpectedProfit: trade.ExpectedProfit,
			ActualProfit:   trade.ActualProfit,
			ProfitPct:      trade.ProfitPct,
			ActualSlippage: trade.ActualSlippage,
			GasCost:        trade.GasCost,
			Success:        trade.Success,
			FailReason:     trade.FailReason,
			TxHash:         trade.TxHash,
			LatencyMs:      trade.LatencyMs,
			IsSimulated:    trade.IsSimulated,
			Timestamp:      trade.Timestamp,
		}

		if err := a.brainIntegration.LearnFromTradeExecution(tradeData); err != nil {
			logger.Warn("Failed to learn from trade",
				logger.String("trade_id", trade.ID),
				logger.Err(err),
			)
		}

		// Record trade result in risk manager for daily volume/PnL tracking.
		// trade.AmountIn is the input amount in USD, trade.ActualProfit is the profit in USD.
		if a.riskManager != nil {
			a.riskManager.RecordTradeResult(trade.ActualProfit, trade.AmountIn, trade.Success)
		}

		// Record trade in flags for daily limits
		// RecordTrade expects (profitUSD, volumeUSD, isAuto).
		if a.flagsManager != nil {
			isAuto := !trade.IsSimulated && a.config.Trading.Mode == "auto"
			a.flagsManager.RecordTrade(trade.ActualProfit, trade.AmountIn, isAuto)
		}

		// If trade failed due to honeypot, mark token
		if !trade.Success && trade.FailReason == "honeypot" {
			for _, token := range trade.TokenPath {
				killed := a.brainIntegration.MarkTokenAsHoneypot(token)
				if killed > 0 {
					logger.Warn("Honeypot token killed nodes",
						logger.String("token", token),
						logger.Int("nodes_killed", killed),
					)
				}
			}
		}
	})

	logger.Info("Brain connected to Executor for learning")
}

// connectTradePersistence connects executor to ClickHouse trade storage.
// Saves every confirmed execution result so history survives restarts.
func (a *App) connectTradePersistence() {
	a.executor.SetTradeSaver(func(result *executor.ExecutionResult) {
		if result == nil || result.TxHash == "" {
			return
		}

		// Only persist confirmed or failed-with-tx trades (not sim-only drops)
		if result.Status != executor.ExecutionStatusConfirmed &&
			result.Status != executor.ExecutionStatusFailed {
			return
		}
		// Skip sim-only failures (no TX sent, no gas spent)
		if result.Status == executor.ExecutionStatusFailed && result.TxHash == "" {
			return
		}

		// Build tokens and dexes from legs
		var tokens []string
		var dexes []string
		if len(result.Legs) > 0 {
			for _, leg := range result.Legs {
				tokens = append(tokens, leg.TokenIn)
				dexes = append(dexes, leg.DEX)
			}
			if len(result.Legs) > 0 {
				tokens = append(tokens, result.Legs[len(result.Legs)-1].TokenOut)
			}
		}
		// Fallback: parse route string
		if len(tokens) == 0 && result.OpportunityID != "" {
			tokens = []string{result.OpportunityID}
		}

		amountIn := ""
		if result.AmountIn != nil {
			amountIn = result.AmountIn.String()
		}
		amountOut := ""
		if result.AmountOut != nil {
			amountOut = result.AmountOut.String()
		}

		status := models.TradeStatusSuccess
		errMsg := ""
		if result.Status == executor.ExecutionStatusFailed {
			status = models.TradeStatusFailed
			if result.Opportunity != nil {
				errMsg = "execution failed"
			}
		}

		trade := &models.Trade{
			ID:              result.ID,
			Chain:           models.ChainType(result.Chain),
			Type:            models.TradeTypeMultiHop,
			Tokens:          tokens,
			Dexes:           dexes,
			AmountIn:        amountIn,
			AmountOut:       amountOut,
			ProfitUsd:       result.ActualProfitUSD,
			GasCostUsd:      result.GasCostUSD,
			Status:          status,
			TxHash:          result.TxHash,
			Timestamp:       result.ConfirmedAt,
			ExecutionTimeMs: result.Latency.Milliseconds(),
			ErrorMessage:    errMsg,
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if err := a.tradeStorage.SaveTrade(ctx, trade); err != nil {
			logger.Warn("Failed to persist trade to ClickHouse",
				logger.String("tx_hash", result.TxHash),
				logger.String("chain", result.Chain),
				logger.Err(err),
			)
		}
	})

	logger.Info("Trade persistence connected (ClickHouse)")
}

// connectBrainToPriceUpdates connects brain learning to price updates
func (a *App) connectBrainToPriceUpdates() {
	// Set callback for price changes so brain can learn from market movements
	a.state.SetPriceChangeCallback(func(chain, dex, pair string, oldPrice, newPrice, changePercent decimal.Decimal) {
		// Brain learns from significant price movements
		a.brainIntegration.LearnFromPriceUpdate(chain, dex, pair, oldPrice, newPrice, changePercent)
	})

	logger.Info("Brain connected to StateManager for price learning")
}

// connectBrainToScanner connects brain to scanner for pool registration
func (a *App) connectBrainToScanner() {
	// Set callback for when scanner discovers new pools
	a.scanner.SetPoolDiscoveryCallback(func(chain, address, dex, token0, token1 string, liquidity decimal.Decimal) {
		// Register pool in brain to create nodes
		a.brainIntegration.RegisterPoolFromDiscovery(chain, address, dex, token0, token1, liquidity)
	})

	logger.Info("Brain connected to Scanner for pool discovery")
}

// startBrainML starts the Python Brain ML gRPC server process.
// The process is tracked for graceful shutdown in Stop().
func (a *App) startBrainML(ctx context.Context) error {
	// Check if Python 3 is available
	pythonPath, err := exec.LookPath("python3")
	if err != nil {
		return fmt.Errorf("python3 not found in PATH: %w", err)
	}

	// Determine project root (working directory for the Python process)
	projectRoot, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("get working directory: %w", err)
	}

	cmd := exec.CommandContext(ctx, pythonPath, "brain_ml/server.py")
	cmd.Dir = projectRoot

	// Set environment variables for the Python process
	cmd.Env = append(os.Environ(),
		"BRAIN_ML_SOCKET=/tmp/neuroarb_brain.sock",
		"BRAIN_ML_THREADS=2",
		"OMP_NUM_THREADS=2",
		"MKL_NUM_THREADS=2",
		"OPENBLAS_NUM_THREADS=2",
		"PYTHONPATH="+projectRoot,
	)

	// Set process group so we can kill the entire group on shutdown
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}

	// Create a pipe for stdout/stderr and log through zap
	cmd.Stdout = &brainMLLogWriter{name: "brain_ml:stdout", isError: false}
	cmd.Stderr = &brainMLLogWriter{name: "brain_ml:stderr", isError: true}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start brain_ml process: %w", err)
	}

	a.brainMLCmd = cmd

	logger.Info("Brain ML Python process started",
		logger.Int("pid", cmd.Process.Pid),
		logger.String("python", pythonPath),
		logger.String("cwd", projectRoot),
	)

	// Monitor the process in background (log if it exits unexpectedly)
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		waitErr := cmd.Wait()
		if waitErr != nil && ctx.Err() == nil {
			// Process exited unexpectedly (not due to context cancellation)
			logger.Error("Brain ML Python process exited unexpectedly",
				logger.Err(waitErr),
			)
		} else {
			logger.Info("Brain ML Python process exited normally")
		}
	}()

	// Give the Python server a moment to start up before the gRPC client connects
	time.Sleep(2 * time.Second)

	return nil
}

// stopBrainML gracefully stops the Python Brain ML process.
// Sends SIGTERM first, then SIGKILL after timeout.
func (a *App) stopBrainML() {
	if a.brainMLCmd == nil || a.brainMLCmd.Process == nil {
		return
	}

	pid := a.brainMLCmd.Process.Pid

	// Send SIGTERM for graceful shutdown
	if err := a.brainMLCmd.Process.Signal(syscall.SIGTERM); err != nil {
		logger.Warn("Failed to send SIGTERM to Brain ML process",
			logger.Int("pid", pid),
			logger.Err(err),
		)
		// If SIGTERM fails, try SIGKILL immediately
		if killErr := a.brainMLCmd.Process.Kill(); killErr != nil {
			logger.Warn("Failed to kill Brain ML process",
				logger.Int("pid", pid),
				logger.Err(killErr),
			)
		}
		return
	}

	logger.Info("Sent SIGTERM to Brain ML process", logger.Int("pid", pid))

	// Wait up to 5 seconds for graceful exit
	done := make(chan struct{})
	go func() {
		a.brainMLCmd.Wait()
		close(done)
	}()

	select {
	case <-done:
		logger.Info("Brain ML process exited gracefully", logger.Int("pid", pid))
	case <-time.After(5 * time.Second):
		logger.Warn("Brain ML process did not exit in 5s, sending SIGKILL",
			logger.Int("pid", pid),
		)
		if err := a.brainMLCmd.Process.Kill(); err != nil {
			logger.Warn("Failed to SIGKILL Brain ML process",
				logger.Int("pid", pid),
				logger.Err(err),
			)
		}
	}
}

// connectMLToDetector connects ML client to detector for opportunity training.
// On expiry: sends expired opportunity data to ML for learning.
// On new detection: sends new opportunity data to ML for learning.
func (a *App) connectMLToDetector() {
	// Wire expiry callback: when detector cleans up an expired opportunity,
	// send it to ML with is_expired=true so it can learn from phantom/real patterns.
	a.detector.SetExpiryCallback(func(opp *detector.Opportunity) {
		if a.mlClient == nil || !a.mlClient.IsConnected() {
			return
		}

		// Estimate detection count from duration (detector checks every ~100ms)
		detectionCount := int32(1)
		if opp.Duration.Milliseconds() > 0 {
			detectionCount = int32(opp.Duration.Milliseconds()/100) + 1
			if detectionCount > 10000 {
				detectionCount = 10000 // cap to prevent overflow
			}
		}

		mlData := &brain.OpportunityMLData{
			Key:                opp.Key,
			Chain:              opp.Chain,
			Type:               string(opp.Type),
			Tokens:             opp.Tokens,
			DEXes:              opp.DEXes(),
			SpreadPct:          opp.SpreadPct,
			EstimatedProfitUSD: opp.EstimatedProfitUSD,
			LiquidityUSD:       opp.AvailableLiquidityUSD,
			GasPriceGwei:       decimal.NewFromInt(int64(opp.GasPrice)),
			TimestampMs:        opp.DetectedAt.UnixMilli(),
			DurationMs:         opp.Duration.Milliseconds(),
			DetectionCount:     detectionCount,
			IsExpired:          true,
		}

		if err := a.mlClient.TrainOnOpportunity(a.ctx, mlData); err != nil {
			logger.Debug("ML train on expired opportunity failed",
				logger.String("opp_key", opp.Key),
				logger.Err(err),
			)
		}
	})

	logger.Info("ML client connected to Detector for expiry training")
}

// connectMLToExecutor connects ML client to executor for trade result training.
func (a *App) connectMLToExecutor() {
	// The existing executor trade callback already handles brain learning.
	// We wrap the existing callback to also send data to ML.
	existingCallback := a.executor.GetTradeCallback()

	a.executor.SetTradeCallback(func(trade *executor.TradeResult) {
		// Call the existing brain learning callback first
		if existingCallback != nil {
			existingCallback(trade)
		}

		// Send trade result to ML for training
		if a.mlClient == nil || !a.mlClient.IsConnected() {
			return
		}

		// Get gas price for the chain to enrich trade data
		tradeGasPriceGwei := decimal.Zero
		if a.state != nil {
			if gp, ok := a.state.GetGasPrice(trade.Chain); ok && gp != nil && gp.Average != nil {
				tradeGasPriceGwei = decimal.NewFromBigInt(gp.Average, 0).Div(decimal.NewFromInt(1_000_000_000))
			}
		}

		// Calculate expected slippage from profit difference
		expectedSlippage := decimal.Zero
		if trade.ExpectedProfit.IsPositive() && trade.AmountIn.IsPositive() {
			profitDiff := trade.ExpectedProfit.Sub(trade.ActualProfit)
			expectedSlippage = profitDiff.Div(trade.AmountIn).Mul(decimal.NewFromInt(10000)) // in bps
		}

		mlTrade := &brain.TradeMLData{
			OpportunityKey:    trade.PathID,
			Chain:             trade.Chain,
			Type:              "two_leg", // Default; could be enriched
			Tokens:            trade.TokenPath,
			DEXes:             trade.DEXes,
			Success:           trade.Success,
			ExpectedProfitUSD: trade.ExpectedProfit,
			ActualProfitUSD:   trade.ActualProfit,
			ExpectedSlippage:  expectedSlippage,
			ActualSlippage:    trade.ActualSlippage,
			GasUsed:           trade.GasCost,
			GasPriceGwei:      tradeGasPriceGwei,
			ExecutionTimeMs:   trade.LatencyMs,
			FailureReason:     trade.FailReason,
			TimestampMs:       trade.Timestamp.UnixMilli(),
			SpreadPct:         trade.SpreadPct,
			LiquidityUSD:      trade.LiquidityUSD,
			PoolReserveUSD:    trade.PoolReserveUSD,
		}

		if err := a.mlClient.TrainOnTradeResult(a.ctx, mlTrade); err != nil {
			logger.Debug("ML train on trade result failed",
				logger.String("trade_id", trade.ID),
				logger.Err(err),
			)
		}
	})

	logger.Info("ML client connected to Executor for trade result training")
}

// getNativeTokenPriceForChain returns the native token price in USD for the given chain.
// Uses real prices from state manager, with conservative fallbacks.
func (a *App) getNativeTokenPriceForChain(chain string) decimal.Decimal {
	if a.state == nil {
		return decimal.Zero
	}

	// Try to get real price from ChainRegistry wrapped native / stablecoin pairs
	chainInfo := evmcontracts.GetChainInfo(chain)
	if chainInfo != nil {
		nativeToken := chainInfo.WrappedNative.Hex()
		if nativeToken != "" {
			// Build stablecoin and DEX lists from registry
			for _, stableAddr := range chainInfo.StableCoins {
				for dexID := range chainInfo.DEXes {
					price, found := a.state.GetPriceFloat(chain, dexID, nativeToken, stableAddr.Hex())
					if found && price > 0 {
						return decimal.NewFromFloat(price)
					}
				}
			}
		}
	}

	// Fallback: chain-specific conservative estimates
	switch chain {
	case "bsc":
		return decimal.NewFromFloat(600.0)
	case "arbitrum", "base", "optimism", "linea", "scroll", "zksync", "mantle", "blast":
		return decimal.NewFromFloat(2500.0)
	case "polygon":
		return decimal.NewFromFloat(0.5)
	case "avalanche":
		return decimal.NewFromFloat(35.0)
	case "fantom":
		return decimal.NewFromFloat(0.5)
	case "ton":
		return decimal.NewFromFloat(5.0)
	case "solana":
		return decimal.NewFromFloat(150.0)
	default:
		return decimal.NewFromInt(1)
	}
}

// brainMLLogWriter adapts Brain ML process stdout/stderr to zap logger.
type brainMLLogWriter struct {
	name    string
	isError bool
}

func (w *brainMLLogWriter) Write(p []byte) (n int, err error) {
	msg := string(p)
	if w.isError {
		logger.Warn(msg, logger.String("source", w.name))
	} else {
		logger.Debug(msg, logger.String("source", w.name))
	}
	return len(p), nil
}

// initAPIServer initializes the API server with all handlers
func (a *App) initAPIServer() error {
	// Create API server with core interfaces using adapters
	var detectorInterface interfaces.OpportunityProvider
	var executorInterface interfaces.TradeExecutor
	var riskInterface interfaces.RiskManager
	var securityInterface interfaces.SecurityChecker

	if a.detector != nil {
		detectorInterface = adapters.NewDetectorAdapter(a.detector)
	}
	if a.executor != nil {
		executorInterface = adapters.NewExecutorAdapter(a.executor)
	}
	if a.riskManager != nil {
		riskInterface = adapters.NewRiskAdapter(a.riskManager)
	}
	if a.security != nil {
		securityInterface = adapters.NewSecurityAdapter(a.security)
	}

	a.apiServer = api.NewServer(
		a.config,
		a,
		detectorInterface,
		executorInterface,
		riskInterface,
		securityInterface,
	)

	// Set state manager for WebSocket updates using wrapper
	// Pass context to prevent goroutine leak on shutdown
	stateWrapper := &stateManagerWrapper{sm: a.state, ctx: a.ctx}
	a.apiServer.SetStateManager(stateWrapper)

	// Set state manager for handler (prices/balances endpoints)
	a.apiServer.SetHandlerStateManager(a.state)

	// Set scanner for scanner status endpoint and WebSocket broadcasts
	logger.Info("About to set scanner",
		logger.Bool("scanner_nil", a.scanner == nil),
	)
	if a.scanner != nil {
		scannerAdapter := adapters.NewScannerAdapter(a.scanner)
		a.apiServer.SetScanner(scannerAdapter)
		logger.Info("Scanner adapter set successfully")
	} else {
		logger.Warn("Scanner is nil, cannot set scanner adapter")
	}

	// Set brain for brain status endpoints
	if a.brain != nil {
		a.apiServer.SetBrain(a.brain)
		logger.Info("Brain set for API server")
	} else {
		logger.Warn("Brain is nil, cannot set brain for API server")
	}

	// Set Brain ML client for ML model stats, chain ranking, recommendations, and health endpoints
	if a.mlClient != nil {
		a.apiServer.SetBrainML(a.mlClient)
		logger.Info("Brain ML client set for API server")
	} else {
		logger.Warn("ML client is nil, cannot set brain ML routes")
	}

	// Wire execution monitor for real-time WS broadcast (2s interval)
	{
		var avaxSrc executor.AvalancheMonitorSource
		var bscSrc executor.BSCMonitorSource
		var sonicSrc executor.SonicMonitorSource
		if a.avalancheOnchain != nil {
			avaxSrc = a.avalancheOnchain
		}
		if a.bscOnchain != nil {
			bscSrc = a.bscOnchain
		}
		if a.sonicOnchain != nil {
			sonicSrc = a.sonicOnchain
		}
		mc := executor.NewMonitorCollector(avaxSrc, bscSrc, sonicSrc)
		a.apiServer.SetExecutionMonitor(mc)
		logger.Info("Execution monitor wired to API server")

		// Wire on-chain eval channel for real-time WS broadcast
		var evalProviders []executor.OnchainEvalProvider
		if a.avalancheOnchain != nil {
			evalProviders = append(evalProviders, a.avalancheOnchain)
		}
		if a.bscOnchain != nil {
			evalProviders = append(evalProviders, a.bscOnchain)
		}
		if a.sonicOnchain != nil {
			evalProviders = append(evalProviders, a.sonicOnchain)
		}
		if len(evalProviders) > 0 {
			evalCh := mc.StartEvalFanIn(evalProviders...)
			a.apiServer.SetOnchainEvalChannel(evalCh)
			logger.Info("On-chain eval channel wired to API server", logger.Int("providers", len(evalProviders)))
		}
	}

	// Wire liquidation monitor for WS broadcast (stats + events)
	if a.liquidationMonitor != nil {
		a.apiServer.SetLiquidationMonitor(a.liquidationMonitor)
		logger.Info("Liquidation monitor wired to API server for WS broadcast")
	}

	// Wire Avalanche Rust bot WS proxy (arb data from Rust → Go WS clients)
	a.apiServer.StartAvaxRustProxy("ws://localhost:8081/ws")
	logger.Info("Avalanche Rust bot WS proxy started (ws://localhost:8081/ws)")

	// Wire Sonic Rust bot WS proxy (arb data from Rust → Go WS clients)
	a.apiServer.StartSonicRustProxy("ws://localhost:8082/ws")
	logger.Info("Sonic Rust bot WS proxy started (ws://localhost:8082/ws)")

	// Set icon handler for token icon caching (requires PostgreSQL)
	if a.postgres != nil {
		a.iconRepo = postgres.NewIconRepository(a.postgres.DB())
		iconHandler := handlers.NewIconHandler(a.iconRepo)
		a.apiServer.SetIconHandler(iconHandler)
		logger.Info("Icon handler set for API server")
	}

	// Create extended handlers
	authHandler := handlers.NewAuthHandler(a.postgres, a.config)
	tradesHandler := handlers.NewTradesHandler(a.tradeStorage)
	settingsHandler := handlers.NewSettingsHandler(a.postgres)
	analyticsHandler := handlers.NewAnalyticsHandler(a.tradeStorage)
	balancesHandler := handlers.NewBalancesHandler(a.state, a.tradeStorage)
	controlHandler := handlers.NewControlHandler(a, a.state, a.executor, a.riskManager)
	walletsHandler := handlers.NewWalletsHandler(a.postgres, a.state, a.config)
	walletsHandler.SetTONClient(a.tonClient)
	walletsHandler.SetEVMClients(a.evmClients)

	// Connect detector to settings handler for dynamic settings updates
	if a.detector != nil {
		settingsHandler.SetDetector(a.detector)
	}

	// Connect execution loop to settings handler for trading mode propagation
	if a.executionLoop != nil {
		settingsHandler.SetExecutionLoop(a.executionLoop)
	}

	// Load initial trading settings from database and apply to detector
	if a.postgres != nil && a.detector != nil {
		a.loadAndApplyTradingSettings(settingsHandler)
	}

	// Get JWT secret and create JWT service and middleware
	jwtSecret := a.config.GetJWTSecret()
	jwtService := auth.NewJWTService(jwtSecret)
	jwtMiddleware := middleware.JWTMiddleware(jwtService)

	// Set JWT service on API server for WebSocket authentication
	a.apiServer.SetJWTService(jwtService)

	// Setup extended routes
	a.apiServer.SetupExtendedRoutes(
		authHandler,
		tradesHandler,
		settingsHandler,
		analyticsHandler,
		balancesHandler,
		controlHandler,
		walletsHandler,
		jwtMiddleware,
	)

	// Contracts handler (public, no JWT needed — contract addresses are public on-chain)
	contractsHandler := handlers.NewContractsHandler(a.config)
	a.apiServer.SetContractsHandler(contractsHandler)

	logger.Info("API server initialized with all handlers")

	// Connect execution loop to API server for WS stats broadcast
	if a.executionLoop != nil {
		a.apiServer.SetExecutionLoop(a.executionLoop)
	}

	return nil
}

// startCoreServices starts all core services
func (a *App) startCoreServices() error {
	// Wire stream manager to scanner for push-based event delivery
	if a.scanner != nil && a.streamManager != nil {
		a.scanner.SetStreamManager(a.streamManager)
	}

	// Tell scanner that Yellowstone handles Solana streaming
	if a.scanner != nil && a.yellowstoneClient != nil {
		a.scanner.SetYellowstoneActive(true)
	}

	// Inject PostgreSQL pool cache into scanner (instant startup on restart)
	if a.scanner != nil && a.poolRepo != nil {
		a.scanner.SetPoolRepository(a.poolRepo)
	}
	if a.scanner != nil && a.poolWriter != nil {
		a.scanner.SetPoolWriter(a.poolWriter)
	}

	// Start scanner first (provides price data for detector)
	if a.scanner != nil {
		if err := a.scanner.Start(); err != nil {
			logger.Warn("Failed to start scanner", logger.Err(err))
		} else {
			logger.Info("Scanner started")
		}
	}

	// Start detector
	if a.detector != nil {
		if err := a.detector.Start(); err != nil {
			logger.Warn("Failed to start detector", logger.Err(err))
		} else {
			logger.Info("Detector started")
		}
	}

	// Start executor
	if a.executor != nil {
		if err := a.executor.Start(); err != nil {
			logger.Warn("Failed to start executor", logger.Err(err))
		} else {
			logger.Info("Executor started")
		}
	}

	// Start Arbitrum on-chain executor (block-by-block flash arbitrage)
	if a.arbitrumOnchain != nil {
		// Run initial pool sync in background before starting the block loop
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("panic in onchain startup",
						logger.Any("recover", r),
						logger.String("chain", "arbitrum"),
					)
				}
			}()
			evmClient, ok := a.evmClients["arbitrum"]
			if !ok || evmClient == nil {
				logger.Warn("Arbitrum EVM client not available for pool sync")
				return
			}

			contractAddr := common.HexToAddress(a.config.Executor.ArbitrumFlashBotAddress)
			parsedABI, err := a.arbitrumOnchain.GetContractABI()
			if err != nil {
				logger.Error("Failed to get ArbitrumFlashBot ABI for pool syncer", logger.Err(err))
				return
			}

			wallet := evmClient.GetWallet()
			chainID := evmClient.GetChainID()

			syncer := executor.NewPoolSyncer(evmClient, contractAddr, parsedABI, wallet, chainID)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()

			// Strategy 1: Load pools from DB (fast, already discovered by scanner)
			syncedFromDB := false
			if a.poolRepo != nil {
				dbPoolsRaw, dbErr := a.poolRepo.GetPoolsByChain(ctx, "arbitrum")
				if dbErr != nil {
					logger.Warn("Failed to load Arbitrum pools from DB", logger.Err(dbErr))
				} else if len(dbPoolsRaw) > 0 {
					// Convert postgres.Pool → executor.DBPool
					dbPools := make([]executor.DBPool, len(dbPoolsRaw))
					for i, p := range dbPoolsRaw {
						dbPools[i] = executor.DBPool{
							PoolAddress:    p.PoolAddress,
							DEX:            p.DEX,
							Token0Address:  p.Token0Address,
							Token1Address:  p.Token1Address,
							Token0Decimals: p.Token0Decimals,
							Token1Decimals: p.Token1Decimals,
							FeeBps:         p.FeeBps,
						}
					}

					logger.Info("Loaded Arbitrum pools from DB for contract registration",
						logger.Int("count", len(dbPools)),
					)

					if syncErr := syncer.SyncFromDBPools(ctx, dbPools); syncErr != nil {
						logger.Warn("DB pool sync encountered errors", logger.Err(syncErr))
					} else {
						syncedFromDB = true
					}
				}
			}

			// Strategy 2 (fallback): Discover from factories via RPC
			if !syncedFromDB {
				logger.Info("Falling back to factory discovery for pool sync")
				if err := syncer.SyncPools(ctx); err != nil {
					logger.Warn("Factory pool sync encountered errors", logger.Err(err))
				}
			}

			// Load all registered pools from contract
			pools, err := syncer.GetAllPools(ctx)
			if err != nil {
				logger.Error("Failed to load pools after sync", logger.Err(err))
			}

			if len(pools) > 0 {
				a.arbitrumOnchain.SetPools(pools)

				// Build graph from pools
				graph := executor.NewArbitrumGraph()
				graph.BuildFromPools(pools)
				a.arbitrumOnchain.SetGraph(graph)

				logger.Info("Arbitrum on-chain pools synced and graph built",
					logger.Int("pools", len(pools)),
					logger.Int("routes", graph.GetRouteCount()),
				)
			} else {
				logger.Warn("No pools found after sync, on-chain executor will have no routes")
			}

			// Set up liquidity filter (periodic cleanup of low-liquidity pools, save ALL to DB)
			minLiqUSD := decimal.NewFromInt(10000) // default $10K
			if a.config.Executor.MinPoolLiquidityUSD > 0 {
				minLiqUSD = decimal.NewFromFloat(a.config.Executor.MinPoolLiquidityUSD)
			}
			arbFilterCfg := executor.ArbitrumFilterConfig(minLiqUSD)
			arbFilter := executor.NewLiquidityFilter(
				arbFilterCfg,
				a.arbitrumOnchain.GetPoolsSnapshot,
				a.arbitrumOnchain.CallScanReserves,
				a.arbitrumOnchain.SetPoolActive,
				a.arbitrumOnchain.GetNativePriceUSD,
				a.buildSavePoolStatesFn("arbitrum"),
			)
			a.arbitrumOnchain.SetLiquidityFilter(arbFilter)

			// Now start the block loop
			if err := a.arbitrumOnchain.Start(); err != nil {
				logger.Error("Failed to start Arbitrum on-chain executor", logger.Err(err))
			} else {
				logger.Info("Arbitrum on-chain executor started")
			}

			// Start CEX-DEX MEV module (uses same contract and pools)
			if a.config.MEV.Enabled {
				mevCfg := mev.MEVConfig{
					Enabled:           true,
					MinSpreadPct:      decimal.NewFromFloat(a.config.MEV.MinSpreadPct),
					MinProfitUSD:      decimal.NewFromFloat(a.config.MEV.MinProfitUSD),
					MaxSpreadPct:      decimal.NewFromFloat(a.config.MEV.MaxSpreadPct),
					CooldownMs:        a.config.MEV.CooldownMs,
					CircuitBreakerMax: int32(a.config.MEV.CircuitBreakerMax),
					BinanceSymbols:    a.config.MEV.BinanceSymbols,
				}

				adapter := mev.NewOnchainPoolAdapter(a.arbitrumOnchain)

				mevExec, mevErr := mev.NewMEVExecutor(
					mevCfg,
					evmClient,
					a.config.Executor.ArbitrumFlashBotAddress,
					adapter,
				)
				if mevErr != nil {
					logger.Warn("Failed to initialize MEV executor", logger.Err(mevErr))
				} else {
					a.mevExecutor = mevExec
					if a.benchTracker != nil {
						mevExec.SetBenchmarkTracker(a.benchTracker)
					}
					if startErr := a.mevExecutor.Start(context.Background()); startErr != nil {
						logger.Error("Failed to start MEV executor", logger.Err(startErr))
					} else {
						logger.Info("CEX-DEX MEV executor started",
							logger.String("contract", a.config.Executor.ArbitrumFlashBotAddress),
							logger.Int("symbols", len(mevCfg.BinanceSymbols)),
						)
					}
				}
			}
		}()
	}

	// Start Base on-chain executor (block-by-block flash arbitrage on Base L2)
	if a.baseOnchain != nil {
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("panic in onchain startup",
						logger.Any("recover", r),
						logger.String("chain", "base"),
					)
				}
			}()
			evmClient, ok := a.evmClients["base"]
			if !ok || evmClient == nil {
				logger.Warn("Base EVM client not available for pool sync")
				return
			}

			contractAddr := common.HexToAddress(a.config.Executor.BaseFlashBotAddress)
			parsedABI, err := a.baseOnchain.GetContractABI()
			if err != nil {
				logger.Error("Failed to get FlashBot ABI for Base pool syncer", logger.Err(err))
				return
			}

			wallet := evmClient.GetWallet()
			chainID := evmClient.GetChainID()

			syncer, syncerErr := executor.NewBasePoolSyncer(evmClient, contractAddr, parsedABI, wallet, chainID)
			if syncerErr != nil {
				logger.Error("Failed to create Base pool syncer", logger.Err(syncerErr))
				return
			}

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()

			// Strategy 1: Load pools from DB (fast, already discovered by scanner)
			syncedFromDB := false
			if a.poolRepo != nil {
				dbPoolsRaw, dbErr := a.poolRepo.GetPoolsByChain(ctx, "base")
				if dbErr != nil {
					logger.Warn("Failed to load Base pools from DB", logger.Err(dbErr))
				} else if len(dbPoolsRaw) > 0 {
					dbPools := make([]executor.DBPool, len(dbPoolsRaw))
					for i, p := range dbPoolsRaw {
						dbPools[i] = executor.DBPool{
							PoolAddress:    p.PoolAddress,
							DEX:            p.DEX,
							Token0Address:  p.Token0Address,
							Token1Address:  p.Token1Address,
							Token0Decimals: p.Token0Decimals,
							Token1Decimals: p.Token1Decimals,
							FeeBps:         p.FeeBps,
						}
					}

					logger.Info("Loaded Base pools from DB for contract registration",
						logger.Int("count", len(dbPools)),
					)

					if syncErr := syncer.SyncFromDBPools(ctx, dbPools); syncErr != nil {
						logger.Warn("Base DB pool sync encountered errors", logger.Err(syncErr))
					} else {
						syncedFromDB = true
					}
				}
			}

			// Strategy 2 (fallback): Discover from factories via RPC
			if !syncedFromDB {
				logger.Info("Falling back to factory discovery for Base pool sync")
				if err := syncer.SyncPools(ctx); err != nil {
					logger.Warn("Base factory pool sync encountered errors", logger.Err(err))
				}
			}

			// Load all registered pools from contract
			pools, err := syncer.GetAllPools(ctx)
			if err != nil {
				logger.Error("Failed to load Base pools after sync", logger.Err(err))
			}

			if len(pools) > 0 {
				a.baseOnchain.SetPools(pools)

				// Build graph from pools
				graph := executor.NewBaseGraph(a.state)
				// Wire EVM client for GasPriceOracle L1 fee queries
				if baseEvmClient, ok := a.evmClients["base"]; ok {
					graph.SetEVMClient(baseEvmClient)
				}
				graph.BuildFromPools(pools)
				a.baseOnchain.SetGraph(graph)

				logger.Info("Base on-chain pools synced and graph built",
					logger.Int("pools", len(pools)),
					logger.Int("routes", graph.GetRouteCount()),
				)
			} else {
				logger.Warn("No Base pools found after sync, on-chain executor will have no routes")
			}

			// Set up liquidity filter for Base (periodic cleanup + DB persistence)
			baseMinLiqUSD := decimal.NewFromInt(10000) // default $10K
			if a.config.Executor.MinPoolLiquidityUSD > 0 {
				baseMinLiqUSD = decimal.NewFromFloat(a.config.Executor.MinPoolLiquidityUSD)
			}
			baseFilterCfg := executor.BaseFilterConfig(baseMinLiqUSD)
			baseFilter := executor.NewLiquidityFilter(
				baseFilterCfg,
				a.baseOnchain.GetPoolsSnapshot,
				a.baseOnchain.CallScanReserves,
				a.baseOnchain.SetPoolActive,
				a.baseOnchain.GetNativePriceUSD,
				a.buildSavePoolStatesFn("base"),
			)
			a.baseOnchain.SetLiquidityFilter(baseFilter)

			// Now start the block loop
			if err := a.baseOnchain.Start(); err != nil {
				logger.Error("Failed to start Base on-chain executor", logger.Err(err))
			} else {
				logger.Info("Base on-chain executor started")
			}

			// Start Base CEX-DEX MEV module (uses same contract and pools)
			if a.config.MEV.BaseEnabled {
				mevCfg := mev.MEVConfig{
					Enabled:           true,
					MinSpreadPct:      decimal.NewFromFloat(a.config.MEV.MinSpreadPct),
					MinProfitUSD:      decimal.NewFromFloat(a.config.MEV.MinProfitUSD),
					MaxSpreadPct:      decimal.NewFromFloat(a.config.MEV.MaxSpreadPct),
					CooldownMs:        a.config.MEV.CooldownMs,
					CircuitBreakerMax: int32(a.config.MEV.CircuitBreakerMax),
					BinanceSymbols:    a.config.MEV.BaseBinanceSymbols,
				}

				adapter := mev.NewBasePoolAdapter(a.baseOnchain)

				mevExec, mevErr := mev.NewMEVExecutor(
					mevCfg,
					evmClient,
					a.config.Executor.BaseFlashBotAddress,
					adapter,
					mev.DefaultBaseTokenMappings(),
				)
				if mevErr != nil {
					logger.Warn("Failed to initialize Base MEV executor", logger.Err(mevErr))
				} else {
					a.baseMevExecutor = mevExec
					if a.benchTracker != nil {
						mevExec.SetBenchmarkTracker(a.benchTracker)
					}
					if startErr := a.baseMevExecutor.Start(context.Background()); startErr != nil {
						logger.Error("Failed to start Base MEV executor", logger.Err(startErr))
					} else {
						logger.Info("Base CEX-DEX MEV executor started",
							logger.String("contract", a.config.Executor.BaseFlashBotAddress),
							logger.Int("symbols", len(mevCfg.BinanceSymbols)),
						)
					}
				}
			}
		}()
	}

	// Start Avalanche on-chain executor (block-by-block flash arbitrage on Avalanche C-Chain)
	if a.avalancheOnchain != nil {
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("panic in onchain startup",
						logger.Any("recover", r),
						logger.String("chain", "avalanche"),
					)
				}
			}()
			evmClient, ok := a.evmClients["avalanche"]
			if !ok || evmClient == nil {
				logger.Warn("Avalanche EVM client not available for pool sync")
				return
			}

			contractAddr := common.HexToAddress(a.config.Executor.AvalancheFlashBotAddress)
			wallet := evmClient.GetWallet()
			chainID := evmClient.GetChainID()

			syncer, err := executor.NewAvalanchePoolSyncer(evmClient, contractAddr, wallet, chainID)
			if err != nil {
				logger.Error("Failed to create Avalanche pool syncer", logger.Err(err))
				return
			}

			// Connect honeypot checker so we skip registering pools with known honeypot tokens
			if a.security != nil {
				syncer.SetHoneypotChecker(func(chain, token string) bool {
					result, found := a.security.CheckTokenFast(chain, token)
					return found && result.IsHoneypot
				})
			}

			// 3h: register all ~60K flash-loan-eligible pools (batch=50, ~2s/batch ≈ 40min + margin)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Hour)
			defer cancel()

			// Strategy 1: Load pools from DB (fast, already discovered by scanner)
			syncedFromDB := false
			if a.poolRepo != nil {
				dbPoolsRaw, dbErr := a.poolRepo.GetPoolsByChain(ctx, "avalanche")
				if dbErr != nil {
					logger.Warn("Failed to load Avalanche pools from DB", logger.Err(dbErr))
				} else if len(dbPoolsRaw) > 0 {
					dbPools := make([]executor.DBPool, len(dbPoolsRaw))
					for i, p := range dbPoolsRaw {
						dbPools[i] = executor.DBPool{
							PoolAddress:    p.PoolAddress,
							DEX:            p.DEX,
							Token0Address:  p.Token0Address,
							Token1Address:  p.Token1Address,
							Token0Decimals: p.Token0Decimals,
							Token1Decimals: p.Token1Decimals,
							FeeBps:         p.FeeBps,
						}
					}

					logger.Info("Loaded Avalanche pools from DB for contract registration",
						logger.Int("count", len(dbPools)),
					)

					if syncErr := syncer.SyncFromDBPools(ctx, dbPools); syncErr != nil {
						logger.Warn("Avalanche DB pool sync encountered errors", logger.Err(syncErr))
					} else {
						syncedFromDB = true
					}
				}
			}

			// Strategy 2 (fallback): Discover from factories via RPC
			if !syncedFromDB {
				logger.Info("Falling back to factory discovery for Avalanche pool sync")
				if err := syncer.SyncPools(ctx); err != nil {
					logger.Warn("Avalanche factory pool sync encountered errors", logger.Err(err))
				}
			}

			// Load registered pools from contract BEFORE V3 sync so executor is ready immediately.
			// V3 sync takes 2+ minutes scanning factories — don't block executor.
			pools, err := syncer.GetAllPools(ctx)
			if err != nil {
				logger.Error("Failed to load Avalanche pools (pre-V3)", logger.Err(err))
			}

			var graph *executor.AvalancheGraph
			if len(pools) > 0 {
				a.avalancheOnchain.SetPools(pools)
				avaxMaxHops := a.config.Executor.MaxHopsAvalanche
				if avaxMaxHops <= 0 {
					avaxMaxHops = 3
				}
				graph = executor.NewAvalancheGraphFull(a.state, avaxMaxHops)
				graph.BuildFromPools(pools)
				a.avalancheOnchain.SetGraph(graph)
				logger.Info("Avalanche onchain executor READY (pre-V3)",
					logger.Int("pools", len(pools)),
				)
			}

			// Sync V3 pools (scans V3 factories — slow, 2+ min)
			if syncErr := syncer.SyncV3Pools(ctx); syncErr != nil {
				logger.Warn("Avalanche V3 pool sync encountered errors", logger.Err(syncErr))
			}

			// Reload pools after V3 sync to include newly registered V3 pools
			poolsAfterV3, err := syncer.GetAllPools(ctx)
			if err != nil {
				logger.Error("Failed to load Avalanche pools after V3 sync", logger.Err(err))
			}

			avaxMaxHops2 := a.config.Executor.MaxHopsAvalanche
			if avaxMaxHops2 <= 0 {
				avaxMaxHops2 = 3
			}
			if len(poolsAfterV3) > len(pools) {
				a.avalancheOnchain.SetPools(poolsAfterV3)
				graph = executor.NewAvalancheGraphFull(a.state, avaxMaxHops2)
				graph.BuildFromPools(poolsAfterV3)
				a.avalancheOnchain.SetGraph(graph)
				logger.Info("Avalanche onchain executor UPDATED with V3 pools",
					logger.Int("pools_before", len(pools)),
					logger.Int("pools_after", len(poolsAfterV3)),
				)
				pools = poolsAfterV3

				// Reclassify hot/cold after V3 pools added
				if pm := a.avalancheOnchain.GetPairMatcher(); pm != nil {
					poolToRoutes := graph.GetPoolToRoutesSnapshot()
					hotCount, coldCount := pm.ClassifyPools(pools, poolToRoutes)
					logger.Info("Avalanche pool tiers updated after V3 sync",
						logger.Int("hot", hotCount),
						logger.Int("cold", coldCount),
					)
				}
			}

			if len(pools) > 0 && graph != nil {

				// Load LB bin data + baseFactors in background so V2 trading starts immediately
				go func() {
					startLB := time.Now()
					logger.Info("Avalanche: starting background LB data fetch (multicall)")

					// Load baseFactors first (fast — single multicall per 300 pools)
					lbFactors := syncer.QueryLBBaseFactors(ctx, pools)
					if len(lbFactors) > 0 {
						graph.SetLBBaseFactorBatch(lbFactors)
						logger.Info("Avalanche: LB baseFactors loaded via multicall",
							logger.Int("count", len(lbFactors)),
							logger.String("elapsed", time.Since(startLB).Round(time.Millisecond).String()),
						)
					}

					// Load multi-bin data (±7 bins = 15 total per pool)
					lbBinData := syncer.QueryLBBinData(ctx, pools, 7)
					if len(lbBinData) > 0 {
						for poolIdx, data := range lbBinData {
							graph.SetLBBinData(poolIdx, data)
						}
						logger.Info("Avalanche: LB multi-bin data fully loaded via multicall",
							logger.Int("lb_pools", len(lbBinData)),
							logger.String("total_elapsed", time.Since(startLB).Round(time.Millisecond).String()),
						)
					}
				}()

				logger.Info("Avalanche on-chain pools synced and graph built",
					logger.Int("pools", len(pools)),
					logger.Int("routes", graph.GetRouteCount()),
				)

				// Persist ALL on-chain pools to DB so UI/API shows correct counts.
				if a.poolRepo != nil {
					a.saveOnchainPoolsToDB(ctx, "avalanche", pools)
				}

				// Classify pools into hot/cold tiers for tiered scanning.
				// Hot pools (in precomputed routes) → scan every block (~2s).
				// Cold pools (not in routes) → scan every 30 blocks (~60s).
				if a.poolRepo != nil && a.pairRepo != nil {
					pairMatcher := executor.NewAvalanchePairMatcher(a.poolRepo, a.pairRepo)

					// Resolve DEX names from scanner targets
					if a.scanner != nil {
						pairMatcher.SetDEXNameResolver(func(poolAddr common.Address) string {
							return a.scanner.GetTargetDEXName("avalanche", poolAddr.Hex())
						})
					}

					poolToRoutes := graph.GetPoolToRoutesSnapshot()
					hotCount, coldCount := pairMatcher.ClassifyPools(pools, poolToRoutes)
					logger.Info("Avalanche pool tiers initialized",
						logger.Int("hot", hotCount),
						logger.Int("cold", coldCount),
						logger.Int("cross_dex_pairs", pairMatcher.GetCrossDEXPairCount()),
					)

					a.avalancheOnchain.SetPairMatcher(pairMatcher)

					// Persist cross-DEX pairs to DB in background
					go func() {
						persistCtx, persistCancel := context.WithTimeout(context.Background(), 60*time.Second)
						defer persistCancel()
						if err := pairMatcher.PersistToDB(persistCtx); err != nil {
							logger.Warn("Failed to persist pair classifications to DB", logger.Err(err))
						}
					}()
				}
				// Start live pool discovery (PoolCreated/PairCreated/LBPairCreated events)
				go syncer.SubscribeNewPools(context.Background())
			} else {
				logger.Warn("No Avalanche pools found after sync, on-chain executor will have no routes")
			}

			// Feed ALL on-chain pools into off-chain scanner+detector instantly.
			// This replaces slow factory discovery — scanner gets all 64K+ pools immediately.
			if a.scanner != nil && len(pools) > 0 {
				// Set honeypot checker so scanner skips known bad tokens
				if a.security != nil {
					a.scanner.SetHoneypotChecker(func(chain, token string) bool {
						// Check onchain permanent blacklist first (8900+ tokens).
						// Without this, offchain detector sees "opportunities" through
						// tokens that onchain already confirmed as honeypots/scam.
						if a.avalancheOnchain != nil {
							if a.avalancheOnchain.IsTokenPermanentlyBlacklisted(token) {
								return true
							}
						}
						result, found := a.security.CheckTokenFast(chain, token)
						if !found {
							return false // unknown = allow (detector will check later)
						}
						return result.IsHoneypot || !result.CanSell
					})
				}

				// Map syncer factory names → scanner DEX IDs (registry names)
				// Syncer uses "traderjoe_v2_avax", scanner registry uses "traderjoe_v2"
				dexNameMap := map[string]string{
					"traderjoe_v2_avax":     "traderjoe_v2",
					"sushiswap_avax":        "sushiswap",
					"uniswap_v2_avax":       "uniswap_v2",
					"pangolin":              "pangolin",
					"traderjoe_lb_v22_avax": "traderjoe_lb",
					"traderjoe_lb_v21_avax": "traderjoe_lb",
					"traderjoe_lb_v20_avax": "traderjoe_lb",
					"uniswap_v3_avax":       "uniswap_v3",
					"pancakeswap_v3_avax":   "pancakeswap_v3",
					"sushiswap_v3_avax":     "sushiswap_v3",
				}

				// Convert on-chain pools to scanner format with normalized DEX names.
				// Also build poolIndex→dex lookup for reserve push callback.
				onchainPools := make([]scanner.OnchainPool, 0, len(pools))
				poolIndexDEX := make(map[uint64]string, len(pools)) // poolIndex → dex name
				noDEX := 0
				for _, p := range pools {
					dexName := syncer.GetPoolDEXName(p.Pool)

					// Normalize factory name → registry DEX ID
					if mapped, ok := dexNameMap[dexName]; ok {
						dexName = mapped
					}

					if dexName == "" {
						// Infer DEX from PoolType for pools registered from DB (no factory info)
						switch p.PoolType {
						case 0:
							dexName = "uniswap_v2" // generic V2
						case 1:
							dexName = "uniswap_v3" // V3 concentrated liquidity
						case 3:
							dexName = "uniswap_v3" // Algebra → treat as V3
						case 4:
							dexName = "traderjoe_lb"
						default:
							noDEX++
							continue
						}
					}

					// Store dex name by pool index for callback
					poolIndexDEX[p.Index] = dexName

					onchainPools = append(onchainPools, scanner.OnchainPool{
						PoolAddr:  strings.ToLower(p.Pool.Hex()),
						DEX:       dexName,
						Token0:    strings.ToLower(p.Token0.Hex()),
						Token1:    strings.ToLower(p.Token1.Hex()),
						Decimals0: p.Decimals0,
						Decimals1: p.Decimals1,
						Fee:       p.Fee,
						PoolType:  p.PoolType,
						Active:    p.Active,
					})
				}

				loaded := a.scanner.LoadPoolsFromOnchain("avalanche", onchainPools)
				logger.Info("On-chain pools fed to off-chain scanner",
					logger.Int("loaded", loaded),
					logger.Int("total_onchain", len(pools)),
					logger.Int("no_dex_name", noDEX),
				)

				// Register ALL pairs with detector for triangular + cross-DEX arb
				if a.detector != nil {
					registered := a.scanner.RegisterAllTargetsWithDetector()
					logger.Info("Off-chain detector pairs registered (cross-DEX + triangular)",
						logger.Int("cross_dex_pairs", registered),
					)
				}

				// BRIDGE: Replace detector's avalanche pairs with PairMatcher's cross-DEX pairs.
				// PairMatcher uses factory-based DEX name resolution, so it correctly identifies
				// cross-DEX pairs that scanner misses (scanner may assign generic "uniswap_v2"
				// to all V2 pools, collapsing distinct DEXes into one).
				if a.detector != nil && a.avalancheOnchain != nil {
					if pm := a.avalancheOnchain.GetPairMatcher(); pm != nil {
						tokenDecs := make(map[string]uint8, len(pools)*2)
						for _, p := range pools {
							t0 := strings.ToLower(p.Token0.Hex())
							t1 := strings.ToLower(p.Token1.Hex())
							if _, ok := tokenDecs[t0]; !ok {
								tokenDecs[t0] = p.Decimals0
							}
							if _, ok := tokenDecs[t1]; !ok {
								tokenDecs[t1] = p.Decimals1
							}
						}

						crossPairs := pm.GetCrossDEXPairsSnapshot()
						detectorPairs := make([]*detector.TokenPair, 0, len(crossPairs))
						for _, cp := range crossPairs {
							dexSet := make(map[string]struct{})
							for _, pi := range cp.Pools {
								dexSet[pi.DEX] = struct{}{}
							}
							dexes := make([]string, 0, len(dexSet))
							for d := range dexSet {
								dexes = append(dexes, d)
							}

							t0 := strings.ToLower(cp.TokenA.Hex())
							t1 := strings.ToLower(cp.TokenB.Hex())

							detectorPairs = append(detectorPairs, &detector.TokenPair{
								Token0:    t0,
								Token1:    t1,
								Token0Dec: tokenDecs[t0],
								Token1Dec: tokenDecs[t1],
								DEXes:     dexes,
								MinSpread: decimal.NewFromFloat(0.3),
							})
						}

						registered := a.detector.ReplacePairs("avalanche", detectorPairs)
						logger.Info("PairMatcher → Detector bridge: avalanche pairs replaced",
							logger.Int("cross_dex_from_matcher", len(crossPairs)),
							logger.Int("registered_in_detector", registered),
						)
					}
				}

				// Connect on-chain scan cycle → off-chain state manager
				// Every ~2s, on-chain scans 64K pool reserves via smart contract.
				// Push reserves + prices to state manager so off-chain detector has fresh data instantly.
				a.avalancheOnchain.SetOnReservesScanned(func(reserves []executor.OnchainReserveData, poolsMap map[uint64]*executor.OnchainPoolInfo) {
					pushed := 0
					noDEX := 0
					notSuccess := 0
					noPool := 0
					noReserves := 0
					skippedInactive := 0
					skippedHoneypot := 0
					for _, res := range reserves {
						if !res.Success {
							notSuccess++
							continue
						}
						pool, ok := poolsMap[res.PoolIndex]
						if !ok || pool == nil {
							noPool++
							continue
						}
						// Count inactive pools for diagnostics but DO NOT skip them.
						// Both onchain executor and offchain detector must see the same data.
						if !pool.Active {
							skippedInactive++
						}

						t0 := strings.ToLower(pool.Token0.Hex())
						t1 := strings.ToLower(pool.Token1.Hex())
						poolAddr := strings.ToLower(pool.Pool.Hex())

						// Skip honeypot/tax tokens
						if a.scanner.IsTokenUnsafe("avalanche", t0) || a.scanner.IsTokenUnsafe("avalanche", t1) {
							skippedHoneypot++
							continue
						}

						// Get DEX name from prebuilt map (covers ALL pools, not just scanner targets)
						dexName := poolIndexDEX[res.PoolIndex]
						if dexName == "" {
							// Fallback: try scanner target lookup
							dexName = a.scanner.GetTargetDEXName("avalanche", poolAddr)
						}
						if dexName == "" {
							noDEX++
							continue
						}

						var r0, r1 *big.Int

						// V2/Solidly: use Reserve0/Reserve1
						if (pool.PoolType == 0 || pool.PoolType == 2) && res.Reserve0 != nil && res.Reserve1 != nil {
							r0, r1 = res.Reserve0, res.Reserve1
						}
						// LB: use ReserveX/ReserveY (for reserves/liquidity only)
						if pool.PoolType == 4 && res.ReserveX != nil && res.ReserveY != nil {
							r0, r1 = res.ReserveX, res.ReserveY
						}
						// V3/Algebra: compute virtual reserves from sqrtPriceX96 + liquidity
						if (pool.PoolType == 1 || pool.PoolType == 3) &&
							res.SqrtPriceX96 != nil && res.SqrtPriceX96.Sign() > 0 &&
							res.Liquidity != nil && res.Liquidity.Sign() > 0 {
							q96 := new(big.Int).Lsh(big.NewInt(1), 96)
							vr0 := new(big.Int).Mul(res.Liquidity, q96)
							vr0.Div(vr0, res.SqrtPriceX96)
							vr1 := new(big.Int).Mul(res.Liquidity, res.SqrtPriceX96)
							vr1.Div(vr1, q96)
							r0, r1 = vr0, vr1
						}

						if r0 == nil || r1 == nil || r0.Sign() == 0 || r1.Sign() == 0 {
							noReserves++
							continue
						}

						// Push reserves (valid for all pool types)
						a.state.SetReservesByTokens("avalanche", dexName, poolAddr, t0, t1, r0, r1, pool.Decimals0, pool.Decimals1)

						// V3/Algebra: also push V3-specific data for detector math
						if (pool.PoolType == 1 || pool.PoolType == 3) &&
							res.SqrtPriceX96 != nil && res.SqrtPriceX96.Sign() > 0 {
							bReserves := &bcommon.Reserves{
								Reserve0:       r0,
								Reserve1:       r1,
								Fee:            int(pool.Fee),
								SqrtPriceX96:   new(big.Int).Set(res.SqrtPriceX96),
								TickLiquidity:  new(big.Int).Set(res.Liquidity),
								TokensReversed: strings.ToLower(pool.Token0.Hex()) > strings.ToLower(pool.Token1.Hex()),
							}
							a.state.SetReservesDirect("avalanche", dexName, poolAddr, t0, t1, bReserves, pool.Decimals0, pool.Decimals1)
						}

						// Calculate and push price
						if pool.PoolType == 4 {
							// LB (Liquidity Book): price = (1 + binStep/10000)^(activeId - 2^23)
							// adjusted for decimals difference: price_human = price_raw * 10^(dec0 - dec1)
							var binStep uint16
							if res.BinStep > 0 {
								binStep = res.BinStep
							} else {
								binStep = uint16(pool.Fee) // Fee stores binStep for LB pools
							}
							if res.ActiveId != nil && res.ActiveId.Sign() > 0 && binStep > 0 {
								// LB price formula: price = (1 + binStep/10000) ^ (activeId - 8388608)
								base := decimal.NewFromInt(1).Add(decimal.NewFromInt(int64(binStep)).Div(decimal.NewFromInt(10000)))
								exponent := res.ActiveId.Int64() - 8388608 // 2^23
								// Calculate price = base^exponent using repeated squaring
								var lbPrice decimal.Decimal
								if exponent >= 0 {
									lbPrice = decPow(base, exponent)
								} else {
									lbPrice = decimal.NewFromInt(1).Div(decPow(base, -exponent))
								}
								// Adjust for decimals: price_human = price_raw * 10^(dec0 - dec1)
								decDiff := int32(pool.Decimals0) - int32(pool.Decimals1)
								if decDiff != 0 {
									adjustment := decimal.New(1, decDiff)
									lbPrice = lbPrice.Mul(adjustment)
								}

								// Debug: log LB price calculation for known stablecoin pairs
								isStablePair := (strings.Contains(t0, "9702") || strings.Contains(t0, "b97e") || strings.Contains(t0, "c719")) &&
									(strings.Contains(t1, "9702") || strings.Contains(t1, "b97e") || strings.Contains(t1, "c719"))
								if isStablePair || lbPrice.GreaterThan(decimal.NewFromInt(100)) || lbPrice.LessThan(decimal.NewFromFloat(0.01)) {
									logger.Info("[LB-PRICE-DEBUG]",
										logger.String("pool", poolAddr),
										logger.String("dex", dexName),
										logger.String("t0", t0[:10]),
										logger.String("t1", t1[:10]),
										logger.Int("dec0", int(pool.Decimals0)),
										logger.Int("dec1", int(pool.Decimals1)),
										logger.Int("binStep", int(binStep)),
										logger.Int64("activeId", res.ActiveId.Int64()),
										logger.Int64("exponent", exponent),
										logger.String("lbPrice", lbPrice.StringFixed(8)),
										logger.String("reserveX", res.ReserveX.String()),
										logger.String("reserveY", res.ReserveY.String()),
									)
								}

								if lbPrice.IsPositive() {
									a.state.SetPriceDecimal("avalanche", dexName, t0, t1, lbPrice)
								}
							} else {
								// Fallback: push reserve-based "price" for LB pools without activeId
								// (less accurate but better than nothing)
								d0 := decimal.NewFromBigInt(r0, -int32(pool.Decimals0))
								d1 := decimal.NewFromBigInt(r1, -int32(pool.Decimals1))
								if d0.IsPositive() && d1.IsPositive() {
									price := d1.Div(d0)
									a.state.SetPriceDecimal("avalanche", dexName, t0, t1, price)
								}
							}
						} else {
							// V2/Solidly: price = reserve1/reserve0 (adjusted for decimals)
							d0 := decimal.NewFromBigInt(r0, -int32(pool.Decimals0))
							d1 := decimal.NewFromBigInt(r1, -int32(pool.Decimals1))
							if d0.IsPositive() && d1.IsPositive() {
								price := d1.Div(d0) // price of token0 in token1
								a.state.SetPriceDecimal("avalanche", dexName, t0, t1, price)
							}
						}
						pushed++
					}

					logger.Info("[ONCHAIN→OFFCHAIN] reserves push",
						logger.Int("total_input", len(reserves)),
						logger.Int("pushed", pushed),
						logger.Int("no_dex_name", noDEX),
						logger.Int("not_success", notSuccess),
						logger.Int("no_pool", noPool),
						logger.Int("no_reserves", noReserves),
						logger.Int("skipped_inactive", skippedInactive),
						logger.Int("skipped_honeypot", skippedHoneypot),
						logger.Int("pools_map", len(poolsMap)),
					)

					// Update route metrics in scanner discovery status.
					// Use onchain graph's unique pair count (covers ALL routes)
					// instead of offchain detector's limited pair count.
					routeCount := a.avalancheOnchain.GetRouteCount()
					graphPairs := a.avalancheOnchain.GetUniquePairCount()
					if routeCount > 0 || graphPairs > 0 {
						a.scanner.UpdateRouteMetrics(routeCount, graphPairs)
					}

					// Update pool/honeypot stats from on-chain executor
					totalPools, activePools, honeypotTokens := a.avalancheOnchain.GetPoolStats()
					if totalPools > 0 {
						a.scanner.UpdatePoolStats("avalanche", totalPools, activePools, honeypotTokens)
					}
				})
			}

			// Bridge onchain-found opportunities to offchain detector pipeline.
			// When onchain graph finds profitable routes, convert them to detector.Opportunity
			// and inject into the detector — same pipeline as offchain-found opps.
			if a.detector != nil {
				a.avalancheOnchain.SetOnOpportunitiesFound(func(opps []*executor.AvalancheOpportunity, poolsMap map[uint64]*executor.OnchainPoolInfo, blockNum uint64) {
					for _, onchainOpp := range opps {
						// Extract token path from route steps using poolsMap (already thread-safe snapshot)
						var tokens []string
						var pools []string
						var dexes []string

						for _, step := range onchainOpp.Steps {
							pidx := step.PoolIndex.Uint64()
							pool, ok := poolsMap[pidx]
							if !ok || pool == nil {
								continue
							}
							poolAddr := strings.ToLower(pool.Pool.Hex())
							pools = append(pools, poolAddr)
							// Get DEX name from scanner targets (same source as reserves push)
							dexName := a.scanner.GetTargetDEXName("avalanche", poolAddr)
							if dexName == "" {
								dexName = "unknown"
							}
							dexes = append(dexes, dexName)
							if len(tokens) == 0 {
								if step.ZeroForOne {
									tokens = append(tokens, strings.ToLower(pool.Token0.Hex()))
								} else {
									tokens = append(tokens, strings.ToLower(pool.Token1.Hex()))
								}
							}
							if step.ZeroForOne {
								tokens = append(tokens, strings.ToLower(pool.Token1.Hex()))
							} else {
								tokens = append(tokens, strings.ToLower(pool.Token0.Hex()))
							}
						}

						if len(tokens) < 2 || len(pools) == 0 {
							continue
						}

						// Determine opportunity type
						oppType := detector.OpportunityTypeTwoLeg
						if len(pools) == 3 {
							oppType = detector.OpportunityTypeTriangular
						} else if len(pools) > 3 {
							oppType = detector.OpportunityTypeFlashLoan
						}

						// Build key for deduplication
						oppKey := fmt.Sprintf("avalanche:%s:%s:%s", strings.Join(tokens, "-"), strings.Join(dexes, "-"), string(oppType))

						now := time.Now()

						// Calculate spread % from profit and flash amount
						flashAmountUSD := decimal.Zero
						if onchainOpp.FlashAmount != nil && onchainOpp.FlashAmount.Sign() > 0 {
							// Determine flash token decimals from the first step
							flashDec := int32(18) // default WAVAX
							if len(onchainOpp.Steps) > 0 {
								pidx := onchainOpp.Steps[0].PoolIndex.Uint64()
								if pool, ok := poolsMap[pidx]; ok && pool != nil {
									if onchainOpp.Steps[0].ZeroForOne {
										flashDec = int32(pool.Decimals0)
									} else {
										flashDec = int32(pool.Decimals1)
									}
								}
							}
							// Get correct USD price for the flash token
							flashTokenAddr := ""
							if len(tokens) > 0 {
								flashTokenAddr = tokens[0]
							}
							avaxPrice := a.avalancheOnchain.GetNativePriceUSD()
							flashTokenPrice := avaxPrice // default WAVAX
							flashTokenAddrLower := strings.ToLower(flashTokenAddr)
							// Stablecoins = $1
							if flashTokenAddrLower == "0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e" || // USDC
								flashTokenAddrLower == "0xa7d7079b0fead91f3e65f86e8915cb59c1a4c664" || // USDC.e
								flashTokenAddrLower == "0x9702230a8ea53601f5cd2dc00fdbc13d4df4a8c7" || // USDT
								flashTokenAddrLower == "0xc7198437980c041c805a1edcba50c1ce5db95118" || // USDT.e
								flashTokenAddrLower == "0xd586e7f844cea2f87f50152665bcbc2c279d8d70" { // DAI.e
								flashTokenPrice = decimal.NewFromInt(1)
							}
							flashAmountUSD = decimal.NewFromBigInt(onchainOpp.FlashAmount, -flashDec).Mul(flashTokenPrice)
						}
						spreadPct := decimal.Zero
						if flashAmountUSD.IsPositive() {
							spreadPct = onchainOpp.ProfitUSD.Div(flashAmountUSD).Mul(decimal.NewFromInt(100))
						}

						opp := &detector.Opportunity{
							ID:                 uuid.New().String(),
							Key:                oppKey,
							Type:               oppType,
							Status:             detector.StatusDetected,
							Chain:              "avalanche",
							Tokens:             tokens,
							BaseToken:          tokens[0],
							SpreadPct:          spreadPct,
							EstimatedProfitUSD: onchainOpp.ProfitUSD,
							OptimalAmountIn:    onchainOpp.FlashAmount,
							OptimalAmountInUSD: flashAmountUSD,
							EstimatedGas:       onchainOpp.GasEstimate,
							DetectedAt:         now,
							LastSeenAt:         now,
							ExpiresAt:          now.Add(10 * time.Second),
							ValidityWindow:     10 * time.Second,
							BlockNumber:        blockNum,
							Path:               make([]*detector.TradeLeg, len(pools)),
						}

						// Build trade legs with proper decimals
						for i, poolAddr := range pools {
							var tokenIn, tokenOut string
							var tokenInDec, tokenOutDec uint8
							if i < len(tokens)-1 {
								tokenIn = tokens[i]
								tokenOut = tokens[i+1]
							}
							var dex string
							if i < len(dexes) {
								dex = dexes[i]
							}
							// Get decimals from poolsMap
							if i < len(onchainOpp.Steps) {
								pidx := onchainOpp.Steps[i].PoolIndex.Uint64()
								if pool, ok := poolsMap[pidx]; ok && pool != nil {
									if onchainOpp.Steps[i].ZeroForOne {
										tokenInDec = pool.Decimals0
										tokenOutDec = pool.Decimals1
									} else {
										tokenInDec = pool.Decimals1
										tokenOutDec = pool.Decimals0
									}
								}
							}
							opp.Path[i] = &detector.TradeLeg{
								Index:       i,
								DEX:         dex,
								Pool:        poolAddr,
								TokenIn:     tokenIn,
								TokenOut:    tokenOut,
								TokenInDec:  tokenInDec,
								TokenOutDec: tokenOutDec,
							}
						}

						a.detector.InjectOnchainOpportunity(opp)
					}

					if len(opps) > 0 {
						logger.Info("[ONCHAIN→DETECTOR] opportunities bridged",
							logger.Uint64("block", blockNum),
							logger.Int("count", len(opps)),
						)
					}
				})
			}

			// Bridge BSC onchain opportunities to detector pipeline for frontend visibility.
			// Same pattern as Avalanche: convert BSCOpportunity → detector.Opportunity → WebSocket.
			if a.bscOnchain != nil && a.detector != nil {
				a.bscOnchain.SetOnOpportunitiesFound(func(opps []*executor.BSCOpportunity, poolsMap map[uint64]*executor.OnchainPoolInfo, blockNum uint64) {
					// Build reverse lookup: pool address → pool info (for decimals)
					poolByAddr := make(map[common.Address]*executor.OnchainPoolInfo, len(poolsMap))
					for _, p := range poolsMap {
						if p != nil {
							poolByAddr[p.Pool] = p
						}
					}

					for _, opp := range opps {
						if len(opp.Tokens) < 2 || len(opp.Steps) == 0 {
							continue
						}

						var poolAddrs []string
						var dexes []string

						for _, step := range opp.Steps {
							poolAddr := strings.ToLower(step.Pool.Hex())
							poolAddrs = append(poolAddrs, poolAddr)

							dexName := a.bscOnchain.GetPoolDEXName(step.Pool)
							if dexName == "" {
								// Fallback: generic name from pool type
								switch step.PoolType {
								case 0:
									dexName = "bsc_v2"
								case 1:
									dexName = "bsc_v3"
								case 2:
									dexName = "thena_v1"
								case 3:
									dexName = "dodo"
								default:
									dexName = "unknown"
								}
							}
							dexes = append(dexes, dexName)
						}

						// Convert token addresses to lowercase hex strings
						tokens := make([]string, len(opp.Tokens))
						for i, t := range opp.Tokens {
							tokens[i] = strings.ToLower(t.Hex())
						}

						// Determine opportunity type
						oppType := detector.OpportunityTypeTwoLeg
						if len(poolAddrs) == 3 {
							oppType = detector.OpportunityTypeTriangular
						} else if len(poolAddrs) > 3 {
							oppType = detector.OpportunityTypeFlashLoan
						}

						oppKey := fmt.Sprintf("bsc:%s:%s:%s", strings.Join(tokens, "-"), strings.Join(dexes, "-"), string(oppType))

						now := time.Now()

						// Calculate spread % from profit and flash amount
						flashAmountUSD := decimal.Zero
						if opp.FlashAmount != nil && opp.FlashAmount.Sign() > 0 {
							flashDec := int32(18) // BSC tokens are 18 decimals
							bnbPrice := a.bscOnchain.GetBNBPriceUSD()
							flashTokenPrice := bnbPrice
							flashTokenLower := tokens[0]
							// Stablecoins = $1
							if flashTokenLower == "0x55d398326f99059ff775485246999027b3197955" || // USDT
								flashTokenLower == "0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d" || // USDC
								flashTokenLower == "0xe9e7cea3dedca5984780bafc599bd69add087d56" || // BUSD
								flashTokenLower == "0x1af3f329e8be154074d8769d1ffa4ee058b1dbc3" { // DAI
								flashTokenPrice = decimal.NewFromInt(1)
							}
							flashAmountUSD = decimal.NewFromBigInt(opp.FlashAmount, -flashDec).Mul(flashTokenPrice)
						}
						spreadPct := decimal.Zero
						if flashAmountUSD.IsPositive() {
							spreadPct = opp.ProfitUSD.Div(flashAmountUSD).Mul(decimal.NewFromInt(100))
						}

						detOpp := &detector.Opportunity{
							ID:                 uuid.New().String(),
							Key:                oppKey,
							Type:               oppType,
							Status:             detector.StatusDetected,
							Chain:              "bsc",
							Tokens:             tokens,
							BaseToken:          tokens[0],
							SpreadPct:          spreadPct,
							EstimatedProfitUSD: opp.ProfitUSD,
							OptimalAmountIn:    opp.FlashAmount,
							OptimalAmountInUSD: flashAmountUSD,
							EstimatedGas:       opp.GasEstimate,
							DetectedAt:         now,
							LastSeenAt:         now,
							ExpiresAt:          now.Add(6 * time.Second), // BSC 3s blocks
							ValidityWindow:     6 * time.Second,
							BlockNumber:        blockNum,
							Path:               make([]*detector.TradeLeg, len(opp.Steps)),
						}

						// Build trade legs with proper decimals
						for i, step := range opp.Steps {
							var tokenIn, tokenOut string
							var tokenInDec, tokenOutDec uint8
							if i < len(tokens)-1 {
								tokenIn = tokens[i]
								tokenOut = tokens[i+1]
							}
							// Get decimals from poolMap by pool address
							if pool, ok := poolByAddr[step.Pool]; ok {
								if step.ZeroForOne {
									tokenInDec = pool.Decimals0
									tokenOutDec = pool.Decimals1
								} else {
									tokenInDec = pool.Decimals1
									tokenOutDec = pool.Decimals0
								}
							} else {
								tokenInDec = 18
								tokenOutDec = 18
							}
							var dex string
							if i < len(dexes) {
								dex = dexes[i]
							}
							detOpp.Path[i] = &detector.TradeLeg{
								Index:       i,
								DEX:         dex,
								Pool:        poolAddrs[i],
								TokenIn:     tokenIn,
								TokenOut:    tokenOut,
								TokenInDec:  tokenInDec,
								TokenOutDec: tokenOutDec,
							}
						}

						a.detector.InjectOnchainOpportunity(detOpp)
					}

					if len(opps) > 0 {
						logger.Info("[BSC→DETECTOR] opportunities bridged",
							logger.Uint64("block", blockNum),
							logger.Int("count", len(opps)),
						)
					}
				})
			}

			// Set up liquidity filter for Avalanche (periodic cleanup + DB persistence)
			avaxMinLiqUSD := decimal.NewFromInt(500) // $500 — Avalanche gas is cheap ($0.002/tx)
			if a.config.Executor.MinPoolLiquidityUSD > 0 {
				avaxMinLiqUSD = decimal.NewFromFloat(a.config.Executor.MinPoolLiquidityUSD)
			}
			avaxFilterCfg := executor.AvalancheFilterConfig(avaxMinLiqUSD)
			avaxFilter := executor.NewLiquidityFilter(
				avaxFilterCfg,
				a.avalancheOnchain.GetPoolsSnapshot,
				a.avalancheOnchain.CallScanReserves,
				a.avalancheOnchain.SetPoolActive,
				a.avalancheOnchain.GetNativePriceUSD,
				a.buildSavePoolStatesFn("avalanche"),
			)
			avaxFilter.SetOnFilterComplete(func() {
				a.avalancheOnchain.RebuildGraph()
			})
			a.avalancheOnchain.SetLiquidityFilter(avaxFilter)

			// Now start the block loop
			if err := a.avalancheOnchain.Start(); err != nil {
				logger.Error("Failed to start Avalanche on-chain executor", logger.Err(err))
			} else {
				logger.Info("Avalanche on-chain executor started")
			}

			// Start background subgraph syncer for automatic pool discovery
			subgraphSyncer := executor.NewAvalancheSubgraphSyncer(syncer)
			if subgraphSyncer != nil {
				subgraphSyncer.OnNewPools = func(subCtx context.Context, registeredCount int) {
					// Reload pools from contract and rebuild graph
					updatedPools, loadErr := syncer.GetAllPools(subCtx)
					if loadErr != nil {
						logger.Warn("Subgraph: failed to reload pools after discovery",
							logger.Err(loadErr),
						)
						return
					}
					if len(updatedPools) > 0 {
						a.avalancheOnchain.SetPools(updatedPools)
						// Use RebuildGraph which applies GRAPH-PREFILTER (skips Active=false pools)
						// and reclassifies hot/cold tiers automatically.
						a.avalancheOnchain.RebuildGraph()
						logger.Info("Subgraph: pools updated + filtered graph rebuilt",
							logger.Int("total_pools", len(updatedPools)),
							logger.Int("new_registered", registeredCount),
						)
					}
				}
				go subgraphSyncer.Start(ctx)
			}

			// NOTE: Avalanche CEX-DEX MEV module can be added when mev.NewAvalanchePoolAdapter
			// and mev.DefaultAvalancheTokenMappings are implemented.
		}()
	}

	// Warm security cache BEFORE any pool sync to avoid race condition
	// where all tokens appear as "unknown_not_scanned" (BSC: 273 pools instead of 5000+)
	if a.security != nil {
		logger.Info("Warming security cache from DB (synchronous)...")
		a.security.WarmCacheFromDB()
		logger.Info("Security cache warmup complete")
	}

	// Start BSC on-chain executor (block-by-block flash arbitrage on BSC)
	if a.bscOnchain != nil {
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("panic in BSC onchain startup",
						logger.Any("recover", r),
					)
				}
			}()

			syncer := a.bscOnchain.GetPoolSyncer()
			if syncer == nil {
				logger.Error("[BSC] Pool syncer not available")
				return
			}

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Hour)
			defer cancel()

			// Strategy 1: Load pools from DB (fast, already discovered by previous runs)
			syncedFromDB := false
			if a.poolRepo != nil {
				dbPoolsRaw, dbErr := a.poolRepo.GetPoolsByChain(ctx, "bsc")
				if dbErr != nil {
					logger.Warn("[BSC] Failed to load pools from DB", logger.Err(dbErr))
				} else if len(dbPoolsRaw) > 0 {
					dbPools := make([]executor.DBPool, 0, len(dbPoolsRaw))
					for _, p := range dbPoolsRaw {
						if p.IsHoneypot || !p.IsActive {
							continue // Skip honeypot/inactive pools from DB
						}
						dbPools = append(dbPools, executor.DBPool{
							PoolAddress:    p.PoolAddress,
							DEX:            p.DEX,
							Token0Address:  p.Token0Address,
							Token1Address:  p.Token1Address,
							Token0Decimals: p.Token0Decimals,
							Token1Decimals: p.Token1Decimals,
							FeeBps:         p.FeeBps,
						})
					}

					logger.Info("[BSC] Loaded pools from DB for contract registration",
						logger.Int("total_db", len(dbPoolsRaw)),
						logger.Int("clean", len(dbPools)),
						logger.Int("honeypot_skipped", len(dbPoolsRaw)-len(dbPools)),
					)

					if len(dbPools) > 0 {
						if syncErr := syncer.SyncFromDBPools(ctx, dbPools); syncErr != nil {
							logger.Warn("[BSC] DB pool sync encountered errors", logger.Err(syncErr))
						} else {
							syncedFromDB = true
						}
					}
				}
			}

			// Strategy 2 (fallback): Discover from factories via RPC
			if !syncedFromDB {
				logger.Info("[BSC] Falling back to factory discovery for pool sync")
				if err := syncer.SyncPools(ctx); err != nil {
					logger.Warn("[BSC] Factory pool sync encountered errors", logger.Err(err))
				}
			}

			// Pipeline: filter → DB save → register → graph
			// Step A: Get clean (filtered) pools and banned pools
			filteredPools := syncer.GetFilteredPools()
			bannedPools := syncer.GetBannedPools()

			logger.Info("[BSC] Pipeline: discovery + filtering done",
				logger.Int("clean_pools", len(filteredPools)),
				logger.Int("banned_pools", len(bannedPools)),
			)

			// Step B: Save ALL results to DB BEFORE contract registration
			if a.poolRepo != nil {
				// Save clean pools to DB
				if len(filteredPools) > 0 {
					a.saveBSCFilteredPoolsToDB(ctx, filteredPools, syncer)
				}

				// Save banned pools to DB (is_honeypot=true, honeypot_reason, is_active=false)
				if len(bannedPools) > 0 {
					a.saveBSCBannedPoolsToDB(ctx, bannedPools)
				}

				logger.Info("[BSC] Pipeline: DB persistence complete")
			}

			// Step C: Estimate cost → Register what we can, keep min reserve for trading
			// Min reserve: 0.008 BNB — enough for several arb executions while we wait for more BNB
			minReserveBNB := new(big.Int).Mul(big.NewInt(8), big.NewInt(1e15)) // 0.008 BNB = 8e15 wei

			var registeredCount int
			if len(filteredPools) > 0 {
				// Dynamic cost estimation BEFORE registration
				estimate, estErr := syncer.EstimateRegistrationCost(ctx)
				if estErr != nil {
					logger.Warn("[BSC] Pipeline: cost estimation failed, proceeding anyway",
						logger.Err(estErr),
					)
				} else {
					logger.Info("[BSC] Pipeline: registration cost estimate",
						logger.Int("total_pools", estimate.TotalPools),
						logger.Int("batch_size", estimate.BatchSize),
						logger.Int("total_batches", estimate.TotalBatches),
						logger.String("gas_price_gwei", fmt.Sprintf("%.4f", estimate.GasPriceGwei)),
						logger.Uint64("gas_per_batch", estimate.GasPerBatch),
						logger.String("total_cost_bnb", estimate.TotalCostBNB),
						logger.String("wallet_balance_bnb", estimate.BalanceBNB),
						logger.Bool("can_afford_all", estimate.CanAfford),
						logger.Int("affordable_pools", estimate.Affordable),
					)

					if !estimate.CanAfford {
						logger.Warn("[BSC] Pipeline: NOT ENOUGH BNB for all pools — will register what we can and keep reserve",
							logger.String("needed_bnb", estimate.TotalCostBNB),
							logger.String("have_bnb", estimate.BalanceBNB),
							logger.Int("can_register", estimate.Affordable),
							logger.Int("total_pools", estimate.TotalPools),
							logger.String("min_reserve_bnb", "0.008"),
						)
					}
				}

				// Register pools, stopping when balance hits min reserve
				registered, regErr := syncer.RegisterFilteredPools(ctx, minReserveBNB)
				registeredCount = registered
				if regErr != nil {
					logger.Warn("[BSC] Pipeline: contract registration stopped",
						logger.Err(regErr),
						logger.Int("registered", registered),
					)
				} else {
					logger.Info("[BSC] Pipeline: initial contract registration done",
						logger.Int("registered", registered),
						logger.Int("remaining", len(filteredPools)-registered),
					)
				}
			}

			// Bridge BSC reserves to state manager for frontend pool/price/honeypot visibility.
			a.bscOnchain.SetOnReservesScanned(func(reserves []executor.OnchainReserveData, poolsMap map[uint64]*executor.OnchainPoolInfo) {
				pushed := 0
				noDEX := 0
				notSuccess := 0
				noPool := 0
				noReserves := 0
				skippedHoneypot := 0
				dexPoolCounts := make(map[string]int, 16) // per-DEX pool count for scanner stats

				for _, res := range reserves {
					if !res.Success {
						notSuccess++
						continue
					}
					pool, ok := poolsMap[res.PoolIndex]
					if !ok || pool == nil {
						noPool++
						continue
					}

					t0 := strings.ToLower(pool.Token0.Hex())
					t1 := strings.ToLower(pool.Token1.Hex())
					poolAddr := strings.ToLower(pool.Pool.Hex())

					// Skip honeypot/tax tokens
					if a.scanner.IsTokenUnsafe("bsc", t0) || a.scanner.IsTokenUnsafe("bsc", t1) {
						skippedHoneypot++
						continue
					}

					// Get DEX name from pool syncer
					dexName := a.bscOnchain.GetPoolDEXName(pool.Pool)
					if dexName == "" {
						// Fallback: generic name from pool type
						switch pool.PoolType {
						case 0:
							dexName = "bsc_v2"
						case 1:
							dexName = "bsc_v3"
						case 2:
							dexName = "thena_v1"
						case 3:
							dexName = "dodo"
						}
					}
					if dexName == "" {
						noDEX++
						continue
					}

					dexPoolCounts[dexName]++

					var r0, r1 *big.Int
					// V2/Solidly: Reserve0/Reserve1
					if (pool.PoolType == 0 || pool.PoolType == 2) && res.Reserve0 != nil && res.Reserve1 != nil {
						r0, r1 = res.Reserve0, res.Reserve1
					}
					// V3: virtual reserves from sqrtPriceX96 + liquidity
					if pool.PoolType == 1 &&
						res.SqrtPriceX96 != nil && res.SqrtPriceX96.Sign() > 0 &&
						res.Liquidity != nil && res.Liquidity.Sign() > 0 {
						q96 := new(big.Int).Lsh(big.NewInt(1), 96)
						vr0 := new(big.Int).Mul(res.Liquidity, q96)
						vr0.Div(vr0, res.SqrtPriceX96)
						vr1 := new(big.Int).Mul(res.Liquidity, res.SqrtPriceX96)
						vr1.Div(vr1, q96)
						r0, r1 = vr0, vr1
					}
					// DODO: ReserveX/ReserveY
					if pool.PoolType == 3 && res.ReserveX != nil && res.ReserveY != nil {
						r0, r1 = res.ReserveX, res.ReserveY
					}

					if r0 == nil || r1 == nil || r0.Sign() == 0 || r1.Sign() == 0 {
						noReserves++
						continue
					}

					// Push reserves to state manager
					a.state.SetReservesByTokens("bsc", dexName, poolAddr, t0, t1, r0, r1, pool.Decimals0, pool.Decimals1)

					// Calculate and push price: price = reserve1/reserve0 (adjusted for decimals)
					d0 := decimal.NewFromBigInt(r0, -int32(pool.Decimals0))
					d1 := decimal.NewFromBigInt(r1, -int32(pool.Decimals1))
					if d0.IsPositive() && d1.IsPositive() {
						price := d1.Div(d0)
						a.state.SetPriceDecimal("bsc", dexName, t0, t1, price)
					}
					pushed++
				}

				if pushed > 0 || notSuccess > 100 {
					logger.Info("[BSC→STATE] reserves push",
						logger.Int("pushed", pushed),
						logger.Int("no_dex", noDEX),
						logger.Int("not_success", notSuccess),
						logger.Int("no_pool", noPool),
						logger.Int("no_reserves", noReserves),
						logger.Int("skipped_honeypot", skippedHoneypot),
					)
				}

				// Update route metrics for scanner discovery status (same as Avalanche).
				routeCount := a.bscOnchain.GetRouteCount()
				graphPairs := a.bscOnchain.GetUniquePairCount()
				if routeCount > 0 || graphPairs > 0 {
					a.scanner.UpdateRouteMetrics(routeCount, graphPairs)
				}

				// Update per-DEX pool stats for scanner status broadcast
				totalPools, activePools, honeypotTokens := a.bscOnchain.GetPoolStats()
				if totalPools > 0 && len(dexPoolCounts) > 0 {
					a.scanner.UpdatePoolStatsPerDEX("bsc", dexPoolCounts, totalPools, activePools, honeypotTokens)
				}
			})

			// Step D: START EXECUTOR IMMEDIATELY — don't wait for full registration
			// Graph is built from whatever is already registered in contract.
			a.bscOnchain.SetExternalSyncDone()

			// Attach mempool scanner before Start (BSC has public mempool)
			mempoolScanner := executor.NewBSCMempoolScanner(a.bscOnchain)
			a.bscOnchain.SetMempoolScanner(mempoolScanner)

			if err := a.bscOnchain.Start(); err != nil {
				logger.Error("[BSC] Failed to start on-chain executor", logger.Err(err))
			} else {
				logger.Info("[BSC] On-chain executor started",
					logger.Int("registered_pools", registeredCount),
					logger.Int("total_filtered", len(filteredPools)),
				)
			}

			// Step E: Background registration — continue registering pools as BNB becomes available
			remaining := syncer.GetUnregisteredPools()
			if len(remaining) > 0 {
				logger.Info("[BSC] Starting background pool registration",
					logger.Int("remaining_pools", len(remaining)),
					logger.String("min_reserve_bnb", "0.008"),
					logger.String("check_interval", "60s"),
				)
				go a.bscBackgroundRegistration(a.ctx, syncer, minReserveBNB)
			}
		}()
	}

	// Start Sonic on-chain executor (pool sync → graph build → block loop)
	if a.sonicOnchain != nil {
		go func() {
			sonicClient, ok := a.evmClients["sonic"]
			if !ok || sonicClient == nil {
				logger.Warn("[SONIC] No EVM client — skipping on-chain executor start")
				return
			}
			wallet := sonicClient.GetWallet()
			if wallet == nil {
				logger.Warn("[SONIC] No wallet — skipping on-chain executor start")
				return
			}
			contractAddr := common.HexToAddress(a.config.Executor.SonicFlashBotAddress)
			chainID := sonicClient.GetChainID()

			// Step A: Pool discovery via SonicPoolSyncer
			syncer, syncerErr := executor.NewSonicPoolSyncer(
				sonicClient,
				contractAddr,
				wallet,
				chainID,
			)
			if syncerErr != nil {
				logger.Warn("[SONIC] Failed to create pool syncer", logger.Err(syncerErr))
			}

			var pools []executor.OnchainPoolInfo
			if syncer != nil {
				syncCtx, syncCancel := context.WithTimeout(a.ctx, 30*time.Minute)
				syncErr := syncer.SyncPools(syncCtx)
				syncCancel()
				if syncErr != nil {
					logger.Warn("[SONIC] Pool sync failed, trying to load existing pools", logger.Err(syncErr))
				}

				loadCtx, loadCancel := context.WithTimeout(a.ctx, 30*time.Second)
				loaded, loadErr := syncer.GetAllPools(loadCtx)
				loadCancel()
				if loadErr != nil {
					logger.Warn("[SONIC] Failed to load pools from contract", logger.Err(loadErr))
				} else {
					pools = loaded
				}
			}

			if len(pools) > 0 {
				a.sonicOnchain.SetPools(pools)
				a.sonicOnchain.RebuildGraph()
				logger.Info("[SONIC] Pools loaded and graph built",
					logger.Int("pools", len(pools)),
				)
			}

			// Start live pool discovery (event-based + periodic registration)
			if syncer != nil {
				a.sonicOnchain.SetPoolSyncer(syncer)
				a.sonicOnchain.StartPoolDiscovery()
			}

			// Step B: Feed on-chain pools to off-chain scanner + detector
			if len(pools) > 0 && a.scanner != nil {
				// DEX name normalization map (factory name → scanner DEX ID)
				dexNameMap := map[string]string{
					"spookyswap_v2_sonic": "spookyswap_v2",
					"spookyswap_v3_sonic": "spookyswap_v3",
					"shadow_cl_sonic":     "shadow_cl",
					"swapx_sonic":         "swapx",
					"shadow_sonic":        "shadow",
					"equalizer_sonic":     "equalizer",
				}

				onchainPools := make([]scanner.OnchainPool, 0, len(pools))
				poolIndexDEX := make(map[uint64]string, len(pools))
				noDEXPools := 0
				for _, p := range pools {
					dexName := ""
					if syncer != nil {
						dexName = syncer.GetPoolDEXName(p.Pool)
					}
					if mapped, ok := dexNameMap[dexName]; ok {
						dexName = mapped
					}
					if dexName == "" {
						switch p.PoolType {
						case 0:
							dexName = "spookyswap_v2"
						case 1:
							dexName = "spookyswap_v3"
						case 2:
							dexName = "shadow"
						case 3:
							dexName = "swapx"
						default:
							noDEXPools++
							continue
						}
					}
					poolIndexDEX[p.Index] = dexName
					onchainPools = append(onchainPools, scanner.OnchainPool{
						PoolAddr:  strings.ToLower(p.Pool.Hex()),
						DEX:       dexName,
						Token0:    strings.ToLower(p.Token0.Hex()),
						Token1:    strings.ToLower(p.Token1.Hex()),
						Decimals0: p.Decimals0,
						Decimals1: p.Decimals1,
						Fee:       p.Fee,
						PoolType:  p.PoolType,
						Active:    p.Active,
					})
				}

				loaded := a.scanner.LoadPoolsFromOnchain("sonic", onchainPools)
				logger.Info("[SONIC] On-chain pools fed to off-chain scanner",
					logger.Int("loaded", loaded),
					logger.Int("total_onchain", len(pools)),
					logger.Int("no_dex_name", noDEXPools),
				)

				// Register ALL pairs with detector for cross-DEX arb
				if a.detector != nil {
					registered := a.scanner.RegisterAllTargetsWithDetector()
					logger.Info("[SONIC] Off-chain detector pairs registered",
						logger.Int("cross_dex_pairs", registered),
					)
				}

				// Connect on-chain reserve scan → off-chain state manager
				a.sonicOnchain.SetOnReservesScanned(func(reserves []executor.OnchainReserveData, poolsMap map[uint64]*executor.OnchainPoolInfo) {
					pushed := 0
					noDEXCount := 0
					notSuccess := 0
					noPool := 0
					noReserves := 0
					for _, res := range reserves {
						if !res.Success {
							notSuccess++
							continue
						}
						pool, ok := poolsMap[res.PoolIndex]
						if !ok || pool == nil {
							noPool++
							continue
						}

						t0 := strings.ToLower(pool.Token0.Hex())
						t1 := strings.ToLower(pool.Token1.Hex())
						poolAddr := strings.ToLower(pool.Pool.Hex())

						// Skip honeypot/tax tokens
						if a.scanner.IsTokenUnsafe("sonic", t0) || a.scanner.IsTokenUnsafe("sonic", t1) {
							continue
						}

						dexName := poolIndexDEX[res.PoolIndex]
						if dexName == "" {
							dexName = a.scanner.GetTargetDEXName("sonic", poolAddr)
						}
						if dexName == "" {
							noDEXCount++
							continue
						}

						var r0, r1 *big.Int
						// V2/Solidly
						if (pool.PoolType == 0 || pool.PoolType == 2) && res.Reserve0 != nil && res.Reserve1 != nil {
							r0, r1 = res.Reserve0, res.Reserve1
						}
						// V3/Algebra
						if (pool.PoolType == 1 || pool.PoolType == 3) &&
							res.SqrtPriceX96 != nil && res.SqrtPriceX96.Sign() > 0 &&
							res.Liquidity != nil && res.Liquidity.Sign() > 0 {
							q96 := new(big.Int).Lsh(big.NewInt(1), 96)
							vr0 := new(big.Int).Mul(res.Liquidity, q96)
							vr0.Div(vr0, res.SqrtPriceX96)
							vr1 := new(big.Int).Mul(res.Liquidity, res.SqrtPriceX96)
							vr1.Div(vr1, q96)
							r0, r1 = vr0, vr1
						}

						if r0 == nil || r1 == nil || r0.Sign() == 0 || r1.Sign() == 0 {
							noReserves++
							continue
						}

						a.state.SetReservesByTokens("sonic", dexName, poolAddr, t0, t1, r0, r1, pool.Decimals0, pool.Decimals1)

						// V3/Algebra: push V3-specific data
						if (pool.PoolType == 1 || pool.PoolType == 3) &&
							res.SqrtPriceX96 != nil && res.SqrtPriceX96.Sign() > 0 {
							bReserves := &bcommon.Reserves{
								Reserve0:       r0,
								Reserve1:       r1,
								Fee:            int(pool.Fee),
								SqrtPriceX96:   new(big.Int).Set(res.SqrtPriceX96),
								TickLiquidity:  new(big.Int).Set(res.Liquidity),
								TokensReversed: t0 > t1,
							}
							a.state.SetReservesDirect("sonic", dexName, poolAddr, t0, t1, bReserves, pool.Decimals0, pool.Decimals1)
						}

						// Calculate and push price
						d0 := decimal.NewFromBigInt(r0, -int32(pool.Decimals0))
						d1 := decimal.NewFromBigInt(r1, -int32(pool.Decimals1))
						if d0.IsPositive() && d1.IsPositive() {
							price := d1.Div(d0)
							a.state.SetPriceDecimal("sonic", dexName, t0, t1, price)
						}
						pushed++
					}

					if pushed > 0 || noDEXCount > 0 {
						logger.Info("[SONIC→OFFCHAIN] reserves push",
							logger.Int("pushed", pushed),
							logger.Int("no_dex", noDEXCount),
							logger.Int("not_success", notSuccess),
							logger.Int("no_pool", noPool),
							logger.Int("no_reserves", noReserves),
						)
					}

					// Update route metrics for scanner discovery status (same as Avalanche/BSC).
					routeCount := a.sonicOnchain.GetRouteCount()
					graphPairs := a.sonicOnchain.GetUniquePairCount()
					if routeCount > 0 || graphPairs > 0 {
						a.scanner.UpdateRouteMetrics(routeCount, graphPairs)
					}
				})

				// Bridge onchain opportunities to offchain detector
				if a.detector != nil {
					a.sonicOnchain.SetOnOpportunitiesFound(func(opps []*executor.SonicOpportunity, poolsMap map[uint64]*executor.OnchainPoolInfo, blockNum uint64) {
						for _, onchainOpp := range opps {
							var tokens []string
							var poolAddrs []string
							var dexes []string

							for _, step := range onchainOpp.Steps {
								pidx := step.PoolIndex.Uint64()
								pool, ok := poolsMap[pidx]
								if !ok || pool == nil {
									continue
								}
								pAddr := strings.ToLower(pool.Pool.Hex())
								poolAddrs = append(poolAddrs, pAddr)
								dName := poolIndexDEX[pidx]
								if dName == "" {
									dName = a.scanner.GetTargetDEXName("sonic", pAddr)
								}
								if dName == "" {
									dName = "unknown"
								}
								dexes = append(dexes, dName)
								if len(tokens) == 0 {
									if step.ZeroForOne {
										tokens = append(tokens, strings.ToLower(pool.Token0.Hex()))
									} else {
										tokens = append(tokens, strings.ToLower(pool.Token1.Hex()))
									}
								}
								if step.ZeroForOne {
									tokens = append(tokens, strings.ToLower(pool.Token1.Hex()))
								} else {
									tokens = append(tokens, strings.ToLower(pool.Token0.Hex()))
								}
							}

							if len(tokens) < 2 || len(poolAddrs) == 0 {
								continue
							}

							oppType := detector.OpportunityTypeTwoLeg
							if len(poolAddrs) == 3 {
								oppType = detector.OpportunityTypeTriangular
							} else if len(poolAddrs) > 3 {
								oppType = detector.OpportunityTypeFlashLoan
							}

							oppKey := fmt.Sprintf("sonic:%s:%s:%s", strings.Join(tokens, "-"), strings.Join(dexes, "-"), string(oppType))
							now := time.Now()

							opp := &detector.Opportunity{
								ID:                 uuid.New().String(),
								Key:                oppKey,
								Type:               oppType,
								Status:             detector.StatusDetected,
								Chain:              "sonic",
								Tokens:             tokens,
								BaseToken:          tokens[0],
								SpreadPct:          decimal.Zero,
								EstimatedProfitUSD: onchainOpp.ProfitUSD,
								OptimalAmountIn:    onchainOpp.FlashAmount,
								EstimatedGas:       onchainOpp.GasEstimate,
								DetectedAt:         now,
								LastSeenAt:         now,
								ExpiresAt:          now.Add(5 * time.Second),
								ValidityWindow:     5 * time.Second,
								BlockNumber:        blockNum,
								Path:               make([]*detector.TradeLeg, len(poolAddrs)),
							}

							for i, pAddr := range poolAddrs {
								var tokenIn, tokenOut string
								var tokenInDec, tokenOutDec uint8
								if i < len(tokens)-1 {
									tokenIn = tokens[i]
									tokenOut = tokens[i+1]
								}
								var dex string
								if i < len(dexes) {
									dex = dexes[i]
								}
								if i < len(onchainOpp.Steps) {
									pidx := onchainOpp.Steps[i].PoolIndex.Uint64()
									if pool, ok := poolsMap[pidx]; ok && pool != nil {
										if onchainOpp.Steps[i].ZeroForOne {
											tokenInDec = pool.Decimals0
											tokenOutDec = pool.Decimals1
										} else {
											tokenInDec = pool.Decimals1
											tokenOutDec = pool.Decimals0
										}
									}
								}
								opp.Path[i] = &detector.TradeLeg{
									Index:       i,
									DEX:         dex,
									Pool:        pAddr,
									TokenIn:     tokenIn,
									TokenOut:    tokenOut,
									TokenInDec:  tokenInDec,
									TokenOutDec: tokenOutDec,
								}
							}

							a.detector.InjectOnchainOpportunity(opp)
						}

						if len(opps) > 0 {
							logger.Info("[SONIC→DETECTOR] opportunities bridged",
								logger.Uint64("block", blockNum),
								logger.Int("count", len(opps)),
							)
						}
					})
				}
			}

			// Step C: Start executor
			if err := a.sonicOnchain.Start(); err != nil {
				logger.Error("[SONIC] Failed to start on-chain executor", logger.Err(err))
			} else {
				logger.Info("[SONIC] On-chain executor started",
					logger.Int("pools", len(pools)),
				)
			}

			// Step D: Background event-based new pool discovery
			if syncer != nil {
				go syncer.SubscribeNewPools(a.ctx)
			}
		}()
	}

	// Start liquidation monitor (lending protocol liquidation on BSC + Avalanche)
	if a.liquidationMonitor != nil {
		if err := a.liquidationMonitor.Start(); err != nil {
			logger.Error("[LIQUIDATION] Failed to start monitor", logger.Err(err))
		} else {
			logger.Info("[LIQUIDATION] Monitor started")
		}
	}

	// Start keeper manager (Beefy/YieldYak harvest bot)
	if a.config.Keeper.Enabled {
		bscClient := a.evmClients["bsc"]
		avaxClient := a.evmClients["avalanche"]
		keeperCfg := keeper.KeeperConfig{
			Enabled:            a.config.Keeper.Enabled,
			MinProfitUSD:       a.config.Keeper.MinProfitUSD,
			ScanIntervalSec:    a.config.Keeper.ScanIntervalSec,
			MaxConcurrentCalls: a.config.Keeper.MaxConcurrentCalls,
		}
		keeperCfg.Beefy.BSC.Enabled = a.config.Keeper.Beefy.BSC.Enabled
		keeperCfg.Beefy.BSC.MinTVLUSD = a.config.Keeper.Beefy.BSC.MinTVLUSD
		keeperCfg.Beefy.Avalanche.Enabled = a.config.Keeper.Beefy.Avalanche.Enabled
		keeperCfg.Beefy.Avalanche.MinTVLUSD = a.config.Keeper.Beefy.Avalanche.MinTVLUSD
		keeperCfg.YieldYak.Avalanche.Enabled = a.config.Keeper.YieldYak.Avalanche.Enabled
		keeperCfg.YieldYak.Avalanche.MinRewardUSD = a.config.Keeper.YieldYak.Avalanche.MinRewardUSD

		a.keeperManager = keeper.NewKeeperManager(keeperCfg, bscClient, avaxClient)
		go a.keeperManager.Start(a.ctx)
		logger.Info("[KEEPER] Manager started")
	}

	// Start security checker (batch honeypot scanner, etc.)
	if a.security != nil {
		if err := a.security.Start(); err != nil {
			logger.Warn("Failed to start security checker", logger.Err(err))
		} else {
			logger.Info("Security checker started")
		}
	}

	// Start risk manager
	if a.riskManager != nil {
		if err := a.riskManager.Start(); err != nil {
			logger.Warn("Failed to start risk manager", logger.Err(err))
		} else {
			logger.Info("Risk manager started")
		}
	}

	// Start V2 Pool Discovery Worker (background pool fetching)
	if a.poolDiscovery != nil {
		if err := a.poolDiscovery.Start(); err != nil {
			logger.Warn("Failed to start pool discovery worker", logger.Err(err))
		} else {
			logger.Info("V2 Pool Discovery Worker started")
		}
	}

	// Start V2 Priority Scanner (fast arbitrage pair scanning)
	if a.priorityScanner != nil {
		if err := a.priorityScanner.Start(); err != nil {
			logger.Warn("Failed to start priority scanner", logger.Err(err))
		} else {
			logger.Info("V2 Priority Scanner started")
		}
	}

	// Start Balance Syncer (fetches wallet balances from blockchain every second)
	if a.balanceSyncer != nil {
		if err := a.balanceSyncer.Start(); err != nil {
			logger.Warn("Failed to start balance syncer", logger.Err(err))
		} else {
			logger.Info("Balance syncer started")
		}
	}

	// Start Icon Fetcher (periodically fetches missing token icons from CDN sources)
	if a.iconRepo != nil {
		a.iconFetcher = services.NewIconFetcher(a.iconRepo)
		if err := a.iconFetcher.Start(); err != nil {
			logger.Warn("Failed to start icon fetcher", logger.Err(err))
		} else {
			logger.Info("Icon fetcher started")
		}
	}

	return nil
}

// mainLoop is the main processing loop
func (a *App) mainLoop() {
	defer a.wg.Done()

	ticker := time.NewTicker(a.config.Trading.ScanInterval)
	defer ticker.Stop()

	logger.Info("Main processing loop started",
		logger.Any("scan_interval", a.config.Trading.ScanInterval),
	)

	for {
		select {
		case <-a.ctx.Done():
			logger.Info("Main loop shutting down")
			return

		case <-ticker.C:
			if a.paused.Load() {
				continue
			}

			// Process cycle
			a.processCycle()
		}
	}
}

// processCycle runs one processing cycle
func (a *App) processCycle() {
	// Main trading cycle:
	// 1. Scan for price updates from blockchain clients
	a.updatePrices()

	// 2. Let detector find opportunities (runs in background)
	// 3. Risk manager validates opportunities
	// 4. Executor handles execution

	// Update metrics
	metrics.Get().Uptime.Add(a.config.Trading.ScanInterval.Seconds())
}

// updatePrices fetches latest prices from all connected chains
// Note: Price updates are typically handled by the scanner service
func (a *App) updatePrices() {
	// Prices are updated by the scanner which runs continuously
	// and updates the state manager with new prices
	// This method is kept for future direct price fetching if needed
}

// saveBSCFilteredPoolsToDB persists clean filtered pools (DiscoveredPool) to PostgreSQL.
// Called BEFORE contract registration — these are discovery results after honeypot filtering.
func (a *App) saveBSCFilteredPoolsToDB(ctx context.Context, pools []executor.DiscoveredPool, syncer *executor.BSCPoolSyncer) {
	pgPools := make([]*postgres.Pool, 0, len(pools))
	for _, p := range pools {
		dex := p.Factory
		if dex == "" && syncer != nil {
			dex = syncer.GetPoolDEXName(p.Pool)
		}
		pgPools = append(pgPools, &postgres.Pool{
			Chain:          "bsc",
			DEX:            dex,
			PoolAddress:    p.Pool.Hex(),
			Token0Address:  p.Token0.Hex(),
			Token1Address:  p.Token1.Hex(),
			Token0Decimals: int(p.Decimals0),
			Token1Decimals: int(p.Decimals1),
			FeeBps:         int(p.Fee),
			IsActive:       true,
			IsHoneypot:     false,
		})
	}

	if err := a.poolRepo.UpsertPoolsBatch(ctx, pgPools); err != nil {
		logger.Warn("[BSC] Failed to persist filtered pools to DB",
			logger.Int("count", len(pgPools)),
			logger.Err(err),
		)
	} else {
		logger.Info("[BSC] Filtered pools persisted to DB",
			logger.Int("count", len(pgPools)),
		)
	}
}

// saveBSCPoolsToDB persists clean registered BSC pools to PostgreSQL.
func (a *App) saveBSCPoolsToDB(ctx context.Context, pools []executor.OnchainPoolInfo, syncer *executor.BSCPoolSyncer) {
	pgPools := make([]*postgres.Pool, 0, len(pools))
	for _, p := range pools {
		dex := ""
		if syncer != nil {
			dex = syncer.GetPoolDEXName(p.Pool)
		}
		pgPools = append(pgPools, &postgres.Pool{
			Chain:          "bsc",
			DEX:            dex,
			PoolAddress:    p.Pool.Hex(),
			Token0Address:  p.Token0.Hex(),
			Token1Address:  p.Token1.Hex(),
			Token0Decimals: int(p.Decimals0),
			Token1Decimals: int(p.Decimals1),
			FeeBps:         int(p.Fee),
			IsActive:       true,
			IsHoneypot:     false,
		})
	}

	if err := a.poolRepo.UpsertPoolsBatch(ctx, pgPools); err != nil {
		logger.Warn("[BSC] Failed to persist clean pools to DB",
			logger.Int("count", len(pgPools)),
			logger.Err(err),
		)
	} else {
		logger.Info("[BSC] Clean pools persisted to DB",
			logger.Int("count", len(pgPools)),
		)
	}
}

// saveBSCBannedPoolsToDB persists banned/honeypot BSC pools to PostgreSQL with ban reasons.
func (a *App) saveBSCBannedPoolsToDB(ctx context.Context, bannedPools []executor.BannedPoolInfo) {
	pgPools := make([]*postgres.Pool, 0, len(bannedPools))
	for _, bp := range bannedPools {
		pgPools = append(pgPools, &postgres.Pool{
			Chain:          "bsc",
			DEX:            bp.Pool.Factory,
			PoolAddress:    bp.Pool.Pool.Hex(),
			Token0Address:  bp.Pool.Token0.Hex(),
			Token1Address:  bp.Pool.Token1.Hex(),
			Token0Decimals: int(bp.Pool.Decimals0),
			Token1Decimals: int(bp.Pool.Decimals1),
			FeeBps:         int(bp.Pool.Fee),
			IsActive:       false,
			IsHoneypot:     true,
			HoneypotReason: bp.BanReason,
		})
	}

	if err := a.poolRepo.UpsertPoolsBatch(ctx, pgPools); err != nil {
		logger.Warn("[BSC] Failed to persist banned pools to DB",
			logger.Int("count", len(pgPools)),
			logger.Err(err),
		)
	} else {
		logger.Info("[BSC] Banned pools persisted to DB",
			logger.Int("count", len(pgPools)),
		)
	}
}

// bscBackgroundRegistration periodically checks wallet balance and continues
// registering BSC pools when enough BNB is available (above minReserveWei).
// Runs until all pools are registered or context is cancelled.
func (a *App) bscBackgroundRegistration(ctx context.Context, syncer *executor.BSCPoolSyncer, minReserveWei *big.Int) {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			logger.Info("[BSC] Background registration stopped — context cancelled")
			return
		case <-ticker.C:
			remaining := syncer.GetUnregisteredPools()
			if len(remaining) == 0 {
				logger.Info("[BSC] Background registration complete — all pools registered")
				// Rebuild graph to include newly registered pools
				if a.bscOnchain != nil {
					a.bscOnchain.TriggerGraphRebuild()
				}
				return
			}

			// Try to register more
			registered, err := syncer.RegisterFilteredPools(ctx, minReserveWei)
			if err != nil {
				logger.Debug("[BSC] Background registration batch failed",
					logger.Err(err),
				)
				continue
			}

			if registered > 0 {
				newRemaining := syncer.GetUnregisteredPools()
				logger.Info("[BSC] Background registration progress",
					logger.Int("just_registered", registered),
					logger.Int("remaining", len(newRemaining)),
					logger.Int("total_registered", syncer.GetRegisteredCount()),
				)
				// Trigger graph rebuild so new pools are immediately usable for arb
				if a.bscOnchain != nil {
					a.bscOnchain.TriggerGraphRebuild()
				}
			}
		}
	}
}

// Stop stops the application gracefully
func (a *App) Stop() error {
	txgate.Shutdown()

	if a.tokenApprover != nil {
		a.tokenApprover.Stop()
	}
	logger.Info("Stopping NeuroArb application...")

	a.running.Store(false)
	a.cancel()

	// Stop core services
	if a.scanner != nil {
		a.scanner.Stop()
	}
	if a.detector != nil {
		a.detector.Stop()
	}
	if a.executionLoop != nil {
		a.executionLoop.Stop()
	}
	if a.baseMevExecutor != nil {
		a.baseMevExecutor.Stop()
	}
	if a.baseOnchain != nil {
		a.baseOnchain.Stop()
	}
	if a.mevExecutor != nil {
		a.mevExecutor.Stop()
	}
	if a.arbitrumOnchain != nil {
		a.arbitrumOnchain.Stop()
	}
	if a.liquidationMonitor != nil {
		a.liquidationMonitor.Stop()
	}
	if a.avalancheOnchain != nil {
		a.avalancheOnchain.Stop()
	}
	if a.bscOnchain != nil {
		a.bscOnchain.Stop()
	}
	if a.sonicOnchain != nil {
		a.sonicOnchain.Stop()
	}
	if a.executor != nil {
		a.executor.Stop()
	}
	if a.riskManager != nil {
		a.riskManager.Stop()
	}

	// Stop V2 discovery services
	if a.poolDiscovery != nil {
		a.poolDiscovery.Stop()
	}
	if a.priorityScanner != nil {
		a.priorityScanner.Stop()
	}

	// Stop pool writer (serialized DB writes) before closing DB
	if a.poolWriter != nil {
		a.poolWriter.Stop()
	}

	// Stop icon fetcher
	if a.iconFetcher != nil {
		a.iconFetcher.Stop()
	}

	// Stop balance syncer
	if a.balanceSyncer != nil {
		a.balanceSyncer.Stop()
	}

	// Stop Neural Brain System
	if a.brain != nil {
		a.brain.Stop()
		logger.Info("Neural Brain stopped")
	}

	// Persist brain birth time on shutdown (so maturity survives restarts)
	if !a.brainBirthTime.IsZero() {
		if err := brain.SaveBirthTime("data/brain_birth.json", a.brainBirthTime); err != nil {
			logger.Error("Failed to save brain birth time on shutdown", logger.Err(err))
		} else {
			logger.Info("Brain birth time persisted on shutdown",
				logger.String("birth_time", a.brainBirthTime.Format(time.RFC3339)),
			)
		}
	}

	// Close ML client connection before killing Python process
	if a.mlClient != nil {
		if err := a.mlClient.Close(); err != nil {
			logger.Warn("Failed to close ML client", logger.Err(err))
		} else {
			logger.Info("ML client closed")
		}
	}

	// Stop Python Brain ML process (SIGTERM then SIGKILL after 5s)
	a.stopBrainML()

	if a.sandbox != nil {
		a.sandbox.Stop()
	}
	if a.consolidation != nil {
		a.consolidation.Stop()
	}
	if a.shortTermMemory != nil {
		a.shortTermMemory.Stop()
	}

	// Stop API server BEFORE wg.Wait() to prevent deadlock.
	// The API server goroutine is tracked in wg, so wg.Wait() would block forever
	// if the API server isn't stopped first.
	if a.apiServer != nil {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		a.apiServer.Stop(shutdownCtx)
		shutdownCancel()
	}

	// Stop Telegram bot gracefully
	if a.telegramBot != nil {
		a.telegramBot.Stop()
		logger.Info("Telegram bot stopped")
	}

	// Stop metrics server gracefully
	if a.metricsServer != nil {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := a.metricsServer.Shutdown(shutdownCtx); err != nil {
			logger.Warn("Metrics server shutdown error", logger.Err(err))
		}
		shutdownCancel()
	}

	// Wait for goroutines with timeout
	done := make(chan struct{})
	go func() {
		a.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		logger.Info("All goroutines stopped")
	case <-time.After(30 * time.Second):
		logger.Warn("Shutdown timeout, forcing exit")
	}

	// Close streaming
	if a.streamManager != nil {
		a.streamManager.Close()
	}
	if a.yellowstoneClient != nil {
		a.yellowstoneClient.Stop()
	}

	// Close connections
	if a.tonClient != nil {
		a.tonClient.Close()
	}

	// Close ChainManager (closes all EVM + Solana clients) or close individually
	if a.chainManager != nil {
		a.chainManager.Close()
	} else {
		for name, client := range a.evmClients {
			logger.Debug("Closing EVM client", logger.String("chain", name))
			client.Close()
		}
	}

	// Close provider manager
	if a.providerMgr != nil {
		a.providerMgr.Close()
	}

	if a.redis != nil {
		a.redis.Close()
	}

	if a.clickhouse != nil {
		a.clickhouse.Close()
	}

	if a.postgres != nil {
		a.postgres.Close()
	}

	if a.state != nil {
		a.state.Close()
	}

	logger.Info("NeuroArb application stopped",
		logger.Any("uptime", time.Since(a.startTime)),
	)

	return nil
}

// Pause pauses trading
func (a *App) Pause() {
	a.paused.Store(true)
	txgate.Pause()
	logger.Info("Trading paused")
}

// Resume resumes trading
func (a *App) Resume() {
	a.paused.Store(false)
	txgate.Resume()
	logger.Info("Trading resumed")
}

// IsRunning returns true if the app is running
func (a *App) IsRunning() bool {
	return a.running.Load()
}

// IsPaused returns true if trading is paused
func (a *App) IsPaused() bool {
	return a.paused.Load() || txgate.Stopped()
}

// GetStatus returns the application status (implements interfaces.Application)
func (a *App) GetStatus() *interfaces.AppStatus {
	status := &interfaces.AppStatus{
		Running:     a.running.Load(),
		Paused:      a.IsPaused(),
		Environment: a.config.App.Environment,
		TradingMode: a.config.Trading.Mode,
		Uptime:      time.Since(a.startTime),
		Chains:      make(map[string]interfaces.ChainStatus),
	}

	// TON status
	if a.tonClient != nil {
		status.Chains["ton"] = interfaces.ChainStatus{
			Enabled: true,
			Healthy: a.tonClient.IsHealthy(),
		}
	}

	// EVM chains status
	for name, client := range a.evmClients {
		status.Chains[name] = interfaces.ChainStatus{
			Enabled: true,
			Healthy: client.IsHealthy(),
		}
	}

	// Solana status via Yellowstone
	if a.solanaClient != nil {
		cs := interfaces.ChainStatus{
			Enabled: true,
			Healthy: true,
		}
		status.Chains["solana"] = cs
	}

	// State stats
	if a.state != nil {
		status.StateStats = a.state.GetStats()
	}

	// Yellowstone stats
	if a.yellowstoneClient != nil {
		status.YellowstoneStats = a.yellowstoneClient.GetStats()
	}

	return status
}

// GetConfig returns the configuration
func (a *App) GetConfig() *config.Config {
	return a.config
}

// GetState returns the state manager
func (a *App) GetState() *state.StateManager {
	return a.state
}

// GetContext returns the application context
func (a *App) GetContext() context.Context {
	return a.ctx
}

// GetTONClient returns the TON client
func (a *App) GetTONClient() *ton.TONClient {
	return a.tonClient
}

// GetEVMClient returns an EVM client by chain name
func (a *App) GetEVMClient(chain string) *evm.EVMClient {
	return a.evmClients[chain]
}

// GetClickHouse returns the ClickHouse client
func (a *App) GetClickHouse() *clickhouse.Client {
	return a.clickhouse
}

// GetRedis returns the Redis client
func (a *App) GetRedis() *redisStorage.Client {
	return a.redis
}

// GetDetector returns the detector
func (a *App) GetDetector() *detector.Detector {
	return a.detector
}

// GetExecutor returns the executor
func (a *App) GetExecutor() *executor.Executor {
	return a.executor
}

// GetRiskManager returns the risk manager
func (a *App) GetRiskManager() *risk.Manager {
	return a.riskManager
}

// GetBrain returns the neural brain
func (a *App) GetBrain() *brain.Brain {
	return a.brain
}

// GetBrainIntegration returns the brain integration layer
func (a *App) GetBrainIntegration() *brain.BrainIntegration {
	return a.brainIntegration
}

// GetSandbox returns the simulation sandbox
func (a *App) GetSandbox() *sandbox.Sandbox {
	return a.sandbox
}

// GetFlagsManager returns the flags manager
func (a *App) GetFlagsManager() *flags.FlagsManager {
	return a.flagsManager
}

// loadAndApplyTradingSettings loads trading settings from database and applies to detector
func (a *App) loadAndApplyTradingSettings(settingsHandler *handlers.SettingsHandler) {
	if a.postgres == nil {
		return
	}

	settingsStorage, err := a.postgres.GetSettingsStorage()
	if err != nil {
		logger.Warn("Failed to get settings storage", logger.Err(err))
		return
	}

	allSettings, err := settingsStorage.GetAllSettings(a.ctx)
	if err != nil {
		logger.Warn("Failed to load trading settings from database", logger.Err(err))
		return
	}

	if allSettings != nil && allSettings.Trading != nil {
		logger.Info("Database has trading settings (skipped — config.yaml takes priority)",
			logger.String("db_min_spread_pct", allSettings.Trading.MinSpreadPercent.String()),
			logger.String("db_min_liquidity_usd", allSettings.Trading.MinLiquidityUsd.String()),
		)
	}

	// Always apply config.yaml values — they take priority over database
	cfgSpreadPct := decimal.NewFromFloat(a.config.Trading.MinSpreadPct)
	cfgMinProfit := decimal.NewFromFloat(a.config.Trading.MinProfitUSD)
	cfgMaxSlippage := decimal.NewFromFloat(a.config.Trading.MaxSlippagePct)
	cfgMinLiquidity := decimal.NewFromFloat(a.config.Trading.MinLiquidityUSD)

	// UpdateSettings converts minSpreadPct to bps via *100, but for very small values
	// like 0.005% this truncates to 0. So set minSpreadBps directly from config.
	a.detector.UpdateSettings(cfgSpreadPct, cfgMinProfit, cfgMaxSlippage, cfgMinLiquidity)

	// Override minSpreadBps directly from config if specified (avoids truncation)
	if a.config.Trading.MinSpreadBps > 0 {
		a.detector.SetMinSpreadBps(a.config.Trading.MinSpreadBps)
	}

	logger.Info("Applied trading settings from config.yaml",
		logger.Int("min_spread_bps", a.config.Trading.MinSpreadBps),
		logger.Float64("min_spread_pct", a.config.Trading.MinSpreadPct),
		logger.Float64("min_liquidity_usd", a.config.Trading.MinLiquidityUSD),
		logger.Float64("min_profit_usd", a.config.Trading.MinProfitUSD),
	)

	// Load and apply risk settings (max trade amount)
	if allSettings != nil && allSettings.Risk != nil {
		risk := allSettings.Risk
		a.detector.UpdateRiskSettings(risk.MaxTradeUsd)
		logger.Info("Loaded and applied risk settings from database",
			logger.String("max_trade_usd", risk.MaxTradeUsd.String()),
		)
	} else {
		logger.Info("No risk settings found in database, using config defaults")
	}
}

// stateManagerWrapper wraps StateManager to implement api.StateSubscriber
type stateManagerWrapper struct {
	sm  *state.StateManager
	ctx context.Context
}

// Subscribe implements api.StateSubscriber by converting state.StateUpdate to api.StateUpdateMsg
func (w *stateManagerWrapper) Subscribe() <-chan api.StateUpdateMsg {
	outChan := make(chan api.StateUpdateMsg, 10000)

	if w.sm == nil {
		close(outChan)
		return outChan
	}

	go func() {
		defer close(outChan)
		inChan := w.sm.Subscribe()
		for {
			select {
			case <-w.ctx.Done():
				w.sm.Unsubscribe(inChan)
				return
			case update, ok := <-inChan:
				if !ok {
					return
				}
				msg := api.StateUpdateMsg{
					Type:      string(update.Type),
					Chain:     update.Chain,
					Key:       update.Key,
					Data:      update.Data,
					Timestamp: update.Timestamp,
				}
				// Non-blocking send: drop if outChan full to keep draining inChan
				select {
				case outChan <- msg:
				case <-w.ctx.Done():
					w.sm.Unsubscribe(inChan)
					return
				default:
				}
			}
		}
	}()

	return outChan
}

// Solana DEX program IDs for Yellowstone routing.
const (
	raydiumAMMV4ProgramID  = "675kPX9MHTjS2zt1qfr1NYHuzeLXfQM9H24wFSUt1Mp8"
	orcaWhirlpoolProgramID = "whirLbMiicVdio4qvUfM5KAg6Ct8VwpYzGff3uctyCc"
)

// handleYellowstoneUpdate processes a Solana account update from Yellowstone
// and forwards decoded reserve data to the StateManager.
func (a *App) handleYellowstoneUpdate(update *streaming.SolanaAccountUpdate) error {
	if update == nil || len(update.Data) == 0 {
		return nil
	}

	// Determine which DEX this account belongs to.
	var dexName string
	switch update.Owner {
	case raydiumAMMV4ProgramID:
		dexName = "raydium"
	case orcaWhirlpoolProgramID:
		dexName = "orca"
	default:
		return nil // Unknown program, skip
	}

	// Decode base64 data from Yellowstone.
	rawData, err := base64.StdEncoding.DecodeString(string(update.Data))
	if err != nil {
		return fmt.Errorf("decode base64 for %s pool %s: %w", dexName, update.Pubkey, err)
	}

	reserve0, reserve1, err := decodePoolReserves(dexName, rawData)
	if err != nil {
		return nil // Silently skip accounts we can't decode (not all are pools)
	}

	// Forward to state manager
	a.state.UpdateReservesFromStream(
		"solana",
		dexName,
		update.Pubkey,
		reserve0,
		reserve1,
		update.Slot,
	)

	// Feed Yellowstone reserve updates to ML batcher
	if a.swapBatcher != nil {
		solanaNativePrice := a.getNativeTokenPriceForChain("solana")
		a.swapBatcher.Add(brain.SwapMLData{
			Chain:               "solana",
			DEX:                 dexName,
			PoolAddress:         update.Pubkey,
			ReserveA:            decimal.NewFromBigInt(reserve0, 0),
			ReserveB:            decimal.NewFromBigInt(reserve1, 0),
			AmountA:             decimal.NewFromBigInt(reserve0, 0),
			AmountB:             decimal.NewFromBigInt(reserve1, 0),
			BlockNumber:         int64(update.Slot),
			TimestampMs:         time.Now().UnixMilli(),
			NativeTokenPriceUSD: solanaNativePrice,
		})
	}

	return nil
}

// decodePoolReserves extracts reserve values from raw Solana account data.
// Returns reserve0, reserve1 as big.Int, or an error if the data format is invalid.
func decodePoolReserves(dex string, data []byte) (*big.Int, *big.Int, error) {
	switch dex {
	case "raydium":
		// Raydium AMM V4 pool layout:
		// Offset 624: pool_coin_amount (uint64 LE) — token A reserves
		// Offset 632: pool_pc_amount   (uint64 LE) — token B reserves
		const (
			raydiumCoinOffset = 624
			raydiumPCOffset   = 632
			raydiumMinSize    = 640 // Must have at least 640 bytes
		)
		if len(data) < raydiumMinSize {
			return nil, nil, fmt.Errorf("raydium data too short: %d < %d", len(data), raydiumMinSize)
		}
		coinAmount := binary.LittleEndian.Uint64(data[raydiumCoinOffset : raydiumCoinOffset+8])
		pcAmount := binary.LittleEndian.Uint64(data[raydiumPCOffset : raydiumPCOffset+8])

		if coinAmount == 0 || pcAmount == 0 {
			return nil, nil, fmt.Errorf("raydium zero reserves")
		}

		return new(big.Int).SetUint64(coinAmount), new(big.Int).SetUint64(pcAmount), nil

	case "orca":
		// Orca Whirlpool account data layout (with 8-byte discriminator):
		//   Offset  0: discriminator     (8 bytes)
		//   Offset  8: whirlpoolsConfig  (32 bytes, pubkey)
		//   Offset 40: whirlpool_bump    (1 byte)
		//   Offset 41: tick_spacing      (u16, 2 bytes)
		//   Offset 43: tick_spacing_seed (2 bytes)
		//   Offset 45: fee_rate          (u16, 2 bytes)
		//   Offset 47: protocol_fee_rate (u16, 2 bytes)
		//   Offset 49: liquidity         (u128 LE, 16 bytes)
		//   Offset 65: sqrtPrice         (u128 LE, 16 bytes) — sqrt(price) in Q64.64
		//   Offset 81: tick_current_index(i32, 4 bytes)
		//
		// We extract liquidity and sqrtPrice. The state manager/detector computes
		// virtual reserves: reserveA = L * 2^64 / sqrtPrice, reserveB = L * sqrtPrice / 2^64
		const (
			orcaLiquidityOffset = 49
			orcaSqrtPriceOffset = 65
			orcaMinSize         = 81 // Must have at least 81 bytes for liquidity + sqrtPrice
		)
		if len(data) < orcaMinSize {
			return nil, nil, fmt.Errorf("orca data too short: %d < %d", len(data), orcaMinSize)
		}

		// Read 128-bit liquidity (little-endian)
		liquidityLow := binary.LittleEndian.Uint64(data[orcaLiquidityOffset : orcaLiquidityOffset+8])
		liquidityHigh := binary.LittleEndian.Uint64(data[orcaLiquidityOffset+8 : orcaLiquidityOffset+16])
		liquidity := new(big.Int).SetUint64(liquidityHigh)
		liquidity.Lsh(liquidity, 64)
		liquidity.Or(liquidity, new(big.Int).SetUint64(liquidityLow))

		// Read 128-bit sqrtPrice (little-endian)
		sqrtPriceLow := binary.LittleEndian.Uint64(data[orcaSqrtPriceOffset : orcaSqrtPriceOffset+8])
		sqrtPriceHigh := binary.LittleEndian.Uint64(data[orcaSqrtPriceOffset+8 : orcaSqrtPriceOffset+16])
		sqrtPrice := new(big.Int).SetUint64(sqrtPriceHigh)
		sqrtPrice.Lsh(sqrtPrice, 64)
		sqrtPrice.Or(sqrtPrice, new(big.Int).SetUint64(sqrtPriceLow))

		if liquidity.Sign() == 0 || sqrtPrice.Sign() == 0 {
			return nil, nil, fmt.Errorf("orca zero liquidity or sqrtPrice")
		}

		// Compute virtual reserves from concentrated liquidity math:
		// reserveA = L * 2^64 / sqrtPrice
		// reserveB = L * sqrtPrice / 2^64
		// This matches how AMM reserve-based pricing works downstream.
		q64 := new(big.Int).Lsh(big.NewInt(1), 64) // 2^64

		// reserveA (tokenA) = L * 2^64 / sqrtPrice
		numeratorA := new(big.Int).Mul(liquidity, q64)
		reserveA := new(big.Int).Div(numeratorA, sqrtPrice)

		// reserveB (tokenB) = L * sqrtPrice / 2^64
		numeratorB := new(big.Int).Mul(liquidity, sqrtPrice)
		reserveB := new(big.Int).Div(numeratorB, q64)

		if reserveA.Sign() == 0 || reserveB.Sign() == 0 {
			return nil, nil, fmt.Errorf("orca zero computed reserves")
		}

		return reserveA, reserveB, nil

	default:
		return nil, nil, fmt.Errorf("unknown dex: %s", dex)
	}
}

// saveOnchainPoolsToDB persists all on-chain pools to the DB so that the UI/API
// shows correct pool counts per DEX. Runs once at startup after pool sync.
// Uses PoolWriter.WriteSync to ensure pools are in DB before liquidity filter starts.
func (a *App) saveOnchainPoolsToDB(ctx context.Context, chain string, pools []executor.OnchainPoolInfo) {
	if a.poolWriter == nil {
		return
	}
	var pgPools []*postgres.Pool
	for _, p := range pools {
		// Resolve DEX name from scanner targets (correct name from discovery),
		// fall back to PoolTypeToString (generic: "uniswap_v3" for all V3)
		dexName := ""
		if a.scanner != nil {
			dexName = a.scanner.GetTargetDEXName(chain, p.Pool.Hex())
		}
		if dexName == "" {
			dexName = executor.PoolTypeToString(p.PoolType)
		}
		pgPools = append(pgPools, &postgres.Pool{
			Chain:          chain,
			DEX:            dexName,
			PoolAddress:    p.Pool.Hex(),
			Token0Address:  p.Token0.Hex(),
			Token1Address:  p.Token1.Hex(),
			Token0Decimals: int(p.Decimals0),
			Token1Decimals: int(p.Decimals1),
			FeeBps:         poolFeeToBps(p.PoolType, p.Fee),
			IsActive:       p.Active,
		})
	}
	if err := a.poolWriter.WriteSync(ctx, pgPools, "startup_"+chain); err != nil {
		logger.Warn("Failed to persist on-chain pools to DB",
			logger.String("chain", chain),
			logger.Err(err),
		)
		return
	}
	logger.Info("Persisted on-chain pools to DB",
		logger.String("chain", chain),
		logger.Int("count", len(pgPools)),
	)
}

// poolFeeToBps converts a pool's Fee field to basis points for DB storage.
// V3/Algebra fees are in hundredths of bps (3000 = 0.3%), convert to bps (30).
// V2/Solidly/LB fees are already in bps — pass through.
func poolFeeToBps(poolType uint8, fee uint32) int {
	if poolType == 1 || poolType == 3 {
		// V3/Algebra: fee is in millionths (hundredths of bps). Convert to bps.
		return int(fee / 100)
	}
	return int(fee)
}

// buildSavePoolStatesFn creates a callback that converts PoolLiquidityState → postgres.Pool
// and saves ALL pool states (active + inactive) to PostgreSQL via PoolWriter (async, serialized).
func (a *App) buildSavePoolStatesFn(chain string) executor.SavePoolStatesFn {
	return func(ctx context.Context, chainName string, states []executor.PoolLiquidityState) error {
		if a.poolWriter == nil {
			return nil // no DB configured, skip silently
		}

		pgPools := make([]*postgres.Pool, 0, len(states))
		for _, s := range states {
			reserve0 := decimal.Zero
			reserve1 := decimal.Zero
			if s.Reserve0 != nil {
				reserve0 = decimal.NewFromBigInt(s.Reserve0, 0)
			}
			if s.Reserve1 != nil {
				reserve1 = decimal.NewFromBigInt(s.Reserve1, 0)
			}

			// Resolve DEX name from scanner targets (preserves correct V3 DEX names)
			dexName := ""
			if a.scanner != nil {
				dexName = a.scanner.GetTargetDEXName(chainName, s.PoolAddress.Hex())
			}
			if dexName == "" {
				dexName = executor.PoolTypeToString(s.PoolType)
			}
			pgPools = append(pgPools, &postgres.Pool{
				Chain:          chainName,
				DEX:            dexName,
				PoolAddress:    s.PoolAddress.Hex(),
				Token0Address:  s.Token0.Hex(),
				Token1Address:  s.Token1.Hex(),
				Token0Decimals: int(s.Decimals0),
				Token1Decimals: int(s.Decimals1),
				Reserve0:       reserve0,
				Reserve1:       reserve1,
				LiquidityUSD:   s.LiquidityUSD,
				FeeBps:         poolFeeToBps(s.PoolType, s.Fee),
				IsActive:       s.IsActive,
			})
		}

		// Async write via PoolWriter — serialized, no deadlocks
		a.poolWriter.WriteAsync(pgPools, "liquidity_filter_"+chainName)

		logger.Info("Queued pool liquidity states for DB save",
			logger.String("chain", chainName),
			logger.Int("total", len(pgPools)),
		)
		return nil
	}
}

// decPow computes base^exp for decimal using repeated squaring.
// Used for LB (Liquidity Book) price calculation.
func decPow(base decimal.Decimal, exp int64) decimal.Decimal {
	if exp == 0 {
		return decimal.NewFromInt(1)
	}
	result := decimal.NewFromInt(1)
	b := base
	e := exp
	for e > 0 {
		if e%2 == 1 {
			result = result.Mul(b)
		}
		b = b.Mul(b)
		e /= 2
	}
	return result
}
