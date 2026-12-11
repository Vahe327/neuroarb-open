package executor

import (
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

// LIQUIDATION MODULE — Types
// Shared types for Venus (BSC), Aave V3 (Avalanche), and Benqi (Avalanche)
// liquidation monitoring and execution.

// BorrowerTier determines scan frequency based on health factor proximity.
type BorrowerTier int

const (
	BorrowerTierCold BorrowerTier = iota // HF > 1.20: scan every 100 blocks
	BorrowerTierWarm                     // HF 1.05-1.20: scan every 10 blocks
	BorrowerTierHot                      // HF < 1.05: scan every block
)

// String returns human-readable tier name.
func (t BorrowerTier) String() string {
	switch t {
	case BorrowerTierCold:
		return "COLD"
	case BorrowerTierWarm:
		return "WARM"
	case BorrowerTierHot:
		return "HOT"
	default:
		return "UNKNOWN"
	}
}

// LendingProtocol identifies the lending protocol.
type LendingProtocol int

const (
	ProtocolVenus             LendingProtocol = iota // BSC — Compound fork
	ProtocolAaveV3                                   // Avalanche — Aave V3
	ProtocolBenqi                                    // Avalanche — Compound fork
	ProtocolAaveV3BSC                                // BSC — Aave V3 fork (0xcB0620b) — dormant
	ProtocolAaveV3OfficialBSC                        // BSC — Official Aave V3 (0x6807dc9) — active
	ProtocolBankerJoe                                // Avalanche — Compound fork (Trader Joe)
	ProtocolAaveV3Sonic                              // Sonic — Aave V3
	ProtocolSiloV2Sonic                              // Sonic — Silo V2 (primary lending, $500M+ TVL)
)

// String returns protocol name.
func (p LendingProtocol) String() string {
	switch p {
	case ProtocolVenus:
		return "venus"
	case ProtocolAaveV3:
		return "aave_v3"
	case ProtocolBenqi:
		return "benqi"
	case ProtocolAaveV3BSC:
		return "aave_v3_bsc_fork"
	case ProtocolAaveV3OfficialBSC:
		return "aave_v3_bsc"
	case ProtocolBankerJoe:
		return "banker_joe"
	case ProtocolAaveV3Sonic:
		return "aave_v3_sonic"
	case ProtocolSiloV2Sonic:
		return "silo_v2_sonic"
	default:
		return "unknown"
	}
}

// Chain returns the chain for this protocol.
func (p LendingProtocol) Chain() string {
	switch p {
	case ProtocolVenus, ProtocolAaveV3BSC, ProtocolAaveV3OfficialBSC:
		return "bsc"
	case ProtocolAaveV3, ProtocolBenqi, ProtocolBankerJoe:
		return "avalanche"
	case ProtocolAaveV3Sonic, ProtocolSiloV2Sonic:
		return "sonic"
	default:
		return ""
	}
}

// LiquidationFlashSource identifies the flash loan provider (matches Solidity enum).
const (
	LiqFlashAAVE     uint8 = 0 // AAVE V3 flashLoanSimple — 0.05% fee (both chains)
	LiqFlashPCSV3    uint8 = 1 // PancakeSwap V3 flash — 0% fee (BSC only)
	LiqFlashAAVEV2   uint8 = 2 // AAVE V2 flashLoan — 0.09% fee (Avalanche only)
	LiqFlashDEXV2    uint8 = 3 // DEX V2 flash swap — pool fee (any token with liquidity)
	LiqFlashBalancer uint8 = 4 // Balancer/BEETS Vault flash loan — 0% fee (Sonic)
)

// DiscoveredBorrower carries both address and source protocol from event subscriptions.
// Ensures borrowers discovered via BankerJoe/Benqi events get the correct protocol
// instead of a per-chain default.
type DiscoveredBorrower struct {
	Address  common.Address
	Protocol LendingProtocol
}

// FlashLoanSource describes a validated flash loan source for a specific token.
type FlashLoanSource struct {
	SourceID uint8           // LiqFlashAAVE / LiqFlashAAVEV2 / LiqFlashDEXV2
	Pool     common.Address  // Aave Pool or DEX pair address
	Fee      decimal.Decimal // Fee as fraction (e.g. 0.0005 for 5 bps)
}

// LiquidationProtocolID matches the Solidity enum LiquidationProtocol.
const (
	LiqProtocolVenus  uint8 = 0
	LiqProtocolAaveV3 uint8 = 1
	LiqProtocolBenqi  uint8 = 2
	LiqProtocolSiloV2 uint8 = 3 // Sonic — matches SonicLiquidationBot_FeeM.sol LiqProtocol.SiloV2
)

// Market types

// LendingMarket describes a single market in a lending protocol.
type LendingMarket struct {
	MarketAddress      common.Address // vToken (Venus/Benqi) or aToken (Aave)
	Underlying         common.Address // Underlying ERC20 token
	Symbol             string
	Decimals           uint8 // vToken/cToken decimals (typically 8)
	UnderlyingDecimals uint8 // Underlying ERC20 decimals (e.g. 18 for WBNB, 6 for USDC)
	IsListed           bool
	IsNativeMarket     bool // vBNB or qiAVAX — requires special handling

	// Compound fork only
	CollateralFactorMantissa *big.Int // 1e18 scale

	// Aave V3 only
	LiquidationBonusBps     uint16 // e.g. 500 = 5%
	LiquidationThresholdBps uint16 // e.g. 8250 = 82.5%
}

// Borrower position

// BorrowerPosition tracks a borrower's health across scans.
type BorrowerPosition struct {
	Address  common.Address
	Protocol LendingProtocol
	Chain    string

	// Health metrics (decimal, not float)
	HealthFactor decimal.Decimal // Aave: HF/1e18; Venus/Benqi: derived
	Shortfall    *big.Int        // Venus/Benqi: >0 means liquidatable
	Liquidity    *big.Int        // Venus/Benqi: remaining liquidity
	TotalDebtUSD decimal.Decimal
	TotalCollUSD decimal.Decimal

	// Tier for scan frequency
	Tier             BorrowerTier
	LastScannedAt    time.Time
	LastScannedBlock uint64

	// Detailed position (populated when liquidation candidate)
	DebtMarkets []MarketPosition // Each market the user is borrowing from
	CollMarkets []MarketPosition // Each market the user has collateral in
}

// MarketPosition describes a single market position for a borrower.
type MarketPosition struct {
	Market            common.Address // vToken/qiToken/aToken address
	Underlying        common.Address // underlying ERC20
	Symbol            string
	Decimals          uint8
	BalanceUnderlying *big.Int        // borrow or supply balance in underlying units
	ValueUSD          decimal.Decimal // USD value (from oracle price)
}

// Borrower snapshot DTO (for WS dashboard broadcast)

// BorrowerPositionDTO is a JSON-friendly borrower position for WS broadcast.
type BorrowerPositionDTO struct {
	Address      string `json:"address"`
	Protocol     string `json:"protocol"`
	Chain        string `json:"chain"`
	HealthFactor string `json:"health_factor"`
	TotalDebtUSD string `json:"total_debt_usd"`
	TotalCollUSD string `json:"total_coll_usd"`
	Shortfall    string `json:"shortfall,omitempty"`
	Liquidity    string `json:"liquidity,omitempty"`
	Tier         string `json:"tier"`
	LastScanned  string `json:"last_scanned"`
}

// BorrowerSnapshotDTO is a per-chain borrower snapshot for the dashboard.
type BorrowerSnapshotDTO struct {
	BSC       []BorrowerPositionDTO `json:"bsc"`
	Avalanche []BorrowerPositionDTO `json:"avalanche"`
	Sonic     []BorrowerPositionDTO `json:"sonic"`
	// Total tracked (including unscanned HF=999 borrowers)
	BSCTotal       int `json:"bsc_total"`
	AvalancheTotal int `json:"avalanche_total"`
	SonicTotal     int `json:"sonic_total"`
}

// Liquidation opportunity

// LiquidationOpportunity is a fully evaluated liquidation candidate ready for execution.
type LiquidationOpportunity struct {
	ID       string
	Borrower common.Address
	Protocol LendingProtocol
	Chain    string

	// Debt to repay
	DebtMarket     common.Address
	DebtToken      common.Address
	DebtSymbol     string
	DebtDecimals   uint8
	RepayAmount    *big.Int // in debt token units
	RepayAmountUSD decimal.Decimal

	// Collateral to receive
	CollMarket    common.Address
	CollToken     common.Address
	CollSymbol    string
	CollDecimals  uint8
	CollAmount    *big.Int // expected collateral received (with bonus)
	CollAmountUSD decimal.Decimal

	// Profit calculation (all decimal)
	LiquidationBonus decimal.Decimal // e.g. 1.05 for 5% bonus
	FlashFeeUSD      decimal.Decimal
	GasCostUSD       decimal.Decimal
	DexSlippageUSD   decimal.Decimal
	NetProfitUSD     decimal.Decimal

	// Same-token liquidation (collateral == debt, no DEX swap needed)
	SameToken bool

	// DEX sale path (to sell collateral → repay debt token)
	DexPool        common.Address
	DexFeeBps      uint64
	ZeroForOne     bool     // swap direction on V2 pool
	ExpectedOutput *big.Int // debt token amount from DEX sale

	// Flash loan
	FlashSource uint8 // LiqFlashAAVE / LiqFlashPCSV3 / LiqFlashDODO
	FlashPool   common.Address

	// Swap route (nil = single-hop via DexPool; set = multi-hop)
	SwapRoute *SwapRoute

	// Metadata
	DetectedAt   time.Time
	BlockNumber  uint64
	HealthFactor decimal.Decimal

	// Speculative: HF is between 1.0 and speculative threshold (e.g. 1.003).
	// eth_call may revert with HealthFactorNotBelowThreshold — that's expected.
	// Do NOT penalize circuit breaker or set long cooldowns on speculative reverts.
	Speculative bool

	// Skip-sim for pre-built HOT positions (HF < 1.05)
	SkipSim          bool   // Skip eth_call sim, use prebuilt calldata
	PrebuiltCalldata []byte // Pre-packed ABI calldata from HOT cache
	PrebuiltGasLimit uint64 // Gas limit from precomputation (default 3M)

	// Pyth oracle bundling — raw VAA data to include in TX for atomic price update
	PythUpdateData [][]byte // Pyth VAA data arrays (nil = no Pyth bundling)

	// Pipeline latency tracking (E2E measurement)
	ScanStartedAt time.Time // when scanAtBlock started for this block
	EvalStartedAt time.Time // when evaluateAndQueue started
	FlashRouteAt  time.Time // when flash+route parallel discovery started
	QueuedAt      time.Time // when queued to oppChan
	ExecPickedAt  time.Time // when executionLoop picked from channel
}

// Liquidation result

// PipelineLatency holds per-stage timing breakdown for a single liquidation pipeline run.
// All values in milliseconds. Sent to frontend via WS for real-time monitoring.
type PipelineLatency struct {
	Chain        string `json:"chain"`
	Protocol     string `json:"protocol"`
	ScanMs       int64  `json:"scan_ms"`        // scanAtBlock → ScanBorrowerHealth RPC
	EvalMs       int64  `json:"eval_ms"`        // evaluateAndQueue → FindLiquidationOpportunity RPC
	FlashRouteMs int64  `json:"flash_route_ms"` // parallel flash+route discovery
	QueueMs      int64  `json:"queue_ms"`       // time in oppChan (queue → pickup)
	PreflightMs  int64  `json:"preflight_ms"`   // preflight health check
	SimMs        int64  `json:"sim_ms"`         // eth_call simulation
	BuildSignMs  int64  `json:"build_sign_ms"`  // TX build + sign
	SendMs       int64  `json:"send_ms"`        // TX broadcast
	TotalMs      int64  `json:"total_ms"`       // scan start → TX sent (E2E)
	ReceiptMs    int64  `json:"receipt_ms"`     // TX sent → receipt confirmed
	Success      bool   `json:"success"`
}

// LiquidationResult tracks the outcome of a liquidation execution.
type LiquidationResult struct {
	OpportunityID  string
	Borrower       common.Address
	Protocol       LendingProtocol
	Chain          string
	TxHash         common.Hash
	BlockNumber    uint64
	GasUsed        uint64
	GasPrice       *big.Int
	Success        bool
	ProfitActual   decimal.Decimal
	ProfitExpected decimal.Decimal
	Error          string
	ExecutedAt     time.Time
	Latency        *PipelineLatency // nil if pipeline didn't reach TX send
	SkipSimRevert  bool             // TX reverted from skip-sim path, don't penalize circuit breaker
}

// latencyAggregator tracks per-chain rolling latency statistics.
type latencyAggregator struct {
	mu      sync.RWMutex
	samples map[string][]PipelineLatency // chain → last N samples
	maxSize int
}

func newLatencyAggregator(maxSize int) *latencyAggregator {
	return &latencyAggregator{
		samples: make(map[string][]PipelineLatency),
		maxSize: maxSize,
	}
}

func (la *latencyAggregator) Add(l PipelineLatency) {
	la.mu.Lock()
	defer la.mu.Unlock()
	s := la.samples[l.Chain]
	s = append(s, l)
	if len(s) > la.maxSize {
		s = s[len(s)-la.maxSize:]
	}
	la.samples[l.Chain] = s
}

// Stats returns avg/p50/p95/max for each chain. Returns nil map if no samples.
func (la *latencyAggregator) Stats() map[string]*LatencyStats {
	la.mu.RLock()
	defer la.mu.RUnlock()
	result := make(map[string]*LatencyStats)
	for chain, samples := range la.samples {
		if len(samples) == 0 {
			continue
		}
		st := &LatencyStats{Count: len(samples)}
		var totalSum, scanSum, evalSum, flashSum, queueSum, preflightSum, simSum, sendSum int64
		for _, s := range samples {
			totalSum += s.TotalMs
			scanSum += s.ScanMs
			evalSum += s.EvalMs
			flashSum += s.FlashRouteMs
			queueSum += s.QueueMs
			preflightSum += s.PreflightMs
			simSum += s.SimMs
			sendSum += s.SendMs
		}
		n := int64(len(samples))
		st.AvgTotalMs = totalSum / n
		st.AvgScanMs = scanSum / n
		st.AvgEvalMs = evalSum / n
		st.AvgFlashRouteMs = flashSum / n
		st.AvgQueueMs = queueSum / n
		st.AvgPreflightMs = preflightSum / n
		st.AvgSimMs = simSum / n
		st.AvgSendMs = sendSum / n
		// Max total
		for _, s := range samples {
			if s.TotalMs > st.MaxTotalMs {
				st.MaxTotalMs = s.TotalMs
			}
		}
		result[chain] = st
	}
	return result
}

// LatencyStats holds aggregated latency statistics per chain.
type LatencyStats struct {
	Count           int   `json:"count"`
	AvgTotalMs      int64 `json:"avg_total_ms"`
	AvgScanMs       int64 `json:"avg_scan_ms"`
	AvgEvalMs       int64 `json:"avg_eval_ms"`
	AvgFlashRouteMs int64 `json:"avg_flash_route_ms"`
	AvgQueueMs      int64 `json:"avg_queue_ms"`
	AvgPreflightMs  int64 `json:"avg_preflight_ms"`
	AvgSimMs        int64 `json:"avg_sim_ms"`
	AvgSendMs       int64 `json:"avg_send_ms"`
	MaxTotalMs      int64 `json:"max_total_ms"`
}

// Account liquidity result (Venus / Benqi Comptroller.getAccountLiquidity)

// CompoundAccountLiquidity holds the result of Comptroller.getAccountLiquidity().
type CompoundAccountLiquidity struct {
	Error     *big.Int // 0 = success
	Liquidity *big.Int // excess liquidity (>0 means healthy)
	Shortfall *big.Int // shortfall (>0 means liquidatable)
}

// Multi-hop swap route

// SwapRoute describes a DEX swap path for selling collateral → debt token.
// Can be single-hop (1 pool) or multi-hop (2-3 pools via intermediates).
type SwapRoute struct {
	Hops        []SwapHop // ordered list of hops
	TotalOutput *big.Int  // expected final output in debt token units
	IsMultiHop  bool      // true if len(Hops) > 1
}

// SwapHop describes a single pool swap in a route (V2 or V3).
type SwapHop struct {
	Pool       common.Address
	TokenIn    common.Address
	TokenOut   common.Address
	ZeroForOne bool     // true if tokenIn is token0 in the pool
	FeeBps     uint64   // pool fee in basis points
	ReserveIn  *big.Int // V2: reserve of tokenIn side (for liquidity sizing)
	ReserveOut *big.Int // V2: reserve of tokenOut side
	// V3 pool fields
	IsV3         bool     // true for V3 pools (different swap callback)
	V3Fee        uint32   // V3 fee tier (100/500/2500/10000)
	SqrtPriceX96 *big.Int // V3 current sqrt price
	Liquidity    *big.Int // V3 current liquidity
	Tick         int32    // V3 current tick
}

// Thread-safe borrower map

// BorrowerMap is a thread-safe map of borrower positions.
type BorrowerMap struct {
	mu   sync.RWMutex
	data map[common.Address]*BorrowerPosition
}

// NewBorrowerMap creates a new empty borrower map.
func NewBorrowerMap() *BorrowerMap {
	return &BorrowerMap{
		data: make(map[common.Address]*BorrowerPosition),
	}
}

// Get returns a shallow copy of the borrower position, or nil if not found.
// Returns a copy to prevent data races when reading fields outside the lock.
func (bm *BorrowerMap) Get(addr common.Address) *BorrowerPosition {
	bm.mu.RLock()
	defer bm.mu.RUnlock()
	pos, ok := bm.data[addr]
	if !ok || pos == nil {
		return nil
	}
	cp := *pos
	if pos.Shortfall != nil {
		cp.Shortfall = new(big.Int).Set(pos.Shortfall)
	}
	if pos.Liquidity != nil {
		cp.Liquidity = new(big.Int).Set(pos.Liquidity)
	}
	// Deep copy slices to prevent data races on slice headers
	if pos.DebtMarkets != nil {
		cp.DebtMarkets = make([]MarketPosition, len(pos.DebtMarkets))
		for i, m := range pos.DebtMarkets {
			cp.DebtMarkets[i] = m
			if m.BalanceUnderlying != nil {
				cp.DebtMarkets[i].BalanceUnderlying = new(big.Int).Set(m.BalanceUnderlying)
			}
		}
	}
	if pos.CollMarkets != nil {
		cp.CollMarkets = make([]MarketPosition, len(pos.CollMarkets))
		for i, m := range pos.CollMarkets {
			cp.CollMarkets[i] = m
			if m.BalanceUnderlying != nil {
				cp.CollMarkets[i].BalanceUnderlying = new(big.Int).Set(m.BalanceUnderlying)
			}
		}
	}
	return &cp
}

// Set adds or updates a borrower position.
func (bm *BorrowerMap) Set(addr common.Address, pos *BorrowerPosition) {
	bm.mu.Lock()
	defer bm.mu.Unlock()
	bm.data[addr] = pos
}

// Update atomically modifies a borrower position while holding the write lock.
// Prevents race condition when mutating fields on a *BorrowerPosition obtained via Get().
func (bm *BorrowerMap) Update(addr common.Address, fn func(pos *BorrowerPosition)) {
	bm.mu.Lock()
	defer bm.mu.Unlock()
	if pos, ok := bm.data[addr]; ok {
		fn(pos)
	}
}

// Delete removes a borrower from the map.
func (bm *BorrowerMap) Delete(addr common.Address) {
	bm.mu.Lock()
	defer bm.mu.Unlock()
	delete(bm.data, addr)
}

// Len returns the number of tracked borrowers.
func (bm *BorrowerMap) Len() int {
	bm.mu.RLock()
	defer bm.mu.RUnlock()
	return len(bm.data)
}

// GetByTier returns all borrowers matching the given tier.
func (bm *BorrowerMap) GetByTier(tier BorrowerTier) []common.Address {
	bm.mu.RLock()
	defer bm.mu.RUnlock()
	result := make([]common.Address, 0, 256)
	for addr, pos := range bm.data {
		if pos.Tier == tier {
			result = append(result, addr)
		}
	}
	return result
}

// GetAll returns all tracked borrower addresses.
func (bm *BorrowerMap) GetAll() []common.Address {
	bm.mu.RLock()
	defer bm.mu.RUnlock()
	result := make([]common.Address, 0, len(bm.data))
	for addr := range bm.data {
		result = append(result, addr)
	}
	return result
}

// ForEach calls fn for each borrower position under the read lock.
// The BorrowerPosition passed to fn is a READ-ONLY reference — do not mutate.
// Provides encapsulated iteration without exposing internal mutex.
func (bm *BorrowerMap) ForEach(fn func(pos *BorrowerPosition)) {
	bm.mu.RLock()
	defer bm.mu.RUnlock()
	for _, pos := range bm.data {
		fn(pos)
	}
}

// GetAllNonCold returns WARM + HOT borrowers (for emergency rescan).
func (bm *BorrowerMap) GetAllNonCold() []common.Address {
	bm.mu.RLock()
	defer bm.mu.RUnlock()
	result := make([]common.Address, 0, 256)
	for addr, pos := range bm.data {
		if pos.Tier != BorrowerTierCold {
			result = append(result, addr)
		}
	}
	return result
}

// GetAddresses returns copies of positions for the given addresses.
func (bm *BorrowerMap) GetAddresses(addrs []common.Address) []*BorrowerPosition {
	bm.mu.RLock()
	defer bm.mu.RUnlock()
	result := make([]*BorrowerPosition, 0, len(addrs))
	for _, addr := range addrs {
		if pos, ok := bm.data[addr]; ok {
			cp := *pos
			if pos.Shortfall != nil {
				cp.Shortfall = new(big.Int).Set(pos.Shortfall)
			}
			if pos.Liquidity != nil {
				cp.Liquidity = new(big.Int).Set(pos.Liquidity)
			}
			// Deep copy slices (same as Get)
			if pos.DebtMarkets != nil {
				cp.DebtMarkets = make([]MarketPosition, len(pos.DebtMarkets))
				for i, m := range pos.DebtMarkets {
					cp.DebtMarkets[i] = m
					if m.BalanceUnderlying != nil {
						cp.DebtMarkets[i].BalanceUnderlying = new(big.Int).Set(m.BalanceUnderlying)
					}
				}
			}
			if pos.CollMarkets != nil {
				cp.CollMarkets = make([]MarketPosition, len(pos.CollMarkets))
				for i, m := range pos.CollMarkets {
					cp.CollMarkets[i] = m
					if m.BalanceUnderlying != nil {
						cp.CollMarkets[i].BalanceUnderlying = new(big.Int).Set(m.BalanceUnderlying)
					}
				}
			}
			result = append(result, &cp)
		}
	}
	return result
}

// Speed optimization types (OPT-4/6/8)

// liqFactory holds a DEX factory address and its default fee.
type liqFactory struct {
	Addr    common.Address
	Fee     uint64
	Solidly bool // true for Solidly-forked factories (getPair has 3 params)
}

// PreScreenParams holds per-chain pre-screening parameters updated from real data.
// Shared by all monitors on the same chain. Updated in refreshGasPriceLoop.
type PreScreenParams struct {
	mu           sync.RWMutex
	gasUSD       decimal.Decimal // Estimated gas cost in USD for one liquidation TX
	minProfitUSD decimal.Decimal // Minimum net profit to pass pre-screening
}

// Get returns current pre-screening parameters (lock-free read).
func (p *PreScreenParams) Get() (gasUSD, minProfitUSD decimal.Decimal) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.gasUSD, p.minProfitUSD
}

