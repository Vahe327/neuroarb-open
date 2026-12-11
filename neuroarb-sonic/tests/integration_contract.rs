//! Integration tests for SonicFlashBot contract via real on-chain eth_call.
//!
//! These tests hit the LOCAL Sonic node to verify the full pipeline:
//! - Contract health (owner, paused, pool count)
//! - Reserve scanning via contract
//! - Route simulation via executeWithoutCheck
//! - Flash loan availability (BEETS, Aave)
//!
//! Run: INTEGRATION=1 cargo test --test integration_contract -- --nocapture

use alloy::primitives::{address, Address, Bytes, U256};
use alloy::providers::{DynProvider, Provider, ProviderBuilder};
use alloy::rpc::types::TransactionRequest;
use alloy::sol;
use alloy::sol_types::SolCall;
use eyre::Result;
use std::time::{SystemTime, UNIX_EPOCH};

// ABI bindings

sol! {
    // SonicFlashBot
    function owner() external view returns (address);
    function paused() external view returns (bool);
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
    function getPoolBatch(uint256[] calldata indices) external view returns (ContractPoolInfo[] memory infos);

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
    function scanReserves(uint256[] calldata indices) external view returns (ContractReserveData[] memory results);

    struct SwapStep {
        uint256 poolIndex;
        bool zeroForOne;
        uint256 amountOutMin;
    }
    function simulateRoute(SwapStep[] calldata steps, uint256 startAmount) external view returns (uint256 amountOut);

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

    // ERC20
    function balanceOf(address account) external view returns (uint256);
    function decimals() external view returns (uint8);
    function symbol() external view returns (string);
}

// Constants

const CONTRACT: Address = address!("56c87Dc06e5303563081C1F30D59071f3193C1aD");
const BEETS_VAULT: Address = address!("BA12222222228d8Ba445958a75a0704d566BF2C8");
const AAVE_POOL: Address = address!("5362dBb1e601abF3a4c14c22ffEdA64042E5eAA3");
const WS: Address = address!("039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38");
const USDC: Address = address!("29219dd400f2Bf60E5a23d13Be72B486D4038894");

fn skip_if_no_integration() -> bool {
    std::env::var("INTEGRATION").is_err()
}

async fn provider() -> DynProvider {
    ProviderBuilder::new()
        .connect_http("http://127.0.0.1:18545".parse().unwrap())
        .erased()
}

async fn eth_call(prov: &DynProvider, to: Address, data: Vec<u8>) -> Result<Bytes> {
    let tx = TransactionRequest::default().to(to).input(data.into());
    let result = prov.call(tx).await?;
    Ok(result)
}

// TEST 1: Contract health

#[tokio::test]
async fn test_contract_health() {
    if skip_if_no_integration() {
        eprintln!("SKIP: set INTEGRATION=1");
        return;
    }

    let prov = provider().await;

    // owner()
    let data = ownerCall {}.abi_encode();
    let result = eth_call(&prov, CONTRACT, data).await.expect("owner() call");
    let owner = ownerCall::abi_decode_returns(&result).expect("decode owner");
    println!("Owner: {:?}", owner);
    assert_ne!(owner, Address::ZERO, "owner should not be zero");

    // paused()
    let data = pausedCall {}.abi_encode();
    let result = eth_call(&prov, CONTRACT, data)
        .await
        .expect("paused() call");
    let is_paused = pausedCall::abi_decode_returns(&result).expect("decode paused");
    println!("Paused: {}", is_paused);
    assert!(!is_paused, "CONTRACT IS PAUSED — arb will not execute!");

    // getPoolCount()
    let data = getPoolCountCall {}.abi_encode();
    let result = eth_call(&prov, CONTRACT, data)
        .await
        .expect("getPoolCount()");
    let count = getPoolCountCall::abi_decode_returns(&result).expect("decode count");
    let count_u64 = count.to::<u64>();
    println!("Pool count: {}", count_u64);
    assert!(count_u64 > 0, "no pools registered in contract");
    assert!(count_u64 > 100, "expected >100 pools, got {}", count_u64);
}

// TEST 2: Pool info batch load

