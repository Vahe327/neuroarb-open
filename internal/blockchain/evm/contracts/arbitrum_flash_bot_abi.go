package contracts

// ArbitrumFlashBotABI is the ABI JSON string for the ArbitrumFlashBot contract.
// This is used to encode/decode calls to the contract via abi.JSON().
//
// Structs:
//   - PoolInfo:     pool registration data (address, type, tokens, decimals, fee, active)
//   - ReserveData:  reserve scan results (V2 reserves, V3 sqrtPrice/tick/liq, LB reserveX/Y/activeId)
//   - SwapStep:     single swap hop (poolIndex, direction, minOut)
//   - ArbParams:    full arbitrage parameters (flashToken, flashAmount, steps, minProfit, deadline)
const ArbitrumFlashBotABI = `[
	{
		"inputs": [
			{
				"name": "indices",
				"type": "uint256[]"
			}
		],
		"name": "scanReserves",
		"outputs": [
			{
				"name": "",
				"type": "tuple[]",
				"components": [
					{"name": "poolIndex", "type": "uint256"},
					{"name": "success", "type": "bool"},
					{"name": "reserve0", "type": "uint112"},
					{"name": "reserve1", "type": "uint112"},
					{"name": "sqrtPriceX96", "type": "uint160"},
					{"name": "tick", "type": "int24"},
					{"name": "liq", "type": "uint128"},
					{"name": "dynamicFee", "type": "uint16"},
					{"name": "reserveX", "type": "uint256"},
					{"name": "reserveY", "type": "uint256"},
					{"name": "activeId", "type": "uint256"},
					{"name": "binStep", "type": "uint16"}
				]
			}
		],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "scanAllActive",
		"outputs": [
			{
				"name": "",
				"type": "tuple[]",
				"components": [
					{"name": "poolIndex", "type": "uint256"},
					{"name": "success", "type": "bool"},
					{"name": "reserve0", "type": "uint112"},
					{"name": "reserve1", "type": "uint112"},
					{"name": "sqrtPriceX96", "type": "uint160"},
					{"name": "tick", "type": "int24"},
					{"name": "liq", "type": "uint128"},
					{"name": "dynamicFee", "type": "uint16"},
					{"name": "reserveX", "type": "uint256"},
					{"name": "reserveY", "type": "uint256"},
					{"name": "activeId", "type": "uint256"},
					{"name": "binStep", "type": "uint16"}
				]
			}
		],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [
			{
				"name": "steps",
				"type": "tuple[]",
				"components": [
					{"name": "poolIndex", "type": "uint256"},
					{"name": "zeroForOne", "type": "bool"},
					{"name": "amountOutMin", "type": "uint256"}
				]
			},
			{
				"name": "startAmount",
				"type": "uint256"
			}
		],
		"name": "simulateRoute",
		"outputs": [
			{"name": "", "type": "uint256"}
		],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "getPoolCount",
		"outputs": [
			{"name": "", "type": "uint256"}
		],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "index", "type": "uint256"}
		],
		"name": "getPool",
		"outputs": [
			{
				"name": "",
				"type": "tuple",
				"components": [
					{"name": "pool", "type": "address"},
					{"name": "poolType", "type": "uint8"},
					{"name": "token0", "type": "address"},
					{"name": "token1", "type": "address"},
					{"name": "decimals0", "type": "uint8"},
					{"name": "decimals1", "type": "uint8"},
					{"name": "fee", "type": "uint24"},
					{"name": "active", "type": "bool"}
				]
			}
		],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [
			{
				"name": "indices",
				"type": "uint256[]"
			}
		],
		"name": "getPoolBatch",
		"outputs": [
			{
				"name": "",
				"type": "tuple[]",
				"components": [
					{"name": "pool", "type": "address"},
					{"name": "poolType", "type": "uint8"},
					{"name": "token0", "type": "address"},
					{"name": "token1", "type": "address"},
					{"name": "decimals0", "type": "uint8"},
					{"name": "decimals1", "type": "uint8"},
					{"name": "fee", "type": "uint24"},
					{"name": "active", "type": "bool"}
				]
			}
		],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "tokenA", "type": "address"},
			{"name": "tokenB", "type": "address"}
		],
		"name": "getPoolsByPair",
		"outputs": [
			{"name": "", "type": "uint256[]"}
		],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "getPairCount",
		"outputs": [
			{"name": "", "type": "uint256"}
		],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "offset", "type": "uint256"},
			{"name": "limit", "type": "uint256"}
		],
		"name": "getPairKeys",
		"outputs": [
			{"name": "", "type": "bytes32[]"},
			{"name": "", "type": "uint256"}
		],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "index", "type": "uint256"}
		],
		"name": "isPoolActive",
		"outputs": [
			{"name": "", "type": "bool"},
			{"name": "", "type": "address"},
			{"name": "", "type": "uint8"}
		],
		"stateMutability": "view",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "amountIn", "type": "uint256"},
			{"name": "reserveIn", "type": "uint256"},
			{"name": "reserveOut", "type": "uint256"},
			{"name": "feeBps", "type": "uint256"}
		],
		"name": "getV2AmountOut",
		"outputs": [
			{"name": "", "type": "uint256"}
		],
		"stateMutability": "pure",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "amountIn", "type": "uint256"},
			{"name": "sqrtPriceX96", "type": "uint160"},
			{"name": "liq", "type": "uint128"},
			{"name": "fee", "type": "uint24"},
			{"name": "zeroForOne", "type": "bool"}
		],
		"name": "getV3AmountOut",
		"outputs": [
			{"name": "", "type": "uint256"}
		],
		"stateMutability": "pure",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "amountIn", "type": "uint256"},
			{"name": "reserveX", "type": "uint256"},
			{"name": "reserveY", "type": "uint256"},
			{"name": "activeId", "type": "uint256"},
			{"name": "binStep", "type": "uint16"},
			{"name": "swapForY", "type": "bool"}
		],
		"name": "getLBAmountOut",
		"outputs": [
			{"name": "", "type": "uint256"}
		],
		"stateMutability": "pure",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "amountIn", "type": "uint256"},
			{"name": "reserveIn", "type": "uint256"},
			{"name": "reserveOut", "type": "uint256"},
			{"name": "decimalsIn", "type": "uint8"},
			{"name": "decimalsOut", "type": "uint8"},
			{"name": "feeBps", "type": "uint256"}
		],
		"name": "getSolidlyStableAmountOut",
		"outputs": [
			{"name": "", "type": "uint256"}
		],
		"stateMutability": "pure",
		"type": "function"
	},
	{
		"inputs": [
			{
				"name": "info",
				"type": "tuple",
				"components": [
					{"name": "pool", "type": "address"},
					{"name": "poolType", "type": "uint8"},
					{"name": "token0", "type": "address"},
					{"name": "token1", "type": "address"},
					{"name": "decimals0", "type": "uint8"},
					{"name": "decimals1", "type": "uint8"},
					{"name": "fee", "type": "uint24"},
					{"name": "active", "type": "bool"}
				]
			}
		],
		"name": "registerPool",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{
				"name": "infos",
				"type": "tuple[]",
				"components": [
					{"name": "pool", "type": "address"},
					{"name": "poolType", "type": "uint8"},
					{"name": "token0", "type": "address"},
					{"name": "token1", "type": "address"},
					{"name": "decimals0", "type": "uint8"},
					{"name": "decimals1", "type": "uint8"},
					{"name": "fee", "type": "uint24"},
					{"name": "active", "type": "bool"}
				]
			}
		],
		"name": "registerPoolBatch",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "index", "type": "uint256"}
		],
		"name": "deactivatePool",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "index", "type": "uint256"}
		],
		"name": "reactivatePool",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "index", "type": "uint256"},
			{"name": "newFee", "type": "uint24"}
		],
		"name": "updatePoolFee",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{
				"name": "params",
				"type": "tuple",
				"components": [
					{"name": "flashToken", "type": "address"},
					{"name": "flashAmount", "type": "uint256"},
					{
						"name": "steps",
						"type": "tuple[]",
						"components": [
							{"name": "poolIndex", "type": "uint256"},
							{"name": "zeroForOne", "type": "bool"},
							{"name": "amountOutMin", "type": "uint256"}
						]
					},
					{"name": "minProfit", "type": "uint256"},
					{"name": "deadline", "type": "uint256"}
				]
			}
		],
		"name": "executeWithCheck",
		"outputs": [
			{"name": "", "type": "uint256"}
		],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "", "type": "address"}
		],
		"name": "setBrain",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "", "type": "address"}
		],
		"name": "setBalancerVault",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "", "type": "address"}
		],
		"name": "addV3Factory",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "", "type": "address"}
		],
		"name": "removeV3Factory",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "", "type": "uint256"}
		],
		"name": "setMaxGasPrice",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "", "type": "uint256"}
		],
		"name": "setMinProfitWei",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "pause",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "unpause",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "", "type": "address"}
		],
		"name": "transferOwnership",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "acceptOwnership",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{"name": "", "type": "address"},
			{"name": "", "type": "uint256"}
		],
		"name": "withdraw",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [],
		"name": "withdrawETH",
		"outputs": [],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"anonymous": false,
		"inputs": [
			{"indexed": true, "name": "tradeId", "type": "uint256"},
			{"indexed": false, "name": "flashToken", "type": "address"},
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
			{"indexed": true, "name": "tradeId", "type": "uint256"},
			{"indexed": false, "name": "reason", "type": "string"}
		],
		"name": "TradeFailed",
		"type": "event"
	},
	{
		"anonymous": false,
		"inputs": [
			{"indexed": true, "name": "index", "type": "uint256"},
			{"indexed": false, "name": "pool", "type": "address"},
			{"indexed": false, "name": "poolType", "type": "uint8"}
		],
		"name": "PoolRegistered",
		"type": "event"
	},
	{
		"anonymous": false,
		"inputs": [
			{"indexed": true, "name": "index", "type": "uint256"}
		],
		"name": "PoolDeactivated",
		"type": "event"
	}
]`
