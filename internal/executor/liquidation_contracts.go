package executor

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

// liqMaxFlashFeeEstimate is the conservative flash fee estimate used for initial opportunity screening.
// Set to DEX V2 worst case (30 bps = 0.3%) so we never filter out profitable opportunities.
// The real flash fee is recalculated in evaluateAndQueue() after findFlashLoanSource().
var liqMaxFlashFeeEstimate = decimal.RequireFromString("0.003")

// LIQUIDATION MODULE — Contract ABIs and Go mirror types

// LiquidationBotABI is the ABI for the deployed LiquidationBot contract.
// Only includes functions called from Go: executeLiquidation.
const LiquidationBotABI = `[
	{
		"name": "executeLiquidation",
		"type": "function",
		"stateMutability": "nonpayable",
		"inputs": [
			{
				"name": "params",
				"type": "tuple",
				"components": [
					{"name": "protocol", "type": "uint8"},
					{"name": "borrower", "type": "address"},
					{"name": "debtToken", "type": "address"},
					{"name": "debtMarket", "type": "address"},
					{"name": "repayAmount", "type": "uint256"},
					{"name": "collateralMarket", "type": "address"},
					{"name": "collateralToken", "type": "address"},
					{"name": "dexPool", "type": "address"},
					{"name": "collateralZeroForOne", "type": "bool"},
					{"name": "dexFeeBps", "type": "uint256"},
					{"name": "minProfit", "type": "uint256"},
					{"name": "deadline", "type": "uint256"},
					{"name": "flashSource", "type": "uint8"},
					{"name": "flashPool", "type": "address"}
				]
			}
		],
		"outputs": [
			{"name": "profit", "type": "uint256"}
		]
	},
	{
		"name": "owner",
		"type": "function",
		"stateMutability": "view",
		"inputs": [],
		"outputs": [{"type": "address"}]
	},
	{
		"name": "paused",
		"type": "function",
		"stateMutability": "view",
		"inputs": [],
		"outputs": [{"type": "bool"}]
	},
	{
		"name": "totalLiquidations",
		"type": "function",
		"stateMutability": "view",
		"inputs": [],
		"outputs": [{"type": "uint256"}]
	},
	{
		"name": "totalProfit",
		"type": "function",
		"stateMutability": "view",
		"inputs": [],
		"outputs": [{"type": "uint256"}]
	},
	{
		"name": "withdrawAll",
		"type": "function",
		"stateMutability": "nonpayable",
		"inputs": [{"name": "token", "type": "address"}],
		"outputs": []
	},
	{
		"name": "executeLiquidationMultiHop",
		"type": "function",
		"stateMutability": "nonpayable",
		"inputs": [
			{
				"name": "params",
				"type": "tuple",
				"components": [
					{"name": "protocol", "type": "uint8"},
					{"name": "borrower", "type": "address"},
					{"name": "debtToken", "type": "address"},
					{"name": "debtMarket", "type": "address"},
					{"name": "repayAmount", "type": "uint256"},
					{"name": "collateralMarket", "type": "address"},
					{"name": "collateralToken", "type": "address"},
					{"name": "dexPool", "type": "address"},
					{"name": "collateralZeroForOne", "type": "bool"},
					{"name": "dexFeeBps", "type": "uint256"},
					{"name": "minProfit", "type": "uint256"},
					{"name": "deadline", "type": "uint256"},
					{"name": "flashSource", "type": "uint8"},
					{"name": "flashPool", "type": "address"}
				]
			},
			{"name": "swapPath", "type": "address[]"},
			{"name": "swapPools", "type": "address[]"},
			{"name": "swapFeeBps", "type": "uint256[]"},
			{"name": "swapIsV3", "type": "bool[]"}
		],
		"outputs": [
			{"name": "profit", "type": "uint256"}
		]
	},
	{
		"name": "executeLiquidationWithPyth",
		"type": "function",
		"stateMutability": "payable",
		"inputs": [
			{
				"name": "params",
				"type": "tuple",
				"components": [
					{"name": "protocol", "type": "uint8"},
					{"name": "borrower", "type": "address"},
					{"name": "debtToken", "type": "address"},
					{"name": "debtMarket", "type": "address"},
					{"name": "repayAmount", "type": "uint256"},
					{"name": "collateralMarket", "type": "address"},
					{"name": "collateralToken", "type": "address"},
					{"name": "dexPool", "type": "address"},
					{"name": "collateralZeroForOne", "type": "bool"},
					{"name": "dexFeeBps", "type": "uint256"},
					{"name": "minProfit", "type": "uint256"},
					{"name": "deadline", "type": "uint256"},
					{"name": "flashSource", "type": "uint8"},
					{"name": "flashPool", "type": "address"}
				]
			},
			{"name": "pythUpdateData", "type": "bytes[]"}
		],
		"outputs": [
			{"name": "profit", "type": "uint256"}
		]
	},
	{
		"name": "executeLiquidationMultiHopWithPyth",
		"type": "function",
		"stateMutability": "payable",
		"inputs": [
			{
				"name": "params",
				"type": "tuple",
				"components": [
					{"name": "protocol", "type": "uint8"},
					{"name": "borrower", "type": "address"},
					{"name": "debtToken", "type": "address"},
					{"name": "debtMarket", "type": "address"},
					{"name": "repayAmount", "type": "uint256"},
					{"name": "collateralMarket", "type": "address"},
					{"name": "collateralToken", "type": "address"},
					{"name": "dexPool", "type": "address"},
					{"name": "collateralZeroForOne", "type": "bool"},
					{"name": "dexFeeBps", "type": "uint256"},
					{"name": "minProfit", "type": "uint256"},
					{"name": "deadline", "type": "uint256"},
					{"name": "flashSource", "type": "uint8"},
					{"name": "flashPool", "type": "address"}
				]
			},
			{"name": "swapPath", "type": "address[]"},
			{"name": "swapPools", "type": "address[]"},
			{"name": "swapFeeBps", "type": "uint256[]"},
			{"name": "swapIsV3", "type": "bool[]"},
			{"name": "pythUpdateData", "type": "bytes[]"}
		],
		"outputs": [
			{"name": "profit", "type": "uint256"}
		]
	}
]`

