package state

import (
	"fmt"
	"math/big"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/internal/blockchain/common"
	"neuroarb/pkg/logger"
)

// TestMain initializes the global logger before any test runs.
// This prevents a race condition in pkg/logger.Get() lazy init
// when NewStateManager spawns a cleanupLoop goroutine concurrently.
func TestMain(m *testing.M) {
	_ = logger.Get() // Force logger initialization
	os.Exit(m.Run())
}

// StateManager creation

func TestNewStateManager_NilRedis(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	if sm == nil {
		t.Fatal("NewStateManager returned nil")
	}
	if sm.prices == nil {
		t.Error("prices should be initialized")
	}
	if sm.reserves == nil {
		t.Error("reserves should be initialized")
	}
	if sm.balances == nil {
		t.Error("balances should be initialized")
	}
	if sm.gas == nil {
		t.Error("gas should be initialized")
	}
}

func TestNewStateManager_InternalMapsInitialized(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	if sm.chainConnected == nil {
		t.Error("chainConnected map should be initialized")
	}
	if sm.lastBlocks == nil {
		t.Error("lastBlocks map should be initialized")
	}
	if sm.walletAddresses == nil {
		t.Error("walletAddresses map should be initialized")
	}
	if sm.poolAddressIndex == nil {
		t.Error("poolAddressIndex map should be initialized")
	}
}

// Price storage/retrieval

func TestStateManager_SetPrice_GetPrice(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	sm.SetPrice("bsc", "pancakeswap_v2", "0xtoken0", "0xtoken1", 1234.56)

	pair := buildPairKey("0xtoken0", "0xtoken1")
	price, ok := sm.GetPrice("bsc", pair, "pancakeswap_v2")
	if !ok {
		t.Fatal("expected price to be found")
	}
	if price == nil {
		t.Fatal("price is nil")
	}
	expected := decimal.NewFromFloat(1234.56)
	if !price.Value.Equal(expected) {
		t.Errorf("expected price %s, got %s", expected, price.Value)
	}
	if price.Source != "scanner" {
		t.Errorf("expected source=scanner, got %s", price.Source)
	}
	if price.DEX != "pancakeswap_v2" {
		t.Errorf("expected dex=pancakeswap_v2, got %s", price.DEX)
	}
}

func TestStateManager_SetPriceDecimal(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	priceVal, _ := decimal.NewFromString("1234.567890123456789")
	sm.SetPriceDecimal("bsc", "dex1", "0xAAA", "0xBBB", priceVal)

	pair := buildPairKey("0xAAA", "0xBBB")
	got, ok := sm.GetPrice("bsc", pair, "dex1")
	if !ok || got == nil {
		t.Fatal("expected price to be found")
	}
	if !got.Value.Equal(priceVal) {
		t.Errorf("expected %s, got %s", priceVal, got.Value)
	}
}

func TestStateManager_GetPrice_NotFound(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	_, ok := sm.GetPrice("bsc", "nonexistent_pair", "dex")
	if ok {
		t.Error("expected price not found")
	}
}

func TestStateManager_GetPriceFloat(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	sm.SetPrice("bsc", "dex1", "0xAAA", "0xBBB", 100.5)

	val, ok := sm.GetPriceFloat("bsc", "dex1", "0xAAA", "0xBBB")
	if !ok {
		t.Fatal("expected price to be found")
	}
	if val < 100.4 || val > 100.6 {
		t.Errorf("expected ~100.5, got %f", val)
	}
}

func TestStateManager_GetPriceFloat_NotFound(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	_, ok := sm.GetPriceFloat("bsc", "dex1", "0xNONE", "0xNONE2")
	if ok {
		t.Error("expected price not found")
	}
}

func TestStateManager_GetPriceDecimal(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	expected, _ := decimal.NewFromString("999.123")
	sm.SetPriceDecimal("sonic", "shadow", "0xA", "0xB", expected)

	val, ok := sm.GetPriceDecimal("sonic", "shadow", "0xA", "0xB")
	if !ok {
		t.Fatal("expected price to be found")
	}
	if !val.Equal(expected) {
		t.Errorf("expected %s, got %s", expected, val)
	}
}

func TestStateManager_GetPriceDecimal_NotFound(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	val, ok := sm.GetPriceDecimal("sonic", "shadow", "0xNO", "0xNO2")
	if ok {
		t.Error("expected not found")
	}
	if !val.IsZero() {
		t.Error("expected zero value on not found")
	}
}

// Price staleness detection

func TestStateManager_GetPriceFloat_RejectsStale(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	// Manually insert a stale price (old timestamp)
	stalePrice := &Price{
		Value:     decimal.NewFromFloat(42.0),
		Timestamp: time.Now().Add(-10 * time.Minute), // Way beyond MaxPriceAge
		Source:    "test",
		DEX:       "dex1",
	}
	pair := buildPairKey("0xStale0", "0xStale1")
	sm.prices.Set("bsc", pair, "dex1", stalePrice)

	_, ok := sm.GetPriceFloat("bsc", "dex1", "0xStale0", "0xStale1")
	if ok {
		t.Error("expected stale price to be rejected")
	}
}

func TestStateManager_GetPriceDecimal_RejectsStale(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	stalePrice := &Price{
		Value:     decimal.NewFromFloat(42.0),
		Timestamp: time.Now().Add(-10 * time.Minute),
		Source:    "test",
		DEX:       "dex1",
	}
	pair := buildPairKey("0xStale0", "0xStale1")
	sm.prices.Set("bsc", pair, "dex1", stalePrice)

	_, ok := sm.GetPriceDecimal("bsc", "dex1", "0xStale0", "0xStale1")
	if ok {
		t.Error("expected stale price to be rejected")
	}
}