// Set updates pre-screening parameters from fresh data.
func (p *PreScreenParams) Set(gasUSD, minProfitUSD decimal.Decimal) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gasUSD = gasUSD
	p.minProfitUSD = minProfitUSD
}

// gasPriceCache stores per-block cached gas prices to avoid RPC calls per TX.
type gasPriceCache struct {
	mu         sync.RWMutex
	bscPrice   *big.Int
	bscBlock   uint64
	avaxPrice  *big.Int
	avaxBlock  uint64
	avaxTip    *big.Int
	sonicPrice *big.Int
	sonicBlock uint64
	sonicTip   *big.Int
}

// get returns cached gas price and tip for a chain. Returns nil if not cached.
func (c *gasPriceCache) get(chain string) (gasPrice *big.Int, gasTip *big.Int, ok bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if chain == "bsc" {
		if c.bscPrice != nil {
			return new(big.Int).Set(c.bscPrice), nil, true
		}
	} else if chain == "avalanche" {
		if c.avaxPrice != nil {
			tip := c.avaxTip
			if tip != nil {
				tip = new(big.Int).Set(tip)
			}
			return new(big.Int).Set(c.avaxPrice), tip, true
		}
	} else if chain == "sonic" {
		if c.sonicPrice != nil {
			tip := c.sonicTip
			if tip != nil {
				tip = new(big.Int).Set(tip)
			}
			return new(big.Int).Set(c.sonicPrice), tip, true
		}
	}
	return nil, nil, false
}

