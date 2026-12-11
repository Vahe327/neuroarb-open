package brain

import (
	"container/heap"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/shopspring/decimal"
)

// TopologyManager handles graph operations for arbitrage path discovery
// Implements efficient path finding, cycle detection, and route optimization
type TopologyManager struct {
	nodes       *NodeManager
	connections *ConnectionManager

	// Adjacency list representation for fast traversal
	// tokenAddress -> list of pool node IDs containing this token
	tokenToPools map[string][]string

	// Pool connections: poolID -> list of directly connected pool IDs (sharing a token)
	poolGraph map[string][]string

	// Path cache with TTL
	pathCache    map[string]*CachedPath
	pathCacheTTL time.Duration

	// Statistics
	pathsFound      int64
	pathsFromCache  int64
	cyclesDetected  int64
	lastRebuildTime time.Time

	mu sync.RWMutex
}

// CachedPath represents a cached arbitrage path
type CachedPath struct {
	Path      *ArbitragePath
	CachedAt  time.Time
	HitCount  int
	ExpiresAt time.Time
}

// ArbitragePath represents a complete arbitrage route
type ArbitragePath struct {
	ID          string    `json:"id"`
	Chain       string    `json:"chain"`
	NodeIDs     []string  `json:"node_ids"`     // Ordered pool node IDs
	PoolAddrs   []string  `json:"pool_addrs"`   // Pool addresses
	TokenPath   []string  `json:"token_path"`   // Token addresses in order
	DEXes       []string  `json:"dexes"`        // DEX names for each hop
	HopCount    int       `json:"hop_count"`    // Number of swaps
	TotalWeight float64   `json:"total_weight"` // Combined connection weight
	Confidence  float64   `json:"confidence"`   // Average node confidence
	LifeForce   float64   `json:"life_force"`   // Average node life force
	IsTriangle  bool      `json:"is_triangle"`  // True if starts and ends with same token
	CreatedAt   time.Time `json:"created_at"`
}

// PathScore represents a scored path for ranking
type PathScore struct {
	Path  *ArbitragePath
	Score float64
}

// PathHeap implements heap.Interface for priority queue of paths
type PathHeap []*PathScore

func (h PathHeap) Len() int           { return len(h) }
func (h PathHeap) Less(i, j int) bool { return h[i].Score > h[j].Score } // Max heap
func (h PathHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }

func (h *PathHeap) Push(x interface{}) {
	*h = append(*h, x.(*PathScore))
}

func (h *PathHeap) Pop() interface{} {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[0 : n-1]
	return x
}

// TopologyConfig holds topology manager configuration
type TopologyConfig struct {
	MaxPathLength    int           `json:"max_path_length"`     // Maximum hops in a path
	PathCacheTTL     time.Duration `json:"path_cache_ttl"`      // How long to cache paths
	MaxPathsPerQuery int           `json:"max_paths_per_query"` // Limit paths returned
	RebuildInterval  time.Duration `json:"rebuild_interval"`    // How often to rebuild graph
}

// DefaultTopologyConfig returns default configuration
func DefaultTopologyConfig() *TopologyConfig {
	return &TopologyConfig{
		MaxPathLength:    4,                // Max 4 hops (5 tokens)
		PathCacheTTL:     30 * time.Second, // Cache paths for 30 seconds
		MaxPathsPerQuery: 100,              // Return max 100 paths
		RebuildInterval:  1 * time.Minute,  // Rebuild graph every minute
	}
}

// NewTopologyManager creates a new topology manager
func NewTopologyManager(nodes *NodeManager, connections *ConnectionManager, config *TopologyConfig) *TopologyManager {
	if config == nil {
		config = DefaultTopologyConfig()
	}

	tm := &TopologyManager{
		nodes:        nodes,
		connections:  connections,
		tokenToPools: make(map[string][]string),
		poolGraph:    make(map[string][]string),
		pathCache:    make(map[string]*CachedPath),
		pathCacheTTL: config.PathCacheTTL,
	}

	return tm
}

// RebuildGraph rebuilds the adjacency list from current nodes
// Should be called when topology changes significantly
func (tm *TopologyManager) RebuildGraph() {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	tm.rebuildGraphInternal()
}

