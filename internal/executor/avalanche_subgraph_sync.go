package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"golang.org/x/time/rate"

	"neuroarb/pkg/logger"
)

// AvalancheSubgraphSyncer discovers new Avalanche pools via The Graph subgraphs.
// It runs periodically (default 5 min) and feeds newly discovered pools to
// AvalanchePoolSyncer for on-chain registration.
//
// This is complementary to factory-based discovery:
//   - Factory scan iterates allPairs(0..N) which is slow for 30K+ pools
//   - Subgraph query returns all pools with one paginated GraphQL call
//   - New pools created between factory scans are discovered here first
type AvalancheSubgraphSyncer struct {
	poolSyncer *AvalanchePoolSyncer
	httpClient *http.Client
	limiter    *rate.Limiter

	// The Graph gateway API key (from THEGRAPH_API_KEY env var)
	apiKey string

	// Known pool addresses to avoid re-discovery
	knownPools map[common.Address]struct{}
	knownMu    sync.RWMutex

	interval time.Duration

	// OnNewPools is called after new pools are registered on-chain.
	// The callback should reload pools from the contract, rebuild the graph, and
	// update the executor. Set via SetOnNewPools before calling Start.
	OnNewPools func(ctx context.Context, registeredCount int)
}

// subgraphDEXConfig defines a DEX subgraph endpoint for pool discovery.
type subgraphDEXConfig struct {
	Name       string
	SubgraphID string
	PoolType   uint8  // 0=V2, 4=LB
	Fee        uint32 // default fee in bps (0 if variable)
	Query      string // GraphQL query template ($LAST_ID placeholder)
	Parser     func(data json.RawMessage) []subgraphPool
}

// subgraphPool is a pool discovered from a subgraph.
type subgraphPool struct {
	Address    common.Address
	Token0     common.Address
	Token1     common.Address
	Token0Dec  uint8
	Token1Dec  uint8
	ReserveUSD float64
}

// Default subgraph IDs for Avalanche DEXes on The Graph Network.
// These can be overridden via environment variables.
var avalancheSubgraphs = []subgraphDEXConfig{
	{
		Name:       "traderjoe_v1",
		SubgraphID: "H2VGe2tYavUEosSjomHwxbvCKy3LaNaW8Kjw2KhhHs1K",
		PoolType:   0,
		Fee:        30,
		Query: `{
  pairs(first: 1000, orderBy: id, orderDirection: asc, where: { id_gt: "$LAST_ID", reserveUSD_gt: "500" }) {
    id
    token0 { id decimals }
    token1 { id decimals }
    reserveUSD
  }
}`,
		Parser: parseV2Pairs,
	},
	{
		Name:       "pangolin",
		SubgraphID: "7PRKughAkeESafrGZ8A2x1YsbNMQnFbxQ1bpeNjktwZk",
		PoolType:   0,
		Fee:        30,
		Query: `{
  pairs(first: 1000, orderBy: id, orderDirection: asc, where: { id_gt: "$LAST_ID", reserveUSD_gt: "500" }) {
    id
    token0 { id decimals }
    token1 { id decimals }
    reserveUSD
  }
}`,
		Parser: parseV2Pairs,
	},
	{
		Name:       "sushiswap_v3",
		SubgraphID: "9WGqYsU8h1KVZeKz32663gFrbjVUNhBgmhRavMFqiSZz",
		PoolType:   1, // V3 concentrated liquidity, NOT V2
		Fee:        0, // V3 pools have per-pool fee tiers
		Query: `{
  pools(first: 1000, orderBy: id, orderDirection: asc, where: { id_gt: "$LAST_ID", totalValueLockedUSD_gt: "500" }) {
    id
    token0 { id decimals }
    token1 { id decimals }
    feeTier
    totalValueLockedUSD
  }
}`,
		Parser: parseV3Pools,
	},
	{
		Name:       "traderjoe_lb",
		SubgraphID: "6KD9JYCg2qa3TxNK3tLdhj5zuZTABoLLNcnUZXKG9vuH",
		PoolType:   4,
		Fee:        0, // LB fee is variable, determined by binStep
		Query: `{
  lbpairs(first: 1000, orderBy: id, orderDirection: asc, where: { id_gt: "$LAST_ID", totalValueLockedUSD_gt: "500" }) {
    id
    tokenX { id decimals }
    tokenY { id decimals }
    binStep
    totalValueLockedUSD
  }
}`,
		Parser: parseLBPairs,
	},
}

