package dex

import (
	"bytes"
	"context"
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/pkg/logger"
)

// lbBinsPerSide returns the number of bins to read on each side of the active bin,
// adaptive to binStep. Small binStep pools (stablecoins) need more bins to cover
// meaningful price range. Target: cover ±1% price range.
//
//	binStep=1:   100 bins/side (covers ±1.0%)
//	binStep=10:  20 bins/side  (covers ±2.0%)
//	binStep=25:  8 bins/side   (covers ±2.0%)
//	binStep=50:  5 bins/side   (covers ±2.5%)
//	binStep=100: 5 bins/side   (covers ±5.0%)
func lbBinsPerSide(binStep uint16) int {
	if binStep == 0 {
		return 5
	}
	// Target: 100 basis points (1%) on each side → bps_per_bin ≈ binStep/100
	n := int(100 / binStep)
	if n < 5 {
		n = 5
	}
	if n > 100 {
		n = 100
	}
	return n
}

// Pre-computed 4-byte function selectors (keccak256 of signature, first 4 bytes).
var (
	// getReserves() — used by V2 (UniswapV2, SushiSwap, Pangolin, etc.).
	// V2 returns: (uint112 reserve0, uint112 reserve1, uint32 blockTimestampLast)
	selectorGetReserves = crypto.Keccak256([]byte("getReserves()"))[:4]

	// getActiveId() — TraderJoe LB v2.1/v2.2 pools.
	// Returns: (uint24 activeId)
	selectorGetActiveId = crypto.Keccak256([]byte("getActiveId()"))[:4]

	// getBinStep() — TraderJoe LB v2.1/v2.2 pools.
	// Returns: (uint16 binStep)
	selectorGetBinStep = crypto.Keccak256([]byte("getBinStep()"))[:4]

	// getBin(uint24) — TraderJoe LB v2.1/v2.2 pools.
	// Returns: (uint128 binReserveX, uint128 binReserveY)
	selectorGetBin = crypto.Keccak256([]byte("getBin(uint24)"))[:4]

	// slot0() — Uniswap V3 pools.
	// Returns: (uint160 sqrtPriceX96, int24 tick, uint16 observationIndex, ...)
	selectorSlot0 = crypto.Keccak256([]byte("slot0()"))[:4]

	// liquidity() — V3 and Algebra pools.
	// Returns: (uint128 liquidity)
	selectorLiquidity = crypto.Keccak256([]byte("liquidity()"))[:4]

	// globalState() — Algebra pools (Camelot V3/V4).
	// Returns: (uint160 price, int24 tick, uint16 feeZto, uint16 feeOtz, ...)
	selectorGlobalState = crypto.Keccak256([]byte("globalState()"))[:4]
)

// BatchTarget represents a pool to fetch reserves for.
type BatchTarget struct {
	PoolAddr  common.Address
	DEXType   DEXType
	Token0    common.Address
	Token1    common.Address
	Token0Dec uint8
	Token1Dec uint8
	Fee       int // basis points, needed for V3/Algebra/LB
}

// BatchGetReserves fetches reserves for multiple pools in batched Multicall3 calls.
// Groups targets by DEX type, then batches each group through Multicall3.
// Returns a map of pool address -> Reserves.
// Partial results are returned on error (individual batch failures do not abort the whole operation).
func BatchGetReserves(ctx context.Context, client *evm.EVMClient, targets []BatchTarget, multicallBatchSize int) (map[common.Address]*Reserves, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	if multicallBatchSize <= 0 {
		multicallBatchSize = 200
	}

	// Group targets by DEX type.
	groups := make(map[DEXType][]BatchTarget)
	for _, t := range targets {
		groups[t.DEXType] = append(groups[t.DEXType], t)
	}

	// Thread-safe map for parallel writes from multiple DEX goroutines
	var mu sync.Mutex
	results := make(map[common.Address]*Reserves, len(targets))

	// Run each DEX type concurrently
	var wg sync.WaitGroup
	for dexType, group := range groups {
		wg.Add(1)
		go func(dt DEXType, g []BatchTarget) {
			defer wg.Done()
			localResults := make(map[common.Address]*Reserves, len(g))
			switch dt {
			case DEXTypeUniswapV2:
				batchGetReservesV2(ctx, client, g, multicallBatchSize, localResults)
			case DEXTypeUniswapV3:
				batchGetReservesV3(ctx, client, g, multicallBatchSize, localResults)
			case DEXTypeAlgebra:
				batchGetReservesAlgebra(ctx, client, g, multicallBatchSize, localResults)
			case DEXTypeLB:
				batchGetReservesLB(ctx, client, g, multicallBatchSize, localResults)
			default:
				logger.Warn("batch_reserves: unsupported DEX type, skipping",
					logger.String("dex_type", string(dt)),
					logger.Int("pools", len(g)),
				)
				return
			}
			// Merge local results into shared map
			mu.Lock()
			for addr, res := range localResults {
				results[addr] = res
			}
			mu.Unlock()
		}(dexType, group)
	}
	wg.Wait()

	return results, nil
}

