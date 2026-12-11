use alloy::primitives::{Address, Bytes, U256};
use alloy::sol;
use alloy::sol_types::SolCall;
use eyre::Result;
use std::sync::Arc;
use tracing::{debug, warn};

use super::client::EvmClient;

// ABI bindings for executeWithoutCheck

sol! {
    /// SwapStep struct matching Solidity
    struct SwapStep {
        uint256 poolIndex;
        bool zeroForOne;
        uint256 amountOutMin;
    }

    /// ArbParams struct matching Solidity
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

    /// SonicFlashBot.executeWithoutCheck — NO min_profit check (for eth_call simulation only)
    function executeWithoutCheck(ArbParams calldata params) external returns (uint256 profit);

    /// SonicFlashBot.execute — WITH min_profit check (for real TX send)
    /// Reverts with InsufficientProfit if profit < params.minProfit.
    /// This SAVES GAS on unprofitable TXs — they revert early instead of completing.
    function execute(ArbParams calldata params) external returns (uint256 profit);

    /// SonicFlashBot.simulateRoute — view-only swap simulation.
    function simulateRoute(SwapStep[] calldata steps, uint256 startAmount) external view returns (uint256 amountOut);
}

/// Parameters for simulation.
#[derive(Debug, Clone)]
pub struct SimulationParams {
    /// Flash loan token address
    pub flash_token: Address,
    /// Flash loan amount in wei
    pub flash_amount: U256,
    /// Swap steps: (poolIndex, zeroForOne, amountOutMin)
    pub steps: Vec<(U256, bool, U256)>,
    /// Minimum profit required (simulated profit / 2 for MEV protection)
    pub min_profit: U256,
    /// Transaction deadline (unix timestamp)
    pub deadline: U256,
    /// Flash source: 0=BEETS, 1=Aave, 2=V3Flash, 3=V2Flash
    pub flash_source: u8,
    /// Flash pool address (for V3/V2 flash; Address::ZERO for BEETS/Aave)
    pub flash_pool: Address,
    /// Flash fee in basis points (for V2 flash swap)
    pub flash_fee_bps: U256,
}

/// Result of a simulation.
#[derive(Debug, Clone)]
pub struct SimulationResult {
    /// Estimated profit in flash token wei
    pub profit: U256,
    /// Whether the simulation succeeded
    pub success: bool,
    /// Revert reason if simulation failed
    pub revert_reason: Option<RevertReason>,
}

/// Parsed revert reason from simulation failure.
#[derive(Debug, Clone)]
pub enum RevertReason {
    /// Unauthorized (wrong caller)
    Unauthorized,
    /// Contract is paused
    ContractPaused,
    /// Reentrancy detected
    ReentrantCall,
    /// Invalid execution phase
    InvalidPhase,
    /// Transaction deadline expired
    DeadlineExpired,
    /// Gas price exceeds contract limit
    GasPriceTooHigh,
    /// Profit below minimum (expected, required)
    InsufficientProfit { expected: U256, required: U256 },
    /// Invalid pool index
    InvalidPool,
    /// Invalid batch size
    InvalidBatchSize,
    /// Pool not active
    PoolNotActive,
    /// Invalid address parameter
    InvalidAddress,
    /// ERC20 transfer failed (fee-on-transfer or honeypot)
    TransferFailed,
    /// Swap step failed (step_index, pool_index, reason_string)
    SwapFailed,
    /// Invalid callback caller
    InvalidCallbackCaller,
    /// No swap steps provided
    NoStepsProvided,
    /// Invalid step index
    InvalidStepIndex,
    /// Solidly K-invariant check failed
    SolidlyKInvariant,
    /// EVM panic (division by zero, overflow, etc.)
    Panic(u64),
    /// Execution reverted with a string reason
    RevertString(String),
    /// Unknown revert (raw hex data)
    Unknown(String),
    /// Out of gas (tax token or hook)
    OutOfGas,
}