// LiquidationParamsInput mirrors LiquidationParams in LiquidationBot.sol for ABI encoding.
type LiquidationParamsInput struct {
	Protocol             uint8
	Borrower             common.Address
	DebtToken            common.Address
	DebtMarket           common.Address
	RepayAmount          *big.Int
	CollateralMarket     common.Address
	CollateralToken      common.Address
	DexPool              common.Address
	CollateralZeroForOne bool
	DexFeeBps            *big.Int // uint256 in Solidity LiquidationParams
	MinProfit            *big.Int
	Deadline             *big.Int
	FlashSource          uint8
	FlashPool            common.Address
}

// Venus / Benqi (Compound fork) ABIs

// VenusComptrollerABI is the partial ABI for Venus Comptroller (BSC) / Benqi Comptroller (Avalanche).
const VenusComptrollerABI = `[
	{
		"name": "getAllMarkets",
		"type": "function",
		"stateMutability": "view",
		"inputs": [],
		"outputs": [{"name": "", "type": "address[]"}]
	},
	{
		"name": "getAccountLiquidity",
		"type": "function",
		"stateMutability": "view",
		"inputs": [{"name": "account", "type": "address"}],
		"outputs": [
			{"name": "", "type": "uint256"},
			{"name": "", "type": "uint256"},
			{"name": "", "type": "uint256"}
		]
	},
	{
		"name": "closeFactorMantissa",
		"type": "function",
		"stateMutability": "view",
		"inputs": [],
		"outputs": [{"name": "", "type": "uint256"}]
	},
	{
		"name": "liquidationIncentiveMantissa",
		"type": "function",
		"stateMutability": "view",
		"inputs": [],
		"outputs": [{"name": "", "type": "uint256"}]
	},
	{
		"name": "markets",
		"type": "function",
		"stateMutability": "view",
		"inputs": [{"name": "", "type": "address"}],
		"outputs": [
			{"name": "isListed", "type": "bool"},
			{"name": "collateralFactorMantissa", "type": "uint256"},
			{"name": "isComped", "type": "bool"}
		]
	}
]`

