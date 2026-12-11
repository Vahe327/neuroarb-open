package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"neuroarb/pkg/logger"
)

// WhitelistEntry represents a whitelisted token
type WhitelistEntry struct {
	ID        int64     `json:"id"`
	Chain     string    `json:"chain"`
	Address   string    `json:"address"`
	Symbol    string    `json:"symbol,omitempty"`
	Name      string    `json:"name,omitempty"`
	AddedBy   string    `json:"added_by,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// BlacklistEntry represents a blacklisted token
type BlacklistEntry struct {
	ID        int64     `json:"id"`
	Chain     string    `json:"chain"`
	Address   string    `json:"address"`
	Symbol    string    `json:"symbol,omitempty"`
	Name      string    `json:"name,omitempty"`
	Reason    string    `json:"reason"`
	Severity  string    `json:"severity"`
	AddedBy   string    `json:"added_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// ListsManager manages whitelist and blacklist
type ListsManager struct {
	client *Client

	// In-memory cache for fast lookups
	whitelistCache map[string]map[string]bool // chain -> address -> exists
	blacklistCache map[string]map[string]bool // chain -> address -> exists
	cacheMu        sync.RWMutex
}

// NewListsManager creates a new lists manager
func NewListsManager(client *Client) (*ListsManager, error) {
	lm := &ListsManager{
		client:         client,
		whitelistCache: make(map[string]map[string]bool),
		blacklistCache: make(map[string]map[string]bool),
	}

	// Load caches
	if err := lm.loadCaches(context.Background()); err != nil {
		return nil, fmt.Errorf("failed to load caches: %w", err)
	}

	return lm, nil
}

// loadCaches loads whitelist and blacklist into memory
func (lm *ListsManager) loadCaches(ctx context.Context) error {
	// Load whitelist
	rows, err := lm.client.Query(ctx, "SELECT chain, address FROM whitelist")
	if err != nil {
		return fmt.Errorf("failed to load whitelist: %w", err)
	}
	defer rows.Close()

	lm.cacheMu.Lock()
	defer lm.cacheMu.Unlock()

	for rows.Next() {
		var chain, address string
		if err := rows.Scan(&chain, &address); err != nil {
			return fmt.Errorf("failed to scan whitelist: %w", err)
		}
		if lm.whitelistCache[chain] == nil {
			lm.whitelistCache[chain] = make(map[string]bool)
		}
		lm.whitelistCache[chain][strings.ToLower(address)] = true
	}

	// Load blacklist
	rows2, err := lm.client.Query(ctx, "SELECT chain, address FROM blacklist")
	if err != nil {
		return fmt.Errorf("failed to load blacklist: %w", err)
	}
	defer rows2.Close()

	for rows2.Next() {
		var chain, address string
		if err := rows2.Scan(&chain, &address); err != nil {
			return fmt.Errorf("failed to scan blacklist: %w", err)
		}
		if lm.blacklistCache[chain] == nil {
			lm.blacklistCache[chain] = make(map[string]bool)
		}
		lm.blacklistCache[chain][strings.ToLower(address)] = true
	}

	logger.Info("Lists caches loaded",
		logger.Int("whitelist_chains", len(lm.whitelistCache)),
		logger.Int("blacklist_chains", len(lm.blacklistCache)),
	)

	return nil
}

// AddToWhitelist adds a token to the whitelist
func (lm *ListsManager) AddToWhitelist(ctx context.Context, entry *WhitelistEntry) error {
	_, err := lm.client.Exec(ctx,
		`INSERT INTO whitelist (chain, address, symbol, name, added_by, reason)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(chain, address) DO UPDATE SET
		 symbol = COALESCE(excluded.symbol, whitelist.symbol),
		 name = COALESCE(excluded.name, whitelist.name),
		 added_by = excluded.added_by,
		 reason = excluded.reason`,
		entry.Chain, strings.ToLower(entry.Address), entry.Symbol, entry.Name, entry.AddedBy, entry.Reason,
	)
	if err != nil {
		return fmt.Errorf("failed to add to whitelist: %w", err)
	}

	// Update cache
	lm.cacheMu.Lock()
	if lm.whitelistCache[entry.Chain] == nil {
		lm.whitelistCache[entry.Chain] = make(map[string]bool)
	}
	lm.whitelistCache[entry.Chain][strings.ToLower(entry.Address)] = true
	lm.cacheMu.Unlock()

	logger.Info("Token added to whitelist",
		logger.String("chain", entry.Chain),
		logger.String("address", entry.Address),
	)

	return nil
}

// RemoveFromWhitelist removes a token from the whitelist
func (lm *ListsManager) RemoveFromWhitelist(ctx context.Context, chain, address string) error {
	result, err := lm.client.Exec(ctx,
		"DELETE FROM whitelist WHERE chain = ? AND address = ?",
		chain, strings.ToLower(address),
	)
	if err != nil {
		return fmt.Errorf("failed to remove from whitelist: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("get rows affected: %w", err)
	}
	if rows == 0 {
		return ErrRecordNotFound
	}

	// Update cache
	lm.cacheMu.Lock()
	if lm.whitelistCache[chain] != nil {
		delete(lm.whitelistCache[chain], strings.ToLower(address))
	}
	lm.cacheMu.Unlock()

	logger.Info("Token removed from whitelist",
		logger.String("chain", chain),
		logger.String("address", address),
	)

	return nil
}

// IsWhitelisted checks if a token is whitelisted (uses cache)
func (lm *ListsManager) IsWhitelisted(chain, address string) bool {
	lm.cacheMu.RLock()
	defer lm.cacheMu.RUnlock()

	if chainCache, ok := lm.whitelistCache[chain]; ok {
		return chainCache[strings.ToLower(address)]
	}
	return false
}

// GetWhitelist returns all whitelisted tokens for a chain
func (lm *ListsManager) GetWhitelist(ctx context.Context, chain string) ([]*WhitelistEntry, error) {
	query := "SELECT id, chain, address, COALESCE(symbol, ''), COALESCE(name, ''), COALESCE(added_by, ''), COALESCE(reason, ''), created_at FROM whitelist"
	var args []interface{}

	if chain != "" {
		query += " WHERE chain = ?"
		args = append(args, chain)
	}
	query += " ORDER BY created_at DESC"

	rows, err := lm.client.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to get whitelist: %w", err)
	}
	defer rows.Close()

	var entries []*WhitelistEntry
	for rows.Next() {
		var entry WhitelistEntry
		if err := rows.Scan(&entry.ID, &entry.Chain, &entry.Address, &entry.Symbol, &entry.Name, &entry.AddedBy, &entry.Reason, &entry.CreatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan whitelist entry: %w", err)
		}
		entries = append(entries, &entry)
	}

	return entries, nil
}

// GetWhitelistEntry returns a specific whitelist entry
func (lm *ListsManager) GetWhitelistEntry(ctx context.Context, chain, address string) (*WhitelistEntry, error) {
	var entry WhitelistEntry
	err := lm.client.QueryRow(ctx,
		"SELECT id, chain, address, COALESCE(symbol, ''), COALESCE(name, ''), COALESCE(added_by, ''), COALESCE(reason, ''), created_at FROM whitelist WHERE chain = ? AND address = ?",
		chain, strings.ToLower(address),
	).Scan(&entry.ID, &entry.Chain, &entry.Address, &entry.Symbol, &entry.Name, &entry.AddedBy, &entry.Reason, &entry.CreatedAt)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRecordNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get whitelist entry: %w", err)
	}

	return &entry, nil
}

