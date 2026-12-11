package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"neuroarb/pkg/logger"
)

// SettingType represents the type of a setting value
type SettingType string

const (
	SettingTypeString SettingType = "string"
	SettingTypeInt    SettingType = "int"
	SettingTypeFloat  SettingType = "float"
	SettingTypeBool   SettingType = "bool"
	SettingTypeJSON   SettingType = "json"
)

// Setting represents a stored setting
type Setting struct {
	Key         string      `json:"key"`
	Value       string      `json:"value"`
	Type        SettingType `json:"type"`
	Description string      `json:"description,omitempty"`
	UpdatedAt   time.Time   `json:"updated_at"`
}

// SettingsManager manages application settings in SQLite
type SettingsManager struct {
	client *Client
}

// NewSettingsManager creates a new settings manager
func NewSettingsManager(client *Client) *SettingsManager {
	return &SettingsManager{
		client: client,
	}
}

// Set stores a setting value
func (sm *SettingsManager) Set(ctx context.Context, key string, value interface{}, description string) error {
	var strValue string
	var settingType SettingType

	switch v := value.(type) {
	case string:
		strValue = v
		settingType = SettingTypeString
	case int, int32, int64:
		strValue = fmt.Sprintf("%d", v)
		settingType = SettingTypeInt
	case float32, float64:
		strValue = fmt.Sprintf("%f", v)
		settingType = SettingTypeFloat
	case bool:
		strValue = strconv.FormatBool(v)
		settingType = SettingTypeBool
	default:
		// Try JSON serialization
		jsonBytes, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("failed to serialize value: %w", err)
		}
		strValue = string(jsonBytes)
		settingType = SettingTypeJSON
	}

	_, err := sm.client.Exec(ctx,
		`INSERT INTO settings (key, value, type, description, updated_at)
		 VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(key) DO UPDATE SET
		 value = excluded.value,
		 type = excluded.type,
		 description = COALESCE(excluded.description, settings.description),
		 updated_at = CURRENT_TIMESTAMP`,
		key, strValue, string(settingType), description,
	)

	if err != nil {
		return fmt.Errorf("failed to set setting: %w", err)
	}

	logger.Debug("Setting stored",
		logger.String("key", key),
		logger.String("type", string(settingType)),
	)

	return nil
}

// Get retrieves a setting value as string
func (sm *SettingsManager) Get(ctx context.Context, key string) (string, error) {
	var value string
	err := sm.client.QueryRow(ctx,
		"SELECT value FROM settings WHERE key = ?",
		key,
	).Scan(&value)

	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrRecordNotFound
	}
	if err != nil {
		return "", fmt.Errorf("failed to get setting: %w", err)
	}

	return value, nil
}

// GetString retrieves a setting as string
func (sm *SettingsManager) GetString(ctx context.Context, key string, defaultValue string) string {
	value, err := sm.Get(ctx, key)
	if err != nil {
		return defaultValue
	}
	return value
}

// GetInt retrieves a setting as int
func (sm *SettingsManager) GetInt(ctx context.Context, key string, defaultValue int) int {
	value, err := sm.Get(ctx, key)
	if err != nil {
		return defaultValue
	}
	intValue, err := strconv.Atoi(value)
	if err != nil {
		return defaultValue
	}
	return intValue
}

// GetFloat retrieves a setting as float64
func (sm *SettingsManager) GetFloat(ctx context.Context, key string, defaultValue float64) float64 {
	value, err := sm.Get(ctx, key)
	if err != nil {
		return defaultValue
	}
	floatValue, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return defaultValue
	}
	return floatValue
}

// GetBool retrieves a setting as bool
func (sm *SettingsManager) GetBool(ctx context.Context, key string, defaultValue bool) bool {
	value, err := sm.Get(ctx, key)
	if err != nil {
		return defaultValue
	}
	boolValue, err := strconv.ParseBool(value)
	if err != nil {
		return defaultValue
	}
	return boolValue
}

// GetJSON retrieves a setting as JSON and unmarshals into dest
func (sm *SettingsManager) GetJSON(ctx context.Context, key string, dest interface{}) error {
	value, err := sm.Get(ctx, key)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(value), dest)
}

// GetSetting retrieves full setting information
func (sm *SettingsManager) GetSetting(ctx context.Context, key string) (*Setting, error) {
	var setting Setting
	err := sm.client.QueryRow(ctx,
		"SELECT key, value, type, COALESCE(description, ''), updated_at FROM settings WHERE key = ?",
		key,
	).Scan(&setting.Key, &setting.Value, &setting.Type, &setting.Description, &setting.UpdatedAt)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRecordNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get setting: %w", err)
	}

	return &setting, nil
}

