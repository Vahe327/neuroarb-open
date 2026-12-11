package security

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shopspring/decimal"
	"golang.org/x/time/rate"
	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/config"
	"neuroarb/internal/limits"
	"neuroarb/internal/storage/postgres"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

// Security API endpoints (M-07: explicit constants, not hardcoded in function bodies)
const (
	// GoPlusTokenSecurityAPIURL is the GoPlus Labs token security check endpoint
	GoPlusTokenSecurityAPIURL = "https://api.gopluslabs.io/api/v1/token_security"
	// HoneypotIsCheckAPIURL is the Honeypot.is API endpoint for honeypot detection
	HoneypotIsCheckAPIURL = "https://api.honeypot.is/v2/IsHoneypot"
)

// chainIDMap maps chain names to GoPlus chain IDs
var chainIDMap = map[string]string{
	"bsc":       "56",
	"ethereum":  "1",
	"arbitrum":  "42161",
	"polygon":   "137",
	"avalanche": "43114",
	"base":      "8453",
}

// Checker performs security checks on tokens
type Checker struct {
	config     *config.Config
	httpClient *http.Client
	evmClients map[string]*evm.EVMClient

	// Batch honeypot scanner (periodic, checks all tokens from DB)
	batchScanner *HoneypotBatchScanner

	// Cache
	cache    *HoneypotCache
	cacheTTL time.Duration

	// Blacklist/Whitelist
	blacklistTokens   map[string]bool
	blacklistCreators map[string]bool
	whitelistTokens   map[string]bool
	listsMu           sync.RWMutex

	// Configuration
	maxTaxThreshold decimal.Decimal
	minSafetyScore  int
	useGoPlus       bool
	goPlusAPIKey    string
	useHoneypotIs   bool

	// Rate limiter for external API calls (GoPlus + Honeypot.is)
	apiLimiter *rate.Limiter

	// Stats
	stats   SecurityStats
	statsMu sync.RWMutex

	// Callback for deactivating honeypot pools from scanner/detector
	onPoolsDeactivated func(chain, token string)

	// Lifecycle
	ctx     context.Context
	cancel  context.CancelFunc
	running atomic.Bool
}

