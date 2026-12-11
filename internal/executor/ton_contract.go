package executor

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/shopspring/decimal"
	"github.com/xssnick/tonutils-go/address"
	tonapi "github.com/xssnick/tonutils-go/ton"
	"github.com/xssnick/tonutils-go/tvm/cell"

	"neuroarb/internal/blockchain/ton"
	"neuroarb/internal/blockchain/ton/dex"
	"neuroarb/internal/config"
	"neuroarb/internal/detector"
	"neuroarb/pkg/logger"
)

// TON Contract opcodes (must match atomic_swap.fc / multi_hop.fc)

const (
	OpExecuteSwap uint32 = 0x1a2b3c4d // atomic_swap: execute single swap
	OpStartRoute  uint32 = 0xaa01bb02 // multi_hop: start multi-hop route
	OpAbortRoute  uint32 = 0xcc03dd04 // multi_hop: abort active route
	OpWithdraw    uint32 = 0x3c4d5e6f // both: withdraw TON to owner
	OpRescueToTON uint32 = 0xdd0e1f2a // both: rescue TON to owner, keep contract alive
	OpForceUnlock uint32 = 0xee1f2a3b // atomic_swap: clear is_locked without draining
)

// DEX type constants (must match FunC contract)
const (
	DexTypeStonfi uint8 = 1
	DexTypeDedust uint8 = 2
)

// Swap type constants (must match FunC contract)
const (
	SwapTypeTONToJetton    uint8 = 0
	SwapTypeJettonToTON    uint8 = 1
	SwapTypeJettonToJetton uint8 = 2
)

// Gas constants (nanoTON)
const (
	GasAtomicSwap      int64 = 500_000_000 // 0.5 TON per atomic swap
	GasMultiHopPerStep int64 = 350_000_000 // 0.35 TON per hop in multi-hop
	GasMinBuffer       int64 = 100_000_000 // 0.1 TON safety buffer
)

// Types

type TONContractSwapParams struct {
	Seqno     uint32
	DexType   uint8
	SwapType  uint8
	Amount    *big.Int
	MinOut    *big.Int
	Deadline  uint64
	Addresses *SwapAddresses
}

type TONContractRouteParams struct {
	QueryID     uint64
	Seqno       uint32
	Steps       []*TONRouteStep
	StartAmount *big.Int
	MinProfit   *big.Int
	Deadline    uint64
	IsTONStart  bool
}

type TONRouteStep struct {
	DexType   uint8
	SwapType  uint8
	MinOut    *big.Int
	PoolKind  uint8 // 0=volatile, 1=stable (DeDust only)
	Addresses *SwapAddresses
}

type SwapAddresses struct {
	TargetAddr  *address.Address // pool (DeDust TON→J), router (STONfi J→X), vault (DeDust J→X)
	TokenWallet *address.Address // jetton wallet (our or on-router)
	ExtraAddr   *address.Address // other_token_wallet (STONfi) or pool (DeDust J→X)
}

// Cell builders

func buildAtomicSwapBody(params *TONContractSwapParams) (*cell.Cell, error) {
	if params.Addresses == nil {
		return nil, fmt.Errorf("swap addresses required")
	}
	if params.Amount == nil || params.Amount.Sign() <= 0 {
		return nil, fmt.Errorf("positive amount required")
	}
	if params.MinOut == nil || params.MinOut.Sign() <= 0 {
		return nil, fmt.Errorf("positive min_out required")
	}

	// Build addresses ref cell
	addrCell, err := buildSwapAddressCell(params.Addresses, params.DexType, params.SwapType)
	if err != nil {
		return nil, fmt.Errorf("build address cell: %w", err)
	}

	queryID := uint64(time.Now().UnixNano())

	body := cell.BeginCell().
		MustStoreUInt(uint64(OpExecuteSwap), 32).
		MustStoreUInt(queryID, 64).
		MustStoreUInt(uint64(params.Seqno), 32).
		MustStoreUInt(uint64(params.DexType), 8).
		MustStoreUInt(uint64(params.SwapType), 8).
		MustStoreBigCoins(params.Amount).
		MustStoreBigCoins(params.MinOut).
		MustStoreUInt(params.Deadline, 64).
		MustStoreRef(addrCell)

	return body.EndCell(), nil
}

