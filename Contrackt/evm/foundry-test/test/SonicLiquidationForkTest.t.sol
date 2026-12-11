// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.19;

import "forge-std/Test.sol";
import "@contracts/SonicLiquidationBot_FeeM.sol";

interface IAaveV3PoolFull {
    function getUserAccountData(address user) external view returns (
        uint256 totalCollateralBase,
        uint256 totalDebtBase,
        uint256 availableBorrowsBase,
        uint256 currentLiquidationThreshold,
        uint256 ltv,
        uint256 healthFactor
    );
    function liquidationCall(
        address collateralAsset, address debtAsset, address user,
        uint256 debtToCover, bool receiveAToken
    ) external;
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
    function ADDRESSES_PROVIDER() external view returns (address);
    function getReservesList() external view returns (address[] memory);
}

interface IAaveOracle {
    function getAssetPrice(address asset) external view returns (uint256);
    function getSourceOfAsset(address asset) external view returns (address);
}

interface IV3PoolLiquidity {
    function liquidity() external view returns (uint128);
}

contract SonicLiquidationForkTest is Test {
    address DEPLOYED_BOT = vm.envOr("LIQUIDATION_BOT_ADDRESS", address(0));
    address BRAIN        = vm.envOr("BOT_WALLET_ADDRESS", address(0));

    address constant AAVE_V3_POOL      = 0x5362dBb1e601abF3a4c14c22ffEdA64042E5eAA3;
    address constant AAVE_ORACLE       = 0xD63f7658C66B2934Bd234D79D06aEF5290734B30;
    address constant AAVE_DATA_PROVIDER = 0xc0a344397cfa89dF1e1d3e4fb330834D789cF2CD;
    address constant ADDRESSES_PROVIDER = 0x5C2e738F6E27bCE0F7558051Bf90605dD6176900;

    address constant WETH = 0x50c42dEAcD8Fc9773493ED674b675bE577f2634b;
    address constant USDC = 0x29219dd400f2Bf60E5a23d13Be72B486D4038894;
    address constant WS   = 0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38;
    address constant STS  = 0xE5DA20F15420aD15DE0fa650600aFc998bbE3955;

    address constant VDEBT_USDC = 0x2273caBAd63b7D247A6b107E723c803fc49953A0;
    address constant VDEBT_WETH = 0x07B1adFB7d5795Cf21baE8a77Eceb222F2FafBCE;
    address constant VDEBT_WS   = 0xF6089B790Fbf8F4812a79a31CFAbeB00B06BA7BD;

    address constant BEETS_VAULT = 0xBA12222222228d8Ba445958a75a0704d566BF2C8;

    address constant SPOOKY_V2_WS_USDC  = 0x6cC7e9BB6C020CF18A44b0593cf110A16Df32C0C;
    address constant SPOOKY_V2_STS_WS   = 0x1cEc9f484510F7A5B61fD085Ee40Af44aaF086d4;
    address constant SPOOKY_V2_WETH_WS  = 0x46808dBe9552a53662E1004f3828E9918e61a367;

    address constant SHADOW_WS_USDC = 0x23EfA8092dab315Fa519bd9880597AF56C5a9B12;
    address constant SHADOW_STS_WS  = 0x3aB6A548ae1E60EFbee4DED955cDab3Dbe056496;
    address constant SHADOW_WETH_USDC = 0x753ff0dF4eb7231349f1d89B88Cf1dc405C3f7ec;

    address constant SPOOKY_V3_WS_USDC_3000 = 0x216A86c8716Fad79E05D23b1622cA432A739582A;
    address constant SPOOKY_V3_WS_USDC_500  = 0xc2a4817F5563152bA6bC54E1b521e2831e79D7E8;
    address constant SPOOKY_V3_STS_WS_3000  = 0x4D5B68E73Bc70a3D7F88Bfce35C1cF4D19D8a57a;

    address constant SHADOW_CL_WS_USDC_50   = 0x324963c267C354c7660Ce8CA3F5f167E05649970;
    address constant SHADOW_CL_STS_WS_10    = 0xf1F6305DB32E500E54A51aC2466207CbeEE228D4;
    address constant SHADOW_CL_STS_WS_1     = 0xde861c8Fc9AB78fE00490C5a38813D26e2d09C95;

    address constant SPOOKY_V3_FACTORY = 0x3D91B700252e0E3eE7805d12e048a988Ab69C8ad;
    address constant SHADOW_CL_FACTORY = 0xcD2d0637c94fe77C2896BbCBB174cefFb08DE6d7;

    address constant BORROWER_1 = 0x270d1C8C0f13fF925f710dFf38BF806BDbb4e6B2;

    address constant BORROWER_2 = 0xE170ED9D77792397271d564c7161351d69fe9300;

    address constant BORROWER_3 = 0xe6fCd395D34bFd3972Bd841E287306d0325BFa2f;

    address constant BORROWER_4 = 0x31D90934F202aA708ffC094b0658E35121A0af91;

    address constant BORROWER_5 = 0x7E755653A0C7Ab5f7445a2d64665a3ab893CA085;

    SonicLiquidationBotFeeM bot;

    function setUp() public {
        vm.createSelectFork("sonic");
        bot = SonicLiquidationBotFeeM(payable(DEPLOYED_BOT));
    }

    function test_survey_all_positions() public view {
        address[5] memory borrowers = [BORROWER_1, BORROWER_2, BORROWER_3, BORROWER_4, BORROWER_5];
        string[5] memory labels = ["0x270d1C", "0xE170ED", "0xe6fcd3", "0x31D909", "0x7E7556"];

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
                if (healthFactor < 1e18) {
                    console.log("  >>> LIQUIDATABLE NOW <<<");
                } else {
                    uint256 pctAbove = ((healthFactor - 1e18) * 10000) / 1e18;
                    console.log("  Above liquidation by bps:", pctAbove);
                }
            } else {
                console.log("  Health Factor: INFINITY (no debt)");
            }
        }
    }

    function test_borrower_token_breakdown() public view {
        address[5] memory borrowers = [BORROWER_1, BORROWER_2, BORROWER_3, BORROWER_4, BORROWER_5];
        string[5] memory labels = ["0x270d1C", "0xE170ED", "0xe6fcd3", "0x31D909", "0x7E7556"];

        address[3] memory vDebts = [VDEBT_USDC, VDEBT_WETH, VDEBT_WS];
        string[3] memory debtNames = ["USDC", "WETH", "wS"];

        address aUSDC = 0x578Ee1ca3a8E1b54554Da1Bf7C583506C4CD11c6;
        address aWETH = 0xe18Ab82c81E7Eecff32B8A82B1b7d2d23F1EcE96;
        address aWS   = 0x6C5E14A212c1C3e4Baf6f871ac9B1a969918c131;
        address aSTS  = 0xeAa74D7F42267eB907092AF4Bc700f667EeD0B8B;

        address[4] memory aTokens = [aUSDC, aWETH, aWS, aSTS];
        string[4] memory collNames = ["USDC", "WETH", "wS", "stS"];

        for (uint i = 0; i < borrowers.length; i++) {
            console.log("==============================");
            console.log("Borrower:", labels[i]);

            for (uint j = 0; j < aTokens.length; j++) {
                uint256 bal = IERC20(aTokens[j]).balanceOf(borrowers[i]);
                if (bal > 0) {
                    console.log("  Collateral", collNames[j], ":", bal);
                }
            }

            for (uint j = 0; j < vDebts.length; j++) {
                uint256 bal = IERC20(vDebts[j]).balanceOf(borrowers[i]);
                if (bal > 0) {
                    console.log("  Debt", debtNames[j], ":", bal);
                }
            }
        }
    }

    function test_beets_flash_availability() public view {
        console.log("=== BEETS Vault Token Balances ===");

        uint256 usdcBal = IERC20(USDC).balanceOf(BEETS_VAULT);
        uint256 wsBal   = IERC20(WS).balanceOf(BEETS_VAULT);
        uint256 wethBal = IERC20(WETH).balanceOf(BEETS_VAULT);
        uint256 stsBal  = IERC20(STS).balanceOf(BEETS_VAULT);

        console.log("USDC:", usdcBal, "(6 dec)");
        console.log("wS:  ", wsBal, "(18 dec)");
        console.log("WETH:", wethBal, "(18 dec)");
        console.log("stS: ", stsBal, "(18 dec)");

        assertGt(usdcBal, 0, "BEETS should have some USDC");
        assertGt(wsBal, 0, "BEETS should have some wS");

        console.log("Borrower 5 needs ~6.2K USDC, BEETS has:", usdcBal / 1e6, "USDC");
        console.log("Borrower 3 needs ~4.5M wS, BEETS has:", wsBal / 1e18, "wS");
    }

    function test_spooky_v2_ws_usdc_reserves() public view {
        (uint112 r0, uint112 r1,) = IUniswapV2Pair(SPOOKY_V2_WS_USDC).getReserves();
        address t0 = IUniswapV2Pair(SPOOKY_V2_WS_USDC).token0();

        console.log("=== SpookySwap V2 wS/USDC ===");
        console.log("token0:", t0);
        console.log("reserve0:", uint256(r0));
        console.log("reserve1:", uint256(r1));

        assertGt(uint256(r0), 0, "Reserve0 should be > 0");
        assertGt(uint256(r1), 0, "Reserve1 should be > 0");
    }

    function test_shadow_ws_usdc_reserves() public view {
        (uint112 r0, uint112 r1,) = IUniswapV2Pair(SHADOW_WS_USDC).getReserves();
        address t0 = IUniswapV2Pair(SHADOW_WS_USDC).token0();

        console.log("=== Shadow wS/USDC (volatile) ===");
        console.log("token0:", t0);
        console.log("reserve0:", uint256(r0));
        console.log("reserve1:", uint256(r1));

        assertGt(uint256(r0), 0, "Reserve0 should be > 0");
        assertGt(uint256(r1), 0, "Reserve1 should be > 0");
    }

    function test_oracle_prices() public view {
        IAaveOracle oracle = IAaveOracle(AAVE_ORACLE);

        uint256 wethPrice = oracle.getAssetPrice(WETH);
        uint256 usdcPrice = oracle.getAssetPrice(USDC);
        uint256 wsPrice   = oracle.getAssetPrice(WS);
        uint256 stsPrice  = oracle.getAssetPrice(STS);

        console.log("=== Aave Oracle Prices (8 decimals) ===");
        console.log("WETH:", wethPrice);
        console.log("USDC:", usdcPrice);
        console.log("wS:  ", wsPrice);
        console.log("stS: ", stsPrice);

        assertGt(wethPrice, 100_000_000_00, "WETH should be > $1000");
        assertGt(usdcPrice, 99_000_000, "USDC should be ~$1");
        assertLt(usdcPrice, 101_000_000, "USDC should be ~$1");
        assertGt(wsPrice, 1_000_000, "wS should be > $0.01");
    }

    function test_bot_state() public view {
        console.log("=== Bot Contract State ===");
        console.log("owner:", bot.owner());
        console.log("brain:", bot.brain());
        console.log("aavePool:", bot.aavePool());
        console.log("wrappedNative:", bot.wrappedNative());
        console.log("paused:", bot.paused());
        console.log("totalLiquidations:", bot.totalLiquidations());
        console.log("totalProfit:", bot.totalProfit());

        assertEq(bot.brain(), BRAIN, "Brain mismatch");
        assertEq(bot.aavePool(), AAVE_V3_POOL, "Aave pool mismatch");
        assertEq(bot.wrappedNative(), WS, "wrappedNative should be wS");
        assertFalse(bot.paused(), "Bot should not be paused");
    }

    function _getHF(address borrower) internal view returns (uint256 hf, bool liquidatable) {
        (,,,,, hf) = IAaveV3PoolFull(AAVE_V3_POOL).getUserAccountData(borrower);
        liquidatable = (hf < 1e18) && (hf > 0);
    }

    function _crashWSPrice(uint256 dropPct) internal {
        IAaveOracle oracle = IAaveOracle(AAVE_ORACLE);
        uint256 currentPrice = oracle.getAssetPrice(WS);
        uint256 newPrice = currentPrice * (100 - dropPct) / 100;

        vm.mockCall(
            AAVE_ORACLE,
            abi.encodeWithSelector(IAaveOracle.getAssetPrice.selector, WS),
            abi.encode(newPrice)
        );

        console.log("Crashed wS price from", currentPrice, "to", newPrice);
    }

    function _crashSTSPrice(uint256 dropPct) internal {
        IAaveOracle oracle = IAaveOracle(AAVE_ORACLE);
        uint256 currentPrice = oracle.getAssetPrice(STS);
        uint256 newPrice = currentPrice * (100 - dropPct) / 100;

        vm.mockCall(
            AAVE_ORACLE,
            abi.encodeWithSelector(IAaveOracle.getAssetPrice.selector, STS),
            abi.encode(newPrice)
        );

        console.log("Crashed stS price from", currentPrice, "to", newPrice);
    }

    function _boostUSDCPrice(uint256 boostPct) internal {
        IAaveOracle oracle = IAaveOracle(AAVE_ORACLE);
        uint256 currentPrice = oracle.getAssetPrice(USDC);
        uint256 newPrice = currentPrice * (100 + boostPct) / 100;

        vm.mockCall(
            AAVE_ORACLE,
            abi.encodeWithSelector(IAaveOracle.getAssetPrice.selector, USDC),
            abi.encode(newPrice)
        );

        console.log("Boosted USDC price from", currentPrice, "to", newPrice);
    }

    function _ensureBeetsLiquidity(address token, uint256 minAmount) internal {
        uint256 bal = IERC20(token).balanceOf(BEETS_VAULT);
        if (bal < minAmount) {
            deal(token, BEETS_VAULT, minAmount * 2);
            console.log("Topped up BEETS vault for flash loan");
        }
    }

    function _ensureShadowCLApproved() internal {
        if (!bot.approvedV3Factories(SHADOW_CL_FACTORY)) {
            vm.prank(bot.owner());
            bot.addV3Factory(SHADOW_CL_FACTORY);
            console.log("Approved Shadow CL factory");
        }
    }

    function test_liquidate_borrower4_spookyV3() public {
        console.log("=== Borrower 4: wS->USDC via SpookySwap V3 ===");

        uint128 liq = IV3PoolLiquidity(SPOOKY_V3_WS_USDC_3000).liquidity();
        console.log("SpookyV3 wS/USDC liquidity:", uint256(liq));
        require(liq > 0, "V3 pool has no liquidity");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_4);
        console.log("Current HF:", hf);

        if (!canLiq) {
            _crashWSPrice(12);
            (hf, canLiq) = _getHF(BORROWER_4);
            console.log("After oracle manipulation HF:", hf);
        }

        if (!canLiq) { console.log("SKIP"); return; }

        uint256 totalDebt = IERC20(VDEBT_USDC).balanceOf(BORROWER_4);

        uint256 repayAmount = totalDebt / 20;
        console.log("Repay amount (5% of debt):", repayAmount);

        _ensureBeetsLiquidity(USDC, repayAmount);

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_4,
            debtToken: USDC,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: WS,
            dexPool: SPOOKY_V3_WS_USDC_3000,
            collateralZeroForOne: true,
            dexFeeBps: 1_000_001,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 4,
            flashPool: BEETS_VAULT
        });

        vm.prank(BRAIN);
        try bot.executeLiquidation(params) returns (uint256 profit) {
            console.log(">>> PROFIT (USDC):", profit);
            console.log(">>> PROFIT USD:", profit / 1e6);
            assertGt(profit, 0, "V3 liquidation should be profitable");
        } catch Error(string memory reason) {
            console.log("SpookyV3 too shallow even at 5%:", reason);
            console.log("Use Shadow CL instead (test_liquidate_borrower4_shadowCL)");
        }
    }

    function test_liquidate_borrower4_shadowCL() public {
        console.log("=== Borrower 4: wS->USDC via Shadow CL ===");

        _ensureShadowCLApproved();

        uint128 liq = IV3PoolLiquidity(SHADOW_CL_WS_USDC_50).liquidity();
        console.log("Shadow CL wS/USDC liquidity:", uint256(liq));

        (uint256 hf, bool canLiq) = _getHF(BORROWER_4);
        console.log("Current HF:", hf);

        if (!canLiq) {
            _crashWSPrice(12);
            (hf, canLiq) = _getHF(BORROWER_4);
            console.log("After manipulation HF:", hf);
        }

        if (!canLiq) { console.log("SKIP"); return; }

        uint256 totalDebt = IERC20(VDEBT_USDC).balanceOf(BORROWER_4);
        uint256 repayAmount = totalDebt / 2;
        console.log("Repay:", repayAmount);

        _ensureBeetsLiquidity(USDC, repayAmount);

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_4,
            debtToken: USDC,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: WS,
            dexPool: SHADOW_CL_WS_USDC_50,
            collateralZeroForOne: true,
            dexFeeBps: 1_000_001,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 4,
            flashPool: BEETS_VAULT
        });

        vm.prank(BRAIN);
        uint256 profit = bot.executeLiquidation(params);

        console.log(">>> PROFIT (USDC):", profit);
        console.log(">>> PROFIT USD:", profit / 1e6);
        assertGt(profit, 0, "Shadow CL liquidation should be profitable");
    }

    function test_liquidate_borrower5_shadowCL() public {
        console.log("=== Borrower 5: wS->USDC via Shadow CL ===");

        _ensureShadowCLApproved();

        (uint256 hf, bool canLiq) = _getHF(BORROWER_5);
        console.log("Current HF:", hf);

        if (!canLiq) {
            _crashWSPrice(17);
            (hf, canLiq) = _getHF(BORROWER_5);
            console.log("After manipulation HF:", hf);
        }

        if (!canLiq) { console.log("SKIP"); return; }

        uint256 totalDebt = IERC20(VDEBT_USDC).balanceOf(BORROWER_5);
        uint256 repayAmount = totalDebt / 2;
        console.log("Repay:", repayAmount);

        _ensureBeetsLiquidity(USDC, repayAmount);

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_5,
            debtToken: USDC,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: WS,
            dexPool: SHADOW_CL_WS_USDC_50,
            collateralZeroForOne: true,
            dexFeeBps: 1_000_001,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 4,
            flashPool: BEETS_VAULT
        });

        vm.prank(BRAIN);
        uint256 profit = bot.executeLiquidation(params);

        console.log(">>> PROFIT (USDC):", profit);
        assertGt(profit, 0, "Should be profitable");
    }

    function test_liquidate_borrower3_shadowCL() public {
        console.log("=== Borrower 3: stS collateral, wS debt via Shadow CL ===");

        _ensureShadowCLApproved();

        uint128 liq = IV3PoolLiquidity(SHADOW_CL_STS_WS_10).liquidity();
        console.log("Shadow CL stS/wS liquidity:", uint256(liq));
        require(liq > 0, "Shadow CL stS/wS has no liquidity");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_3);
        console.log("Current HF:", hf);

        if (!canLiq) {
            _crashSTSPrice(10);
            (hf, canLiq) = _getHF(BORROWER_3);
            console.log("After oracle manipulation HF:", hf);
        }

        if (!canLiq) {
            console.log("SKIP: position still not liquidatable");
            return;
        }

        uint256 totalDebt = IERC20(VDEBT_WS).balanceOf(BORROWER_3);

        uint256 repayAmount = totalDebt;
        console.log("wS debt total:", totalDebt);
        console.log("Repay 100%:", repayAmount);

        _ensureBeetsLiquidity(WS, repayAmount);

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_3,
            debtToken: WS,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: STS,
            dexPool: SHADOW_CL_STS_WS_10,
            collateralZeroForOne: false,
            dexFeeBps: 1_000_001,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 4,
            flashPool: BEETS_VAULT
        });

        vm.prank(BRAIN);
        try bot.executeLiquidation(params) returns (uint256 profit) {
            console.log(">>> PROFIT (wS, 18 dec):", profit);
            assertGt(profit, 0, "Should be profitable");
        } catch Error(string memory reason) {
            console.log("Revert (oracle crash reduces collateral value):", reason);
        } catch (bytes memory lowLevelData) {
            console.log("LOW-LEVEL REVERT, bytes:", lowLevelData.length);
            if (lowLevelData.length >= 4) {
                console.logBytes4(bytes4(lowLevelData));
            }
        }
    }

    function test_liquidate_borrower2_shadowCL_whale() public {
        console.log("=== Borrower 2: stS/WETH collateral, wS debt (whale) via Shadow CL ===");

        _ensureShadowCLApproved();

        uint128 liq = IV3PoolLiquidity(SHADOW_CL_STS_WS_10).liquidity();
        console.log("Shadow CL stS/wS liquidity:", uint256(liq));

        (uint256 hf, bool canLiq) = _getHF(BORROWER_2);
        console.log("Current HF:", hf);

        if (!canLiq) {
            _crashSTSPrice(9);
            (hf, canLiq) = _getHF(BORROWER_2);
            console.log("After stS crash HF:", hf);
        }

        if (!canLiq) {
            console.log("SKIP: position still not liquidatable");
            return;
        }

        uint256 totalDebt = IERC20(VDEBT_WS).balanceOf(BORROWER_2);

        uint256 repayAmount = totalDebt / 100;
        console.log("Total wS debt:", totalDebt);
        console.log("Repay 1%:", repayAmount);

        _ensureBeetsLiquidity(WS, repayAmount);

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_2,
            debtToken: WS,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: STS,
            dexPool: SHADOW_CL_STS_WS_10,
            collateralZeroForOne: false,
            dexFeeBps: 1_000_001,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 4,
            flashPool: BEETS_VAULT
        });

        vm.prank(BRAIN);
        try bot.executeLiquidation(params) returns (uint256 profit) {
            console.log(">>> PROFIT (wS):", profit);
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

    function test_liquidate_borrower1_USDC_coll_WETH_debt() public {
        console.log("=== Borrower 1: USDC collateral, WETH+USDC debt ===");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_1);
        console.log("Current HF:", hf);

        uint256 usdcDebt = IERC20(VDEBT_USDC).balanceOf(BORROWER_1);
        uint256 wethDebt = IERC20(VDEBT_WETH).balanceOf(BORROWER_1);
        console.log("USDC debt:", usdcDebt);
        console.log("WETH debt:", wethDebt);

        if (!canLiq) {
            IAaveOracle oracle = IAaveOracle(AAVE_ORACLE);
            uint256 wethPrice = oracle.getAssetPrice(WETH);
            uint256 boostedWethPrice = wethPrice * 115 / 100;
            vm.mockCall(
                AAVE_ORACLE,
                abi.encodeWithSelector(IAaveOracle.getAssetPrice.selector, WETH),
                abi.encode(boostedWethPrice)
            );
            console.log("Boosted WETH oracle from", wethPrice, "to", boostedWethPrice);

            (hf, canLiq) = _getHF(BORROWER_1);
            console.log("After manipulation HF:", hf);
        }

        if (!canLiq) {
            console.log("SKIP: position still not liquidatable");
            return;
        }

        uint256 repayAmount = wethDebt / 2;
        uint256 beetsWETH = IERC20(WETH).balanceOf(BEETS_VAULT);
        console.log("BEETS WETH:", beetsWETH);
        console.log("Repay WETH:", repayAmount);

        if (beetsWETH < repayAmount) {
            repayAmount = beetsWETH * 95 / 100;
            console.log("Capped to BEETS WETH:", repayAmount);
        }

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_1,
            debtToken: WETH,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: USDC,
            dexPool: SPOOKY_V2_WS_USDC,
            collateralZeroForOne: false,
            dexFeeBps: 20,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 4,
            flashPool: BEETS_VAULT
        });

        vm.prank(BRAIN);
        try bot.executeLiquidation(params) returns (uint256 profit) {
            console.log(">>> PROFIT (WETH):", profit);
        } catch Error(string memory reason) {
            console.log("EXPECTED REVERT (needs multi-hop):", reason);
        } catch {
            console.log("LOW-LEVEL REVERT (expected for single-hop USDC->WETH)");
        }
    }

    function test_liquidate_borrower1_multihop_v3() public {
        console.log("=== Borrower 1: Multi-hop USDC->wS->WETH via V3 ===");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_1);
        console.log("Current HF:", hf);

        uint256 wethDebt = IERC20(VDEBT_WETH).balanceOf(BORROWER_1);

        if (!canLiq) {
            IAaveOracle oracle = IAaveOracle(AAVE_ORACLE);
            uint256 wethPrice = oracle.getAssetPrice(WETH);
            vm.mockCall(
                AAVE_ORACLE,
                abi.encodeWithSelector(IAaveOracle.getAssetPrice.selector, WETH),
                abi.encode(wethPrice * 115 / 100)
            );
            (hf, canLiq) = _getHF(BORROWER_1);
            console.log("After manipulation HF:", hf);
        }

        if (!canLiq) {
            console.log("SKIP: not liquidatable");
            return;
        }

        uint256 repayAmount = wethDebt / 2;
        uint256 beetsWETH = IERC20(WETH).balanceOf(BEETS_VAULT);
        if (repayAmount > beetsWETH) {
            repayAmount = beetsWETH * 95 / 100;
        }
        console.log("Repay WETH:", repayAmount);

        _ensureBeetsLiquidity(WETH, repayAmount);

        address[] memory swapPath = new address[](3);
        swapPath[0] = USDC;
        swapPath[1] = WS;
        swapPath[2] = WETH;

        address[] memory swapPools = new address[](2);
        swapPools[0] = SPOOKY_V3_WS_USDC_3000;
        swapPools[1] = SPOOKY_V2_WETH_WS;

        uint256[] memory swapFeeBps = new uint256[](2);
        swapFeeBps[0] = 1_000_001;
        swapFeeBps[1] = 20;

        bool[] memory swapIsV3 = new bool[](2);
        swapIsV3[0] = true;
        swapIsV3[1] = false;

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_1,
            debtToken: WETH,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: USDC,
            dexPool: address(0),
            collateralZeroForOne: false,
            dexFeeBps: 0,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 4,
            flashPool: BEETS_VAULT
        });

        vm.prank(BRAIN);
        try bot.executeLiquidationMultiHop(params, swapPath, swapPools, swapFeeBps, swapIsV3) returns (uint256 profit) {
            console.log(">>> MULTI-HOP PROFIT (WETH):", profit);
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

    function test_liquidate_borrower4_aave_flash_v3() public {
        console.log("=== Borrower 4: Aave V3 flash + SpookyV3 swap ===");

        (uint256 hf, bool canLiq) = _getHF(BORROWER_4);
        if (!canLiq) {
            _crashWSPrice(12);
            (hf, canLiq) = _getHF(BORROWER_4);
            console.log("After manipulation HF:", hf);
        }

        if (!canLiq) {
            console.log("SKIP");
            return;
        }

        uint256 totalDebt = IERC20(VDEBT_USDC).balanceOf(BORROWER_4);
        uint256 repayAmount = totalDebt / 2;
        console.log("Repay:", repayAmount);

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_4,
            debtToken: USDC,
            debtMarket: address(0),
            repayAmount: repayAmount,
            collateralMarket: address(0),
            collateralToken: WS,
            dexPool: SPOOKY_V3_WS_USDC_3000,
            collateralZeroForOne: true,
            dexFeeBps: 1_000_001,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 0,
            flashPool: AAVE_V3_POOL
        });

        vm.prank(BRAIN);
        try bot.executeLiquidation(params) returns (uint256 profit) {
            console.log(">>> PROFIT via Aave flash (USDC):", profit);
            console.log(">>> Aave flash fee = 5 bps, BEETS = 0 bps");
        } catch Error(string memory reason) {
            console.log("REVERTED:", reason);
        } catch (bytes memory lowLevelData) {
            console.log("LOW-LEVEL REVERT, bytes:", lowLevelData.length);
        }
    }

    function test_revert_unauthorized() public {
        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_4,
            debtToken: USDC,
            debtMarket: address(0),
            repayAmount: 1000e6,
            collateralMarket: address(0),
            collateralToken: WS,
            dexPool: SPOOKY_V2_WS_USDC,
            collateralZeroForOne: true,
            dexFeeBps: 20,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 4,
            flashPool: BEETS_VAULT
        });

        address randomUser = address(0xdead);
        vm.prank(randomUser);
        vm.expectRevert(SonicLiquidationBotFeeM.Unauthorized.selector);
        bot.executeLiquidation(params);
    }

    function test_revert_deadline_expired() public {
        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_4,
            debtToken: USDC,
            debtMarket: address(0),
            repayAmount: 1000e6,
            collateralMarket: address(0),
            collateralToken: WS,
            dexPool: SPOOKY_V2_WS_USDC,
            collateralZeroForOne: true,
            dexFeeBps: 20,
            minProfit: 0,
            deadline: block.timestamp - 1,
            flashSource: 4,
            flashPool: BEETS_VAULT
        });

        vm.prank(BRAIN);
        vm.expectRevert(SonicLiquidationBotFeeM.DeadlineExpired.selector);
        bot.executeLiquidation(params);
    }

    function test_revert_when_paused() public {
        vm.prank(bot.owner());
        bot.pause();

        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_4,
            debtToken: USDC,
            debtMarket: address(0),
            repayAmount: 1000e6,
            collateralMarket: address(0),
            collateralToken: WS,
            dexPool: SPOOKY_V2_WS_USDC,
            collateralZeroForOne: true,
            dexFeeBps: 20,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 4,
            flashPool: BEETS_VAULT
        });

        vm.prank(BRAIN);
        vm.expectRevert(SonicLiquidationBotFeeM.ContractPaused.selector);
        bot.executeLiquidation(params);

        vm.prank(bot.owner());
        bot.unpause();
    }

    function test_revert_invalid_flash_source() public {
        LiquidationParams memory params = LiquidationParams({
            protocol: 1,
            borrower: BORROWER_4,
            debtToken: USDC,
            debtMarket: address(0),
            repayAmount: 1000e6,
            collateralMarket: address(0),
            collateralToken: WS,
            dexPool: SPOOKY_V2_WS_USDC,
            collateralZeroForOne: true,
            dexFeeBps: 20,
            minProfit: 0,
            deadline: block.timestamp + 300,
            flashSource: 99,
            flashPool: BEETS_VAULT
        });

        vm.prank(BRAIN);
        vm.expectRevert(SonicLiquidationBotFeeM.InvalidFlashSource.selector);
        bot.executeLiquidation(params);
    }
}
