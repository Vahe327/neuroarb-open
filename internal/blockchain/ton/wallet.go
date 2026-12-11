package ton

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/ton"
	"github.com/xssnick/tonutils-go/ton/wallet"
	"github.com/xssnick/tonutils-go/tvm/cell"

	"neuroarb/internal/config"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/utils"
)

var (
	ErrWalletNotLoaded     = errors.New("wallet not loaded")
	ErrInsufficientBalance = errors.New("insufficient balance")
	ErrInvalidPrivateKey   = errors.New("invalid private key")
)

// Wallet represents a TON wallet
type Wallet struct {
	address    *address.Address
	privateKey ed25519.PrivateKey
	publicKey  ed25519.PublicKey
	wallet     *wallet.Wallet
	version    WalletVersion
	subwallet  uint32
	seqno      uint32
	seqnoMu    sync.Mutex
	api        ton.APIClientWrapped
}

// NewWallet creates a new wallet from encrypted private key
func NewWallet(cfg *config.WalletConfig, api ton.APIClientWrapped, encryptionKey string) (*Wallet, error) {
	if cfg.EncryptedKeyPath == "" {
		return nil, errors.New("encrypted key path not provided")
	}

	// Decrypt private key
	privateKeyBytes, err := utils.DecryptPrivateKey(cfg.EncryptedKeyPath, encryptionKey)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt private key: %w", err)
	}

	if len(privateKeyBytes) != ed25519.PrivateKeySize {
		return nil, ErrInvalidPrivateKey
	}

	privateKey := ed25519.PrivateKey(privateKeyBytes)
	publicKey := privateKey.Public().(ed25519.PublicKey)

	// Create wallet with V4R2 (most common)
	w, err := wallet.FromPrivateKey(api, privateKey, wallet.V4R2)
	if err != nil {
		return nil, fmt.Errorf("failed to create wallet: %w", err)
	}

	walletAddress := w.WalletAddress()

	// Verify address if provided in config
	if cfg.Address != "" {
		expectedAddr, err := address.ParseAddr(cfg.Address)
		if err != nil {
			return nil, fmt.Errorf("invalid wallet address in config: %w", err)
		}
		if walletAddress.String() != expectedAddr.String() {
			return nil, fmt.Errorf("wallet address mismatch: expected %s, got %s", expectedAddr.String(), walletAddress.String())
		}
	}

	logger.Info("Wallet loaded",
		logger.String("address", walletAddress.String()),
	)

	return &Wallet{
		address:    walletAddress,
		privateKey: privateKey,
		publicKey:  publicKey,
		wallet:     w,
		version:    WalletV4R2,
		subwallet:  wallet.DefaultSubwallet,
		api:        api,
	}, nil
}

// NewWalletFromSeed creates a wallet from seed phrase
func NewWalletFromSeed(seed []string, api ton.APIClientWrapped) (*Wallet, error) {
	w, err := wallet.FromSeed(api, seed, wallet.V4R2)
	if err != nil {
		return nil, fmt.Errorf("failed to create wallet from seed: %w", err)
	}

	privateKey := w.PrivateKey()
	publicKey := privateKey.Public().(ed25519.PublicKey)

	return &Wallet{
		address:    w.WalletAddress(),
		privateKey: privateKey,
		publicKey:  publicKey,
		wallet:     w,
		version:    WalletV4R2,
		subwallet:  wallet.DefaultSubwallet,
		api:        api,
	}, nil
}