// VTokenABI is the partial ABI for Venus vToken / Benqi qiToken.
const VTokenABI = `[
	{
		"name": "underlying",
		"type": "function",
		"stateMutability": "view",
		"inputs": [],
		"outputs": [{"name": "", "type": "address"}]
	},
	{
		"name": "borrowBalanceStored",
		"type": "function",
		"stateMutability": "view",
		"inputs": [{"name": "account", "type": "address"}],
		"outputs": [{"name": "", "type": "uint256"}]
	},
	{
		"name": "exchangeRateStored",
		"type": "function",
		"stateMutability": "view",
		"inputs": [],
		"outputs": [{"name": "", "type": "uint256"}]
	},
	{
		"name": "decimals",
		"type": "function",
		"stateMutability": "view",
		"inputs": [],
		"outputs": [{"name": "", "type": "uint8"}]
	},
	{
		"name": "balanceOf",
		"type": "function",
		"stateMutability": "view",
		"inputs": [{"name": "owner", "type": "address"}],
		"outputs": [{"name": "", "type": "uint256"}]
	},
	{
		"name": "symbol",
		"type": "function",
		"stateMutability": "view",
		"inputs": [],
		"outputs": [{"name": "", "type": "string"}]
	}
]`

// VenusOracleABI is the partial ABI for Venus/Benqi price oracle.
const VenusOracleABI = `[
	{
		"name": "getUnderlyingPrice",
		"type": "function",
		"stateMutability": "view",
		"inputs": [{"name": "vToken", "type": "address"}],
		"outputs": [{"name": "", "type": "uint256"}]
	}
]`

// Aave V3 ABI

// AaveV3PoolPartialABI is the partial ABI for Aave V3 Pool.
const AaveV3PoolPartialABI = `[
	{
		"name": "getUserAccountData",
		"type": "function",
		"stateMutability": "view",
		"inputs": [{"name": "user", "type": "address"}],
		"outputs": [
			{"name": "totalCollateralBase", "type": "uint256"},
			{"name": "totalDebtBase", "type": "uint256"},
			{"name": "availableBorrowsBase", "type": "uint256"},
			{"name": "currentLiquidationThreshold", "type": "uint256"},
			{"name": "ltv", "type": "uint256"},
			{"name": "healthFactor", "type": "uint256"}
		]
	},
	{
		"name": "getReservesList",
		"type": "function",
		"stateMutability": "view",
		"inputs": [],
		"outputs": [{"name": "", "type": "address[]"}]
	}
]`

// AaveV3DataProviderABI is the partial ABI for Aave V3 Pool Data Provider.
const AaveV3DataProviderABI = `[
	{
		"name": "getReserveConfigurationData",
		"type": "function",
		"stateMutability": "view",
		"inputs": [{"name": "asset", "type": "address"}],
		"outputs": [
			{"name": "decimals", "type": "uint256"},
			{"name": "ltv", "type": "uint256"},
			{"name": "liquidationThreshold", "type": "uint256"},
			{"name": "liquidationBonus", "type": "uint256"},
			{"name": "reserveFactor", "type": "uint256"},
			{"name": "usageAsCollateralEnabled", "type": "bool"},
			{"name": "borrowingEnabled", "type": "bool"},
			{"name": "stableBorrowRateEnabled", "type": "bool"},
			{"name": "isActive", "type": "bool"},
			{"name": "isFrozen", "type": "bool"}
		]
	},
	{
		"name": "getUserReserveData",
		"type": "function",
		"stateMutability": "view",
		"inputs": [
			{"name": "asset", "type": "address"},
			{"name": "user", "type": "address"}
		],
		"outputs": [
			{"name": "currentATokenBalance", "type": "uint256"},
			{"name": "currentStableDebt", "type": "uint256"},
			{"name": "currentVariableDebt", "type": "uint256"},
			{"name": "principalStableDebt", "type": "uint256"},
			{"name": "scaledVariableDebt", "type": "uint256"},
			{"name": "stableBorrowRate", "type": "uint256"},
			{"name": "liquidityRate", "type": "uint256"},
			{"name": "stableRateLastUpdated", "type": "uint40"},
			{"name": "usageAsCollateralEnabled", "type": "bool"}
		]
	}
]`

// Event topic hashes