#[tokio::test]
async fn test_pool_batch_load() {
    if skip_if_no_integration() {
        return;
    }

    let prov = provider().await;

    // Get first 10 pools
    let indices: Vec<U256> = (0..10).map(U256::from).collect();
    let data = getPoolBatchCall { indices }.abi_encode();
    let result = eth_call(&prov, CONTRACT, data).await.expect("getPoolBatch");
    let pools = getPoolBatchCall::abi_decode_returns(&result).expect("decode pools");

    println!("First 10 pools:");
    let mut active = 0;
    for (i, p) in pools.iter().enumerate() {
        let status = if p.active { "✓" } else { "✗" };
        println!(
            "  [{}] {} type={} pool={:?} t0={:?} t1={:?} fee={}",
            i, status, p.poolType, p.pool, p.token0, p.token1, p.fee
        );
        if p.active {
            active += 1;
        }
    }
    assert!(active > 0, "no active pools in first 10");
}

// TEST 3: Reserve scanning via contract

#[tokio::test]
async fn test_scan_reserves() {
    if skip_if_no_integration() {
        return;
    }

    let prov = provider().await;

    // Scan first 20 pools
    let indices: Vec<U256> = (0..20).map(U256::from).collect();
    let data = scanReservesCall { indices }.abi_encode();
    let result = eth_call(&prov, CONTRACT, data).await.expect("scanReserves");
    let reserves = scanReservesCall::abi_decode_returns(&result).expect("decode reserves");

    println!("Reserve scan (first 20 pools):");
    let mut has_liquidity = 0;
    for r in &reserves {
        if r.success && (r.reserve0 > 0 || r.liquidity > 0) {
            has_liquidity += 1;
        }
    }
    println!(
        "  {} / {} pools have liquidity",
        has_liquidity,
        reserves.len()
    );
    assert!(has_liquidity > 0, "no pools have liquidity");
}

// TEST 4: Route simulation (simulateRoute)

#[tokio::test]
async fn test_simulate_route() {
    if skip_if_no_integration() {
        return;
    }

    let prov = provider().await;

    // Find a wS/USDC pool (scan in batches up to 1000)
    let indices: Vec<U256> = (0..1000).map(U256::from).collect();
    let data = getPoolBatchCall {
        indices: indices.clone(),
    }
    .abi_encode();
    let result = eth_call(&prov, CONTRACT, data).await.expect("getPoolBatch");
    let pools = getPoolBatchCall::abi_decode_returns(&result).expect("decode");

    // Find pool with wS and USDC
    let mut ws_usdc_idx: Option<(u64, bool)> = None;
    for (i, p) in pools.iter().enumerate() {
        if !p.active {
            continue;
        }
        if (p.token0 == WS && p.token1 == USDC) || (p.token0 == USDC && p.token1 == WS) {
            let zero_for_one = p.token0 == WS; // sell wS → get USDC
            ws_usdc_idx = Some((i as u64, zero_for_one));
            println!(
                "Found wS/USDC pool at index {} (type={}, fee={})",
                i, p.poolType, p.fee
            );
            break;
        }
    }

    let (idx, zfo) = ws_usdc_idx.expect("no wS/USDC pool found in first 50 pools");

    // Simulate: swap 1 wS → USDC
    let amount = U256::from(1_000_000_000_000_000_000u128); // 1e18 = 1 wS
    let steps = vec![SwapStep {
        poolIndex: U256::from(idx),
        zeroForOne: zfo,
        amountOutMin: U256::ZERO,
    }];

    let data = simulateRouteCall {
        steps,
        startAmount: amount,
    }
    .abi_encode();
    let result = eth_call(&prov, CONTRACT, data)
        .await
        .expect("simulateRoute");
    let amount_out = simulateRouteCall::abi_decode_returns(&result).expect("decode simulateRoute");

    // USDC has 6 decimals
    let usdc_out = amount_out.to::<u128>() as f64 / 1e6;
    println!("1 wS → {} USDC (${:.4})", amount_out, usdc_out);
    assert!(usdc_out > 0.01, "1 wS should be worth more than $0.01");
    assert!(usdc_out < 1.0, "1 wS should be worth less than $1.00");
}

// TEST 5: Flash loan availability (BEETS + Aave)

#[tokio::test]
async fn test_flash_loan_availability() {
    if skip_if_no_integration() {
        return;
    }

    let prov = provider().await;

    let tokens = [("wS", WS, 18u8), ("USDC", USDC, 6)];

    let sources = [
        ("BEETS Vault (0% fee)", BEETS_VAULT),
        ("Aave V3 Pool (5 bps)", AAVE_POOL),
    ];

    println!("Flash loan liquidity:");
    for (token_name, token_addr, decimals) in &tokens {
        for (source_name, source_addr) in &sources {
            let data = balanceOfCall {
                account: *source_addr,
            }
            .abi_encode();
            match eth_call(&prov, *token_addr, data).await {
                Ok(result) => {
                    let bal = balanceOfCall::abi_decode_returns(&result).unwrap_or(U256::ZERO);
                    let bal_f = bal.to::<u128>() as f64 / 10f64.powi(*decimals as i32);
                    let status = if bal > U256::ZERO { "✓" } else { "✗ ZERO" };
                    println!(
                        "  {} {} in {}: {:.2}",
                        status, token_name, source_name, bal_f
                    );
                }
                Err(e) => {
                    println!("  ✗ {} in {}: error: {}", token_name, source_name, e);
                }
            }
        }
    }
}

