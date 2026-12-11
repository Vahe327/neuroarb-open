package contracts

// UniswapV2Router ABI (essential functions only)
const UniswapV2RouterABI = `[
	{
		"inputs": [],
		"name": "WETH",
		"outputs": [{"type": "address"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "factory",
		"outputs": [{"type": "address"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "amountIn", "type": "uint256"},
			{"name": "amountOutMin", "type": "uint256"},
			{"name": "path", "type": "address[]"},
			{"name": "to", "type": "address"},
			{"name": "deadline", "type": "uint256"}
		],
		"name": "swapExactTokensForTokens",
		"outputs": [{"name": "amounts", "type": "uint256[]"}],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "amountIn", "type": "uint256"},
			{"name": "amountOutMin", "type": "uint256"},
			{"name": "path", "type": "address[]"},
			{"name": "to", "type": "address"},
			{"name": "deadline", "type": "uint256"}
		],
		"name": "swapExactTokensForTokensSupportingFeeOnTransferTokens",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "amountOutMin", "type": "uint256"},
			{"name": "path", "type": "address[]"},
			{"name": "to", "type": "address"},
			{"name": "deadline", "type": "uint256"}
		],
		"name": "swapExactETHForTokens",
		"outputs": [{"name": "amounts", "type": "uint256[]"}],
		"stateMutability": "payable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "amountIn", "type": "uint256"},
			{"name": "amountOutMin", "type": "uint256"},
			{"name": "path", "type": "address[]"},
			{"name": "to", "type": "address"},
			{"name": "deadline", "type": "uint256"}
		],
		"name": "swapExactTokensForETH",
		"outputs": [{"name": "amounts", "type": "uint256[]"}],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "amountIn", "type": "uint256"},
			{"name": "path", "type": "address[]"}
		],
		"name": "getAmountsOut",
		"outputs": [{"name": "amounts", "type": "uint256[]"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "amountOut", "type": "uint256"},
			{"name": "path", "type": "address[]"}
		],
		"name": "getAmountsIn",
		"outputs": [{"name": "amounts", "type": "uint256[]"}],
		"stateMutability": "view",
		"type": "function"
	}
]`

// UniswapV2Factory ABI
const UniswapV2FactoryABI = `[
	{
		"inputs": [
			{"name": "tokenA", "type": "address"},
			{"name": "tokenB", "type": "address"}
		],
		"name": "getPair",
		"outputs": [{"name": "pair", "type": "address"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "allPairsLength",
		"outputs": [{"type": "uint256"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [{"name": "", "type": "uint256"}],
		"name": "allPairs",
		"outputs": [{"type": "address"}],
		"stateMutability": "view",
		"type": "function"
	}
]`

// UniswapV2Pair ABI
const UniswapV2PairABI = `[
	{
		"inputs": [],
		"name": "token0",
		"outputs": [{"type": "address"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "token1",
		"outputs": [{"type": "address"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "getReserves",
		"outputs": [
			{"name": "_reserve0", "type": "uint112"},
			{"name": "_reserve1", "type": "uint112"},
			{"name": "_blockTimestampLast", "type": "uint32"}
		],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "totalSupply",
		"outputs": [{"type": "uint256"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "kLast",
		"outputs": [{"type": "uint256"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"anonymous": false,
		"inputs": [
			{"indexed": true, "name": "sender", "type": "address"},
			{"indexed": false, "name": "amount0In", "type": "uint256"},
			{"indexed": false, "name": "amount1In", "type": "uint256"},
			{"indexed": false, "name": "amount0Out", "type": "uint256"},
			{"indexed": false, "name": "amount1Out", "type": "uint256"},
			{"indexed": true, "name": "to", "type": "address"}
		],
		"name": "Swap",
		"type": "event"
	},
	{
		"anonymous": false,
		"inputs": [
			{"indexed": false, "name": "reserve0", "type": "uint112"},
			{"indexed": false, "name": "reserve1", "type": "uint112"}
		],
		"name": "Sync",
		"type": "event"
	}
]`