// NewChecker creates a new security checker.
// poolRepo and tokenCheckRepo are optional (nil if batch scanner not needed).
func NewChecker(
	cfg *config.Config,
	evmClients map[string]*evm.EVMClient,
	poolRepo *postgres.PoolRepository,
	tokenCheckRepo *postgres.TokenCheckRepository,
) *Checker {
	ctx, cancel := context.WithCancel(context.Background())

	checker := &Checker{
		config:            cfg,
		httpClient:        &http.Client{Timeout: limits.Get().Security.HTTPTimeout},
		evmClients:        evmClients,
		cache:             NewHoneypotCache(cfg.Security.HoneypotCacheTTL),
		cacheTTL:          cfg.Security.HoneypotCacheTTL,
		maxTaxThreshold:   decimal.NewFromFloat(cfg.Security.MaxTaxThreshold),
		minSafetyScore:    cfg.Security.MinSafetyScore,
		useGoPlus:         cfg.Security.UseGoPlus,
		goPlusAPIKey:      config.GetEnvOrDefault(cfg.Security.GoPlusAPIKeyEnv, ""),
		useHoneypotIs:     cfg.Security.UseHoneypotIs,
		apiLimiter:        rate.NewLimiter(rate.Limit(5), 1), // 5 req/sec for GoPlus + Honeypot.is
		blacklistTokens:   make(map[string]bool),
		blacklistCreators: make(map[string]bool),
		whitelistTokens:   make(map[string]bool),
		ctx:               ctx,
		cancel:            cancel,
	}

	// Load blacklists
	for _, token := range cfg.Security.BlacklistTokens {
		checker.blacklistTokens[strings.ToLower(token)] = true
	}
	for _, creator := range cfg.Security.BlacklistCreators {
		checker.blacklistCreators[strings.ToLower(creator)] = true
	}
	for _, token := range cfg.Security.WhitelistTokens {
		checker.whitelistTokens[strings.ToLower(token)] = true
	}

	// Auto-whitelist well-known tokens (wrapped native + stablecoins)
	// These are the most liquid tokens and should never be flagged as honeypots
	knownSafeTokens := []string{
		// Arbitrum
		"0x82af49447d8a07e3bd95bd0d56f35241523fbab1", // WETH (Arbitrum)
		"0xfd086bc7cd5c481dcc9c85ebe478a1c0b69fcbb9", // USDT (Arbitrum)
		"0xaf88d065e77c8cc2239327c5edb3a432268e5831", // USDC (Arbitrum native)
		"0xff970a61a04b1ca14834a43f5de4533ebddb5cc8", // USDC.e (Arbitrum bridged)
		"0x2f2a2543b76a4166549f7aab2e75bef0aefc5b0f", // WBTC (Arbitrum)
		"0xda10009cbd5d07dd0cecc66161fc93d7c9000da1", // DAI (Arbitrum)
		"0x912ce59144191c1204e64559fe8253a0e49e6548", // ARB
		// BSC
		"0xbb4cdb9cbd36b01bd1cbaebf2de08d9173bc095c", // WBNB
		"0x55d398326f99059ff775485246999027b3197955", // USDT (BSC)
		"0xe9e7cea3dedca5984780bafc599bd69add087d56", // BUSD
		"0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d", // USDC (BSC)
		// Polygon
		"0x0d500b1d8e8ef31e21c99d1db9a6444d3adf1270", // WMATIC
		"0xc2132d05d31c914a87c6611c10748aeb04b58e8f", // USDT (Polygon)
		"0x2791bca1f2de4661ed88a30c99a7a9449aa84174", // USDC.e (Polygon)
		"0x3c499c542cef5e3811e1192ce70d8cc03d5c3359", // USDC (Polygon native)
		// Avalanche
		"0xb31f66aa3c1e785363f0875a1b74e27b85fd66c7", // WAVAX
		"0x9702230a8ea53601f5cd2dc00fdbc13d4df4a8c7", // USDT (Avalanche native)
		"0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e", // USDC (Avalanche native)
		"0xa7d7079b0fead91f3e65f86e8915cb59c1a4c664", // USDC.e (Avalanche bridged)
		"0xc7198437980c041c805a1edcba50c1ce5db95118", // USDT.e (Avalanche bridged)
		"0x49d5c2bdffac6ce2bfdb6640f4f80f226bc10bab", // WETH.e (Avalanche)
		"0x50b7545627a5162f82a992c33b87adc75187b218", // WBTC.e (Avalanche)
		"0xd586e7f844cea2f87f50152665bcbc2c279d8d70", // DAI.e (Avalanche)
		// Fantom
		"0x21be370d5312f44cb42ce377bc9b8a0cef1a4c83", // WFTM
		// Base
		"0x4200000000000000000000000000000000000006", // WETH (Base)
		"0x833589fcd6edb6e08f4c7c32d4f71b54bda02913", // USDC (Base)
		// TON (base64 addresses lowercased for uniform lookup with strings.ToLower)
		"eqaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaam9c", // pTON (native TON pseudo-address)
		"eqcxe6mutqjkfngfarotkot1lzbdiix1kcixrv7nw2id_sds", // USDT (Tether on TON)
		"eqbynbo23ywhy_cgary9nk9ftz0ydsg82ptcbstqggoxwiua", // jUSDT (bridged)
		"eqb-mpwrd1g6wknklz_vnv6wce2kv2d5gbqch6o0kcmehft-", // jUSDC (bridged)
		"eqa2kcvnwvsil2em2mb0skxytxcqqjs4mttjdpnxmwg9f6sf", // STON token
		"eqdnhy-nxyfguqzfuzimbep67jqsymicyk2s5_rwnneyku0k", // stTON (staked TON)
		"eqc98_qamneptutpc7w6xdhh_zhrbufpw5ft_iznu20qajav", // tsTON (Tonstakers)
		"eqd0vdsa_nedr9uvbgn9eikrx-suesdxgefg69xqmavflqiw", // BOLT
		"native", // TON native marker
		"ton",    // TON native marker (alt)
	}
	for _, token := range knownSafeTokens {
		checker.whitelistTokens[token] = true // already lowercase
	}

	// Initialize batch HoneypotChecker scanner
	if len(cfg.Security.HoneypotCheckerAddresses) > 0 && poolRepo != nil && tokenCheckRepo != nil {
		batchInterval := cfg.Security.BatchScanInterval
		if batchInterval <= 0 {
			batchInterval = 5 * time.Minute
		}
		batchSize := cfg.Security.BatchSize
		if batchSize <= 0 {
			batchSize = 30
		}
		batchConcurrency := cfg.Security.BatchConcurrency
		if batchConcurrency <= 0 {
			batchConcurrency = 3
		}

		batchScanner, batchErr := NewHoneypotBatchScanner(
			evmClients,
			cfg.Security.HoneypotCheckerAddresses,
			poolRepo,
			tokenCheckRepo,
			batchSize,
			batchConcurrency,
			batchInterval,
			func(chain, token string) {
				checker.AddToBlacklist(token)
				// Remove pools from scanner targets and detector pairs
				if checker.onPoolsDeactivated != nil {
					checker.onPoolsDeactivated(chain, token)
				}
			},
			// onTokenVerified: cache results so CheckTokenFast sees ALL tokens (safe AND unsafe).
			// This synchronizes offchain detector with onchain: unknown tokens are blocked,
			// and only tokens verified via real eth_call are allowed through.
			func(chain, token string, safe bool) {
				token = strings.ToLower(token)
				if safe {
					checker.cache.Set(chain, token, &HoneypotResult{
						Token:       token,
						Chain:       chain,
						IsHoneypot:  false,
						SafetyScore: limits.Get().Security.BaseSafetyScore,
						CanBuy:      true,
						CanSell:     true,
						CheckedAt:   time.Now(),
						CheckedBy:   "batch_eth_call",
						Confidence:  limits.Get().Security.BaseSafetyScore,
					})
				}
				// Unsafe tokens already handled by AddToBlacklist above
			},
		)
		if batchErr != nil {
			logger.Error("Failed to init HoneypotBatchScanner",
				logger.Err(batchErr),
			)
		} else {
			// Wire batch blacklist for fast DB warmup (single lock, no per-token pool cleanup)
			batchScanner.onBlacklistBatch = func(tokens []string) {
				checker.AddToBlacklistBatch(tokens)
			}
			checker.batchScanner = batchScanner
			logger.Info("HoneypotBatchScanner initialized",
				logger.Int("chains", len(cfg.Security.HoneypotCheckerAddresses)),
				logger.Int("batch_size", batchSize),
				logger.Any("interval", batchInterval),
			)
		}
	}

	return checker
}

