package main

import (
	"context"
	"flag"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	goabi "github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"

	"neuroarb/internal/benchmark"
	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/executor"
)

//  LATENCY BENCHMARK CLI
//
//  Measures real end-to-end latency for on-chain arbitrage execution.
//  Connects to a real EVM node, calls real contract methods, measures everything.
//
//  Usage:
//    go run ./cmd/latencybench \
//      -chain arbitrum \
//      -rpc ws://localhost:8548 \
//      -chain-id 42161 \
//      -contract 0x471Ac319760F43F42148F0e1b325995291d253aC \
//      -auto-discover \
//      -wallet 0xYourWalletAddress \
//      -iterations 20
//
//  For flash loan benchmark add:
//      -flash-token 0xaf88d065e77c8cC2239327C5EDb3A432268e5831 \
//      -flash-amount 1000000000 \
//      -steps "0:true:0,5:false:0"
//
//  No mocks, no stubs — real measurements on real chains .

func main() {
	// Flags
	chain := flag.String("chain", "arbitrum", "Chain name: arbitrum or base")
	rpcURL := flag.String("rpc", "", "RPC URL (WebSocket preferred for lowest latency)")
	chainID := flag.Int64("chain-id", 42161, "Chain ID (42161=Arbitrum, 8453=Base)")
	sequencerURL := flag.String("sequencer", "", "Sequencer URL (optional, for TX send benchmark)")
	contractAddr := flag.String("contract", "", "ArbitrumFlashBot contract address")
	poolsStr := flag.String("pools", "", "Comma-separated pool indices to scan (e.g., 0-49)")
	walletAddr := flag.String("wallet", "", "Wallet address for nonce/gas queries (optional)")
	iterations := flag.Int("iterations", 20, "Number of iterations per phase")
	warmup := flag.Int("warmup", 5, "Number of warmup rounds")

	// Flash loan params
	flashToken := flag.String("flash-token", "", "Flash token address (e.g., USDC)")
	flashAmount := flag.String("flash-amount", "", "Flash amount in raw units (e.g., 1000000000 for 1000 USDC)")
	stepsStr := flag.String("steps", "", "Swap steps: poolIndex:zeroForOne:amountOutMin (comma-separated)")

	// Auto-discover pools
	autoDiscover := flag.Bool("auto-discover", false, "Auto-discover pool count from contract")
	maxPools := flag.Int("max-pools", 50, "Max pools for auto-discover (capped to avoid huge calls)")

	flag.Parse()

	if *rpcURL == "" {
		fmt.Fprintln(os.Stderr, "Error: -rpc flag is required")
		flag.Usage()
		os.Exit(1)
	}
	if *contractAddr == "" {
		fmt.Fprintln(os.Stderr, "Error: -contract flag is required")
		flag.Usage()
		os.Exit(1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// Parse RPC URL — determine if HTTP or WS
	var httpURL, wsURL string
	if strings.HasPrefix(*rpcURL, "ws://") || strings.HasPrefix(*rpcURL, "wss://") {
		wsURL = *rpcURL
	} else {
		httpURL = *rpcURL
	}

	// Connect to EVM node using provider constructor
	fmt.Printf("Connecting to %s node: %s (chain ID %d)\n", *chain, *rpcURL, *chainID)
	evmClient, err := evm.NewEVMClientFromProvider(*chain, *chainID, httpURL, wsURL, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to connect to %s: %v\n", *rpcURL, err)
		os.Exit(1)
	}

	if *sequencerURL != "" {
		if seqErr := evmClient.SetSequencerURL(*sequencerURL); seqErr != nil {
			fmt.Fprintf(os.Stderr, "Warning: sequencer connection failed: %v\n", seqErr)
		} else {
			fmt.Printf("Sequencer URL set: %s\n", *sequencerURL)
		}
	}

	fmt.Printf("Connected! Chain ID: %s\n", evmClient.GetChainID().String())

	// Parse contract address
	if !common.IsHexAddress(*contractAddr) {
		fmt.Fprintf(os.Stderr, "Invalid contract address: %s\n", *contractAddr)
		os.Exit(1)
	}
	contract := common.HexToAddress(*contractAddr)

	// Parse pool indices
	var poolIndices []uint64
	if *autoDiscover {
		poolIndices, err = discoverPools(ctx, evmClient, contract, *maxPools)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Auto-discover pools failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Auto-discovered %d pools\n", len(poolIndices))
	} else if *poolsStr != "" {
		poolIndices, err = parsePools(*poolsStr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Invalid -pools: %v\n", err)
			os.Exit(1)
		}
	} else {
		fmt.Fprintln(os.Stderr, "Error: -pools or -auto-discover flag is required")
		flag.Usage()
		os.Exit(1)
	}

	// Parse swap steps
	var swapSteps []benchmark.BenchSwapStep
	if *stepsStr != "" {
		swapSteps, err = parseSteps(*stepsStr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Invalid -steps: %v\n", err)
			os.Exit(1)
		}
	}

	// Parse flash loan params
	var flashTokenAddr common.Address
	var flashAmt *big.Int
	if *flashToken != "" && *flashAmount != "" {
		if !common.IsHexAddress(*flashToken) {
			fmt.Fprintf(os.Stderr, "Invalid flash token address: %s\n", *flashToken)
			os.Exit(1)
		}
		flashTokenAddr = common.HexToAddress(*flashToken)
		flashAmt = new(big.Int)
		if _, ok := flashAmt.SetString(*flashAmount, 10); !ok {
			fmt.Fprintf(os.Stderr, "Invalid flash amount: %s\n", *flashAmount)
			os.Exit(1)
		}
	}

	// Parse wallet
	var wallet common.Address
	if *walletAddr != "" {
		if !common.IsHexAddress(*walletAddr) {
			fmt.Fprintf(os.Stderr, "Invalid wallet address: %s\n", *walletAddr)
			os.Exit(1)
		}
		wallet = common.HexToAddress(*walletAddr)
	}

	// Build config
	cfg := benchmark.LatencyConfig{
		ChainName:    *chain,
		ContractAddr: contract,
		Client:       evmClient,
		WalletAddr:   wallet,
		PoolIndices:  poolIndices,
		Iterations:   *iterations,
		WarmupRounds: *warmup,
		FlashToken:   flashTokenAddr,
		FlashAmount:  flashAmt,
		SwapSteps:    swapSteps,
	}

	// Create runner with real ABI
	runner, err := benchmark.NewLatencyRunner(cfg, executor.ArbitrumFlashBotABI)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to create runner: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("\nStarting latency benchmark (%d iterations, %d warmup, %d pools)...\n\n",
		*iterations, *warmup, len(poolIndices))

	// Run all phases
	report, err := runner.RunAll(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Benchmark failed: %v\n", err)
		os.Exit(1)
	}

	// Print report
	fmt.Print(report.FormatReport())

	// Print errors if any
	for _, phase := range report.Phases {
		if phase.Errors > 0 && phase.LastErr != nil {
			fmt.Printf("  [%s] Last error: %v\n", phase.Name, phase.LastErr)
		}
	}
}

// discoverPools queries the contract for pool count and returns indices 0..N-1.
func discoverPools(ctx context.Context, client *evm.EVMClient, contract common.Address, maxPools int) ([]uint64, error) {
	parsedABI, err := parseABI()
	if err != nil {
		return nil, err
	}

	callData, err := parsedABI.Pack("getPoolCount")
	if err != nil {
		return nil, fmt.Errorf("pack getPoolCount: %w", err)
	}

	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	result, err := client.CallContract(callCtx, ethereum.CallMsg{
		To:   &contract,
		Data: callData,
	})
	if err != nil {
		return nil, fmt.Errorf("call getPoolCount: %w", err)
	}

	outputs, err := parsedABI.Methods["getPoolCount"].Outputs.Unpack(result)
	if err != nil {
		return nil, fmt.Errorf("unpack getPoolCount: %w", err)
	}

	count, ok := outputs[0].(*big.Int)
	if !ok {
		return nil, fmt.Errorf("getPoolCount returned unexpected type: %T", outputs[0])
	}

	n := int(count.Int64())
	if n > maxPools {
		n = maxPools
	}

	indices := make([]uint64, n)
	for i := 0; i < n; i++ {
		indices[i] = uint64(i)
	}
	return indices, nil
}

func parseABI() (*goabi.ABI, error) {
	parsedABI, err := goabi.JSON(strings.NewReader(executor.ArbitrumFlashBotABI))
	if err != nil {
		return nil, fmt.Errorf("parse ABI: %w", err)
	}
	return &parsedABI, nil
}

func parsePools(s string) ([]uint64, error) {
	parts := strings.Split(s, ",")
	result := make([]uint64, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}

		// Support ranges like "0-49"
		if strings.Contains(p, "-") {
			rangeParts := strings.SplitN(p, "-", 2)
			start, err := strconv.ParseUint(strings.TrimSpace(rangeParts[0]), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid range start %q: %w", rangeParts[0], err)
			}
			end, err := strconv.ParseUint(strings.TrimSpace(rangeParts[1]), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid range end %q: %w", rangeParts[1], err)
			}
			for i := start; i <= end; i++ {
				result = append(result, i)
			}
			continue
		}

		idx, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid pool index %q: %w", p, err)
		}
		result = append(result, idx)
	}
	return result, nil
}

func parseSteps(s string) ([]benchmark.BenchSwapStep, error) {
	parts := strings.Split(s, ",")
	result := make([]benchmark.BenchSwapStep, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		fields := strings.SplitN(p, ":", 3)
		if len(fields) != 3 {
			return nil, fmt.Errorf("invalid step %q: expected poolIndex:zeroForOne:amountOutMin", p)
		}

		poolIdx, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid pool index in step %q: %w", p, err)
		}

		zeroForOne := fields[1] == "true" || fields[1] == "1"

		amountOutMin := big.NewInt(0)
		if fields[2] != "0" && fields[2] != "" {
			if _, ok := amountOutMin.SetString(fields[2], 10); !ok {
				return nil, fmt.Errorf("invalid amountOutMin in step %q", p)
			}
		}

		result = append(result, benchmark.BenchSwapStep{
			PoolIndex:    poolIdx,
			ZeroForOne:   zeroForOne,
			AmountOutMin: amountOutMin,
		})
	}
	return result, nil
}
