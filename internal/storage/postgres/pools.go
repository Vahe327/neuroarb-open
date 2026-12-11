package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/shopspring/decimal"
	"neuroarb/pkg/logger"
)

// Pool represents a pool record from database
type Pool struct {
	ID                string          `json:"id"`
	Chain             string          `json:"chain"`
	DEX               string          `json:"dex"`
	PoolAddress       string          `json:"pool_address"`
	Token0Address     string          `json:"token0_address"`
	Token1Address     string          `json:"token1_address"`
	Token0Symbol      string          `json:"token0_symbol"`
	Token1Symbol      string          `json:"token1_symbol"`
	Token0Decimals    int             `json:"token0_decimals"`
	Token1Decimals    int             `json:"token1_decimals"`
	Reserve0          decimal.Decimal `json:"reserve0"`
	Reserve1          decimal.Decimal `json:"reserve1"`
	LiquidityUSD      decimal.Decimal `json:"liquidity_usd"`
	FeeBps            int             `json:"fee_bps"`
	IsActive          bool            `json:"is_active"`
	IsHoneypot        bool            `json:"is_honeypot"`
	HoneypotCheckedAt *time.Time      `json:"honeypot_checked_at"`
	HoneypotReason    string          `json:"honeypot_reason"`
	BuyTaxBps         int             `json:"buy_tax_bps"`
	SellTaxBps        int             `json:"sell_tax_bps"`
	LastUpdated       time.Time       `json:"last_updated"`
	CreatedAt         time.Time       `json:"created_at"`
}

// ArbitragePair represents an arbitrage pair (intersection between DEXes)
type ArbitragePair struct {
	ID                 string          `json:"id"`
	Chain              string          `json:"chain"`
	Token0Address      string          `json:"token0_address"`
	Token1Address      string          `json:"token1_address"`
	Token0Symbol       string          `json:"token0_symbol"`
	Token1Symbol       string          `json:"token1_symbol"`
	DEXes              []string        `json:"dexes"`
	DEXCount           int             `json:"dex_count"`
	Priority           int             `json:"priority"`
	TotalOpportunities int             `json:"total_opportunities"`
	LastOpportunityAt  *time.Time      `json:"last_opportunity_at"`
	AvgSpreadBps       int             `json:"avg_spread_bps"`
	MaxSpreadBps       int             `json:"max_spread_bps"`
	TotalProfitUSD     decimal.Decimal `json:"total_profit_usd"`
	IsActive           bool            `json:"is_active"`
	LastScanned        *time.Time      `json:"last_scanned"`
	CreatedAt          time.Time       `json:"created_at"`
	UpdatedAt          time.Time       `json:"updated_at"`
}

// PoolRepository handles pool operations in PostgreSQL
type PoolRepository struct {
	db *sql.DB
}

// NewPoolRepository creates a new pool repository
func NewPoolRepository(db *sql.DB) *PoolRepository {
	return &PoolRepository{db: db}
}

// UpsertPool inserts or updates a pool
func (r *PoolRepository) UpsertPool(ctx context.Context, pool *Pool) error {
	query := `
		INSERT INTO pools (
			chain, dex, pool_address, token0_address, token1_address,
			token0_symbol, token1_symbol, token0_decimals, token1_decimals,
			reserve0, reserve1, liquidity_usd, fee_bps, is_active, last_updated
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, CURRENT_TIMESTAMP)
		ON CONFLICT (chain, pool_address) DO UPDATE SET
			dex = EXCLUDED.dex,
			token0_symbol = EXCLUDED.token0_symbol,
			token1_symbol = EXCLUDED.token1_symbol,
			reserve0 = EXCLUDED.reserve0,
			reserve1 = EXCLUDED.reserve1,
			liquidity_usd = EXCLUDED.liquidity_usd,
			fee_bps = EXCLUDED.fee_bps,
			is_active = CASE WHEN pools.is_honeypot = true THEN pools.is_active ELSE EXCLUDED.is_active END,
			last_updated = CURRENT_TIMESTAMP
	`
	_, err := r.db.ExecContext(ctx, query,
		pool.Chain, pool.DEX, pool.PoolAddress,
		pool.Token0Address, pool.Token1Address,
		pool.Token0Symbol, pool.Token1Symbol,
		pool.Token0Decimals, pool.Token1Decimals,
		pool.Reserve0.String(), pool.Reserve1.String(),
		pool.LiquidityUSD.String(), pool.FeeBps, pool.IsActive,
	)
	return err
}