// NewWalletFromPrivateKeyHex creates a wallet from a raw private key hex string.
// Accepts 64-byte private key or 32-byte seed; both will be converted to ed25519.PrivateKey.
func NewWalletFromPrivateKeyHex(privateKeyHex string, api ton.APIClientWrapped) (*Wallet, error) {
	privateKeyHex = strings.TrimPrefix(privateKeyHex, "0x")
	keyBytes, err := hex.DecodeString(privateKeyHex)
	if err != nil {
		return nil, fmt.Errorf("invalid private key hex: %w", err)
	}

	var privateKey ed25519.PrivateKey
	switch len(keyBytes) {
	case ed25519.PrivateKeySize:
		privateKey = ed25519.PrivateKey(keyBytes)
	case ed25519.SeedSize:
		privateKey = ed25519.NewKeyFromSeed(keyBytes)
	default:
		return nil, fmt.Errorf("%w: expected %d or %d bytes, got %d", ErrInvalidPrivateKey, ed25519.PrivateKeySize, ed25519.SeedSize, len(keyBytes))
	}

	publicKey := privateKey.Public().(ed25519.PublicKey)
	w, err := wallet.FromPrivateKey(api, privateKey, wallet.V4R2)
	if err != nil {
		return nil, fmt.Errorf("failed to create wallet: %w", err)
	}

	return &Wallet{
		address:    w.WalletAddress(),
		privateKey: privateKey,
		publicKey:  publicKey,
		wallet:     w,
		version:    WalletV4R2,
		subwallet:  wallet.DefaultSubwallet,
		api:        api,
	}, nil
}

// Address returns the wallet address
func (w *Wallet) Address() *address.Address {
	return w.address
}

// AddressString returns the wallet address as string
func (w *Wallet) AddressString() string {
	return w.address.String()
}

// GetBalance returns the wallet's TON balance
func (w *Wallet) GetBalance(ctx context.Context) (*big.Int, error) {
	master, err := w.api.GetMasterchainInfo(ctx)
	if err != nil {
		return nil, err
	}

	account, err := w.api.GetAccount(ctx, master, w.address)
	if err != nil {
		return nil, err
	}

	if !account.IsActive {
		return big.NewInt(0), nil
	}

	return account.State.Balance.Nano(), nil
}

// GetSeqno returns the current seqno
func (w *Wallet) GetSeqno(ctx context.Context) (uint32, error) {
	w.seqnoMu.Lock()
	defer w.seqnoMu.Unlock()

	master, err := w.api.GetMasterchainInfo(ctx)
	if err != nil {
		return 0, err
	}

	account, err := w.api.GetAccount(ctx, master, w.address)
	if err != nil {
		return 0, err
	}

	if !account.IsActive {
		return 0, nil
	}

	// Run get_seqno method on the wallet contract
	result, err := w.api.RunGetMethod(ctx, master, w.address, "seqno")
	if err != nil {
		// If method doesn't exist, return 0
		return 0, nil
	}

	seqno := uint32(result.MustInt(0).Uint64())
	w.seqno = seqno
	return seqno, nil
}

// BuildTransfer builds an external message for a TON transfer
func (w *Wallet) BuildTransfer(ctx context.Context, to *address.Address, amount *big.Int, body *cell.Cell, bounce bool) (*tlb.ExternalMessage, error) {
	// Build internal message
	internalMsg := &wallet.Message{
		Mode: wallet.PayGasSeparately + wallet.IgnoreErrors,
		InternalMessage: &tlb.InternalMessage{
			IHRDisabled: true,
			Bounce:      bounce,
			DstAddr:     to,
			Amount:      tlb.FromNanoTON(amount),
			Body:        body,
		},
	}

	return w.wallet.BuildExternalMessageForMany(ctx, []*wallet.Message{internalMsg})
}

// BuildMultiTransfer builds an external message for multiple transfers
func (w *Wallet) BuildMultiTransfer(ctx context.Context, messages []*Message) (*tlb.ExternalMessage, error) {
	walletMessages := make([]*wallet.Message, 0, len(messages))

	for _, msg := range messages {
		walletMsg := &wallet.Message{
			Mode: wallet.PayGasSeparately + wallet.IgnoreErrors,
			InternalMessage: &tlb.InternalMessage{
				IHRDisabled: true,
				Bounce:      msg.Bounce,
				DstAddr:     msg.To,
				Amount:      tlb.FromNanoTON(msg.Amount),
				Body:        msg.Body,
			},
		}
		if msg.StateInit != nil {
			walletMsg.InternalMessage.StateInit = msg.StateInit
		}
		walletMessages = append(walletMessages, walletMsg)
	}

	return w.wallet.BuildExternalMessageForMany(ctx, walletMessages)
}

