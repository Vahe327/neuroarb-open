package executor

import (
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

//  TEST HELPER: create a minimal SonicOnchainExecutor without RPC

func newTestSonicExecutor() *SonicOnchainExecutor {
	s := &SonicOnchainExecutor{
		contractAddr: common.HexToAddress("0x5555555555555555555555555555555555555555"),
		beetsVault:   common.HexToAddress("0xBA12222222228d8Ba445958a75a0704d566BF2C8"),
		aavePool:     common.HexToAddress("0x5362dBb1e601abF3a4c14c22ffEdA64042E5eAA3"),

		pools:    make([]OnchainPoolInfo, 0),
		reserves: make([]OnchainReserveData, 0),

		eventCache:      make(map[uint64]*CachedReserve, 64),
		poolAddrToIndex: make(map[common.Address]uint64),

		persistentReserves: make(map[uint64]OnchainReserveData, 64),
		badScanIndices:     make(map[uint64]bool),

		failedRoutes:           make(map[string]*failedRouteEntry, 64),
		sessionBlacklistRoutes: make(map[string]string, 64),
		phantomTracker:         make(map[string]*phantomRouteEntry, 64),
		scanBlacklist:          make(map[common.Address]uint64, 64),

		blacklistedTokens:     make(map[common.Address]time.Time, 64),
		tokenFailures:         make(map[common.Address]int, 64),
		permanentBlacklist:    make(map[common.Address]permBlacklistEntry, 64),
		gasFailCount:          make(map[common.Address]int, 64),
		insufProfitTokenCount: make(map[common.Address]int, 64),

		deadPoolConsecutive: make(map[uint64]uint32, 64),
		deadPoolSkipUntil:   make(map[uint64]uint64, 64),
		poolExecFails:       make(map[uint64]*poolFailState, 64),
		flashSourceCache:    make(map[common.Address]flashSourceCacheEntry, 16),

		prevReserves:      make(map[uint64]*OnchainReserveData, 64),
		dexScreenerPrices: make(map[common.Address]decimal.Decimal, 64),

		hourlyRoutes:      make(map[string]struct{}, 64),
		hourlyReset:       time.Now().Add(time.Hour),
		totalProfit:       new(big.Int),
		onchainEvalCh:     make(chan OnchainEvalEvent, 100),
		minProfitAfterGas: decimal.RequireFromString("0.0001"),
		maxFlashAmountUSD: decimal.NewFromInt(500000),
		maxGasPrice:       big.NewInt(200_000_000_000),
		maxHops:           3,
	}
	return s
}

//  RACE CONDITION TESTS — concurrent map accesses with -race detector

func TestSonicOnchain_RaceEventCache(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		idx := uint64(i)
		go func() {
			defer wg.Done()
			s.eventCacheMu.Lock()
			s.eventCache[idx] = &CachedReserve{
				Data:        OnchainReserveData{PoolIndex: idx, Success: true, Reserve0: big.NewInt(1000), Reserve1: big.NewInt(2000)},
				BlockNumber: 100,
				UpdatedAt:   time.Now(),
			}
			s.eventCacheMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.eventCacheMu.RLock()
			_ = s.eventCache[idx]
			s.eventCacheMu.RUnlock()
		}()
	}
	wg.Wait()

	s.eventCacheMu.RLock()
	if len(s.eventCache) != n {
		t.Errorf("expected %d entries, got %d", n, len(s.eventCache))
	}
	s.eventCacheMu.RUnlock()
}

