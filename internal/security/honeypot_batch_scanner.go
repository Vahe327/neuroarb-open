package security

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/blockchain/evm/contracts"
	"neuroarb/internal/storage/postgres"
	"neuroarb/pkg/logger"
)

// PoolTypeV2 = 0, PoolTypeV3 = 1, PoolTypeLB = 2 (matches Solidity enum)
const (
	PoolTypeV2 uint8 = 0
	PoolTypeV3 uint8 = 1
	PoolTypeLB uint8 = 2
)

// batchCheckRequest mirrors the Solidity TokenCheckRequest struct for ABI encoding (Avalanche)
type batchCheckRequest struct {
	Token      common.Address
	BaseToken  common.Address
	Router     common.Address
	PoolType   uint8
	Fee        *big.Int // uint24 in Solidity
	TestAmount *big.Int
}

// bscBatchCheckRequest mirrors the BSCHoneypotChecker.TokenCheckRequest struct (includes extraPool for DODO).
type bscBatchCheckRequest struct {
	Token      common.Address
	BaseToken  common.Address
	Router     common.Address
	PoolType   uint8
	Fee        *big.Int // uint24 in Solidity
	TestAmount *big.Int
	ExtraPool  common.Address // DODO pool address; address(0) for others
}

// batchCheckResult mirrors the Solidity TokenCheckResult struct (Avalanche)
type batchCheckResult struct {
	IsHoneypot bool
	CanBuy     bool
	CanSell    bool
	BuyTaxBps  uint16
	SellTaxBps uint16
	RiskScore  uint8
	Reason     string
}

// bscBatchCheckResult mirrors the BSCHoneypotChecker.TokenCheckResult struct (enhanced detection).
type bscBatchCheckResult struct {
	IsHoneypot       bool
	CanBuy           bool
	CanSell          bool
	BuyTaxBps        uint16
	SellTaxBps       uint16
	RiskScore        uint8
	Reason           string
	IsProxy          bool
	HasMint          bool
	HasBurn          bool
	HasAccessControl bool
}

// BSC pool type constants for BSCHoneypotChecker
const (
	BSCPoolTypeV2      uint8 = 0
	BSCPoolTypeV3      uint8 = 1
	BSCPoolTypeSolidly uint8 = 2
	BSCPoolTypeDODO    uint8 = 3
)

// baseTokenInfo holds info about a base token used for honeypot checking
type baseTokenInfo struct {
	address     common.Address
	balanceSlot int      // storage mapping slot for balanceOf
	testAmount  *big.Int // amount to use for test swap
}

// HoneypotBatchScanner performs periodic batch honeypot scanning via eth_call
type HoneypotBatchScanner struct {
	evmClients     map[string]*evm.EVMClient
	checkerAddrs   map[string]common.Address // chain → HoneypotChecker contract
	poolRepo       *postgres.PoolRepository
	tokenCheckRepo *postgres.TokenCheckRepository
	parsedABI      abi.ABI
	parsedBSCABI   abi.ABI // BSC-specific: extra ExtraPool field + enhanced result
	batchSize      int
	concurrency    int           // number of concurrent batch workers
	batchDelay     time.Duration // delay between dispatching batches
	scanInterval   time.Duration

	// Base tokens per chain (WAVAX, USDC, USDT, etc.) with their balance slots
	baseTokens map[string]map[common.Address]*baseTokenInfo // chain → address → info

	// Known safe tokens that should never be checked
	safeTokens map[string]map[string]bool // chain → lowercase addr → true

	// Callbacks
	onHoneypotFound  func(chain, token string)
	onTokenVerified  func(chain, token string, safe bool) // called for ALL checked tokens (safe and unsafe)
	onBlacklistBatch func(tokens []string)                // batch blacklist for DB warmup (no per-token pool cleanup)

	// Callback for tokens with low transfer tax (0 < tax <= maxAcceptableTax).
	// These tokens are NOT blocked but their tax is fed into the simulation.
	// Parameters: chain, token address, buyTaxBps, sellTaxBps.
	onTokenTaxDetected func(chain, token string, buyTaxBps, sellTaxBps uint16)

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// Stats
	totalScanned   atomic.Int64
	totalHoneypots atomic.Int64
	totalSafe      atomic.Int64
	lastScanTime   atomic.Value // time.Time
}

