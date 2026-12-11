package common

import (
	"testing"
)

func TestTokenPairString(t *testing.T) {
	pair := &TokenPair{
		Token0: &Token{Symbol: "WETH"},
		Token1: &Token{Symbol: "USDC"},
	}
	result := pair.String()
	expected := "WETH/USDC"
	if result != expected {
		t.Errorf("TokenPair.String() = %q, want %q", result, expected)
	}
}

func TestChainTypeConstants(t *testing.T) {
	chains := []ChainType{ChainTON, ChainBSC, ChainArbitrum, ChainSolana}
	seen := make(map[ChainType]bool)
	for _, c := range chains {
		if c == "" {
			t.Error("chain type should not be empty")
		}
		if seen[c] {
			t.Errorf("duplicate chain type: %s", c)
		}
		seen[c] = true
	}
}

func TestTxStatusConstants(t *testing.T) {
	statuses := []TxStatus{TxStatusPending, TxStatusConfirmed, TxStatusFailed}
	seen := make(map[TxStatus]bool)
	for _, s := range statuses {
		if s == "" {
			t.Error("tx status should not be empty")
		}
		if seen[s] {
			t.Errorf("duplicate tx status: %s", s)
		}
		seen[s] = true
	}
}

func TestDEXTypeConstants(t *testing.T) {
	types := []DEXType{
		DEXTypeUniswapV2, DEXTypeUniswapV3,
		DEXTypeSTONfi, DEXTypeDedust,
		DEXTypeRaydium, DEXTypeOrca,
	}
	seen := make(map[DEXType]bool)
	for _, dt := range types {
		if dt == "" {
			t.Error("DEX type should not be empty")
		}
		if seen[dt] {
			t.Errorf("duplicate DEX type: %s", dt)
		}
		seen[dt] = true
	}
}
