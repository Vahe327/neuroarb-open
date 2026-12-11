package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/shopspring/decimal"
	"neuroarb/internal/limits"
	"neuroarb/internal/models"
	"neuroarb/pkg/logger"
)

// SettingsStorage handles settings in PostgreSQL
type SettingsStorage struct {
	db *sql.DB
}

// NewSettingsStorage creates a new settings storage
func NewSettingsStorage(db *sql.DB) (*SettingsStorage, error) {
	storage := &SettingsStorage{db: db}

	if err := storage.initTables(); err != nil {
		return nil, err
	}

	return storage, nil
}

// initTables creates necessary tables
func (s *SettingsStorage) initTables() error {
	queries := []string{
		`CREATE TABLE IF NOT EXISTS api_settings (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			trading_settings TEXT DEFAULT '{}',
			risk_settings TEXT DEFAULT '{}',
			security_settings TEXT DEFAULT '{}',
			ai_settings TEXT DEFAULT '{}',
			notification_settings TEXT DEFAULT '{}',
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,

		`CREATE TABLE IF NOT EXISTS token_whitelist (
			id SERIAL PRIMARY KEY,
			chain VARCHAR(20) NOT NULL,
			address VARCHAR(100) NOT NULL,
			symbol VARCHAR(30) DEFAULT '',
			name VARCHAR(100) DEFAULT '',
			added_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(chain, address)
		)`,

		`CREATE TABLE IF NOT EXISTS token_blacklist (
			id SERIAL PRIMARY KEY,
			chain VARCHAR(20) NOT NULL,
			address VARCHAR(100) NOT NULL,
			symbol VARCHAR(30) DEFAULT '',
			name VARCHAR(100) DEFAULT '',
			reason TEXT DEFAULT '',
			added_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(chain, address)
		)`,

		// Insert default settings if not exists
		`INSERT INTO api_settings (id) VALUES (1) ON CONFLICT (id) DO NOTHING`,
	}

	for _, query := range queries {
		if _, err := s.db.Exec(query); err != nil {
			return err
		}
	}

	// Set default settings if empty
	s.initDefaultSettings()

	logger.Info("PostgreSQL API settings tables initialized")
	return nil
}

// initDefaultSettings initializes default settings
func (s *SettingsStorage) initDefaultSettings() {
	ctx := context.Background()

	// Check if settings exist
	settings, err := s.GetAllSettings(ctx)
	if err != nil {
		logger.Debug("No existing settings found, will create defaults", logger.Err(err))
	}
	if settings.Trading != nil {
		return // Already initialized
	}

	// Set defaults
	defaultSettings := &models.AllSettings{
		Trading: &models.TradingSettings{
			Mode: models.TradingModeAlert,
			BaseAssets: map[string]string{
				"ton":      "USDT",
				"bsc":      "USDT",
				"arbitrum": "USDC",
			},
			MinSpreadPercent:   decimal.NewFromFloat(0.5),
			MinLiquidityUsd:    decimal.NewFromInt(10000),
			MaxSlippagePercent: decimal.NewFromFloat(1.0),
			MinProfitUsd:       decimal.NewFromFloat(5.0),
		},
		Risk: &models.RiskSettings{
			MaxTradeUsd:              decimal.NewFromInt(1000),
			MaxTradePercent:          decimal.NewFromInt(10),
			DailyLossLimitUsd:        decimal.NewFromInt(500),
			MaxConsecutiveLosses:     limits.Get().Storage.Defaults.MaxConsecutiveLosses,
			CooldownAfterLossSeconds: int(limits.Get().Storage.Defaults.CooldownAfterLoss.Seconds()),
		},
		Security: &models.SecuritySettings{
			HoneypotCheck:      true,
			MinSafetyScore:     limits.Get().Storage.Defaults.MinSafetyScore,
			SimulationRequired: true,
			WhitelistOnly:      false,
		},
		AI: &models.AISettings{
			Mode:             models.AIModeModerate,
			EnableTriangular: true,
			AllowNewTokens:   false,
		},
		Notifications: &models.NotificationSettings{
			TelegramEnabled: false,
			NotifyOnTrade:   true,
			NotifyOnError:   true,
			DailyReportTime: "09:00",
		},
	}

	s.SaveAllSettings(ctx, defaultSettings)
}

// GetAllSettings retrieves all settings
func (s *SettingsStorage) GetAllSettings(ctx context.Context) (*models.AllSettings, error) {
	query := `SELECT trading_settings, risk_settings, security_settings, ai_settings, notification_settings FROM api_settings WHERE id = 1`

	var tradingJSON, riskJSON, securityJSON, aiJSON, notificationJSON string
	err := s.db.QueryRowContext(ctx, query).Scan(&tradingJSON, &riskJSON, &securityJSON, &aiJSON, &notificationJSON)
	if err != nil {
		return &models.AllSettings{}, err
	}

	settings := &models.AllSettings{}

	if tradingJSON != "" && tradingJSON != "{}" {
		settings.Trading = &models.TradingSettings{}
		json.Unmarshal([]byte(tradingJSON), settings.Trading)
	}
	if riskJSON != "" && riskJSON != "{}" {
		settings.Risk = &models.RiskSettings{}
		json.Unmarshal([]byte(riskJSON), settings.Risk)
	}
	if securityJSON != "" && securityJSON != "{}" {
		settings.Security = &models.SecuritySettings{}
		json.Unmarshal([]byte(securityJSON), settings.Security)
	}
	if aiJSON != "" && aiJSON != "{}" {
		settings.AI = &models.AISettings{}
		json.Unmarshal([]byte(aiJSON), settings.AI)
	}
	if notificationJSON != "" && notificationJSON != "{}" {
		settings.Notifications = &models.NotificationSettings{}
		json.Unmarshal([]byte(notificationJSON), settings.Notifications)
	}

	return settings, nil
}

// SaveAllSettings saves all settings
func (s *SettingsStorage) SaveAllSettings(ctx context.Context, settings *models.AllSettings) error {
	tradingJSON, err := json.Marshal(settings.Trading)
	if err != nil {
		return fmt.Errorf("marshal trading settings: %w", err)
	}
	riskJSON, err := json.Marshal(settings.Risk)
	if err != nil {
		return fmt.Errorf("marshal risk settings: %w", err)
	}
	securityJSON, err := json.Marshal(settings.Security)
	if err != nil {
		return fmt.Errorf("marshal security settings: %w", err)
	}
	aiJSON, err := json.Marshal(settings.AI)
	if err != nil {
		return fmt.Errorf("marshal ai settings: %w", err)
	}
	notificationJSON, err := json.Marshal(settings.Notifications)
	if err != nil {
		return fmt.Errorf("marshal notification settings: %w", err)
	}

	query := `UPDATE api_settings SET
		trading_settings = $1, risk_settings = $2, security_settings = $3,
		ai_settings = $4, notification_settings = $5, updated_at = $6
		WHERE id = 1`

	_, err = s.db.ExecContext(ctx, query, tradingJSON, riskJSON, securityJSON, aiJSON, notificationJSON, time.Now())
	return err
}

// GetTradingSettings retrieves trading settings
func (s *SettingsStorage) GetTradingSettings(ctx context.Context) (*models.TradingSettings, error) {
	all, err := s.GetAllSettings(ctx)
	if err != nil {
		return nil, err
	}
	return all.Trading, nil
}

// SaveTradingSettings saves trading settings
func (s *SettingsStorage) SaveTradingSettings(ctx context.Context, settings *models.TradingSettings) error {
	settingsJSON, err := json.Marshal(settings)
	if err != nil {
		return fmt.Errorf("marshal trading settings: %w", err)
	}
	query := `UPDATE api_settings SET trading_settings = $1, updated_at = $2 WHERE id = 1`
	_, err = s.db.ExecContext(ctx, query, settingsJSON, time.Now())
	return err
}

// GetRiskSettings retrieves risk settings
func (s *SettingsStorage) GetRiskSettings(ctx context.Context) (*models.RiskSettings, error) {
	all, err := s.GetAllSettings(ctx)
	if err != nil {
		return nil, err
	}
	return all.Risk, nil
}

// SaveRiskSettings saves risk settings
func (s *SettingsStorage) SaveRiskSettings(ctx context.Context, settings *models.RiskSettings) error {
	settingsJSON, err := json.Marshal(settings)
	if err != nil {
		return fmt.Errorf("marshal risk settings: %w", err)
	}
	query := `UPDATE api_settings SET risk_settings = $1, updated_at = $2 WHERE id = 1`
	_, err = s.db.ExecContext(ctx, query, settingsJSON, time.Now())
	return err
}

// GetSecuritySettings retrieves security settings
func (s *SettingsStorage) GetSecuritySettings(ctx context.Context) (*models.SecuritySettings, error) {
	all, err := s.GetAllSettings(ctx)
	if err != nil {
		return nil, err
	}
	return all.Security, nil
}

// SaveSecuritySettings saves security settings
func (s *SettingsStorage) SaveSecuritySettings(ctx context.Context, settings *models.SecuritySettings) error {
	settingsJSON, err := json.Marshal(settings)
	if err != nil {
		return fmt.Errorf("marshal security settings: %w", err)
	}
	query := `UPDATE api_settings SET security_settings = $1, updated_at = $2 WHERE id = 1`
	_, err = s.db.ExecContext(ctx, query, settingsJSON, time.Now())
	return err
}

// GetAISettings retrieves AI settings
func (s *SettingsStorage) GetAISettings(ctx context.Context) (*models.AISettings, error) {
	all, err := s.GetAllSettings(ctx)
	if err != nil {
		return nil, err
	}
	return all.AI, nil
}

// SaveAISettings saves AI settings
func (s *SettingsStorage) SaveAISettings(ctx context.Context, settings *models.AISettings) error {
	settingsJSON, err := json.Marshal(settings)
	if err != nil {
		return fmt.Errorf("marshal ai settings: %w", err)
	}
	query := `UPDATE api_settings SET ai_settings = $1, updated_at = $2 WHERE id = 1`
	_, err = s.db.ExecContext(ctx, query, settingsJSON, time.Now())
	return err
}

// GetNotificationSettings retrieves notification settings
func (s *SettingsStorage) GetNotificationSettings(ctx context.Context) (*models.NotificationSettings, error) {
	all, err := s.GetAllSettings(ctx)
	if err != nil {
		return nil, err
	}
	return all.Notifications, nil
}

// SaveNotificationSettings saves notification settings
func (s *SettingsStorage) SaveNotificationSettings(ctx context.Context, settings *models.NotificationSettings) error {
	settingsJSON, err := json.Marshal(settings)
	if err != nil {
		return fmt.Errorf("marshal notification settings: %w", err)
	}
	query := `UPDATE api_settings SET notification_settings = $1, updated_at = $2 WHERE id = 1`
	_, err = s.db.ExecContext(ctx, query, settingsJSON, time.Now())
	return err
}

// Token Lists

// GetWhitelist retrieves all whitelisted tokens
func (s *SettingsStorage) GetWhitelist(ctx context.Context) ([]*models.TokenListItem, error) {
	query := `SELECT chain, address, symbol, name, added_at FROM token_whitelist ORDER BY added_at DESC`

	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tokens := make([]*models.TokenListItem, 0)
	for rows.Next() {
		t := &models.TokenListItem{}
		var chain string
		if err := rows.Scan(&chain, &t.Address, &t.Symbol, &t.Name, &t.AddedAt); err != nil {
			return nil, err
		}
		t.Chain = models.ChainType(chain)
		tokens = append(tokens, t)
	}

	return tokens, nil
}

// AddToWhitelist adds a token to whitelist
func (s *SettingsStorage) AddToWhitelist(ctx context.Context, chain models.ChainType, address, symbol, name string) (*models.TokenListItem, error) {
	query := `INSERT INTO token_whitelist (chain, address, symbol, name, added_at) VALUES ($1, $2, $3, $4, $5)`

	now := time.Now()
	_, err := s.db.ExecContext(ctx, query, string(chain), address, symbol, name, now)
	if err != nil {
		return nil, err
	}

	return &models.TokenListItem{
		Chain:   chain,
		Address: address,
		Symbol:  symbol,
		Name:    name,
		AddedAt: now,
	}, nil
}

// RemoveFromWhitelist removes a token from whitelist
func (s *SettingsStorage) RemoveFromWhitelist(ctx context.Context, chain models.ChainType, address string) error {
	query := `DELETE FROM token_whitelist WHERE chain = $1 AND address = $2`
	_, err := s.db.ExecContext(ctx, query, string(chain), address)
	return err
}

// IsWhitelisted checks if a token is whitelisted
func (s *SettingsStorage) IsWhitelisted(ctx context.Context, chain models.ChainType, address string) (bool, error) {
	query := `SELECT COUNT(*) FROM token_whitelist WHERE chain = $1 AND address = $2`
	var count int
	err := s.db.QueryRowContext(ctx, query, string(chain), address).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// GetBlacklist retrieves all blacklisted tokens
func (s *SettingsStorage) GetBlacklist(ctx context.Context) ([]*models.TokenListItem, error) {
	query := `SELECT chain, address, symbol, name, added_at FROM token_blacklist ORDER BY added_at DESC`

	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tokens := make([]*models.TokenListItem, 0)
	for rows.Next() {
		t := &models.TokenListItem{}
		var chain string
		if err := rows.Scan(&chain, &t.Address, &t.Symbol, &t.Name, &t.AddedAt); err != nil {
			return nil, err
		}
		t.Chain = models.ChainType(chain)
		tokens = append(tokens, t)
	}

	return tokens, nil
}

// AddToBlacklist adds a token to blacklist
func (s *SettingsStorage) AddToBlacklist(ctx context.Context, chain models.ChainType, address, symbol, name string) (*models.TokenListItem, error) {
	query := `INSERT INTO token_blacklist (chain, address, symbol, name, added_at) VALUES ($1, $2, $3, $4, $5)`

	now := time.Now()
	_, err := s.db.ExecContext(ctx, query, string(chain), address, symbol, name, now)
	if err != nil {
		return nil, err
	}

	return &models.TokenListItem{
		Chain:   chain,
		Address: address,
		Symbol:  symbol,
		Name:    name,
		AddedAt: now,
	}, nil
}

// RemoveFromBlacklist removes a token from blacklist
func (s *SettingsStorage) RemoveFromBlacklist(ctx context.Context, chain models.ChainType, address string) error {
	query := `DELETE FROM token_blacklist WHERE chain = $1 AND address = $2`
	_, err := s.db.ExecContext(ctx, query, string(chain), address)
	return err
}

// IsBlacklisted checks if a token is blacklisted
func (s *SettingsStorage) IsBlacklisted(ctx context.Context, chain models.ChainType, address string) (bool, error) {
	query := `SELECT COUNT(*) FROM token_blacklist WHERE chain = $1 AND address = $2`
	var count int
	err := s.db.QueryRowContext(ctx, query, string(chain), address).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}
