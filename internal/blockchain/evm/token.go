package evm

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"neuroarb/pkg/logger"
)

var (
	ErrTokenNotFound         = errors.New("token not found")
	ErrInsufficientAllowance = errors.New("insufficient allowance")
)

// ERC20 function selectors
var (
	// Read functions
	SelectorName        = common.Hex2Bytes("06fdde03") // name()
	SelectorSymbol      = common.Hex2Bytes("95d89b41") // symbol()
	SelectorDecimals    = common.Hex2Bytes("313ce567") // decimals()
	SelectorTotalSupply = common.Hex2Bytes("18160ddd") // totalSupply()
	SelectorBalanceOf   = common.Hex2Bytes("70a08231") // balanceOf(address)
	SelectorAllowance   = common.Hex2Bytes("dd62ed3e") // allowance(address,address)

	// Write functions
	SelectorTransfer     = common.Hex2Bytes("a9059cbb") // transfer(address,uint256)
	SelectorApprove      = common.Hex2Bytes("095ea7b3") // approve(address,uint256)
	SelectorTransferFrom = common.Hex2Bytes("23b872dd") // transferFrom(address,address,uint256)
)

// TokenClient handles ERC20 token operations
type TokenClient struct {
	client *EVMClient
}

// NewTokenClient creates a new token client
func NewTokenClient(client *EVMClient) *TokenClient {
	return &TokenClient{client: client}
}

// GetTokenInfo returns token information
func (t *TokenClient) GetTokenInfo(ctx context.Context, tokenAddr common.Address) (*TokenInfo, error) {
	ethClient, err := t.client.GetClient()
	if err != nil {
		return nil, err
	}

	info := &TokenInfo{Address: tokenAddr}

	// Get name
	nameData, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &tokenAddr,
		Data: SelectorName,
	}, nil)
	if err == nil && len(nameData) > 0 {
		info.Name = decodeString(nameData)
	}

	// Get symbol
	symbolData, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &tokenAddr,
		Data: SelectorSymbol,
	}, nil)
	if err == nil && len(symbolData) > 0 {
		info.Symbol = decodeString(symbolData)
	}

	// Get decimals
	decimalsData, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &tokenAddr,
		Data: SelectorDecimals,
	}, nil)
	if err == nil && len(decimalsData) > 0 {
		info.Decimals = uint8(new(big.Int).SetBytes(decimalsData).Uint64())
	}

	// Get total supply
	supplyData, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &tokenAddr,
		Data: SelectorTotalSupply,
	}, nil)
	if err == nil && len(supplyData) > 0 {
		info.TotalSupply = new(big.Int).SetBytes(supplyData)
	}

	return info, nil
}

// GetBalance returns token balance for an address
func (t *TokenClient) GetBalance(ctx context.Context, tokenAddr, owner common.Address) (*big.Int, error) {
	return t.client.GetTokenBalance(ctx, tokenAddr, owner)
}

// GetAllowance returns the allowance for a spender
func (t *TokenClient) GetAllowance(ctx context.Context, tokenAddr, owner, spender common.Address) (*big.Int, error) {
	ethClient, err := t.client.GetClient()
	if err != nil {
		return nil, err
	}

	// allowance(address,address) - use make to avoid mutating package-level selector slice
	data := make([]byte, 0, 4+32+32)
	data = append(data, SelectorAllowance...)
	data = append(data, common.LeftPadBytes(owner.Bytes(), 32)...)
	data = append(data, common.LeftPadBytes(spender.Bytes(), 32)...)

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &tokenAddr,
		Data: data,
	}, nil)
	if err != nil {
		return nil, err
	}

	if len(result) == 0 {
		return big.NewInt(0), nil
	}

	return new(big.Int).SetBytes(result), nil
}

// BuildApproveData builds the data for an approve transaction.
// Uses make+copy instead of append on package-level selector slices to avoid
// concurrent slice mutation.
func (t *TokenClient) BuildApproveData(spender common.Address, amount *big.Int) []byte {
	data := make([]byte, 0, 4+32+32)
	data = append(data, SelectorApprove...)
	data = append(data, common.LeftPadBytes(spender.Bytes(), 32)...)
	data = append(data, common.LeftPadBytes(amount.Bytes(), 32)...)
	return data
}