// Pre-computed Keccak256 topic hashes for lending protocol events.
// Used for log subscriptions in borrower discovery.
var (
	// Venus/Benqi (Compound fork) events on vToken/qiToken contracts:
	// Borrow(address borrower, uint256 borrowAmount, uint256 accountBorrows, uint256 totalBorrows)
	// Verified via: cast keccak "Borrow(address,uint256,uint256,uint256)" = 0x13ed6866...8984ab80
	liqTopicBorrow = common.HexToHash("0x13ed6866d4e1ee6da46f845c46d7e54120883d75c5ea9a2dacc1c4ca8984ab80")

	// RepayBorrow(address payer, address borrower, uint256 repayAmount, uint256 accountBorrows, uint256 totalBorrows)
	liqTopicRepayBorrow = common.HexToHash("0x1a2a22cb034d26d1854bdc6666a5b91fe25efbbb5dcad3b0355478d6f5c362a1")

	// LiquidateBorrow(address liquidator, address borrower, uint256 repayAmount, address cTokenCollateral, uint256 seizeTokens)
	// Verified via: cast keccak "LiquidateBorrow(address,address,uint256,address,uint256)" = 0x298637f6...d8bb52
	// Confirmed: 19 events on Venus Core vBNB+vUSDT+vUSDC in 500K blocks
	liqTopicLiquidateBorrow = common.HexToHash("0x298637f684da70674f26509b10f07ec2fbc77a335ab1e7d6215a4b2484d8bb52")

	// Aave V3 events on Pool contract:
	// Borrow(address indexed reserve, address user, address indexed onBehalfOf, uint256 amount, uint8 interestRateMode, uint256 borrowRate, uint16 indexed referralCode)
	// Note: interestRateMode is uint8 (not uint256). Verified: 107 events on Aave V3 AVAX in 50K blocks.
	liqTopicAaveBorrow = common.HexToHash("0xb3d084820fb1a9decffb176436bd02558d15fac9b0ddfed8c465bc7359d7dce0")

	// Repay(address indexed reserve, address indexed user, address indexed repayer, uint256 amount, bool useATokens)
	// Verified via: cast keccak "Repay(address,address,address,uint256,bool)" = 0xa534c8db...784051
	// Confirmed: 135 events on Aave V3 AVAX in 50K blocks
	liqTopicAaveRepay = common.HexToHash("0xa534c8dbe71f871f9f3530e97a74601fea17b426cae02e1c5aee42c96c784051")

	// LiquidationCall(address indexed collateralAsset, address indexed debtAsset, address indexed user, uint256 debtToCover, uint256 liquidatedCollateralAmount, address liquidator, bool receiveAToken)
	liqTopicAaveLiquidation = common.HexToHash("0xe413a321e8681d831f4dbccbca790d2952b56f977908e45be37335533e005286")
)

// Known contract addresses