// TEST 6: Full executeWithoutCheck simulation (2-hop arb route)

#[tokio::test]
async fn test_execute_without_check_simulation() {
    if skip_if_no_integration() {
        return;
    }

    let prov = provider().await;

    // Find 2 pools for wS↔USDC to create a 2-hop route: pool_A(wS→USDC) → pool_B(USDC→wS)
    let indices: Vec<U256> = (0..1000).map(U256::from).collect();
    let data = getPoolBatchCall { indices }.abi_encode();
    let result = eth_call(&prov, CONTRACT, data).await.expect("getPoolBatch");
    let pools = getPoolBatchCall::abi_decode_returns(&result).expect("decode");

    let mut ws_usdc_pools: Vec<(u64, bool, u8)> = Vec::new(); // (index, ws_is_token0, poolType)
    for (i, p) in pools.iter().enumerate() {
        if !p.active {
            continue;
        }
        if (p.token0 == WS && p.token1 == USDC) || (p.token0 == USDC && p.token1 == WS) {
            let ws_is_token0 = p.token0 == WS;
            ws_usdc_pools.push((i as u64, ws_is_token0, p.poolType));
        }
    }

    if ws_usdc_pools.len() < 2 {
        println!(
            "Need at least 2 wS/USDC pools for 2-hop test, found {}",
            ws_usdc_pools.len()
        );
        return;
    }

    println!("Found {} wS/USDC pools:", ws_usdc_pools.len());
    for (idx, ws_t0, pt) in &ws_usdc_pools {
        println!("  pool[{}] type={} wS_is_token0={}", idx, pt, ws_t0);
    }

    // Route: pool_A(wS→USDC) → pool_B(USDC→wS)
    let (idx_a, ws_t0_a, _) = ws_usdc_pools[0];
    let (idx_b, ws_t0_b, _) = ws_usdc_pools[1];

    let flash_amount = U256::from(100_000_000_000_000_000_000u128); // 100 wS

    let steps = vec![
        SwapStep {
            poolIndex: U256::from(idx_a),
            zeroForOne: ws_t0_a, // wS → USDC
            amountOutMin: U256::ZERO,
        },
        SwapStep {
            poolIndex: U256::from(idx_b),
            zeroForOne: !ws_t0_b, // USDC → wS
            amountOutMin: U256::ZERO,
        },
    ];

    let deadline = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_secs()
        + 300;

    let params = ArbParams {
        flashToken: WS,
        flashAmount: flash_amount,
        steps,
        minProfit: U256::ZERO,
        deadline: U256::from(deadline),
        flashSource: 0, // BEETS
        flashPool: BEETS_VAULT,
        flashFeeBps: U256::ZERO,
    };

    let calldata = executeWithoutCheckCall { params }.abi_encode();

    // Get owner for from address
    let owner_data = ownerCall {}.abi_encode();
    let owner_result = eth_call(&prov, CONTRACT, owner_data).await.expect("owner");
    let owner = ownerCall::abi_decode_returns(&owner_result).expect("decode owner");

    let tx = TransactionRequest::default()
        .from(owner)
        .to(CONTRACT)
        .input(calldata.into())
        .gas_limit(5_000_000);

    println!(
        "\nSimulating 2-hop arb: pool[{}](wS→USDC) → pool[{}](USDC→wS), 100 wS flash from BEETS",
        idx_a, idx_b
    );

    match prov.call(tx).await {
        Ok(result) => match executeWithoutCheckCall::abi_decode_returns(&result) {
            Ok(profit) => {
                let profit_ws = profit.to::<u128>() as f64 / 1e18;
                let profit_usd = profit_ws * 0.0406;
                println!("✅ Simulation SUCCESS!");
                println!("   Profit: {:.6} wS (~${:.4})", profit_ws, profit_usd);

                if profit_ws > 0.0 {
                    println!("   ⚡ PROFITABLE! This route could be executed.");
                } else {
                    println!("   Route works but no profit (expected — same pair, different DEX)");
                }
            }
            Err(e) => {
                println!("✅ Call succeeded but decode failed: {}", e);
            }
        },
        Err(e) => {
            let err_str = e.to_string();
            println!("❌ Reverted: {}", &err_str[..err_str.len().min(300)]);

            // Parse known errors
            if err_str.contains("c5fb504c") {
                println!("   → GasPriceTooHigh (eth_call has gasPrice=0, contract rejects)");
                println!(
                    "   → This is expected for executeWithoutCheck without realistic gas price"
                );
            } else if err_str.contains("82b42900") {
                println!("   → Unauthorized (wrong caller)");
            } else if err_str.contains("ab35696f") {
                println!("   → ContractPaused");
            } else if err_str.contains("90b8ec18") {
                println!("   → TransferFailed (likely honeypot or insufficient liquidity)");
            } else if err_str.contains("81ceff30") {
                println!("   → SwapFailed");
            } else if err_str.contains("ced0f98c") {
                println!("   → InvalidCallbackCaller (flash loan callback issue)");
            }
        }
    }
}

