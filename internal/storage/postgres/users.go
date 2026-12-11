package postgres

import (
	"context"
	"database/sql"
	"time"

	"neuroarb/internal/api/auth"
	"neuroarb/pkg/logger"
)

// UserStorage implements auth.UserStorage interface
type UserStorage struct {
	db *sql.DB
}

// NewUserStorage creates a new user storage
func NewUserStorage(db *sql.DB) (*UserStorage, error) {
	storage := &UserStorage{db: db}

	if err := storage.initTables(); err != nil {
		return nil, err
	}

	return storage, nil
}

// initTables creates necessary tables for users
func (s *UserStorage) initTables() error {
	queries := []string{
		`CREATE TABLE IF NOT EXISTS auth_users (
			id VARCHAR(100) PRIMARY KEY,
			email VARCHAR(255) UNIQUE NOT NULL,
			password TEXT NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,

		`CREATE TABLE IF NOT EXISTS sessions (
			id VARCHAR(100) PRIMARY KEY,
			user_id VARCHAR(100) NOT NULL,
			refresh_token TEXT NOT NULL,
			expires_at TIMESTAMP NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY(user_id) REFERENCES auth_users(id)
		)`,

		`CREATE TABLE IF NOT EXISTS password_reset_tokens (
			id VARCHAR(100) PRIMARY KEY,
			user_id VARCHAR(100) NOT NULL,
			token VARCHAR(255) UNIQUE NOT NULL,
			expires_at TIMESTAMP NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			used_at TIMESTAMP,
			FOREIGN KEY(user_id) REFERENCES auth_users(id)
		)`,

		`CREATE INDEX IF NOT EXISTS idx_auth_users_email ON auth_users(email)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_user_id ON sessions(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_refresh_token ON sessions(refresh_token)`,
		`CREATE INDEX IF NOT EXISTS idx_password_reset_tokens_token ON password_reset_tokens(token)`,
	}

	queries = append(queries, ownerSchema...)

	for _, query := range queries {
		if _, err := s.db.Exec(query); err != nil {
			return err
		}
	}

	logger.Info("PostgreSQL user storage tables initialized")
	return nil
}

// CreateUser creates a new user
func (s *UserStorage) CreateUser(ctx context.Context, user *auth.User) error {
	query := `INSERT INTO auth_users (id, email, password, created_at, updated_at) VALUES ($1, $2, $3, $4, $5)`
	_, err := s.db.ExecContext(ctx, query, user.ID, user.Email, user.Password, user.CreatedAt, user.UpdatedAt)
	return err
}

// GetUserByID retrieves a user by ID
func (s *UserStorage) GetUserByID(ctx context.Context, id string) (*auth.User, error) {
	query := `SELECT id, email, password, created_at, updated_at FROM auth_users WHERE id = $1`

	user := &auth.User{}
	err := s.db.QueryRowContext(ctx, query, id).Scan(
		&user.ID, &user.Email, &user.Password, &user.CreatedAt, &user.UpdatedAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, auth.ErrUserNotFound
		}
		return nil, err
	}

	return user, nil
}

// GetUserByEmail retrieves a user by email
func (s *UserStorage) GetUserByEmail(ctx context.Context, email string) (*auth.User, error) {
	query := `SELECT id, email, password, created_at, updated_at FROM auth_users WHERE email = $1`

	user := &auth.User{}
	err := s.db.QueryRowContext(ctx, query, email).Scan(
		&user.ID, &user.Email, &user.Password, &user.CreatedAt, &user.UpdatedAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, auth.ErrUserNotFound
		}
		return nil, err
	}

	return user, nil
}

// UpdateUser updates a user
func (s *UserStorage) UpdateUser(ctx context.Context, user *auth.User) error {
	query := `UPDATE auth_users SET email = $1, password = $2, updated_at = $3 WHERE id = $4`
	_, err := s.db.ExecContext(ctx, query, user.Email, user.Password, user.UpdatedAt, user.ID)
	return err
}

// CreateSession creates a new session
func (s *UserStorage) CreateSession(ctx context.Context, session *auth.Session) error {
	query := `INSERT INTO sessions (id, user_id, refresh_token, expires_at, created_at) VALUES ($1, $2, $3, $4, $5)`
	_, err := s.db.ExecContext(ctx, query, session.ID, session.UserID, session.RefreshToken, session.ExpiresAt, session.CreatedAt)
	return err
}

// GetSessionByRefreshToken retrieves a session by refresh token
func (s *UserStorage) GetSessionByRefreshToken(ctx context.Context, refreshToken string) (*auth.Session, error) {
	query := `SELECT id, user_id, refresh_token, expires_at, created_at FROM sessions WHERE refresh_token = $1`

	session := &auth.Session{}
	err := s.db.QueryRowContext(ctx, query, refreshToken).Scan(
		&session.ID, &session.UserID, &session.RefreshToken, &session.ExpiresAt, &session.CreatedAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, auth.ErrSessionNotFound
		}
		return nil, err
	}

	return session, nil
}

// DeleteSession deletes a session
func (s *UserStorage) DeleteSession(ctx context.Context, id string) error {
	query := `DELETE FROM sessions WHERE id = $1`
	_, err := s.db.ExecContext(ctx, query, id)
	return err
}

// DeleteUserSessions deletes all sessions for a user
func (s *UserStorage) DeleteUserSessions(ctx context.Context, userID string) error {
	query := `DELETE FROM sessions WHERE user_id = $1`
	_, err := s.db.ExecContext(ctx, query, userID)
	return err
}

// CreatePasswordResetToken creates a password reset token
func (s *UserStorage) CreatePasswordResetToken(ctx context.Context, token *auth.PasswordResetToken) error {
	query := `INSERT INTO password_reset_tokens (id, user_id, token, expires_at, created_at) VALUES ($1, $2, $3, $4, $5)`
	_, err := s.db.ExecContext(ctx, query, token.ID, token.UserID, token.Token, token.ExpiresAt, token.CreatedAt)
	return err
}

// GetPasswordResetToken retrieves a password reset token
func (s *UserStorage) GetPasswordResetToken(ctx context.Context, token string) (*auth.PasswordResetToken, error) {
	query := `SELECT id, user_id, token, expires_at, created_at, used_at FROM password_reset_tokens WHERE token = $1`

	resetToken := &auth.PasswordResetToken{}
	var usedAt sql.NullTime
	err := s.db.QueryRowContext(ctx, query, token).Scan(
		&resetToken.ID, &resetToken.UserID, &resetToken.Token, &resetToken.ExpiresAt, &resetToken.CreatedAt, &usedAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, auth.ErrInvalidResetToken
		}
		return nil, err
	}

	if usedAt.Valid {
		resetToken.UsedAt = &usedAt.Time
	}

	return resetToken, nil
}

// MarkPasswordResetTokenUsed marks a password reset token as used
func (s *UserStorage) MarkPasswordResetTokenUsed(ctx context.Context, token string) error {
	query := `UPDATE password_reset_tokens SET used_at = $1 WHERE token = $2`
	_, err := s.db.ExecContext(ctx, query, time.Now(), token)
	return err
}

// CleanupExpiredSessions removes expired sessions
func (s *UserStorage) CleanupExpiredSessions(ctx context.Context) error {
	query := `DELETE FROM sessions WHERE expires_at < $1`
	_, err := s.db.ExecContext(ctx, query, time.Now())
	return err
}

// CleanupExpiredResetTokens removes expired reset tokens
func (s *UserStorage) CleanupExpiredResetTokens(ctx context.Context) error {
	query := `DELETE FROM password_reset_tokens WHERE expires_at < $1`
	_, err := s.db.ExecContext(ctx, query, time.Now())
	return err
}