var (
	// BSC — Venus Protocol
	liqVenusComptrollerBSC = common.HexToAddress("0xfD36E2c2a6789Db23113685031d7F16329158384")
	liqVenusOracleBSC      = common.HexToAddress("0x6592b5DE802159F3E74B2486b091D11a8256ab8A") // Updated 2026-03-02
	liqVBNBAddress         = common.HexToAddress("0xA07c5b74C9B40447a954e1466938b865b6BBea36") // vBNB (native market)

	// BSC — Flash loan sources (Aave V3 Official pool doubles as flash loan + lending)
	liqBSCAAVEPool     = common.HexToAddress("0x6807dc923806fE8Fd134338EABCA509979a7e0cB")
	liqBSCPCSV3Factory = common.HexToAddress("0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865")

	// BSC — DEX factories for collateral sale
	liqBSCPCSV2Factory   = common.HexToAddress("0xcA143Ce32Fe78f1f7019d7d551a6402fC5350c73")
	liqBSCBiSwapFactory  = common.HexToAddress("0x858E3312ed3A876947EA49d572A7C42DE08af7EE")
	liqBSCApeSwapFactory = common.HexToAddress("0x0841BD0B734E4F5853f0dD8d7Ea989fAf1F0e86c")
	liqBSCSushiFactory   = common.HexToAddress("0xc35DADB65012eC5796536bD9864eD8773aBc74C4")

	// Avalanche — DEX factories for collateral sale
	liqAvaxSushiFactory = common.HexToAddress("0xc35DADB65012eC5796536bD9864eD8773aBc74C4")

	// BSC — Aave V3 Official (active: 390 borrows/500K blocks, 8 reserves)
	liqAaveV3OfficialPoolBSC         = common.HexToAddress("0x6807dc923806fE8Fd134338EABCA509979a7e0cB")
	liqAaveV3OfficialDataProviderBSC = common.HexToAddress("0xc90Df74A7c16245c5F5C5870327Ceb38Fe5d5328")

	// BSC — Aave V3 fork (0xcB0620b) — dormant, 9 borrows/500K blocks
	liqAaveV3ForkPoolBSC         = common.HexToAddress("0xcB0620b181140e57D1C0D8b724cde623cA963c8C")
	liqAaveV3ForkDataProviderBSC = common.HexToAddress("0x09Ddc4AE826601b0F9671b9edffDf75e7E6f5D61")

	// Avalanche — Aave V3
	liqAaveV3PoolAvax         = common.HexToAddress("0x794a61358D6845594F94dc1DB02A252b5b4814aD")
	liqAaveV3DataProviderAvax = common.HexToAddress("0x243Aa95cAC2a25651eda86e80bEe66114413c43b")

	// Avalanche — Benqi
	liqBenqiComptrollerAvax = common.HexToAddress("0x486Af39519B4Dc9a7fCcd318217352830E8AD9b4")
	liqBenqiOracleAvax      = common.HexToAddress("0xf81B4C4abf7de8B8FC560D66F0eB70598D8BF15e")

	// Avalanche — Banker Joe (Compound fork, winding down — 2 liquidations/500K blocks)
	liqBankerJoeComptrollerAvax = common.HexToAddress("0xdc13687554205E5b89Ac783db14bb5bba4A1eDaC")
	liqBankerJoeOracleAvax      = common.HexToAddress("0xd7Ae651985a871C1BC254748c40Ecc733110BC2E")

	// Avalanche — Aave V2 (active: 29 liquidations/500K blocks, 9 bps flash premium)
	liqAaveV2PoolAvax = common.HexToAddress("0x4F01AeD16D97E3aB5ab2B501154DC9bb0F1A5A2C")

	// Avalanche — DEX factories
	liqAvaxTraderJoeV2Factory = common.HexToAddress("0x9Ad6C38BE94206cA50bb0d90783181834C915503")
	liqAvaxPangolinFactory    = common.HexToAddress("0xefa94DE7a4656D787667C749f7E1223D71E9FD88")

	// Avalanche — Benqi qiAVAX (native market) — verified: symbol()="qiAVAX"
	liqQiAVAXAddress = common.HexToAddress("0x5C0401e81Bc07Ca70fAD469b451682c0d747Ef1c")

	// Avalanche — Banker Joe jAVAX (native market) — verified: symbol()="jAVAX"
	liqJAVAXAddress = common.HexToAddress("0xC22F01ddc8010Ee05574028528614634684EC29e")

	// Sonic — Aave V3
	liqAaveV3PoolSonic         = common.HexToAddress("0x5362dBb1e601abF3a4c14c22ffEdA64042E5eAA3")
	liqAaveV3DataProviderSonic = common.HexToAddress("0xc0a344397cfa89dF1e1d3e4fb330834D789cF2CD")

	// Sonic — DEX factories for collateral sale
	liqSonicSpookyV2Factory  = common.HexToAddress("0xEE4bC42157cf65291Ba2FE839AE127e3Cc76f741") // SpookySwap V2 (20 bps)
	liqSonicShadowV2Factory  = common.HexToAddress("0x2dA25E7446A70D7be65fd4c053948BEcAA6374c8") // Shadow AMM Solidly (20 bps)
	liqSonicEqualizerFactory = common.HexToAddress("0xDDD9845Ba0D8f38d3045f804f67A1a8B9A528FcC") // Equalizer Solidly (20 bps)
	liqSonicSushiV2Factory   = common.HexToAddress("0xc35DADB65012eC5796536bD9864eD8773aBc74C4") // SushiSwap (30 bps)

	// V3 DEX factories for collateral swap routing
	// BSC — PancakeSwap V3 (getPool(tokenA, tokenB, fee))
	liqBSCPCSV3PoolFactory = common.HexToAddress("0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865")
	// Avalanche — UniswapV3 (Uniswap on Avalanche) — no official Uniswap V3 factory on Avalanche
	// Pangolin V2 is V2-only. TraderJoe V2.1 uses LB not V3.
	// For Avalanche we rely on V2 DEXes (sufficient liquidity for liquidations).

	// V3 ABI selectors
	liqSelectorGetPool      = []byte{0x16, 0x98, 0xee, 0x82} // getPool(address,address,uint24) → address (standard UniV3)
	liqSelectorGetPoolInt24 = []byte{0x28, 0xaf, 0x8d, 0x0b} // getPool(address,address,int24) → address (Ramses/Shadow CL)
	liqSelectorSlot0        = []byte{0x38, 0x50, 0xc7, 0xbd} // slot0() → (sqrtPriceX96, tick, ...)
	liqSelectorV3Liq        = []byte{0x1a, 0x68, 0x65, 0x02} // liquidity() → uint128
	liqSelectorFee          = []byte{0xdd, 0xca, 0x3f, 0x43} // fee() → uint24

	// Sonic — Flash loan sources
	liqSonicBEETSVault      = common.HexToAddress("0xBA12222222228d8Ba445958a75a0704d566BF2C8") // Balancer/BEETS Vault (0% flash fee)
	liqSonicSpookyV3Factory = common.HexToAddress("0x3D91B700252e0E3eE7805d12e048a988Ab69C8ad") // SpookySwap V3 (0% flash fee)
	liqSonicShadowCLFactory = common.HexToAddress("0xcD2d0637c94fe77C2896BbCBB174cefFb08DE6d7") // Shadow CL (Ramses fork, uniV3-compatible)

	// Wrapped native tokens (for price lookup)
	liqWBNB  = common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c")
	liqWAVAX = common.HexToAddress("0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7")
	liqWS    = common.HexToAddress("0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38") // Wrapped Sonic

	// Intermediate tokens for multi-hop routing
	// BSC
	liqUSDTBSC = common.HexToAddress("0x55d398326f99059fF775485246999027B3197955")
	liqBUSDBSC = common.HexToAddress("0xe9e7CEA3DedcA5984780Bafc599bD69ADd087D56")
	liqUSDCBSC = common.HexToAddress("0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d")
	liqETHBSC  = common.HexToAddress("0x2170Ed0880ac9A755fd29B2688956BD959F933F8")
	liqBTCBBSC = common.HexToAddress("0x7130d2A12B9BCbFAe4f2634d864A1Ee1Ce3Ead9c")

	// Avalanche
	liqUSDCNativeAvax  = common.HexToAddress("0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E")
	liqUSDCBridgedAvax = common.HexToAddress("0xA7D7079b0FEaD91F3e65f86E8915Cb59c1a4C664") // USDC.e
	liqWETHAvax        = common.HexToAddress("0x49D5c2BdFfac6CE2BFdB6640F4F80f226bc10bAB") // WETH.e
	liqUSDTAvax        = common.HexToAddress("0xc7198437980c041c805A1EDcbA50c1Ce5db95118") // USDT.e

	// Sonic
	liqUSDCSonic = common.HexToAddress("0x29219dd400f2Bf60E5a23d13Be72B486D4038894") // USDC
	liqWETHSonic = common.HexToAddress("0x50c42dEAcD8Fc9773493ED674b675bE577f2634b") // WETH
	liqStSSonic  = common.HexToAddress("0xE5DA20F15420aD15DE0fa650600aFc998bbE3955") // stS (liquid staking)
)

