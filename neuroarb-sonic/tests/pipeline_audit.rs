//! Pipeline Audit Tests — verify the FULL arb pipeline works end-to-end.
//!
//! These tests compare off-chain math vs on-chain simulation, verify events
//! trigger correctly, check for missed opportunities, and validate the complete
//! flash loan → swap → profit cycle.
//!
//! Run: INTEGRATION=1 cargo test --test pipeline_audit -- --nocapture 2>&1 | head -500

use alloy::primitives::{address, Address, Bytes, U256};
use alloy::providers::{DynProvider, Provider, ProviderBuilder};
use alloy::rpc::types::{Filter, TransactionRequest};
use alloy::sol;
use alloy::sol_types::SolCall;
use eyre::Result;
use std::collections::HashMap;
use std::time::{SystemTime, UNIX_EPOCH};

// ABI

sol! {
    // Contract reads
    function getPoolCount() external view returns (uint256);
    struct ContractPoolInfo {
        address pool;
        uint8 poolType;
        address token0;
        address token1;
        uint32 fee;
        int24 tickSpacing;
        bool active;
        uint16 binStep;
    }
    function getPoolBatch(uint256[] calldata indices) external view returns (ContractPoolInfo[] memory);
    struct ContractReserveData {
        uint256 poolIndex;
        bool success;
        uint112 reserve0;
        uint112 reserve1;
        uint160 sqrtPriceX96;
        int24 tick;
        uint128 liquidity;
        uint16 binStep;
    }
    function scanReserves(uint256[] calldata indices) external view returns (ContractReserveData[] memory);

    // Route simulation
    struct SwapStep {
        uint256 poolIndex;
        bool zeroForOne;
        uint256 amountOutMin;
    }
    function simulateRoute(SwapStep[] calldata steps, uint256 startAmount) external view returns (uint256);

    // Execution simulation
    struct ArbParams {
        address flashToken;
        uint256 flashAmount;
        SwapStep[] steps;
        uint256 minProfit;
        uint256 deadline;
        uint8 flashSource;
        address flashPool;
        uint256 flashFeeBps;
    }
    function executeWithoutCheck(ArbParams calldata params) external returns (uint256 profit);
    function owner() external view returns (address);

    // Direct pool reads (bypass contract)
    function getReserves() external view returns (uint112 reserve0, uint112 reserve1, uint32 blockTimestampLast);
    function slot0() external view returns (uint160 sqrtPriceX96, int24 tick, uint16 observationIndex, uint16 observationCardinality, uint16 observationCardinalityNext, uint8 feeProtocol, bool unlocked);
    function liquidity() external view returns (uint128);
    function balanceOf(address account) external view returns (uint256);
    function globalState() external view returns (uint160 price, int24 tick, uint16 prevInitedTick, uint8 pluginConfig, uint16 communityFee, bool unlocked);
    function getAmountOut(uint256 amountIn, address tokenIn) external view returns (uint256);
}

const CONTRACT: Address = address!("56c87Dc06e5303563081C1F30D59071f3193C1aD");
const BEETS: Address = address!("BA12222222228d8Ba445958a75a0704d566BF2C8");
const WS: Address = address!("039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38");

fn skip() -> bool {
    std::env::var("INTEGRATION").is_err()
}

async fn prov() -> DynProvider {
    ProviderBuilder::new()
        .connect_http("http://127.0.0.1:18545".parse().unwrap())
        .erased()
}

async fn call(p: &DynProvider, to: Address, data: Vec<u8>) -> Result<Bytes> {
    Ok(
        p.call(TransactionRequest::default().to(to).input(data.into()))
            .await?,
    )
}