// UniswapV3Router ABI (SwapRouter)
const UniswapV3RouterABI = `[
	{
		"inputs": [
			{
				"components": [
					{"name": "tokenIn", "type": "address"},
					{"name": "tokenOut", "type": "address"},
					{"name": "fee", "type": "uint24"},
					{"name": "recipient", "type": "address"},
					{"name": "deadline", "type": "uint256"},
					{"name": "amountIn", "type": "uint256"},
					{"name": "amountOutMinimum", "type": "uint256"},
					{"name": "sqrtPriceLimitX96", "type": "uint160"}
				],
				"name": "params",
				"type": "tuple"
			}
		],
		"name": "exactInputSingle",
		"outputs": [{"name": "amountOut", "type": "uint256"}],
		"stateMutability": "payable",
		"type": "function"
	},
	{
		"inputs": [
			{
				"components": [
					{"name": "path", "type": "bytes"},
					{"name": "recipient", "type": "address"},
					{"name": "deadline", "type": "uint256"},
					{"name": "amountIn", "type": "uint256"},
					{"name": "amountOutMinimum", "type": "uint256"}
				],
				"name": "params",
				"type": "tuple"
			}
		],
		"name": "exactInput",
		"outputs": [{"name": "amountOut", "type": "uint256"}],
		"stateMutability": "payable",
		"type": "function"
	}
]`

// UniswapV3Quoter ABI
const UniswapV3QuoterABI = `[
	{
		"inputs": [
			{"name": "tokenIn", "type": "address"},
			{"name": "tokenOut", "type": "address"},
			{"name": "fee", "type": "uint24"},
			{"name": "amountIn", "type": "uint256"},
			{"name": "sqrtPriceLimitX96", "type": "uint160"}
		],
		"name": "quoteExactInputSingle",
		"outputs": [{"name": "amountOut", "type": "uint256"}],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "path", "type": "bytes"},
			{"name": "amountIn", "type": "uint256"}
		],
		"name": "quoteExactInput",
		"outputs": [{"name": "amountOut", "type": "uint256"}],
		"stateMutability": "nonpayable",
		"type": "function"
	}
]`

// UniswapV3Factory ABI
const UniswapV3FactoryABI = `[
	{
		"inputs": [
			{"name": "tokenA", "type": "address"},
			{"name": "tokenB", "type": "address"},
			{"name": "fee", "type": "uint24"}
		],
		"name": "getPool",
		"outputs": [{"name": "pool", "type": "address"}],
		"stateMutability": "view",
		"type": "function"
	}
]`

// UniswapV3Pool ABI
const UniswapV3PoolABI = `[
	{
		"inputs": [],
		"name": "token0",
		"outputs": [{"type": "address"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "token1",
		"outputs": [{"type": "address"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "fee",
		"outputs": [{"type": "uint24"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "liquidity",
		"outputs": [{"type": "uint128"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "slot0",
		"outputs": [
			{"name": "sqrtPriceX96", "type": "uint160"},
			{"name": "tick", "type": "int24"},
			{"name": "observationIndex", "type": "uint16"},
			{"name": "observationCardinality", "type": "uint16"},
			{"name": "observationCardinalityNext", "type": "uint16"},
			{"name": "feeProtocol", "type": "uint8"},
			{"name": "unlocked", "type": "bool"}
		],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"anonymous": false,
		"inputs": [
			{"indexed": true, "name": "sender", "type": "address"},
			{"indexed": true, "name": "recipient", "type": "address"},
			{"indexed": false, "name": "amount0", "type": "int256"},
			{"indexed": false, "name": "amount1", "type": "int256"},
			{"indexed": false, "name": "sqrtPriceX96", "type": "uint160"},
			{"indexed": false, "name": "liquidity", "type": "uint128"},
			{"indexed": false, "name": "tick", "type": "int24"}
		],
		"name": "Swap",
		"type": "event"
	}
]`