// SetOnTokenTaxDetected sets the callback for low-tax tokens detected by the batch scanner.
// tokens with 0 < tax <= 3% are NOT blocked but their tax is reported.
func (c *Checker) SetOnTokenTaxDetected(cb func(chain, token string, buyTaxBps, sellTaxBps uint16)) {
	if c.batchScanner != nil {
		c.batchScanner.SetOnTokenTaxDetected(cb)
	}
}

// WarmCacheFromDB synchronously loads token safety data from PostgreSQL into
// the in-memory cache. Call this BEFORE any pool sync that uses isUnsafeToken()
// to avoid the startup race condition where all tokens appear as "unknown_not_scanned".
func (c *Checker) WarmCacheFromDB() {
	if c.batchScanner != nil {
		c.batchScanner.LoadCacheFromDB()
	}
}

// Start starts the security checker
func (c *Checker) Start() error {
	if c.running.Load() {
		return fmt.Errorf("security checker already running")
	}

	logger.Info("Starting security checker",
		logger.String("max_tax", c.maxTaxThreshold.String()),
		logger.Int("min_safety_score", c.minSafetyScore),
	)

	c.running.Store(true)

	// Start batch honeypot scanner
	if c.batchScanner != nil {
		c.batchScanner.Start()
	}

	logger.Info("Security checker started")
	return nil
}

// Stop stops the security checker
func (c *Checker) Stop() error {
	if !c.running.Load() {
		return nil
	}

	logger.Info("Stopping security checker")
	c.running.Store(false)
	c.cancel()

	// Stop batch scanner
	if c.batchScanner != nil {
		c.batchScanner.Stop()
	}

	// Stop the cache cleanup goroutine
	if c.cache != nil {
		c.cache.Stop()
	}

	logger.Info("Security checker stopped")
	return nil
}