#[tokio::test]
async fn test_reserve_accuracy_v2_vs_direct() {
    if skip() {
        return;
    }
    let p = prov().await;

    // Load first 500 pools, find V2 with liquidity
    let pools = load_pools(&p, 0, 500).await;
    let mut tested = 0;
    let mut mismatches = 0;

    for (idx, pool) in &pools {
        if pool.poolType != 0 || !pool.active {
            continue;
        } // V2 only

        // Contract scanReserves
        let contract_res = scan_reserve(&p, *idx).await;
        if !contract_res.0 {
            continue;
        } // scan failed

        // Direct pool.getReserves()
        let direct = call(&p, pool.pool, getReservesCall {}.abi_encode()).await;
        if direct.is_err() {
            continue;
        }
        let direct = direct.unwrap();
        if direct.len() < 96 {
            continue;
        }

        let dr0 = U256::from_be_slice(&direct[0..32]).to::<u128>() as u64;
        let dr1 = U256::from_be_slice(&direct[32..64]).to::<u128>() as u64;

        let cr0 = contract_res.1 as u64;
        let cr1 = contract_res.2 as u64;

        if cr0 == 0 && cr1 == 0 {
            continue;
        }
        tested += 1;

        // Allow 0.01% tolerance (rounding)
        let diff0 = if cr0 > dr0 { cr0 - dr0 } else { dr0 - cr0 };
        let diff1 = if cr1 > dr1 { cr1 - dr1 } else { dr1 - cr1 };
        let tol0 = dr0 / 10000 + 1;
        let tol1 = dr1 / 10000 + 1;

        if diff0 > tol0 || diff1 > tol1 {
            mismatches += 1;
            println!(
                "  ❌ Pool[{}] ({:?}): contract=({},{}) direct=({},{})",
                idx, pool.pool, cr0, cr1, dr0, dr1
            );
        }

        if tested >= 30 {
            break;
        }
    }

    println!(
        "V2 reserve accuracy: {} tested, {} mismatches",
        tested, mismatches
    );
    assert_eq!(mismatches, 0, "Reserve mismatches found!");
}

// TEST 2: V3 reserve accuracy — sqrtPrice + liquidity match

#[tokio::test]
async fn test_reserve_accuracy_v3_vs_direct() {
    if skip() {
        return;
    }
    let p = prov().await;

    let pools = load_pools(&p, 0, 500).await;
    let mut tested = 0;
    let mut mismatches = 0;

    for (idx, pool) in &pools {
        if pool.poolType != 1 || !pool.active {
            continue;
        } // V3 only

        let contract_res = scan_reserve(&p, *idx).await;
        if !contract_res.0 {
            continue;
        }

        // Direct slot0() + liquidity()
        let slot0_res = call(&p, pool.pool, slot0Call {}.abi_encode()).await;
        let liq_res = call(&p, pool.pool, liquidityCall {}.abi_encode()).await;
        if slot0_res.is_err() || liq_res.is_err() {
            continue;
        }

        let slot0_data = slot0_res.unwrap();
        let liq_data = liq_res.unwrap();
        if slot0_data.len() < 64 || liq_data.len() < 32 {
            continue;
        }

        let direct_sqrt = U256::from_be_slice(&slot0_data[0..32]);
        let direct_liq = U256::from_be_slice(&liq_data[0..32]).to::<u128>();

        let contract_sqrt = U256::from(contract_res.3);
        let contract_liq = contract_res.4;

        if direct_sqrt.is_zero() {
            continue;
        }
        tested += 1;

        if contract_sqrt != direct_sqrt || contract_liq != direct_liq {
            mismatches += 1;
            println!(
                "  ❌ V3 Pool[{}] ({:?}): sqrtP contract={} direct={}, liq contract={} direct={}",
                idx, pool.pool, contract_sqrt, direct_sqrt, contract_liq, direct_liq
            );
        }

        if tested >= 20 {
            break;
        }
    }

    println!(
        "V3 reserve accuracy: {} tested, {} mismatches",
        tested, mismatches
    );
    assert_eq!(mismatches, 0, "V3 reserve mismatches found!");
}

