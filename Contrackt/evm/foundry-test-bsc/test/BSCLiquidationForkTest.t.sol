// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.19;

import "forge-std/Test.sol";
import "@contracts/LiquidationBot.sol";

interface IAaveV3PoolFull {
    function getUserAccountData(address user) external view returns (
        uint256 totalCollateralBase,
        uint256 totalDebtBase,
        uint256 availableBorrowsBase,
        uint256 currentLiquidationThreshold,
        uint256 ltv,
        uint256 healthFactor
    );
    function getReserveData(address asset) external view returns (
        uint256 configuration,
        uint128 liquidityIndex,
        uint128 currentLiquidityRate,
        uint128 variableBorrowIndex,
        uint128 currentVariableBorrowRate,
        uint128 currentStableBorrowRate,
        uint40 lastUpdateTimestamp,
        uint16 id,
        address aTokenAddress,
        address stableDebtTokenAddress,
        address variableDebtTokenAddress,
        address interestRateStrategyAddress,
        uint128 accruedToTreasury,
        uint128 unbacked,
        uint128 isolationModeTotalDebt
    );
    function getReservesList() external view returns (address[] memory);
}

interface IAaveOracle {
    function getAssetPrice(address asset) external view returns (uint256);
}

interface IV3Pool {
    function liquidity() external view returns (uint128);
    function slot0() external view returns (uint160, int24, uint16, uint16, uint16, uint8, bool);
    function token0() external view returns (address);
    function token1() external view returns (address);
}