func TestStateManager_GetAllPricesForChain_FiltersStale(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	// Fresh price
	sm.SetPrice("bsc", "dex1", "0xA", "0xB", 100.0)

	// Stale price
	stalePrice := &Price{
		Value:     decimal.NewFromFloat(200.0),
		Timestamp: time.Now().Add(-10 * time.Minute),
		Source:    "test",
		DEX:       "dex2",
	}
	pair := buildPairKey("0xC", "0xD")
	sm.prices.Set("bsc", pair, "dex2", stalePrice)

	result := sm.GetAllPricesForChain("bsc")
	// Fresh pair should be present
	freshPair := buildPairKey("0xA", "0xB")
	if _, exists := result[freshPair]; !exists {
		t.Error("expected fresh price to be in results")
	}

	// Stale pair should be filtered
	for _, dexPrices := range result {
		for dex := range dexPrices {
			if dex == "dex2" {
				t.Error("expected stale price to be filtered out")
			}
		}
	}
}

// Price update with callback

func TestStateManager_UpdatePrice_TriggersCallback(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	var callbackCalled bool
	var cbChain, cbDex, cbPair string
	var cbOldPrice, cbNewPrice decimal.Decimal

	done := make(chan struct{})
	sm.SetPriceChangeCallback(func(chain, dex, pair string, oldPrice, newPrice, changePercent decimal.Decimal) {
		callbackCalled = true
		cbChain = chain
		cbDex = dex
		cbPair = pair
		cbOldPrice = oldPrice
		cbNewPrice = newPrice
		close(done)
	})

	// Set initial price
	sm.SetPrice("bsc", "dex1", "0xA", "0xB", 100.0)
	// Update price
	sm.SetPrice("bsc", "dex1", "0xA", "0xB", 110.0)

	select {
	case <-done:
		if !callbackCalled {
			t.Error("expected callback to be called")
		}
		if cbChain != "bsc" {
			t.Errorf("expected chain=bsc, got %s", cbChain)
		}
		if cbDex != "dex1" {
			t.Errorf("expected dex=dex1, got %s", cbDex)
		}
		if cbPair == "" {
			t.Error("expected non-empty pair")
		}
		if cbOldPrice.IsZero() {
			t.Error("expected non-zero old price")
		}
		if cbNewPrice.IsZero() {
			t.Error("expected non-zero new price")
		}
	case <-time.After(2 * time.Second):
		t.Error("callback not triggered within timeout")
	}
}

// Reserve storage/retrieval

func TestStateManager_SetReserves_GetReserves(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	r0 := big.NewInt(1000000)
	r1 := big.NewInt(2000000)
	sm.SetReserves("bsc", "dex1", "0xPool1", r0, r1, 18, 18)

	reserves, ok := sm.GetReserves("bsc", "0xPool1")
	if !ok {
		t.Fatal("expected reserves to be found by pool address")
	}
	if reserves.Reserve0.Cmp(r0) != 0 {
		t.Errorf("expected reserve0=%s, got %s", r0, reserves.Reserve0)
	}
	if reserves.Reserve1.Cmp(r1) != 0 {
		t.Errorf("expected reserve1=%s, got %s", r1, reserves.Reserve1)
	}
}

func TestStateManager_SetReservesByTokens_GetReservesByTokens(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	r0 := big.NewInt(5000000)
	r1 := big.NewInt(9000000)
	sm.SetReservesByTokens("bsc", "pancakeswap", "0xPoolAddr", "0xToken0", "0xToken1", r0, r1, 18, 6)

	reserves := sm.GetReservesByTokens("bsc", "pancakeswap", "0xToken0", "0xToken1")
	if reserves == nil {
		t.Fatal("expected reserves to be found")
	}
	if reserves.Reserve0.Cmp(r0) != 0 {
		t.Errorf("expected reserve0=%s, got %s", r0, reserves.Reserve0)
	}
	if reserves.PoolAddress != "0xPoolAddr" {
		t.Errorf("expected pool address 0xPoolAddr, got %s", reserves.PoolAddress)
	}
}

func TestStateManager_GetReservesByTokens_NotFound(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	reserves := sm.GetReservesByTokens("bsc", "dex", "0xNone0", "0xNone1")
	if reserves != nil {
		t.Error("expected nil for non-existent reserves")
	}
}

func TestStateManager_SetReservesByTokensWithFee(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	r0 := big.NewInt(100)
	r1 := big.NewInt(200)
	sm.SetReservesByTokensWithFee("sonic", "shadow_cl", "0xPool", "0xA", "0xB", r0, r1, 18, 18, 30)

	tokenKey := buildPoolKey("shadow_cl", "0xA", "0xB")
	reserves, ok := sm.reserves.Get("sonic", tokenKey)
	if !ok || reserves == nil {
		t.Fatal("expected reserves to be found")
	}
	if reserves.Fee != 30 {
		t.Errorf("expected fee=30, got %d", reserves.Fee)
	}
}

func TestStateManager_SetReservesDirect(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	reserves := &common.Reserves{
		Reserve0:    big.NewInt(111),
		Reserve1:    big.NewInt(222),
		PoolAddress: "0xDirectPool",
		Fee:         50,
		Timestamp:   time.Now(),
	}
	sm.SetReservesDirect("avalanche", "traderjoe", "0xDirectPool", "0xT0", "0xT1", reserves, 18, 6)

	tokenKey := buildPoolKey("traderjoe", "0xT0", "0xT1")
	got, ok := sm.reserves.Get("avalanche", tokenKey)
	if !ok || got == nil {
		t.Fatal("expected reserves to be found")
	}
	if got.Reserve0.Cmp(big.NewInt(111)) != 0 {
		t.Errorf("expected reserve0=111, got %s", got.Reserve0)
	}
	if got.Fee != 50 {
		t.Errorf("expected fee=50, got %d", got.Fee)
	}
}

func TestStateManager_SetReservesDirect_Nil(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	// Should not panic
	sm.SetReservesDirect("avalanche", "traderjoe", "0xPool", "0xT0", "0xT1", nil, 18, 6)
}

// Concurrent price updates (race condition tests)

