package telegram

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/shopspring/decimal"

	"neuroarb/internal/config"
	"neuroarb/internal/detector"
	"neuroarb/internal/executor"
	"neuroarb/internal/interfaces"
	"neuroarb/internal/risk"
	"neuroarb/pkg/logger"
)

// Bot represents the Telegram bot
type Bot struct {
	config  *config.Config
	bot     *tgbotapi.BotAPI
	chatID  int64
	adminID int64

	// Notification settings
	notifyOnOpportunity bool
	notifyOnExecution   bool
	notifyOnError       bool
	notifyOnRiskEvent   bool
	minProfitNotify     decimal.Decimal

	// Rate limiting
	lastNotification map[string]time.Time
	rateLimitMu      sync.Mutex
	rateLimitPeriod  time.Duration

	// Stats
	messagesSent uint64
	errorsCount  uint64

	// Optional providers for real data
	app     interfaces.Application
	riskMgr interfaces.RiskManager

	// Lifecycle
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	running atomic.Bool
}

// NewBot creates a new Telegram bot
func NewBot(cfg *config.Config) (*Bot, error) {
	token := config.GetEnvOrDefault(cfg.Telegram.TokenEnv, "")
	if token == "" {
		return nil, fmt.Errorf("Telegram bot token not found in environment variable %s", cfg.Telegram.TokenEnv)
	}

	bot, err := tgbotapi.NewBotAPI(token)
	if err != nil {
		return nil, fmt.Errorf("failed to create Telegram bot: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	return &Bot{
		config:              cfg,
		bot:                 bot,
		chatID:              cfg.Telegram.ChatID,
		adminID:             cfg.Telegram.AdminID,
		notifyOnOpportunity: cfg.Telegram.NotifyOnOpportunity,
		notifyOnExecution:   cfg.Telegram.NotifyOnExecution,
		notifyOnError:       cfg.Telegram.NotifyOnError,
		notifyOnRiskEvent:   cfg.Telegram.NotifyOnRiskEvent,
		minProfitNotify:     decimal.NewFromFloat(cfg.Telegram.MinProfitNotify),
		lastNotification:    make(map[string]time.Time),
		rateLimitPeriod:     time.Minute,
		ctx:                 ctx,
		cancel:              cancel,
	}, nil
}

// SetApplication sets the application reference for real status data
func (b *Bot) SetApplication(app interfaces.Application) {
	b.app = app
}

// SetRiskManager sets the risk manager reference for real risk/stats data
func (b *Bot) SetRiskManager(riskMgr interfaces.RiskManager) {
	b.riskMgr = riskMgr
}

// Start starts the bot
func (b *Bot) Start() error {
	if b.running.Load() {
		return fmt.Errorf("bot already running")
	}

	logger.Info("Starting Telegram bot",
		logger.String("username", b.bot.Self.UserName),
	)

	b.running.Store(true)

	// Start update handler
	b.wg.Add(1)
	go b.handleUpdates()

	// Send startup message
	if err := b.SendMessage(fmt.Sprintf("*NeuroArb Started*\n\nEnvironment: %s\nMode: %s",
		b.config.App.Environment, b.config.Trading.Mode)); err != nil {
		logger.Error("Failed to send startup message",
			logger.Err(err),
		)
	}

	logger.Info("Telegram bot started")
	return nil
}

// Stop stops the bot
func (b *Bot) Stop() error {
	if !b.running.Load() {
		return nil
	}

	logger.Info("Stopping Telegram bot")

	if err := b.SendMessage("*NeuroArb Stopped*"); err != nil {
		logger.Error("Failed to send shutdown message",
			logger.Err(err),
		)
	}

	b.running.Store(false)
	b.cancel()
	b.bot.StopReceivingUpdates()
	b.wg.Wait()

	logger.Info("Telegram bot stopped")
	return nil
}

// handleUpdates handles incoming updates
func (b *Bot) handleUpdates() {
	defer b.wg.Done()

	u := tgbotapi.NewUpdate(0)
	u.Timeout = 60

	updates := b.bot.GetUpdatesChan(u)

	for {
		select {
		case <-b.ctx.Done():
			return
		case update := <-updates:
			if update.Message == nil {
				continue
			}

			// Only respond to admin
			if update.Message.From.ID != b.adminID {
				continue
			}

			b.handleCommand(update.Message)
		}
	}
}

// handleCommand handles a command message
func (b *Bot) handleCommand(msg *tgbotapi.Message) {
	if !msg.IsCommand() {
		return
	}

	var response string

	switch msg.Command() {
	case "start":
		response = "Welcome to NeuroArb Bot!\n\nCommands:\n" +
			"/status - Show bot status\n" +
			"/stats - Show trading stats\n" +
			"/balance - Show balances\n" +
			"/pause - Pause trading\n" +
			"/resume - Resume trading\n" +
			"/help - Show this help"

	case "status":
		response = b.getStatusMessage()

	case "stats":
		response = b.getStatsMessage()

	case "balance":
		response = b.getBalanceMessage()

	case "pause":
		if b.app != nil {
			b.app.Pause()
			response = "Trading paused"
		} else {
			response = "Cannot pause: application not connected"
		}

	case "resume":
		if b.app != nil {
			b.app.Resume()
			response = "Trading resumed"
		} else {
			response = "Cannot resume: application not connected"
		}

	case "help":
		response = "*NeuroArb Commands*\n\n" +
			"`/status` - Current bot status\n" +
			"`/stats` - Trading statistics\n" +
			"`/balance` - Wallet balances\n" +
			"`/pause` - Pause trading\n" +
			"`/resume` - Resume trading\n" +
			"`/risk` - Risk assessment\n" +
			"`/config` - Current configuration"

	case "risk":
		response = b.getRiskMessage()

	default:
		response = "Unknown command. Use /help for available commands."
	}

	b.reply(msg.Chat.ID, msg.MessageID, response)
}

// getStatusMessage returns status message from real application data
func (b *Bot) getStatusMessage() string {
	if b.app == nil {
		return fmt.Sprintf("*NeuroArb Status*\n\n"+
			"Running: Yes\n"+
			"Environment: %s\n"+
			"Mode: %s\n"+
			"Messages sent: %d\n"+
			"Errors: %d\n\n"+
			"_Application not connected for detailed status_",
			b.config.App.Environment,
			b.config.Trading.Mode,
			atomic.LoadUint64(&b.messagesSent),
			atomic.LoadUint64(&b.errorsCount),
		)
	}

	appStatus := b.app.GetStatus()
	if appStatus == nil {
		return "*NeuroArb Status*\n\nUnable to retrieve application status"
	}

	pausedStr := "No"
	if appStatus.Paused {
		pausedStr = "Yes (PAUSED)"
	}

	uptimeStr := appStatus.Uptime.Round(time.Second).String()

	// Count healthy chains
	healthyChains := 0
	totalChains := len(appStatus.Chains)
	for _, cs := range appStatus.Chains {
		if cs.Healthy {
			healthyChains++
		}
	}

	return fmt.Sprintf("*NeuroArb Status*\n\n"+
		"Running: %v\n"+
		"Paused: %s\n"+
		"Environment: %s\n"+
		"Mode: %s\n"+
		"Uptime: %s\n"+
		"Chains: %d/%d healthy\n"+
		"Messages sent: %d\n"+
		"Errors: %d",
		appStatus.Running,
		pausedStr,
		appStatus.Environment,
		appStatus.TradingMode,
		uptimeStr,
		healthyChains, totalChains,
		atomic.LoadUint64(&b.messagesSent),
		atomic.LoadUint64(&b.errorsCount),
	)
}

// getStatsMessage returns real trading statistics from risk manager
func (b *Bot) getStatsMessage() string {
	if b.riskMgr == nil {
		return "*Trading Statistics*\n\n_Risk manager not connected. Statistics unavailable._"
	}

	stats := b.riskMgr.GetDailyStats()
	if stats == nil {
		return "*Trading Statistics*\n\nNo statistics available for today."
	}

	var pnlEmoji string
	if stats.NetPnLUSD.GreaterThanOrEqual(decimal.Zero) {
		pnlEmoji = "UP"
	} else {
		pnlEmoji = "DOWN"
	}

	return fmt.Sprintf("*Trading Statistics (Today)*\n\n"+
		"*Trades*\n"+
		"Total: %d\n"+
		"Successful: %d\n"+
		"Failed: %d\n"+
		"Win Rate: %s%%\n\n"+
		"*P&L* (%s)\n"+
		"Profit: $%s\n"+
		"Loss: $%s\n"+
		"Net P&L: $%s\n\n"+
		"*Volume*\n"+
		"Total: $%s\n"+
		"Drawdown: %s%%\n"+
		"Max Drawdown: %s%%",
		stats.TradesExecuted,
		stats.TradesSuccessful,
		stats.TradesFailed,
		stats.WinRate.StringFixed(1),
		pnlEmoji,
		stats.ProfitUSD.StringFixed(2),
		stats.LossUSD.StringFixed(2),
		stats.NetPnLUSD.StringFixed(2),
		stats.VolumeUSD.StringFixed(2),
		stats.Drawdown.StringFixed(1),
		stats.MaxDrawdown.StringFixed(1),
	)
}

// getBalanceMessage returns real balance information
func (b *Bot) getBalanceMessage() string {
	if b.app == nil {
		return "*Wallet Balances*\n\n_Application not connected. Balance data unavailable._"
	}

	appStatus := b.app.GetStatus()
	if appStatus == nil {
		return "*Wallet Balances*\n\nUnable to retrieve application status."
	}

	var sb strings.Builder
	sb.WriteString("*Wallet Balances*\n\n")

	if len(appStatus.Chains) == 0 {
		sb.WriteString("No chains configured.")
		return sb.String()
	}

	for chain, cs := range appStatus.Chains {
		statusIcon := "OFF"
		if cs.Healthy {
			statusIcon = "ON"
		}
		sb.WriteString(fmt.Sprintf("[%s] *%s*\n", statusIcon, chain))
		if cs.GasPrice != "" {
			sb.WriteString(fmt.Sprintf("  Gas: %s\n", cs.GasPrice))
		}
	}

	sb.WriteString("\n_Use the web dashboard for detailed balance info._")
	return sb.String()
}

// getRiskMessage returns real risk assessment from risk manager
func (b *Bot) getRiskMessage() string {
	if b.riskMgr == nil {
		return "*Risk Assessment*\n\n_Risk manager not connected. Risk data unavailable._"
	}

	limits := b.riskMgr.GetLimits()
	stats := b.riskMgr.GetDailyStats()
	tradingEnabled := b.riskMgr.IsTradingEnabled()

	var sb strings.Builder
	sb.WriteString("*Risk Assessment*\n\n")

	if tradingEnabled {
		sb.WriteString("Trading: ENABLED\n")
	} else {
		sb.WriteString("Trading: DISABLED\n")
	}

	if limits != nil {
		sb.WriteString(fmt.Sprintf("\n*Limits*\n"+
			"Max Position: $%s\n"+
			"Max Daily Loss: $%s\n"+
			"Max Slippage: %s%%\n"+
			"Max Gas Cost: $%s\n"+
			"Max Trades/Day: %d\n",
			limits.MaxPositionUSD.StringFixed(2),
			limits.MaxDailyLossUSD.StringFixed(2),
			limits.MaxSlippagePct.StringFixed(1),
			limits.MaxGasCostUSD.StringFixed(2),
			limits.MaxTradesPerDay,
		))
	}

	if stats != nil {
		sb.WriteString(fmt.Sprintf("\n*Today*\n"+
			"Trades: %d\n"+
			"Consecutive Losses: %d\n"+
			"Current Drawdown: %s%%\n"+
			"Max Drawdown: %s%%\n",
			stats.TradesExecuted,
			stats.ConsecutiveLosses,
			stats.Drawdown.StringFixed(1),
			stats.MaxDrawdown.StringFixed(1),
		))
	}

	return sb.String()
}

// SendMessage sends a message to the configured chat
func (b *Bot) SendMessage(text string) error {
	if !b.running.Load() {
		return nil
	}

	msg := tgbotapi.NewMessage(b.chatID, text)
	msg.ParseMode = "Markdown"
	msg.DisableWebPagePreview = true

	_, err := b.bot.Send(msg)
	if err != nil {
		atomic.AddUint64(&b.errorsCount, 1)
		return err
	}

	atomic.AddUint64(&b.messagesSent, 1)
	return nil
}

// reply sends a reply to a message
func (b *Bot) reply(chatID int64, messageID int, text string) {
	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = "Markdown"
	msg.ReplyToMessageID = messageID

	if _, err := b.bot.Send(msg); err != nil {
		logger.Error("Failed to send reply",
			logger.Err(err),
		)
	}
}

// NotifyOpportunity notifies about a detected opportunity
func (b *Bot) NotifyOpportunity(opp *detector.Opportunity) {
	if !b.notifyOnOpportunity {
		return
	}

	if opp.EstimatedProfitUSD.LessThan(b.minProfitNotify) {
		return
	}

	if !b.checkRateLimit("opportunity") {
		return
	}

	text := fmt.Sprintf("*Opportunity Detected*\n\n"+
		"Chain: `%s`\n"+
		"Type: `%s`\n"+
		"Tokens: %v\n"+
		"Spread: `%s%%` (%d bps)\n"+
		"Est. Profit: `$%s`\n"+
		"Liquidity: `$%s`\n"+
		"Gas Cost: `$%s`\n"+
		"Risk Score: `%d`",
		opp.Chain,
		opp.Type,
		opp.Tokens,
		opp.SpreadPct.StringFixed(2), opp.SpreadBps,
		opp.EstimatedProfitUSD.StringFixed(2),
		opp.AvailableLiquidityUSD.StringFixed(0),
		opp.EstimatedGasUSD.StringFixed(2),
		opp.RiskScore,
	)

	if len(opp.Path) > 0 {
		text += "\n\n*Path:*\n"
		for i, leg := range opp.Path {
			if leg != nil {
				text += fmt.Sprintf("%d. %s -> %s on %s\n", i+1, leg.TokenIn, leg.TokenOut, leg.DEX)
			}
		}
	}

	if err := b.SendMessage(text); err != nil {
		logger.Error("Failed to send opportunity notification",
			logger.Err(err),
		)
	}
}

// NotifyExecution notifies about an execution result
func (b *Bot) NotifyExecution(result *executor.ExecutionResult) {
	if !b.notifyOnExecution {
		return
	}

	var statusStr string
	switch result.Status {
	case executor.ExecutionStatusConfirmed:
		statusStr = "SUCCESS"
	case executor.ExecutionStatusFailed, executor.ExecutionStatusReverted:
		statusStr = "FAILED"
	default:
		statusStr = "PENDING"
	}

	text := fmt.Sprintf("*Execution %s*\n\n"+
		"ID: `%s`\n"+
		"Status: `%s`\n"+
		"Chain: `%s`\n",
		statusStr,
		result.ID[:8],
		result.Status,
		result.Opportunity.Chain,
	)

	if result.TxHash != "" {
		text += fmt.Sprintf("Tx: `%s`\n", result.TxHash[:16]+"...")
	}

	if result.Status == executor.ExecutionStatusConfirmed {
		profitDirection := "UP"
		if result.ActualProfitUSD.LessThan(decimal.Zero) {
			profitDirection = "DOWN"
		}

		text += fmt.Sprintf("\n(%s) *Financial*\n"+
			"Profit: `$%s`\n"+
			"Gas Cost: `$%s`\n"+
			"Slippage: `%s%%`\n",
			profitDirection,
			result.ActualProfitUSD.StringFixed(2),
			result.GasCostUSD.StringFixed(2),
			result.ActualSlippage.StringFixed(2),
		)
	}

	if result.Error != "" {
		text += fmt.Sprintf("\nError: `%s`", truncate(result.Error, 100))
	}

	text += fmt.Sprintf("\n\nDuration: `%v`", result.ExecutionTime.Round(time.Millisecond))

	if err := b.SendMessage(text); err != nil {
		logger.Error("Failed to send execution notification",
			logger.Err(err),
		)
	}
}

// NotifyError notifies about an error
func (b *Bot) NotifyError(err error, context string) {
	if !b.notifyOnError {
		return
	}

	if !b.checkRateLimit("error:" + context) {
		return
	}

	text := fmt.Sprintf("*Error*\n\n"+
		"Context: `%s`\n"+
		"Error: `%s`\n"+
		"Time: `%s`",
		context,
		truncate(err.Error(), 200),
		time.Now().Format(time.RFC3339),
	)

	if sendErr := b.SendMessage(text); sendErr != nil {
		logger.Error("Failed to send error notification",
			logger.Err(sendErr),
		)
	}
}

// NotifyRiskEvent notifies about a risk event
func (b *Bot) NotifyRiskEvent(event *risk.RiskEvent) {
	if !b.notifyOnRiskEvent {
		return
	}

	if !b.checkRateLimit("risk:" + string(event.Type)) {
		return
	}

	var severityStr string
	switch event.Severity {
	case risk.RiskLevelCritical:
		severityStr = "CRITICAL"
	case risk.RiskLevelHigh:
		severityStr = "HIGH"
	case risk.RiskLevelMedium:
		severityStr = "MEDIUM"
	default:
		severityStr = "LOW"
	}

	text := fmt.Sprintf("*Risk Alert [%s]*\n\n"+
		"Type: `%s`\n"+
		"Severity: `%s`\n"+
		"Message: %s\n"+
		"Time: `%s`",
		severityStr,
		event.Type,
		event.Severity,
		event.Message,
		event.Timestamp.Format(time.RFC3339),
	)

	if err := b.SendMessage(text); err != nil {
		logger.Error("Failed to send risk event notification",
			logger.Err(err),
		)
	}
}

// NotifyDailySummary sends daily summary
func (b *Bot) NotifyDailySummary(stats *risk.DailyStats) {
	var pnlStr string
	if stats.NetPnLUSD.GreaterThanOrEqual(decimal.Zero) {
		pnlStr = "PROFIT"
	} else {
		pnlStr = "LOSS"
	}

	text := fmt.Sprintf("*Daily Summary*\n\n"+
		"Date: `%s`\n\n"+
		"*Trading*\n"+
		"Trades: `%d`\n"+
		"Successful: `%d`\n"+
		"Failed: `%d`\n"+
		"Win Rate: `%s%%`\n\n"+
		"*Financial (%s)*\n"+
		"Profit: `$%s`\n"+
		"Loss: `$%s`\n"+
		"Net P&L: `$%s`\n"+
		"Gas Cost: `$%s`\n"+
		"Max Drawdown: `%s%%`",
		stats.Date.Format("2006-01-02"),
		stats.TradesExecuted,
		stats.TradesSuccessful,
		stats.TradesFailed,
		stats.WinRate.StringFixed(1),
		pnlStr,
		stats.ProfitUSD.StringFixed(2),
		stats.LossUSD.StringFixed(2),
		stats.NetPnLUSD.StringFixed(2),
		stats.GasCostUSD.StringFixed(2),
		stats.MaxDrawdown.StringFixed(1),
	)

	if err := b.SendMessage(text); err != nil {
		logger.Error("Failed to send daily summary",
			logger.Err(err),
		)
	}
}

// maxNotificationEntries caps the lastNotification map size to prevent unbounded growth
const maxNotificationEntries = 1000

// checkRateLimit checks if we can send a notification
func (b *Bot) checkRateLimit(key string) bool {
	b.rateLimitMu.Lock()
	defer b.rateLimitMu.Unlock()

	now := time.Now()

	lastTime, ok := b.lastNotification[key]
	if ok && now.Sub(lastTime) < b.rateLimitPeriod {
		return false
	}

	// Evict expired entries when map grows too large
	if len(b.lastNotification) >= maxNotificationEntries {
		for k, t := range b.lastNotification {
			if now.Sub(t) >= b.rateLimitPeriod {
				delete(b.lastNotification, k)
			}
		}
		// If still at limit after eviction, reject new keys
		if len(b.lastNotification) >= maxNotificationEntries {
			if !ok {
				return false
			}
		}
	}

	b.lastNotification[key] = now
	return true
}

// truncate truncates a string to max length
func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}
