// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.19;

interface IERC20 {
    function balanceOf(address) external view returns (uint256);
    function transfer(address to, uint256 amount) external returns (bool);
    function approve(address spender, uint256 amount) external returns (bool);
    function allowance(address owner, address spender) external view returns (uint256);
    function totalSupply() external view returns (uint256);
    function decimals() external view returns (uint8);
}

interface IBalancerVault {
    function flashLoan(
        address recipient,
        address[] memory tokens,
        uint256[] memory amounts,
        bytes memory userData
    ) external;
}

interface IUniswapV2Pair {
    function swap(uint amount0Out, uint amount1Out, address to, bytes calldata data) external;
    function getReserves() external view returns (uint112, uint112, uint32);
    function token0() external view returns (address);
    function token1() external view returns (address);
}

interface IUniswapV3Pool {
    function flash(
        address recipient,
        uint256 amount0,
        uint256 amount1,
        bytes calldata data
    ) external;
    function token0() external view returns (address);
    function token1() external view returns (address);
    function fee() external view returns (uint24);
}

interface IUniswapV2Router {
    function swapExactTokensForTokens(
        uint amountIn, uint amountOutMin, address[] calldata path,
        address to, uint deadline
    ) external returns (uint[] memory amounts);

    function getAmountsOut(uint amountIn, address[] calldata path)
        external view returns (uint[] memory amounts);

    function factory() external pure returns (address);
}

interface IUniswapV3Router {
    struct ExactInputSingleParams {
        address tokenIn; address tokenOut; uint24 fee;
        address recipient; uint256 deadline; uint256 amountIn;
        uint256 amountOutMinimum; uint160 sqrtPriceLimitX96;
    }
    function exactInputSingle(ExactInputSingleParams calldata params)
        external payable returns (uint256 amountOut);
}

interface IUniswapV2Factory {
    function getPair(address tokenA, address tokenB) external view returns (address);
}

interface IUniswapV3Factory {
    function getPool(address tokenA, address tokenB, uint24 fee) external view returns (address);
}

interface IQuoterV2 {
    struct QuoteExactInputSingleParams {
        address tokenIn;
        address tokenOut;
        uint256 amountIn;
        uint24 fee;
        uint160 sqrtPriceLimitX96;
    }
    function quoteExactInputSingle(QuoteExactInputSingleParams memory params)
        external returns (
            uint256 amountOut,
            uint160 sqrtPriceX96After,
            uint32 initializedTicksCrossed,
            uint256 gasEstimate
        );
}

interface ISolidlyRouter {
    struct Route {
        address from;
        address to;
        bool stable;
    }
    function swapExactTokensForTokens(
        uint amountIn, uint amountOutMin, Route[] calldata routes,
        address to, uint deadline
    ) external returns (uint[] memory amounts);

    function getAmountsOut(uint amountIn, Route[] calldata routes)
        external view returns (uint[] memory amounts);
}

interface IHoneypotScanner {
    function isSafeToTrade(address token) external view returns (bool, uint8, string memory);
}

abstract contract ReentrancyGuard {
    uint256 private constant _NOT_ENTERED = 1;
    uint256 private constant _ENTERED = 2;
    uint256 private _status;

    constructor() {
        _status = _NOT_ENTERED;
    }

    modifier nonReentrant() {
        require(_status != _ENTERED, "ReentrancyGuard: reentrant call");
        _status = _ENTERED;
        _;
        _status = _NOT_ENTERED;
    }
}

library SafeERC20 {
    function safeTransfer(IERC20 token, address to, uint256 value) internal {
        _callOptionalReturn(token, abi.encodeWithSelector(token.transfer.selector, to, value));
    }

    function safeApprove(IERC20 token, address spender, uint256 value) internal {
        if (value != 0) {
            uint256 currentAllowance = token.allowance(address(this), spender);
            if (currentAllowance != 0) {
                _callOptionalReturn(token, abi.encodeWithSelector(token.approve.selector, spender, 0));
            }
        }
        _callOptionalReturn(token, abi.encodeWithSelector(token.approve.selector, spender, value));
    }

    function _callOptionalReturn(IERC20 token, bytes memory data) private {
        (bool success, bytes memory returndata) = address(token).call(data);
        require(success, "SafeERC20: low-level call failed");
        if (returndata.length > 0) {
            require(abi.decode(returndata, (bool)), "SafeERC20: ERC20 operation did not succeed");
        }
    }
}

