package postgres

import (
	"context"
	"database/sql"
	"errors"

	"neuroarb/internal/api/auth"
)

var _ auth.OwnerStorage = (*UserStorage)(nil)

// ownerSchema adds the owner flag. On an existing database the oldest account
// becomes the owner.
var ownerSchema = []string{
	`ALTER TABLE auth_users ADD COLUMN IF NOT EXISTS is_owner BOOLEAN NOT NULL DEFAULT FALSE`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_auth_users_single_owner ON auth_users (is_owner) WHERE is_owner`,
	`UPDATE auth_users SET is_owner = TRUE
		WHERE id = (SELECT id FROM auth_users ORDER BY created_at, id LIMIT 1)
		AND NOT EXISTS (SELECT 1 FROM auth_users WHERE is_owner)`,
}

// CreateFirstUser inserts user as owner if the table is empty. The table lock
// serialises concurrent registrations, also across processes.
func (s *UserStorage) CreateFirstUser(ctx context.Context, user *auth.User) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `LOCK TABLE auth_users IN EXCLUSIVE MODE`); err != nil {
		return false, err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM auth_users)`).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO auth_users (id, email, password, created_at, updated_at, is_owner) VALUES ($1, $2, $3, $4, $5, TRUE)`,
		user.ID, user.Email, user.Password, user.CreatedAt, user.UpdatedAt); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// IsOwner reports whether the account is the owner.
func (s *UserStorage) IsOwner(ctx context.Context, userID string) (bool, error) {
	var owner bool
	err := s.db.QueryRowContext(ctx, `SELECT is_owner FROM auth_users WHERE id = $1`, userID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return owner, err
}