// set updates cached gas price for a chain.
func (c *gasPriceCache) set(chain string, gasPrice *big.Int, gasTip *big.Int, blockNum uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if chain == "bsc" {
		c.bscPrice = new(big.Int).Set(gasPrice)
		c.bscBlock = blockNum
	} else if chain == "avalanche" {
		c.avaxPrice = new(big.Int).Set(gasPrice)
		c.avaxBlock = blockNum
		if gasTip != nil {
			c.avaxTip = new(big.Int).Set(gasTip)
		}
	} else if chain == "sonic" {
		c.sonicPrice = new(big.Int).Set(gasPrice)
		c.sonicBlock = blockNum
		if gasTip != nil {
			c.sonicTip = new(big.Int).Set(gasTip)
		}
	}
}

// setBlock updates the cached block number for a chain without changing gas prices.
// MEV-OPT: Called from subscribeAndScan on each newHeads header for instant block caching.
func (c *gasPriceCache) setBlock(chain string, blockNum uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if chain == "bsc" {
		c.bscBlock = blockNum
	} else if chain == "avalanche" {
		c.avaxBlock = blockNum
	} else if chain == "sonic" {
		c.sonicBlock = blockNum
	}
}

// getBlock returns the last cached block number for a chain.
func (c *gasPriceCache) getBlock(chain string) uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if chain == "bsc" {
		return c.bscBlock
	} else if chain == "sonic" {
		return c.sonicBlock
	}
	return c.avaxBlock
}