// AddToBlacklist adds a token to the blacklist
func (lm *ListsManager) AddToBlacklist(ctx context.Context, entry *BlacklistEntry) error {
	if entry.Severity == "" {
		entry.Severity = "high"
	}

	_, err := lm.client.Exec(ctx,
		`INSERT INTO blacklist (chain, address, symbol, name, reason, severity, added_by)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(chain, address) DO UPDATE SET
		 symbol = COALESCE(excluded.symbol, blacklist.symbol),
		 name = COALESCE(excluded.name, blacklist.name),
		 reason = excluded.reason,
		 severity = excluded.severity,
		 added_by = excluded.added_by`,
		entry.Chain, strings.ToLower(entry.Address), entry.Symbol, entry.Name, entry.Reason, entry.Severity, entry.AddedBy,
	)
	if err != nil {
		return fmt.Errorf("failed to add to blacklist: %w", err)
	}

	// Update cache
	lm.cacheMu.Lock()
	if lm.blacklistCache[entry.Chain] == nil {
		lm.blacklistCache[entry.Chain] = make(map[string]bool)
	}
	lm.blacklistCache[entry.Chain][strings.ToLower(entry.Address)] = true
	lm.cacheMu.Unlock()

	logger.Warn("Token added to blacklist",
		logger.String("chain", entry.Chain),
		logger.String("address", entry.Address),
		logger.String("reason", entry.Reason),
	)

	return nil
}

