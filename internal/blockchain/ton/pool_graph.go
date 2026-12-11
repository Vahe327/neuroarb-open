package ton

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

// POOL CONNECTION GRAPH - O(k) Arbitrage Detection
// Instead of checking all O(n²) pool pairs for arbitrage, we build a graph
// where pools are connected if they share a token. When a pool updates,
// we only check arbitrage opportunities involving that pool's connections.
// This reduces complexity from O(n²) to O(k) where k = pool's connection count.

// PoolNode represents a pool in the graph
type PoolNode struct {
	Address    string
	Token0     string
	Token1     string
	DEX        string
	Reserve0   decimal.Decimal
	Reserve1   decimal.Decimal
	LastUpdate time.Time

	// Connections to other pools (share at least one token)
	Connections map[string]*PoolConnection
}

// PoolConnection represents a connection between two pools
type PoolConnection struct {
	Pool        *PoolNode
	SharedToken string // The token they have in common
	// Direction indicates how tokens flow:
	// true = this pool's output feeds connected pool's input
	// false = reverse direction
	CanForward  bool
	CanBackward bool
}

// ArbitragePath represents a potential arbitrage route
type ArbitragePath struct {
	Pools       []string // Pool addresses in order
	Tokens      []string // Tokens traded at each step
	StartToken  string
	EstProfit   decimal.Decimal
	TotalVolume decimal.Decimal
}

// PoolGraph manages the pool connection graph
type PoolGraph struct {
	// Pool nodes indexed by address
	nodes   map[string]*PoolNode
	nodesMu sync.RWMutex

	// Token to pools mapping (which pools contain this token)
	tokenPools   map[string]map[string]bool // token -> set of pool addresses
	tokenPoolsMu sync.RWMutex

	// Pre-computed 2-hop and 3-hop paths for common tokens
	// These are the most likely arbitrage paths
	pathCache   map[string][]*PathTemplate // startToken -> list of path templates
	pathCacheMu sync.RWMutex

	// Stats (use atomic for concurrent access)
	updateCount    atomic.Uint64
	arbitrageCount atomic.Uint64

	// Output channel for detected opportunities
	opportunities chan *ArbitragePath
}

// PathTemplate is a pre-computed arbitrage path template
type PathTemplate struct {
	PoolAddresses []string
	Tokens        []string
	Hops          int
}

// NewPoolGraph creates a new pool connection graph
func NewPoolGraph() *PoolGraph {
	return &PoolGraph{
		nodes:         make(map[string]*PoolNode),
		tokenPools:    make(map[string]map[string]bool),
		pathCache:     make(map[string][]*PathTemplate),
		opportunities: make(chan *ArbitragePath, 10000),
	}
}

// AddPool adds a pool to the graph
func (g *PoolGraph) AddPool(address, token0, token1, dex string) {
	g.nodesMu.Lock()
	defer g.nodesMu.Unlock()

	// Create node if doesn't exist
	if _, exists := g.nodes[address]; !exists {
		g.nodes[address] = &PoolNode{
			Address:     address,
			Token0:      token0,
			Token1:      token1,
			DEX:         dex,
			Connections: make(map[string]*PoolConnection),
		}
	}

	// Update token -> pools mapping
	g.tokenPoolsMu.Lock()
	if g.tokenPools[token0] == nil {
		g.tokenPools[token0] = make(map[string]bool)
	}
	g.tokenPools[token0][address] = true

	if g.tokenPools[token1] == nil {
		g.tokenPools[token1] = make(map[string]bool)
	}
	g.tokenPools[token1][address] = true
	g.tokenPoolsMu.Unlock()

	// Build connections to other pools
	g.buildConnections(address)
}

