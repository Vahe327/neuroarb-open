package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/internal/config"
	"neuroarb/internal/storage/postgres"
	"neuroarb/pkg/logger"
)

// PriorityScanner scans high-priority arbitrage pairs in real-time
type PriorityScanner struct {
	config   *config.Config
	poolRepo *postgres.PoolRepository
	pairRepo *postgres.ArbitragePairRepository

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// Scan interval for priority pairs
	interval   time.Duration
	httpClient *http.Client

	// Callback for found opportunities
	onOpportunity func(opp *Opportunity)
}

// Opportunity represents a detected arbitrage opportunity
type Opportunity struct {
	Chain         string
	Token0Address string
	Token1Address string
	Token0Symbol  string
	Token1Symbol  string
	BuyDEX        string
	SellDEX       string
	BuyPrice      decimal.Decimal
	SellPrice     decimal.Decimal
	SpreadBps     int
	ProfitUSD     decimal.Decimal
	Liquidity     decimal.Decimal
	DetectedAt    time.Time
}

// NewPriorityScanner creates a new priority scanner
func NewPriorityScanner(cfg *config.Config, poolRepo *postgres.PoolRepository, pairRepo *postgres.ArbitragePairRepository) *PriorityScanner {
	ctx, cancel := context.WithCancel(context.Background())

	return &PriorityScanner{
		config:     cfg,
		poolRepo:   poolRepo,
		pairRepo:   pairRepo,
		ctx:        ctx,
		cancel:     cancel,
		interval:   500 * time.Millisecond, // Scan every 500ms
		httpClient: &http.Client{Timeout: 10 * time.Second},
	}
}

// SetOpportunityCallback sets the callback for found opportunities
func (s *PriorityScanner) SetOpportunityCallback(fn func(opp *Opportunity)) {
	s.onOpportunity = fn
}

// Start starts the priority scanner
func (s *PriorityScanner) Start() error {
	logger.Info("Starting Priority Scanner",
		logger.Any("interval", s.interval),
	)

	s.wg.Add(1)
	go s.runLoop()

	return nil
}

// Stop stops the priority scanner
func (s *PriorityScanner) Stop() {
	logger.Info("Stopping Priority Scanner")
	s.cancel()
	s.wg.Wait()
}

// runLoop runs the scanning loop
func (s *PriorityScanner) runLoop() {
	defer s.wg.Done()

	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.scanPriorityPairs()
		}
	}
}

// getEnabledChains returns the list of chains that are enabled in the config.
func (s *PriorityScanner) getEnabledChains() []string {
	chains := []string{}
	if s.config.Chains.TON.Enabled {
		chains = append(chains, "ton")
	}
	if s.config.Chains.BSC.Enabled {
		chains = append(chains, "bsc")
	}
	if s.config.Chains.Arbitrum.Enabled {
		chains = append(chains, "arbitrum")
	}
	return chains
}

// scanPriorityPairs scans high-priority pairs for arbitrage opportunities
// across all enabled chains in parallel.
func (s *PriorityScanner) scanPriorityPairs() {
	chains := s.getEnabledChains()

	var wg sync.WaitGroup
	for _, chain := range chains {
		wg.Add(1)
		go func(ch string) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("Panic in scanChainPairs",
						logger.String("chain", ch),
						logger.Any("panic", r),
					)
				}
			}()
			s.scanChainPairs(ch)
		}(chain)
	}
	wg.Wait()
}

// scanChainPairs scans all priority pairs for a single chain using a semaphore
// to limit concurrency to 20 goroutines.
func (s *PriorityScanner) scanChainPairs(chain string) {
	pairs, err := s.pairRepo.GetArbitragePairsByPriority(s.ctx, chain, 10, 100)
	if err != nil {
		logger.Error("Failed to get priority pairs",
			logger.String("chain", chain),
			logger.Err(err),
		)
		return
	}

	// Process pairs in parallel with semaphore
	sem := make(chan struct{}, 20)
	var wg sync.WaitGroup

	for _, pair := range pairs {
		select {
		case <-s.ctx.Done():
			return
		default:
		}

		sem <- struct{}{}
		wg.Add(1)
		go func(p *postgres.ArbitragePair) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("Panic in scanPair",
						logger.String("chain", chain),
						logger.String("token0", p.Token0Address),
						logger.String("token1", p.Token1Address),
						logger.Any("panic", r),
					)
				}
			}()
			s.scanPair(chain, p)
		}(pair)
	}
	wg.Wait()
}