func buildMultiHopBody(params *TONContractRouteParams) (*cell.Cell, error) {
	if len(params.Steps) < 2 || len(params.Steps) > 4 {
		return nil, fmt.Errorf("multi-hop requires 2-4 steps, got %d", len(params.Steps))
	}
	if params.StartAmount == nil || params.StartAmount.Sign() <= 0 {
		return nil, fmt.Errorf("positive start_amount required")
	}
	if params.MinProfit == nil {
		return nil, fmt.Errorf("min_profit required")
	}

	// Build linked list of steps (from last to first)
	var stepsCell *cell.Cell
	for i := len(params.Steps) - 1; i >= 0; i-- {
		step := params.Steps[i]
		stepCell, err := buildStepCell(step, stepsCell)
		if err != nil {
			return nil, fmt.Errorf("build step %d: %w", i, err)
		}
		stepsCell = stepCell
	}

	isTONStart := uint64(0)
	if params.IsTONStart {
		isTONStart = 1
	}

	body := cell.BeginCell().
		MustStoreUInt(uint64(OpStartRoute), 32).
		MustStoreUInt(params.QueryID, 64).
		MustStoreUInt(uint64(params.Seqno), 32).
		MustStoreUInt(uint64(len(params.Steps)), 8).
		MustStoreBigCoins(params.StartAmount).
		MustStoreBigCoins(params.MinProfit).
		MustStoreUInt(params.Deadline, 64).
		MustStoreUInt(isTONStart, 1).
		MustStoreRef(stepsCell)

	return body.EndCell(), nil
}

func buildStepCell(step *TONRouteStep, nextStep *cell.Cell) (*cell.Cell, error) {
	if step.Addresses == nil {
		return nil, fmt.Errorf("step addresses required")
	}
	if step.MinOut == nil {
		return nil, fmt.Errorf("step min_out required")
	}

	addrCell, err := buildSwapAddressCell(step.Addresses, step.DexType, step.SwapType)
	if err != nil {
		return nil, fmt.Errorf("build step address cell: %w", err)
	}

	builder := cell.BeginCell().
		MustStoreUInt(uint64(step.DexType), 8).
		MustStoreUInt(uint64(step.SwapType), 8).
		MustStoreBigCoins(step.MinOut).
		MustStoreUInt(uint64(step.PoolKind), 1).
		MustStoreRef(addrCell)

	if nextStep != nil {
		builder.MustStoreRef(nextStep)
	}

	return builder.EndCell(), nil
}

func buildSwapAddressCell(addrs *SwapAddresses, dexType, swapType uint8) (*cell.Cell, error) {
	builder := cell.BeginCell()

	// target_address — always present
	if addrs.TargetAddr != nil {
		builder.MustStoreAddr(addrs.TargetAddr)
	} else {
		builder.MustStoreUInt(0, 2) // addr_none
	}

	// token_wallet — always present
	if addrs.TokenWallet != nil {
		builder.MustStoreAddr(addrs.TokenWallet)
	} else {
		builder.MustStoreUInt(0, 2) // addr_none
	}

	// For multi_hop step cells, pool_kind is in the step itself (not here).
	// For atomic_swap, pool_kind is stored in the address ref:
	// The contract reads pool_kind from address ref via slice~load_uint(1)
	// after reading target_addr and token_wallet.

	// extra_addr — needed for STONfi Jetton→X (other_token_wallet)
	// and DeDust Jetton→X (pool_addr)
	if addrs.ExtraAddr != nil {
		builder.MustStoreAddr(addrs.ExtraAddr)
	}

	return builder.EndCell(), nil
}

// Address resolution

func resolveSwapType(tokenIn, tokenOut string) uint8 {
	inIsTON := isNativeTON(tokenIn)
	outIsTON := isNativeTON(tokenOut)

	if inIsTON && !outIsTON {
		return SwapTypeTONToJetton
	}
	if !inIsTON && outIsTON {
		return SwapTypeJettonToTON
	}
	return SwapTypeJettonToJetton
}

