use alloy::primitives::Address;

/// Known function selectors for DEX swap operations.
/// Used to decode pending transactions and extract pool addresses from calldata.
///
/// Selector bytes are the first 4 bytes of keccak256(function_signature).

// V2 Router selectors (UniswapV2-fork standard)

/// swapExactTokensForTokens(uint256,uint256,address[],address,uint256)
const SEL_SWAP_EXACT_TOKENS_FOR_TOKENS: [u8; 4] = [0x38, 0xed, 0x17, 0x39];

/// swapExactTokensForTokensSupportingFeeOnTransferTokens(uint256,uint256,address[],address,uint256)
const SEL_SWAP_EXACT_TOKENS_FOR_TOKENS_FOT: [u8; 4] = [0x5c, 0x11, 0xd7, 0x95];

/// swapExactETHForTokens(uint256,address[],address,uint256)
const SEL_SWAP_EXACT_ETH_FOR_TOKENS: [u8; 4] = [0x7f, 0xf3, 0x6a, 0xb5];

/// swapExactETHForTokensSupportingFeeOnTransferTokens(uint256,address[],address,uint256)
const SEL_SWAP_EXACT_ETH_FOR_TOKENS_FOT: [u8; 4] = [0xb6, 0xf9, 0xde, 0x95];

/// swapExactTokensForETH(uint256,uint256,address[],address,uint256)
const SEL_SWAP_EXACT_TOKENS_FOR_ETH: [u8; 4] = [0x18, 0xcb, 0xaf, 0xe5];

/// swapExactTokensForETHSupportingFeeOnTransferTokens(uint256,uint256,address[],address,uint256)
const SEL_SWAP_EXACT_TOKENS_FOR_ETH_FOT: [u8; 4] = [0x79, 0x1a, 0xc9, 0x47];

/// swapTokensForExactTokens(uint256,uint256,address[],address,uint256)
const SEL_SWAP_TOKENS_FOR_EXACT_TOKENS: [u8; 4] = [0x88, 0x03, 0xdb, 0xee];

/// swapTokensForExactETH(uint256,uint256,address[],address,uint256)
const SEL_SWAP_TOKENS_FOR_EXACT_ETH: [u8; 4] = [0x4a, 0x25, 0xd9, 0x4a];

// V3 Router selectors

/// exactInputSingle((address,address,uint24,address,uint256,uint256,uint256,uint160))
const SEL_EXACT_INPUT_SINGLE: [u8; 4] = [0x41, 0x4b, 0xf3, 0x89];

/// exactInput((bytes,address,uint256,uint256,uint256))
const SEL_EXACT_INPUT: [u8; 4] = [0xc0, 0x4b, 0x8d, 0x59];

// Algebra V4 / SwapX selectors
// Algebra exactInputSingle has a DIFFERENT struct than UniV3 — no `fee` field, has `limitSqrtPrice`.
// Struct: (address tokenIn, address tokenOut, address recipient, uint256 deadline,
//          uint256 amountIn, uint256 amountOutMinimum, uint160 limitSqrtPrice)
// Selector: keccak256("exactInputSingle((address,address,address,uint256,uint256,uint256,uint160))")[0..4]

/// Algebra exactInputSingle((address,address,address,uint256,uint256,uint256,uint160))
/// keccak256 selector = 0xbc651188
const SEL_ALGEBRA_EXACT_INPUT_SINGLE: [u8; 4] = [0xbc, 0x65, 0x11, 0x88];

/// Algebra exactInput((bytes,address,uint256,uint256,uint256))
/// Selector happens to match UniV3 exactInput — same struct layout, same selector 0xc04b8d59.
/// Handled by the existing SEL_EXACT_INPUT constant; listed here for documentation clarity.
/// (No separate constant needed — falls through to SEL_EXACT_INPUT handling.)

// Multicall selectors (V3 routers)

/// multicall(uint256,bytes[])
const SEL_MULTICALL_DEADLINE: [u8; 4] = [0x5a, 0xe4, 0x01, 0xdc];

/// multicall(bytes[])
const SEL_MULTICALL: [u8; 4] = [0xac, 0x96, 0x50, 0xd8];