// rebuildGraphInternal rebuilds graph (must hold lock)
func (tm *TopologyManager) rebuildGraphInternal() {
	// Clear existing
	tm.tokenToPools = make(map[string][]string)
	tm.poolGraph = make(map[string][]string)

	// Get all pool nodes
	pools := tm.nodes.GetNodesByType(NodeTypePool)

	// Build token -> pools index
	for _, pool := range pools {
		pool.mu.RLock()
		token0 := pool.Token0
		token1 := pool.Token1
		poolID := pool.ID
		pool.mu.RUnlock()

		if token0 != "" {
			tm.tokenToPools[token0] = append(tm.tokenToPools[token0], poolID)
		}
		if token1 != "" {
			tm.tokenToPools[token1] = append(tm.tokenToPools[token1], poolID)
		}
	}

	// Build pool -> connected pools graph
	// Two pools are connected if they share a token
	for _, pool := range pools {
		pool.mu.RLock()
		token0 := pool.Token0
		token1 := pool.Token1
		poolID := pool.ID
		chain := pool.Chain
		pool.mu.RUnlock()

		connected := make(map[string]bool)

		// Find all pools sharing token0
		for _, otherID := range tm.tokenToPools[token0] {
			if otherID != poolID {
				otherPool := tm.nodes.GetNode(otherID)
				if otherPool != nil {
					otherPool.mu.RLock()
					sameChain := otherPool.Chain == chain
					otherPool.mu.RUnlock()
					if sameChain {
						connected[otherID] = true
					}
				}
			}
		}

		// Find all pools sharing token1
		for _, otherID := range tm.tokenToPools[token1] {
			if otherID != poolID {
				otherPool := tm.nodes.GetNode(otherID)
				if otherPool != nil {
					otherPool.mu.RLock()
					sameChain := otherPool.Chain == chain
					otherPool.mu.RUnlock()
					if sameChain {
						connected[otherID] = true
					}
				}
			}
		}

		// Convert to slice
		connList := make([]string, 0, len(connected))
		for id := range connected {
			connList = append(connList, id)
		}
		tm.poolGraph[poolID] = connList
	}

	tm.lastRebuildTime = time.Now()
}

// FindAllPaths finds all paths between two tokens within maxHops
// Uses BFS with path tracking to find all valid routes
func (tm *TopologyManager) FindAllPaths(chain, tokenIn, tokenOut string, maxHops int) []*ArbitragePath {
	tm.mu.RLock()
	defer tm.mu.RUnlock()

	// Check cache first
	cacheKey := fmt.Sprintf("%s:%s:%s:%d", chain, tokenIn, tokenOut, maxHops)
	if cached, ok := tm.pathCache[cacheKey]; ok {
		if time.Now().Before(cached.ExpiresAt) {
			cached.HitCount++
			tm.pathsFromCache++
			return []*ArbitragePath{cached.Path}
		}
		// Remove expired cache entry
		delete(tm.pathCache, cacheKey)
	}

	// Find starting pools (pools containing tokenIn)
	startPools := tm.getPoolsWithToken(chain, tokenIn)
	if len(startPools) == 0 {
		return nil
	}

	// Find ending pools (pools containing tokenOut)
	endPools := make(map[string]bool)
	for _, poolID := range tm.getPoolsWithToken(chain, tokenOut) {
		endPools[poolID] = true
	}
	if len(endPools) == 0 {
		return nil
	}

	var paths []*ArbitragePath

	// Limit total results to prevent BFS path explosion.
	// Without a limit, BFS can produce exponential paths in dense graphs.
	maxResults := 100 // Default hard limit
	if tm.pathCacheTTL > 0 {
		// Use configured max if available
		maxResults = 100
	}

	// BFS from each starting pool
	for _, startPool := range startPools {
		if len(paths) >= maxResults {
			break
		}

		startNode := tm.nodes.GetNode(startPool)
		if startNode == nil {
			continue
		}

		// Initialize BFS
		type pathState struct {
			nodeIDs   []string
			tokenPath []string
			lastToken string
			visited   map[string]bool
		}

		startNode.mu.RLock()
		var startToken string
		if startNode.Token0 == tokenIn {
			startToken = startNode.Token1
		} else {
			startToken = startNode.Token0
		}
		startNode.mu.RUnlock()

		queue := []pathState{{
			nodeIDs:   []string{startPool},
			tokenPath: []string{tokenIn, startToken},
			lastToken: startToken,
			visited:   map[string]bool{startPool: true},
		}}

		for len(queue) > 0 && len(paths) < maxResults {
			current := queue[0]
			queue = queue[1:]

			// Check if we've reached tokenOut
			if current.lastToken == tokenOut {
				path := tm.buildPath(chain, current.nodeIDs, current.tokenPath)
				if path != nil {
					paths = append(paths, path)
					tm.pathsFound++
				}
				continue
			}

			// Don't exceed max hops
			if len(current.nodeIDs) >= maxHops {
				continue
			}

			// Get current pool's connected pools
			currentPoolID := current.nodeIDs[len(current.nodeIDs)-1]
			for _, nextPoolID := range tm.poolGraph[currentPoolID] {
				if current.visited[nextPoolID] {
					continue
				}

				nextPool := tm.nodes.GetNode(nextPoolID)
				if nextPool == nil {
					continue
				}

				// Check if this pool can continue our path
				nextPool.mu.RLock()
				var nextToken string
				canUse := false
				if nextPool.Token0 == current.lastToken {
					nextToken = nextPool.Token1
					canUse = true
				} else if nextPool.Token1 == current.lastToken {
					nextToken = nextPool.Token0
					canUse = true
				}
				nextPool.mu.RUnlock()

				if !canUse {
					continue
				}

				// Create new state
				newNodeIDs := make([]string, len(current.nodeIDs)+1)
				copy(newNodeIDs, current.nodeIDs)
				newNodeIDs[len(current.nodeIDs)] = nextPoolID

				newTokenPath := make([]string, len(current.tokenPath)+1)
				copy(newTokenPath, current.tokenPath)
				newTokenPath[len(current.tokenPath)] = nextToken

				newVisited := make(map[string]bool)
				for k, v := range current.visited {
					newVisited[k] = v
				}
				newVisited[nextPoolID] = true

				queue = append(queue, pathState{
					nodeIDs:   newNodeIDs,
					tokenPath: newTokenPath,
					lastToken: nextToken,
					visited:   newVisited,
				})
			}
		}
	}

	return paths
}

