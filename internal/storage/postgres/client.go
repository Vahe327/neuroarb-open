package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	_ "github.com/lib/pq"

	"neuroarb/internal/config"
	"neuroarb/internal/keyvault"
	"neuroarb/pkg/logger"
)

var (
	ErrDatabaseNotInitialized = errors.New("database not initialized")
	ErrRecordNotFound         = errors.New("record not found")
)

// Client is a PostgreSQL database client
type Client struct {
	db     *sql.DB
	config *config.PostgresConfig
	mu     sync.RWMutex
}

// NewClient creates a new PostgreSQL client
func NewClient(cfg *config.PostgresConfig) (*Client, error) {
	if cfg == nil {
		return nil, errors.New("postgres config is nil")
	}

	// Get password from environment
	password := os.Getenv(cfg.PasswordEnv)

	// Build connection string
	connStr := fmt.Sprintf(
		"host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
		cfg.Host, cfg.Port, cfg.User, password, cfg.Database, cfg.SSLMode,
	)

	// Open database
	db, err := sql.Open("postgres", connStr)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// Configure connection pool
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)

	// Test connection
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	client := &Client{
		db:     db,
		config: cfg,
	}

	// Run migrations
	if err := client.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to run migrations: %w", err)
	}

	logger.Info("PostgreSQL client initialized",
		logger.String("host", cfg.Host),
		logger.Int("port", cfg.Port),
		logger.String("database", cfg.Database),
	)

	return client, nil
}