// Solidly-style selectors (Shadow, Equalizer)
// Route struct: (address from, address to, bool stable) — 3 words per hop

/// swapExactTokensForTokens(uint256,uint256,(address,address,bool)[],address,uint256)
const SEL_SOLIDLY_SWAP_EXACT: [u8; 4] = [0xf4, 0x17, 0x66, 0xd8];

/// swapExactTokensForTokens(uint256,uint256,(address,address,bool,address)[],address,uint256) — with factory
const SEL_SOLIDLY_SWAP_EXACT_FACTORY: [u8; 4] = [0xca, 0xc8, 0x8e, 0xa9];

/// swapExactETHForTokens(uint256,(address,address,bool)[],address,uint256)
const SEL_SOLIDLY_SWAP_ETH: [u8; 4] = [0x67, 0xff, 0xb6, 0x6a];

/// swapExactTokensForETH(uint256,uint256,(address,address,bool)[],address,uint256)
const SEL_SOLIDLY_SWAP_FOR_ETH: [u8; 4] = [0x18, 0xa1, 0x30, 0x86];

/// swapExactTokensForTokensSupportingFeeOnTransferTokens(uint256,uint256,(address,address,bool)[],address,uint256)
const SEL_SOLIDLY_SWAP_FOT: [u8; 4] = [0x6c, 0xc1, 0xae, 0x13];

/// swapExactETHForTokensSupportingFeeOnTransferTokens(uint256,(address,address,bool)[],address,uint256)
const SEL_SOLIDLY_SWAP_ETH_FOT: [u8; 4] = [0x76, 0xc7, 0x27, 0x51];

/// swapExactTokensForETHSupportingFeeOnTransferTokens(uint256,uint256,(address,address,bool)[],address,uint256)
const SEL_SOLIDLY_SWAP_FOR_ETH_FOT: [u8; 4] = [0x7a, 0xf7, 0x28, 0xc8];

/// TX calldata decoder for extracting pool addresses and swap parameters.
/// Supports V2, V3, Solidly, and aggregator router selectors.
pub struct TxDecoder {
    // No mutable state — all decoding is stateless.
    _private: (),
}

impl TxDecoder {
    /// Create a new TxDecoder.
    pub fn new() -> Self {
        Self { _private: () }
    }

