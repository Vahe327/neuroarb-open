// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.19;

library SonicFlashBotDebug {
    event SimHop(
        uint256 indexed hop,
        uint256 poolIndex,
        uint8   poolType,
        address pool,
        uint256 amountIn,
        uint256 amountOut,
        address tokenIn,
        address tokenOut
    );

    event ExecHop(
        uint256 indexed hop,
        uint256 poolIndex,
        uint8   poolType,
        address pool,
        uint256 amountIn,
        uint256 amountOut,
        uint256 balanceBefore,
        uint256 balanceAfter
    );

    event FlashCallbackStart(
        address flashToken,
        uint256 flashAmount,
        uint256 feeAmount,
        uint256 contractBalanceBefore
    );

    event FlashCallbackEnd(
        uint256 finalAmount,
        uint256 totalRepayment,
        uint256 minProfit,
        uint256 contractBalanceAfter,
        bool    profitable
    );

    event SimRouteResult(
        uint256 startAmount,
        uint256 finalAmount,
        uint256 numSteps
    );

    event V3CallbackDebug(
        address pool,
        int256  amount0Delta,
        int256  amount1Delta,
        address tokenIn,
        uint256 amountOwed
    );

    event DebugRouteResult(
        uint256 simOutput,
        uint256 execOutput,
        string  status
    );
}
