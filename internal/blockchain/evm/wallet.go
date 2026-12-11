package evm

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"neuroarb/internal/config"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/utils"
)

var (
	ErrWalletNotLoaded     = errors.New("wallet not loaded")
	ErrInsufficientBalance = errors.New("insufficient balance")
	ErrInvalidPrivateKey   = errors.New("invalid private key")
	ErrAddressMismatch     = errors.New("wallet address mismatch")
)

// Wallet represents an EVM wallet
type Wallet struct {
	address    common.Address
	privateKey *ecdsa.PrivateKey
	publicKey  *ecdsa.PublicKey
	chainID    *big.Int
}

// NewWallet creates a new wallet from encrypted private key
func NewWallet(cfg *config.WalletConfig, chainID *big.Int, encryptionKey string) (*Wallet, error) {
	if cfg.EncryptedKeyPath == "" {
		return nil, errors.New("encrypted key path not provided")
	}

	// Decrypt private key
	privateKeyBytes, err := utils.DecryptPrivateKey(cfg.EncryptedKeyPath, encryptionKey)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt private key: %w", err)
	}

	privateKey, err := crypto.ToECDSA(privateKeyBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidPrivateKey, err.Error())
	}

	// Zero out the private key bytes
	utils.ZeroBytes(privateKeyBytes)

	publicKey := privateKey.Public().(*ecdsa.PublicKey)
	address := crypto.PubkeyToAddress(*publicKey)

	// Verify address if provided in config
	if cfg.Address != "" {
		expectedAddr := common.HexToAddress(cfg.Address)
		if address != expectedAddr {
			return nil, fmt.Errorf("%w: expected %s, got %s", ErrAddressMismatch, expectedAddr.Hex(), address.Hex())
		}
	}

	logger.Info("EVM wallet loaded",
		logger.String("address", address.Hex()),
	)

	return &Wallet{
		address:    address,
		privateKey: privateKey,
		publicKey:  publicKey,
		chainID:    chainID,
	}, nil
}

// NewWalletFromPrivateKey creates a wallet from a raw private key
func NewWalletFromPrivateKey(privateKeyHex string, chainID *big.Int) (*Wallet, error) {
	privateKey, err := crypto.HexToECDSA(privateKeyHex)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidPrivateKey, err.Error())
	}

	publicKey := privateKey.Public().(*ecdsa.PublicKey)
	address := crypto.PubkeyToAddress(*publicKey)

	return &Wallet{
		address:    address,
		privateKey: privateKey,
		publicKey:  publicKey,
		chainID:    chainID,
	}, nil
}

// Address returns the wallet address
func (w *Wallet) Address() common.Address {
	return w.address
}

// AddressString returns the wallet address as hex string
func (w *Wallet) AddressString() string {
	return w.address.Hex()
}

// ChainID returns the chain ID
func (w *Wallet) ChainID() *big.Int {
	return w.chainID
}

// SignTransaction signs a transaction
func (w *Wallet) SignTransaction(tx *types.Transaction) (*types.Transaction, error) {
	if err := txgate.Check(); err != nil {
		return nil, err
	}
	signer := types.LatestSignerForChainID(w.chainID)
	signedTx, err := types.SignTx(tx, signer, w.privateKey)
	if err != nil {
		return nil, fmt.Errorf("failed to sign transaction: %w", err)
	}
	return signedTx, nil
}

// SignMessage signs a message with the wallet's private key
func (w *Wallet) SignMessage(message []byte) ([]byte, error) {
	if err := txgate.Check(); err != nil {
		return nil, err
	}
	hash := crypto.Keccak256Hash(message)
	signature, err := crypto.Sign(hash.Bytes(), w.privateKey)
	if err != nil {
		return nil, fmt.Errorf("failed to sign message: %w", err)
	}
	return signature, nil
}

// SignPersonalMessage signs a message using EIP-191 personal_sign format.
// Prefixes with "\x19Ethereum Signed Message:\n{len}" before keccak256+sign.
// Returns 65-byte signature with recovery id adjusted to 27/28.
func (w *Wallet) SignPersonalMessage(message []byte) ([]byte, error) {
	if err := txgate.Check(); err != nil {
		return nil, err
	}
	prefix := fmt.Sprintf("\x19Ethereum Signed Message:\n%d", len(message))
	prefixed := append([]byte(prefix), message...)
	hash := crypto.Keccak256Hash(prefixed)
	signature, err := crypto.Sign(hash.Bytes(), w.privateKey)
	if err != nil {
		return nil, fmt.Errorf("failed to sign personal message: %w", err)
	}
	// Adjust recovery id: go-ethereum uses 0/1, EIP-191 expects 27/28
	if len(signature) == 65 {
		signature[64] += 27
	}
	return signature, nil
}

