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

interface IUniswapV3Pool {
    function slot0() external view returns (
        uint160 sqrtPriceX96,
        int24 tick,
        uint16 observationIndex,
        uint16 observationCardinality,
        uint16 observationCardinalityNext,
        uint8 feeProtocol,
        bool unlocked
    );
    function liquidity() external view returns (uint128);
    function swap(
        address recipient,
        bool zeroForOne,
        int256 amountSpecified,
        uint160 sqrtPriceLimitX96,
        bytes calldata data
    ) external returns (int256 amount0, int256 amount1);
    function token0() external view returns (address);
    function token1() external view returns (address);
    function fee() external view returns (uint24);
    function factory() external view returns (address);
}

interface IAlgebraPool {
    function globalState() external view returns (
        uint160 sqrtPriceX96,
        int24 tick,
        uint16 fee,
        uint16 timepointIndex,
        uint8 communityFeeToken0,
        uint8 communityFeeToken1,
        bool unlocked
    );
    function liquidity() external view returns (uint128);
    function swap(
        address recipient,
        bool zeroToOne,
        int256 amountRequired,
        uint160 limitSqrtPrice,
        bytes calldata data
    ) external returns (int256 amount0, int256 amount1);
    function token0() external view returns (address);
    function token1() external view returns (address);
    function factory() external view returns (address);
}

interface ILBPair {
    function getReservesAndId() external view returns (uint256 reserveX, uint256 reserveY, uint256 activeId);
    function getBinStep() external view returns (uint16);
    function swap(bool swapForY, address to) external returns (bytes32 amountsOut);
    function getTokenX() external view returns (address);
    function getTokenY() external view returns (address);
}

interface IBalancerVault {
    function flashLoan(
        address recipient,
        address[] memory tokens,
        uint256[] memory amounts,
        bytes memory userData
    ) external;
    function getProtocolFeesCollector() external view returns (address);
}

interface IProtocolFeesCollector {
    function getFlashLoanFeePercentage() external view returns (uint256);
}

interface IAaveV3Pool {
    function flashLoanSimple(
        address receiverAddress,
        address asset,
        uint256 amount,
        bytes calldata params,
        uint16 referralCode
    ) external;

    function FLASHLOAN_PREMIUM_TOTAL() external view returns (uint128);
}

interface ISolidlyPair {
    function getReserves() external view returns (uint112 reserve0, uint112 reserve1, uint32 blockTimestampLast);
    function swap(uint256 amount0Out, uint256 amount1Out, address to, bytes calldata data) external;
    function token0() external view returns (address);
    function token1() external view returns (address);
    function stable() external view returns (bool);
    function fee() external view returns (uint256);
}

interface IUniswapV3Factory {
    function getPool(address tokenA, address tokenB, uint24 fee) external view returns (address);
}

interface IAlgebraFactory {
    function poolByPair(address tokenA, address tokenB) external view returns (address);
}

enum PoolType {
    UniswapV2,
    UniswapV3,
    Solidly,
    Algebra,
    LiquidityBook,
    BalancerV3
}

enum ExecutionPhase {
    Idle,
    InFlashLoan
}

struct PoolInfo {
    address pool;
    PoolType poolType;
    address token0;
    address token1;
    uint8 decimals0;
    uint8 decimals1;
    uint24 fee;
    bool active;
}

struct ReserveData {
    uint256 poolIndex;
    bool success;

    uint112 reserve0;
    uint112 reserve1;

    uint160 sqrtPriceX96;
    int24 tick;
    uint128 liq;
    uint16 dynamicFee;

    uint256 reserveX;
    uint256 reserveY;
    uint256 activeId;
    uint16 binStep;
}

struct SwapStep {
    uint256 poolIndex;
    bool zeroForOne;
    uint256 amountOutMin;
}

