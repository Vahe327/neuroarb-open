package clickhouse

import (
	"context"
	"fmt"
	"time"

	"github.com/shopspring/decimal"
	"neuroarb/pkg/logger"
)

// RiskDailyState represents the persisted risk daily state in ClickHouse.
// All monetary values stored as String for decimal precision .
// This struct mirrors risk.PersistentDailyState; conversion is done in the adapter.
type RiskDailyState struct {
	Date              time.Time
	TradesExecuted    int
	TradesSuccessful  int
	TradesFailed      int
	VolumeUSD         decimal.Decimal
	ProfitUSD         decimal.Decimal
	LossUSD           decimal.Decimal
	NetPnLUSD         decimal.Decimal
	GasCostUSD        decimal.Decimal
	WinRate           decimal.Decimal
	ConsecutiveLosses int
	ConsecutiveWins   int
	PeakPnL           decimal.Decimal
	Drawdown          decimal.Decimal
	MaxDrawdown       decimal.Decimal
	CircuitBreakerOn  bool
	CircuitBreakerEnd time.Time
}

// RiskStatsStorage handles risk state persistence in ClickHouse.
type RiskStatsStorage struct {
	client *Client
}

// NewRiskStatsStorage creates a new risk stats storage.
func NewRiskStatsStorage(client *Client) (*RiskStatsStorage, error) {
	s := &RiskStatsStorage{client: client}
	if err := s.initTable(); err != nil {
		return nil, fmt.Errorf("init risk_daily_state table: %w", err)
	}
	return s, nil
}

// initTable creates the risk_daily_state table if it doesn't exist.
// Uses ReplacingMergeTree so INSERT with same date replaces the old row.
func (s *RiskStatsStorage) initTable() error {
	query := `CREATE TABLE IF NOT EXISTS risk_daily_state (
		date Date,
		trades_executed Int32,
		trades_successful Int32,
		trades_failed Int32,
		volume_usd String,
		profit_usd String,
		loss_usd String,
		net_pnl_usd String,
		gas_cost_usd String,
		win_rate String,
		consecutive_losses Int32,
		consecutive_wins Int32,
		peak_pnl String,
		drawdown String,
		max_drawdown String,
		circuit_breaker_on UInt8,
		circuit_breaker_end DateTime64(3),
		updated_at DateTime64(3) DEFAULT now64()
	) ENGINE = ReplacingMergeTree(updated_at)
	ORDER BY (date)`

	db := s.client.GetDB()
	if _, err := db.Exec(query); err != nil {
		return fmt.Errorf("create risk_daily_state table: %w", err)
	}

	logger.Info("ClickHouse risk_daily_state table initialized")
	return nil
}

// SaveState persists the current risk daily state to ClickHouse.
// Called after every trade result to ensure data survives restarts.
func (s *RiskStatsStorage) SaveState(ctx context.Context, state *RiskDailyState) error {
	db := s.client.GetDB()

	query := `INSERT INTO risk_daily_state (
		date, trades_executed, trades_successful, trades_failed,
		volume_usd, profit_usd, loss_usd, net_pnl_usd, gas_cost_usd,
		win_rate, consecutive_losses, consecutive_wins,
		peak_pnl, drawdown, max_drawdown,
		circuit_breaker_on, circuit_breaker_end
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	cbOn := uint8(0)
	if state.CircuitBreakerOn {
		cbOn = 1
	}

	_, err := db.ExecContext(ctx, query,
		state.Date,
		state.TradesExecuted,
		state.TradesSuccessful,
		state.TradesFailed,
		state.VolumeUSD.String(),
		state.ProfitUSD.String(),
		state.LossUSD.String(),
		state.NetPnLUSD.String(),
		state.GasCostUSD.String(),
		state.WinRate.String(),
		state.ConsecutiveLosses,
		state.ConsecutiveWins,
		state.PeakPnL.String(),
		state.Drawdown.String(),
		state.MaxDrawdown.String(),
		cbOn,
		state.CircuitBreakerEnd,
	)

	if err != nil {
		return fmt.Errorf("save risk daily state: %w", err)
	}

	return nil
}

// LoadTodayState loads today's risk state from ClickHouse.
// Uses FINAL to get the latest version after ReplacingMergeTree dedup.
// Returns nil (no error) if no state exists for today.
func (s *RiskStatsStorage) LoadTodayState(ctx context.Context) (*RiskDailyState, error) {
	db := s.client.GetDB()

	query := `SELECT
		date, trades_executed, trades_successful, trades_failed,
		volume_usd, profit_usd, loss_usd, net_pnl_usd, gas_cost_usd,
		win_rate, consecutive_losses, consecutive_wins,
		peak_pnl, drawdown, max_drawdown,
		circuit_breaker_on, circuit_breaker_end
	FROM risk_daily_state FINAL
	WHERE date = today()
	ORDER BY updated_at DESC
	LIMIT 1`

	row := db.QueryRowContext(ctx, query)

	var (
		state          RiskDailyState
		volumeStr      string
		profitStr      string
		lossStr        string
		netPnlStr      string
		gasCostStr     string
		winRateStr     string
		peakPnlStr     string
		drawdownStr    string
		maxDrawdownStr string
		cbOn           uint8
	)

	err := row.Scan(
		&state.Date,
		&state.TradesExecuted,
		&state.TradesSuccessful,
		&state.TradesFailed,
		&volumeStr,
		&profitStr,
		&lossStr,
		&netPnlStr,
		&gasCostStr,
		&winRateStr,
		&state.ConsecutiveLosses,
		&state.ConsecutiveWins,
		&peakPnlStr,
		&drawdownStr,
		&maxDrawdownStr,
		&cbOn,
		&state.CircuitBreakerEnd,
	)

	if err != nil {
		// No rows = no state for today, not an error
		return nil, nil
	}

	// Parse decimal strings (no float for money)
	state.VolumeUSD, _ = decimal.NewFromString(volumeStr)
	state.ProfitUSD, _ = decimal.NewFromString(profitStr)
	state.LossUSD, _ = decimal.NewFromString(lossStr)
	state.NetPnLUSD, _ = decimal.NewFromString(netPnlStr)
	state.GasCostUSD, _ = decimal.NewFromString(gasCostStr)
	state.WinRate, _ = decimal.NewFromString(winRateStr)
	state.PeakPnL, _ = decimal.NewFromString(peakPnlStr)
	state.Drawdown, _ = decimal.NewFromString(drawdownStr)
	state.MaxDrawdown, _ = decimal.NewFromString(maxDrawdownStr)
	state.CircuitBreakerOn = cbOn == 1

	return &state, nil
}