// FindTriangularPaths finds triangular arbitrage paths (A -> B -> C -> A)
func (tm *TopologyManager) FindTriangularPaths(chain, baseToken string, maxHops int) []*ArbitragePath {
	tm.mu.RLock()
	defer tm.mu.RUnlock()

	if maxHops < 2 {
		maxHops = 3 // Minimum 3 hops for triangle
	}

	var paths []*ArbitragePath

	// Limit total results to prevent BFS path explosion
	maxResults := 100

	// Find all pools containing the base token
	startPools := tm.getPoolsWithToken(chain, baseToken)

	for _, startPool := range startPools {
		if len(paths) >= maxResults {
			break
		}

		startNode := tm.nodes.GetNode(startPool)
		if startNode == nil {
			continue
		}

		// Get the other token in this pool
		startNode.mu.RLock()
		var secondToken string
		if startNode.Token0 == baseToken {
			secondToken = startNode.Token1
		} else {
			secondToken = startNode.Token0
		}
		startNode.mu.RUnlock()

		// Find paths from secondToken back to baseToken
		// But NOT using the start pool
		type pathState struct {
			nodeIDs   []string
			tokenPath []string
			lastToken string
			visited   map[string]bool
		}

		queue := []pathState{{
			nodeIDs:   []string{startPool},
			tokenPath: []string{baseToken, secondToken},
			lastToken: secondToken,
			visited:   map[string]bool{startPool: true},
		}}

		for len(queue) > 0 && len(paths) < maxResults {
			current := queue[0]
			queue = queue[1:]

			// Check if we've returned to baseToken (triangle complete)
			if current.lastToken == baseToken && len(current.nodeIDs) >= 2 {
				path := tm.buildPath(chain, current.nodeIDs, current.tokenPath)
				if path != nil {
					path.IsTriangle = true
					paths = append(paths, path)
					tm.pathsFound++
					tm.cyclesDetected++
				}
				continue
			}

			// Don't exceed max hops
			if len(current.nodeIDs) >= maxHops {
				continue
			}

			// Get current pool's connected pools
			currentPoolID := current.nodeIDs[len(current.nodeIDs)-1]
			for _, nextPoolID := range tm.poolGraph[currentPoolID] {
				if current.visited[nextPoolID] {
					continue
				}

				nextPool := tm.nodes.GetNode(nextPoolID)
				if nextPool == nil {
					continue
				}

				// Check if this pool can continue our path
				nextPool.mu.RLock()
				var nextToken string
				canUse := false
				if nextPool.Token0 == current.lastToken {
					nextToken = nextPool.Token1
					canUse = true
				} else if nextPool.Token1 == current.lastToken {
					nextToken = nextPool.Token0
					canUse = true
				}
				nextPool.mu.RUnlock()

				if !canUse {
					continue
				}

				// Create new state
				newNodeIDs := make([]string, len(current.nodeIDs)+1)
				copy(newNodeIDs, current.nodeIDs)
				newNodeIDs[len(current.nodeIDs)] = nextPoolID

				newTokenPath := make([]string, len(current.tokenPath)+1)
				copy(newTokenPath, current.tokenPath)
				newTokenPath[len(current.tokenPath)] = nextToken

				newVisited := make(map[string]bool)
				for k, v := range current.visited {
					newVisited[k] = v
				}
				newVisited[nextPoolID] = true

				queue = append(queue, pathState{
					nodeIDs:   newNodeIDs,
					tokenPath: newTokenPath,
					lastToken: nextToken,
					visited:   newVisited,
				})
			}
		}
	}

	return paths
}

