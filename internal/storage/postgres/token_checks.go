package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// TokenCheck represents a token honeypot check result
type TokenCheck struct {
	ID           int64     `json:"id"`
	TokenAddress string    `json:"token_address"`
	Chain        string    `json:"chain"`
	IsHoneypot   bool      `json:"is_honeypot"`
	CanBuy       bool      `json:"can_buy"`
	CanSell      bool      `json:"can_sell"`
	BuyTaxBps    int       `json:"buy_tax_bps"`
	SellTaxBps   int       `json:"sell_tax_bps"`
	RiskScore    int       `json:"risk_score"`
	Reason       string    `json:"reason"`
	CheckedAt    time.Time `json:"checked_at"`
}

// TokenCheckRepository handles token honeypot check operations
type TokenCheckRepository struct {
	db *sql.DB
}

// NewTokenCheckRepository creates a new token check repository
func NewTokenCheckRepository(db *sql.DB) *TokenCheckRepository {
	return &TokenCheckRepository{db: db}
}

// UpsertTokenCheck inserts or updates a token check result
func (r *TokenCheckRepository) UpsertTokenCheck(ctx context.Context, check *TokenCheck) error {
	query := `
		INSERT INTO token_checks (token_address, chain, is_honeypot, can_buy, can_sell,
			buy_tax_bps, sell_tax_bps, risk_score, reason, checked_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (chain, token_address) DO UPDATE SET
			is_honeypot = EXCLUDED.is_honeypot,
			can_buy = EXCLUDED.can_buy,
			can_sell = EXCLUDED.can_sell,
			buy_tax_bps = EXCLUDED.buy_tax_bps,
			sell_tax_bps = EXCLUDED.sell_tax_bps,
			risk_score = EXCLUDED.risk_score,
			reason = EXCLUDED.reason,
			checked_at = EXCLUDED.checked_at
	`
	_, err := r.db.ExecContext(ctx, query,
		check.TokenAddress, check.Chain, check.IsHoneypot,
		check.CanBuy, check.CanSell,
		check.BuyTaxBps, check.SellTaxBps,
		check.RiskScore, check.Reason, check.CheckedAt,
	)
	if err != nil {
		return fmt.Errorf("upsert token check: %w", err)
	}
	return nil
}

// GetTokenCheck returns the latest check for a specific token
func (r *TokenCheckRepository) GetTokenCheck(ctx context.Context, chain, tokenAddress string) (*TokenCheck, error) {
	query := `
		SELECT id, token_address, chain, is_honeypot, can_buy, can_sell,
			   buy_tax_bps, sell_tax_bps, risk_score, reason, checked_at
		FROM token_checks
		WHERE chain = $1 AND LOWER(token_address) = LOWER($2)
	`
	tc := &TokenCheck{}
	err := r.db.QueryRowContext(ctx, query, chain, tokenAddress).Scan(
		&tc.ID, &tc.TokenAddress, &tc.Chain,
		&tc.IsHoneypot, &tc.CanBuy, &tc.CanSell,
		&tc.BuyTaxBps, &tc.SellTaxBps, &tc.RiskScore,
		&tc.Reason, &tc.CheckedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get token check: %w", err)
	}
	return tc, nil
}

// GetUncheckedTokens returns token addresses that haven't been checked or whose check is stale.
// It queries all distinct tokens from pools for the given chain, then filters out those
// already checked within staleDuration.
func (r *TokenCheckRepository) GetUncheckedTokens(ctx context.Context, chain string, staleDuration time.Duration) ([]string, error) {
	query := `
		WITH all_tokens AS (
			SELECT DISTINCT LOWER(token0_address) AS addr FROM pools WHERE chain = $1 AND is_active = true
			UNION
			SELECT DISTINCT LOWER(token1_address) AS addr FROM pools WHERE chain = $1 AND is_active = true
		)
		SELECT at.addr
		FROM all_tokens at
		LEFT JOIN token_checks tc ON LOWER(tc.token_address) = at.addr AND tc.chain = $1
		WHERE tc.id IS NULL
		   OR tc.checked_at < $2
		ORDER BY at.addr
	`
	cutoff := time.Now().Add(-staleDuration)
	rows, err := r.db.QueryContext(ctx, query, chain, cutoff)
	if err != nil {
		return nil, fmt.Errorf("get unchecked tokens: %w", err)
	}
	defer rows.Close()

	var tokens []string
	for rows.Next() {
		var addr string
		if err := rows.Scan(&addr); err != nil {
			return nil, fmt.Errorf("scan unchecked token: %w", err)
		}
		tokens = append(tokens, addr)
	}
	return tokens, rows.Err()
}

