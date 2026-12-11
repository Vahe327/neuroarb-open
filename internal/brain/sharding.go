package brain

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

type ChainType string

const (
	ChainTON      ChainType = "ton"
	ChainBSC      ChainType = "bsc"
	ChainArbitrum ChainType = "arbitrum"
	ChainEthereum ChainType = "ethereum"
	ChainSolana   ChainType = "solana"
	ChainBase     ChainType = "base"
	ChainPolygon  ChainType = "polygon"
)

type ChainConfig struct {
	ChainID         string          `json:"chain_id"`
	Name            string          `json:"name"`
	Type            ChainType       `json:"type"`
	NativeCurrency  string          `json:"native_currency"`
	BlockTimeMs     int64           `json:"block_time_ms"`
	ConfirmBlocks   int             `json:"confirm_blocks"`
	MaxGasPrice     decimal.Decimal `json:"max_gas_price"`
	MinProfitUSD    decimal.Decimal `json:"min_profit_usd"`
	Enabled         bool            `json:"enabled"`
	Priority        int             `json:"priority"`
	RPCEndpoints    []string        `json:"rpc_endpoints"`
	ExplorerURL     string          `json:"explorer_url"`
	BridgeContracts []string        `json:"bridge_contracts"`
	WrappedNative   string          `json:"wrapped_native"` // WETH, WBNB, WTON etc
}

type Shard struct {
	ID              string       `json:"id"`
	Chain           ChainType    `json:"chain"`
	Config          *ChainConfig `json:"config"`
	NodeCount       int          `json:"node_count"`
	ConnectionCount int          `json:"connection_count"`
	PathCount       int          `json:"path_count"`

	TotalTrades      int             `json:"total_trades"`
	SuccessfulTrades int             `json:"successful_trades"`
	TotalProfitUSD   decimal.Decimal `json:"total_profit_usd"`
	TotalLossUSD     decimal.Decimal `json:"total_loss_usd"`
	AvgLatencyMs     int64           `json:"avg_latency_ms"`

	HealthScore  float64   `json:"health_score"` // 0-1
	LastActivity time.Time `json:"last_activity"`
	LastSyncTime time.Time `json:"last_sync_time"`
	IsActive     bool      `json:"is_active"`

	TopTokens []string `json:"top_tokens"`
	TopPools  []string `json:"top_pools"`
	TopDEXes  []string `json:"top_dexes"`

	CreatedAt time.Time `json:"created_at"`

	mu sync.RWMutex
}

type CrossChainBridge struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	SourceChain     ChainType `json:"source_chain"`
	TargetChain     ChainType `json:"target_chain"`
	ContractSource  string    `json:"contract_source"`
	ContractTarget  string    `json:"contract_target"`
	SupportedTokens []string  `json:"supported_tokens"`

	AvgTransferTime time.Duration   `json:"avg_transfer_time"`
	FeePercent      decimal.Decimal `json:"fee_percent"`
	MinAmount       decimal.Decimal `json:"min_amount"`
	MaxAmount       decimal.Decimal `json:"max_amount"`

	TotalTransfers int       `json:"total_transfers"`
	SuccessRate    float64   `json:"success_rate"`
	LastUsed       time.Time `json:"last_used"`

	IsActive  bool      `json:"is_active"`
	CreatedAt time.Time `json:"created_at"`
}