// CheckToken performs a comprehensive security check on a token
func (c *Checker) CheckToken(ctx context.Context, chain, token string) (*HoneypotResult, error) {
	startTime := time.Now()
	token = strings.ToLower(token)

	// Check whitelist first
	if c.isWhitelisted(token) {
		return &HoneypotResult{
			Token:       token,
			Chain:       chain,
			IsHoneypot:  false,
			SafetyScore: limits.Get().Security.BaseSafetyScore,
			CanBuy:      true,
			CanSell:     true,
			CheckedAt:   time.Now(),
			CheckedBy:   "whitelist",
			Confidence:  limits.Get().Security.BaseSafetyScore,
		}, nil
	}

	// Check blacklist
	if c.isBlacklisted(token) {
		return &HoneypotResult{
			Token:       token,
			Chain:       chain,
			IsHoneypot:  true,
			SafetyScore: 0,
			Reasons:     []string{"Token is blacklisted"},
			CanBuy:      false,
			CanSell:     false,
			CheckedAt:   time.Now(),
			CheckedBy:   "blacklist",
			Confidence:  100,
		}, nil
	}

	// Check cache
	if cached, ok := c.cache.Get(chain, token); ok {
		c.updateStats(func(s *SecurityStats) {
			s.CacheHits++
		})
		return cached, nil
	}

	c.updateStats(func(s *SecurityStats) {
		s.CacheMisses++
	})

	var result *HoneypotResult
	var err error

	// PRIORITY 1: GoPlus API for EVM chains
	if result == nil && c.useGoPlus && chain != "ton" {
		result, err = c.checkWithGoPlus(ctx, chain, token)
		if err != nil {
			logger.Warn("GoPlus check failed, falling back",
				logger.String("chain", chain),
				logger.String("token", token),
				logger.Err(err),
			)
		}
	}

	// PRIORITY 3: honeypot.is for BSC
	if result == nil && c.useHoneypotIs && chain == "bsc" {
		result, err = c.checkWithHoneypotIs(ctx, token)
		if err != nil {
			logger.Warn("Honeypot.is check failed",
				logger.String("token", token),
				logger.Err(err),
			)
		}
	}

	// PRIORITY 4: Basic on-chain check (metadata only)
	if result == nil {
		result, err = c.checkOnChain(ctx, chain, token)
		if err != nil {
			return nil, fmt.Errorf("all security checks failed: %w", err)
		}
	}

	// Cache the result
	c.cache.Set(chain, token, result)

	// Update stats
	latency := time.Since(startTime)
	c.updateStats(func(s *SecurityStats) {
		s.TotalChecks++
		s.AverageCheckTime = (s.AverageCheckTime + latency) / 2
		s.LastCheckTime = time.Now()
		if result.IsHoneypot {
			s.HoneypotDetected++
		} else {
			s.SafeTokens++
		}
	})

	// Update metrics
	if result.IsHoneypot {
		metrics.Get().HoneypotDetected.WithLabelValues(chain).Inc()
	}
	metrics.Get().SecurityCheckLatency.Observe(latency.Seconds())

	logger.Debug("Security check completed",
		logger.String("chain", chain),
		logger.String("token", token),
		logger.Bool("is_honeypot", result.IsHoneypot),
		logger.Int("safety_score", result.SafetyScore),
		logger.Any("latency", latency),
	)

	return result, nil
}

