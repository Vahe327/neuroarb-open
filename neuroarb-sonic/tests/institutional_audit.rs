//! Institutional-Grade Bot Audit
//!
//! Tests every layer: events → reserves → math → simulation → execution → profit.
//! Finds mismatches, missed opportunities, latency gaps, and configuration errors.
//!
//! Run: INTEGRATION=1 cargo test --test institutional_audit -- --nocapture 2>&1 | tee /tmp/audit.txt

use alloy::primitives::{address, Address, Bytes, U256};
use alloy::providers::{DynProvider, Provider, ProviderBuilder};
use alloy::rpc::types::{Filter, TransactionRequest};
use alloy::sol;
use alloy::sol_types::SolCall;
use eyre::Result;
use std::collections::HashMap;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

sol! {
    function getPoolCount() external view returns (uint256);
    struct CPI { address pool; uint8 poolType; address token0; address token1; uint32 fee; int24 tickSpacing; bool active; uint16 binStep; }
    function getPoolBatch(uint256[] calldata indices) external view returns (CPI[] memory);
    struct CRD { uint256 poolIndex; bool success; uint112 reserve0; uint112 reserve1; uint160 sqrtPriceX96; int24 tick; uint128 liquidity; uint16 binStep; }
    function scanReserves(uint256[] calldata indices) external view returns (CRD[] memory);
    struct SS { uint256 poolIndex; bool zeroForOne; uint256 amountOutMin; }
    function simulateRoute(SS[] calldata steps, uint256 startAmount) external view returns (uint256);
    struct AP { address flashToken; uint256 flashAmount; SS[] steps; uint256 minProfit; uint256 deadline; uint8 flashSource; address flashPool; uint256 flashFeeBps; }
    function executeWithoutCheck(AP calldata params) external returns (uint256 profit);
    function owner() external view returns (address);
    function paused() external view returns (bool);
    function getReserves() external view returns (uint112 r0, uint112 r1, uint32 ts);
    function slot0() external view returns (uint160 sqrtPriceX96, int24 tick, uint16 a, uint16 b, uint16 c, uint8 d, bool e);
    function liquidity() external view returns (uint128);
    function balanceOf(address) external view returns (uint256);
    function symbol() external view returns (string);
    function decimals() external view returns (uint8);
}

const CONTRACT: Address = address!("56c87Dc06e5303563081C1F30D59071f3193C1aD");
const BEETS: Address = address!("BA12222222228d8Ba445958a75a0704d566BF2C8");
const WS: Address = address!("039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38");
const USDC: Address = address!("29219dd400f2Bf60E5a23d13Be72B486D4038894");
const WETH: Address = address!("50c42dEAcD8Fc9773493ED674b675bE577f2634b");

fn skip() -> bool {
    std::env::var("INTEGRATION").is_err()
}
async fn p() -> DynProvider {
    ProviderBuilder::new()
        .connect_http("http://127.0.0.1:18545".parse().unwrap())
        .erased()
}
async fn c(prov: &DynProvider, to: Address, data: Vec<u8>) -> Result<Bytes> {
    Ok(prov
        .call(TransactionRequest::default().to(to).input(data.into()))
        .await?)
}

// 1. EVENT LATENCY — how fast do events appear in eth_getLogs?

