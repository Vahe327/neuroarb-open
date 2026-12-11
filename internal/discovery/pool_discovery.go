package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"
	"golang.org/x/time/rate"

	"neuroarb/internal/config"
	"neuroarb/internal/storage/postgres"
	"neuroarb/pkg/logger"
)

// maxResponseBodySize limits HTTP response body reads to 50 MB (STON.fi returns ~30MB for 38K+ pools)
const maxResponseBodySize = 50 * 1024 * 1024

// TON address normalization constants — same as scanner package
const (
	tonNativeAddrDiscovery  = "EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c"
	stonfiPTONAddrDiscovery = "EQCM3B12QK1e4yZSf8GtBRT0aLMNyEsBc_DhVfRRtOEffLez"
)

// normalizeTONAddr replaces STON.fi pTON with canonical native TON address for cross-DEX matching.
func normalizeTONAddr(addr string) string {
	if addr == stonfiPTONAddrDiscovery {
		return tonNativeAddrDiscovery
	}
	return addr
}

// PoolDiscoveryWorker discovers and stores pools from all DEXes
type PoolDiscoveryWorker struct {
	config     *config.Config
	poolRepo   *postgres.PoolRepository
	poolWriter *postgres.PoolWriter
	pairRepo   *postgres.ArbitragePairRepository

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// Discovery interval
	interval   time.Duration
	httpClient *http.Client

	// Rate limiter for subgraph/API HTTP calls
	apiLimiter *rate.Limiter
}

// SetPoolWriter sets the serialized pool writer to avoid DB deadlocks.
func (w *PoolDiscoveryWorker) SetPoolWriter(writer *postgres.PoolWriter) {
	w.poolWriter = writer
}

// savePools saves pools through PoolWriter (serialized) or direct repo (fallback).
func (w *PoolDiscoveryWorker) savePools(pools []*postgres.Pool, source string) error {
	if w.poolWriter != nil {
		w.poolWriter.WriteAsync(pools, "discovery_"+source)
		return nil
	}
	return w.poolRepo.UpsertPoolsBatch(w.ctx, pools)
}

// NewPoolDiscoveryWorker creates a new pool discovery worker
func NewPoolDiscoveryWorker(cfg *config.Config, poolRepo *postgres.PoolRepository, pairRepo *postgres.ArbitragePairRepository) *PoolDiscoveryWorker {
	ctx, cancel := context.WithCancel(context.Background())

	return &PoolDiscoveryWorker{
		config:     cfg,
		poolRepo:   poolRepo,
		pairRepo:   pairRepo,
		ctx:        ctx,
		cancel:     cancel,
		interval:   5 * time.Minute, // Discover pools every 5 minutes
		httpClient: &http.Client{Timeout: 180 * time.Second},
		apiLimiter: rate.NewLimiter(rate.Limit(3), 1), // 3 req/sec for subgraph calls
	}
}

// Start starts the pool discovery worker
func (w *PoolDiscoveryWorker) Start() error {
	logger.Info("Starting Pool Discovery Worker",
		logger.Any("interval", w.interval),
	)

	// Run initial discovery
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		w.runDiscovery()
	}()

	// Start periodic discovery
	w.wg.Add(1)
	go w.runLoop()

	return nil
}

// Stop stops the pool discovery worker
func (w *PoolDiscoveryWorker) Stop() {
	logger.Info("Stopping Pool Discovery Worker")
	w.cancel()
	w.wg.Wait()
}

// runLoop runs the discovery loop
func (w *PoolDiscoveryWorker) runLoop() {
	defer w.wg.Done()

	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()

	for {
		select {
		case <-w.ctx.Done():
			return
		case <-ticker.C:
			w.runDiscovery()
		}
	}
}