#[tokio::test]
async fn test_v2_math_vs_contract() {
    if skip() {
        return;
    }
    let p = prov().await;

    let pools = load_pools(&p, 0, 500).await;
    let mut tested = 0;
    let mut mismatches = 0;

    for (idx, pool) in &pools {
        if pool.poolType != 0 || !pool.active {
            continue;
        }

        let res = scan_reserve(&p, *idx).await;
        if !res.0 || res.1 == 0 || res.2 == 0 {
            continue;
        }

        let r0 = U256::from(res.1);
        let r1 = U256::from(res.2);

        // Test swap: 1% of reserve0 → token1
        let amount_in = r0 / U256::from(100);
        if amount_in.is_zero() {
            continue;
        }

        // Off-chain V2 formula: amountOut = (amountIn * (10000 - fee) * rOut) / (rIn * 10000 + amountIn * (10000 - fee))
        let fee = if pool.fee > 0 { pool.fee as u64 } else { 20 }; // default 20 bps
        let amount_in_after_fee = amount_in * U256::from(10000 - fee);
        let numerator = amount_in_after_fee * r1;
        let denominator = r0 * U256::from(10000u64) + amount_in_after_fee;
        let offchain_out = numerator / denominator;

        // On-chain simulateRoute
        let onchain_out = simulate_route(&p, *idx, true, amount_in).await;

        if offchain_out.is_zero() && onchain_out.is_zero() {
            continue;
        }
        tested += 1;

        // Allow 0.1% tolerance
        let diff = if offchain_out > onchain_out {
            offchain_out - onchain_out
        } else {
            onchain_out - offchain_out
        };
        let tolerance = offchain_out / U256::from(1000) + U256::from(1);

        if diff > tolerance {
            mismatches += 1;
            println!(
                "  ❌ Pool[{}] fee={}bps: offchain={} onchain={} diff={}",
                idx, fee, offchain_out, onchain_out, diff
            );
        }

        if tested >= 30 {
            break;
        }
    }

    println!(
        "V2 math accuracy: {} tested, {} mismatches",
        tested, mismatches
    );
    assert_eq!(
        mismatches, 0,
        "V2 math mismatches — off-chain formula wrong!"
    );
}

#[tokio::test]
async fn test_find_arb_opportunities() {
    if skip() {
        return;
    }
    let p = prov().await;

    let pools = load_pools(&p, 0, 3000).await;

    // Group pools by token pair
    let mut pair_pools: HashMap<(Address, Address), Vec<(u64, ContractPoolInfo)>> = HashMap::new();
    for (idx, pool) in &pools {
        if !pool.active {
            continue;
        }
        let key = if pool.token0 < pool.token1 {
            (pool.token0, pool.token1)
        } else {
            (pool.token1, pool.token0)
        };
        pair_pools
            .entry(key)
            .or_default()
            .push((*idx, pool.clone()));
    }

    let multi_pool_pairs: Vec<_> = pair_pools.iter().filter(|(_, v)| v.len() >= 2).collect();

    println!("Pairs with 2+ pools: {}", multi_pool_pairs.len());

    let mut opportunities = 0;
    let mut tested_pairs = 0;
    let mut sim_failures = 0;

    for ((t0, _t1), pool_list) in &multi_pool_pairs {
        if tested_pairs >= 50 {
            break;
        }

        // Try every pair combination
        for i in 0..pool_list.len() {
            for j in (i + 1)..pool_list.len() {
                let (idx_a, pool_a) = &pool_list[i];
                let (idx_b, pool_b) = &pool_list[j];

                // Get reserves for both
                let res_a = scan_reserve(&p, *idx_a).await;
                let res_b = scan_reserve(&p, *idx_b).await;
                if !res_a.0 || !res_b.0 {
                    continue;
                }

                // Determine which pool has wS-like token and pick good amounts
                let a_token0_is_key = pool_a.token0 == *t0;
                let b_token0_is_key = pool_b.token0 == *t0;

                // Use the smaller reserve to size the test
                let reserve_a_in = if a_token0_is_key {
                    res_a.1 as u128
                } else {
                    res_a.2 as u128
                };
                let reserve_b_in = if b_token0_is_key {
                    res_b.2 as u128
                } else {
                    res_b.1 as u128
                };

                if reserve_a_in == 0 || reserve_b_in == 0 {
                    continue;
                }

                let test_amount = U256::from(reserve_a_in.min(reserve_b_in) / 100); // 1%
                if test_amount < U256::from(1000) {
                    continue;
                }

                tested_pairs += 1;

                // Route: pool_a (t0→t1) → pool_b (t1→t0)
                let zfo_a = a_token0_is_key;
                let zfo_b = !b_token0_is_key;

                let out = simulate_2hop(&p, *idx_a, zfo_a, *idx_b, zfo_b, test_amount).await;

                if out.is_none() {
                    sim_failures += 1;
                    continue;
                }
                let out = out.unwrap();

                if out > test_amount {
                    let profit = out - test_amount;
                    let profit_pct = profit * U256::from(10000) / test_amount;
                    let type_a = pool_type_name(pool_a.poolType);
                    let type_b = pool_type_name(pool_b.poolType);

                    println!(
                        "  ⚡ ARB: [{} {}] → [{} {}] profit={} ({}.{}%)",
                        idx_a,
                        type_a,
                        idx_b,
                        type_b,
                        profit,
                        profit_pct / U256::from(100),
                        profit_pct % U256::from(100)
                    );
                    opportunities += 1;
                }
            }
        }
    }

    println!(
        "\nArb scan: {} pairs tested, {} opportunities, {} sim failures",
        tested_pairs, opportunities, sim_failures
    );
}