type CrossChainPath struct {
	ID            string          `json:"id"`
	Segments      []*PathSegment  `json:"segments"`
	TotalChains   int             `json:"total_chains"`
	EstimatedTime time.Duration   `json:"estimated_time"`
	TotalFees     decimal.Decimal `json:"total_fees"`

	ExpectedProfit decimal.Decimal `json:"expected_profit"`
	RiskScore      float64         `json:"risk_score"`
	Confidence     float64         `json:"confidence"`

	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

type PathSegment struct {
	Chain           ChainType       `json:"chain"`
	Type            SegmentType     `json:"type"` // swap, bridge, wrap
	TokenIn         string          `json:"token_in"`
	TokenOut        string          `json:"token_out"`
	Pool            string          `json:"pool,omitempty"`
	DEX             string          `json:"dex,omitempty"`
	Bridge          string          `json:"bridge,omitempty"`
	EstimatedOutput decimal.Decimal `json:"estimated_output"`
	FeeUSD          decimal.Decimal `json:"fee_usd"`
	EstimatedTime   time.Duration   `json:"estimated_time"`
}

type SegmentType string

const (
	SegmentSwap   SegmentType = "swap"
	SegmentBridge SegmentType = "bridge"
	SegmentWrap   SegmentType = "wrap"
	SegmentUnwrap SegmentType = "unwrap"
)

type ShardingConfig struct {
	EnableCrossChain     bool            `json:"enable_cross_chain"`
	MaxCrossChainHops    int             `json:"max_cross_chain_hops"`
	CrossChainTimeout    time.Duration   `json:"cross_chain_timeout"`
	MinCrossChainProfit  decimal.Decimal `json:"min_cross_chain_profit"`
	ShardSyncInterval    time.Duration   `json:"shard_sync_interval"`
	BridgeUpdateInterval time.Duration   `json:"bridge_update_interval"`
	MaxParallelShards    int             `json:"max_parallel_shards"`
	InactiveShardTimeout time.Duration   `json:"inactive_shard_timeout"`
}

func DefaultShardingConfig() *ShardingConfig {
	return &ShardingConfig{
		EnableCrossChain:     true,
		MaxCrossChainHops:    3,
		CrossChainTimeout:    30 * time.Minute,
		MinCrossChainProfit:  decimal.NewFromInt(20),
		ShardSyncInterval:    30 * time.Second,
		BridgeUpdateInterval: 5 * time.Minute,
		MaxParallelShards:    5,
		InactiveShardTimeout: 1 * time.Hour,
	}
}

type ShardManager struct {
	nodes       *NodeManager
	connections *ConnectionManager
	topology    *TopologyManager
	config      *ShardingConfig

	shards       map[ChainType]*Shard
	chainConfigs map[ChainType]*ChainConfig

	bridges     map[string]*CrossChainBridge
	bridgeGraph map[ChainType]map[ChainType][]*CrossChainBridge // source -> target -> bridges

	crossChainPaths map[string]*CrossChainPath
	pathCacheTTL    time.Duration

	totalCrossChainTrades int
	successfulCrossChain  int
	totalCrossChainProfit decimal.Decimal

	mu sync.RWMutex
}

func NewShardManager(
	nodes *NodeManager,
	connections *ConnectionManager,
	topology *TopologyManager,
	config *ShardingConfig,
) *ShardManager {
	if config == nil {
		config = DefaultShardingConfig()
	}

	sm := &ShardManager{
		nodes:                 nodes,
		connections:           connections,
		topology:              topology,
		config:                config,
		shards:                make(map[ChainType]*Shard),
		chainConfigs:          make(map[ChainType]*ChainConfig),
		bridges:               make(map[string]*CrossChainBridge),
		bridgeGraph:           make(map[ChainType]map[ChainType][]*CrossChainBridge),
		crossChainPaths:       make(map[string]*CrossChainPath),
		pathCacheTTL:          5 * time.Minute,
		totalCrossChainProfit: decimal.Zero,
	}

	sm.initDefaultChainConfigs()

	return sm
}

func (sm *ShardManager) initDefaultChainConfigs() {
	sm.chainConfigs[ChainTON] = &ChainConfig{
		ChainID:        "-239",
		Name:           "TON",
		Type:           ChainTON,
		NativeCurrency: "TON",
		BlockTimeMs:    5000,
		ConfirmBlocks:  1,
		MaxGasPrice:    decimal.NewFromFloat(0.5),
		MinProfitUSD:   decimal.NewFromInt(3),
		Enabled:        true,
		Priority:       100,
		WrappedNative:  "EQBnGWMCf3-FZZq1W4IWcWiGAc3PHuZ0_H-7sad2oY00o83S", // jWTON
	}

	sm.chainConfigs[ChainBSC] = &ChainConfig{
		ChainID:        "56",
		Name:           "BNB Smart Chain",
		Type:           ChainBSC,
		NativeCurrency: "BNB",
		BlockTimeMs:    3000,
		ConfirmBlocks:  3,
		MaxGasPrice:    decimal.NewFromInt(10), // 10 gwei
		MinProfitUSD:   decimal.NewFromInt(5),
		Enabled:        true,
		Priority:       90,
		WrappedNative:  "0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c", // WBNB
	}

	sm.chainConfigs[ChainArbitrum] = &ChainConfig{
		ChainID:        "42161",
		Name:           "Arbitrum One",
		Type:           ChainArbitrum,
		NativeCurrency: "ETH",
		BlockTimeMs:    250,
		ConfirmBlocks:  1,
		MaxGasPrice:    decimal.NewFromFloat(0.1), // 0.1 gwei
		MinProfitUSD:   decimal.NewFromInt(3),
		Enabled:        true,
		Priority:       95,
		WrappedNative:  "0x82aF49447D8a07e3bd95BD0d56f35241523fBab1", // WETH
	}

	sm.chainConfigs[ChainEthereum] = &ChainConfig{
		ChainID:        "1",
		Name:           "Ethereum",
		Type:           ChainEthereum,
		NativeCurrency: "ETH",
		BlockTimeMs:    12000,
		ConfirmBlocks:  2,
		MaxGasPrice:    decimal.NewFromInt(50), // 50 gwei
		MinProfitUSD:   decimal.NewFromInt(50),
		Enabled:        true,
		Priority:       70,
		WrappedNative:  "0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2", // WETH
	}

	sm.chainConfigs[ChainBase] = &ChainConfig{
		ChainID:        "8453",
		Name:           "Base",
		Type:           ChainBase,
		NativeCurrency: "ETH",
		BlockTimeMs:    2000,
		ConfirmBlocks:  1,
		MaxGasPrice:    decimal.NewFromFloat(0.01),
		MinProfitUSD:   decimal.NewFromInt(2),
		Enabled:        true,
		Priority:       85,
		WrappedNative:  "0x4200000000000000000000000000000000000006", // WETH
	}

	sm.chainConfigs[ChainPolygon] = &ChainConfig{
		ChainID:        "137",
		Name:           "Polygon",
		Type:           ChainPolygon,
		NativeCurrency: "MATIC",
		BlockTimeMs:    2000,
		ConfirmBlocks:  32,
		MaxGasPrice:    decimal.NewFromInt(300), // 300 gwei
		MinProfitUSD:   decimal.NewFromInt(2),
		Enabled:        true,
		Priority:       80,
		WrappedNative:  "0x0d500B1d8E8eF31E21C99d1Db9A6444d3ADf1270", // WMATIC
	}

	sm.chainConfigs[ChainSolana] = &ChainConfig{
		ChainID:        "solana-mainnet",
		Name:           "Solana",
		Type:           ChainSolana,
		NativeCurrency: "SOL",
		BlockTimeMs:    400,
		ConfirmBlocks:  1,
		MaxGasPrice:    decimal.NewFromFloat(0.00001),
		MinProfitUSD:   decimal.NewFromInt(2),
		Enabled:        true,
		Priority:       92,
		WrappedNative:  "So11111111111111111111111111111111111111112", // wSOL
	}
}

func (sm *ShardManager) GetOrCreateShard(chain ChainType) *Shard {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	if shard, exists := sm.shards[chain]; exists {
		return shard
	}

	config := sm.chainConfigs[chain]
	if config == nil {
		config = &ChainConfig{
			ChainID:      string(chain),
			Name:         string(chain),
			Type:         chain,
			MinProfitUSD: decimal.NewFromInt(5),
			Enabled:      false,
			Priority:     0,
		}
		sm.chainConfigs[chain] = config
	}

	shard := &Shard{
		ID:             uuid.New().String(),
		Chain:          chain,
		Config:         config,
		HealthScore:    1.0,
		IsActive:       config.Enabled,
		TotalProfitUSD: decimal.Zero,
		TotalLossUSD:   decimal.Zero,
		TopTokens:      make([]string, 0),
		TopPools:       make([]string, 0),
		TopDEXes:       make([]string, 0),
		CreatedAt:      time.Now(),
		LastActivity:   time.Now(),
		LastSyncTime:   time.Now(),
	}

	sm.shards[chain] = shard
	return shard
}

func (sm *ShardManager) GetShard(chain ChainType) *Shard {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.shards[chain]
}

func (sm *ShardManager) GetActiveShards() []*Shard {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	active := make([]*Shard, 0)
	for _, shard := range sm.shards {
		shard.mu.RLock()
		if shard.IsActive && shard.Config.Enabled {
			active = append(active, shard)
		}
		shard.mu.RUnlock()
	}

	sort.Slice(active, func(i, j int) bool {
		return active[i].Config.Priority > active[j].Config.Priority
	})

	return active
}

func (sm *ShardManager) SyncShard(chain ChainType) error {
	sm.mu.Lock()
	shard := sm.shards[chain]
	if shard == nil {
		sm.mu.Unlock()
		return fmt.Errorf("shard for chain %s not found", chain)
	}
	sm.mu.Unlock()

	chainNodes := sm.nodes.GetNodesByChain(string(chain))

	shard.mu.Lock()
	defer shard.mu.Unlock()

	shard.NodeCount = len(chainNodes)

	connectionCount := 0
	if sm.connections != nil {
		for _, node := range chainNodes {
			outgoing := sm.connections.GetOutgoingConnections(node.ID)
			connectionCount += len(outgoing)
		}
	}
	shard.ConnectionCount = connectionCount

	if sm.topology != nil {
		stats := sm.topology.GetStats()
		if cachedPaths, ok := stats["cached_paths"].(int); ok {
			shard.PathCount = cachedPaths / max(1, len(sm.shards))
		}
	}

	sm.updateShardTopEntities(shard, chainNodes)

	sm.calculateShardHealth(shard, chainNodes)

	shard.LastSyncTime = time.Now()

	return nil
}

func (sm *ShardManager) updateShardTopEntities(shard *Shard, nodes []*Node) {
	tokenActivity := make(map[string]float64)
	poolActivity := make(map[string]float64)
	dexActivity := make(map[string]float64)

	for _, node := range nodes {
		node.mu.RLock()
		activity := node.Activity + node.Confidence

		if node.Type == NodeTypePool {
			poolActivity[node.Address] += activity
			if node.Token0 != "" {
				tokenActivity[node.Token0] += activity
			}
			if node.Token1 != "" {
				tokenActivity[node.Token1] += activity
			}
		}

		if node.DEX != "" {
			dexActivity[node.DEX] += activity
		}
		node.mu.RUnlock()
	}

	shard.TopTokens = getTopKeys(tokenActivity, 10)
	shard.TopPools = getTopKeys(poolActivity, 10)
	shard.TopDEXes = getTopKeys(dexActivity, 5)
}

func (sm *ShardManager) calculateShardHealth(shard *Shard, nodes []*Node) {
	if len(nodes) == 0 {
		shard.HealthScore = 0
		return
	}

	var totalLifeForce, totalConfidence float64
	activeCount := 0

	for _, node := range nodes {
		node.mu.RLock()
		totalLifeForce += node.LifeForce
		totalConfidence += node.Confidence
		if node.Activity > 0.1 {
			activeCount++
		}
		node.mu.RUnlock()
	}

	avgLifeForce := totalLifeForce / float64(len(nodes))
	avgConfidence := totalConfidence / float64(len(nodes))
	activeRatio := float64(activeCount) / float64(len(nodes))

	successRate := float64(0.5)
	if shard.TotalTrades > 0 {
		successRate = float64(shard.SuccessfulTrades) / float64(shard.TotalTrades)
	}

	shard.HealthScore = avgLifeForce*0.3 + avgConfidence*0.3 + activeRatio*0.2 + successRate*0.2

	if shard.HealthScore > 1.0 {
		shard.HealthScore = 1.0
	}
	if shard.HealthScore < 0 {
		shard.HealthScore = 0
	}
}

func (sm *ShardManager) RegisterBridge(bridge *CrossChainBridge) error {
	if bridge == nil {
		return fmt.Errorf("bridge cannot be nil")
	}
	if bridge.ID == "" {
		bridge.ID = uuid.New().String()
	}
	if bridge.CreatedAt.IsZero() {
		bridge.CreatedAt = time.Now()
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	sm.bridges[bridge.ID] = bridge

	if sm.bridgeGraph[bridge.SourceChain] == nil {
		sm.bridgeGraph[bridge.SourceChain] = make(map[ChainType][]*CrossChainBridge)
	}
	sm.bridgeGraph[bridge.SourceChain][bridge.TargetChain] = append(
		sm.bridgeGraph[bridge.SourceChain][bridge.TargetChain],
		bridge,
	)

	return nil
}

func (sm *ShardManager) GetBridges(source, target ChainType) []*CrossChainBridge {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	if sm.bridgeGraph[source] == nil {
		return nil
	}
	return sm.bridgeGraph[source][target]
}

func (sm *ShardManager) GetAllBridgesFrom(source ChainType) []*CrossChainBridge {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	var bridges []*CrossChainBridge
	if sm.bridgeGraph[source] != nil {
		for _, targetBridges := range sm.bridgeGraph[source] {
			bridges = append(bridges, targetBridges...)
		}
	}
	return bridges
}

func (sm *ShardManager) FindCrossChainPaths(
	startChain ChainType,
	startToken string,
	endChain ChainType,
	endToken string,
	maxHops int,
) ([]*CrossChainPath, error) {
	if !sm.config.EnableCrossChain {
		return nil, fmt.Errorf("cross-chain paths disabled")
	}

	if maxHops > sm.config.MaxCrossChainHops {
		maxHops = sm.config.MaxCrossChainHops
	}

	cacheKey := fmt.Sprintf("%s:%s->%s:%s", startChain, startToken, endChain, endToken)
	sm.mu.RLock()
	if cached, exists := sm.crossChainPaths[cacheKey]; exists {
		if time.Since(cached.CreatedAt) < sm.pathCacheTTL {
			sm.mu.RUnlock()
			return []*CrossChainPath{cached}, nil
		}
	}
	sm.mu.RUnlock()

	paths := sm.bfsCrossChainPaths(startChain, startToken, endChain, endToken, maxHops)

	if len(paths) > 0 {
		sm.mu.Lock()
		sm.crossChainPaths[cacheKey] = paths[0]
		sm.mu.Unlock()
	}

	return paths, nil
}

func (sm *ShardManager) bfsCrossChainPaths(
	startChain ChainType,
	startToken string,
	endChain ChainType,
	endToken string,
	maxHops int,
) []*CrossChainPath {
	type queueItem struct {
		chain    ChainType
		token    string
		segments []*PathSegment
		visited  map[ChainType]bool
	}

	sm.mu.RLock()
	defer sm.mu.RUnlock()

	var results []*CrossChainPath
	queue := []queueItem{{
		chain:    startChain,
		token:    startToken,
		segments: make([]*PathSegment, 0),
		visited:  map[ChainType]bool{startChain: true},
	}}

	for len(queue) > 0 && len(results) < 10 {
		current := queue[0]
		queue = queue[1:]

		if current.chain == endChain {
			if sm.topology != nil {
				intraChainPaths := sm.topology.FindAllPaths(string(endChain), current.token, endToken, 3)
				for _, path := range intraChainPaths {
					for i := 0; i < len(path.PoolAddrs); i++ {
						seg := &PathSegment{
							Chain:    endChain,
							Type:     SegmentSwap,
							TokenIn:  path.TokenPath[i],
							TokenOut: path.TokenPath[i+1],
							Pool:     path.PoolAddrs[i],
							DEX:      path.DEXes[i],
						}
						current.segments = append(current.segments, seg)
					}

					crossPath := sm.buildCrossChainPath(current.segments)
					if crossPath != nil {
						results = append(results, crossPath)
					}
				}
			}
			continue
		}

		if len(current.segments) >= maxHops {
			continue
		}

		for targetChain, bridges := range sm.bridgeGraph[current.chain] {
			if current.visited[targetChain] {
				continue
			}

			for _, bridge := range bridges {
				if !bridge.IsActive {
					continue
				}

				tokenSupported := false
				for _, supported := range bridge.SupportedTokens {
					if supported == current.token || supported == "*" {
						tokenSupported = true
						break
					}
				}
				if !tokenSupported {
					continue
				}

				newVisited := make(map[ChainType]bool)
				for k, v := range current.visited {
					newVisited[k] = v
				}
				newVisited[targetChain] = true

				newSegments := make([]*PathSegment, len(current.segments))
				copy(newSegments, current.segments)
				newSegments = append(newSegments, &PathSegment{
					Chain:         current.chain,
					Type:          SegmentBridge,
					TokenIn:       current.token,
					TokenOut:      current.token,
					Bridge:        bridge.Name,
					FeeUSD:        bridge.FeePercent,
					EstimatedTime: bridge.AvgTransferTime,
				})

				queue = append(queue, queueItem{
					chain:    targetChain,
					token:    current.token,
					segments: newSegments,
					visited:  newVisited,
				})
			}
		}

		if sm.topology != nil {
			chainConfig := sm.chainConfigs[current.chain]
			if chainConfig != nil && chainConfig.WrappedNative != "" {
				intraPath := sm.topology.FindAllPaths(string(current.chain), current.token, chainConfig.WrappedNative, 2)
				if len(intraPath) > 0 {
					newSegments := make([]*PathSegment, len(current.segments))
					copy(newSegments, current.segments)

					for _, p := range intraPath[:1] {
						for i := 0; i < len(p.PoolAddrs); i++ {
							newSegments = append(newSegments, &PathSegment{
								Chain:    current.chain,
								Type:     SegmentSwap,
								TokenIn:  p.TokenPath[i],
								TokenOut: p.TokenPath[i+1],
								Pool:     p.PoolAddrs[i],
								DEX:      p.DEXes[i],
							})
						}

						queue = append(queue, queueItem{
							chain:    current.chain,
							token:    chainConfig.WrappedNative,
							segments: newSegments,
							visited:  current.visited,
						})
					}
				}
			}
		}
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].ExpectedProfit.GreaterThan(results[j].ExpectedProfit)
	})

	return results
}