// runDiscovery runs a full discovery cycle
func (w *PoolDiscoveryWorker) runDiscovery() {
	logger.Info("Running pool discovery cycle")
	start := time.Now()

	// Discover pools from all chains in parallel
	var wg sync.WaitGroup

	if w.config.Chains.TON.Enabled {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.discoverTONPools()
		}()
	}

	if w.config.Chains.BSC.Enabled {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.discoverBSCPools()
		}()
	}

	if w.config.Chains.Arbitrum.Enabled {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.discoverArbitrumPools()
		}()
	}

	wg.Wait()

	// After discovering pools, find arbitrage pairs for ALL enabled chains in parallel
	var pairWg sync.WaitGroup
	for _, chain := range []string{"ton", "bsc", "arbitrum", "avalanche", "base"} {
		pairWg.Add(1)
		go func(ch string) {
			defer pairWg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("Panic in findArbitragePairs",
						logger.String("chain", ch),
						logger.Any("panic", r),
					)
				}
			}()
			w.findArbitragePairs(ch)
		}(chain)
	}
	pairWg.Wait()

	logger.Info("Pool discovery cycle completed",
		logger.Any("duration", time.Since(start)),
	)
}

// TON Pool Discovery

type dedustPoolResponse struct {
	Address string `json:"address"`
	Assets  []struct {
		Type     string `json:"type"`
		Address  string `json:"address,omitempty"`
		Metadata *struct {
			Symbol   string `json:"symbol"`
			Decimals int    `json:"decimals"`
		} `json:"metadata,omitempty"`
	} `json:"assets"`
	Reserves []string `json:"reserves"`
	Stats    *struct {
		Volume24H string `json:"volume_24h"`
		Fees24H   string `json:"fees_24h"`
	} `json:"stats,omitempty"`
}

type stonfiPoolResponse struct {
	PoolAddress   string `json:"pool_address"`
	Token0Address string `json:"token0_address"`
	Token1Address string `json:"token1_address"`
	Token0Symbol  string `json:"token0_symbol,omitempty"`
	Token1Symbol  string `json:"token1_symbol,omitempty"`
	Reserve0      string `json:"reserve0"`
	Reserve1      string `json:"reserve1"`
	LpFee         string `json:"lp_fee"`
}

func (w *PoolDiscoveryWorker) discoverTONPools() {
	logger.Info("Discovering TON pools")

	// Discover DeDust pools
	dedustPools, err := w.fetchDedustPools()
	if err != nil {
		logger.Error("Failed to fetch DeDust pools", logger.Err(err))
	} else {
		if err := w.savePools(dedustPools, "dedust"); err != nil {
			logger.Error("Failed to save DeDust pools", logger.Err(err))
		} else {
			logger.Info("Saved DeDust pools", logger.Int("count", len(dedustPools)))
		}
	}

	// Discover STON.fi pools
	stonfipools, err := w.fetchStonfiPools()
	if err != nil {
		logger.Error("Failed to fetch STON.fi pools", logger.Err(err))
	} else {
		if err := w.savePools(stonfipools, "stonfi"); err != nil {
			logger.Error("Failed to save STON.fi pools", logger.Err(err))
		} else {
			logger.Info("Saved STON.fi pools", logger.Int("count", len(stonfipools)))
		}
	}
}