func resolveDexType(dexName string) uint8 {
	switch strings.ToLower(dexName) {
	case "stonfi":
		return DexTypeStonfi
	case "dedust":
		return DexTypeDedust
	default:
		return 0
	}
}

func resolveSwapAddresses(
	ctx context.Context,
	api tonapi.APIClientWrapped,
	tonClient *ton.TONClient,
	leg *detector.TradeLeg,
	dexType, swapType uint8,
	contractAddr *address.Address,
	cfg *config.TONConfig,
) (*SwapAddresses, error) {
	addrs := &SwapAddresses{}

	switch dexType {
	case DexTypeStonfi:
		return resolveStonfiAddresses(ctx, api, tonClient, leg, swapType, contractAddr, cfg)
	case DexTypeDedust:
		return resolveDedustAddresses(ctx, api, tonClient, leg, swapType, contractAddr, cfg)
	default:
		return addrs, fmt.Errorf("unsupported dex_type: %d", dexType)
	}
}

func resolveStonfiAddresses(
	ctx context.Context,
	api tonapi.APIClientWrapped,
	tonClient *ton.TONClient,
	leg *detector.TradeLeg,
	swapType uint8,
	contractAddr *address.Address,
	cfg *config.TONConfig,
) (*SwapAddresses, error) {
	addrs := &SwapAddresses{}
	routerAddr, err := address.ParseAddr(cfg.DEX.STONfi.RouterAddress)
	if err != nil {
		return nil, fmt.Errorf("parse STONfi router: %w", err)
	}

	switch swapType {
	case SwapTypeTONToJetton:
		// target_addr: router (unused by contract for TON→Jetton, but must be present)
		addrs.TargetAddr = routerAddr
		// token_wallet: output token's jetton wallet on the STONfi router
		tokenOutAddr, err := parseJettonAddr(leg.TokenOut)
		if err != nil {
			return nil, fmt.Errorf("parse token_out: %w", err)
		}
		outWallet, err := tonClient.GetJettonWalletAddress(ctx, tokenOutAddr, routerAddr)
		if err != nil {
			return nil, fmt.Errorf("get output token wallet on router: %w", err)
		}
		addrs.TokenWallet = outWallet

	case SwapTypeJettonToTON, SwapTypeJettonToJetton:
		// target_addr: STONfi Router
		addrs.TargetAddr = routerAddr
		// token_wallet: OUR (contract's) jetton wallet for the INPUT token
		tokenInAddr, err := parseJettonAddr(leg.TokenIn)
		if err != nil {
			return nil, fmt.Errorf("parse token_in: %w", err)
		}
		inWallet, err := tonClient.GetJettonWalletAddress(ctx, tokenInAddr, contractAddr)
		if err != nil {
			return nil, fmt.Errorf("get contract's input jetton wallet: %w", err)
		}
		addrs.TokenWallet = inWallet
		// extra_addr: output token's wallet on router (other_token_wallet)
		tokenOutAddr, err := parseJettonAddr(leg.TokenOut)
		if err != nil {
			// For Jetton→TON, output is pTON
			if swapType == SwapTypeJettonToTON {
				tokenOutAddr = dex.TONAddressSTONfi
			} else {
				return nil, fmt.Errorf("parse token_out: %w", err)
			}
		}
		outWallet, err := tonClient.GetJettonWalletAddress(ctx, tokenOutAddr, routerAddr)
		if err != nil {
			return nil, fmt.Errorf("get output token wallet on router: %w", err)
		}
		addrs.ExtraAddr = outWallet
	}

	return addrs, nil
}

