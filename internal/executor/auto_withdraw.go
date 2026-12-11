package executor

import (
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/pkg/logger"
)

// LIQUIDATION MODULE — Auto-Withdrawal
//
// After a successful liquidation, automatically withdraw profit tokens from the
// LiquidationBot contract back to the EOA wallet.

// liqAutoWithdrawMinProfitUSD is the minimum profit before triggering auto-withdrawal.
var liqAutoWithdrawMinProfitUSD = decimal.NewFromInt(10)

// autoWithdrawAfterLiquidation withdraws the gained token from contract to EOA wallet.
// Called after a successful liquidation execution.
func (lm *LiquidationMonitor) autoWithdrawAfterLiquidation(
	ctx context.Context,
	opp *LiquidationOpportunity,
	result *LiquidationResult,
) {
	if !result.Success {
		return
	}
	if result.ProfitActual.LessThan(liqAutoWithdrawMinProfitUSD) {
		logger.Debug("[LIQUIDATION-WITHDRAW] Profit below threshold, skipping",
			logger.String("profit", result.ProfitActual.StringFixed(2)),
			logger.String("threshold", liqAutoWithdrawMinProfitUSD.StringFixed(2)))
		return
	}

	// After liquidation, the contract holds profit in the debt token.
	withdrawToken := opp.DebtToken
	chain := opp.Chain

	var contractAddr common.Address
	switch chain {
	case "bsc":
		contractAddr = lm.bscContractAddr
	case "sonic":
		contractAddr = lm.sonicContractAddr
	default:
		contractAddr = lm.avaxContractAddr
	}

	if contractAddr == (common.Address{}) {
		logger.Warn("[LIQUIDATION-WITHDRAW] No contract address for chain",
			logger.String("chain", chain))
		return
	}

	client, ok := lm.getChainClient(chain)
	if !ok {
		logger.Warn("[LIQUIDATION-WITHDRAW] No EVM client for chain",
			logger.String("chain", chain))
		return
	}

	// Check balance of the token in contract first
	balance, err := lm.getContractTokenBalance(ctx, client, contractAddr, withdrawToken)
	if err != nil {
		logger.Warn("[LIQUIDATION-WITHDRAW] Failed to check balance",
			logger.String("chain", chain),
			logger.String("token", opp.DebtSymbol),
			logger.Err(err))
		return
	}

	if balance.Sign() <= 0 {
		logger.Debug("[LIQUIDATION-WITHDRAW] No balance to withdraw",
			logger.String("chain", chain),
			logger.String("token", opp.DebtSymbol))
		return
	}

	// Call withdrawAll(token)
	txHash, err := lm.executeWithdrawAll(ctx, client, contractAddr, withdrawToken, chain)
	if err != nil {
		logger.Error("[LIQUIDATION-WITHDRAW] Failed",
			logger.String("chain", chain),
			logger.String("token", opp.DebtSymbol),
			logger.String("contract", contractAddr.Hex()[:10]),
			logger.Err(err))
		return
	}

	balanceDec := decimal.NewFromBigInt(balance, -int32(opp.DebtDecimals))
	logger.Info("[LIQUIDATION-WITHDRAW] Success",
		logger.String("chain", chain),
		logger.String("token", opp.DebtSymbol),
		logger.String("amount", balanceDec.StringFixed(6)),
		logger.String("tx_hash", txHash),
		logger.String("contract", contractAddr.Hex()[:10]))

	// Broadcast withdrawal event to dashboard
	lm.broadcastWS("liquidation_withdrawal", map[string]interface{}{
		"chain":    chain,
		"token":    opp.DebtSymbol,
		"amount":   balanceDec.StringFixed(6),
		"tx_hash":  txHash,
		"contract": contractAddr.Hex(),
	})
}

// getContractTokenBalance returns the ERC20 balance of a token held by the contract.
func (lm *LiquidationMonitor) getContractTokenBalance(
	ctx context.Context,
	client *evm.EVMClient,
	contractAddr, token common.Address,
) (*big.Int, error) {
	// balanceOf(address) selector: 0x70a08231
	calldata := make([]byte, 36)
	copy(calldata[0:4], []byte{0x70, 0xa0, 0x82, 0x31})
	// Left-pad address to 32 bytes
	copy(calldata[4+12:36], contractAddr.Bytes())

	result, err := client.CallContract(ctx, ethereum.CallMsg{
		To:   &token,
		Data: calldata,
	})
	if err != nil {
		return nil, fmt.Errorf("balanceOf call: %w", err)
	}
	if len(result) < 32 {
		return big.NewInt(0), nil
	}
	return new(big.Int).SetBytes(result), nil
}

// executeWithdrawAll sends a withdrawAll(token) TX to the LiquidationBot contract.
// Returns the TX hash on success.
func (lm *LiquidationMonitor) executeWithdrawAll(
	ctx context.Context,
	client *evm.EVMClient,
	contractAddr, token common.Address,
	chain string,
) (string, error) {
	// Pack withdrawAll(address token) calldata
	calldata, err := lm.liquidationBotABI.Pack("withdrawAll", token)
	if err != nil {
		return "", fmt.Errorf("pack withdrawAll: %w", err)
	}

	ethClient, err := client.GetClient()
	if err != nil {
		return "", fmt.Errorf("get eth client: %w", err)
	}

	wallet := client.GetWallet()
	fromAddr := wallet.Address()

	gasLimit, err := ethClient.EstimateGas(ctx, ethereum.CallMsg{
		From: fromAddr,
		To:   &contractAddr,
		Data: calldata,
	})
	if err != nil {
		return "", fmt.Errorf("estimate gas: %w", err)
	}
	gasLimit = gasLimit * 130 / 100

	gasPrice, err := ethClient.SuggestGasPrice(ctx)
	if err != nil {
		return "", fmt.Errorf("suggest gas price: %w", err)
	}

	nonce, err := ethClient.PendingNonceAt(ctx, fromAddr)
	if err != nil {
		return "", fmt.Errorf("get nonce: %w", err)
	}

	tx := types.NewTransaction(nonce, contractAddr, big.NewInt(0), gasLimit, gasPrice, calldata)

	signedTx, err := wallet.SignTransaction(tx)
	if err != nil {
		return "", fmt.Errorf("sign TX: %w", err)
	}

	if err := client.SendTransactionDirect(ctx, signedTx); err != nil {
		return "", fmt.Errorf("send TX: %w", err)
	}

	logger.Info("[LIQUIDATION-WITHDRAW] TX sent",
		logger.String("chain", chain),
		logger.String("tx_hash", signedTx.Hash().Hex()),
		logger.String("token", token.Hex()[:10]),
		logger.Uint64("gas_limit", gasLimit))

	return signedTx.Hash().Hex(), nil
}
