// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.19;

interface IERC20 {
    function balanceOf(address) external view returns (uint256);
    function transfer(address to, uint256 amount) external returns (bool);
    function approve(address spender, uint256 amount) external returns (bool);
    function transferFrom(address from, address to, uint256 amount) external returns (bool);
}

interface IUniswapV2Pair {
    function getReserves() external view returns (uint112 reserve0, uint112 reserve1, uint32 blockTimestampLast);
    function swap(uint256 amount0Out, uint256 amount1Out, address to, bytes calldata data) external;
    function token0() external view returns (address);
    function token1() external view returns (address);
    function factory() external view returns (address);
}

interface IUniswapV2Factory {
    function getPair(address tokenA, address tokenB) external view returns (address);
}

interface IUniswapV3Pool {
    function slot0() external view returns (
        uint160 sqrtPriceX96, int24 tick, uint16 observationIndex,
        uint16 observationCardinality, uint16 observationCardinalityNext,
        uint8 feeProtocol, bool unlocked
    );
    function liquidity() external view returns (uint128);
    function swap(
        address recipient, bool zeroForOne, int256 amountSpecified,
        uint160 sqrtPriceLimitX96, bytes calldata data
    ) external returns (int256 amount0, int256 amount1);
    function token0() external view returns (address);
    function token1() external view returns (address);
    function fee() external view returns (uint24);
    function factory() external view returns (address);
    function flash(address recipient, uint256 amount0, uint256 amount1, bytes calldata data) external;
}

interface ISolidlyPair {
    function getReserves() external view returns (uint112 reserve0, uint112 reserve1, uint32 blockTimestampLast);
    function swap(uint256 amount0Out, uint256 amount1Out, address to, bytes calldata data) external;
    function token0() external view returns (address);
    function token1() external view returns (address);
    function stable() external view returns (bool);
    function fee() external view returns (uint256);
}

interface IDODOPool {
    function _BASE_TOKEN_() external view returns (address);
    function _QUOTE_TOKEN_() external view returns (address);
    function _BASE_RESERVE_() external view returns (uint112);
    function _QUOTE_RESERVE_() external view returns (uint112);
    function querySellBase(address trader, uint256 payBaseAmount) external view returns (uint256 receiveQuoteAmount, uint256 mtFee);
    function querySellQuote(address trader, uint256 payQuoteAmount) external view returns (uint256 receiveBaseAmount, uint256 mtFee);
    function sellBase(address to) external returns (uint256 receiveQuoteAmount);
    function sellQuote(address to) external returns (uint256 receiveBaseAmount);
    function flashLoan(uint256 baseAmount, uint256 quoteAmount, address assetTo, bytes calldata data) external;
}

interface IAaveV3Pool {
    function flashLoanSimple(
        address receiverAddress, address asset, uint256 amount,
        bytes calldata params, uint16 referralCode
    ) external;
}

interface IPancakeV3Factory {
    function getPool(address tokenA, address tokenB, uint24 fee) external view returns (address);
}

enum FlashSource {
    PCS_V3,
    PCS_V2,
    DODO_V2,
    BISWAP,
    THENA,
    AAVE_V3
}

enum ExecutionPhase {
    Idle,
    InFlashLoan
}

struct DirectSwapStep {
    address pool;
    uint8 poolType;
    bool zeroForOne;
    uint24 fee;
    uint256 amountOutMin;
}

struct DirectArbParams {
    address flashToken;
    uint256 flashAmount;
    DirectSwapStep[] steps;
    uint256 minProfit;
    uint256 deadline;
    uint8 flashSource;
    address flashPool;
}