// FindOptimalPaths finds the best paths sorted by brain score
func (tm *TopologyManager) FindOptimalPaths(chain, tokenIn, tokenOut string, maxHops, maxResults int) []*ArbitragePath {
	paths := tm.FindAllPaths(chain, tokenIn, tokenOut, maxHops)
	if len(paths) == 0 {
		return nil
	}

	// Score and sort paths
	scored := make([]*PathScore, 0, len(paths))
	for _, path := range paths {
		score := tm.calculatePathScore(path)
		scored = append(scored, &PathScore{Path: path, Score: score})
	}

	// Sort by score descending
	sort.Slice(scored, func(i, j int) bool {
		return scored[i].Score > scored[j].Score
	})

	// Return top N
	if maxResults > 0 && len(scored) > maxResults {
		scored = scored[:maxResults]
	}

	result := make([]*ArbitragePath, len(scored))
	for i, s := range scored {
		result[i] = s.Path
	}

	return result
}

// FindFastestPaths finds paths with minimum hops
func (tm *TopologyManager) FindFastestPaths(chain, tokenIn, tokenOut string, maxResults int) []*ArbitragePath {
	// Start with 2 hops and increase until we find paths
	for hops := 2; hops <= 4; hops++ {
		paths := tm.FindAllPaths(chain, tokenIn, tokenOut, hops)
		if len(paths) > 0 {
			// Filter to only paths with exactly this many hops
			var filtered []*ArbitragePath
			for _, p := range paths {
				if p.HopCount == hops {
					filtered = append(filtered, p)
				}
			}
			if len(filtered) > 0 {
				if maxResults > 0 && len(filtered) > maxResults {
					return filtered[:maxResults]
				}
				return filtered
			}
		}
	}
	return nil
}

// GetPathWeight calculates the total weight of a path using connection weights
func (tm *TopologyManager) GetPathWeight(nodeIDs []string) float64 {
	if len(nodeIDs) < 2 {
		return 0
	}

	tm.mu.RLock()
	defer tm.mu.RUnlock()

	totalWeight := 0.0
	validConnections := 0

	for i := 0; i < len(nodeIDs)-1; i++ {
		conn := tm.connections.GetConnectionByPair(nodeIDs[i], nodeIDs[i+1])
		if conn != nil {
			conn.mu.RLock()
			totalWeight += conn.Weight * conn.Strength
			conn.mu.RUnlock()
			validConnections++
		}
	}

	if validConnections == 0 {
		return 0
	}

	return totalWeight / float64(validConnections)
}

// GetPoolsForToken returns all pool addresses for a token on a chain
func (tm *TopologyManager) GetPoolsForToken(chain, tokenAddress string) []string {
	tm.mu.RLock()
	defer tm.mu.RUnlock()

	var result []string
	for _, poolID := range tm.tokenToPools[tokenAddress] {
		pool := tm.nodes.GetNode(poolID)
		if pool != nil {
			pool.mu.RLock()
			if pool.Chain == chain {
				result = append(result, pool.Address)
			}
			pool.mu.RUnlock()
		}
	}
	return result
}