// NewHoneypotBatchScanner creates a new batch scanner.
func NewHoneypotBatchScanner(
	evmClients map[string]*evm.EVMClient,
	checkerAddrs map[string]string,
	poolRepo *postgres.PoolRepository,
	tokenCheckRepo *postgres.TokenCheckRepository,
	batchSize int,
	concurrency int,
	scanInterval time.Duration,
	onHoneypotFound func(chain, token string),
	onTokenVerified func(chain, token string, safe bool),
) (*HoneypotBatchScanner, error) {
	parsedABI, err := abi.JSON(strings.NewReader(HoneypotCheckerABI))
	if err != nil {
		return nil, fmt.Errorf("parse HoneypotChecker ABI: %w", err)
	}

	parsedBSCABI, err := abi.JSON(strings.NewReader(BSCHoneypotCheckerABI))
	if err != nil {
		return nil, fmt.Errorf("parse BSCHoneypotChecker ABI: %w", err)
	}

	addrs := make(map[string]common.Address, len(checkerAddrs))
	for chain, addr := range checkerAddrs {
		if addr != "" {
			addrs[chain] = common.HexToAddress(addr)
		}
	}

	if batchSize <= 0 {
		batchSize = 30
	}
	if concurrency <= 0 {
		concurrency = 3
	}
	if scanInterval <= 0 {
		scanInterval = 5 * time.Minute
	}

	ctx, cancel := context.WithCancel(context.Background())

	s := &HoneypotBatchScanner{
		evmClients:      evmClients,
		checkerAddrs:    addrs,
		poolRepo:        poolRepo,
		tokenCheckRepo:  tokenCheckRepo,
		parsedABI:       parsedABI,
		parsedBSCABI:    parsedBSCABI,
		batchSize:       batchSize,
		concurrency:     concurrency,
		batchDelay:      1 * time.Second,
		scanInterval:    scanInterval,
		baseTokens:      make(map[string]map[common.Address]*baseTokenInfo),
		safeTokens:      buildSafeTokens(),
		onHoneypotFound: onHoneypotFound,
		onTokenVerified: onTokenVerified,
		ctx:             ctx,
		cancel:          cancel,
	}
	s.lastScanTime.Store(time.Time{})

	// Probe balance slots for all base tokens on each chain
	for chain := range addrs {
		client, ok := evmClients[chain]
		if !ok {
			continue
		}
		chainInfo, ok := contracts.ChainRegistry[chain]
		if !ok {
			continue
		}

		chainBaseTokens := make(map[common.Address]*baseTokenInfo)

		// Wrapped native (WAVAX/WETH) — always slot 3 for WETH9 clones
		wn := chainInfo.WrappedNative
		chainBaseTokens[wn] = &baseTokenInfo{
			address:     wn,
			balanceSlot: 3,
			testAmount:  new(big.Int).Mul(big.NewInt(100), new(big.Int).Exp(big.NewInt(10), big.NewInt(15), nil)), // 0.1 token (1e17)
		}

		// Discover top base tokens from DB (tokens appearing in 50+ pools)
		probeCtx, probeCancel := context.WithTimeout(context.Background(), 3*time.Minute)
		topTokens, err := poolRepo.GetTopBaseTokens(probeCtx, chain, 50)
		if err != nil {
			logger.Error("Failed to get top base tokens", logger.String("chain", chain), logger.Err(err))
		}

		// Also add stablecoins from registry (even if not in top)
		stableSet := make(map[string]bool)
		for _, addr := range chainInfo.StableCoins {
			addrLower := strings.ToLower(addr.Hex())
			stableSet[addrLower] = true
			found := false
			for _, t := range topTokens {
				if t == addrLower {
					found = true
					break
				}
			}
			if !found {
				topTokens = append(topTokens, addrLower)
			}
		}

		// Probe each candidate base token
		for _, tokenLower := range topTokens {
			addr := common.HexToAddress(tokenLower)
			if addr == wn {
				continue // Already added
			}

			slot, err := probeBalanceSlot(probeCtx, client, addr, addrs[chain])
			if err != nil {
				logger.Debug("Could not probe base token",
					logger.String("chain", chain),
					logger.String("address", tokenLower),
					logger.Err(err),
				)
				continue
			}

			// Default test amount: 1e17 (0.1 token for 18-decimal) — works universally
			// The override gives 1M tokens, so any testAmount that triggers a swap is fine
			testAmount := new(big.Int).Mul(big.NewInt(100), new(big.Int).Exp(big.NewInt(10), big.NewInt(15), nil))
			chainBaseTokens[addr] = &baseTokenInfo{
				address:     addr,
				balanceSlot: slot,
				testAmount:  testAmount,
			}
			logger.Info("Base token probed",
				logger.String("chain", chain),
				logger.String("address", tokenLower),
				logger.Int("balance_slot", slot),
			)
		}
		probeCancel()

		s.baseTokens[chain] = chainBaseTokens
		logger.Info("Base tokens initialized",
			logger.String("chain", chain),
			logger.Int("count", len(chainBaseTokens)),
		)
	}

	return s, nil
}

// SetOnBlacklistBatch sets the callback for batch blacklist during DB warmup.
func (s *HoneypotBatchScanner) SetOnBlacklistBatch(cb func(tokens []string)) {
	s.onBlacklistBatch = cb
}

// SetOnTokenTaxDetected sets the callback for tokens with low transfer tax.
// tokens with 0 < tax <= MaxAcceptableTax are not blocked but their tax
// is reported via this callback so the simulation can account for it.
func (s *HoneypotBatchScanner) SetOnTokenTaxDetected(cb func(chain, token string, buyTaxBps, sellTaxBps uint16)) {
	s.onTokenTaxDetected = cb
}

// LoadCacheFromDB loads previously scanned token results from PostgreSQL into
// in-memory cache (safe tokens) and blacklist (honeypots/tax tokens).
// Uses batch operations for speed — avoids per-token pool cleanup callbacks.
// Pool deactivation happens automatically: isTokenSafeForTrading blocks blacklisted tokens.
func (s *HoneypotBatchScanner) LoadCacheFromDB() {
	startTime := time.Now()
	var totalLoaded int

	for chain := range s.checkerAddrs {
		ctx, cancel := context.WithTimeout(s.ctx, 60*time.Second)

		// Load honeypot/tax tokens → blacklist (batch, no per-token pool cleanup)
		honeypots, err := s.tokenCheckRepo.GetHoneypotTokens(ctx, chain)
		if err != nil {
			logger.Error("Failed to load honeypot tokens from DB",
				logger.String("chain", chain), logger.Err(err))
			cancel()
			continue
		}
		// Batch add to blacklist (single lock, no per-token RemoveTargetsByToken)
		if s.onBlacklistBatch != nil && len(honeypots) > 0 {
			s.onBlacklistBatch(honeypots)
		}

		// Load safe tokens → cache (per-token callback is fast: just cache.Set)
		safeTokens, err := s.tokenCheckRepo.GetSafeTokens(ctx, chain)
		if err != nil {
			logger.Error("Failed to load safe tokens from DB",
				logger.String("chain", chain), logger.Err(err))
			cancel()
			continue
		}
		for _, token := range safeTokens {
			// Set zero-tax data so BSCGraph safety gate passes for these tokens.
			if s.onTokenTaxDetected != nil {
				s.onTokenTaxDetected(chain, token, 0, 0)
			}
			if s.onTokenVerified != nil {
				s.onTokenVerified(chain, token, true)
			}
		}

		cancel()
		totalLoaded += len(honeypots) + len(safeTokens)
		logger.Info("Loaded token checks from DB",
			logger.String("chain", chain),
			logger.Int("honeypots", len(honeypots)),
			logger.Int("safe", len(safeTokens)),
			logger.Any("duration", time.Since(startTime)),
		)
	}

	logger.Info("DB cache warmup complete",
		logger.Int("total_loaded", totalLoaded),
		logger.Any("duration", time.Since(startTime)),
	)
}

