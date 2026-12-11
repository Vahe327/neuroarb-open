package state

import (
	"sync"

	"neuroarb/internal/blockchain/common"
)

// GasState manages gas price data
type GasState struct {
	// gas: chain -> GasPrice
	gas   sync.Map
	count int
	mu    sync.RWMutex
}

// NewGasState creates a new gas state
func NewGasState() *GasState {
	return &GasState{}
}

// Set sets gas price for a chain
func (gs *GasState) Set(chain string, gasPrice *common.GasPrice) {
	_, exists := gs.gas.Load(chain)
	gs.gas.Store(chain, gasPrice)

	if !exists {
		gs.mu.Lock()
		gs.count++
		gs.mu.Unlock()
	}
}

// Get returns gas price for a chain
// Added ok check for type assertion to prevent panics
func (gs *GasState) Get(chain string) (*common.GasPrice, bool) {
	gasPriceI, ok := gs.gas.Load(chain)
	if !ok {
		return nil, false
	}
	gasPrice, ok := gasPriceI.(*common.GasPrice)
	if !ok {
		return nil, false
	}
	return gasPrice, true
}

// GetAll returns all gas prices
func (gs *GasState) GetAll() map[string]*common.GasPrice {
	result := make(map[string]*common.GasPrice)
	gs.gas.Range(func(key, value interface{}) bool {
		k, kOk := key.(string)
		v, vOk := value.(*common.GasPrice)
		if kOk && vOk {
			result[k] = v
		}
		return true
	})
	return result
}

// Count returns the number of chains with gas prices
func (gs *GasState) Count() int {
	gs.mu.RLock()
	defer gs.mu.RUnlock()
	return gs.count
}