// TEST 5: Full executeWithoutCheck — real flash loan simulation

#[tokio::test]
async fn test_full_execution_simulation() {
    if skip() {
        return;
    }
    let p = prov().await;

    let pools = load_pools(&p, 0, 3000).await;

    // Find 2-hop routes with profit via simulateRoute
    let mut pair_pools: HashMap<(Address, Address), Vec<(u64, ContractPoolInfo)>> = HashMap::new();
    for (idx, pool) in &pools {
        if !pool.active {
            continue;
        }
        // Only pools with wS (most liquid for flash)
        if pool.token0 != WS && pool.token1 != WS {
            continue;
        }
        let other = if pool.token0 == WS {
            pool.token1
        } else {
            pool.token0
        };
        pair_pools
            .entry((WS, other))
            .or_default()
            .push((*idx, pool.clone()));
    }

    let multi: Vec<_> = pair_pools.iter().filter(|(_, v)| v.len() >= 2).collect();
    println!("wS pairs with 2+ pools: {}", multi.len());

    let owner_res = call(&p, CONTRACT, ownerCall {}.abi_encode()).await.unwrap();
    let owner = Address::from_slice(&owner_res[12..32]);

    let mut exec_success = 0;
    let mut exec_reverts = 0;
    let mut tested = 0;

    for ((_ws, _other), pool_list) in &multi {
        if tested >= 20 {
            break;
        }

        for i in 0..pool_list.len() {
            for j in (i + 1)..pool_list.len() {
                if tested >= 20 {
                    break;
                }
                let (idx_a, pool_a) = &pool_list[i];
                let (idx_b, pool_b) = &pool_list[j];

                let res_a = scan_reserve(&p, *idx_a).await;
                let res_b = scan_reserve(&p, *idx_b).await;
                if !res_a.0 || !res_b.0 {
                    continue;
                }

                // Direction: wS → other via pool_a, other → wS via pool_b
                let zfo_a = pool_a.token0 == WS;
                let zfo_b = pool_b.token0 != WS;

                // Flash amount: small (100 wS = ~$4)
                let flash = U256::from(100_000_000_000_000_000_000u128); // 100 wS

                // First check via simulateRoute
                let sim_out = simulate_2hop(&p, *idx_a, zfo_a, *idx_b, zfo_b, flash).await;
                if sim_out.is_none() {
                    continue;
                }
                let sim_out = sim_out.unwrap();

                tested += 1;
                let type_a = pool_type_name(pool_a.poolType);
                let type_b = pool_type_name(pool_b.poolType);

                if sim_out <= flash {
                    // Not profitable — try executeWithoutCheck anyway to see what happens
                    let loss_pct = (flash - sim_out) * U256::from(10000) / flash;
                    if loss_pct > U256::from(500) {
                        continue;
                    } // >5% loss, skip
                }

                // Full executeWithoutCheck
                let deadline = SystemTime::now()
                    .duration_since(UNIX_EPOCH)
                    .unwrap()
                    .as_secs()
                    + 300;
                let steps = vec![
                    SwapStep {
                        poolIndex: U256::from(*idx_a),
                        zeroForOne: zfo_a,
                        amountOutMin: U256::ZERO,
                    },
                    SwapStep {
                        poolIndex: U256::from(*idx_b),
                        zeroForOne: zfo_b,
                        amountOutMin: U256::ZERO,
                    },
                ];
                let params = ArbParams {
                    flashToken: WS,
                    flashAmount: flash,
                    steps,
                    minProfit: U256::ZERO,
                    deadline: U256::from(deadline),
                    flashSource: 0, // BEETS
                    flashPool: BEETS,
                    flashFeeBps: U256::ZERO,
                };

                let calldata = executeWithoutCheckCall { params }.abi_encode();
                let tx = TransactionRequest::default()
                    .from(owner)
                    .to(CONTRACT)
                    .input(calldata.into())
                    .gas_limit(5_000_000);

                match p.call(tx).await {
                    Ok(result) => {
                        let profit = U256::from_be_slice(&result[..32]);
                        let profit_ws = profit.to::<u128>() as f64 / 1e18;
                        exec_success += 1;

                        let sim_vs_exec = if sim_out > flash {
                            format!("sim_profit={} exec_profit={}", sim_out - flash, profit)
                        } else {
                            format!("sim_loss={} exec_profit={}", flash - sim_out, profit)
                        };

                        if profit > U256::ZERO {
                            println!(
                                "  ✅ [{} {}]→[{} {}] flash=100wS profit={:.6}wS (${:.4}) {}",
                                idx_a,
                                type_a,
                                idx_b,
                                type_b,
                                profit_ws,
                                profit_ws * 0.04,
                                sim_vs_exec
                            );
                        } else {
                            println!(
                                "  ✅ [{} {}]→[{} {}] executed OK but profit=0 {}",
                                idx_a, type_a, idx_b, type_b, sim_vs_exec
                            );
                        }
                    }
                    Err(e) => {
                        exec_reverts += 1;
                        let err = e.to_string();
                        let reason = parse_revert(&err);
                        println!(
                            "  ❌ [{} {}]→[{} {}] REVERT: {} (sim_out={})",
                            idx_a, type_a, idx_b, type_b, reason, sim_out
                        );
                    }
                }
            }
        }
    }

    println!(
        "\nFull execution test: {} tested, {} success, {} reverts",
        tested, exec_success, exec_reverts
    );
    if tested > 0 {
        let success_rate = exec_success * 100 / tested;
        println!("Success rate: {}%", success_rate);
        if success_rate < 50 {
            println!("⚠️  LOW SUCCESS RATE — contract may have issues with some pool types");
        }
    }
}