// SignEIP712 signs an EIP-712 typed data hash
func (w *Wallet) SignEIP712(domainSeparator, structHash common.Hash) ([]byte, error) {
	if err := txgate.Check(); err != nil {
		return nil, err
	}
	// EIP-712 signature: keccak256("\x19\x01" ++ domainSeparator ++ structHash)
	rawData := []byte{0x19, 0x01}
	rawData = append(rawData, domainSeparator.Bytes()...)
	rawData = append(rawData, structHash.Bytes()...)

	hash := crypto.Keccak256Hash(rawData)
	signature, err := crypto.Sign(hash.Bytes(), w.privateKey)
	if err != nil {
		return nil, fmt.Errorf("failed to sign EIP-712: %w", err)
	}

	// Adjust V value for Ethereum
	if signature[64] < 27 {
		signature[64] += 27
	}

	return signature, nil
}

// VerifySignature verifies a signature
func (w *Wallet) VerifySignature(message, signature []byte) bool {
	hash := crypto.Keccak256Hash(message)
	sigPublicKey, err := crypto.SigToPub(hash.Bytes(), signature)
	if err != nil {
		return false
	}
	return crypto.PubkeyToAddress(*sigPublicKey) == w.address
}

// BuildAndSignTransaction builds and signs a transaction
func (w *Wallet) BuildAndSignTransaction(
	nonce uint64,
	to common.Address,
	value *big.Int,
	gasLimit uint64,
	gasPrice *big.Int,
	data []byte,
) (*types.Transaction, error) {
	tx := types.NewTx(&types.LegacyTx{
		Nonce:    nonce,
		GasPrice: gasPrice,
		Gas:      gasLimit,
		To:       &to,
		Value:    value,
		Data:     data,
	})

	return w.SignTransaction(tx)
}

// BuildAndSignEIP1559Transaction builds and signs an EIP-1559 transaction
func (w *Wallet) BuildAndSignEIP1559Transaction(
	nonce uint64,
	to common.Address,
	value *big.Int,
	gasLimit uint64,
	gasTipCap *big.Int,
	gasFeeCap *big.Int,
	data []byte,
) (*types.Transaction, error) {
	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   w.chainID,
		Nonce:     nonce,
		GasTipCap: gasTipCap,
		GasFeeCap: gasFeeCap,
		Gas:       gasLimit,
		To:        &to,
		Value:     value,
		Data:      data,
	})

	return w.SignTransaction(tx)
}

// Transfer sends native tokens to an address
func (w *Wallet) Transfer(
	ctx context.Context,
	client *EVMClient,
	to common.Address,
	amount *big.Int,
) (*types.Transaction, error) {
	// Check balance
	balance, err := client.GetBalance(ctx, w.address)
	if err != nil {
		return nil, err
	}

	// Get gas price
	gasPrice, err := client.GetGasPrice(ctx)
	if err != nil {
		return nil, err
	}

	// Calculate gas cost
	gasCost := new(big.Int).Mul(gasPrice, big.NewInt(int64(GasLimitTransfer)))

	// Check if we have enough balance
	totalNeeded := new(big.Int).Add(amount, gasCost)
	if balance.Cmp(totalNeeded) < 0 {
		return nil, ErrInsufficientBalance
	}

	// Get nonce
	nonce, err := client.GetPendingNonce(ctx, w.address)
	if err != nil {
		return nil, err
	}

	// Build and sign transaction
	signedTx, err := w.BuildAndSignTransaction(
		nonce,
		to,
		amount,
		GasLimitTransfer,
		gasPrice,
		nil,
	)
	if err != nil {
		return nil, err
	}

	// Send transaction
	_, err = client.SendTransaction(ctx, signedTx)
	if err != nil {
		return nil, err
	}

	return signedTx, nil
}

// GenerateNewWallet generates a new random wallet
func GenerateNewWallet(chainID *big.Int) (*Wallet, string, error) {
	privateKey, err := crypto.GenerateKey()
	if err != nil {
		return nil, "", err
	}

	publicKey := privateKey.Public().(*ecdsa.PublicKey)
	address := crypto.PubkeyToAddress(*publicKey)
	privateKeyHex := fmt.Sprintf("%x", crypto.FromECDSA(privateKey))

	wallet := &Wallet{
		address:    address,
		privateKey: privateKey,
		publicKey:  publicKey,
		chainID:    chainID,
	}

	return wallet, privateKeyHex, nil
}

// PublicKeyBytes returns the public key bytes
func (w *Wallet) PublicKeyBytes() []byte {
	return crypto.FromECDSAPub(w.publicKey)
}

// PrivateKeyBytes returns the private key bytes (use with caution)
func (w *Wallet) PrivateKeyBytes() []byte {
	return crypto.FromECDSA(w.privateKey)
}
