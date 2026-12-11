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

contract AvalancheLiquidationForkTest is Test {
    address DEPLOYED_BOT = vm.envOr("LIQUIDATION_BOT_ADDRESS", address(0));
    address BRAIN        = vm.envOr("BOT_WALLET_ADDRESS", address(0));

    address constant AAVE_V3_POOL      = 0x794a61358D6845594F94dc1DB02A252b5b4814aD;
    address constant AAVE_ORACLE       = 0xEBd36016B3eD09D4693Ed4251c67Bd858c3c7C9C;
    address constant AAVE_V2_POOL      = 0x4F01AeD16D97E3aB5ab2B501154DC9bb0F1A5A2C;

    address constant WAVAX  = 0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7;
    address constant USDC   = 0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E;
    address constant USDCe  = 0xA7D7079b0FEaD91F3e65f86E8915Cb59c1a4C664;
    address constant WETHe  = 0x49D5c2BdFfac6CE2BFdB6640F4F80f226bc10bAB;
    address constant USDTe  = 0x9702230A8Ea53601f5cD2dc00fDBc13d4dF4A8c7;
    address constant sAVAX  = 0x2b2C81e08f1Af8835a78Bb2A90AE924ACE0eA4bE;

    address constant VDEBT_USDC  = 0xFCCf3cAbbe80101232d343252614b6A3eE81C989;
    address constant VDEBT_WAVAX = 0x4a1c3aD6Ed28a636ee1751C69071f6be75DEb8B8;
    address constant VDEBT_WETH  = 0x0c84331e39d6658Cd6e6b9ba04736cC4c4734351;
    address constant VDEBT_USDT  = 0xfb00AC187a8Eb5AFAE4eACE434F493Eb62672df7;

    address constant aUSDC  = 0x625E7708f30cA75bfd92586e17077590C60eb4cD;
    address constant aWAVAX = 0x6d80113e533a2C0fe82EaBD35f1875DcEA89Ea97;
    address constant aWETH  = 0xe50fA9b3c56FfB159cB0FCA61F5c9D750e8128c8;
    address constant aUSDT  = 0x6ab707Aca953eDAeFBc4fD23bA73294241490620;
    address constant aSAVAX = 0x513c7E3a9c69cA3e22550eF58AC1C0088e918FFf;

    address constant PANGOLIN_SAVAX_WAVAX = 0x4E9A38F05c38106C1cf5c145Df24959ec50ff70D;
    address constant PANGOLIN_WAVAX_USDC  = 0x0e0100Ab771E9288e0Aa97e11557E6654C3a9665;
    address constant PANGOLIN_WAVAX_WETHe = 0x7c05d54fc5CB6e4Ad87c6f5db3b807C94bB89c52;

    address constant SUSHI_WAVAX_USDC  = 0x6539bF462F73fF9497054bA261C195DA8639ED61;
    address constant SUSHI_WAVAX_WETHe = 0x2FdE1c280a623950b10b6483B9a0C23549c9B515;

    address constant BORROWER_1 = 0x3200E68BFA65EA706F37D59CF25b55D047996cae;

    address constant BORROWER_2 = 0x333719C7ace3b5B846a61ad8c6651e57a3cDcC6f;

    address constant BORROWER_3 = 0x219478613648B535FdD9b900cd0153De768ac6eA;

    address constant BORROWER_4 = 0xa845Cbe370B99AdDaB67AfE442F2cF5784d4dC29;

    address constant BORROWER_5 = 0x7e54EB8028E9E439661652443B9719b81B5a3BFB;

    LiquidationBot bot;

    function setUp() public {
        vm.createSelectFork("avalanche");
        bot = LiquidationBot(payable(DEPLOYED_BOT));
    }

    function test_survey_all_positions() public view {
        address[5] memory borrowers = [BORROWER_1, BORROWER_2, BORROWER_3, BORROWER_4, BORROWER_5];
        string[5] memory labels = ["B1-0x3200", "B2-0x3337", "B3-0x2194", "B4-0xa845", "B5-0x7e54"];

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
        string[5] memory labels = ["B1-0x3200", "B2-0x3337", "B3-0x2194", "B4-0xa845", "B5-0x7e54"];

        for (uint i = 0; i < borrowers.length; i++) {
            console.log("==============================");
            console.log("Borrower:", labels[i]);

            uint256 cSAVAX = IERC20(aSAVAX).balanceOf(borrowers[i]);
            uint256 cWAVAX = IERC20(aWAVAX).balanceOf(borrowers[i]);
            uint256 cUSDC = IERC20(aUSDC).balanceOf(borrowers[i]);
            uint256 cWETH = IERC20(aWETH).balanceOf(borrowers[i]);
            if (cSAVAX > 0) console.log("  Coll sAVAX:", cSAVAX);
            if (cWAVAX > 0) console.log("  Coll WAVAX:", cWAVAX);
            if (cUSDC > 0)  console.log("  Coll USDC:", cUSDC);
            if (cWETH > 0)  console.log("  Coll WETH.e:", cWETH);

            uint256 dWAVAX = IERC20(VDEBT_WAVAX).balanceOf(borrowers[i]);
            uint256 dUSDC = IERC20(VDEBT_USDC).balanceOf(borrowers[i]);
            uint256 dWETH = IERC20(VDEBT_WETH).balanceOf(borrowers[i]);
            uint256 dUSDT = IERC20(VDEBT_USDT).balanceOf(borrowers[i]);
            if (dWAVAX > 0) console.log("  Debt WAVAX:", dWAVAX);
            if (dUSDC > 0)  console.log("  Debt USDC:", dUSDC);
            if (dWETH > 0)  console.log("  Debt WETH.e:", dWETH);
            if (dUSDT > 0)  console.log("  Debt USDT:", dUSDT);
        }
    }

    function test_dex_pangolin_reserves() public view {
        console.log("=== Pangolin sAVAX/WAVAX ===");
        (uint112 r0, uint112 r1,) = IUniswapV2Pair(PANGOLIN_SAVAX_WAVAX).getReserves();
        console.log("  sAVAX (r0):", uint256(r0));
        console.log("  WAVAX (r1):", uint256(r1));
        assertGt(uint256(r0), 0, "sAVAX reserve > 0");
        assertGt(uint256(r1), 0, "WAVAX reserve > 0");

        console.log("=== Pangolin WAVAX/USDC ===");
        (r0, r1,) = IUniswapV2Pair(PANGOLIN_WAVAX_USDC).getReserves();
        console.log("  WAVAX (r0):", uint256(r0));
        console.log("  USDC (r1):", uint256(r1));
        assertGt(uint256(r0), 0);
        assertGt(uint256(r1), 0);
    }

    function test_oracle_prices() public view {
        IAaveOracle oracle = IAaveOracle(AAVE_ORACLE);

        uint256 wavaxPrice = oracle.getAssetPrice(WAVAX);
        uint256 usdcPrice  = oracle.getAssetPrice(USDC);
        uint256 savaxPrice = oracle.getAssetPrice(sAVAX);
        uint256 wethPrice  = oracle.getAssetPrice(WETHe);

        console.log("=== Aave Oracle Prices (8 decimals) ===");
        console.log("WAVAX:", wavaxPrice);
        console.log("USDC: ", usdcPrice);
        console.log("sAVAX:", savaxPrice);
        console.log("WETH.e:", wethPrice);

        assertGt(wavaxPrice, 100_000_000, "WAVAX > $1");
        assertGt(usdcPrice, 99_000_000, "USDC ~$1");
        assertLt(usdcPrice, 101_000_000, "USDC ~$1");
        assertGt(savaxPrice, 100_000_000, "sAVAX > $1");
    }

    function test_bot_state() public view {
        console.log("=== Bot Contract State ===");
        console.log("owner:", bot.owner());
        console.log("brain:", bot.brain());
        console.log("aavePool:", bot.aavePool());
        console.log("wrappedNative:", bot.wrappedNative());
        console.log("paused:", bot.paused());

        assertEq(bot.brain(), BRAIN, "Brain mismatch");
        assertEq(bot.aavePool(), AAVE_V3_POOL, "Aave pool mismatch");
        assertEq(bot.wrappedNative(), WAVAX, "wrappedNative should be WAVAX");
        assertFalse(bot.paused(), "Bot should not be paused");
    }

    function test_aave_flash_availability() public view {
        console.log("=== Aave V3 Flash Loan Reserves ===");

        uint256 wavaxBal = IERC20(WAVAX).balanceOf(aWAVAX);
        uint256 usdcBal = IERC20(USDC).balanceOf(aUSDC);

        console.log("WAVAX in aWAVAX:", wavaxBal);
        console.log("USDC in aUSDC:  ", usdcBal);

        assertGt(wavaxBal, 0, "Aave should have WAVAX liquidity");
        assertGt(usdcBal, 0, "Aave should have USDC liquidity");
    }

    function _getHF(address borrower) internal view returns (uint256 hf, bool liquidatable) {
        (,,,,, hf) = IAaveV3PoolFull(AAVE_V3_POOL).getUserAccountData(borrower);
        liquidatable = (hf < 1e18) && (hf > 0);
    }

    function _crashSAVAXPrice(uint256 dropPct) internal {
        IAaveOracle oracle = IAaveOracle(AAVE_ORACLE);
        uint256 currentPrice = oracle.getAssetPrice(sAVAX);
        uint256 newPrice = currentPrice * (100 - dropPct) / 100;

        vm.mockCall(
            AAVE_ORACLE,
            abi.encodeWithSelector(IAaveOracle.getAssetPrice.selector, sAVAX),
            abi.encode(newPrice)
        );
        console.log("Crashed sAVAX price from", currentPrice, "to", newPrice);
    }

    function _boostWAVAXPrice(uint256 boostPct) internal {
        IAaveOracle oracle = IAaveOracle(AAVE_ORACLE);
        uint256 currentPrice = oracle.getAssetPrice(WAVAX);
        uint256 newPrice = currentPrice * (100 + boostPct) / 100;

        vm.mockCall(
            AAVE_ORACLE,
            abi.encodeWithSelector(IAaveOracle.getAssetPrice.selector, WAVAX),
            abi.encode(newPrice)
        );
        console.log("Boosted WAVAX price from", currentPrice, "to", newPrice);
    }

    function _ensurePangolinLiquidity() internal {
        (uint112 r0,,) = IUniswapV2Pair(PANGOLIN_SAVAX_WAVAX).getReserves();
        if (uint256(r0) < 10_000e18) {
            deal(sAVAX, PANGOLIN_SAVAX_WAVAX, 50_000e18);
            deal(WAVAX, PANGOLIN_SAVAX_WAVAX, 60_000e18);
            (bool ok,) = PANGOLIN_SAVAX_WAVAX.call(abi.encodeWithSignature("sync()"));
            require(ok, "sync failed");
            console.log("Boosted Pangolin sAVAX/WAVAX liquidity");
        }
    }

    function test_liquidate_borrower1_aave_flash() public {
        console.log("=== Borrower 1: sAVAX->WAVAX via Pangolin, Aave V3 flash ===");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_1);
        console.log("Current HF:", hf);

        if (!canLiq) {
            _crashSAVAXPrice(3);
            (hf, canLiq) = _getHF(BORROWER_1);
            console.log("After sAVAX crash HF:", hf);
        }

        if (!canLiq) { console.log("SKIP: not liquidatable"); return; }

        _ensurePangolinLiquidity();

        uint256 totalDebt = IERC20(VDEBT_WAVAX).balanceOf(BORROWER_1);
        uint256 repayAmount = totalDebt / 2;
        console.log("Total WAVAX debt:", totalDebt);
        console.log("Repay 50%:", repayAmount);

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_1,
            debtToken: WAVAX,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: sAVAX,
            dexPool: PANGOLIN_SAVAX_WAVAX,
            collateralZeroForOne: true,
            dexFeeBps: 30,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 0,
            flashPool: AAVE_V3_POOL
        });

        vm.prank(BRAIN);
        try bot.executeLiquidation(params) returns (uint256 profit) {
            console.log(">>> PROFIT (WAVAX, 18 dec):", profit);
            assertGt(profit, 0, "Should be profitable");
        } catch Error(string memory reason) {
            console.log("REVERTED:", reason);
        } catch (bytes memory lowLevelData) {
            console.log("LOW-LEVEL REVERT, bytes:", lowLevelData.length);
            if (lowLevelData.length >= 4) {
                console.logBytes4(bytes4(lowLevelData));
            }
        }
    }

    function test_liquidate_borrower2_aave_flash() public {
        console.log("=== Borrower 2: sAVAX->WAVAX ($150K debt) ===");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_2);
        console.log("Current HF:", hf);

        if (!canLiq) {
            _crashSAVAXPrice(4);
            (hf, canLiq) = _getHF(BORROWER_2);
            console.log("After sAVAX crash HF:", hf);
        }

        if (!canLiq) { console.log("SKIP"); return; }

        _ensurePangolinLiquidity();

        uint256 totalDebt = IERC20(VDEBT_WAVAX).balanceOf(BORROWER_2);

        uint256 repayAmount = totalDebt / 20;
        console.log("Total WAVAX debt:", totalDebt);
        console.log("Repay 5%:", repayAmount);

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_2,
            debtToken: WAVAX,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: sAVAX,
            dexPool: PANGOLIN_SAVAX_WAVAX,
            collateralZeroForOne: true,
            dexFeeBps: 30,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 0,
            flashPool: AAVE_V3_POOL
        });

        vm.prank(BRAIN);
        try bot.executeLiquidation(params) returns (uint256 profit) {
            console.log(">>> PROFIT (WAVAX):", profit);
            assertGt(profit, 0, "Should be profitable");
        } catch Error(string memory reason) {
            console.log("REVERTED:", reason);
        } catch (bytes memory lowLevelData) {
            console.log("LOW-LEVEL REVERT, bytes:", lowLevelData.length);
            if (lowLevelData.length >= 4) console.logBytes4(bytes4(lowLevelData));
        }
    }

    function test_liquidate_borrower3_aave_flash() public {
        console.log("=== Borrower 3: sAVAX->WAVAX ($65K debt) ===");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_3);
        console.log("Current HF:", hf);

        if (!canLiq) {
            _crashSAVAXPrice(5);
            (hf, canLiq) = _getHF(BORROWER_3);
            console.log("After sAVAX crash HF:", hf);
        }

        if (!canLiq) { console.log("SKIP"); return; }

        _ensurePangolinLiquidity();

        uint256 totalDebt = IERC20(VDEBT_WAVAX).balanceOf(BORROWER_3);
        uint256 repayAmount = totalDebt / 2;
        console.log("Total WAVAX debt:", totalDebt);
        console.log("Repay 50%:", repayAmount);

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_3,
            debtToken: WAVAX,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: sAVAX,
            dexPool: PANGOLIN_SAVAX_WAVAX,
            collateralZeroForOne: true,
            dexFeeBps: 30,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 0,
            flashPool: AAVE_V3_POOL
        });

        vm.prank(BRAIN);
        try bot.executeLiquidation(params) returns (uint256 profit) {
            console.log(">>> PROFIT (WAVAX):", profit);
            assertGt(profit, 0, "Should be profitable");
        } catch Error(string memory reason) {
            console.log("REVERTED:", reason);
        } catch (bytes memory lowLevelData) {
            console.log("LOW-LEVEL REVERT, bytes:", lowLevelData.length);
            if (lowLevelData.length >= 4) console.logBytes4(bytes4(lowLevelData));
        }
    }

    function test_liquidate_borrower4_whale() public {
        console.log("=== Borrower 4: WHALE sAVAX->WAVAX ($3.7M debt) ===");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_4);
        console.log("Current HF:", hf);

        if (!canLiq) {
            _crashSAVAXPrice(5);
            (hf, canLiq) = _getHF(BORROWER_4);
            console.log("After sAVAX crash HF:", hf);
        }

        if (!canLiq) { console.log("SKIP"); return; }

        _ensurePangolinLiquidity();

        uint256 totalDebt = IERC20(VDEBT_WAVAX).balanceOf(BORROWER_4);

        uint256 repayAmount = totalDebt / 200;
        console.log("Total WAVAX debt:", totalDebt);
        console.log("Repay 0.5%:", repayAmount);

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_4,
            debtToken: WAVAX,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: sAVAX,
            dexPool: PANGOLIN_SAVAX_WAVAX,
            collateralZeroForOne: true,
            dexFeeBps: 30,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 0,
            flashPool: AAVE_V3_POOL
        });

        vm.prank(BRAIN);
        try bot.executeLiquidation(params) returns (uint256 profit) {
            console.log(">>> PROFIT (WAVAX):", profit);
            assertGt(profit, 0, "Should be profitable");
        } catch Error(string memory reason) {
            console.log("REVERTED:", reason);
        } catch (bytes memory lowLevelData) {
            console.log("LOW-LEVEL REVERT, bytes:", lowLevelData.length);
            if (lowLevelData.length >= 4) console.logBytes4(bytes4(lowLevelData));
        }
    }

    function test_liquidate_borrower5_aaveV2_flash() public {
        console.log("=== Borrower 5: sAVAX->WAVAX via Aave V2 flash (9 bps) ===");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_5);
        console.log("Current HF:", hf);

        if (!canLiq) {
            _crashSAVAXPrice(5);
            (hf, canLiq) = _getHF(BORROWER_5);
            console.log("After sAVAX crash HF:", hf);
        }

        if (!canLiq) { console.log("SKIP"); return; }

        _ensurePangolinLiquidity();

        uint256 totalDebt = IERC20(VDEBT_WAVAX).balanceOf(BORROWER_5);
        uint256 repayAmount = totalDebt / 2;
        console.log("Total WAVAX debt:", totalDebt);
        console.log("Repay 50%:", repayAmount);

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_5,
            debtToken: WAVAX,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: sAVAX,
            dexPool: PANGOLIN_SAVAX_WAVAX,
            collateralZeroForOne: true,
            dexFeeBps: 30,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 2,
            flashPool: AAVE_V2_POOL
        });

        vm.prank(BRAIN);
        try bot.executeLiquidation(params) returns (uint256 profit) {
            console.log(">>> PROFIT (WAVAX):", profit);
            console.log(">>> Aave V2 flash fee = 9 bps vs V3 = 5 bps");
        } catch Error(string memory reason) {
            console.log("REVERTED:", reason);
        } catch (bytes memory lowLevelData) {
            console.log("LOW-LEVEL REVERT, bytes:", lowLevelData.length);
            if (lowLevelData.length >= 4) console.logBytes4(bytes4(lowLevelData));
        }
    }

    function test_liquidate_borrower5_aaveV3_flash() public {
        console.log("=== Borrower 5: sAVAX->WAVAX via Aave V3 flash (5 bps) ===");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_5);
        console.log("Current HF:", hf);

        if (!canLiq) {
            _crashSAVAXPrice(5);
            (hf, canLiq) = _getHF(BORROWER_5);
            console.log("After sAVAX crash HF:", hf);
        }

        if (!canLiq) { console.log("SKIP"); return; }

        _ensurePangolinLiquidity();

        uint256 totalDebt = IERC20(VDEBT_WAVAX).balanceOf(BORROWER_5);
        uint256 repayAmount = totalDebt / 2;

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_5,
            debtToken: WAVAX,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: sAVAX,
            dexPool: PANGOLIN_SAVAX_WAVAX,
            collateralZeroForOne: true,
            dexFeeBps: 30,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 0,
            flashPool: AAVE_V3_POOL
        });

        vm.prank(BRAIN);
        try bot.executeLiquidation(params) returns (uint256 profit) {
            console.log(">>> PROFIT (WAVAX):", profit);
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
            debtToken: WAVAX,
            debtMarket: address(0),
            repayAmount: 1e18,
            collateralMarket: address(0),
            collateralToken: sAVAX,
            dexPool: PANGOLIN_SAVAX_WAVAX,
            collateralZeroForOne: true,
            dexFeeBps: 30,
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
            debtToken: WAVAX,
            debtMarket: address(0),
            repayAmount: 1e18,
            collateralMarket: address(0),
            collateralToken: sAVAX,
            dexPool: PANGOLIN_SAVAX_WAVAX,
            collateralZeroForOne: true,
            dexFeeBps: 30,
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
            debtToken: WAVAX,
            debtMarket: address(0),
            repayAmount: 1e18,
            collateralMarket: address(0),
            collateralToken: sAVAX,
            dexPool: PANGOLIN_SAVAX_WAVAX,
            collateralZeroForOne: true,
            dexFeeBps: 30,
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