func (sm *ShardManager) buildCrossChainPath(segments []*PathSegment) *CrossChainPath {
	if len(segments) == 0 {
		return nil
	}

	chainSet := make(map[ChainType]bool)
	var totalTime time.Duration
	totalFees := decimal.Zero

	for _, seg := range segments {
		chainSet[seg.Chain] = true
		totalTime += seg.EstimatedTime
		totalFees = totalFees.Add(seg.FeeUSD)
	}

	return &CrossChainPath{
		ID:            uuid.New().String(),
		Segments:      segments,
		TotalChains:   len(chainSet),
		EstimatedTime: totalTime,
		TotalFees:     totalFees,
		RiskScore:     float64(len(chainSet)) * 0.2,
		Confidence:    1.0 - float64(len(segments))*0.1,
		CreatedAt:     time.Now(),
		ExpiresAt:     time.Now().Add(sm.pathCacheTTL),
	}
}

func (sm *ShardManager) RecordCrossChainTrade(pathID string, success bool, profitUSD decimal.Decimal) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	sm.totalCrossChainTrades++
	if success {
		sm.successfulCrossChain++
		sm.totalCrossChainProfit = sm.totalCrossChainProfit.Add(profitUSD)
	}

	if path, exists := sm.crossChainPaths[pathID]; exists {
		for _, seg := range path.Segments {
			if shard := sm.shards[seg.Chain]; shard != nil {
				shard.mu.Lock()
				shard.TotalTrades++
				if success {
					shard.SuccessfulTrades++
					shard.TotalProfitUSD = shard.TotalProfitUSD.Add(profitUSD.Div(decimal.NewFromInt(int64(len(path.Segments)))))
				}
				shard.LastActivity = time.Now()
				shard.mu.Unlock()
			}
		}
	}
}

