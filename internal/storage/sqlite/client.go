package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"neuroarb/internal/config"
	"neuroarb/pkg/logger"
)

var (
	ErrDatabaseNotInitialized = errors.New("database not initialized")
	ErrRecordNotFound         = errors.New("record not found")
)

// Client is a SQLite database client
type Client struct {
	db     *sql.DB
	config *config.SQLiteConfig
	mu     sync.RWMutex
}

// NewClient creates a new SQLite client
func NewClient(cfg *config.SQLiteConfig) (*Client, error) {
	if cfg == nil {
		return nil, errors.New("sqlite config is nil")
	}

	// Create directory if not exists
	dir := filepath.Dir(cfg.Path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create database directory: %w", err)
	}

	// Open database
	db, err := sql.Open("sqlite3", cfg.Path+"?_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// Test connection
	if err := db.Ping(); err != nil {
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

	logger.Info("SQLite client initialized",
		logger.String("path", cfg.Path),
	)

	return client, nil
}

// migrate runs database migrations
func (c *Client) migrate() error {
	migrations := []string{
		// Settings table
		`CREATE TABLE IF NOT EXISTS settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL,
			type TEXT NOT NULL DEFAULT 'string',
			description TEXT,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,

		// Whitelist table
		`CREATE TABLE IF NOT EXISTS whitelist (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			chain TEXT NOT NULL,
			address TEXT NOT NULL,
			symbol TEXT,
			name TEXT,
			added_by TEXT,
			reason TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(chain, address)
		)`,

		// Blacklist table
		`CREATE TABLE IF NOT EXISTS blacklist (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			chain TEXT NOT NULL,
			address TEXT NOT NULL,
			symbol TEXT,
			name TEXT,
			reason TEXT NOT NULL,
			severity TEXT DEFAULT 'high',
			added_by TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(chain, address)
		)`,

		// Trading pairs table
		`CREATE TABLE IF NOT EXISTS trading_pairs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			chain TEXT NOT NULL,
			token0 TEXT NOT NULL,
			token1 TEXT NOT NULL,
			dex TEXT NOT NULL,
			pool_address TEXT,
			enabled BOOLEAN DEFAULT true,
			min_liquidity_usd REAL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(chain, token0, token1, dex)
		)`,

		// Execution history (local cache)
		`CREATE TABLE IF NOT EXISTS execution_history (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			opportunity_id TEXT NOT NULL,
			chain TEXT NOT NULL,
			tx_hash TEXT,
			status TEXT NOT NULL,
			amount_in TEXT,
			amount_out TEXT,
			profit_usd REAL,
			gas_cost_usd REAL,
			error TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,

		// Index for faster queries
		`CREATE INDEX IF NOT EXISTS idx_whitelist_chain ON whitelist(chain)`,
		`CREATE INDEX IF NOT EXISTS idx_blacklist_chain ON blacklist(chain)`,
		`CREATE INDEX IF NOT EXISTS idx_execution_history_chain ON execution_history(chain)`,
		`CREATE INDEX IF NOT EXISTS idx_execution_history_created ON execution_history(created_at)`,

		// Wallets table
		`CREATE TABLE IF NOT EXISTS wallets (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			chain TEXT NOT NULL UNIQUE,
			address TEXT NOT NULL,
			encrypted_key TEXT NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,

		// Withdrawals history table
		`CREATE TABLE IF NOT EXISTS withdrawals (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			chain TEXT NOT NULL,
			token TEXT NOT NULL,
			amount TEXT NOT NULL,
			to_address TEXT NOT NULL,
			tx_hash TEXT,
			status TEXT NOT NULL DEFAULT 'pending',
			error TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_withdrawals_chain ON withdrawals(chain)`,
		`CREATE INDEX IF NOT EXISTS idx_withdrawals_status ON withdrawals(status)`,
	}

	for _, migration := range migrations {
		if _, err := c.db.Exec(migration); err != nil {
			return fmt.Errorf("migration failed: %w", err)
		}
	}

	logger.Info("SQLite migrations completed")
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
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.db.ExecContext(ctx, query, args...)
}

// Query executes a query that returns rows
func (c *Client) Query(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.db.QueryContext(ctx, query, args...)
}

// QueryRow executes a query that returns a single row
func (c *Client) QueryRow(ctx context.Context, query string, args ...interface{}) *sql.Row {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.db.QueryRowContext(ctx, query, args...)
}

// Transaction executes a function within a transaction
func (c *Client) Transaction(ctx context.Context, fn func(*sql.Tx) error) error {
	c.mu.Lock()
	defer c.mu.Unlock()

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

// Vacuum performs database vacuum
func (c *Client) Vacuum(ctx context.Context) error {
	_, err := c.db.ExecContext(ctx, "VACUUM")
	return err
}

// Cleanup removes old records based on retention policy
func (c *Client) Cleanup(ctx context.Context, retentionDays int) error {
	cutoff := time.Now().AddDate(0, 0, -retentionDays)

	// Cleanup execution history
	result, err := c.db.ExecContext(ctx,
		"DELETE FROM execution_history WHERE created_at < ?",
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

// Migrate runs database migrations (public wrapper for external callers)
func (c *Client) Migrate(ctx context.Context) error {
	return c.migrate()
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
		var createdAt, updatedAt string
		if err := rows.Scan(&w.ID, &w.Chain, &w.Address, &w.EncryptedKey, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan wallet: %w", err)
		}
		w.CreatedAt, _ = time.Parse("2006-01-02 15:04:05", createdAt)
		w.UpdatedAt, _ = time.Parse("2006-01-02 15:04:05", updatedAt)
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
	var createdAt, updatedAt string
	err := c.db.QueryRow(`
		SELECT id, chain, address, encrypted_key, created_at, updated_at
		FROM wallets
		WHERE chain = ?
	`, chain).Scan(&w.ID, &w.Chain, &w.Address, &w.EncryptedKey, &createdAt, &updatedAt)

	if err == sql.ErrNoRows {
		return nil, ErrRecordNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get wallet: %w", err)
	}

	w.CreatedAt, _ = time.Parse("2006-01-02 15:04:05", createdAt)
	w.UpdatedAt, _ = time.Parse("2006-01-02 15:04:05", updatedAt)

	return &w, nil
}

// SaveWallet saves or updates a wallet
func (c *Client) SaveWallet(chain, address, encryptedKey string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	_, err := c.db.Exec(`
		INSERT INTO wallets (chain, address, encrypted_key, created_at, updated_at)
		VALUES (?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT(chain) DO UPDATE SET
			address = excluded.address,
			encrypted_key = excluded.encrypted_key,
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

	_, err := c.db.Exec("DELETE FROM wallets WHERE chain = ?", chain)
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

	result, err := c.db.Exec(`
		INSERT INTO withdrawals (chain, token, amount, to_address, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'pending', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
	`, chain, token, amount, toAddress)

	if err != nil {
		return 0, fmt.Errorf("failed to save withdrawal: %w", err)
	}

	return result.LastInsertId()
}

// UpdateWithdrawal updates withdrawal status
func (c *Client) UpdateWithdrawal(id int64, txHash, status, errMsg string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	_, err := c.db.Exec(`
		UPDATE withdrawals
		SET tx_hash = ?, status = ?, error = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ?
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
			WHERE chain = ?
			ORDER BY created_at DESC
			LIMIT ?
		`
		args = []interface{}{chain, limit}
	} else {
		query = `
			SELECT id, chain, token, amount, to_address, COALESCE(tx_hash, ''), status, COALESCE(error, ''), created_at, updated_at
			FROM withdrawals
			ORDER BY created_at DESC
			LIMIT ?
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
		var createdAt, updatedAt string
		if err := rows.Scan(&w.ID, &w.Chain, &w.Token, &w.Amount, &w.ToAddress, &w.TxHash, &w.Status, &w.Error, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan withdrawal: %w", err)
		}
		w.CreatedAt, _ = time.Parse("2006-01-02 15:04:05", createdAt)
		w.UpdatedAt, _ = time.Parse("2006-01-02 15:04:05", updatedAt)
		withdrawals = append(withdrawals, w)
	}

	return withdrawals, nil
}
