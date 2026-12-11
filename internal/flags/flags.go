package flags

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

// UserFlags represents HARD LIMITS that the brain CANNOT violate
// These are set by the user and take absolute precedence
type UserFlags struct {
	// Trade Limits (HARD LIMITS)
	MaxTradeUSD      decimal.Decimal `json:"max_trade_usd"`       // Max single trade size
	MaxDailyLossUSD  decimal.Decimal `json:"max_daily_loss_usd"`  // Max daily loss before stopping
	MaxSingleLossUSD decimal.Decimal `json:"max_single_loss_usd"` // Max loss per trade
	MaxSlippagePct   decimal.Decimal `json:"max_slippage_pct"`    // Max allowed slippage
	MinProfitUSD     decimal.Decimal `json:"min_profit_usd"`      // Min profit to execute

	// Daily Limits
	MaxDailyTradesCount int             `json:"max_daily_trades_count"` // Max trades per day
	MaxDailyVolumeUSD   decimal.Decimal `json:"max_daily_volume_usd"`   // Max daily volume

	// Chain Permissions
	AllowedChains []string `json:"allowed_chains"` // Whitelisted chains
	BlockedChains []string `json:"blocked_chains"` // Blacklisted chains

	// Token Permissions
	AllowedTokens []string `json:"allowed_tokens"` // Whitelisted tokens (empty = all)
	BlockedTokens []string `json:"blocked_tokens"` // Blacklisted tokens

	// DEX Permissions
	AllowedDEXes []string `json:"allowed_dexes"` // Whitelisted DEXes (empty = all)
	BlockedDEXes []string `json:"blocked_dexes"` // Blacklisted DEXes

	// Autonomy Settings
	SwapAccessLevel    SwapAccessLevel `json:"swap_access_level"`     // 0=off, 1=approve, 2=auto
	MaxAutoTradesDaily int             `json:"max_auto_trades_daily"` // Max autonomous trades per day

	// Safety Settings
	RequireSimulation  bool `json:"require_simulation"`   // MUST simulate before trade
	HoneypotCheckLevel int  `json:"honeypot_check_level"` // 0=off, 1=warn, 2=block

	// Time Restrictions
	TradingEnabled    bool  `json:"trading_enabled"`     // Master switch
	TradingHoursStart int   `json:"trading_hours_start"` // Start hour (0-23)
	TradingHoursEnd   int   `json:"trading_hours_end"`   // End hour (0-23)
	TradingDays       []int `json:"trading_days"`        // Allowed days (0=Sun, 6=Sat)

	// Metadata
	Version   int       `json:"version"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by"` // "user", "admin", "system"
}

// SwapAccessLevel defines the level of autonomous trading allowed
type SwapAccessLevel int

const (
	SwapAccessOff     SwapAccessLevel = 0 // No autonomous trading
	SwapAccessApprove SwapAccessLevel = 1 // Require user approval
	SwapAccessAuto    SwapAccessLevel = 2 // Fully autonomous
)

// FlagsManager manages user flags with persistence
type FlagsManager struct {
	flags    *UserFlags
	db       *sql.DB
	onChange func(*UserFlags) // Callback when flags change

	// Daily tracking
	dailyTrades     int
	dailyLoss       decimal.Decimal
	dailyVolume     decimal.Decimal
	dailyAutoTrades int
	dayStart        time.Time

	mu sync.RWMutex
}

// NewFlagsManager creates a new flags manager
func NewFlagsManager(db *sql.DB) *FlagsManager {
	fm := &FlagsManager{
		flags:    DefaultUserFlags(),
		db:       db,
		dayStart: time.Now().Truncate(24 * time.Hour),
	}

	return fm
}