    /// Extract pool addresses from transaction calldata.
    /// This supplements the raw ABI-word scanning by understanding specific
    /// DEX function signatures and extracting token addresses from their paths.
    ///
    /// Returns addresses found in the swap path (these are token addresses,
    /// not pool addresses — the caller should check them against the pool index).
    pub fn extract_pool_addresses(&self, input: &[u8]) -> Vec<Address> {
        if input.len() < 4 {
            return Vec::new();
        }

        let selector = &input[..4];
        let calldata = &input[4..];

        // V2-style path extraction (address[] parameter)
        if matches_selector(selector, &SEL_SWAP_EXACT_TOKENS_FOR_TOKENS)
            || matches_selector(selector, &SEL_SWAP_EXACT_TOKENS_FOR_TOKENS_FOT)
            || matches_selector(selector, &SEL_SWAP_EXACT_TOKENS_FOR_ETH)
            || matches_selector(selector, &SEL_SWAP_EXACT_TOKENS_FOR_ETH_FOT)
            || matches_selector(selector, &SEL_SWAP_TOKENS_FOR_EXACT_TOKENS)
            || matches_selector(selector, &SEL_SWAP_TOKENS_FOR_EXACT_ETH)
        {
            // Path is at offset word[2] (third word) for most V2 swap functions
            return self.decode_v2_path(calldata, 64);
        }

        if matches_selector(selector, &SEL_SWAP_EXACT_ETH_FOR_TOKENS)
            || matches_selector(selector, &SEL_SWAP_EXACT_ETH_FOR_TOKENS_FOT)
        {
            // Path offset is at word[1] (second word) for ETH-input functions
            return self.decode_v2_path(calldata, 32);
        }

        // V3 exactInputSingle — extract tokenIn and tokenOut directly
        if matches_selector(selector, &SEL_EXACT_INPUT_SINGLE) {
            return self.decode_exact_input_single(calldata);
        }

        // Algebra V4 / SwapX exactInputSingle — different struct (no fee field, has limitSqrtPrice)
        if matches_selector(selector, &SEL_ALGEBRA_EXACT_INPUT_SINGLE) {
            return self.decode_algebra_exact_input_single(calldata);
        }

        // V3 exactInput — extract tokens from packed path (also covers Algebra exactInput,
        // which has the same selector 0xc04b8d59 and identical struct layout)
        if matches_selector(selector, &SEL_EXACT_INPUT) {
            return self.decode_exact_input(calldata);
        }

        // Multicall — recurse into inner calls
        if matches_selector(selector, &SEL_MULTICALL_DEADLINE) {
            return self.decode_multicall(calldata, true);
        }
        if matches_selector(selector, &SEL_MULTICALL) {
            return self.decode_multicall(calldata, false);
        }

        // Solidly-style route extraction
        if matches_selector(selector, &SEL_SOLIDLY_SWAP_EXACT)
            || matches_selector(selector, &SEL_SOLIDLY_SWAP_FOT)
            || matches_selector(selector, &SEL_SOLIDLY_SWAP_FOR_ETH)
            || matches_selector(selector, &SEL_SOLIDLY_SWAP_FOR_ETH_FOT)
        {
            return self.decode_solidly_route(calldata, 64, 3);
        }

        if matches_selector(selector, &SEL_SOLIDLY_SWAP_ETH)
            || matches_selector(selector, &SEL_SOLIDLY_SWAP_ETH_FOT)
        {
            return self.decode_solidly_route(calldata, 32, 3);
        }

        if matches_selector(selector, &SEL_SOLIDLY_SWAP_EXACT_FACTORY) {
            return self.decode_solidly_route(calldata, 64, 4);
        }

        Vec::new()
    }

    /// Decode a V2-style address[] path from ABI-encoded calldata.
    /// `path_offset_word` is the byte offset in calldata where the path offset pointer is.
    fn decode_v2_path(&self, calldata: &[u8], path_offset_word: usize) -> Vec<Address> {
        if calldata.len() < path_offset_word + 32 {
            return Vec::new();
        }

        // Read the offset to the dynamic array
        let offset = read_u64_from_word(calldata, path_offset_word);
        if offset == 0 || offset as usize >= calldata.len() {
            return Vec::new();
        }

        let array_start = offset as usize;
        if calldata.len() < array_start + 32 {
            return Vec::new();
        }

        // Read array length
        let length = read_u64_from_word(calldata, array_start);
        if length == 0 || length > 10 {
            // Sanity: no swap path should be longer than 10 tokens
            return Vec::new();
        }

        let mut addresses = Vec::with_capacity(length as usize);
        for i in 0..length {
            let word_offset = array_start + 32 + (i as usize * 32);
            if calldata.len() < word_offset + 32 {
                break;
            }
            let addr = Address::from_slice(&calldata[word_offset + 12..word_offset + 32]);
            if !addr.is_zero() {
                addresses.push(addr);
            }
        }

        addresses
    }

    /// Decode V3 exactInputSingle — extract tokenIn and tokenOut from the params struct.
    /// Layout: (address tokenIn, address tokenOut, uint24 fee, address recipient, uint256 deadline,
    ///          uint256 amountIn, uint256 amountOutMinimum, uint160 sqrtPriceLimitX96)
    fn decode_exact_input_single(&self, calldata: &[u8]) -> Vec<Address> {
        if calldata.len() < 64 {
            return Vec::new();
        }

        let mut addresses = Vec::with_capacity(2);

        // tokenIn at word[0]
        let token_in = Address::from_slice(&calldata[12..32]);
        if !token_in.is_zero() {
            addresses.push(token_in);
        }

        // tokenOut at word[1]
        let token_out = Address::from_slice(&calldata[44..64]);
        if !token_out.is_zero() {
            addresses.push(token_out);
        }

        addresses
    }