// Start starts the periodic scan goroutine
func (s *HoneypotBatchScanner) Start() {
	// Warm cache from DB asynchronously — does not block HTTP server startup.
	// The detector blocks unknown tokens by default (isTokenSafeForTrading returns false
	// for uncached tokens), so it's safe to load in background.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.LoadCacheFromDB()
	}()

	s.wg.Add(1)
	go s.runPeriodicScan()

	logger.Info("Honeypot batch scanner started",
		logger.Int("chains", len(s.checkerAddrs)),
		logger.Int("batch_size", s.batchSize),
		logger.Int("concurrency", s.concurrency),
		logger.Any("batch_delay", s.batchDelay),
		logger.Any("interval", s.scanInterval),
	)
}

// Stop gracefully stops the scanner
func (s *HoneypotBatchScanner) Stop() {
	s.cancel()
	s.wg.Wait()
	logger.Info("Honeypot batch scanner stopped",
		logger.Any("total_scanned", s.totalScanned.Load()),
		logger.Any("honeypots", s.totalHoneypots.Load()),
		logger.Any("safe", s.totalSafe.Load()),
	)
}

// Stats returns scan statistics
func (s *HoneypotBatchScanner) Stats() (scanned, honeypots, safe int64, lastScan time.Time) {
	t, _ := s.lastScanTime.Load().(time.Time)
	return s.totalScanned.Load(), s.totalHoneypots.Load(), s.totalSafe.Load(), t
}

func (s *HoneypotBatchScanner) runPeriodicScan() {
	defer s.wg.Done()

	// Run first scan after a short delay to let the system initialize
	select {
	case <-s.ctx.Done():
		return
	case <-time.After(30 * time.Second):
	}

	s.scanAllChains()

	ticker := time.NewTicker(s.scanInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.scanAllChains()
		}
	}
}

func (s *HoneypotBatchScanner) scanAllChains() {
	startTime := time.Now()

	for chain := range s.checkerAddrs {
		if s.ctx.Err() != nil {
			return
		}
		// Check that we have an EVM client for this chain
		if _, ok := s.evmClients[chain]; !ok {
			continue
		}
		s.scanChain(chain)
	}

	s.lastScanTime.Store(time.Now())
	logger.Info("Honeypot batch scan completed",
		logger.Any("duration", time.Since(startTime)),
		logger.Any("total_scanned", s.totalScanned.Load()),
		logger.Any("honeypots", s.totalHoneypots.Load()),
	)
}

func (s *HoneypotBatchScanner) scanChain(chain string) {
	// Use a long timeout — large scans can take 30+ minutes
	ctx, cancel := context.WithTimeout(s.ctx, 60*time.Minute)
	defer cancel()

	// Get tokens that need checking (never checked or stale > 24h).
	// We use 24h stale threshold instead of scanInterval (5min) to avoid
	// rescanning all 21K+ tokens every cycle. Only truly new/stale tokens are scanned.
	// On first boot after DB load, most tokens are already cached → only new ones scanned.
	staleDuration := 24 * time.Hour
	tokens, err := s.tokenCheckRepo.GetUncheckedTokens(ctx, chain, staleDuration)
	if err != nil {
		logger.Error("Failed to get unchecked tokens",
			logger.String("chain", chain),
			logger.Err(err),
		)
		return
	}

	// Filter out known safe tokens
	filtered := s.filterSafeTokens(chain, tokens)

	if len(filtered) == 0 {
		logger.Debug("No tokens to check",
			logger.String("chain", chain),
		)
		return
	}

	logger.Info("Starting honeypot scan",
		logger.String("chain", chain),
		logger.Int("tokens", len(filtered)),
	)

	// Build check requests: find best pool for each token
	requests, tokenAddrs := s.buildCheckRequests(ctx, chain, filtered)
	if len(requests) == 0 {
		return
	}

	// Split into batches
	type batchJob struct {
		reqs   []batchCheckRequest
		tokens []string
		index  int
	}

	var batches []batchJob
	for i := 0; i < len(requests); i += s.batchSize {
		end := i + s.batchSize
		if end > len(requests) {
			end = len(requests)
		}
		batches = append(batches, batchJob{
			reqs:   requests[i:end],
			tokens: tokenAddrs[i:end],
			index:  len(batches),
		})
	}

	totalBatches := len(batches)
	totalWaves := (totalBatches + s.concurrency - 1) / s.concurrency
	tokensPerWave := s.batchSize * s.concurrency
	estimatedMin := float64(totalWaves) * (float64(s.batchDelay) / float64(time.Minute))

	logger.Info("Processing honeypot batches",
		logger.String("chain", chain),
		logger.Int("total_batches", totalBatches),
		logger.Int("total_waves", totalWaves),
		logger.Int("batch_size", s.batchSize),
		logger.Int("concurrent_batches", s.concurrency),
		logger.Int("tokens_per_wave", tokensPerWave),
		logger.Any("wave_delay", s.batchDelay),
		logger.Any("estimated_minutes", int(estimatedMin)+1),
	)

	// Wave pattern: fire s.concurrency batches in parallel, wait for all, delay, repeat
	var processedBatches atomic.Int64
	for waveStart := 0; waveStart < totalBatches; waveStart += s.concurrency {
		if ctx.Err() != nil {
			break
		}

		waveEnd := waveStart + s.concurrency
		if waveEnd > totalBatches {
			waveEnd = totalBatches
		}
		wave := batches[waveStart:waveEnd]
		waveNum := waveStart / s.concurrency

		// Launch all batches in this wave concurrently
		var wg sync.WaitGroup
		for _, b := range wave {
			wg.Add(1)
			go func(job batchJob) {
				defer wg.Done()
				if ctx.Err() != nil {
					return
				}
				s.executeBatchWithRetry(ctx, chain, job.reqs, job.tokens, job.index)
				processedBatches.Add(1)
			}(b)
		}
		wg.Wait()

		// Progress log every 10 waves
		if waveNum%10 == 0 && waveNum > 0 {
			logger.Info("Honeypot scan progress",
				logger.String("chain", chain),
				logger.Int("wave", waveNum),
				logger.Int("total_waves", totalWaves),
				logger.Any("processed_batches", processedBatches.Load()),
				logger.Int("total_batches", totalBatches),
				logger.Any("total_scanned", s.totalScanned.Load()),
				logger.Any("honeypots", s.totalHoneypots.Load()),
			)
		}

		// Delay between waves to avoid overloading the node
		if waveStart+s.concurrency < totalBatches {
			time.Sleep(s.batchDelay)
		}
	}
}