// DefaultUserFlags returns safe default flags
func DefaultUserFlags() *UserFlags {
	return &UserFlags{
		MaxTradeUSD:         decimal.NewFromInt(999_999_999), // No practical limit (flash loans)
		MaxDailyLossUSD:     decimal.NewFromInt(999_999_999), // No practical limit
		MaxSingleLossUSD:    decimal.NewFromInt(999_999_999), // No practical limit
		MaxSlippagePct:      decimal.NewFromFloat(3.0),       // 3% max slippage
		MinProfitUSD:        decimal.NewFromFloat(0.01),      // $0.01 min profit (effectively no limit)
		MaxDailyTradesCount: 999999,
		MaxDailyVolumeUSD:   decimal.NewFromInt(999_999_999), // Flash loans don't use our money
		AllowedChains:       []string{"arbitrum"},            // Only Arbitrum (contract deployed)
		BlockedChains:       []string{},
		AllowedTokens:       []string{}, // Empty = all allowed
		BlockedTokens:       []string{},
		AllowedDEXes:        []string{},
		BlockedDEXes:        []string{},
		SwapAccessLevel:     SwapAccessAuto, // Autonomous flash loan trading on Arbitrum
		MaxAutoTradesDaily:  999999,
		RequireSimulation:   true, // ALWAYS require simulation
		HoneypotCheckLevel:  2,    // Block honeypots
		TradingEnabled:      true,
		TradingHoursStart:   0,
		TradingHoursEnd:     24,
		TradingDays:         []int{0, 1, 2, 3, 4, 5, 6}, // All days
		Version:             1,
		UpdatedAt:           time.Now(),
		UpdatedBy:           "system",
	}
}

// Load loads flags from database
func (fm *FlagsManager) Load(ctx context.Context) error {
	fm.mu.Lock()
	defer fm.mu.Unlock()

	if fm.db == nil {
		return nil // No database, use defaults
	}

	query := `SELECT value FROM settings WHERE key = 'user_flags' LIMIT 1`
	var value string
	err := fm.db.QueryRowContext(ctx, query).Scan(&value)
	if err != nil {
		if err == sql.ErrNoRows {
			// No flags saved, use defaults
			return fm.saveLocked(ctx)
		}
		return fmt.Errorf("load flags: %w", err)
	}

	var flags UserFlags
	if err := json.Unmarshal([]byte(value), &flags); err != nil {
		return fmt.Errorf("unmarshal flags: %w", err)
	}

	fm.flags = &flags

	logger.Info("User flags loaded",
		logger.String("max_trade_usd", flags.MaxTradeUSD.String()),
		logger.Int("swap_access_level", int(flags.SwapAccessLevel)),
	)

	return nil
}

// Save saves flags to database
func (fm *FlagsManager) Save(ctx context.Context) error {
	fm.mu.Lock()
	defer fm.mu.Unlock()
	return fm.saveLocked(ctx)
}

func (fm *FlagsManager) saveLocked(ctx context.Context) error {
	if fm.db == nil {
		return nil
	}

	fm.flags.Version++
	fm.flags.UpdatedAt = time.Now()

	data, err := json.Marshal(fm.flags)
	if err != nil {
		return fmt.Errorf("marshal flags: %w", err)
	}

	query := `INSERT INTO settings (key, value, updated_at)
		VALUES ('user_flags', $1, NOW())
		ON CONFLICT (key) DO UPDATE SET value = $1, updated_at = NOW()`

	_, err = fm.db.ExecContext(ctx, query, string(data))
	if err != nil {
		return fmt.Errorf("save flags: %w", err)
	}

	return nil
}

// GetFlags returns a copy of current flags
func (fm *FlagsManager) GetFlags() *UserFlags {
	fm.mu.RLock()
	defer fm.mu.RUnlock()

	// Return a copy
	flags := *fm.flags
	return &flags
}

// UpdateFlags updates flags and triggers onChange callback
func (fm *FlagsManager) UpdateFlags(ctx context.Context, flags *UserFlags, updatedBy string) error {
	fm.mu.Lock()
	defer fm.mu.Unlock()

	flags.UpdatedAt = time.Now()
	flags.UpdatedBy = updatedBy
	flags.Version = fm.flags.Version + 1

	fm.flags = flags

	// Save to database
	if err := fm.saveLocked(ctx); err != nil {
		return err
	}

	// Trigger callback with a deep copy to prevent mutable pointer escape
	if fm.onChange != nil {
		flagsCopy := *flags
		go fm.onChange(&flagsCopy)
	}

	logger.Info("User flags updated",
		logger.String("updated_by", updatedBy),
		logger.Int("version", flags.Version),
	)

	return nil
}

// SetOnChangeCallback sets the callback for flag changes
func (fm *FlagsManager) SetOnChangeCallback(cb func(*UserFlags)) {
	fm.mu.Lock()
	defer fm.mu.Unlock()
	fm.onChange = cb
}

// Validation Methods