// GetConnectedTokens returns all tokens reachable from a given token in one hop
func (tm *TopologyManager) GetConnectedTokens(chain, tokenAddress string) []string {
	tm.mu.RLock()
	defer tm.mu.RUnlock()

	tokenSet := make(map[string]bool)

	for _, poolID := range tm.tokenToPools[tokenAddress] {
		pool := tm.nodes.GetNode(poolID)
		if pool == nil {
			continue
		}

		pool.mu.RLock()
		if pool.Chain == chain {
			if pool.Token0 != tokenAddress {
				tokenSet[pool.Token0] = true
			}
			if pool.Token1 != tokenAddress {
				tokenSet[pool.Token1] = true
			}
		}
		pool.mu.RUnlock()
	}

	result := make([]string, 0, len(tokenSet))
	for token := range tokenSet {
		result = append(result, token)
	}
	return result
}

// HasCycle checks if the graph has cycles from a given starting node
func (tm *TopologyManager) HasCycle(startNodeID string) bool {
	tm.mu.RLock()
	defer tm.mu.RUnlock()

	visited := make(map[string]bool)
	recStack := make(map[string]bool)

	return tm.hasCycleUtil(startNodeID, visited, recStack)
}

// hasCycleUtil is a helper for cycle detection using DFS
func (tm *TopologyManager) hasCycleUtil(nodeID string, visited, recStack map[string]bool) bool {
	visited[nodeID] = true
	recStack[nodeID] = true

	for _, neighbor := range tm.poolGraph[nodeID] {
		if !visited[neighbor] {
			if tm.hasCycleUtil(neighbor, visited, recStack) {
				return true
			}
		} else if recStack[neighbor] {
			return true
		}
	}

	recStack[nodeID] = false
	return false
}

// GetStats returns topology statistics
func (tm *TopologyManager) GetStats() map[string]interface{} {
	tm.mu.RLock()
	defer tm.mu.RUnlock()

	uniqueTokens := len(tm.tokenToPools)
	totalPools := 0
	for _, pools := range tm.tokenToPools {
		totalPools += len(pools)
	}

	totalEdges := 0
	for _, edges := range tm.poolGraph {
		totalEdges += len(edges)
	}

	return map[string]interface{}{
		"unique_tokens":    uniqueTokens,
		"pool_count":       len(tm.poolGraph),
		"edge_count":       totalEdges / 2, // Undirected
		"paths_found":      tm.pathsFound,
		"paths_from_cache": tm.pathsFromCache,
		"cycles_detected":  tm.cyclesDetected,
		"cache_size":       len(tm.pathCache),
		"last_rebuild":     tm.lastRebuildTime,
	}
}

// ClearCache clears the path cache
func (tm *TopologyManager) ClearCache() {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	tm.pathCache = make(map[string]*CachedPath)
}

// Internal helpers

// getPoolsWithToken returns pool node IDs containing a token on a specific chain
func (tm *TopologyManager) getPoolsWithToken(chain, tokenAddress string) []string {
	var result []string
	for _, poolID := range tm.tokenToPools[tokenAddress] {
		pool := tm.nodes.GetNode(poolID)
		if pool != nil {
			pool.mu.RLock()
			if pool.Chain == chain {
				result = append(result, poolID)
			}
			pool.mu.RUnlock()
		}
	}
	return result
}

// buildPath constructs an ArbitragePath from node IDs and token path
func (tm *TopologyManager) buildPath(chain string, nodeIDs, tokenPath []string) *ArbitragePath {
	if len(nodeIDs) == 0 {
		return nil
	}

	poolAddrs := make([]string, len(nodeIDs))
	dexes := make([]string, len(nodeIDs))
	totalWeight := 0.0
	totalConfidence := 0.0
	totalLifeForce := 0.0

	for i, nodeID := range nodeIDs {
		node := tm.nodes.GetNode(nodeID)
		if node == nil {
			return nil
		}

		node.mu.RLock()
		poolAddrs[i] = node.Address
		dexes[i] = node.DEX
		totalConfidence += node.Confidence
		totalLifeForce += node.LifeForce
		node.mu.RUnlock()

		// Get connection weight
		if i > 0 {
			conn := tm.connections.GetConnectionByPair(nodeIDs[i-1], nodeID)
			if conn != nil {
				conn.mu.RLock()
				totalWeight += conn.Weight * conn.Strength
				conn.mu.RUnlock()
			}
		}
	}

	numNodes := float64(len(nodeIDs))
	// Divide by (numNodes-1) not numNodes, since there are N-1 connections
	// between N nodes. Avoids systematically underestimating path weight.
	numConnections := numNodes - 1
	if numConnections < 1 {
		numConnections = 1
	}

	return &ArbitragePath{
		ID:          fmt.Sprintf("%s:%d", chain, time.Now().UnixNano()),
		Chain:       chain,
		NodeIDs:     nodeIDs,
		PoolAddrs:   poolAddrs,
		TokenPath:   tokenPath,
		DEXes:       dexes,
		HopCount:    len(nodeIDs),
		TotalWeight: totalWeight / numConnections,
		Confidence:  totalConfidence / numNodes,
		LifeForce:   totalLifeForce / numNodes,
		IsTriangle:  len(tokenPath) > 0 && tokenPath[0] == tokenPath[len(tokenPath)-1],
		CreatedAt:   time.Now(),
	}
}

