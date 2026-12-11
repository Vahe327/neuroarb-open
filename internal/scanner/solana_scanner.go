package scanner

import (
	"context"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/shopspring/decimal"

	solanapkg "neuroarb/internal/blockchain/solana"
	solanadex "neuroarb/internal/blockchain/solana/dex"
	"neuroarb/internal/config"
	"neuroarb/pkg/logger"
)

// SolanaScanner handles real-time price updates from Solana DEXes
type SolanaScanner struct {
	client  *solanapkg.SolanaClient
	raydium *solanadex.RaydiumClient
	orca    *solanadex.OrcaClient
	config  *config.SolanaConfig

	// Output channel for unified price updates
	updates chan *PriceUpdate

	// Internal channels for DEX updates
	raydiumChan <-chan *solanadex.PoolUpdate
	orcaChan    <-chan *solanadex.PoolUpdate

	// Pool info cache
	poolInfo   map[string]*SolanaPoolCache
	poolInfoMu sync.RWMutex

	// Stats
	updateCount atomic.Uint64
	errorCount  atomic.Uint64
	lastUpdate  atomic.Value // time.Time

	// Lifecycle
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	running atomic.Bool
}

// NewSolanaScanner creates a new Solana scanner
func NewSolanaScanner(client *solanapkg.SolanaClient, cfg *config.SolanaConfig) (*SolanaScanner, error) {
	ctx, cancel := context.WithCancel(context.Background())

	scanner := &SolanaScanner{
		client:   client,
		config:   cfg,
		updates:  make(chan *PriceUpdate, 10000),
		poolInfo: make(map[string]*SolanaPoolCache),
		ctx:      ctx,
		cancel:   cancel,
	}

	// Initialize Raydium client
	raydium, err := solanadex.NewRaydiumClient(client)
	if err != nil {
		cancel()
		return nil, err
	}
	scanner.raydium = raydium

	// Initialize Orca client
	orca, err := solanadex.NewOrcaClient(client)
	if err != nil {
		cancel()
		return nil, err
	}
	scanner.orca = orca

	logger.Info("Solana scanner initialized")
	return scanner, nil
}

// Start starts the scanner
func (s *SolanaScanner) Start(ctx context.Context) error {
	if s.running.Load() {
		return nil
	}
	s.running.Store(true)

	// Get pools to monitor from config
	raydiumPools := s.getRaydiumPools()
	orcaPools := s.getOrcaPools()

	// Subscribe to Raydium pools
	if len(raydiumPools) > 0 {
		raydiumChan, err := s.raydium.SubscribePoolUpdates(ctx, raydiumPools)
		if err != nil {
			logger.Error("Failed to subscribe to Raydium pools", logger.Err(err))
		} else {
			s.raydiumChan = raydiumChan
			s.wg.Add(1)
			go s.processRaydiumUpdates()
		}
	}

	// Subscribe to Orca pools
	if len(orcaPools) > 0 {
		orcaChan, err := s.orca.SubscribePoolUpdates(ctx, orcaPools)
		if err != nil {
			logger.Error("Failed to subscribe to Orca pools", logger.Err(err))
		} else {
			s.orcaChan = orcaChan
			s.wg.Add(1)
			go s.processOrcaUpdates()
		}
	}

	logger.Info("Solana scanner started",
		logger.Int("raydium_pools", len(raydiumPools)),
		logger.Int("orca_pools", len(orcaPools)),
	)

	return nil
}

// Stop stops the scanner
func (s *SolanaScanner) Stop() {
	if !s.running.CompareAndSwap(true, false) {
		return
	}

	s.cancel()
	s.wg.Wait()

	// Close DEX clients
	if s.raydium != nil {
		s.raydium.Close()
	}
	if s.orca != nil {
		s.orca.Close()
	}

	close(s.updates)
	logger.Info("Solana scanner stopped")
}

// GetUpdates returns the channel for price updates
func (s *SolanaScanner) GetUpdates() <-chan *PriceUpdate {
	return s.updates
}

// GetStats returns scanner statistics
func (s *SolanaScanner) GetStats() map[string]interface{} {
	lastUpdate, ok := s.lastUpdate.Load().(time.Time)
	if !ok {
		lastUpdate = time.Time{}
	}
	return map[string]interface{}{
		"running":      s.running.Load(),
		"update_count": s.updateCount.Load(),
		"error_count":  s.errorCount.Load(),
		"last_update":  lastUpdate,
		"pools_cached": len(s.poolInfo),
	}
}

// processRaydiumUpdates processes updates from Raydium
func (s *SolanaScanner) processRaydiumUpdates() {
	defer s.wg.Done()

	for {
		select {
		case <-s.ctx.Done():
			return
		case update, ok := <-s.raydiumChan:
			if !ok {
				logger.Warn("Raydium updates channel closed")
				return
			}
			s.handlePoolUpdate(update, "raydium")
		}
	}
}

// processOrcaUpdates processes updates from Orca
func (s *SolanaScanner) processOrcaUpdates() {
	defer s.wg.Done()

	for {
		select {
		case <-s.ctx.Done():
			return
		case update, ok := <-s.orcaChan:
			if !ok {
				logger.Warn("Orca updates channel closed")
				return
			}
			s.handlePoolUpdate(update, "orca")
		}
	}
}