// BuildTransferData builds the data for a transfer transaction.
// Uses make+copy instead of append on package-level selector slices.
func (t *TokenClient) BuildTransferData(to common.Address, amount *big.Int) []byte {
	data := make([]byte, 0, 4+32+32)
	data = append(data, SelectorTransfer...)
	data = append(data, common.LeftPadBytes(to.Bytes(), 32)...)
	data = append(data, common.LeftPadBytes(amount.Bytes(), 32)...)
	return data
}

// BuildTransferFromData builds the data for a transferFrom transaction.
// Uses make+copy instead of append on package-level selector slices.
func (t *TokenClient) BuildTransferFromData(from, to common.Address, amount *big.Int) []byte {
	data := make([]byte, 0, 4+32+32+32)
	data = append(data, SelectorTransferFrom...)
	data = append(data, common.LeftPadBytes(from.Bytes(), 32)...)
	data = append(data, common.LeftPadBytes(to.Bytes(), 32)...)
	data = append(data, common.LeftPadBytes(amount.Bytes(), 32)...)
	return data
}

// Approve approves a spender to spend tokens
func (t *TokenClient) Approve(ctx context.Context, tokenAddr, spender common.Address, amount *big.Int) (*types.Transaction, error) {
	wallet := t.client.GetWallet()
	if wallet == nil {
		return nil, ErrWalletNotLoaded
	}

	data := t.BuildApproveData(spender, amount)

	gasPrice, err := t.client.GetGasPrice(ctx)
	if err != nil {
		return nil, err
	}

	nonce, err := t.client.GetPendingNonce(ctx, wallet.Address())
	if err != nil {
		return nil, err
	}

	tx, err := wallet.BuildAndSignTransaction(
		nonce,
		tokenAddr,
		big.NewInt(0),
		GasLimitApprove,
		gasPrice,
		data,
	)
	if err != nil {
		return nil, err
	}

	_, err = t.client.SendTransaction(ctx, tx)
	if err != nil {
		return nil, err
	}

	logger.Info("Token approval sent",
		logger.String("token", tokenAddr.Hex()),
		logger.String("spender", spender.Hex()),
		logger.String("amount", amount.String()),
	)

	return tx, nil
}

// ApproveMax approves maximum amount
func (t *TokenClient) ApproveMax(ctx context.Context, tokenAddr, spender common.Address) (*types.Transaction, error) {
	return t.Approve(ctx, tokenAddr, spender, MaxUint256)
}

// EnsureAllowance ensures sufficient allowance, approving if needed
func (t *TokenClient) EnsureAllowance(ctx context.Context, tokenAddr, spender common.Address, amount *big.Int) error {
	wallet := t.client.GetWallet()
	if wallet == nil {
		return ErrWalletNotLoaded
	}

	allowance, err := t.GetAllowance(ctx, tokenAddr, wallet.Address(), spender)
	if err != nil {
		return err
	}

	if allowance.Cmp(amount) >= 0 {
		return nil // Already sufficient
	}

	// Approve max to avoid repeated approvals
	tx, err := t.ApproveMax(ctx, tokenAddr, spender)
	if err != nil {
		return err
	}

	// Wait for confirmation
	receipt, err := t.client.WaitForReceipt(ctx, tx.Hash(), 60*1000000000) // 60 seconds
	if err != nil {
		return err
	}

	if receipt.Status != 1 {
		return errors.New("approval transaction failed")
	}

	return nil
}