// executeBatchWithRetry tries a batch, and if it fails with "out of gas",
// splits it in half and retries. Minimum split size is 1 (single token).
func (s *HoneypotBatchScanner) executeBatchWithRetry(
	ctx context.Context, chain string,
	reqs []batchCheckRequest, tokens []string, batchIndex int,
) {
	if ctx.Err() != nil || len(reqs) == 0 {
		return
	}

	var results []batchCheckResult
	var err error
	if chain == "bsc" {
		results, err = s.executeBSCBatchCheck(ctx, chain, reqs)
	} else {
		results, err = s.executeBatchCheck(ctx, chain, reqs)
	}
	if err != nil {
		// If out of gas and batch > 1, split in half and retry
		if strings.Contains(err.Error(), "out of gas") && len(reqs) > 1 {
			mid := len(reqs) / 2
			s.executeBatchWithRetry(ctx, chain, reqs[:mid], tokens[:mid], batchIndex)
			s.executeBatchWithRetry(ctx, chain, reqs[mid:], tokens[mid:], batchIndex)
			return
		}
		// Non-recoverable error or single token still fails
		if len(reqs) == 1 {
			logger.Warn("Single token eth_call failed — NOT caching result (will retry next scan)",
				logger.String("chain", chain),
				logger.String("token", tokens[0]),
				logger.Err(err),
			)
			// Do NOT cache RPC failure results as "safe" (IsHoneypot=false).
			// A cached failure would look like a checked, safe token. Skip the DB write so the
			// token stays unchecked in DB,
			// so it will be picked up again by GetUncheckedTokens on the next scan cycle.
			// The detector blocks unchecked/unknown tokens by default (isTokenSafeForTrading
			// returns false for uncached tokens), so this is safe.
			s.totalScanned.Add(1)
		} else {
			logger.Error("Batch check failed",
				logger.String("chain", chain),
				logger.Int("batch", batchIndex),
				logger.Int("size", len(reqs)),
				logger.Err(err),
			)
		}
		return
	}

	s.processResults(ctx, chain, tokens, reqs, results)
}

// buildCheckRequests builds contract call requests for each token.
// Matches pools where one side is ANY known base token (WAVAX, USDC, USDT, etc.)
func (s *HoneypotBatchScanner) buildCheckRequests(
	ctx context.Context, chain string, tokens []string,
) ([]batchCheckRequest, []string) {
	chainInfo, ok := contracts.ChainRegistry[chain]
	if !ok {
		logger.Error("Chain not found in registry", logger.String("chain", chain))
		return nil, nil
	}

	chainBases, ok := s.baseTokens[chain]
	if !ok || len(chainBases) == 0 {
		logger.Error("No base tokens for chain", logger.String("chain", chain))
		return nil, nil
	}

	// Build set of base token addresses (lowercase)
	baseSet := make(map[string]common.Address, len(chainBases))
	for addr := range chainBases {
		baseSet[strings.ToLower(addr.Hex())] = addr
	}

	// Get all active pools for this chain to map tokens to DEX/router
	pools, err := s.poolRepo.GetPoolsByChain(ctx, chain)
	if err != nil {
		logger.Error("Failed to get pools for chain", logger.String("chain", chain), logger.Err(err))
		return nil, nil
	}

	// Build token → best pool mapping (prefer wrapped native, then any base token)
	type poolInfo struct {
		dex       string
		router    common.Address
		pType     uint8
		fee       uint32
		baseToken common.Address
	}

	tokenPools := make(map[string]*poolInfo)
	wrappedLower := strings.ToLower(chainInfo.WrappedNative.Hex())

	for _, pool := range pools {
		t0 := strings.ToLower(pool.Token0Address)
		t1 := strings.ToLower(pool.Token1Address)

		// Check if either side is a known base token
		var targetToken string
		var baseAddr common.Address
		if ba, isBase := baseSet[t0]; isBase {
			targetToken = t1
			baseAddr = ba
		} else if ba, isBase := baseSet[t1]; isBase {
			targetToken = t0
			baseAddr = ba
		} else {
			continue // Neither side is a base token
		}

		// Skip base tokens themselves
		if _, isBase := baseSet[targetToken]; isBase {
			continue
		}

		// If we already have a pool for this token, only replace if new one uses wrapped native (preferred)
		if existing, exists := tokenPools[targetToken]; exists {
			existingIsNative := strings.ToLower(existing.baseToken.Hex()) == wrappedLower
			newIsNative := strings.ToLower(baseAddr.Hex()) == wrappedLower
			if existingIsNative || !newIsNative {
				continue // Keep existing (native preferred)
			}
		}

		dexCfg, dexOk := chainInfo.DEXes[pool.DEX]
		if !dexOk {
			continue
		}

		var pType uint8
		var fee uint32
		switch dexCfg.Type {
		case "v2":
			pType = PoolTypeV2
			fee = 0
		case "v3":
			pType = PoolTypeV3
			fee = uint32(pool.FeeBps) * 100 // fee_bps → fee (e.g., 30 bps → 3000)
			if fee == 0 {
				fee = 3000 // default V3 fee
			}
		case "lb":
			pType = PoolTypeLB
			fee = uint32(pool.FeeBps) // binStep, stored as fee_bps
			if fee == 0 {
				fee = 20 // default LB binStep
			}
		default:
			pType = PoolTypeV2
		}

		tokenPools[targetToken] = &poolInfo{
			dex:       pool.DEX,
			router:    dexCfg.Router,
			pType:     pType,
			fee:       fee,
			baseToken: baseAddr,
		}
	}

	var requests []batchCheckRequest
	var tokenAddrs []string

	for _, token := range tokens {
		tokenLower := strings.ToLower(token)
		pi, ok := tokenPools[tokenLower]
		if !ok {
			continue // No pool paired with any base token
		}

		// Get test amount for this base token
		btInfo, ok := chainBases[pi.baseToken]
		if !ok {
			continue
		}

		requests = append(requests, batchCheckRequest{
			Token:      common.HexToAddress(token),
			BaseToken:  pi.baseToken,
			Router:     pi.router,
			PoolType:   pi.pType,
			Fee:        new(big.Int).SetUint64(uint64(pi.fee)),
			TestAmount: new(big.Int).Set(btInfo.testAmount),
		})
		tokenAddrs = append(tokenAddrs, tokenLower)
	}

	logger.Info("Built check requests",
		logger.String("chain", chain),
		logger.Int("tokens_with_pools", len(requests)),
		logger.Int("tokens_no_pool", len(tokens)-len(requests)),
	)

	return requests, tokenAddrs
}