func TestStateManager_ConcurrentPriceUpdates(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	var wg sync.WaitGroup
	numGoroutines := 100

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			price := decimal.NewFromFloat(float64(idx) * 1.5)
			sm.SetPriceDecimal("bsc", "dex1", "0xA", "0xB", price)
		}(i)
	}

	// Concurrent reads
	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sm.GetPriceFloat("bsc", "dex1", "0xA", "0xB")
			sm.GetPriceDecimal("bsc", "dex1", "0xA", "0xB")
		}()
	}

	wg.Wait()

	// After all goroutines, we should have exactly one price entry
	pair := buildPairKey("0xA", "0xB")
	price, ok := sm.GetPrice("bsc", pair, "dex1")
	if !ok || price == nil {
		t.Error("expected price to exist after concurrent writes")
	}
}

func TestStateManager_ConcurrentPriceUpdates_MultipleKeys(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	var wg sync.WaitGroup
	numKeys := 50
	numWriters := 10

	for k := 0; k < numKeys; k++ {
		for w := 0; w < numWriters; w++ {
			wg.Add(1)
			go func(keyIdx, writerIdx int) {
				defer wg.Done()
				token0 := fmt.Sprintf("0xToken%d", keyIdx)
				token1 := fmt.Sprintf("0xTokenB%d", keyIdx)
				price := decimal.NewFromFloat(float64(writerIdx))
				sm.SetPriceDecimal("bsc", "dex1", token0, token1, price)
			}(k, w)
		}
	}

	wg.Wait()

	// All keys should exist
	count := sm.GetPriceCountTotal()
	if count != numKeys {
		t.Errorf("expected %d prices, got %d", numKeys, count)
	}
}

// Concurrent reserve updates

func TestStateManager_ConcurrentReserveUpdates(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	var wg sync.WaitGroup
	numGoroutines := 100

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r0 := big.NewInt(int64(idx * 1000))
			r1 := big.NewInt(int64(idx * 2000))
			sm.SetReservesByTokens("bsc", "pancakeswap", "0xPool",
				"0xToken0", "0xToken1", r0, r1, 18, 18)
		}(i)
	}

	// Concurrent reads
	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sm.GetReservesByTokens("bsc", "pancakeswap", "0xToken0", "0xToken1")
		}()
	}

	wg.Wait()

	reserves := sm.GetReservesByTokens("bsc", "pancakeswap", "0xToken0", "0xToken1")
	if reserves == nil {
		t.Error("expected reserves to exist after concurrent writes")
	}
}

// PriceState tests (sharded map)

func TestPriceState_SetAndGet(t *testing.T) {
	t.Parallel()
	ps := NewPriceState()

	price := &Price{
		Value:     decimal.NewFromFloat(1500.0),
		Timestamp: time.Now(),
		Source:    "test",
		DEX:       "uniswap",
	}
	ps.Set("eth", "WETH_USDT", "uniswap", price)

	got, ok := ps.Get("eth", "WETH_USDT", "uniswap")
	if !ok || got == nil {
		t.Fatal("expected price to be found")
	}
	if !got.Value.Equal(decimal.NewFromFloat(1500.0)) {
		t.Errorf("expected 1500.0, got %s", got.Value)
	}
}

func TestPriceState_GetNotFound(t *testing.T) {
	t.Parallel()
	ps := NewPriceState()

	_, ok := ps.Get("eth", "NONEXIST", "dex")
	if ok {
		t.Error("expected not found")
	}
}

func TestPriceState_Count(t *testing.T) {
	t.Parallel()
	ps := NewPriceState()

	if ps.Count() != 0 {
		t.Errorf("expected count=0, got %d", ps.Count())
	}

	ps.Set("bsc", "pair1", "dex1", &Price{Value: decimal.NewFromInt(1), Timestamp: time.Now()})
	ps.Set("bsc", "pair2", "dex1", &Price{Value: decimal.NewFromInt(2), Timestamp: time.Now()})

	if ps.Count() != 2 {
		t.Errorf("expected count=2, got %d", ps.Count())
	}

	// Update existing key should not increase count
	ps.Set("bsc", "pair1", "dex1", &Price{Value: decimal.NewFromInt(3), Timestamp: time.Now()})
	if ps.Count() != 2 {
		t.Errorf("expected count=2 after update, got %d", ps.Count())
	}
}

func TestPriceState_GetAllForPair(t *testing.T) {
	t.Parallel()
	ps := NewPriceState()

	ps.Set("bsc", "WETH_USDT", "dex1", &Price{Value: decimal.NewFromFloat(1500), Timestamp: time.Now()})
	ps.Set("bsc", "WETH_USDT", "dex2", &Price{Value: decimal.NewFromFloat(1501), Timestamp: time.Now()})
	ps.Set("bsc", "WETH_USDT", "dex3", &Price{Value: decimal.NewFromFloat(1502), Timestamp: time.Now()})
	ps.Set("bsc", "OTHER", "dex1", &Price{Value: decimal.NewFromFloat(99), Timestamp: time.Now()})

	result := ps.GetAllForPair("bsc", "WETH_USDT")
	if len(result) != 3 {
		t.Errorf("expected 3 dexes, got %d", len(result))
	}
}

func TestPriceState_GetSpread(t *testing.T) {
	t.Parallel()
	ps := NewPriceState()

	ps.Set("bsc", "pair", "dex1", &Price{Value: decimal.NewFromFloat(100), Timestamp: time.Now()})
	ps.Set("bsc", "pair", "dex2", &Price{Value: decimal.NewFromFloat(105), Timestamp: time.Now()})

	spread, err := ps.GetSpread("bsc", "pair", "dex1", "dex2")
	if err != nil {
		t.Fatal(err)
	}
	// Spread = (105-100)/100 * 100 = 5%
	expected := decimal.NewFromFloat(5.0)
	if !spread.Equal(expected) {
		t.Errorf("expected spread=%s, got %s", expected, spread)
	}
}

func TestPriceState_GetSpread_MissingDex(t *testing.T) {
	t.Parallel()
	ps := NewPriceState()

	ps.Set("bsc", "pair", "dex1", &Price{Value: decimal.NewFromFloat(100), Timestamp: time.Now()})

	spread, err := ps.GetSpread("bsc", "pair", "dex1", "dex_missing")
	if err != nil {
		t.Fatal(err)
	}
	if !spread.IsZero() {
		t.Errorf("expected zero spread for missing dex, got %s", spread)
	}
}