func TestSonicOnchain_RacePoolAddrToIndex(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		idx := uint64(i)
		go func() {
			defer wg.Done()
			s.poolAddrIndexMu.Lock()
			s.poolAddrToIndex[addr] = idx
			s.poolAddrIndexMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.poolAddrIndexMu.RLock()
			_ = s.poolAddrToIndex[addr]
			s.poolAddrIndexMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_RacePersistentReserves(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		idx := uint64(i)
		go func() {
			defer wg.Done()
			s.persistentReservesMu.Lock()
			s.persistentReserves[idx] = OnchainReserveData{
				PoolIndex: idx, Success: true,
				Reserve0: big.NewInt(1000), Reserve1: big.NewInt(2000),
			}
			s.persistentReservesMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.persistentReservesMu.RLock()
			_ = s.persistentReserves[idx]
			s.persistentReservesMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_RaceBadScanIndices(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		idx := uint64(i)
		go func() {
			defer wg.Done()
			s.badScanIndicesMu.Lock()
			s.badScanIndices[idx] = true
			s.badScanIndicesMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.badScanIndicesMu.RLock()
			_ = s.badScanIndices[idx]
			s.badScanIndicesMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_RacePrevReserves(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		idx := uint64(i)
		go func() {
			defer wg.Done()
			s.prevReservesMu.Lock()
			s.prevReserves[idx] = &OnchainReserveData{
				PoolIndex: idx, Success: true,
				Reserve0: big.NewInt(500), Reserve1: big.NewInt(600),
			}
			s.prevReservesMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.prevReservesMu.RLock()
			_ = s.prevReserves[idx]
			s.prevReservesMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_RaceDexScreenerPrices(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		go func() {
			defer wg.Done()
			s.dexScreenerPricesMu.Lock()
			s.dexScreenerPrices[addr] = decimal.NewFromFloat(1.5)
			s.dexScreenerPricesMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.dexScreenerPricesMu.RLock()
			_ = s.dexScreenerPrices[addr]
			s.dexScreenerPricesMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_RaceFailedRoutes(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("route_%d", i)
		go func() {
			defer wg.Done()
			s.failedRoutesMu.Lock()
			s.failedRoutes[key] = &failedRouteEntry{Block: 100, Count: 1, Reason: "no_profit"}
			s.failedRoutesMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.failedRoutesMu.RLock()
			_ = s.failedRoutes[key]
			s.failedRoutesMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_RaceSessionBlacklistRoutes(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("route_%d", i)
		go func() {
			defer wg.Done()
			s.sessionBlacklistRoutesMu.Lock()
			s.sessionBlacklistRoutes[key] = "phantom"
			s.sessionBlacklistRoutesMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.sessionBlacklistRoutesMu.RLock()
			_ = s.sessionBlacklistRoutes[key]
			s.sessionBlacklistRoutesMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_RacePhantomTracker(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("route_%d", i)
		go func() {
			defer wg.Done()
			s.phantomTrackerMu.Lock()
			s.phantomTracker[key] = &phantomRouteEntry{
				ProfitBucket: "10.00",
				FirstBlock:   100,
				LastBlock:    120,
				Count:        20,
			}
			s.phantomTrackerMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.phantomTrackerMu.Lock()
			_ = s.phantomTracker[key]
			s.phantomTrackerMu.Unlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_RaceScanBlacklist(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		go func() {
			defer wg.Done()
			s.scanBlacklistMu.Lock()
			s.scanBlacklist[addr] = 500
			s.scanBlacklistMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.scanBlacklistMu.RLock()
			_ = s.scanBlacklist[addr]
			s.scanBlacklistMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_RaceBlacklistedTokens(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		go func() {
			defer wg.Done()
			s.blacklistedTokensMu.Lock()
			s.blacklistedTokens[addr] = time.Now().Add(time.Hour)
			s.blacklistedTokensMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.blacklistedTokensMu.RLock()
			_ = s.blacklistedTokens[addr]
			s.blacklistedTokensMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_RaceTokenFailures(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		go func() {
			defer wg.Done()
			s.tokenFailuresMu.Lock()
			s.tokenFailures[addr]++
			s.tokenFailuresMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.tokenFailuresMu.RLock()
			_ = s.tokenFailures[addr]
			s.tokenFailuresMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_RacePermanentBlacklist(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		go func() {
			defer wg.Done()
			s.permanentBlacklistMu.Lock()
			s.permanentBlacklist[addr] = permBlacklistEntry{
				Reason:  "test",
				AddedAt: time.Now(),
			}
			s.permanentBlacklistMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.permanentBlacklistMu.RLock()
			_ = s.permanentBlacklist[addr]
			s.permanentBlacklistMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_RaceGasFailCount(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		go func() {
			defer wg.Done()
			s.gasFailCountMu.Lock()
			s.gasFailCount[addr]++
			s.gasFailCountMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.gasFailCountMu.Lock()
			_ = s.gasFailCount[addr]
			s.gasFailCountMu.Unlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_RaceInsufProfitTokenCount(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		go func() {
			defer wg.Done()
			s.insufProfitTokenCountMu.Lock()
			s.insufProfitTokenCount[addr]++
			s.insufProfitTokenCountMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.insufProfitTokenCountMu.Lock()
			_ = s.insufProfitTokenCount[addr]
			s.insufProfitTokenCountMu.Unlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_RaceHourlyRoutes(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("route_%d", i)
		go func() {
			defer wg.Done()
			s.hourlyRoutesMu.Lock()
			s.hourlyRoutes[key] = struct{}{}
			s.hourlyRoutesMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.hourlyRoutesMu.Lock()
			_ = s.hourlyRoutes[key]
			s.hourlyRoutesMu.Unlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_RaceDeadPool(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 3)
	for i := 0; i < n; i++ {
		idx := uint64(i)
		go func() {
			defer wg.Done()
			s.deadPoolMu.Lock()
			s.deadPoolConsecutive[idx]++
			s.deadPoolMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.deadPoolMu.Lock()
			s.deadPoolSkipUntil[idx] = 1000
			s.deadPoolMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.deadPoolMu.Lock()
			_ = s.deadPoolConsecutive[idx]
			_ = s.deadPoolSkipUntil[idx]
			s.deadPoolMu.Unlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_RacePoolExecFails(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		idx := uint64(i)
		go func() {
			defer wg.Done()
			s.poolExecFailsMu.Lock()
			s.poolExecFails[idx] = &poolFailState{ConsecFails: 1, TotalRounds: 0}
			s.poolExecFailsMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.poolExecFailsMu.Lock()
			_ = s.poolExecFails[idx]
			s.poolExecFailsMu.Unlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_RaceFlashSourceCache(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		go func() {
			defer wg.Done()
			s.flashSourceCacheMu.Lock()
			s.flashSourceCache[addr] = flashSourceCacheEntry{
				Result: flashSourceResult{Source: 0},
				Block:  100,
			}
			s.flashSourceCacheMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.flashSourceCacheMu.RLock()
			_ = s.flashSourceCache[addr]
			s.flashSourceCacheMu.RUnlock()
		}()
	}
	wg.Wait()
}

//  UNIT TESTS — pool registration, blacklisting, tracking

func TestSonicOnchain_SetPoolsAndLookup(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	pool0 := common.HexToAddress("0xAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA01")
	pool1 := common.HexToAddress("0xBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB01")
	pools := []OnchainPoolInfo{
		{Index: 0, Pool: pool0, PoolType: 0, Token0: sonicWS, Token1: sonicUSDC, Active: true, Fee: 30},
		{Index: 1, Pool: pool1, PoolType: 1, Token0: sonicWS, Token1: sonicUSDT, Active: true, Fee: 500},
	}

	s.SetPools(pools)

	// Verify poolAddrToIndex
	s.poolAddrIndexMu.RLock()
	idx0, ok0 := s.poolAddrToIndex[pool0]
	idx1, ok1 := s.poolAddrToIndex[pool1]
	s.poolAddrIndexMu.RUnlock()

	if !ok0 || idx0 != 0 {
		t.Errorf("pool0 index: want 0, got %d (found=%v)", idx0, ok0)
	}
	if !ok1 || idx1 != 1 {
		t.Errorf("pool1 index: want 1, got %d (found=%v)", idx1, ok1)
	}

	// Verify maxContractIndex
	if maxIdx := s.maxContractIndex.Load(); maxIdx != 1 {
		t.Errorf("maxContractIndex: want 1, got %d", maxIdx)
	}

	// Verify pools slice
	s.poolsMu.RLock()
	if len(s.pools) != 2 {
		t.Errorf("pools count: want 2, got %d", len(s.pools))
	}
	s.poolsMu.RUnlock()
}

func TestSonicOnchain_SetPoolsSkipsZeroAddress(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	pools := []OnchainPoolInfo{
		{Index: 0, Pool: common.Address{}, PoolType: 0, Token0: sonicWS, Token1: sonicUSDC, Active: true},
		{Index: 1, Pool: common.HexToAddress("0x1111111111111111111111111111111111111111"), PoolType: 0, Active: true},
	}
	s.SetPools(pools)

	s.poolAddrIndexMu.RLock()
	_, hasZero := s.poolAddrToIndex[common.Address{}]
	_, hasValid := s.poolAddrToIndex[common.HexToAddress("0x1111111111111111111111111111111111111111")]
	s.poolAddrIndexMu.RUnlock()

	if hasZero {
		t.Error("zero address should not be in poolAddrToIndex")
	}
	if !hasValid {
		t.Error("valid address should be in poolAddrToIndex")
	}
}

func TestSonicOnchain_SetPoolActive(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	s.SetPools([]OnchainPoolInfo{
		{Index: 5, Pool: common.HexToAddress("0x1111111111111111111111111111111111111111"), Active: true},
		{Index: 10, Pool: common.HexToAddress("0x2222222222222222222222222222222222222222"), Active: true},
	})

	s.SetPoolActive(5, false)
	s.poolsMu.RLock()
	for _, p := range s.pools {
		if p.Index == 5 && p.Active {
			t.Error("pool 5 should be inactive")
		}
		if p.Index == 10 && !p.Active {
			t.Error("pool 10 should still be active")
		}
	}
	s.poolsMu.RUnlock()

	// Re-enable
	s.SetPoolActive(5, true)
	s.poolsMu.RLock()
	for _, p := range s.pools {
		if p.Index == 5 && !p.Active {
			t.Error("pool 5 should be active again")
		}
	}
	s.poolsMu.RUnlock()
}

func TestSonicOnchain_TokenBlacklisting(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	token := common.HexToAddress("0xDEADBEEFDEADBEEFDEADBEEFDEADBEEFDEADBEEF")

	// Not blacklisted initially
	if s.isTokenBlacklisted(token) {
		t.Error("token should not be blacklisted initially")
	}

	// Add to temp blacklist
	s.blacklistedTokensMu.Lock()
	s.blacklistedTokens[token] = time.Now().Add(time.Hour)
	s.blacklistedTokensMu.Unlock()

	if !s.isTokenBlacklisted(token) {
		t.Error("token should be blacklisted after adding")
	}

	// Expired temp blacklist should not match
	s.blacklistedTokensMu.Lock()
	s.blacklistedTokens[token] = time.Now().Add(-time.Hour)
	s.blacklistedTokensMu.Unlock()

	if s.isTokenBlacklisted(token) {
		t.Error("token with expired TTL should not be blacklisted")
	}

	// Permanent blacklist overrides expired temp
	s.permanentBlacklistMu.Lock()
	s.permanentBlacklist[token] = permBlacklistEntry{Reason: "honeypot", AddedAt: time.Now()}
	s.permanentBlacklistMu.Unlock()

	if !s.isTokenBlacklisted(token) {
		t.Error("permanently blacklisted token should be blacklisted")
	}
}

func TestSonicOnchain_BlacklistTokenSkipsSafe(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	// sonicWS is a safe token — blacklistToken should be a no-op
	s.blacklistToken(sonicWS)

	s.blacklistedTokensMu.RLock()
	_, found := s.blacklistedTokens[sonicWS]
	s.blacklistedTokensMu.RUnlock()

	if found {
		t.Error("safe token sonicWS should not be blacklisted")
	}
}

func TestSonicOnchain_AddToPermanentBlacklistSkipsSafe(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	s.addToPermanentBlacklist(sonicUSDC, "test_reason")

	s.permanentBlacklistMu.RLock()
	_, found := s.permanentBlacklist[sonicUSDC]
	s.permanentBlacklistMu.RUnlock()

	if found {
		t.Error("safe token sonicUSDC should not be permanently blacklisted")
	}
}

func TestSonicOnchain_CleanExpiredBlacklist(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	expired := common.HexToAddress("0x0000000000000000000000000000000000000001")
	valid := common.HexToAddress("0x0000000000000000000000000000000000000002")

	s.blacklistedTokensMu.Lock()
	s.blacklistedTokens[expired] = time.Now().Add(-time.Hour)
	s.blacklistedTokens[valid] = time.Now().Add(time.Hour)
	s.blacklistedTokensMu.Unlock()

	s.cleanExpiredBlacklist()

	s.blacklistedTokensMu.RLock()
	_, hasExpired := s.blacklistedTokens[expired]
	_, hasValid := s.blacklistedTokens[valid]
	s.blacklistedTokensMu.RUnlock()

	if hasExpired {
		t.Error("expired token should have been cleaned")
	}
	if !hasValid {
		t.Error("valid token should remain")
	}
}

func TestSonicOnchain_PermanentBlacklistManagement(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	token := common.HexToAddress("0xBADBADBADBADBADBADBADBADBADBADBADBADBADB")

	s.addToPermanentBlacklist(token, "honeypot_repeated")

	s.permanentBlacklistMu.RLock()
	entry, found := s.permanentBlacklist[token]
	s.permanentBlacklistMu.RUnlock()

	if !found {
		t.Fatal("token should be in permanent blacklist")
	}
	if entry.Reason != "honeypot_repeated" {
		t.Errorf("reason: want honeypot_repeated, got %s", entry.Reason)
	}
	if entry.AddedAt.IsZero() {
		t.Error("AddedAt should be set")
	}
}

func TestSonicOnchain_FailedRouteTracking(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	// Add some failed routes with different block ages
	s.failedRoutesMu.Lock()
	s.failedRoutes["old_route"] = &failedRouteEntry{Block: 1000, Count: 5, Reason: "no_profit"}
	s.failedRoutes["recent_route"] = &failedRouteEntry{Block: 50000, Count: 1, Reason: "sim_revert"}
	s.failedRoutesMu.Unlock()

	// Set lastBlock high enough so old_route (block 1000) is >10000 blocks old
	s.lastBlock.Store(50100)

	s.cleanRouteAndPoolMaps()

	s.failedRoutesMu.RLock()
	_, hasOld := s.failedRoutes["old_route"]
	_, hasRecent := s.failedRoutes["recent_route"]
	s.failedRoutesMu.RUnlock()

	if hasOld {
		t.Error("old route should have been cleaned (>10000 blocks)")
	}
	if !hasRecent {
		t.Error("recent route should remain")
	}
}

func TestSonicOnchain_PhantomRouteDetection(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	key := "wS->USDC->wS"
	entry := &phantomRouteEntry{
		ProfitBucket: "359.59",
		FirstBlock:   100,
		LastBlock:    119,
		Count:        20,
	}

	s.phantomTrackerMu.Lock()
	s.phantomTracker[key] = entry
	s.phantomTrackerMu.Unlock()

	s.phantomTrackerMu.Lock()
	tracked := s.phantomTracker[key]
	s.phantomTrackerMu.Unlock()

	if tracked == nil {
		t.Fatal("phantom entry should exist")
	}
	if tracked.Count != 20 {
		t.Errorf("count: want 20, got %d", tracked.Count)
	}
	if tracked.ProfitBucket != "359.59" {
		t.Errorf("profit bucket: want 359.59, got %s", tracked.ProfitBucket)
	}
}

func TestSonicOnchain_DeadPoolTracking(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	poolIdx := uint64(42)

	// Increment consecutive fails
	s.deadPoolMu.Lock()
	s.deadPoolConsecutive[poolIdx] = 5
	s.deadPoolSkipUntil[poolIdx] = 1000
	s.deadPoolMu.Unlock()

	// Verify
	s.deadPoolMu.Lock()
	consec := s.deadPoolConsecutive[poolIdx]
	skipUntil := s.deadPoolSkipUntil[poolIdx]
	s.deadPoolMu.Unlock()

	if consec != 5 {
		t.Errorf("consecutive: want 5, got %d", consec)
	}
	if skipUntil != 1000 {
		t.Errorf("skipUntil: want 1000, got %d", skipUntil)
	}

	// Simulate block exceeding skipUntil
	currentBlock := uint64(1001)
	s.deadPoolMu.Lock()
	skip := s.deadPoolSkipUntil[poolIdx]
	shouldSkip := currentBlock <= skip
	s.deadPoolMu.Unlock()

	if shouldSkip {
		t.Error("block 1001 should NOT skip pool with skipUntil=1000")
	}
}

func TestSonicOnchain_PoolExecFailState(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	poolIdx := uint64(7)

	s.poolExecFailsMu.Lock()
	s.poolExecFails[poolIdx] = &poolFailState{
		ConsecFails:   3,
		TotalRounds:   1,
		DeactivatedAt: time.Now().Add(-time.Hour),
		BackoffDur:    30 * time.Minute,
	}
	s.poolExecFailsMu.Unlock()

	// Check that backoff has expired
	s.poolExecFailsMu.Lock()
	st := s.poolExecFails[poolIdx]
	expired := time.Since(st.DeactivatedAt) >= st.BackoffDur
	s.poolExecFailsMu.Unlock()

	if !expired {
		t.Error("pool backoff should have expired (deactivated 1h ago, backoff 30m)")
	}
}

func TestSonicOnchain_PoolExecFailStateNotExpired(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	poolIdx := uint64(8)

	s.poolExecFailsMu.Lock()
	s.poolExecFails[poolIdx] = &poolFailState{
		ConsecFails:   5,
		TotalRounds:   2,
		DeactivatedAt: time.Now(),
		BackoffDur:    2 * time.Hour,
	}
	s.poolExecFailsMu.Unlock()

	s.poolExecFailsMu.Lock()
	st := s.poolExecFails[poolIdx]
	expired := time.Since(st.DeactivatedAt) >= st.BackoffDur
	s.poolExecFailsMu.Unlock()

	if expired {
		t.Error("pool backoff should NOT have expired (just deactivated, backoff 2h)")
	}
}

func TestSonicOnchain_GasFailCounting(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	token := common.HexToAddress("0x0000000000000000000000000000000000000099")

	for i := 0; i < 5; i++ {
		s.gasFailCountMu.Lock()
		s.gasFailCount[token]++
		s.gasFailCountMu.Unlock()
	}

	s.gasFailCountMu.Lock()
	count := s.gasFailCount[token]
	s.gasFailCountMu.Unlock()

	if count != 5 {
		t.Errorf("gas fail count: want 5, got %d", count)
	}
}

func TestSonicOnchain_FlashSourceCaching(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	token := common.HexToAddress("0x0000000000000000000000000000000000000077")
	flashPool := common.HexToAddress("0x0000000000000000000000000000000000000088")

	entry := flashSourceCacheEntry{
		Result: flashSourceResult{
			Source:    2,
			FlashPool: &flashPool,
		},
		Block: 500,
	}

	s.flashSourceCacheMu.Lock()
	s.flashSourceCache[token] = entry
	s.flashSourceCacheMu.Unlock()

	s.flashSourceCacheMu.RLock()
	cached, ok := s.flashSourceCache[token]
	s.flashSourceCacheMu.RUnlock()

	if !ok {
		t.Fatal("flash source cache entry should exist")
	}
	if cached.Result.Source != 2 {
		t.Errorf("source: want 2, got %d", cached.Result.Source)
	}
	if cached.Block != 500 {
		t.Errorf("block: want 500, got %d", cached.Block)
	}
	if cached.Result.FlashPool == nil || *cached.Result.FlashPool != flashPool {
		t.Error("flash pool address mismatch")
	}
}

func TestSonicOnchain_FlashSourceCacheEviction(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	staleToken := common.HexToAddress("0x0000000000000000000000000000000000000011")
	freshToken := common.HexToAddress("0x0000000000000000000000000000000000000022")

	s.flashSourceCacheMu.Lock()
	s.flashSourceCache[staleToken] = flashSourceCacheEntry{
		Result: flashSourceResult{Source: 0},
		Block:  80,
	}
	s.flashSourceCache[freshToken] = flashSourceCacheEntry{
		Result: flashSourceResult{Source: 0},
		Block:  95,
	}
	s.flashSourceCacheMu.Unlock()

	// Simulate eviction at block 100 (stale = >10 blocks old)
	s.lastBlock.Store(100)
	currentBlock := s.lastBlock.Load()
	s.flashSourceCacheMu.Lock()
	for token, entry := range s.flashSourceCache {
		if currentBlock > entry.Block+10 {
			delete(s.flashSourceCache, token)
		}
	}
	s.flashSourceCacheMu.Unlock()

	s.flashSourceCacheMu.RLock()
	_, hasStale := s.flashSourceCache[staleToken]
	_, hasFresh := s.flashSourceCache[freshToken]
	s.flashSourceCacheMu.RUnlock()

	if hasStale {
		t.Error("stale flash source entry should be evicted (block 80, current 100)")
	}
	if !hasFresh {
		t.Error("fresh flash source entry should remain (block 95, current 100)")
	}
}

func TestSonicOnchain_CircuitBreaker(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	// Initially closed
	if s.cbIsOpen() {
		t.Error("circuit breaker should be closed initially")
	}

	// Record fewer than 5 failures — should stay closed
	for i := 0; i < 4; i++ {
		s.cbRecordFail()
	}
	if s.cbIsOpen() {
		t.Error("circuit breaker should be closed after 4 failures")
	}

	// 5th failure triggers open
	s.cbRecordFail()
	if !s.cbIsOpen() {
		t.Error("circuit breaker should be open after 5 failures")
	}

	// Record success resets
	s.cbRecordSuccess()
	if s.cbIsOpen() {
		t.Error("circuit breaker should be closed after success")
	}
}

func TestSonicOnchain_SonicGasLimitForHops(t *testing.T) {
	t.Parallel()

	tests := []struct {
		hops     int
		expected uint64
	}{
		{1, 500_000 + 2*800_000}, // min 2 hops
		{2, 500_000 + 2*800_000}, // 2.1M
		{3, 500_000 + 3*800_000}, // 2.9M
		{4, 500_000 + 4*800_000}, // 3.7M
		{10, 8_000_000},          // capped at 8M
		{20, 8_000_000},          // capped at 8M
	}

	for _, tc := range tests {
		t.Run(fmt.Sprintf("hops_%d", tc.hops), func(t *testing.T) {
			got := sonicGasLimitForHops(tc.hops)
			if got != tc.expected {
				t.Errorf("sonicGasLimitForHops(%d): want %d, got %d", tc.hops, tc.expected, got)
			}
		})
	}
}

func TestSonicOnchain_ParseSonicRevertReason(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input    string
		expected string
	}{
		{"execution reverted: Flash: insufficient profit", "Flash: insufficient profit"},
		{"execution reverted: ", "unknown"},
		{"some error with 82b42900 data", "Unauthorized"},
		{"some error with ab35696f data", "ContractPaused"},
		{"some error with 4e88422a data", "InsufficientProfit"},
		{"some error with a932492f data", "Solidly_K_invariant"},
		{"VM error: K", "Solidly_K_invariant"},
		{"error ending with: K", "Solidly_K_invariant"},
		{"out of gas in call", "OutOfGas"},
		{"gas required exceeds allowance", "OutOfGas"},
		{"error: Flash: insufficient profit here", "Flash:_insufficient_profit"},
		{"error: V2: zero output here", "V2:_zero_output"},
		{"error: Solidly: zero output here", "Solidly:_zero_output"},
		{"error: Swap: slippage exceeded here", "Swap:_slippage_exceeded"},
		{"random unknown error", "unknown"},
	}

	for _, tc := range tests {
		t.Run(tc.expected, func(t *testing.T) {
			got := parseSonicRevertReason(tc.input)
			if got != tc.expected {
				t.Errorf("parseSonicRevertReason(%q): want %q, got %q", tc.input, tc.expected, got)
			}
		})
	}
}

func TestSonicOnchain_IsNormalSimRevert(t *testing.T) {
	t.Parallel()

	tests := []struct {
		reason   string
		rawErr   string
		expected bool
	}{
		{"Flash:_insufficient_profit", "", true},
		{"InsufficientProfit", "", true},
		{"V2:_zero_output", "", true},
		{"Solidly_K_invariant", "", true},
		{"Panic", "", true},
		{"DeadlineExpired", "", true},
		{"TransferFailed", "", true},
		{"unknown", "", false},
		{"SwapFailed", "", false},
		{"unknown", "some: AS", true},
		{"unknown", "error AS", true},
		{"unknown", "arithmetic underflow or something", true},
		{"unknown", "arithmetic overflow detected", true},
		{"unknown", "normal error without special pattern", false},
	}

	for _, tc := range tests {
		name := fmt.Sprintf("%s/%s", tc.reason, tc.rawErr)
		t.Run(name, func(t *testing.T) {
			got := isNormalSimRevert(tc.reason, tc.rawErr)
			if got != tc.expected {
				t.Errorf("isNormalSimRevert(%q, %q): want %v, got %v", tc.reason, tc.rawErr, tc.expected, got)
			}
		})
	}
}

func TestSonicOnchain_SonicSafeTokenSet(t *testing.T) {
	t.Parallel()

	// All safe tokens should be in the set
	for _, tok := range sonicSafeTokens {
		if !sonicSafeTokenSet[tok] {
			t.Errorf("safe token %s missing from sonicSafeTokenSet", tok.Hex())
		}
	}

	// Arbitrary unknown token should NOT be in the set
	unknown := common.HexToAddress("0x0000000000000000000000000000000000FFFFFF")
	if sonicSafeTokenSet[unknown] {
		t.Error("unknown token should not be in sonicSafeTokenSet")
	}
}

func TestSonicOnchain_ScanBlacklistTracking(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	token := common.HexToAddress("0x0000000000000000000000000000000000000055")

	// Add to scan blacklist with block-based TTL
	s.scanBlacklistMu.Lock()
	s.scanBlacklist[token] = 200 // expires at block 200
	s.scanBlacklistMu.Unlock()

	// Before expiry
	s.scanBlacklistMu.RLock()
	expiry, found := s.scanBlacklist[token]
	s.scanBlacklistMu.RUnlock()

	if !found {
		t.Error("token should be in scan blacklist")
	}
	if expiry != 200 {
		t.Errorf("expiry block: want 200, got %d", expiry)
	}
}

func TestSonicOnchain_HourlyRoutesTracking(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	routes := []string{"wS->USDC->wS", "wS->USDT->wS", "wS->USDC->wS"}

	s.hourlyRoutesMu.Lock()
	for _, r := range routes {
		s.hourlyRoutes[r] = struct{}{}
	}
	count := len(s.hourlyRoutes)
	s.hourlyRoutesMu.Unlock()

	// Duplicates should be deduplicated
	if count != 2 {
		t.Errorf("unique routes: want 2, got %d", count)
	}
}

func TestSonicOnchain_TokenFailureDecay(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	tok1 := common.HexToAddress("0x0000000000000000000000000000000000000033")
	tok2 := common.HexToAddress("0x0000000000000000000000000000000000000044")

	s.tokenFailuresMu.Lock()
	s.tokenFailures[tok1] = 5
	s.tokenFailures[tok2] = 1
	s.tokenFailuresMu.Unlock()

	// Simulate decay (same logic as cleanup goroutine)
	s.tokenFailuresMu.Lock()
	for k, v := range s.tokenFailures {
		if v <= 1 {
			delete(s.tokenFailures, k)
		} else {
			s.tokenFailures[k] = v - 1
		}
	}
	s.tokenFailuresMu.Unlock()

	s.tokenFailuresMu.RLock()
	v1, has1 := s.tokenFailures[tok1]
	_, has2 := s.tokenFailures[tok2]
	s.tokenFailuresMu.RUnlock()

	if !has1 || v1 != 4 {
		t.Errorf("tok1 failure count after decay: want 4, got %d (found=%v)", v1, has1)
	}
	if has2 {
		t.Error("tok2 with count=1 should be deleted on decay")
	}
}

func TestSonicOnchain_SessionBlacklistCleanup(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	// Route with no corresponding failedRoutes entry => stale => should be cleaned
	s.sessionBlacklistRoutesMu.Lock()
	s.sessionBlacklistRoutes["orphan_route"] = "phantom"
	s.sessionBlacklistRoutes["recent_route"] = "repeated_fail"
	s.sessionBlacklistRoutesMu.Unlock()

	// Add failedRoutes entry only for recent_route
	s.failedRoutesMu.Lock()
	s.failedRoutes["recent_route"] = &failedRouteEntry{Block: 50000, Count: 3, Reason: "no_profit"}
	s.failedRoutesMu.Unlock()

	s.lastBlock.Store(50100)
	s.cleanRouteAndPoolMaps()

	s.sessionBlacklistRoutesMu.RLock()
	_, hasOrphan := s.sessionBlacklistRoutes["orphan_route"]
	_, hasRecent := s.sessionBlacklistRoutes["recent_route"]
	s.sessionBlacklistRoutesMu.RUnlock()

	if hasOrphan {
		t.Error("orphan session blacklist route should be cleaned")
	}
	if !hasRecent {
		t.Error("recent session blacklist route should remain")
	}
}

func TestSonicOnchain_EventCacheLookup(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	// Populate event cache
	for i := uint64(0); i < 50; i++ {
		s.eventCacheMu.Lock()
		s.eventCache[i] = &CachedReserve{
			Data: OnchainReserveData{
				PoolIndex: i,
				Success:   true,
				Reserve0:  big.NewInt(int64(i * 1000)),
				Reserve1:  big.NewInt(int64(i * 2000)),
			},
			BlockNumber: 100,
			UpdatedAt:   time.Now(),
		}
		s.eventCacheMu.Unlock()
	}

	// Verify lookups
	s.eventCacheMu.RLock()
	entry, ok := s.eventCache[25]
	s.eventCacheMu.RUnlock()

	if !ok {
		t.Fatal("event cache entry should exist for index 25")
	}
	if entry.Data.Reserve0.Int64() != 25000 {
		t.Errorf("reserve0: want 25000, got %d", entry.Data.Reserve0.Int64())
	}
}

func TestSonicOnchain_PersistentReservesMerge(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	// Initial reserve
	s.persistentReservesMu.Lock()
	s.persistentReserves[10] = OnchainReserveData{
		PoolIndex: 10, Success: true,
		Reserve0: big.NewInt(1000), Reserve1: big.NewInt(2000),
	}
	s.persistentReservesMu.Unlock()

	// Update (merge) with newer data
	s.persistentReservesMu.Lock()
	s.persistentReserves[10] = OnchainReserveData{
		PoolIndex: 10, Success: true,
		Reserve0: big.NewInt(1500), Reserve1: big.NewInt(2500),
	}
	s.persistentReservesMu.Unlock()

	// Verify updated
	s.persistentReservesMu.RLock()
	res := s.persistentReserves[10]
	s.persistentReservesMu.RUnlock()

	if res.Reserve0.Int64() != 1500 {
		t.Errorf("merged reserve0: want 1500, got %d", res.Reserve0.Int64())
	}
	if res.Reserve1.Int64() != 2500 {
		t.Errorf("merged reserve1: want 2500, got %d", res.Reserve1.Int64())
	}
}

func TestSonicOnchain_AtomicCounters(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 4)
	for i := 0; i < n; i++ {
		go func() { defer wg.Done(); s.totalScans.Add(1) }()
		go func() { defer wg.Done(); s.totalOpps.Add(1) }()
		go func() { defer wg.Done(); s.totalExecuted.Add(1) }()
		go func() { defer wg.Done(); s.totalReverts.Add(1) }()
	}
	wg.Wait()

	if s.totalScans.Load() != n {
		t.Errorf("totalScans: want %d, got %d", n, s.totalScans.Load())
	}
	if s.totalOpps.Load() != n {
		t.Errorf("totalOpps: want %d, got %d", n, s.totalOpps.Load())
	}
	if s.totalExecuted.Load() != n {
		t.Errorf("totalExecuted: want %d, got %d", n, s.totalExecuted.Load())
	}
	if s.totalReverts.Load() != n {
		t.Errorf("totalReverts: want %d, got %d", n, s.totalReverts.Load())
	}
}

func TestSonicOnchain_RaceTotalProfit(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			s.totalProfitMu.Lock()
			s.totalProfit.Add(s.totalProfit, big.NewInt(100))
			s.totalProfitMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.totalProfitMu.Lock()
			_ = new(big.Int).Set(s.totalProfit)
			s.totalProfitMu.Unlock()
		}()
	}
	wg.Wait()

	expected := big.NewInt(int64(n * 100))
	if s.totalProfit.Cmp(expected) != 0 {
		t.Errorf("totalProfit: want %s, got %s", expected.String(), s.totalProfit.String())
	}
}

func TestSonicOnchain_InsufProfitTokenCount(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	token := common.HexToAddress("0x0000000000000000000000000000000000000066")

	for i := 0; i < 10; i++ {
		s.insufProfitTokenCountMu.Lock()
		s.insufProfitTokenCount[token]++
		s.insufProfitTokenCountMu.Unlock()
	}

	s.insufProfitTokenCountMu.Lock()
	count := s.insufProfitTokenCount[token]
	s.insufProfitTokenCountMu.Unlock()

	if count != 10 {
		t.Errorf("insuf profit count: want 10, got %d", count)
	}
}

func TestSonicOnchain_DexScreenerPricesReadWrite(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	token := common.HexToAddress("0x0000000000000000000000000000000000000088")
	price := decimal.RequireFromString("0.5432")

	s.dexScreenerPricesMu.Lock()
	s.dexScreenerPrices[token] = price
	s.dexScreenerPricesMu.Unlock()

	s.dexScreenerPricesMu.RLock()
	got, ok := s.dexScreenerPrices[token]
	s.dexScreenerPricesMu.RUnlock()

	if !ok {
		t.Fatal("dex screener price should exist")
	}
	if !got.Equal(price) {
		t.Errorf("price: want %s, got %s", price.String(), got.String())
	}
}

func TestSonicOnchain_WsPriceCacheRace(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			s.wsPriceCacheMu.Lock()
			s.wsPriceCache = decimal.NewFromFloat(0.55)
			s.wsPriceCacheAt = time.Now()
			s.wsPriceCacheMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.wsPriceCacheMu.RLock()
			_ = s.wsPriceCache
			_ = s.wsPriceCacheAt
			s.wsPriceCacheMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_LastBaseFeeeRace(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()
	s.lastBaseFee = big.NewInt(1_000_000_000)
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			s.lastBaseFeeMu.Lock()
			s.lastBaseFee = big.NewInt(2_000_000_000)
			s.lastBaseFeeMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.lastBaseFeeMu.RLock()
			_ = s.lastBaseFee
			s.lastBaseFeeMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_CleanRouteAndPoolMapsBlockZero(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	// With lastBlock=0, cleanRouteAndPoolMaps should be a no-op
	s.failedRoutesMu.Lock()
	s.failedRoutes["test"] = &failedRouteEntry{Block: 1, Count: 1, Reason: "test"}
	s.failedRoutesMu.Unlock()

	s.lastBlock.Store(0)
	s.cleanRouteAndPoolMaps()

	s.failedRoutesMu.RLock()
	_, still := s.failedRoutes["test"]
	s.failedRoutesMu.RUnlock()

	if !still {
		t.Error("with lastBlock=0, cleanRouteAndPoolMaps should not clean anything")
	}
}

//  CONCURRENT STRESS TESTS — many goroutines hitting multiple maps simultaneously

func TestSonicOnchain_RaceMixedMapAccess(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	var wg sync.WaitGroup
	const n = 50

	// Simulate real workload: concurrent reads/writes across multiple maps
	wg.Add(n * 6)
	for i := 0; i < n; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		idx := uint64(i)
		key := fmt.Sprintf("route_%d", i)

		go func() {
			defer wg.Done()
			s.blacklistedTokensMu.Lock()
			s.blacklistedTokens[addr] = time.Now().Add(time.Hour)
			s.blacklistedTokensMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.permanentBlacklistMu.Lock()
			s.permanentBlacklist[addr] = permBlacklistEntry{Reason: "test", AddedAt: time.Now()}
			s.permanentBlacklistMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.failedRoutesMu.Lock()
			s.failedRoutes[key] = &failedRouteEntry{Block: idx, Count: 1, Reason: "test"}
			s.failedRoutesMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.eventCacheMu.Lock()
			s.eventCache[idx] = &CachedReserve{
				Data: OnchainReserveData{PoolIndex: idx, Success: true,
					Reserve0: big.NewInt(1000), Reserve1: big.NewInt(2000)},
				BlockNumber: 100,
			}
			s.eventCacheMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.poolExecFailsMu.Lock()
			s.poolExecFails[idx] = &poolFailState{ConsecFails: 1}
			s.poolExecFailsMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			s.deadPoolMu.Lock()
			s.deadPoolConsecutive[idx] = 1
			s.deadPoolSkipUntil[idx] = 1000
			s.deadPoolMu.Unlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_ConcurrentSetPoolsAndLookup(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	var wg sync.WaitGroup
	const n = 20

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			pools := []OnchainPoolInfo{
				{Index: 0, Pool: common.HexToAddress("0xAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA01"),
					Token0: sonicWS, Token1: sonicUSDC, Active: true},
			}
			s.SetPools(pools)
		}()
		go func() {
			defer wg.Done()
			s.poolAddrIndexMu.RLock()
			_ = s.poolAddrToIndex[common.HexToAddress("0xAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA01")]
			s.poolAddrIndexMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_ConcurrentSetPoolActive(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	pools := make([]OnchainPoolInfo, 20)
	for i := range pools {
		pools[i] = OnchainPoolInfo{
			Index:  uint64(i),
			Pool:   common.BigToAddress(big.NewInt(int64(i + 1))),
			Active: true,
		}
	}
	s.SetPools(pools)

	var wg sync.WaitGroup
	wg.Add(40)
	for i := 0; i < 20; i++ {
		idx := uint64(i)
		go func() {
			defer wg.Done()
			s.SetPoolActive(idx, false)
		}()
		go func() {
			defer wg.Done()
			s.SetPoolActive(idx, true)
		}()
	}
	wg.Wait()
}

func TestSonicOnchain_ConcurrentIsTokenBlacklisted(t *testing.T) {
	t.Parallel()
	s := newTestSonicExecutor()

	token := common.HexToAddress("0xDEADDEADDEADDEADDEADDEADDEADDEADDEADDEAD")

	s.blacklistedTokensMu.Lock()
	s.blacklistedTokens[token] = time.Now().Add(time.Hour)
	s.blacklistedTokensMu.Unlock()

	var wg sync.WaitGroup
	const n = 100
	var trueCount atomic.Int32

	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			if s.isTokenBlacklisted(token) {
				trueCount.Add(1)
			}
		}()
	}
	wg.Wait()

	if trueCount.Load() != int32(n) {
		t.Errorf("all %d checks should return true, got %d", n, trueCount.Load())
	}
}

//  BENCHMARKS

func BenchmarkSonicOnchain_EventCacheLookup(b *testing.B) {
	s := newTestSonicExecutor()

	// Pre-populate with 2048 entries
	for i := uint64(0); i < 2048; i++ {
		s.eventCache[i] = &CachedReserve{
			Data: OnchainReserveData{
				PoolIndex: i, Success: true,
				Reserve0: big.NewInt(int64(i * 1000)),
				Reserve1: big.NewInt(int64(i * 2000)),
			},
			BlockNumber: 100,
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx := uint64(i % 2048)
		s.eventCacheMu.RLock()
		_ = s.eventCache[idx]
		s.eventCacheMu.RUnlock()
	}
}

func BenchmarkSonicOnchain_BlacklistCheck(b *testing.B) {
	s := newTestSonicExecutor()

	// Add 100 blacklisted tokens
	for i := 0; i < 100; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		s.blacklistedTokens[addr] = time.Now().Add(time.Hour)
	}
	// Add 50 permanent blacklist entries
	for i := 100; i < 150; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		s.permanentBlacklist[addr] = permBlacklistEntry{Reason: "test", AddedAt: time.Now()}
	}

	// Token that is blacklisted
	blacklisted := common.BigToAddress(big.NewInt(50))
	// Token that is NOT blacklisted
	clean := common.BigToAddress(big.NewInt(999))

	b.ResetTimer()
	b.Run("blacklisted", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			s.isTokenBlacklisted(blacklisted)
		}
	})
	b.Run("clean", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			s.isTokenBlacklisted(clean)
		}
	})
}

func BenchmarkSonicOnchain_FailedRouteCleanup(b *testing.B) {
	s := newTestSonicExecutor()

	// Pre-populate with 500 failed routes, half old, half recent
	for i := 0; i < 500; i++ {
		key := fmt.Sprintf("route_%d", i)
		block := uint64(1000) // old
		if i%2 == 0 {
			block = 49000 // recent
		}
		s.failedRoutes[key] = &failedRouteEntry{Block: block, Count: 1, Reason: "no_profit"}
	}
	s.lastBlock.Store(50000)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Re-populate between iterations for consistent benchmark
		b.StopTimer()
		s.failedRoutesMu.Lock()
		for j := 0; j < 500; j++ {
			key := fmt.Sprintf("route_%d", j)
			block := uint64(1000)
			if j%2 == 0 {
				block = 49000
			}
			s.failedRoutes[key] = &failedRouteEntry{Block: block, Count: 1, Reason: "no_profit"}
		}
		s.failedRoutesMu.Unlock()
		b.StartTimer()

		s.cleanRouteAndPoolMaps()
	}
}