    /// Decode Algebra V4 / SwapX exactInputSingle — extract tokenIn and tokenOut.
    /// Algebra struct layout (no `fee` field compared to UniV3):
    ///   offset   0: tokenIn        (address, 32 bytes ABI-padded)
    ///   offset  32: tokenOut       (address, 32 bytes ABI-padded)
    ///   offset  64: recipient      (address)
    ///   offset  96: deadline       (uint256)
    ///   offset 128: amountIn       (uint256)
    ///   offset 160: amountOutMin   (uint256)
    ///   offset 192: limitSqrtPrice (uint160)
    fn decode_algebra_exact_input_single(&self, calldata: &[u8]) -> Vec<Address> {
        if calldata.len() < 64 {
            return Vec::new();
        }

        let mut addresses = Vec::with_capacity(2);

        // tokenIn at word[0] (bytes 12..32)
        let token_in = Address::from_slice(&calldata[12..32]);
        if !token_in.is_zero() {
            addresses.push(token_in);
        }

        // tokenOut at word[1] (bytes 44..64)
        let token_out = Address::from_slice(&calldata[44..64]);
        if !token_out.is_zero() {
            addresses.push(token_out);
        }

        addresses
    }

    /// Decode V3 exactInput — extract tokens from the packed path bytes.
    /// Packed path format: token0 (20 bytes) + fee (3 bytes) + token1 (20 bytes) + ...
    ///
    /// ABI layout for exactInput((bytes path, address recipient, uint256 deadline,
    ///                            uint256 amountIn, uint256 amountOutMinimum)):
    ///   word[0] = offset to ExactInputParams struct (typically 32)
    ///   at struct_start:
    ///     word[0] = offset to `path` bytes within struct (typically 160)
    ///     word[1] = recipient (address)
    ///     word[2] = deadline
    ///     word[3] = amountIn
    ///     word[4] = amountOutMinimum
    ///   at struct_start + path_offset_in_struct:
    ///     word[0] = path byte length
    ///     bytes[32..] = path bytes
    fn decode_exact_input(&self, calldata: &[u8]) -> Vec<Address> {
        if calldata.len() < 160 {
            return Vec::new();
        }

        // word[0] = offset to ExactInputParams struct
        let struct_offset = read_u64_from_word(calldata, 0) as usize;
        if struct_offset + 160 > calldata.len() {
            return Vec::new();
        }

        // Within struct: word[0] = offset to path bytes (relative to struct start)
        let path_offset_in_struct = read_u64_from_word(calldata, struct_offset) as usize;
        let path_abs = struct_offset + path_offset_in_struct;
        if path_abs + 32 > calldata.len() {
            return Vec::new();
        }

        // At path_abs: length word, then path bytes
        let path_len = read_u64_from_word(calldata, path_abs) as usize;
        if path_len < 43 || path_len > 500 {
            // Minimum: 20 (addr) + 3 (fee) + 20 (addr) = 43 bytes
            return Vec::new();
        }

        let path_start = path_abs + 32;
        if path_start + path_len > calldata.len() {
            return Vec::new();
        }

        let path_bytes = &calldata[path_start..path_start + path_len];
        self.decode_v3_packed_path(path_bytes)
    }

    /// Decode a V3 packed path: token (20 bytes) + fee (3 bytes) + token (20 bytes) + ...
    fn decode_v3_packed_path(&self, path: &[u8]) -> Vec<Address> {
        let mut addresses = Vec::new();
        let mut offset = 0;

        // First token
        if path.len() < 20 {
            return addresses;
        }
        let first = Address::from_slice(&path[0..20]);
        if !first.is_zero() {
            addresses.push(first);
        }
        offset = 20;

        // Subsequent: 3 bytes fee + 20 bytes token
        while offset + 23 <= path.len() {
            offset += 3; // skip fee
            let addr = Address::from_slice(&path[offset..offset + 20]);
            if !addr.is_zero() {
                addresses.push(addr);
            }
            offset += 20;
        }

        addresses
    }