// RouteCache stores cached DEX pool data for known token pairs.
// Eliminates RPC calls for route discovery on cache hit.
type RouteCache struct {
	mu    sync.RWMutex
	pools map[routeCacheKey]*CachedRoute
}

type routeCacheKey struct {
	tokenA common.Address // canonical min
	tokenB common.Address // canonical max
	chain  string
}

// CachedRoute holds the best known swap route for a token pair.
type CachedRoute struct {
	// All pools found for this pair (direct and multi-hop)
	DirectPools []CachedPool
	// Best multi-hop route (if any — better output than any direct pool)
	BestMultiHop *SwapRoute

	LastRefreshedBlock uint64
	LastRefreshedAt    time.Time
}

// CachedPool holds a single DEX pool's data (V2 or V3).
type CachedPool struct {
	Factory  common.Address
	Pool     common.Address
	FeeBps   uint64
	Reserve0 *big.Int // token0 reserve (V2) or nil (V3)
	Reserve1 *big.Int // token1 reserve (V2) or nil (V3)

	// V3 pool fields
	IsV3         bool
	V3Fee        uint32
	SqrtPriceX96 *big.Int
	Liquidity    *big.Int
	ZeroForOne   bool
}

// NewRouteCache creates a new empty route cache.
func NewRouteCache() *RouteCache {
	return &RouteCache{
		pools: make(map[routeCacheKey]*CachedRoute),
	}
}