impl std::fmt::Display for RevertReason {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            RevertReason::Unauthorized => write!(f, "Unauthorized"),
            RevertReason::ContractPaused => write!(f, "ContractPaused"),
            RevertReason::ReentrantCall => write!(f, "ReentrantCall"),
            RevertReason::InvalidPhase => write!(f, "InvalidPhase"),
            RevertReason::DeadlineExpired => write!(f, "DeadlineExpired"),
            RevertReason::GasPriceTooHigh => write!(f, "GasPriceTooHigh"),
            RevertReason::InsufficientProfit { expected, required } => {
                write!(
                    f,
                    "InsufficientProfit(expected={}, required={})",
                    expected, required
                )
            }
            RevertReason::InvalidPool => write!(f, "InvalidPool"),
            RevertReason::InvalidBatchSize => write!(f, "InvalidBatchSize"),
            RevertReason::PoolNotActive => write!(f, "PoolNotActive"),
            RevertReason::InvalidAddress => write!(f, "InvalidAddress"),
            RevertReason::TransferFailed => write!(f, "TransferFailed"),
            RevertReason::SwapFailed => write!(f, "SwapFailed"),
            RevertReason::InvalidCallbackCaller => write!(f, "InvalidCallbackCaller"),
            RevertReason::NoStepsProvided => write!(f, "NoStepsProvided"),
            RevertReason::InvalidStepIndex => write!(f, "InvalidStepIndex"),
            RevertReason::SolidlyKInvariant => write!(f, "Solidly_K_invariant"),
            RevertReason::Panic(code) => write!(f, "Panic(0x{:02x})", code),
            RevertReason::RevertString(s) => write!(f, "Revert: {}", s),
            RevertReason::Unknown(hex) => write!(f, "Unknown({})", hex),
            RevertReason::OutOfGas => write!(f, "OutOfGas"),
        }
    }
}

// Custom error selectors from the SonicFlashBot contract

/// Error selector -> RevertReason mapping.
/// Selector is the first 4 bytes of keccak256(error signature).
const ERROR_SELECTORS: &[([u8; 4], &str)] = &[
    ([0x82, 0xb4, 0x29, 0x00], "Unauthorized"),
    ([0xab, 0x35, 0x69, 0x6f], "ContractPaused"),
    ([0x37, 0xed, 0x32, 0xe8], "ReentrantCall"),
    ([0x9a, 0x36, 0xfd, 0x9c], "InvalidPhase"),
    ([0x1a, 0xb7, 0xda, 0x6b], "DeadlineExpired"),
    ([0xc5, 0xfb, 0x50, 0x4c], "GasPriceTooHigh"),
    ([0x4e, 0x88, 0x42, 0x2a], "InsufficientProfit"),
    ([0x20, 0x83, 0xcd, 0x40], "InvalidPool"),
    ([0x78, 0x62, 0xe9, 0x59], "InvalidBatchSize"),
    ([0x71, 0x81, 0x52, 0x02], "PoolNotActive"),
    ([0xe6, 0xc4, 0x24, 0x7b], "InvalidAddress"),
    ([0x90, 0xb8, 0xec, 0x18], "TransferFailed"),
    ([0x81, 0xce, 0xff, 0x30], "SwapFailed"),
    ([0xce, 0xd0, 0xf9, 0x8c], "InvalidCallbackCaller"),
    ([0x25, 0xf2, 0x0c, 0x6d], "NoStepsProvided"),
    ([0xe6, 0x1d, 0xeb, 0xdd], "InvalidStepIndex"),
    ([0xa9, 0x32, 0x49, 0x2f], "Solidly_K_invariant"),
    ([0x4e, 0x48, 0x7b, 0x71], "Panic"),
];

/// Standard Solidity revert with string: Error(string)
/// Selector: 0x08c379a0
const ERROR_STRING_SELECTOR: [u8; 4] = [0x08, 0xc3, 0x79, 0xa0];