// NewAvalancheSubgraphSyncer creates a new subgraph syncer.
// If THEGRAPH_API_KEY is not set, the syncer logs a warning and returns nil (no-op).
func NewAvalancheSubgraphSyncer(poolSyncer *AvalanchePoolSyncer) *AvalancheSubgraphSyncer {
	apiKey := os.Getenv("THEGRAPH_API_KEY")
	if apiKey == "" {
		logger.Warn("THEGRAPH_API_KEY not set — subgraph pool discovery disabled. " +
			"Get a key at https://thegraph.com/studio/ for automatic pool discovery.")
		return nil
	}

	return &AvalancheSubgraphSyncer{
		poolSyncer: poolSyncer,
		httpClient: &http.Client{Timeout: 30 * time.Second},
		limiter:    rate.NewLimiter(rate.Limit(2), 1), // 2 req/sec to avoid rate limits
		apiKey:     apiKey,
		knownPools: make(map[common.Address]struct{}),
		interval:   5 * time.Minute,
	}
}

// Start runs the subgraph sync loop. Call in a goroutine.
// Blocks until ctx is cancelled.
func (s *AvalancheSubgraphSyncer) Start(ctx context.Context) {
	logger.Info("Avalanche subgraph syncer started",
		logger.Int("dex_count", len(avalancheSubgraphs)),
		logger.String("interval", s.interval.String()),
	)

	// Seed known pools from current pool syncer state
	s.seedKnownPools()

	// Initial sync
	s.syncAll(ctx)

	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			logger.Info("Avalanche subgraph syncer stopped")
			return
		case <-ticker.C:
			s.syncAll(ctx)
		}
	}
}

// seedKnownPools loads already-registered pools so we don't re-discover them.
func (s *AvalancheSubgraphSyncer) seedKnownPools() {
	s.poolSyncer.registeredMu.RLock()
	defer s.poolSyncer.registeredMu.RUnlock()

	s.knownMu.Lock()
	defer s.knownMu.Unlock()

	for addr := range s.poolSyncer.registered {
		s.knownPools[addr] = struct{}{}
	}

	logger.Info("Subgraph syncer seeded with known pools",
		logger.Int("count", len(s.knownPools)),
	)
}

// syncAll queries all configured subgraphs and registers new pools.
func (s *AvalancheSubgraphSyncer) syncAll(ctx context.Context) {
	startTime := time.Now()
	totalNew := 0
	totalPools := 0

	var wg sync.WaitGroup
	var mu sync.Mutex
	var allNew []DiscoveredPool

	for _, dex := range avalancheSubgraphs {
		if ctx.Err() != nil {
			return
		}

		wg.Add(1)
		go func(cfg subgraphDEXConfig) {
			defer wg.Done()

			pools, err := s.fetchAllPools(ctx, cfg)
			if err != nil {
				logger.Warn("Subgraph fetch failed",
					logger.String("dex", cfg.Name),
					logger.Err(err),
				)
				return
			}

			// Filter to only new pools
			var newPools []DiscoveredPool
			s.knownMu.RLock()
			for _, p := range pools {
				if _, known := s.knownPools[p.Address]; !known {
					newPools = append(newPools, s.toDiscoveredPool(p, cfg))
				}
			}
			s.knownMu.RUnlock()

			mu.Lock()
			totalPools += len(pools)
			totalNew += len(newPools)
			allNew = append(allNew, newPools...)
			mu.Unlock()

			if len(newPools) > 0 {
				logger.Info("Subgraph discovered new pools",
					logger.String("dex", cfg.Name),
					logger.Int("total", len(pools)),
					logger.Int("new", len(newPools)),
				)
			}
		}(dex)
	}

	wg.Wait()

	// Register new pools via pool syncer
	if len(allNew) > 0 {
		registered := s.poolSyncer.registerPoolsWithFallback(ctx, allNew)

		// Update known pools set
		s.knownMu.Lock()
		for _, p := range allNew {
			s.knownPools[p.Pool] = struct{}{}
		}
		s.knownMu.Unlock()

		logger.Info("Subgraph sync: new pools registered",
			logger.Int("discovered", len(allNew)),
			logger.Int("registered", registered),
			logger.String("elapsed", time.Since(startTime).Round(time.Millisecond).String()),
		)

		// Notify caller to reload pools and rebuild graph
		if registered > 0 && s.OnNewPools != nil {
			s.OnNewPools(ctx, registered)
		}
	} else {
		logger.Debug("Subgraph sync: no new pools",
			logger.Int("total_scanned", totalPools),
			logger.String("elapsed", time.Since(startTime).Round(time.Millisecond).String()),
		)
	}
}