// batchGetReservesV2 fetches reserves for Uniswap V2-style pools.
// 1 call per pool: getReserves() -> (uint112 reserve0, uint112 reserve1, uint32 blockTimestampLast).
func batchGetReservesV2(ctx context.Context, client *evm.EVMClient, targets []BatchTarget, batchSize int, out map[common.Address]*Reserves) {
	calls := make([]evm.Multicall3Call, len(targets))
	for i, t := range targets {
		calls[i] = evm.Multicall3Call{
			Target:       t.PoolAddr,
			AllowFailure: true,
			CallData:     selectorGetReserves,
		}
	}

	mcResults, err := evm.Multicall3Aggregate(ctx, client, calls, batchSize)
	if err != nil {
		logger.Warn("batch_reserves_v2: multicall failed",
			logger.Int("pools", len(targets)),
			logger.Err(err),
		)
		return
	}

	now := time.Now()
	for i, r := range mcResults {
		if !r.Success || len(r.ReturnData) < 96 {
			continue
		}
		t := targets[i]
		reserve0 := new(big.Int).SetBytes(r.ReturnData[0:32])
		reserve1 := new(big.Int).SetBytes(r.ReturnData[32:64])
		timestamp := uint32(new(big.Int).SetBytes(r.ReturnData[64:96]).Uint64())

		// On-chain V2 pools always have token0 < token1 (by address).
		// getReserves() returns reserves in on-chain order.
		// If our Token0 > Token1 (different order from on-chain), swap reserves to match.
		if bytes.Compare(t.Token0.Bytes(), t.Token1.Bytes()) > 0 {
			reserve0, reserve1 = reserve1, reserve0
		}

		out[t.PoolAddr] = &Reserves{
			Token0:         t.Token0,
			Token1:         t.Token1,
			Reserve0:       reserve0,
			Reserve1:       reserve1,
			BlockTimestamp: timestamp,
			PairAddress:    t.PoolAddr,
			Fee:            t.Fee,
			Timestamp:      now,
		}
	}

	logger.Debug("batch_reserves_v2: completed",
		logger.Int("requested", len(targets)),
		logger.Int("succeeded", countResults(targets, out)),
	)
}

