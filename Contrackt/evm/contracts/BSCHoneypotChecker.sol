// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.24;

interface IERC20 {
    function balanceOf(address account) external view returns (uint256);
    function approve(address spender, uint256 amount) external returns (bool);
    function transfer(address to, uint256 amount) external returns (bool);
    function totalSupply() external view returns (uint256);
    function decimals() external view returns (uint8);
    function name() external view returns (string memory);
    function symbol() external view returns (string memory);
    function allowance(address owner, address spender) external view returns (uint256);
}

interface IUniswapV2Router {
    function swapExactTokensForTokens(
        uint256 amountIn,
        uint256 amountOutMin,
        address[] calldata path,
        address to,
        uint256 deadline
    ) external returns (uint256[] memory amounts);

    function swapExactTokensForTokensSupportingFeeOnTransferTokens(
        uint256 amountIn,
        uint256 amountOutMin,
        address[] calldata path,
        address to,
        uint256 deadline
    ) external;

    function getAmountsOut(uint256 amountIn, address[] calldata path)
        external view returns (uint256[] memory amounts);

    function factory() external view returns (address);
}

interface IUniswapV2Factory {
    function getPair(address tokenA, address tokenB) external view returns (address pair);
}

interface IUniswapV2Pair {
    function getReserves() external view returns (uint112 reserve0, uint112 reserve1, uint32 blockTimestampLast);
    function token0() external view returns (address);
    function token1() external view returns (address);
}

interface ISwapRouter {
    struct ExactInputSingleParams {
        address tokenIn;
        address tokenOut;
        uint24 fee;
        address recipient;
        uint256 deadline;
        uint256 amountIn;
        uint256 amountOutMinimum;
        uint160 sqrtPriceLimitX96;
    }

    function exactInputSingle(ExactInputSingleParams calldata params)
        external payable returns (uint256 amountOut);
}

interface ISolidlyRouter {
    struct Route {
        address from;
        address to;
        bool stable;
    }

    function swapExactTokensForTokens(
        uint256 amountIn,
        uint256 amountOutMin,
        Route[] calldata routes,
        address to,
        uint256 deadline
    ) external returns (uint256[] memory amounts);

    function getAmountsOut(
        uint256 amountIn,
        Route[] calldata routes
    ) external view returns (uint256[] memory amounts);
}

interface IDODOProxy {
    function dodoSwapV2TokenToToken(
        address fromToken,
        address toToken,
        uint256 fromTokenAmount,
        uint256 minReturnAmount,
        address[] calldata dodoPairs,
        uint256 directions,
        bool isIncentive,
        uint256 deadLine
    ) external returns (uint256 returnAmount);
}