// Send sends a transaction
func (w *Wallet) Send(ctx context.Context, msg *tlb.ExternalMessage) error {
	if err := txgate.Check(); err != nil {
		return err
	}
	return w.api.SendExternalMessage(ctx, msg)
}

// Transfer sends TON to an address
func (w *Wallet) Transfer(ctx context.Context, to *address.Address, amount *big.Int, comment string, bounce bool) error {
	// Check balance
	balance, err := w.GetBalance(ctx)
	if err != nil {
		return err
	}

	// Account for fees (0.05 TON)
	minRequired := new(big.Int).Add(amount, big.NewInt(50000000))
	if balance.Cmp(minRequired) < 0 {
		return ErrInsufficientBalance
	}

	// Build comment body if provided
	var body *cell.Cell
	if comment != "" {
		body = cell.BeginCell().
			MustStoreUInt(0, 32). // op code for comment
			MustStoreStringSnake(comment).
			EndCell()
	}

	// Build and send message
	extMsg, err := w.BuildTransfer(ctx, to, amount, body, bounce)
	if err != nil {
		return err
	}

	return w.Send(ctx, extMsg)
}

// TransferJetton transfers jettons
func (w *Wallet) TransferJetton(ctx context.Context, params *JettonTransferParams) error {
	// Get jetton wallet address
	jettonWalletAddr, err := params.Client.GetJettonWalletAddress(ctx, params.JettonMaster, w.address)
	if err != nil {
		return fmt.Errorf("failed to get jetton wallet address: %w", err)
	}

	// Build transfer body
	body := BuildJettonTransferBody(
		params.QueryID,
		params.Amount,
		params.Destination,
		w.address, // response destination
		nil,       // custom payload
		params.ForwardAmount,
		params.ForwardPayload,
	)

	// Calculate amount to send (gas + forward)
	amountToSend := new(big.Int).Add(
		big.NewInt(JettonTransferGas),
		params.ForwardAmount,
	)

	// Build and send
	extMsg, err := w.BuildTransfer(ctx, jettonWalletAddr, amountToSend, body.EndCell(), true)
	if err != nil {
		return err
	}

	return w.Send(ctx, extMsg)
}

// JettonTransferParams represents parameters for jetton transfer
type JettonTransferParams struct {
	Client         *TONClient
	JettonMaster   *address.Address
	Destination    *address.Address
	Amount         *big.Int
	ForwardAmount  *big.Int
	ForwardPayload *cell.Cell
	QueryID        uint64
}

// BuildJettonTransferBody builds the body for a jetton transfer
func BuildJettonTransferBody(
	queryID uint64,
	amount *big.Int,
	destination *address.Address,
	responseDestination *address.Address,
	customPayload *cell.Cell,
	forwardAmount *big.Int,
	forwardPayload *cell.Cell,
) *cell.Builder {
	builder := cell.BeginCell().
		MustStoreUInt(OpTransfer, 32).
		MustStoreUInt(queryID, 64).
		MustStoreBigCoins(amount).
		MustStoreAddr(destination).
		MustStoreAddr(responseDestination)

	if customPayload != nil {
		builder.MustStoreBoolBit(true).MustStoreRef(customPayload)
	} else {
		builder.MustStoreBoolBit(false)
	}

	builder.MustStoreBigCoins(forwardAmount)

	if forwardPayload != nil {
		builder.MustStoreBoolBit(true).MustStoreRef(forwardPayload)
	} else {
		builder.MustStoreBoolBit(false)
	}

	return builder
}

// Sign signs data with the wallet's private key
func (w *Wallet) Sign(data []byte) []byte {
	if txgate.Check() != nil {
		return nil
	}
	return ed25519.Sign(w.privateKey, data)
}

// Verify verifies a signature
func (w *Wallet) Verify(data, signature []byte) bool {
	return ed25519.Verify(w.publicKey, data, signature)
}

// WaitForTransaction waits for a transaction to be confirmed
func (w *Wallet) WaitForTransaction(ctx context.Context, seqno uint32, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		currentSeqno, err := w.GetSeqno(ctx)
		if err != nil {
			time.Sleep(time.Second)
			continue
		}

		if currentSeqno > seqno {
			return nil
		}

		time.Sleep(2 * time.Second)
	}

	return errors.New("transaction not confirmed within timeout")
}

