package memory

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewShortTermMemory(t *testing.T) {
	config := &ShortTermConfig{
		MaxPrices:       10000,
		MaxTrades:       1000,
		MaxArbitrages:   500,
		DefaultTTL:      30 * time.Minute,
		CleanupInterval: 1 * time.Minute,
	}

	stm := NewShortTermMemory(config)
	require.NotNil(t, stm)

	stats := stm.GetStats()
	assert.NotNil(t, stats)
}

func TestShortTermMemoryStorePrice(t *testing.T) {
	config := DefaultShortTermConfig()
	stm := NewShortTermMemory(config)

	price := &PriceMemory{
		Chain:       "bsc",
		DEX:         "pancakeswap",
		PoolAddress: "0xpool123",
		Token0:      "0xtoken0",
		Token1:      "0xtoken1",
		Price:       decimal.NewFromFloat(1.5),
		Reserve0:    decimal.NewFromFloat(1000000),
		Reserve1:    decimal.NewFromFloat(1500000),
		Liquidity:   decimal.NewFromFloat(100000),
		BlockNumber: 12345678,
		Timestamp:   time.Now(),
	}

	// Store price
	stm.StorePrice("bsc:0xpool123", price)

	// Retrieve price
	retrieved := stm.GetPrice("bsc:0xpool123")
	require.NotNil(t, retrieved)
	assert.Equal(t, price.PoolAddress, retrieved.PoolAddress)
	assert.True(t, price.Price.Equal(retrieved.Price))
}

func TestShortTermMemoryStoreTrade(t *testing.T) {
	config := DefaultShortTermConfig()
	stm := NewShortTermMemory(config)

	trade := &TradeMemory{
		ID:          "trade123",
		Chain:       "bsc",
		DEX:         "pancakeswap",
		PoolAddress: "0xpool123",
		TokenIn:     "0xtoken0",
		TokenOut:    "0xtoken1",
		AmountIn:    decimal.NewFromFloat(100),
		AmountOut:   decimal.NewFromFloat(150),
		ExpectedOut: decimal.NewFromFloat(155),
		SlippagePct: decimal.NewFromFloat(3.2),
		GasCost:     decimal.NewFromFloat(0.005),
		ProfitUSD:   decimal.NewFromFloat(5.50),
		Success:     true,
		TxHash:      "0xtxhash123",
		BlockNumber: 12345678,
		LatencyMs:   150,
		Timestamp:   time.Now(),
	}

	// Store trade
	stm.StoreTrade("trade123", trade)

	// Retrieve trade
	retrieved := stm.GetTrade("trade123")
	require.NotNil(t, retrieved)
	assert.Equal(t, trade.ID, retrieved.ID)
	assert.True(t, trade.ProfitUSD.Equal(retrieved.ProfitUSD))
}

func TestShortTermMemoryDecimalPrecision(t *testing.T) {
	config := DefaultShortTermConfig()
	stm := NewShortTermMemory(config)

	// Test with high precision decimal
	priceVal, err := decimal.NewFromString("1.123456789012345678")
	require.NoError(t, err)
	reserve0Val, err := decimal.NewFromString("999999999999999999")
	require.NoError(t, err)
	reserve1Val, err := decimal.NewFromString("888888888888888888")
	require.NoError(t, err)

	price := &PriceMemory{
		Chain:       "ton",
		DEX:         "dedust",
		PoolAddress: "pool123",
		Price:       priceVal,
		Reserve0:    reserve0Val,
		Reserve1:    reserve1Val,
		Timestamp:   time.Now(),
	}

	stm.StorePrice("ton:pool123", price)

	retrieved := stm.GetPrice("ton:pool123")
	require.NotNil(t, retrieved)

	// Verify precision is maintained
	assert.Equal(t, "1.123456789012345678", retrieved.Price.String())
	assert.Equal(t, "999999999999999999", retrieved.Reserve0.String())
}

func TestPriceMemoryTypes(t *testing.T) {
	// Ensure all fields use decimal.Decimal for money values
	price := PriceMemory{
		Price:     decimal.NewFromFloat(1.5),
		Reserve0:  decimal.NewFromFloat(1000000),
		Reserve1:  decimal.NewFromFloat(1500000),
		Liquidity: decimal.NewFromFloat(100000),
	}

	// These should all be decimal.Decimal type
	assert.IsType(t, decimal.Decimal{}, price.Price)
	assert.IsType(t, decimal.Decimal{}, price.Reserve0)
	assert.IsType(t, decimal.Decimal{}, price.Reserve1)
	assert.IsType(t, decimal.Decimal{}, price.Liquidity)
}

