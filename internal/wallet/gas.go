package wallet

import (
	"context"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

// GasTracker tracks gas prices across chains (decimal.Decimal for gas values)
type GasTracker struct {
	gasInfo     map[ChainType]*GasInfo
	priceOracle PriceOracle
	mu          sync.RWMutex

	// Configuration
	maxGasPriceGwei decimal.Decimal
	autoAdjust      bool

	// Channels
	updateCh  chan *GasUpdate
	closeCh   chan struct{}
	closeOnce sync.Once // prevents double-close panic
}

// GasTrackerConfig contains gas tracker configuration
type GasTrackerConfig struct {
	MaxGasPriceGwei decimal.Decimal
	AutoAdjust      bool
}

// NewGasTracker creates a new gas tracker.
// Returns error instead of panicking when config is invalid.
// IMPORTANT: cfg.MaxGasPriceGwei MUST be provided from config, no hardcoded defaults.
func NewGasTracker(oracle PriceOracle, cfg *GasTrackerConfig) (*GasTracker, error) {
	if cfg == nil {
		return nil, fmt.Errorf("GasTrackerConfig is required - no hardcoded defaults allowed")
	}

	if cfg.MaxGasPriceGwei.IsZero() || cfg.MaxGasPriceGwei.IsNegative() {
		return nil, fmt.Errorf("MaxGasPriceGwei must be positive, got %s", cfg.MaxGasPriceGwei.String())
	}

	return &GasTracker{
		gasInfo:         make(map[ChainType]*GasInfo),
		priceOracle:     oracle,
		maxGasPriceGwei: cfg.MaxGasPriceGwei,
		autoAdjust:      cfg.AutoAdjust,
		updateCh:        make(chan *GasUpdate, 100),
		closeCh:         make(chan struct{}),
	}, nil
}

// UpdateGasPrice updates gas price for a chain
func (gt *GasTracker) UpdateGasPrice(chain ChainType, gasPrice *big.Int, baseFee, priorityFee *big.Int) error {
	gt.mu.Lock()
	defer gt.mu.Unlock()

	// Calculate gwei using decimal
	gasPriceGwei := gt.weiToGweiDecimal(gasPrice)

	// Check against max
	if gasPriceGwei.GreaterThan(gt.maxGasPriceGwei) && gt.autoAdjust {
		logger.Warn("Gas price exceeds maximum, using max",
			logger.String("chain", string(chain)),
			logger.String("current_gwei", gasPriceGwei.String()),
			logger.String("max_gwei", gt.maxGasPriceGwei.String()),
		)
		gasPrice = gt.gweiToWeiDecimal(gt.maxGasPriceGwei)
		gasPriceGwei = gt.maxGasPriceGwei
	}

	// Get old price for notification
	var oldPrice *big.Int
	if existing, ok := gt.gasInfo[chain]; ok {
		oldPrice = existing.GasPrice
	}

	// Calculate estimated USD for standard tx (21000 gas) using decimal
	estimatedUSD := gt.calculateGasCostUSDDecimal(chain, gasPrice, 21000)

	gt.gasInfo[chain] = &GasInfo{
		Chain:        chain,
		GasPrice:     gasPrice,
		GasPriceGwei: gasPriceGwei,
		BaseFee:      baseFee,
		PriorityFee:  priorityFee,
		GasLimit:     21000,
		EstimatedUSD: estimatedUSD,
		UpdatedAt:    time.Now(),
	}

	// Send update notification
	if oldPrice == nil || oldPrice.Cmp(gasPrice) != 0 {
		select {
		case gt.updateCh <- &GasUpdate{
			Chain:     chain,
			OldPrice:  oldPrice,
			NewPrice:  gasPrice,
			Timestamp: time.Now(),
		}:
		default:
			logger.Debug("Gas update channel full")
		}
	}

	return nil
}

// GetGasInfo returns gas info for a chain
func (gt *GasTracker) GetGasInfo(chain ChainType) (*GasInfo, bool) {
	gt.mu.RLock()
	defer gt.mu.RUnlock()

	info, ok := gt.gasInfo[chain]
	if !ok {
		return nil, false
	}

	// Return a copy
	result := &GasInfo{
		Chain:        info.Chain,
		GasPrice:     new(big.Int).Set(info.GasPrice),
		GasPriceGwei: info.GasPriceGwei,
		GasLimit:     info.GasLimit,
		EstimatedUSD: info.EstimatedUSD,
		UpdatedAt:    info.UpdatedAt,
	}

	if info.BaseFee != nil {
		result.BaseFee = new(big.Int).Set(info.BaseFee)
	}
	if info.PriorityFee != nil {
		result.PriorityFee = new(big.Int).Set(info.PriorityFee)
	}

	return result, true
}

// GetGasPrice returns current gas price for a chain
func (gt *GasTracker) GetGasPrice(chain ChainType) (*big.Int, error) {
	gt.mu.RLock()
	defer gt.mu.RUnlock()

	info, ok := gt.gasInfo[chain]
	if !ok {
		return nil, fmt.Errorf("gas info not found for chain %s", chain)
	}

	return new(big.Int).Set(info.GasPrice), nil
}

// GetAllGasInfo returns gas info for all chains
func (gt *GasTracker) GetAllGasInfo() map[ChainType]*GasInfo {
	gt.mu.RLock()
	defer gt.mu.RUnlock()

	result := make(map[ChainType]*GasInfo)
	for chain, info := range gt.gasInfo {
		result[chain] = &GasInfo{
			Chain:        info.Chain,
			GasPrice:     new(big.Int).Set(info.GasPrice),
			GasPriceGwei: info.GasPriceGwei,
			GasLimit:     info.GasLimit,
			EstimatedUSD: info.EstimatedUSD,
			UpdatedAt:    info.UpdatedAt,
		}
		if info.BaseFee != nil {
			result[chain].BaseFee = new(big.Int).Set(info.BaseFee)
		}
		if info.PriorityFee != nil {
			result[chain].PriorityFee = new(big.Int).Set(info.PriorityFee)
		}
	}
	return result
}

// EstimateGasCost estimates gas cost in native token and USD (decimal.Decimal)
func (gt *GasTracker) EstimateGasCost(chain ChainType, gasLimit uint64) (*big.Int, decimal.Decimal, error) {
	gt.mu.RLock()
	defer gt.mu.RUnlock()

	info, ok := gt.gasInfo[chain]
	if !ok {
		return nil, decimal.Zero, fmt.Errorf("gas info not found for chain %s", chain)
	}

	// Calculate gas cost in wei
	gasCost := new(big.Int).Mul(info.GasPrice, big.NewInt(int64(gasLimit)))

	// Calculate USD cost
	usdCost := gt.calculateGasCostUSDDecimal(chain, info.GasPrice, gasLimit)

	return gasCost, usdCost, nil
}

// EstimateGasCostWithTip estimates gas cost with priority fee (EIP-1559) (decimal.Decimal)
func (gt *GasTracker) EstimateGasCostWithTip(chain ChainType, gasLimit uint64, tipGwei decimal.Decimal) (*big.Int, decimal.Decimal, error) {
	gt.mu.RLock()
	defer gt.mu.RUnlock()

	info, ok := gt.gasInfo[chain]
	if !ok {
		return nil, decimal.Zero, fmt.Errorf("gas info not found for chain %s", chain)
	}

	// If EIP-1559 supported
	var effectiveGasPrice *big.Int
	if info.BaseFee != nil {
		tip := gt.gweiToWeiDecimal(tipGwei)
		effectiveGasPrice = new(big.Int).Add(info.BaseFee, tip)
	} else {
		// Legacy: just add tip to gas price
		tip := gt.gweiToWeiDecimal(tipGwei)
		effectiveGasPrice = new(big.Int).Add(info.GasPrice, tip)
	}

	// Calculate gas cost in wei
	gasCost := new(big.Int).Mul(effectiveGasPrice, big.NewInt(int64(gasLimit)))

	// Calculate USD cost
	usdCost := gt.calculateGasCostUSDDecimal(chain, effectiveGasPrice, gasLimit)

	return gasCost, usdCost, nil
}

// IsGasPriceAcceptable checks if current gas price is acceptable
func (gt *GasTracker) IsGasPriceAcceptable(chain ChainType) bool {
	gt.mu.RLock()
	defer gt.mu.RUnlock()

	info, ok := gt.gasInfo[chain]
	if !ok {
		return false
	}

	return info.GasPriceGwei.LessThanOrEqual(gt.maxGasPriceGwei)
}

// WaitForAcceptableGas waits for gas price to become acceptable
func (gt *GasTracker) WaitForAcceptableGas(ctx context.Context, chain ChainType) error {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		if gt.IsGasPriceAcceptable(chain) {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			continue
		}
	}
}