// migrate runs database migrations
func (c *Client) migrate() error {
	migrations := []string{
		// EXISTING TABLES (from SQLite)

		// Settings table
		`CREATE TABLE IF NOT EXISTS settings (
			key VARCHAR(255) PRIMARY KEY,
			value TEXT NOT NULL,
			type VARCHAR(50) NOT NULL DEFAULT 'string',
			description TEXT,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,

		// Whitelist table
		`CREATE TABLE IF NOT EXISTS whitelist (
			id SERIAL PRIMARY KEY,
			chain VARCHAR(20) NOT NULL,
			address VARCHAR(100) NOT NULL,
			symbol VARCHAR(20),
			name VARCHAR(100),
			added_by VARCHAR(100),
			reason TEXT,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(chain, address)
		)`,

		// Blacklist table
		`CREATE TABLE IF NOT EXISTS blacklist (
			id SERIAL PRIMARY KEY,
			chain VARCHAR(20) NOT NULL,
			address VARCHAR(100) NOT NULL,
			symbol VARCHAR(20),
			name VARCHAR(100),
			reason TEXT NOT NULL,
			severity VARCHAR(20) DEFAULT 'high',
			added_by VARCHAR(100),
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(chain, address)
		)`,

		// Wallets table
		`CREATE TABLE IF NOT EXISTS wallets (
			id SERIAL PRIMARY KEY,
			chain VARCHAR(20) NOT NULL UNIQUE,
			address VARCHAR(100) NOT NULL,
			encrypted_key TEXT NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,

		// Balancer vault token cache (per chain)
		`CREATE TABLE IF NOT EXISTS balancer_vault_tokens (
			chain VARCHAR(20) NOT NULL,
			token_address VARCHAR(100) NOT NULL,
			first_seen TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			last_seen TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (chain, token_address)
		)`,

		// Withdrawals history table
		`CREATE TABLE IF NOT EXISTS withdrawals (
			id SERIAL PRIMARY KEY,
			chain VARCHAR(20) NOT NULL,
			token VARCHAR(100) NOT NULL,
			amount VARCHAR(100) NOT NULL,
			to_address VARCHAR(100) NOT NULL,
			tx_hash VARCHAR(100),
			status VARCHAR(20) NOT NULL DEFAULT 'pending',
			error TEXT,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,

		// Users table
		`CREATE TABLE IF NOT EXISTS users (
			id SERIAL PRIMARY KEY,
			username VARCHAR(100) NOT NULL UNIQUE,
			email VARCHAR(255) UNIQUE,
			password_hash TEXT NOT NULL,
			role VARCHAR(20) DEFAULT 'user',
			is_active BOOLEAN DEFAULT true,
			last_login TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,

		// V2 tables

		// All pools from all DEXes
		`CREATE TABLE IF NOT EXISTS pools (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			chain VARCHAR(20) NOT NULL,
			dex VARCHAR(50) NOT NULL,
			pool_address VARCHAR(100) NOT NULL,
			token0_address VARCHAR(100) NOT NULL,
			token1_address VARCHAR(100) NOT NULL,
			token0_symbol VARCHAR(30),
			token1_symbol VARCHAR(30),
			token0_decimals SMALLINT DEFAULT 18,
			token1_decimals SMALLINT DEFAULT 18,
			reserve0 NUMERIC(78,0),
			reserve1 NUMERIC(78,0),
			liquidity_usd NUMERIC(30,2),
			fee_bps SMALLINT DEFAULT 30,
			is_active BOOLEAN DEFAULT true,
			is_honeypot BOOLEAN DEFAULT false,
			honeypot_checked_at TIMESTAMP,
			last_updated TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(chain, pool_address)
		)`,

		// Arbitrage pairs (intersections between DEXes)
		`CREATE TABLE IF NOT EXISTS arbitrage_pairs (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			chain VARCHAR(20) NOT NULL,
			token0_address VARCHAR(100) NOT NULL,
			token1_address VARCHAR(100) NOT NULL,
			token0_symbol VARCHAR(30),
			token1_symbol VARCHAR(30),
			dexes JSONB NOT NULL,
			dex_count SMALLINT NOT NULL,
			priority SMALLINT DEFAULT 100,
			total_opportunities INTEGER DEFAULT 0,
			last_opportunity_at TIMESTAMP,
			avg_spread_bps INTEGER DEFAULT 0,
			max_spread_bps INTEGER DEFAULT 0,
			total_profit_usd NUMERIC(20,2) DEFAULT 0,
			is_active BOOLEAN DEFAULT true,
			last_scanned TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(chain, token0_address, token1_address)
		)`,

		// Triangular arbitrage routes
		`CREATE TABLE IF NOT EXISTS triangular_routes (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			chain VARCHAR(20) NOT NULL,
			token_a_address VARCHAR(100) NOT NULL,
			token_b_address VARCHAR(100) NOT NULL,
			token_c_address VARCHAR(100) NOT NULL,
			token_a_symbol VARCHAR(30),
			token_b_symbol VARCHAR(30),
			token_c_symbol VARCHAR(30),
			dex_a_to_b VARCHAR(50) NOT NULL,
			dex_b_to_c VARCHAR(50) NOT NULL,
			dex_c_to_a VARCHAR(50) NOT NULL,
			priority SMALLINT DEFAULT 100,
			total_opportunities INTEGER DEFAULT 0,
			last_opportunity_at TIMESTAMP,
			avg_profit_pct NUMERIC(10,4) DEFAULT 0,
			is_active BOOLEAN DEFAULT true,
			last_scanned TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(chain, token_a_address, token_b_address, token_c_address, dex_a_to_b, dex_b_to_c, dex_c_to_a)
		)`,

		// Execution history (for PostgreSQL, detailed version)
		`CREATE TABLE IF NOT EXISTS execution_history (
			id SERIAL PRIMARY KEY,
			opportunity_id VARCHAR(100) NOT NULL,
			chain VARCHAR(20) NOT NULL,
			type VARCHAR(20) DEFAULT 'direct',
			token0_address VARCHAR(100),
			token1_address VARCHAR(100),
			buy_dex VARCHAR(50),
			sell_dex VARCHAR(50),
			tx_hash VARCHAR(100),
			status VARCHAR(20) NOT NULL,
			amount_in NUMERIC(78,0),
			amount_out NUMERIC(78,0),
			expected_profit_usd NUMERIC(20,2),
			actual_profit_usd NUMERIC(20,2),
			gas_cost_usd NUMERIC(20,2),
			spread_bps INTEGER,
			error TEXT,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,

		// DEX registry
		`CREATE TABLE IF NOT EXISTS dex_registry (
			id SERIAL PRIMARY KEY,
			chain VARCHAR(20) NOT NULL,
			name VARCHAR(50) NOT NULL,
			type VARCHAR(20) NOT NULL,
			router_address VARCHAR(100),
			factory_address VARCHAR(100),
			quoter_address VARCHAR(100),
			fee_bps SMALLINT DEFAULT 30,
			is_active BOOLEAN DEFAULT true,
			priority SMALLINT DEFAULT 50,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(chain, name)
		)`,

		// Wallet balances (real-time balance tracking)
		`CREATE TABLE IF NOT EXISTS balances (
			id SERIAL PRIMARY KEY,
			chain VARCHAR(20) NOT NULL,
			wallet_address VARCHAR(100) NOT NULL,
			token_address VARCHAR(100) NOT NULL,
			token_symbol VARCHAR(30) NOT NULL,
			balance NUMERIC(78,0) NOT NULL DEFAULT 0,
			decimals SMALLINT NOT NULL DEFAULT 18,
			price_usd NUMERIC(30,18) DEFAULT 0,
			balance_usd NUMERIC(30,2) DEFAULT 0,
			last_synced TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(chain, wallet_address, token_address)
		)`,

		// INDEXES

		// Pools indexes
		`CREATE INDEX IF NOT EXISTS idx_pools_chain_dex ON pools(chain, dex)`,
		`CREATE INDEX IF NOT EXISTS idx_pools_tokens ON pools(chain, token0_address, token1_address)`,
		`CREATE INDEX IF NOT EXISTS idx_pools_liquidity ON pools(chain, liquidity_usd DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_pools_active ON pools(is_active) WHERE is_active = true`,

		// Pair-pool mapping: which pools service each cross-DEX pair
		`CREATE TABLE IF NOT EXISTS pair_pools (
			chain VARCHAR(50) NOT NULL,
			pair_key VARCHAR(255) NOT NULL,
			pool_address VARCHAR(255) NOT NULL,
			pool_index BIGINT NOT NULL,
			dex VARCHAR(100) NOT NULL,
			pool_type SMALLINT NOT NULL DEFAULT 0,
			fee_bps SMALLINT DEFAULT 0,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (chain, pair_key, pool_address)
		)`,

		// Arbitrage pairs indexes
		`CREATE INDEX IF NOT EXISTS idx_arb_pairs_chain ON arbitrage_pairs(chain)`,
		`CREATE INDEX IF NOT EXISTS idx_arb_pairs_priority ON arbitrage_pairs(chain, priority)`,
		`CREATE INDEX IF NOT EXISTS idx_arb_pairs_active ON arbitrage_pairs(is_active) WHERE is_active = true`,
		`CREATE INDEX IF NOT EXISTS idx_arb_pairs_dex_count ON arbitrage_pairs(dex_count DESC)`,

		// Pair-pool indexes
		`CREATE INDEX IF NOT EXISTS idx_pair_pools_pair_key ON pair_pools(chain, pair_key)`,
		`CREATE INDEX IF NOT EXISTS idx_pair_pools_pool_index ON pair_pools(pool_index)`,

		// Triangular routes indexes
		`CREATE INDEX IF NOT EXISTS idx_tri_routes_chain ON triangular_routes(chain)`,
		`CREATE INDEX IF NOT EXISTS idx_tri_routes_priority ON triangular_routes(chain, priority)`,

		// Execution history indexes
		`CREATE INDEX IF NOT EXISTS idx_exec_hist_chain ON execution_history(chain)`,
		`CREATE INDEX IF NOT EXISTS idx_exec_hist_created ON execution_history(created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_exec_hist_status ON execution_history(status)`,

		// Whitelist/Blacklist indexes
		`CREATE INDEX IF NOT EXISTS idx_whitelist_chain ON whitelist(chain)`,
		`CREATE INDEX IF NOT EXISTS idx_blacklist_chain ON blacklist(chain)`,

		// Withdrawals indexes
		`CREATE INDEX IF NOT EXISTS idx_withdrawals_chain ON withdrawals(chain)`,
		`CREATE INDEX IF NOT EXISTS idx_withdrawals_status ON withdrawals(status)`,

		// Balances indexes
		`CREATE INDEX IF NOT EXISTS idx_balances_chain ON balances(chain)`,
		`CREATE INDEX IF NOT EXISTS idx_balances_wallet ON balances(chain, wallet_address)`,
		`CREATE INDEX IF NOT EXISTS idx_balances_updated ON balances(last_synced DESC)`,

		// TOKEN ICONS

		// Token icons cache table
		`CREATE TABLE IF NOT EXISTS token_icons (
			id SERIAL PRIMARY KEY,
			chain VARCHAR(20) NOT NULL,
			address VARCHAR(100) NOT NULL,
			icon_data BYTEA NOT NULL,
			content_type VARCHAR(50) NOT NULL DEFAULT 'image/png',
			source_url TEXT,
			etag VARCHAR(255),
			last_modified VARCHAR(255),
			size_bytes INTEGER NOT NULL DEFAULT 0,
			fetched_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(chain, address)
		)`,

		// Token icons indexes
		`CREATE INDEX IF NOT EXISTS idx_token_icons_chain ON token_icons(chain)`,
		`CREATE INDEX IF NOT EXISTS idx_token_icons_fetched ON token_icons(fetched_at)`,

		// HONEYPOT CHECKER

		// Token honeypot check results
		`CREATE TABLE IF NOT EXISTS token_checks (
			id BIGSERIAL PRIMARY KEY,
			token_address VARCHAR(42) NOT NULL,
			chain VARCHAR(20) NOT NULL,
			is_honeypot BOOLEAN NOT NULL DEFAULT false,
			can_buy BOOLEAN NOT NULL DEFAULT true,
			can_sell BOOLEAN NOT NULL DEFAULT true,
			buy_tax_bps SMALLINT NOT NULL DEFAULT 0,
			sell_tax_bps SMALLINT NOT NULL DEFAULT 0,
			risk_score SMALLINT NOT NULL DEFAULT 0,
			reason TEXT NOT NULL DEFAULT '',
			checked_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(chain, token_address)
		)`,

		// Token checks indexes
		`CREATE INDEX IF NOT EXISTS idx_token_checks_honeypot ON token_checks(chain, is_honeypot)`,
		`CREATE INDEX IF NOT EXISTS idx_token_checks_checked ON token_checks(checked_at)`,

		// Pool token address indexes for honeypot scanner (LOWER for case-insensitive queries)
		`CREATE INDEX IF NOT EXISTS idx_pools_token0_lower ON pools(chain, LOWER(token0_address))`,
		`CREATE INDEX IF NOT EXISTS idx_pools_token1_lower ON pools(chain, LOWER(token1_address))`,

		// Add honeypot detail columns to pools (IF NOT EXISTS — safe for re-runs)
		`DO $$ BEGIN
			ALTER TABLE pools ADD COLUMN honeypot_reason TEXT DEFAULT '';
		EXCEPTION WHEN duplicate_column THEN NULL; END $$`,
		`DO $$ BEGIN
			ALTER TABLE pools ADD COLUMN buy_tax_bps SMALLINT DEFAULT 0;
		EXCEPTION WHEN duplicate_column THEN NULL; END $$`,
		`DO $$ BEGIN
			ALTER TABLE pools ADD COLUMN sell_tax_bps SMALLINT DEFAULT 0;
		EXCEPTION WHEN duplicate_column THEN NULL; END $$`,
	}

	for i, migration := range migrations {
		if _, err := c.db.Exec(migration); err != nil {
			return fmt.Errorf("migration %d failed: %w", i, err)
		}
	}

	logger.Info("PostgreSQL migrations completed")
	return nil
}

// Close closes the database connection
func (c *Client) Close() error {
	if c.db != nil {
		return c.db.Close()
	}
	return nil
}

// DB returns the underlying database connection
func (c *Client) DB() *sql.DB {
	return c.db
}

// Exec executes a query without returning rows
func (c *Client) Exec(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	return c.db.ExecContext(ctx, query, args...)
}

// Query executes a query that returns rows
func (c *Client) Query(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	return c.db.QueryContext(ctx, query, args...)
}

// QueryRow executes a query that returns a single row
func (c *Client) QueryRow(ctx context.Context, query string, args ...interface{}) *sql.Row {
	return c.db.QueryRowContext(ctx, query, args...)
}

// Transaction executes a function within a transaction
func (c *Client) Transaction(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}

	if err := fn(tx); err != nil {
		if rbErr := tx.Rollback(); rbErr != nil {
			return fmt.Errorf("transaction failed: %w, rollback failed: %v", err, rbErr)
		}
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	return nil
}

// Ping checks the database connection
func (c *Client) Ping(ctx context.Context) error {
	return c.db.PingContext(ctx)
}

// Stats returns database statistics
func (c *Client) Stats() sql.DBStats {
	return c.db.Stats()
}

// GetSettingsStorage returns a settings storage using this client's database
func (c *Client) GetSettingsStorage() (*SettingsStorage, error) {
	return NewSettingsStorage(c.db)
}

// GetUserStorage returns a user storage using this client's database
func (c *Client) GetUserStorage() (*UserStorage, error) {
	return NewUserStorage(c.db)
}

// WalletRecord represents a wallet record from database
type WalletRecord struct {
	ID           int64
	Chain        string
	Address      string
	EncryptedKey string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// GetWallets returns all stored wallets
func (c *Client) GetWallets() ([]WalletRecord, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	rows, err := c.db.Query(`
		SELECT id, chain, address, encrypted_key, created_at, updated_at
		FROM wallets
		ORDER BY chain
	`)
	if err != nil {
		return nil, fmt.Errorf("failed to query wallets: %w", err)
	}
	defer rows.Close()

	var wallets []WalletRecord
	for rows.Next() {
		var w WalletRecord
		if err := rows.Scan(&w.ID, &w.Chain, &w.Address, &w.EncryptedKey, &w.CreatedAt, &w.UpdatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan wallet: %w", err)
		}
		wallets = append(wallets, w)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error: %w", err)
	}

	return wallets, nil
}

// GetWallet returns a wallet for specific chain
func (c *Client) GetWallet(chain string) (*WalletRecord, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var w WalletRecord
	err := c.db.QueryRow(`
		SELECT id, chain, address, encrypted_key, created_at, updated_at
		FROM wallets
		WHERE chain = $1
	`, chain).Scan(&w.ID, &w.Chain, &w.Address, &w.EncryptedKey, &w.CreatedAt, &w.UpdatedAt)

	if err == sql.ErrNoRows {
		return nil, ErrRecordNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get wallet: %w", err)
	}

	return &w, nil
}

// SaveWallet saves or updates a wallet
func (c *Client) SaveWallet(chain, address, encryptedKey string) error {
	if !keyvault.IsSealed(encryptedKey) {
		return ErrPlaintextKey
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	_, err := c.db.Exec(`
		INSERT INTO wallets (chain, address, encrypted_key, created_at, updated_at)
		VALUES ($1, $2, $3, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT(chain) DO UPDATE SET
			address = EXCLUDED.address,
			encrypted_key = EXCLUDED.encrypted_key,
			updated_at = CURRENT_TIMESTAMP
	`, chain, address, encryptedKey)

	if err != nil {
		return fmt.Errorf("failed to save wallet: %w", err)
	}

	return nil
}

// DeleteWallet deletes a wallet
func (c *Client) DeleteWallet(chain string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	_, err := c.db.Exec("DELETE FROM wallets WHERE chain = $1", chain)
	if err != nil {
		return fmt.Errorf("failed to delete wallet: %w", err)
	}

	return nil
}

// WithdrawalRecord represents a withdrawal record
type WithdrawalRecord struct {
	ID        int64
	Chain     string
	Token     string
	Amount    string
	ToAddress string
	TxHash    string
	Status    string
	Error     string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// SaveWithdrawal saves a withdrawal request
func (c *Client) SaveWithdrawal(chain, token, amount, toAddress string) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var id int64
	err := c.db.QueryRow(`
		INSERT INTO withdrawals (chain, token, amount, to_address, status, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 'pending', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		RETURNING id
	`, chain, token, amount, toAddress).Scan(&id)

	if err != nil {
		return 0, fmt.Errorf("failed to save withdrawal: %w", err)
	}

	return id, nil
}

// UpdateWithdrawal updates withdrawal status
func (c *Client) UpdateWithdrawal(id int64, txHash, status, errMsg string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	_, err := c.db.Exec(`
		UPDATE withdrawals
		SET tx_hash = $1, status = $2, error = $3, updated_at = CURRENT_TIMESTAMP
		WHERE id = $4
	`, txHash, status, errMsg, id)

	if err != nil {
		return fmt.Errorf("failed to update withdrawal: %w", err)
	}

	return nil
}

// GetWithdrawals returns withdrawal history
func (c *Client) GetWithdrawals(chain string, limit int) ([]WithdrawalRecord, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var query string
	var args []interface{}

	if chain != "" {
		query = `
			SELECT id, chain, token, amount, to_address, COALESCE(tx_hash, ''), status, COALESCE(error, ''), created_at, updated_at
			FROM withdrawals
			WHERE chain = $1
			ORDER BY created_at DESC
			LIMIT $2
		`
		args = []interface{}{chain, limit}
	} else {
		query = `
			SELECT id, chain, token, amount, to_address, COALESCE(tx_hash, ''), status, COALESCE(error, ''), created_at, updated_at
			FROM withdrawals
			ORDER BY created_at DESC
			LIMIT $1
		`
		args = []interface{}{limit}
	}

	rows, err := c.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query withdrawals: %w", err)
	}
	defer rows.Close()

	var withdrawals []WithdrawalRecord
	for rows.Next() {
		var w WithdrawalRecord
		if err := rows.Scan(&w.ID, &w.Chain, &w.Token, &w.Amount, &w.ToAddress, &w.TxHash, &w.Status, &w.Error, &w.CreatedAt, &w.UpdatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan withdrawal: %w", err)
		}
		withdrawals = append(withdrawals, w)
	}

	return withdrawals, nil
}

// Cleanup removes old records based on retention policy
func (c *Client) Cleanup(ctx context.Context, retentionDays int) error {
	cutoff := time.Now().AddDate(0, 0, -retentionDays)

	// Cleanup execution history
	result, err := c.db.ExecContext(ctx,
		"DELETE FROM execution_history WHERE created_at < $1",
		cutoff,
	)
	if err != nil {
		return fmt.Errorf("failed to cleanup execution_history: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		logger.Warn("Failed to get rows affected in cleanup",
			logger.Err(err),
		)
	} else if rows > 0 {
		logger.Info("Cleaned up old execution history",
			logger.Int64("deleted", rows),
		)
	}

	return nil
}
