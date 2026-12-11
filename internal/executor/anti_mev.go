package executor

import (
	"fmt"

	"github.com/shopspring/decimal"
)

// AntiMevStrategy represents the level of MEV protection to apply.
type AntiMevStrategy int

const (
	// StrategyDirect sends the transaction directly (small amounts, low risk).
	StrategyDirect AntiMevStrategy = iota
	// StrategyPrivateRPC routes through Flashbots Protect or similar private RPC.
	StrategyPrivateRPC
	// StrategyCommitReveal uses on-chain commit-reveal pattern (large amounts).
	StrategyCommitReveal
	// StrategyJitoBundle sends as a Jito bundle on Solana.
	StrategyJitoBundle
	// StrategyTimingRandom applies a random timing delay before submission.
	StrategyTimingRandom
	// StrategySplitTrade splits the trade into smaller sub-trades.
	StrategySplitTrade
)

// String returns the human-readable name of the anti-MEV strategy.
func (s AntiMevStrategy) String() string {
	switch s {
	case StrategyDirect:
		return "direct"
	case StrategyPrivateRPC:
		return "private_rpc"
	case StrategyCommitReveal:
		return "commit_reveal"
	case StrategyJitoBundle:
		return "jito_bundle"
	case StrategyTimingRandom:
		return "timing_random"
	case StrategySplitTrade:
		return "split_trade"
	default:
		return fmt.Sprintf("unknown(%d)", int(s))
	}
}

// PrivateRPCEndpoints maps chain names to their private/MEV-protected RPC endpoints.
var PrivateRPCEndpoints = map[string]string{
	"arbitrum":  "https://rpc.flashbots.net/arbitrum",
	"ethereum":  "https://rpc.flashbots.net",
	"base":      "https://rpc.flashbots.net/?hint=hash&originId=protect-website",
	"avalanche": "https://builder.mev.zone/ext/bc/C/rpc",
	"bsc":       "https://bsc-private.48.club",
}

// antiMevThresholdLargeUSD is the threshold above which commit-reveal or private RPC is preferred.
var antiMevThresholdLargeUSD = decimal.NewFromInt(50000)

// antiMevThresholdRiskHigh is the MEV risk score threshold for elevated protection.
var antiMevThresholdRiskHigh = decimal.NewFromFloat(0.5)

// SelectAntiMevStrategy chooses the appropriate MEV protection strategy
// based on the brain's risk assessment, flash loan amount, and target chain.
//
// Decision logic:
//   - Solana -> Jito Bundle (native MEV protection)
//   - TON -> Direct (no public mempool MEV)
//   - Amount > $50K AND risk > 0.5 -> Commit-Reveal
//   - Amount > $50K -> Private RPC
//   - Risk > 0.5 -> Private RPC
//   - Otherwise -> Direct
func SelectAntiMevStrategy(
	mevRisk decimal.Decimal,
	flashAmountUSD decimal.Decimal,
	chain string,
) AntiMevStrategy {
	// Solana: always use Jito bundles for MEV protection
	if chain == "solana" {
		return StrategyJitoBundle
	}

	// TON: no public mempool-based MEV, safe to send directly
	if chain == "ton" {
		return StrategyDirect
	}

	isLargeAmount := flashAmountUSD.GreaterThan(antiMevThresholdLargeUSD)
	isHighRisk := mevRisk.GreaterThan(antiMevThresholdRiskHigh)

	// Large amount + high risk: use commit-reveal (strongest EVM protection)
	if isLargeAmount && isHighRisk {
		return StrategyCommitReveal
	}

	// Large amount alone: use private RPC to hide from public mempool
	if isLargeAmount {
		return StrategyPrivateRPC
	}

	// High risk alone: use private RPC
	if isHighRisk {
		return StrategyPrivateRPC
	}

	// Low risk, small amount: send directly
	return StrategyDirect
}

// GetPrivateRPCEndpoint returns the private RPC URL for a given chain, if available.
// Returns empty string and an error if no private RPC is configured for the chain.
func GetPrivateRPCEndpoint(chain string) (string, error) {
	endpoint, ok := PrivateRPCEndpoints[chain]
	if !ok {
		return "", fmt.Errorf("no private RPC endpoint for chain %s", chain)
	}
	return endpoint, nil
}