contract SafeFlashArbitrage is ReentrancyGuard {
    using SafeERC20 for IERC20;

    address public owner;
    address public pendingOwner;
    address public brain;

    address public balancerVault;

    mapping(address => bool) public approvedV2Factories;
    address public uniswapV3Factory;

    address public quoterV2;

    address public honeypotScanner;

    mapping(address => bool) public approvedRouters;
    mapping(address => bool) public approvedTokens;
    mapping(address => bool) public blacklistedTokens;

    uint256 public totalTrades;
    uint256 public totalProfit;
    uint256 public totalReverts;
    uint256 public totalGasSaved;

    uint256 public maxSlippageBps = 300;
    uint256 public maxTradeToLiquidityBps = 500;

    uint256 public maxGasPrice;

    enum DexType { UniswapV2, UniswapV3, Solidly }

    enum FlashSource {
        None,
        Balancer,
        UniswapV2Flash,
        UniswapV3Flash
    }

    struct SwapStep {
        address router;
        DexType dexType;
        address tokenIn;
        address tokenOut;
        address pair;
        uint24 fee;
        uint256 amountOutMin;
    }

    struct ArbitrageRoute {
        FlashSource flashSource;
        address flashToken;
        uint256 flashAmount;
        address flashPool;
        SwapStep[] steps;
        uint256 minProfit;
        uint256 deadline;
    }

    enum ExecutionPhase { Idle, InFlashLoan }
    ExecutionPhase private _executionPhase;
    uint256 private _flashProfit;

    event TradeExecuted(
        uint256 indexed id,
        FlashSource source,
        uint256 flashAmount,
        uint256 profit,
        uint8 hops,
        uint256 gasUsed
    );
    event TradeReverted(uint256 indexed id, string reason);
    event HoneypotBlocked(address indexed token);

    event OwnershipTransferStarted(address indexed previousOwner, address indexed newOwner);
    event OwnershipTransferred(address indexed previousOwner, address indexed newOwner);
    event BrainUpdated(address indexed oldBrain, address indexed newBrain);
    event BalancerVaultUpdated(address indexed oldVault, address indexed newVault);
    event HoneypotScannerUpdated(address indexed oldScanner, address indexed newScanner);
    event RouterApprovalChanged(address indexed router, bool approved);
    event TokenApprovalChanged(address indexed token, bool approved);
    event TokenBlacklisted(address indexed token, bool blacklisted);
    event MaxSlippageUpdated(uint256 oldBps, uint256 newBps);
    event MaxGasPriceUpdated(uint256 oldPrice, uint256 newPrice);
    event V2FactoryApprovalChanged(address indexed factory, bool approved);
    event V3FactoryUpdated(address indexed oldFactory, address indexed newFactory);
    event QuoterV2Updated(address indexed oldQuoter, address indexed newQuoter);

    modifier onlyOwner() { require(msg.sender == owner, "Not owner"); _; }
    modifier onlyAuthorized() {
        require(msg.sender == owner || msg.sender == brain, "Not authorized");
        _;
    }

    constructor(address _balancerVault) {
        owner = msg.sender;
        brain = msg.sender;
        balancerVault = _balancerVault;
        _executionPhase = ExecutionPhase.Idle;
    }

    function preflight(ArbitrageRoute calldata route)
        public view returns (bool safe, string memory reason)
    {
        if (block.timestamp > route.deadline) return (false, "Expired");

        if (maxGasPrice > 0 && tx.gasprice > maxGasPrice) return (false, "Gas too high");

        for (uint i = 0; i < route.steps.length; i++) {
            if (!approvedRouters[route.steps[i].router]) return (false, "Router not approved");
            if (!approvedTokens[route.steps[i].tokenIn]) return (false, "TokenIn not approved");
            if (!approvedTokens[route.steps[i].tokenOut]) return (false, "TokenOut not approved");
            if (blacklistedTokens[route.steps[i].tokenIn]) return (false, "TokenIn blacklisted");
            if (blacklistedTokens[route.steps[i].tokenOut]) return (false, "TokenOut blacklisted");

            if (honeypotScanner != address(0)) {
                address tokenOut = route.steps[i].tokenOut;
                if (i < route.steps.length - 1) {
                    (bool tokenSafe,,) = IHoneypotScanner(honeypotScanner).isSafeToTrade(tokenOut);
                    if (!tokenSafe) return (false, "Token failed honeypot scan");
                }
            }
        }

        if (route.steps[0].tokenIn != route.steps[route.steps.length - 1].tokenOut) {
            return (false, "Route not circular");
        }

        return (true, "OK");
    }

    function execute(ArbitrageRoute calldata route)
        external onlyAuthorized nonReentrant returns (uint256 profit)
    {
        uint256 gasStart = gasleft();
        totalTrades++;

        (bool safe, string memory reason) = preflight(route);
        if (!safe) {
            totalReverts++;
            emit TradeReverted(totalTrades, reason);
            revert(reason);
        }

        if (route.flashSource == FlashSource.None) {
            profit = _executeWithOwnFunds(route);
        } else if (route.flashSource == FlashSource.Balancer) {
            _executionPhase = ExecutionPhase.InFlashLoan;
            _flashProfit = 0;
            _executeBalancerFlash(route);
            profit = _flashProfit;
            _executionPhase = ExecutionPhase.Idle;
            _flashProfit = 0;
        } else if (route.flashSource == FlashSource.UniswapV2Flash) {
            _executionPhase = ExecutionPhase.InFlashLoan;
            _flashProfit = 0;
            _executeUniV2Flash(route);
            profit = _flashProfit;
            _executionPhase = ExecutionPhase.Idle;
            _flashProfit = 0;
        } else if (route.flashSource == FlashSource.UniswapV3Flash) {
            _executionPhase = ExecutionPhase.InFlashLoan;
            _flashProfit = 0;
            _executeUniV3Flash(route);
            profit = _flashProfit;
            _executionPhase = ExecutionPhase.Idle;
            _flashProfit = 0;
        }

        require(profit >= route.minProfit, "Profit below minimum");

        totalProfit += profit;

        totalGasSaved += (route.flashAmount * 5) / 10000;

        uint256 gasUsed = gasStart - gasleft();
        emit TradeExecuted(
            totalTrades, route.flashSource, route.flashAmount,
            profit, uint8(route.steps.length), gasUsed
        );

        return profit;
    }

    function _executeBalancerFlash(ArbitrageRoute calldata route) private {
        require(balancerVault != address(0), "Balancer not available on this chain");

        address[] memory tokens = new address[](1);
        tokens[0] = route.flashToken;
        uint256[] memory amounts = new uint256[](1);
        amounts[0] = route.flashAmount;

        bytes memory params = abi.encode(route.steps, route.minProfit);

        IBalancerVault(balancerVault).flashLoan(
            address(this), tokens, amounts, params
        );
    }

    function receiveFlashLoan(
        address[] memory tokens,
        uint256[] memory amounts,
        uint256[] memory feeAmounts,
        bytes memory userData
    ) external {
        require(msg.sender == balancerVault, "Not Balancer");
        require(_executionPhase == ExecutionPhase.InFlashLoan, "Not in flash loan");

        (SwapStep[] memory steps, uint256 minProfit) = abi.decode(
            userData, (SwapStep[], uint256)
        );

        uint256 finalAmount = _executeSwapsSafe(steps, amounts[0]);

        uint256 amountOwed = amounts[0] + feeAmounts[0];
        require(finalAmount > amountOwed + minProfit, "Not profitable");

        _flashProfit = finalAmount - amountOwed;

        IERC20(tokens[0]).safeTransfer(balancerVault, amountOwed);
    }

    function _executeUniV2Flash(ArbitrageRoute calldata route) private {
        IUniswapV2Pair pair = IUniswapV2Pair(route.flashPool);

        address token0 = pair.token0();

        uint256 amount0Out;
        uint256 amount1Out;

        if (route.flashToken == token0) {
            amount0Out = route.flashAmount;
            amount1Out = 0;
        } else {
            amount0Out = 0;
            amount1Out = route.flashAmount;
        }

        bytes memory data = abi.encode(
            route.steps,
            route.minProfit,
            route.flashToken,
            route.flashAmount
        );

        pair.swap(amount0Out, amount1Out, address(this), data);
    }

    function uniswapV2Call(
        address sender,
        uint256  ,
        uint256  ,
        bytes calldata data
    ) external {
        _handleV2Callback(sender, data);
    }

    function camelotCall(
        address sender,
        uint256  ,
        uint256  ,
        bytes calldata data
    ) external {
        _handleV2Callback(sender, data);
    }

    function pancakeCall(
        address sender,
        uint256  ,
        uint256  ,
        bytes calldata data
    ) external {
        _handleV2Callback(sender, data);
    }

    function joeCall(
        address sender,
        uint256  ,
        uint256  ,
        bytes calldata data
    ) external {
        _handleV2Callback(sender, data);
    }

    function _handleV2Callback(address sender, bytes calldata data) private {
        require(sender == address(this), "Not self");
        require(_executionPhase == ExecutionPhase.InFlashLoan, "Not in flash loan");

        (
            SwapStep[] memory steps,
            uint256 minProfit,
            address flashToken,
            uint256 flashAmount
        ) = abi.decode(data, (SwapStep[], uint256, address, uint256));

        _verifyV2Pair(msg.sender, flashToken, steps);

        uint256 finalAmount = _executeSwapsSafe(steps, flashAmount);

        uint256 amountOwed = (flashAmount * 1000 / 997) + 1;
        require(finalAmount > amountOwed + minProfit, "Not profitable after V2 fee");

        _flashProfit = finalAmount - amountOwed;

        IERC20(flashToken).safeTransfer(msg.sender, amountOwed);
    }

    function _verifyV2Pair(address pairAddress, address flashToken, SwapStep[] memory steps) private view {
        address token0 = IUniswapV2Pair(pairAddress).token0();
        address token1 = IUniswapV2Pair(pairAddress).token1();

        bool verified = false;

        if (steps.length > 0) {
            try IUniswapV2Router(steps[0].router).factory() returns (address routerFactory) {
                if (approvedV2Factories[routerFactory]) {
                    address expectedPair = IUniswapV2Factory(routerFactory).getPair(token0, token1);
                    if (expectedPair == pairAddress) {
                        verified = true;
                    }
                }
            } catch {}
        }

        require(verified, "Unverified V2 pair");
    }

    function _executeUniV3Flash(ArbitrageRoute calldata route) private {
        IUniswapV3Pool pool = IUniswapV3Pool(route.flashPool);

        address token0 = pool.token0();

        uint256 amount0;
        uint256 amount1;

        if (route.flashToken == token0) {
            amount0 = route.flashAmount;
            amount1 = 0;
        } else {
            amount0 = 0;
            amount1 = route.flashAmount;
        }

        bytes memory data = abi.encode(route.steps, route.minProfit, route.flashToken);

        pool.flash(address(this), amount0, amount1, data);
    }

    function uniswapV3FlashCallback(
        uint256 fee0,
        uint256 fee1,
        bytes calldata data
    ) external {
        require(_executionPhase == ExecutionPhase.InFlashLoan, "Not in flash loan");

        (SwapStep[] memory steps, uint256 minProfit, address flashToken) =
            abi.decode(data, (SwapStep[], uint256, address));

        _verifyV3Pool(msg.sender);

        uint256 flashAmount = IERC20(flashToken).balanceOf(address(this));
        uint256 fee = fee0 > 0 ? fee0 : fee1;

        uint256 finalAmount = _executeSwapsSafe(steps, flashAmount);

        uint256 amountOwed = flashAmount + fee;
        require(finalAmount > amountOwed + minProfit, "Not profitable after V3 fee");

        _flashProfit = finalAmount - amountOwed;

        IERC20(flashToken).safeTransfer(msg.sender, amountOwed);
    }

    function _verifyV3Pool(address poolAddress) private view {
        require(uniswapV3Factory != address(0), "V3 factory not set");

        address token0 = IUniswapV3Pool(poolAddress).token0();
        address token1 = IUniswapV3Pool(poolAddress).token1();
        uint24 poolFee = IUniswapV3Pool(poolAddress).fee();

        address expectedPool = IUniswapV3Factory(uniswapV3Factory).getPool(token0, token1, poolFee);
        require(expectedPool == poolAddress, "Unverified V3 pool");
    }

    function _executeWithOwnFunds(ArbitrageRoute calldata route) private returns (uint256) {
        uint256 balanceBefore = IERC20(route.flashToken).balanceOf(address(this));

        require(balanceBefore >= route.flashAmount, "Insufficient own funds");

        _executeSwapsSafe(route.steps, route.flashAmount);

        uint256 balanceAfter = IERC20(route.flashToken).balanceOf(address(this));
        require(balanceAfter > balanceBefore, "No profit");

        return balanceAfter - balanceBefore;
    }

    function _executeSwapsSafe(SwapStep[] memory steps, uint256 startAmount)
        private returns (uint256)
    {
        uint256 currentAmount = startAmount;

        for (uint i = 0; i < steps.length; i++) {
            uint256 balanceBefore = IERC20(steps[i].tokenOut).balanceOf(address(this));

            uint256 reportedAmount = _executeSingleSwap(steps[i], currentAmount);

            uint256 balanceAfter = IERC20(steps[i].tokenOut).balanceOf(address(this));
            uint256 actualReceived = balanceAfter - balanceBefore;

            if (actualReceived < reportedAmount * 90 / 100) {
                totalReverts++;
                emit HoneypotBlocked(steps[i].tokenOut);
                revert("Hidden tax detected");
            }

            if (actualReceived == 0) {
                totalReverts++;
                revert("Swap returned 0");
            }

            if (steps[i].amountOutMin > 0) {
                require(actualReceived >= steps[i].amountOutMin, "Slippage exceeded");
            }

            currentAmount = actualReceived;
        }

        return currentAmount;
    }

    function _executeSingleSwap(SwapStep memory step, uint256 amountIn)
        private returns (uint256 amountOut)
    {
        _safeApproveExact(step.tokenIn, step.router, amountIn);

        if (step.dexType == DexType.UniswapV2) {
            address[] memory path = new address[](2);
            path[0] = step.tokenIn;
            path[1] = step.tokenOut;

            uint[] memory amounts = IUniswapV2Router(step.router)
                .swapExactTokensForTokens(
                    amountIn, step.amountOutMin, path,
                    address(this), block.timestamp
                );
            amountOut = amounts[amounts.length - 1];
        } else if (step.dexType == DexType.UniswapV3) {
            amountOut = IUniswapV3Router(step.router).exactInputSingle(
                IUniswapV3Router.ExactInputSingleParams({
                    tokenIn: step.tokenIn,
                    tokenOut: step.tokenOut,
                    fee: step.fee,
                    recipient: address(this),
                    deadline: block.timestamp,
                    amountIn: amountIn,
                    amountOutMinimum: step.amountOutMin,
                    sqrtPriceLimitX96: 0
                })
            );
        } else if (step.dexType == DexType.Solidly) {
            ISolidlyRouter.Route[] memory routes = new ISolidlyRouter.Route[](1);
            routes[0] = ISolidlyRouter.Route({
                from: step.tokenIn,
                to: step.tokenOut,
                stable: step.fee == 1
            });

            uint[] memory amounts = ISolidlyRouter(step.router)
                .swapExactTokensForTokens(
                    amountIn, step.amountOutMin, routes,
                    address(this), block.timestamp
                );
            amountOut = amounts[amounts.length - 1];
        }
    }

    function simulate(ArbitrageRoute calldata route)
        external returns (
            bool wouldSucceed,
            uint256 expectedProfit,
            FlashSource bestSource,
            string memory info
        )
    {
        (bool safe, string memory reason) = preflight(route);
        if (!safe) return (false, 0, FlashSource.None, reason);

        uint256 currentAmount = route.flashAmount;
        for (uint i = 0; i < route.steps.length; i++) {
            if (route.steps[i].dexType == DexType.UniswapV2) {
                address[] memory path = new address[](2);
                path[0] = route.steps[i].tokenIn;
                path[1] = route.steps[i].tokenOut;

                try IUniswapV2Router(route.steps[i].router)
                    .getAmountsOut(currentAmount, path)
                    returns (uint256[] memory amounts)
                {
                    currentAmount = amounts[1];
                } catch {
                    return (false, 0, FlashSource.None, "V2 quote failed");
                }
            } else if (route.steps[i].dexType == DexType.UniswapV3) {
                if (quoterV2 != address(0)) {
                    try IQuoterV2(quoterV2).quoteExactInputSingle(
                        IQuoterV2.QuoteExactInputSingleParams({
                            tokenIn: route.steps[i].tokenIn,
                            tokenOut: route.steps[i].tokenOut,
                            amountIn: currentAmount,
                            fee: route.steps[i].fee,
                            sqrtPriceLimitX96: 0
                        })
                    ) returns (uint256 amountOut, uint160, uint32, uint256) {
                        currentAmount = amountOut;
                    } catch {
                        return (false, 0, FlashSource.None, "V3 quote failed");
                    }
                } else {
                    return (false, 0, FlashSource.None, "V3 quoter not set");
                }
            } else if (route.steps[i].dexType == DexType.Solidly) {
                ISolidlyRouter.Route[] memory routes = new ISolidlyRouter.Route[](1);
                routes[0] = ISolidlyRouter.Route({
                    from: route.steps[i].tokenIn,
                    to: route.steps[i].tokenOut,
                    stable: route.steps[i].fee == 1
                });

                try ISolidlyRouter(route.steps[i].router)
                    .getAmountsOut(currentAmount, routes)
                    returns (uint256[] memory amounts)
                {
                    currentAmount = amounts[amounts.length - 1];
                } catch {
                    return (false, 0, FlashSource.None, "Solidly quote failed");
                }
            }
            if (currentAmount == 0) return (false, 0, FlashSource.None, "Zero output");
        }

        if (currentAmount <= route.flashAmount) {
            return (false, 0, FlashSource.None, "Not profitable");
        }

        expectedProfit = currentAmount - route.flashAmount;

        bestSource = _bestFreeSourceInternal(route.flashToken, route.flashAmount);

        string memory sourceInfo;
        if (bestSource == FlashSource.Balancer) {
            sourceInfo = "OK - Balancer 0% fee";
        } else if (bestSource == FlashSource.None) {
            sourceInfo = "OK - Own funds";
        } else if (bestSource == FlashSource.UniswapV2Flash) {
            uint256 v2Fee = (route.flashAmount * 3) / 1000;
            if (expectedProfit <= v2Fee) {
                return (false, expectedProfit, bestSource, "Not profitable after V2 fee");
            }
            expectedProfit -= v2Fee;
            sourceInfo = "OK - UniV2 Flash (0.3% fee deducted)";
        } else {
            sourceInfo = "OK - UniV3 Flash";
        }

        if (expectedProfit < route.minProfit) {
            return (false, expectedProfit, bestSource, "Below min profit");
        }

        return (true, expectedProfit, bestSource, sourceInfo);
    }

    function bestFreeSource(address token, uint256 amount)
        external view returns (FlashSource source, string memory reason)
    {
        if (balancerVault != address(0)) {
            try IERC20(token).balanceOf(balancerVault) returns (uint256 balancerBalance) {
                if (balancerBalance >= amount) {
                    return (FlashSource.Balancer, "Balancer: 0% fee, sufficient liquidity");
                }
            } catch {
            }
        }

        uint256 ownBalance = IERC20(token).balanceOf(address(this));
        if (ownBalance >= amount) {
            return (FlashSource.None, "Own funds: 0% fee");
        }

        return (FlashSource.UniswapV2Flash, "UniV2 Flash: 0.3% built-in fee");
    }

    function _bestFreeSourceInternal(address token, uint256 amount)
        private view returns (FlashSource)
    {
        if (balancerVault != address(0)) {
            try IERC20(token).balanceOf(balancerVault) returns (uint256 balancerBalance) {
                if (balancerBalance >= amount) {
                    return FlashSource.Balancer;
                }
            } catch {}
        }

        uint256 ownBalance = IERC20(token).balanceOf(address(this));
        if (ownBalance >= amount) {
            return FlashSource.None;
        }

        return FlashSource.UniswapV2Flash;
    }

    function blacklistToken(address token) external onlyAuthorized {
        blacklistedTokens[token] = true;
        emit TokenBlacklisted(token, true);
    }

    function blacklistTokensBatch(address[] calldata tokens) external onlyAuthorized {
        for (uint i = 0; i < tokens.length; i++) {
            blacklistedTokens[tokens[i]] = true;
            emit TokenBlacklisted(tokens[i], true);
        }
    }

    function unblacklistToken(address token) external onlyOwner {
        blacklistedTokens[token] = false;
        emit TokenBlacklisted(token, false);
    }

    function transferOwnership(address newOwner) external onlyOwner {
        require(newOwner != address(0), "Zero address");
        pendingOwner = newOwner;
        emit OwnershipTransferStarted(owner, newOwner);
    }

    function acceptOwnership() external {
        require(msg.sender == pendingOwner, "Not pending owner");
        address oldOwner = owner;
        owner = pendingOwner;
        pendingOwner = address(0);
        emit OwnershipTransferred(oldOwner, owner);
    }

    function setBrain(address _brain) external onlyOwner {
        emit BrainUpdated(brain, _brain);
        brain = _brain;
    }

    function setBalancerVault(address _v) external onlyOwner {
        emit BalancerVaultUpdated(balancerVault, _v);
        balancerVault = _v;
    }

    function setHoneypotScanner(address _s) external onlyOwner {
        emit HoneypotScannerUpdated(honeypotScanner, _s);
        honeypotScanner = _s;
    }

    function approveRouter(address r, bool v) external onlyOwner {
        approvedRouters[r] = v;
        emit RouterApprovalChanged(r, v);
    }

    function approveToken(address t, bool v) external onlyOwner {
        approvedTokens[t] = v;
        emit TokenApprovalChanged(t, v);
    }

    function setMaxSlippage(uint256 bps) external onlyOwner {
        require(bps <= 10000, "Invalid bps");
        emit MaxSlippageUpdated(maxSlippageBps, bps);
        maxSlippageBps = bps;
    }

    function setMaxGasPrice(uint256 g) external onlyOwner {
        emit MaxGasPriceUpdated(maxGasPrice, g);
        maxGasPrice = g;
    }

    function setV2Factory(address factory, bool approved) external onlyOwner {
        approvedV2Factories[factory] = approved;
        emit V2FactoryApprovalChanged(factory, approved);
    }

    function setV3Factory(address factory) external onlyOwner {
        emit V3FactoryUpdated(uniswapV3Factory, factory);
        uniswapV3Factory = factory;
    }

    function setQuoterV2(address _quoter) external onlyOwner {
        emit QuoterV2Updated(quoterV2, _quoter);
        quoterV2 = _quoter;
    }

    function withdraw(address token, uint256 amount) external onlyOwner {
        IERC20(token).safeTransfer(owner, amount);
    }

    function withdrawETH() external onlyOwner {
        uint256 balance = address(this).balance;
        require(balance > 0, "No ETH balance");
        (bool sent, ) = payable(owner).call{value: balance}("");
        require(sent, "ETH transfer failed");
    }

    function emergencyWithdraw(address[] calldata tokens) external onlyOwner {
        for (uint i = 0; i < tokens.length; i++) {
            uint256 bal = IERC20(tokens[i]).balanceOf(address(this));
            if (bal > 0) IERC20(tokens[i]).safeTransfer(owner, bal);
        }
        if (address(this).balance > 0) {
            (bool sent, ) = payable(owner).call{value: address(this).balance}("");
            require(sent, "ETH transfer failed");
        }
    }

    function getStats() external view returns (
        uint256 trades, uint256 profit, uint256 reverts, uint256 savedFees
    ) {
        return (totalTrades, totalProfit, totalReverts, totalGasSaved);
    }

    function _safeApproveExact(address token, address spender, uint256 amount) private {
        IERC20(token).safeApprove(spender, amount);
    }

    struct CommitData {
        uint256 blockNumber;
        address committer;
    }

    mapping(bytes32 => CommitData) public commits;

    uint256 public constant COMMIT_MIN_DELAY_BLOCKS = 1;
    uint256 public constant COMMIT_MAX_AGE_BLOCKS = 30;

    event RouteCommitted(bytes32 indexed routeHash, address indexed committer, uint256 blockNumber);
    event CommitExecuted(bytes32 indexed routeHash, uint256 profit);
    event CommitExpired(bytes32 indexed routeHash);

    function commitRoute(bytes32 routeHash) external onlyAuthorized {
        require(commits[routeHash].blockNumber == 0, "Commit already exists");

        commits[routeHash] = CommitData({
            blockNumber: block.number,
            committer: msg.sender
        });

        emit RouteCommitted(routeHash, msg.sender, block.number);
    }

    function executeCommitted(
        ArbitrageRoute calldata route,
        bytes32 salt
    ) external onlyAuthorized nonReentrant returns (uint256 profit) {
        bytes32 routeHash = keccak256(abi.encode(route, salt));

        CommitData memory commitData = commits[routeHash];

        require(commitData.blockNumber != 0, "No commit found");

        require(commitData.committer == msg.sender, "Not commit owner");

        require(
            block.number > commitData.blockNumber + COMMIT_MIN_DELAY_BLOCKS,
            "Commit too fresh (wait 1+ blocks)"
        );

        require(
            block.number <= commitData.blockNumber + COMMIT_MAX_AGE_BLOCKS,
            "Commit expired"
        );

        delete commits[routeHash];

        profit = _executeRoute(route);

        emit CommitExecuted(routeHash, profit);

        return profit;
    }

    function _executeRoute(ArbitrageRoute calldata route) private returns (uint256 profit) {
        uint256 gasStart = gasleft();
        totalTrades++;

        (bool safe, string memory reason) = preflight(route);
        if (!safe) {
            totalReverts++;
            emit TradeReverted(totalTrades, reason);
            revert(reason);
        }

        if (route.flashSource == FlashSource.None) {
            profit = _executeWithOwnFunds(route);
        } else if (route.flashSource == FlashSource.Balancer) {
            _executionPhase = ExecutionPhase.InFlashLoan;
            _flashProfit = 0;
            _executeBalancerFlash(route);
            profit = _flashProfit;
            _executionPhase = ExecutionPhase.Idle;
            _flashProfit = 0;
        } else if (route.flashSource == FlashSource.UniswapV2Flash) {
            _executionPhase = ExecutionPhase.InFlashLoan;
            _flashProfit = 0;
            _executeUniV2Flash(route);
            profit = _flashProfit;
            _executionPhase = ExecutionPhase.Idle;
            _flashProfit = 0;
        } else if (route.flashSource == FlashSource.UniswapV3Flash) {
            _executionPhase = ExecutionPhase.InFlashLoan;
            _flashProfit = 0;
            _executeUniV3Flash(route);
            profit = _flashProfit;
            _executionPhase = ExecutionPhase.Idle;
            _flashProfit = 0;
        }

        require(profit >= route.minProfit, "Profit below minimum");

        totalProfit += profit;
        totalGasSaved += (route.flashAmount * 5) / 10000;

        uint256 gasUsed = gasStart - gasleft();
        emit TradeExecuted(
            totalTrades, route.flashSource, route.flashAmount,
            profit, uint8(route.steps.length), gasUsed
        );
    }

    function clearExpiredCommits(bytes32[] calldata hashes) external {
        for (uint i = 0; i < hashes.length; i++) {
            bytes32 h = hashes[i];
            if (commits[h].blockNumber != 0 &&
                block.number > commits[h].blockNumber + COMMIT_MAX_AGE_BLOCKS)
            {
                emit CommitExpired(h);
                delete commits[h];
            }
        }
    }

    receive() external payable {}
}