// executeBatchCheck calls the HoneypotChecker contract via eth_call with state overrides
func (s *HoneypotBatchScanner) executeBatchCheck(
	ctx context.Context, chain string, requests []batchCheckRequest,
) ([]batchCheckResult, error) {
	checkerAddr := s.checkerAddrs[chain]
	client := s.evmClients[chain]

	// ABI-encode batchCheck(requests)
	// Build the arguments as []interface{} matching the ABI tuple array
	type abiRequest struct {
		Token      common.Address `abi:"token"`
		BaseToken  common.Address `abi:"baseToken"`
		Router     common.Address `abi:"router"`
		PoolType   uint8          `abi:"poolType"`
		Fee        *big.Int       `abi:"fee"`
		TestAmount *big.Int       `abi:"testAmount"`
	}

	abiReqs := make([]abiRequest, len(requests))
	for i, req := range requests {
		abiReqs[i] = abiRequest{
			Token:      req.Token,
			BaseToken:  req.BaseToken,
			Router:     req.Router,
			PoolType:   req.PoolType,
			Fee:        req.Fee,
			TestAmount: req.TestAmount,
		}
	}

	callData, err := s.parsedABI.Pack("batchCheck", abiReqs)
	if err != nil {
		return nil, fmt.Errorf("ABI pack batchCheck: %w", err)
	}

	// Build state override: give the checker contract a large balance for ALL base tokens in this batch
	chainBases := s.baseTokens[chain]
	stateOverride := make(map[string]interface{})
	overrideBalance := new(big.Int).Mul(big.NewInt(1_000_000), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)) // 1M tokens

	// Collect unique base tokens in this batch
	seenBases := make(map[common.Address]bool)
	for _, req := range requests {
		if seenBases[req.BaseToken] {
			continue
		}
		seenBases[req.BaseToken] = true

		btInfo, ok := chainBases[req.BaseToken]
		if !ok {
			continue
		}

		balanceSlot := computeERC20BalanceSlot(checkerAddr, btInfo.balanceSlot)
		stateOverride[req.BaseToken.Hex()] = map[string]interface{}{
			"stateDiff": map[string]interface{}{
				balanceSlot.Hex(): common.BigToHash(overrideBalance).Hex(),
			},
		}
	}

	// Build the eth_call params
	callArgs := map[string]interface{}{
		"from": checkerAddr.Hex(),
		"to":   checkerAddr.Hex(),
		"data": hexutil.Encode(callData),
		"gas":  hexutil.EncodeUint64(50_000_000_000), // 50B gas — eth_call is free, no real gas cost
	}

	// Raw JSON-RPC call with state override (3rd parameter)
	rpcClient, err := client.GetPool().GetRPCClient()
	if err != nil {
		return nil, fmt.Errorf("get RPC client: %w", err)
	}

	var rawResult hexutil.Bytes
	err = rpcClient.CallContext(ctx, &rawResult, "eth_call", callArgs, "latest", stateOverride)
	if err != nil {
		return nil, fmt.Errorf("eth_call batchCheck: %w", err)
	}

	if len(rawResult) == 0 {
		return nil, fmt.Errorf("eth_call returned empty result")
	}

	// ABI-decode results
	outputs, err := s.parsedABI.Unpack("batchCheck", rawResult)
	if err != nil {
		return nil, fmt.Errorf("ABI unpack batchCheck: %w", err)
	}

	return parseBatchResults(outputs)
}

