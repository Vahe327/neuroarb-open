package streaming

import (
	"math/big"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// Well-known event signatures for DEX pools.
var (
	// Uniswap V2 / PancakeSwap / SushiSwap Sync(uint112,uint112)
	SyncEventSignature = crypto.Keccak256Hash([]byte("Sync(uint112,uint112)"))

	// Uniswap V2 Swap(address,uint256,uint256,uint256,uint256,address)
	SwapV2EventSignature = crypto.Keccak256Hash([]byte("Swap(address,uint256,uint256,uint256,uint256,address)"))

	// Uniswap V3 Swap(address,address,int256,int256,uint160,uint128,int24)
	SwapV3EventSignature = crypto.Keccak256Hash([]byte("Swap(address,address,int256,int256,uint160,uint128,int24)"))

	// TraderJoe LB v2.1/v2.2 Swap(address,address,uint24,bytes32,bytes32)
	// LB Swap events carry amountsIn and amountsOut as packed bytes32.
	SwapLBEventSignature = crypto.Keccak256Hash([]byte("Swap(address,address,uint24,bytes32,bytes32)"))
)

// DecodeSyncEvent decodes a Uniswap V2 Sync event log into reserves.
// Sync events are emitted on every reserve change (swap, mint, burn).
func DecodeSyncEvent(log *types.Log) (reserve0, reserve1 *big.Int, ok bool) {
	if len(log.Topics) < 1 || log.Topics[0] != SyncEventSignature {
		return nil, nil, false
	}

	if len(log.Data) < 64 {
		return nil, nil, false
	}

	reserve0 = new(big.Int).SetBytes(log.Data[:32])
	reserve1 = new(big.Int).SetBytes(log.Data[32:64])

	return reserve0, reserve1, true
}

// DecodeSwapV2Event decodes a Uniswap V2 Swap event.
// Returns amount0In, amount1In, amount0Out, amount1Out.
func DecodeSwapV2Event(log *types.Log) (amount0In, amount1In, amount0Out, amount1Out *big.Int, ok bool) {
	if len(log.Topics) < 1 || log.Topics[0] != SwapV2EventSignature {
		return nil, nil, nil, nil, false
	}

	if len(log.Data) < 128 {
		return nil, nil, nil, nil, false
	}

	amount0In = new(big.Int).SetBytes(log.Data[:32])
	amount1In = new(big.Int).SetBytes(log.Data[32:64])
	amount0Out = new(big.Int).SetBytes(log.Data[64:96])
	amount1Out = new(big.Int).SetBytes(log.Data[96:128])

	return amount0In, amount1In, amount0Out, amount1Out, true
}

// DecodeSwapV3Event decodes a Uniswap V3 Swap event.
// V3 Swap event: Swap(address sender, address recipient, int256 amount0, int256 amount1, uint160 sqrtPriceX96, uint128 liquidity, int24 tick)
// sender and recipient are indexed (in topics[1] and topics[2]).
// Data contains: amount0 (int256), amount1 (int256), sqrtPriceX96 (uint160), liquidity (uint128), tick (int24).
// Returns amount0, amount1 as signed big.Int values (negative = token left the pool = pool paid out).
func DecodeSwapV3Event(log *types.Log) (amount0, amount1 *big.Int, sqrtPriceX96 *big.Int, ok bool) {
	if len(log.Topics) < 1 || log.Topics[0] != SwapV3EventSignature {
		return nil, nil, nil, false
	}

	// Data layout: amount0 (32) + amount1 (32) + sqrtPriceX96 (32) + liquidity (32) + tick (32) = 160 bytes
	if len(log.Data) < 160 {
		return nil, nil, nil, false
	}

	// amount0 and amount1 are int256 (signed)
	amount0 = new(big.Int).SetBytes(log.Data[:32])
	if log.Data[0]&0x80 != 0 {
		// Negative two's complement: subtract 2^256
		amount0.Sub(amount0, new(big.Int).Lsh(big.NewInt(1), 256))
	}

	amount1 = new(big.Int).SetBytes(log.Data[32:64])
	if log.Data[32]&0x80 != 0 {
		amount1.Sub(amount1, new(big.Int).Lsh(big.NewInt(1), 256))
	}

	sqrtPriceX96 = new(big.Int).SetBytes(log.Data[64:96])

	return amount0, amount1, sqrtPriceX96, true
}

// DecodeSwapLBEvent decodes a TraderJoe LB v2.1/v2.2 Swap event.
// Event: Swap(address indexed sender, address indexed to, uint24 id, bytes32 amountsIn, bytes32 amountsOut)
// Topics: [sig, sender, to]
// Data: id (uint24, padded to 32 bytes) + amountsIn (bytes32) + amountsOut (bytes32)
//
// amountsIn/amountsOut are packed bytes32 where:
//
//	lower 128 bits = amountX (token X)
//	upper 128 bits = amountY (token Y)
//
// Returns amountXIn, amountYIn, amountXOut, amountYOut.
func DecodeSwapLBEvent(log *types.Log) (amountXIn, amountYIn, amountXOut, amountYOut *big.Int, ok bool) {
	if len(log.Topics) < 1 || log.Topics[0] != SwapLBEventSignature {
		return nil, nil, nil, nil, false
	}

	// Data layout: id (32) + amountsIn (32) + amountsOut (32) = 96 bytes
	if len(log.Data) < 96 {
		return nil, nil, nil, nil, false
	}

	// Mask for lower 128 bits
	mask128 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))

	// amountsIn at offset 32..64
	amountsIn := new(big.Int).SetBytes(log.Data[32:64])
	amountXIn = new(big.Int).And(amountsIn, mask128) // lower 128 bits
	amountYIn = new(big.Int).Rsh(amountsIn, 128)     // upper 128 bits

	// amountsOut at offset 64..96
	amountsOut := new(big.Int).SetBytes(log.Data[64:96])
	amountXOut = new(big.Int).And(amountsOut, mask128) // lower 128 bits
	amountYOut = new(big.Int).Rsh(amountsOut, 128)     // upper 128 bits

	return amountXIn, amountYIn, amountXOut, amountYOut, true
}