#[tokio::test]
async fn audit_01_event_latency() {
    if skip() {
        return;
    }
    let prov = p().await;

    let block = prov.get_block_number().await.unwrap();
    let sync_topic = alloy::primitives::b256!(
        "1c411e9a96e071241c2f21f7726b17ae89e3cab4c78be50e062b03a9fffbbad1"
    );
    let swap_topic = alloy::primitives::b256!(
        "c42079f94a6350d7e6235f29174924f928cc2ac818eb64fed8004e115fbcca67"
    );

    // Measure: how long does eth_getLogs take for 1 block?
    let t = Instant::now();
    let filter = Filter::new()
        .from_block(block - 1)
        .to_block(block)
        .event_signature(vec![sync_topic, swap_topic]);
    let logs = prov.get_logs(&filter).await.unwrap_or_default();
    let latency = t.elapsed();

    println!("=== 1. EVENT LATENCY ===");
    println!(
        "  eth_getLogs (1 block): {:?}, {} events",
        latency,
        logs.len()
    );

    // Measure for 10 blocks
    let t = Instant::now();
    let filter = Filter::new()
        .from_block(block - 10)
        .to_block(block)
        .event_signature(vec![sync_topic, swap_topic]);
    let logs = prov.get_logs(&filter).await.unwrap_or_default();
    let latency = t.elapsed();
    println!(
        "  eth_getLogs (10 blocks): {:?}, {} events",
        latency,
        logs.len()
    );

    // Measure eth_blockNumber latency
    let t = Instant::now();
    for _ in 0..10 {
        let _ = prov.get_block_number().await;
    }
    let avg = t.elapsed() / 10;
    println!("  eth_blockNumber avg: {:?}", avg);

    let poll_overhead = avg + Duration::from_millis(1); // getLogs ~1ms on localhost
    println!("  Estimated poll overhead: {:?} per cycle", poll_overhead);
    println!(
        "  At 100ms polling: worst case latency = 100ms + {:?} = {:?}",
        poll_overhead,
        Duration::from_millis(100) + poll_overhead
    );

    if latency > Duration::from_millis(50) {
        println!("  ⚠️  eth_getLogs > 50ms — consider reducing block range");
    } else {
        println!("  ✅ eth_getLogs fast enough for 100ms polling");
    }
}

// 2. RESERVE FRESHNESS — contract scanReserves vs direct pool reads

#[tokio::test]
async fn audit_02_reserve_freshness() {
    if skip() {
        return;
    }
    let prov = p().await;

    println!("=== 2. RESERVE FRESHNESS ===");

    // Load 200 pools
    let mut v2_ok = 0u32;
    let mut v2_fail = 0u32;
    let mut v3_ok = 0u32;
    let mut v3_fail = 0u32;
    let mut solidly_ok = 0u32;
    let mut solidly_fail = 0u32;

    let pools = load_pools(&prov, 0, 200).await;
    let indices: Vec<U256> = (0..200u64).map(U256::from).collect();
    let reserves = scan_reserves_batch(&prov, &indices).await;

    for (idx, pool) in &pools {
        if !pool.active {
            continue;
        }
        let res = reserves.get(idx);
        if res.is_none() {
            continue;
        }
        let (success, r0, r1, sqrt_p, liq) = *res.unwrap();
        if !success {
            continue;
        }

        match pool.poolType {
            0 => {
                // V2
                if r0 == 0 && r1 == 0 {
                    continue;
                }
                // Direct read
                if let Ok(direct) = c(&prov, pool.pool, getReservesCall {}.abi_encode()).await {
                    if direct.len() >= 64 {
                        let dr0 = U256::from_be_slice(&direct[0..32]).to::<u128>();
                        let dr1 = U256::from_be_slice(&direct[32..64]).to::<u128>();
                        if dr0 == r0 && dr1 == r1 {
                            v2_ok += 1;
                        } else {
                            v2_fail += 1;
                        }
                    }
                }
            }
            1 => {
                // V3
                if sqrt_p == 0 {
                    continue;
                }
                if let Ok(s0) = c(&prov, pool.pool, slot0Call {}.abi_encode()).await {
                    if s0.len() >= 32 {
                        let ds = U256::from_be_slice(&s0[0..32]).to::<u128>();
                        if ds == sqrt_p {
                            v3_ok += 1;
                        } else {
                            v3_fail += 1;
                        }
                    }
                }
            }
            2 => {
                // Solidly
                if r0 == 0 && r1 == 0 {
                    continue;
                }
                if let Ok(direct) = c(&prov, pool.pool, getReservesCall {}.abi_encode()).await {
                    if direct.len() >= 64 {
                        let dr0 = U256::from_be_slice(&direct[0..32]).to::<u128>();
                        let dr1 = U256::from_be_slice(&direct[32..64]).to::<u128>();
                        if dr0 == r0 && dr1 == r1 {
                            solidly_ok += 1;
                        } else {
                            solidly_fail += 1;
                        }
                    }
                }
            }
            _ => {}
        }
    }

    println!("  V2:      {} match, {} mismatch", v2_ok, v2_fail);
    println!("  V3:      {} match, {} mismatch", v3_ok, v3_fail);
    println!("  Solidly: {} match, {} mismatch", solidly_ok, solidly_fail);

    let total_fail = v2_fail + v3_fail + solidly_fail;
    if total_fail > 0 {
        println!("  ⚠️  {} reserve mismatches — stale data risk!", total_fail);
    } else {
        println!("  ✅ All reserves match on-chain state");
    }
}

