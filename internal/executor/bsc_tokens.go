package executor

import (
	"math/big"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

//  BSC TOKENS — Well-known BSC token addresses, decimals, symbols, and price oracle
//
//  Pattern: Same as avalanche_graph.go token section.
//  Used by BSCGraph, BSCPoolSyncer, BSCOnchainExecutor.

// Well-known BSC token addresses
var (
	bscWBNB  = common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c") // WBNB
	bscUSDT  = common.HexToAddress("0x55d398326f99059fF775485246999027B3197955") // USDT (BSC-Peg)
	bscUSDC  = common.HexToAddress("0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d") // USDC (BSC-Peg)
	bscBUSD  = common.HexToAddress("0xe9e7CEA3DedcA5984780Bafc599bD69ADd087D56") // BUSD
	bscDAI   = common.HexToAddress("0x1AF3F329e8BE154074D8769D1FFa4eE058B1DBc3") // DAI (BSC-Peg)
	bscWETH  = common.HexToAddress("0x2170Ed0880ac9A755fd29B2688956BD959F933F8") // ETH (BSC-Peg)
	bscBTCB  = common.HexToAddress("0x7130d2A12B9BCbFAe4f2634d864A1Ee1Ce3Ead9c") // BTCB
	bscCAKE  = common.HexToAddress("0x0E09FaBB73Bd3Ade0a17ECC321fD13a19e81cE82") // CAKE
	bscXRP   = common.HexToAddress("0x1D2F0da169ceB9fC7B3144628dB156f3F6c60dBE") // XRP (BSC-Peg)
	bscADA   = common.HexToAddress("0x3EE2200Efb3400fAbB9AacF31297cBdD1d435D47") // ADA (BSC-Peg)
	bscDOT   = common.HexToAddress("0x7083609fCE4d1d8Dc0C979AAb8c869Ea2C873402") // DOT (BSC-Peg)
	bscLINK  = common.HexToAddress("0xF8A0BF9cF54Bb92F17374d9e9A321E6a111a51bD") // LINK (BSC-Peg)
	bscUNI   = common.HexToAddress("0xBf5140A22578168FD562DCcF235E5D43A02ce9B1") // UNI (BSC-Peg)
	bscDOGE  = common.HexToAddress("0xbA2aE424d960c26247Dd6c32edC70B295c744C43") // DOGE (BSC-Peg)
	bscFIL   = common.HexToAddress("0x0D8Ce2A99Bb6e3B7Db580eD848240e4a0F9aE153") // FIL (BSC-Peg)
	bscAAVE  = common.HexToAddress("0xfb6115445Bff7b52FeB98650C87f44907E58f802") // AAVE (BSC-Peg)
	bscTUSD  = common.HexToAddress("0x14016E85a25aeb13065688cAFB43044C2ef86784") // TUSD
	bscFRAX  = common.HexToAddress("0x90C97F71E18723b0Cf0dfa30ee176Ab653E89F40") // FRAX
	bscUSDDe = common.HexToAddress("0xd17479997F34dd9156Deef8F95A52D81D265be9c") // USDD
	bscTHE   = common.HexToAddress("0xF4C8E32EaDEC4BFe97E0F595AdD0f4450a863a11") // THE (Thena)

	// Additional high-TVL BSC tokens for expanded V3 discovery.
	// These tokens have significant PancakeSwap V3 / Uniswap V3 / Thena Fusion liquidity
	// but were missing from V3 pair enumeration, causing ~98% of V3 pools to be invisible.
	bscFLOKI   = common.HexToAddress("0xfb5B838b6cfEEdC2873aB27866079AC55363D37E") // FLOKI
	bscPEPE    = common.HexToAddress("0x25d887Ce7a35172C62FeBFD67a1856F20FaEbB00") // PEPE (BSC-Peg)
	bscSTG     = common.HexToAddress("0xB0D502E938ed5f4df2E681fE6E419ff29631d62b") // STG (Stargate)
	bscRDNT    = common.HexToAddress("0xf7DE7E8A6bd59ED41a4b5fe50278b3B7f31384dF") // RDNT (Radiant)
	bscWOM     = common.HexToAddress("0xAD6742A35fB341A9Cc6ad674738Dd8da98b94Fb1") // WOM (Wombat)
	bscLISTA   = common.HexToAddress("0xFceB31A79F71AC9CBDCF853519c1b12D379EdC46") // LISTA
	bscSLISBNB = common.HexToAddress("0xB0b84D294e0C75A6abe60171b70edEb2EFd14A1B") // slisBNB (Synclub staked BNB)
	bscBNBx    = common.HexToAddress("0x1bdd3Cf7F79cfB8EdbB955f20ad99211551BA275") // BNBx (Stader)
	bscMATIC   = common.HexToAddress("0xCC42724C6683B7E57334c4E856f4c9965ED682bD") // MATIC (BSC-Peg)
	bscSOL     = common.HexToAddress("0x570A5D26f7765Ecb712C0924E4De545B89fD43dF") // SOL (BSC-Peg)
	bscAVAX    = common.HexToAddress("0x1CE0c2827e2eF14D5C4f29a091d735A204794041") // AVAX (BSC-Peg)
	bscLTC     = common.HexToAddress("0x4338665CBB7B2485A8855A139b75D5e34AB0DB94") // LTC (BSC-Peg)
	bscATOM    = common.HexToAddress("0x0Eb3a705fc54725037CC9e008bDede697f62F335") // ATOM (BSC-Peg)
	bscINJ     = common.HexToAddress("0xa2B726B1145A4773F68cBA5755846550b21405fE") // INJ (BSC-Peg)
	bscTWT     = common.HexToAddress("0x4B0F1812e5Df2A09796481Ff14017e6005508003") // TWT (Trust Wallet)
	bscALPACA  = common.HexToAddress("0x8F0528cE5eF7B51152A59745bEfDD91D97091d2F") // ALPACA
	bscBSW     = common.HexToAddress("0x965F527D9159dCe6288a2219DB51fc6Eef120dD1") // BSW (BiSwap)
	bscSFP     = common.HexToAddress("0xD41FDb03Ba84762dD66a0af1a6C8540FF1ba5dfb") // SFP (SafePal)
	bscGMX     = common.HexToAddress("0xCeF5c9e4ed4cA46e1C2b0e1e9e3f26bC3666C0B0") // GMT (STEPN)
	bscLDO     = common.HexToAddress("0x986854779804799C1d68867F5E03e601E781e41b") // LDO (BSC-Peg)
	bscSNBNB   = common.HexToAddress("0xc2E9d07F66A89c44062459A47a0D2Dc038E4fb16") // snBNB (Synclub native BNB)
	bscFDUSD   = common.HexToAddress("0xc5f0f7b66764F6ec8C8Dff7BA683102295E16409") // FDUSD (First Digital USD)
)

// bscBaseTokens returns the base tokens used for graph construction.
// Routes are built through these tokens (e.g., A→WBNB→B, A→USDT→WBNB→B).
func bscBaseTokens() []common.Address {
	// DAI is not a base token on BSC because its liquidity is negligible; DAI pools
	// still pass through the graph as non-base edges.
	return []common.Address{
		bscWBNB,
		bscUSDT,
		bscUSDC,
		bscBUSD,
		bscWETH,
		bscBTCB,
		bscCAKE,
		bscXRP,
		bscADA,
		bscDOT,
		bscLINK,
		bscUNI,
		bscDOGE,
		bscFIL,
		bscAAVE,
		bscTUSD,
		bscFRAX,
		bscUSDDe,
		bscTHE,
	}
}

// bscTokenDecimals returns a map of well-known BSC token addresses to their decimals.
func bscTokenDecimals() map[common.Address]uint8 {
	return map[common.Address]uint8{
		bscWBNB:  18,
		bscUSDT:  18, // BSC USDT is 18 decimals (NOT 6 like ETH!)
		bscUSDC:  18, // BSC USDC is 18 decimals (NOT 6 like ETH!)
		bscBUSD:  18,
		bscDAI:   18,
		bscWETH:  18,
		bscBTCB:  18,
		bscCAKE:  18,
		bscXRP:   18,
		bscADA:   18,
		bscDOT:   18,
		bscLINK:  18,
		bscUNI:   18,
		bscDOGE:  8,
		bscFIL:   18,
		bscAAVE:  18,
		bscTUSD:  18,
		bscFRAX:  18,
		bscUSDDe: 18,
		bscTHE:   18,
	}
}

// bscTokenSymbols returns a map of well-known BSC token addresses to their symbols.
func bscTokenSymbols() map[common.Address]string {
	return map[common.Address]string{
		bscWBNB:  "WBNB",
		bscUSDT:  "USDT",
		bscUSDC:  "USDC",
		bscBUSD:  "BUSD",
		bscDAI:   "DAI",
		bscWETH:  "WETH",
		bscBTCB:  "BTCB",
		bscCAKE:  "CAKE",
		bscXRP:   "XRP",
		bscADA:   "ADA",
		bscDOT:   "DOT",
		bscLINK:  "LINK",
		bscUNI:   "UNI",
		bscDOGE:  "DOGE",
		bscFIL:   "FIL",
		bscAAVE:  "AAVE",
		bscTUSD:  "TUSD",
		bscFRAX:  "FRAX",
		bscUSDDe: "USDD",
		bscTHE:   "THE",
	}
}

// isBSCStablecoin returns true if the address is a known stablecoin on BSC.
func isBSCStablecoin(addr common.Address) bool {
	switch addr {
	case bscUSDT, bscUSDC, bscBUSD, bscDAI, bscTUSD, bscFRAX, bscUSDDe, bscFDUSD:
		return true
	}
	return false
}

// BSCPriceOracle calculates USD prices for BSC tokens from pool reserves.
// Updated every block by propagating prices through V2 pool reserves.
// Phase 1: stablecoins hardcoded at $1.
// Phase 2: any token paired with a stablecoin gets a direct USD price.
// Phase 3: any token paired with an already-priced token gets a derived price.
type BSCPriceOracle struct {
	mu                sync.RWMutex
	prices            map[common.Address]decimal.Decimal // token → USD price
	stableSet         map[common.Address]struct{}        // stablecoin lookup
	bootstrapBNBPrice decimal.Decimal                    // fallback from CoinGecko/state
}

// NewBSCPriceOracle creates a new price oracle with initial stablecoin prices.
func NewBSCPriceOracle() *BSCPriceOracle {
	stables := []common.Address{bscUSDT, bscUSDC, bscBUSD, bscDAI, bscTUSD, bscFRAX, bscUSDDe}
	stableSet := make(map[common.Address]struct{}, len(stables))
	prices := make(map[common.Address]decimal.Decimal, 32)
	one := decimal.NewFromInt(1)
	for _, s := range stables {
		stableSet[s] = struct{}{}
		prices[s] = one
	}
	return &BSCPriceOracle{
		prices:    prices,
		stableSet: stableSet,
	}
}

// GetPrice returns the USD price for a token. Returns zero if unknown.
func (po *BSCPriceOracle) GetPrice(token common.Address) decimal.Decimal {
	po.mu.RLock()
	defer po.mu.RUnlock()
	if p, ok := po.prices[token]; ok {
		return p
	}
	return decimal.Zero
}

// bscTokenDecimalsFor returns the decimals for a BSC token from the known decimals map.
// Returns 18 as default for unknown tokens (most BSC tokens are 18 decimals).
func bscTokenDecimalsFor(token common.Address) uint8 {
	if d, ok := knownBSCDecimals[token]; ok {
		return d
	}
	return 18
}

// decimalScale returns 10^dec as a decimal for normalizing raw reserves.
func decimalScale(dec uint8) decimal.Decimal {
	return decimal.New(1, int32(dec)) // 1 * 10^dec
}

// priceFromReserves calculates: price_unknown = (knownReserve / 10^knownDec) / (unknownReserve / 10^unknownDec) * knownPrice
// This correctly handles different decimals (e.g. DOGE=8, WBNB=18).
func priceFromReserves(knownReserve, unknownReserve *big.Int, knownDec, unknownDec uint8, knownPrice decimal.Decimal) decimal.Decimal {
	if unknownReserve == nil || unknownReserve.Sign() <= 0 || knownReserve == nil || knownReserve.Sign() <= 0 {
		return decimal.Zero
	}
	if knownPrice.IsZero() {
		return decimal.Zero
	}
	// normalizedKnown = knownReserve / 10^knownDec
	// normalizedUnknown = unknownReserve / 10^unknownDec
	// price = (normalizedKnown / normalizedUnknown) * knownPrice
	nk := decimal.NewFromBigInt(knownReserve, 0).Div(decimalScale(knownDec))
	nu := decimal.NewFromBigInt(unknownReserve, 0).Div(decimalScale(unknownDec))
	if nu.IsZero() {
		return decimal.Zero
	}
	return nk.Div(nu).Mul(knownPrice)
}

// DeriveAllPrices propagates USD prices through all V2 pool reserves.
// Called once per block from updatePriceOracle. Uses 2-pass propagation:
//
//	Pass 1: derive prices for tokens paired with stablecoins or already-priced tokens.
//	Pass 2: repeat to catch tokens only reachable via 2 hops (e.g. TOKEN/WBNB after WBNB got priced).
//
// For each pool, we pick the LARGEST liquidity source (by USD value of the known side)
// to avoid manipulation from tiny pools.
func (po *BSCPriceOracle) DeriveAllPrices(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
) {
	po.mu.Lock()
	defer po.mu.Unlock()

	// Track best (highest-liquidity) price per token to avoid using tiny pools
	type candidate struct {
		price  decimal.Decimal
		liqUSD decimal.Decimal // USD value of the known-side reserve
	}
	best := make(map[common.Address]candidate, 64)
	minLiqUSD := decimal.NewFromInt(500)    // $500 min liquidity to trust price
	maxPrice := decimal.NewFromInt(100_000) // $100K cap — anything higher is bad derivation

	// 2 passes: first pass prices tokens paired with stables/known,
	// second pass catches tokens only reachable through 1-hop intermediaries.
	for pass := 0; pass < 2; pass++ {
		for idx, pool := range pools {
			if pool == nil {
				continue
			}

			// Support V2 (0), V3 (1), Solidly (2), DODO (3)
			var r0, r1 *big.Int
			switch pool.PoolType {
			case 0, 2: // V2, Solidly
				res, ok := reserves[idx]
				if !ok || res == nil || res.Reserve0 == nil || res.Reserve1 == nil ||
					res.Reserve0.Sign() <= 0 || res.Reserve1.Sign() <= 0 {
					continue
				}
				r0, r1 = res.Reserve0, res.Reserve1
			case 1: // V3 — derive price from sqrtPriceX96
				res, ok := reserves[idx]
				if !ok || res == nil || res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 {
					continue
				}
				// price = (sqrtPriceX96 / 2^96)^2 = token1/token0 in raw units
				// Convert to virtual reserves for priceFromReserves compatibility:
				// r0 = scale0 * 2^192, r1 = sqr * scale1
				sqr := new(big.Int).Mul(res.SqrtPriceX96, res.SqrtPriceX96)
				scale0 := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(pool.Decimals0)), nil)
				scale1 := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(pool.Decimals1)), nil)
				q192 := new(big.Int).Lsh(big.NewInt(1), 192)
				r0 = new(big.Int).Mul(scale0, q192)
				r1 = new(big.Int).Mul(sqr, scale1)
				if r0.Sign() <= 0 || r1.Sign() <= 0 {
					continue
				}
			case 3: // DODO — base/quote in ReserveX/ReserveY
				res, ok := reserves[idx]
				if !ok || res == nil || res.ReserveX == nil || res.ReserveY == nil ||
					res.ReserveX.Sign() <= 0 || res.ReserveY.Sign() <= 0 {
					continue
				}
				r0, r1 = res.ReserveX, res.ReserveY
			default:
				continue
			}

			price0, has0 := po.prices[pool.Token0]
			price1, has1 := po.prices[pool.Token1]
			if has0 && price0.IsPositive() && has1 && price1.IsPositive() {
				continue // both already priced
			}
			if (!has0 || !price0.IsPositive()) && (!has1 || !price1.IsPositive()) {
				continue // neither side priced — can't derive
			}

			// Determine known and unknown sides
			var unknownToken common.Address
			var knownReserve, unknownReserve *big.Int
			var knownDec, unknownDec uint8
			var knownPrice decimal.Decimal

			if has0 && price0.IsPositive() {
				unknownToken = pool.Token1
				knownReserve, unknownReserve = r0, r1
				knownDec, unknownDec = pool.Decimals0, pool.Decimals1
				knownPrice = price0
			} else if has1 && price1.IsPositive() {
				unknownToken = pool.Token0
				knownReserve, unknownReserve = r1, r0
				knownDec, unknownDec = pool.Decimals1, pool.Decimals0
				knownPrice = price1
			} else {
				continue
			}

			// Never overwrite stablecoin anchor prices
			if _, isStable := po.stableSet[unknownToken]; isStable {
				continue
			}

			derived := priceFromReserves(knownReserve, unknownReserve, knownDec, unknownDec, knownPrice)
			if !derived.IsPositive() {
				continue
			}

			// Sanity: cap at $100K
			if derived.GreaterThan(maxPrice) {
				continue
			}

			// USD value of the known side = knownReserve_normalized * knownPrice
			liqUSD := decimal.NewFromBigInt(knownReserve, 0).Div(decimalScale(knownDec)).Mul(knownPrice)

			// Require minimum $1K liquidity
			if liqUSD.LessThan(minLiqUSD) {
				continue
			}

			if prev, exists := best[unknownToken]; !exists || liqUSD.GreaterThan(prev.liqUSD) {
				best[unknownToken] = candidate{price: derived, liqUSD: liqUSD}
			}
		}

		// Apply best candidates to prices after each pass
		for token, c := range best {
			po.prices[token] = c.price
		}
		// Clear candidates for next pass (so we re-evaluate with new prices)
		for k := range best {
			delete(best, k)
		}
	}
}

