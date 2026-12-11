package scanner

import (
	"context"
	"strings"
	"time"

	"neuroarb/internal/detector"
	"neuroarb/internal/limits"
	"neuroarb/internal/storage/postgres"
	"neuroarb/pkg/logger"

	"github.com/shopspring/decimal"
)

// OnchainPool represents a pool loaded from the on-chain contract.
type OnchainPool struct {
	PoolAddr  string
	DEX       string
	Token0    string
	Token1    string
	Decimals0 uint8
	Decimals1 uint8
	Fee       uint32
	PoolType  uint8 // 0=V2, 1=V3, 2=Solidly, 3=Algebra, 4=LB
	Active    bool
}

// SetPoolRepository sets the PostgreSQL pool repository for cache persistence.
func (s *Scanner) SetPoolRepository(repo *postgres.PoolRepository) {
	s.poolRepo = repo
}

// SetPoolWriter sets the serialized pool writer to avoid DB deadlocks.
func (s *Scanner) SetPoolWriter(writer *postgres.PoolWriter) {
	s.poolWriter = writer
}

// SetHoneypotChecker sets the honeypot/tax token filter callback.
// The callback returns true if a token is unsafe (honeypot/tax) and should be skipped.
func (s *Scanner) SetHoneypotChecker(checker func(chain, token string) bool) {
	s.honeypotCheckerMu.Lock()
	s.honeypotChecker = checker
	s.honeypotCheckerMu.Unlock()
}

// IsTokenUnsafe checks if a token is a honeypot or tax token.
func (s *Scanner) IsTokenUnsafe(chain, token string) bool {
	s.honeypotCheckerMu.RLock()
	checker := s.honeypotChecker
	s.honeypotCheckerMu.RUnlock()
	if checker == nil {
		return false
	}
	return checker(chain, token)
}

// LoadPoolsFromOnchain adds on-chain contract pools as scanner targets.
// Filters out inactive pools, V3 (if disabled), and honeypot/tax tokens.
// This gives the off-chain detector access to the same pool set as the on-chain executor.
func (s *Scanner) LoadPoolsFromOnchain(chain string, pools []OnchainPool) int {
	skipV3 := limits.Get().Scanner.Discovery.SkipV3Pools
	loaded := 0
	skippedHoneypot := 0
	skippedV3 := 0
	skippedInactive := 0

	for _, p := range pools {
		// Count inactive pools for diagnostics but DO NOT skip them.
		// Offchain detector must see the same pools as onchain executor.
		if !p.Active {
			skippedInactive++
		}
		// Skip V3/Algebra if disabled
		isV3 := p.PoolType == 1 || p.PoolType == 3
		if skipV3 && isV3 {
			skippedV3++
			continue
		}

		// Skip pools with honeypot/tax tokens
		if s.IsTokenUnsafe(chain, p.Token0) || s.IsTokenUnsafe(chain, p.Token1) {
			skippedHoneypot++
			continue
		}

		// Skip pools with empty DEX name
		if p.DEX == "" {
			continue
		}

		target := &ScanTarget{
			Chain:     chain,
			DEX:       p.DEX,
			PoolAddr:  p.PoolAddr,
			Token0:    p.Token0,
			Token1:    p.Token1,
			Token0Dec: p.Decimals0,
			Token1Dec: p.Decimals1,
			IsV3:      isV3,
			Fee:       p.Fee,
		}
		s.AddTarget(target)
		loaded++
	}

	// Count pools per DEX for statistics
	dexCounts := make(map[string]int)
	s.targetsMu.RLock()
	for _, t := range s.targets[chain] {
		dexCounts[t.DEX]++
	}
	s.targetsMu.RUnlock()

	// Update discovery status so UI shows correct pool counts per DEX
	s.discoveryMu.Lock()
	if s.discovery.ChainProgress == nil {
		s.discovery.ChainProgress = make(map[string]*ChainDiscovery)
	}
	if s.discovery.ChainProgress[chain] == nil {
		s.discovery.ChainProgress[chain] = &ChainDiscovery{
			Chain: chain,
			DEXes: make(map[string]*DEXDiscovery),
		}
	}
	cp := s.discovery.ChainProgress[chain]
	cp.TotalPools = loaded
	cp.Status = "complete"
	for dexName, count := range dexCounts {
		cp.DEXes[dexName] = &DEXDiscovery{
			DEX:         dexName,
			PoolsFound:  count,
			ActivePools: count,
			Status:      "complete",
		}
	}
	s.discovery.TotalPools = loaded
	s.discovery.Phase = "complete"
	s.discovery.LastUpdate = time.Now()
	s.discovery.Message = "Loaded from on-chain contract"
	s.discoveryMu.Unlock()

	logger.Info("On-chain pools loaded into scanner",
		logger.String("chain", chain),
		logger.Int("loaded", loaded),
		logger.Int("total_input", len(pools)),
		logger.Int("skipped_honeypot", skippedHoneypot),
		logger.Int("skipped_v3", skippedV3),
		logger.Int("skipped_inactive", skippedInactive),
		logger.Int("dex_count", len(dexCounts)),
	)

	return loaded
}

