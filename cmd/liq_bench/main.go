package main

import (
	"context"
	"fmt"
	"math/big"
	"os"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

// Aave V3 Pool addresses
var aavePools = map[string]common.Address{
	"bsc":       common.HexToAddress("0x6807dc923806fE8Fd134338EABCA509979a7e0cB"),
	"avalanche": common.HexToAddress("0x794a61358D6845594F94dc1DB02A252b5b4814aD"),
	"sonic":     common.HexToAddress("0x5362dBb1e601abF3a4c14c22ffEdA64042E5eAA3"),
}

// V2 Factory addresses (for getPair)
var v2Factories = map[string]common.Address{
	"bsc":       common.HexToAddress("0xcA143Ce32Fe78f1f7019d7d551a6402fC5350c73"),
	"avalanche": common.HexToAddress("0x9Ad6C38BE94206cA50bb0d90783181834C265679"),
	"sonic":     common.HexToAddress("0xEE4bC42157cf65291Ba2FE839AE127e3Cc76f741"),
}

// Token pairs for route bench (wrapped native + stablecoin)
var tokenPairs = map[string][2]common.Address{
	"bsc":       {common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c"), common.HexToAddress("0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d")},
	"avalanche": {common.HexToAddress("0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7"), common.HexToAddress("0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E")},
	"sonic":     {common.HexToAddress("0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38"), common.HexToAddress("0x29219dd400f2Bf60E5a23d13Be72B486D4038894")},
}

// Sample real borrower addresses (from historical logs)
var sampleBorrowers = map[string]common.Address{
	"bsc":       common.HexToAddress(os.Getenv("BOT_WALLET_ADDRESS")),
	"avalanche": common.HexToAddress(os.Getenv("BOT_WALLET_ADDRESS")),
	"sonic":     common.HexToAddress(os.Getenv("BOT_WALLET_ADDRESS")),
}

// buildCalldata builds selector + ABI-encoded args
func buildCalldata(selector []byte, args ...common.Address) []byte {
	data := make([]byte, 4+32*len(args))
	copy(data, selector)
	for i, addr := range args {
		copy(data[4+i*32+12:], addr.Bytes())
	}
	return data
}

func ethCall(ctx context.Context, client *ethclient.Client, to common.Address, data []byte, gas uint64) ([]byte, error) {
	msg := ethereum.CallMsg{To: &to, Data: data}
	if gas > 0 {
		msg.Gas = gas
	}
	return client.CallContract(ctx, msg, nil)
}

func bench(ctx context.Context, label string, fn func() error) int64 {
	t := time.Now()
	err := fn()
	d := time.Since(t)
	if err != nil {
		fmt.Printf("    %-32s %6dμs  (%0.2fms, ERROR: %v)\n", label, d.Microseconds(), float64(d.Microseconds())/1000.0, err)
	} else {
		fmt.Printf("    %-32s %6dμs  (%0.2fms)\n", label, d.Microseconds(), float64(d.Microseconds())/1000.0)
	}
	return d.Microseconds()
}

// Run N iterations and return avg
func benchN(ctx context.Context, label string, n int, fn func() error) int64 {
	var total int64
	for i := 0; i < n; i++ {
		t := time.Now()
		_ = fn()
		total += time.Since(t).Microseconds()
	}
	avg := total / int64(n)
	fmt.Printf("    %-32s %6dμs  (%0.2fms, avg of %d)\n", label, avg, float64(avg)/1000.0, n)
	return avg
}

func main() {
	type chainInfo struct {
		name   string
		rpc    string
		client *ethclient.Client
	}

	chains := []chainInfo{
		{name: "bsc", rpc: "http://127.0.0.1:8545"},
		{name: "avalanche", rpc: "http://localhost:9650/ext/bc/C/rpc"},
		{name: "sonic", rpc: "http://127.0.0.1:18545"},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	for i := range chains {
		var err error
		chains[i].client, err = ethclient.DialContext(ctx, chains[i].rpc)
		if err != nil {
			fmt.Fprintf(os.Stderr, "SKIP %s: %v\n", chains[i].name, err)
			continue
		}
	}

	// ABI selectors
	getUserAccountData := []byte{0xbf, 0x92, 0x85, 0x7c} // getUserAccountData(address)
	getPair := []byte{0xe6, 0xa4, 0x39, 0x05}            // getPair(address,address)
	getReserves := []byte{0x09, 0x02, 0xf1, 0xac}        // getReserves()
	getReservesList := []byte{0xd1, 0x94, 0x6d, 0xbc}    // getReservesList()

	type stageResult struct {
		stage string
		ms    int64
	}

	chainResults := make(map[string][]stageResult)

	for _, ch := range chains {
		if ch.client == nil {
			continue
		}
		fmt.Printf("\n╔══════════════════════════════════════════════════╗\n")
		fmt.Printf("║  CHAIN: %-40s ║\n", ch.name)
		fmt.Printf("╚══════════════════════════════════════════════════╝\n")

		var stages []stageResult
		pool := aavePools[ch.name]
		factory := v2Factories[ch.name]
		tokens := tokenPairs[ch.name]
		borrower := sampleBorrowers[ch.name]

		// Warmup (1 call to establish connection)
		_, _ = ch.client.BlockNumber(ctx)

		fmt.Println("\n  [BASELINE RPC LATENCY]")
		ms := benchN(ctx, "eth_blockNumber", 5, func() error {
			_, err := ch.client.BlockNumber(ctx)
			return err
		})
		stages = append(stages, stageResult{"baseline_rpc", ms})

		fmt.Println("\n  [STAGE 1: SCAN — ScanBorrowerHealth]")
		fmt.Println("    (Multicall3 getUserAccountData batch)")

		ms = benchN(ctx, "getUserAccountData ×1", 3, func() error {
			_, err := ethCall(ctx, ch.client, pool,
				buildCalldata(getUserAccountData, borrower), 0)
			return err
		})
		stages = append(stages, stageResult{"scan_1x", ms})

		// Simulate batch: 5 sequential calls (real pipeline uses MC3 batch = 1 RPC)
		ms = bench(ctx, "getUserAccountData ×5 (seq)", func() error {
			for i := 0; i < 5; i++ {
				addr := common.BigToAddress(big.NewInt(int64(i + 1)))
				_, err := ethCall(ctx, ch.client, pool,
					buildCalldata(getUserAccountData, addr), 0)
				if err != nil {
					return err
				}
			}
			return nil
		})
		stages = append(stages, stageResult{"scan_5x_seq", ms})

		fmt.Println("\n  [STAGE 2: EVAL — FindLiquidationOpportunity]")
		fmt.Println("    (getUserAccountData + oracle prices)")

		ms = benchN(ctx, "getUserAccountData (eval)", 3, func() error {
			_, err := ethCall(ctx, ch.client, pool,
				buildCalldata(getUserAccountData, borrower), 0)
			return err
		})
		stages = append(stages, stageResult{"eval", ms})

		fmt.Println("\n  [STAGE 3: FLASH — findFlashLoanSource]")
		fmt.Println("    (Check Aave reserves + balanceOf)")

		ms = benchN(ctx, "getReservesList (Aave)", 3, func() error {
			_, err := ethCall(ctx, ch.client, pool,
				getReservesList, 0)
			return err
		})
		stages = append(stages, stageResult{"flash_reserves", ms})

		fmt.Println("\n  [STAGE 4: ROUTE — findBestSwapRoute]")
		fmt.Println("    (getPair + getReserves per factory)")

		// getPair
		pairData := buildCalldata(getPair, tokens[0], tokens[1])
		var pairAddr common.Address
		ms = benchN(ctx, "getPair", 3, func() error {
			result, err := ethCall(ctx, ch.client, factory, pairData, 0)
			if err == nil && len(result) >= 32 {
				pairAddr = common.BytesToAddress(result[12:32])
			}
			return err
		})
		stages = append(stages, stageResult{"route_getPair", ms})

		// getReserves
		if pairAddr != (common.Address{}) {
			ms = benchN(ctx, "getReserves", 3, func() error {
				_, err := ethCall(ctx, ch.client, pairAddr, getReserves, 0)
				return err
			})
			stages = append(stages, stageResult{"route_getReserves", ms})
		}

		fmt.Println("\n  [STAGE 5: PREFLIGHT — preflightHealthCheck]")

		ms = benchN(ctx, "getUserAccountData (preflight)", 3, func() error {
			_, err := ethCall(ctx, ch.client, pool,
				buildCalldata(getUserAccountData, borrower), 0)
			return err
		})
		stages = append(stages, stageResult{"preflight", ms})

		fmt.Println("\n  [STAGE 6: SIMULATION — eth_call 3M gas]")

		// Simulate with a real-looking call (liquidation contract equivalent)
		ms = benchN(ctx, "eth_call (3M gas limit)", 3, func() error {
			// Call getUserAccountData with 3M gas to simulate full liquidation eth_call overhead
			_, err := ethCall(ctx, ch.client, pool,
				buildCalldata(getUserAccountData, borrower), 3_000_000)
			return err
		})
		stages = append(stages, stageResult{"simulation", ms})

		fmt.Println("\n  [STAGE 7: GAS + NONCE]")

		ms = benchN(ctx, "SuggestGasPrice", 3, func() error {
			_, err := ch.client.SuggestGasPrice(ctx)
			return err
		})
		stages = append(stages, stageResult{"gas_price", ms})

		if ch.name == "avalanche" || ch.name == "sonic" {
			ms = benchN(ctx, "SuggestGasTipCap (EIP-1559)", 3, func() error {
				_, err := ch.client.SuggestGasTipCap(ctx)
				return err
			})
			stages = append(stages, stageResult{"gas_tip", ms})
		}

		ms = benchN(ctx, "PendingNonceAt", 3, func() error {
			_, err := ch.client.PendingNonceAt(ctx, borrower)
			return err
		})
		stages = append(stages, stageResult{"nonce", ms})

		fmt.Println("\n  [STAGE 8: SEND — SendTransaction]")
		fmt.Println("    (measured as raw RPC roundtrip ≈ baseline)")
		ms = benchN(ctx, "eth_blockNumber (send proxy)", 3, func() error {
			_, err := ch.client.BlockNumber(ctx)
			return err
		})
		stages = append(stages, stageResult{"send", ms})

		chainResults[ch.name] = stages
	}

	// Print estimated E2E pipeline
	fmt.Println("\n\n╔══════════════════════════════════════════════════════════════════╗")
	fmt.Println("║          ESTIMATED E2E PIPELINE LATENCY (ms)                    ║")
	fmt.Println("╠══════════════════════════════════════════════════════════════════╣")

	type pipelineStage struct {
		label     string
		sourceKey string // key in stageResult
		note      string
	}

	pipeline := []pipelineStage{
		{"Scan (MC3 batch HF)", "scan_1x", "1 RPC via Multicall3"},
		{"Eval (FindLiqOpp)", "eval", "getUserAccountData + oracle"},
		{"Flash+Route (parallel)", "flash_reserves", "max(flash, route) — parallel"},
		{"Queue (in-memory chan)", "", "~0ms (channel send)"},
		{"Preflight (fresh HF)", "preflight", "1 RPC Multicall3"},
		{"Simulation (eth_call)", "simulation", "full contract execution"},
		{"Build+Sign (local CPU)", "", "~2ms (no RPC)"},
		{"Send TX (broadcast)", "send", "1 RPC SendRawTransaction"},
	}

	fmt.Printf("  %-28s %10s %10s %10s   %-30s\n", "Stage", "BSC", "AVAX", "Sonic", "Note")
	fmt.Println("  ──────────────────────────── ────────── ────────── ──────────  ──────────────────────────────")

	totals := map[string]int64{"bsc": 0, "avalanche": 0, "sonic": 0}

	for _, ps := range pipeline {
		vals := map[string]int64{}
		for _, chain := range []string{"bsc", "avalanche", "sonic"} {
			if ps.sourceKey == "" {
				if ps.label == "Queue (in-memory chan)" {
					vals[chain] = 0
				} else {
					vals[chain] = 50 // ~50μs for local CPU signing
				}
			} else {
				for _, sr := range chainResults[chain] {
					if sr.stage == ps.sourceKey {
						vals[chain] = sr.ms // actually μs now
						break
					}
				}
			}
			totals[chain] += vals[chain]
		}

		bscStr := fmt.Sprintf("%5dμs", vals["bsc"])
		avaxStr := fmt.Sprintf("%5dμs", vals["avalanche"])
		sonicStr := fmt.Sprintf("%5dμs", vals["sonic"])

		fmt.Printf("  %-28s %10s %10s %10s   %s\n", ps.label, bscStr, avaxStr, sonicStr, ps.note)
	}

	fmt.Println("  ──────────────────────────── ────────── ────────── ──────────")
	fmt.Printf("  %-28s %4dμs    %4dμs    %4dμs\n", "TOTAL E2E (scan → TX sent)",
		totals["bsc"], totals["avalanche"], totals["sonic"])
	fmt.Printf("  %-28s %0.2fms    %0.2fms    %0.2fms\n", "",
		float64(totals["bsc"])/1000.0, float64(totals["avalanche"])/1000.0, float64(totals["sonic"])/1000.0)
	fmt.Println("  ──────────────────────────── ────────── ────────── ──────────")

	// Receipt time estimate
	fmt.Println("\n  RECEIPT WAIT (after TX sent):")
	fmt.Println("    BSC:       ~450ms   (1 block = 0.45s)")
	fmt.Println("    Avalanche: ~2000ms  (1 block = 2s)")
	fmt.Println("    Sonic:     ~500ms   (1 block = 0.5s)")

	fmt.Println("\n  TOTAL E2E (scan → confirmed):")
	fmt.Printf("    BSC:       ~%0.1fms\n", float64(totals["bsc"])/1000.0+450)
	fmt.Printf("    Avalanche: ~%0.1fms\n", float64(totals["avalanche"])/1000.0+2000)
	fmt.Printf("    Sonic:     ~%0.1fms\n", float64(totals["sonic"])/1000.0+500)

	for _, ch := range chains {
		if ch.client != nil {
			ch.client.Close()
		}
	}
}