// SetPrice manually sets a token price.
func (po *BSCPriceOracle) SetPrice(token common.Address, price decimal.Decimal) {
	po.mu.Lock()
	defer po.mu.Unlock()
	po.prices[token] = price
}

// GetBNBPrice returns the current BNB price in USD.
// Falls back to bootstrapPrice (set from CoinGecko/state manager)
// if no pool-derived price is available yet, preventing $0 gas cost on first blocks.
func (po *BSCPriceOracle) GetBNBPrice() decimal.Decimal {
	price := po.GetPrice(bscWBNB)
	if price.IsPositive() {
		return price
	}
	po.mu.RLock()
	bp := po.bootstrapBNBPrice
	po.mu.RUnlock()
	return bp
}

// SetBootstrapBNBPrice sets the fallback BNB price from an external source
// (e.g. CoinGecko via state manager). Called during executor initialization
// and periodically updated from state.GetNativeTokenPrice("bsc").
func (po *BSCPriceOracle) SetBootstrapBNBPrice(price decimal.Decimal) {
	po.mu.Lock()
	defer po.mu.Unlock()
	po.bootstrapBNBPrice = price
}

// IsStablecoin returns true if the token is a known stablecoin.
func (po *BSCPriceOracle) IsStablecoin(token common.Address) bool {
	_, ok := po.stableSet[token]
	return ok
}