// executeBSCBatchCheck calls the BSCHoneypotChecker contract via eth_call.
// Uses BSC-specific ABI with ExtraPool field in request and enhanced result fields.
// Returns generic batchCheckResult for compatibility with processResults.
func (s *HoneypotBatchScanner) executeBSCBatchCheck(
	ctx context.Context, chain string, requests []batchCheckRequest,
) ([]batchCheckResult, error) {
	checkerAddr := s.checkerAddrs[chain]
	client := s.evmClients[chain]

	// Convert generic requests to BSC requests (add zero ExtraPool)
	type bscABIRequest struct {
		Token      common.Address `abi:"token"`
		BaseToken  common.Address `abi:"baseToken"`
		Router     common.Address `abi:"router"`
		PoolType   uint8          `abi:"poolType"`
		Fee        *big.Int       `abi:"fee"`
		TestAmount *big.Int       `abi:"testAmount"`
		ExtraPool  common.Address `abi:"extraPool"`
	}

	abiReqs := make([]bscABIRequest, len(requests))
	for i, req := range requests {
		abiReqs[i] = bscABIRequest{
			Token:      req.Token,
			BaseToken:  req.BaseToken,
			Router:     req.Router,
			PoolType:   req.PoolType,
			Fee:        req.Fee,
			TestAmount: req.TestAmount,
			ExtraPool:  common.Address{}, // Zero address for V2/V3, DODO pool address if applicable
		}
	}

	callData, err := s.parsedBSCABI.Pack("batchCheck", abiReqs)
	if err != nil {
		return nil, fmt.Errorf("ABI pack BSC batchCheck: %w", err)
	}

	// Build state override (same as generic)
	chainBases := s.baseTokens[chain]
	stateOverride := make(map[string]interface{})
	overrideBalance := new(big.Int).Mul(big.NewInt(1_000_000), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))

	seenBases := make(map[common.Address]bool)
	for _, req := range requests {
		if seenBases[req.BaseToken] {
			continue
		}
		seenBases[req.BaseToken] = true

		btInfo, ok := chainBases[req.BaseToken]
		if !ok {
			continue
		}

		balanceSlot := computeERC20BalanceSlot(checkerAddr, btInfo.balanceSlot)
		stateOverride[req.BaseToken.Hex()] = map[string]interface{}{
			"stateDiff": map[string]interface{}{
				balanceSlot.Hex(): common.BigToHash(overrideBalance).Hex(),
			},
		}
	}

	callArgs := map[string]interface{}{
		"from": checkerAddr.Hex(),
		"to":   checkerAddr.Hex(),
		"data": hexutil.Encode(callData),
		"gas":  hexutil.EncodeUint64(50_000_000_000),
	}

	rpcClient, err := client.GetPool().GetRPCClient()
	if err != nil {
		return nil, fmt.Errorf("get RPC client: %w", err)
	}

	var rawResult hexutil.Bytes
	err = rpcClient.CallContext(ctx, &rawResult, "eth_call", callArgs, "latest", stateOverride)
	if err != nil {
		return nil, fmt.Errorf("eth_call BSC batchCheck: %w", err)
	}

	if len(rawResult) == 0 {
		return nil, fmt.Errorf("eth_call BSC returned empty result")
	}

	// ABI-decode BSC results
	outputs, err := s.parsedBSCABI.Unpack("batchCheck", rawResult)
	if err != nil {
		return nil, fmt.Errorf("ABI unpack BSC batchCheck: %w", err)
	}

	return parseBSCBatchResults(outputs)
}

// parseBSCBatchResults parses BSC-specific results and converts to generic batchCheckResult.
// BSC results include extra fields: isProxy, hasMint, hasBurn, hasAccessControl.
// These are reflected in the Reason field for tracking.
func parseBSCBatchResults(outputs []interface{}) ([]batchCheckResult, error) {
	if len(outputs) == 0 {
		return nil, fmt.Errorf("empty outputs from BSC batchCheck")
	}

	// Try direct type assertion with BSC-enhanced struct
	resultsRaw, ok := outputs[0].([]struct {
		IsHoneypot       bool   `json:"isHoneypot"`
		CanBuy           bool   `json:"canBuy"`
		CanSell          bool   `json:"canSell"`
		BuyTaxBps        uint16 `json:"buyTaxBps"`
		SellTaxBps       uint16 `json:"sellTaxBps"`
		RiskScore        uint8  `json:"riskScore"`
		Reason           string `json:"reason"`
		IsProxy          bool   `json:"isProxy"`
		HasMint          bool   `json:"hasMint"`
		HasBurn          bool   `json:"hasBurn"`
		HasAccessControl bool   `json:"hasAccessControl"`
	})

	if ok {
		results := make([]batchCheckResult, len(resultsRaw))
		for i, r := range resultsRaw {
			reason := r.Reason
			// Append enhanced BSC flags to reason for tracking
			if r.IsProxy || r.HasMint || r.HasBurn || r.HasAccessControl {
				var flags []string
				if r.IsProxy {
					flags = append(flags, "proxy")
				}
				if r.HasMint {
					flags = append(flags, "mint")
				}
				if r.HasBurn {
					flags = append(flags, "burn")
				}
				if r.HasAccessControl {
					flags = append(flags, "access_control")
				}
				if reason != "" {
					reason += "; flags: " + strings.Join(flags, ",")
				} else {
					reason = "flags: " + strings.Join(flags, ",")
				}
			}
			results[i] = batchCheckResult{
				IsHoneypot: r.IsHoneypot,
				CanBuy:     r.CanBuy,
				CanSell:    r.CanSell,
				BuyTaxBps:  r.BuyTaxBps,
				SellTaxBps: r.SellTaxBps,
				RiskScore:  r.RiskScore,
				Reason:     reason,
			}
		}
		return results, nil
	}

	// Fallback: JSON round-trip
	jsonBytes, err := json.Marshal(outputs[0])
	if err != nil {
		return nil, fmt.Errorf("marshal BSC ABI output: %w", err)
	}

	var bscResults []bscBatchCheckResult
	if err := json.Unmarshal(jsonBytes, &bscResults); err != nil {
		return nil, fmt.Errorf("unmarshal BSC batch results: %w", err)
	}

	results := make([]batchCheckResult, len(bscResults))
	for i, r := range bscResults {
		reason := r.Reason
		if r.IsProxy || r.HasMint || r.HasBurn || r.HasAccessControl {
			var flags []string
			if r.IsProxy {
				flags = append(flags, "proxy")
			}
			if r.HasMint {
				flags = append(flags, "mint")
			}
			if r.HasBurn {
				flags = append(flags, "burn")
			}
			if r.HasAccessControl {
				flags = append(flags, "access_control")
			}
			if reason != "" {
				reason += "; flags: " + strings.Join(flags, ",")
			} else {
				reason = "flags: " + strings.Join(flags, ",")
			}
		}
		results[i] = batchCheckResult{
			IsHoneypot: r.IsHoneypot,
			CanBuy:     r.CanBuy,
			CanSell:    r.CanSell,
			BuyTaxBps:  r.BuyTaxBps,
			SellTaxBps: r.SellTaxBps,
			RiskScore:  r.RiskScore,
			Reason:     reason,
		}
	}

	return results, nil
}

