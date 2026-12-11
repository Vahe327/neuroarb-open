package postgres

import (
	"context"
	"database/sql"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

// BalanceRecord represents a balance record in the database
type BalanceRecord struct {
	ID            int64           `json:"id"`
	Chain         string          `json:"chain"`
	WalletAddress string          `json:"wallet_address"`
	TokenAddress  string          `json:"token_address"`
	TokenSymbol   string          `json:"token_symbol"`
	Balance       string          `json:"balance"` // Stored as string for precision
	Decimals      int             `json:"decimals"`
	PriceUSD      decimal.Decimal `json:"price_usd"`
	BalanceUSD    decimal.Decimal `json:"balance_usd"`
	LastSynced    time.Time       `json:"last_synced"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

// SaveBalance saves or updates a balance record (upsert)
func (c *Client) SaveBalance(
	chain, walletAddress, tokenAddress, tokenSymbol string,
	balance string,
	decimals int,
	priceUSD, balanceUSD decimal.Decimal,
) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.db == nil {
		return ErrDatabaseNotInitialized
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	query := `
		INSERT INTO balances (chain, wallet_address, token_address, token_symbol, balance, decimals, price_usd, balance_usd, last_synced, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT (chain, wallet_address, token_address)
		DO UPDATE SET
			token_symbol = EXCLUDED.token_symbol,
			balance = EXCLUDED.balance,
			decimals = EXCLUDED.decimals,
			price_usd = EXCLUDED.price_usd,
			balance_usd = EXCLUDED.balance_usd,
			last_synced = CURRENT_TIMESTAMP,
			updated_at = CURRENT_TIMESTAMP
	`

	_, err := c.db.ExecContext(ctx, query,
		chain,
		walletAddress,
		tokenAddress,
		tokenSymbol,
		balance,
		decimals,
		priceUSD,
		balanceUSD,
	)

	if err != nil {
		logger.Error("Failed to save balance",
			logger.String("chain", chain),
			logger.String("wallet", walletAddress),
			logger.String("token", tokenAddress),
			logger.Err(err),
		)
		return err
	}

	return nil
}

// GetBalance gets a single balance record
func (c *Client) GetBalance(chain, walletAddress, tokenAddress string) (*BalanceRecord, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.db == nil {
		return nil, ErrDatabaseNotInitialized
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	query := `
		SELECT id, chain, wallet_address, token_address, token_symbol, balance, decimals,
			   price_usd, balance_usd, last_synced, created_at, updated_at
		FROM balances
		WHERE chain = $1 AND wallet_address = $2 AND token_address = $3
	`

	var record BalanceRecord
	err := c.db.QueryRowContext(ctx, query, chain, walletAddress, tokenAddress).Scan(
		&record.ID,
		&record.Chain,
		&record.WalletAddress,
		&record.TokenAddress,
		&record.TokenSymbol,
		&record.Balance,
		&record.Decimals,
		&record.PriceUSD,
		&record.BalanceUSD,
		&record.LastSynced,
		&record.CreatedAt,
		&record.UpdatedAt,
	)

	if err == sql.ErrNoRows {
		return nil, ErrRecordNotFound
	}
	if err != nil {
		return nil, err
	}

	return &record, nil
}

// GetBalancesByChain gets all balances for a chain
func (c *Client) GetBalancesByChain(chain string) ([]BalanceRecord, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.db == nil {
		return nil, ErrDatabaseNotInitialized
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	query := `
		SELECT id, chain, wallet_address, token_address, token_symbol, balance, decimals,
			   price_usd, balance_usd, last_synced, created_at, updated_at
		FROM balances
		WHERE chain = $1
		ORDER BY balance_usd DESC
	`

	rows, err := c.db.QueryContext(ctx, query, chain)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var records []BalanceRecord
	for rows.Next() {
		var record BalanceRecord
		if err := rows.Scan(
			&record.ID,
			&record.Chain,
			&record.WalletAddress,
			&record.TokenAddress,
			&record.TokenSymbol,
			&record.Balance,
			&record.Decimals,
			&record.PriceUSD,
			&record.BalanceUSD,
			&record.LastSynced,
			&record.CreatedAt,
			&record.UpdatedAt,
		); err != nil {
			return nil, err
		}
		records = append(records, record)
	}

	return records, rows.Err()
}

// GetBalancesByWallet gets all balances for a specific wallet
func (c *Client) GetBalancesByWallet(chain, walletAddress string) ([]BalanceRecord, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.db == nil {
		return nil, ErrDatabaseNotInitialized
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	query := `
		SELECT id, chain, wallet_address, token_address, token_symbol, balance, decimals,
			   price_usd, balance_usd, last_synced, created_at, updated_at
		FROM balances
		WHERE chain = $1 AND wallet_address = $2
		ORDER BY balance_usd DESC
	`

	rows, err := c.db.QueryContext(ctx, query, chain, walletAddress)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var records []BalanceRecord
	for rows.Next() {
		var record BalanceRecord
		if err := rows.Scan(
			&record.ID,
			&record.Chain,
			&record.WalletAddress,
			&record.TokenAddress,
			&record.TokenSymbol,
			&record.Balance,
			&record.Decimals,
			&record.PriceUSD,
			&record.BalanceUSD,
			&record.LastSynced,
			&record.CreatedAt,
			&record.UpdatedAt,
		); err != nil {
			return nil, err
		}
		records = append(records, record)
	}

	return records, rows.Err()
}

// GetAllBalances gets all balances across all chains
func (c *Client) GetAllBalances() ([]BalanceRecord, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.db == nil {
		return nil, ErrDatabaseNotInitialized
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	query := `
		SELECT id, chain, wallet_address, token_address, token_symbol, balance, decimals,
			   price_usd, balance_usd, last_synced, created_at, updated_at
		FROM balances
		ORDER BY chain, balance_usd DESC
	`

	rows, err := c.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var records []BalanceRecord
	for rows.Next() {
		var record BalanceRecord
		if err := rows.Scan(
			&record.ID,
			&record.Chain,
			&record.WalletAddress,
			&record.TokenAddress,
			&record.TokenSymbol,
			&record.Balance,
			&record.Decimals,
			&record.PriceUSD,
			&record.BalanceUSD,
			&record.LastSynced,
			&record.CreatedAt,
			&record.UpdatedAt,
		); err != nil {
			return nil, err
		}
		records = append(records, record)
	}

	return records, rows.Err()
}

// DeleteBalance deletes a balance record
func (c *Client) DeleteBalance(chain, walletAddress, tokenAddress string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.db == nil {
		return ErrDatabaseNotInitialized
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	query := `DELETE FROM balances WHERE chain = $1 AND wallet_address = $2 AND token_address = $3`
	_, err := c.db.ExecContext(ctx, query, chain, walletAddress, tokenAddress)
	return err
}

// GetTotalBalanceUSD gets total balance in USD for a chain
func (c *Client) GetTotalBalanceUSD(chain string) (decimal.Decimal, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.db == nil {
		return decimal.Zero, ErrDatabaseNotInitialized
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var total decimal.NullDecimal
	query := `SELECT SUM(balance_usd) FROM balances WHERE chain = $1`
	err := c.db.QueryRowContext(ctx, query, chain).Scan(&total)
	if err != nil {
		return decimal.Zero, err
	}

	if !total.Valid {
		return decimal.Zero, nil
	}
	return total.Decimal, nil
}

// GetRecentlyUpdatedBalances gets balances updated in the last N seconds
func (c *Client) GetRecentlyUpdatedBalances(seconds int) ([]BalanceRecord, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.db == nil {
		return nil, ErrDatabaseNotInitialized
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	query := `
		SELECT id, chain, wallet_address, token_address, token_symbol, balance, decimals,
			   price_usd, balance_usd, last_synced, created_at, updated_at
		FROM balances
		WHERE last_synced > NOW() - INTERVAL '1 second' * $1
		ORDER BY last_synced DESC
	`

	rows, err := c.db.QueryContext(ctx, query, seconds)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var records []BalanceRecord
	for rows.Next() {
		var record BalanceRecord
		if err := rows.Scan(
			&record.ID,
			&record.Chain,
			&record.WalletAddress,
			&record.TokenAddress,
			&record.TokenSymbol,
			&record.Balance,
			&record.Decimals,
			&record.PriceUSD,
			&record.BalanceUSD,
			&record.LastSynced,
			&record.CreatedAt,
			&record.UpdatedAt,
		); err != nil {
			return nil, err
		}
		records = append(records, record)
	}

	return records, rows.Err()
}