// scanPair scans a single arbitrage pair
func (s *PriorityScanner) scanPair(chain string, pair *postgres.ArbitragePair) {
	// Get current prices from each DEX
	prices := make(map[string]decimal.Decimal)

	for _, dex := range pair.DEXes {
		price, err := s.getPriceFromDEX(chain, dex, pair.Token0Address, pair.Token1Address)
		if err != nil {
			logger.Debug("Failed to get price",
				logger.String("chain", chain),
				logger.String("dex", dex),
				logger.Err(err),
			)
			continue
		}
		prices[dex] = price
	}

	if len(prices) < 2 {
		return // Need at least 2 prices to compare
	}

	// Find best buy and sell prices
	var minPrice, maxPrice decimal.Decimal
	var minDex, maxDex string

	first := true
	for dex, price := range prices {
		if first {
			minPrice = price
			maxPrice = price
			minDex = dex
			maxDex = dex
			first = false
			continue
		}

		if price.LessThan(minPrice) {
			minPrice = price
			minDex = dex
		}
		if price.GreaterThan(maxPrice) {
			maxPrice = price
			maxDex = dex
		}
	}

	// Calculate spread
	if minPrice.IsZero() {
		return
	}

	spread := maxPrice.Sub(minPrice).Div(minPrice).Mul(decimal.NewFromInt(10000))
	spreadBps := int(spread.IntPart())

	// Check if spread exceeds threshold
	minSpreadBps := int(s.config.Trading.MinSpreadBps)
	if spreadBps < minSpreadBps {
		return
	}

	// Calculate estimated profit
	// Assume we trade with minLiquidity amount
	tradeAmount := s.config.Trading.MaxPositionUSD
	profitUSD := decimal.NewFromFloat(tradeAmount).Mul(spread).Div(decimal.NewFromInt(10000))

	// Subtract fees (assume 0.3% each way = 60 bps total)
	feesBps := decimal.NewFromInt(60)
	feesUSD := decimal.NewFromFloat(tradeAmount).Mul(feesBps).Div(decimal.NewFromInt(10000))
	profitUSD = profitUSD.Sub(feesUSD)

	if profitUSD.LessThan(decimal.NewFromFloat(s.config.Trading.MinProfitUSD)) {
		return
	}

	// Found opportunity!
	opp := &Opportunity{
		Chain:         chain,
		Token0Address: pair.Token0Address,
		Token1Address: pair.Token1Address,
		Token0Symbol:  pair.Token0Symbol,
		Token1Symbol:  pair.Token1Symbol,
		BuyDEX:        minDex,
		SellDEX:       maxDex,
		BuyPrice:      minPrice,
		SellPrice:     maxPrice,
		SpreadBps:     spreadBps,
		ProfitUSD:     profitUSD,
		DetectedAt:    time.Now(),
	}

	logger.Info("Arbitrage opportunity detected",
		logger.String("chain", chain),
		logger.String("pair", pair.Token0Symbol+"/"+pair.Token1Symbol),
		logger.String("buy_dex", minDex),
		logger.String("sell_dex", maxDex),
		logger.Int("spread_bps", spreadBps),
		logger.String("profit_usd", profitUSD.String()),
	)

	// Record opportunity in database
	s.pairRepo.RecordOpportunity(s.ctx, pair.ID, spreadBps, profitUSD)

	// Callback if set
	if s.onOpportunity != nil {
		s.onOpportunity(opp)
	}
}