// processResults saves results to DB and triggers callbacks.
// Each DB operation uses its own 60s timeout context to avoid deadline exceeded errors.
func (s *HoneypotBatchScanner) processResults(
	ctx context.Context, chain string,
	tokenAddrs []string, requests []batchCheckRequest, results []batchCheckResult,
) {
	now := time.Now()
	var checks []*postgres.TokenCheck

	for i, result := range results {
		if i >= len(tokenAddrs) {
			break
		}
		if ctx.Err() != nil {
			return
		}
		token := tokenAddrs[i]

		check := &postgres.TokenCheck{
			TokenAddress: token,
			Chain:        chain,
			IsHoneypot:   result.IsHoneypot,
			CanBuy:       result.CanBuy,
			CanSell:      result.CanSell,
			BuyTaxBps:    int(result.BuyTaxBps),
			SellTaxBps:   int(result.SellTaxBps),
			RiskScore:    int(result.RiskScore),
			Reason:       result.Reason,
			CheckedAt:    now,
		}
		checks = append(checks, check)

		s.totalScanned.Add(1)

		// Graduated tax handling instead of binary block.
		// Three categories:
		//   1. Honeypot / high tax (>10%) / high risk → block entirely
		//   2. Low tax (0 < tax <= 3%) → allow but feed tax into simulation
		//   3. No tax, low risk → safe
		// RiskScore >= 50 still blocks.
		hasTax := result.BuyTaxBps > 0 || result.SellTaxBps > 0
		highRisk := result.RiskScore >= 50
		maxTax := result.BuyTaxBps
		if result.SellTaxBps > maxTax {
			maxTax = result.SellTaxBps
		}

		// Category 1: Definite honeypot — block entirely
		isHoneypot := result.IsHoneypot || maxTax >= 1000 || highRisk

		// Category 2: Low-tax token — allow in routes but account for tax in simulation
		// Threshold: max 3% (300 bps) — higher taxes destroy arbitrage profits
		isLowTaxToken := !isHoneypot && hasTax && maxTax <= 300

		if isHoneypot {
			s.totalHoneypots.Add(1)

			reason := result.Reason
			if !result.IsHoneypot && hasTax {
				reason = fmt.Sprintf("transfer tax too high: buy=%dbps sell=%dbps (threshold: 1000bps)", result.BuyTaxBps, result.SellTaxBps)
				check.IsHoneypot = true
				check.Reason = reason
			} else if !result.IsHoneypot && !hasTax && highRisk {
				reason = fmt.Sprintf("high risk score from simulation: %d (threshold: 50)", result.RiskScore)
				check.IsHoneypot = true
				check.Reason = reason
			}

			// Mark all pools with this token as honeypot
			dbCtx, dbCancel := context.WithTimeout(ctx, 60*time.Second)
			affected, err := s.poolRepo.MarkPoolsByTokenAsHoneypot(
				dbCtx, chain, token, reason,
				int(result.BuyTaxBps), int(result.SellTaxBps),
			)
			dbCancel()
			if err != nil {
				logger.Error("Failed to mark pools as honeypot",
					logger.String("chain", chain),
					logger.String("token", token),
					logger.Err(err),
				)
			} else if affected > 0 {
				logMsg := "HONEYPOT DETECTED — pools deactivated"
				if maxTax >= 1000 && !result.IsHoneypot {
					logMsg = "HIGH TAX TOKEN BLOCKED — pools deactivated"
				} else if highRisk {
					logMsg = "HIGH RISK TOKEN DETECTED — pools deactivated"
				}
				logger.Warn(logMsg,
					logger.String("chain", chain),
					logger.String("token", token),
					logger.Any("buy_tax_bps", result.BuyTaxBps),
					logger.Any("sell_tax_bps", result.SellTaxBps),
					logger.Any("risk_score", result.RiskScore),
					logger.String("reason", reason),
					logger.Any("pools_affected", affected),
				)
			}

			// Callback to add to in-memory blacklist
			if s.onHoneypotFound != nil {
				s.onHoneypotFound(chain, token)
			}
			// Notify detector: token verified as UNSAFE
			if s.onTokenVerified != nil {
				s.onTokenVerified(chain, token, false)
			}

			// Pause between DB updates to avoid overloading
			time.Sleep(100 * time.Millisecond)

		} else if isLowTaxToken {
			// Low-tax token — safe for routing but with tax in simulation.
			// Do NOT block, do NOT mark as honeypot. Feed tax data to sim instead.
			s.totalSafe.Add(1)

			logger.Info("LOW TAX TOKEN — allowed with tax in simulation",
				logger.String("chain", chain),
				logger.String("token", token),
				logger.Any("buy_tax_bps", result.BuyTaxBps),
				logger.Any("sell_tax_bps", result.SellTaxBps),
			)

			// Feed tax data to BSCGraph for accurate simulation
			if s.onTokenTaxDetected != nil {
				s.onTokenTaxDetected(chain, token, result.BuyTaxBps, result.SellTaxBps)
			}

			// Notify detector: token verified as SAFE (but with tax)
			if s.onTokenVerified != nil {
				s.onTokenVerified(chain, token, true)
			}

		} else {
			s.totalSafe.Add(1)

			// Feed zero-tax data to BSCGraph so simRouteForward safety gate passes.
			// Without this, tokens with 0% tax have nil tax data and get blocked.
			if s.onTokenTaxDetected != nil {
				s.onTokenTaxDetected(chain, token, 0, 0)
			}

			// Notify detector: token verified as SAFE via real eth_call
			if s.onTokenVerified != nil {
				s.onTokenVerified(chain, token, true)
			}
		}
	}

	// Batch upsert to token_checks table (chunked internally with 60s timeout per chunk)
	if len(checks) > 0 {
		if err := s.tokenCheckRepo.BatchUpsertTokenChecks(ctx, checks); err != nil {
			logger.Error("Failed to batch upsert token checks",
				logger.String("chain", chain),
				logger.Err(err),
			)
		}
	}
}