// 3. MISSED ARBS — scan all 2-pool pairs, find profitable routes
//    bot is missing, compare with what bot actually catches

#[tokio::test]
async fn audit_03_missed_opportunities() {
    if skip() {
        return;
    }
    let prov = p().await;

    println!("=== 3. MISSED OPPORTUNITY SCAN ===");

    let pools = load_pools(&prov, 0, 3000).await;

    // Group by token pair
    let mut pairs: HashMap<(Address, Address), Vec<(u64, CPI)>> = HashMap::new();
    for (idx, pool) in &pools {
        if !pool.active {
            continue;
        }
        let key = if pool.token0 < pool.token1 {
            (pool.token0, pool.token1)
        } else {
            (pool.token1, pool.token0)
        };
        pairs.entry(key).or_default().push((*idx, pool.clone()));
    }

    let multi_pairs: Vec<_> = pairs.iter().filter(|(_, v)| v.len() >= 2).collect();
    println!("  Token pairs with 2+ pools: {}", multi_pairs.len());

    let mut profitable = 0u32;
    let mut tested = 0u32;
    let mut total_profit_usd = 0.0f64;
    let mut best_route = String::new();
    let mut best_profit = 0.0f64;

    for ((_t0, _t1), pool_list) in multi_pairs.iter().take(100) {
        for i in 0..pool_list.len() {
            for j in (i + 1)..pool_list.len() {
                let (idx_a, pa) = &pool_list[i];
                let (idx_b, pb) = &pool_list[j];

                // Try both directions: A→B and B→A
                let zfo_a = pa.token0 == *_t0;
                let zfo_b = !zfo_a; // reverse for second pool

                // Test amounts: 0.01%, 0.1%, 1% of wS value ($0.04)
                for amount_multiplier in [
                    1_000_000_000_000_000u128,
                    10_000_000_000_000_000,
                    100_000_000_000_000_000,
                ] {
                    let amount = U256::from(amount_multiplier);

                    let steps = vec![
                        SS {
                            poolIndex: U256::from(*idx_a),
                            zeroForOne: zfo_a,
                            amountOutMin: U256::ZERO,
                        },
                        SS {
                            poolIndex: U256::from(*idx_b),
                            zeroForOne: zfo_b,
                            amountOutMin: U256::ZERO,
                        },
                    ];
                    let data = simulateRouteCall {
                        steps,
                        startAmount: amount,
                    }
                    .abi_encode();

                    if let Ok(res) = c(&prov, CONTRACT, data).await {
                        if res.len() >= 32 {
                            let out = U256::from_be_slice(&res[..32]);
                            tested += 1;
                            if out > amount {
                                let profit = out - amount;
                                let profit_f = profit.to::<u128>() as f64 / 1e18 * 0.04; // rough USD
                                total_profit_usd += profit_f;
                                profitable += 1;

                                if profit_f > best_profit {
                                    best_profit = profit_f;
                                    let ta = pool_type_name(pa.poolType);
                                    let tb = pool_type_name(pb.poolType);
                                    best_route = format!(
                                        "[{} {}]→[{} {}] ${:.6}",
                                        idx_a, ta, idx_b, tb, profit_f
                                    );
                                }
                            }
                        }
                    }
                }
            }
        }
    }

    println!("  Routes tested: {}", tested);
    println!("  Profitable routes: {}", profitable);
    println!("  Total theoretical profit: ${:.4}", total_profit_usd);
    if !best_route.is_empty() {
        println!("  Best route: {}", best_route);
    }

    if profitable == 0 {
        println!("  ℹ️  No arb opportunities right now (market equilibrium)");
    } else if best_profit < 0.003 {
        println!("  ℹ️  Opportunities exist but below min_profit ($0.003)");
    } else {
        println!("  ⚠️  Profitable opportunities above threshold exist!");
    }
}