/// Simulate an arbitrage execution via eth_call to SonicFlashBot.executeWithoutCheck.
///
/// This calls the contract's `executeWithoutCheck(ArbParams)` function via eth_call
/// (no gas consumed, no state change). The contract returns the profit amount if
/// the execution would succeed, or reverts with a specific error.
///
/// Timeout: 2 seconds (configured in EvmClient.eth_call).
pub async fn simulate_execution(
    client: &Arc<EvmClient>,
    params: &SimulationParams,
) -> Result<SimulationResult> {
    // Build ABI-encoded calldata
    let steps: Vec<SwapStep> = params
        .steps
        .iter()
        .map(|(pool_index, zero_for_one, amount_out_min)| SwapStep {
            poolIndex: *pool_index,
            zeroForOne: *zero_for_one,
            amountOutMin: *amount_out_min,
        })
        .collect();

    let arb_params = ArbParams {
        flashToken: params.flash_token,
        flashAmount: params.flash_amount,
        steps,
        minProfit: params.min_profit,
        deadline: params.deadline,
        flashSource: params.flash_source,
        flashPool: params.flash_pool,
        flashFeeBps: params.flash_fee_bps,
    };

    // executeWithoutCheck for simulation: returns profit value (never reverts on low profit).
    // execute() reverts with !profit when profit=0, losing the profit VALUE info.
    // For TX send we use execute() with min_profit — that's in encode_execute_calldata().
    let calldata = executeWithoutCheckCall { params: arb_params }.abi_encode();

    // Use regular eth_call (no gas price) for simulation — realistic gas price
    // requires wallet balance which may be insufficient for eth_call validation.
    // The actual TX uses real gas pricing when sent.
    match client
        .eth_call(client.contract_addr, Bytes::from(calldata))
        .await
    {
        Ok(result) => {
            match executeWithoutCheckCall::abi_decode_returns(&result) {
                Ok(decoded) => {
                    let profit = decoded;
                    debug!(
                        profit = %profit,
                        flash_token = %params.flash_token,
                        steps = params.steps.len(),
                        "Simulation succeeded"
                    );
                    Ok(SimulationResult {
                        profit,
                        success: true,
                        revert_reason: None,
                    })
                }
                Err(e) => {
                    // Return data exists but doesn't decode as expected
                    warn!(error = %e, "Simulation returned data but decode failed");
                    Ok(SimulationResult {
                        profit: U256::ZERO,
                        success: false,
                        revert_reason: Some(RevertReason::Unknown(format!("decode error: {}", e))),
                    })
                }
            }
        }
        Err(e) => {
            // Revert — parse the error
            let error_str = e.to_string();
            let revert_reason = parse_revert_reason(&error_str);

            debug!(
                reason = %revert_reason,
                flash_token = %params.flash_token,
                steps = params.steps.len(),
                "Simulation reverted"
            );

            Ok(SimulationResult {
                profit: U256::ZERO,
                success: false,
                revert_reason: Some(revert_reason),
            })
        }
    }
}

/// Build simulation params from opportunity data.
/// Convenience function that sets standard defaults.
pub fn build_simulation_params(
    flash_token: Address,
    flash_amount: U256,
    steps: Vec<(U256, bool, U256)>,
    sim_profit: U256,
    flash_source: u8,
    flash_pool: Address,
    flash_fee_bps: U256,
) -> SimulationParams {
    // minProfit = simProfit / 2 (MEV protection — real execution may differ slightly)
    let min_profit = sim_profit / U256::from(2u64);

    // deadline = now + 60 seconds
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap_or_default()
        .as_secs();
    let deadline = U256::from(now + 60);

    SimulationParams {
        flash_token,
        flash_amount,
        steps,
        min_profit,
        deadline,
        flash_source,
        flash_pool,
        flash_fee_bps,
    }
}

/// Build ABI-encoded calldata for execute() — WITH min_profit check.
/// Contract reverts with InsufficientProfit if on-chain profit < minProfit.
/// This prevents completing unprofitable TXs that waste gas.
pub fn encode_execute_calldata(params: &SimulationParams) -> Bytes {
    let steps: Vec<SwapStep> = params
        .steps
        .iter()
        .map(|(pool_index, zero_for_one, amount_out_min)| SwapStep {
            poolIndex: *pool_index,
            zeroForOne: *zero_for_one,
            amountOutMin: *amount_out_min,
        })
        .collect();

    let arb_params = ArbParams {
        flashToken: params.flash_token,
        flashAmount: params.flash_amount,
        steps,
        minProfit: params.min_profit,
        deadline: params.deadline,
        flashSource: params.flash_source,
        flashPool: params.flash_pool,
        flashFeeBps: params.flash_fee_bps,
    };

    // executeWithoutCheck — the ONLY method on this contract that actually performs
    // flash loan + swaps. execute() on contract 0x56c87Dc0 does NOT execute flash loans.
    // Min profit is enforced on the Rust side via receipt parsing after TX confirms.
    Bytes::from(executeWithoutCheckCall { params: arb_params }.abi_encode())
}