// checkWithGoPlus checks token using GoPlus API
func (c *Checker) checkWithGoPlus(ctx context.Context, chain, token string) (*HoneypotResult, error) {
	chainID, ok := chainIDMap[chain]
	if !ok {
		return nil, fmt.Errorf("unsupported chain for GoPlus: %s", chain)
	}

	// Rate limit external API calls
	if err := c.apiLimiter.Wait(ctx); err != nil {
		return nil, fmt.Errorf("rate limiter wait for GoPlus: %w", err)
	}

	url := fmt.Sprintf("%s/%s?contract_addresses=%s", GoPlusTokenSecurityAPIURL, chainID, token)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}

	if c.goPlusAPIKey != "" {
		req.Header.Set("Authorization", c.goPlusAPIKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var goPlusResp GoPlusResponse
	if err := json.Unmarshal(body, &goPlusResp); err != nil {
		return nil, err
	}

	if goPlusResp.Code != 1 {
		return nil, fmt.Errorf("GoPlus API error: %s", goPlusResp.Message)
	}

	tokenInfo, ok := goPlusResp.Result[strings.ToLower(token)]
	if !ok {
		return nil, fmt.Errorf("token not found in GoPlus response")
	}

	return c.parseGoPlusResult(chain, token, &tokenInfo), nil
}

// parseGoPlusResult parses GoPlus API response into HoneypotResult
func (c *Checker) parseGoPlusResult(chain, token string, info *GoPlusTokenInfo) *HoneypotResult {
	result := &HoneypotResult{
		Token:      token,
		Chain:      chain,
		CheckedAt:  time.Now(),
		CheckedBy:  "goplus",
		Confidence: limits.Get().Security.GoPlusConfidence,
	}

	// Parse flags
	result.IsHoneypot = info.IsHoneypot == "1"
	result.CanBuy = info.CannotBuy != "1"
	result.CanSell = info.CannotSellAll != "1"
	result.IsVerified = info.IsOpenSource == "1"
	result.HasProxy = info.IsProxy == "1"
	result.HasMintFunction = info.IsMintable == "1"
	result.HasPauseFunction = info.TransferPausable == "1"
	result.HasBlacklist = info.IsBlacklisted == "1"
	result.OwnerAddress = info.Owner
	result.IsRenounced = info.Owner == "" || info.Owner == "0x0000000000000000000000000000000000000000"

	// Parse taxes using decimal.NewFromString instead of float64
	if buyTax, err := decimal.NewFromString(info.BuyTax); err == nil {
		result.BuyTax = buyTax.Mul(decimal.NewFromInt(100))
	}
	if sellTax, err := decimal.NewFromString(info.SellTax); err == nil {
		result.SellTax = sellTax.Mul(decimal.NewFromInt(100))
	}

	// Parse holder info
	if holderCount, err := strconv.Atoi(info.HolderCount); err == nil {
		result.HolderCount = holderCount
	}

	// Parse top holder percentage using decimal.NewFromString
	if len(info.Holders) > 0 {
		if pct, err := decimal.NewFromString(info.Holders[0].Percent); err == nil {
			result.TopHolderPct = pct.Mul(decimal.NewFromInt(100))
		}
	}

	// Parse creator holdings using decimal.NewFromString (no float64 intermediate)
	if creatorPct, err := decimal.NewFromString(info.CreatorPercent); err == nil {
		result.CreatorHoldings = creatorPct.Mul(decimal.NewFromInt(100))
	}

	// Calculate liquidity using decimal.NewFromString (no float64 intermediate)
	for _, dexEntry := range info.DEX {
		if liq, err := decimal.NewFromString(dexEntry.Liquidity); err == nil {
			result.LiquidityUSD = result.LiquidityUSD.Add(liq)
		}
	}

	// Check LP lock status
	for _, lp := range info.LPHolders {
		if lp.IsLocked == "1" {
			result.LiquidityLocked = true
			if lp.LockDetail != nil {
				if endTime, err := strconv.ParseInt(lp.LockDetail.EndTime, 10, 64); err == nil {
					result.LiquidityLockEnd = time.Unix(endTime, 0)
				}
			}
			break
		}
	}

	// Build reasons and calculate safety score
	result.Reasons, result.SafetyScore = c.calculateSafetyScore(result, info)

	return result
}

// calculateSafetyScore calculates safety score and collects reasons
func (c *Checker) calculateSafetyScore(result *HoneypotResult, info *GoPlusTokenInfo) ([]string, int) {
	var reasons []string
	p := limits.Get().Security.Penalties
	score := limits.Get().Security.BaseSafetyScore

	// Critical risks (severe penalties)
	if result.IsHoneypot {
		reasons = append(reasons, "Detected as honeypot")
		score -= p.Honeypot
	}

	if !result.CanBuy {
		reasons = append(reasons, "Cannot buy token")
		score -= p.CannotBuy
	}

	if !result.CanSell {
		reasons = append(reasons, "Cannot sell token")
		score -= p.CannotSell
	}

	// High risks
	if result.BuyTax.GreaterThan(c.maxTaxThreshold) {
		reasons = append(reasons, fmt.Sprintf("High buy tax: %s%%", result.BuyTax.StringFixed(1)))
		score -= p.HighBuyTax
	}

	if result.SellTax.GreaterThan(c.maxTaxThreshold) {
		reasons = append(reasons, fmt.Sprintf("High sell tax: %s%%", result.SellTax.StringFixed(1)))
		score -= p.HighSellTax
	}

	if !result.IsVerified {
		reasons = append(reasons, "Contract not verified")
		score -= p.NotVerified
	}

	if result.HasProxy {
		reasons = append(reasons, "Contract uses proxy")
		score -= p.UsesProxy
	}

	// Medium risks
	if result.HasMintFunction && !result.IsRenounced {
		reasons = append(reasons, "Token is mintable")
		score -= p.Mintable
	}

	if result.HasPauseFunction {
		reasons = append(reasons, "Transfers can be paused")
		score -= p.Pausable
	}

	if result.HasBlacklist {
		reasons = append(reasons, "Contract has blacklist function")
		score -= p.HasBlacklist
	}

	if !result.IsRenounced {
		reasons = append(reasons, "Ownership not renounced")
		score -= p.OwnershipActive
	}

	// Low risks
	if result.TopHolderPct.GreaterThan(decimal.NewFromInt(50)) {
		reasons = append(reasons, fmt.Sprintf("High concentration: top holder has %s%%", result.TopHolderPct.StringFixed(1)))
		score -= p.HighConcentration
	}

	if result.CreatorHoldings.GreaterThan(decimal.NewFromInt(20)) {
		reasons = append(reasons, fmt.Sprintf("Creator holds %s%%", result.CreatorHoldings.StringFixed(1)))
		score -= p.CreatorHoldings
	}

	if result.HolderCount < 100 {
		reasons = append(reasons, fmt.Sprintf("Low holder count: %d", result.HolderCount))
		score -= p.LowHolders
	}

	if result.LiquidityUSD.LessThan(decimal.NewFromInt(10000)) {
		reasons = append(reasons, fmt.Sprintf("Low liquidity: $%s", result.LiquidityUSD.StringFixed(0)))
		score -= p.LowLiquidity
	}

	if !result.LiquidityLocked {
		reasons = append(reasons, "Liquidity not locked")
		score -= p.LowLiquidity
	}

	// Additional GoPlus flags
	if info.HiddenOwner == "1" {
		reasons = append(reasons, "Hidden owner detected")
		score -= p.OwnershipActive * 2
	}

	if info.Selfdestruct == "1" {
		reasons = append(reasons, "Contract can self-destruct")
		score -= p.CriticalIssues
	}

	if info.ExternalCall == "1" {
		reasons = append(reasons, "Contract makes external calls")
		score -= p.HasBlacklist
	}

	if info.SlippageModifiable == "1" {
		reasons = append(reasons, "Slippage is modifiable")
		score -= p.HighSlippage
	}

	if info.TradingCooldown == "1" {
		reasons = append(reasons, "Trading cooldown enabled")
		score -= p.SmallDecimals
	}

	if info.HoneypotWithSameCreator == "1" {
		reasons = append(reasons, "Creator has deployed honeypots before")
		score -= p.CriticalIssues
	}

	// Ensure score is within bounds
	if score < 0 {
		score = 0
	}

	return reasons, score
}

// checkWithHoneypotIs checks token using honeypot.is API
func (c *Checker) checkWithHoneypotIs(ctx context.Context, token string) (*HoneypotResult, error) {
	// Rate limit external API calls
	if err := c.apiLimiter.Wait(ctx); err != nil {
		return nil, fmt.Errorf("rate limiter wait for Honeypot.is: %w", err)
	}

	url := fmt.Sprintf("%s?address=%s", HoneypotIsCheckAPIURL, token)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var honeypotResp struct {
		Token struct {
			Name     string `json:"name"`
			Symbol   string `json:"symbol"`
			Decimals int    `json:"decimals"`
		} `json:"token"`
		HoneypotResult struct {
			IsHoneypot bool `json:"isHoneypot"`
		} `json:"honeypotResult"`
		SimulationResult struct {
			BuyTax  float64 `json:"buyTax"`
			SellTax float64 `json:"sellTax"`
			BuyGas  int     `json:"buyGas"`
			SellGas int     `json:"sellGas"`
		} `json:"simulationResult"`
	}

	if err := json.Unmarshal(body, &honeypotResp); err != nil {
		return nil, err
	}

	result := &HoneypotResult{
		Token:      token,
		Chain:      "bsc",
		IsHoneypot: honeypotResp.HoneypotResult.IsHoneypot,
		BuyTax:     decimal.NewFromFloat(honeypotResp.SimulationResult.BuyTax).Mul(decimal.NewFromInt(100)),
		SellTax:    decimal.NewFromFloat(honeypotResp.SimulationResult.SellTax).Mul(decimal.NewFromInt(100)),
		CanBuy:     !honeypotResp.HoneypotResult.IsHoneypot,
		CanSell:    !honeypotResp.HoneypotResult.IsHoneypot,
		CheckedAt:  time.Now(),
		CheckedBy:  "honeypot.is",
		Confidence: limits.Get().Security.HoneypotIsConfidence,
	}

	// Calculate safety score
	p := limits.Get().Security.Penalties
	score := limits.Get().Security.BaseSafetyScore
	var reasons []string

	if result.IsHoneypot {
		reasons = append(reasons, "Detected as honeypot by honeypot.is")
		score = 0
	} else {
		if result.BuyTax.GreaterThan(c.maxTaxThreshold) {
			reasons = append(reasons, fmt.Sprintf("High buy tax: %s%%", result.BuyTax.StringFixed(1)))
			score -= p.HighBuyTax
		}
		if result.SellTax.GreaterThan(c.maxTaxThreshold) {
			reasons = append(reasons, fmt.Sprintf("High sell tax: %s%%", result.SellTax.StringFixed(1)))
			score -= p.HighSellTax
		}
	}

	result.Reasons = reasons
	result.SafetyScore = score

	return result, nil
}

// checkOnChain performs basic on-chain security check
func (c *Checker) checkOnChain(ctx context.Context, chain, token string) (*HoneypotResult, error) {
	onchain := limits.Get().Security.Onchain
	client, ok := c.evmClients[chain]
	if !ok {
		// SEC-01/When no client is available, flag as low-confidence unsafe
		// rather than returning IsHoneypot=false (fails open). The low safety score will
		// cause IsSafe() to return false, preventing trades on unchecked tokens.
		return &HoneypotResult{
			Token:       token,
			Chain:       chain,
			IsHoneypot:  false,
			SafetyScore: 0, // Below any MinSafetyScore threshold, so IsSafe() returns false
			Reasons:     []string{"No on-chain check available for this chain - cannot verify safety"},
			CanBuy:      false,
			CanSell:     false,
			CheckedAt:   time.Now(),
			CheckedBy:   "fallback",
			Confidence:  onchain.LowConfidence,
		}, nil
	}

	// Get token info (non-critical errors - token may not implement all methods)
	name, nameErr := client.GetTokenName(ctx, token)
	symbol, symbolErr := client.GetTokenSymbol(ctx, token)
	decimals, decimalsErr := client.GetTokenDecimals(ctx, token)

	if nameErr != nil || symbolErr != nil || decimalsErr != nil {
		logger.Debug("Failed to get some token metadata",
			logger.String("token", token),
			logger.String("chain", string(chain)),
		)
	}

	// On-chain metadata check does NOT simulate buy/sell.
	// If we reach here, it means GoPlus and honeypot.is both failed.
	// Without a real buy/sell simulation, we CANNOT confirm the token is safe.
	// Principle: "if we can't verify safety, assume unsafe".
	// Set CanBuy=false, SafetyScore=0 so IsSafe() returns false.
	// The batch honeypot scanner (eth_call simulation) will verify the token
	// asynchronously and update the cache with a real result.
	result := &HoneypotResult{
		Token:       token,
		Chain:       chain,
		IsHoneypot:  false,
		SafetyScore: 0,     // Below any MinSafetyScore threshold → IsSafe() returns false
		CanBuy:      false, // Cannot confirm buy safety without simulation
		CanSell:     false, // Cannot confirm sell safety without simulation
		CheckedAt:   time.Now(),
		CheckedBy:   "onchain_metadata_only",
		Confidence:  onchain.LowConfidence,
	}

	var reasons []string
	reasons = append(reasons, "All security APIs unavailable — metadata-only check, cannot verify buy/sell safety")

	// Basic validation
	if name == "" || symbol == "" {
		reasons = append(reasons, "Missing token name or symbol")
	}

	if decimals == 0 || decimals > uint8(onchain.MaxValidDecimals) {
		reasons = append(reasons, fmt.Sprintf("Unusual decimals: %d", decimals))
	}

	result.Reasons = reasons

	logger.Warn("Security fallback: all APIs failed, marking token as unverified (unsafe)",
		logger.String("chain", chain),
		logger.String("token", token),
		logger.Int("safety_score", result.SafetyScore),
	)

	return result, nil
}

// processBSCBatchResult converts a BSC batch check result into a HoneypotResult with
// enhanced detection flags (proxy, mint, burn, access control).
func (c *Checker) processBSCBatchResult(chain, token string, res *bscBatchCheckResult) *HoneypotResult {
	result := &HoneypotResult{
		Token:            token,
		Chain:            chain,
		IsHoneypot:       res.IsHoneypot,
		CanBuy:           res.CanBuy,
		CanSell:          res.CanSell,
		BuyTax:           decimal.NewFromInt(int64(res.BuyTaxBps)).Div(decimal.NewFromInt(100)),
		SellTax:          decimal.NewFromInt(int64(res.SellTaxBps)).Div(decimal.NewFromInt(100)),
		SafetyScore:      100 - int(res.RiskScore),
		CheckedAt:        time.Now(),
		CheckedBy:        "batch_bsc",
		Confidence:       80,
		HasProxy:         res.IsProxy,
		HasMintFunction:  res.HasMint,
		HasPauseFunction: false, // not separately tracked in BSC result
	}

	var reasons []string
	if res.Reason != "" {
		reasons = append(reasons, res.Reason)
	}
	if res.IsProxy {
		reasons = append(reasons, "Upgradeable proxy detected — logic can be changed by owner")
	}
	if res.HasMint {
		reasons = append(reasons, "Mint function found — inflationary risk")
	}
	if res.HasBurn {
		reasons = append(reasons, "Burn function found")
	}
	if res.HasAccessControl {
		reasons = append(reasons, "AccessControl pattern — role-based restrictions possible")
	}
	result.Reasons = reasons

	return result
}

// CheckTokenFast performs a cache-only security check (no API calls).
// Returns (result, found). If not found in cache/whitelist/blacklist, returns (nil, false).
// Use this in hot paths (detector) to avoid blocking on slow API calls.
func (c *Checker) CheckTokenFast(chain, token string) (*HoneypotResult, bool) {
	token = strings.ToLower(token)

	// Whitelist → instant safe
	if c.isWhitelisted(token) {
		return &HoneypotResult{
			Token:       token,
			Chain:       chain,
			IsHoneypot:  false,
			SafetyScore: limits.Get().Security.BaseSafetyScore,
			CanBuy:      true,
			CanSell:     true,
			CheckedAt:   time.Now(),
			CheckedBy:   "whitelist",
			Confidence:  limits.Get().Security.BaseSafetyScore,
		}, true
	}

	// Blacklist → instant block
	if c.isBlacklisted(token) {
		return &HoneypotResult{
			Token:       token,
			Chain:       chain,
			IsHoneypot:  true,
			SafetyScore: 0,
			Reasons:     []string{"Token is blacklisted"},
			CanBuy:      false,
			CanSell:     false,
			CheckedAt:   time.Now(),
			CheckedBy:   "blacklist",
			Confidence:  100,
		}, true
	}

	// Cache hit → return cached result
	if cached, ok := c.cache.Get(chain, token); ok {
		return cached, true
	}

	// Not in cache/lists → unknown, don't block
	return nil, false
}

// IsSafe returns true if the token passes safety checks
func (c *Checker) IsSafe(result *HoneypotResult) bool {
	if result.IsHoneypot {
		return false
	}

	if result.SafetyScore < c.minSafetyScore {
		return false
	}

	if !result.CanBuy || !result.CanSell {
		return false
	}

	if result.BuyTax.GreaterThan(c.maxTaxThreshold) || result.SellTax.GreaterThan(c.maxTaxThreshold) {
		return false
	}

	return true
}

// isWhitelisted checks if token is whitelisted
func (c *Checker) isWhitelisted(token string) bool {
	c.listsMu.RLock()
	defer c.listsMu.RUnlock()
	return c.whitelistTokens[strings.ToLower(token)]
}

// isBlacklisted checks if token is blacklisted
func (c *Checker) isBlacklisted(token string) bool {
	c.listsMu.RLock()
	defer c.listsMu.RUnlock()
	return c.blacklistTokens[strings.ToLower(token)]
}

// AddToBlacklist adds a token to blacklist
func (c *Checker) AddToBlacklist(token string) {
	c.listsMu.Lock()
	defer c.listsMu.Unlock()
	c.blacklistTokens[strings.ToLower(token)] = true
}

// AddToBlacklistBatch adds multiple tokens to blacklist in a single lock.
// Used by LoadCacheFromDB to avoid per-token lock overhead for thousands of tokens.
func (c *Checker) AddToBlacklistBatch(tokens []string) {
	c.listsMu.Lock()
	defer c.listsMu.Unlock()
	for _, token := range tokens {
		c.blacklistTokens[strings.ToLower(token)] = true
	}
}

// AddToWhitelist adds a token to whitelist
func (c *Checker) AddToWhitelist(token string) {
	c.listsMu.Lock()
	defer c.listsMu.Unlock()
	c.whitelistTokens[strings.ToLower(token)] = true
}

// RemoveFromBlacklist removes a token from blacklist
func (c *Checker) RemoveFromBlacklist(token string) {
	c.listsMu.Lock()
	defer c.listsMu.Unlock()
	delete(c.blacklistTokens, strings.ToLower(token))
}

// SetPoolsDeactivatedHandler sets a callback invoked when honeypot pools are deactivated.
// Used by app to wire scanner.RemoveTargetsByToken and detector.RemovePairsByToken.
func (c *Checker) SetPoolsDeactivatedHandler(fn func(chain, token string)) {
	c.onPoolsDeactivated = fn
}

// ClearCache clears the honeypot cache
func (c *Checker) ClearCache(chain, token string) {
	c.cache.Delete(chain, token)
}

// updateStats safely updates statistics
func (c *Checker) updateStats(updater func(*SecurityStats)) {
	c.statsMu.Lock()
	defer c.statsMu.Unlock()
	updater(&c.stats)
}

// GetStats returns security checker statistics
func (c *Checker) GetStats() SecurityStats {
	c.statsMu.RLock()
	defer c.statsMu.RUnlock()
	return c.stats
}