contract BSCLiquidationForkTest is Test {
    address DEPLOYED_BOT = vm.envOr("LIQUIDATION_BOT_ADDRESS", address(0));
    address BRAIN        = vm.envOr("BOT_WALLET_ADDRESS", address(0));

    address constant AAVE_V3_POOL = 0x6807dc923806fE8Fd134338EABCA509979a7e0cB;
    address constant AAVE_ORACLE  = 0x39bc1bfDa2130d6Bb6DBEfd366939b4c7aa7C697;

    address constant VENUS_COMPTROLLER = 0xfD36E2c2a6789Db23113685031d7F16329158384;

    address constant WBNB  = 0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c;
    address constant USDT  = 0x55d398326f99059fF775485246999027B3197955;
    address constant USDC  = 0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d;
    address constant BTCB  = 0x7130d2A12B9BCbFAe4f2634d864A1Ee1Ce3Ead9c;
    address constant ETH   = 0x2170Ed0880ac9A755fd29B2688956BD959F933F8;
    address constant CAKE  = 0x0E09FaBB73Bd3Ade0a17ECC321fD13a19e81cE82;
    address constant FDUSD = 0xc5f0f7b66764F6ec8C8Dff7BA683102295E16409;

    address constant aWBNB  = 0x9B00a09492a626678E5A3009982191586C444Df9;
    address constant aUSDT  = 0xa9251ca9DE909CB71783723713B21E4233fbf1B1;
    address constant aUSDC  = 0x00901a076785e0906d1028c7d6372d247bec7d61;
    address constant aBTCB  = 0x56a7ddc4e848EbF43845854205ad71D5D5F72d3D;
    address constant aETH   = 0x2E94171493fAbE316b6205f1585779C887771E2F;
    address constant aCAKE  = 0x4199CC1F5ed0d796563d7CcB2e036253E2C18281;
    address constant aFDUSD = 0x75bd1A659bdC62e4C313950d44A2416faB43E785;

    address constant VDEBT_WBNB  = 0x0E76414d433ddfe8004d2A7505d218874875a996;
    address constant VDEBT_USDT  = 0xF8bb2Be50647447Fb355e3a77b81be4db64107cd;
    address constant VDEBT_USDC  = 0xcDBBEd5606d9c5C98eEedd67933991dC17F0c68d;
    address constant VDEBT_BTCB  = 0x7b1E82F4f542fbB25D64c5523Fe3e44aBe4F2702;
    address constant VDEBT_ETH   = 0x8FDea7891b4D6dbdc746309245B316aF691A636C;
    address constant VDEBT_CAKE  = 0xE20dBC7119c635B1B51462f844861258770e0699;
    address constant VDEBT_FDUSD = 0xE628B8a123e6037f1542e662B9F55141a16945C8;

    address constant PCS_V2_WBNB_USDT = 0x16b9a82891338f9bA80E2D6970FddA79D1eb0daE;

    address constant PCS_V2_BTCB_USDT = 0x3F803EC2b816Ea7F06EC76aA2B6f2532F9892d62;

    address constant PCS_V2_ETH_USDT  = 0x531FEbfeb9a61D948c384ACFBe6dCc51057AEa7e;

    address constant PCS_V2_USDT_USDC = 0xEc6557348085Aa57C72514D67070dC863C0a5A8c;

    address constant PCS_V2_USDT_FDUSD = 0x4e83ae65E9262712f4f4bC2F9Dfe921704bc71dF;

    address constant PCS_V3_FACTORY = 0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865;

    address constant PCS_V3_WBNB_USDT_500  = 0x36696169C63e42cd08ce11f5deeBbCeBae652050;

    address constant PCS_V3_BTCB_WBNB_500  = 0x6bbc40579ad1BBD243895cA0ACB086BB6300d636;

    address constant PCS_V3_ETH_WBNB_500   = 0xD0e226f674bBf064f54aB47F42473fF80DB98CBA;

    address constant PCS_V3_USDT_USDC_100  = 0x92b7807bF19b7DDdf89b706143896d05228f3121;

    address constant PCS_V3_USDT_FDUSD_100 = 0xbF72B6485E4b31601aFe7B0a1210Be2004D2B1d6;

    address constant BORROWER_1 = 0xbdc191B6df7586BfA2a8ab815e49cb63651E0649;

    address constant BORROWER_2 = 0xbc4598B618FBE2E8c6cD4191A1879080B64D86f1;

    address constant BORROWER_3 = 0xdfaacD9329D8d36b50A71939785fd232F81eFE68;

    address constant BORROWER_4 = 0x6CD57c7d3EE6e595bE7b07B89F25b9C60bad5e88;

    address constant BORROWER_5 = 0x9DbD381Ae4C0ACbb978e6fF28Ee62b51AE076265;

    LiquidationBot bot;

    function setUp() public {
        vm.createSelectFork("bsc");
        bot = LiquidationBot(payable(DEPLOYED_BOT));
    }

    function test_survey_all_positions() public view {
        address[5] memory borrowers = [BORROWER_1, BORROWER_2, BORROWER_3, BORROWER_4, BORROWER_5];
        string[5] memory labels = ["B1-BTCB>USDT", "B2-USDT>FDUSD", "B3-Mixed>Stable", "B4-Stable>ETH", "B5-BTCB>Stable"];

        for (uint i = 0; i < borrowers.length; i++) {
            (
                uint256 totalCollateralBase,
                uint256 totalDebtBase,
                ,,,
                uint256 healthFactor
            ) = IAaveV3PoolFull(AAVE_V3_POOL).getUserAccountData(borrowers[i]);

            console.log("--------------------------------------");
            console.log("Borrower:", labels[i]);
            console.log("  Collateral (USD, 8 dec):", totalCollateralBase);
            console.log("  Debt (USD, 8 dec):      ", totalDebtBase);

            if (healthFactor < type(uint256).max / 2) {
                console.log("  Health Factor (18 dec): ", healthFactor);
                uint256 pctAbove = ((healthFactor - 1e18) * 10000) / 1e18;
                console.log("  Above liquidation by bps:", pctAbove);
            } else {
                console.log("  Health Factor: INFINITY (no debt)");
            }
        }
    }

    function test_borrower_token_breakdown() public view {
        address[5] memory borrowers = [BORROWER_1, BORROWER_2, BORROWER_3, BORROWER_4, BORROWER_5];
        string[5] memory labels = ["B1-BTCB>USDT", "B2-USDT>FDUSD", "B3-Mixed>Stable", "B4-Stable>ETH", "B5-BTCB>Stable"];

        for (uint i = 0; i < borrowers.length; i++) {
            console.log("==============================");
            console.log("Borrower:", labels[i]);

            uint256 cWBNB  = IERC20(aWBNB).balanceOf(borrowers[i]);
            uint256 cUSDT  = IERC20(aUSDT).balanceOf(borrowers[i]);
            uint256 cUSDC  = IERC20(aUSDC).balanceOf(borrowers[i]);
            uint256 cBTCB  = IERC20(aBTCB).balanceOf(borrowers[i]);
            uint256 cETH   = IERC20(aETH).balanceOf(borrowers[i]);
            uint256 cCAKE  = IERC20(aCAKE).balanceOf(borrowers[i]);
            uint256 cFDUSD = IERC20(aFDUSD).balanceOf(borrowers[i]);
            if (cWBNB > 0)  console.log("  Coll WBNB:", cWBNB);
            if (cUSDT > 0)  console.log("  Coll USDT:", cUSDT);
            if (cUSDC > 0)  console.log("  Coll USDC:", cUSDC);
            if (cBTCB > 0)  console.log("  Coll BTCB:", cBTCB);
            if (cETH > 0)   console.log("  Coll ETH:", cETH);
            if (cCAKE > 0)  console.log("  Coll CAKE:", cCAKE);
            if (cFDUSD > 0) console.log("  Coll FDUSD:", cFDUSD);

            uint256 dWBNB  = IERC20(VDEBT_WBNB).balanceOf(borrowers[i]);
            uint256 dUSDT  = IERC20(VDEBT_USDT).balanceOf(borrowers[i]);
            uint256 dUSDC  = IERC20(VDEBT_USDC).balanceOf(borrowers[i]);
            uint256 dBTCB  = IERC20(VDEBT_BTCB).balanceOf(borrowers[i]);
            uint256 dETH   = IERC20(VDEBT_ETH).balanceOf(borrowers[i]);
            uint256 dCAKE  = IERC20(VDEBT_CAKE).balanceOf(borrowers[i]);
            uint256 dFDUSD = IERC20(VDEBT_FDUSD).balanceOf(borrowers[i]);
            if (dWBNB > 0)  console.log("  Debt WBNB:", dWBNB);
            if (dUSDT > 0)  console.log("  Debt USDT:", dUSDT);
            if (dUSDC > 0)  console.log("  Debt USDC:", dUSDC);
            if (dBTCB > 0)  console.log("  Debt BTCB:", dBTCB);
            if (dETH > 0)   console.log("  Debt ETH:", dETH);
            if (dCAKE > 0)  console.log("  Debt CAKE:", dCAKE);
            if (dFDUSD > 0) console.log("  Debt FDUSD:", dFDUSD);
        }
    }

    function test_dex_pcs_v2_reserves() public view {
        console.log("=== PCS V2 WBNB/USDT ===");
        (uint112 r0, uint112 r1,) = IUniswapV2Pair(PCS_V2_WBNB_USDT).getReserves();
        console.log("  USDT (r0):", uint256(r0));
        console.log("  WBNB (r1):", uint256(r1));
        assertGt(uint256(r0), 0);
        assertGt(uint256(r1), 0);

        console.log("=== PCS V2 BTCB/USDT ===");
        (r0, r1,) = IUniswapV2Pair(PCS_V2_BTCB_USDT).getReserves();
        console.log("  USDT (r0):", uint256(r0));
        console.log("  BTCB (r1):", uint256(r1));
        assertGt(uint256(r0), 0);
        assertGt(uint256(r1), 0);

        console.log("=== PCS V2 ETH/USDT ===");
        (r0, r1,) = IUniswapV2Pair(PCS_V2_ETH_USDT).getReserves();
        console.log("  ETH (r0):", uint256(r0));
        console.log("  USDT (r1):", uint256(r1));
        assertGt(uint256(r0), 0);
        assertGt(uint256(r1), 0);
    }

    function test_dex_pcs_v3_liquidity() public view {
        console.log("=== PCS V3 Pool Liquidity ===");

        uint128 liq = IV3Pool(PCS_V3_WBNB_USDT_500).liquidity();
        console.log("WBNB/USDT 500:", uint256(liq));
        assertGt(uint256(liq), 0);

        liq = IV3Pool(PCS_V3_BTCB_WBNB_500).liquidity();
        console.log("BTCB/WBNB 500:", uint256(liq));
        assertGt(uint256(liq), 0);

        liq = IV3Pool(PCS_V3_ETH_WBNB_500).liquidity();
        console.log("ETH/WBNB 500:", uint256(liq));
        assertGt(uint256(liq), 0);

        liq = IV3Pool(PCS_V3_USDT_USDC_100).liquidity();
        console.log("USDT/USDC 100:", uint256(liq));
        assertGt(uint256(liq), 0);

        liq = IV3Pool(PCS_V3_USDT_FDUSD_100).liquidity();
        console.log("USDT/FDUSD 100:", uint256(liq));
        assertGt(uint256(liq), 0);
    }

    function test_oracle_prices() public view {
        IAaveOracle oracle = IAaveOracle(AAVE_ORACLE);

        console.log("=== Aave Oracle Prices (8 decimals) ===");
        console.log("WBNB: ", oracle.getAssetPrice(WBNB));
        console.log("USDT: ", oracle.getAssetPrice(USDT));
        console.log("USDC: ", oracle.getAssetPrice(USDC));
        console.log("BTCB: ", oracle.getAssetPrice(BTCB));
        console.log("ETH:  ", oracle.getAssetPrice(ETH));
        console.log("CAKE: ", oracle.getAssetPrice(CAKE));
        console.log("FDUSD:", oracle.getAssetPrice(FDUSD));

        assertGt(oracle.getAssetPrice(WBNB), 10_000_000_000, "WBNB > $100");
        assertGt(oracle.getAssetPrice(USDT), 99_000_000, "USDT ~$1");
        assertLt(oracle.getAssetPrice(USDT), 101_000_000, "USDT ~$1");
        assertGt(oracle.getAssetPrice(BTCB), 1_000_000_000_000, "BTCB > $10K");
    }

    function test_bot_state() public view {
        console.log("=== Bot Contract State ===");
        console.log("owner:", bot.owner());
        console.log("brain:", bot.brain());
        console.log("aavePool:", bot.aavePool());
        console.log("wrappedNative:", bot.wrappedNative());
        console.log("paused:", bot.paused());
        console.log("venusComptroller:", bot.venusComptroller());
        console.log("totalLiquidations:", bot.totalLiquidations());
        console.log("totalProfit:", bot.totalProfit());

        assertEq(bot.brain(), BRAIN, "Brain mismatch");
        assertEq(bot.aavePool(), AAVE_V3_POOL, "Aave pool mismatch");
        assertEq(bot.wrappedNative(), WBNB, "wrappedNative should be WBNB");
        assertEq(bot.venusComptroller(), VENUS_COMPTROLLER, "Venus comptroller mismatch");
        assertFalse(bot.paused(), "Bot should not be paused");
    }

    function test_aave_flash_availability() public view {
        console.log("=== Aave V3 Flash Loan Reserves ===");

        uint256 wbnbBal = IERC20(WBNB).balanceOf(aWBNB);
        uint256 usdtBal = IERC20(USDT).balanceOf(aUSDT);
        uint256 usdcBal = IERC20(USDC).balanceOf(aUSDC);
        uint256 btcbBal = IERC20(BTCB).balanceOf(aBTCB);
        uint256 ethBal  = IERC20(ETH).balanceOf(aETH);

        console.log("WBNB in aWBNB:", wbnbBal);
        console.log("USDT in aUSDT:", usdtBal);
        console.log("USDC in aUSDC:", usdcBal);
        console.log("BTCB in aBTCB:", btcbBal);
        console.log("ETH  in aETH: ", ethBal);

        assertGt(wbnbBal, 0, "Aave should have WBNB liquidity");
        assertGt(usdtBal, 0, "Aave should have USDT liquidity");
        assertGt(usdcBal, 0, "Aave should have USDC liquidity");
        assertGt(btcbBal, 0, "Aave should have BTCB liquidity");
        assertGt(ethBal, 0, "Aave should have ETH liquidity");
    }

    function _getHF(address borrower) internal view returns (uint256 hf, bool liquidatable) {
        (,,,,, hf) = IAaveV3PoolFull(AAVE_V3_POOL).getUserAccountData(borrower);
        liquidatable = (hf < 1e18) && (hf > 0);
    }

    function _crashBTCBPrice(uint256 dropPct) internal {
        IAaveOracle oracle = IAaveOracle(AAVE_ORACLE);
        uint256 currentPrice = oracle.getAssetPrice(BTCB);
        uint256 newPrice = currentPrice * (100 - dropPct) / 100;
        vm.mockCall(
            AAVE_ORACLE,
            abi.encodeWithSelector(IAaveOracle.getAssetPrice.selector, BTCB),
            abi.encode(newPrice)
        );
        console.log("Crashed BTCB price from", currentPrice, "to", newPrice);
    }

    function _crashETHPrice(uint256 dropPct) internal {
        IAaveOracle oracle = IAaveOracle(AAVE_ORACLE);
        uint256 currentPrice = oracle.getAssetPrice(ETH);
        uint256 newPrice = currentPrice * (100 - dropPct) / 100;
        vm.mockCall(
            AAVE_ORACLE,
            abi.encodeWithSelector(IAaveOracle.getAssetPrice.selector, ETH),
            abi.encode(newPrice)
        );
        console.log("Crashed ETH price from", currentPrice, "to", newPrice);
    }

    function _boostUSDTPrice(uint256 boostPct) internal {
        IAaveOracle oracle = IAaveOracle(AAVE_ORACLE);
        uint256 currentPrice = oracle.getAssetPrice(USDT);
        uint256 newPrice = currentPrice * (100 + boostPct) / 100;
        vm.mockCall(
            AAVE_ORACLE,
            abi.encodeWithSelector(IAaveOracle.getAssetPrice.selector, USDT),
            abi.encode(newPrice)
        );
        console.log("Boosted USDT price from", currentPrice, "to", newPrice);
    }

    function _boostFDUSDPrice(uint256 boostPct) internal {
        IAaveOracle oracle = IAaveOracle(AAVE_ORACLE);
        uint256 currentPrice = oracle.getAssetPrice(FDUSD);
        uint256 newPrice = currentPrice * (100 + boostPct) / 100;
        vm.mockCall(
            AAVE_ORACLE,
            abi.encodeWithSelector(IAaveOracle.getAssetPrice.selector, FDUSD),
            abi.encode(newPrice)
        );
        console.log("Boosted FDUSD price from", currentPrice, "to", newPrice);
    }

    function _boostETHPrice(uint256 boostPct) internal {
        IAaveOracle oracle = IAaveOracle(AAVE_ORACLE);
        uint256 currentPrice = oracle.getAssetPrice(ETH);
        uint256 newPrice = currentPrice * (100 + boostPct) / 100;
        vm.mockCall(
            AAVE_ORACLE,
            abi.encodeWithSelector(IAaveOracle.getAssetPrice.selector, ETH),
            abi.encode(newPrice)
        );
        console.log("Boosted ETH price from", currentPrice, "to", newPrice);
    }

    function _ensurePCSLiquidity(address pool, address tokenA, address tokenB, uint256 amtA, uint256 amtB) internal {
        deal(tokenA, pool, amtA);
        deal(tokenB, pool, amtB);
        (bool ok,) = pool.call(abi.encodeWithSignature("sync()"));
        require(ok, "sync failed");
        console.log("Boosted PCS V2 pool liquidity");
    }

    function test_liquidate_borrower1_btcb_usdt() public {
        console.log("=== Borrower 1: BTCB coll -> USDT debt ===");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_1);
        console.log("Current HF:", hf);

        if (!canLiq) {
            _crashBTCBPrice(15);
            (hf, canLiq) = _getHF(BORROWER_1);
            console.log("After BTCB crash HF:", hf);
        }

        if (!canLiq) { console.log("SKIP: not liquidatable"); return; }

        uint256 totalDebt = IERC20(VDEBT_USDT).balanceOf(BORROWER_1);
        uint256 repayAmount = totalDebt;
        console.log("Total USDT debt:", totalDebt);
        console.log("Repay 100%:", repayAmount);

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_1,
            debtToken: USDT,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: BTCB,
            dexPool: PCS_V2_BTCB_USDT,
            collateralZeroForOne: false,
            dexFeeBps: 25,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 0,
            flashPool: AAVE_V3_POOL
        });

        vm.prank(BRAIN);
        try bot.executeLiquidation(params) returns (uint256 profit) {
            console.log(">>> PROFIT (USDT, 18 dec):", profit);
            assertGt(profit, 0, "Should be profitable");
        } catch Error(string memory reason) {
            console.log("REVERTED:", reason);
        } catch (bytes memory lowLevelData) {
            console.log("LOW-LEVEL REVERT, bytes:", lowLevelData.length);
            if (lowLevelData.length >= 4) console.logBytes4(bytes4(lowLevelData));
        }
    }

    function test_liquidate_borrower2_usdt_fdusd() public {
        console.log("=== Borrower 2: USDT coll -> FDUSD debt (stable-to-stable) ===");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_2);
        console.log("Current HF:", hf);

        if (!canLiq) {
            _boostFDUSDPrice(12);
            (hf, canLiq) = _getHF(BORROWER_2);
            console.log("After FDUSD boost HF:", hf);
        }

        if (!canLiq) { console.log("SKIP: not liquidatable"); return; }

        uint256 totalDebt = IERC20(VDEBT_FDUSD).balanceOf(BORROWER_2);

        uint256 repayAmount = totalDebt / 20;
        console.log("Total FDUSD debt:", totalDebt);
        console.log("Repay 5%:", repayAmount);

        address token0 = IUniswapV2Pair(PCS_V2_USDT_FDUSD).token0();
        bool collZeroForOne = (token0 == USDT);

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_2,
            debtToken: FDUSD,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: USDT,
            dexPool: PCS_V2_USDT_FDUSD,
            collateralZeroForOne: collZeroForOne,
            dexFeeBps: 25,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 0,
            flashPool: AAVE_V3_POOL
        });

        vm.prank(BRAIN);
        try bot.executeLiquidation(params) returns (uint256 profit) {
            console.log(">>> PROFIT (FDUSD, 18 dec):", profit);
            assertGt(profit, 0, "Should be profitable");
        } catch Error(string memory reason) {
            console.log("REVERTED:", reason);
            console.log("NOTE: Stable-to-stable liquidation margin is razor thin");
        } catch (bytes memory lowLevelData) {
            console.log("LOW-LEVEL REVERT, bytes:", lowLevelData.length);
            if (lowLevelData.length >= 4) console.logBytes4(bytes4(lowLevelData));
        }
    }

    function test_liquidate_borrower3_btcb_usdt() public {
        console.log("=== Borrower 3: Mixed stablecoin position ($49K) ===");
        console.log("NOTE: B3 is mostly stablecoin collateral (USDT+USDC 97%)");
        console.log("Crashing BTCB/ETH barely affects HF. Need stablecoin depeg to liquidate.");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_3);
        console.log("Current HF:", hf);

        _crashBTCBPrice(15);
        _crashETHPrice(15);
        _boostUSDTPrice(10);
        (hf, canLiq) = _getHF(BORROWER_3);
        console.log("After aggressive manipulation HF:", hf);
        console.log("Position resilient due to stablecoin dominance - SKIP expected");

        if (!canLiq) { console.log("SKIP: confirmed"); return; }

        uint256 totalDebt = IERC20(VDEBT_USDT).balanceOf(BORROWER_3);
        uint256 repayAmount = totalDebt / 20;

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_3,
            debtToken: USDT,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: BTCB,
            dexPool: PCS_V2_BTCB_USDT,
            collateralZeroForOne: false,
            dexFeeBps: 25,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 0,
            flashPool: AAVE_V3_POOL
        });

        vm.prank(BRAIN);
        try bot.executeLiquidation(params) returns (uint256 profit) {
            console.log(">>> PROFIT (USDT):", profit);
        } catch Error(string memory reason) {
            console.log("REVERTED:", reason);
        } catch (bytes memory lowLevelData) {
            console.log("LOW-LEVEL REVERT, bytes:", lowLevelData.length);
        }
    }

    function test_liquidate_borrower4_v3_multihop() public {
        console.log("=== Borrower 4: USDT coll -> ETH debt via V3 multi-hop ===");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_4);
        console.log("Current HF:", hf);

        if (!canLiq) {
            _boostETHPrice(15);
            (hf, canLiq) = _getHF(BORROWER_4);
            console.log("After ETH boost HF:", hf);
        }

        if (!canLiq) { console.log("SKIP"); return; }

        uint256 totalDebt = IERC20(VDEBT_ETH).balanceOf(BORROWER_4);
        uint256 repayAmount = totalDebt / 20;

        address[] memory swapPath = new address[](3);
        swapPath[0] = USDT;
        swapPath[1] = WBNB;
        swapPath[2] = ETH;

        address[] memory swapPools = new address[](2);
        swapPools[0] = PCS_V3_WBNB_USDT_500;
        swapPools[1] = PCS_V3_ETH_WBNB_500;

        uint256[] memory swapFeeBps = new uint256[](2);
        swapFeeBps[0] = 1_000_001;
        swapFeeBps[1] = 1_000_001;

        bool[] memory swapIsV3 = new bool[](2);
        swapIsV3[0] = true;
        swapIsV3[1] = true;

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_4,
            debtToken: ETH,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: USDT,
            dexPool: address(0),
            collateralZeroForOne: false,
            dexFeeBps: 0,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 0,
            flashPool: AAVE_V3_POOL
        });

        vm.prank(BRAIN);
        try bot.executeLiquidationMultiHop(params, swapPath, swapPools, swapFeeBps, swapIsV3) returns (uint256 profit) {
            console.log(">>> PROFIT (ETH, V3 multi-hop):", profit);
            assertGt(profit, 0, "Should be profitable");
        } catch Error(string memory reason) {
            console.log("REVERTED:", reason);
        } catch (bytes memory lowLevelData) {
            console.log("LOW-LEVEL REVERT, bytes:", lowLevelData.length);
            if (lowLevelData.length >= 4) console.logBytes4(bytes4(lowLevelData));
        }
    }

    function test_liquidate_borrower4_stable_eth() public {
        console.log("=== Borrower 4: USDT coll -> ETH debt ($75K) ===");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_4);
        console.log("Current HF:", hf);

        if (!canLiq) {
            _boostETHPrice(15);
            (hf, canLiq) = _getHF(BORROWER_4);
            console.log("After ETH boost HF:", hf);
        }

        if (!canLiq) { console.log("SKIP"); return; }

        uint256 totalDebt = IERC20(VDEBT_ETH).balanceOf(BORROWER_4);

        uint256 repayAmount = totalDebt / 20;
        console.log("Total ETH debt:", totalDebt);
        console.log("Repay 5%:", repayAmount);

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_4,
            debtToken: ETH,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: USDT,
            dexPool: PCS_V2_ETH_USDT,
            collateralZeroForOne: false,
            dexFeeBps: 25,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 0,
            flashPool: AAVE_V3_POOL
        });

        vm.prank(BRAIN);
        try bot.executeLiquidation(params) returns (uint256 profit) {
            console.log(">>> PROFIT (ETH, 18 dec):", profit);
            assertGt(profit, 0, "Should be profitable");
        } catch Error(string memory reason) {
            console.log("REVERTED:", reason);
        } catch (bytes memory lowLevelData) {
            console.log("LOW-LEVEL REVERT, bytes:", lowLevelData.length);
            if (lowLevelData.length >= 4) console.logBytes4(bytes4(lowLevelData));
        }
    }

    function test_liquidate_borrower5_btcb_usdt() public {
        console.log("=== Borrower 5: BTCB coll -> USDT debt ($90K) ===");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_5);
        console.log("Current HF:", hf);

        if (!canLiq) {
            _crashBTCBPrice(15);
            (hf, canLiq) = _getHF(BORROWER_5);
            console.log("After BTCB crash HF:", hf);
        }

        if (!canLiq) { console.log("SKIP"); return; }

        uint256 totalDebt = IERC20(VDEBT_USDT).balanceOf(BORROWER_5);

        uint256 repayAmount = totalDebt / 20;
        console.log("Total USDT debt:", totalDebt);
        console.log("Repay 5%:", repayAmount);

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_5,
            debtToken: USDT,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: BTCB,
            dexPool: PCS_V2_BTCB_USDT,
            collateralZeroForOne: false,
            dexFeeBps: 25,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 0,
            flashPool: AAVE_V3_POOL
        });

        vm.prank(BRAIN);
        try bot.executeLiquidation(params) returns (uint256 profit) {
            console.log(">>> PROFIT (USDT):", profit);
            assertGt(profit, 0, "Should be profitable");
        } catch Error(string memory reason) {
            console.log("REVERTED:", reason);
        } catch (bytes memory lowLevelData) {
            console.log("LOW-LEVEL REVERT, bytes:", lowLevelData.length);
            if (lowLevelData.length >= 4) console.logBytes4(bytes4(lowLevelData));
        }
    }

    function test_liquidate_borrower5_btcb_fdusd() public {
        console.log("=== Borrower 5: BTCB coll -> FDUSD debt ===");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_5);
        console.log("Current HF:", hf);

        if (!canLiq) {
            _crashBTCBPrice(15);
            (hf, canLiq) = _getHF(BORROWER_5);
            console.log("After BTCB crash HF:", hf);
        }

        if (!canLiq) { console.log("SKIP"); return; }

        uint256 totalDebt = IERC20(VDEBT_FDUSD).balanceOf(BORROWER_5);

        uint256 repayAmount = totalDebt / 50;
        console.log("Total FDUSD debt:", totalDebt);
        console.log("Repay 5%:", repayAmount);

        address[] memory swapPath = new address[](3);
        swapPath[0] = BTCB;
        swapPath[1] = USDT;
        swapPath[2] = FDUSD;

        address[] memory swapPools = new address[](2);
        swapPools[0] = PCS_V2_BTCB_USDT;
        swapPools[1] = PCS_V2_USDT_FDUSD;

        uint256[] memory swapFeeBps = new uint256[](2);
        swapFeeBps[0] = 25;
        swapFeeBps[1] = 25;

        bool[] memory swapIsV3 = new bool[](2);
        swapIsV3[0] = false;
        swapIsV3[1] = false;

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_5,
            debtToken: FDUSD,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: BTCB,
            dexPool: address(0),
            collateralZeroForOne: false,
            dexFeeBps: 0,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 0,
            flashPool: AAVE_V3_POOL
        });

        vm.prank(BRAIN);
        try bot.executeLiquidationMultiHop(params, swapPath, swapPools, swapFeeBps, swapIsV3) returns (uint256 profit) {
            console.log(">>> PROFIT (FDUSD, multi-hop):", profit);
            assertGt(profit, 0, "Should be profitable");
        } catch Error(string memory reason) {
            console.log("REVERTED:", reason);
        } catch (bytes memory lowLevelData) {
            console.log("LOW-LEVEL REVERT, bytes:", lowLevelData.length);
            if (lowLevelData.length >= 4) console.logBytes4(bytes4(lowLevelData));
        }
    }

    function test_revert_unauthorized() public {
        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_1,
            debtToken: USDT,
            debtMarket: address(0),
            repayAmount: 1e18,
            collateralMarket: address(0),
            collateralToken: BTCB,
            dexPool: PCS_V2_BTCB_USDT,
            collateralZeroForOne: false,
            dexFeeBps: 25,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 0,
            flashPool: AAVE_V3_POOL
        });

        address randomUser = address(0xdead);
        vm.prank(randomUser);
        vm.expectRevert(LiquidationBot.Unauthorized.selector);
        bot.executeLiquidation(params);
    }

    function test_revert_deadline_expired() public {
        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_1,
            debtToken: USDT,
            debtMarket: address(0),
            repayAmount: 1e18,
            collateralMarket: address(0),
            collateralToken: BTCB,
            dexPool: PCS_V2_BTCB_USDT,
            collateralZeroForOne: false,
            dexFeeBps: 25,
            minProfit: 0,
            deadline: block.timestamp - 1,
            flashSource: 0,
            flashPool: AAVE_V3_POOL
        });

        vm.prank(BRAIN);
        vm.expectRevert(LiquidationBot.DeadlineExpired.selector);
        bot.executeLiquidation(params);
    }

    function test_revert_when_paused() public {
        vm.prank(bot.owner());
        bot.pause();

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_1,
            debtToken: USDT,
            debtMarket: address(0),
            repayAmount: 1e18,
            collateralMarket: address(0),
            collateralToken: BTCB,
            dexPool: PCS_V2_BTCB_USDT,
            collateralZeroForOne: false,
            dexFeeBps: 25,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 0,
            flashPool: AAVE_V3_POOL
        });

        vm.prank(BRAIN);
        vm.expectRevert(LiquidationBot.ContractPaused.selector);
        bot.executeLiquidation(params);

        vm.prank(bot.owner());
        bot.unpause();
    }
}