#[tokio::test]
async fn test_recent_events_coverage() {
    if skip() {
        return;
    }
    let p = prov().await;

    let block = p.get_block_number().await.unwrap();
    let from_block = block - 100; // Last 100 blocks (~50 seconds on Sonic)

    // Sync event topic (V2/Solidly)
    let sync_topic = alloy::primitives::b256!(
        "1c411e9a96e071241c2f21f7726b17ae89e3cab4c78be50e062b03a9fffbbad1"
    );
    // Swap V3 topic
    let swap_v3_topic = alloy::primitives::b256!(
        "c42079f94a6350d7e6235f29174924f928cc2ac818eb64fed8004e115fbcca67"
    );

    let sync_filter = Filter::new()
        .from_block(from_block)
        .to_block(block)
        .event_signature(sync_topic);

    let swap_filter = Filter::new()
        .from_block(from_block)
        .to_block(block)
        .event_signature(swap_v3_topic);

    let sync_logs = p.get_logs(&sync_filter).await.unwrap_or_default();
    let swap_logs = p.get_logs(&swap_filter).await.unwrap_or_default();

    println!("Last 100 blocks ({}-{}):", from_block, block);
    println!("  Sync events (V2/Solidly): {}", sync_logs.len());
    println!("  Swap events (V3): {}", swap_logs.len());

    // Count unique pools
    let mut sync_pools: HashMap<Address, u32> = HashMap::new();
    for log in &sync_logs {
        *sync_pools.entry(log.address()).or_default() += 1;
    }
    let mut swap_pools: HashMap<Address, u32> = HashMap::new();
    for log in &swap_logs {
        *swap_pools.entry(log.address()).or_default() += 1;
    }

    println!(
        "  Unique V2/Solidly pools with activity: {}",
        sync_pools.len()
    );
    println!("  Unique V3 pools with activity: {}", swap_pools.len());

    // Check: are these pools registered in our contract?
    let registered = load_pools(&p, 0, 3000).await;
    let registered_addrs: HashMap<Address, u64> =
        registered.iter().map(|(idx, p)| (p.pool, *idx)).collect();

    let mut registered_sync = 0;
    let mut unregistered_sync = 0;
    for (addr, count) in &sync_pools {
        if registered_addrs.contains_key(addr) {
            registered_sync += 1;
        } else if *count >= 3 {
            // only flag pools with 3+ events (not noise)
            unregistered_sync += 1;
        }
    }

    let mut registered_swap = 0;
    let mut unregistered_swap = 0;
    for (addr, count) in &swap_pools {
        if registered_addrs.contains_key(addr) {
            registered_swap += 1;
        } else if *count >= 3 {
            unregistered_swap += 1;
        }
    }

    println!(
        "\n  V2/Solidly: {} registered, {} UNREGISTERED (active but not in contract)",
        registered_sync, unregistered_sync
    );
    println!(
        "  V3: {} registered, {} UNREGISTERED",
        registered_swap, unregistered_swap
    );

    if sync_logs.is_empty() && swap_logs.is_empty() {
        println!(
            "  ⚠️  NO EVENTS in last 100 blocks — chain may be idle or event subscription broken"
        );
    }

    // Top 5 most active unregistered pools (missed opportunities!)
    let mut all_unregistered: Vec<(Address, u32, &str)> = Vec::new();
    for (addr, count) in &sync_pools {
        if !registered_addrs.contains_key(addr) && *count >= 3 {
            all_unregistered.push((*addr, *count, "V2/Solidly"));
        }
    }
    for (addr, count) in &swap_pools {
        if !registered_addrs.contains_key(addr) && *count >= 3 {
            all_unregistered.push((*addr, *count, "V3"));
        }
    }
    all_unregistered.sort_by(|a, b| b.1.cmp(&a.1));

    if !all_unregistered.is_empty() {
        println!("\n  ⚠️  Top unregistered active pools (MISSED by bot):");
        for (addr, count, ptype) in all_unregistered.iter().take(10) {
            println!("    {:?} ({}) — {} events", addr, ptype, count);
        }
    }

    assert!(
        sync_logs.len() + swap_logs.len() > 0,
        "No swap events at all — something is wrong"
    );
}