// ERC20 ABI
const ERC20ABI = `[
	{
		"inputs": [],
		"name": "name",
		"outputs": [{"type": "string"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "symbol",
		"outputs": [{"type": "string"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "decimals",
		"outputs": [{"type": "uint8"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "totalSupply",
		"outputs": [{"type": "uint256"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [{"name": "account", "type": "address"}],
		"name": "balanceOf",
		"outputs": [{"type": "uint256"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "owner", "type": "address"},
			{"name": "spender", "type": "address"}
		],
		"name": "allowance",
		"outputs": [{"type": "uint256"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "spender", "type": "address"},
			{"name": "amount", "type": "uint256"}
		],
		"name": "approve",
		"outputs": [{"type": "bool"}],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "to", "type": "address"},
			{"name": "amount", "type": "uint256"}
		],
		"name": "transfer",
		"outputs": [{"type": "bool"}],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "from", "type": "address"},
			{"name": "to", "type": "address"},
			{"name": "amount", "type": "uint256"}
		],
		"name": "transferFrom",
		"outputs": [{"type": "bool"}],
		"stateMutability": "nonpayable",
		"type": "function"
	}
]`

// SafeFlashArbitrageABI — our flash loan arbitrage contract.
// Supports execute(), simulate(), bestFreeSource(), and TradeExecuted event.
const SafeFlashArbitrageABI = `[
	{
		"inputs": [{"name": "router", "type": "address"}],
		"name": "approvedRouters",
		"outputs": [{"name": "", "type": "bool"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [{"name": "token", "type": "address"}],
		"name": "approvedTokens",
		"outputs": [{"name": "", "type": "bool"}],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [{"name": "router", "type": "address"}, {"name": "v", "type": "bool"}],
		"name": "approveRouter",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [{"name": "token", "type": "address"}, {"name": "v", "type": "bool"}],
		"name": "approveToken",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{
				"components": [
					{"name": "flashSource", "type": "uint8"},
					{"name": "flashToken", "type": "address"},
					{"name": "flashAmount", "type": "uint256"},
					{"name": "flashPool", "type": "address"},
					{
						"components": [
							{"name": "router", "type": "address"},
							{"name": "dexType", "type": "uint8"},
							{"name": "tokenIn", "type": "address"},
							{"name": "tokenOut", "type": "address"},
							{"name": "pair", "type": "address"},
							{"name": "fee", "type": "uint24"},
							{"name": "amountOutMin", "type": "uint256"}
						],
						"name": "steps",
						"type": "tuple[]"
					},
					{"name": "minProfit", "type": "uint256"},
					{"name": "deadline", "type": "uint256"}
				],
				"name": "route",
				"type": "tuple"
			}
		],
		"name": "execute",
		"outputs": [{"name": "profit", "type": "uint256"}],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{
				"components": [
					{"name": "flashSource", "type": "uint8"},
					{"name": "flashToken", "type": "address"},
					{"name": "flashAmount", "type": "uint256"},
					{"name": "flashPool", "type": "address"},
					{
						"components": [
							{"name": "router", "type": "address"},
							{"name": "dexType", "type": "uint8"},
							{"name": "tokenIn", "type": "address"},
							{"name": "tokenOut", "type": "address"},
							{"name": "pair", "type": "address"},
							{"name": "fee", "type": "uint24"},
							{"name": "amountOutMin", "type": "uint256"}
						],
						"name": "steps",
						"type": "tuple[]"
					},
					{"name": "minProfit", "type": "uint256"},
					{"name": "deadline", "type": "uint256"}
				],
				"name": "route",
				"type": "tuple"
			}
		],
		"name": "simulate",
		"outputs": [
			{"name": "wouldSucceed", "type": "bool"},
			{"name": "expectedProfit", "type": "uint256"},
			{"name": "bestSource", "type": "uint8"},
			{"name": "info", "type": "string"}
		],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "token", "type": "address"},
			{"name": "amount", "type": "uint256"}
		],
		"name": "bestFreeSource",
		"outputs": [
			{"name": "source", "type": "uint8"},
			{"name": "reason", "type": "string"}
		],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"anonymous": false,
		"inputs": [
			{"indexed": true, "name": "id", "type": "uint256"},
			{"indexed": false, "name": "source", "type": "uint8"},
			{"indexed": false, "name": "flashAmount", "type": "uint256"},
			{"indexed": false, "name": "profit", "type": "uint256"},
			{"indexed": false, "name": "hops", "type": "uint8"},
			{"indexed": false, "name": "gasUsed", "type": "uint256"}
		],
		"name": "TradeExecuted",
		"type": "event"
	},
	{
		"anonymous": false,
		"inputs": [
			{"indexed": true, "name": "id", "type": "uint256"},
			{"indexed": false, "name": "reason", "type": "string"}
		],
		"name": "TradeReverted",
		"type": "event"
	}
]`