contract BSCHoneypotChecker {
    enum PoolType { V2, V3, Solidly, DODO }

    struct TokenCheckRequest {
        address token;
        address baseToken;
        address router;
        PoolType poolType;
        uint24 fee;
        uint256 testAmount;
        address extraPool;
    }

    struct TokenCheckResult {
        bool isHoneypot;
        bool canBuy;
        bool canSell;
        uint16 buyTaxBps;
        uint16 sellTaxBps;
        uint8 riskScore;
        string reason;

        bool isProxy;
        bool hasMint;
        bool hasBurn;
        bool hasAccessControl;
    }

    uint16 constant HONEYPOT_TAX_THRESHOLD = 1000;

    uint16 constant WARNING_TAX_THRESHOLD = 500;

    bytes4 constant SEL_OWNER = 0x8da5cb5b;
    bytes4 constant SEL_RENOUNCE_OWNERSHIP = 0x715018a6;
    bytes4 constant SEL_TRANSFER_OWNERSHIP = 0xf2fde38b;

    bytes4 constant SEL_PAUSE = 0x8456cb59;
    bytes4 constant SEL_UNPAUSE = 0x3f4ba83a;

    bytes4 constant SEL_BLACKLIST_1 = 0x44337ea1;
    bytes4 constant SEL_BLACKLIST_2 = 0xfe575a87;
    bytes4 constant SEL_BLACKLIST_3 = 0x49bd5a5e;

    bytes4 constant SEL_MAX_TX_1 = 0x8c0b5e22;
    bytes4 constant SEL_MAX_TX_2 = 0x27c8f835;

    bytes4 constant SEL_MINT_1 = 0x40c10f19;
    bytes4 constant SEL_MINT_2 = 0xa0712d68;
    bytes4 constant SEL_MINT_3 = 0x6a627842;

    bytes4 constant SEL_BURN_1 = 0x42966c68;
    bytes4 constant SEL_BURN_2 = 0x9dc29fac;
    bytes4 constant SEL_BURN_3 = 0x44df8e70;

    bytes4 constant SEL_IMPLEMENTATION = 0x5c60da1b;
    bytes4 constant SEL_UPGRADE_TO = 0x3659cfe6;
    bytes4 constant SEL_UPGRADE_AND_CALL = 0x4f1ef286;

    bytes4 constant SEL_HAS_ROLE = 0x91d14854;
    bytes4 constant SEL_GRANT_ROLE = 0x2f2ff15d;
    bytes4 constant SEL_REVOKE_ROLE = 0xd547741f;

    function batchCheck(TokenCheckRequest[] calldata requests)
        external
        returns (TokenCheckResult[] memory results)
    {
        results = new TokenCheckResult[](requests.length);
        for (uint256 i = 0; i < requests.length; i++) {
            try this.checkToken(requests[i]) returns (TokenCheckResult memory r) {
                results[i] = r;
            } catch Error(string memory reason) {
                results[i] = TokenCheckResult({
                    isHoneypot: true,
                    canBuy: false,
                    canSell: false,
                    buyTaxBps: 0,
                    sellTaxBps: 0,
                    riskScore: 100,
                    reason: reason,
                    isProxy: false,
                    hasMint: false,
                    hasBurn: false,
                    hasAccessControl: false
                });
            } catch (bytes memory) {
                results[i] = TokenCheckResult({
                    isHoneypot: true,
                    canBuy: false,
                    canSell: false,
                    buyTaxBps: 0,
                    sellTaxBps: 0,
                    riskScore: 100,
                    reason: "Unknown revert",
                    isProxy: false,
                    hasMint: false,
                    hasBurn: false,
                    hasAccessControl: false
                });
            }
        }
    }

    function checkToken(TokenCheckRequest calldata req)
        external
        returns (TokenCheckResult memory result)
    {
        (bool erc20Valid, string memory erc20Reason) = _checkBasicERC20(req.token);
        if (!erc20Valid) {
            return TokenCheckResult({
                isHoneypot: true,
                canBuy: false,
                canSell: false,
                buyTaxBps: 0,
                sellTaxBps: 0,
                riskScore: 100,
                reason: erc20Reason,
                isProxy: false,
                hasMint: false,
                hasBurn: false,
                hasAccessControl: false
            });
        }

        BytecodeFlags memory flags = _checkBytecodeFlags(req.token);

        uint256 baseBalanceBefore = IERC20(req.baseToken).balanceOf(address(this));
        require(baseBalanceBefore >= req.testAmount, "Insufficient base token balance (stateOverride needed)");

        (bool canBuy, uint256 tokensBought, uint16 buyTax, string memory buyReason) = _simulateBuy(req);

        if (!canBuy) {
            uint8 earlyRiskScore = _calculateRiskScore(false, false, 10000, 0, flags);
            return TokenCheckResult({
                isHoneypot: true,
                canBuy: false,
                canSell: false,
                buyTaxBps: 10000,
                sellTaxBps: 0,
                riskScore: earlyRiskScore,
                reason: buyReason,
                isProxy: flags.isProxy,
                hasMint: flags.hasMint,
                hasBurn: flags.hasBurn,
                hasAccessControl: flags.hasAccessControl
            });
        }

        (bool canSell, uint16 sellTax, string memory sellReason) = _simulateSell(req, tokensBought);

        bool isHoneypot = !canBuy || !canSell || buyTax >= HONEYPOT_TAX_THRESHOLD || sellTax >= HONEYPOT_TAX_THRESHOLD;

        string memory reason;
        if (!canSell) {
            reason = sellReason;
        } else if (buyTax >= HONEYPOT_TAX_THRESHOLD) {
            reason = string(abi.encodePacked("Buy tax too high: ", _uint16ToString(buyTax), " bps"));
        } else if (sellTax >= HONEYPOT_TAX_THRESHOLD) {
            reason = string(abi.encodePacked("Sell tax too high: ", _uint16ToString(sellTax), " bps"));
        } else if (flags.hasBlacklist) {
            reason = "Has blacklist function";
        } else if (flags.isProxy) {
            reason = "Upgradeable proxy -- logic can change";
        } else if (flags.hasMint && flags.hasOwner) {
            reason = "Mintable with active owner -- inflation risk";
        } else {
            reason = "";
        }

        uint8 riskScore = _calculateRiskScore(canBuy, canSell, buyTax, sellTax, flags);

        return TokenCheckResult({
            isHoneypot: isHoneypot,
            canBuy: canBuy,
            canSell: canSell,
            buyTaxBps: buyTax,
            sellTaxBps: sellTax,
            riskScore: riskScore,
            reason: reason,
            isProxy: flags.isProxy,
            hasMint: flags.hasMint,
            hasBurn: flags.hasBurn,
            hasAccessControl: flags.hasAccessControl
        });
    }

    function _checkBasicERC20(address token) internal view returns (bool valid, string memory reason) {
        uint256 codeSize;
        assembly { codeSize := extcodesize(token) }
        if (codeSize == 0) {
            return (false, "No contract code");
        }

        try IERC20(token).totalSupply() returns (uint256 supply) {
            if (supply == 0) {
                return (false, "Zero total supply");
            }
        } catch {
            return (false, "totalSupply() failed");
        }

        try IERC20(token).decimals() returns (uint8 dec) {
            if (dec > 36) {
                return (false, "Invalid decimals");
            }
        } catch {
            return (false, "decimals() failed");
        }

        return (true, "");
    }

    struct BytecodeFlags {
        bool hasOwner;
        bool hasPause;
        bool hasBlacklist;
        bool hasMint;
        bool hasBurn;
        bool isProxy;
        bool hasAccessControl;
        bool hasMaxTx;
    }

    function _checkBytecodeFlags(address token) internal view returns (BytecodeFlags memory flags) {
        bytes memory code;
        assembly {
            let size := extcodesize(token)
            code := mload(0x40)
            mstore(0x40, add(code, add(size, 0x20)))
            mstore(code, size)
            extcodecopy(token, add(code, 0x20), 0, size)
        }

        flags.hasOwner = _containsSelector(code, SEL_OWNER)
            || _containsSelector(code, SEL_TRANSFER_OWNERSHIP);

        flags.hasPause = _containsSelector(code, SEL_PAUSE)
            || _containsSelector(code, SEL_UNPAUSE);

        flags.hasBlacklist = _containsSelector(code, SEL_BLACKLIST_1)
            || _containsSelector(code, SEL_BLACKLIST_2)
            || _containsSelector(code, SEL_BLACKLIST_3);

        flags.hasMint = _containsSelector(code, SEL_MINT_1)
            || _containsSelector(code, SEL_MINT_2)
            || _containsSelector(code, SEL_MINT_3);

        flags.hasBurn = _containsSelector(code, SEL_BURN_1)
            || _containsSelector(code, SEL_BURN_2)
            || _containsSelector(code, SEL_BURN_3);

        flags.isProxy = _hasDelegatecall(code)
            || _containsSelector(code, SEL_IMPLEMENTATION)
            || _containsSelector(code, SEL_UPGRADE_TO)
            || _containsSelector(code, SEL_UPGRADE_AND_CALL);

        flags.hasAccessControl = _containsSelector(code, SEL_HAS_ROLE)
            || _containsSelector(code, SEL_GRANT_ROLE)
            || _containsSelector(code, SEL_REVOKE_ROLE);

        flags.hasMaxTx = _containsSelector(code, SEL_MAX_TX_1)
            || _containsSelector(code, SEL_MAX_TX_2);
    }

    function _containsSelector(bytes memory code, bytes4 selector) internal pure returns (bool) {
        if (code.length < 4) return false;
        uint256 target = uint32(selector);
        for (uint256 i = 0; i <= code.length - 4; i++) {
            uint256 val;
            assembly {
                val := shr(224, mload(add(add(code, 0x20), i)))
            }
            if (val == target) return true;
        }
        return false;
    }

    function _hasDelegatecall(bytes memory code) internal pure returns (bool) {
        for (uint256 i = 0; i < code.length; i++) {
            if (uint8(code[i]) == 0xF4) {
                return true;
            }
        }
        return false;
    }

    function _simulateBuy(TokenCheckRequest calldata req)
        internal
        returns (bool canBuy, uint256 tokensBought, uint16 buyTaxBps, string memory reason)
    {
        IERC20(req.baseToken).approve(req.router, req.testAmount);

        uint256 tokenBalanceBefore = IERC20(req.token).balanceOf(address(this));

        if (req.poolType == PoolType.V2) {
            return _buyV2(req, tokenBalanceBefore);
        } else if (req.poolType == PoolType.V3) {
            return _buyV3(req, tokenBalanceBefore);
        } else if (req.poolType == PoolType.Solidly) {
            return _buySolidly(req, tokenBalanceBefore);
        } else if (req.poolType == PoolType.DODO) {
            return _buyDODO(req, tokenBalanceBefore);
        }

        return (false, 0, 0, "Unknown pool type");
    }

    function _buyV2(TokenCheckRequest calldata req, uint256 tokenBalanceBefore)
        internal
        returns (bool canBuy, uint256 tokensBought, uint16 buyTaxBps, string memory reason)
    {
        address[] memory path = new address[](2);
        path[0] = req.baseToken;
        path[1] = req.token;

        uint256 expectedOut;
        try IUniswapV2Router(req.router).getAmountsOut(req.testAmount, path) returns (uint256[] memory amounts) {
            expectedOut = amounts[1];
            if (expectedOut == 0) {
                return (false, 0, 0, "V2: getAmountsOut returned 0");
            }
        } catch {
            return (false, 0, 0, "V2: getAmountsOut failed");
        }

        try IUniswapV2Router(req.router).swapExactTokensForTokens(
            req.testAmount, 0, path, address(this), block.timestamp
        ) {
        } catch {
            IERC20(req.baseToken).approve(req.router, req.testAmount);
            try IUniswapV2Router(req.router).swapExactTokensForTokensSupportingFeeOnTransferTokens(
                req.testAmount, 0, path, address(this), block.timestamp
            ) {
            } catch {
                return (false, 0, 0, "V2: buy swap failed");
            }
        }

        uint256 tokenBalanceAfter = IERC20(req.token).balanceOf(address(this));
        tokensBought = tokenBalanceAfter - tokenBalanceBefore;
        if (tokensBought == 0) {
            return (false, 0, 10000, "V2: received 0 tokens");
        }

        if (tokensBought >= expectedOut) {
            buyTaxBps = 0;
        } else {
            buyTaxBps = uint16((expectedOut - tokensBought) * 10000 / expectedOut);
        }

        return (true, tokensBought, buyTaxBps, "");
    }

    function _buyV3(TokenCheckRequest calldata req, uint256 tokenBalanceBefore)
        internal
        returns (bool canBuy, uint256 tokensBought, uint16 buyTaxBps, string memory reason)
    {
        try ISwapRouter(req.router).exactInputSingle(
            ISwapRouter.ExactInputSingleParams({
                tokenIn: req.baseToken,
                tokenOut: req.token,
                fee: req.fee,
                recipient: address(this),
                deadline: block.timestamp,
                amountIn: req.testAmount,
                amountOutMinimum: 0,
                sqrtPriceLimitX96: 0
            })
        ) returns (uint256 amountOut) {
            uint256 tokenBalanceAfter = IERC20(req.token).balanceOf(address(this));
            tokensBought = tokenBalanceAfter - tokenBalanceBefore;

            if (tokensBought == 0) {
                return (false, 0, 10000, "V3: received 0 tokens");
            }

            if (amountOut > 0 && tokensBought < amountOut) {
                buyTaxBps = uint16((amountOut - tokensBought) * 10000 / amountOut);
            } else {
                buyTaxBps = 0;
            }

            return (true, tokensBought, buyTaxBps, "");
        } catch Error(string memory err) {
            return (false, 0, 0, string(abi.encodePacked("V3: buy failed: ", err)));
        } catch {
            return (false, 0, 0, "V3: buy swap reverted");
        }
    }

    function _buySolidly(TokenCheckRequest calldata req, uint256 tokenBalanceBefore)
        internal
        returns (bool canBuy, uint256 tokensBought, uint16 buyTaxBps, string memory reason)
    {
        bool stable = req.fee == 1;

        ISolidlyRouter.Route[] memory routes = new ISolidlyRouter.Route[](1);
        routes[0] = ISolidlyRouter.Route({
            from: req.baseToken,
            to: req.token,
            stable: stable
        });

        uint256 expectedOut;
        try ISolidlyRouter(req.router).getAmountsOut(req.testAmount, routes) returns (uint256[] memory amounts) {
            expectedOut = amounts[amounts.length - 1];
            if (expectedOut == 0) {
                return (false, 0, 0, "Solidly: getAmountsOut returned 0");
            }
        } catch {
            return (false, 0, 0, "Solidly: getAmountsOut failed");
        }

        try ISolidlyRouter(req.router).swapExactTokensForTokens(
            req.testAmount, 0, routes, address(this), block.timestamp
        ) returns (uint256[] memory) {
        } catch {
            return (false, 0, 0, "Solidly: buy swap failed");
        }

        uint256 tokenBalanceAfter = IERC20(req.token).balanceOf(address(this));
        tokensBought = tokenBalanceAfter - tokenBalanceBefore;
        if (tokensBought == 0) {
            return (false, 0, 10000, "Solidly: received 0 tokens");
        }

        if (tokensBought >= expectedOut) {
            buyTaxBps = 0;
        } else {
            buyTaxBps = uint16((expectedOut - tokensBought) * 10000 / expectedOut);
        }

        return (true, tokensBought, buyTaxBps, "");
    }

    function _buyDODO(TokenCheckRequest calldata req, uint256 tokenBalanceBefore)
        internal
        returns (bool canBuy, uint256 tokensBought, uint16 buyTaxBps, string memory reason)
    {
        if (req.extraPool == address(0)) {
            return (false, 0, 0, "DODO: no pool address provided");
        }

        address[] memory dodoPairs = new address[](1);
        dodoPairs[0] = req.extraPool;

        try IDODOProxy(req.router).dodoSwapV2TokenToToken(
            req.baseToken,
            req.token,
            req.testAmount,
            0,
            dodoPairs,
            0,
            false,
            block.timestamp
        ) returns (uint256 returnAmount) {
            uint256 tokenBalanceAfter = IERC20(req.token).balanceOf(address(this));
            tokensBought = tokenBalanceAfter - tokenBalanceBefore;

            if (tokensBought == 0) {
                return (false, 0, 10000, "DODO: received 0 tokens");
            }

            if (returnAmount > 0 && tokensBought < returnAmount) {
                buyTaxBps = uint16((returnAmount - tokensBought) * 10000 / returnAmount);
            } else {
                buyTaxBps = 0;
            }

            return (true, tokensBought, buyTaxBps, "");
        } catch Error(string memory err) {
            return (false, 0, 0, string(abi.encodePacked("DODO: buy failed: ", err)));
        } catch {
            return (false, 0, 0, "DODO: buy swap reverted");
        }
    }

    function _simulateSell(TokenCheckRequest calldata req, uint256 amountToSell)
        internal
        returns (bool canSell, uint16 sellTaxBps, string memory reason)
    {
        IERC20(req.token).approve(req.router, amountToSell);

        uint256 baseBalanceBefore = IERC20(req.baseToken).balanceOf(address(this));

        if (req.poolType == PoolType.V2) {
            return _sellV2(req, amountToSell, baseBalanceBefore);
        } else if (req.poolType == PoolType.V3) {
            return _sellV3(req, amountToSell, baseBalanceBefore);
        } else if (req.poolType == PoolType.Solidly) {
            return _sellSolidly(req, amountToSell, baseBalanceBefore);
        } else if (req.poolType == PoolType.DODO) {
            return _sellDODO(req, amountToSell, baseBalanceBefore);
        }

        return (false, 0, "Unknown pool type");
    }

    function _sellV2(TokenCheckRequest calldata req, uint256 amountToSell, uint256 baseBalanceBefore)
        internal
        returns (bool canSell, uint16 sellTaxBps, string memory reason)
    {
        address[] memory path = new address[](2);
        path[0] = req.token;
        path[1] = req.baseToken;

        uint256 expectedOut;
        try IUniswapV2Router(req.router).getAmountsOut(amountToSell, path) returns (uint256[] memory amounts) {
            expectedOut = amounts[1];
        } catch {
            expectedOut = 0;
        }

        try IUniswapV2Router(req.router).swapExactTokensForTokens(
            amountToSell, 0, path, address(this), block.timestamp
        ) {
        } catch {
            IERC20(req.token).approve(req.router, amountToSell);
            try IUniswapV2Router(req.router).swapExactTokensForTokensSupportingFeeOnTransferTokens(
                amountToSell, 0, path, address(this), block.timestamp
            ) {
            } catch {
                return (false, 10000, "V2: sell swap failed (honeypot)");
            }
        }

        uint256 baseBalanceAfter = IERC20(req.baseToken).balanceOf(address(this));
        uint256 baseReceived = baseBalanceAfter - baseBalanceBefore;

        if (baseReceived == 0) {
            return (false, 10000, "V2: received 0 base tokens on sell");
        }

        if (expectedOut > 0 && baseReceived < expectedOut) {
            sellTaxBps = uint16((expectedOut - baseReceived) * 10000 / expectedOut);
        } else {
            sellTaxBps = 0;
        }

        return (true, sellTaxBps, "");
    }

    function _sellV3(TokenCheckRequest calldata req, uint256 amountToSell, uint256 baseBalanceBefore)
        internal
        returns (bool canSell, uint16 sellTaxBps, string memory reason)
    {
        try ISwapRouter(req.router).exactInputSingle(
            ISwapRouter.ExactInputSingleParams({
                tokenIn: req.token,
                tokenOut: req.baseToken,
                fee: req.fee,
                recipient: address(this),
                deadline: block.timestamp,
                amountIn: amountToSell,
                amountOutMinimum: 0,
                sqrtPriceLimitX96: 0
            })
        ) returns (uint256 amountOut) {
            uint256 baseBalanceAfter = IERC20(req.baseToken).balanceOf(address(this));
            uint256 baseReceived = baseBalanceAfter - baseBalanceBefore;

            if (baseReceived == 0) {
                return (false, 10000, "V3: received 0 base tokens on sell");
            }

            if (amountOut > 0 && baseReceived < amountOut) {
                sellTaxBps = uint16((amountOut - baseReceived) * 10000 / amountOut);
            } else {
                sellTaxBps = 0;
            }

            return (true, sellTaxBps, "");
        } catch Error(string memory err) {
            return (false, 10000, string(abi.encodePacked("V3: sell failed: ", err)));
        } catch {
            return (false, 10000, "V3: sell swap reverted (honeypot)");
        }
    }

    function _sellSolidly(TokenCheckRequest calldata req, uint256 amountToSell, uint256 baseBalanceBefore)
        internal
        returns (bool canSell, uint16 sellTaxBps, string memory reason)
    {
        bool stable = req.fee == 1;

        ISolidlyRouter.Route[] memory routes = new ISolidlyRouter.Route[](1);
        routes[0] = ISolidlyRouter.Route({
            from: req.token,
            to: req.baseToken,
            stable: stable
        });

        uint256 expectedOut;
        try ISolidlyRouter(req.router).getAmountsOut(amountToSell, routes) returns (uint256[] memory amounts) {
            expectedOut = amounts[amounts.length - 1];
        } catch {
            expectedOut = 0;
        }

        try ISolidlyRouter(req.router).swapExactTokensForTokens(
            amountToSell, 0, routes, address(this), block.timestamp
        ) returns (uint256[] memory) {
        } catch {
            return (false, 10000, "Solidly: sell swap failed (honeypot)");
        }

        uint256 baseBalanceAfter = IERC20(req.baseToken).balanceOf(address(this));
        uint256 baseReceived = baseBalanceAfter - baseBalanceBefore;

        if (baseReceived == 0) {
            return (false, 10000, "Solidly: received 0 base tokens on sell");
        }

        if (expectedOut > 0 && baseReceived < expectedOut) {
            sellTaxBps = uint16((expectedOut - baseReceived) * 10000 / expectedOut);
        } else {
            sellTaxBps = 0;
        }

        return (true, sellTaxBps, "");
    }

    function _sellDODO(TokenCheckRequest calldata req, uint256 amountToSell, uint256 baseBalanceBefore)
        internal
        returns (bool canSell, uint16 sellTaxBps, string memory reason)
    {
        if (req.extraPool == address(0)) {
            return (false, 10000, "DODO: no pool address");
        }

        address[] memory dodoPairs = new address[](1);
        dodoPairs[0] = req.extraPool;

        try IDODOProxy(req.router).dodoSwapV2TokenToToken(
            req.token,
            req.baseToken,
            amountToSell,
            0,
            dodoPairs,
            1,
            false,
            block.timestamp
        ) returns (uint256 returnAmount) {
            uint256 baseBalanceAfter = IERC20(req.baseToken).balanceOf(address(this));
            uint256 baseReceived = baseBalanceAfter - baseBalanceBefore;

            if (baseReceived == 0) {
                return (false, 10000, "DODO: received 0 base tokens on sell");
            }

            if (returnAmount > 0 && baseReceived < returnAmount) {
                sellTaxBps = uint16((returnAmount - baseReceived) * 10000 / returnAmount);
            } else {
                sellTaxBps = 0;
            }

            return (true, sellTaxBps, "");
        } catch Error(string memory err) {
            return (false, 10000, string(abi.encodePacked("DODO: sell failed: ", err)));
        } catch {
            return (false, 10000, "DODO: sell swap reverted (honeypot)");
        }
    }

    function _calculateRiskScore(
        bool canBuy,
        bool canSell,
        uint16 buyTaxBps,
        uint16 sellTaxBps,
        BytecodeFlags memory flags
    ) internal pure returns (uint8) {
        uint16 score = 0;

        if (!canBuy) score += 50;
        if (!canSell) score += 50;

        if (buyTaxBps >= HONEYPOT_TAX_THRESHOLD) {
            score += 30;
        } else if (buyTaxBps >= WARNING_TAX_THRESHOLD) {
            score += 15;
        } else if (buyTaxBps > 100) {
            score += 5;
        }

        if (sellTaxBps >= HONEYPOT_TAX_THRESHOLD) {
            score += 30;
        } else if (sellTaxBps >= WARNING_TAX_THRESHOLD) {
            score += 15;
        } else if (sellTaxBps > 100) {
            score += 5;
        }

        if (flags.hasBlacklist) score += 10;
        if (flags.hasPause) score += 5;
        if (flags.hasOwner) score += 3;
        if (flags.hasMaxTx) score += 3;

        if (flags.isProxy && flags.hasOwner) score += 15;
        else if (flags.isProxy) score += 8;

        if (flags.hasMint && flags.hasOwner) score += 10;
        else if (flags.hasMint) score += 5;

        if (flags.hasBurn) score += 3;

        if (flags.hasAccessControl) score += 5;

        if (score > 100) score = 100;
        return uint8(score);
    }

    function _uint16ToString(uint16 val) internal pure returns (string memory) {
        if (val == 0) return "0";
        uint16 temp = val;
        uint8 digits;
        while (temp != 0) {
            digits++;
            temp /= 10;
        }
        bytes memory buffer = new bytes(digits);
        while (val != 0) {
            digits -= 1;
            buffer[digits] = bytes1(uint8(48 + val % 10));
            val /= 10;
        }
        return string(buffer);
    }
}
