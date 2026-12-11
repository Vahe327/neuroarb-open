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

interface ILBRouter {
    enum Version { V1, V2, V2_1, V2_2 }

    struct Path {
        uint256[] pairBinSteps;
        Version[] versions;
        IERC20[] tokenPath;
    }

    function swapExactTokensForTokens(
        uint256 amountIn,
        uint256 amountOutMin,
        Path memory path,
        address to,
        uint256 deadline
    ) external returns (uint256 amountOut);
}

contract HoneypotChecker {
    enum PoolType { V2, V3, LB }

    struct TokenCheckRequest {
        address token;
        address baseToken;
        address router;
        PoolType poolType;
        uint24 fee;
        uint256 testAmount;
    }

    struct TokenCheckResult {
        bool isHoneypot;
        bool canBuy;
        bool canSell;
        uint16 buyTaxBps;
        uint16 sellTaxBps;
        uint8 riskScore;
        string reason;
    }

    uint16 constant HONEYPOT_TAX_THRESHOLD = 1000;

    uint16 constant WARNING_TAX_THRESHOLD = 500;

    bytes4 constant SEL_OWNER = 0x8da5cb5b;
    bytes4 constant SEL_PAUSE = 0x8456cb59;
    bytes4 constant SEL_UNPAUSE = 0x3f4ba83a;
    bytes4 constant SEL_BLACKLIST_1 = 0x44337ea1;
    bytes4 constant SEL_BLACKLIST_2 = 0xfe575a87;
    bytes4 constant SEL_BLACKLIST_3 = 0x49bd5a5e;
    bytes4 constant SEL_MAX_TX_1 = 0x8c0b5e22;
    bytes4 constant SEL_MAX_TX_2 = 0x27c8f835;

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
                    reason: reason
                });
            } catch (bytes memory) {
                results[i] = TokenCheckResult({
                    isHoneypot: true,
                    canBuy: false,
                    canSell: false,
                    buyTaxBps: 0,
                    sellTaxBps: 0,
                    riskScore: 100,
                    reason: "Unknown revert"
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
                reason: erc20Reason
            });
        }

        (bool hasOwner, bool hasPause, bool hasBlacklist) = _checkBytecodeFlags(req.token);

        uint256 baseBalanceBefore = IERC20(req.baseToken).balanceOf(address(this));
        require(baseBalanceBefore >= req.testAmount, "Insufficient base token balance (stateOverride needed)");

        (bool canBuy, uint256 tokensBought, uint16 buyTax, string memory buyReason) = _simulateBuy(req);

        if (!canBuy) {
            uint8 earlyRiskScore = _calculateRiskScore(false, false, 10000, 0, hasOwner, hasPause, hasBlacklist);
            return TokenCheckResult({
                isHoneypot: true,
                canBuy: false,
                canSell: false,
                buyTaxBps: 10000,
                sellTaxBps: 0,
                riskScore: earlyRiskScore,
                reason: buyReason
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
        } else if (hasBlacklist) {
            reason = "Has blacklist function";
        } else {
            reason = "";
        }

        uint8 riskScore = _calculateRiskScore(canBuy, canSell, buyTax, sellTax, hasOwner, hasPause, hasBlacklist);

        return TokenCheckResult({
            isHoneypot: isHoneypot,
            canBuy: canBuy,
            canSell: canSell,
            buyTaxBps: buyTax,
            sellTaxBps: sellTax,
            riskScore: riskScore,
            reason: reason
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

    function _checkBytecodeFlags(address token)
        internal view
        returns (bool hasOwner, bool hasPause, bool hasBlacklist)
    {
        bytes memory code;
        assembly {
            let size := extcodesize(token)
            code := mload(0x40)
            mstore(0x40, add(code, add(size, 0x20)))
            mstore(code, size)
            extcodecopy(token, add(code, 0x20), 0, size)
        }

        hasOwner = _containsSelector(code, SEL_OWNER);
        hasPause = _containsSelector(code, SEL_PAUSE) || _containsSelector(code, SEL_UNPAUSE);
        hasBlacklist = _containsSelector(code, SEL_BLACKLIST_1)
            || _containsSelector(code, SEL_BLACKLIST_2)
            || _containsSelector(code, SEL_BLACKLIST_3);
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
        } else if (req.poolType == PoolType.LB) {
            return _buyLB(req, tokenBalanceBefore);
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

    function _buyLB(TokenCheckRequest calldata req, uint256 tokenBalanceBefore)
        internal
        returns (bool canBuy, uint256 tokensBought, uint16 buyTaxBps, string memory reason)
    {
        uint256[] memory pairBinSteps = new uint256[](1);
        pairBinSteps[0] = uint256(req.fee);

        ILBRouter.Version[] memory versions = new ILBRouter.Version[](1);
        versions[0] = ILBRouter.Version.V2_2;

        IERC20[] memory tokenPath = new IERC20[](2);
        tokenPath[0] = IERC20(req.baseToken);
        tokenPath[1] = IERC20(req.token);

        ILBRouter.Path memory lbPath = ILBRouter.Path({
            pairBinSteps: pairBinSteps,
            versions: versions,
            tokenPath: tokenPath
        });

        try ILBRouter(req.router).swapExactTokensForTokens(
            req.testAmount, 0, lbPath, address(this), block.timestamp
        ) returns (uint256 amountOut) {
            uint256 tokenBalanceAfter = IERC20(req.token).balanceOf(address(this));
            tokensBought = tokenBalanceAfter - tokenBalanceBefore;

            if (tokensBought == 0) {
                return (false, 0, 10000, "LB: received 0 tokens");
            }

            if (amountOut > 0 && tokensBought < amountOut) {
                buyTaxBps = uint16((amountOut - tokensBought) * 10000 / amountOut);
            } else {
                buyTaxBps = 0;
            }

            return (true, tokensBought, buyTaxBps, "");
        } catch Error(string memory err) {
            return (false, 0, 0, string(abi.encodePacked("LB: buy failed: ", err)));
        } catch {
            return (false, 0, 0, "LB: buy swap reverted");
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
        } else if (req.poolType == PoolType.LB) {
            return _sellLB(req, amountToSell, baseBalanceBefore);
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

    function _sellLB(TokenCheckRequest calldata req, uint256 amountToSell, uint256 baseBalanceBefore)
        internal
        returns (bool canSell, uint16 sellTaxBps, string memory reason)
    {
        uint256[] memory pairBinSteps = new uint256[](1);
        pairBinSteps[0] = uint256(req.fee);

        ILBRouter.Version[] memory versions = new ILBRouter.Version[](1);
        versions[0] = ILBRouter.Version.V2_2;

        IERC20[] memory tokenPath = new IERC20[](2);
        tokenPath[0] = IERC20(req.token);
        tokenPath[1] = IERC20(req.baseToken);

        ILBRouter.Path memory lbPath = ILBRouter.Path({
            pairBinSteps: pairBinSteps,
            versions: versions,
            tokenPath: tokenPath
        });

        try ILBRouter(req.router).swapExactTokensForTokens(
            amountToSell, 0, lbPath, address(this), block.timestamp
        ) returns (uint256 amountOut) {
            uint256 baseBalanceAfter = IERC20(req.baseToken).balanceOf(address(this));
            uint256 baseReceived = baseBalanceAfter - baseBalanceBefore;

            if (baseReceived == 0) {
                return (false, 10000, "LB: received 0 base tokens on sell");
            }

            if (amountOut > 0 && baseReceived < amountOut) {
                sellTaxBps = uint16((amountOut - baseReceived) * 10000 / amountOut);
            } else {
                sellTaxBps = 0;
            }

            return (true, sellTaxBps, "");
        } catch Error(string memory err) {
            return (false, 10000, string(abi.encodePacked("LB: sell failed: ", err)));
        } catch {
            return (false, 10000, "LB: sell swap reverted (honeypot)");
        }
    }

    function _calculateRiskScore(
        bool canBuy,
        bool canSell,
        uint16 buyTaxBps,
        uint16 sellTaxBps,
        bool hasOwner,
        bool hasPause,
        bool hasBlacklist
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

        if (hasBlacklist) score += 10;
        if (hasPause) score += 5;
        if (hasOwner) score += 3;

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
