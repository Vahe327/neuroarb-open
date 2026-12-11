package solana

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"sync"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gagliardetto/solana-go/programs/token"
	"github.com/gagliardetto/solana-go/rpc"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/utils"
)

// Wallet represents a Solana wallet
type Wallet struct {
	privateKey solana.PrivateKey
	publicKey  solana.PublicKey
	client     *SolanaClient
	mu         sync.RWMutex
}

// NewWallet creates a new wallet from private key bytes
func NewWallet(privateKeyBytes []byte, client *SolanaClient) (*Wallet, error) {
	if len(privateKeyBytes) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("invalid private key size: expected %d, got %d", ed25519.PrivateKeySize, len(privateKeyBytes))
	}

	privateKey := solana.PrivateKey(privateKeyBytes)
	publicKey := privateKey.PublicKey()

	wallet := &Wallet{
		privateKey: privateKey,
		publicKey:  publicKey,
		client:     client,
	}

	logger.Info("Solana wallet loaded",
		logger.String("address", publicKey.String()),
	)

	return wallet, nil
}

// NewWalletFromFile loads a wallet from an encrypted keystore file
func NewWalletFromFile(path string, password string, client *SolanaClient) (*Wallet, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read keystore file: %w", err)
	}

	// Keystore format: {"encrypted": "base64_encrypted_data", "nonce": "base64_nonce"}
	var keystore struct {
		Encrypted string `json:"encrypted"`
		Nonce     string `json:"nonce"`
	}
	if err := json.Unmarshal(data, &keystore); err != nil {
		return nil, fmt.Errorf("parse keystore: %w", err)
	}

	// Decrypt private key
	decrypted, err := utils.Decrypt(keystore.Encrypted, keystore.Nonce, password)
	if err != nil {
		return nil, fmt.Errorf("decrypt keystore: %w", err)
	}

	return NewWallet(decrypted, client)
}

// NewWalletFromBase58 creates a wallet from base58-encoded private key
func NewWalletFromBase58(privateKeyBase58 string, client *SolanaClient) (*Wallet, error) {
	privateKey, err := solana.PrivateKeyFromBase58(privateKeyBase58)
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}

	return NewWallet(privateKey, client)
}

// Address returns the wallet address
func (w *Wallet) Address() solana.PublicKey {
	return w.publicKey
}

// AddressString returns the wallet address as string
func (w *Wallet) AddressString() string {
	return w.publicKey.String()
}

// GetBalance returns the SOL balance
func (w *Wallet) GetBalance(ctx context.Context) (uint64, error) {
	return w.client.GetBalance(ctx, w.publicKey)
}

// GetTokenBalance returns the SPL token balance
func (w *Wallet) GetTokenBalance(ctx context.Context, mint solana.PublicKey) (*big.Int, error) {
	// Find associated token account
	ata, _, err := solana.FindAssociatedTokenAddress(w.publicKey, mint)
	if err != nil {
		return nil, fmt.Errorf("find associated token address: %w", err)
	}

	balance, _, err := w.client.GetTokenBalance(ctx, ata)
	return balance, err
}

// Sign signs data with the wallet's private key
func (w *Wallet) Sign(data []byte) ([]byte, error) {
	if err := txgate.Check(); err != nil {
		return nil, err
	}
	signature := ed25519.Sign(ed25519.PrivateKey(w.privateKey), data)
	return signature, nil
}

// SignTransaction signs a transaction
func (w *Wallet) SignTransaction(tx *solana.Transaction) error {
	if err := txgate.Check(); err != nil {
		return err
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	_, err := tx.Sign(func(key solana.PublicKey) *solana.PrivateKey {
		if key.Equals(w.publicKey) {
			return &w.privateKey
		}
		return nil
	})

	return err
}

// SendSOL sends SOL to a recipient
func (w *Wallet) SendSOL(ctx context.Context, recipient solana.PublicKey, lamports uint64) (solana.Signature, error) {
	client, err := w.client.pool.GetClient()
	if err != nil {
		return solana.Signature{}, fmt.Errorf("get client: %w", err)
	}

	// Get recent blockhash
	recent, err := client.GetLatestBlockhash(ctx, rpc.CommitmentFinalized)
	if err != nil {
		return solana.Signature{}, fmt.Errorf("get recent blockhash: %w", err)
	}

	// Build transfer instruction
	instruction := system.NewTransferInstruction(
		lamports,
		w.publicKey,
		recipient,
	).Build()

	// Create transaction
	tx, err := solana.NewTransaction(
		[]solana.Instruction{instruction},
		recent.Value.Blockhash,
		solana.TransactionPayer(w.publicKey),
	)
	if err != nil {
		return solana.Signature{}, fmt.Errorf("create transaction: %w", err)
	}

	// Sign
	if err := w.SignTransaction(tx); err != nil {
		return solana.Signature{}, fmt.Errorf("sign transaction: %w", err)
	}

	// Send
	return w.client.SendTransaction(ctx, tx)
}

// SendToken sends SPL tokens to a recipient
func (w *Wallet) SendToken(ctx context.Context, mint, recipient solana.PublicKey, amount uint64) (solana.Signature, error) {
	client, err := w.client.pool.GetClient()
	if err != nil {
		return solana.Signature{}, fmt.Errorf("get client: %w", err)
	}

	// Find source ATA
	sourceATA, _, err := solana.FindAssociatedTokenAddress(w.publicKey, mint)
	if err != nil {
		return solana.Signature{}, fmt.Errorf("find source ata: %w", err)
	}

	// Find destination ATA
	destATA, _, err := solana.FindAssociatedTokenAddress(recipient, mint)
	if err != nil {
		return solana.Signature{}, fmt.Errorf("find dest ata: %w", err)
	}

	// Get recent blockhash
	recent, err := client.GetLatestBlockhash(ctx, rpc.CommitmentFinalized)
	if err != nil {
		return solana.Signature{}, fmt.Errorf("get recent blockhash: %w", err)
	}

	// Build transfer instruction
	instruction := token.NewTransferInstruction(
		amount,
		sourceATA,
		destATA,
		w.publicKey,
		nil,
	).Build()

	// Create transaction
	tx, err := solana.NewTransaction(
		[]solana.Instruction{instruction},
		recent.Value.Blockhash,
		solana.TransactionPayer(w.publicKey),
	)
	if err != nil {
		return solana.Signature{}, fmt.Errorf("create transaction: %w", err)
	}

	// Sign
	if err := w.SignTransaction(tx); err != nil {
		return solana.Signature{}, fmt.Errorf("sign transaction: %w", err)
	}

	// Send
	return w.client.SendTransaction(ctx, tx)
}

// GetAllTokenBalances returns all token balances for the wallet
func (w *Wallet) GetAllTokenBalances(ctx context.Context) (map[solana.PublicKey]*big.Int, error) {
	accounts, err := w.client.GetTokenAccountsByOwner(ctx, w.publicKey)
	if err != nil {
		return nil, fmt.Errorf("get token accounts: %w", err)
	}

	balances := make(map[solana.PublicKey]*big.Int)
	for _, acc := range accounts {
		balances[acc.Mint] = new(big.Int).SetUint64(acc.Amount)
	}

	return balances, nil
}

// ExportPublicKey returns the public key for display/verification
func (w *Wallet) ExportPublicKey() solana.PublicKey {
	return w.publicKey
}