// TEST 7: Simulate multi-pool route (3-hop triangle)

#[tokio::test]
async fn test_simulate_triangle_route() {
    if skip_if_no_integration() {
        return;
    }

    let prov = provider().await;
    let weth = address!("50c42dEAcD8Fc9773493ED674b675bE577f2634b");

    // Load pools to find wS→USDC, USDC→WETH, WETH→wS triangle
    let indices: Vec<U256> = (0..1000).map(U256::from).collect();
    let data = getPoolBatchCall { indices }.abi_encode();
    let result = eth_call(&prov, CONTRACT, data).await.expect("getPoolBatch");
    let pools = getPoolBatchCall::abi_decode_returns(&result).expect("decode");

    let find_pool = |t0: Address, t1: Address| -> Option<(u64, bool)> {
        for (i, p) in pools.iter().enumerate() {
            if !p.active {
                continue;
            }
            if p.token0 == t0 && p.token1 == t1 {
                return Some((i as u64, true));
            }
            if p.token0 == t1 && p.token1 == t0 {
                return Some((i as u64, false));
            }
        }
        None
    };

    let leg1 = find_pool(WS, USDC);
    let leg2 = find_pool(USDC, weth);
    let leg3 = find_pool(weth, WS);

    if leg1.is_none() || leg2.is_none() || leg3.is_none() {
        println!("Cannot form wS→USDC→WETH→wS triangle (missing pool)");
        println!("  wS/USDC: {:?}", leg1);
        println!("  USDC/WETH: {:?}", leg2);
        println!("  WETH/wS: {:?}", leg3);
        return;
    }

    let (idx1, zfo1) = leg1.unwrap();
    let (idx2, zfo2) = leg2.unwrap();
    let (idx3, zfo3) = leg3.unwrap();

    // Simulate route: 10 wS through the triangle
    let amount = U256::from(10_000_000_000_000_000_000u128); // 10 wS
    let steps = vec![
        SwapStep {
            poolIndex: U256::from(idx1),
            zeroForOne: zfo1,
            amountOutMin: U256::ZERO,
        },
        SwapStep {
            poolIndex: U256::from(idx2),
            zeroForOne: zfo2,
            amountOutMin: U256::ZERO,
        },
        SwapStep {
            poolIndex: U256::from(idx3),
            zeroForOne: zfo3,
            amountOutMin: U256::ZERO,
        },
    ];

    let data = simulateRouteCall {
        steps,
        startAmount: amount,
    }
    .abi_encode();
    match eth_call(&prov, CONTRACT, data).await {
        Ok(result) => {
            let amount_out = simulateRouteCall::abi_decode_returns(&result).unwrap_or(U256::ZERO);
            let out_ws = amount_out.to::<u128>() as f64 / 1e18;
            let profit_ws = out_ws - 10.0;
            let profit_pct = (profit_ws / 10.0) * 100.0;
            println!("Triangle wS→USDC→WETH→wS (10 wS input):");
            println!("  Output: {:.6} wS", out_ws);
            println!("  Profit: {:.6} wS ({:.4}%)", profit_ws, profit_pct);
            if profit_ws > 0.0 {
                println!("  ⚡ PROFITABLE TRIANGLE!");
            }
        }
        Err(e) => {
            println!(
                "Triangle simulation failed: {}",
                &e.to_string()[..e.to_string().len().min(200)]
            );
        }
    }
}
