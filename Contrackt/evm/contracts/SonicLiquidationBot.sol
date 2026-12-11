// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.19;

interface IERC20 {
    function balanceOf(address) external view returns (uint256);
    function transfer(address to, uint256 amount) external returns (bool);
    function approve(address spender, uint256 amount) external returns (bool);
    function transferFrom(address from, address to, uint256 amount) external returns (bool);
    function allowance(address owner, address spender) external view returns (uint256);
}

interface IVToken {
    function liquidateBorrow(address borrower, uint256 repayAmount, address vTokenCollateral) external returns (uint256);
    function redeem(uint256 redeemTokens) external returns (uint256);
    function redeemUnderlying(uint256 redeemAmount) external returns (uint256);
    function balanceOf(address) external view returns (uint256);
    function underlying() external view returns (address);
}

interface IVBNBToken {
    function liquidateBorrow(address borrower, address vTokenCollateral) external payable;
    function redeem(uint256 redeemTokens) external returns (uint256);
    function balanceOf(address) external view returns (uint256);
}

interface IAaveV3Pool {
    function flashLoanSimple(
        address receiverAddress, address asset, uint256 amount,
        bytes calldata params, uint16 referralCode
    ) external;
    function liquidationCall(
        address collateralAsset, address debtAsset, address user,
        uint256 debtToCover, bool receiveAToken
    ) external;
}

interface IAaveV2Pool {
    function flashLoan(
        address receiverAddress, address[] calldata assets, uint256[] calldata amounts,
        uint256[] calldata modes, address onBehalfOf, bytes calldata params, uint16 referralCode
    ) external;
}

interface IBalancerVault {
    function flashLoan(
        address recipient,
        address[] calldata tokens,
        uint256[] calldata amounts,
        bytes calldata userData
    ) external;
}

interface IUniswapV2Pair {
    function getReserves() external view returns (uint112 reserve0, uint112 reserve1, uint32 blockTimestampLast);
    function swap(uint256 amount0Out, uint256 amount1Out, address to, bytes calldata data) external;
    function token0() external view returns (address);
    function token1() external view returns (address);
}

interface IUniswapV3Pool {
    function flash(address recipient, uint256 amount0, uint256 amount1, bytes calldata data) external;
    function swap(
        address recipient, bool zeroForOne, int256 amountSpecified,
        uint160 sqrtPriceLimitX96, bytes calldata data
    ) external returns (int256 amount0, int256 amount1);
    function token0() external view returns (address);
    function token1() external view returns (address);
    function fee() external view returns (uint24);
    function factory() external view returns (address);
}

interface IWETH {
    function deposit() external payable;
    function withdraw(uint256) external;
}

interface IPyth {
    function updatePriceFeeds(bytes[] calldata updateData) external payable;
    function getUpdateFee(bytes[] calldata updateData) external view returns (uint256 feeAmount);
}

enum LiqProtocol {
    Venus,
    AaveV3,
    Benqi
}

enum LiqFlashSource {
    AAVE_V3,
    PCS_V3,
    AAVE_V2,
    DEX_V2,
    BALANCER
}

enum ExecutionPhase {
    Idle,
    InFlashLoan
}

struct LiquidationParams {
    uint8    protocol;
    address  borrower;
    address  debtToken;
    address  debtMarket;
    uint256  repayAmount;
    address  collateralMarket;
    address  collateralToken;
    address  dexPool;
    bool     collateralZeroForOne;
    uint256  dexFeeBps;
    uint256  minProfit;
    uint256  deadline;
    uint8    flashSource;
    address  flashPool;
}