func (sm *ShardManager) GetShardStats(chain ChainType) map[string]interface{} {
	sm.mu.RLock()
	shard := sm.shards[chain]
	sm.mu.RUnlock()

	if shard == nil {
		return nil
	}

	shard.mu.RLock()
	defer shard.mu.RUnlock()

	successRate := float64(0)
	if shard.TotalTrades > 0 {
		successRate = float64(shard.SuccessfulTrades) / float64(shard.TotalTrades)
	}

	return map[string]interface{}{
		"chain":            string(shard.Chain),
		"node_count":       shard.NodeCount,
		"connection_count": shard.ConnectionCount,
		"path_count":       shard.PathCount,
		"total_trades":     shard.TotalTrades,
		"success_rate":     successRate,
		"total_profit_usd": shard.TotalProfitUSD.String(),
		"total_loss_usd":   shard.TotalLossUSD.String(),
		"net_profit_usd":   shard.TotalProfitUSD.Sub(shard.TotalLossUSD).String(),
		"health_score":     shard.HealthScore,
		"is_active":        shard.IsActive,
		"top_tokens":       shard.TopTokens,
		"top_pools":        shard.TopPools,
		"top_dexes":        shard.TopDEXes,
		"last_activity":    shard.LastActivity,
		"last_sync":        shard.LastSyncTime,
	}
}