func (w *PoolDiscoveryWorker) fetchDedustPools() ([]*postgres.Pool, error) {
	// Rate limit API calls
	if err := w.apiLimiter.Wait(w.ctx); err != nil {
		return nil, fmt.Errorf("rate limiter wait for dedust: %w", err)
	}

	resp, err := w.httpClient.Get("https://api.dedust.io/v2/pools")
	if err != nil {
		return nil, fmt.Errorf("fetch dedust pools: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodySize))
	if err != nil {
		return nil, fmt.Errorf("read dedust response: %w", err)
	}

	var rawPools []dedustPoolResponse
	if err := json.Unmarshal(body, &rawPools); err != nil {
		return nil, fmt.Errorf("unmarshal dedust pools: %w", err)
	}

	var pools []*postgres.Pool
	for _, rp := range rawPools {
		if len(rp.Assets) != 2 || len(rp.Reserves) != 2 {
			continue
		}

		// Get token addresses
		var token0Addr, token1Addr string
		var token0Symbol, token1Symbol string
		var token0Decimals, token1Decimals int = 9, 9

		for i, asset := range rp.Assets {
			addr := asset.Address
			if asset.Type == "native" {
				addr = tonNativeAddrDiscovery // Canonical native TON address
			}
			symbol := ""
			decimals := 9
			if asset.Metadata != nil {
				symbol = asset.Metadata.Symbol
				decimals = asset.Metadata.Decimals
			}

			if i == 0 {
				token0Addr = addr
				token0Symbol = symbol
				token0Decimals = decimals
			} else {
				token1Addr = addr
				token1Symbol = symbol
				token1Decimals = decimals
			}
		}

		reserve0, err := decimal.NewFromString(rp.Reserves[0])
		if err != nil {
			logger.Warn("Failed to parse dedust reserve0",
				logger.String("pool", rp.Address),
				logger.String("value", rp.Reserves[0]),
				logger.Err(err),
			)
			continue
		}
		reserve1, err := decimal.NewFromString(rp.Reserves[1])
		if err != nil {
			logger.Warn("Failed to parse dedust reserve1",
				logger.String("pool", rp.Address),
				logger.String("value", rp.Reserves[1]),
				logger.Err(err),
			)
			continue
		}

		pools = append(pools, &postgres.Pool{
			Chain:          "ton",
			DEX:            "dedust",
			PoolAddress:    rp.Address,
			Token0Address:  token0Addr,
			Token1Address:  token1Addr,
			Token0Symbol:   token0Symbol,
			Token1Symbol:   token1Symbol,
			Token0Decimals: token0Decimals,
			Token1Decimals: token1Decimals,
			Reserve0:       reserve0,
			Reserve1:       reserve1,
			FeeBps:         30, // 0.3% default
			IsActive:       true,
		})
	}

	return pools, nil
}

func (w *PoolDiscoveryWorker) fetchStonfiPools() ([]*postgres.Pool, error) {
	// Rate limit API calls
	if err := w.apiLimiter.Wait(w.ctx); err != nil {
		return nil, fmt.Errorf("rate limiter wait for stonfi: %w", err)
	}

	resp, err := w.httpClient.Get("https://api.ston.fi/v1/pools")
	if err != nil {
		return nil, fmt.Errorf("fetch stonfi pools: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodySize))
	if err != nil {
		return nil, fmt.Errorf("read stonfi response: %w", err)
	}

	var result struct {
		Pools []stonfiPoolResponse `json:"pool_list"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("unmarshal stonfi pools: %w", err)
	}

	var pools []*postgres.Pool
	for _, rp := range result.Pools {
		reserve0, err := decimal.NewFromString(rp.Reserve0)
		if err != nil {
			logger.Warn("Failed to parse stonfi reserve0",
				logger.String("pool", rp.PoolAddress),
				logger.String("value", rp.Reserve0),
				logger.Err(err),
			)
			continue
		}
		reserve1, err := decimal.NewFromString(rp.Reserve1)
		if err != nil {
			logger.Warn("Failed to parse stonfi reserve1",
				logger.String("pool", rp.PoolAddress),
				logger.String("value", rp.Reserve1),
				logger.Err(err),
			)
			continue
		}
		lpFee, err := decimal.NewFromString(rp.LpFee)
		if err != nil {
			logger.Warn("Failed to parse stonfi lp_fee",
				logger.String("pool", rp.PoolAddress),
				logger.String("value", rp.LpFee),
				logger.Err(err),
			)
			lpFee = decimal.NewFromFloat(0.3) // Default 0.3%
		}
		feeBps := lpFee.Mul(decimal.NewFromInt(100)).IntPart() // Convert to basis points

		pools = append(pools, &postgres.Pool{
			Chain:          "ton",
			DEX:            "stonfi",
			PoolAddress:    rp.PoolAddress,
			Token0Address:  normalizeTONAddr(rp.Token0Address),
			Token1Address:  normalizeTONAddr(rp.Token1Address),
			Token0Symbol:   rp.Token0Symbol,
			Token1Symbol:   rp.Token1Symbol,
			Token0Decimals: 9, // TON default
			Token1Decimals: 9,
			Reserve0:       reserve0,
			Reserve1:       reserve1,
			FeeBps:         int(feeBps),
			IsActive:       true,
		})
	}

	return pools, nil
}

// BSC Pool Discovery (Subgraph)

// GraphQL response structures for BSC DEXes
type subgraphPairResponse struct {
	Data struct {
		Pairs []struct {
			ID         string        `json:"id"`
			Token0     subgraphToken `json:"token0"`
			Token1     subgraphToken `json:"token1"`
			Reserve0   string        `json:"reserve0"`
			Reserve1   string        `json:"reserve1"`
			ReserveUSD string        `json:"reserveUSD"`
		} `json:"pairs"`
	} `json:"data"`
}

type subgraphToken struct {
	ID       string `json:"id"`
	Symbol   string `json:"symbol"`
	Decimals string `json:"decimals"`
}

// BSC Subgraph endpoints
var bscSubgraphs = map[string]string{
	"pancakeswap": "https://api.thegraph.com/subgraphs/name/pancakeswap/exchange-v2",
	"biswap":      "https://api.thegraph.com/subgraphs/name/biswap-dex/biswap",
	"apeswap":     "https://api.thegraph.com/subgraphs/name/apeswap-finance/bsc-dex",
	"babyswap":    "https://api.thegraph.com/subgraphs/name/babyswap/exchange",
}

func (w *PoolDiscoveryWorker) discoverBSCPools() {
	logger.Info("Discovering BSC pools via subgraphs")

	for dex, endpoint := range bscSubgraphs {
		pools, err := w.fetchSubgraphPools("bsc", dex, endpoint)
		if err != nil {
			logger.Error("Failed to fetch BSC pools from subgraph",
				logger.String("dex", dex),
				logger.Err(err),
			)
			continue
		}

		if len(pools) > 0 {
			if err := w.savePools(pools, "bsc_"+dex); err != nil {
				logger.Error("Failed to save BSC pools",
					logger.String("dex", dex),
					logger.Err(err),
				)
			} else {
				logger.Info("Saved BSC pools",
					logger.String("dex", dex),
					logger.Int("count", len(pools)),
				)
			}
		}
	}
}

// fetchSubgraphPools fetches pools from a subgraph endpoint
func (w *PoolDiscoveryWorker) fetchSubgraphPools(chain, dex, endpoint string) ([]*postgres.Pool, error) {
	// Rate limit subgraph API calls
	if err := w.apiLimiter.Wait(w.ctx); err != nil {
		return nil, fmt.Errorf("rate limiter wait for subgraph %s: %w", dex, err)
	}

	// GraphQL query to get top pools by liquidity
	query := `{
		pairs(first: 1000, orderBy: reserveUSD, orderDirection: desc, where: {reserveUSD_gt: "10000"}) {
			id
			token0 {
				id
				symbol
				decimals
			}
			token1 {
				id
				symbol
				decimals
			}
			reserve0
			reserve1
			reserveUSD
		}
	}`

	reqBody, err := json.Marshal(map[string]string{"query": query})
	if err != nil {
		return nil, fmt.Errorf("marshal query: %w", err)
	}

	req, err := http.NewRequestWithContext(w.ctx, "POST", endpoint, strings.NewReader(string(reqBody)))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := w.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("execute request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodySize))
		return nil, fmt.Errorf("subgraph returned %d: %s", resp.StatusCode, string(body))
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodySize))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	var result subgraphPairResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}

	var pools []*postgres.Pool
	minLiquidity := decimal.NewFromFloat(w.config.Trading.MinLiquidityUSD)

	for _, pair := range result.Data.Pairs {
		reserve0, err := decimal.NewFromString(pair.Reserve0)
		if err != nil {
			logger.Debug("Failed to parse subgraph reserve0",
				logger.String("pair", pair.ID),
				logger.Err(err),
			)
			continue
		}
		reserve1, err := decimal.NewFromString(pair.Reserve1)
		if err != nil {
			logger.Debug("Failed to parse subgraph reserve1",
				logger.String("pair", pair.ID),
				logger.Err(err),
			)
			continue
		}
		reserveUSD, err := decimal.NewFromString(pair.ReserveUSD)
		if err != nil {
			logger.Debug("Failed to parse subgraph reserveUSD",
				logger.String("pair", pair.ID),
				logger.Err(err),
			)
			continue
		}

		// Filter by minimum liquidity
		if reserveUSD.LessThan(minLiquidity) {
			continue
		}

		token0Decimals := 18
		token1Decimals := 18
		if d, err := decimal.NewFromString(pair.Token0.Decimals); err == nil {
			token0Decimals = int(d.IntPart())
		}
		if d, err := decimal.NewFromString(pair.Token1.Decimals); err == nil {
			token1Decimals = int(d.IntPart())
		}

		// Default fee for V2 AMM is 0.25-0.3%
		feeBps := 25
		if dex == "pancakeswap" {
			feeBps = 25 // 0.25%
		} else if dex == "biswap" {
			feeBps = 10 // 0.1% (BiSwap's advantage)
		}

		pools = append(pools, &postgres.Pool{
			Chain:          chain,
			DEX:            dex,
			PoolAddress:    pair.ID,
			Token0Address:  strings.ToLower(pair.Token0.ID),
			Token1Address:  strings.ToLower(pair.Token1.ID),
			Token0Symbol:   pair.Token0.Symbol,
			Token1Symbol:   pair.Token1.Symbol,
			Token0Decimals: token0Decimals,
			Token1Decimals: token1Decimals,
			Reserve0:       reserve0,
			Reserve1:       reserve1,
			FeeBps:         feeBps,
			IsActive:       true,
		})
	}

	return pools, nil
}

// Arbitrum Pool Discovery (Subgraph)

// Arbitrum Subgraph endpoints
var arbitrumSubgraphs = map[string]string{
	"uniswap":   "https://api.thegraph.com/subgraphs/name/ianlapham/uniswap-arbitrum-one",
	"sushiswap": "https://api.thegraph.com/subgraphs/name/sushiswap/exchange-arbitrum-backup",
	"camelot":   "https://api.thegraph.com/subgraphs/name/camelotlabs/camelot-amm",
}

// Uniswap V3 has different structure
type uniswapV3PoolResponse struct {
	Data struct {
		Pools []struct {
			ID                     string        `json:"id"`
			Token0                 subgraphToken `json:"token0"`
			Token1                 subgraphToken `json:"token1"`
			TotalValueLockedUSD    string        `json:"totalValueLockedUSD"`
			TotalValueLockedToken0 string        `json:"totalValueLockedToken0"`
			TotalValueLockedToken1 string        `json:"totalValueLockedToken1"`
			FeeTier                string        `json:"feeTier"`
		} `json:"pools"`
	} `json:"data"`
}

func (w *PoolDiscoveryWorker) discoverArbitrumPools() {
	logger.Info("Discovering Arbitrum pools via subgraphs")

	// Discover Uniswap V3 pools (different structure)
	uniPools, err := w.fetchUniswapV3Pools("arbitrum", "uniswap", arbitrumSubgraphs["uniswap"])
	if err != nil {
		logger.Error("Failed to fetch Uniswap V3 Arbitrum pools", logger.Err(err))
	} else if len(uniPools) > 0 {
		if err := w.savePools(uniPools, "uniswap_v3_arb"); err != nil {
			logger.Error("Failed to save Uniswap V3 pools", logger.Err(err))
		} else {
			logger.Info("Saved Uniswap V3 Arbitrum pools", logger.Int("count", len(uniPools)))
		}
	}

	// Discover V2-style DEXes
	for dex, endpoint := range arbitrumSubgraphs {
		if dex == "uniswap" {
			continue // Already processed above
		}

		pools, err := w.fetchSubgraphPools("arbitrum", dex, endpoint)
		if err != nil {
			logger.Error("Failed to fetch Arbitrum pools from subgraph",
				logger.String("dex", dex),
				logger.Err(err),
			)
			continue
		}

		if len(pools) > 0 {
			if err := w.savePools(pools, "arb_"+dex); err != nil {
				logger.Error("Failed to save Arbitrum pools",
					logger.String("dex", dex),
					logger.Err(err),
				)
			} else {
				logger.Info("Saved Arbitrum pools",
					logger.String("dex", dex),
					logger.Int("count", len(pools)),
				)
			}
		}
	}
}

// fetchUniswapV3Pools fetches pools from Uniswap V3 subgraph
func (w *PoolDiscoveryWorker) fetchUniswapV3Pools(chain, dex, endpoint string) ([]*postgres.Pool, error) {
	// Rate limit subgraph API calls
	if err := w.apiLimiter.Wait(w.ctx); err != nil {
		return nil, fmt.Errorf("rate limiter wait for uniswap v3 subgraph: %w", err)
	}

	query := `{
		pools(first: 1000, orderBy: totalValueLockedUSD, orderDirection: desc, where: {totalValueLockedUSD_gt: "10000"}) {
			id
			token0 {
				id
				symbol
				decimals
			}
			token1 {
				id
				symbol
				decimals
			}
			totalValueLockedUSD
			totalValueLockedToken0
			totalValueLockedToken1
			feeTier
		}
	}`

	reqBody, err := json.Marshal(map[string]string{"query": query})
	if err != nil {
		return nil, fmt.Errorf("marshal query: %w", err)
	}

	req, err := http.NewRequestWithContext(w.ctx, "POST", endpoint, strings.NewReader(string(reqBody)))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := w.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("execute request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodySize))
		return nil, fmt.Errorf("subgraph returned %d: %s", resp.StatusCode, string(body))
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodySize))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	var result uniswapV3PoolResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}

	var pools []*postgres.Pool
	minLiquidity := decimal.NewFromFloat(w.config.Trading.MinLiquidityUSD)

	for _, pool := range result.Data.Pools {
		tvlUSD, err := decimal.NewFromString(pool.TotalValueLockedUSD)
		if err != nil {
			logger.Debug("Failed to parse uniV3 TVL",
				logger.String("pool", pool.ID),
				logger.Err(err),
			)
			continue
		}
		reserve0, err := decimal.NewFromString(pool.TotalValueLockedToken0)
		if err != nil {
			logger.Debug("Failed to parse uniV3 token0 TVL",
				logger.String("pool", pool.ID),
				logger.Err(err),
			)
			continue
		}
		reserve1, err := decimal.NewFromString(pool.TotalValueLockedToken1)
		if err != nil {
			logger.Debug("Failed to parse uniV3 token1 TVL",
				logger.String("pool", pool.ID),
				logger.Err(err),
			)
			continue
		}

		if tvlUSD.LessThan(minLiquidity) {
			continue
		}

		token0Decimals := 18
		token1Decimals := 18
		if d, err := decimal.NewFromString(pool.Token0.Decimals); err == nil {
			token0Decimals = int(d.IntPart())
		}
		if d, err := decimal.NewFromString(pool.Token1.Decimals); err == nil {
			token1Decimals = int(d.IntPart())
		}

		// Uniswap V3 fee tiers: 100 (0.01%), 500 (0.05%), 3000 (0.3%), 10000 (1%)
		feeTier, err := decimal.NewFromString(pool.FeeTier)
		if err != nil {
			logger.Debug("Failed to parse uniV3 feeTier, defaulting to 30 bps",
				logger.String("pool", pool.ID),
				logger.Err(err),
			)
			feeTier = decimal.NewFromInt(3000) // Default 0.3%
		}
		feeBps := int(feeTier.Div(decimal.NewFromInt(100)).IntPart())

		pools = append(pools, &postgres.Pool{
			Chain:          chain,
			DEX:            dex,
			PoolAddress:    pool.ID,
			Token0Address:  strings.ToLower(pool.Token0.ID),
			Token1Address:  strings.ToLower(pool.Token1.ID),
			Token0Symbol:   pool.Token0.Symbol,
			Token1Symbol:   pool.Token1.Symbol,
			Token0Decimals: token0Decimals,
			Token1Decimals: token1Decimals,
			Reserve0:       reserve0,
			Reserve1:       reserve1,
			FeeBps:         feeBps,
			IsActive:       true,
		})
	}

	return pools, nil
}

// Arbitrage Pair Matching

// findArbitragePairs finds pairs that exist on multiple DEXes
func (w *PoolDiscoveryWorker) findArbitragePairs(chain string) {
	logger.Info("Finding arbitrage pairs", logger.String("chain", chain))

	pools, err := w.poolRepo.GetPoolsByChain(w.ctx, chain)
	if err != nil {
		logger.Error("Failed to get pools for arbitrage matching",
			logger.String("chain", chain),
			logger.Err(err),
		)
		return
	}

	// Map: normalized_pair_key -> DEXes
	pairToDexes := make(map[string]map[string]bool) // key -> dex -> true
	pairToSymbols := make(map[string][2]string)     // key -> [symbol0, symbol1]

	for _, pool := range pools {
		// Normalize pair (sort addresses alphabetically)
		t0, t1 := normalizePair(pool.Token0Address, pool.Token1Address)
		key := t0 + "_" + t1

		if pairToDexes[key] == nil {
			pairToDexes[key] = make(map[string]bool)
		}
		pairToDexes[key][pool.DEX] = true

		// Store symbols
		if _, exists := pairToSymbols[key]; !exists {
			if t0 == pool.Token0Address {
				pairToSymbols[key] = [2]string{pool.Token0Symbol, pool.Token1Symbol}
			} else {
				pairToSymbols[key] = [2]string{pool.Token1Symbol, pool.Token0Symbol}
			}
		}
	}

	// Find pairs with 2+ DEXes
	var arbitragePairs []*postgres.ArbitragePair
	for key, dexes := range pairToDexes {
		if len(dexes) >= 2 {
			tokens := strings.Split(key, "_")
			symbols := pairToSymbols[key]

			dexList := make([]string, 0, len(dexes))
			for dex := range dexes {
				dexList = append(dexList, dex)
			}
			sort.Strings(dexList)

			arbitragePairs = append(arbitragePairs, &postgres.ArbitragePair{
				Chain:         chain,
				Token0Address: tokens[0],
				Token1Address: tokens[1],
				Token0Symbol:  symbols[0],
				Token1Symbol:  symbols[1],
				DEXes:         dexList,
				DEXCount:      len(dexList),
				Priority:      100, // Default priority
				IsActive:      true,
			})
		}
	}

	// Save arbitrage pairs in parallel with semaphore (max 10 concurrent)
	sem := make(chan struct{}, 10)
	var saveWg sync.WaitGroup
	for _, pair := range arbitragePairs {
		sem <- struct{}{}
		saveWg.Add(1)
		go func(p *postgres.ArbitragePair) {
			defer saveWg.Done()
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("Panic in UpsertArbitragePair",
						logger.String("token0", p.Token0Address),
						logger.String("token1", p.Token1Address),
						logger.Any("panic", r),
					)
				}
			}()
			if err := w.pairRepo.UpsertArbitragePair(w.ctx, p); err != nil {
				logger.Error("Failed to save arbitrage pair",
					logger.String("token0", p.Token0Address),
					logger.String("token1", p.Token1Address),
					logger.Err(err),
				)
			}
		}(pair)
	}
	saveWg.Wait()

	logger.Info("Found arbitrage pairs",
		logger.String("chain", chain),
		logger.Int("total_pools", len(pools)),
		logger.Int("arbitrage_pairs", len(arbitragePairs)),
	)
}

// normalizePair normalizes a token pair by sorting addresses
func normalizePair(token0, token1 string) (string, string) {
	if token0 < token1 {
		return token0, token1
	}
	return token1, token0
}
