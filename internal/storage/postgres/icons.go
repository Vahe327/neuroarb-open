package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// TokenIcon represents a cached token icon from the database
type TokenIcon struct {
	ID           int64
	Chain        string
	Address      string
	IconData     []byte
	ContentType  string
	SourceURL    string
	ETag         string
	LastModified string
	SizeBytes    int
	FetchedAt    time.Time
	UpdatedAt    time.Time
}

// TokenRef is a lightweight reference to a token (chain + address)
type TokenRef struct {
	Chain   string
	Address string
}

// IconRepository handles token icon operations in PostgreSQL
type IconRepository struct {
	db *sql.DB
}

// NewIconRepository creates a new icon repository
func NewIconRepository(db *sql.DB) *IconRepository {
	return &IconRepository{db: db}
}

// GetIcon returns a token icon by chain and address
func (r *IconRepository) GetIcon(ctx context.Context, chain, address string) (*TokenIcon, error) {
	query := `
		SELECT id, chain, address, icon_data, content_type,
			   COALESCE(source_url, ''), COALESCE(etag, ''), COALESCE(last_modified, ''),
			   size_bytes, fetched_at, updated_at
		FROM token_icons
		WHERE chain = $1 AND LOWER(address) = LOWER($2)
	`

	icon := &TokenIcon{}
	err := r.db.QueryRowContext(ctx, query, chain, address).Scan(
		&icon.ID, &icon.Chain, &icon.Address, &icon.IconData, &icon.ContentType,
		&icon.SourceURL, &icon.ETag, &icon.LastModified,
		&icon.SizeBytes, &icon.FetchedAt, &icon.UpdatedAt,
	)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get icon for %s/%s: %w", chain, address, err)
	}

	return icon, nil
}

// UpsertIcon inserts or updates a token icon
func (r *IconRepository) UpsertIcon(ctx context.Context, icon *TokenIcon) error {
	query := `
		INSERT INTO token_icons (
			chain, address, icon_data, content_type, source_url,
			etag, last_modified, size_bytes, fetched_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT (chain, address) DO UPDATE SET
			icon_data = EXCLUDED.icon_data,
			content_type = EXCLUDED.content_type,
			source_url = EXCLUDED.source_url,
			etag = EXCLUDED.etag,
			last_modified = EXCLUDED.last_modified,
			size_bytes = EXCLUDED.size_bytes,
			fetched_at = CURRENT_TIMESTAMP,
			updated_at = CURRENT_TIMESTAMP
	`

	_, err := r.db.ExecContext(ctx, query,
		icon.Chain, icon.Address, icon.IconData, icon.ContentType, icon.SourceURL,
		icon.ETag, icon.LastModified, icon.SizeBytes,
	)
	if err != nil {
		return fmt.Errorf("upsert icon for %s/%s: %w", icon.Chain, icon.Address, err)
	}

	return nil
}

// GetETagInfo returns the ETag and Last-Modified headers for a cached icon
func (r *IconRepository) GetETagInfo(ctx context.Context, chain, address string) (etag, lastModified string, err error) {
	query := `
		SELECT COALESCE(etag, ''), COALESCE(last_modified, '')
		FROM token_icons
		WHERE chain = $1 AND LOWER(address) = LOWER($2)
	`

	err = r.db.QueryRowContext(ctx, query, chain, address).Scan(&etag, &lastModified)
	if err == sql.ErrNoRows {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("get etag info for %s/%s: %w", chain, address, err)
	}

	return etag, lastModified, nil
}

// GetTokensWithoutIcons returns tokens from the pools table that do not have cached icons.
// Uses ORDER BY RANDOM() to distribute across chains evenly.
func (r *IconRepository) GetTokensWithoutIcons(ctx context.Context, limit int) ([]TokenRef, error) {
	query := `
		SELECT chain, address FROM (
			SELECT DISTINCT p.chain, p.token0_address AS address FROM pools p
			WHERE p.token0_address != '' AND NOT EXISTS (
				SELECT 1 FROM token_icons ti WHERE ti.chain = p.chain AND ti.address = p.token0_address
			)
			UNION
			SELECT DISTINCT p.chain, p.token1_address AS address FROM pools p
			WHERE p.token1_address != '' AND NOT EXISTS (
				SELECT 1 FROM token_icons ti WHERE ti.chain = p.chain AND ti.address = p.token1_address
			)
		) t
		ORDER BY RANDOM()
		LIMIT $1
	`

	rows, err := r.db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, fmt.Errorf("get tokens without icons: %w", err)
	}
	defer rows.Close()

	var refs []TokenRef
	for rows.Next() {
		var ref TokenRef
		if err := rows.Scan(&ref.Chain, &ref.Address); err != nil {
			return nil, fmt.Errorf("scan token ref: %w", err)
		}
		refs = append(refs, ref)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error in get tokens without icons: %w", err)
	}

	return refs, nil
}

// DeleteNotFoundByChain removes all "not_found" markers for a specific chain (used to re-fetch)
func (r *IconRepository) DeleteNotFoundByChain(ctx context.Context, chain string) (int64, error) {
	result, err := r.db.ExecContext(ctx,
		"DELETE FROM token_icons WHERE chain = $1 AND content_type = 'not_found'", chain)
	if err != nil {
		return 0, fmt.Errorf("delete not_found for chain %s: %w", chain, err)
	}
	return result.RowsAffected()
}

// CountIcons returns the total number of cached token icons
func (r *IconRepository) CountIcons(ctx context.Context) (int, error) {
	var count int
	err := r.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM token_icons").Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count icons: %w", err)
	}
	return count, nil
}