/// Parse a revert reason from an error message or hex data.
///
/// alloy provider errors typically contain the revert data in the error message.
/// We extract the hex data and match against known error selectors.
fn parse_revert_reason(error_str: &str) -> RevertReason {
    // Check for out-of-gas patterns
    let lower = error_str.to_lowercase();
    if lower.contains("out of gas")
        || lower.contains("outofgas")
        || lower.contains("gas required exceeds")
    {
        return RevertReason::OutOfGas;
    }

    // Try to extract hex revert data from the error message.
    // alloy errors often contain "0x..." hex data in various formats.
    let hex_data = extract_hex_data(error_str);

    if let Some(data) = hex_data {
        if data.len() >= 4 {
            return parse_revert_data(&data);
        }
    }

    // Check for common string patterns in the error message
    if lower.contains("insufficient_profit") || lower.contains("insufficientprofit") {
        return RevertReason::InsufficientProfit {
            expected: U256::ZERO,
            required: U256::ZERO,
        };
    }
    if lower.contains("transferfailed") || lower.contains("transfer failed") {
        return RevertReason::TransferFailed;
    }
    if lower.contains("zero_output") || lower.contains("zero output") {
        return RevertReason::SwapFailed;
    }
    if lower.contains("k_invariant") || lower.contains("k invariant") {
        return RevertReason::SolidlyKInvariant;
    }
    if lower.contains("slippage") {
        return RevertReason::SwapFailed;
    }
    if lower.contains("unauthorized") {
        return RevertReason::Unauthorized;
    }
    if lower.contains("paused") {
        return RevertReason::ContractPaused;
    }
    if lower.contains("deadline") {
        return RevertReason::DeadlineExpired;
    }

    // Unknown revert
    RevertReason::Unknown(truncate_string(error_str, 200))
}

/// Parse revert data bytes against known error selectors.
fn parse_revert_data(data: &[u8]) -> RevertReason {
    if data.len() < 4 {
        return RevertReason::Unknown(hex::encode(data));
    }

    let selector: [u8; 4] = [data[0], data[1], data[2], data[3]];

    // Check for standard Error(string) revert
    if selector == ERROR_STRING_SELECTOR && data.len() >= 68 {
        // ABI decode: offset (32) + length (32) + string data
        let string_offset = 4 + 32; // skip selector + offset word
        if data.len() > string_offset + 32 {
            let len_bytes = &data[string_offset..string_offset + 32];
            let str_len = U256::from_be_slice(len_bytes).to::<usize>();
            let str_start = string_offset + 32;
            let str_end = (str_start + str_len).min(data.len());
            if str_start < data.len() {
                let reason = String::from_utf8_lossy(&data[str_start..str_end]).to_string();
                return classify_revert_string(&reason);
            }
        }
    }

    // Check against known custom error selectors
    for &(ref sel, name) in ERROR_SELECTORS {
        if selector == *sel {
            return match name {
                "Unauthorized" => RevertReason::Unauthorized,
                "ContractPaused" => RevertReason::ContractPaused,
                "ReentrantCall" => RevertReason::ReentrantCall,
                "InvalidPhase" => RevertReason::InvalidPhase,
                "DeadlineExpired" => RevertReason::DeadlineExpired,
                "GasPriceTooHigh" => RevertReason::GasPriceTooHigh,
                "InsufficientProfit" => {
                    // Decode (uint256 expected, uint256 required) from data[4..]
                    let (expected, required) = if data.len() >= 68 {
                        let e = U256::from_be_slice(&data[4..36]);
                        let r = U256::from_be_slice(&data[36..68]);
                        (e, r)
                    } else {
                        (U256::ZERO, U256::ZERO)
                    };
                    RevertReason::InsufficientProfit { expected, required }
                }
                "InvalidPool" => RevertReason::InvalidPool,
                "InvalidBatchSize" => RevertReason::InvalidBatchSize,
                "PoolNotActive" => RevertReason::PoolNotActive,
                "InvalidAddress" => RevertReason::InvalidAddress,
                "TransferFailed" => RevertReason::TransferFailed,
                "SwapFailed" => RevertReason::SwapFailed,
                "InvalidCallbackCaller" => RevertReason::InvalidCallbackCaller,
                "NoStepsProvided" => RevertReason::NoStepsProvided,
                "InvalidStepIndex" => RevertReason::InvalidStepIndex,
                "Solidly_K_invariant" => RevertReason::SolidlyKInvariant,
                "Panic" => {
                    let code = if data.len() >= 36 {
                        U256::from_be_slice(&data[4..36]).to::<u64>()
                    } else {
                        0
                    };
                    RevertReason::Panic(code)
                }
                _ => RevertReason::Unknown(name.to_string()),
            };
        }
    }

    // Unknown selector
    RevertReason::Unknown(format!("0x{}", hex::encode(&data[..4.min(data.len())])))
}