func TestTradeMemoryTypes(t *testing.T) {
	// Ensure all fields use decimal.Decimal for money values
	trade := TradeMemory{
		AmountIn:    decimal.NewFromFloat(100),
		AmountOut:   decimal.NewFromFloat(150),
		ExpectedOut: decimal.NewFromFloat(155),
		SlippagePct: decimal.NewFromFloat(3.2),
		GasCost:     decimal.NewFromFloat(0.005),
		GasPrice:    decimal.NewFromFloat(5),
		ProfitUSD:   decimal.NewFromFloat(5.50),
		ProfitPct:   decimal.NewFromFloat(5.5),
	}

	// These should all be decimal.Decimal type
	assert.IsType(t, decimal.Decimal{}, trade.AmountIn)
	assert.IsType(t, decimal.Decimal{}, trade.AmountOut)
	assert.IsType(t, decimal.Decimal{}, trade.ExpectedOut)
	assert.IsType(t, decimal.Decimal{}, trade.SlippagePct)
	assert.IsType(t, decimal.Decimal{}, trade.GasCost)
	assert.IsType(t, decimal.Decimal{}, trade.ProfitUSD)
}

func TestArbitrageMemoryTypes(t *testing.T) {
	arb := ArbitrageMemory{
		ExpectedProfit: decimal.NewFromFloat(10.5),
		ActualProfit:   decimal.NewFromFloat(9.8),
	}

	assert.IsType(t, decimal.Decimal{}, arb.ExpectedProfit)
	assert.IsType(t, decimal.Decimal{}, arb.ActualProfit)
}

func TestConsolidationConfig(t *testing.T) {
	config := DefaultConsolidationConfig()

	assert.Equal(t, 5*time.Minute, config.ShortToMidInterval)
	assert.Equal(t, 10*time.Minute, config.ShortToMidThreshold)
	assert.Equal(t, 1*time.Hour, config.MidToLongInterval)
	assert.Equal(t, 24*time.Hour, config.MidToLongThreshold)
	assert.Equal(t, 10000, config.PriceBatchSize)
	assert.True(t, config.EnablePriceConsolidation)
}

func TestLongTermConfig(t *testing.T) {
	config := DefaultLongTermConfig()

	assert.Equal(t, 1000, config.BatchSize)
	assert.Equal(t, 60*time.Second, config.QueryTimeout)
}

func TestDefaultShortTermConfig(t *testing.T) {
	config := DefaultShortTermConfig()

	assert.Equal(t, 15*time.Minute, config.DefaultTTL)
	assert.Equal(t, 30*time.Second, config.CleanupInterval)
	assert.Equal(t, int64(50000), config.MaxPrices)
	assert.Equal(t, int64(10000), config.MaxTrades)
	assert.Equal(t, int64(5000), config.MaxArbitrages)
}

// Additional ShortTermMemory tests

func TestNewShortTermMemoryNilConfig(t *testing.T) {
	stm := NewShortTermMemory(nil)
	require.NotNil(t, stm)
	assert.Equal(t, 15*time.Minute, stm.defaultTTL) // default TTL
}

func TestStorePriceOverwrite(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	price1 := &PriceMemory{Price: decimal.NewFromFloat(1.0), Timestamp: time.Now()}
	price2 := &PriceMemory{Price: decimal.NewFromFloat(2.0), Timestamp: time.Now()}

	stm.StorePrice("key1", price1)
	stm.StorePrice("key1", price2) // overwrite

	retrieved := stm.GetPrice("key1")
	require.NotNil(t, retrieved)
	assert.True(t, retrieved.Price.Equal(decimal.NewFromFloat(2.0)))

	// Count should still be 1 (no double-count on overwrite)
	stats := stm.GetStats()
	assert.Equal(t, int64(1), stats["prices"])
}