func TestPriceState_GetBestPrices(t *testing.T) {
	t.Parallel()
	ps := NewPriceState()

	ps.Set("bsc", "pair", "dex1", &Price{Value: decimal.NewFromFloat(100), Timestamp: time.Now()})
	ps.Set("bsc", "pair", "dex2", &Price{Value: decimal.NewFromFloat(105), Timestamp: time.Now()})
	ps.Set("bsc", "pair", "dex3", &Price{Value: decimal.NewFromFloat(98), Timestamp: time.Now()})

	buyDex, buyPrice, sellDex, sellPrice := ps.GetBestPrices("bsc", "pair")

	if buyDex != "dex3" {
		t.Errorf("expected best buy dex=dex3, got %s", buyDex)
	}
	if !buyPrice.Value.Equal(decimal.NewFromFloat(98)) {
		t.Errorf("expected best buy price=98, got %s", buyPrice.Value)
	}
	if sellDex != "dex2" {
		t.Errorf("expected best sell dex=dex2, got %s", sellDex)
	}
	if !sellPrice.Value.Equal(decimal.NewFromFloat(105)) {
		t.Errorf("expected best sell price=105, got %s", sellPrice.Value)
	}
}

func TestPriceState_GetAllChains(t *testing.T) {
	t.Parallel()
	ps := NewPriceState()

	ps.Set("bsc", "pair1", "dex1", &Price{Value: decimal.NewFromInt(1), Timestamp: time.Now()})
	ps.Set("sonic", "pair1", "dex1", &Price{Value: decimal.NewFromInt(2), Timestamp: time.Now()})
	ps.Set("avalanche", "pair1", "dex1", &Price{Value: decimal.NewFromInt(3), Timestamp: time.Now()})

	chains := ps.GetAllChains()
	chainSet := make(map[string]bool)
	for _, c := range chains {
		chainSet[c] = true
	}
	if !chainSet["bsc"] || !chainSet["sonic"] || !chainSet["avalanche"] {
		t.Errorf("expected all 3 chains, got %v", chains)
	}
}

func TestPriceState_GetAllPairs(t *testing.T) {
	t.Parallel()
	ps := NewPriceState()

	ps.Set("bsc", "pair1", "dex1", &Price{Value: decimal.NewFromInt(1), Timestamp: time.Now()})
	ps.Set("bsc", "pair2", "dex1", &Price{Value: decimal.NewFromInt(2), Timestamp: time.Now()})
	ps.Set("bsc", "pair1", "dex2", &Price{Value: decimal.NewFromInt(3), Timestamp: time.Now()})

	pairs := ps.GetAllPairs("bsc")
	pairSet := make(map[string]bool)
	for _, p := range pairs {
		pairSet[p] = true
	}
	if len(pairSet) != 2 {
		t.Errorf("expected 2 unique pairs, got %d", len(pairSet))
	}
	if !pairSet["pair1"] || !pairSet["pair2"] {
		t.Errorf("expected pair1 and pair2, got %v", pairs)
	}
}

func TestPriceState_CleanOld(t *testing.T) {
	t.Parallel()
	ps := NewPriceState()

	// Fresh price
	ps.Set("bsc", "pair1", "dex1", &Price{
		Value:     decimal.NewFromInt(100),
		Timestamp: time.Now(),
	})
	// Old price
	ps.Set("bsc", "pair2", "dex1", &Price{
		Value:     decimal.NewFromInt(200),
		Timestamp: time.Now().Add(-5 * time.Minute),
	})

	removed := ps.CleanOld(1 * time.Minute)
	if removed != 1 {
		t.Errorf("expected 1 removed, got %d", removed)
	}
	if ps.Count() != 1 {
		t.Errorf("expected count=1 after cleanup, got %d", ps.Count())
	}

	// Fresh price should still be there
	_, ok := ps.Get("bsc", "pair1", "dex1")
	if !ok {
		t.Error("expected fresh price to remain")
	}

	// Old price should be gone
	_, ok = ps.Get("bsc", "pair2", "dex1")
	if ok {
		t.Error("expected old price to be cleaned")
	}
}

// ReservesState tests

func TestReservesState_SetAndGet(t *testing.T) {
	t.Parallel()
	rs := NewReservesState()

	reserves := &common.Reserves{
		Reserve0:    big.NewInt(1e18),
		Reserve1:    big.NewInt(2e18),
		PoolAddress: "0xPool",
		Timestamp:   time.Now(),
	}
	rs.Set("bsc", "pool1", reserves)

	got, ok := rs.Get("bsc", "pool1")
	if !ok || got == nil {
		t.Fatal("expected reserves to be found")
	}
	if got.Reserve0.Cmp(big.NewInt(1e18)) != 0 {
		t.Errorf("expected reserve0=1e18, got %s", got.Reserve0)
	}
}

func TestReservesState_Count(t *testing.T) {
	t.Parallel()
	rs := NewReservesState()

	if rs.Count() != 0 {
		t.Errorf("expected count=0, got %d", rs.Count())
	}

	rs.Set("bsc", "pool1", &common.Reserves{Reserve0: big.NewInt(1), Reserve1: big.NewInt(1), Timestamp: time.Now()})
	rs.Set("bsc", "pool2", &common.Reserves{Reserve0: big.NewInt(2), Reserve1: big.NewInt(2), Timestamp: time.Now()})

	if rs.Count() != 2 {
		t.Errorf("expected count=2, got %d", rs.Count())
	}

	// Update existing should not increase count
	rs.Set("bsc", "pool1", &common.Reserves{Reserve0: big.NewInt(3), Reserve1: big.NewInt(3), Timestamp: time.Now()})
	if rs.Count() != 2 {
		t.Errorf("expected count=2 after update, got %d", rs.Count())
	}
}