func resolveDedustAddresses(
	ctx context.Context,
	api tonapi.APIClientWrapped,
	tonClient *ton.TONClient,
	leg *detector.TradeLeg,
	swapType uint8,
	contractAddr *address.Address,
	cfg *config.TONConfig,
) (*SwapAddresses, error) {
	addrs := &SwapAddresses{}

	dedustClient, err := dex.NewDedustClient(api, &cfg.DEX.Dedust)
	if err != nil {
		return nil, fmt.Errorf("create DeDust client: %w", err)
	}

	// Parse token addresses for pool lookup
	var tokenInAddr, tokenOutAddr *address.Address
	if !isNativeTON(leg.TokenIn) {
		tokenInAddr, err = address.ParseAddr(leg.TokenIn)
		if err != nil {
			return nil, fmt.Errorf("parse token_in: %w", err)
		}
	}
	if !isNativeTON(leg.TokenOut) {
		tokenOutAddr, err = address.ParseAddr(leg.TokenOut)
		if err != nil {
			return nil, fmt.Errorf("parse token_out: %w", err)
		}
	}

	switch swapType {
	case SwapTypeTONToJetton:
		// target_addr: DeDust pool address
		poolAddr, err := dedustClient.GetPoolAddress(ctx, nil, tokenOutAddr)
		if err != nil {
			return nil, fmt.Errorf("get DeDust pool: %w", err)
		}
		addrs.TargetAddr = poolAddr
		// token_wallet and extra: not used for TON→Jetton

	case SwapTypeJettonToTON, SwapTypeJettonToJetton:
		// target_addr: DeDust Jetton Vault for input token
		vault, err := dedustClient.GetJettonVault(ctx, tokenInAddr)
		if err != nil {
			return nil, fmt.Errorf("get DeDust jetton vault: %w", err)
		}
		addrs.TargetAddr = vault
		// token_wallet: contract's jetton wallet for input token
		inWallet, err := tonClient.GetJettonWalletAddress(ctx, tokenInAddr, contractAddr)
		if err != nil {
			return nil, fmt.Errorf("get contract's input jetton wallet: %w", err)
		}
		addrs.TokenWallet = inWallet
		// extra_addr: DeDust pool address
		poolAddr, err := dedustClient.GetPoolAddress(ctx, tokenInAddr, tokenOutAddr)
		if err != nil {
			return nil, fmt.Errorf("get DeDust pool: %w", err)
		}
		addrs.ExtraAddr = poolAddr
	}

	return addrs, nil
}

// Helpers

func isNativeTON(token string) bool {
	t := strings.ToLower(token)
	return t == "native" || t == "ton" ||
		strings.EqualFold(token, "EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c")
}

func parseJettonAddr(token string) (*address.Address, error) {
	if isNativeTON(token) {
		return dex.TONAddressSTONfi, nil // pTON pseudo-address
	}
	return address.ParseAddr(token)
}

func getContractSeqno(ctx context.Context, api tonapi.APIClientWrapped, contractAddr *address.Address) (uint32, error) {
	master, err := api.GetMasterchainInfo(ctx)
	if err != nil {
		return 0, fmt.Errorf("get masterchain info: %w", err)
	}

	result, err := api.RunGetMethod(ctx, master, contractAddr, "get_seqno")
	if err != nil {
		return 0, fmt.Errorf("run get_seqno: %w", err)
	}

	seqno := result.MustInt(0).Uint64()

	return uint32(seqno), nil
}

func getContractStats(ctx context.Context, api tonapi.APIClientWrapped, contractAddr *address.Address) (trades uint64, err error) {
	master, err := api.GetMasterchainInfo(ctx)
	if err != nil {
		return 0, fmt.Errorf("get masterchain info: %w", err)
	}

	result, err := api.RunGetMethod(ctx, master, contractAddr, "get_stats")
	if err != nil {
		return 0, fmt.Errorf("run get_stats: %w", err)
	}

	tradesVal := result.MustInt(0).Uint64()

	return tradesVal, nil
}

func isContractLocked(ctx context.Context, api tonapi.APIClientWrapped, contractAddr *address.Address) (bool, error) {
	master, err := api.GetMasterchainInfo(ctx)
	if err != nil {
		return false, fmt.Errorf("get masterchain info: %w", err)
	}

	result, err := api.RunGetMethod(ctx, master, contractAddr, "is_locked")
	if err != nil {
		return false, fmt.Errorf("run is_locked: %w", err)
	}

	locked := result.MustInt(0).Uint64()

	return locked != 0, nil
}

func hasActiveRoute(ctx context.Context, api tonapi.APIClientWrapped, contractAddr *address.Address) (bool, error) {
	master, err := api.GetMasterchainInfo(ctx)
	if err != nil {
		return false, fmt.Errorf("get masterchain info: %w", err)
	}

	result, err := api.RunGetMethod(ctx, master, contractAddr, "has_active_route")
	if err != nil {
		return false, fmt.Errorf("run has_active_route: %w", err)
	}

	// FunC returns -1 for true (cell_null? negated), 0 for false
	val := result.MustInt(0).Int64()

	return val != 0, nil
}

