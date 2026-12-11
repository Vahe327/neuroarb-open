// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.19;

interface IUniswapV2Pair_Lib {
    function getReserves() external view returns (uint112 reserve0, uint112 reserve1, uint32 blockTimestampLast);
}

interface IUniswapV3Pool_Lib {
    function slot0() external view returns (
        uint160 sqrtPriceX96, int24 tick, uint16 observationIndex,
        uint16 observationCardinality, uint16 observationCardinalityNext,
        uint8 feeProtocol, bool unlocked
    );
    function liquidity() external view returns (uint128);
}

interface IAlgebraPool_Lib {
    function globalState() external view returns (
        uint160 sqrtPriceX96, int24 tick, uint16 fee,
        uint16 timepointIndex, uint8 communityFeeToken0,
        uint8 communityFeeToken1, bool unlocked
    );
    function liquidity() external view returns (uint128);
}

interface IAlgebraV4Pool_Lib {
    function globalState() external view returns (
        uint160 sqrtPriceX96, int24 tick, uint16 fee,
        uint16 timepointIndex, uint16 communityFee, bool unlocked
    );
    function liquidity() external view returns (uint128);
}

interface ISolidlyPair_Lib {
    function getAmountOut(uint256 amountIn, address tokenIn) external view returns (uint256);
}

interface ILBPair_Lib {
    function getReservesAndId() external view returns (uint256 reserveX, uint256 reserveY, uint256 activeId);
    function getBinStep() external view returns (uint16);
}

library FullMath {
    function mulDiv(
        uint256 a,
        uint256 b,
        uint256 denominator
    ) internal pure returns (uint256 result) {
        uint256 prod0;
        uint256 prod1;
        assembly {
            let mm := mulmod(a, b, not(0))
            prod0 := mul(a, b)
            prod1 := sub(sub(mm, prod0), lt(mm, prod0))
        }

        if (prod1 == 0) {
            require(denominator > 0, "FullMath: div by zero");
            assembly {
                result := div(prod0, denominator)
            }
            return result;
        }

        require(denominator > prod1, "FullMath: overflow");

        uint256 remainder;
        assembly {
            remainder := mulmod(a, b, denominator)
        }
        assembly {
            prod1 := sub(prod1, gt(remainder, prod0))
            prod0 := sub(prod0, remainder)
        }

        uint256 twos = denominator & (~denominator + 1);
        assembly {
            denominator := div(denominator, twos)
            prod0 := div(prod0, twos)
            twos := add(div(sub(0, twos), twos), 1)
        }
        prod0 |= prod1 * twos;

        uint256 inv = (3 * denominator) ^ 2;
        inv *= 2 - denominator * inv;
        inv *= 2 - denominator * inv;
        inv *= 2 - denominator * inv;
        inv *= 2 - denominator * inv;
        inv *= 2 - denominator * inv;
        inv *= 2 - denominator * inv;

        result = prod0 * inv;
    }
}