// Transfer transfers tokens to an address
func (t *TokenClient) Transfer(ctx context.Context, tokenAddr, to common.Address, amount *big.Int) (*types.Transaction, error) {
	wallet := t.client.GetWallet()
	if wallet == nil {
		return nil, ErrWalletNotLoaded
	}

	// Check balance
	balance, err := t.GetBalance(ctx, tokenAddr, wallet.Address())
	if err != nil {
		return nil, err
	}

	if balance.Cmp(amount) < 0 {
		return nil, fmt.Errorf("%w: have %s, need %s", ErrInsufficientBalance, balance.String(), amount.String())
	}

	data := t.BuildTransferData(to, amount)

	gasPrice, err := t.client.GetGasPrice(ctx)
	if err != nil {
		return nil, err
	}

	nonce, err := t.client.GetPendingNonce(ctx, wallet.Address())
	if err != nil {
		return nil, err
	}

	tx, err := wallet.BuildAndSignTransaction(
		nonce,
		tokenAddr,
		big.NewInt(0),
		GasLimitERC20Transfer,
		gasPrice,
		data,
	)
	if err != nil {
		return nil, err
	}

	_, err = t.client.SendTransaction(ctx, tx)
	if err != nil {
		return nil, err
	}

	return tx, nil
}

// decodeString decodes a string from ABI-encoded data
func decodeString(data []byte) string {
	if len(data) < 64 {
		// Might be a non-standard encoding (just the string)
		return strings.TrimRight(string(data), "\x00")
	}

	// Standard ABI encoding
	offset := new(big.Int).SetBytes(data[0:32]).Uint64()
	if offset >= uint64(len(data)) {
		return strings.TrimRight(string(data), "\x00")
	}

	if offset+32 > uint64(len(data)) {
		return ""
	}

	length := new(big.Int).SetBytes(data[offset : offset+32]).Uint64()
	if offset+32+length > uint64(len(data)) {
		length = uint64(len(data)) - offset - 32
	}

	return string(data[offset+32 : offset+32+length])
}

// IsContract checks if an address is a contract
func (t *TokenClient) IsContract(ctx context.Context, addr common.Address) (bool, error) {
	ethClient, err := t.client.GetClient()
	if err != nil {
		return false, err
	}

	code, err := ethClient.CodeAt(ctx, addr, nil)
	if err != nil {
		return false, err
	}

	return len(code) > 0, nil
}

// GetMultipleBalances gets balances for multiple tokens
func (t *TokenClient) GetMultipleBalances(ctx context.Context, owner common.Address, tokens []common.Address) (map[common.Address]*big.Int, error) {
	balances := make(map[common.Address]*big.Int)

	for _, token := range tokens {
		balance, err := t.GetBalance(ctx, token, owner)
		if err != nil {
			logger.Warn("Failed to get token balance",
				logger.String("token", token.Hex()),
				logger.Err(err),
			)
			balances[token] = big.NewInt(0)
			continue
		}
		balances[token] = balance
	}

	return balances, nil
}

// Common token addresses by chain
var TokenAddresses = map[int64]map[string]common.Address{
	ChainIDBSC: {
		"WBNB": WBNBBsc,
		"USDT": USDTBsc,
		"USDC": USDCBsc,
		"BUSD": common.HexToAddress("0xe9e7CEA3DedcA5984780Bafc599bD69ADd087D56"),
		"ETH":  common.HexToAddress("0x2170Ed0880ac9A755fd29B2688956BD959F933F8"),
		"BTCB": common.HexToAddress("0x7130d2A12B9BCbFAe4f2634d864A1Ee1Ce3Ead9c"),
	},
	ChainIDArbitrum: {
		"WETH": WETHArbitrum,
		"USDT": USDTArbitrum,
		"USDC": USDCArbitrum,
		"WBTC": common.HexToAddress("0x2f2a2543B76A4166549F7aaB2e75Bef0aefC5B0f"),
		"ARB":  common.HexToAddress("0x912CE59144191C1204E64559FE8253a0e49E6548"),
	},
}

// GetTokenAddress returns the address of a token by symbol
func GetTokenAddress(chainID int64, symbol string) (common.Address, bool) {
	chainTokens, ok := TokenAddresses[chainID]
	if !ok {
		return common.Address{}, false
	}
	addr, ok := chainTokens[strings.ToUpper(symbol)]
	return addr, ok
}