// calculatePathScore calculates a composite score for path ranking
func (tm *TopologyManager) calculatePathScore(path *ArbitragePath) float64 {
	// Scoring factors:
	// 1. Connection weight (40%) - Higher is better
	// 2. Average confidence (30%) - Higher is better
	// 3. Average life force (20%) - Higher is better
	// 4. Hop count penalty (10%) - Fewer hops is better

	weightScore := (path.TotalWeight + 1) / 2 // Normalize -1..1 to 0..1
	confidenceScore := path.Confidence
	lifeForceScore := path.LifeForce
	hopPenalty := 1.0 - (float64(path.HopCount-1) * 0.1) // Each hop after first reduces score
	if hopPenalty < 0.5 {
		hopPenalty = 0.5
	}

	return weightScore*0.4 + confidenceScore*0.3 + lifeForceScore*0.2 + hopPenalty*0.1
}

// EstimatePathProfit estimates potential profit for a path given input amount
// This is a rough estimate - actual profit requires real-time price data
func (tm *TopologyManager) EstimatePathProfit(path *ArbitragePath, amountIn decimal.Decimal) decimal.Decimal {
	if path == nil || len(path.NodeIDs) < 2 {
		return decimal.Zero
	}

	// Base estimate on brain metrics
	// Real profit calculation happens in detector with actual prices
	brainScore := tm.calculatePathScore(path)

	// Higher brain score suggests more reliable paths
	// Estimate 0.1% - 2% profit based on score
	minProfitPct := decimal.NewFromFloat(0.001) // 0.1%
	maxProfitPct := decimal.NewFromFloat(0.02)  // 2%

	profitPct := minProfitPct.Add(
		maxProfitPct.Sub(minProfitPct).Mul(decimal.NewFromFloat(brainScore)),
	)

	return amountIn.Mul(profitPct)
}

// GetTopPaths returns the highest-scored paths across all token pairs
func (tm *TopologyManager) GetTopPaths(chain string, limit int) []*ArbitragePath {
	tm.mu.RLock()
	defer tm.mu.RUnlock()

	// Use priority queue to find top paths
	h := &PathHeap{}
	heap.Init(h)

	// Iterate through cached paths
	for _, cached := range tm.pathCache {
		if cached.Path.Chain == chain {
			score := tm.calculatePathScore(cached.Path)
			heap.Push(h, &PathScore{Path: cached.Path, Score: score})
		}
	}

	// Extract top N
	result := make([]*ArbitragePath, 0, limit)
	for h.Len() > 0 && len(result) < limit {
		ps := heap.Pop(h).(*PathScore)
		result = append(result, ps.Path)
	}

	return result
}

// FindCrossChainPaths finds arbitrage paths spanning multiple chains via bridges
// This requires bridge token information and is more complex
func (tm *TopologyManager) FindCrossChainPaths(chainA, chainB, tokenIn string, maxHops int) []*ArbitragePath {
	// Cross-chain paths require:
	// 1. Find path on chainA from tokenIn to bridge token (USDC, WETH, etc.)
	// 2. Bridge to chainB
	// 3. Find path on chainB back to tokenIn equivalent

	// This is a placeholder for cross-chain logic
	// Full implementation requires bridge integration
	return nil
}

// NeedsRebuild checks if the graph needs rebuilding
func (tm *TopologyManager) NeedsRebuild(interval time.Duration) bool {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	return time.Since(tm.lastRebuildTime) > interval
}