func makeRouteCacheKey(tokenA, tokenB common.Address, chain string) routeCacheKey {
	if tokenA.Hex() > tokenB.Hex() {
		tokenA, tokenB = tokenB, tokenA
	}
	return routeCacheKey{tokenA: tokenA, tokenB: tokenB, chain: chain}
}

// Get returns cached route data for a token pair, or nil if not cached/stale.
func (rc *RouteCache) Get(tokenA, tokenB common.Address, chain string, currentBlock uint64, maxAge uint64) *CachedRoute {
	rc.mu.RLock()
	defer rc.mu.RUnlock()
	key := makeRouteCacheKey(tokenA, tokenB, chain)
	entry, ok := rc.pools[key]
	if !ok || currentBlock < entry.LastRefreshedBlock || currentBlock-entry.LastRefreshedBlock > maxAge {
		return nil
	}
	// Return a shallow copy to prevent concurrent mutation of shared data
	cp := *entry
	if entry.DirectPools != nil {
		cp.DirectPools = make([]CachedPool, len(entry.DirectPools))
		copy(cp.DirectPools, entry.DirectPools)
	}
	return &cp
}

// Set stores route data for a token pair.
func (rc *RouteCache) Set(tokenA, tokenB common.Address, chain string, entry *CachedRoute) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	key := makeRouteCacheKey(tokenA, tokenB, chain)
	rc.pools[key] = entry
}