// UpdateChan returns the gas update channel
func (gt *GasTracker) UpdateChan() <-chan *GasUpdate {
	return gt.updateCh
}

// SetMaxGasPrice sets maximum acceptable gas price (decimal.Decimal)
func (gt *GasTracker) SetMaxGasPrice(gweiAmount decimal.Decimal) {
	gt.mu.Lock()
	defer gt.mu.Unlock()
	gt.maxGasPriceGwei = gweiAmount
}

// GetMaxGasPrice returns maximum acceptable gas price (decimal.Decimal)
func (gt *GasTracker) GetMaxGasPrice() decimal.Decimal {
	gt.mu.RLock()
	defer gt.mu.RUnlock()
	return gt.maxGasPriceGwei
}

// calculateGasCostUSDDecimal calculates gas cost in USD using decimal arithmetic
func (gt *GasTracker) calculateGasCostUSDDecimal(chain ChainType, gasPrice *big.Int, gasLimit uint64) decimal.Decimal {
	if gt.priceOracle == nil {
		return decimal.Zero
	}

	nativePrice, err := gt.priceOracle.GetNativePrice(chain)
	if err != nil {
		return decimal.Zero
	}

	// Gas cost in wei
	gasCostWei := new(big.Int).Mul(gasPrice, big.NewInt(int64(gasLimit)))

	// Convert to native token (divide by 10^18) using decimal
	gasCostDec := decimal.NewFromBigInt(gasCostWei, 0)
	divisor := decimal.New(1, 18) // 10^18
	if divisor.IsZero() {
		return decimal.Zero
	}
	gasCostNative := gasCostDec.Div(divisor)

	return gasCostNative.Mul(nativePrice)
}

