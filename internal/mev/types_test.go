package mev

import (
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func TestCEXPriceStore_UpdateAndGet(t *testing.T) {
	store := NewCEXPriceStore()

	price := &CEXPrice{
		Symbol:    "ETHUSDT",
		Price:     decimal.RequireFromString("1850.50"),
		BidPrice:  decimal.RequireFromString("1850.00"),
		AskPrice:  decimal.RequireFromString("1851.00"),
		Timestamp: time.Now(),
	}

	store.Update(price)

	got, ok := store.Get("ETHUSDT")
	if !ok {
		t.Fatal("expected to find ETHUSDT")
	}
	if !got.Price.Equal(price.Price) {
		t.Errorf("price = %s, want %s", got.Price, price.Price)
	}

	// Non-existent symbol
	_, ok = store.Get("NONEXIST")
	if ok {
		t.Error("expected not found for non-existent symbol")
	}
}

func TestCEXPriceStore_GetReturnsCopy(t *testing.T) {
	store := NewCEXPriceStore()
	store.Update(&CEXPrice{
		Symbol:    "ETHUSDT",
		Price:     decimal.RequireFromString("1850"),
		Timestamp: time.Now(),
	})

	got, _ := store.Get("ETHUSDT")
	got.Price = decimal.RequireFromString("9999")

	// Original should be unchanged
	original, _ := store.Get("ETHUSDT")
	if original.Price.Equal(decimal.RequireFromString("9999")) {
		t.Error("Get should return a copy, modifying it should not affect store")
	}
}

func TestCEXPriceStore_GetAll(t *testing.T) {
	store := NewCEXPriceStore()

	store.Update(&CEXPrice{Symbol: "ETHUSDT", Price: decimal.NewFromInt(1850), Timestamp: time.Now()})
	store.Update(&CEXPrice{Symbol: "BTCUSDT", Price: decimal.NewFromInt(42000), Timestamp: time.Now()})

	all := store.GetAll()
	if len(all) != 2 {
		t.Errorf("GetAll() returned %d items, want 2", len(all))
	}

	// Verify it's a deep copy
	all["ETHUSDT"].Price = decimal.NewFromInt(9999)
	original, _ := store.Get("ETHUSDT")
	if original.Price.Equal(decimal.NewFromInt(9999)) {
		t.Error("GetAll should return deep copies")
	}
}

func TestCEXPriceStore_Concurrent(t *testing.T) {
	store := NewCEXPriceStore()
	var wg sync.WaitGroup

	// Concurrent writers
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				store.Update(&CEXPrice{
					Symbol:    "ETHUSDT",
					Price:     decimal.NewFromInt(int64(1800 + i + j)),
					Timestamp: time.Now(),
				})
			}
		}(i)
	}

	// Concurrent readers
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				store.Get("ETHUSDT")
				store.GetAll()
			}
		}()
	}

	wg.Wait()
}

func TestMEVStats_AddProfitAndSnapshot(t *testing.T) {
	stats := &MEVStats{}

	stats.AddProfit(decimal.RequireFromString("10.50"), decimal.RequireFromString("0.25"))
	stats.AddProfit(decimal.RequireFromString("5.75"), decimal.RequireFromString("0.15"))

	profit, gasCost, _ := stats.GetSnapshot()
	expectedProfit := decimal.RequireFromString("16.25")
	expectedGas := decimal.RequireFromString("0.40")

	if !profit.Equal(expectedProfit) {
		t.Errorf("profit = %s, want %s", profit, expectedProfit)
	}
	if !gasCost.Equal(expectedGas) {
		t.Errorf("gasCost = %s, want %s", gasCost, expectedGas)
	}
}

func TestMEVStats_ConcurrentAddProfit(t *testing.T) {
	stats := &MEVStats{}
	var wg sync.WaitGroup

	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stats.AddProfit(decimal.NewFromInt(1), decimal.RequireFromString("0.01"))
		}()
	}

	wg.Wait()

	profit, gasCost, _ := stats.GetSnapshot()
	if !profit.Equal(decimal.NewFromInt(100)) {
		t.Errorf("total profit = %s, want 100", profit)
	}
	if !gasCost.Equal(decimal.NewFromInt(1)) {
		t.Errorf("total gas = %s, want 1", gasCost)
	}
}

func TestMEVStats_AtomicCounters(t *testing.T) {
	stats := &MEVStats{}

	stats.CEXUpdatesReceived.Add(10)
	stats.SpreadsDetected.Add(5)
	stats.OpportunitiesFound.Add(3)
	stats.ExecutionsAttempted.Add(2)
	stats.ExecutionsSucceeded.Add(1)
	stats.ExecutionsFailed.Add(1)

	if stats.CEXUpdatesReceived.Load() != 10 {
		t.Error("CEXUpdatesReceived mismatch")
	}
	if stats.SpreadsDetected.Load() != 5 {
		t.Error("SpreadsDetected mismatch")
	}
	if stats.ExecutionsSucceeded.Load() != 1 {
		t.Error("ExecutionsSucceeded mismatch")
	}
}

func TestDefaultTokenMappings(t *testing.T) {
	mappings := DefaultTokenMappings()
	if len(mappings) == 0 {
		t.Fatal("DefaultTokenMappings returned empty")
	}

	// Verify ETHUSDT mapping exists
	found := false
	for _, m := range mappings {
		if m.BinanceSymbol == "ETHUSDT" {
			found = true
			if m.BaseDecimals != 18 {
				t.Errorf("WETH decimals = %d, want 18", m.BaseDecimals)
			}
			if m.QuoteDecimals != 6 {
				t.Errorf("USDC decimals = %d, want 6", m.QuoteDecimals)
			}
			if m.BaseSymbol != "WETH" {
				t.Errorf("BaseSymbol = %s, want WETH", m.BaseSymbol)
			}
		}
	}
	if !found {
		t.Error("ETHUSDT mapping not found")
	}
}

func TestDefaultBaseTokenMappings(t *testing.T) {
	mappings := DefaultBaseTokenMappings()
	if len(mappings) == 0 {
		t.Fatal("DefaultBaseTokenMappings returned empty")
	}

	// Verify ETHUSDT mapping exists for Base
	found := false
	for _, m := range mappings {
		if m.BinanceSymbol == "ETHUSDT" {
			found = true
			if m.BaseDecimals != 18 {
				t.Errorf("WETH decimals = %d, want 18", m.BaseDecimals)
			}
		}
	}
	if !found {
		t.Error("ETHUSDT mapping not found for Base chain")
	}
}

func TestEstimateGasForRoute(t *testing.T) {
	tests := []struct {
		name      string
		poolType1 uint8
		poolType2 uint8
		minGas    uint64
	}{
		{"V2+V2", 0, 0, 150000 + 80000 + 80000},
		{"V3+V3", 1, 1, 150000 + 120000 + 120000},
		{"V2+V3", 0, 1, 150000 + 80000 + 120000},
		{"Solidly+LB", 2, 4, 150000 + 85000 + 90000},
		{"Unknown+Unknown", 99, 99, 150000 + 100000 + 100000},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gas := estimateGasForRoute(tt.poolType1, tt.poolType2)
			if gas != tt.minGas {
				t.Errorf("gas = %d, want %d", gas, tt.minGas)
			}
		})
	}
}