// handlePoolUpdate converts DEX-specific update to unified PriceUpdate
func (s *SolanaScanner) handlePoolUpdate(update *solanadex.PoolUpdate, dexName string) {
	if update == nil {
		return
	}

	// Update cache
	s.poolInfoMu.Lock()
	poolKey := update.Pool.String()
	if s.poolInfo[poolKey] == nil {
		s.poolInfo[poolKey] = &SolanaPoolCache{}
	}
	s.poolInfo[poolKey].ReserveA = update.ReserveA
	s.poolInfo[poolKey].ReserveB = update.ReserveB
	s.poolInfo[poolKey].Price = update.Price
	s.poolInfo[poolKey].UpdatedAt = update.Timestamp
	s.poolInfoMu.Unlock()

	// Convert to unified PriceUpdate — use pool to reduce GC pressure
	priceUpdate := priceUpdatePool.Get().(*PriceUpdate)
	priceUpdate.Chain = "solana"
	priceUpdate.DEX = dexName
	priceUpdate.Pool = update.Pool.String()
	priceUpdate.Token0 = update.TokenA.String()
	priceUpdate.Token1 = update.TokenB.String()
	priceUpdate.Price = update.Price
	priceUpdate.Timestamp = update.Timestamp
	priceUpdate.BlockNum = update.Slot

	// Try to send update (non-blocking)
	select {
	case s.updates <- priceUpdate:
		s.updateCount.Add(1)
		s.lastUpdate.Store(time.Now())

		logger.Debug("Solana price update",
			logger.String("dex", dexName),
			logger.String("pool", update.Pool.String()[:16]+"..."),
			logger.String("price", update.Price.String()),
		)
	default:
		// Return to pool on drop
		priceUpdatePool.Put(priceUpdate)
		logger.Warn("Solana updates channel full",
			logger.String("dex", dexName),
		)
	}
}

// getRaydiumPools returns Raydium pool addresses to monitor
func (s *SolanaScanner) getRaydiumPools() []solana.PublicKey {
	pools := make([]solana.PublicKey, 0)

	// From config
	for _, poolStr := range s.config.DEX.Raydium.Pools {
		pool, err := solana.PublicKeyFromBase58(poolStr)
		if err != nil {
			logger.Warn("Invalid Raydium pool address",
				logger.String("pool", poolStr),
				logger.Err(err),
			)
			continue
		}
		pools = append(pools, pool)
	}

	// Add well-known high-liquidity pools if config is empty
	if len(pools) == 0 {
		pools = append(pools, solanadex.RaydiumSOLUSDC)
	}

	return pools
}

// getOrcaPools returns Orca pool addresses to monitor
func (s *SolanaScanner) getOrcaPools() []solana.PublicKey {
	pools := make([]solana.PublicKey, 0)

	// From config
	for _, poolStr := range s.config.DEX.Orca.Pools {
		pool, err := solana.PublicKeyFromBase58(poolStr)
		if err != nil {
			logger.Warn("Invalid Orca pool address",
				logger.String("pool", poolStr),
				logger.Err(err),
			)
			continue
		}
		pools = append(pools, pool)
	}

	// Add well-known high-liquidity pools if config is empty
	if len(pools) == 0 {
		pools = append(pools, solanadex.OrcaSOLUSDC)
	}

	return pools
}

// AddPool adds a pool to monitor
func (s *SolanaScanner) AddPool(dexName string, pool solana.PublicKey) error {
	switch dexName {
	case "raydium":
		if s.raydium != nil {
			// Note: Would need to implement AddPool in raydium client
			// For now, pools need to be specified at startup
			logger.Warn("Dynamic pool addition not yet supported for Raydium")
		}
	case "orca":
		if s.orca != nil {
			logger.Warn("Dynamic pool addition not yet supported for Orca")
		}
	default:
		return nil
	}
	return nil
}

// SolanaPoolCache holds cached pool state
type SolanaPoolCache struct {
	Info      *solanadex.PoolInfo
	ReserveA  *big.Int
	ReserveB  *big.Int
	Price     decimal.Decimal
	UpdatedAt time.Time
}

// RegisterPoolInfo registers pool info for price calculation
func (s *SolanaScanner) RegisterPoolInfo(pool solana.PublicKey, info *solanadex.PoolInfo) {
	s.poolInfoMu.Lock()
	defer s.poolInfoMu.Unlock()
	if s.poolInfo[pool.String()] == nil {
		s.poolInfo[pool.String()] = &SolanaPoolCache{}
	}
	s.poolInfo[pool.String()].Info = info
}

// GetPoolPrice returns the current price for a pool
func (s *SolanaScanner) GetPoolPrice(pool solana.PublicKey) decimal.Decimal {
	s.poolInfoMu.RLock()
	defer s.poolInfoMu.RUnlock()

	cache, ok := s.poolInfo[pool.String()]
	if !ok || cache == nil {
		return decimal.Zero
	}

	return cache.Price
}
