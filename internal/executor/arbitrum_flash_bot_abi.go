package executor

// ArbitrumFlashBotABI is the ABI JSON string for the ArbitrumFlashBot contract.
// Generated from Contrackt/evm/contracts/ArbitrumFlashBot.sol.
//
// Key functions:
//   - scanReserves(uint256[] indices) view returns (ReserveData[])
//   - simulateRoute(SwapStep[] steps, uint256 startAmount) view returns (uint256)
//   - executeWithCheck(ArbParams params) returns (uint256 profit)
//   - executeWithoutCheck(ArbParams params) returns (uint256 profit)
//
// Key events:
//   - TradeExecuted(uint256 indexed tradeId, address flashToken, uint256 flashAmount, uint256 profit, uint8 hops, uint256 gasUsed)
const ArbitrumFlashBotABI = `[
  {
    "inputs": [
      {
        "internalType": "uint256[]",
        "name": "indices",
        "type": "uint256[]"
      }
    ],
    "name": "scanReserves",
    "outputs": [
      {
        "components": [
          { "internalType": "uint256", "name": "poolIndex", "type": "uint256" },
          { "internalType": "bool", "name": "success", "type": "bool" },
          { "internalType": "uint112", "name": "reserve0", "type": "uint112" },
          { "internalType": "uint112", "name": "reserve1", "type": "uint112" },
          { "internalType": "uint160", "name": "sqrtPriceX96", "type": "uint160" },
          { "internalType": "int24", "name": "tick", "type": "int24" },
          { "internalType": "uint128", "name": "liq", "type": "uint128" },
          { "internalType": "uint16", "name": "dynamicFee", "type": "uint16" },
          { "internalType": "uint256", "name": "reserveX", "type": "uint256" },
          { "internalType": "uint256", "name": "reserveY", "type": "uint256" },
          { "internalType": "uint256", "name": "activeId", "type": "uint256" },
          { "internalType": "uint16", "name": "binStep", "type": "uint16" }
        ],
        "internalType": "struct ReserveData[]",
        "name": "results",
        "type": "tuple[]"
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
        "components": [
          { "internalType": "uint256", "name": "poolIndex", "type": "uint256" },
          { "internalType": "bool", "name": "success", "type": "bool" },
          { "internalType": "uint112", "name": "reserve0", "type": "uint112" },
          { "internalType": "uint112", "name": "reserve1", "type": "uint112" },
          { "internalType": "uint160", "name": "sqrtPriceX96", "type": "uint160" },
          { "internalType": "int24", "name": "tick", "type": "int24" },
          { "internalType": "uint128", "name": "liq", "type": "uint128" },
          { "internalType": "uint16", "name": "dynamicFee", "type": "uint16" },
          { "internalType": "uint256", "name": "reserveX", "type": "uint256" },
          { "internalType": "uint256", "name": "reserveY", "type": "uint256" },
          { "internalType": "uint256", "name": "activeId", "type": "uint256" },
          { "internalType": "uint16", "name": "binStep", "type": "uint16" }
        ],
        "internalType": "struct ReserveData[]",
        "name": "results",
        "type": "tuple[]"
      }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [
      {
        "components": [
          { "internalType": "uint256", "name": "poolIndex", "type": "uint256" },
          { "internalType": "bool", "name": "zeroForOne", "type": "bool" },
          { "internalType": "uint256", "name": "amountOutMin", "type": "uint256" }
        ],
        "internalType": "struct SwapStep[]",
        "name": "steps",
        "type": "tuple[]"
      },
      {
        "internalType": "uint256",
        "name": "startAmount",
        "type": "uint256"
      }
    ],
    "name": "simulateRoute",
    "outputs": [
      {
        "internalType": "uint256",
        "name": "expectedOutput",
        "type": "uint256"
      }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [
      {
        "components": [
          { "internalType": "address", "name": "flashToken", "type": "address" },
          { "internalType": "uint256", "name": "flashAmount", "type": "uint256" },
          {
            "components": [
              { "internalType": "uint256", "name": "poolIndex", "type": "uint256" },
              { "internalType": "bool", "name": "zeroForOne", "type": "bool" },
              { "internalType": "uint256", "name": "amountOutMin", "type": "uint256" }
            ],
            "internalType": "struct SwapStep[]",
            "name": "steps",
            "type": "tuple[]"
          },
          { "internalType": "uint256", "name": "minProfit", "type": "uint256" },
          { "internalType": "uint256", "name": "deadline", "type": "uint256" },
          { "internalType": "uint8", "name": "flashSource", "type": "uint8" }
        ],
        "internalType": "struct ArbParams",
        "name": "params",
        "type": "tuple"
      }
    ],
    "name": "executeWithCheck",
    "outputs": [
      {
        "internalType": "uint256",
        "name": "profit",
        "type": "uint256"
      }
    ],
    "stateMutability": "nonpayable",
    "type": "function"
  },
  {
    "inputs": [
      {
        "components": [
          { "internalType": "address", "name": "flashToken", "type": "address" },
          { "internalType": "uint256", "name": "flashAmount", "type": "uint256" },
          {
            "components": [
              { "internalType": "uint256", "name": "poolIndex", "type": "uint256" },
              { "internalType": "bool", "name": "zeroForOne", "type": "bool" },
              { "internalType": "uint256", "name": "amountOutMin", "type": "uint256" }
            ],
            "internalType": "struct SwapStep[]",
            "name": "steps",
            "type": "tuple[]"
          },
          { "internalType": "uint256", "name": "minProfit", "type": "uint256" },
          { "internalType": "uint256", "name": "deadline", "type": "uint256" },
          { "internalType": "uint8", "name": "flashSource", "type": "uint8" }
        ],
        "internalType": "struct ArbParams",
        "name": "params",
        "type": "tuple"
      }
    ],
    "name": "executeWithoutCheck",
    "outputs": [
      {
        "internalType": "uint256",
        "name": "profit",
        "type": "uint256"
      }
    ],
    "stateMutability": "nonpayable",
    "type": "function"
  },
  {
    "inputs": [
      { "internalType": "uint256", "name": "index", "type": "uint256" }
    ],
    "name": "getPool",
    "outputs": [
      {
        "components": [
          { "internalType": "address", "name": "pool", "type": "address" },
          { "internalType": "uint8", "name": "poolType", "type": "uint8" },
          { "internalType": "address", "name": "token0", "type": "address" },
          { "internalType": "address", "name": "token1", "type": "address" },
          { "internalType": "uint8", "name": "decimals0", "type": "uint8" },
          { "internalType": "uint8", "name": "decimals1", "type": "uint8" },
          { "internalType": "uint24", "name": "fee", "type": "uint24" },
          { "internalType": "bool", "name": "active", "type": "bool" }
        ],
        "internalType": "struct PoolInfo",
        "name": "",
        "type": "tuple"
      }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [],
    "name": "getPoolCount",
    "outputs": [
      { "internalType": "uint256", "name": "", "type": "uint256" }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [
      { "internalType": "uint256[]", "name": "indices", "type": "uint256[]" }
    ],
    "name": "getPoolBatch",
    "outputs": [
      {
        "components": [
          { "internalType": "address", "name": "pool", "type": "address" },
          { "internalType": "uint8", "name": "poolType", "type": "uint8" },
          { "internalType": "address", "name": "token0", "type": "address" },
          { "internalType": "address", "name": "token1", "type": "address" },
          { "internalType": "uint8", "name": "decimals0", "type": "uint8" },
          { "internalType": "uint8", "name": "decimals1", "type": "uint8" },
          { "internalType": "uint24", "name": "fee", "type": "uint24" },
          { "internalType": "bool", "name": "active", "type": "bool" }
        ],
        "internalType": "struct PoolInfo[]",
        "name": "infos",
        "type": "tuple[]"
      }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [
      { "internalType": "address", "name": "tokenA", "type": "address" },
      { "internalType": "address", "name": "tokenB", "type": "address" }
    ],
    "name": "getPoolsByPair",
    "outputs": [
      { "internalType": "uint256[]", "name": "indices", "type": "uint256[]" }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [],
    "name": "getPairCount",
    "outputs": [
      { "internalType": "uint256", "name": "", "type": "uint256" }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [
      {
        "components": [
          { "internalType": "address", "name": "pool", "type": "address" },
          { "internalType": "uint8", "name": "poolType", "type": "uint8" },
          { "internalType": "address", "name": "token0", "type": "address" },
          { "internalType": "address", "name": "token1", "type": "address" },
          { "internalType": "uint8", "name": "decimals0", "type": "uint8" },
          { "internalType": "uint8", "name": "decimals1", "type": "uint8" },
          { "internalType": "uint24", "name": "fee", "type": "uint24" },
          { "internalType": "bool", "name": "active", "type": "bool" }
        ],
        "internalType": "struct PoolInfo",
        "name": "info",
        "type": "tuple"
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
        "components": [
          { "internalType": "address", "name": "pool", "type": "address" },
          { "internalType": "uint8", "name": "poolType", "type": "uint8" },
          { "internalType": "address", "name": "token0", "type": "address" },
          { "internalType": "address", "name": "token1", "type": "address" },
          { "internalType": "uint8", "name": "decimals0", "type": "uint8" },
          { "internalType": "uint8", "name": "decimals1", "type": "uint8" },
          { "internalType": "uint24", "name": "fee", "type": "uint24" },
          { "internalType": "bool", "name": "active", "type": "bool" }
        ],
        "internalType": "struct PoolInfo[]",
        "name": "infos",
        "type": "tuple[]"
      }
    ],
    "name": "registerPoolBatch",
    "outputs": [],
    "stateMutability": "nonpayable",
    "type": "function"
  },
  {
    "inputs": [
      { "internalType": "uint256", "name": "index", "type": "uint256" }
    ],
    "name": "deactivatePool",
    "outputs": [],
    "stateMutability": "nonpayable",
    "type": "function"
  },
  {
    "inputs": [
      { "internalType": "uint256", "name": "index", "type": "uint256" }
    ],
    "name": "reactivatePool",
    "outputs": [],
    "stateMutability": "nonpayable",
    "type": "function"
  },
  {
    "inputs": [
      { "internalType": "uint256", "name": "amountIn", "type": "uint256" },
      { "internalType": "uint256", "name": "reserveIn", "type": "uint256" },
      { "internalType": "uint256", "name": "reserveOut", "type": "uint256" },
      { "internalType": "uint256", "name": "feeBps", "type": "uint256" }
    ],
    "name": "getV2AmountOut",
    "outputs": [
      { "internalType": "uint256", "name": "amountOut", "type": "uint256" }
    ],
    "stateMutability": "pure",
    "type": "function"
  },
  {
    "inputs": [
      { "internalType": "uint256", "name": "amountIn", "type": "uint256" },
      { "internalType": "uint160", "name": "sqrtPriceX96", "type": "uint160" },
      { "internalType": "uint128", "name": "liq", "type": "uint128" },
      { "internalType": "uint24", "name": "fee", "type": "uint24" },
      { "internalType": "bool", "name": "zeroForOne", "type": "bool" }
    ],
    "name": "getV3AmountOut",
    "outputs": [
      { "internalType": "uint256", "name": "amountOut", "type": "uint256" }
    ],
    "stateMutability": "pure",
    "type": "function"
  },
  {
    "inputs": [],
    "name": "owner",
    "outputs": [
      { "internalType": "address", "name": "", "type": "address" }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [],
    "name": "brain",
    "outputs": [
      { "internalType": "address", "name": "", "type": "address" }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [],
    "name": "paused",
    "outputs": [
      { "internalType": "bool", "name": "", "type": "bool" }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [],
    "name": "totalTrades",
    "outputs": [
      { "internalType": "uint256", "name": "", "type": "uint256" }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [],
    "name": "totalProfit",
    "outputs": [
      { "internalType": "uint256", "name": "", "type": "uint256" }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [],
    "name": "totalReverts",
    "outputs": [
      { "internalType": "uint256", "name": "", "type": "uint256" }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [],
    "name": "maxGasPrice",
    "outputs": [
      { "internalType": "uint256", "name": "", "type": "uint256" }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [],
    "name": "minProfitWei",
    "outputs": [
      { "internalType": "uint256", "name": "", "type": "uint256" }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [],
    "name": "balancerVault",
    "outputs": [
      { "internalType": "address", "name": "", "type": "address" }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [
      { "internalType": "address", "name": "_brain", "type": "address" }
    ],
    "name": "setBrain",
    "outputs": [],
    "stateMutability": "nonpayable",
    "type": "function"
  },
  {
    "inputs": [
      { "internalType": "address", "name": "factory", "type": "address" }
    ],
    "name": "addV3Factory",
    "outputs": [],
    "stateMutability": "nonpayable",
    "type": "function"
  },
  {
    "inputs": [
      { "internalType": "address", "name": "factory", "type": "address" }
    ],
    "name": "removeV3Factory",
    "outputs": [],
    "stateMutability": "nonpayable",
    "type": "function"
  },
  {
    "inputs": [
      { "internalType": "uint256", "name": "_maxGasPrice", "type": "uint256" }
    ],
    "name": "setMaxGasPrice",
    "outputs": [],
    "stateMutability": "nonpayable",
    "type": "function"
  },
  {
    "inputs": [
      { "internalType": "uint256", "name": "_minProfitWei", "type": "uint256" }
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
      { "internalType": "address", "name": "token", "type": "address" },
      { "internalType": "uint256", "name": "amount", "type": "uint256" }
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
    "inputs": [
      { "internalType": "uint256", "name": "index", "type": "uint256" },
      { "internalType": "uint24", "name": "newFee", "type": "uint24" }
    ],
    "name": "updatePoolFee",
    "outputs": [],
    "stateMutability": "nonpayable",
    "type": "function"
  },
  {
    "inputs": [
      { "internalType": "address", "name": "newOwner", "type": "address" }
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
    "inputs": [],
    "name": "pendingOwner",
    "outputs": [
      { "internalType": "address", "name": "", "type": "address" }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [
      { "internalType": "address", "name": "_vault", "type": "address" }
    ],
    "name": "setBalancerVault",
    "outputs": [],
    "stateMutability": "nonpayable",
    "type": "function"
  },
  {
    "inputs": [
      { "internalType": "uint256", "name": "index", "type": "uint256" }
    ],
    "name": "isPoolActive",
    "outputs": [
      { "internalType": "bool", "name": "active", "type": "bool" },
      { "internalType": "address", "name": "pool", "type": "address" },
      { "internalType": "uint8", "name": "poolType", "type": "uint8" }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [
      { "internalType": "uint256", "name": "offset", "type": "uint256" },
      { "internalType": "uint256", "name": "limit", "type": "uint256" }
    ],
    "name": "getPairKeys",
    "outputs": [
      { "internalType": "bytes32[]", "name": "keys", "type": "bytes32[]" },
      { "internalType": "uint256", "name": "total", "type": "uint256" }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [
      { "internalType": "address", "name": "", "type": "address" }
    ],
    "name": "approvedV3Factories",
    "outputs": [
      { "internalType": "bool", "name": "", "type": "bool" }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "anonymous": false,
    "inputs": [
      { "indexed": true, "internalType": "uint256", "name": "tradeId", "type": "uint256" },
      { "indexed": false, "internalType": "address", "name": "flashToken", "type": "address" },
      { "indexed": false, "internalType": "uint256", "name": "flashAmount", "type": "uint256" },
      { "indexed": false, "internalType": "uint256", "name": "profit", "type": "uint256" },
      { "indexed": false, "internalType": "uint8", "name": "hops", "type": "uint8" },
      { "indexed": false, "internalType": "uint256", "name": "gasUsed", "type": "uint256" }
    ],
    "name": "TradeExecuted",
    "type": "event"
  },
  {
    "anonymous": false,
    "inputs": [
      { "indexed": true, "internalType": "uint256", "name": "tradeId", "type": "uint256" },
      { "indexed": false, "internalType": "string", "name": "reason", "type": "string" }
    ],
    "name": "TradeFailed",
    "type": "event"
  },
  {
    "anonymous": false,
    "inputs": [
      { "indexed": true, "internalType": "uint256", "name": "index", "type": "uint256" },
      { "indexed": false, "internalType": "address", "name": "pool", "type": "address" },
      { "indexed": false, "internalType": "uint8", "name": "poolType", "type": "uint8" }
    ],
    "name": "PoolRegistered",
    "type": "event"
  },
  {
    "anonymous": false,
    "inputs": [
      { "indexed": true, "internalType": "uint256", "name": "index", "type": "uint256" }
    ],
    "name": "PoolDeactivated",
    "type": "event"
  }
]`