// UpsertPoolsBatch inserts or updates multiple pools in a batch.
// Pools are sorted by (chain, pool_address) to acquire row locks in consistent
// order, preventing deadlocks. Large batches are split into chunks of 500 rows
// to minimize lock duration.
func (r *PoolRepository) UpsertPoolsBatch(ctx context.Context, pools []*Pool) error {
	if len(pools) == 0 {
		return nil
	}

	// Sort by (chain, pool_address) to prevent deadlocks — consistent lock order
	sort.Slice(pools, func(i, j int) bool {
		if pools[i].Chain != pools[j].Chain {
			return pools[i].Chain < pools[j].Chain
		}
		return pools[i].PoolAddress < pools[j].PoolAddress
	})

	// Process in sub-batches of 500 to minimize lock duration
	const maxBatch = 500
	for i := 0; i < len(pools); i += maxBatch {
		end := i + maxBatch
		if end > len(pools) {
			end = len(pools)
		}
		if err := r.upsertPoolsChunk(ctx, pools[i:end]); err != nil {
			return fmt.Errorf("chunk %d-%d: %w", i, end, err)
		}
	}

	logger.Debug("Upserted pools batch",
		logger.Int("count", len(pools)),
	)
	return nil
}

// upsertPoolsChunk handles a single sub-batch within its own transaction.
func (r *PoolRepository) upsertPoolsChunk(ctx context.Context, pools []*Pool) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO pools (
			chain, dex, pool_address, token0_address, token1_address,
			token0_symbol, token1_symbol, token0_decimals, token1_decimals,
			reserve0, reserve1, liquidity_usd, fee_bps, is_active, last_updated
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, CURRENT_TIMESTAMP)
		ON CONFLICT (chain, pool_address) DO UPDATE SET
			dex = EXCLUDED.dex,
			token0_symbol = EXCLUDED.token0_symbol,
			token1_symbol = EXCLUDED.token1_symbol,
			reserve0 = EXCLUDED.reserve0,
			reserve1 = EXCLUDED.reserve1,
			liquidity_usd = EXCLUDED.liquidity_usd,
			fee_bps = EXCLUDED.fee_bps,
			is_active = CASE WHEN pools.is_honeypot = true THEN pools.is_active ELSE EXCLUDED.is_active END,
			last_updated = CURRENT_TIMESTAMP
	`)
	if err != nil {
		return fmt.Errorf("prepare statement: %w", err)
	}
	defer stmt.Close()

	for _, pool := range pools {
		_, err := stmt.ExecContext(ctx,
			pool.Chain, pool.DEX, pool.PoolAddress,
			pool.Token0Address, pool.Token1Address,
			pool.Token0Symbol, pool.Token1Symbol,
			pool.Token0Decimals, pool.Token1Decimals,
			pool.Reserve0.String(), pool.Reserve1.String(),
			pool.LiquidityUSD.String(), pool.FeeBps, pool.IsActive,
		)
		if err != nil {
			return fmt.Errorf("insert pool %s: %w", pool.PoolAddress, err)
		}
	}

	return tx.Commit()
}

// GetPoolsByChain returns all pools for a chain
func (r *PoolRepository) GetPoolsByChain(ctx context.Context, chain string) ([]*Pool, error) {
	query := `
		SELECT id, chain, dex, pool_address, token0_address, token1_address,
			   COALESCE(token0_symbol, ''), COALESCE(token1_symbol, ''),
			   COALESCE(token0_decimals, 18), COALESCE(token1_decimals, 18),
			   COALESCE(reserve0, 0), COALESCE(reserve1, 0),
			   COALESCE(liquidity_usd, 0), COALESCE(fee_bps, 30),
			   is_active, COALESCE(is_honeypot, false),
			   honeypot_checked_at, COALESCE(honeypot_reason, ''), COALESCE(buy_tax_bps, 0), COALESCE(sell_tax_bps, 0),
			   last_updated, created_at
		FROM pools
		WHERE chain = $1 AND is_active = true
		ORDER BY liquidity_usd DESC
	`
	return r.queryPools(ctx, query, chain)
}

// GetDistinctTokensByChainDex returns distinct token addresses for a chain and dex.
func (r *PoolRepository) GetDistinctTokensByChainDex(ctx context.Context, chain, dex string) ([]string, error) {
	query := `
		SELECT DISTINCT LOWER(token0_address) FROM pools WHERE chain = $1 AND dex = $2 AND is_active = true
		UNION
		SELECT DISTINCT LOWER(token1_address) FROM pools WHERE chain = $1 AND dex = $2 AND is_active = true
	`
	rows, err := r.db.QueryContext(ctx, query, chain, dex)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tokens []string
	for rows.Next() {
		var addr string
		if scanErr := rows.Scan(&addr); scanErr != nil {
			return nil, scanErr
		}
		tokens = append(tokens, addr)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tokens, nil
}

// GetDistinctTokensByChain returns all distinct token addresses for a chain.
func (r *PoolRepository) GetDistinctTokensByChain(ctx context.Context, chain string) ([]string, error) {
	query := `
		SELECT LOWER(token0_address) FROM pools WHERE chain = $1 AND is_active = true
		UNION
		SELECT LOWER(token1_address) FROM pools WHERE chain = $1 AND is_active = true
	`
	rows, err := r.db.QueryContext(ctx, query, chain)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tokens []string
	for rows.Next() {
		var addr string
		if scanErr := rows.Scan(&addr); scanErr != nil {
			return nil, scanErr
		}
		tokens = append(tokens, addr)
	}
	return tokens, rows.Err()
}

// GetPoolsByChainAndDEX returns pools for a specific chain and DEX
func (r *PoolRepository) GetPoolsByChainAndDEX(ctx context.Context, chain, dex string) ([]*Pool, error) {
	query := `
		SELECT id, chain, dex, pool_address, token0_address, token1_address,
			   COALESCE(token0_symbol, ''), COALESCE(token1_symbol, ''),
			   COALESCE(token0_decimals, 18), COALESCE(token1_decimals, 18),
			   COALESCE(reserve0, 0), COALESCE(reserve1, 0),
			   COALESCE(liquidity_usd, 0), COALESCE(fee_bps, 30),
			   is_active, COALESCE(is_honeypot, false),
			   honeypot_checked_at, COALESCE(honeypot_reason, ''), COALESCE(buy_tax_bps, 0), COALESCE(sell_tax_bps, 0),
			   last_updated, created_at
		FROM pools
		WHERE chain = $1 AND dex = $2 AND is_active = true
		ORDER BY liquidity_usd DESC
	`
	return r.queryPools(ctx, query, chain, dex)
}

// GetPoolsCount returns the number of pools by chain and dex
func (r *PoolRepository) GetPoolsCount(ctx context.Context, chain, dex string) (int, error) {
	var count int
	query := `SELECT COUNT(*) FROM pools WHERE chain = $1 AND dex = $2 AND is_active = true`
	err := r.db.QueryRowContext(ctx, query, chain, dex).Scan(&count)
	return count, err
}

// MarkPoolAsHoneypot marks a pool as honeypot
func (r *PoolRepository) MarkPoolAsHoneypot(ctx context.Context, chain, poolAddress string) error {
	query := `
		UPDATE pools
		SET is_honeypot = true, honeypot_checked_at = CURRENT_TIMESTAMP, is_active = false
		WHERE chain = $1 AND pool_address = $2
	`
	_, err := r.db.ExecContext(ctx, query, chain, poolAddress)
	return err
}

// DEXPoolStats holds per-DEX pool counts including honeypot stats
type DEXPoolStats struct {
	DEX           string
	TotalPools    int
	HoneypotPools int
	ActivePools   int
}

// GetDEXPoolStats returns per-DEX pool counts with honeypot breakdown for a chain
func (r *PoolRepository) GetDEXPoolStats(ctx context.Context, chain string) ([]DEXPoolStats, error) {
	query := `
		SELECT dex,
			   COUNT(*) AS total_pools,
			   COUNT(*) FILTER (WHERE is_honeypot = true) AS honeypot_pools,
			   COUNT(*) FILTER (WHERE is_active = true) AS active_pools
		FROM pools
		WHERE chain = $1
		GROUP BY dex
		ORDER BY total_pools DESC
	`
	rows, err := r.db.QueryContext(ctx, query, chain)
	if err != nil {
		return nil, fmt.Errorf("get dex pool stats: %w", err)
	}
	defer rows.Close()

	var stats []DEXPoolStats
	for rows.Next() {
		var s DEXPoolStats
		if err := rows.Scan(&s.DEX, &s.TotalPools, &s.HoneypotPools, &s.ActivePools); err != nil {
			return nil, fmt.Errorf("scan dex pool stats: %w", err)
		}
		stats = append(stats, s)
	}
	return stats, rows.Err()
}

// MarkPoolsByTokenAsHoneypot marks all active pools containing a honeypot token as inactive.
// Returns the number of pools affected.
func (r *PoolRepository) MarkPoolsByTokenAsHoneypot(ctx context.Context, chain, tokenAddress, reason string, buyTaxBps, sellTaxBps int) (int64, error) {
	query := `
		UPDATE pools
		SET is_honeypot = true,
			is_active = false,
			honeypot_checked_at = CURRENT_TIMESTAMP,
			honeypot_reason = $3,
			buy_tax_bps = $4,
			sell_tax_bps = $5
		WHERE chain = $1
		  AND (LOWER(token0_address) = LOWER($2) OR LOWER(token1_address) = LOWER($2))
		  AND is_active = true
	`
	result, err := r.db.ExecContext(ctx, query, chain, tokenAddress, reason, buyTaxBps, sellTaxBps)
	if err != nil {
		return 0, fmt.Errorf("mark pools by token as honeypot: %w", err)
	}
	return result.RowsAffected()
}

// GetPoolByTokens returns a pool by chain, dex, and token addresses (checks both directions)
func (r *PoolRepository) GetPoolByTokens(ctx context.Context, chain, dex, token0, token1 string) (*Pool, error) {
	query := `
		SELECT id, chain, dex, pool_address, token0_address, token1_address,
			   COALESCE(token0_symbol, ''), COALESCE(token1_symbol, ''),
			   COALESCE(token0_decimals, 18), COALESCE(token1_decimals, 18),
			   COALESCE(reserve0, 0), COALESCE(reserve1, 0),
			   COALESCE(liquidity_usd, 0), COALESCE(fee_bps, 30),
			   is_active, COALESCE(is_honeypot, false),
			   honeypot_checked_at, COALESCE(honeypot_reason, ''), COALESCE(buy_tax_bps, 0), COALESCE(sell_tax_bps, 0),
			   last_updated, created_at
		FROM pools
		WHERE chain = $1 AND dex = $2 AND is_active = true
		AND (
			(LOWER(token0_address) = LOWER($3) AND LOWER(token1_address) = LOWER($4))
			OR
			(LOWER(token0_address) = LOWER($4) AND LOWER(token1_address) = LOWER($3))
		)
		LIMIT 1
	`

	p := &Pool{}
	var reserve0Str, reserve1Str, liquidityStr string
	err := r.db.QueryRowContext(ctx, query, chain, dex, token0, token1).Scan(
		&p.ID, &p.Chain, &p.DEX, &p.PoolAddress,
		&p.Token0Address, &p.Token1Address,
		&p.Token0Symbol, &p.Token1Symbol,
		&p.Token0Decimals, &p.Token1Decimals,
		&reserve0Str, &reserve1Str, &liquidityStr, &p.FeeBps,
		&p.IsActive, &p.IsHoneypot,
		&p.HoneypotCheckedAt, &p.HoneypotReason, &p.BuyTaxBps, &p.SellTaxBps,
		&p.LastUpdated, &p.CreatedAt,
	)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("query pool by tokens: %w", err)
	}

	var decErr error
	if p.Reserve0, decErr = decimal.NewFromString(reserve0Str); decErr != nil {
		logger.Warn("Failed to parse reserve0 decimal",
			logger.String("pool", p.PoolAddress),
			logger.String("value", reserve0Str),
			logger.Err(decErr),
		)
	}
	if p.Reserve1, decErr = decimal.NewFromString(reserve1Str); decErr != nil {
		logger.Warn("Failed to parse reserve1 decimal",
			logger.String("pool", p.PoolAddress),
			logger.String("value", reserve1Str),
			logger.Err(decErr),
		)
	}
	if p.LiquidityUSD, decErr = decimal.NewFromString(liquidityStr); decErr != nil {
		logger.Warn("Failed to parse liquidity_usd decimal",
			logger.String("pool", p.PoolAddress),
			logger.String("value", liquidityStr),
			logger.Err(decErr),
		)
	}

	return p, nil
}

// GetPoolByAddress returns a pool by chain and pool address
func (r *PoolRepository) GetPoolByAddress(ctx context.Context, chain, poolAddress string) (*Pool, error) {
	query := `
		SELECT id, chain, dex, pool_address, token0_address, token1_address,
			   COALESCE(token0_symbol, ''), COALESCE(token1_symbol, ''),
			   COALESCE(token0_decimals, 18), COALESCE(token1_decimals, 18),
			   COALESCE(reserve0, 0), COALESCE(reserve1, 0),
			   COALESCE(liquidity_usd, 0), COALESCE(fee_bps, 30),
			   is_active, COALESCE(is_honeypot, false),
			   honeypot_checked_at, COALESCE(honeypot_reason, ''), COALESCE(buy_tax_bps, 0), COALESCE(sell_tax_bps, 0),
			   last_updated, created_at
		FROM pools
		WHERE chain = $1 AND LOWER(pool_address) = LOWER($2)
		LIMIT 1
	`

	p := &Pool{}
	var reserve0Str, reserve1Str, liquidityStr string
	err := r.db.QueryRowContext(ctx, query, chain, poolAddress).Scan(
		&p.ID, &p.Chain, &p.DEX, &p.PoolAddress,
		&p.Token0Address, &p.Token1Address,
		&p.Token0Symbol, &p.Token1Symbol,
		&p.Token0Decimals, &p.Token1Decimals,
		&reserve0Str, &reserve1Str, &liquidityStr, &p.FeeBps,
		&p.IsActive, &p.IsHoneypot,
		&p.HoneypotCheckedAt, &p.HoneypotReason, &p.BuyTaxBps, &p.SellTaxBps,
		&p.LastUpdated, &p.CreatedAt,
	)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("query pool by address: %w", err)
	}

	var decErr error
	if p.Reserve0, decErr = decimal.NewFromString(reserve0Str); decErr != nil {
		logger.Warn("Failed to parse reserve0 decimal",
			logger.String("pool", p.PoolAddress),
			logger.String("value", reserve0Str),
			logger.Err(decErr),
		)
	}
	if p.Reserve1, decErr = decimal.NewFromString(reserve1Str); decErr != nil {
		logger.Warn("Failed to parse reserve1 decimal",
			logger.String("pool", p.PoolAddress),
			logger.String("value", reserve1Str),
			logger.Err(decErr),
		)
	}
	if p.LiquidityUSD, decErr = decimal.NewFromString(liquidityStr); decErr != nil {
		logger.Warn("Failed to parse liquidity_usd decimal",
			logger.String("pool", p.PoolAddress),
			logger.String("value", liquidityStr),
			logger.Err(decErr),
		)
	}

	return p, nil
}

// GetTopBaseTokens returns the most common tokens in pools (those appearing in many pools).
// These are used as base tokens for honeypot checking.
func (r *PoolRepository) GetTopBaseTokens(ctx context.Context, chain string, minPools int) ([]string, error) {
	query := `
		SELECT token, SUM(cnt) AS total FROM (
			SELECT LOWER(token0_address) AS token, COUNT(*) AS cnt
			FROM pools WHERE chain = $1 GROUP BY LOWER(token0_address)
			UNION ALL
			SELECT LOWER(token1_address), COUNT(*)
			FROM pools WHERE chain = $1 GROUP BY LOWER(token1_address)
		) t GROUP BY token HAVING SUM(cnt) >= $2 ORDER BY total DESC
	`
	rows, err := r.db.QueryContext(ctx, query, chain, minPools)
	if err != nil {
		return nil, fmt.Errorf("get top base tokens: %w", err)
	}
	defer rows.Close()

	var tokens []string
	for rows.Next() {
		var token string
		var total int
		if err := rows.Scan(&token, &total); err != nil {
			return nil, err
		}
		tokens = append(tokens, token)
	}
	return tokens, rows.Err()
}

// queryPools is a helper to query and scan pools
func (r *PoolRepository) queryPools(ctx context.Context, query string, args ...interface{}) ([]*Pool, error) {
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query pools: %w", err)
	}
	defer rows.Close()

	var pools []*Pool
	for rows.Next() {
		p := &Pool{}
		var reserve0Str, reserve1Str, liquidityStr string
		err := rows.Scan(
			&p.ID, &p.Chain, &p.DEX, &p.PoolAddress,
			&p.Token0Address, &p.Token1Address,
			&p.Token0Symbol, &p.Token1Symbol,
			&p.Token0Decimals, &p.Token1Decimals,
			&reserve0Str, &reserve1Str, &liquidityStr, &p.FeeBps,
			&p.IsActive, &p.IsHoneypot,
			&p.HoneypotCheckedAt, &p.HoneypotReason, &p.BuyTaxBps, &p.SellTaxBps,
			&p.LastUpdated, &p.CreatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("scan pool: %w", err)
		}
		var decErr error
		if p.Reserve0, decErr = decimal.NewFromString(reserve0Str); decErr != nil {
			logger.Warn("Failed to parse reserve0 decimal in queryPools",
				logger.String("pool", p.PoolAddress),
				logger.String("value", reserve0Str),
				logger.Err(decErr),
			)
		}
		if p.Reserve1, decErr = decimal.NewFromString(reserve1Str); decErr != nil {
			logger.Warn("Failed to parse reserve1 decimal in queryPools",
				logger.String("pool", p.PoolAddress),
				logger.String("value", reserve1Str),
				logger.Err(decErr),
			)
		}
		if p.LiquidityUSD, decErr = decimal.NewFromString(liquidityStr); decErr != nil {
			logger.Warn("Failed to parse liquidity_usd decimal in queryPools",
				logger.String("pool", p.PoolAddress),
				logger.String("value", liquidityStr),
				logger.Err(decErr),
			)
		}
		pools = append(pools, p)
	}

	return pools, nil
}

// Arbitrage Pairs Repository

// ArbitragePairRepository handles arbitrage pair operations
type ArbitragePairRepository struct {
	db *sql.DB
}

// NewArbitragePairRepository creates a new arbitrage pair repository
func NewArbitragePairRepository(db *sql.DB) *ArbitragePairRepository {
	return &ArbitragePairRepository{db: db}
}

// UpsertArbitragePair inserts or updates an arbitrage pair
func (r *ArbitragePairRepository) UpsertArbitragePair(ctx context.Context, pair *ArbitragePair) error {
	dexesJSON, err := json.Marshal(pair.DEXes)
	if err != nil {
		return fmt.Errorf("marshal dexes: %w", err)
	}

	query := `
		INSERT INTO arbitrage_pairs (
			chain, token0_address, token1_address, token0_symbol, token1_symbol,
			dexes, dex_count, priority, is_active, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, CURRENT_TIMESTAMP)
		ON CONFLICT (chain, token0_address, token1_address) DO UPDATE SET
			token0_symbol = EXCLUDED.token0_symbol,
			token1_symbol = EXCLUDED.token1_symbol,
			dexes = EXCLUDED.dexes,
			dex_count = EXCLUDED.dex_count,
			is_active = EXCLUDED.is_active,
			updated_at = CURRENT_TIMESTAMP
	`
	_, err = r.db.ExecContext(ctx, query,
		pair.Chain, pair.Token0Address, pair.Token1Address,
		pair.Token0Symbol, pair.Token1Symbol,
		dexesJSON, pair.DEXCount, pair.Priority, pair.IsActive,
	)
	return err
}

// GetArbitragePairsByPriority returns arbitrage pairs ordered by priority
func (r *ArbitragePairRepository) GetArbitragePairsByPriority(ctx context.Context, chain string, maxPriority int, limit int) ([]*ArbitragePair, error) {
	query := `
		SELECT id, chain, token0_address, token1_address,
			   COALESCE(token0_symbol, ''), COALESCE(token1_symbol, ''),
			   dexes, dex_count, priority,
			   total_opportunities, last_opportunity_at,
			   avg_spread_bps, max_spread_bps, COALESCE(total_profit_usd, 0),
			   is_active, last_scanned, created_at, updated_at
		FROM arbitrage_pairs
		WHERE chain = $1 AND priority <= $2 AND is_active = true
		ORDER BY priority ASC, total_opportunities DESC
		LIMIT $3
	`
	return r.queryPairs(ctx, query, chain, maxPriority, limit)
}

// GetAllArbitragePairs returns all arbitrage pairs for a chain
func (r *ArbitragePairRepository) GetAllArbitragePairs(ctx context.Context, chain string) ([]*ArbitragePair, error) {
	query := `
		SELECT id, chain, token0_address, token1_address,
			   COALESCE(token0_symbol, ''), COALESCE(token1_symbol, ''),
			   dexes, dex_count, priority,
			   total_opportunities, last_opportunity_at,
			   avg_spread_bps, max_spread_bps, COALESCE(total_profit_usd, 0),
			   is_active, last_scanned, created_at, updated_at
		FROM arbitrage_pairs
		WHERE chain = $1 AND is_active = true
		ORDER BY priority ASC
	`
	return r.queryPairs(ctx, query, chain)
}

// UpdatePairPriority updates the priority of an arbitrage pair
func (r *ArbitragePairRepository) UpdatePairPriority(ctx context.Context, id string, priority int) error {
	query := `UPDATE arbitrage_pairs SET priority = $1, updated_at = CURRENT_TIMESTAMP WHERE id = $2`
	_, err := r.db.ExecContext(ctx, query, priority, id)
	return err
}

// RecordOpportunity records an arbitrage opportunity for a pair
func (r *ArbitragePairRepository) RecordOpportunity(ctx context.Context, id string, spreadBps int, profitUSD decimal.Decimal) error {
	query := `
		UPDATE arbitrage_pairs SET
			total_opportunities = total_opportunities + 1,
			last_opportunity_at = CURRENT_TIMESTAMP,
			avg_spread_bps = (avg_spread_bps * total_opportunities + $2) / (total_opportunities + 1),
			max_spread_bps = GREATEST(max_spread_bps, $2),
			total_profit_usd = total_profit_usd + $3,
			priority = CASE
				WHEN $3 > 10 THEN 1
				WHEN $3 > 5 THEN 5
				WHEN $3 > 1 THEN 10
				ELSE priority
			END,
			updated_at = CURRENT_TIMESTAMP
		WHERE id = $1
	`
	_, err := r.db.ExecContext(ctx, query, id, spreadBps, profitUSD.String())
	return err
}

// UpdateLastScanned updates the last scanned time for a pair
func (r *ArbitragePairRepository) UpdateLastScanned(ctx context.Context, id string) error {
	query := `UPDATE arbitrage_pairs SET last_scanned = CURRENT_TIMESTAMP WHERE id = $1`
	_, err := r.db.ExecContext(ctx, query, id)
	return err
}

// GetPairsCount returns the number of arbitrage pairs
func (r *ArbitragePairRepository) GetPairsCount(ctx context.Context, chain string) (int, error) {
	var count int
	query := `SELECT COUNT(*) FROM arbitrage_pairs WHERE chain = $1 AND is_active = true`
	err := r.db.QueryRowContext(ctx, query, chain).Scan(&count)
	return count, err
}

// queryPairs is a helper to query and scan arbitrage pairs
func (r *ArbitragePairRepository) queryPairs(ctx context.Context, query string, args ...interface{}) ([]*ArbitragePair, error) {
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query pairs: %w", err)
	}
	defer rows.Close()

	var pairs []*ArbitragePair
	for rows.Next() {
		p := &ArbitragePair{}
		var dexesJSON []byte
		var profitStr string
		err := rows.Scan(
			&p.ID, &p.Chain, &p.Token0Address, &p.Token1Address,
			&p.Token0Symbol, &p.Token1Symbol,
			&dexesJSON, &p.DEXCount, &p.Priority,
			&p.TotalOpportunities, &p.LastOpportunityAt,
			&p.AvgSpreadBps, &p.MaxSpreadBps, &profitStr,
			&p.IsActive, &p.LastScanned, &p.CreatedAt, &p.UpdatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("scan pair: %w", err)
		}
		if err := json.Unmarshal(dexesJSON, &p.DEXes); err != nil {
			logger.Warn("Failed to unmarshal dexes JSON in queryPairs",
				logger.String("pair_id", p.ID),
				logger.Err(err),
			)
		}
		var decErr error
		if p.TotalProfitUSD, decErr = decimal.NewFromString(profitStr); decErr != nil {
			logger.Warn("Failed to parse total_profit_usd decimal",
				logger.String("pair_id", p.ID),
				logger.String("value", profitStr),
				logger.Err(decErr),
			)
		}
		pairs = append(pairs, p)
	}

	return pairs, nil
}

// Pair-Pool Mapping Repository

// PairPool represents a pool participating in a cross-DEX pair.
type PairPool struct {
	Chain       string `json:"chain"`
	PairKey     string `json:"pair_key"` // "0xlower_0xhigher"
	PoolAddress string `json:"pool_address"`
	PoolIndex   int64  `json:"pool_index"`
	DEX         string `json:"dex"`
	PoolType    int    `json:"pool_type"`
	FeeBps      int    `json:"fee_bps"`
}

// CrossDEXPairRow holds the result of FindCrossDEXPairs SQL query.
type CrossDEXPairRow struct {
	TokenA    string   `json:"token_a"`
	TokenB    string   `json:"token_b"`
	DEXes     []string `json:"dexes"`
	DEXCount  int      `json:"dex_count"`
	PoolCount int      `json:"pool_count"`
}

// UpsertPairPoolsBatch inserts or updates pair_pools records in a batch.
// Sorted by (chain, pair_key, pool_address) to prevent deadlocks.
func (r *PoolRepository) UpsertPairPoolsBatch(ctx context.Context, pairPools []*PairPool) error {
	if len(pairPools) == 0 {
		return nil
	}

	// Sort to prevent deadlocks — consistent lock order
	sort.Slice(pairPools, func(i, j int) bool {
		if pairPools[i].Chain != pairPools[j].Chain {
			return pairPools[i].Chain < pairPools[j].Chain
		}
		if pairPools[i].PairKey != pairPools[j].PairKey {
			return pairPools[i].PairKey < pairPools[j].PairKey
		}
		return pairPools[i].PoolAddress < pairPools[j].PoolAddress
	})

	// Process in sub-batches of 500
	const maxBatch = 500
	for i := 0; i < len(pairPools); i += maxBatch {
		end := i + maxBatch
		if end > len(pairPools) {
			end = len(pairPools)
		}
		if err := r.upsertPairPoolsChunk(ctx, pairPools[i:end]); err != nil {
			return fmt.Errorf("pair_pools chunk %d-%d: %w", i, end, err)
		}
	}

	logger.Debug("Upserted pair_pools batch",
		logger.Int("count", len(pairPools)),
	)
	return nil
}

// upsertPairPoolsChunk handles a single sub-batch within its own transaction.
func (r *PoolRepository) upsertPairPoolsChunk(ctx context.Context, pairPools []*PairPool) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin pair_pools transaction: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO pair_pools (chain, pair_key, pool_address, pool_index, dex, pool_type, fee_bps)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (chain, pair_key, pool_address) DO UPDATE SET
			pool_index = EXCLUDED.pool_index,
			dex = EXCLUDED.dex,
			pool_type = EXCLUDED.pool_type,
			fee_bps = EXCLUDED.fee_bps
	`)
	if err != nil {
		return fmt.Errorf("prepare pair_pools statement: %w", err)
	}
	defer stmt.Close()

	for _, pp := range pairPools {
		if _, err := stmt.ExecContext(ctx,
			pp.Chain, pp.PairKey, pp.PoolAddress,
			pp.PoolIndex, pp.DEX, pp.PoolType, pp.FeeBps,
		); err != nil {
			return fmt.Errorf("insert pair_pool %s/%s: %w", pp.PairKey, pp.PoolAddress, err)
		}
	}

	return tx.Commit()
}