// fetchAllPools paginates through a subgraph and returns all pools.
func (s *AvalancheSubgraphSyncer) fetchAllPools(ctx context.Context, cfg subgraphDEXConfig) ([]subgraphPool, error) {
	var allPools []subgraphPool
	lastID := ""

	// Cap pagination to prevent infinite loops from subgraph bugs or
	// malformed responses that always return exactly 1000 results. 100 pages × 1000
	// pools/page = 100K pools max, which is well above any single DEX on Avalanche.
	const maxPages = 100

	for page := 0; page < maxPages; page++ {
		if ctx.Err() != nil {
			return allPools, ctx.Err()
		}

		if err := s.limiter.Wait(ctx); err != nil {
			return allPools, fmt.Errorf("rate limit: %w", err)
		}

		query := strings.Replace(cfg.Query, "$LAST_ID", lastID, 1)
		data, err := s.querySubgraph(ctx, cfg.SubgraphID, query)
		if err != nil {
			return allPools, fmt.Errorf("query %s: %w", cfg.Name, err)
		}

		pools := cfg.Parser(data)
		if len(pools) == 0 {
			break
		}

		allPools = append(allPools, pools...)
		lastID = strings.ToLower(pools[len(pools)-1].Address.Hex())

		if len(pools) < 1000 {
			break // Last page
		}
	}

	return allPools, nil
}

// querySubgraph sends a GraphQL query to The Graph gateway.
func (s *AvalancheSubgraphSyncer) querySubgraph(ctx context.Context, subgraphID, query string) (json.RawMessage, error) {
	url := fmt.Sprintf("https://gateway.thegraph.com/api/%s/subgraphs/id/%s", s.apiKey, subgraphID)

	payload := map[string]string{"query": query}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal query: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("subgraph returned %d: %s", resp.StatusCode, string(respBody))
	}

	var result struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, 10*1024*1024)).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	if len(result.Errors) > 0 {
		return nil, fmt.Errorf("graphql error: %s", result.Errors[0].Message)
	}

	return result.Data, nil
}

// toDiscoveredPool converts a subgraph pool to a DiscoveredPool for registration.
func (s *AvalancheSubgraphSyncer) toDiscoveredPool(p subgraphPool, cfg subgraphDEXConfig) DiscoveredPool {
	return DiscoveredPool{
		Pool:      p.Address,
		PoolType:  cfg.PoolType,
		Token0:    p.Token0,
		Token1:    p.Token1,
		Decimals0: p.Token0Dec,
		Decimals1: p.Token1Dec,
		Fee:       cfg.Fee,
		Factory:   cfg.Name,
	}
}

// Subgraph response parsers

// v2PairsResponse is the GraphQL response shape for V2-style DEXes.
type v2PairsResponse struct {
	Pairs []struct {
		ID     string `json:"id"`
		Token0 struct {
			ID       string `json:"id"`
			Decimals string `json:"decimals"`
		} `json:"token0"`
		Token1 struct {
			ID       string `json:"id"`
			Decimals string `json:"decimals"`
		} `json:"token1"`
		ReserveUSD string `json:"reserveUSD"`
	} `json:"pairs"`
}