// LoadPoolsFromDB loads cached pools from PostgreSQL and registers them as scan targets.
// Called at startup to avoid slow factory scan on every restart.
func (s *Scanner) LoadPoolsFromDB() int {
	if s.poolRepo == nil {
		return 0
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Load pools for all enabled EVM chains
	totalLoaded := 0
	for chain := range s.evmClients {
		// Avalanche arb handled by Rust bot — skip pool loading for arb
		if chain == "avalanche" {
			continue
		}
		pools, err := s.poolRepo.GetPoolsByChain(ctx, chain)
		if err != nil {
			logger.Warn("Failed to load pools from DB",
				logger.String("chain", chain),
				logger.Err(err),
			)
			continue
		}

		// Group pools by token pair to register with detector
		type pairKey struct{ t0, t1 string }
		pairDEXes := make(map[pairKey][]string)
		pairDecs := make(map[pairKey][2]uint8)

		skipV3 := limits.Get().Scanner.Discovery.SkipV3Pools
		for _, p := range pools {
			isV3 := p.FeeBps > 30 || strings.Contains(p.DEX, "v3") || strings.Contains(p.DEX, "algebra")
			if skipV3 && isV3 {
				continue
			}
			target := &ScanTarget{
				Chain:     p.Chain,
				DEX:       p.DEX,
				PoolAddr:  p.PoolAddress,
				Token0:    p.Token0Address,
				Token1:    p.Token1Address,
				Token0Dec: uint8(p.Token0Decimals),
				Token1Dec: uint8(p.Token1Decimals),
				IsV3:      isV3,
				Fee:       uint32(p.FeeBps),
			}
			s.AddTarget(target)
			totalLoaded++

			// Normalize pair key (lower address first) for grouping
			t0, t1 := strings.ToLower(p.Token0Address), strings.ToLower(p.Token1Address)
			d0, d1 := uint8(p.Token0Decimals), uint8(p.Token1Decimals)
			if t0 > t1 {
				t0, t1 = t1, t0
				d0, d1 = d1, d0
			}
			pk := pairKey{t0, t1}
			if _, ok := pairDEXes[pk]; !ok {
				pairDecs[pk] = [2]uint8{d0, d1}
			}
			// Add DEX if not already present
			found := false
			for _, d := range pairDEXes[pk] {
				if d == p.DEX {
					found = true
					break
				}
			}
			if !found {
				pairDEXes[pk] = append(pairDEXes[pk], p.DEX)
			}
		}

		// Register pairs with detector (need 2+ DEXes for arbitrage)
		if s.detector != nil {
			registeredPairs := 0
			for pk, dexes := range pairDEXes {
				if len(dexes) < 2 {
					continue // Need at least 2 DEXes for cross-DEX arbitrage
				}
				decs := pairDecs[pk]
				tokenPair := &detector.TokenPair{
					Token0:    pk.t0,
					Token1:    pk.t1,
					Token0Dec: decs[0],
					Token1Dec: decs[1],
					DEXes:     dexes,
					MinSpread: decimal.NewFromFloat(0.3),
				}
				s.detector.AddPair(chain, tokenPair)
				registeredPairs++
			}
			logger.Info("Pairs registered with detector from DB",
				logger.String("chain", chain),
				logger.Int("pairs", registeredPairs),
				logger.Int("total_unique_pairs", len(pairDEXes)),
			)
		}

		logger.Info("Pools loaded from DB",
			logger.String("chain", chain),
			logger.Int("pools", len(pools)),
		)
	}

	return totalLoaded
}

// SavePoolsToDB persists current EVM scan targets to PostgreSQL.
// Routes through PoolWriter to avoid deadlocks with other concurrent writers.
func (s *Scanner) SavePoolsToDB() {
	if s.poolWriter == nil && s.poolRepo == nil {
		return
	}

	s.targetsMu.RLock()
	var pools []*postgres.Pool
	for _, targets := range s.targets {
		for _, t := range targets {
			// Skip non-EVM chains — TON loads from API instantly
			if t.Chain == "ton" || t.Chain == "solana" {
				continue
			}
			pools = append(pools, &postgres.Pool{
				Chain:          t.Chain,
				DEX:            t.DEX,
				PoolAddress:    t.PoolAddr,
				Token0Address:  t.Token0,
				Token1Address:  t.Token1,
				Token0Decimals: int(t.Token0Dec),
				Token1Decimals: int(t.Token1Dec),
				FeeBps:         int(t.Fee),
				IsActive:       true,
				Reserve0:       decimal.Zero,
				Reserve1:       decimal.Zero,
				LiquidityUSD:   decimal.Zero,
			})
		}
	}
	s.targetsMu.RUnlock()

	if len(pools) == 0 {
		return
	}

	// Use PoolWriter if available (serialized, no deadlocks)
	if s.poolWriter != nil {
		s.poolWriter.WriteAsync(pools, "scanner_cache")
		logger.Info("Pools queued for DB save via PoolWriter",
			logger.Int("total", len(pools)),
		)
		return
	}

	// Fallback: direct write (legacy path)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	defer cancel()

	const batchSize = 2000
	for i := 0; i < len(pools); i += batchSize {
		end := i + batchSize
		if end > len(pools) {
			end = len(pools)
		}
		if err := s.poolRepo.UpsertPoolsBatch(ctx, pools[i:end]); err != nil {
			logger.Warn("Failed to save pools batch to DB",
				logger.Int("from", i),
				logger.Int("to", end),
				logger.Err(err),
			)
		}
	}

	logger.Info("Pools saved to DB",
		logger.Int("total", len(pools)),
	)
}

// startPoolCacheSaver periodically saves discovered pools to PostgreSQL.
func (s *Scanner) startPoolCacheSaver() {
	if s.poolRepo == nil {
		return
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()

		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()

		for {
			select {
			case <-s.ctx.Done():
				// Final save on shutdown
				s.SavePoolsToDB()
				return
			case <-ticker.C:
				s.SavePoolsToDB()
			}
		}
	}()
}

// RegisterAllTargetsWithDetector groups ALL current scanner targets by token pair
// and registers pairs (with 2+ DEXes) with the detector.
// Called after pool discovery to give the detector full coverage.
func (s *Scanner) RegisterAllTargetsWithDetector() int {
	if s.detector == nil {
		return 0
	}

	s.targetsMu.RLock()
	type pairKey struct{ t0, t1 string }
	totalRegistered := 0

	for chain, targets := range s.targets {
		if chain == "ton" || chain == "solana" {
			continue
		}

		pairDEXes := make(map[pairKey][]string)
		pairDecs := make(map[pairKey][2]uint8)

		for _, t := range targets {
			t0, t1 := strings.ToLower(t.Token0), strings.ToLower(t.Token1)
			d0, d1 := t.Token0Dec, t.Token1Dec
			if t0 > t1 {
				t0, t1 = t1, t0
				d0, d1 = d1, d0
			}
			pk := pairKey{t0, t1}
			if _, ok := pairDEXes[pk]; !ok {
				pairDecs[pk] = [2]uint8{d0, d1}
			}
			found := false
			for _, d := range pairDEXes[pk] {
				if d == t.DEX {
					found = true
					break
				}
			}
			if !found {
				pairDEXes[pk] = append(pairDEXes[pk], t.DEX)
			}
		}

		registeredPairs := 0
		for pk, dexes := range pairDEXes {
			if len(dexes) < 2 {
				continue
			}
			decs := pairDecs[pk]
			tokenPair := &detector.TokenPair{
				Token0:    pk.t0,
				Token1:    pk.t1,
				Token0Dec: decs[0],
				Token1Dec: decs[1],
				DEXes:     dexes,
				MinSpread: decimal.NewFromFloat(0.3),
			}
			s.detector.AddPair(chain, tokenPair)
			registeredPairs++
		}

		if registeredPairs > 0 {
			logger.Info("Pairs registered with detector from ALL targets",
				logger.String("chain", chain),
				logger.Int("pairs", registeredPairs),
				logger.Int("total_targets", len(targets)),
				logger.Int("total_unique_pairs", len(pairDEXes)),
			)
		}
		totalRegistered += registeredPairs
	}
	s.targetsMu.RUnlock()

	// Update discovery CommonPairs so UI/WebSocket shows the real count
	if totalRegistered > 0 {
		s.discoveryMu.Lock()
		s.discovery.CommonPairs = totalRegistered
		s.discovery.LastUpdate = time.Now()
		s.discoveryMu.Unlock()
		s.broadcastStatus()
	}

	return totalRegistered
}

// UpdateRouteMetrics updates total routes and detector pairs count in discovery status.
// Called after on-chain graph is built to reflect the real number of routes in the UI.
func (s *Scanner) UpdateRouteMetrics(totalRoutes, detectorPairs int) {
	s.discoveryMu.Lock()
	s.discovery.TotalRoutes = totalRoutes
	s.discovery.DetectorPairs = detectorPairs
	// Update CommonPairs to real detector pair count (includes DB + cross-DEX)
	if detectorPairs > s.discovery.CommonPairs {
		s.discovery.CommonPairs = detectorPairs
	}
	s.discovery.LastUpdate = time.Now()
	s.discoveryMu.Unlock()
	s.broadcastStatus()
}

// UpdatePoolStats updates pool/honeypot/active counts in the scanner's discovery
// status from on-chain executor data. This keeps the frontend display in sync with
// the real on-chain state.
func (s *Scanner) UpdatePoolStats(chain string, totalPools, activePools, honeypotTokens int) {
	s.discoveryMu.Lock()
	defer s.discoveryMu.Unlock()

	s.discovery.TotalPools = totalPools

	cp, ok := s.discovery.ChainProgress[chain]
	if !ok {
		cp = &ChainDiscovery{
			Chain:  chain,
			DEXes:  make(map[string]*DEXDiscovery),
			Status: "active",
		}
		s.discovery.ChainProgress[chain] = cp
	}
	cp.TotalPools = totalPools

	// Distribute honeypot count proportionally across DEXes
	totalDEXPools := 0
	for _, dd := range cp.DEXes {
		totalDEXPools += dd.PoolsFound
	}

	for _, dd := range cp.DEXes {
		if totalDEXPools > 0 {
			dd.HoneypotPools = honeypotTokens * dd.PoolsFound / totalDEXPools
			dd.ActivePools = dd.PoolsFound - dd.HoneypotPools
			if dd.ActivePools < 0 {
				dd.ActivePools = 0
			}
		}
	}

	s.discovery.LastUpdate = time.Now()
}

// UpdatePoolStatsPerDEX updates pool stats with per-DEX pool counts.
// Used by onchain-only chains (BSC) where the general scanner doesn't run.
func (s *Scanner) UpdatePoolStatsPerDEX(chain string, dexPools map[string]int, totalPools, activePools, honeypotTokens int) {
	s.discoveryMu.Lock()
	defer s.discoveryMu.Unlock()

	cp, ok := s.discovery.ChainProgress[chain]
	if !ok {
		cp = &ChainDiscovery{
			Chain:  chain,
			DEXes:  make(map[string]*DEXDiscovery),
			Status: "active",
		}
		s.discovery.ChainProgress[chain] = cp
	}
	cp.TotalPools = totalPools
	cp.Status = "active"

	// Replace all DEX entries with fresh per-DEX pool counts from onchain executor.
	// This removes stale scanner-created entries (0 pools, error status) for onchain-only chains.
	cp.DEXes = make(map[string]*DEXDiscovery, len(dexPools))
	for dexName, count := range dexPools {
		hpCount := 0
		if totalPools > 0 {
			hpCount = honeypotTokens * count / totalPools
		}
		active := count - hpCount
		if active < 0 {
			active = 0
		}
		cp.DEXes[dexName] = &DEXDiscovery{
			DEX:           dexName,
			Status:        "active",
			PoolsFound:    count,
			ActivePools:   active,
			HoneypotPools: hpCount,
		}
	}

	s.discovery.LastUpdate = time.Now()
}