// AllPairKeys returns all cached pair keys for a given chain (for reserve refresh).
func (rc *RouteCache) AllPairKeys(chain string) []routeCacheKey {
	rc.mu.RLock()
	defer rc.mu.RUnlock()
	result := make([]routeCacheKey, 0, len(rc.pools))
	for k := range rc.pools {
		if k.chain == chain {
			result = append(result, k)
		}
	}
	return result
}

// AllPoolAddresses returns unique pool addresses for a chain (for reserve refresh).
func (rc *RouteCache) AllPoolAddresses(chain string) []common.Address {
	rc.mu.RLock()
	defer rc.mu.RUnlock()
	seen := make(map[common.Address]struct{})
	result := make([]common.Address, 0, 64)
	for k, entry := range rc.pools {
		if k.chain != chain {
			continue
		}
		for _, p := range entry.DirectPools {
			if _, exists := seen[p.Pool]; !exists {
				seen[p.Pool] = struct{}{}
				result = append(result, p.Pool)
			}
		}
	}
	return result
}

// PoolTypeInfo tracks whether a cached pool is V3.
type PoolTypeInfo struct {
	Pool common.Address
	IsV3 bool
}

// AllPoolAddressesWithType returns unique pool addresses with V3 flag for a chain.
func (rc *RouteCache) AllPoolAddressesWithType(chain string) []PoolTypeInfo {
	rc.mu.RLock()
	defer rc.mu.RUnlock()
	seen := make(map[common.Address]struct{})
	result := make([]PoolTypeInfo, 0, 64)
	for k, entry := range rc.pools {
		if k.chain != chain {
			continue
		}
		for _, p := range entry.DirectPools {
			if _, exists := seen[p.Pool]; !exists {
				seen[p.Pool] = struct{}{}
				result = append(result, PoolTypeInfo{Pool: p.Pool, IsV3: p.IsV3})
			}
		}
		if entry.BestMultiHop != nil {
			for _, h := range entry.BestMultiHop.Hops {
				if _, exists := seen[h.Pool]; !exists {
					seen[h.Pool] = struct{}{}
					result = append(result, PoolTypeInfo{Pool: h.Pool, IsV3: h.IsV3})
				}
			}
		}
	}
	return result
}