// batchGetReservesV3 fetches reserves for Uniswap V3-style pools.
// 2 calls per pool: slot0() + liquidity().
func batchGetReservesV3(ctx context.Context, client *evm.EVMClient, targets []BatchTarget, batchSize int, out map[common.Address]*Reserves) {
	// Build 2 calls per pool: [slot0_0, liq_0, slot0_1, liq_1, ...]
	calls := make([]evm.Multicall3Call, 0, len(targets)*2)
	for _, t := range targets {
		calls = append(calls,
			evm.Multicall3Call{
				Target:       t.PoolAddr,
				AllowFailure: true,
				CallData:     selectorSlot0,
			},
			evm.Multicall3Call{
				Target:       t.PoolAddr,
				AllowFailure: true,
				CallData:     selectorLiquidity,
			},
		)
	}

	mcResults, err := evm.Multicall3Aggregate(ctx, client, calls, batchSize)
	if err != nil {
		logger.Warn("batch_reserves_v3: multicall failed",
			logger.Int("pools", len(targets)),
			logger.Err(err),
		)
		return
	}

	now := time.Now()
	for i, t := range targets {
		slot0Idx := i * 2
		liqIdx := i*2 + 1

		if slot0Idx >= len(mcResults) || liqIdx >= len(mcResults) {
			continue
		}

		slot0Res := mcResults[slot0Idx]
		liqRes := mcResults[liqIdx]

		// slot0 must succeed and return at least 64 bytes (sqrtPriceX96 + tick)
		if !slot0Res.Success || len(slot0Res.ReturnData) < 64 {
			continue
		}

		sqrtPriceX96 := new(big.Int).SetBytes(slot0Res.ReturnData[0:32])
		if sqrtPriceX96.Sign() <= 0 {
			continue
		}

		// liquidity defaults to 0 if call failed
		liquidity := big.NewInt(0)
		if liqRes.Success && len(liqRes.ReturnData) >= 32 {
			liquidity = new(big.Int).SetBytes(liqRes.ReturnData[0:32])
		}

		reserve0, reserve1 := v3VirtualReserves(sqrtPriceX96, liquidity)

		// V3 sqrtPriceX96 is relative to on-chain token0 < token1.
		// If our Token0 > Token1, swap virtual reserves to match our ordering.
		tokensReversed := bytes.Compare(t.Token0.Bytes(), t.Token1.Bytes()) > 0
		if tokensReversed {
			reserve0, reserve1 = reserve1, reserve0
		}

		out[t.PoolAddr] = &Reserves{
			Token0:         t.Token0,
			Token1:         t.Token1,
			Reserve0:       reserve0,
			Reserve1:       reserve1,
			PairAddress:    t.PoolAddr,
			Fee:            t.Fee,
			Timestamp:      now,
			SqrtPriceX96:   new(big.Int).Set(sqrtPriceX96),
			TickLiquidity:  new(big.Int).Set(liquidity),
			TokensReversed: tokensReversed,
		}
	}

	logger.Debug("batch_reserves_v3: completed",
		logger.Int("requested", len(targets)),
		logger.Int("succeeded", countResults(targets, out)),
	)
}

// batchGetReservesAlgebra fetches reserves for Algebra-style pools.
// 2 calls per pool: globalState() + liquidity().
func batchGetReservesAlgebra(ctx context.Context, client *evm.EVMClient, targets []BatchTarget, batchSize int, out map[common.Address]*Reserves) {
	// Build 2 calls per pool: [globalState_0, liq_0, globalState_1, liq_1, ...]
	calls := make([]evm.Multicall3Call, 0, len(targets)*2)
	for _, t := range targets {
		calls = append(calls,
			evm.Multicall3Call{
				Target:       t.PoolAddr,
				AllowFailure: true,
				CallData:     selectorGlobalState,
			},
			evm.Multicall3Call{
				Target:       t.PoolAddr,
				AllowFailure: true,
				CallData:     selectorLiquidity,
			},
		)
	}

	mcResults, err := evm.Multicall3Aggregate(ctx, client, calls, batchSize)
	if err != nil {
		logger.Warn("batch_reserves_algebra: multicall failed",
			logger.Int("pools", len(targets)),
			logger.Err(err),
		)
		return
	}

	now := time.Now()
	for i, t := range targets {
		gsIdx := i * 2
		liqIdx := i*2 + 1

		if gsIdx >= len(mcResults) || liqIdx >= len(mcResults) {
			continue
		}

		gsRes := mcResults[gsIdx]
		liqRes := mcResults[liqIdx]

		// globalState must succeed and return at least 96 bytes (price + tick + feeZto)
		if !gsRes.Success || len(gsRes.ReturnData) < 96 {
			continue
		}

		sqrtPriceX96 := new(big.Int).SetBytes(gsRes.ReturnData[0:32])
		if sqrtPriceX96.Sign() <= 0 {
			continue
		}

		// feeZto from globalState word[2] (hundredths of a bip)
		feeRaw := new(big.Int).SetBytes(gsRes.ReturnData[64:96]).Int64()
		feeBps := int(feeRaw) / 100 // convert to basis points

		// Use fee from globalState if available, otherwise fall back to target fee
		if feeBps <= 0 {
			feeBps = t.Fee
		}

		// liquidity defaults to 0 if call failed
		liquidity := big.NewInt(0)
		if liqRes.Success && len(liqRes.ReturnData) >= 32 {
			liquidity = new(big.Int).SetBytes(liqRes.ReturnData[0:32])
		}

		reserve0, reserve1 := v3VirtualReserves(sqrtPriceX96, liquidity)

		// Algebra sqrtPriceX96 is relative to on-chain token0 < token1.
		// If our Token0 > Token1, swap virtual reserves to match our ordering.
		tokensReversed := bytes.Compare(t.Token0.Bytes(), t.Token1.Bytes()) > 0
		if tokensReversed {
			reserve0, reserve1 = reserve1, reserve0
		}

		out[t.PoolAddr] = &Reserves{
			Token0:         t.Token0,
			Token1:         t.Token1,
			Reserve0:       reserve0,
			Reserve1:       reserve1,
			PairAddress:    t.PoolAddr,
			Fee:            feeBps,
			Timestamp:      now,
			SqrtPriceX96:   new(big.Int).Set(sqrtPriceX96),
			TickLiquidity:  new(big.Int).Set(liquidity),
			TokensReversed: tokensReversed,
		}
	}

	logger.Debug("batch_reserves_algebra: completed",
		logger.Int("requested", len(targets)),
		logger.Int("succeeded", countResults(targets, out)),
	)
}