    /// Decode a multicall — recurse into each inner call to extract addresses.
    /// `has_deadline`: true if first word is deadline (0x5ae401dc format), false for 0xac9650d8.
    fn decode_multicall(&self, calldata: &[u8], has_deadline: bool) -> Vec<Address> {
        let data_offset = if has_deadline { 32 } else { 0 };

        if calldata.len() < data_offset + 32 {
            return Vec::new();
        }

        // Offset to the bytes[] array
        let array_ptr = read_u64_from_word(calldata, data_offset);
        if array_ptr == 0 || array_ptr as usize >= calldata.len() {
            return Vec::new();
        }

        let array_start = array_ptr as usize;
        if calldata.len() < array_start + 32 {
            return Vec::new();
        }

        let num_calls = read_u64_from_word(calldata, array_start);
        if num_calls == 0 || num_calls > 20 {
            return Vec::new();
        }

        let mut all_addresses = Vec::new();

        for i in 0..num_calls {
            let ptr_offset = array_start + 32 + (i as usize * 32);
            if calldata.len() < ptr_offset + 32 {
                break;
            }

            let call_offset = read_u64_from_word(calldata, ptr_offset);
            let abs_offset = array_start + 32 + call_offset as usize;

            if calldata.len() < abs_offset + 32 {
                break;
            }

            let call_len = read_u64_from_word(calldata, abs_offset);
            let call_start = abs_offset + 32;

            if call_len < 4 || calldata.len() < call_start + call_len as usize {
                continue;
            }

            let inner_calldata = &calldata[call_start..call_start + call_len as usize];
            let inner_addresses = self.extract_pool_addresses(inner_calldata);
            all_addresses.extend(inner_addresses);
        }

        all_addresses
    }

    /// Decode Solidly-style route from calldata.
    /// Route is an array of tuples: (address from, address to, bool stable) — `words_per_entry` = 3,
    /// or (address from, address to, bool stable, address factory) — `words_per_entry` = 4.
    fn decode_solidly_route(
        &self,
        calldata: &[u8],
        route_offset_word: usize,
        words_per_entry: usize,
    ) -> Vec<Address> {
        if calldata.len() < route_offset_word + 32 {
            return Vec::new();
        }

        let offset = read_u64_from_word(calldata, route_offset_word);
        if offset == 0 || offset as usize >= calldata.len() {
            return Vec::new();
        }

        let array_start = offset as usize;
        if calldata.len() < array_start + 32 {
            return Vec::new();
        }

        let length = read_u64_from_word(calldata, array_start);
        if length == 0 || length > 10 {
            return Vec::new();
        }

        let mut addresses = Vec::new();
        let mut seen = std::collections::HashSet::new();

        for i in 0..length {
            let entry_start = array_start + 32 + (i as usize * words_per_entry * 32);

            // Extract "from" address (word[0] of entry)
            if calldata.len() >= entry_start + 32 {
                let from_addr = Address::from_slice(&calldata[entry_start + 12..entry_start + 32]);
                if !from_addr.is_zero() && seen.insert(from_addr) {
                    addresses.push(from_addr);
                }
            }

            // Extract "to" address (word[1] of entry)
            let to_offset = entry_start + 32;
            if calldata.len() >= to_offset + 32 {
                let to_addr = Address::from_slice(&calldata[to_offset + 12..to_offset + 32]);
                if !to_addr.is_zero() && seen.insert(to_addr) {
                    addresses.push(to_addr);
                }
            }
        }

        addresses
    }
}

/// Compare a 4-byte selector slice with a known selector constant.
#[inline]
fn matches_selector(data: &[u8], expected: &[u8; 4]) -> bool {
    data.len() >= 4
        && data[0] == expected[0]
        && data[1] == expected[1]
        && data[2] == expected[2]
        && data[3] == expected[3]
}

/// Read a u64 from a 32-byte ABI word at the given byte offset in the data.
/// Only reads the last 8 bytes of the word (safe for offsets/lengths that fit in u64).
#[inline]
fn read_u64_from_word(data: &[u8], offset: usize) -> u64 {
    if data.len() < offset + 32 {
        return 0;
    }
    let word = &data[offset..offset + 32];
    // ABI encodes uint256 big-endian; read last 8 bytes for values that fit in u64
    u64::from_be_bytes([
        word[24], word[25], word[26], word[27], word[28], word[29], word[30], word[31],
    ])
}