// GenerateQueryID generates a unique query ID
func GenerateQueryID() uint64 {
	return uint64(time.Now().UnixNano())
}

// SendSwapTransaction sends a swap transaction to a DEX
func (w *Wallet) SendSwapTransaction(ctx context.Context, swapTx *SwapTransaction) (string, error) {
	// Get current seqno for tracking
	seqno, err := w.GetSeqno(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get seqno: %w", err)
	}

	// Check balance
	balance, err := w.GetBalance(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get balance: %w", err)
	}

	requiredBalance := swapTx.GasAmount
	if swapTx.TokenIn == nil {
		// For native TON swaps, add the amount to required balance
		requiredBalance = new(big.Int).Add(requiredBalance, swapTx.AmountIn)
	}

	if balance.Cmp(requiredBalance) < 0 {
		return "", fmt.Errorf("%w: need %s, have %s", ErrInsufficientBalance, requiredBalance.String(), balance.String())
	}

	// Determine destination based on token type
	var destAddr *address.Address
	var sendAmount *big.Int

	if swapTx.TokenIn == nil {
		// Native TON -> Jetton: send to vault/pool with swap payload
		destAddr = swapTx.PoolAddress
		sendAmount = new(big.Int).Add(swapTx.AmountIn, swapTx.GasAmount)
	} else {
		// Jetton -> Jetton or Jetton -> TON: send jetton transfer to jetton wallet
		// The swap will be executed via forward payload
		destAddr = swapTx.PoolAddress
		sendAmount = swapTx.GasAmount
	}

	// Build external message
	extMsg, err := w.BuildTransfer(ctx, destAddr, sendAmount, swapTx.Payload, true)
	if err != nil {
		return "", fmt.Errorf("failed to build transaction: %w", err)
	}

	// Send transaction
	if err := w.Send(ctx, extMsg); err != nil {
		return "", fmt.Errorf("failed to send transaction: %w", err)
	}

	// Generate tx hash from seqno (simplified - real implementation would compute BOC hash)
	txHash := fmt.Sprintf("%s:%d", w.address.String(), seqno+1)

	logger.Info("Swap transaction sent",
		logger.String("wallet", w.address.String()),
		logger.String("dest", destAddr.String()),
		logger.String("amount", sendAmount.String()),
		logger.String("tx_hash", txHash),
	)

	// Wait for confirmation
	if err := w.WaitForTransaction(ctx, seqno, 60*time.Second); err != nil {
		return txHash, fmt.Errorf("transaction not confirmed: %w", err)
	}

	return txHash, nil
}

// SwapTransaction represents a swap transaction for DEX
type SwapTransaction struct {
	PoolAddress   *address.Address
	TokenIn       *address.Address
	TokenOut      *address.Address
	AmountIn      *big.Int
	MinAmountOut  *big.Int
	ExpectedOut   *big.Int
	Payload       *cell.Cell
	GasAmount     *big.Int
	ForwardAmount *big.Int
}

// GenerateNewWallet generates a new wallet with random private key
func GenerateNewWallet(api ton.APIClientWrapped, version WalletVersion) (*Wallet, []string, error) {
	seed := wallet.NewSeed()

	var walletVersion wallet.Version
	switch version {
	case WalletV3R1:
		walletVersion = wallet.V3R1
	case WalletV3R2:
		walletVersion = wallet.V3R2
	case WalletV4R1:
		walletVersion = wallet.V4R1
	case WalletV4R2:
		walletVersion = wallet.V4R2
	default:
		walletVersion = wallet.V4R2
	}

	w, err := wallet.FromSeed(api, seed, walletVersion)
	if err != nil {
		return nil, nil, err
	}

	privateKey := w.PrivateKey()
	publicKey := privateKey.Public().(ed25519.PublicKey)

	wallet := &Wallet{
		address:    w.WalletAddress(),
		privateKey: privateKey,
		publicKey:  publicKey,
		wallet:     w,
		version:    version,
		subwallet:  wallet.DefaultSubwallet,
		api:        api,
	}

	return wallet, seed, nil
}