// Multicall3 ABI for batch calls
const Multicall3ABI = `[
	{
		"inputs": [
			{
				"components": [
					{"name": "target", "type": "address"},
					{"name": "callData", "type": "bytes"}
				],
				"name": "calls",
				"type": "tuple[]"
			}
		],
		"name": "aggregate",
		"outputs": [
			{"name": "blockNumber", "type": "uint256"},
			{"name": "returnData", "type": "bytes[]"}
		],
		"stateMutability": "payable",
		"type": "function"
	},
	{
		"inputs": [
			{
				"components": [
					{"name": "target", "type": "address"},
					{"name": "allowFailure", "type": "bool"},
					{"name": "callData", "type": "bytes"}
				],
				"name": "calls",
				"type": "tuple[]"
			}
		],
		"name": "aggregate3",
		"outputs": [
			{
				"components": [
					{"name": "success", "type": "bool"},
					{"name": "returnData", "type": "bytes"}
				],
				"name": "returnData",
				"type": "tuple[]"
			}
		],
		"stateMutability": "payable",
		"type": "function"
	}
]`

// Algebra Protocol ABIs (Camelot V3/V4)

const AlgebraFactoryABI = `[{"inputs":[{"name":"tokenA","type":"address"},{"name":"tokenB","type":"address"}],"name":"poolByPair","outputs":[{"name":"pool","type":"address"}],"stateMutability":"view","type":"function"}]`

const AlgebraPoolABI = `[{"inputs":[],"name":"globalState","outputs":[{"name":"price","type":"uint160"},{"name":"tick","type":"int24"},{"name":"feeZto","type":"uint16"},{"name":"feeOtz","type":"uint16"},{"name":"timepointIndex","type":"uint16"},{"name":"communityFeeToken0","type":"uint8"},{"name":"communityFeeToken1","type":"uint8"},{"name":"unlocked","type":"bool"}],"stateMutability":"view","type":"function"},{"inputs":[],"name":"token0","outputs":[{"name":"","type":"address"}],"stateMutability":"view","type":"function"},{"inputs":[],"name":"token1","outputs":[{"name":"","type":"address"}],"stateMutability":"view","type":"function"},{"inputs":[],"name":"liquidity","outputs":[{"name":"","type":"uint128"}],"stateMutability":"view","type":"function"},{"inputs":[],"name":"tickSpacing","outputs":[{"name":"","type":"int24"}],"stateMutability":"view","type":"function"}]`

const AlgebraQuoterABI = `[{"inputs":[{"components":[{"name":"tokenIn","type":"address"},{"name":"tokenOut","type":"address"},{"name":"amountIn","type":"uint256"},{"name":"limitSqrtPrice","type":"uint160"}],"name":"params","type":"tuple"}],"name":"quoteExactInputSingle","outputs":[{"name":"amountOut","type":"uint256"},{"name":"amountIn","type":"uint256"},{"name":"sqrtPriceX96After","type":"uint160"},{"name":"initializedTicksCrossed","type":"uint32"},{"name":"gasEstimate","type":"uint256"},{"name":"feeAmount","type":"uint16"}],"stateMutability":"nonpayable","type":"function"}]`

const AlgebraRouterABI = `[{"inputs":[{"components":[{"name":"tokenIn","type":"address"},{"name":"tokenOut","type":"address"},{"name":"recipient","type":"address"},{"name":"deadline","type":"uint256"},{"name":"amountIn","type":"uint256"},{"name":"amountOutMinimum","type":"uint256"},{"name":"limitSqrtPrice","type":"uint160"}],"name":"params","type":"tuple"}],"name":"exactInputSingle","outputs":[{"name":"amountOut","type":"uint256"}],"stateMutability":"payable","type":"function"}]`