contract SonicLiquidationBot {
    address public owner;
    address public pendingOwner;
    address public brain;

    bool public paused;
    ExecutionPhase private _phase;

    address public aavePool;
    address public venusComptroller;
    address public benqiComptroller;

    mapping(address => bool) public approvedV3Factories;

    address public wrappedNative;

    address public pythOracle;

    uint256 private _flashProfit;
    address private _flashLoanPool;
    bool    private _multiHop;

    address private _v3SwapTokenIn;
    uint256 private _v3SwapAmountIn;

    uint256 public totalLiquidations;
    uint256 public totalProfit;
    uint256 public totalReverts;

    event LiquidationExecuted(
        address indexed borrower,
        uint8 protocol,
        address debtToken,
        address collateralToken,
        uint256 repayAmount,
        uint256 profit,
        uint256 gasUsed
    );
    event LiquidationFailed(address indexed borrower, string reason);
    event OwnershipTransferred(address indexed previousOwner, address indexed newOwner);
    event BrainUpdated(address indexed oldBrain, address indexed newBrain);
    event AavePoolUpdated(address indexed oldPool, address indexed newPool);
    event Paused(address indexed account);
    event Unpaused(address indexed account);

    error Unauthorized();
    error ContractPaused();
    error ReentrantCall();
    error DeadlineExpired();
    error InsufficientProfit(uint256 actual, uint256 required);
    error InvalidAddress();
    error TransferFailed();
    error LiquidationCallFailed(uint256 errorCode);
    error RedeemFailed(uint256 errorCode);
    error InvalidFlashSource();
    error InvalidCallbackCaller();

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

    constructor(address _brain, address _wrappedNative) {
        require(_brain != address(0), "Invalid brain");
        require(_wrappedNative != address(0), "Invalid wrapped native");
        owner = msg.sender;
        brain = _brain;
        wrappedNative = _wrappedNative;
        _phase = ExecutionPhase.Idle;
    }

    receive() external payable {}

    function executeLiquidation(
        LiquidationParams calldata params
    ) external onlyAuthorized nonReentrant whenNotPaused returns (uint256 profit) {
        if (block.timestamp > params.deadline) revert DeadlineExpired();

        uint256 gasStart = gasleft();

        _multiHop = false;

        bytes memory cbData = abi.encode(params);

        _dispatchFlashLoan(params, cbData);

        profit = _flashProfit;
        if (profit < params.minProfit) {
            revert InsufficientProfit(profit, params.minProfit);
        }

        totalLiquidations++;
        totalProfit += profit;

        emit LiquidationExecuted(
            params.borrower,
            params.protocol,
            params.debtToken,
            params.collateralToken,
            params.repayAmount,
            profit,
            gasStart - gasleft()
        );

        _flashLoanPool = address(0);

        return profit;
    }

    function executeLiquidationMultiHop(
        LiquidationParams calldata params,
        address[] calldata swapPath,
        address[] calldata swapPools,
        uint256[] calldata swapFeeBps,
        bool[] calldata swapIsV3
    ) external onlyAuthorized nonReentrant whenNotPaused returns (uint256 profit) {
        if (block.timestamp > params.deadline) revert DeadlineExpired();
        require(swapPath.length >= 2 && swapPath.length <= 4, "path: 2-4 tokens");
        require(swapPools.length == swapPath.length - 1, "pools mismatch");
        require(swapFeeBps.length == swapPools.length, "fees mismatch");
        require(swapIsV3.length == swapPools.length, "isV3 mismatch");
        require(swapPath[0] == params.collateralToken, "path[0] != collateral");
        require(swapPath[swapPath.length - 1] == params.debtToken, "path[-1] != debt");

        uint256 gasStart = gasleft();

        _multiHop = true;

        bytes memory cbData = abi.encode(params, swapPath, swapPools, swapFeeBps, swapIsV3);

        _dispatchFlashLoan(params, cbData);

        _multiHop = false;

        profit = _flashProfit;
        if (profit < params.minProfit) {
            revert InsufficientProfit(profit, params.minProfit);
        }

        totalLiquidations++;
        totalProfit += profit;

        emit LiquidationExecuted(
            params.borrower,
            params.protocol,
            params.debtToken,
            params.collateralToken,
            params.repayAmount,
            profit,
            gasStart - gasleft()
        );

        _flashLoanPool = address(0);

        return profit;
    }

    function executeLiquidationWithPyth(
        LiquidationParams calldata params,
        bytes[] calldata pythUpdateData
    ) external payable onlyAuthorized nonReentrant whenNotPaused returns (uint256 profit) {
        if (block.timestamp > params.deadline) revert DeadlineExpired();

        _updatePythPrices(pythUpdateData);

        uint256 gasStart = gasleft();
        _multiHop = false;

        bytes memory cbData = abi.encode(params);
        _dispatchFlashLoan(params, cbData);

        profit = _flashProfit;
        if (profit < params.minProfit) {
            revert InsufficientProfit(profit, params.minProfit);
        }

        totalLiquidations++;
        totalProfit += profit;
        emit LiquidationExecuted(
            params.borrower, params.protocol, params.debtToken,
            params.collateralToken, params.repayAmount, profit, gasStart - gasleft()
        );
        _flashLoanPool = address(0);

        if (address(this).balance > 0) {
            (bool ok,) = msg.sender.call{value: address(this).balance}("");
            require(ok, "Refund failed");
        }
        return profit;
    }

    function executeLiquidationMultiHopWithPyth(
        LiquidationParams calldata params,
        address[] calldata swapPath,
        address[] calldata swapPools,
        uint256[] calldata swapFeeBps,
        bool[] calldata swapIsV3,
        bytes[] calldata pythUpdateData
    ) external payable onlyAuthorized nonReentrant whenNotPaused returns (uint256 profit) {
        if (block.timestamp > params.deadline) revert DeadlineExpired();
        require(swapPath.length >= 2 && swapPath.length <= 4, "path: 2-4 tokens");
        require(swapPools.length == swapPath.length - 1, "pools mismatch");
        require(swapFeeBps.length == swapPools.length, "fees mismatch");
        require(swapIsV3.length == swapPools.length, "isV3 mismatch");
        require(swapPath[0] == params.collateralToken, "path[0] != collateral");
        require(swapPath[swapPath.length - 1] == params.debtToken, "path[-1] != debt");

        _updatePythPrices(pythUpdateData);

        uint256 gasStart = gasleft();
        _multiHop = true;

        bytes memory cbData = abi.encode(params, swapPath, swapPools, swapFeeBps, swapIsV3);
        _dispatchFlashLoan(params, cbData);
        _multiHop = false;

        profit = _flashProfit;
        if (profit < params.minProfit) {
            revert InsufficientProfit(profit, params.minProfit);
        }

        totalLiquidations++;
        totalProfit += profit;
        emit LiquidationExecuted(
            params.borrower, params.protocol, params.debtToken,
            params.collateralToken, params.repayAmount, profit, gasStart - gasleft()
        );
        _flashLoanPool = address(0);

        if (address(this).balance > 0) {
            (bool ok,) = msg.sender.call{value: address(this).balance}("");
            require(ok, "Refund failed");
        }
        return profit;
    }

    function _updatePythPrices(bytes[] calldata pythUpdateData) internal {
        if (pythUpdateData.length == 0 || pythOracle == address(0)) return;
        uint256 fee = IPyth(pythOracle).getUpdateFee(pythUpdateData);
        require(address(this).balance >= fee, "Insufficient msg.value for Pyth fee");
        IPyth(pythOracle).updatePriceFeeds{value: fee}(pythUpdateData);
    }

    function _dispatchFlashLoan(
        LiquidationParams calldata params,
        bytes memory cbData
    ) internal {
        _flashLoanPool = params.flashPool;
        _flashProfit = 0;

        if (params.flashSource == uint8(LiqFlashSource.AAVE_V3)) {
            IAaveV3Pool(params.flashPool).flashLoanSimple(
                address(this),
                params.debtToken,
                params.repayAmount,
                cbData,
                0
            );
        } else if (params.flashSource == uint8(LiqFlashSource.PCS_V3)) {
            IUniswapV3Pool pool = IUniswapV3Pool(params.flashPool);
            address t0 = pool.token0();
            uint256 amount0;
            uint256 amount1;
            if (params.debtToken == t0) {
                amount0 = params.repayAmount;
            } else {
                amount1 = params.repayAmount;
            }
            pool.flash(address(this), amount0, amount1, cbData);
        } else if (params.flashSource == uint8(LiqFlashSource.AAVE_V2)) {
            address[] memory assets = new address[](1);
            assets[0] = params.debtToken;
            uint256[] memory amounts = new uint256[](1);
            amounts[0] = params.repayAmount;
            uint256[] memory modes = new uint256[](1);
            modes[0] = 0;
            IAaveV2Pool(params.flashPool).flashLoan(
                address(this),
                assets,
                amounts,
                modes,
                address(this),
                cbData,
                0
            );
        } else if (params.flashSource == uint8(LiqFlashSource.DEX_V2)) {
            IUniswapV2Pair pair = IUniswapV2Pair(params.flashPool);
            address t0 = pair.token0();
            uint256 amount0Out;
            uint256 amount1Out;
            if (params.debtToken == t0) {
                amount0Out = params.repayAmount;
            } else {
                amount1Out = params.repayAmount;
            }
            pair.swap(amount0Out, amount1Out, address(this), cbData);
        } else if (params.flashSource == uint8(LiqFlashSource.BALANCER)) {
            address[] memory tokens = new address[](1);
            tokens[0] = params.debtToken;
            uint256[] memory amounts = new uint256[](1);
            amounts[0] = params.repayAmount;
            IBalancerVault(params.flashPool).flashLoan(
                address(this),
                tokens,
                amounts,
                cbData
            );
        } else {
            revert InvalidFlashSource();
        }
    }

    function executeOperation(
        address asset,
        uint256 amount,
        uint256 premium,
        address initiator,
        bytes calldata params
    ) external returns (bool) {
        if (msg.sender != _flashLoanPool) revert InvalidCallbackCaller();
        if (initiator != address(this)) revert InvalidCallbackCaller();
        require(_phase == ExecutionPhase.InFlashLoan, "Not in flash");

        LiquidationParams memory p = abi.decode(params, (LiquidationParams));

        uint256 collateralReceived = _executeLiquidation(p);

        uint256 debtTokenReceived = _sellCollateralDispatch(p, collateralReceived, params);

        uint256 totalOwed = amount + premium;
        require(debtTokenReceived >= totalOwed, "Flash loan repay shortfall");

        _safeApprove(asset, msg.sender, totalOwed);

        _flashProfit = debtTokenReceived - totalOwed;

        return true;
    }

    function uniswapV3FlashCallback(
        uint256 fee0,
        uint256 fee1,
        bytes calldata data
    ) external {
        _v3FlashCallback(fee0, fee1, data);
    }

    function pancakeV3FlashCallback(
        uint256 fee0,
        uint256 fee1,
        bytes calldata data
    ) external {
        _v3FlashCallback(fee0, fee1, data);
    }

    function _v3FlashCallback(
        uint256 fee0,
        uint256 fee1,
        bytes calldata data
    ) internal {
        if (msg.sender != _flashLoanPool) revert InvalidCallbackCaller();
        require(_phase == ExecutionPhase.InFlashLoan, "Not in flash");

        address factory = IUniswapV3Pool(msg.sender).factory();
        if (!approvedV3Factories[factory]) revert InvalidCallbackCaller();

        LiquidationParams memory p = abi.decode(data, (LiquidationParams));

        uint256 collateralReceived = _executeLiquidation(p);
        uint256 debtTokenReceived = _sellCollateralDispatch(p, collateralReceived, data);

        uint256 fee = fee0 > 0 ? fee0 : fee1;
        uint256 totalOwed = p.repayAmount + fee;
        require(debtTokenReceived >= totalOwed, "Flash loan repay shortfall");

        _safeTransfer(p.debtToken, msg.sender, totalOwed);

        _flashProfit = debtTokenReceived - totalOwed;
    }

    function executeOperation(
        address[] calldata assets,
        uint256[] calldata amounts,
        uint256[] calldata premiums,
        address initiator,
        bytes calldata params
    ) external returns (bool) {
        if (msg.sender != _flashLoanPool) revert InvalidCallbackCaller();
        if (initiator != address(this)) revert InvalidCallbackCaller();
        require(_phase == ExecutionPhase.InFlashLoan, "Not in flash");

        address asset = assets[0];
        uint256 amount = amounts[0];
        uint256 premium = premiums[0];

        LiquidationParams memory p = abi.decode(params, (LiquidationParams));

        uint256 collateralReceived = _executeLiquidation(p);
        uint256 debtTokenReceived = _sellCollateralDispatch(p, collateralReceived, params);

        uint256 totalOwed = amount + premium;
        require(debtTokenReceived >= totalOwed, "Flash loan repay shortfall");

        _safeApprove(asset, msg.sender, totalOwed);

        _flashProfit = debtTokenReceived - totalOwed;

        return true;
    }

    function receiveFlashLoan(
        IERC20[] calldata tokens,
        uint256[] calldata amounts,
        uint256[] calldata feeAmounts,
        bytes calldata userData
    ) external {
        if (msg.sender != _flashLoanPool) revert InvalidCallbackCaller();
        require(_phase == ExecutionPhase.InFlashLoan, "Not in flash");

        address token = address(tokens[0]);
        uint256 amount = amounts[0];
        uint256 fee = feeAmounts[0];

        LiquidationParams memory p;
        if (_multiHop) {
            (p,,,,) = abi.decode(userData, (LiquidationParams, address[], address[], uint256[], bool[]));
        } else {
            p = abi.decode(userData, (LiquidationParams));
        }

        uint256 collateralReceived = _executeLiquidation(p);
        uint256 debtTokenReceived;
        if (_multiHop) {
            (, address[] memory path, address[] memory pools, uint256[] memory fees, bool[] memory isV3) =
                abi.decode(userData, (LiquidationParams, address[], address[], uint256[], bool[]));
            debtTokenReceived = _sellCollateralMultiHop(collateralReceived, path, pools, fees, isV3);
        } else if (p.dexFeeBps > 1_000_000) {
            debtTokenReceived = _sellCollateralV3(
                p.collateralToken, p.debtToken, collateralReceived,
                p.dexPool, p.collateralZeroForOne
            );
        } else {
            debtTokenReceived = _sellCollateral(
                p.collateralToken, p.debtToken, collateralReceived,
                p.dexPool, p.collateralZeroForOne, p.dexFeeBps
            );
        }

        uint256 totalOwed = amount + fee;
        require(debtTokenReceived >= totalOwed, "Balancer flash repay shortfall");

        _safeTransfer(token, msg.sender, totalOwed);

        _flashProfit = debtTokenReceived - totalOwed;
    }

    function uniswapV2Call(address sender, uint256 amount0, uint256 amount1, bytes calldata data) external {
        _dexFlashCallback(sender, amount0, amount1, data);
    }

    function pancakeCall(address sender, uint256 amount0, uint256 amount1, bytes calldata data) external {
        _dexFlashCallback(sender, amount0, amount1, data);
    }

    function BiswapCall(address sender, uint256 amount0, uint256 amount1, bytes calldata data) external {
        _dexFlashCallback(sender, amount0, amount1, data);
    }

    function pangolinCall(address sender, uint256 amount0, uint256 amount1, bytes calldata data) external {
        _dexFlashCallback(sender, amount0, amount1, data);
    }

    function _dexFlashCallback(
        address sender,
        uint256 amount0,
        uint256 amount1,
        bytes calldata data
    ) internal {
        if (msg.sender != _flashLoanPool) revert InvalidCallbackCaller();

        if (sender != address(this)) revert InvalidCallbackCaller();
        require(_phase == ExecutionPhase.InFlashLoan, "Not in flash");

        LiquidationParams memory p = abi.decode(data, (LiquidationParams));

        require(p.dexFeeBps < 10000, "Fee >= 100%");

        uint256 flashAmount = amount0 > 0 ? amount0 : amount1;

        uint256 collateralReceived = _executeLiquidation(p);
        uint256 debtTokenReceived = _sellCollateralDispatch(p, collateralReceived, data);

        uint256 repayAmount = (flashAmount * 10000) / (10000 - p.dexFeeBps) + 1;
        require(debtTokenReceived >= repayAmount, "DEX flash repay shortfall");

        _safeTransfer(p.debtToken, msg.sender, repayAmount);

        _flashProfit = debtTokenReceived - repayAmount;
    }

    function _executeLiquidation(
        LiquidationParams memory p
    ) internal returns (uint256 collateralReceived) {
        if (p.protocol == uint8(LiqProtocol.Venus) || p.protocol == uint8(LiqProtocol.Benqi)) {
            return _liquidateCompoundFork(p);
        } else if (p.protocol == uint8(LiqProtocol.AaveV3)) {
            return _liquidateAaveV3(p);
        }
        revert("Invalid protocol");
    }

    function _liquidateCompoundFork(
        LiquidationParams memory p
    ) internal returns (uint256 collateralReceived) {
        uint256 vTokenBefore = IVToken(p.collateralMarket).balanceOf(address(this));

        if (p.debtToken == wrappedNative) {
            IWETH(wrappedNative).withdraw(p.repayAmount);
            IVBNBToken(p.debtMarket).liquidateBorrow{value: p.repayAmount}(
                p.borrower,
                p.collateralMarket
            );
        } else {
            _safeApprove(p.debtToken, p.debtMarket, p.repayAmount);
            uint256 err = IVToken(p.debtMarket).liquidateBorrow(
                p.borrower,
                p.repayAmount,
                p.collateralMarket
            );
            if (err != 0) revert LiquidationCallFailed(err);
        }

        uint256 vTokenAfter = IVToken(p.collateralMarket).balanceOf(address(this));
        uint256 vTokensReceived = vTokenAfter - vTokenBefore;
        require(vTokensReceived > 0, "No vTokens received");

        uint256 collBefore = IERC20(p.collateralToken).balanceOf(address(this));
        uint256 redeemErr = IVToken(p.collateralMarket).redeem(vTokensReceived);
        if (redeemErr != 0) revert RedeemFailed(redeemErr);

        collateralReceived = IERC20(p.collateralToken).balanceOf(address(this)) - collBefore;

        if (p.collateralToken == wrappedNative && address(this).balance > 0) {
            uint256 nativeBalance = address(this).balance;
            IWETH(wrappedNative).deposit{value: nativeBalance}();
            collateralReceived += nativeBalance;
        }

        return collateralReceived;
    }

    function _liquidateAaveV3(
        LiquidationParams memory p
    ) internal returns (uint256 collateralReceived) {
        _safeApprove(p.debtToken, aavePool, p.repayAmount);

        uint256 collBefore = IERC20(p.collateralToken).balanceOf(address(this));

        IAaveV3Pool(aavePool).liquidationCall(
            p.collateralToken,
            p.debtToken,
            p.borrower,
            p.repayAmount,
            false
        );

        collateralReceived = IERC20(p.collateralToken).balanceOf(address(this)) - collBefore;
        require(collateralReceived > 0, "No collateral received from Aave");

        return collateralReceived;
    }

    function _sellCollateral(
        address collateralToken,
        address debtToken,
        uint256 collateralAmount,
        address dexPool,
        bool collateralZeroForOne,
        uint256 feeBps
    ) internal returns (uint256 debtReceived) {
        if (collateralToken == debtToken) {
            return collateralAmount;
        }

        (uint112 reserve0, uint112 reserve1,) = IUniswapV2Pair(dexPool).getReserves();

        uint256 reserveIn;
        uint256 reserveOut;

        if (collateralZeroForOne) {
            reserveIn = uint256(reserve0);
            reserveOut = uint256(reserve1);
        } else {
            reserveIn = uint256(reserve1);
            reserveOut = uint256(reserve0);
        }

        uint256 amountOut = _getV2AmountOut(collateralAmount, reserveIn, reserveOut, feeBps);
        require(amountOut > 0, "DEX swap zero output");

        _safeTransfer(collateralToken, dexPool, collateralAmount);

        uint256 debtBefore = IERC20(debtToken).balanceOf(address(this));
        if (collateralZeroForOne) {
            IUniswapV2Pair(dexPool).swap(0, amountOut, address(this), "");
        } else {
            IUniswapV2Pair(dexPool).swap(amountOut, 0, address(this), "");
        }

        debtReceived = IERC20(debtToken).balanceOf(address(this)) - debtBefore;
        return debtReceived;
    }

    function _sellCollateralDispatch(
        LiquidationParams memory p,
        uint256 collateralAmount,
        bytes calldata cbData
    ) internal returns (uint256 debtReceived) {
        if (_multiHop) {
            (, address[] memory path, address[] memory pools, uint256[] memory fees, bool[] memory isV3) =
                abi.decode(cbData, (LiquidationParams, address[], address[], uint256[], bool[]));
            debtReceived = _sellCollateralMultiHop(collateralAmount, path, pools, fees, isV3);
        } else if (p.dexFeeBps > 1_000_000) {
            debtReceived = _sellCollateralV3(
                p.collateralToken, p.debtToken, collateralAmount,
                p.dexPool, p.collateralZeroForOne
            );
        } else {
            debtReceived = _sellCollateral(
                p.collateralToken, p.debtToken, collateralAmount,
                p.dexPool, p.collateralZeroForOne, p.dexFeeBps
            );
        }
    }

    function _sellCollateralMultiHop(
        uint256 collateralAmount,
        address[] memory path,
        address[] memory pools,
        uint256[] memory feeBps,
        bool[] memory isV3
    ) internal returns (uint256 amountOut) {
        uint256 amountIn = collateralAmount;

        for (uint256 i = 0; i < pools.length; i++) {
            address tokenIn = path[i];
            address tokenOut = path[i + 1];
            address pool = pools[i];
            bool zeroForOne = tokenIn < tokenOut;

            if (isV3.length > i && isV3[i]) {
                amountOut = _sellCollateralV3(tokenIn, tokenOut, amountIn, pool, zeroForOne);
            } else {
                (uint112 reserve0, uint112 reserve1,) = IUniswapV2Pair(pool).getReserves();
                uint256 reserveIn;
                uint256 reserveOut;
                if (zeroForOne) {
                    reserveIn = uint256(reserve0);
                    reserveOut = uint256(reserve1);
                } else {
                    reserveIn = uint256(reserve1);
                    reserveOut = uint256(reserve0);
                }

                amountOut = _getV2AmountOut(amountIn, reserveIn, reserveOut, feeBps[i]);
                require(amountOut > 0, "Multi-hop: zero output");

                _safeTransfer(tokenIn, pool, amountIn);

                if (zeroForOne) {
                    IUniswapV2Pair(pool).swap(0, amountOut, address(this), "");
                } else {
                    IUniswapV2Pair(pool).swap(amountOut, 0, address(this), "");
                }
            }

            amountIn = amountOut;
        }

        return amountIn;
    }

    function _sellCollateralV3(
        address tokenIn,
        address tokenOut,
        uint256 amountIn,
        address v3Pool,
        bool zeroForOne
    ) internal returns (uint256 debtReceived) {
        if (tokenIn == tokenOut) {
            return amountIn;
        }

        _v3SwapTokenIn = tokenIn;
        _v3SwapAmountIn = amountIn;

        uint160 sqrtPriceLimit = zeroForOne
            ? 4295128740
            : 1461446703485210103287273052203988822378723970341;

        uint256 balBefore = IERC20(tokenOut).balanceOf(address(this));

        IUniswapV3Pool(v3Pool).swap(
            address(this),
            zeroForOne,
            int256(amountIn),
            sqrtPriceLimit,
            ""
        );

        debtReceived = IERC20(tokenOut).balanceOf(address(this)) - balBefore;

        _v3SwapTokenIn = address(0);
        _v3SwapAmountIn = 0;
    }

    function uniswapV3SwapCallback(
        int256 amount0Delta,
        int256 amount1Delta,
        bytes calldata
    ) external {
        _handleV3SwapCallback(amount0Delta, amount1Delta);
    }

    function pancakeV3SwapCallback(
        int256 amount0Delta,
        int256 amount1Delta,
        bytes calldata
    ) external {
        _handleV3SwapCallback(amount0Delta, amount1Delta);
    }

    function _handleV3SwapCallback(int256 amount0Delta, int256 amount1Delta) internal {
        require(_phase == ExecutionPhase.InFlashLoan, "Not in flash");
        require(
            approvedV3Factories[IUniswapV3Pool(msg.sender).factory()],
            "Unauthorized V3 callback"
        );

        uint256 amountOwed;
        if (amount0Delta > 0) {
            amountOwed = uint256(amount0Delta);
        } else {
            amountOwed = uint256(amount1Delta);
        }

        require(_v3SwapAmountIn > 0, "No V3 swap pending");
        _safeTransfer(_v3SwapTokenIn, msg.sender, amountOwed);
    }

    function _getV2AmountOut(
        uint256 amountIn, uint256 reserveIn, uint256 reserveOut, uint256 feeBps
    ) internal pure returns (uint256) {
        if (amountIn == 0 || reserveIn == 0 || reserveOut == 0) return 0;
        uint256 amountInWithFee = amountIn * (10000 - feeBps);
        uint256 numerator = amountInWithFee * reserveOut;
        uint256 denominator = reserveIn * 10000 + amountInWithFee;
        return numerator / denominator;
    }

    function _safeTransfer(address token, address to, uint256 amount) internal {
        (bool success, bytes memory data) = token.call(
            abi.encodeWithSelector(IERC20.transfer.selector, to, amount)
        );
        if (!success || (data.length > 0 && !abi.decode(data, (bool)))) {
            revert TransferFailed();
        }
    }

    function _safeApprove(address token, address spender, uint256 amount) internal {
        (bool resetOk, ) = token.call(
            abi.encodeWithSelector(IERC20.approve.selector, spender, 0)
        );

        (bool s2, bytes memory data) = token.call(
            abi.encodeWithSelector(IERC20.approve.selector, spender, amount)
        );
        if (!s2 || (data.length > 0 && !abi.decode(data, (bool)))) {
            revert TransferFailed();
        }
    }

    function transferOwnership(address newOwner) external onlyOwner {
        if (newOwner == address(0)) revert InvalidAddress();
        pendingOwner = newOwner;
    }

    function acceptOwnership() external {
        if (msg.sender != pendingOwner) revert Unauthorized();
        address old = owner;
        owner = pendingOwner;
        pendingOwner = address(0);
        emit OwnershipTransferred(old, owner);
    }

    function setBrain(address _brain) external onlyOwner {
        if (_brain == address(0)) revert InvalidAddress();
        address old = brain;
        brain = _brain;
        emit BrainUpdated(old, _brain);
    }

    function setAavePool(address _pool) external onlyOwner {
        require(_pool != address(0), "Zero address");
        address old = aavePool;
        aavePool = _pool;
        emit AavePoolUpdated(old, _pool);
    }

    function setComptroller(uint8 protocol, address _comptroller) external onlyOwner {
        if (protocol == uint8(LiqProtocol.Venus)) {
            venusComptroller = _comptroller;
        } else if (protocol == uint8(LiqProtocol.Benqi)) {
            benqiComptroller = _comptroller;
        }
    }

    function setWrappedNative(address _wrapped) external onlyOwner {
        if (_wrapped == address(0)) revert InvalidAddress();
        wrappedNative = _wrapped;
    }

    function setPythOracle(address _pyth) external onlyOwner {
        pythOracle = _pyth;
    }

    function addV3Factory(address factory) external onlyOwner {
        approvedV3Factories[factory] = true;
    }

    function removeV3Factory(address factory) external onlyOwner {
        approvedV3Factories[factory] = false;
    }

    function pause() external onlyAuthorized {
        paused = true;
        emit Paused(msg.sender);
    }

    function unpause() external onlyOwner {
        paused = false;
        emit Unpaused(msg.sender);
    }

    function withdraw(address token, uint256 amount) external onlyOwner {
        if (token == address(0)) {
            (bool ok,) = owner.call{value: amount}("");
            require(ok, "Native transfer failed");
        } else {
            _safeTransfer(token, owner, amount);
        }
    }

    function withdrawAll(address token) external onlyOwner {
        if (token == address(0)) {
            uint256 bal = address(this).balance;
            if (bal > 0) {
                (bool ok,) = owner.call{value: bal}("");
                require(ok, "Native transfer failed");
            }
        } else {
            uint256 bal = IERC20(token).balanceOf(address(this));
            if (bal > 0) {
                _safeTransfer(token, owner, bal);
            }
        }
    }
}
