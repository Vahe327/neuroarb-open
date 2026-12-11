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

// BalanceTracker tracks wallet balances across chains (USD as decimal.Decimal)
type BalanceTracker struct {
	balances    map[string]*Balance // chain:token -> balance
	totalUSD    decimal.Decimal
	priceOracle PriceOracle
	mu          sync.RWMutex

	// Channels
	updateCh  chan *BalanceUpdate
	closeCh   chan struct{}
	closeOnce sync.Once // prevents double-close panic
}

// PriceOracle interface for getting token prices (returns decimal.Decimal)
type PriceOracle interface {
	GetTokenPrice(chain ChainType, token string) (decimal.Decimal, error)
	GetNativePrice(chain ChainType) (decimal.Decimal, error)
}

// NewBalanceTracker creates a new balance tracker
func NewBalanceTracker(oracle PriceOracle) *BalanceTracker {
	return &BalanceTracker{
		balances:    make(map[string]*Balance),
		priceOracle: oracle,
		updateCh:    make(chan *BalanceUpdate, 100),
		closeCh:     make(chan struct{}),
	}
}

// UpdateBalance updates a token balance
func (bt *BalanceTracker) UpdateBalance(chain ChainType, token, symbol string, decimals int, balance *big.Int) error {
	bt.mu.Lock()
	defer bt.mu.Unlock()

	key := fmt.Sprintf("%s:%s", chain, token)

	oldBalance := big.NewInt(0)
	if existing, ok := bt.balances[key]; ok {
		oldBalance = existing.Balance
	}

	// Calculate USD value using decimal
	var valueUSD decimal.Decimal
	if bt.priceOracle != nil {
		var err error
		if token == "native" || token == "" {
			valueUSD, err = bt.calculateNativeUSD(chain, balance, decimals)
		} else {
			valueUSD, err = bt.calculateTokenUSD(chain, token, balance, decimals)
		}
		if err != nil {
			logger.Debug("Failed to calculate USD value",
				logger.String("chain", string(chain)),
				logger.String("token", token),
				logger.Err(err),
			)
		}
	}

	bt.balances[key] = &Balance{
		Chain:     chain,
		Token:     token,
		Symbol:    symbol,
		Decimals:  decimals,
		Balance:   balance,
		ValueUSD:  valueUSD,
		UpdatedAt: time.Now(),
	}

	// Recalculate total USD
	bt.recalculateTotalUSD()

	// Send update notification
	if oldBalance.Cmp(balance) != 0 {
		select {
		case bt.updateCh <- &BalanceUpdate{
			Chain:      chain,
			Token:      token,
			OldBalance: oldBalance,
			NewBalance: balance,
			Reason:     "balance_update",
			Timestamp:  time.Now(),
		}:
		default:
			logger.Warn("Balance update channel full")
		}
	}

	return nil
}

// GetBalance returns a specific token balance
func (bt *BalanceTracker) GetBalance(chain ChainType, token string) (*Balance, bool) {
	bt.mu.RLock()
	defer bt.mu.RUnlock()

	key := fmt.Sprintf("%s:%s", chain, token)
	balance, ok := bt.balances[key]
	if !ok {
		return nil, false
	}

	// Return a copy
	return &Balance{
		Chain:     balance.Chain,
		Token:     balance.Token,
		Symbol:    balance.Symbol,
		Decimals:  balance.Decimals,
		Balance:   new(big.Int).Set(balance.Balance),
		ValueUSD:  balance.ValueUSD,
		UpdatedAt: balance.UpdatedAt,
	}, true
}

// GetBalancesByChain returns all balances for a chain
func (bt *BalanceTracker) GetBalancesByChain(chain ChainType) []*Balance {
	bt.mu.RLock()
	defer bt.mu.RUnlock()

	var balances []*Balance
	for _, balance := range bt.balances {
		if balance.Chain == chain {
			balances = append(balances, &Balance{
				Chain:     balance.Chain,
				Token:     balance.Token,
				Symbol:    balance.Symbol,
				Decimals:  balance.Decimals,
				Balance:   new(big.Int).Set(balance.Balance),
				ValueUSD:  balance.ValueUSD,
				UpdatedAt: balance.UpdatedAt,
			})
		}
	}
	return balances
}