// Contract execution

func (e *Executor) executeTONViaContract(ctx context.Context, req *ExecutionRequest, result *ExecutionResult) error {
	opp := req.Opportunity

	// Validate TON client and wallet
	if e.tonClient == nil {
		return fmt.Errorf("TON client not initialized")
	}
	wallet := e.tonClient.GetWallet()
	if wallet == nil {
		return fmt.Errorf("TON wallet not loaded")
	}

	api, err := e.tonClient.GetAPI()
	if err != nil {
		return fmt.Errorf("get TON API: %w", err)
	}

	numLegs := len(opp.Path)
	isMultiHop := numLegs > 1

	// Get contract address: atomic_swap for 1-hop, multi_hop for 2+ hops
	var contractAddrStr string
	if isMultiHop {
		contractAddrStr = e.config.Executor.ContractAddresses["ton_multihop"]
		if contractAddrStr == "" {
			return fmt.Errorf("ton_multihop contract address not configured (need multi-hop for %d legs)", numLegs)
		}
	} else {
		contractAddrStr = e.config.Executor.ContractAddresses["ton"]
		if contractAddrStr == "" {
			return fmt.Errorf("ton contract address not configured")
		}
	}
	contractAddr, err := address.ParseAddr(contractAddrStr)
	if err != nil {
		return fmt.Errorf("invalid TON contract address %q: %w", contractAddrStr, err)
	}

	logger.Info("Executing TON opportunity via contract",
		logger.String("id", opp.ID),
		logger.Int("legs", numLegs),
		logger.Bool("multi_hop", isMultiHop),
		logger.String("contract", contractAddrStr),
	)

	// Check wallet balance (only need gas, capital is on the contract)
	walletBalance, err := wallet.GetBalance(ctx)
	if err != nil {
		return fmt.Errorf("get wallet balance: %w", err)
	}

	var gasNeeded int64
	if isMultiHop {
		gasNeeded = GasMultiHopPerStep*int64(numLegs) + GasMinBuffer
	} else {
		gasNeeded = GasAtomicSwap + GasMinBuffer
	}

	if walletBalance.Cmp(big.NewInt(gasNeeded)) < 0 {
		return fmt.Errorf("insufficient gas: wallet has %s, need %d nanoTON",
			walletBalance.String(), gasNeeded)
	}

	// Get contract seqno
	seqno, err := getContractSeqno(ctx, api, contractAddr)
	if err != nil {
		return fmt.Errorf("get contract seqno: %w", err)
	}

	// Check contract is not busy
	if isMultiHop {
		active, err := hasActiveRoute(ctx, api, contractAddr)
		if err != nil {
			return fmt.Errorf("check active route: %w", err)
		}
		if active {
			return fmt.Errorf("multi_hop contract has active route, cannot start new one")
		}
	} else {
		locked, err := isContractLocked(ctx, api, contractAddr)
		if err != nil {
			return fmt.Errorf("check contract lock: %w", err)
		}
		if locked {
			return fmt.Errorf("atomic_swap contract is locked, cannot execute")
		}
	}

	// Get current trade count (to verify completion later)
	tradesBefore, err := getContractStats(ctx, api, contractAddr)
	if err != nil {
		return fmt.Errorf("get contract stats: %w", err)
	}

	// Determine amount
	var amountIn *big.Int
	if req.AmountIn != nil {
		amountIn = req.AmountIn
	} else if opp.OptimalAmountIn != nil {
		amountIn = opp.OptimalAmountIn
	} else {
		return fmt.Errorf("no amount specified for execution")
	}

	// Calculate slippage factor
	slippageInt := e.defaultSlippage.Mul(decimal.NewFromInt(100)).IntPart()
	slippageFactor := big.NewInt(10000 - slippageInt)

	// Resolve each leg's addresses and parameters
	deadline := uint64(time.Now().Add(3 * time.Minute).Unix())

	var body *cell.Cell

	if !isMultiHop {
		// Single-hop: use atomic_swap contract
		leg := opp.Path[0]
		dexType := resolveDexType(leg.DEX)
		swapType := resolveSwapType(leg.TokenIn, leg.TokenOut)

		if dexType == 0 {
			return fmt.Errorf("unsupported DEX: %s", leg.DEX)
		}

		addrs, err := resolveSwapAddresses(ctx, api, e.tonClient, leg, dexType, swapType, contractAddr, &e.config.Chains.TON)
		if err != nil {
			return fmt.Errorf("resolve addresses for leg 0: %w", err)
		}

		// TON-07 Query DEX for expected output, then apply slippage to THAT (not amountIn)
		expectedOut, estErr := e.estimateTONSwapOutput(ctx, api, leg, amountIn)
		var minOut *big.Int
		if estErr == nil && expectedOut != nil && expectedOut.Sign() > 0 {
			minOut = new(big.Int).Mul(expectedOut, slippageFactor)
			minOut.Div(minOut, big.NewInt(10000))
			logger.Info("TON contract: estimated output for slippage",
				logger.String("expected_out", expectedOut.String()),
				logger.String("min_out", minOut.String()),
			)
		} else {
			// Fallback: use amountIn * slippage (worse protection but still safe)
			logger.Warn("TON contract: could not estimate output, using amountIn for min_out",
				logger.Err(estErr),
			)
			minOut = new(big.Int).Mul(amountIn, slippageFactor)
			minOut.Div(minOut, big.NewInt(10000))
		}

		body, err = buildAtomicSwapBody(&TONContractSwapParams{
			Seqno:     seqno,
			DexType:   dexType,
			SwapType:  swapType,
			Amount:    amountIn,
			MinOut:    minOut,
			Deadline:  deadline,
			Addresses: addrs,
		})
		if err != nil {
			return fmt.Errorf("build atomic swap body: %w", err)
		}

	} else {
		// Multi-hop: use multi_hop contract
		steps := make([]*TONRouteStep, 0, numLegs)
		isTONStart := isNativeTON(opp.Path[0].TokenIn)

		for i, leg := range opp.Path {
			dexType := resolveDexType(leg.DEX)
			swapType := resolveSwapType(leg.TokenIn, leg.TokenOut)

			if dexType == 0 {
				return fmt.Errorf("unsupported DEX in leg %d: %s", i, leg.DEX)
			}

			addrs, err := resolveSwapAddresses(ctx, api, e.tonClient, leg, dexType, swapType, contractAddr, &e.config.Chains.TON)
			if err != nil {
				return fmt.Errorf("resolve addresses for leg %d: %w", i, err)
			}

			// MinOut per step: rough slippage per hop
			stepMinOut := big.NewInt(1) // minimal — contract's overall min_profit protects us

			steps = append(steps, &TONRouteStep{
				DexType:   dexType,
				SwapType:  swapType,
				MinOut:    stepMinOut,
				PoolKind:  0, // volatile (default)
				Addresses: addrs,
			})
		}

		// Min profit: amount_in * slippage_threshold
		minProfit := big.NewInt(0) // contract verifies final_amount > start_amount + min_profit

		body, err = buildMultiHopBody(&TONContractRouteParams{
			QueryID:     uint64(time.Now().UnixNano()),
			Seqno:       seqno,
			Steps:       steps,
			StartAmount: amountIn,
			MinProfit:   minProfit,
			Deadline:    deadline,
			IsTONStart:  isTONStart,
		})
		if err != nil {
			return fmt.Errorf("build multi-hop body: %w", err)
		}
	}

	// Send message to contract via wallet
	gasAmount := big.NewInt(gasNeeded)
	extMsg, err := wallet.BuildTransfer(ctx, contractAddr, gasAmount, body, true)
	if err != nil {
		return fmt.Errorf("build transfer to contract: %w", err)
	}

	err = wallet.Send(ctx, extMsg)
	if err != nil {
		return fmt.Errorf("send transaction to contract: %w", err)
	}

	logger.Info("Transaction sent to TON contract",
		logger.String("contract", contractAddrStr),
		logger.String("opp_id", opp.ID),
		logger.Uint32("seqno", seqno),
	)

	// Wait for contract to complete (poll get methods)
	completionErr := e.waitForTONContractCompletion(ctx, api, contractAddr, isMultiHop, tradesBefore+1, e.txTimeout)
	if completionErr != nil {
		result.Status = ExecutionStatusFailed
		result.Error = fmt.Sprintf("contract execution: %v", completionErr)
		return completionErr
	}

	result.Status = ExecutionStatusConfirmed
	result.AmountIn = amountIn

	logger.Info("TON contract execution completed",
		logger.String("opp_id", opp.ID),
		logger.String("contract", contractAddrStr),
	)

	return nil
}