// OracleAffectedIndex maps oracle aggregator → tokens → borrowers.
// Allows O(1) lookup of which borrowers are affected by a specific oracle update.
type OracleAffectedIndex struct {
	mu sync.RWMutex

	// aggregator address → underlying token(s) this aggregator price-feeds
	aggregatorToTokens map[common.Address][]common.Address

	// token address → set of borrower addresses with this token as debt or collateral
	tokenToBorrowers map[common.Address]map[common.Address]struct{}
}

// NewOracleAffectedIndex creates a new empty index.
func NewOracleAffectedIndex() *OracleAffectedIndex {
	return &OracleAffectedIndex{
		aggregatorToTokens: make(map[common.Address][]common.Address),
		tokenToBorrowers:   make(map[common.Address]map[common.Address]struct{}),
	}
}

// GetAffectedBorrowers returns all borrowers affected by an aggregator address change.
// GetAffectedBorrowers returns borrowers affected by an aggregator address change.
// Returns nil if aggregator is unknown. Returns empty slice (non-nil) if aggregator is known
// but no borrowers have been indexed yet for those tokens — caller should fall back to
// scanning ALL borrowers for that chain (better than no index match at all).
func (idx *OracleAffectedIndex) GetAffectedBorrowers(aggregator common.Address) []common.Address {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	tokens, ok := idx.aggregatorToTokens[aggregator]
	if !ok {
		return nil // Aggregator not in index at all
	}

	seen := make(map[common.Address]struct{})
	for _, token := range tokens {
		if borrowers, exists := idx.tokenToBorrowers[token]; exists {
			for b := range borrowers {
				seen[b] = struct{}{}
			}
		}
	}

	// Return non-nil empty slice if aggregator is known but no borrowers indexed yet.
	// Caller distinguishes nil (unknown aggregator) from empty (known but no borrowers).
	result := make([]common.Address, 0, len(seen))
	for b := range seen {
		result = append(result, b)
	}
	return result
}

// AddBorrowerTokens registers a borrower's debt/collateral tokens for oracle tracking.
func (idx *OracleAffectedIndex) AddBorrowerTokens(borrower common.Address, tokens []common.Address) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	for _, token := range tokens {
		if idx.tokenToBorrowers[token] == nil {
			idx.tokenToBorrowers[token] = make(map[common.Address]struct{})
		}
		idx.tokenToBorrowers[token][borrower] = struct{}{}
	}
}

// SetAggregatorTokens maps an aggregator to its underlying tokens.
// Merge with existing tokens instead of overwriting.
func (idx *OracleAffectedIndex) SetAggregatorTokens(aggregator common.Address, tokens []common.Address) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	existing := idx.aggregatorToTokens[aggregator]
	if len(existing) == 0 {
		idx.aggregatorToTokens[aggregator] = tokens
		return
	}
	// Merge: add new tokens not already in list
	seen := make(map[common.Address]struct{}, len(existing))
	for _, t := range existing {
		seen[t] = struct{}{}
	}
	for _, t := range tokens {
		if _, exists := seen[t]; !exists {
			existing = append(existing, t)
		}
	}
	idx.aggregatorToTokens[aggregator] = existing
}

// HotBorrowerCache stores precomputed data for near-liquidation positions.
type HotBorrowerCache struct {
	mu    sync.RWMutex
	items map[hotCacheKey]*HotCacheEntry
}

type hotCacheKey struct {
	borrower common.Address
	protocol LendingProtocol
}

// HotCacheEntry holds precomputed flash source, swap route, and calldata template.
type HotCacheEntry struct {
	// Best debt/collateral pair for this borrower
	DebtToken    common.Address
	CollToken    common.Address
	DebtMarket   common.Address
	CollMarket   common.Address
	DebtSymbol   string
	CollSymbol   string
	DebtDecimals uint8
	CollDecimals uint8
	SameToken    bool

	// Precomputed flash loan source
	FlashSource *FlashLoanSource

	// Precomputed swap route
	SwapRoute *SwapRoute

	// Liquidation bonus from protocol
	LiquidationBonus decimal.Decimal
	CloseFactor      decimal.Decimal

	// Pre-built calldata for instant execution (HF < 1.05)
	PrebuiltCalldata   []byte    // ABI-packed executeLiquidation/MultiHop calldata
	PrebuiltGasLimit   uint64    // Estimated gas (3M default)
	PrebuiltMethodName string    // "executeLiquidation" or "executeLiquidationMultiHop"
	PrebuiltAt         time.Time // When calldata was built (for freshness check)
	PrebuiltRepayAmt   *big.Int  // RepayAmount used (to detect staleness)

	// INSTANT-FIRE fields (populated from LiquidationOpportunity at precompute time)
	Protocol       LendingProtocol
	RepayAmountUSD decimal.Decimal
	NetProfitUSD   decimal.Decimal
	FlashFeeUSD    decimal.Decimal
	GasCostUSD     decimal.Decimal
	CollAmount     *big.Int
	CollAmountUSD  decimal.Decimal
	HealthFactor   decimal.Decimal

	// Metadata
	LastRefreshedBlock uint64
	LastRefreshedAt    time.Time
}

// NewHotBorrowerCache creates a new empty hot cache.
func NewHotBorrowerCache() *HotBorrowerCache {
	return &HotBorrowerCache{
		items: make(map[hotCacheKey]*HotCacheEntry),
	}
}