func TestReservesState_Delete(t *testing.T) {
	t.Parallel()
	rs := NewReservesState()

	rs.Set("bsc", "pool1", &common.Reserves{Reserve0: big.NewInt(1), Reserve1: big.NewInt(1), Timestamp: time.Now()})
	if rs.Count() != 1 {
		t.Fatalf("expected count=1, got %d", rs.Count())
	}

	rs.Delete("bsc", "pool1")
	if rs.Count() != 0 {
		t.Errorf("expected count=0 after delete, got %d", rs.Count())
	}

	_, ok := rs.Get("bsc", "pool1")
	if ok {
		t.Error("expected reserves to be deleted")
	}

	// Double delete should not panic or go negative
	rs.Delete("bsc", "pool1")
	if rs.Count() != 0 {
		t.Errorf("expected count=0 after double delete, got %d", rs.Count())
	}
}

func TestReservesState_GetAll(t *testing.T) {
	t.Parallel()
	rs := NewReservesState()

	rs.Set("bsc", "pool1", &common.Reserves{Reserve0: big.NewInt(1), Reserve1: big.NewInt(1), Timestamp: time.Now()})
	rs.Set("bsc", "pool2", &common.Reserves{Reserve0: big.NewInt(2), Reserve1: big.NewInt(2), Timestamp: time.Now()})
	rs.Set("sonic", "pool3", &common.Reserves{Reserve0: big.NewInt(3), Reserve1: big.NewInt(3), Timestamp: time.Now()})

	bscAll := rs.GetAll("bsc")
	if len(bscAll) != 2 {
		t.Errorf("expected 2 bsc reserves, got %d", len(bscAll))
	}

	sonicAll := rs.GetAll("sonic")
	if len(sonicAll) != 1 {
		t.Errorf("expected 1 sonic reserve, got %d", len(sonicAll))
	}
}

func TestReservesState_CleanOld(t *testing.T) {
	t.Parallel()
	rs := NewReservesState()

	rs.Set("bsc", "pool1", &common.Reserves{
		Reserve0: big.NewInt(1), Reserve1: big.NewInt(1),
		Timestamp: time.Now(),
	})
	rs.Set("bsc", "pool2", &common.Reserves{
		Reserve0: big.NewInt(2), Reserve1: big.NewInt(2),
		Timestamp: time.Now().Add(-5 * time.Minute),
	})

	removed := rs.CleanOld(1 * time.Minute)
	if removed != 1 {
		t.Errorf("expected 1 removed, got %d", removed)
	}
	if rs.Count() != 1 {
		t.Errorf("expected count=1, got %d", rs.Count())
	}
}

func TestReservesState_GetAllChains(t *testing.T) {
	t.Parallel()
	rs := NewReservesState()

	rs.Set("bsc", "pool1", &common.Reserves{Reserve0: big.NewInt(1), Reserve1: big.NewInt(1), Timestamp: time.Now()})
	rs.Set("sonic", "pool2", &common.Reserves{Reserve0: big.NewInt(2), Reserve1: big.NewInt(2), Timestamp: time.Now()})

	chains := rs.GetAllChains()
	if len(chains) != 2 {
		t.Errorf("expected 2 chains, got %d", len(chains))
	}
}

func TestReservesState_GetAllPools(t *testing.T) {
	t.Parallel()
	rs := NewReservesState()

	rs.Set("bsc", "pool1", &common.Reserves{Reserve0: big.NewInt(1), Reserve1: big.NewInt(1), Timestamp: time.Now()})
	rs.Set("bsc", "pool2", &common.Reserves{Reserve0: big.NewInt(2), Reserve1: big.NewInt(2), Timestamp: time.Now()})

	pools := rs.GetAllPools("bsc")
	if len(pools) != 2 {
		t.Errorf("expected 2 pools, got %d", len(pools))
	}
}

// BalancesState tests

func TestBalancesState_SetAndGet(t *testing.T) {
	t.Parallel()
	bs := NewBalancesState()

	balance := &common.Balance{
		Token:   "0xWETH",
		Amount:  big.NewInt(1e18),
		Balance: big.NewInt(1e18),
	}
	bs.Set("bsc", "0xWETH", balance)

	got, ok := bs.Get("bsc", "0xWETH")
	if !ok || got == nil {
		t.Fatal("expected balance to be found")
	}
	if got.Token != "0xWETH" {
		t.Errorf("expected token 0xWETH, got %s", got.Token)
	}
}

func TestBalancesState_GetNotFound(t *testing.T) {
	t.Parallel()
	bs := NewBalancesState()

	_, ok := bs.Get("bsc", "0xNone")
	if ok {
		t.Error("expected not found")
	}
}

func TestBalancesState_Count(t *testing.T) {
	t.Parallel()
	bs := NewBalancesState()

	bs.Set("bsc", "0xA", &common.Balance{Token: "0xA", Amount: big.NewInt(1)})
	bs.Set("bsc", "0xB", &common.Balance{Token: "0xB", Amount: big.NewInt(2)})
	bs.Set("sonic", "0xC", &common.Balance{Token: "0xC", Amount: big.NewInt(3)})

	if bs.Count() != 3 {
		t.Errorf("expected count=3, got %d", bs.Count())
	}
}

func TestBalancesState_Delete(t *testing.T) {
	t.Parallel()
	bs := NewBalancesState()

	bs.Set("bsc", "0xA", &common.Balance{Token: "0xA", Amount: big.NewInt(1)})
	bs.Delete("bsc", "0xA")

	_, ok := bs.Get("bsc", "0xA")
	if ok {
		t.Error("expected balance to be deleted")
	}
	if bs.Count() != 0 {
		t.Errorf("expected count=0, got %d", bs.Count())
	}
}

func TestBalancesState_GetAll(t *testing.T) {
	t.Parallel()
	bs := NewBalancesState()

	bs.Set("bsc", "0xA", &common.Balance{Token: "0xA", Amount: big.NewInt(1)})
	bs.Set("bsc", "0xB", &common.Balance{Token: "0xB", Amount: big.NewInt(2)})

	all := bs.GetAll("bsc")
	if len(all) != 2 {
		t.Errorf("expected 2 balances, got %d", len(all))
	}
}