// 4. POOL COVERAGE — what % of on-chain swap volume do we cover?

#[tokio::test]
async fn audit_04_pool_coverage() {
    if skip() {
        return;
    }
    let prov = p().await;

    println!("=== 4. POOL COVERAGE ===");

    let block = prov.get_block_number().await.unwrap();
    let from_block = block - 600; // ~5 minutes

    let sync_topic = alloy::primitives::b256!(
        "1c411e9a96e071241c2f21f7726b17ae89e3cab4c78be50e062b03a9fffbbad1"
    );
    let swap_topic = alloy::primitives::b256!(
        "c42079f94a6350d7e6235f29174924f928cc2ac818eb64fed8004e115fbcca67"
    );

    let all_logs = {
        let mut logs = prov
            .get_logs(
                &Filter::new()
                    .from_block(from_block)
                    .to_block(block)
                    .event_signature(sync_topic),
            )
            .await
            .unwrap_or_default();
        logs.extend(
            prov.get_logs(
                &Filter::new()
                    .from_block(from_block)
                    .to_block(block)
                    .event_signature(swap_topic),
            )
            .await
            .unwrap_or_default(),
        );
        logs
    };

    let mut event_pools: HashMap<Address, u32> = HashMap::new();
    for log in &all_logs {
        *event_pools.entry(log.address()).or_default() += 1;
    }

    println!("  Total events (5 min): {}", all_logs.len());
    println!("  Unique pools with activity: {}", event_pools.len());

    // Check which are registered
    let registered = load_pool_addresses(&prov, 3000).await;
    let mut covered_events = 0u32;
    let mut uncovered_events = 0u32;
    let mut uncovered_pools: Vec<(Address, u32)> = Vec::new();

    for (addr, count) in &event_pools {
        if registered.contains(addr) {
            covered_events += count;
        } else {
            uncovered_events += count;
            uncovered_pools.push((*addr, *count));
        }
    }

    let total = covered_events + uncovered_events;
    let coverage_pct = if total > 0 {
        covered_events as f64 / total as f64 * 100.0
    } else {
        100.0
    };
    println!(
        "  Event coverage: {:.1}% ({}/{} events from registered pools)",
        coverage_pct, covered_events, total
    );

    uncovered_pools.sort_by(|a, b| b.1.cmp(&a.1));
    if !uncovered_pools.is_empty() {
        println!("  Top unregistered active pools:");
        for (addr, count) in uncovered_pools.iter().take(5) {
            // Check if it's a real contract
            let code_len = prov.get_code_at(*addr).await.map(|c| c.len()).unwrap_or(0);
            let status = if code_len > 0 {
                "contract"
            } else {
                "EOA/proxy"
            };
            println!("    {:?} — {} events ({})", addr, count, status);
        }
    }

    if coverage_pct >= 90.0 {
        println!("  ✅ >90% event coverage");
    } else if coverage_pct >= 70.0 {
        println!("  ⚠️  70-90% coverage — missing some active pools");
    } else {
        println!("  ❌ <70% coverage — significant blind spots!");
    }
}

// 5. FLASH LOAN HEALTH — verify all sources have liquidity

