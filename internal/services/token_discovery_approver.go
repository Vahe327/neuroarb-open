package services

import (
	"context"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"neuroarb/internal/executor"
	"neuroarb/internal/storage/postgres"
	"neuroarb/pkg/logger"
)

// TokenDiscoveryApprover pre-approves all tokens found in PoolRepository.
type TokenDiscoveryApprover struct {
	poolRepo *postgres.PoolRepository
	executor *executor.Executor
	interval time.Duration
	stop     chan struct{}
}

// NewTokenDiscoveryApprover creates a new approver with the provided interval.
func NewTokenDiscoveryApprover(poolRepo *postgres.PoolRepository, exec *executor.Executor, interval time.Duration) *TokenDiscoveryApprover {
	if interval <= 0 {
		interval = 60 * time.Second
	}
	return &TokenDiscoveryApprover{
		poolRepo: poolRepo,
		executor: exec,
		interval: interval,
		stop:     make(chan struct{}),
	}
}

// Start runs the periodic scan for the target chain.
func (a *TokenDiscoveryApprover) Start(ctx context.Context, chain string) {
	if a.poolRepo == nil || a.executor == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(a.interval)
		defer ticker.Stop()
		for {
			if err := a.scanOnce(ctx, chain); err != nil {
				logger.Warn("Token discovery approver scan failed", logger.String("chain", chain), logger.Err(err))
			}
			select {
			case <-ticker.C:
				continue
			case <-a.stop:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
}

// Stop halts the periodic scan.
func (a *TokenDiscoveryApprover) Stop() {
	select {
	case <-a.stop:
		return
	default:
		close(a.stop)
	}
}

func (a *TokenDiscoveryApprover) scanOnce(ctx context.Context, chain string) error {
	tokens, err := a.poolRepo.GetDistinctTokensByChain(ctx, chain)
	if err != nil {
		return err
	}
	var addrs []common.Address
	for _, t := range tokens {
		addr := strings.TrimSpace(t)
		if addr == "" {
			continue
		}
		addrs = append(addrs, common.HexToAddress(addr))
	}
	if len(addrs) == 0 {
		return nil
	}
	return a.executor.PreApproveTokens(ctx, chain, addrs)
}
