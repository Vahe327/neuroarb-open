// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.19;

import "forge-std/Test.sol";

interface IUniswapV2Factory {
    function getPair(address tokenA, address tokenB) external view returns (address pair);
    function allPairsLength() external view returns (uint256);
}

interface IUniswapV2Pair {
    function getReserves() external view returns (uint112 reserve0, uint112 reserve1, uint32 blockTimestampLast);
    function token0() external view returns (address);
    function token1() external view returns (address);
    function fee() external view returns (uint256);
}

interface IERC20 {
    function balanceOf(address) external view returns (uint256);
    function decimals() external view returns (uint8);
    function symbol() external view returns (string memory);
}

interface ISolidlyFactory {
    function getPair(address tokenA, address tokenB, bool stable) external view returns (address);
    function allPairsLength() external view returns (uint256);
    function allPairs(uint256 index) external view returns (address);
}

contract BSCArbitrageForkTest is Test {
    address constant WBNB = 0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c;
    address constant USDT = 0x55d398326f99059fF775485246999027B3197955;
    address constant USDC = 0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d;
    address constant BUSD = 0xe9e7CEA3DedcA5984780Bafc599bD69ADd087D56;
    address constant CAKE = 0x0E09FaBB73Bd3Ade0a17ECC321fD13a19e81cE82;
    address constant ETH  = 0x2170Ed0880ac9A755fd29B2688956BD959F933F8;
    address constant BTCB = 0x7130d2A12B9BCbFAe4f2634d864A1Ee1Ce3Ead9c;

    address constant PCS_V2_FACTORY    = 0xcA143Ce32Fe78f1f7019d7d551a6402fC5350c73;
    address constant BISWAP_FACTORY    = 0x858E3312ed3A876947EA49d572A7C42DE08af7EE;
    address constant APESWAP_FACTORY   = 0x0841bD0b734E4F5853F0dd8D7EA989faF1F0E86C;
    address constant SUSHI_FACTORY     = 0xc35DADB65012eC5796536bD9864eD8773aBc74C4;
    address constant THENA_FACTORY     = 0xAFD89d21BdB66d00817d4153E055830B1c2B3970;

    function setUp() public {
        vm.createSelectFork("bsc");
    }

    function test_v2_formula_matches_onchain() public view {
        address pool = IUniswapV2Factory(PCS_V2_FACTORY).getPair(WBNB, USDT);
        require(pool != address(0), "PCS WBNB/USDT pool not found");

        (uint112 r0, uint112 r1,) = IUniswapV2Pair(pool).getReserves();
        address t0 = IUniswapV2Pair(pool).token0();

        uint256 amountIn = 1e18;
        uint256 feeBps = 25;

        uint256 reserveIn;
        uint256 reserveOut;
        if (t0 == WBNB) {
            reserveIn = uint256(r0);
            reserveOut = uint256(r1);
        } else {
            reserveIn = uint256(r1);
            reserveOut = uint256(r0);
        }

        uint256 amountInWithFee = amountIn * (10000 - feeBps);
        uint256 amountOut = (amountInWithFee * reserveOut) /
                           (reserveIn * 10000 + amountInWithFee);

        console.log("=== PCS V2 WBNB/USDT ===");
        console.log("Pool:", pool);
        console.log("Reserve WBNB:", reserveIn);
        console.log("Reserve USDT:", reserveOut);
        console.log("1 WBNB -> USDT:", amountOut);

        uint256 priceInDollars = amountOut / 1e18;
        console.log("WBNB price ~$:", priceInDollars);

        assertGt(amountOut, 100 * 1e18, "WBNB price too low (<$100)");
        assertLt(amountOut, 2000 * 1e18, "WBNB price too high (>$2000)");
    }

    function test_cross_dex_spread_wbnb_usdt() public view {
        console.log("=== Cross-DEX WBNB/USDT Spread Analysis ===");

        address[4] memory factories = [PCS_V2_FACTORY, BISWAP_FACTORY, APESWAP_FACTORY, SUSHI_FACTORY];
        string[4] memory names = ["PCS V2", "BiSwap", "ApeSwap", "SushiSwap"];
        uint256[4] memory fees = [uint256(25), 10, 20, 30];

        uint256 bestPrice = 0;
        uint256 worstPrice = type(uint256).max;
        string memory bestDex;
        string memory worstDex;

        for (uint256 i = 0; i < factories.length; i++) {
            address pool = IUniswapV2Factory(factories[i]).getPair(WBNB, USDT);
            if (pool == address(0)) {
                console.log(names[i], ": no pool");
                continue;
            }

            (uint112 r0, uint112 r1,) = IUniswapV2Pair(pool).getReserves();
            address t0 = IUniswapV2Pair(pool).token0();

            uint256 reserveIn = t0 == WBNB ? uint256(r0) : uint256(r1);
            uint256 reserveOut = t0 == WBNB ? uint256(r1) : uint256(r0);

            uint256 amountIn = 1e18;
            uint256 amountInWithFee = amountIn * (10000 - fees[i]);
            uint256 amountOut = (amountInWithFee * reserveOut) /
                               (reserveIn * 10000 + amountInWithFee);

            console.log(names[i], "WBNB price:", amountOut / 1e18);

            if (amountOut > bestPrice) {
                bestPrice = amountOut;
                bestDex = names[i];
            }
            if (amountOut < worstPrice) {
                worstPrice = amountOut;
                worstDex = names[i];
            }
        }

        if (bestPrice > 0 && worstPrice < type(uint256).max) {
            uint256 spreadBps = (bestPrice - worstPrice) * 10000 / worstPrice;
            console.log("Best price on:", bestDex);
            console.log("Worst price on:", worstDex);
            console.log("Spread (bps):", spreadBps);

            if (spreadBps > 55) {
                console.log(">>> ARBITRAGE OPPORTUNITY DETECTED! <<<");
            } else {
                console.log("No arb (spread <= fees)");
            }
        }
    }

    function test_thena_pool_fees() public view {
        console.log("=== Thena V1 Pool Fee Check ===");

        address pool = ISolidlyFactory(THENA_FACTORY).getPair(WBNB, USDT, false);
        if (pool != address(0)) {
            (bool ok, bytes memory data) = pool.staticcall(abi.encodeWithSignature("fee()"));
            if (ok && data.length >= 32) {
                uint256 poolFee = abi.decode(data, (uint256));
                console.log("Thena WBNB/USDT volatile pool fee:", poolFee);
            } else {
                console.log("Thena pool does not expose fee() function");
            }
        } else {
            console.log("No Thena WBNB/USDT volatile pool");
        }

        address stablePool = ISolidlyFactory(THENA_FACTORY).getPair(USDT, BUSD, true);
        if (stablePool != address(0)) {
            (bool ok, bytes memory data) = stablePool.staticcall(abi.encodeWithSignature("fee()"));
            if (ok && data.length >= 32) {
                uint256 stableFee = abi.decode(data, (uint256));
                console.log("Thena USDT/BUSD stable pool fee:", stableFee);
            }
        }
    }

    function test_flash_loan_liquidity() public view {
        console.log("=== Flash Loan Liquidity ===");

        address[4] memory tokens = [WBNB, USDT, USDC, BTCB];
        string[4] memory symbols = ["WBNB", "USDT", "USDC", "BTCB"];

        address AAVE_POOL = 0x6807dc923806fE8Fd134338EABCA509979a7e0cB;

        for (uint256 i = 0; i < tokens.length; i++) {
            uint256 bal = IERC20(tokens[i]).balanceOf(AAVE_POOL);
            uint8 dec = IERC20(tokens[i]).decimals();
            console.log(symbols[i], "in AAVE:", bal / (10 ** dec));
        }

        console.log("PCS V3 Factory: 0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865");
    }

    function test_bsc_flash_arb_deployed() public view {
        address BSC_FLASH_ARB = vm.envOr("FLASH_BOT_ADDRESS", address(0));

        uint256 size;
        size = BSC_FLASH_ARB.code.length;

        console.log("BSCFlashArb bytecode size:", size);
        assertGt(size, 0, "BSCFlashArb not deployed at expected address");
    }
}