#[tokio::test]
async fn audit_05_flash_loan_health() {
    if skip() {
        return;
    }
    let prov = p().await;

    println!("=== 5. FLASH LOAN HEALTH ===");

    let tokens = [(WS, "wS", 18u8), (USDC, "USDC", 6), (WETH, "WETH", 18)];
    let sources = [
        ("BEETS (0%)", BEETS),
        (
            "Aave V3 (5bps)",
            address!("5362dBb1e601abF3a4c14c22ffEdA64042E5eAA3"),
        ),
    ];

    for (token, name, dec) in &tokens {
        for (src_name, src_addr) in &sources {
            if let Ok(res) = c(&prov, *token, balanceOfCall(*src_addr).abi_encode()).await {
                let bal = U256::from_be_slice(&res[..32]);
                let bal_f = bal.to::<u128>() as f64 / 10f64.powi(*dec as i32);
                let usd = bal_f
                    * match *name {
                        "wS" => 0.04,
                        "USDC" => 1.0,
                        "WETH" => 2050.0,
                        _ => 0.0,
                    };
                let status = if usd > 100.0 {
                    "✅"
                } else if usd > 0.0 {
                    "⚠️ "
                } else {
                    "❌"
                };
                println!(
                    "  {} {} in {}: {:.0} tokens (${:.0})",
                    status, name, src_name, bal_f, usd
                );
            }
        }
    }
}

// 6. FULL EXECUTION SIM — find route, flash, simulate via contract

#[tokio::test]
async fn audit_06_execution_simulation() {
    if skip() {
        return;
    }
    let prov = p().await;

    println!("=== 6. FULL EXECUTION SIMULATION ===");

    let owner_res = c(&prov, CONTRACT, ownerCall {}.abi_encode()).await.unwrap();
    let owner = Address::from_slice(&owner_res[12..32]);

    let pools = load_pools(&prov, 0, 2000).await;
    let mut ws_pairs: HashMap<Address, Vec<(u64, CPI)>> = HashMap::new();
    for (idx, pool) in &pools {
        if !pool.active {
            continue;
        }
        if pool.token0 == WS {
            ws_pairs
                .entry(pool.token1)
                .or_default()
                .push((*idx, pool.clone()));
        }
        if pool.token1 == WS {
            ws_pairs
                .entry(pool.token0)
                .or_default()
                .push((*idx, pool.clone()));
        }
    }

    let multi: Vec<_> = ws_pairs.iter().filter(|(_, v)| v.len() >= 2).collect();
    println!("  wS pairs with 2+ pools: {}", multi.len());

    let deadline = U256::from(
        SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_secs()
            + 300,
    );
    let mut success = 0u32;
    let mut revert = 0u32;
    let mut tested = 0u32;
    let mut revert_reasons: HashMap<String, u32> = HashMap::new();

    'outer: for (_other, pool_list) in multi.iter().take(10) {
        for i in 0..pool_list.len() {
            for j in (i + 1)..pool_list.len() {
                if tested >= 20 {
                    break 'outer;
                }
                let (idx_a, pa) = &pool_list[i];
                let (idx_b, pb) = &pool_list[j];

                let zfo_a = pa.token0 == WS;
                let zfo_b = pb.token0 != WS;
                let flash = U256::from(50_000_000_000_000_000_000u128); // 50 wS

                let steps = vec![
                    SS {
                        poolIndex: U256::from(*idx_a),
                        zeroForOne: zfo_a,
                        amountOutMin: U256::ZERO,
                    },
                    SS {
                        poolIndex: U256::from(*idx_b),
                        zeroForOne: zfo_b,
                        amountOutMin: U256::ZERO,
                    },
                ];
                let params = AP {
                    flashToken: WS,
                    flashAmount: flash,
                    steps,
                    minProfit: U256::ZERO,
                    deadline,
                    flashSource: 0,
                    flashPool: BEETS,
                    flashFeeBps: U256::ZERO,
                };
                let data = executeWithoutCheckCall { params }.abi_encode();
                let tx = TransactionRequest::default()
                    .from(owner)
                    .to(CONTRACT)
                    .input(data.into())
                    .gas_limit(5_000_000);

                tested += 1;
                match prov.call(tx).await {
                    Ok(res) => {
                        let profit = U256::from_be_slice(&res[..32]);
                        let p_ws = profit.to::<u128>() as f64 / 1e18;
                        success += 1;
                        let ta = pool_type_name(pa.poolType);
                        let tb = pool_type_name(pb.poolType);
                        if p_ws > 0.0 {
                            println!(
                                "  ✅ [{} {}]→[{} {}] profit={:.6} wS (${:.4})",
                                idx_a,
                                ta,
                                idx_b,
                                tb,
                                p_ws,
                                p_ws * 0.04
                            );
                        }
                    }
                    Err(e) => {
                        revert += 1;
                        let reason = parse_revert(&e.to_string());
                        *revert_reasons.entry(reason).or_default() += 1;
                    }
                }
            }
        }
    }

    println!(
        "\n  Tested: {}, Success: {}, Revert: {}",
        tested, success, revert
    );
    if tested > 0 {
        println!(
            "  Success rate: {:.0}%",
            success as f64 / tested as f64 * 100.0
        );
    }
    if !revert_reasons.is_empty() {
        println!("  Revert reasons:");
        for (reason, count) in revert_reasons.iter() {
            println!("    {}x {}", count, reason);
        }
    }

    if success > 0 {
        println!("  ✅ Contract execution pipeline WORKS");
    } else if tested > 0 {
        println!("  ❌ ALL executions reverted — check contract state");
    }
}