func TestStorePriceWithCustomTTL(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	price := &PriceMemory{Price: decimal.NewFromFloat(1.0), Timestamp: time.Now()}
	stm.StorePriceWithTTL("key1", price, 5*time.Minute)

	retrieved := stm.GetPrice("key1")
	require.NotNil(t, retrieved)
}

func TestStoreTradeOverwrite(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	trade1 := &TradeMemory{ID: "t1", ProfitUSD: decimal.NewFromFloat(5.0), Timestamp: time.Now()}
	trade2 := &TradeMemory{ID: "t1", ProfitUSD: decimal.NewFromFloat(10.0), Timestamp: time.Now()}

	stm.StoreTrade("t1", trade1)
	stm.StoreTrade("t1", trade2) // overwrite

	retrieved := stm.GetTrade("t1")
	require.NotNil(t, retrieved)
	assert.True(t, retrieved.ProfitUSD.Equal(decimal.NewFromFloat(10.0)))

	stats := stm.GetStats()
	assert.Equal(t, int64(1), stats["trades"])
}

func TestGetRecentTrades(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	// Recent trade
	stm.StoreTrade("recent", &TradeMemory{
		ID:        "recent",
		Timestamp: time.Now(),
	})

	// Old trade (simulated)
	stm.StoreTrade("old", &TradeMemory{
		ID:        "old",
		Timestamp: time.Now().Add(-60 * time.Minute),
	})

	recent := stm.GetRecentTrades(5) // last 5 minutes
	assert.Equal(t, 1, len(recent))
	assert.Equal(t, "recent", recent[0].ID)

	all := stm.GetRecentTrades(120) // last 120 minutes
	assert.Equal(t, 2, len(all))
}

func TestStoreArbitrage(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	arb := &ArbitrageMemory{
		ID:             "arb1",
		Chain:          "bsc",
		ExpectedProfit: decimal.NewFromFloat(10.5),
		Timestamp:      time.Now(),
	}

	stm.StoreArbitrage("arb1", arb)

	retrieved := stm.GetArbitrage("arb1")
	require.NotNil(t, retrieved)
	assert.Equal(t, "arb1", retrieved.ID)
	assert.True(t, retrieved.ExpectedProfit.Equal(decimal.NewFromFloat(10.5)))
}

func TestGetAllArbitrages(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	stm.StoreArbitrage("a1", &ArbitrageMemory{ID: "a1", Timestamp: time.Now()})
	stm.StoreArbitrage("a2", &ArbitrageMemory{ID: "a2", Timestamp: time.Now()})

	all := stm.GetAllArbitrages()
	assert.Equal(t, 2, len(all))
}

func TestStoreNodeMemory(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	node := &NodeMemory{
		NodeID:     "node1",
		LifeForce:  0.8,
		Confidence: 0.7,
	}

	stm.StoreNode("node1", node)

	retrieved := stm.GetNode("node1")
	require.NotNil(t, retrieved)
	assert.Equal(t, "node1", retrieved.NodeID)
	assert.Equal(t, 0.8, retrieved.LifeForce)
}

func TestStoreConnectionMemory(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	conn := &ConnectionMemory{
		ConnectionID: "conn1",
		Weight:       0.5,
		Strength:     0.7,
	}

	stm.StoreConnection("conn1", conn)

	retrieved := stm.GetConnection("conn1")
	require.NotNil(t, retrieved)
	assert.Equal(t, "conn1", retrieved.ConnectionID)
	assert.Equal(t, 0.5, retrieved.Weight)
}

func TestGetPriceNotFound(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())
	assert.Nil(t, stm.GetPrice("nonexistent"))
}

func TestGetTradeNotFound(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())
	assert.Nil(t, stm.GetTrade("nonexistent"))
}

func TestGetArbitrageNotFound(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())
	assert.Nil(t, stm.GetArbitrage("nonexistent"))
}

func TestGetNodeNotFound(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())
	assert.Nil(t, stm.GetNode("nonexistent"))
}

func TestGetConnectionNotFound(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())
	assert.Nil(t, stm.GetConnection("nonexistent"))
}

func TestGetAllPrices(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	stm.StorePrice("p1", &PriceMemory{Price: decimal.NewFromFloat(1.0), Timestamp: time.Now()})
	stm.StorePrice("p2", &PriceMemory{Price: decimal.NewFromFloat(2.0), Timestamp: time.Now()})

	all := stm.GetAllPrices()
	assert.Equal(t, 2, len(all))
}