// Trader Joe Liquidity Book V2.2 ABIs

const LBFactoryABI = `[{"inputs":[],"name":"getNumberOfLBPairs","outputs":[{"name":"","type":"uint256"}],"stateMutability":"view","type":"function"},{"inputs":[{"name":"index","type":"uint256"}],"name":"getLBPairAtIndex","outputs":[{"name":"lbPair","type":"address"}],"stateMutability":"view","type":"function"},{"inputs":[{"name":"tokenA","type":"address"},{"name":"tokenB","type":"address"}],"name":"getAllLBPairs","outputs":[{"components":[{"name":"binStep","type":"uint16"},{"name":"LBPair","type":"address"},{"name":"createdByOwner","type":"bool"},{"name":"ignoredForRouting","type":"bool"}],"name":"lbPairsAvailable","type":"tuple[]"}],"stateMutability":"view","type":"function"}]`

const LBPairABI = `[{"inputs":[],"name":"getTokenX","outputs":[{"name":"tokenX","type":"address"}],"stateMutability":"pure","type":"function"},{"inputs":[],"name":"getTokenY","outputs":[{"name":"tokenY","type":"address"}],"stateMutability":"pure","type":"function"},{"inputs":[],"name":"getReserves","outputs":[{"name":"reserveX","type":"uint128"},{"name":"reserveY","type":"uint128"}],"stateMutability":"view","type":"function"},{"inputs":[],"name":"getActiveId","outputs":[{"name":"activeId","type":"uint24"}],"stateMutability":"view","type":"function"},{"inputs":[],"name":"getBinStep","outputs":[{"name":"binStep","type":"uint16"}],"stateMutability":"pure","type":"function"},{"inputs":[{"name":"id","type":"uint24"}],"name":"getBin","outputs":[{"name":"binReserveX","type":"uint128"},{"name":"binReserveY","type":"uint128"}],"stateMutability":"view","type":"function"}]`

const LBRouterABI = `[{"inputs":[{"name":"amountIn","type":"uint256"},{"name":"amountOutMin","type":"uint256"},{"components":[{"name":"pairBinSteps","type":"uint256[]"},{"name":"versions","type":"uint8[]"},{"name":"tokenPath","type":"address[]"}],"name":"path","type":"tuple"},{"name":"to","type":"address"},{"name":"deadline","type":"uint256"}],"name":"swapExactTokensForTokens","outputs":[{"name":"amountOut","type":"uint256"}],"stateMutability":"nonpayable","type":"function"}]`

const LBQuoterABI = `[{"inputs":[{"name":"route","type":"address[]"},{"name":"amountIn","type":"uint128"}],"name":"findBestPathFromAmountIn","outputs":[{"components":[{"name":"route","type":"address[]"},{"name":"pairs","type":"address[]"},{"name":"binSteps","type":"uint256[]"},{"name":"versions","type":"uint8[]"},{"name":"amounts","type":"uint128[]"},{"name":"virtualAmountsWithoutSlippage","type":"uint128[]"},{"name":"fees","type":"uint128[]"}],"name":"quote","type":"tuple"}],"stateMutability":"view","type":"function"}]`

// Balancer V3 ABIs

const BalancerV3VaultABI = `[{"inputs":[{"name":"pool","type":"address"}],"name":"getPoolTokens","outputs":[{"name":"tokens","type":"address[]"}],"stateMutability":"view","type":"function"},{"inputs":[{"name":"pool","type":"address"}],"name":"getCurrentLiveBalances","outputs":[{"name":"balancesLiveScaled18","type":"uint256[]"}],"stateMutability":"view","type":"function"},{"inputs":[{"name":"pool","type":"address"}],"name":"isPoolRegistered","outputs":[{"name":"registered","type":"bool"}],"stateMutability":"view","type":"function"},{"inputs":[{"name":"pool","type":"address"}],"name":"isPoolInitialized","outputs":[{"name":"initialized","type":"bool"}],"stateMutability":"view","type":"function"}]`