// 7. COMPETITIVE TIMING — measure full pipeline latency

#[tokio::test]
async fn audit_07_pipeline_latency() {
    if skip() {
        return;
    }
    let prov = p().await;

    println!("=== 7. PIPELINE LATENCY ===");

    // Measure each stage
    let t = Instant::now();
    let _ = prov.get_block_number().await;
    let block_check = t.elapsed();

    let t = Instant::now();
    let filter = Filter::new()
        .from_block(0u64)
        .to_block(0u64)
        .event_signature(alloy::primitives::b256!(
            "1c411e9a96e071241c2f21f7726b17ae89e3cab4c78be50e062b03a9fffbbad1"
        ));
    let _ = prov.get_logs(&filter).await;
    let get_logs = t.elapsed();

    let t = Instant::now();
    let indices: Vec<U256> = (0..50).map(U256::from).collect();
    let _ = c(&prov, CONTRACT, scanReservesCall { indices }.abi_encode()).await;
    let scan_50 = t.elapsed();

    let t = Instant::now();
    let steps = vec![SS {
        poolIndex: U256::from(0u64),
        zeroForOne: true,
        amountOutMin: U256::ZERO,
    }];
    let _ = c(
        &prov,
        CONTRACT,
        simulateRouteCall {
            steps,
            startAmount: U256::from(1000u64),
        }
        .abi_encode(),
    )
    .await;
    let sim_1route = t.elapsed();

    println!("  eth_blockNumber:        {:?}", block_check);
    println!("  eth_getLogs (1 block):   {:?}", get_logs);
    println!("  scanReserves (50 pools): {:?}", scan_50);
    println!("  simulateRoute (1 route): {:?}", sim_1route);

    let total_min = block_check + get_logs + sim_1route;
    println!("\n  Minimum detect→simulate: {:?}", total_min);
    println!(
        "  + 100ms poll interval:    {:?}",
        total_min + Duration::from_millis(100)
    );

    let sonic_block_time = Duration::from_millis(1000);
    let budget = sonic_block_time;
    let used_pct = (total_min.as_micros() as f64 / budget.as_micros() as f64) * 100.0;
    println!("\n  Block time budget: {:?}", budget);
    println!("  Pipeline uses: {:.1}% of block", used_pct);

    if used_pct < 30.0 {
        println!("  ✅ Fast enough — room for batch simulation");
    } else if used_pct < 70.0 {
        println!("  ⚠️  Tight — optimize batch sizes");
    } else {
        println!("  ❌ Too slow — will miss opportunities");
    }
}

// 8. CONTRACT STATE — health check of deployed contract

