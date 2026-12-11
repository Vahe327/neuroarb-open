package security

import (
	"time"

	"github.com/shopspring/decimal"
)

// HoneypotResult represents the result of a honeypot check
type HoneypotResult struct {
	Token       string          `json:"token"`
	Chain       string          `json:"chain"`
	IsHoneypot  bool            `json:"is_honeypot"`
	SafetyScore int             `json:"safety_score"` // 0-100, higher is safer
	Reasons     []string        `json:"reasons"`
	BuyTax      decimal.Decimal `json:"buy_tax"`
	SellTax     decimal.Decimal `json:"sell_tax"`
	TransferTax decimal.Decimal `json:"transfer_tax"`
	CanBuy      bool            `json:"can_buy"`
	CanSell     bool            `json:"can_sell"`
	MaxTxAmount decimal.Decimal `json:"max_tx_amount"` // As percentage of supply
	MaxWallet   decimal.Decimal `json:"max_wallet"`    // As percentage of supply

	// Contract analysis
	IsVerified       bool   `json:"is_verified"`
	HasProxy         bool   `json:"has_proxy"`
	HasMintFunction  bool   `json:"has_mint_function"`
	HasPauseFunction bool   `json:"has_pause_function"`
	HasBlacklist     bool   `json:"has_blacklist"`
	OwnerAddress     string `json:"owner_address"`
	IsRenounced      bool   `json:"is_renounced"`

	// Liquidity
	LiquidityUSD     decimal.Decimal `json:"liquidity_usd"`
	LiquidityLocked  bool            `json:"liquidity_locked"`
	LiquidityLockEnd time.Time       `json:"liquidity_lock_end"`

	// Trading
	HolderCount     int             `json:"holder_count"`
	TopHolderPct    decimal.Decimal `json:"top_holder_pct"`
	CreatorHoldings decimal.Decimal `json:"creator_holdings"`

	// Metadata
	CheckedAt  time.Time `json:"checked_at"`
	CheckedBy  string    `json:"checked_by"` // Which service performed the check
	Confidence int       `json:"confidence"` // Confidence in the result
}

// SecurityRisk represents a security risk
type SecurityRisk struct {
	Type        RiskType `json:"type"`
	Severity    Severity `json:"severity"`
	Description string   `json:"description"`
	Suggestion  string   `json:"suggestion"`
	Score       int      `json:"score"` // Impact on safety score
}

// RiskType represents the type of security risk
type RiskType string

const (
	RiskTypeHoneypot          RiskType = "honeypot"
	RiskTypeHighTax           RiskType = "high_tax"
	RiskTypeLowLiquidity      RiskType = "low_liquidity"
	RiskTypeUnverified        RiskType = "unverified"
	RiskTypeProxy             RiskType = "proxy"
	RiskTypeMintable          RiskType = "mintable"
	RiskTypePausable          RiskType = "pausable"
	RiskTypeBlacklist         RiskType = "blacklist"
	RiskTypeOwnership         RiskType = "ownership"
	RiskTypeConcentration     RiskType = "concentration"
	RiskTypeNewToken          RiskType = "new_token"
	RiskTypeLiquidityUnlocked RiskType = "liquidity_unlocked"
)

// Severity represents risk severity
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityHigh     Severity = "high"
	SeverityMedium   Severity = "medium"
	SeverityLow      Severity = "low"
	SeverityInfo     Severity = "info"
)

// ContractInfo represents contract information
type ContractInfo struct {
	Address     string    `json:"address"`
	Chain       string    `json:"chain"`
	Name        string    `json:"name"`
	Symbol      string    `json:"symbol"`
	Decimals    uint8     `json:"decimals"`
	TotalSupply string    `json:"total_supply"`
	Owner       string    `json:"owner"`
	Creator     string    `json:"creator"`
	CreatedAt   time.Time `json:"created_at"`
	IsVerified  bool      `json:"is_verified"`
	SourceCode  string    `json:"source_code,omitempty"`
	ABI         string    `json:"abi,omitempty"`
	Bytecode    string    `json:"bytecode,omitempty"`

	// Analysis results
	HasDangerousFunctions []string `json:"has_dangerous_functions"`
	HasHiddenFees         bool     `json:"has_hidden_fees"`
	HasHiddenOwner        bool     `json:"has_hidden_owner"`
	HasExternalCalls      bool     `json:"has_external_calls"`
}

// SimulationResult represents the result of a trade simulation
type SimulationResult struct {
	Token        string          `json:"token"`
	Chain        string          `json:"chain"`
	CanBuy       bool            `json:"can_buy"`
	CanSell      bool            `json:"can_sell"`
	BuyGas       uint64          `json:"buy_gas"`
	SellGas      uint64          `json:"sell_gas"`
	BuyTax       decimal.Decimal `json:"buy_tax"`
	SellTax      decimal.Decimal `json:"sell_tax"`
	BuySlippage  decimal.Decimal `json:"buy_slippage"`
	SellSlippage decimal.Decimal `json:"sell_slippage"`
	Error        string          `json:"error,omitempty"`
	SimulatedAt  time.Time       `json:"simulated_at"`
}