func TestBalancesState_GetAllChains(t *testing.T) {
	t.Parallel()
	bs := NewBalancesState()

	bs.Set("bsc", "0xA", &common.Balance{Token: "0xA", Amount: big.NewInt(1)})
	bs.Set("sonic", "0xB", &common.Balance{Token: "0xB", Amount: big.NewInt(2)})

	chains := bs.GetAllChains()
	if len(chains) != 2 {
		t.Errorf("expected 2 chains, got %d", len(chains))
	}
}

// GasState tests

func TestGasState_SetAndGet(t *testing.T) {
	t.Parallel()
	gs := NewGasState()

	gasPrice := &common.GasPrice{
		Low:     big.NewInt(1e9),
		Average: big.NewInt(3e9),
		High:    big.NewInt(5e9),
	}
	gs.Set("bsc", gasPrice)

	got, ok := gs.Get("bsc")
	if !ok || got == nil {
		t.Fatal("expected gas price to be found")
	}
	if got.Average.Cmp(big.NewInt(3e9)) != 0 {
		t.Errorf("expected average=3e9, got %s", got.Average)
	}
}

func TestGasState_GetNotFound(t *testing.T) {
	t.Parallel()
	gs := NewGasState()

	_, ok := gs.Get("nonexist")
	if ok {
		t.Error("expected not found")
	}
}

func TestGasState_Count(t *testing.T) {
	t.Parallel()
	gs := NewGasState()

	gs.Set("bsc", &common.GasPrice{Low: big.NewInt(1)})
	gs.Set("sonic", &common.GasPrice{Low: big.NewInt(2)})

	if gs.Count() != 2 {
		t.Errorf("expected count=2, got %d", gs.Count())
	}
}

// buildPairKey tests

func TestBuildPairKey_EVM_Lowercase(t *testing.T) {
	t.Parallel()
	key := buildPairKey("0xAAAA", "0xBBBB")
	expected := buildPairKey("0xaaaa", "0xbbbb")
	if key != expected {
		t.Errorf("expected EVM pair key to be case-insensitive, got %s vs %s", key, expected)
	}
}

func TestBuildPairKey_Ordering(t *testing.T) {
	t.Parallel()
	key1 := buildPairKey("0xAAA", "0xBBB")
	key2 := buildPairKey("0xBBB", "0xAAA")
	if key1 != key2 {
		t.Errorf("expected same key regardless of token order: %s vs %s", key1, key2)
	}
}

func TestBuildPairKey_NonEVM_PreservesCase(t *testing.T) {
	t.Parallel()
	// TON addresses are case-sensitive
	key := buildPairKey("EQAbc123", "EQxyz789")
	if key != "EQAbc123_EQxyz789" && key != "EQxyz789_EQAbc123" {
		t.Errorf("expected non-EVM addresses to preserve case, got %s", key)
	}
}

// buildPoolKey tests

func TestBuildPoolKey_EVM(t *testing.T) {
	t.Parallel()
	key := buildPoolKey("PancakeSwap", "0xAAAA", "0xBBBB")
	// DEX is lowercased, tokens lowercased, ordered alphabetically
	if key != buildPoolKey("pancakeswap", "0xaaaa", "0xbbbb") {
		t.Error("expected pool key to be case-insensitive for EVM")
	}
}

func TestBuildPoolKey_Ordering(t *testing.T) {
	t.Parallel()
	key1 := buildPoolKey("dex", "0xBBB", "0xAAA")
	key2 := buildPoolKey("dex", "0xAAA", "0xBBB")
	if key1 != key2 {
		t.Errorf("expected same key regardless of token order: %s vs %s", key1, key2)
	}
}

// Token decimals cache

func TestStateManager_TokenDecimals(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	sm.SetTokenDecimals("bsc", "0xUSDC", 6)

	dec, ok := sm.GetTokenDecimals("bsc", "0xUSDC")
	if !ok {
		t.Fatal("expected token decimals to be found")
	}
	if dec != 6 {
		t.Errorf("expected 6, got %d", dec)
	}
}

func TestStateManager_TokenDecimals_NotFound(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	_, ok := sm.GetTokenDecimals("bsc", "0xNone")
	if ok {
		t.Error("expected not found")
	}
}

func TestStateManager_TokenDecimals_ZeroIgnored(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	// Setting 0 decimals should be a no-op
	sm.SetTokenDecimals("bsc", "0xToken", 0)

	_, ok := sm.GetTokenDecimals("bsc", "0xToken")
	if ok {
		t.Error("expected 0-decimal token to not be stored")
	}
}

// Native token prices

func TestStateManager_NativeTokenPrice(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	price := decimal.NewFromFloat(600.50)
	sm.SetNativeTokenPrice("bsc", price)

	got, ok := sm.GetNativeTokenPrice("bsc")
	if !ok {
		t.Fatal("expected native token price to be found")
	}
	if !got.Equal(price) {
		t.Errorf("expected %s, got %s", price, got)
	}
}

func TestStateManager_NativeTokenPrice_NotFound(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	_, ok := sm.GetNativeTokenPrice("nonexist")
	if ok {
		t.Error("expected not found")
	}
}

// Chain connection state

func TestStateManager_ChainConnection(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	if sm.IsChainConnected("bsc") {
		t.Error("expected bsc not connected initially")
	}

	sm.SetChainConnected("bsc", true)
	if !sm.IsChainConnected("bsc") {
		t.Error("expected bsc connected")
	}

	sm.SetChainConnected("bsc", false)
	if sm.IsChainConnected("bsc") {
		t.Error("expected bsc disconnected")
	}
}

func TestStateManager_ResetConnections(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	sm.SetChainConnected("bsc", true)
	sm.SetChainConnected("sonic", true)

	sm.ResetConnections()

	if sm.IsChainConnected("bsc") {
		t.Error("expected bsc disconnected after reset")
	}
	if sm.IsChainConnected("sonic") {
		t.Error("expected sonic disconnected after reset")
	}
}