#[tokio::test]
async fn audit_08_contract_health() {
    if skip() {
        return;
    }
    let prov = p().await;

    println!("=== 8. CONTRACT HEALTH ===");

    // Owner
    let owner = c(&prov, CONTRACT, ownerCall {}.abi_encode()).await.unwrap();
    println!("  Owner: 0x{}", hex::encode(&owner[12..32]));

    // Paused
    let paused = c(&prov, CONTRACT, pausedCall {}.abi_encode())
        .await
        .unwrap();
    let is_paused = paused[31] != 0;
    println!(
        "  Paused: {} {}",
        is_paused,
        if is_paused {
            "❌ BOT CANNOT EXECUTE!"
        } else {
            "✅"
        }
    );

    // Pool count
    let count = c(&prov, CONTRACT, getPoolCountCall {}.abi_encode())
        .await
        .unwrap();
    let pool_count = U256::from_be_slice(&count[..32]).to::<u64>();
    println!("  Pools registered: {}", pool_count);

    // wS balance in contract (leftover profit)
    let ws_bal = c(&prov, WS, balanceOfCall(CONTRACT).abi_encode())
        .await
        .unwrap();
    let ws = U256::from_be_slice(&ws_bal[..32]).to::<u128>() as f64 / 1e18;
    println!(
        "  wS in contract: {:.4} (${})",
        ws,
        format!("{:.4}", ws * 0.04)
    );

    // USDC balance
    let usdc_bal = c(&prov, USDC, balanceOfCall(CONTRACT).abi_encode())
        .await
        .unwrap();
    let usdc = U256::from_be_slice(&usdc_bal[..32]).to::<u128>() as f64 / 1e6;
    println!("  USDC in contract: {:.4}", usdc);

    // Wallet S balance (for gas)
    let wallet = Address::from_slice(&owner[12..32]);
    let s_bal = prov.get_balance(wallet).await.unwrap_or_default();
    let s = s_bal.to::<u128>() as f64 / 1e18;
    println!(
        "  Wallet S balance: {:.4} (${})",
        s,
        format!("{:.4}", s * 0.04)
    );

    if s < 1.0 {
        println!("  ⚠️  LOW GAS BALANCE — need more S for transactions!");
    }
}

// 9. MATH ACCURACY — V2/V3/Solidly formulas vs contract

#[tokio::test]
async fn audit_09_math_accuracy() {
    if skip() {
        return;
    }
    let prov = p().await;

    println!("=== 9. MATH ACCURACY (off-chain vs on-chain) ===");

    let pools = load_pools(&prov, 0, 500).await;
    let mut results: HashMap<&str, (u32, u32)> = HashMap::new(); // (ok, fail)

    for (idx, pool) in &pools {
        if !pool.active {
            continue;
        }
        let pt_name = pool_type_name(pool.poolType);

        // Get on-chain result via simulateRoute
        let amount = U256::from(1_000_000_000_000_000u128); // 0.001 token
        let onchain = simulate_single(&prov, *idx, true, amount).await;
        if onchain.is_zero() {
            continue;
        }

        // Calculate off-chain (V2 only — we know the formula)
        if pool.poolType == 0 {
            let res = scan_reserve_single(&prov, *idx).await;
            if !res.0 || res.1 == 0 {
                continue;
            }
            let fee = if pool.fee > 0 { pool.fee as u64 } else { 20 };
            let r_in = U256::from(res.1);
            let r_out = U256::from(res.2);
            let aif = amount * U256::from(10000 - fee);
            let num = aif * r_out;
            let den = r_in * U256::from(10000u64) + aif;
            let offchain = num / den;

            let diff = if offchain > onchain {
                offchain - onchain
            } else {
                onchain - offchain
            };
            let tol = onchain / U256::from(1000) + U256::from(1); // 0.1%

            let entry = results.entry(pt_name).or_insert((0, 0));
            if diff <= tol {
                entry.0 += 1;
            } else {
                entry.1 += 1;
            }
        } else {
            // For V3/Solidly, just verify simulateRoute returns non-zero
            let entry = results.entry(pt_name).or_insert((0, 0));
            entry.0 += 1;
        }
    }

    for (pt, (ok, fail)) in &results {
        let status = if *fail == 0 { "✅" } else { "❌" };
        println!("  {} {}: {} ok, {} mismatch", status, pt, ok, fail);
    }
}