func (e *Executor) waitForTONContractCompletion(
	ctx context.Context,
	api tonapi.APIClientWrapped,
	contractAddr *address.Address,
	isMultiHop bool,
	expectedTrades uint64,
	timeout time.Duration,
) error {
	deadline := time.Now().Add(timeout)
	pollInterval := 2 * time.Second

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		// Check if contract is done
		if isMultiHop {
			active, err := hasActiveRoute(ctx, api, contractAddr)
			if err != nil {
				logger.Warn("Failed to check active route", logger.Err(err))
				time.Sleep(pollInterval)
				continue
			}
			if active {
				// Route still executing
				time.Sleep(pollInterval)
				continue
			}
		} else {
			locked, err := isContractLocked(ctx, api, contractAddr)
			if err != nil {
				logger.Warn("Failed to check lock status", logger.Err(err))
				time.Sleep(pollInterval)
				continue
			}
			if locked {
				// Swap still executing
				time.Sleep(pollInterval)
				continue
			}
		}

		// Contract unlocked — check trades count
		trades, err := getContractStats(ctx, api, contractAddr)
		if err != nil {
			logger.Warn("Failed to get contract stats", logger.Err(err))
			time.Sleep(pollInterval)
			continue
		}

		if trades >= expectedTrades {
			return nil // Success!
		}

		// Contract unlocked but trades didn't increment — likely bounce/failure
		return fmt.Errorf("contract unlocked but trade count didn't increment (expected %d, got %d) — swap likely failed via bounce",
			expectedTrades, trades)
	}

	return fmt.Errorf("contract execution timed out after %v", timeout)
}

