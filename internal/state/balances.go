package state

import (
	"sync"

	"neuroarb/internal/blockchain/common"
)

// BalancesState manages wallet balance data
type BalancesState struct {
	// balances: chain -> token -> Balance
	balances sync.Map
	count    int
	mu       sync.RWMutex
}

// NewBalancesState creates a new balances state
func NewBalancesState() *BalancesState {
	return &BalancesState{}
}

// Set sets a balance
func (bs *BalancesState) Set(chain, token string, balance *common.Balance) {
	chainMapI, _ := bs.balances.LoadOrStore(chain, &sync.Map{})
	chainMap, ok := chainMapI.(*sync.Map)
	if !ok {
		return
	}

	_, exists := chainMap.Load(token)
	chainMap.Store(token, balance)

	if !exists {
		bs.mu.Lock()
		bs.count++
		bs.mu.Unlock()
	}
}

// Get returns a balance
// Added ok checks for type assertions to prevent panics
func (bs *BalancesState) Get(chain, token string) (*common.Balance, bool) {
	chainMapI, ok := bs.balances.Load(chain)
	if !ok {
		return nil, false
	}
	chainMap, ok := chainMapI.(*sync.Map)
	if !ok {
		return nil, false
	}

	balanceI, ok := chainMap.Load(token)
	if !ok {
		return nil, false
	}

	balance, ok := balanceI.(*common.Balance)
	if !ok {
		return nil, false
	}

	return balance, true
}

// GetAll returns all balances for a chain
// Added ok checks for type assertions to prevent panics
func (bs *BalancesState) GetAll(chain string) map[string]*common.Balance {
	result := make(map[string]*common.Balance)

	chainMapI, ok := bs.balances.Load(chain)
	if !ok {
		return result
	}
	chainMap, ok := chainMapI.(*sync.Map)
	if !ok {
		return result
	}

	chainMap.Range(func(key, value interface{}) bool {
		k, kOk := key.(string)
		v, vOk := value.(*common.Balance)
		if kOk && vOk {
			result[k] = v
		}
		return true
	})

	return result
}

// Delete removes a balance
// Added ok check for type assertion
func (bs *BalancesState) Delete(chain, token string) {
	chainMapI, ok := bs.balances.Load(chain)
	if !ok {
		return
	}
	chainMap, ok := chainMapI.(*sync.Map)
	if !ok {
		return
	}

	if _, loaded := chainMap.LoadAndDelete(token); loaded {
		bs.mu.Lock()
		bs.count--
		bs.mu.Unlock()
	}
}

// Count returns the total number of balance entries
func (bs *BalancesState) Count() int {
	bs.mu.RLock()
	defer bs.mu.RUnlock()
	return bs.count
}

// GetAllChains returns all chains with balances
// Added ok check for type assertion
func (bs *BalancesState) GetAllChains() []string {
	var chains []string
	bs.balances.Range(func(key, value interface{}) bool {
		if k, ok := key.(string); ok {
			chains = append(chains, k)
		}
		return true
	})
	return chains
}