// liqIntermediateTokens lists candidate intermediate tokens for multi-hop routing per chain.
var liqIntermediateTokens = map[string][]common.Address{
	"bsc":       {liqWBNB, liqUSDTBSC, liqBUSDBSC, liqUSDCBSC, liqETHBSC, liqBTCBBSC},
	"avalanche": {liqWAVAX, liqUSDCNativeAvax, liqUSDCBridgedAvax, liqWETHAvax, liqUSDTAvax},
	"sonic":     {liqWS, liqUSDCSonic, liqWETHSonic, liqStSSonic},
}

// Function selectors (pre-computed for Multicall3 efficiency)

var (
	// Comptroller.getAccountLiquidity(address) → selector 0x5ec88c79
	liqSelectorGetAccountLiquidity = []byte{0x5e, 0xc8, 0x8c, 0x79}

	// Comptroller.getAllMarkets() → selector 0xb0772d0b
	liqSelectorGetAllMarkets = []byte{0xb0, 0x77, 0x2d, 0x0b}

	// Comptroller.closeFactorMantissa() → selector 0xe8755446
	liqSelectorCloseFactorMantissa = []byte{0xe8, 0x75, 0x54, 0x46}

	// Comptroller.liquidationIncentiveMantissa() → selector 0x4ada90af
	liqSelectorLiquidationIncentive = []byte{0x4a, 0xda, 0x90, 0xaf}

	// Comptroller.markets(address) → selector 0x8e8f294b
	liqSelectorMarkets = []byte{0x8e, 0x8f, 0x29, 0x4b}

	// vToken.underlying() → selector 0x6f307dc3
	liqSelectorUnderlying = []byte{0x6f, 0x30, 0x7d, 0xc3}

	// borrowBalanceCurrent includes accrued interest
	// vToken.borrowBalanceCurrent(address) → selector 0x17bfdfbc
	liqSelectorBorrowBalanceCurrent = []byte{0x17, 0xbf, 0xdf, 0xbc}

	// vToken.exchangeRateStored() → selector 0x182df0f5
	liqSelectorExchangeRateStored = []byte{0x18, 0x2d, 0xf0, 0xf5}

	// vToken.balanceOf(address) → selector 0x70a08231
	liqSelectorBalanceOf = []byte{0x70, 0xa0, 0x82, 0x31}

	// vToken.decimals() → selector 0x313ce567
	liqSelectorDecimals = []byte{0x31, 0x3c, 0xe5, 0x67}

	// vToken.symbol() → selector 0x95d89b41
	liqSelectorSymbol = []byte{0x95, 0xd8, 0x9b, 0x41}

	// Oracle.getUnderlyingPrice(address) → selector 0xfc57d4df
	liqSelectorGetUnderlyingPrice = []byte{0xfc, 0x57, 0xd4, 0xdf}

	// Aave V3 Pool.getUserAccountData(address) → selector 0xbf92857c
	liqSelectorGetUserAccountData = []byte{0xbf, 0x92, 0x85, 0x7c}

	// Aave V3 Pool.getReservesList() → selector 0xd1946dbc
	liqSelectorGetReservesList = []byte{0xd1, 0x94, 0x6d, 0xbc}

	// V2 Factory.getPair(address,address) → selector 0xe6a43905
	liqSelectorGetPair = []byte{0xe6, 0xa4, 0x39, 0x05}

	// Solidly Factory.getPair(address,address,bool) → selector 0x6801cc30
	liqSelectorGetPairSolidly = []byte{0x68, 0x01, 0xcc, 0x30}

	// V2 Pair.getReserves() → selector 0x0902f1ac
	liqSelectorGetReserves = []byte{0x09, 0x02, 0xf1, 0xac}

	// V2 Pair.token0() → selector 0x0dfe1681
	liqSelectorToken0 = []byte{0x0d, 0xfe, 0x16, 0x81}

	// Aave V3 Pool.FLASHLOAN_PREMIUM_TOTAL() → selector 0x074b2e43
	liqSelectorFlashLoanPremiumTotal = []byte{0x07, 0x4b, 0x2e, 0x43}

	// Aave V3/V2 Pool.getReserveData(address) → selector 0x35ea6a75
	liqSelectorGetReserveData = []byte{0x35, 0xea, 0x6a, 0x75}

	// Aave V3 AddressesProvider.getPriceOracle() → selector 0xfca513a8
	liqSelectorGetPriceOracle = []byte{0xfc, 0xa5, 0x13, 0xa8}

	// Aave V3 Pool.ADDRESSES_PROVIDER() → selector 0x0542975c
	liqSelectorAddressesProvider = []byte{0x05, 0x42, 0x97, 0x5c}

	// Aave V3 Oracle.getAssetsPrices(address[]) → selector 0x9d23d9f2
	liqSelectorGetAssetsPrices = []byte{0x9d, 0x23, 0xd9, 0xf2}

	// Aave V3 Oracle.getSourceOfAsset(address) → selector 0x92bf2be0
	// Returns the Chainlink proxy address for a given asset.
	liqSelectorGetSourceOfAsset = []byte{0x92, 0xbf, 0x2b, 0xe0}

	// Chainlink AggregatorProxy.aggregator() → selector 0x245a7bfc
	// Returns the underlying aggregator that emits AnswerUpdated events.
	liqSelectorAggregator = []byte{0x24, 0x5a, 0x7b, 0xfc}

	// Aave V3 Pool.getUserConfiguration(address) → selector 0x4417a583
	// Returns uint256 bitmap: bit 2i = collateral in reserve[i], bit 2i+1 = borrow in reserve[i]
	liqSelectorGetUserConfiguration = []byte{0x44, 0x17, 0xa5, 0x83}

	// Venus/Benqi Comptroller.getAssetsIn(address) → selector 0xabfceffc
	// Returns address[] — list of vTokens/qiTokens the user has entered as collateral markets.
	liqSelectorGetAssetsIn = []byte{0xab, 0xfc, 0xef, 0xfc}
)
