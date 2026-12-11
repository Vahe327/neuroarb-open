package evm

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"

	"neuroarb/pkg/logger"
)

// Multicall3Address is the canonical Multicall3 deployment address (same on all EVM chains).
var Multicall3Address = common.HexToAddress("0xcA11bde05977b3631167028862bE2a173976CA11")

// Multicall3Call represents a single call in a multicall batch.
type Multicall3Call struct {
	Target       common.Address
	AllowFailure bool
	CallData     []byte
}

// Multicall3Result represents the result of a single call.
type Multicall3Result struct {
	Success    bool
	ReturnData []byte
}

var multicall3ABI abi.ABI

func init() {
	var err error
	multicall3ABI, err = abi.JSON(strings.NewReader(`[{"inputs":[{"components":[{"name":"target","type":"address"},{"name":"allowFailure","type":"bool"},{"name":"callData","type":"bytes"}],"name":"calls","type":"tuple[]"}],"name":"aggregate3","outputs":[{"components":[{"name":"success","type":"bool"},{"name":"returnData","type":"bytes"}],"name":"returnData","type":"tuple[]"}],"stateMutability":"payable","type":"function"}]`))
	if err != nil {
		panic(fmt.Sprintf("failed to parse multicall3 ABI: %v", err))
	}
}

// Multicall3Concurrency controls max concurrent RPC calls in Multicall3Aggregate.
// Safe default for local nodes. Adjust lower for remote RPCs.
const Multicall3Concurrency = 20

// Multicall3Aggregate executes multiple calls via Multicall3 with parallel batch processing.
// Batches are split by batchSize and fired concurrently (up to Multicall3Concurrency workers).
// Each goroutine writes to its own segment of the results slice (no lock needed).
func Multicall3Aggregate(ctx context.Context, client *EVMClient, calls []Multicall3Call, batchSize int) ([]Multicall3Result, error) {
	if len(calls) == 0 {
		return nil, nil
	}
	if batchSize <= 0 {
		batchSize = 200
	}

	results := make([]Multicall3Result, len(calls))
	totalBatches := (len(calls) + batchSize - 1) / batchSize

	// For small number of batches, just run sequentially (no goroutine overhead)
	if totalBatches <= 2 {
		for batchStart := 0; batchStart < len(calls); batchStart += batchSize {
			batchEnd := batchStart + batchSize
			if batchEnd > len(calls) {
				batchEnd = len(calls)
			}
			executeBatch(ctx, client, calls[batchStart:batchEnd], results, batchStart, batchStart/batchSize+1, totalBatches)
		}
		return results, nil
	}

	// Parallel execution with bounded concurrency
	var wg sync.WaitGroup
	sem := make(chan struct{}, Multicall3Concurrency)

	for batchStart := 0; batchStart < len(calls); batchStart += batchSize {
		batchEnd := batchStart + batchSize
		if batchEnd > len(calls) {
			batchEnd = len(calls)
		}

		wg.Add(1)
		sem <- struct{}{} // acquire slot

		go func(start, end, idx int) {
			defer wg.Done()
			defer func() { <-sem }() // release slot
			executeBatch(ctx, client, calls[start:end], results, start, idx, totalBatches)
		}(batchStart, batchEnd, batchStart/batchSize+1)
	}

	wg.Wait()
	return results, nil
}

// executeBatch processes a single multicall batch and writes results to the output slice.
// Each batch writes to results[offset:offset+len(batch)] — no overlap with other batches.
func executeBatch(ctx context.Context, client *EVMClient, batch []Multicall3Call, results []Multicall3Result, offset, batchIdx, totalBatches int) {
	// Build the inline struct slice that the ABI encoder expects.
	type call struct {
		Target       common.Address
		AllowFailure bool
		CallData     []byte
	}
	abiCalls := make([]call, len(batch))
	for i, c := range batch {
		abiCalls[i] = call{
			Target:       c.Target,
			AllowFailure: c.AllowFailure,
			CallData:     c.CallData,
		}
	}

	mcData, packErr := multicall3ABI.Pack("aggregate3", abiCalls)
	if packErr != nil {
		logger.Warn("multicall3: failed to pack batch",
			logger.Int("batch", batchIdx),
			logger.Int("total_batches", totalBatches),
			logger.Err(packErr),
		)
		for i := 0; i < len(batch); i++ {
			results[offset+i] = Multicall3Result{Success: false}
		}
		return
	}

	addr := Multicall3Address
	// Explicit gas for eth_call: generous limit to avoid "out of gas" on any RPC.
	// Most RPCs allow up to 50-100M for eth_call. We cap at 50M.
	gasLimit := uint64(50_000_000)
	mcOut, callErr := client.CallContract(ctx, ethereum.CallMsg{
		To:   &addr,
		Data: mcData,
		Gas:  gasLimit,
	})
	if callErr != nil {
		logger.Debug("multicall3: RPC call failed",
			logger.Int("batch", batchIdx),
			logger.Int("total_batches", totalBatches),
			logger.Int("calls_in_batch", len(batch)),
			logger.Err(callErr),
		)
		for i := 0; i < len(batch); i++ {
			results[offset+i] = Multicall3Result{Success: false}
		}
		return
	}

	mcResults, unpackErr := multicall3ABI.Methods["aggregate3"].Outputs.Unpack(mcOut)
	if unpackErr != nil || len(mcResults) == 0 {
		logger.Warn("multicall3: failed to unpack results",
			logger.Int("batch", batchIdx),
			logger.Int("total_batches", totalBatches),
			logger.Err(unpackErr),
		)
		for i := 0; i < len(batch); i++ {
			results[offset+i] = Multicall3Result{Success: false}
		}
		return
	}

	resultsSlice, ok := mcResults[0].([]struct {
		Success    bool   `json:"success"`
		ReturnData []byte `json:"returnData"`
	})
	if !ok {
		logger.Warn("multicall3: unexpected result type",
			logger.Int("batch", batchIdx),
			logger.Int("total_batches", totalBatches),
		)
		for i := 0; i < len(batch); i++ {
			results[offset+i] = Multicall3Result{Success: false}
		}
		return
	}

	for i, r := range resultsSlice {
		results[offset+i] = Multicall3Result{
			Success:    r.Success,
			ReturnData: r.ReturnData,
		}
	}
}