// Get returns a deep copy of cached entry for a borrower+protocol, or nil if not cached.
func (hc *HotBorrowerCache) Get(borrower common.Address, protocol LendingProtocol) *HotCacheEntry {
	hc.mu.RLock()
	defer hc.mu.RUnlock()
	entry := hc.items[hotCacheKey{borrower: borrower, protocol: protocol}]
	if entry == nil {
		return nil
	}
	cp := *entry
	// Deep copy FlashSource and SwapRoute to prevent data races
	if entry.FlashSource != nil {
		fsCopy := *entry.FlashSource
		cp.FlashSource = &fsCopy
	}
	if entry.SwapRoute != nil {
		srCopy := *entry.SwapRoute
		if entry.SwapRoute.Hops != nil {
			srCopy.Hops = make([]SwapHop, len(entry.SwapRoute.Hops))
			for i, h := range entry.SwapRoute.Hops {
				srCopy.Hops[i] = h
				if h.ReserveIn != nil {
					srCopy.Hops[i].ReserveIn = new(big.Int).Set(h.ReserveIn)
				}
				if h.ReserveOut != nil {
					srCopy.Hops[i].ReserveOut = new(big.Int).Set(h.ReserveOut)
				}
				if h.SqrtPriceX96 != nil {
					srCopy.Hops[i].SqrtPriceX96 = new(big.Int).Set(h.SqrtPriceX96)
				}
				if h.Liquidity != nil {
					srCopy.Hops[i].Liquidity = new(big.Int).Set(h.Liquidity)
				}
			}
		}
		if entry.SwapRoute.TotalOutput != nil {
			srCopy.TotalOutput = new(big.Int).Set(entry.SwapRoute.TotalOutput)
		}
		cp.SwapRoute = &srCopy
	}
	if entry.PrebuiltCalldata != nil {
		cp.PrebuiltCalldata = make([]byte, len(entry.PrebuiltCalldata))
		copy(cp.PrebuiltCalldata, entry.PrebuiltCalldata)
	}
	if entry.PrebuiltRepayAmt != nil {
		cp.PrebuiltRepayAmt = new(big.Int).Set(entry.PrebuiltRepayAmt)
	}
	if entry.CollAmount != nil {
		cp.CollAmount = new(big.Int).Set(entry.CollAmount)
	}
	return &cp
}

// Set stores a cache entry.
func (hc *HotBorrowerCache) Set(borrower common.Address, protocol LendingProtocol, entry *HotCacheEntry) {
	hc.mu.Lock()
	defer hc.mu.Unlock()
	hc.items[hotCacheKey{borrower: borrower, protocol: protocol}] = entry
}

// Delete removes a cache entry.
func (hc *HotBorrowerCache) Delete(borrower common.Address, protocol LendingProtocol) {
	hc.mu.Lock()
	defer hc.mu.Unlock()
	delete(hc.items, hotCacheKey{borrower: borrower, protocol: protocol})
}

// Len returns the number of cached entries.
func (hc *HotBorrowerCache) Len() int {
	hc.mu.RLock()
	defer hc.mu.RUnlock()
	return len(hc.items)
}

// AllKeys returns all cached keys (for background refresh).
func (hc *HotBorrowerCache) AllKeys() []hotCacheKey {
	hc.mu.RLock()
	defer hc.mu.RUnlock()
	result := make([]hotCacheKey, 0, len(hc.items))
	for k := range hc.items {
		result = append(result, k)
	}
	return result
}

// Oracle Price Cache (200ms TTL)
// Caches on-chain oracle prices to avoid redundant RPC calls within the same block.

type cachedOraclePrice struct {
	price     *big.Int
	fetchedAt time.Time
}

// OraclePriceCache caches oracle prices with a short TTL (200ms).
// Multiple borrower evaluations in the same block reuse cached prices.
type OraclePriceCache struct {
	mu    sync.RWMutex
	items map[common.Address]cachedOraclePrice
	ttl   time.Duration
}

// NewOraclePriceCache creates a new oracle price cache with the given TTL.
func NewOraclePriceCache(ttl time.Duration) *OraclePriceCache {
	return &OraclePriceCache{
		items: make(map[common.Address]cachedOraclePrice, 64),
		ttl:   ttl,
	}
}

// Get returns a cached price if it's still fresh. Returns a COPY to prevent aliasing.
func (c *OraclePriceCache) Get(token common.Address) (*big.Int, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, ok := c.items[token]
	if !ok || time.Since(entry.fetchedAt) > c.ttl {
		return nil, false
	}
	return new(big.Int).Set(entry.price), true
}

// Set stores a COPY of price in the cache.
func (c *OraclePriceCache) Set(token common.Address, price *big.Int) {
	c.mu.Lock()
	c.items[token] = cachedOraclePrice{price: new(big.Int).Set(price), fetchedAt: time.Now()}
	c.mu.Unlock()
}

// SetBatch stores copies of multiple prices at once (single lock acquisition).
func (c *OraclePriceCache) SetBatch(prices map[common.Address]*big.Int) {
	now := time.Now()
	c.mu.Lock()
	for token, price := range prices {
		c.items[token] = cachedOraclePrice{price: new(big.Int).Set(price), fetchedAt: now}
	}
	c.mu.Unlock()
}
