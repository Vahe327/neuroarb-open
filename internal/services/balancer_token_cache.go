package services

import (
	"context"
	"strings"
	"sync"
	"time"

	"neuroarb/internal/storage/postgres"
	"neuroarb/pkg/logger"
)

// BalancerTokenCache keeps a fast in-memory set of Balancer vault tokens per chain.
// It is refreshed from Postgres every interval and persists new tokens.
type BalancerTokenCache struct {
	poolRepo  *postgres.PoolRepository
	tokenRepo *postgres.BalancerTokenRepository
	interval  time.Duration
	mu        sync.RWMutex
	byChain   map[string]map[string]struct{}
	startOnce sync.Once
	stopOnce  sync.Once
	stopChan  chan struct{}
}

// NewBalancerTokenCache creates a new cache. interval defaults to 1 minute if zero.
func NewBalancerTokenCache(poolRepo *postgres.PoolRepository, tokenRepo *postgres.BalancerTokenRepository, interval time.Duration) *BalancerTokenCache {
	if interval <= 0 {
		interval = time.Minute
	}
	return &BalancerTokenCache{
		poolRepo:  poolRepo,
		tokenRepo: tokenRepo,
		interval:  interval,
		byChain:   make(map[string]map[string]struct{}),
		stopChan:  make(chan struct{}),
	}
}

// Start loads cached tokens from DB and begins periodic refresh.
func (c *BalancerTokenCache) Start(ctx context.Context, chains []string) {
	c.startOnce.Do(func() {
		// Initial load from DB
		for _, chain := range chains {
			c.loadFromDB(ctx, chain)
		}

		// Periodic refresh
		go func() {
			ticker := time.NewTicker(c.interval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					for _, chain := range chains {
						c.refreshFromPools(ctx, chain)
					}
				case <-c.stopChan:
					return
				case <-ctx.Done():
					return
				}
			}
		}()
	})
}

// Stop stops the refresh loop.
func (c *BalancerTokenCache) Stop() {
	c.stopOnce.Do(func() {
		close(c.stopChan)
	})
}

// HasToken checks if token is known for chain.
func (c *BalancerTokenCache) HasToken(chain, tokenAddr string) bool {
	tokenAddr = strings.ToLower(tokenAddr)
	c.mu.RLock()
	defer c.mu.RUnlock()
	set, ok := c.byChain[chain]
	if !ok {
		return false
	}
	_, exists := set[tokenAddr]
	return exists
}

func (c *BalancerTokenCache) loadFromDB(ctx context.Context, chain string) {
	if c.tokenRepo == nil {
		return
	}
	tokens, err := c.tokenRepo.GetTokens(ctx, chain)
	if err != nil {
		logger.Warn("Balancer token cache: failed to load from DB", logger.String("chain", chain), logger.Err(err))
		return
	}
	if len(tokens) == 0 {
		return
	}
	c.mu.Lock()
	set := c.byChain[chain]
	if set == nil {
		set = make(map[string]struct{})
		c.byChain[chain] = set
	}
	for _, t := range tokens {
		set[t] = struct{}{}
	}
	c.mu.Unlock()
	logger.Info("Balancer token cache loaded",
		logger.String("chain", chain),
		logger.Int("count", len(tokens)),
	)
}

// refreshFromPools reads distinct tokens from pools table and stores only new ones.
func (c *BalancerTokenCache) refreshFromPools(ctx context.Context, chain string) {
	if c.poolRepo == nil || c.tokenRepo == nil {
		return
	}
	tokens, err := c.poolRepo.GetDistinctTokensByChainDex(ctx, chain, "balancer_v3")
	if err != nil {
		logger.Warn("Balancer token cache: failed to read pools", logger.String("chain", chain), logger.Err(err))
		return
	}
	if len(tokens) == 0 {
		return
	}

	newTokens := make([]string, 0, len(tokens))

	c.mu.Lock()
	set := c.byChain[chain]
	if set == nil {
		set = make(map[string]struct{})
		c.byChain[chain] = set
	}
	for _, t := range tokens {
		t = strings.ToLower(t)
		if _, exists := set[t]; !exists {
			set[t] = struct{}{}
			newTokens = append(newTokens, t)
		}
	}
	c.mu.Unlock()

	if len(newTokens) == 0 {
		return
	}
	if err := c.tokenRepo.InsertTokens(ctx, chain, newTokens); err != nil {
		logger.Warn("Balancer token cache: failed to insert new tokens", logger.String("chain", chain), logger.Err(err))
		return
	}
	logger.Info("Balancer token cache updated",
		logger.String("chain", chain),
		logger.Int("new_tokens", len(newTokens)),
	)
}