func (sm *ShardManager) GetGlobalStats() map[string]interface{} {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	totalNodes := 0
	totalConnections := 0
	totalPaths := 0
	totalTrades := 0
	successfulTrades := 0
	totalProfit := decimal.Zero
	totalLoss := decimal.Zero
	activeShards := 0

	chainStats := make(map[string]interface{})

	for chain, shard := range sm.shards {
		shard.mu.RLock()
		totalNodes += shard.NodeCount
		totalConnections += shard.ConnectionCount
		totalPaths += shard.PathCount
		totalTrades += shard.TotalTrades
		successfulTrades += shard.SuccessfulTrades
		totalProfit = totalProfit.Add(shard.TotalProfitUSD)
		totalLoss = totalLoss.Add(shard.TotalLossUSD)
		if shard.IsActive {
			activeShards++
		}

		chainStats[string(chain)] = map[string]interface{}{
			"nodes":  shard.NodeCount,
			"health": shard.HealthScore,
			"trades": shard.TotalTrades,
			"profit": shard.TotalProfitUSD.String(),
		}
		shard.mu.RUnlock()
	}

	successRate := float64(0)
	if totalTrades > 0 {
		successRate = float64(successfulTrades) / float64(totalTrades)
	}

	crossChainSuccessRate := float64(0)
	if sm.totalCrossChainTrades > 0 {
		crossChainSuccessRate = float64(sm.successfulCrossChain) / float64(sm.totalCrossChainTrades)
	}

	return map[string]interface{}{
		"total_shards":             len(sm.shards),
		"active_shards":            activeShards,
		"total_nodes":              totalNodes,
		"total_connections":        totalConnections,
		"total_paths":              totalPaths,
		"total_trades":             totalTrades,
		"success_rate":             successRate,
		"total_profit_usd":         totalProfit.String(),
		"total_loss_usd":           totalLoss.String(),
		"net_profit_usd":           totalProfit.Sub(totalLoss).String(),
		"total_bridges":            len(sm.bridges),
		"cross_chain_trades":       sm.totalCrossChainTrades,
		"cross_chain_success_rate": crossChainSuccessRate,
		"cross_chain_profit_usd":   sm.totalCrossChainProfit.String(),
		"chains":                   chainStats,
	}
}