// Block tracking

func TestStateManager_BlockTracking(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	if sm.GetLastBlock("bsc") != 0 {
		t.Error("expected 0 for unknown chain")
	}

	sm.SetLastBlock("bsc", 12345678)
	if sm.GetLastBlock("bsc") != 12345678 {
		t.Errorf("expected 12345678, got %d", sm.GetLastBlock("bsc"))
	}
}

// Wallet addresses

func TestStateManager_WalletAddresses(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	sm.SetWalletAddress("bsc", "0xMyWallet")
	if sm.GetWalletAddress("bsc") != "0xMyWallet" {
		t.Errorf("expected 0xMyWallet, got %s", sm.GetWalletAddress("bsc"))
	}
}

func TestStateManager_GetAllWalletAddresses(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	sm.SetWalletAddress("bsc", "0xBSC")
	sm.SetWalletAddress("sonic", "0xSonic")
	sm.SetWalletAddress("empty", "")

	all := sm.GetAllWalletAddresses()
	if len(all) != 2 {
		t.Errorf("expected 2 wallets (empty filtered), got %d", len(all))
	}
}

// Emergency mode

func TestStateManager_EmergencyMode(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	if sm.IsEmergencyMode() {
		t.Error("expected emergency mode off initially")
	}

	sm.SetEmergencyMode(true)
	if !sm.IsEmergencyMode() {
		t.Error("expected emergency mode on")
	}

	sm.SetEmergencyMode(false)
	if sm.IsEmergencyMode() {
		t.Error("expected emergency mode off")
	}
}

// Trade time tracking

func TestStateManager_LastTradeTime(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	if !sm.GetLastTradeTime().IsZero() {
		t.Error("expected zero trade time initially")
	}

	now := time.Now()
	sm.SetLastTradeTime(now)
	if !sm.GetLastTradeTime().Equal(now) {
		t.Error("expected trade time to match")
	}
}

// Subscribe / Unsubscribe

func TestStateManager_Subscribe(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	ch := sm.Subscribe()
	if ch == nil {
		t.Fatal("expected non-nil channel")
	}

	stats := sm.GetStats()
	if stats.Subscribers != 1 {
		t.Errorf("expected 1 subscriber, got %d", stats.Subscribers)
	}
}

func TestStateManager_Unsubscribe(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	ch := sm.Subscribe()
	sm.Unsubscribe(ch)

	stats := sm.GetStats()
	if stats.Subscribers != 0 {
		t.Errorf("expected 0 subscribers after unsubscribe, got %d", stats.Subscribers)
	}
}

// GetStats

func TestStateManager_GetStats(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	sm.SetPrice("bsc", "dex1", "0xA", "0xB", 100.0)

	stats := sm.GetStats()
	if stats.PriceCount != 1 {
		t.Errorf("expected PriceCount=1, got %d", stats.PriceCount)
	}
}

// Pool address index

func TestStateManager_GetPoolAddress(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	sm.SetReservesByTokens("bsc", "pancakeswap", "0xPoolContract", "0xA", "0xB",
		big.NewInt(1000), big.NewInt(2000), 18, 18)

	addr := sm.GetPoolAddress("bsc", "pancakeswap", "0xA", "0xB")
	if addr != "0xPoolContract" {
		t.Errorf("expected 0xPoolContract, got %s", addr)
	}
}

func TestStateManager_GetPoolsForToken(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	sm.SetReservesByTokens("bsc", "pancake", "0xPool1", "0xWETH", "0xUSDT",
		big.NewInt(1000), big.NewInt(2000), 18, 6)
	sm.SetReservesByTokens("bsc", "sushi", "0xPool2", "0xWETH", "0xDAI",
		big.NewInt(3000), big.NewInt(4000), 18, 18)
	sm.SetReservesByTokens("bsc", "pancake", "0xPool3", "0xBTC", "0xUSDT",
		big.NewInt(5000), big.NewInt(6000), 8, 6)

	pools := sm.GetPoolsForToken("bsc", "0xWETH")
	if len(pools) != 2 {
		t.Errorf("expected 2 pools containing WETH, got %d: %v", len(pools), pools)
	}
}

// Balance refresh channel

func TestStateManager_BalanceRefreshChannel(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	ch := make(chan struct{}, 1)
	sm.RegisterBalanceRefreshChannel("bsc", ch)

	readCh := sm.GetBalanceRefreshChannel("bsc")
	if readCh == nil {
		t.Fatal("expected non-nil refresh channel")
	}

	sm.RequestBalanceRefresh("bsc")

	select {
	case <-readCh:
		// ok
	case <-time.After(100 * time.Millisecond):
		t.Error("expected refresh signal")
	}
}

// isEVMAddress helper

func TestIsEVMAddress(t *testing.T) {
	t.Parallel()

	tests := []struct {
		addr     string
		expected bool
	}{
		{"0xAAAA", true},
		{"0XBBBB", true},
		{"EQAbc123", false},
		{"", false},
		{"abc123", false},
	}

	for _, tt := range tests {
		got := isEVMAddress(tt.addr)
		if got != tt.expected {
			t.Errorf("isEVMAddress(%s) = %v, expected %v", tt.addr, got, tt.expected)
		}
	}
}

// getRedisKey helper

func TestGetRedisKey(t *testing.T) {
	t.Parallel()

	key := getRedisKey(UpdateTypePrice, "bsc", "pair_dex")
	expected := "neuroarb:price:bsc:pair_dex"
	if key != expected {
		t.Errorf("expected %s, got %s", expected, key)
	}
}

// toBigInt helper