const BalancerV3RouterABI = `[{"inputs":[{"name":"pool","type":"address"},{"name":"tokenIn","type":"address"},{"name":"tokenOut","type":"address"},{"name":"exactAmountIn","type":"uint256"},{"name":"minAmountOut","type":"uint256"},{"name":"deadline","type":"uint256"},{"name":"wethIsEth","type":"bool"},{"name":"userData","type":"bytes"}],"name":"swapSingleTokenExactIn","outputs":[{"name":"amountOut","type":"uint256"}],"stateMutability":"payable","type":"function"},{"inputs":[{"name":"pool","type":"address"},{"name":"tokenIn","type":"address"},{"name":"tokenOut","type":"address"},{"name":"exactAmountIn","type":"uint256"},{"name":"sender","type":"address"},{"name":"userData","type":"bytes"}],"name":"querySwapSingleTokenExactIn","outputs":[{"name":"amountOut","type":"uint256"}],"stateMutability":"nonpayable","type":"function"}]`

// Balancer V3 Pool Factory ABI (for pool enumeration)

const BalancerV3PoolFactoryABI = `[{"inputs":[],"name":"getPoolCount","outputs":[{"name":"","type":"uint256"}],"stateMutability":"view","type":"function"},{"inputs":[],"name":"getPools","outputs":[{"name":"","type":"address[]"}],"stateMutability":"view","type":"function"},{"inputs":[{"name":"start","type":"uint256"},{"name":"count","type":"uint256"}],"name":"getPoolsInRange","outputs":[{"name":"pools","type":"address[]"}],"stateMutability":"view","type":"function"},{"inputs":[{"name":"pool","type":"address"}],"name":"isPoolFromFactory","outputs":[{"name":"","type":"bool"}],"stateMutability":"view","type":"function"}]`

// Fluid DEX ABIs

// FluidDexResolverABI — uses getDexEntireData / getAllDexAddresses for pool discovery.
// Note: getAllDexEntireDatas returns very complex nested structs; we use raw byte parsing for pool addresses.
const FluidDexResolverABI = `[{"inputs":[{"name":"dex_","type":"address"}],"name":"getDexEntireData","outputs":[{"components":[{"name":"dex","type":"address"},{"name":"dexId","type":"uint256"},{"name":"token0","type":"address"},{"name":"token1","type":"address"},{"name":"fee","type":"uint256"}],"name":"data_","type":"tuple"}],"stateMutability":"nonpayable","type":"function"},{"inputs":[{"name":"dex_","type":"address"}],"name":"getDexState","outputs":[{"components":[{"name":"lastToLastStoredPrice","type":"uint256"},{"name":"lastStoredPrice","type":"uint256"},{"name":"centerPrice","type":"uint256"},{"name":"isSwapAndArbitragePaused","type":"bool"}],"name":"state_","type":"tuple"}],"stateMutability":"nonpayable","type":"function"}]`

// FluidDexPoolABI — pool-level functions. Uses constantsView() for token addresses (NOT token0/token1).
const FluidDexPoolABI = `[{"inputs":[{"name":"swap0to1_","type":"bool"},{"name":"amountIn_","type":"uint256"},{"name":"amountOutMin_","type":"uint256"},{"name":"to_","type":"address"}],"name":"swapIn","outputs":[{"name":"amountOut_","type":"uint256"}],"stateMutability":"payable","type":"function"},{"inputs":[{"name":"swap0to1_","type":"bool"},{"name":"amountOut_","type":"uint256"},{"name":"amountInMax_","type":"uint256"},{"name":"to_","type":"address"}],"name":"swapOut","outputs":[{"name":"amountIn_","type":"uint256"}],"stateMutability":"payable","type":"function"},{"inputs":[],"name":"constantsView","outputs":[{"components":[{"name":"dexId","type":"uint256"},{"name":"liquidity","type":"address"},{"name":"factory","type":"address"},{"name":"token0","type":"address"},{"name":"token1","type":"address"}],"name":"","type":"tuple"}],"stateMutability":"view","type":"function"}]`