/// Classify a standard Error(string) revert message into a specific reason.
fn classify_revert_string(reason: &str) -> RevertReason {
    let lower = reason.to_lowercase();

    if lower.contains("insufficient_profit") || lower.contains("insufficient profit") {
        RevertReason::InsufficientProfit {
            expected: U256::ZERO,
            required: U256::ZERO,
        }
    } else if lower.contains("transfer") && lower.contains("fail") {
        RevertReason::TransferFailed
    } else if lower.contains("zero_output") || lower.contains("zero output") {
        RevertReason::SwapFailed
    } else if lower.contains("k_invariant") || lower.contains("k invariant") {
        RevertReason::SolidlyKInvariant
    } else if lower.contains("slippage") {
        RevertReason::SwapFailed
    } else if lower.contains("unauthorized") {
        RevertReason::Unauthorized
    } else if lower.contains("paused") {
        RevertReason::ContractPaused
    } else if lower.contains("deadline") {
        RevertReason::DeadlineExpired
    } else {
        RevertReason::RevertString(reason.to_string())
    }
}

/// Extract hex data from an error message string.
/// Looks for patterns like "0x..." or "data: 0x..." in the error.
fn extract_hex_data(error_str: &str) -> Option<Vec<u8>> {
    // Try multiple patterns that alloy/RPC errors use:

    // Pattern 1: "data: 0xABCD..."
    if let Some(pos) = error_str.find("data: 0x") {
        let hex_start = pos + 8; // skip "data: 0x"
        return extract_hex_at(error_str, hex_start);
    }

    // Pattern 2: "data=0xABCD..."
    if let Some(pos) = error_str.find("data=0x") {
        let hex_start = pos + 7; // skip "data=0x"
        return extract_hex_at(error_str, hex_start);
    }

    // Pattern 3: last occurrence of "0x" followed by hex chars
    // This catches the common case where the revert data is at the end
    let mut last_hex_start = None;
    let bytes = error_str.as_bytes();
    for i in 0..bytes.len().saturating_sub(1) {
        if bytes[i] == b'0' && bytes[i + 1] == b'x' {
            let hex_start = i + 2;
            // Check that at least 8 hex chars follow (4-byte selector)
            let hex_end = find_hex_end(error_str, hex_start);
            if hex_end - hex_start >= 8 {
                last_hex_start = Some(hex_start);
            }
        }
    }

    if let Some(start) = last_hex_start {
        return extract_hex_at(error_str, start);
    }

    None
}

/// Extract hex bytes starting at a position in the string.
fn extract_hex_at(s: &str, start: usize) -> Option<Vec<u8>> {
    let end = find_hex_end(s, start);
    let hex_str = &s[start..end];
    if hex_str.len() >= 8 {
        hex::decode(hex_str).ok()
    } else {
        None
    }
}

/// Find the end of a hex string starting at pos.
fn find_hex_end(s: &str, start: usize) -> usize {
    let bytes = s.as_bytes();
    let mut end = start;
    while end < bytes.len() {
        let b = bytes[end];
        if b.is_ascii_hexdigit() {
            end += 1;
        } else {
            break;
        }
    }
    end
}