func TestDelete(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	stm.StorePrice("p1", &PriceMemory{Price: decimal.NewFromFloat(1.0), Timestamp: time.Now()})
	stm.StoreTrade("t1", &TradeMemory{ID: "t1", Timestamp: time.Now()})

	stm.Delete("p1")
	assert.Nil(t, stm.GetPrice("p1"))

	stm.Delete("t1")
	assert.Nil(t, stm.GetTrade("t1"))
}

func TestClear(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	stm.StorePrice("p1", &PriceMemory{Price: decimal.NewFromFloat(1.0), Timestamp: time.Now()})
	stm.StoreTrade("t1", &TradeMemory{ID: "t1", Timestamp: time.Now()})
	stm.StoreArbitrage("a1", &ArbitrageMemory{ID: "a1", Timestamp: time.Now()})
	stm.StoreNode("n1", &NodeMemory{NodeID: "n1"})
	stm.StoreConnection("c1", &ConnectionMemory{ConnectionID: "c1"})

	stm.Clear()

	assert.Nil(t, stm.GetPrice("p1"))
	assert.Nil(t, stm.GetTrade("t1"))
	assert.Nil(t, stm.GetArbitrage("a1"))
	assert.Nil(t, stm.GetNode("n1"))
	assert.Nil(t, stm.GetConnection("c1"))

	stats := stm.GetStats()
	assert.Equal(t, int64(0), stats["prices"])
	assert.Equal(t, int64(0), stats["trades"])
	assert.Equal(t, int64(0), stats["arbitrages"])
	assert.Equal(t, int64(0), stats["nodes"])
	assert.Equal(t, int64(0), stats["connections"])
}

func TestStoreWithTTLDispatch(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	stm.StoreWithTTL("p1", &PriceMemory{Price: decimal.NewFromFloat(1.0), Timestamp: time.Now()}, 5*time.Minute)
	assert.NotNil(t, stm.GetPrice("p1"))

	stm.StoreWithTTL("t1", &TradeMemory{ID: "t1", Timestamp: time.Now()}, 5*time.Minute)
	assert.NotNil(t, stm.GetTrade("t1"))

	stm.StoreWithTTL("a1", &ArbitrageMemory{ID: "a1", Timestamp: time.Now()}, 5*time.Minute)
	assert.NotNil(t, stm.GetArbitrage("a1"))

	stm.StoreWithTTL("n1", &NodeMemory{NodeID: "n1"}, 5*time.Minute)
	assert.NotNil(t, stm.GetNode("n1"))

	stm.StoreWithTTL("c1", &ConnectionMemory{ConnectionID: "c1"}, 5*time.Minute)
	assert.NotNil(t, stm.GetConnection("c1"))
}

func TestGetExpiredPrices(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	stm.StorePrice("old", &PriceMemory{
		Price:     decimal.NewFromFloat(1.0),
		Timestamp: time.Now().Add(-30 * time.Minute),
	})
	stm.StorePrice("new", &PriceMemory{
		Price:     decimal.NewFromFloat(2.0),
		Timestamp: time.Now(),
	})

	expired := stm.GetExpiredPrices(10 * time.Minute)
	assert.Equal(t, 1, len(expired))
}

func TestGetExpiredTrades(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	stm.StoreTrade("old", &TradeMemory{
		ID:        "old",
		Timestamp: time.Now().Add(-1 * time.Hour),
	})
	stm.StoreTrade("new", &TradeMemory{
		ID:        "new",
		Timestamp: time.Now(),
	})

	expired := stm.GetExpiredTrades(10 * time.Minute)
	assert.Equal(t, 1, len(expired))
}

func TestGetExpiredArbitrages(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	stm.StoreArbitrage("old", &ArbitrageMemory{
		ID:        "old",
		Timestamp: time.Now().Add(-1 * time.Hour),
	})
	stm.StoreArbitrage("new", &ArbitrageMemory{
		ID:        "new",
		Timestamp: time.Now(),
	})

	expired := stm.GetExpiredArbitrages(10 * time.Minute)
	assert.Equal(t, 1, len(expired))
}

// Capacity limit tests