// FindCrossDEXPairs finds token pairs available on 2+ distinct DEXes.
// Uses LEAST/GREATEST for order-independent matching.
func (r *PoolRepository) FindCrossDEXPairs(ctx context.Context, chain string) ([]CrossDEXPairRow, error) {
	query := `
		SELECT token_a, token_b,
			   array_agg(DISTINCT dex ORDER BY dex) AS dexes,
			   COUNT(DISTINCT dex) AS dex_count,
			   COUNT(*) AS pool_count
		FROM (
			SELECT LEAST(LOWER(token0_address), LOWER(token1_address)) AS token_a,
				   GREATEST(LOWER(token0_address), LOWER(token1_address)) AS token_b,
				   dex
			FROM pools
			WHERE chain = $1 AND is_active = true AND COALESCE(is_honeypot, false) = false
		) sub
		GROUP BY token_a, token_b
		HAVING COUNT(DISTINCT dex) >= 2
		ORDER BY dex_count DESC, pool_count DESC
	`
	rows, err := r.db.QueryContext(ctx, query, chain)
	if err != nil {
		return nil, fmt.Errorf("find cross-DEX pairs: %w", err)
	}
	defer rows.Close()

	var results []CrossDEXPairRow
	for rows.Next() {
		var row CrossDEXPairRow
		var dexesRaw []byte
		if err := rows.Scan(&row.TokenA, &row.TokenB, &dexesRaw, &row.DEXCount, &row.PoolCount); err != nil {
			return nil, fmt.Errorf("scan cross-DEX pair: %w", err)
		}
		// Parse PostgreSQL text array format: {val1,val2,...}
		dexStr := string(dexesRaw)
		if len(dexStr) >= 2 && dexStr[0] == '{' && dexStr[len(dexStr)-1] == '}' {
			inner := dexStr[1 : len(dexStr)-1]
			if inner != "" {
				for _, d := range splitPgArray(inner) {
					row.DEXes = append(row.DEXes, d)
				}
			}
		}
		results = append(results, row)
	}
	return results, rows.Err()
}

// splitPgArray splits a PostgreSQL array inner string (without braces) by comma.
// Handles quoted values like "uniswap_v2","sushiswap".
func splitPgArray(s string) []string {
	var result []string
	var current []byte
	inQuote := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch == '"':
			inQuote = !inQuote
		case ch == ',' && !inQuote:
			result = append(result, string(current))
			current = current[:0]
		default:
			current = append(current, ch)
		}
	}
	if len(current) > 0 {
		result = append(result, string(current))
	}
	return result
}