// weiToGweiDecimal converts wei to gwei using decimal arithmetic
func (gt *GasTracker) weiToGweiDecimal(wei *big.Int) decimal.Decimal {
	if wei == nil {
		return decimal.Zero
	}
	weiDec := decimal.NewFromBigInt(wei, 0)
	divisor := decimal.New(1, 9) // 10^9
	return weiDec.Div(divisor)
}

// gweiToWeiDecimal converts gwei to wei using decimal arithmetic
func (gt *GasTracker) gweiToWeiDecimal(gwei decimal.Decimal) *big.Int {
	multiplier := decimal.New(1, 9) // 10^9
	weiDec := gwei.Mul(multiplier)
	return weiDec.BigInt()
}

// GetRecommendedGasPrice returns recommended gas price for different speeds
func (gt *GasTracker) GetRecommendedGasPrice(chain ChainType, speed GasSpeed) (*big.Int, error) {
	gt.mu.RLock()
	defer gt.mu.RUnlock()

	info, ok := gt.gasInfo[chain]
	if !ok {
		return nil, fmt.Errorf("gas info not found for chain %s", chain)
	}

	basePrice := info.GasPrice

	switch speed {
	case GasSpeedSlow:
		// 80% of current price
		return new(big.Int).Div(new(big.Int).Mul(basePrice, big.NewInt(80)), big.NewInt(100)), nil
	case GasSpeedStandard:
		// Current price
		return new(big.Int).Set(basePrice), nil
	case GasSpeedFast:
		// 120% of current price
		return new(big.Int).Div(new(big.Int).Mul(basePrice, big.NewInt(120)), big.NewInt(100)), nil
	case GasSpeedInstant:
		// 150% of current price
		return new(big.Int).Div(new(big.Int).Mul(basePrice, big.NewInt(150)), big.NewInt(100)), nil
	default:
		return new(big.Int).Set(basePrice), nil
	}
}

// GasSpeed represents gas price speed preference
type GasSpeed string

const (
	GasSpeedSlow     GasSpeed = "slow"
	GasSpeedStandard GasSpeed = "standard"
	GasSpeedFast     GasSpeed = "fast"
	GasSpeedInstant  GasSpeed = "instant"
)

// Clear clears all gas info
func (gt *GasTracker) Clear() {
	gt.mu.Lock()
	defer gt.mu.Unlock()
	gt.gasInfo = make(map[ChainType]*GasInfo)
}

// Close closes the gas tracker (safe against double-close)
func (gt *GasTracker) Close() {
	gt.closeOnce.Do(func() {
		close(gt.closeCh)
		close(gt.updateCh)
	})
}