// batchGetReservesLB fetches reserves for TraderJoe Liquidity Book v2.1/v2.2 pools.
// Two-pass approach:
//
//	Pass 1: getReserves() + getActiveId() + getBinStep() for all pools.
//	Pass 2: getBin(id) for ±LBBinsRange bins around activeId (only for pools with non-zero reserves).
//
// This gives ACCURATE tradeable liquidity near the active price, not misleading total reserves.
func batchGetReservesLB(ctx context.Context, client *evm.EVMClient, targets []BatchTarget, batchSize int, out map[common.Address]*Reserves) {
	// Pass 1: getReserves + getActiveId + getBinStep
	calls := make([]evm.Multicall3Call, 0, len(targets)*3)
	for _, t := range targets {
		calls = append(calls,
			evm.Multicall3Call{Target: t.PoolAddr, AllowFailure: true, CallData: selectorGetReserves},
			evm.Multicall3Call{Target: t.PoolAddr, AllowFailure: true, CallData: selectorGetActiveId},
			evm.Multicall3Call{Target: t.PoolAddr, AllowFailure: true, CallData: selectorGetBinStep},
		)
	}

	mcResults, err := evm.Multicall3Aggregate(ctx, client, calls, batchSize)
	if err != nil {
		logger.Warn("batch_reserves_lb: pass1 multicall failed",
			logger.Int("pools", len(targets)),
			logger.Err(err),
		)
		return
	}

	now := time.Now()

	// Track pools with valid data for pass 2
	type lbPoolInfo struct {
		targetIdx   int
		activeId    uint32
		binStep     uint16
		binsPerSide int
		swapped     bool // true if our Token0 > Token1 (reversed from on-chain)
	}
	var validPools []lbPoolInfo

	for i, t := range targets {
		resIdx := i * 3
		aidIdx := i*3 + 1
		bsIdx := i*3 + 2

		if bsIdx >= len(mcResults) {
			continue
		}

		rRes := mcResults[resIdx]
		rAid := mcResults[aidIdx]
		rBs := mcResults[bsIdx]

		// getReserves() returns 2 words (uint128, uint128) = 64 bytes
		if !rRes.Success || len(rRes.ReturnData) < 64 {
			continue
		}
		// getActiveId() returns 1 word (uint24 padded) = 32 bytes
		if !rAid.Success || len(rAid.ReturnData) < 32 {
			continue
		}

		reserveX := new(big.Int).SetBytes(rRes.ReturnData[0:32])
		reserveY := new(big.Int).SetBytes(rRes.ReturnData[32:64])
		activeId := new(big.Int).SetBytes(rAid.ReturnData[0:32])

		// getBinStep — use on-chain value if available, otherwise fallback to target.Fee
		binStep := uint16(t.Fee)
		if rBs.Success && len(rBs.ReturnData) >= 32 {
			binStep = uint16(new(big.Int).SetBytes(rBs.ReturnData[0:32]).Uint64())
		}

		swapped := bytes.Compare(t.Token0.Bytes(), t.Token1.Bytes()) > 0

		// LB reserveX corresponds to tokenX (on-chain token0, lower address).
		// If our Token0 > Token1, swap reserves to match our ordering.
		r0, r1 := reserveX, reserveY
		if swapped {
			r0, r1 = r1, r0
		}

		out[t.PoolAddr] = &Reserves{
			Token0:      t.Token0,
			Token1:      t.Token1,
			Reserve0:    r0,
			Reserve1:    r1,
			PairAddress: t.PoolAddr,
			Fee:         int(binStep),
			ActiveId:    activeId,
			BinStep:     binStep,
			IsLB:        true,
			Timestamp:   now,
		}

		// Only do pass 2 for pools with non-zero reserves and valid activeId
		if (reserveX.Sign() > 0 || reserveY.Sign() > 0) && activeId.Sign() > 0 {
			validPools = append(validPools, lbPoolInfo{
				targetIdx:   i,
				activeId:    uint32(activeId.Uint64()),
				binStep:     binStep,
				binsPerSide: lbBinsPerSide(binStep),
				swapped:     swapped,
			})
		}
	}

	pass1Count := countResults(targets, out)
	logger.Debug("batch_reserves_lb: pass1 completed",
		logger.Int("requested", len(targets)),
		logger.Int("succeeded", pass1Count),
		logger.Int("valid_for_bins", len(validPools)),
	)

	// Pass 2: getBin for ±LBBinsRange bins around activeId
	if len(validPools) == 0 {
		return
	}

	// Build getBin calls with adaptive bins per pool (based on binStep)
	totalBinCalls := 0
	for _, p := range validPools {
		totalBinCalls += 2*p.binsPerSide + 1
	}
	binCalls := make([]evm.Multicall3Call, 0, totalBinCalls)
	// Track where each pool's results start in the flat array
	poolCallOffsets := make([]int, len(validPools))
	callIdx := 0
	for pi, p := range validPools {
		poolCallOffsets[pi] = callIdx
		t := targets[p.targetIdx]
		for offset := -p.binsPerSide; offset <= p.binsPerSide; offset++ {
			binId := int64(p.activeId) + int64(offset)
			if binId < 0 {
				binId = 0
			}
			// ABI-encode: selector(4) + uint24 padded to 32 bytes
			callData := make([]byte, 36)
			copy(callData[:4], selectorGetBin)
			binIdBig := new(big.Int).SetInt64(binId)
			b := binIdBig.Bytes()
			copy(callData[36-len(b):], b) // right-aligned
			binCalls = append(binCalls, evm.Multicall3Call{
				Target:       t.PoolAddr,
				AllowFailure: true,
				CallData:     callData,
			})
			callIdx++
		}
	}

	binResults, err := evm.Multicall3Aggregate(ctx, client, binCalls, batchSize)
	if err != nil {
		logger.Warn("batch_reserves_lb: pass2 (getBin) multicall failed",
			logger.Int("pools", len(validPools)),
			logger.Int("bin_calls", len(binCalls)),
			logger.Err(err),
		)
		return // Pass 1 results are still in out, just without bin-level data
	}

	// Parse bin results and sum reserves for each pool
	binsPopulated := 0
	for pi, p := range validPools {
		t := targets[p.targetIdx]
		sumX := new(big.Int)
		sumY := new(big.Int)
		nonZeroBins := 0
		binsCount := 2*p.binsPerSide + 1
		startIdx := poolCallOffsets[pi]
		for bi := 0; bi < binsCount; bi++ {
			idx := startIdx + bi
			if idx >= len(binResults) {
				break
			}
			r := binResults[idx]
			// getBin returns (uint128 binReserveX, uint128 binReserveY) = 64 bytes
			if !r.Success || len(r.ReturnData) < 64 {
				continue
			}
			binReserveX := new(big.Int).SetBytes(r.ReturnData[0:32])
			binReserveY := new(big.Int).SetBytes(r.ReturnData[32:64])
			if binReserveX.Sign() > 0 || binReserveY.Sign() > 0 {
				nonZeroBins++
			}
			sumX.Add(sumX, binReserveX)
			sumY.Add(sumY, binReserveY)
		}

		// Swap if our token ordering is reversed from on-chain
		if p.swapped {
			sumX, sumY = sumY, sumX
		}

		// Update the existing Reserves entry with active-bin data
		res := out[t.PoolAddr]
		if res != nil {
			res.ActiveBinReserve0 = sumX
			res.ActiveBinReserve1 = sumY
			binsPopulated++
		}
	}

	logger.Info("batch_reserves_lb: pass2 (getBin) completed",
		logger.Int("pools_with_bins", binsPopulated),
		logger.Int("total_bin_calls", totalBinCalls),
	)
}

// countResults counts how many of the given targets have results in the map.
func countResults(targets []BatchTarget, out map[common.Address]*Reserves) int {
	count := 0
	for _, t := range targets {
		if _, ok := out[t.PoolAddr]; ok {
			count++
		}
	}
	return count
}