// IsRelevantLog returns true if the log contains a Sync or Swap event
// from one of the tracked factories/pools.
func IsRelevantLog(log *types.Log, trackedPools map[ethcommon.Address]bool) bool {
	if len(log.Topics) == 0 {
		return false
	}

	sig := log.Topics[0]
	if sig != SyncEventSignature && sig != SwapV2EventSignature && sig != SwapV3EventSignature && sig != SwapLBEventSignature {
		return false
	}

	if trackedPools != nil {
		return trackedPools[log.Address]
	}

	// If no specific pool filter, accept all known event types.
	return true
}

// LogToStreamEvent converts an Ethereum log to a StreamEvent.
// Returns nil if the log is not a recognized event.
func LogToStreamEvent(log *types.Log, chainName, dexName string) *StreamEvent {
	if len(log.Topics) == 0 {
		return nil
	}

	switch log.Topics[0] {
	case SyncEventSignature:
		reserve0, reserve1, ok := DecodeSyncEvent(log)
		if !ok {
			return nil
		}
		return &StreamEvent{
			Chain:     chainName,
			DEX:       dexName,
			Pool:      log.Address,
			Reserve0:  reserve0,
			Reserve1:  reserve1,
			BlockNum:  log.BlockNumber,
			TxHash:    log.TxHash,
			LogIndex:  log.Index,
			EventType: EventTypeSync,
		}

	case SwapV2EventSignature:
		_, _, _, _, ok := DecodeSwapV2Event(log)
		if !ok {
			return nil
		}
		// For swaps, we mainly care about the resulting reserves from the Sync event.
		// But we track swaps for activity metrics.
		return &StreamEvent{
			Chain:     chainName,
			DEX:       dexName,
			Pool:      log.Address,
			BlockNum:  log.BlockNumber,
			TxHash:    log.TxHash,
			LogIndex:  log.Index,
			EventType: EventTypeSwap,
		}

	case SwapV3EventSignature:
		// V3 Swap events carry amount0, amount1, and sqrtPriceX96.
		// We decode and return a swap event so it can be used for activity tracking
		// and reserve/price updates by downstream handlers.
		amount0, amount1, _, ok := DecodeSwapV3Event(log)
		if !ok {
			return nil
		}
		return &StreamEvent{
			Chain:     chainName,
			DEX:       dexName,
			Pool:      log.Address,
			Reserve0:  amount0, // V3: amount0 from swap (signed: positive = pool received)
			Reserve1:  amount1, // V3: amount1 from swap (signed: positive = pool received)
			BlockNum:  log.BlockNumber,
			TxHash:    log.TxHash,
			LogIndex:  log.Index,
			EventType: EventTypeSwap,
		}

	case SwapLBEventSignature:
		// TraderJoe LB Swap events carry amountXIn/Out and amountYIn/Out.
		// We decode and return a swap event for activity tracking.
		// Net amounts (in - out) give directional swap information for downstream handlers.
		amountXIn, amountYIn, amountXOut, amountYOut, ok := DecodeSwapLBEvent(log)
		if !ok {
			return nil
		}
		netX := new(big.Int).Sub(amountXIn, amountXOut)
		netY := new(big.Int).Sub(amountYIn, amountYOut)
		return &StreamEvent{
			Chain:     chainName,
			DEX:       dexName,
			Pool:      log.Address,
			Reserve0:  netX, // net tokenX flow (positive = pool received)
			Reserve1:  netY, // net tokenY flow (positive = pool received)
			BlockNum:  log.BlockNumber,
			TxHash:    log.TxHash,
			LogIndex:  log.Index,
			EventType: EventTypeSwap,
		}

	default:
		return nil
	}
}