// TEST 7: Solidly pool accuracy — getAmountOut vs contract sim

#[tokio::test]
async fn test_solidly_accuracy() {
    if skip() {
        return;
    }
    let p = prov().await;

    let pools = load_pools(&p, 0, 1000).await;
    let mut tested = 0;
    let mut mismatches = 0;

    for (idx, pool) in &pools {
        if pool.poolType != 2 || !pool.active {
            continue;
        } // Solidly only

        let res = scan_reserve(&p, *idx).await;
        if !res.0 || res.1 == 0 {
            continue;
        }

        // Direct pool.getAmountOut(amountIn, tokenIn)
        let amount_in = U256::from(res.1) / U256::from(100); // 1% of reserve0
        if amount_in.is_zero() {
            continue;
        }

        let direct_call = getAmountOutCall {
            amountIn: amount_in,
            tokenIn: pool.token0,
        }
        .abi_encode();
        let direct_res = call(&p, pool.pool, direct_call).await;
        if direct_res.is_err() {
            continue;
        }
        let direct_out = U256::from_be_slice(&direct_res.unwrap()[..32]);

        // Contract simulateRoute
        let contract_out = simulate_route(&p, *idx, true, amount_in).await;

        if direct_out.is_zero() && contract_out.is_zero() {
            continue;
        }
        tested += 1;

        let diff = if direct_out > contract_out {
            direct_out - contract_out
        } else {
            contract_out - direct_out
        };
        let tolerance = direct_out / U256::from(100) + U256::from(1); // 1% tolerance

        if diff > tolerance {
            mismatches += 1;
            println!(
                "  ❌ Solidly[{}] ({:?}): direct={} contract={} diff={}",
                idx, pool.pool, direct_out, contract_out, diff
            );
        }

        if tested >= 20 {
            break;
        }
    }

    println!(
        "Solidly accuracy: {} tested, {} mismatches",
        tested, mismatches
    );
}

// TEST 8: Algebra (SwapX) pool accuracy

#[tokio::test]
async fn test_algebra_accuracy() {
    if skip() {
        return;
    }
    let p = prov().await;

    let pools = load_pools(&p, 0, 1500).await;
    let mut tested = 0;
    let mut zero_liq = 0;
    let mut sim_ok = 0;

    for (idx, pool) in &pools {
        if pool.poolType != 3 || !pool.active {
            continue;
        } // Algebra only

        let res = scan_reserve(&p, *idx).await;
        if !res.0 {
            continue;
        }
        if res.3 == 0 || res.4 == 0 {
            zero_liq += 1;
            continue;
        }

        // Try simulateRoute with small amount
        let amount = U256::from(1_000_000_000_000_000u128); // 0.001 token (18 dec)
        let out = simulate_route(&p, *idx, true, amount).await;
        tested += 1;

        if out > U256::ZERO {
            sim_ok += 1;
        } else {
            println!(
                "  ⚠️  Algebra[{}] sqrtP={} liq={} → sim returned 0",
                idx, res.3, res.4
            );
        }

        if tested >= 15 {
            break;
        }
    }

    println!(
        "Algebra pools: {} tested, {} sim_ok, {} zero_liquidity",
        tested, sim_ok, zero_liq
    );
    if tested > 0 && sim_ok == 0 {
        println!("  ❌ ALL Algebra simulations returned 0 — likely contract bug!");
    }
}