// SecurityConfig holds security module configuration
type SecurityConfig struct {
	// Honeypot detection
	EnableHoneypotCheck bool
	HoneypotCacheTTL    time.Duration
	MaxTaxThreshold     decimal.Decimal // Maximum acceptable tax (percentage)
	MinSafetyScore      int             // Minimum safety score to trade

	// Simulation
	EnableSimulation   bool
	SimulationTimeout  time.Duration
	SimulationGasLimit uint64

	// External services
	UseGoPlus     bool
	GoPlusAPIKey  string
	UseHoneypotIs bool

	// Blacklist
	EnableBlacklist   bool
	BlacklistTokens   []string
	BlacklistCreators []string

	// Whitelist
	EnableWhitelist bool
	WhitelistTokens []string
}

// SecurityStats holds security module statistics
type SecurityStats struct {
	TotalChecks       uint64        `json:"total_checks"`
	HoneypotDetected  uint64        `json:"honeypot_detected"`
	SafeTokens        uint64        `json:"safe_tokens"`
	SimulationsRun    uint64        `json:"simulations_run"`
	SimulationsFailed uint64        `json:"simulations_failed"`
	AverageCheckTime  time.Duration `json:"average_check_time"`
	CacheHits         uint64        `json:"cache_hits"`
	CacheMisses       uint64        `json:"cache_misses"`
	LastCheckTime     time.Time     `json:"last_check_time"`
}

// GoPlusResponse represents response from GoPlus API
type GoPlusResponse struct {
	Code    int                        `json:"code"`
	Message string                     `json:"message"`
	Result  map[string]GoPlusTokenInfo `json:"result"`
}

// GoPlusTokenInfo represents token info from GoPlus
type GoPlusTokenInfo struct {
	// Basic info
	TokenName   string `json:"token_name"`
	TokenSymbol string `json:"token_symbol"`
	TotalSupply string `json:"total_supply"`
	HolderCount string `json:"holder_count"`

	// Ownership
	Owner          string `json:"owner_address"`
	Creator        string `json:"creator_address"`
	OwnerBalance   string `json:"owner_balance"`
	OwnerPercent   string `json:"owner_percent"`
	CreatorBalance string `json:"creator_balance"`
	CreatorPercent string `json:"creator_percent"`

	// Flags (string "0" or "1")
	IsOpenSource         string `json:"is_open_source"`
	IsProxy              string `json:"is_proxy"`
	IsMintable           string `json:"is_mintable"`
	CanTakeBackOwnership string `json:"can_take_back_ownership"`
	OwnerChangeBalance   string `json:"owner_change_balance"`
	HiddenOwner          string `json:"hidden_owner"`
	Selfdestruct         string `json:"selfdestruct"`
	ExternalCall         string `json:"external_call"`

	// Trading
	IsHoneypot              string `json:"is_honeypot"`
	HoneypotWithSameCreator string `json:"honeypot_with_same_creator"`
	BuyTax                  string `json:"buy_tax"`
	SellTax                 string `json:"sell_tax"`
	CannotBuy               string `json:"cannot_buy"`
	CannotSellAll           string `json:"cannot_sell_all"`
	SlippageModifiable      string `json:"slippage_modifiable"`
	IsBlacklisted           string `json:"is_blacklisted"`
	IsWhitelisted           string `json:"is_whitelisted"`
	IsAntiWhale             string `json:"is_anti_whale"`
	AntiWhaleModifiable     string `json:"anti_whale_modifiable"`
	TradingCooldown         string `json:"trading_cooldown"`
	TransferPausable        string `json:"transfer_pausable"`

	// Liquidity
	LpHolderCount string `json:"lp_holder_count"`
	LpTotalSupply string `json:"lp_total_supply"`
	IsInDex       string `json:"is_in_dex"`

	// DEX info
	DEX []struct {
		Name      string `json:"name"`
		Liquidity string `json:"liquidity"`
		Pair      string `json:"pair"`
	} `json:"dex"`

	// Holders
	Holders []struct {
		Address    string `json:"address"`
		Balance    string `json:"balance"`
		Percent    string `json:"percent"`
		IsContract string `json:"is_contract"`
		IsLocked   string `json:"is_locked"`
		Tag        string `json:"tag"`
	} `json:"holders"`

	// LP holders
	LPHolders []struct {
		Address    string `json:"address"`
		Balance    string `json:"balance"`
		Percent    string `json:"percent"`
		IsContract string `json:"is_contract"`
		IsLocked   string `json:"is_locked"`
		Tag        string `json:"tag"`
		LockDetail *struct {
			EndTime string `json:"end_time"`
		} `json:"NFTList,omitempty"`
	} `json:"lp_holders"`

	TrustList string `json:"trust_list"`
	Note      string `json:"note"`
}