// ValidateTrade checks if a trade is allowed by current flags
// Use Lock() instead of RLock() because checkDayReset() writes to daily counters
func (fm *FlagsManager) ValidateTrade(chain, dex, tokenIn, tokenOut string, amountUSD, slippagePct decimal.Decimal) *ValidationResult {
	fm.mu.Lock()
	defer fm.mu.Unlock()

	result := &ValidationResult{
		Allowed: true,
	}

	// Check master switch
	if !fm.flags.TradingEnabled {
		result.Allowed = false
		result.Reason = "Trading is disabled"
		result.Code = "TRADING_DISABLED"
		return result
	}

	// Check trading hours
	if !fm.isTradingTime() {
		result.Allowed = false
		result.Reason = "Outside trading hours"
		result.Code = "OUTSIDE_HOURS"
		return result
	}

	// Check chain permissions
	if !fm.isChainAllowed(chain) {
		result.Allowed = false
		result.Reason = fmt.Sprintf("Chain %s is not allowed", chain)
		result.Code = "CHAIN_BLOCKED"
		return result
	}

	// Check DEX permissions
	if !fm.isDEXAllowed(dex) {
		result.Allowed = false
		result.Reason = fmt.Sprintf("DEX %s is not allowed", dex)
		result.Code = "DEX_BLOCKED"
		return result
	}

	// Check token permissions
	if !fm.isTokenAllowed(tokenIn) {
		result.Allowed = false
		result.Reason = fmt.Sprintf("Token %s is blocked", tokenIn)
		result.Code = "TOKEN_BLOCKED"
		return result
	}
	if !fm.isTokenAllowed(tokenOut) {
		result.Allowed = false
		result.Reason = fmt.Sprintf("Token %s is blocked", tokenOut)
		result.Code = "TOKEN_BLOCKED"
		return result
	}

	// Check amount limits
	if amountUSD.GreaterThan(fm.flags.MaxTradeUSD) {
		result.Allowed = false
		result.Reason = fmt.Sprintf("Amount $%s exceeds max trade $%s", amountUSD.String(), fm.flags.MaxTradeUSD.String())
		result.Code = "AMOUNT_EXCEEDED"
		return result
	}

	// Check slippage
	if slippagePct.GreaterThan(fm.flags.MaxSlippagePct) {
		result.Allowed = false
		result.Reason = fmt.Sprintf("Slippage %s%% exceeds max %s%%", slippagePct.String(), fm.flags.MaxSlippagePct.String())
		result.Code = "SLIPPAGE_EXCEEDED"
		return result
	}

	// Check daily limits
	fm.checkDayReset()
	if fm.dailyTrades >= fm.flags.MaxDailyTradesCount {
		result.Allowed = false
		result.Reason = fmt.Sprintf("Daily trade count %d reached", fm.flags.MaxDailyTradesCount)
		result.Code = "DAILY_TRADES_EXCEEDED"
		return result
	}

	if fm.dailyVolume.Add(amountUSD).GreaterThan(fm.flags.MaxDailyVolumeUSD) {
		result.Allowed = false
		result.Reason = "Daily volume limit reached"
		result.Code = "DAILY_VOLUME_EXCEEDED"
		return result
	}

	if fm.dailyLoss.GreaterThanOrEqual(fm.flags.MaxDailyLossUSD) {
		result.Allowed = false
		result.Reason = "Daily loss limit reached - trading paused"
		result.Code = "DAILY_LOSS_EXCEEDED"
		return result
	}

	return result
}

// ValidateAutoTrade checks if autonomous trading is allowed
// Use Lock() instead of RLock() because checkDayReset() writes to daily counters
func (fm *FlagsManager) ValidateAutoTrade() *ValidationResult {
	fm.mu.Lock()
	defer fm.mu.Unlock()

	result := &ValidationResult{
		Allowed: true,
	}

	if fm.flags.SwapAccessLevel == SwapAccessOff {
		result.Allowed = false
		result.Reason = "Autonomous trading is disabled"
		result.Code = "AUTO_TRADE_DISABLED"
		return result
	}

	fm.checkDayReset()
	if fm.dailyAutoTrades >= fm.flags.MaxAutoTradesDaily {
		result.Allowed = false
		result.Reason = "Daily autonomous trade limit reached"
		result.Code = "AUTO_TRADES_EXCEEDED"
		return result
	}

	return result
}

// RequiresApproval checks if a trade requires user approval
func (fm *FlagsManager) RequiresApproval() bool {
	fm.mu.RLock()
	defer fm.mu.RUnlock()
	return fm.flags.SwapAccessLevel == SwapAccessApprove
}