// GetHoneypotTokens returns all known honeypot token addresses for a chain
func (r *TokenCheckRepository) GetHoneypotTokens(ctx context.Context, chain string) ([]string, error) {
	query := `
		SELECT LOWER(token_address)
		FROM token_checks
		WHERE chain = $1 AND is_honeypot = true
		ORDER BY token_address
	`
	rows, err := r.db.QueryContext(ctx, query, chain)
	if err != nil {
		return nil, fmt.Errorf("get honeypot tokens: %w", err)
	}
	defer rows.Close()

	var tokens []string
	for rows.Next() {
		var addr string
		if err := rows.Scan(&addr); err != nil {
			return nil, fmt.Errorf("scan honeypot token: %w", err)
		}
		tokens = append(tokens, addr)
	}
	return tokens, rows.Err()
}

// GetSafeTokens returns all tokens confirmed safe for a chain
func (r *TokenCheckRepository) GetSafeTokens(ctx context.Context, chain string) ([]string, error) {
	query := `
		SELECT LOWER(token_address)
		FROM token_checks
		WHERE chain = $1 AND is_honeypot = false AND can_buy = true AND can_sell = true
		ORDER BY token_address
	`
	rows, err := r.db.QueryContext(ctx, query, chain)
	if err != nil {
		return nil, fmt.Errorf("get safe tokens: %w", err)
	}
	defer rows.Close()

	var tokens []string
	for rows.Next() {
		var addr string
		if err := rows.Scan(&addr); err != nil {
			return nil, fmt.Errorf("scan safe token: %w", err)
		}
		tokens = append(tokens, addr)
	}
	return tokens, rows.Err()
}

// BatchUpsertTokenChecks inserts/updates multiple token checks in chunks of 50.
// Each chunk runs in its own transaction with a 60s timeout and 100ms pause between chunks.
func (r *TokenCheckRepository) BatchUpsertTokenChecks(ctx context.Context, checks []*TokenCheck) error {
	if len(checks) == 0 {
		return nil
	}

	const chunkSize = 50
	for i := 0; i < len(checks); i += chunkSize {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		end := i + chunkSize
		if end > len(checks) {
			end = len(checks)
		}
		chunk := checks[i:end]

		if err := r.upsertTokenChecksChunk(ctx, chunk); err != nil {
			return fmt.Errorf("chunk %d-%d: %w", i, end, err)
		}

		// Pause between chunks to avoid overloading DB
		if end < len(checks) {
			time.Sleep(100 * time.Millisecond)
		}
	}
	return nil
}

// upsertTokenChecksChunk inserts/updates a single chunk in one transaction with 60s timeout
func (r *TokenCheckRepository) upsertTokenChecksChunk(parentCtx context.Context, checks []*TokenCheck) error {
	ctx, cancel := context.WithTimeout(parentCtx, 60*time.Second)
	defer cancel()

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO token_checks (token_address, chain, is_honeypot, can_buy, can_sell,
			buy_tax_bps, sell_tax_bps, risk_score, reason, checked_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (chain, token_address) DO UPDATE SET
			is_honeypot = EXCLUDED.is_honeypot,
			can_buy = EXCLUDED.can_buy,
			can_sell = EXCLUDED.can_sell,
			buy_tax_bps = EXCLUDED.buy_tax_bps,
			sell_tax_bps = EXCLUDED.sell_tax_bps,
			risk_score = EXCLUDED.risk_score,
			reason = EXCLUDED.reason,
			checked_at = EXCLUDED.checked_at
	`)
	if err != nil {
		return fmt.Errorf("prepare stmt: %w", err)
	}
	defer stmt.Close()

	for _, check := range checks {
		_, err := stmt.ExecContext(ctx, check.TokenAddress, check.Chain,
			check.IsHoneypot, check.CanBuy, check.CanSell,
			check.BuyTaxBps, check.SellTaxBps,
			check.RiskScore, check.Reason, check.CheckedAt,
		)
		if err != nil {
			return fmt.Errorf("exec stmt for %s: %w", check.TokenAddress, err)
		}
	}

	return tx.Commit()
}

// CountTokenChecks returns counts of checked tokens
func (r *TokenCheckRepository) CountTokenChecks(ctx context.Context, chain string) (total, honeypots, safe int, err error) {
	query := `
		SELECT
			COUNT(*),
			COUNT(*) FILTER (WHERE is_honeypot = true),
			COUNT(*) FILTER (WHERE is_honeypot = false AND can_buy = true AND can_sell = true)
		FROM token_checks
		WHERE chain = $1
	`
	err = r.db.QueryRowContext(ctx, query, chain).Scan(&total, &honeypots, &safe)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("count token checks: %w", err)
	}
	return
}