struct ArbParams {
    address flashToken;
    uint256 flashAmount;
    SwapStep[] steps;
    uint256 minProfit;
    uint256 deadline;
    uint8 flashSource;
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

contract ArbitrumFlashBot {
    using FullMath for uint256;

    uint160 internal constant MIN_SQRT_RATIO = 4295128739;

    uint160 internal constant MAX_SQRT_RATIO = 1461446703485210103287273052203988822378723970342;

    uint256 internal constant Q96 = 0x1000000000000000000000000;

    uint256 internal constant MAX_BATCH_SIZE = 200;

    address public owner;
    address public pendingOwner;

    address public brain;
    address public balancerVault;
    address public aavePool;

    bool public paused;
    ExecutionPhase private _phase;

    PoolInfo[] public allPools;
    mapping(bytes32 => uint256[]) private _pairToIndices;
    bytes32[] private _allPairKeys;
    mapping(bytes32 => bool) private _pairKeyExists;

    mapping(address => bool) public approvedV3Factories;

    uint256 public totalTrades;
    uint256 public totalProfit;
    uint256 public totalReverts;

    uint256 public maxGasPrice;
    uint256 public minProfitWei;

    uint256 private _flashProfit;

    event TradeExecuted(
        uint256 indexed tradeId,
        address flashToken,
        uint256 flashAmount,
        uint256 profit,
        uint8 hops,
        uint256 gasUsed
    );

    event TradeFailed(
        uint256 indexed tradeId,
        string reason
    );

    event PoolRegistered(
        uint256 indexed index,
        address pool,
        uint8 poolType
    );

    event PoolDeactivated(uint256 indexed index);

    event OpportunityChecked(
        address token0,
        address token1,
        uint256 spreadBps,
        bool profitable
    );

    event OwnershipTransferred(address indexed previousOwner, address indexed newOwner);
    event BrainUpdated(address indexed oldBrain, address indexed newBrain);
    event BalancerVaultUpdated(address indexed oldVault, address indexed newVault);
    event AavePoolUpdated(address indexed oldPool, address indexed newPool);
    event V3FactoryAdded(address indexed factory);
    event V3FactoryRemoved(address indexed factory);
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
    error InvalidBatchSize();
    error PoolNotActive();
    error InvalidAddress();
    error TransferFailed();
    error SwapFailed();
    error InvalidCallbackCaller();
    error NoStepsProvided();
    error InvalidStepIndex();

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

    constructor(address _balancerVault, address _brain) {
        require(_balancerVault != address(0), "Invalid vault");
        require(_brain != address(0), "Invalid brain");

        owner = msg.sender;
        balancerVault = _balancerVault;
        brain = _brain;
        _phase = ExecutionPhase.Idle;
        paused = false;

        maxGasPrice = 0;
        minProfitWei = 0;
    }

    function registerPool(PoolInfo calldata info) external onlyOwner {
        _registerPoolInternal(info);
    }

    function registerPoolBatch(PoolInfo[] calldata infos) external onlyOwner {
        uint256 len = infos.length;
        if (len == 0 || len > MAX_BATCH_SIZE) revert InvalidBatchSize();

        for (uint256 i = 0; i < len; ) {
            _registerPoolInternal(infos[i]);
            unchecked { ++i; }
        }
    }

    function deactivatePool(uint256 index) external onlyOwner {
        if (index >= allPools.length) revert InvalidPool();
        allPools[index].active = false;
        emit PoolDeactivated(index);
    }

    function getPoolCount() external view returns (uint256) {
        return allPools.length;
    }

    function getPool(uint256 index) external view returns (PoolInfo memory) {
        if (index >= allPools.length) revert InvalidPool();
        return allPools[index];
    }

    function getPoolsByPair(
        address tokenA,
        address tokenB
    ) external view returns (uint256[] memory indices) {
        bytes32 key = _pairKey(tokenA, tokenB);
        return _pairToIndices[key];
    }

    function getPairCount() external view returns (uint256) {
        return _allPairKeys.length;
    }

    function _registerPoolInternal(PoolInfo calldata info) private {
        if (info.pool == address(0)) revert InvalidPool();
        if (info.token0 == address(0) || info.token1 == address(0)) revert InvalidPool();
        if (info.token0 == info.token1) revert InvalidPool();

        uint256 index = allPools.length;
        allPools.push(info);

        (address sorted0, address sorted1) = _sortTokens(info.token0, info.token1);
        bytes32 key = _pairKey(sorted0, sorted1);
        _pairToIndices[key].push(index);

        if (!_pairKeyExists[key]) {
            _pairKeyExists[key] = true;
            _allPairKeys.push(key);
        }

        emit PoolRegistered(index, info.pool, uint8(info.poolType));
    }

    function _sortTokens(
        address tokenA,
        address tokenB
    ) internal pure returns (address token0, address token1) {
        (token0, token1) = tokenA < tokenB ? (tokenA, tokenB) : (tokenB, tokenA);
    }

    function _pairKey(
        address tokenA,
        address tokenB
    ) internal pure returns (bytes32) {
        (address sorted0, address sorted1) = _sortTokens(tokenA, tokenB);
        return keccak256(abi.encodePacked(sorted0, sorted1));
    }

    function scanReserves(
        uint256[] calldata indices
    ) external view returns (ReserveData[] memory results) {
        uint256 len = indices.length;
        results = new ReserveData[](len);

        for (uint256 i = 0; i < len; ) {
            uint256 idx = indices[i];
            results[i].poolIndex = idx;

            if (idx >= allPools.length) {
                results[i].success = false;
                unchecked { ++i; }
                continue;
            }

            PoolInfo storage pool = allPools[idx];
            if (!pool.active) {
                results[i].success = false;
                unchecked { ++i; }
                continue;
            }

            results[i] = _scanSinglePool(idx, pool);
            unchecked { ++i; }
        }
    }

    function scanAllActive() external view returns (ReserveData[] memory results) {
        uint256 totalPools = allPools.length;

        uint256 activeCount = 0;
        for (uint256 i = 0; i < totalPools; ) {
            if (allPools[i].active) {
                unchecked { ++activeCount; }
            }
            unchecked { ++i; }
        }

        results = new ReserveData[](activeCount);
        uint256 resultIdx = 0;

        for (uint256 i = 0; i < totalPools; ) {
            if (allPools[i].active) {
                results[resultIdx] = _scanSinglePool(i, allPools[i]);
                unchecked { ++resultIdx; }
            }
            unchecked { ++i; }
        }
    }

    function _scanSinglePool(
        uint256 idx,
        PoolInfo storage pool
    ) private view returns (ReserveData memory data) {
        data.poolIndex = idx;

        PoolType pt = pool.poolType;
        address poolAddr = pool.pool;

        if (pt == PoolType.UniswapV2) {
            data = _scanV2Pool(idx, poolAddr);
        } else if (pt == PoolType.UniswapV3) {
            data = _scanV3Pool(idx, poolAddr);
        } else if (pt == PoolType.Solidly) {
            data = _scanSolidlyPool(idx, poolAddr);
        } else if (pt == PoolType.Algebra) {
            data = _scanAlgebraPool(idx, poolAddr);
        } else if (pt == PoolType.LiquidityBook) {
            data = _scanLBPool(idx, poolAddr);
        } else {
            data.success = false;
        }
    }

    function _scanV2Pool(
        uint256 idx,
        address poolAddr
    ) private view returns (ReserveData memory data) {
        data.poolIndex = idx;
        try IUniswapV2Pair(poolAddr).getReserves() returns (
            uint112 r0, uint112 r1, uint32
        ) {
            data.success = true;
            data.reserve0 = r0;
            data.reserve1 = r1;
        } catch {
            data.success = false;
        }
    }

    function _scanV3Pool(
        uint256 idx,
        address poolAddr
    ) private view returns (ReserveData memory data) {
        data.poolIndex = idx;
        try IUniswapV3Pool(poolAddr).slot0() returns (
            uint160 sqrtPriceX96,
            int24 tick,
            uint16,
            uint16,
            uint16,
            uint8,
            bool
        ) {
            data.sqrtPriceX96 = sqrtPriceX96;
            data.tick = tick;

            try IUniswapV3Pool(poolAddr).liquidity() returns (uint128 liqVal) {
                data.liq = liqVal;
                data.success = true;
            } catch {
                data.success = false;
            }
        } catch {
            data.success = false;
        }
    }

    function _scanSolidlyPool(
        uint256 idx,
        address poolAddr
    ) private view returns (ReserveData memory data) {
        data.poolIndex = idx;
        try ISolidlyPair(poolAddr).getReserves() returns (
            uint112 r0, uint112 r1, uint32
        ) {
            data.reserve0 = r0;
            data.reserve1 = r1;

            try ISolidlyPair(poolAddr).stable() returns (bool isStable) {
                data.dynamicFee = isStable ? 1 : 0;
                data.success = true;
            } catch {
                data.dynamicFee = 0;
                data.success = true;
            }
        } catch {
            data.success = false;
        }
    }

    function _scanAlgebraPool(
        uint256 idx,
        address poolAddr
    ) private view returns (ReserveData memory data) {
        data.poolIndex = idx;
        try IAlgebraPool(poolAddr).globalState() returns (
            uint160 sqrtPriceX96,
            int24 tick,
            uint16 fee,
            uint16,
            uint8,
            uint8,
            bool
        ) {
            data.sqrtPriceX96 = sqrtPriceX96;
            data.tick = tick;
            data.dynamicFee = fee;

            try IAlgebraPool(poolAddr).liquidity() returns (uint128 liqVal) {
                data.liq = liqVal;
                data.success = true;
            } catch {
                data.success = false;
            }
        } catch {
            data.success = false;
        }
    }

    function _scanLBPool(
        uint256 idx,
        address poolAddr
    ) private view returns (ReserveData memory data) {
        data.poolIndex = idx;
        try ILBPair(poolAddr).getReservesAndId() returns (
            uint256 rx, uint256 ry, uint256 aid
        ) {
            data.reserveX = rx;
            data.reserveY = ry;
            data.activeId = aid;

            try ILBPair(poolAddr).getBinStep() returns (uint16 bs) {
                data.binStep = bs;
                data.success = true;
            } catch {
                data.success = false;
            }
        } catch {
            data.success = false;
        }
    }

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
            amountOut = amountInAfterFee * reserveOut / reserveIn;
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

    function _k(uint256 x, uint256 y) internal pure returns (uint256) {
        uint256 _x2 = x * x / 1e18;

        uint256 _y2 = y * y / 1e18;

        uint256 _xy = x * y / 1e18;

        return _xy * (_x2 + _y2) / 1e18;
    }

    function _f(uint256 x0, uint256 y) internal pure returns (uint256) {
        uint256 _x0_2 = x0 * x0 / 1e18;
        uint256 _y_2 = y * y / 1e18;
        uint256 _x0y = x0 * y / 1e18;

        uint256 a = _x0_2 * _x0y / 1e18;

        uint256 b = _y_2 * _x0y / 1e18;
        return a + b;
    }

    function _d(uint256 x0, uint256 y) internal pure returns (uint256) {
        uint256 x0_3 = (x0 * x0 / 1e18) * x0 / 1e18;

        uint256 term2 = 3 * x0 * (y * y / 1e18) / 1e18;
        return x0_3 + term2;
    }

    function _getY(uint256 x0, uint256 xy, uint256 y) internal pure returns (uint256) {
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

    function executeWithCheck(
        ArbParams calldata params
    ) external onlyAuthorized nonReentrant whenNotPaused returns (uint256 profit) {
        uint256 gasStart = gasleft();
        uint256 tradeId = totalTrades++;

        if (block.timestamp > params.deadline) revert DeadlineExpired();

        if (maxGasPrice > 0 && tx.gasprice > maxGasPrice) revert GasPriceTooHigh();

        uint256 stepCount = params.steps.length;
        if (stepCount == 0) revert NoStepsProvided();
        if (stepCount > 6) revert NoStepsProvided();

        uint256 simulatedOutput = _simulateRoute(params.steps, params.flashAmount);

        uint256 flashFee = 0;
        if (params.flashSource == 1 && aavePool != address(0)) {
            flashFee = params.flashAmount * 5 / 10000;
        } else if (balancerVault != address(0)) {
            try IBalancerVault(balancerVault).getProtocolFeesCollector() returns (address collector) {
                try IProtocolFeesCollector(collector).getFlashLoanFeePercentage() returns (uint256 feePct) {
                    flashFee = params.flashAmount * feePct / 1e18;
                } catch {}
            } catch {}
        }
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

        emit TradeExecuted(
            tradeId,
            params.flashToken,
            params.flashAmount,
            profit,
            uint8(stepCount),
            gasUsed
        );
    }

    function executeWithoutCheck(
        ArbParams calldata params
    ) external onlyAuthorized nonReentrant whenNotPaused returns (uint256 profit) {
        uint256 gasStart = gasleft();
        uint256 tradeId = totalTrades++;

        if (block.timestamp > params.deadline) revert DeadlineExpired();

        if (maxGasPrice > 0 && tx.gasprice > maxGasPrice) revert GasPriceTooHigh();

        uint256 stepCount = params.steps.length;
        if (stepCount == 0) revert NoStepsProvided();
        if (stepCount > 6) revert NoStepsProvided();

        profit = _executeFlashLoan(params);

        uint256 gasUsed = gasStart - gasleft();

        emit TradeExecuted(
            tradeId,
            params.flashToken,
            params.flashAmount,
            profit,
            uint8(stepCount),
            gasUsed
        );
    }

    function _executeFlashLoan(
        ArbParams calldata params
    ) private returns (uint256 profit) {
        _flashProfit = 0;

        bytes memory userData = abi.encode(params.steps, params.minProfit);

        if (params.flashSource == 1 && aavePool != address(0)) {
            IAaveV3Pool(aavePool).flashLoanSimple(
                address(this),
                params.flashToken,
                params.flashAmount,
                userData,
                0
            );
        } else {
            address[] memory tokens = new address[](1);
            tokens[0] = params.flashToken;
            uint256[] memory amounts = new uint256[](1);
            amounts[0] = params.flashAmount;

            IBalancerVault(balancerVault).flashLoan(
                address(this),
                tokens,
                amounts,
                userData
            );
        }

        profit = _flashProfit;
        totalProfit += profit;
    }

    function receiveFlashLoan(
        address[] memory tokens,
        uint256[] memory amounts,
        uint256[] memory feeAmounts,
        bytes memory userData
    ) external {
        if (msg.sender != balancerVault) revert InvalidCallbackCaller();

        if (_phase != ExecutionPhase.InFlashLoan) revert InvalidPhase();

        (SwapStep[] memory steps, uint256 minProfit) = abi.decode(userData, (SwapStep[], uint256));

        address flashToken = tokens[0];
        uint256 flashAmount = amounts[0];
        uint256 feeAmount = feeAmounts[0];

        uint256 finalAmount = _executeSwaps(steps, flashAmount);

        uint256 totalRepayment = flashAmount + feeAmount;
        require(finalAmount >= totalRepayment + minProfit, "Flash: insufficient profit");

        _safeTransfer(flashToken, balancerVault, totalRepayment);

        _flashProfit = finalAmount - totalRepayment;
    }

    function executeOperation(
        address asset,
        uint256 amount,
        uint256 premium,
        address initiator,
        bytes calldata params
    ) external returns (bool) {
        if (msg.sender != aavePool) revert InvalidCallbackCaller();

        require(initiator == address(this), "Aave: invalid initiator");

        if (_phase != ExecutionPhase.InFlashLoan) revert InvalidPhase();

        (SwapStep[] memory steps, uint256 minProfit) = abi.decode(params, (SwapStep[], uint256));

        uint256 finalAmount = _executeSwaps(steps, amount);

        uint256 totalRepayment = amount + premium;
        require(finalAmount >= totalRepayment + minProfit, "Aave: insufficient profit");

        IERC20(asset).approve(aavePool, totalRepayment);

        _flashProfit = finalAmount - totalRepayment;

        return true;
    }

    function _simulateRoute(
        SwapStep[] calldata steps,
        uint256 startAmount
    ) private view returns (uint256 currentAmount) {
        currentAmount = startAmount;

        for (uint256 i = 0; i < steps.length; ) {
            uint256 poolIdx = steps[i].poolIndex;
            if (poolIdx >= allPools.length) revert InvalidStepIndex();

            PoolInfo storage pool = allPools[poolIdx];
            if (!pool.active) revert PoolNotActive();

            bool zeroForOne = steps[i].zeroForOne;
            PoolType pt = pool.poolType;
            address poolAddr = pool.pool;

            if (pt == PoolType.UniswapV2) {
                currentAmount = _simulateV2Swap(poolAddr, currentAmount, zeroForOne, pool.fee);
            } else if (pt == PoolType.Solidly) {
                currentAmount = _simulateSolidlySwap(
                    poolAddr, currentAmount, zeroForOne, pool.fee,
                    pool.decimals0, pool.decimals1
                );
            } else if (pt == PoolType.UniswapV3) {
                currentAmount = _simulateV3Swap(poolAddr, currentAmount, zeroForOne, pool.fee);
            } else if (pt == PoolType.Algebra) {
                currentAmount = _simulateAlgebraSwap(poolAddr, currentAmount, zeroForOne);
            } else if (pt == PoolType.LiquidityBook) {
                currentAmount = _simulateLBSwap(poolAddr, currentAmount, zeroForOne);
            } else {
                revert InvalidPool();
            }

            require(currentAmount >= steps[i].amountOutMin, "Sim: slippage exceeded");
            unchecked { ++i; }
        }
    }

    function _simulateV2Swap(
        address poolAddr,
        uint256 amountIn,
        bool zeroForOne,
        uint24 fee
    ) private view returns (uint256) {
        (uint112 r0, uint112 r1, ) = IUniswapV2Pair(poolAddr).getReserves();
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

    function _simulateSolidlySwap(
        address poolAddr,
        uint256 amountIn,
        bool zeroForOne,
        uint24 fee,
        uint8 dec0,
        uint8 dec1
    ) private view returns (uint256) {
        (uint112 r0, uint112 r1, ) = ISolidlyPair(poolAddr).getReserves();
        bool isStable = false;
        try ISolidlyPair(poolAddr).stable() returns (bool s) {
            isStable = s;
        } catch {
            isStable = false;
        }

        uint256 reserveIn;
        uint256 reserveOut;
        uint8 decIn;
        uint8 decOut;

        if (zeroForOne) {
            reserveIn = uint256(r0);
            reserveOut = uint256(r1);
            decIn = dec0;
            decOut = dec1;
        } else {
            reserveIn = uint256(r1);
            reserveOut = uint256(r0);
            decIn = dec1;
            decOut = dec0;
        }

        uint256 feeBps = uint256(fee);
        if (feeBps == 0) {
            try ISolidlyPair(poolAddr).fee() returns (uint256 actualFee) {
                feeBps = actualFee;
                if (feeBps == 0) feeBps = 30;
            } catch {
                feeBps = 30;
            }
        }

        if (isStable) {
            return getSolidlyStableAmountOut(amountIn, reserveIn, reserveOut, decIn, decOut, feeBps);
        }
        return getV2AmountOut(amountIn, reserveIn, reserveOut, feeBps);
    }

    function _simulateV3Swap(
        address poolAddr,
        uint256 amountIn,
        bool zeroForOne,
        uint24 fee
    ) private view returns (uint256) {
        (uint160 sqrtPriceX96, , , , , , ) = IUniswapV3Pool(poolAddr).slot0();
        uint128 liq = IUniswapV3Pool(poolAddr).liquidity();
        return getV3AmountOut(amountIn, sqrtPriceX96, liq, fee, zeroForOne);
    }

    function _simulateAlgebraSwap(
        address poolAddr,
        uint256 amountIn,
        bool zeroForOne
    ) private view returns (uint256) {
        (uint160 sqrtPriceX96, , uint16 dynamicFee, , , , ) = IAlgebraPool(poolAddr).globalState();
        uint128 liq = IAlgebraPool(poolAddr).liquidity();

        return getV3AmountOut(amountIn, sqrtPriceX96, liq, uint24(dynamicFee), zeroForOne);
    }

    function _simulateLBSwap(
        address poolAddr,
        uint256 amountIn,
        bool swapForY
    ) private view returns (uint256) {
        (uint256 rx, uint256 ry, uint256 aid) = ILBPair(poolAddr).getReservesAndId();
        uint16 bs = ILBPair(poolAddr).getBinStep();
        return getLBAmountOut(amountIn, rx, ry, aid, bs, swapForY);
    }

    function _executeSwaps(
        SwapStep[] memory steps,
        uint256 startAmount
    ) private returns (uint256 finalAmount) {
        uint256 currentAmount = startAmount;

        for (uint256 i = 0; i < steps.length; ) {
            uint256 poolIdx = steps[i].poolIndex;
            if (poolIdx >= allPools.length) revert InvalidStepIndex();

            PoolInfo storage pool = allPools[poolIdx];
            if (!pool.active) revert PoolNotActive();

            bool zeroForOne = steps[i].zeroForOne;
            PoolType pt = pool.poolType;
            address poolAddr = pool.pool;

            address tokenIn = zeroForOne ? pool.token0 : pool.token1;
            address tokenOut = zeroForOne ? pool.token1 : pool.token0;

            uint256 balanceBefore = IERC20(tokenOut).balanceOf(address(this));

            if (pt == PoolType.UniswapV2) {
                _swapV2(poolAddr, currentAmount, zeroForOne, tokenIn, pool.fee);
            } else if (pt == PoolType.UniswapV3) {
                _swapV3(poolAddr, currentAmount, zeroForOne, tokenIn);
            } else if (pt == PoolType.Solidly) {
                _swapSolidly(poolAddr, currentAmount, zeroForOne, tokenIn, pool.fee, pool.decimals0, pool.decimals1);
            } else if (pt == PoolType.Algebra) {
                _swapAlgebra(poolAddr, currentAmount, zeroForOne, tokenIn);
            } else if (pt == PoolType.LiquidityBook) {
                _swapLB(poolAddr, currentAmount, zeroForOne, tokenIn);
            } else {
                revert InvalidPool();
            }

            uint256 balanceAfter = IERC20(tokenOut).balanceOf(address(this));
            currentAmount = balanceAfter - balanceBefore;

            require(currentAmount >= steps[i].amountOutMin, "Swap: slippage exceeded");

            unchecked { ++i; }
        }

        finalAmount = currentAmount;
    }

    function _swapV2(
        address pair,
        uint256 amountIn,
        bool zeroForOne,
        address tokenIn,
        uint24 fee
    ) private {
        (uint112 r0, uint112 r1, ) = IUniswapV2Pair(pair).getReserves();
        uint256 reserveIn;
        uint256 reserveOut;

        if (zeroForOne) {
            reserveIn = uint256(r0);
            reserveOut = uint256(r1);
        } else {
            reserveIn = uint256(r1);
            reserveOut = uint256(r0);
        }

        uint256 amountOut = getV2AmountOut(amountIn, reserveIn, reserveOut, uint256(fee));
        require(amountOut > 0, "V2: zero output");

        _safeTransfer(tokenIn, pair, amountIn);

        uint256 amount0Out = zeroForOne ? uint256(0) : amountOut;
        uint256 amount1Out = zeroForOne ? amountOut : uint256(0);

        IUniswapV2Pair(pair).swap(amount0Out, amount1Out, address(this), "");
    }

    function _swapV3(
        address pool,
        uint256 amountIn,
        bool zeroForOne,
        address tokenIn
    ) private {
        uint160 sqrtPriceLimitX96 = zeroForOne
            ? MIN_SQRT_RATIO + 1
            : MAX_SQRT_RATIO - 1;

        bytes memory callbackData = abi.encode(tokenIn, amountIn);

        IUniswapV3Pool(pool).swap(
            address(this),
            zeroForOne,
            int256(amountIn),
            sqrtPriceLimitX96,
            callbackData
        );
    }

    function _swapSolidly(
        address pair,
        uint256 amountIn,
        bool zeroForOne,
        address tokenIn,
        uint24 fee,
        uint8 dec0,
        uint8 dec1
    ) private {
        (uint112 r0, uint112 r1, ) = ISolidlyPair(pair).getReserves();
        bool isStable = false;
        try ISolidlyPair(pair).stable() returns (bool s) {
            isStable = s;
        } catch {
            isStable = false;
        }

        uint256 reserveIn;
        uint256 reserveOut;
        uint8 decIn;
        uint8 decOut;

        if (zeroForOne) {
            reserveIn = uint256(r0);
            reserveOut = uint256(r1);
            decIn = dec0;
            decOut = dec1;
        } else {
            reserveIn = uint256(r1);
            reserveOut = uint256(r0);
            decIn = dec1;
            decOut = dec0;
        }

        uint256 feeBps = uint256(fee);
        if (feeBps == 0) {
            try ISolidlyPair(pair).fee() returns (uint256 actualFee) {
                feeBps = actualFee;
                if (feeBps == 0) feeBps = 30;
            } catch {
                feeBps = 30;
            }
        }

        uint256 amountOut;
        if (isStable) {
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

    function _swapAlgebra(
        address pool,
        uint256 amountIn,
        bool zeroForOne,
        address tokenIn
    ) private {
        (uint160 currentSqrtPrice, , uint16 currentFee, , , , ) = IAlgebraPool(pool).globalState();
        require(currentSqrtPrice > 0, "Algebra: zero sqrtPrice");
        require(currentFee <= 10000, "Algebra: fee too high");

        uint160 sqrtPriceLimitX96 = zeroForOne
            ? MIN_SQRT_RATIO + 1
            : MAX_SQRT_RATIO - 1;

        bytes memory callbackData = abi.encode(tokenIn, amountIn);

        IAlgebraPool(pool).swap(
            address(this),
            zeroForOne,
            int256(amountIn),
            sqrtPriceLimitX96,
            callbackData
        );
    }

    function _swapLB(
        address pair,
        uint256 amountIn,
        bool swapForY,
        address tokenIn
    ) private {
        _safeTransfer(tokenIn, pair, amountIn);

        ILBPair(pair).swap(swapForY, address(this));
    }

    function uniswapV3SwapCallback(
        int256 amount0Delta,
        int256 amount1Delta,
        bytes calldata data
    ) external {
        _verifyV3Callback(msg.sender);

        (address tokenIn, ) = abi.decode(data, (address, uint256));

        uint256 amountOwed;
        if (amount0Delta > 0) {
            amountOwed = uint256(amount0Delta);
        } else if (amount1Delta > 0) {
            amountOwed = uint256(amount1Delta);
        } else {
            return;
        }

        _safeTransfer(tokenIn, msg.sender, amountOwed);
    }

    function pancakeV3SwapCallback(
        int256 amount0Delta,
        int256 amount1Delta,
        bytes calldata data
    ) external {
        _verifyV3Callback(msg.sender);
        (address tokenIn, ) = abi.decode(data, (address, uint256));
        uint256 amountOwed;
        if (amount0Delta > 0) {
            amountOwed = uint256(amount0Delta);
        } else if (amount1Delta > 0) {
            amountOwed = uint256(amount1Delta);
        } else {
            return;
        }
        _safeTransfer(tokenIn, msg.sender, amountOwed);
    }

    function algebraSwapCallback(
        int256 amount0Delta,
        int256 amount1Delta,
        bytes calldata data
    ) external {
        _verifyV3Callback(msg.sender);

        (address tokenIn, ) = abi.decode(data, (address, uint256));

        uint256 amountOwed;
        if (amount0Delta > 0) {
            amountOwed = uint256(amount0Delta);
        } else if (amount1Delta > 0) {
            amountOwed = uint256(amount1Delta);
        } else {
            return;
        }

        _safeTransfer(tokenIn, msg.sender, amountOwed);
    }

    function _verifyV3Callback(address pool) private view {
        try IUniswapV3Pool(pool).factory() returns (address f) {
            if (!approvedV3Factories[f]) revert InvalidCallbackCaller();

            try IUniswapV3Pool(pool).token0() returns (address t0) {
                try IUniswapV3Pool(pool).token1() returns (address t1) {
                    try IUniswapV3Pool(pool).fee() returns (uint24 poolFee) {
                        try IUniswapV3Factory(f).getPool(t0, t1, poolFee) returns (address realPool) {
                            if (realPool != pool) revert InvalidCallbackCaller();
                            return;
                        } catch {
                            try IAlgebraFactory(f).poolByPair(t0, t1) returns (address realPool2) {
                                if (realPool2 != pool) revert InvalidCallbackCaller();
                                return;
                            } catch {
                                revert InvalidCallbackCaller();
                            }
                        }
                    } catch {
                        try IAlgebraFactory(f).poolByPair(t0, t1) returns (address realPool3) {
                            if (realPool3 != pool) revert InvalidCallbackCaller();
                            return;
                        } catch {
                            revert InvalidCallbackCaller();
                        }
                    }
                } catch {
                    revert InvalidCallbackCaller();
                }
            } catch {
                revert InvalidCallbackCaller();
            }
        } catch {
            revert InvalidCallbackCaller();
        }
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

    function setBalancerVault(address _vault) external onlyOwner {
        if (_vault == address(0)) revert InvalidAddress();
        address oldVault = balancerVault;
        balancerVault = _vault;
        emit BalancerVaultUpdated(oldVault, _vault);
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

    function setMaxGasPrice(uint256 _maxGasPrice) external onlyOwner {
        maxGasPrice = _maxGasPrice;
    }

    function setMinProfitWei(uint256 _minProfitWei) external onlyOwner {
        minProfitWei = _minProfitWei;
    }

    function pause() external onlyOwner {
        paused = true;
        emit Paused(msg.sender);
    }

    function unpause() external onlyOwner {
        paused = false;
        emit Unpaused(msg.sender);
    }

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

    function withdrawETH() external onlyOwner {
        uint256 balance = address(this).balance;
        require(balance > 0, "No ETH balance");

        (bool success, ) = owner.call{value: balance}("");
        require(success, "ETH transfer failed");
    }

    function getPoolBatch(
        uint256[] calldata indices
    ) external view returns (PoolInfo[] memory infos) {
        uint256 len = indices.length;
        infos = new PoolInfo[](len);
        for (uint256 i = 0; i < len; ) {
            uint256 idx = indices[i];
            if (idx < allPools.length) {
                infos[i] = allPools[idx];
            }
            unchecked { ++i; }
        }
    }

    function getPairKeys(
        uint256 offset,
        uint256 limit
    ) external view returns (bytes32[] memory keys, uint256 total) {
        total = _allPairKeys.length;
        if (offset >= total) {
            keys = new bytes32[](0);
            return (keys, total);
        }

        uint256 end = offset + limit;
        if (end > total) end = total;
        uint256 resultLen = end - offset;

        keys = new bytes32[](resultLen);
        for (uint256 i = 0; i < resultLen; ) {
            keys[i] = _allPairKeys[offset + i];
            unchecked { ++i; }
        }
    }

    function isPoolActive(
        uint256 index
    ) external view returns (bool active, address pool, PoolType poolType) {
        if (index >= allPools.length) {
            return (false, address(0), PoolType.UniswapV2);
        }
        PoolInfo storage info = allPools[index];
        return (info.active, info.pool, info.poolType);
    }

    function simulateRoute(
        SwapStep[] calldata steps,
        uint256 startAmount
    ) external view returns (uint256 expectedOutput) {
        return _simulateRoute(steps, startAmount);
    }

    function reactivatePool(uint256 index) external onlyOwner {
        if (index >= allPools.length) revert InvalidPool();
        allPools[index].active = true;
    }

    function updatePoolFee(uint256 index, uint24 newFee) external onlyOwner {
        if (index >= allPools.length) revert InvalidPool();
        allPools[index].fee = newFee;
    }

    receive() external payable {}

    fallback() external payable {}
}