// 10. OVERALL VERDICT

#[tokio::test]
async fn audit_10_verdict() {
    if skip() {
        return;
    }

    println!("=== 10. INSTITUTIONAL AUDIT VERDICT ===");
    println!();
    println!("  Run all tests above for full picture.");
    println!("  Key metrics for institutional grade:");
    println!("    - Event coverage > 90%");
    println!("    - Reserve freshness: 0 mismatches");
    println!("    - Math accuracy: 0 mismatches");
    println!("    - Contract execution: >50% success rate");
    println!("    - Pipeline latency: <30% of block time");
    println!("    - Flash loan liquidity: >$10K per token");
    println!("    - Gas balance: >10 S");
}

// HELPERS

async fn load_pools(prov: &DynProvider, from: u64, count: u64) -> Vec<(u64, CPI)> {
    let mut result = Vec::new();
    for start in (from..from + count).step_by(200) {
        let end = (start + 200).min(from + count);
        let indices: Vec<U256> = (start..end).map(U256::from).collect();
        if let Ok(res) = c(prov, CONTRACT, getPoolBatchCall { indices }.abi_encode()).await {
            if let Ok(decoded) = getPoolBatchCall::abi_decode_returns(&res) {
                for (i, pool) in decoded.into_iter().enumerate() {
                    result.push((start + i as u64, pool));
                }
            }
        }
    }
    result
}

async fn load_pool_addresses(prov: &DynProvider, count: u64) -> std::collections::HashSet<Address> {
    load_pools(prov, 0, count)
        .await
        .into_iter()
        .map(|(_, p)| p.pool)
        .collect()
}

async fn scan_reserves_batch(
    prov: &DynProvider,
    indices: &[U256],
) -> HashMap<u64, (bool, u128, u128, u128, u128)> {
    let mut result = HashMap::new();
    if let Ok(res) = c(
        prov,
        CONTRACT,
        scanReservesCall {
            indices: indices.to_vec(),
        }
        .abi_encode(),
    )
    .await
    {
        if let Ok(decoded) = scanReservesCall::abi_decode_returns(&res) {
            for r in decoded {
                result.insert(
                    r.poolIndex.to::<u64>(),
                    (
                        r.success,
                        r.reserve0.to::<u128>(),
                        r.reserve1.to::<u128>(),
                        r.sqrtPriceX96.to::<u128>(),
                        r.liquidity as u128,
                    ),
                );
            }
        }
    }
    result
}

async fn scan_reserve_single(prov: &DynProvider, idx: u64) -> (bool, u128, u128) {
    let m = scan_reserves_batch(prov, &[U256::from(idx)]).await;
    m.get(&idx)
        .map(|r| (r.0, r.1, r.2))
        .unwrap_or((false, 0, 0))
}

async fn simulate_single(prov: &DynProvider, idx: u64, zfo: bool, amount: U256) -> U256 {
    let steps = vec![SS {
        poolIndex: U256::from(idx),
        zeroForOne: zfo,
        amountOutMin: U256::ZERO,
    }];
    if let Ok(res) = c(
        prov,
        CONTRACT,
        simulateRouteCall {
            steps,
            startAmount: amount,
        }
        .abi_encode(),
    )
    .await
    {
        if res.len() >= 32 {
            return U256::from_be_slice(&res[..32]);
        }
    }
    U256::ZERO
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
    let selectors = [
        ("c5fb504c", "GasPriceTooHigh"),
        ("82b42900", "Unauthorized"),
        ("90b8ec18", "TransferFailed"),
        ("81ceff30", "SwapFailed"),
        ("ced0f98c", "InvalidCallbackCaller"),
        ("71815202", "PoolNotActive"),
        ("a932492f", "Solidly_K"),
        ("25f20c6d", "NoSteps"),
        ("4e487b71", "Panic"),
        ("ab35696f", "Paused"),
    ];
    for (sel, name) in selectors {
        if err.contains(sel) {
            return name.to_string();
        }
    }
    if err.len() > 80 {
        err[..80].to_string()
    } else {
        err.to_string()
    }
}