// buildConnections creates connections between pools that share tokens
func (g *PoolGraph) buildConnections(poolAddr string) {
	node := g.nodes[poolAddr]
	if node == nil {
		return
	}

	g.tokenPoolsMu.RLock()
	defer g.tokenPoolsMu.RUnlock()

	// Find all pools that share token0 or token1
	sharedPools := make(map[string]string) // poolAddr -> shared token

	if pools, ok := g.tokenPools[node.Token0]; ok {
		for p := range pools {
			if p != poolAddr {
				sharedPools[p] = node.Token0
			}
		}
	}

	if pools, ok := g.tokenPools[node.Token1]; ok {
		for p := range pools {
			if p != poolAddr {
				sharedPools[p] = node.Token1
			}
		}
	}

	// Create bidirectional connections
	for connAddr, sharedToken := range sharedPools {
		connNode := g.nodes[connAddr]
		if connNode == nil {
			continue
		}

		// Determine flow directions
		// Can go forward: our output = their input
		// Can go backward: their output = our input
		canFwd, canBwd := g.determineFlowDirections(node, connNode, sharedToken)

		node.Connections[connAddr] = &PoolConnection{
			Pool:        connNode,
			SharedToken: sharedToken,
			CanForward:  canFwd,
			CanBackward: canBwd,
		}

		// Reverse connection
		connNode.Connections[poolAddr] = &PoolConnection{
			Pool:        node,
			SharedToken: sharedToken,
			CanForward:  canBwd, // Reversed
			CanBackward: canFwd,
		}
	}
}

// determineFlowDirections checks if tokens can flow between pools
func (g *PoolGraph) determineFlowDirections(from, to *PoolNode, sharedToken string) (canFwd, canBwd bool) {
	// Forward: swap in 'from' outputs sharedToken, 'to' accepts it as input
	// Backward: 'to' outputs sharedToken, 'from' accepts it

	fromOutputs := sharedToken == from.Token1 || sharedToken == from.Token0
	toAccepts := sharedToken == to.Token0 || sharedToken == to.Token1

	// For AMM pools, we can swap in either direction
	canFwd = fromOutputs && toAccepts
	canBwd = toAccepts && fromOutputs

	return canFwd, canBwd
}

// UpdatePoolReserves updates reserves and checks for arbitrage
func (g *PoolGraph) UpdatePoolReserves(address string, reserve0, reserve1 decimal.Decimal) {
	g.nodesMu.Lock()
	node, exists := g.nodes[address]
	if !exists {
		g.nodesMu.Unlock()
		return
	}

	node.Reserve0 = reserve0
	node.Reserve1 = reserve1
	node.LastUpdate = time.Now()
	g.updateCount.Add(1)
	g.nodesMu.Unlock()

	// Check arbitrage opportunities for this pool's connections
	g.checkArbitrageOpportunities(node)
}

// checkArbitrageOpportunities checks 2-hop and 3-hop paths through this pool
func (g *PoolGraph) checkArbitrageOpportunities(updatedPool *PoolNode) {
	g.nodesMu.RLock()
	defer g.nodesMu.RUnlock()

	// Check 2-hop triangular arbitrage
	g.check2HopArbitrage(updatedPool)

	// Check 3-hop arbitrage (if needed for more complex paths)
	g.check3HopArbitrage(updatedPool)
}

// check2HopArbitrage finds triangular arbitrage: A -> B -> A
func (g *PoolGraph) check2HopArbitrage(pool *PoolNode) {
	// For each connection, check if there's a profitable round trip
	for _, conn := range pool.Connections {
		if !conn.CanForward {
			continue
		}

		connPool := conn.Pool

		// Check if we can go back to original token
		for _, backConn := range connPool.Connections {
			if backConn.Pool.Address != pool.Address && backConn.CanForward {
				// Found potential path: pool -> connPool -> backConn.Pool -> ?
				// Check if backConn.Pool connects back to pool
				if finalConn, ok := backConn.Pool.Connections[pool.Address]; ok && finalConn.CanForward {
					// We have a triangle: pool -> connPool -> backConn.Pool -> pool
					profit := g.calculate3PoolProfit(pool, connPool, backConn.Pool)

					if profit.GreaterThan(decimal.NewFromFloat(0.001)) { // 0.1% min profit
						g.arbitrageCount.Add(1)

						select {
						case g.opportunities <- &ArbitragePath{
							Pools:      []string{pool.Address, connPool.Address, backConn.Pool.Address},
							StartToken: pool.Token0,
							EstProfit:  profit,
						}:
						default:
						}
					}
				}
			}
		}
	}
}