// getPriceFromDEX gets the current price from a specific DEX
func (s *PriorityScanner) getPriceFromDEX(chain, dex, token0, token1 string) (decimal.Decimal, error) {
	switch chain {
	case "ton":
		return s.getTONPrice(dex, token0, token1)
	case "bsc", "arbitrum":
		return s.getEVMPrice(chain, dex, token0, token1)
	default:
		return decimal.Zero, fmt.Errorf("unsupported chain: %s", chain)
	}
}

// getTONPrice gets price from TON DEX
func (s *PriorityScanner) getTONPrice(dex, token0, token1 string) (decimal.Decimal, error) {
	switch dex {
	case "dedust":
		return s.getDedustPrice(token0, token1)
	case "stonfi":
		return s.getStonfiPrice(token0, token1)
	default:
		return decimal.Zero, fmt.Errorf("unsupported TON dex: %s", dex)
	}
}

func (s *PriorityScanner) getDedustPrice(token0, token1 string) (decimal.Decimal, error) {
	// Build pool address from tokens (simplified - real implementation would query the factory)
	url := fmt.Sprintf("https://api.dedust.io/v2/pools/%s_%s", token0, token1)

	resp, err := s.httpClient.Get(url)
	if err != nil {
		return decimal.Zero, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		// Try reverse order
		url = fmt.Sprintf("https://api.dedust.io/v2/pools/%s_%s", token1, token0)
		resp2, err := s.httpClient.Get(url)
		if err != nil {
			return decimal.Zero, err
		}
		defer resp2.Body.Close()
		resp = resp2
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return decimal.Zero, err
	}

	var pool struct {
		Reserves []string `json:"reserves"`
	}
	if err := json.Unmarshal(body, &pool); err != nil {
		return decimal.Zero, err
	}

	if len(pool.Reserves) != 2 {
		return decimal.Zero, fmt.Errorf("invalid reserves")
	}

	reserve0, err := decimal.NewFromString(pool.Reserves[0])
	if err != nil {
		return decimal.Zero, fmt.Errorf("parse dedust reserve0 %q: %w", pool.Reserves[0], err)
	}
	reserve1, err := decimal.NewFromString(pool.Reserves[1])
	if err != nil {
		return decimal.Zero, fmt.Errorf("parse dedust reserve1 %q: %w", pool.Reserves[1], err)
	}

	if reserve0.IsZero() {
		return decimal.Zero, fmt.Errorf("zero reserve")
	}

	price := reserve1.Div(reserve0)
	return price, nil
}

func (s *PriorityScanner) getStonfiPrice(token0, token1 string) (decimal.Decimal, error) {
	// Query specific pool from STON.fi
	url := fmt.Sprintf("https://api.ston.fi/v1/pools/%s/%s", token0, token1)

	resp, err := s.httpClient.Get(url)
	if err != nil {
		return decimal.Zero, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return decimal.Zero, err
	}

	var pool struct {
		Reserve0 string `json:"reserve0"`
		Reserve1 string `json:"reserve1"`
	}
	if err := json.Unmarshal(body, &pool); err != nil {
		return decimal.Zero, err
	}

	reserve0, err := decimal.NewFromString(pool.Reserve0)
	if err != nil {
		return decimal.Zero, fmt.Errorf("parse stonfi reserve0 %q: %w", pool.Reserve0, err)
	}
	reserve1, err := decimal.NewFromString(pool.Reserve1)
	if err != nil {
		return decimal.Zero, fmt.Errorf("parse stonfi reserve1 %q: %w", pool.Reserve1, err)
	}

	if reserve0.IsZero() {
		return decimal.Zero, fmt.Errorf("zero reserve")
	}

	price := reserve1.Div(reserve0)
	return price, nil
}