// HELPERS

async fn load_pools(p: &DynProvider, from: u64, count: u64) -> Vec<(u64, ContractPoolInfo)> {
    let mut result = Vec::new();
    for start in (from..from + count).step_by(200) {
        let end = (start + 200).min(from + count);
        let indices: Vec<U256> = (start..end).map(U256::from).collect();
        let data = getPoolBatchCall {
            indices: indices.clone(),
        }
        .abi_encode();
        match call(p, CONTRACT, data).await {
            Ok(res) => {
                if let Ok(decoded) = getPoolBatchCall::abi_decode_returns(&res) {
                    for (i, pool) in decoded.into_iter().enumerate() {
                        result.push((start + i as u64, pool));
                    }
                }
            }
            Err(_) => break,
        }
    }
    result
}

async fn scan_reserve(p: &DynProvider, idx: u64) -> (bool, u128, u128, u128, u128) {
    let data = scanReservesCall {
        indices: vec![U256::from(idx)],
    }
    .abi_encode();
    match call(p, CONTRACT, data).await {
        Ok(res) => {
            if let Ok(decoded) = scanReservesCall::abi_decode_returns(&res) {
                if let Some(r) = decoded.first() {
                    return (
                        r.success,
                        r.reserve0.to::<u128>(),
                        r.reserve1.to::<u128>(),
                        r.sqrtPriceX96.to::<u128>(),
                        r.liquidity as u128,
                    );
                }
            }
            (false, 0, 0, 0, 0)
        }
        Err(_) => (false, 0, 0, 0, 0),
    }
}

async fn simulate_route(p: &DynProvider, pool_idx: u64, zfo: bool, amount: U256) -> U256 {
    let steps = vec![SwapStep {
        poolIndex: U256::from(pool_idx),
        zeroForOne: zfo,
        amountOutMin: U256::ZERO,
    }];
    let data = simulateRouteCall {
        steps,
        startAmount: amount,
    }
    .abi_encode();
    match call(p, CONTRACT, data).await {
        Ok(res) => {
            if res.len() >= 32 {
                U256::from_be_slice(&res[..32])
            } else {
                U256::ZERO
            }
        }
        Err(_) => U256::ZERO,
    }
}

async fn simulate_2hop(
    p: &DynProvider,
    idx_a: u64,
    zfo_a: bool,
    idx_b: u64,
    zfo_b: bool,
    amount: U256,
) -> Option<U256> {
    let steps = vec![
        SwapStep {
            poolIndex: U256::from(idx_a),
            zeroForOne: zfo_a,
            amountOutMin: U256::ZERO,
        },
        SwapStep {
            poolIndex: U256::from(idx_b),
            zeroForOne: zfo_b,
            amountOutMin: U256::ZERO,
        },
    ];
    let data = simulateRouteCall {
        steps,
        startAmount: amount,
    }
    .abi_encode();
    match call(p, CONTRACT, data).await {
        Ok(res) if res.len() >= 32 => Some(U256::from_be_slice(&res[..32])),
        _ => None,
    }
}

fn pool_type_name(t: u8) -> &'static str {
    match t {
        0 => "V2",
        1 => "V3",
        2 => "Solidly",
        3 => "Algebra",
        4 => "LB",
        _ => "?",
    }
}

fn parse_revert(err: &str) -> String {
    if err.contains("c5fb504c") {
        return "GasPriceTooHigh".into();
    }
    if err.contains("82b42900") {
        return "Unauthorized".into();
    }
    if err.contains("ab35696f") {
        return "ContractPaused".into();
    }
    if err.contains("90b8ec18") {
        return "TransferFailed".into();
    }
    if err.contains("81ceff30") {
        return "SwapFailed".into();
    }
    if err.contains("ced0f98c") {
        return "InvalidCallbackCaller".into();
    }
    if err.contains("71815202") {
        return "PoolNotActive".into();
    }
    if err.contains("a932492f") {
        return "Solidly_K_invariant".into();
    }
    if err.contains("25f20c6d") {
        return "NoStepsProvided".into();
    }
    if err.contains("4e487b71") {
        return "Panic(overflow/div0)".into();
    }
    if err.len() > 100 {
        err[..100].to_string()
    } else {
        err.to_string()
    }
}