// check3HopArbitrage finds 4-pool paths: A -> B -> C -> D -> A
func (g *PoolGraph) check3HopArbitrage(pool *PoolNode) {
	// This is more expensive, so we limit it to high-value tokens
	// (TON, USDT, etc.)

	// For now, just check if this pool is part of any cached paths
	g.pathCacheMu.RLock()
	paths := g.pathCache[pool.Token0]
	g.pathCacheMu.RUnlock()

	for _, tmpl := range paths {
		// Check if our pool is in this path
		inPath := false
		for _, addr := range tmpl.PoolAddresses {
			if addr == pool.Address {
				inPath = true
				break
			}
		}

		if inPath {
			// Re-calculate profit for this path
			profit := g.calculatePathProfit(tmpl)

			if profit.GreaterThan(decimal.NewFromFloat(0.002)) { // 0.2% min for 3-hop
				select {
				case g.opportunities <- &ArbitragePath{
					Pools:      tmpl.PoolAddresses,
					Tokens:     tmpl.Tokens,
					StartToken: tmpl.Tokens[0],
					EstProfit:  profit,
				}:
				default:
				}
			}
		}
	}
}

// calculate3PoolProfit calculates estimated profit for 3-pool triangular arb
func (g *PoolGraph) calculate3PoolProfit(p1, p2, p3 *PoolNode) decimal.Decimal {
	// Using constant product formula: x * y = k
	// For each swap: output = (inputAmount * outputReserve) / (inputReserve + inputAmount)

	// Start with 1 unit of token
	amount := decimal.NewFromInt(1)

	// Pool 1: swap token0 -> token1
	if p1.Reserve0.IsZero() || p1.Reserve1.IsZero() {
		return decimal.Zero
	}
	out1 := g.calculateSwapOutput(amount, p1.Reserve0, p1.Reserve1)

	// Pool 2: continue with output from pool 1
	if p2.Reserve0.IsZero() || p2.Reserve1.IsZero() {
		return decimal.Zero
	}
	out2 := g.calculateSwapOutput(out1, p2.Reserve0, p2.Reserve1)

	// Pool 3: complete the triangle
	if p3.Reserve0.IsZero() || p3.Reserve1.IsZero() {
		return decimal.Zero
	}
	out3 := g.calculateSwapOutput(out2, p3.Reserve0, p3.Reserve1)

	// Profit = final output - initial input
	profit := out3.Sub(amount).Div(amount) // As percentage

	return profit
}

// calculateSwapOutput calculates output for constant product AMM
func (g *PoolGraph) calculateSwapOutput(amountIn, reserveIn, reserveOut decimal.Decimal) decimal.Decimal {
	if reserveIn.IsZero() {
		return decimal.Zero
	}

	// Fee is typically 0.3% for most DEXes
	fee := decimal.NewFromFloat(0.997)
	amountInWithFee := amountIn.Mul(fee)

	numerator := amountInWithFee.Mul(reserveOut)
	denominator := reserveIn.Add(amountInWithFee)

	if denominator.IsZero() {
		return decimal.Zero
	}

	return numerator.Div(denominator)
}

// calculatePathProfit calculates profit for a multi-hop path
func (g *PoolGraph) calculatePathProfit(path *PathTemplate) decimal.Decimal {
	if len(path.PoolAddresses) < 2 {
		return decimal.Zero
	}

	amount := decimal.NewFromInt(1)

	for _, poolAddr := range path.PoolAddresses {
		node := g.nodes[poolAddr]
		if node == nil || node.Reserve0.IsZero() || node.Reserve1.IsZero() {
			return decimal.Zero
		}

		amount = g.calculateSwapOutput(amount, node.Reserve0, node.Reserve1)
	}

	return amount.Sub(decimal.NewFromInt(1))
}

// BuildPathCache pre-computes common arbitrage paths for key tokens
func (g *PoolGraph) BuildPathCache(keyTokens []string) {
	g.pathCacheMu.Lock()
	defer g.pathCacheMu.Unlock()

	for _, token := range keyTokens {
		paths := g.findPathsForToken(token, 3) // max 3 hops
		g.pathCache[token] = paths
	}

	logger.Info("PoolGraph: Path cache built",
		logger.Int("key_tokens", len(keyTokens)),
		logger.Int("total_paths", g.countCachedPaths()),
	)
}