func (sm *ShardManager) SyncAllShards() {
	sm.mu.RLock()
	chains := make([]ChainType, 0, len(sm.shards))
	for chain := range sm.shards {
		chains = append(chains, chain)
	}
	sm.mu.RUnlock()

	for _, chain := range chains {
		if err := sm.SyncShard(chain); err != nil {
			logger.Debug("Failed to sync shard",
				logger.String("chain", string(chain)),
				logger.Err(err),
			)
		}
	}
}

func (sm *ShardManager) CleanupInactiveShards() int {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	deactivated := 0
	threshold := time.Now().Add(-sm.config.InactiveShardTimeout)

	for _, shard := range sm.shards {
		shard.mu.Lock()
		if shard.IsActive && shard.LastActivity.Before(threshold) {
			shard.IsActive = false
			deactivated++
		}
		shard.mu.Unlock()
	}

	return deactivated
}

func getTopKeys(m map[string]float64, n int) []string {
	type kv struct {
		Key   string
		Value float64
	}

	var sorted []kv
	for k, v := range m {
		sorted = append(sorted, kv{k, v})
	}

	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Value > sorted[j].Value
	})

	result := make([]string, 0, n)
	for i := 0; i < n && i < len(sorted); i++ {
		result = append(result, sorted[i].Key)
	}

	return result
}