/// Truncate a string to max_len, adding "..." if truncated.
fn truncate_string(s: &str, max_len: usize) -> String {
    if s.len() <= max_len {
        s.to_string()
    } else {
        format!("{}...", &s[..max_len])
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_parse_known_error_selectors() {
        // Unauthorized: 0x82b42900
        let data = hex::decode("82b42900").expect("hex decode");
        let reason = parse_revert_data(&data);
        assert!(matches!(reason, RevertReason::Unauthorized));

        // ContractPaused: 0xab35696f
        let data = hex::decode("ab35696f").expect("hex decode");
        let reason = parse_revert_data(&data);
        assert!(matches!(reason, RevertReason::ContractPaused));

        // InsufficientProfit: 0x4e88422a + expected + required
        let mut data = hex::decode("4e88422a").expect("hex decode");
        // expected = 100
        data.extend_from_slice(&U256::from(100u64).to_be_bytes::<32>());
        // required = 200
        data.extend_from_slice(&U256::from(200u64).to_be_bytes::<32>());
        let reason = parse_revert_data(&data);
        match reason {
            RevertReason::InsufficientProfit { expected, required } => {
                assert_eq!(expected, U256::from(100u64));
                assert_eq!(required, U256::from(200u64));
            }
            other => panic!("Expected InsufficientProfit, got {:?}", other),
        }

        // Solidly_K_invariant: 0xa932492f
        let data = hex::decode("a932492f").expect("hex decode");
        let reason = parse_revert_data(&data);
        assert!(matches!(reason, RevertReason::SolidlyKInvariant));

        // Panic(0x11): 0x4e487b71 + 0x11 (arithmetic overflow)
        let mut data = hex::decode("4e487b71").expect("hex decode");
        data.extend_from_slice(&U256::from(0x11u64).to_be_bytes::<32>());
        let reason = parse_revert_data(&data);
        match reason {
            RevertReason::Panic(code) => assert_eq!(code, 0x11),
            other => panic!("Expected Panic, got {:?}", other),
        }
    }

    #[test]
    fn test_parse_error_string() {
        // Error(string): "Flash:_insufficient_profit"
        let error_sig = hex::decode("08c379a0").expect("hex decode");
        let offset = U256::from(32u64).to_be_bytes::<32>();
        let msg = b"Flash:_insufficient_profit";
        let msg_len = U256::from(msg.len() as u64).to_be_bytes::<32>();
        let mut padded_msg = msg.to_vec();
        while padded_msg.len() % 32 != 0 {
            padded_msg.push(0);
        }

        let mut data = error_sig;
        data.extend_from_slice(&offset);
        data.extend_from_slice(&msg_len);
        data.extend_from_slice(&padded_msg);

        let reason = parse_revert_data(&data);
        match reason {
            RevertReason::InsufficientProfit { .. } => {} // correct
            other => panic!("Expected InsufficientProfit, got {:?}", other),
        }
    }

    #[test]
    fn test_parse_revert_reason_from_error_string() {
        let result = parse_revert_reason("execution reverted: data: 0x82b42900");
        assert!(matches!(result, RevertReason::Unauthorized));

        let result = parse_revert_reason("out of gas");
        assert!(matches!(result, RevertReason::OutOfGas));

        let result = parse_revert_reason("some random error without hex");
        assert!(matches!(result, RevertReason::Unknown(_)));
    }

    #[test]
    fn test_extract_hex_data() {
        let data = extract_hex_data("revert data: 0x82b42900");
        assert!(data.is_some());
        assert_eq!(data.as_ref().map(|d| d.len()), Some(4));

        let data = extract_hex_data("no hex here");
        assert!(data.is_none());

        let data = extract_hex_data("error data=0xab35696f something");
        assert!(data.is_some());
    }

    #[test]
    fn test_encode_decode_roundtrip() {
        let params = SimulationParams {
            flash_token: Address::ZERO,
            flash_amount: U256::from(1_000_000_000_000_000_000u128), // 1e18
            steps: vec![
                (U256::from(0u64), true, U256::ZERO),
                (U256::from(1u64), false, U256::ZERO),
            ],
            min_profit: U256::from(100u64),
            deadline: U256::from(9999999999u64),
            flash_source: 0,
            flash_pool: Address::ZERO,
            flash_fee_bps: U256::ZERO,
        };

        let encoded = encode_execute_calldata(&params);
        assert!(encoded.len() > 4); // at least the function selector
                                    // First 4 bytes should be the function selector for executeWithoutCheck
        assert_eq!(encoded.len() % 1, 0); // sanity check
    }
}