func TestToBigInt(t *testing.T) {
	t.Parallel()

	t.Run("big.Int", func(t *testing.T) {
		t.Parallel()
		input := big.NewInt(42)
		result := toBigInt(input)
		if result.Cmp(big.NewInt(42)) != 0 {
			t.Errorf("expected 42, got %s", result)
		}
	})

	t.Run("int64", func(t *testing.T) {
		t.Parallel()
		result := toBigInt(int64(100))
		if result.Cmp(big.NewInt(100)) != 0 {
			t.Errorf("expected 100, got %s", result)
		}
	})

	t.Run("uint64", func(t *testing.T) {
		t.Parallel()
		result := toBigInt(uint64(200))
		if result.Cmp(big.NewInt(200)) != 0 {
			t.Errorf("expected 200, got %s", result)
		}
	})

	t.Run("int", func(t *testing.T) {
		t.Parallel()
		result := toBigInt(int(50))
		if result.Cmp(big.NewInt(50)) != 0 {
			t.Errorf("expected 50, got %s", result)
		}
	})

	t.Run("string", func(t *testing.T) {
		t.Parallel()
		result := toBigInt("12345")
		if result.Cmp(big.NewInt(12345)) != 0 {
			t.Errorf("expected 12345, got %s", result)
		}
	})

	t.Run("unknown_type_returns_zero", func(t *testing.T) {
		t.Parallel()
		result := toBigInt(3.14) // float64 is not handled
		if result.Cmp(big.NewInt(0)) != 0 {
			t.Errorf("expected 0 for unknown type, got %s", result)
		}
	})
}

// Concurrent state operations (race condition coverage)

func TestStateManager_ConcurrentAllOperations(t *testing.T) {
	t.Parallel()
	sm := NewStateManager(nil)
	defer sm.Close()

	var wg sync.WaitGroup

	// Concurrent price writes
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sm.SetPriceDecimal("bsc", "dex1",
				fmt.Sprintf("0xToken%d", idx), "0xUSDT",
				decimal.NewFromFloat(float64(idx)))
		}(i)
	}

	// Concurrent reserve writes
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sm.SetReservesByTokens("bsc", "pancake", fmt.Sprintf("0xPool%d", idx),
				fmt.Sprintf("0xT%d", idx), "0xUSDT",
				big.NewInt(int64(idx*1000)), big.NewInt(int64(idx*2000)), 18, 6)
		}(i)
	}

	// Concurrent balance writes
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sm.UpdateBalance("bsc", fmt.Sprintf("0xT%d", idx), &common.Balance{
				Token:  fmt.Sprintf("0xT%d", idx),
				Amount: big.NewInt(int64(idx)),
			})
		}(i)
	}

	// Concurrent reads
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = sm.GetAllPricesForChain("bsc")
			_ = sm.GetStats()
			sm.GetPriceFloat("bsc", "dex1", "0xToken0", "0xUSDT")
		}()
	}

	// Concurrent chain state updates
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sm.SetChainConnected("bsc", idx%2 == 0)
			_ = sm.IsChainConnected("bsc")
			sm.SetLastBlock("bsc", uint64(idx))
			_ = sm.GetLastBlock("bsc")
		}(i)
	}

	wg.Wait()
}

// Benchmarks

func BenchmarkPriceState_Set(b *testing.B) {
	ps := NewPriceState()
	price := &Price{
		Value:     decimal.NewFromFloat(1500.0),
		Timestamp: time.Now(),
		Source:    "bench",
		DEX:       "dex",
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ps.Set("bsc", fmt.Sprintf("pair%d", i%1000), "dex1", price)
	}
}

func BenchmarkPriceState_Get(b *testing.B) {
	ps := NewPriceState()
	// Pre-populate
	for i := 0; i < 1000; i++ {
		ps.Set("bsc", fmt.Sprintf("pair%d", i), "dex1", &Price{
			Value:     decimal.NewFromInt(int64(i)),
			Timestamp: time.Now(),
		})
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ps.Get("bsc", fmt.Sprintf("pair%d", i%1000), "dex1")
	}
}

func BenchmarkStateManager_SetPriceDecimal(b *testing.B) {
	sm := NewStateManager(nil)
	defer sm.Close()

	price := decimal.NewFromFloat(1500.0)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sm.SetPriceDecimal("bsc", "dex1", "0xA", "0xB", price)
	}
}

func BenchmarkStateManager_GetPriceDecimal(b *testing.B) {
	sm := NewStateManager(nil)
	defer sm.Close()

	sm.SetPriceDecimal("bsc", "dex1", "0xA", "0xB", decimal.NewFromFloat(1500.0))

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sm.GetPriceDecimal("bsc", "dex1", "0xA", "0xB")
	}
}

func BenchmarkPriceState_Set_Parallel(b *testing.B) {
	ps := NewPriceState()
	price := &Price{
		Value:     decimal.NewFromFloat(1500.0),
		Timestamp: time.Now(),
		Source:    "bench",
		DEX:       "dex",
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			ps.Set("bsc", fmt.Sprintf("pair%d", i%1000), "dex1", price)
			i++
		}
	})
}

func BenchmarkPriceState_Get_Parallel(b *testing.B) {
	ps := NewPriceState()
	for i := 0; i < 1000; i++ {
		ps.Set("bsc", fmt.Sprintf("pair%d", i), "dex1", &Price{
			Value:     decimal.NewFromInt(int64(i)),
			Timestamp: time.Now(),
		})
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			ps.Get("bsc", fmt.Sprintf("pair%d", i%1000), "dex1")
			i++
		}
	})
}

func BenchmarkReservesState_Set(b *testing.B) {
	rs := NewReservesState()
	reserves := &common.Reserves{
		Reserve0:  big.NewInt(1e18),
		Reserve1:  big.NewInt(2e18),
		Timestamp: time.Now(),
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rs.Set("bsc", fmt.Sprintf("pool%d", i%1000), reserves)
	}
}

func BenchmarkReservesState_Get(b *testing.B) {
	rs := NewReservesState()
	for i := 0; i < 1000; i++ {
		rs.Set("bsc", fmt.Sprintf("pool%d", i), &common.Reserves{
			Reserve0: big.NewInt(int64(i)), Reserve1: big.NewInt(int64(i)),
			Timestamp: time.Now(),
		})
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rs.Get("bsc", fmt.Sprintf("pool%d", i%1000))
	}
}