// GetAll retrieves all settings
func (sm *SettingsManager) GetAll(ctx context.Context) ([]*Setting, error) {
	rows, err := sm.client.Query(ctx,
		"SELECT key, value, type, COALESCE(description, ''), updated_at FROM settings ORDER BY key",
	)
	if err != nil {
		return nil, fmt.Errorf("failed to get settings: %w", err)
	}
	defer rows.Close()

	var settings []*Setting
	for rows.Next() {
		var setting Setting
		if err := rows.Scan(&setting.Key, &setting.Value, &setting.Type, &setting.Description, &setting.UpdatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan setting: %w", err)
		}
		settings = append(settings, &setting)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating settings: %w", err)
	}

	return settings, nil
}

// GetByPrefix retrieves all settings with a key prefix
func (sm *SettingsManager) GetByPrefix(ctx context.Context, prefix string) ([]*Setting, error) {
	rows, err := sm.client.Query(ctx,
		"SELECT key, value, type, COALESCE(description, ''), updated_at FROM settings WHERE key LIKE ? ORDER BY key",
		prefix+"%",
	)
	if err != nil {
		return nil, fmt.Errorf("failed to get settings: %w", err)
	}
	defer rows.Close()

	var settings []*Setting
	for rows.Next() {
		var setting Setting
		if err := rows.Scan(&setting.Key, &setting.Value, &setting.Type, &setting.Description, &setting.UpdatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan setting: %w", err)
		}
		settings = append(settings, &setting)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating settings: %w", err)
	}

	return settings, nil
}

// Delete removes a setting
func (sm *SettingsManager) Delete(ctx context.Context, key string) error {
	result, err := sm.client.Exec(ctx,
		"DELETE FROM settings WHERE key = ?",
		key,
	)
	if err != nil {
		return fmt.Errorf("failed to delete setting: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("get rows affected: %w", err)
	}
	if rows == 0 {
		return ErrRecordNotFound
	}

	logger.Debug("Setting deleted",
		logger.String("key", key),
	)

	return nil
}

// Exists checks if a setting exists
func (sm *SettingsManager) Exists(ctx context.Context, key string) bool {
	var count int
	err := sm.client.QueryRow(ctx,
		"SELECT COUNT(*) FROM settings WHERE key = ?",
		key,
	).Scan(&count)
	return err == nil && count > 0
}

// SetMany stores multiple settings at once
func (sm *SettingsManager) SetMany(ctx context.Context, settings map[string]interface{}) error {
	return sm.client.Transaction(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx,
			`INSERT INTO settings (key, value, type, updated_at)
			 VALUES (?, ?, ?, CURRENT_TIMESTAMP)
			 ON CONFLICT(key) DO UPDATE SET
			 value = excluded.value,
			 type = excluded.type,
			 updated_at = CURRENT_TIMESTAMP`,
		)
		if err != nil {
			return fmt.Errorf("failed to prepare statement: %w", err)
		}
		defer stmt.Close()

		for key, value := range settings {
			var strValue string
			var settingType SettingType

			switch v := value.(type) {
			case string:
				strValue = v
				settingType = SettingTypeString
			case int, int32, int64:
				strValue = fmt.Sprintf("%d", v)
				settingType = SettingTypeInt
			case float32, float64:
				strValue = fmt.Sprintf("%f", v)
				settingType = SettingTypeFloat
			case bool:
				strValue = strconv.FormatBool(v)
				settingType = SettingTypeBool
			default:
				jsonBytes, err := json.Marshal(v)
				if err != nil {
					return fmt.Errorf("failed to serialize value for key %s: %w", key, err)
				}
				strValue = string(jsonBytes)
				settingType = SettingTypeJSON
			}

			if _, err := stmt.ExecContext(ctx, key, strValue, string(settingType)); err != nil {
				return fmt.Errorf("failed to set setting %s: %w", key, err)
			}
		}

		return nil
	})
}

// Count returns the number of settings
func (sm *SettingsManager) Count(ctx context.Context) (int, error) {
	var count int
	err := sm.client.QueryRow(ctx, "SELECT COUNT(*) FROM settings").Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("failed to count settings: %w", err)
	}
	return count, nil
}