// GetAllBalances returns all balances
func (bt *BalanceTracker) GetAllBalances() map[ChainType][]*Balance {
	bt.mu.RLock()
	defer bt.mu.RUnlock()

	result := make(map[ChainType][]*Balance)
	for _, balance := range bt.balances {
		result[balance.Chain] = append(result[balance.Chain], &Balance{
			Chain:     balance.Chain,
			Token:     balance.Token,
			Symbol:    balance.Symbol,
			Decimals:  balance.Decimals,
			Balance:   new(big.Int).Set(balance.Balance),
			ValueUSD:  balance.ValueUSD,
			UpdatedAt: balance.UpdatedAt,
		})
	}
	return result
}

// GetTotalUSD returns total balance in USD (decimal.Decimal)
func (bt *BalanceTracker) GetTotalUSD() decimal.Decimal {
	bt.mu.RLock()
	defer bt.mu.RUnlock()
	return bt.totalUSD
}

// GetTotalUSDByChain returns total balance in USD for a chain (decimal.Decimal)
func (bt *BalanceTracker) GetTotalUSDByChain(chain ChainType) decimal.Decimal {
	bt.mu.RLock()
	defer bt.mu.RUnlock()

	total := decimal.Zero
	for _, balance := range bt.balances {
		if balance.Chain == chain {
			total = total.Add(balance.ValueUSD)
		}
	}
	return total
}

// UpdateChan returns the balance update channel
func (bt *BalanceTracker) UpdateChan() <-chan *BalanceUpdate {
	return bt.updateCh
}

// RefreshUSDValues refreshes all USD values from price oracle
func (bt *BalanceTracker) RefreshUSDValues(ctx context.Context) error {
	if bt.priceOracle == nil {
		return nil
	}

	bt.mu.Lock()
	defer bt.mu.Unlock()

	for _, balance := range bt.balances {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		var valueUSD decimal.Decimal
		var err error

		if balance.Token == "native" || balance.Token == "" {
			valueUSD, err = bt.calculateNativeUSD(balance.Chain, balance.Balance, balance.Decimals)
		} else {
			valueUSD, err = bt.calculateTokenUSD(balance.Chain, balance.Token, balance.Balance, balance.Decimals)
		}

		if err != nil {
			logger.Debug("Failed to refresh USD value",
				logger.String("chain", string(balance.Chain)),
				logger.String("token", balance.Token),
				logger.Err(err),
			)
			continue
		}

		balance.ValueUSD = valueUSD
		balance.UpdatedAt = time.Now()
	}

	bt.recalculateTotalUSD()
	return nil
}

// calculateNativeUSD calculates USD value for native token (decimal.Decimal)
func (bt *BalanceTracker) calculateNativeUSD(chain ChainType, balance *big.Int, decimals int) (decimal.Decimal, error) {
	if bt.priceOracle == nil {
		return decimal.Zero, nil
	}

	price, err := bt.priceOracle.GetNativePrice(chain)
	if err != nil {
		return decimal.Zero, err
	}

	return bt.calculateUSD(balance, decimals, price), nil
}

// calculateTokenUSD calculates USD value for a token (decimal.Decimal)
func (bt *BalanceTracker) calculateTokenUSD(chain ChainType, token string, balance *big.Int, decimals int) (decimal.Decimal, error) {
	if bt.priceOracle == nil {
		return decimal.Zero, nil
	}

	price, err := bt.priceOracle.GetTokenPrice(chain, token)
	if err != nil {
		return decimal.Zero, err
	}

	return bt.calculateUSD(balance, decimals, price), nil
}

// calculateUSD calculates USD value using decimal arithmetic
func (bt *BalanceTracker) calculateUSD(balance *big.Int, decimals int, priceUSD decimal.Decimal) decimal.Decimal {
	if balance == nil || balance.Sign() == 0 {
		return decimal.Zero
	}

	// Convert balance to decimal and divide by 10^decimals
	balanceDec := decimal.NewFromBigInt(balance, 0)
	divisor := decimal.New(1, int32(decimals)) // 10^decimals
	if divisor.IsZero() {
		return decimal.Zero
	}
	normalizedBalance := balanceDec.Div(divisor)

	return normalizedBalance.Mul(priceUSD)
}

