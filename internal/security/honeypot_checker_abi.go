package security

// HoneypotCheckerABI is the ABI for the stateless HoneypotChecker contract (Avalanche).
// Supports batchCheck (multiple tokens) and checkToken (single token).
// Called via eth_call with stateOverride to inject base token balance.
const HoneypotCheckerABI = `[
	{
		"inputs": [
			{
				"components": [
					{"internalType": "address", "name": "token", "type": "address"},
					{"internalType": "address", "name": "baseToken", "type": "address"},
					{"internalType": "address", "name": "router", "type": "address"},
					{"internalType": "enum HoneypotChecker.PoolType", "name": "poolType", "type": "uint8"},
					{"internalType": "uint24", "name": "fee", "type": "uint24"},
					{"internalType": "uint256", "name": "testAmount", "type": "uint256"}
				],
				"internalType": "struct HoneypotChecker.TokenCheckRequest[]",
				"name": "requests",
				"type": "tuple[]"
			}
		],
		"name": "batchCheck",
		"outputs": [
			{
				"components": [
					{"internalType": "bool", "name": "isHoneypot", "type": "bool"},
					{"internalType": "bool", "name": "canBuy", "type": "bool"},
					{"internalType": "bool", "name": "canSell", "type": "bool"},
					{"internalType": "uint16", "name": "buyTaxBps", "type": "uint16"},
					{"internalType": "uint16", "name": "sellTaxBps", "type": "uint16"},
					{"internalType": "uint8", "name": "riskScore", "type": "uint8"},
					{"internalType": "string", "name": "reason", "type": "string"}
				],
				"internalType": "struct HoneypotChecker.TokenCheckResult[]",
				"name": "results",
				"type": "tuple[]"
			}
		],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{
				"components": [
					{"internalType": "address", "name": "token", "type": "address"},
					{"internalType": "address", "name": "baseToken", "type": "address"},
					{"internalType": "address", "name": "router", "type": "address"},
					{"internalType": "enum HoneypotChecker.PoolType", "name": "poolType", "type": "uint8"},
					{"internalType": "uint24", "name": "fee", "type": "uint24"},
					{"internalType": "uint256", "name": "testAmount", "type": "uint256"}
				],
				"internalType": "struct HoneypotChecker.TokenCheckRequest",
				"name": "req",
				"type": "tuple"
			}
		],
		"name": "checkToken",
		"outputs": [
			{
				"components": [
					{"internalType": "bool", "name": "isHoneypot", "type": "bool"},
					{"internalType": "bool", "name": "canBuy", "type": "bool"},
					{"internalType": "bool", "name": "canSell", "type": "bool"},
					{"internalType": "uint16", "name": "buyTaxBps", "type": "uint16"},
					{"internalType": "uint16", "name": "sellTaxBps", "type": "uint16"},
					{"internalType": "uint8", "name": "riskScore", "type": "uint8"},
					{"internalType": "string", "name": "reason", "type": "string"}
				],
				"internalType": "struct HoneypotChecker.TokenCheckResult",
				"name": "result",
				"type": "tuple"
			}
		],
		"stateMutability": "nonpayable",
		"type": "function"
	}
]`

// BSCHoneypotCheckerABI is the ABI for the BSC-specific HoneypotChecker contract.
// Extended vs HoneypotCheckerABI:
//   - TokenCheckRequest has extraPool field (for DODO pool address)
//   - TokenCheckResult has isProxy, hasMint, hasBurn, hasAccessControl flags
//   - PoolType enum: 0=V2, 1=V3, 2=Solidly, 3=DODO (no LB)
const BSCHoneypotCheckerABI = `[
	{
		"inputs": [
			{
				"components": [
					{"internalType": "address", "name": "token", "type": "address"},
					{"internalType": "address", "name": "baseToken", "type": "address"},
					{"internalType": "address", "name": "router", "type": "address"},
					{"internalType": "enum BSCHoneypotChecker.PoolType", "name": "poolType", "type": "uint8"},
					{"internalType": "uint24", "name": "fee", "type": "uint24"},
					{"internalType": "uint256", "name": "testAmount", "type": "uint256"},
					{"internalType": "address", "name": "extraPool", "type": "address"}
				],
				"internalType": "struct BSCHoneypotChecker.TokenCheckRequest[]",
				"name": "requests",
				"type": "tuple[]"
			}
		],
		"name": "batchCheck",
		"outputs": [
			{
				"components": [
					{"internalType": "bool", "name": "isHoneypot", "type": "bool"},
					{"internalType": "bool", "name": "canBuy", "type": "bool"},
					{"internalType": "bool", "name": "canSell", "type": "bool"},
					{"internalType": "uint16", "name": "buyTaxBps", "type": "uint16"},
					{"internalType": "uint16", "name": "sellTaxBps", "type": "uint16"},
					{"internalType": "uint8", "name": "riskScore", "type": "uint8"},
					{"internalType": "string", "name": "reason", "type": "string"},
					{"internalType": "bool", "name": "isProxy", "type": "bool"},
					{"internalType": "bool", "name": "hasMint", "type": "bool"},
					{"internalType": "bool", "name": "hasBurn", "type": "bool"},
					{"internalType": "bool", "name": "hasAccessControl", "type": "bool"}
				],
				"internalType": "struct BSCHoneypotChecker.TokenCheckResult[]",
				"name": "results",
				"type": "tuple[]"
			}
		],
		"stateMutability": "nonpayable",
		"type": "function"
	},
	{
		"inputs": [
			{
				"components": [
					{"internalType": "address", "name": "token", "type": "address"},
					{"internalType": "address", "name": "baseToken", "type": "address"},
					{"internalType": "address", "name": "router", "type": "address"},
					{"internalType": "enum BSCHoneypotChecker.PoolType", "name": "poolType", "type": "uint8"},
					{"internalType": "uint24", "name": "fee", "type": "uint24"},
					{"internalType": "uint256", "name": "testAmount", "type": "uint256"},
					{"internalType": "address", "name": "extraPool", "type": "address"}
				],
				"internalType": "struct BSCHoneypotChecker.TokenCheckRequest",
				"name": "req",
				"type": "tuple"
			}
		],
		"name": "checkToken",
		"outputs": [
			{
				"components": [
					{"internalType": "bool", "name": "isHoneypot", "type": "bool"},
					{"internalType": "bool", "name": "canBuy", "type": "bool"},
					{"internalType": "bool", "name": "canSell", "type": "bool"},
					{"internalType": "uint16", "name": "buyTaxBps", "type": "uint16"},
					{"internalType": "uint16", "name": "sellTaxBps", "type": "uint16"},
					{"internalType": "uint8", "name": "riskScore", "type": "uint8"},
					{"internalType": "string", "name": "reason", "type": "string"},
					{"internalType": "bool", "name": "isProxy", "type": "bool"},
					{"internalType": "bool", "name": "hasMint", "type": "bool"},
					{"internalType": "bool", "name": "hasBurn", "type": "bool"},
					{"internalType": "bool", "name": "hasAccessControl", "type": "bool"}
				],
				"internalType": "struct BSCHoneypotChecker.TokenCheckResult",
				"name": "result",
				"type": "tuple"
			}
		],
		"stateMutability": "nonpayable",
		"type": "function"
	}
]`