// filterSafeTokens removes known safe tokens (base tokens + registry safe tokens) from the list
func (s *HoneypotBatchScanner) filterSafeTokens(chain string, tokens []string) []string {
	safeSet, ok := s.safeTokens[chain]
	if !ok {
		safeSet = make(map[string]bool)
	}

	// Also exclude all base tokens for this chain
	chainBases := s.baseTokens[chain]

	filtered := make([]string, 0, len(tokens))
	for _, t := range tokens {
		tLower := strings.ToLower(t)
		if safeSet[tLower] {
			continue
		}
		if _, isBase := chainBases[common.HexToAddress(tLower)]; isBase {
			continue
		}
		filtered = append(filtered, t)
	}
	return filtered
}

// Helpers

// computeERC20BalanceSlot computes the storage slot for balanceOf[holder] given
// the mapping slot index. For Solidity: keccak256(abi.encode(holder, mappingSlot))
func computeERC20BalanceSlot(holder common.Address, mappingSlot int) common.Hash {
	data := make([]byte, 64)
	copy(data[12:32], holder.Bytes()) // left-pad address to 32 bytes
	big.NewInt(int64(mappingSlot)).FillBytes(data[32:64])
	return crypto.Keccak256Hash(data)
}

// probeBalanceSlot finds the ERC20 balanceOf mapping slot by trying slots 0-20.
// It uses eth_call with stateOverride to test each candidate slot.
func probeBalanceSlot(ctx context.Context, client *evm.EVMClient, token common.Address, testHolder common.Address) (int, error) {
	rpcClient, err := client.GetPool().GetRPCClient()
	if err != nil {
		return -1, fmt.Errorf("get RPC client: %w", err)
	}

	// ABI-encode balanceOf(testHolder)
	balanceOfSig := crypto.Keccak256([]byte("balanceOf(address)"))[:4]
	callDataBuf := make([]byte, 36)
	copy(callDataBuf[0:4], balanceOfSig)
	copy(callDataBuf[16:36], testHolder.Bytes())

	testValue := common.BigToHash(new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil)) // 1e30

	for slot := 0; slot <= 100; slot++ {
		storageKey := computeERC20BalanceSlot(testHolder, slot)

		stateOverride := map[string]interface{}{
			token.Hex(): map[string]interface{}{
				"stateDiff": map[string]interface{}{
					storageKey.Hex(): testValue.Hex(),
				},
			},
		}

		callArgs := map[string]interface{}{
			"to":   token.Hex(),
			"data": hexutil.Encode(callDataBuf),
		}

		var result hexutil.Bytes
		err := rpcClient.CallContext(ctx, &result, "eth_call", callArgs, "latest", stateOverride)
		if err != nil || len(result) < 32 {
			continue
		}

		returned := new(big.Int).SetBytes(result)
		expected := new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil)
		if returned.Cmp(expected) == 0 {
			return slot, nil
		}
	}

	return -1, fmt.Errorf("no matching slot found in 0-20")
}

// parseBatchResults parses ABI-decoded output into batchCheckResult slice
func parseBatchResults(outputs []interface{}) ([]batchCheckResult, error) {
	if len(outputs) == 0 {
		return nil, fmt.Errorf("empty outputs from batchCheck")
	}

	// The ABI library returns an array of anonymous structs
	// We need to handle this via JSON round-trip since go-ethereum ABI
	// returns complex nested structs as []interface{} of structs
	resultsRaw, ok := outputs[0].([]struct {
		IsHoneypot bool   `json:"isHoneypot"`
		CanBuy     bool   `json:"canBuy"`
		CanSell    bool   `json:"canSell"`
		BuyTaxBps  uint16 `json:"buyTaxBps"`
		SellTaxBps uint16 `json:"sellTaxBps"`
		RiskScore  uint8  `json:"riskScore"`
		Reason     string `json:"reason"`
	})

	if ok {
		results := make([]batchCheckResult, len(resultsRaw))
		for i, r := range resultsRaw {
			results[i] = batchCheckResult{
				IsHoneypot: r.IsHoneypot,
				CanBuy:     r.CanBuy,
				CanSell:    r.CanSell,
				BuyTaxBps:  r.BuyTaxBps,
				SellTaxBps: r.SellTaxBps,
				RiskScore:  r.RiskScore,
				Reason:     r.Reason,
			}
		}
		return results, nil
	}

	// Fallback: try JSON round-trip for complex ABI types
	jsonBytes, err := json.Marshal(outputs[0])
	if err != nil {
		return nil, fmt.Errorf("marshal ABI output: %w", err)
	}

	var results []batchCheckResult
	if err := json.Unmarshal(jsonBytes, &results); err != nil {
		return nil, fmt.Errorf("unmarshal batch results (raw: %s): %w", string(jsonBytes), err)
	}

	return results, nil
}

// buildSafeTokens returns a map of chain → known safe token addresses
func buildSafeTokens() map[string]map[string]bool {
	safe := make(map[string]map[string]bool)

	// Build from chain registry
	for chain, info := range contracts.ChainRegistry {
		m := make(map[string]bool)
		// Wrapped native is always safe
		m[strings.ToLower(info.WrappedNative.Hex())] = true
		// Stablecoins are always safe
		for _, addr := range info.StableCoins {
			m[strings.ToLower(addr.Hex())] = true
		}
		safe[chain] = m
	}

	return safe
}