// recalculateTotalUSD recalculates total USD value (decimal.Decimal)
func (bt *BalanceTracker) recalculateTotalUSD() {
	total := decimal.Zero
	for _, balance := range bt.balances {
		total = total.Add(balance.ValueUSD)
	}
	bt.totalUSD = total
}

// HasSufficientBalance checks if there's sufficient balance for a transfer
func (bt *BalanceTracker) HasSufficientBalance(chain ChainType, token string, amount *big.Int) bool {
	balance, ok := bt.GetBalance(chain, token)
	if !ok {
		return false
	}
	return balance.Balance.Cmp(amount) >= 0
}

// ReserveBalance reserves a balance amount (for pending transactions)
func (bt *BalanceTracker) ReserveBalance(chain ChainType, token string, amount *big.Int) error {
	bt.mu.Lock()
	defer bt.mu.Unlock()

	key := fmt.Sprintf("%s:%s", chain, token)
	balance, ok := bt.balances[key]
	if !ok {
		return fmt.Errorf("balance not found for %s:%s", chain, token)
	}

	if balance.Balance.Cmp(amount) < 0 {
		return fmt.Errorf("insufficient balance: have %s, need %s", balance.Balance.String(), amount.String())
	}

	// Subtract reserved amount
	balance.Balance = new(big.Int).Sub(balance.Balance, amount)
	balance.UpdatedAt = time.Now()

	// Update USD value
	if bt.priceOracle != nil {
		var err error
		if balance.Token == "native" || balance.Token == "" {
			balance.ValueUSD, err = bt.calculateNativeUSD(balance.Chain, balance.Balance, balance.Decimals)
		} else {
			balance.ValueUSD, err = bt.calculateTokenUSD(balance.Chain, balance.Token, balance.Balance, balance.Decimals)
		}
		if err != nil {
			logger.Warn("Failed to calculate USD value after balance deduction",
				logger.String("chain", string(balance.Chain)),
				logger.String("token", balance.Token),
				logger.Err(err),
			)
		}
	}

	bt.recalculateTotalUSD()
	return nil
}

// ReleaseBalance releases a reserved balance (for failed transactions)
func (bt *BalanceTracker) ReleaseBalance(chain ChainType, token string, amount *big.Int) error {
	bt.mu.Lock()
	defer bt.mu.Unlock()

	key := fmt.Sprintf("%s:%s", chain, token)
	balance, ok := bt.balances[key]
	if !ok {
		return fmt.Errorf("balance not found for %s:%s", chain, token)
	}

	// Add back released amount
	balance.Balance = new(big.Int).Add(balance.Balance, amount)
	balance.UpdatedAt = time.Now()

	// Update USD value
	if bt.priceOracle != nil {
		var err error
		if balance.Token == "native" || balance.Token == "" {
			balance.ValueUSD, err = bt.calculateNativeUSD(balance.Chain, balance.Balance, balance.Decimals)
		} else {
			balance.ValueUSD, err = bt.calculateTokenUSD(balance.Chain, balance.Token, balance.Balance, balance.Decimals)
		}
		if err != nil {
			logger.Warn("Failed to calculate USD value after balance release",
				logger.String("chain", string(balance.Chain)),
				logger.String("token", balance.Token),
				logger.Err(err),
			)
		}
	}

	bt.recalculateTotalUSD()
	return nil
}

// Clear clears all balances
func (bt *BalanceTracker) Clear() {
	bt.mu.Lock()
	defer bt.mu.Unlock()
	bt.balances = make(map[string]*Balance)
	bt.totalUSD = decimal.Zero
}

// Close closes the balance tracker (safe against double-close)
func (bt *BalanceTracker) Close() {
	bt.closeOnce.Do(func() {
		close(bt.closeCh)
		close(bt.updateCh)
	})
}