// RequiresSimulation checks if simulation is required
func (fm *FlagsManager) RequiresSimulation() bool {
	fm.mu.RLock()
	defer fm.mu.RUnlock()
	return fm.flags.RequireSimulation
}

// GetHoneypotCheckLevel returns honeypot check level
func (fm *FlagsManager) GetHoneypotCheckLevel() int {
	fm.mu.RLock()
	defer fm.mu.RUnlock()
	return fm.flags.HoneypotCheckLevel
}

// Record Methods

// RecordTrade records a completed trade
func (fm *FlagsManager) RecordTrade(profitUSD, volumeUSD decimal.Decimal, isAuto bool) {
	fm.mu.Lock()
	defer fm.mu.Unlock()

	fm.checkDayReset()

	fm.dailyTrades++
	fm.dailyVolume = fm.dailyVolume.Add(volumeUSD)

	if profitUSD.IsNegative() {
		fm.dailyLoss = fm.dailyLoss.Add(profitUSD.Abs())
	}

	if isAuto {
		fm.dailyAutoTrades++
	}
}

// Helper Methods

func (fm *FlagsManager) isTradingTime() bool {
	now := time.Now()

	// Check day
	dayAllowed := false
	weekday := int(now.Weekday())
	for _, d := range fm.flags.TradingDays {
		if d == weekday {
			dayAllowed = true
			break
		}
	}
	if !dayAllowed {
		return false
	}

	// Check hour
	hour := now.Hour()
	if fm.flags.TradingHoursStart <= fm.flags.TradingHoursEnd {
		return hour >= fm.flags.TradingHoursStart && hour < fm.flags.TradingHoursEnd
	}
	// Handles overnight ranges (e.g., 22-6)
	return hour >= fm.flags.TradingHoursStart || hour < fm.flags.TradingHoursEnd
}

func (fm *FlagsManager) isChainAllowed(chain string) bool {
	// Check blocked first
	for _, blocked := range fm.flags.BlockedChains {
		if blocked == chain {
			return false
		}
	}

	// If allowed list is empty, all are allowed
	if len(fm.flags.AllowedChains) == 0 {
		return true
	}

	// Check allowed list
	for _, allowed := range fm.flags.AllowedChains {
		if allowed == chain {
			return true
		}
	}

	return false
}

func (fm *FlagsManager) isDEXAllowed(dex string) bool {
	for _, blocked := range fm.flags.BlockedDEXes {
		if blocked == dex {
			return false
		}
	}

	if len(fm.flags.AllowedDEXes) == 0 {
		return true
	}

	for _, allowed := range fm.flags.AllowedDEXes {
		if allowed == dex {
			return true
		}
	}

	return false
}

func (fm *FlagsManager) isTokenAllowed(token string) bool {
	for _, blocked := range fm.flags.BlockedTokens {
		if blocked == token {
			return false
		}
	}

	if len(fm.flags.AllowedTokens) == 0 {
		return true
	}

	for _, allowed := range fm.flags.AllowedTokens {
		if allowed == token {
			return true
		}
	}

	return false
}

func (fm *FlagsManager) checkDayReset() {
	today := time.Now().Truncate(24 * time.Hour)
	if today.After(fm.dayStart) {
		fm.dailyTrades = 0
		fm.dailyLoss = decimal.Zero
		fm.dailyVolume = decimal.Zero
		fm.dailyAutoTrades = 0
		fm.dayStart = today
	}
}

// ValidationResult represents the result of a flag validation
type ValidationResult struct {
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason"`
	Code    string `json:"code"`
}

// GetDailyStats returns daily trading statistics
// Use Lock() instead of RLock() because checkDayReset() writes to daily counters
func (fm *FlagsManager) GetDailyStats() map[string]interface{} {
	fm.mu.Lock()
	defer fm.mu.Unlock()

	fm.checkDayReset()

	return map[string]interface{}{
		"daily_trades":      fm.dailyTrades,
		"daily_auto_trades": fm.dailyAutoTrades,
		"daily_loss":        fm.dailyLoss.String(),
		"daily_volume":      fm.dailyVolume.String(),
		"day_start":         fm.dayStart,
		"limits": map[string]interface{}{
			"max_trades":      fm.flags.MaxDailyTradesCount,
			"max_auto_trades": fm.flags.MaxAutoTradesDaily,
			"max_loss":        fm.flags.MaxDailyLossUSD.String(),
			"max_volume":      fm.flags.MaxDailyVolumeUSD.String(),
		},
	}
}