func (sm *ShardManager) SetChainEnabled(chain ChainType, enabled bool) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	config := sm.chainConfigs[chain]
	if config == nil {
		return fmt.Errorf("chain %s not found", chain)
	}

	config.Enabled = enabled

	if shard := sm.shards[chain]; shard != nil {
		shard.mu.Lock()
		shard.IsActive = enabled
		shard.mu.Unlock()
	}

	return nil
}

func (sm *ShardManager) GetChainConfig(chain ChainType) *ChainConfig {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.chainConfigs[chain]
}

func (sm *ShardManager) UpdateChainConfig(chain ChainType, updates map[string]interface{}) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	config := sm.chainConfigs[chain]
	if config == nil {
		return fmt.Errorf("chain %s not found", chain)
	}

	// Return error if decimal parsing fails instead of silently setting to zero
	if v, ok := updates["max_gas_price"]; ok {
		if s, ok := v.(string); ok {
			parsed, err := decimal.NewFromString(s)
			if err != nil {
				return fmt.Errorf("invalid max_gas_price %q: %w", s, err)
			}
			config.MaxGasPrice = parsed
		}
	}
	if v, ok := updates["min_profit_usd"]; ok {
		if s, ok := v.(string); ok {
			parsed, err := decimal.NewFromString(s)
			if err != nil {
				return fmt.Errorf("invalid min_profit_usd %q: %w", s, err)
			}
			config.MinProfitUSD = parsed
		}
	}
	if v, ok := updates["enabled"]; ok {
		if b, ok := v.(bool); ok {
			config.Enabled = b
		}
	}
	if v, ok := updates["priority"]; ok {
		if i, ok := v.(int); ok {
			config.Priority = i
		}
	}

	return nil
}