func TestStorePriceCapacityLimit(t *testing.T) {
	config := &ShortTermConfig{
		MaxPrices:       3,
		MaxTrades:       100,
		MaxArbitrages:   100,
		DefaultTTL:      15 * time.Minute,
		CleanupInterval: 1 * time.Minute,
	}
	stm := NewShortTermMemory(config)

	// Fill to capacity
	for i := 0; i < 3; i++ {
		key := fmt.Sprintf("price%d", i)
		stm.StorePrice(key, &PriceMemory{Price: decimal.NewFromFloat(float64(i)), Timestamp: time.Now()})
	}

	stats := stm.GetStats()
	assert.Equal(t, int64(3), stats["prices"])

	// Attempt to add beyond capacity - should be rejected
	stm.StorePrice("overflow", &PriceMemory{Price: decimal.NewFromFloat(999), Timestamp: time.Now()})
	assert.Nil(t, stm.GetPrice("overflow"))
	assert.Equal(t, int64(3), stm.priceCount.Load())
}

func TestStoreTradeCapacityLimit(t *testing.T) {
	config := &ShortTermConfig{
		MaxPrices:       100,
		MaxTrades:       2,
		MaxArbitrages:   100,
		DefaultTTL:      15 * time.Minute,
		CleanupInterval: 1 * time.Minute,
	}
	stm := NewShortTermMemory(config)

	stm.StoreTrade("t1", &TradeMemory{ID: "t1", Timestamp: time.Now()})
	stm.StoreTrade("t2", &TradeMemory{ID: "t2", Timestamp: time.Now()})

	// Should be rejected
	stm.StoreTrade("t3", &TradeMemory{ID: "t3", Timestamp: time.Now()})
	assert.Nil(t, stm.GetTrade("t3"))
}

func TestStoreArbitrageCapacityLimit(t *testing.T) {
	config := &ShortTermConfig{
		MaxPrices:       100,
		MaxTrades:       100,
		MaxArbitrages:   2,
		DefaultTTL:      15 * time.Minute,
		CleanupInterval: 1 * time.Minute,
	}
	stm := NewShortTermMemory(config)

	stm.StoreArbitrage("a1", &ArbitrageMemory{ID: "a1", Timestamp: time.Now()})
	stm.StoreArbitrage("a2", &ArbitrageMemory{ID: "a2", Timestamp: time.Now()})

	// Should be rejected
	stm.StoreArbitrage("a3", &ArbitrageMemory{ID: "a3", Timestamp: time.Now()})
	assert.Nil(t, stm.GetArbitrage("a3"))
}

// Start / Stop lifecycle

func TestStartStop(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	ctx := context.Background()
	stm.Start(ctx)

	stm.StorePrice("p1", &PriceMemory{Price: decimal.NewFromFloat(1.0), Timestamp: time.Now()})
	assert.NotNil(t, stm.GetPrice("p1"))

	stm.Stop()
}

func TestGetStats(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	stm.StorePrice("p1", &PriceMemory{Price: decimal.NewFromFloat(1.0), Timestamp: time.Now()})
	stm.StoreTrade("t1", &TradeMemory{ID: "t1", Timestamp: time.Now()})
	stm.StoreArbitrage("a1", &ArbitrageMemory{ID: "a1", Timestamp: time.Now()})
	stm.StoreNode("n1", &NodeMemory{NodeID: "n1"})
	stm.StoreConnection("c1", &ConnectionMemory{ConnectionID: "c1"})

	stats := stm.GetStats()
	assert.Equal(t, int64(1), stats["prices"])
	assert.Equal(t, int64(1), stats["trades"])
	assert.Equal(t, int64(1), stats["arbitrages"])
	assert.Equal(t, int64(1), stats["nodes"])
	assert.Equal(t, int64(1), stats["connections"])
	assert.Equal(t, int64(0), stats["evictions"])
	assert.Equal(t, "15m0s", stats["ttl"])
}

// Concurrent access tests

func TestConcurrentStorePrices(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := fmt.Sprintf("price%d", idx)
			stm.StorePrice(key, &PriceMemory{
				Price:     decimal.NewFromFloat(float64(idx)),
				Timestamp: time.Now(),
			})
		}(i)
	}
	wg.Wait()

	stats := stm.GetStats()
	assert.Equal(t, int64(100), stats["prices"])
}