// parseV2Pairs parses V2-style subgraph response (TraderJoe V1, Pangolin, SushiSwap).
func parseV2Pairs(data json.RawMessage) []subgraphPool {
	var resp v2PairsResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		logger.Warn("Failed to parse V2 pairs response", logger.Err(err))
		return nil
	}

	pools := make([]subgraphPool, 0, len(resp.Pairs))
	for _, p := range resp.Pairs {
		addr := common.HexToAddress(p.ID)
		if addr == (common.Address{}) {
			continue
		}

		pools = append(pools, subgraphPool{
			Address:    addr,
			Token0:     common.HexToAddress(p.Token0.ID),
			Token1:     common.HexToAddress(p.Token1.ID),
			Token0Dec:  parseDecimals(p.Token0.Decimals),
			Token1Dec:  parseDecimals(p.Token1.Decimals),
			ReserveUSD: parseFloat(p.ReserveUSD),
		})
	}

	return pools
}

// V3 pools parser

// v3PoolsResponse is the GraphQL response shape for V3-style DEXes (SushiSwap V3, Uniswap V3).
type v3PoolsResponse struct {
	Pools []struct {
		ID     string `json:"id"`
		Token0 struct {
			ID       string `json:"id"`
			Decimals string `json:"decimals"`
		} `json:"token0"`
		Token1 struct {
			ID       string `json:"id"`
			Decimals string `json:"decimals"`
		} `json:"token1"`
		FeeTier             string `json:"feeTier"`
		TotalValueLockedUSD string `json:"totalValueLockedUSD"`
	} `json:"pools"`
}

// parseV3Pools parses V3-style subgraph response (SushiSwap V3).
func parseV3Pools(data json.RawMessage) []subgraphPool {
	var resp v3PoolsResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		logger.Warn("Failed to parse V3 pools response", logger.Err(err))
		return nil
	}

	pools := make([]subgraphPool, 0, len(resp.Pools))
	for _, p := range resp.Pools {
		addr := common.HexToAddress(p.ID)
		if addr == (common.Address{}) {
			continue
		}

		pools = append(pools, subgraphPool{
			Address:    addr,
			Token0:     common.HexToAddress(p.Token0.ID),
			Token1:     common.HexToAddress(p.Token1.ID),
			Token0Dec:  parseDecimals(p.Token0.Decimals),
			Token1Dec:  parseDecimals(p.Token1.Decimals),
			ReserveUSD: parseFloat(p.TotalValueLockedUSD),
		})
	}

	return pools
}

// parseDecimals converts a string decimals value to uint8, defaulting to 18.
func parseDecimals(s string) uint8 {
	if s == "" {
		return 18
	}
	var d int
	if _, err := fmt.Sscanf(s, "%d", &d); err != nil || d < 0 || d > 255 {
		return 18
	}
	return uint8(d)
}

// parseFloat converts a string to float64, returning 0 on error.
func parseFloat(s string) float64 {
	if s == "" {
		return 0
	}
	var f float64
	if _, err := fmt.Sscanf(s, "%f", &f); err != nil {
		return 0
	}
	return f
}

// LB (Liquidity Book) parser

// lbPairsResponse is the GraphQL response for Trader Joe LB subgraph.
type lbPairsResponse struct {
	LBPairs []struct {
		ID     string `json:"id"`
		TokenX struct {
			ID       string `json:"id"`
			Decimals string `json:"decimals"`
		} `json:"tokenX"`
		TokenY struct {
			ID       string `json:"id"`
			Decimals string `json:"decimals"`
		} `json:"tokenY"`
		BinStep             string `json:"binStep"`
		TotalValueLockedUSD string `json:"totalValueLockedUSD"`
	} `json:"lbpairs"`
}

// parseLBPairs parses Trader Joe LB subgraph response.
func parseLBPairs(data json.RawMessage) []subgraphPool {
	var resp lbPairsResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		logger.Warn("Failed to parse LB pairs response", logger.Err(err))
		return nil
	}

	pools := make([]subgraphPool, 0, len(resp.LBPairs))
	for _, p := range resp.LBPairs {
		addr := common.HexToAddress(p.ID)
		if addr == (common.Address{}) {
			continue
		}

		pools = append(pools, subgraphPool{
			Address:    addr,
			Token0:     common.HexToAddress(p.TokenX.ID),
			Token1:     common.HexToAddress(p.TokenY.ID),
			Token0Dec:  parseDecimals(p.TokenX.Decimals),
			Token1Dec:  parseDecimals(p.TokenY.Decimals),
			ReserveUSD: parseFloat(p.TotalValueLockedUSD),
		})
	}

	return pools
}