// RemoveFromBlacklist removes a token from the blacklist
func (lm *ListsManager) RemoveFromBlacklist(ctx context.Context, chain, address string) error {
	result, err := lm.client.Exec(ctx,
		"DELETE FROM blacklist WHERE chain = ? AND address = ?",
		chain, strings.ToLower(address),
	)
	if err != nil {
		return fmt.Errorf("failed to remove from blacklist: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("get rows affected: %w", err)
	}
	if rows == 0 {
		return ErrRecordNotFound
	}

	// Update cache
	lm.cacheMu.Lock()
	if lm.blacklistCache[chain] != nil {
		delete(lm.blacklistCache[chain], strings.ToLower(address))
	}
	lm.cacheMu.Unlock()

	logger.Info("Token removed from blacklist",
		logger.String("chain", chain),
		logger.String("address", address),
	)

	return nil
}

// IsBlacklisted checks if a token is blacklisted (uses cache)
func (lm *ListsManager) IsBlacklisted(chain, address string) bool {
	lm.cacheMu.RLock()
	defer lm.cacheMu.RUnlock()

	if chainCache, ok := lm.blacklistCache[chain]; ok {
		return chainCache[strings.ToLower(address)]
	}
	return false
}

// GetBlacklist returns all blacklisted tokens for a chain
func (lm *ListsManager) GetBlacklist(ctx context.Context, chain string) ([]*BlacklistEntry, error) {
	query := "SELECT id, chain, address, COALESCE(symbol, ''), COALESCE(name, ''), reason, severity, COALESCE(added_by, ''), created_at FROM blacklist"
	var args []interface{}

	if chain != "" {
		query += " WHERE chain = ?"
		args = append(args, chain)
	}
	query += " ORDER BY created_at DESC"

	rows, err := lm.client.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to get blacklist: %w", err)
	}
	defer rows.Close()

	var entries []*BlacklistEntry
	for rows.Next() {
		var entry BlacklistEntry
		if err := rows.Scan(&entry.ID, &entry.Chain, &entry.Address, &entry.Symbol, &entry.Name, &entry.Reason, &entry.Severity, &entry.AddedBy, &entry.CreatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan blacklist entry: %w", err)
		}
		entries = append(entries, &entry)
	}

	return entries, nil
}

// GetBlacklistEntry returns a specific blacklist entry
func (lm *ListsManager) GetBlacklistEntry(ctx context.Context, chain, address string) (*BlacklistEntry, error) {
	var entry BlacklistEntry
	err := lm.client.QueryRow(ctx,
		"SELECT id, chain, address, COALESCE(symbol, ''), COALESCE(name, ''), reason, severity, COALESCE(added_by, ''), created_at FROM blacklist WHERE chain = ? AND address = ?",
		chain, strings.ToLower(address),
	).Scan(&entry.ID, &entry.Chain, &entry.Address, &entry.Symbol, &entry.Name, &entry.Reason, &entry.Severity, &entry.AddedBy, &entry.CreatedAt)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRecordNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get blacklist entry: %w", err)
	}

	return &entry, nil
}

// WhitelistCount returns the number of whitelisted tokens
func (lm *ListsManager) WhitelistCount(ctx context.Context, chain string) (int, error) {
	query := "SELECT COUNT(*) FROM whitelist"
	var args []interface{}
	if chain != "" {
		query += " WHERE chain = ?"
		args = append(args, chain)
	}

	var count int
	err := lm.client.QueryRow(ctx, query, args...).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("failed to count whitelist: %w", err)
	}
	return count, nil
}

// BlacklistCount returns the number of blacklisted tokens
func (lm *ListsManager) BlacklistCount(ctx context.Context, chain string) (int, error) {
	query := "SELECT COUNT(*) FROM blacklist"
	var args []interface{}
	if chain != "" {
		query += " WHERE chain = ?"
		args = append(args, chain)
	}

	var count int
	err := lm.client.QueryRow(ctx, query, args...).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("failed to count blacklist: %w", err)
	}
	return count, nil
}

// RefreshCaches reloads the caches from database
func (lm *ListsManager) RefreshCaches(ctx context.Context) error {
	return lm.loadCaches(ctx)
}

// ClearWhitelist clears the whitelist for a chain (or all if chain is empty)
func (lm *ListsManager) ClearWhitelist(ctx context.Context, chain string) error {
	query := "DELETE FROM whitelist"
	var args []interface{}
	if chain != "" {
		query += " WHERE chain = ?"
		args = append(args, chain)
	}

	_, err := lm.client.Exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("failed to clear whitelist: %w", err)
	}

	// Clear cache
	lm.cacheMu.Lock()
	if chain == "" {
		lm.whitelistCache = make(map[string]map[string]bool)
	} else {
		delete(lm.whitelistCache, chain)
	}
	lm.cacheMu.Unlock()

	return nil
}

// ClearBlacklist clears the blacklist for a chain (or all if chain is empty)
func (lm *ListsManager) ClearBlacklist(ctx context.Context, chain string) error {
	query := "DELETE FROM blacklist"
	var args []interface{}
	if chain != "" {
		query += " WHERE chain = ?"
		args = append(args, chain)
	}

	_, err := lm.client.Exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("failed to clear blacklist: %w", err)
	}

	// Clear cache
	lm.cacheMu.Lock()
	if chain == "" {
		lm.blacklistCache = make(map[string]map[string]bool)
	} else {
		delete(lm.blacklistCache, chain)
	}
	lm.cacheMu.Unlock()

	return nil
}
