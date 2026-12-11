package executor

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
)

// bscContractMinProfitWei is the minimum profit floor enforced by the BSC flash arb contract.
// Trades below this minProfit will revert on-chain, so the Go side must cap minProfit to at least this value.
// 1e15 wei = 0.001 BNB ≈ $0.60 — prevents dust-profit executions that waste gas.
var bscContractMinProfitWei = big.NewInt(1e15)

//  BSC CONTRACT ABI BINDINGS — BSCFlashArbDirect (No Pool Registry)
//
//  BSCFlashArbDirect.sol passes pool addresses directly in calldata instead
//  of pool indices that reference an on-chain registry. This eliminates the
//  need for registerPool/registerPoolBatch calls (saves ~0.78 BNB for 79k pools).
//
//  DirectSwapStep: { pool address, poolType, zeroForOne, fee, amountOutMin }
//  DirectArbParams: { flashToken, flashAmount, steps[], minProfit, deadline, flashSource, flashPool }
//
//  Contract source: Contrackt/evm/contracts/BSCFlashArbDirect.sol

// BSCFlashArbDirectABI is the ABI for the BSCFlashArbDirect contract.
// Only includes executeWithCheck and simulateRoute — the two functions called from Go.
const BSCFlashArbDirectABI = `[
  {
    "inputs": [
      {
        "components": [
          { "internalType": "address", "name": "flashToken", "type": "address" },
          { "internalType": "uint256", "name": "flashAmount", "type": "uint256" },
          {
            "components": [
              { "internalType": "address", "name": "pool", "type": "address" },
              { "internalType": "uint8", "name": "poolType", "type": "uint8" },
              { "internalType": "bool", "name": "zeroForOne", "type": "bool" },
              { "internalType": "uint24", "name": "fee", "type": "uint24" },
              { "internalType": "uint256", "name": "amountOutMin", "type": "uint256" }
            ],
            "internalType": "struct DirectSwapStep[]",
            "name": "steps",
            "type": "tuple[]"
          },
          { "internalType": "uint256", "name": "minProfit", "type": "uint256" },
          { "internalType": "uint256", "name": "deadline", "type": "uint256" },
          { "internalType": "uint8", "name": "flashSource", "type": "uint8" },
          { "internalType": "address", "name": "flashPool", "type": "address" }
        ],
        "internalType": "struct DirectArbParams",
        "name": "params",
        "type": "tuple"
      }
    ],
    "name": "executeWithCheck",
    "outputs": [
      { "internalType": "uint256", "name": "profit", "type": "uint256" }
    ],
    "stateMutability": "nonpayable",
    "type": "function"
  },
  {
    "inputs": [
      {
        "components": [
          { "internalType": "address", "name": "pool", "type": "address" },
          { "internalType": "uint8", "name": "poolType", "type": "uint8" },
          { "internalType": "bool", "name": "zeroForOne", "type": "bool" },
          { "internalType": "uint24", "name": "fee", "type": "uint24" },
          { "internalType": "uint256", "name": "amountOutMin", "type": "uint256" }
        ],
        "internalType": "struct DirectSwapStep[]",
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
      { "internalType": "uint256", "name": "finalAmount", "type": "uint256" }
    ],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [{ "internalType": "address", "name": "factory", "type": "address" }],
    "name": "addV3Factory",
    "outputs": [],
    "stateMutability": "nonpayable",
    "type": "function"
  },
  {
    "inputs": [{ "internalType": "address", "name": "factory", "type": "address" }],
    "name": "addV2Factory",
    "outputs": [],
    "stateMutability": "nonpayable",
    "type": "function"
  },
  {
    "inputs": [{ "internalType": "address", "name": "", "type": "address" }],
    "name": "approvedV3Factories",
    "outputs": [{ "internalType": "bool", "name": "", "type": "bool" }],
    "stateMutability": "view",
    "type": "function"
  },
  {
    "inputs": [{ "internalType": "address", "name": "", "type": "address" }],
    "name": "approvedV2Factories",
    "outputs": [{ "internalType": "bool", "name": "", "type": "bool" }],
    "stateMutability": "view",
    "type": "function"
  }
]`

// DirectSwapStepParam mirrors DirectSwapStep in BSCFlashArbDirect.sol.
// Pool address is passed directly instead of a registry index.
type DirectSwapStepParam struct {
	Pool         common.Address // pool contract address (NOT an index)
	PoolType     uint8          // 0=V2, 1=V3, 2=Solidly, 3=DODO
	ZeroForOne   bool
	Fee          *big.Int // uint24 in Solidity → *big.Int in go-ethereum ABI
	AmountOutMin *big.Int
}

// BSCDirectArbParamsInput mirrors DirectArbParams in BSCFlashArbDirect.sol for ABI encoding.
type BSCDirectArbParamsInput struct {
	FlashToken  common.Address
	FlashAmount *big.Int
	Steps       []DirectSwapStepParam
	MinProfit   *big.Int
	Deadline    *big.Int
	FlashSource uint8
	FlashPool   common.Address
}

// BSC Flash loan source types (matches FlashSource enum in BSCFlashArbDirect.sol)
const (
	BSCFlashSourcePCSV3  = 0 // PancakeSwap V3 flash()
	BSCFlashSourcePCSV2  = 1 // PancakeSwap V2 flash swap (pancakeCall)
	BSCFlashSourceDODO   = 2 // DODO V2 flashLoan
	BSCFlashSourceBiSwap = 3 // BiSwap flash swap
	BSCFlashSourceThena  = 4 // Thena flash
	BSCFlashSourceAAVE   = 5 // AAVE V3 flashLoanSimple
)

// BSC DEX pool types (matches PoolType enum in BSCFlashArbDirect.sol)
const (
	BSCPoolTypeV2      = 0 // UniswapV2/PancakeSwap/BiSwap/ApeSwap
	BSCPoolTypeV3      = 1 // UniswapV3/PancakeSwap V3
	BSCPoolTypeSolidly = 2 // Solidly/Thena (stable + volatile)
	BSCPoolTypeDODO    = 3 // DODO DSP/DPP
)

// Known BSC contract addresses
var (
	// PancakeSwap V3 Factory — used for flash loans (0% fee)
	bscPCSV3Factory = "0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865"

	// DODO V2 factories — DPP and DSP pools provide free flash loans
	bscDODODPPFactory = "0xafe0A75DFFb395eaaBd0a7E1BBbd0b11f8609eeF"
	bscDODODSPFactory = "0x0fb9815938AD069Bf90E14FE6C596c514BedE767"

	// AAVE V3 Pool on BSC
	bscAAVEPool = "0x6807dc923806fE8Fd134338EABCA509979a7e0cB"

	// Multicall3 — used for batch RPC calls
	bscMulticall3 = "0xcA11bde05977b3631167028862bE2a173976CA11"
)