library SonicFlashBotLib {
    using FullMath for uint256;

    uint160 internal constant MIN_SQRT_RATIO = 4295128739;
    uint160 internal constant MAX_SQRT_RATIO = 1461446703485210103287273052203988822378723970342;
    uint256 internal constant Q96 = 0x1000000000000000000000000;

    function getV2AmountOut(
        uint256 amountIn,
        uint256 reserveIn,
        uint256 reserveOut,
        uint256 feeBps
    ) public pure returns (uint256 amountOut) {
        require(amountIn > 0, "V2: zero input");
        require(reserveIn > 0 && reserveOut > 0, "V2: zero reserves");
        require(feeBps < 10000, "V2: fee >= 100%");

        uint256 amountInWithFee = amountIn * (10000 - feeBps);
        uint256 numerator = amountInWithFee * reserveOut;
        uint256 denominator = reserveIn * 10000 + amountInWithFee;
        amountOut = numerator / denominator;
    }

    function getV3AmountOut(
        uint256 amountIn,
        uint160 sqrtPriceX96,
        uint128 liq,
        uint24 fee,
        bool zeroForOne
    ) public pure returns (uint256 amountOut) {
        require(amountIn > 0, "V3: zero input");
        require(sqrtPriceX96 > 0, "V3: zero sqrtPrice");
        require(liq > 0, "V3: zero liquidity");
        require(fee < 1000000, "V3: fee >= 100%");

        uint256 amountInAfterFee = FullMath.mulDiv(amountIn, uint256(1000000 - fee), 1000000);

        if (zeroForOne) {
            uint256 addend = FullMath.mulDiv(amountInAfterFee, uint256(sqrtPriceX96), Q96);
            uint256 denominator = uint256(liq) + addend;
            require(denominator > 0, "V3: denominator overflow");

            uint256 sqrtPriceNewX96 = FullMath.mulDiv(uint256(sqrtPriceX96), uint256(liq), denominator);
            require(sqrtPriceNewX96 >= MIN_SQRT_RATIO, "V3: price below min");

            uint256 delta = uint256(sqrtPriceX96) - sqrtPriceNewX96;
            amountOut = FullMath.mulDiv(uint256(liq), delta, Q96);
        } else {
            uint256 deltaSqrtPrice = FullMath.mulDiv(amountInAfterFee, Q96, uint256(liq));
            uint256 sqrtPriceNewX96 = uint256(sqrtPriceX96) + deltaSqrtPrice;
            require(sqrtPriceNewX96 <= MAX_SQRT_RATIO, "V3: price above max");

            uint256 amount0AtCurrent = FullMath.mulDiv(uint256(liq), Q96, uint256(sqrtPriceX96));
            uint256 amount0AtNew = FullMath.mulDiv(uint256(liq), Q96, sqrtPriceNewX96);
            amountOut = amount0AtCurrent - amount0AtNew;
        }
    }

    function getLBAmountOut(
        uint256 amountIn,
        uint256 reserveX,
        uint256 reserveY,
        uint256 activeId,
        uint16 binStep,
        bool swapForY
    ) public pure returns (uint256 amountOut) {
        require(amountIn > 0, "LB: zero input");
        activeId;

        uint256 reserveIn;
        uint256 reserveOut;

        if (swapForY) {
            reserveIn = reserveX;
            reserveOut = reserveY;
        } else {
            reserveIn = reserveY;
            reserveOut = reserveX;
        }

        require(reserveOut > 0, "LB: zero output reserve");

        uint256 feeBps = uint256(binStep);
        require(feeBps < 10000, "LB: fee >= 100%");

        uint256 amountInAfterFee = amountIn * (10000 - feeBps) / 10000;
        if (amountInAfterFee == 0) return 0;

        if (reserveIn > 0) {
            amountOut = FullMath.mulDiv(amountInAfterFee, reserveOut, reserveIn);
        } else {
            return 0;
        }

        if (amountOut > reserveOut) {
            amountOut = reserveOut;
        }
    }

    function getSolidlyStableAmountOut(
        uint256 amountIn,
        uint256 reserveIn,
        uint256 reserveOut,
        uint8 decimalsIn,
        uint8 decimalsOut,
        uint256 feeBps
    ) public pure returns (uint256 amountOut) {
        require(amountIn > 0, "Stable: zero input");
        require(reserveIn > 0 && reserveOut > 0, "Stable: zero reserves");
        require(feeBps < 10000, "Stable: fee >= 100%");

        uint256 amountInAfterFee = amountIn * (10000 - feeBps) / 10000;

        uint256 precisionIn = 10 ** uint256(decimalsIn);
        uint256 precisionOut = 10 ** uint256(decimalsOut);

        uint256 x = reserveIn * 1e18 / precisionIn;
        uint256 y = reserveOut * 1e18 / precisionOut;
        uint256 dx = amountInAfterFee * 1e18 / precisionIn;

        uint256 k = _k(x, y);
        uint256 x1 = x + dx;
        uint256 y1 = _getY(x1, k, y);

        if (y > y1) {
            amountOut = (y - y1) * precisionOut / 1e18;
        } else {
            amountOut = 0;
        }
    }

    function _k(uint256 x, uint256 y) public pure returns (uint256) {
        uint256 _x2 = x * x / 1e18;
        uint256 _y2 = y * y / 1e18;
        uint256 _xy = x * y / 1e18;
        return _xy * (_x2 + _y2) / 1e18;
    }

    function _f(uint256 x0, uint256 y) public pure returns (uint256) {
        uint256 _x0_2 = x0 * x0 / 1e18;
        uint256 _y_2 = y * y / 1e18;
        uint256 _x0y = x0 * y / 1e18;
        uint256 a = _x0_2 * _x0y / 1e18;
        uint256 b = _y_2 * _x0y / 1e18;
        return a + b;
    }

    function _d(uint256 x0, uint256 y) public pure returns (uint256) {
        uint256 x0_3 = (x0 * x0 / 1e18) * x0 / 1e18;
        uint256 term2 = 3 * x0 * (y * y / 1e18) / 1e18;
        return x0_3 + term2;
    }

    function _getY(uint256 x0, uint256 xy, uint256 y) public pure returns (uint256) {
        for (uint256 i = 0; i < 255; ) {
            uint256 k_current = _k(x0, y);
            uint256 dy;

            if (k_current > xy) {
                uint256 diff = k_current - xy;
                uint256 deriv = _d(x0, y);
                if (deriv == 0) break;
                dy = diff * 1e18 / deriv;
                if (dy == 0) dy = 1;
                if (dy > y) {
                    y = y / 2;
                    dy = y;
                } else {
                    y = y - dy;
                }
            } else {
                uint256 diff = xy - k_current;
                uint256 deriv = _d(x0, y);
                if (deriv == 0) break;
                dy = diff * 1e18 / deriv;
                if (dy == 0) dy = 1;
                y = y + dy;
            }

            if (dy <= 1) break;
            unchecked { ++i; }
        }
        return y;
    }

    function simulateV2Swap(
        address poolAddr,
        uint256 amountIn,
        bool zeroForOne,
        uint24 fee
    ) public view returns (uint256) {
        (uint112 r0, uint112 r1, ) = IUniswapV2Pair_Lib(poolAddr).getReserves();
        uint256 reserveIn;
        uint256 reserveOut;
        if (zeroForOne) {
            reserveIn = uint256(r0);
            reserveOut = uint256(r1);
        } else {
            reserveIn = uint256(r1);
            reserveOut = uint256(r0);
        }
        return getV2AmountOut(amountIn, reserveIn, reserveOut, uint256(fee));
    }

    function simulateSolidlySwap(
        address poolAddr,
        uint256 amountIn,
        address tokenIn
    ) public view returns (uint256) {
        return ISolidlyPair_Lib(poolAddr).getAmountOut(amountIn, tokenIn);
    }

    function simulateV3Swap(
        address poolAddr,
        uint256 amountIn,
        bool zeroForOne,
        uint24 fee
    ) public view returns (uint256) {
        (uint160 sqrtPriceX96, , , , , , ) = IUniswapV3Pool_Lib(poolAddr).slot0();
        uint128 liq = IUniswapV3Pool_Lib(poolAddr).liquidity();

        if (liq == 0 || sqrtPriceX96 == 0) return 0;

        uint256 tickCapacity;
        if (zeroForOne) {
            tickCapacity = FullMath.mulDiv(uint256(liq), uint256(sqrtPriceX96), Q96);
        } else {
            tickCapacity = FullMath.mulDiv(uint256(liq), Q96, uint256(sqrtPriceX96));
        }

        if (tickCapacity == 0) return 0;

        uint256 ratioPct = amountIn * 100 / tickCapacity;

        if (ratioPct <= 2) {
            return getV3AmountOut(amountIn, sqrtPriceX96, liq, fee, zeroForOne);
        }

        uint256 crossings = ratioPct / 5;
        if (crossings > 5) crossings = 5;

        uint256 effLiq = uint256(liq);
        for (uint256 c = 0; c < crossings; ) {
            effLiq = effLiq * 65 / 100;
            unchecked { ++c; }
        }

        if (effLiq == 0) return 0;

        if (ratioPct > 20) {
            amountIn = tickCapacity * 20 / 100;
        }

        return getV3AmountOut(amountIn, sqrtPriceX96, uint128(effLiq), fee, zeroForOne);
    }

    function simulateAlgebraSwap(
        address poolAddr,
        uint256 amountIn,
        bool zeroForOne
    ) public view returns (uint256) {
        uint160 sqrtPriceX96;
        uint16 dynamicFee;
        try IAlgebraV4Pool_Lib(poolAddr).globalState() returns (
            uint160 sp, int24, uint16 fee, uint16, uint16, bool
        ) {
            sqrtPriceX96 = sp;
            dynamicFee = fee;
        } catch {
            (sqrtPriceX96, , dynamicFee, , , , ) = IAlgebraPool_Lib(poolAddr).globalState();
        }
        uint128 liq = IAlgebraPool_Lib(poolAddr).liquidity();

        if (liq == 0 || sqrtPriceX96 == 0) return 0;

        uint256 tickCapacity;
        if (zeroForOne) {
            tickCapacity = FullMath.mulDiv(uint256(liq), uint256(sqrtPriceX96), Q96);
        } else {
            tickCapacity = FullMath.mulDiv(uint256(liq), Q96, uint256(sqrtPriceX96));
        }

        if (tickCapacity == 0) return 0;

        uint256 ratioPct = amountIn * 100 / tickCapacity;

        if (ratioPct <= 2) {
            return getV3AmountOut(amountIn, sqrtPriceX96, liq, uint24(dynamicFee), zeroForOne);
        }

        uint256 crossings = ratioPct / 5;
        if (crossings > 5) crossings = 5;

        uint256 effLiq = uint256(liq);
        for (uint256 c = 0; c < crossings; ) {
            effLiq = effLiq * 65 / 100;
            unchecked { ++c; }
        }

        if (effLiq == 0) return 0;

        if (ratioPct > 20) {
            amountIn = tickCapacity * 20 / 100;
        }

        return getV3AmountOut(amountIn, sqrtPriceX96, uint128(effLiq), uint24(dynamicFee), zeroForOne);
    }

    function simulateLBSwap(
        address poolAddr,
        uint256 amountIn,
        bool swapForY
    ) public view returns (uint256) {
        (uint256 rx, uint256 ry, uint256 aid) = ILBPair_Lib(poolAddr).getReservesAndId();
        uint16 bs = ILBPair_Lib(poolAddr).getBinStep();
        return getLBAmountOut(amountIn, rx, ry, aid, bs, swapForY);
    }
}