// estimateTONSwapOutput queries the DEX for expected output given amountIn
// TON-07 Used to calculate proper minOut based on expected output, not input amount
func (e *Executor) estimateTONSwapOutput(
	ctx context.Context,
	api tonapi.APIClientWrapped,
	leg *detector.TradeLeg,
	amountIn *big.Int,
) (*big.Int, error) {
	var tokenIn, tokenOut *address.Address
	var err error

	if !isNativeTON(leg.TokenIn) {
		tokenIn, err = address.ParseAddr(leg.TokenIn)
		if err != nil {
			return nil, fmt.Errorf("parse token_in: %w", err)
		}
	}
	if !isNativeTON(leg.TokenOut) {
		tokenOut, err = address.ParseAddr(leg.TokenOut)
		if err != nil {
			return nil, fmt.Errorf("parse token_out: %w", err)
		}
	}

	switch strings.ToLower(leg.DEX) {
	case "dedust":
		dedustClient, err := dex.NewDedustClient(api, &e.config.Chains.TON.DEX.Dedust)
		if err != nil {
			return nil, fmt.Errorf("create DeDust client: %w", err)
		}
		return dedustClient.GetPrice(ctx, tokenIn, tokenOut, amountIn)
	case "stonfi":
		stonfiClient, err := dex.NewSTONfiClient(api, &e.config.Chains.TON.DEX.STONfi)
		if err != nil {
			return nil, fmt.Errorf("create STON.fi client: %w", err)
		}
		// For STON.fi, use pTON address for native TON
		if tokenIn == nil {
			tokenIn = dex.TONAddressSTONfi
		}
		if tokenOut == nil {
			tokenOut = dex.TONAddressSTONfi
		}
		return stonfiClient.GetPrice(ctx, tokenIn, tokenOut, amountIn)
	default:
		return nil, fmt.Errorf("unsupported DEX for estimation: %s", leg.DEX)
	}
}