// findPathsForToken finds all arbitrage paths starting and ending with token
func (g *PoolGraph) findPathsForToken(token string, maxHops int) []*PathTemplate {
	g.nodesMu.RLock()
	defer g.nodesMu.RUnlock()

	g.tokenPoolsMu.RLock()
	startPools := g.tokenPools[token]
	g.tokenPoolsMu.RUnlock()

	var paths []*PathTemplate

	for poolAddr := range startPools {
		startNode := g.nodes[poolAddr]
		if startNode == nil {
			continue
		}

		// DFS to find paths back to starting token
		visited := make(map[string]bool)
		path := []string{poolAddr}
		tokens := []string{token}

		g.dfsPath(startNode, token, maxHops, visited, path, tokens, &paths)
	}

	return paths
}

// dfsPath performs DFS to find arbitrage paths
func (g *PoolGraph) dfsPath(
	current *PoolNode,
	targetToken string,
	remainingHops int,
	visited map[string]bool,
	path []string,
	tokens []string,
	results *[]*PathTemplate,
) {
	if remainingHops <= 0 {
		return
	}

	visited[current.Address] = true

	for connAddr, conn := range current.Connections {
		if visited[connAddr] {
			continue
		}

		// Check if we've found a path back to target token
		if conn.SharedToken == targetToken && len(path) >= 2 {
			// copy slices to avoid shared backing array corruption
			completePath := make([]string, len(path)+1)
			copy(completePath, path)
			completePath[len(path)] = connAddr

			completeTokens := make([]string, len(tokens)+1)
			copy(completeTokens, tokens)
			completeTokens[len(tokens)] = conn.SharedToken

			*results = append(*results, &PathTemplate{
				PoolAddresses: completePath,
				Tokens:        completeTokens,
				Hops:          len(completePath),
			})
			continue
		}

		// Continue DFS
		// copy slices to avoid shared backing array corruption
		newPath := make([]string, len(path)+1)
		copy(newPath, path)
		newPath[len(path)] = connAddr

		newTokens := make([]string, len(tokens)+1)
		copy(newTokens, tokens)
		newTokens[len(tokens)] = conn.SharedToken

		g.dfsPath(conn.Pool, targetToken, remainingHops-1, visited, newPath, newTokens, results)
	}

	visited[current.Address] = false
}

// countCachedPaths counts total cached paths
func (g *PoolGraph) countCachedPaths() int {
	count := 0
	for _, paths := range g.pathCache {
		count += len(paths)
	}
	return count
}

// GetOpportunities returns the channel for arbitrage opportunities
func (g *PoolGraph) GetOpportunities() <-chan *ArbitragePath {
	return g.opportunities
}

// GetStats returns graph statistics
func (g *PoolGraph) GetStats() map[string]interface{} {
	g.nodesMu.RLock()
	nodeCount := len(g.nodes)
	g.nodesMu.RUnlock()

	g.tokenPoolsMu.RLock()
	tokenCount := len(g.tokenPools)
	g.tokenPoolsMu.RUnlock()

	g.pathCacheMu.RLock()
	pathCount := g.countCachedPaths()
	g.pathCacheMu.RUnlock()

	totalConnections := 0
	g.nodesMu.RLock()
	for _, node := range g.nodes {
		totalConnections += len(node.Connections)
	}
	g.nodesMu.RUnlock()

	avgConnections := float64(0)
	if nodeCount > 0 {
		avgConnections = float64(totalConnections) / float64(nodeCount)
	}

	return map[string]interface{}{
		"pools":               nodeCount,
		"tokens":              tokenCount,
		"total_connections":   totalConnections,
		"avg_connections":     avgConnections,
		"cached_paths":        pathCount,
		"updates_processed":   g.updateCount.Load(),
		"opportunities_found": g.arbitrageCount.Load(),
	}
}

// Close cleans up resources
func (g *PoolGraph) Close() {
	close(g.opportunities)
}