library FullMath {
    function mulDiv(uint256 a, uint256 b, uint256 denominator) internal pure returns (uint256 result) {
        uint256 prod0;
        uint256 prod1;
        assembly {
            let mm := mulmod(a, b, not(0))
            prod0 := mul(a, b)
            prod1 := sub(sub(mm, prod0), lt(mm, prod0))
        }
        if (prod1 == 0) {
            require(denominator > 0, "FullMath: div by zero");
            assembly { result := div(prod0, denominator) }
            return result;
        }
        require(denominator > prod1, "FullMath: overflow");
        uint256 remainder;
        assembly { remainder := mulmod(a, b, denominator) }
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

contract BSCFlashArbDirect {
    using FullMath for uint256;

    uint160 internal constant MIN_SQRT_RATIO = 4295128739;
    uint160 internal constant MAX_SQRT_RATIO = 1461446703485210103287273052203988822378723970342;
    uint256 internal constant Q96 = 0x1000000000000000000000000;

    address public owner;
    address public pendingOwner;
    address public brain;
    address public aavePool;

    bool public paused;
    ExecutionPhase private _phase;

    mapping(address => bool) public approvedV3Factories;

    mapping(address => bool) public approvedV2Factories;

    uint256 public totalTrades;
    uint256 public totalProfit;
    uint256 public totalReverts;

    uint256 public maxGasPrice;
    uint256 public minProfitWei;

    uint256 private _flashProfit;
    address private _flashLoanPool;

    event TradeExecuted(uint256 indexed tradeId, address flashToken, uint256 flashAmount, uint256 profit, uint8 hops, uint256 gasUsed);
    event TradeFailed(uint256 indexed tradeId, string reason);
    event OwnershipTransferred(address indexed previousOwner, address indexed newOwner);
    event BrainUpdated(address indexed oldBrain, address indexed newBrain);
    event AavePoolUpdated(address indexed oldPool, address indexed newPool);
    event V3FactoryAdded(address indexed factory);
    event V3FactoryRemoved(address indexed factory);
    event V2FactoryAdded(address indexed factory);
    event V2FactoryRemoved(address indexed factory);
    event Paused(address indexed account);
    event Unpaused(address indexed account);

    error Unauthorized();
    error ContractPaused();
    error ReentrantCall();
    error InvalidPhase();
    error DeadlineExpired();
    error GasPriceTooHigh();
    error InsufficientProfit(uint256 expected, uint256 required);
    error InvalidPool();
    error InvalidAddress();
    error TransferFailed();
    error SwapFailed();
    error InvalidCallbackCaller();
    error NoStepsProvided();
    error InvalidFlashSource();

    modifier onlyOwner() {
        if (msg.sender != owner) revert Unauthorized();
        _;
    }

    modifier onlyAuthorized() {
        if (msg.sender != owner && msg.sender != brain) revert Unauthorized();
        _;
    }

    modifier nonReentrant() {
        if (_phase != ExecutionPhase.Idle) revert ReentrantCall();
        _phase = ExecutionPhase.InFlashLoan;
        _;
        _phase = ExecutionPhase.Idle;
    }

    modifier whenNotPaused() {
        if (paused) revert ContractPaused();
        _;
    }

    constructor(address _brain) {
        require(_brain != address(0), "Invalid brain");
        owner = msg.sender;
        brain = _brain;
        _phase = ExecutionPhase.Idle;

        approvedV3Factories[0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865] = true;
    }

    function getV2AmountOut(
        uint256 amountIn, uint256 reserveIn, uint256 reserveOut, uint256 feeBps
    ) public pure returns (uint256) {
        if (amountIn == 0 || reserveIn == 0 || reserveOut == 0) return 0;
        uint256 amountInWithFee = amountIn * (10000 - feeBps);
        uint256 numerator = amountInWithFee * reserveOut;
        uint256 denominator = reserveIn * 10000 + amountInWithFee;
        return numerator / denominator;
    }

    function getV3AmountOut(
        uint256 amountIn, uint160 sqrtPriceX96, uint128 liq, uint24 fee, bool zeroForOne
    ) public pure returns (uint256) {
        if (amountIn == 0 || sqrtPriceX96 == 0 || liq == 0) return 0;
        uint256 amountAfterFee = amountIn * (1000000 - uint256(fee)) / 1000000;
        if (zeroForOne) {
            uint256 num = uint256(liq) * amountAfterFee;
            num = FullMath.mulDiv(num, uint256(sqrtPriceX96), Q96);
            uint256 denom = uint256(liq) * Q96 + amountAfterFee * uint256(sqrtPriceX96);
            if (denom == 0) return 0;
            uint256 newSqrtPrice = FullMath.mulDiv(num, Q96, denom);
            return FullMath.mulDiv(uint256(liq), uint256(sqrtPriceX96) - newSqrtPrice, Q96);
        } else {
            uint256 num = uint256(liq) * amountAfterFee;
            num = FullMath.mulDiv(num, Q96, uint256(sqrtPriceX96));
            uint256 denom = uint256(liq) * uint256(sqrtPriceX96) + amountAfterFee * Q96;
            if (denom == 0) return 0;
            return FullMath.mulDiv(num, Q96, denom);
        }
    }

    function getSolidlyStableAmountOut(
        uint256 amountIn, uint256 reserveIn, uint256 reserveOut,
        uint8 decIn, uint8 decOut, uint256 feeBps
    ) public pure returns (uint256) {
        if (amountIn == 0 || reserveIn == 0 || reserveOut == 0) return 0;
        uint256 amountInAfterFee = amountIn * (10000 - feeBps) / 10000;
        uint256 precIn = 10 ** uint256(decIn);
        uint256 precOut = 10 ** uint256(decOut);
        uint256 x = reserveIn * 1e18 / precIn;
        uint256 y = reserveOut * 1e18 / precOut;
        uint256 dx = amountInAfterFee * 1e18 / precIn;
        uint256 k = _solidlyK(x, y);
        uint256 x1 = x + dx;
        uint256 y1 = _solidlyGetY(x1, k, y);
        if (y <= y1) return 0;
        return (y - y1) * precOut / 1e18;
    }

    function _solidlyK(uint256 x, uint256 y) private pure returns (uint256) {
        uint256 x2 = x * x / 1e18;
        uint256 y2 = y * y / 1e18;
        return x * y / 1e18 * (x2 + y2) / 1e18;
    }

    function _solidlyGetY(uint256 x0, uint256 xy, uint256 y0) private pure returns (uint256 y) {
        y = y0;
        for (uint256 i = 0; i < 255; ) {
            uint256 y_prev = y;
            uint256 k = _solidlyF(x0, y);
            uint256 d = _solidlyD(x0, y);
            if (d == 0) break;
            if (k < xy) {
                uint256 diff = xy - k;

                uint256 dy;
                if (diff > type(uint256).max / 1e18) {
                    dy = diff / d * 1e18;
                } else {
                    dy = diff * 1e18 / d;
                }
                y = y + dy;
            } else {
                uint256 diff = k - xy;
                uint256 dy;
                if (diff > type(uint256).max / 1e18) {
                    dy = diff / d * 1e18;
                } else {
                    dy = diff * 1e18 / d;
                }

                if (dy > y) {
                    y = 1;
                } else {
                    y = y - dy;
                }
            }
            if (y > y_prev) {
                if (y - y_prev <= 1) break;
            } else {
                if (y_prev - y <= 1) break;
            }
            unchecked { ++i; }
        }
        return y;
    }

    function _solidlyF(uint256 x0, uint256 y) private pure returns (uint256) {
        return x0 * (y * y / 1e18 * y / 1e18) / 1e18
             + (x0 * x0 / 1e18 * x0 / 1e18) * y / 1e18;
    }

    function _solidlyD(uint256 x0, uint256 y) private pure returns (uint256) {
        return 3 * x0 * (y * y / 1e18) / 1e18
             + (x0 * x0 / 1e18 * x0 / 1e18);
    }

    function executeWithCheck(
        DirectArbParams calldata params
    ) external onlyAuthorized nonReentrant whenNotPaused returns (uint256 profit) {
        uint256 gasStart = gasleft();
        uint256 tradeId = totalTrades++;

        if (block.timestamp > params.deadline) revert DeadlineExpired();
        if (maxGasPrice > 0 && tx.gasprice > maxGasPrice) revert GasPriceTooHigh();

        uint256 stepCount = params.steps.length;
        if (stepCount == 0 || stepCount > 6) revert NoStepsProvided();

        uint256 simulatedOutput = _simulateRoute(params.steps, params.flashAmount);

        uint256 flashFee = _estimateFlashFee(params.flashSource, params.flashAmount, params.flashPool);
        uint256 requiredOutput = params.flashAmount + params.minProfit + flashFee;
        if (simulatedOutput < requiredOutput) {
            totalReverts++;
            emit TradeFailed(tradeId, "Pre-check: insufficient profit");
            revert InsufficientProfit(simulatedOutput, requiredOutput);
        }

        if (params.minProfit < minProfitWei) {
            totalReverts++;
            emit TradeFailed(tradeId, "Below minProfitWei");
            revert InsufficientProfit(params.minProfit, minProfitWei);
        }

        profit = _executeFlashLoan(params);

        uint256 gasUsed = gasStart - gasleft();
        emit TradeExecuted(tradeId, params.flashToken, params.flashAmount, profit, uint8(stepCount), gasUsed);
    }

    function executeWithoutCheck(
        DirectArbParams calldata params
    ) external onlyAuthorized nonReentrant whenNotPaused returns (uint256 profit) {
        uint256 gasStart = gasleft();
        uint256 tradeId = totalTrades++;

        if (block.timestamp > params.deadline) revert DeadlineExpired();
        if (maxGasPrice > 0 && tx.gasprice > maxGasPrice) revert GasPriceTooHigh();

        uint256 stepCount = params.steps.length;
        if (stepCount == 0 || stepCount > 6) revert NoStepsProvided();

        profit = _executeFlashLoan(params);

        uint256 gasUsed = gasStart - gasleft();
        emit TradeExecuted(tradeId, params.flashToken, params.flashAmount, profit, uint8(stepCount), gasUsed);
    }

    function _estimateFlashFee(uint8 source, uint256 amount, address flashPool) private view returns (uint256) {
        if (source == uint8(FlashSource.PCS_V3)) return 0;
        if (source == uint8(FlashSource.PCS_V2)) return amount * 25 / 10000;
        if (source == uint8(FlashSource.DODO_V2)) return 0;
        if (source == uint8(FlashSource.BISWAP)) return amount * 10 / 10000;
        if (source == uint8(FlashSource.THENA)) {
            uint256 feeBps = 20;
            if (flashPool != address(0)) {
                try ISolidlyPair(flashPool).fee() returns (uint256 actualFee) {
                    if (actualFee > 0) feeBps = actualFee;
                } catch {}
            }
            return amount * feeBps / 10000;
        }
        if (source == uint8(FlashSource.AAVE_V3)) return amount * 5 / 10000;
        return 0;
    }

    function _executeFlashLoan(DirectArbParams calldata params) private returns (uint256 profit) {
        _flashProfit = 0;
        _flashLoanPool = params.flashPool;

        bytes memory userData = abi.encode(params.steps, params.minProfit, params.flashToken);

        if (params.flashSource == uint8(FlashSource.PCS_V3)) {
            require(params.flashPool != address(0), "Flash: no pool");
            address t0 = IUniswapV3Pool(params.flashPool).token0();
            uint256 amount0 = params.flashToken == t0 ? params.flashAmount : 0;
            uint256 amount1 = params.flashToken == t0 ? 0 : params.flashAmount;
            IUniswapV3Pool(params.flashPool).flash(address(this), amount0, amount1, userData);
        } else if (params.flashSource == uint8(FlashSource.PCS_V2)) {
            require(params.flashPool != address(0), "Flash: no pool");
            address t0 = IUniswapV2Pair(params.flashPool).token0();
            uint256 amount0Out = params.flashToken == t0 ? params.flashAmount : 0;
            uint256 amount1Out = params.flashToken == t0 ? 0 : params.flashAmount;
            IUniswapV2Pair(params.flashPool).swap(amount0Out, amount1Out, address(this), userData);
        } else if (params.flashSource == uint8(FlashSource.DODO_V2)) {
            require(params.flashPool != address(0), "Flash: no pool");
            address baseToken = IDODOPool(params.flashPool)._BASE_TOKEN_();
            uint256 baseAmount = params.flashToken == baseToken ? params.flashAmount : 0;
            uint256 quoteAmount = params.flashToken == baseToken ? 0 : params.flashAmount;
            IDODOPool(params.flashPool).flashLoan(baseAmount, quoteAmount, address(this), userData);
        } else if (params.flashSource == uint8(FlashSource.BISWAP)) {
            require(params.flashPool != address(0), "Flash: no pool");
            address t0 = IUniswapV2Pair(params.flashPool).token0();
            uint256 amount0Out = params.flashToken == t0 ? params.flashAmount : 0;
            uint256 amount1Out = params.flashToken == t0 ? 0 : params.flashAmount;
            IUniswapV2Pair(params.flashPool).swap(amount0Out, amount1Out, address(this), userData);
        } else if (params.flashSource == uint8(FlashSource.THENA)) {
            require(params.flashPool != address(0), "Flash: no pool");
            address t0 = ISolidlyPair(params.flashPool).token0();
            uint256 amount0Out = params.flashToken == t0 ? params.flashAmount : 0;
            uint256 amount1Out = params.flashToken == t0 ? 0 : params.flashAmount;
            ISolidlyPair(params.flashPool).swap(amount0Out, amount1Out, address(this), userData);
        } else if (params.flashSource == uint8(FlashSource.AAVE_V3)) {
            require(aavePool != address(0), "Flash: no AAVE pool");
            IAaveV3Pool(aavePool).flashLoanSimple(address(this), params.flashToken, params.flashAmount, userData, 0);
        } else {
            revert InvalidFlashSource();
        }

        profit = _flashProfit;
        totalProfit += profit;
        _flashLoanPool = address(0);
    }

    function pancakeV3FlashCallback(uint256 fee0, uint256 fee1, bytes calldata data) external {
        if (_phase != ExecutionPhase.InFlashLoan) revert InvalidPhase();
        _verifyV3Callback(msg.sender);

        (DirectSwapStep[] memory steps, uint256 minProfit, address flashToken) =
            abi.decode(data, (DirectSwapStep[], uint256, address));

        uint256 flashAmount = IERC20(flashToken).balanceOf(address(this));
        uint256 finalAmount = _executeSwaps(steps, flashAmount);

        uint256 totalRepayment = flashAmount + fee0 + fee1;
        require(finalAmount >= totalRepayment + minProfit, "PCS_V3: insufficient profit");

        _safeTransfer(flashToken, msg.sender, totalRepayment);
        _flashProfit = finalAmount - totalRepayment;
    }

    function pancakeCall(address, uint256 amount0, uint256 amount1, bytes calldata data) external {
        if (_phase != ExecutionPhase.InFlashLoan) revert InvalidPhase();
        if (msg.sender != _flashLoanPool) revert InvalidCallbackCaller();

        _verifyV2Callback(msg.sender);

        (DirectSwapStep[] memory steps, uint256 minProfit, address flashToken) =
            abi.decode(data, (DirectSwapStep[], uint256, address));

        uint256 flashAmount = amount0 > 0 ? amount0 : amount1;
        uint256 finalAmount = _executeSwaps(steps, flashAmount);

        uint256 totalRepayment = (flashAmount * 10000 / 9975) + 1;
        require(finalAmount >= totalRepayment + minProfit, "PCS_V2: insufficient profit");

        _safeTransfer(flashToken, msg.sender, totalRepayment);
        _flashProfit = finalAmount - totalRepayment;
    }

    function BiswapCall(address, uint256 amount0, uint256 amount1, bytes calldata data) external {
        if (_phase != ExecutionPhase.InFlashLoan) revert InvalidPhase();
        if (msg.sender != _flashLoanPool) revert InvalidCallbackCaller();

        _verifyV2Callback(msg.sender);

        (DirectSwapStep[] memory steps, uint256 minProfit, address flashToken) =
            abi.decode(data, (DirectSwapStep[], uint256, address));

        uint256 flashAmount = amount0 > 0 ? amount0 : amount1;
        uint256 finalAmount = _executeSwaps(steps, flashAmount);

        uint256 totalRepayment = (flashAmount * 10000 / 9990) + 1;
        require(finalAmount >= totalRepayment + minProfit, "BiSwap: insufficient profit");

        _safeTransfer(flashToken, msg.sender, totalRepayment);
        _flashProfit = finalAmount - totalRepayment;
    }

    function DVMFlashLoanCall(address, uint256 baseAmount, uint256 quoteAmount, bytes calldata data) external {
        if (_phase != ExecutionPhase.InFlashLoan) revert InvalidPhase();
        if (msg.sender != _flashLoanPool) revert InvalidCallbackCaller();

        (DirectSwapStep[] memory steps, uint256 minProfit, address flashToken) =
            abi.decode(data, (DirectSwapStep[], uint256, address));

        uint256 flashAmount = baseAmount > 0 ? baseAmount : quoteAmount;
        uint256 finalAmount = _executeSwaps(steps, flashAmount);

        require(finalAmount >= flashAmount + minProfit, "DODO_DVM: insufficient profit");
        _safeTransfer(flashToken, msg.sender, flashAmount);
        _flashProfit = finalAmount - flashAmount;
    }

    function DPPFlashLoanCall(address, uint256 baseAmount, uint256 quoteAmount, bytes calldata data) external {
        if (_phase != ExecutionPhase.InFlashLoan) revert InvalidPhase();
        if (msg.sender != _flashLoanPool) revert InvalidCallbackCaller();

        (DirectSwapStep[] memory steps, uint256 minProfit, address flashToken) =
            abi.decode(data, (DirectSwapStep[], uint256, address));

        uint256 flashAmount = baseAmount > 0 ? baseAmount : quoteAmount;
        uint256 finalAmount = _executeSwaps(steps, flashAmount);

        require(finalAmount >= flashAmount + minProfit, "DODO_DPP: insufficient profit");
        _safeTransfer(flashToken, msg.sender, flashAmount);
        _flashProfit = finalAmount - flashAmount;
    }

    function executeOperation(
        address asset, uint256 amount, uint256 premium, address initiator, bytes calldata params
    ) external returns (bool) {
        if (msg.sender != aavePool) revert InvalidCallbackCaller();
        require(initiator == address(this), "AAVE: invalid initiator");
        if (_phase != ExecutionPhase.InFlashLoan) revert InvalidPhase();

        (DirectSwapStep[] memory steps, uint256 minProfit, ) =
            abi.decode(params, (DirectSwapStep[], uint256, address));

        uint256 finalAmount = _executeSwaps(steps, amount);

        uint256 totalRepayment = amount + premium;
        require(finalAmount >= totalRepayment + minProfit, "AAVE: insufficient profit");

        IERC20(asset).approve(aavePool, totalRepayment);
        _flashProfit = finalAmount - totalRepayment;
        return true;
    }

    function hook(address, uint256 amount0, uint256 amount1, bytes calldata data) external {
        if (_phase != ExecutionPhase.InFlashLoan) revert InvalidPhase();
        if (msg.sender != _flashLoanPool) revert InvalidCallbackCaller();

        (DirectSwapStep[] memory steps, uint256 minProfit, address flashToken) =
            abi.decode(data, (DirectSwapStep[], uint256, address));

        uint256 flashAmount = amount0 > 0 ? amount0 : amount1;
        uint256 finalAmount = _executeSwaps(steps, flashAmount);

        uint256 feeBps;
        try ISolidlyPair(msg.sender).fee() returns (uint256 f) {
            feeBps = f;
        } catch {
            feeBps = 20;
        }
        uint256 totalRepayment = (flashAmount * 10000 / (10000 - feeBps)) + 1;
        require(finalAmount >= totalRepayment + minProfit, "Thena: insufficient profit");

        _safeTransfer(flashToken, msg.sender, totalRepayment);
        _flashProfit = finalAmount - totalRepayment;
    }

    function simulateRoute(
        DirectSwapStep[] calldata steps, uint256 startAmount
    ) external view returns (uint256 finalAmount) {
        return _simulateRoute(steps, startAmount);
    }

    function _simulateRoute(
        DirectSwapStep[] calldata steps, uint256 startAmount
    ) private view returns (uint256 currentAmount) {
        currentAmount = startAmount;
        for (uint256 i = 0; i < steps.length; ) {
            DirectSwapStep calldata step = steps[i];
            uint8 pt = step.poolType;
            if (pt == 0) {
                currentAmount = _simulateV2Swap(step.pool, currentAmount, step.zeroForOne, step.fee);
            } else if (pt == 1) {
                currentAmount = _simulateV3Swap(step.pool, currentAmount, step.zeroForOne, step.fee);
            } else if (pt == 2) {
                currentAmount = _simulateSolidlySwap(step.pool, currentAmount, step.zeroForOne, step.fee);
            } else if (pt == 3) {
                currentAmount = _simulateDODOSwap(step.pool, currentAmount, step.zeroForOne);
            } else {
                revert InvalidPool();
            }
            require(currentAmount >= step.amountOutMin, "Sim: slippage exceeded");
            unchecked { ++i; }
        }
    }

    function _simulateV2Swap(address poolAddr, uint256 amountIn, bool zeroForOne, uint24 fee) private view returns (uint256) {
        (uint112 r0, uint112 r1, ) = IUniswapV2Pair(poolAddr).getReserves();
        uint256 reserveIn = zeroForOne ? uint256(r0) : uint256(r1);
        uint256 reserveOut = zeroForOne ? uint256(r1) : uint256(r0);
        return getV2AmountOut(amountIn, reserveIn, reserveOut, uint256(fee));
    }

    function _simulateSolidlySwap(address poolAddr, uint256 amountIn, bool zeroForOne, uint24 fee) private view returns (uint256) {
        (uint112 r0, uint112 r1, ) = ISolidlyPair(poolAddr).getReserves();
        bool isStable = false;
        try ISolidlyPair(poolAddr).stable() returns (bool s) {
            isStable = s;
        } catch {
            isStable = false;
        }
        uint256 reserveIn = zeroForOne ? uint256(r0) : uint256(r1);
        uint256 reserveOut = zeroForOne ? uint256(r1) : uint256(r0);
        uint256 feeBps = uint256(fee);
        if (feeBps == 0) {
            try ISolidlyPair(poolAddr).fee() returns (uint256 actualFee) {
                feeBps = actualFee;
                if (feeBps == 0) feeBps = 20;
            } catch { feeBps = 20; }
        }
        if (isStable) {
            address t0 = ISolidlyPair(poolAddr).token0();
            address t1 = ISolidlyPair(poolAddr).token1();
            uint8 dec0 = _getDecimals(t0);
            uint8 dec1 = _getDecimals(t1);
            uint8 decIn = zeroForOne ? dec0 : dec1;
            uint8 decOut = zeroForOne ? dec1 : dec0;
            return getSolidlyStableAmountOut(amountIn, reserveIn, reserveOut, decIn, decOut, feeBps);
        }
        return getV2AmountOut(amountIn, reserveIn, reserveOut, feeBps);
    }

    function _simulateV3Swap(address poolAddr, uint256 amountIn, bool zeroForOne, uint24 fee) private view returns (uint256) {
        (uint160 sqrtPriceX96, , , , , , ) = IUniswapV3Pool(poolAddr).slot0();
        uint128 liq = IUniswapV3Pool(poolAddr).liquidity();
        return getV3AmountOut(amountIn, sqrtPriceX96, liq, fee, zeroForOne);
    }

    function _simulateDODOSwap(address poolAddr, uint256 amountIn, bool zeroForOne) private view returns (uint256) {
        if (zeroForOne) {
            (uint256 receiveAmount, ) = IDODOPool(poolAddr).querySellBase(address(this), amountIn);
            return receiveAmount;
        } else {
            (uint256 receiveAmount, ) = IDODOPool(poolAddr).querySellQuote(address(this), amountIn);
            return receiveAmount;
        }
    }

    function _getDecimals(address token) private view returns (uint8) {
        (bool success, bytes memory data) = token.staticcall(abi.encodeWithSignature("decimals()"));
        if (success && data.length >= 32) {
            return uint8(abi.decode(data, (uint256)));
        }
        return 18;
    }

    function _executeSwaps(
        DirectSwapStep[] memory steps, uint256 startAmount
    ) private returns (uint256 finalAmount) {
        uint256 currentAmount = startAmount;

        for (uint256 i = 0; i < steps.length; ) {
            DirectSwapStep memory step = steps[i];
            address poolAddr = step.pool;
            uint8 pt = step.poolType;
            bool zeroForOne = step.zeroForOne;

            address tokenIn;
            address tokenOut;
            if (pt == 3) {
                try IDODOPool(poolAddr)._BASE_TOKEN_() returns (address base) {
                    address quote = IDODOPool(poolAddr)._QUOTE_TOKEN_();
                    tokenIn = zeroForOne ? base : quote;
                    tokenOut = zeroForOne ? quote : base;
                } catch {
                    revert InvalidPool();
                }
            } else {
                address t0 = IUniswapV2Pair(poolAddr).token0();
                address t1 = IUniswapV2Pair(poolAddr).token1();
                tokenIn = zeroForOne ? t0 : t1;
                tokenOut = zeroForOne ? t1 : t0;
            }

            uint256 balanceBefore = IERC20(tokenOut).balanceOf(address(this));

            if (pt == 0) {
                _swapV2(poolAddr, currentAmount, zeroForOne, tokenIn, step.fee);
            } else if (pt == 1) {
                _swapV3(poolAddr, currentAmount, zeroForOne, tokenIn);
            } else if (pt == 2) {
                _swapSolidly(poolAddr, currentAmount, zeroForOne, tokenIn, step.fee);
            } else if (pt == 3) {
                _swapDODO(poolAddr, currentAmount, zeroForOne, tokenIn);
            } else {
                revert InvalidPool();
            }

            uint256 balanceAfter = IERC20(tokenOut).balanceOf(address(this));
            currentAmount = balanceAfter - balanceBefore;

            require(currentAmount >= step.amountOutMin, "Swap: slippage exceeded");
            unchecked { ++i; }
        }

        finalAmount = currentAmount;
    }

    function _swapV2(address pair, uint256 amountIn, bool zeroForOne, address tokenIn, uint24 fee) private {
        (uint112 r0, uint112 r1, ) = IUniswapV2Pair(pair).getReserves();
        uint256 reserveIn = zeroForOne ? uint256(r0) : uint256(r1);
        uint256 reserveOut = zeroForOne ? uint256(r1) : uint256(r0);

        uint256 amountOut = getV2AmountOut(amountIn, reserveIn, reserveOut, uint256(fee));
        require(amountOut > 0, "V2: zero output");

        _safeTransfer(tokenIn, pair, amountIn);

        uint256 amount0Out = zeroForOne ? uint256(0) : amountOut;
        uint256 amount1Out = zeroForOne ? amountOut : uint256(0);
        IUniswapV2Pair(pair).swap(amount0Out, amount1Out, address(this), "");
    }

    function _swapV3(address pool, uint256 amountIn, bool zeroForOne, address tokenIn) private {
        uint160 sqrtPriceLimitX96 = zeroForOne ? MIN_SQRT_RATIO + 1 : MAX_SQRT_RATIO - 1;
        bytes memory callbackData = abi.encode(tokenIn, amountIn);
        IUniswapV3Pool(pool).swap(address(this), zeroForOne, int256(amountIn), sqrtPriceLimitX96, callbackData);
    }

    function _swapSolidly(address pair, uint256 amountIn, bool zeroForOne, address tokenIn, uint24 fee) private {
        (uint112 r0, uint112 r1, ) = ISolidlyPair(pair).getReserves();
        bool isStable = false;
        try ISolidlyPair(pair).stable() returns (bool s) {
            isStable = s;
        } catch {
            isStable = false;
        }
        uint256 reserveIn = zeroForOne ? uint256(r0) : uint256(r1);
        uint256 reserveOut = zeroForOne ? uint256(r1) : uint256(r0);

        uint256 feeBps = uint256(fee);
        if (feeBps == 0) {
            try ISolidlyPair(pair).fee() returns (uint256 actualFee) {
                feeBps = actualFee;
                if (feeBps == 0) feeBps = 20;
            } catch { feeBps = 20; }
        }

        uint256 amountOut;
        if (isStable) {
            address t0 = ISolidlyPair(pair).token0();
            address t1 = ISolidlyPair(pair).token1();
            uint8 dec0 = _getDecimals(t0);
            uint8 dec1 = _getDecimals(t1);
            uint8 decIn = zeroForOne ? dec0 : dec1;
            uint8 decOut = zeroForOne ? dec1 : dec0;
            amountOut = getSolidlyStableAmountOut(amountIn, reserveIn, reserveOut, decIn, decOut, feeBps);
        } else {
            amountOut = getV2AmountOut(amountIn, reserveIn, reserveOut, feeBps);
        }
        require(amountOut > 0, "Solidly: zero output");

        _safeTransfer(tokenIn, pair, amountIn);

        uint256 amount0Out = zeroForOne ? uint256(0) : amountOut;
        uint256 amount1Out = zeroForOne ? amountOut : uint256(0);
        ISolidlyPair(pair).swap(amount0Out, amount1Out, address(this), "");
    }

    function _swapDODO(address pool, uint256 amountIn, bool zeroForOne, address tokenIn) private {
        _safeTransfer(tokenIn, pool, amountIn);
        if (zeroForOne) {
            IDODOPool(pool).sellBase(address(this));
        } else {
            IDODOPool(pool).sellQuote(address(this));
        }
    }

    function pancakeV3SwapCallback(int256 amount0Delta, int256 amount1Delta, bytes calldata data) external {
        _verifyV3Callback(msg.sender);
        (address tokenIn, ) = abi.decode(data, (address, uint256));
        uint256 amountOwed = amount0Delta > 0 ? uint256(amount0Delta) : (amount1Delta > 0 ? uint256(amount1Delta) : 0);
        if (amountOwed > 0) _safeTransfer(tokenIn, msg.sender, amountOwed);
    }

    function uniswapV3SwapCallback(int256 amount0Delta, int256 amount1Delta, bytes calldata data) external {
        _verifyV3Callback(msg.sender);
        (address tokenIn, ) = abi.decode(data, (address, uint256));
        uint256 amountOwed = amount0Delta > 0 ? uint256(amount0Delta) : (amount1Delta > 0 ? uint256(amount1Delta) : 0);
        if (amountOwed > 0) _safeTransfer(tokenIn, msg.sender, amountOwed);
    }

    function _verifyV3Callback(address pool) private view {
        try IUniswapV3Pool(pool).factory() returns (address f) {
            if (!approvedV3Factories[f]) revert InvalidCallbackCaller();
            try IUniswapV3Pool(pool).token0() returns (address t0) {
                try IUniswapV3Pool(pool).token1() returns (address t1) {
                    try IUniswapV3Pool(pool).fee() returns (uint24 poolFee) {
                        try IPancakeV3Factory(f).getPool(t0, t1, poolFee) returns (address realPool) {
                            if (realPool != pool) revert InvalidCallbackCaller();
                        } catch { revert InvalidCallbackCaller(); }
                    } catch { revert InvalidCallbackCaller(); }
                } catch { revert InvalidCallbackCaller(); }
            } catch { revert InvalidCallbackCaller(); }
        } catch { revert InvalidCallbackCaller(); }
    }

    function _verifyV2Callback(address pair) private view {
        try IUniswapV2Pair(pair).factory() returns (address f) {
            if (!approvedV2Factories[f]) revert InvalidCallbackCaller();
            try IUniswapV2Pair(pair).token0() returns (address t0) {
                try IUniswapV2Pair(pair).token1() returns (address t1) {
                    address expectedPair = IUniswapV2Factory(f).getPair(t0, t1);
                    if (expectedPair != pair) revert InvalidCallbackCaller();
                } catch { revert InvalidCallbackCaller(); }
            } catch { revert InvalidCallbackCaller(); }
        } catch { revert InvalidCallbackCaller(); }
    }

    function _safeTransfer(address token, address to, uint256 amount) private {
        (bool success, bytes memory returnData) = token.call(
            abi.encodeWithSelector(IERC20.transfer.selector, to, amount)
        );
        if (!success) revert TransferFailed();
        if (returnData.length > 0) {
            if (!abi.decode(returnData, (bool))) revert TransferFailed();
        }
    }

    function setBrain(address _brain) external onlyOwner {
        if (_brain == address(0)) revert InvalidAddress();
        address oldBrain = brain;
        brain = _brain;
        emit BrainUpdated(oldBrain, _brain);
    }

    function setAavePool(address _pool) external onlyOwner {
        address oldPool = aavePool;
        aavePool = _pool;
        emit AavePoolUpdated(oldPool, _pool);
    }

    function addV3Factory(address factory) external onlyOwner {
        if (factory == address(0)) revert InvalidAddress();
        approvedV3Factories[factory] = true;
        emit V3FactoryAdded(factory);
    }

    function removeV3Factory(address factory) external onlyOwner {
        approvedV3Factories[factory] = false;
        emit V3FactoryRemoved(factory);
    }

    function addV2Factory(address factory) external onlyOwner {
        if (factory == address(0)) revert InvalidAddress();
        approvedV2Factories[factory] = true;
        emit V2FactoryAdded(factory);
    }

    function removeV2Factory(address factory) external onlyOwner {
        approvedV2Factories[factory] = false;
        emit V2FactoryRemoved(factory);
    }

    function setMaxGasPrice(uint256 _maxGasPrice) external onlyOwner { maxGasPrice = _maxGasPrice; }
    function setMinProfitWei(uint256 _minProfitWei) external onlyOwner { minProfitWei = _minProfitWei; }
    function pause() external onlyOwner { paused = true; emit Paused(msg.sender); }
    function unpause() external onlyOwner { paused = false; emit Unpaused(msg.sender); }

    function transferOwnership(address newOwner) external onlyOwner {
        if (newOwner == address(0)) revert InvalidAddress();
        pendingOwner = newOwner;
    }

    function acceptOwnership() external {
        if (msg.sender != pendingOwner) revert Unauthorized();
        address oldOwner = owner;
        owner = pendingOwner;
        pendingOwner = address(0);
        emit OwnershipTransferred(oldOwner, msg.sender);
    }

    function withdraw(address token, uint256 amount) external onlyOwner {
        if (token == address(0)) revert InvalidAddress();
        uint256 balance = IERC20(token).balanceOf(address(this));
        uint256 withdrawAmount = amount == 0 ? balance : amount;
        require(withdrawAmount <= balance, "Insufficient balance");
        _safeTransfer(token, owner, withdrawAmount);
    }

    function withdrawBNB() external onlyOwner {
        uint256 balance = address(this).balance;
        require(balance > 0, "No BNB balance");
        (bool success, ) = owner.call{value: balance}("");
        require(success, "BNB transfer failed");
    }

    receive() external payable {}
}
