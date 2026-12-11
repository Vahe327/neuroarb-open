package mev

import (
	"neuroarb/internal/executor"
)

// PoolDataProvider is an interface for accessing on-chain pool and reserve data.
// Implemented by OnchainPoolAdapter which wraps ArbitrumOnchainExecutor.
type PoolDataProvider interface {
	GetPoolsSnapshot() []executor.OnchainPoolInfo
	GetReserveForPool(poolIndex uint64) (*executor.OnchainReserveData, bool)
	GetAllReservesSnapshot() map[uint64]*executor.OnchainReserveData
}

// OnchainPoolAdapter bridges the MEV module to the ArbitrumOnchainExecutor.
// It provides read-only access to pool registry and reserve data.
type OnchainPoolAdapter struct {
	onchain *executor.ArbitrumOnchainExecutor
}

// NewOnchainPoolAdapter creates an adapter wrapping the given executor.
func NewOnchainPoolAdapter(onchain *executor.ArbitrumOnchainExecutor) *OnchainPoolAdapter {
	return &OnchainPoolAdapter{onchain: onchain}
}

// GetPoolsSnapshot returns a copy of all registered pools.
func (a *OnchainPoolAdapter) GetPoolsSnapshot() []executor.OnchainPoolInfo {
	return a.onchain.GetPoolsSnapshot()
}

// GetReserveForPool returns the freshest reserve data for a pool.
func (a *OnchainPoolAdapter) GetReserveForPool(poolIndex uint64) (*executor.OnchainReserveData, bool) {
	return a.onchain.GetReserveForPool(poolIndex)
}

// GetAllReservesSnapshot returns all reserves merged from cache and scan.
func (a *OnchainPoolAdapter) GetAllReservesSnapshot() map[uint64]*executor.OnchainReserveData {
	return a.onchain.GetAllReservesSnapshot()
}

// BasePoolAdapter bridges the MEV module to the BaseOnchainExecutor.
// It provides read-only access to pool registry and reserve data on Base chain.
type BasePoolAdapter struct {
	onchain *executor.BaseOnchainExecutor
}

// NewBasePoolAdapter creates an adapter wrapping the given Base executor.
func NewBasePoolAdapter(onchain *executor.BaseOnchainExecutor) *BasePoolAdapter {
	return &BasePoolAdapter{onchain: onchain}
}

// GetPoolsSnapshot returns a copy of all registered Base pools.
func (a *BasePoolAdapter) GetPoolsSnapshot() []executor.OnchainPoolInfo {
	return a.onchain.GetPoolsSnapshot()
}

// GetReserveForPool returns the freshest reserve data for a Base pool.
func (a *BasePoolAdapter) GetReserveForPool(poolIndex uint64) (*executor.OnchainReserveData, bool) {
	return a.onchain.GetReserveForPool(poolIndex)
}

// GetAllReservesSnapshot returns all Base reserves merged from cache and scan.
func (a *BasePoolAdapter) GetAllReservesSnapshot() map[uint64]*executor.OnchainReserveData {
	return a.onchain.GetAllReservesSnapshot()
}
