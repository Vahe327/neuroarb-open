package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// BalancerTokenRepository stores cached Balancer vault tokens per chain.
type BalancerTokenRepository struct {
	db *sql.DB
}

// NewBalancerTokenRepository creates a new repository.
func NewBalancerTokenRepository(db *sql.DB) *BalancerTokenRepository {
	return &BalancerTokenRepository{db: db}
}

// GetTokens returns all cached tokens for a chain.
func (r *BalancerTokenRepository) GetTokens(ctx context.Context, chain string) ([]string, error) {
	query := `SELECT token_address FROM balancer_vault_tokens WHERE chain = $1`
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
		tokens = append(tokens, strings.ToLower(addr))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tokens, nil
}

// InsertTokens inserts new tokens; ignores existing rows.
func (r *BalancerTokenRepository) InsertTokens(ctx context.Context, chain string, tokens []string) error {
	if len(tokens) == 0 {
		return nil
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO balancer_vault_tokens (chain, token_address, last_seen)
		VALUES ($1, $2, CURRENT_TIMESTAMP)
		ON CONFLICT (chain, token_address) DO NOTHING
	`)
	if err != nil {
		return fmt.Errorf("prepare: %w", err)
	}
	defer stmt.Close()

	for _, token := range tokens {
		if _, err := stmt.ExecContext(ctx, chain, token); err != nil {
			return fmt.Errorf("insert token %s: %w", token, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}