// getEVMPrice gets price from EVM DEX (BSC, Arbitrum) via RPC
func (s *PriorityScanner) getEVMPrice(chain, dex, token0, token1 string) (decimal.Decimal, error) {
	// Get pool from database (has reserves from last discovery)
	pool, err := s.poolRepo.GetPoolByTokens(s.ctx, chain, dex, token0, token1)
	if err != nil {
		return decimal.Zero, fmt.Errorf("get pool from db: %w", err)
	}

	if pool == nil {
		return decimal.Zero, fmt.Errorf("pool not found: %s/%s on %s/%s", token0, token1, chain, dex)
	}

	// For real-time prices, fetch fresh reserves via RPC
	reserves, err := s.fetchReservesViaRPC(chain, pool.PoolAddress)
	if err != nil {
		// Fallback to cached reserves from database
		logger.Debug("Using cached reserves",
			logger.String("pool", pool.PoolAddress),
			logger.Err(err),
		)
		if pool.Reserve0.IsZero() {
			return decimal.Zero, fmt.Errorf("zero cached reserve")
		}
		return pool.Reserve1.Div(pool.Reserve0), nil
	}

	if reserves.Reserve0.IsZero() {
		return decimal.Zero, fmt.Errorf("zero reserve from RPC")
	}

	return reserves.Reserve1.Div(reserves.Reserve0), nil
}

// PoolReserves represents pool reserves
type PoolReserves struct {
	Reserve0 decimal.Decimal
	Reserve1 decimal.Decimal
}

// fetchReservesViaRPC fetches current reserves from on-chain via JSON-RPC
func (s *PriorityScanner) fetchReservesViaRPC(chain, poolAddress string) (*PoolReserves, error) {
	// Get RPC endpoint from config
	var rpcURL string
	switch chain {
	case "bsc":
		rpcURL = s.config.Chains.BSC.RPC.Primary
	case "arbitrum":
		rpcURL = s.config.Chains.Arbitrum.RPC.Primary
	default:
		return nil, fmt.Errorf("unsupported chain: %s", chain)
	}

	// Uniswap V2 getReserves() selector: 0x0902f1ac
	// Returns: (uint112 reserve0, uint112 reserve1, uint32 blockTimestampLast)
	callData := "0x0902f1ac"

	reqBody := map[string]interface{}{
		"jsonrpc": "2.0",
		"method":  "eth_call",
		"params": []interface{}{
			map[string]string{
				"to":   poolAddress,
				"data": callData,
			},
			"latest",
		},
		"id": 1,
	}

	jsonBody, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(s.ctx, "POST", rpcURL, strings.NewReader(string(jsonBody)))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("execute request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	var rpcResp struct {
		Result string `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &rpcResp); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}

	if rpcResp.Error != nil {
		return nil, fmt.Errorf("RPC error: %s", rpcResp.Error.Message)
	}

	// Parse result (64 bytes for reserves + 8 bytes for timestamp = 72 hex chars + 0x prefix)
	result := rpcResp.Result
	if len(result) < 130 { // 0x + 64 + 64 = 130 minimum
		return nil, fmt.Errorf("invalid result length: %d", len(result))
	}

	// Remove 0x prefix
	result = result[2:]

	// Parse reserve0 (first 32 bytes / 64 hex chars, but actually uint112 = 14 bytes)
	reserve0Hex := result[0:64]
	reserve1Hex := result[64:128]

	reserve0, err := parseHexToBigInt(reserve0Hex)
	if err != nil {
		return nil, fmt.Errorf("parse reserve0: %w", err)
	}

	reserve1, err := parseHexToBigInt(reserve1Hex)
	if err != nil {
		return nil, fmt.Errorf("parse reserve1: %w", err)
	}

	return &PoolReserves{
		Reserve0: decimal.NewFromBigInt(reserve0, 0),
		Reserve1: decimal.NewFromBigInt(reserve1, 0),
	}, nil
}

// parseHexToBigInt parses a hex string to big.Int
func parseHexToBigInt(hex string) (*big.Int, error) {
	// Remove leading zeros for parsing
	hex = strings.TrimLeft(hex, "0")
	if hex == "" {
		return big.NewInt(0), nil
	}

	n := new(big.Int)
	_, ok := n.SetString(hex, 16)
	if !ok {
		return nil, fmt.Errorf("invalid hex: %s", hex)
	}
	return n, nil
}