func TestConcurrentStoreTrades(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := fmt.Sprintf("trade%d", idx)
			stm.StoreTrade(key, &TradeMemory{
				ID:        key,
				Timestamp: time.Now(),
			})
		}(i)
	}
	wg.Wait()

	stats := stm.GetStats()
	assert.Equal(t, int64(100), stats["trades"])
}

func TestConcurrentMixedOperations(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	var wg sync.WaitGroup

	// Writers
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := fmt.Sprintf("p%d", idx)
			stm.StorePrice(key, &PriceMemory{
				Price:     decimal.NewFromFloat(float64(idx)),
				Timestamp: time.Now(),
			})
		}(i)
	}

	// Readers
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := fmt.Sprintf("p%d", idx)
			stm.GetPrice(key) // may or may not be written yet
		}(i)
	}

	// Stats readers
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stm.GetStats()
		}()
	}

	wg.Wait()
}

func TestConcurrentOverwrite(t *testing.T) {
	stm := NewShortTermMemory(DefaultShortTermConfig())

	// Pre-populate
	stm.StorePrice("shared", &PriceMemory{Price: decimal.NewFromFloat(0), Timestamp: time.Now()})

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			stm.StorePrice("shared", &PriceMemory{
				Price:     decimal.NewFromFloat(float64(idx)),
				Timestamp: time.Now(),
			})
		}(i)
	}
	wg.Wait()

	// Count should still be 1
	stats := stm.GetStats()
	assert.Equal(t, int64(1), stats["prices"])
}

// Benchmarks

func BenchmarkStorePrice(b *testing.B) {
	stm := NewShortTermMemory(DefaultShortTermConfig())
	price := &PriceMemory{Price: decimal.NewFromFloat(1.0), Timestamp: time.Now()}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key := fmt.Sprintf("bench%d", i)
		stm.StorePrice(key, price)
	}
}

func BenchmarkGetPrice(b *testing.B) {
	stm := NewShortTermMemory(DefaultShortTermConfig())
	stm.StorePrice("target", &PriceMemory{Price: decimal.NewFromFloat(1.0), Timestamp: time.Now()})

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		stm.GetPrice("target")
	}
}

func BenchmarkStoreTrade(b *testing.B) {
	stm := NewShortTermMemory(DefaultShortTermConfig())
	trade := &TradeMemory{ID: "bench", Timestamp: time.Now()}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key := fmt.Sprintf("bench%d", i)
		stm.StoreTrade(key, trade)
	}
}

func BenchmarkConcurrentStorePrice(b *testing.B) {
	stm := NewShortTermMemory(DefaultShortTermConfig())
	price := &PriceMemory{Price: decimal.NewFromFloat(1.0), Timestamp: time.Now()}

	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			key := fmt.Sprintf("bench%d", i)
			stm.StorePrice(key, price)
			i++
		}
	})
}

func BenchmarkConcurrentGetPrice(b *testing.B) {
	stm := NewShortTermMemory(DefaultShortTermConfig())
	// Pre-populate with some prices
	for i := 0; i < 1000; i++ {
		key := fmt.Sprintf("price%d", i)
		stm.StorePrice(key, &PriceMemory{Price: decimal.NewFromFloat(float64(i)), Timestamp: time.Now()})
	}

	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			key := fmt.Sprintf("price%d", i%1000)
			stm.GetPrice(key)
			i++
		}
	})
}

func BenchmarkGetAllPrices(b *testing.B) {
	stm := NewShortTermMemory(DefaultShortTermConfig())
	for i := 0; i < 1000; i++ {
		key := fmt.Sprintf("price%d", i)
		stm.StorePrice(key, &PriceMemory{Price: decimal.NewFromFloat(float64(i)), Timestamp: time.Now()})
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		stm.GetAllPrices()
	}
}

func BenchmarkGetStats(b *testing.B) {
	stm := NewShortTermMemory(DefaultShortTermConfig())
	for i := 0; i < 100; i++ {
		stm.StorePrice(fmt.Sprintf("p%d", i), &PriceMemory{Timestamp: time.Now()})
		stm.StoreTrade(fmt.Sprintf("t%d", i), &TradeMemory{ID: fmt.Sprintf("t%d", i), Timestamp: time.Now()})
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		stm.GetStats()
	}
}
