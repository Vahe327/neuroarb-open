package wallet

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"golang.org/x/crypto/argon2"

	"neuroarb/pkg/logger"
)

var (
	ErrKeystoreNotFound  = errors.New("keystore not found")
	ErrInvalidPassword   = errors.New("invalid password or corrupted keystore")
	ErrKeyNotFound       = errors.New("key not found in keystore")
	ErrKeystoreCorrupted = errors.New("keystore file corrupted")
	ErrEncryptionFailed  = errors.New("encryption failed")
	ErrDecryptionFailed  = errors.New("decryption failed")
)

// Argon2 parameters for key derivation
const (
	argon2Time    = 3
	argon2Memory  = 64 * 1024 // 64 MB
	argon2Threads = 4
	argon2KeyLen  = 32
	saltLen       = 32
	nonceLen      = 12
)

// Keystore manages encrypted private keys
type Keystore struct {
	path    string
	entries map[string]*KeystoreEntry // chain:address -> entry
	mu      sync.RWMutex
}

// NewKeystore creates a new keystore
func NewKeystore(path string) (*Keystore, error) {
	ks := &Keystore{
		path:    path,
		entries: make(map[string]*KeystoreEntry),
	}

	// Create directory if not exists
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create keystore directory: %w", err)
	}

	// Load existing keystore if exists
	if _, err := os.Stat(path); err == nil {
		if err := ks.load(); err != nil {
			return nil, fmt.Errorf("failed to load keystore: %w", err)
		}
	}

	logger.Info("Keystore initialized",
		logger.String("path", path),
		logger.Int("entries", len(ks.entries)),
	)

	return ks, nil
}

// StoreEVMKey stores an EVM private key encrypted
func (ks *Keystore) StoreEVMKey(chain ChainType, privateKey *ecdsa.PrivateKey, password []byte) error {
	address := crypto.PubkeyToAddress(privateKey.PublicKey)
	keyBytes := crypto.FromECDSA(privateKey)

	return ks.storeKey(chain, address.Hex(), keyBytes, password)
}

// StoreTONKey stores a TON private key encrypted
func (ks *Keystore) StoreTONKey(chain ChainType, address string, privateKey []byte, password []byte) error {
	return ks.storeKey(chain, address, privateKey, password)
}

// storeKey encrypts and stores a key
func (ks *Keystore) storeKey(chain ChainType, address string, keyBytes []byte, password []byte) error {
	// Generate salt
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return fmt.Errorf("failed to generate salt: %w", err)
	}

	// Derive encryption key using Argon2id
	derivedKey := argon2.IDKey(password, salt, argon2Time, argon2Memory, argon2Threads, argon2KeyLen)

	// Generate nonce
	nonce := make([]byte, nonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Errorf("failed to generate nonce: %w", err)
	}

	// Encrypt using AES-256-GCM
	block, err := aes.NewCipher(derivedKey)
	if err != nil {
		return fmt.Errorf("failed to create cipher: %w", err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return fmt.Errorf("failed to create GCM: %w", err)
	}

	encryptedKey := gcm.Seal(nil, nonce, keyBytes, nil)

	// Create entry
	entry := &KeystoreEntry{
		Chain:          chain,
		Address:        address,
		EncryptedKey:   encryptedKey,
		Salt:           salt,
		Nonce:          nonce,
		KeyDerivation:  "argon2id",
		EncryptionAlgo: "aes-256-gcm",
		CreatedAt:      time.Now(),
	}

	// Store in memory and persist to disk under single lock (no race between store and save)
	ks.mu.Lock()
	key := fmt.Sprintf("%s:%s", chain, address)
	ks.entries[key] = entry
	ks.mu.Unlock()

	// Persist to disk (save acquires its own RLock)
	if err := ks.save(); err != nil {
		// Remove the entry on save failure to keep consistent state
		ks.mu.Lock()
		delete(ks.entries, key)
		ks.mu.Unlock()
		return fmt.Errorf("failed to save keystore: %w", err)
	}

	logger.Info("Key stored in keystore",
		logger.String("chain", string(chain)),
		logger.String("address", address),
	)

	return nil
}

// LoadEVMKey loads and decrypts an EVM private key
func (ks *Keystore) LoadEVMKey(chain ChainType, address string, password []byte) (*ecdsa.PrivateKey, error) {
	keyBytes, err := ks.loadKey(chain, address, password)
	if err != nil {
		return nil, err
	}

	privateKey, err := crypto.ToECDSA(keyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse EVM key: %w", err)
	}

	return privateKey, nil
}

// LoadTONKey loads and decrypts a TON private key
func (ks *Keystore) LoadTONKey(chain ChainType, address string, password []byte) ([]byte, error) {
	return ks.loadKey(chain, address, password)
}

// loadKey decrypts and returns a key
func (ks *Keystore) loadKey(chain ChainType, address string, password []byte) ([]byte, error) {
	ks.mu.RLock()
	key := fmt.Sprintf("%s:%s", chain, address)
	entry, exists := ks.entries[key]
	ks.mu.RUnlock()

	if !exists {
		return nil, ErrKeyNotFound
	}

	// Derive key using Argon2id
	derivedKey := argon2.IDKey(password, entry.Salt, argon2Time, argon2Memory, argon2Threads, argon2KeyLen)

	// Decrypt using AES-256-GCM
	block, err := aes.NewCipher(derivedKey)
	if err != nil {
		return nil, ErrDecryptionFailed
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, ErrDecryptionFailed
	}

	keyBytes, err := gcm.Open(nil, entry.Nonce, entry.EncryptedKey, nil)
	if err != nil {
		return nil, ErrInvalidPassword
	}

	return keyBytes, nil
}

// HasKey checks if a key exists in the keystore
func (ks *Keystore) HasKey(chain ChainType, address string) bool {
	ks.mu.RLock()
	defer ks.mu.RUnlock()
	key := fmt.Sprintf("%s:%s", chain, address)
	_, exists := ks.entries[key]
	return exists
}

// ListKeys returns all stored key addresses
func (ks *Keystore) ListKeys() []WalletInfo {
	ks.mu.RLock()
	defer ks.mu.RUnlock()

	var wallets []WalletInfo
	for _, entry := range ks.entries {
		walletType := WalletTypeEVM
		if entry.Chain == ChainTypeTON {
			walletType = WalletTypeTON
		}
		wallets = append(wallets, WalletInfo{
			Chain:       entry.Chain,
			Type:        walletType,
			Address:     entry.Address,
			IsEncrypted: true,
			CreatedAt:   entry.CreatedAt,
		})
	}
	return wallets
}

// DeleteKey removes a key from the keystore
func (ks *Keystore) DeleteKey(chain ChainType, address string) error {
	ks.mu.Lock()
	key := fmt.Sprintf("%s:%s", chain, address)
	delete(ks.entries, key)
	ks.mu.Unlock()

	if err := ks.save(); err != nil {
		return fmt.Errorf("failed to save keystore: %w", err)
	}

	logger.Info("Key deleted from keystore",
		logger.String("chain", string(chain)),
		logger.String("address", address),
	)

	return nil
}

// save persists the keystore to disk
func (ks *Keystore) save() error {
	ks.mu.RLock()
	defer ks.mu.RUnlock()

	// Convert map to slice for JSON
	var entries []*KeystoreEntry
	for _, entry := range ks.entries {
		entries = append(entries, entry)
	}

	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal keystore: %w", err)
	}

	// Write to temp file first
	tempPath := ks.path + ".tmp"
	if err := os.WriteFile(tempPath, data, 0600); err != nil {
		return fmt.Errorf("failed to write temp keystore: %w", err)
	}

	// Atomic rename
	if err := os.Rename(tempPath, ks.path); err != nil {
		os.Remove(tempPath)
		return fmt.Errorf("failed to rename keystore: %w", err)
	}

	return nil
}

// load reads the keystore from disk
func (ks *Keystore) load() error {
	data, err := os.ReadFile(ks.path)
	if err != nil {
		return fmt.Errorf("failed to read keystore: %w", err)
	}

	var entries []*KeystoreEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return ErrKeystoreCorrupted
	}

	ks.mu.Lock()
	defer ks.mu.Unlock()

	for _, entry := range entries {
		key := fmt.Sprintf("%s:%s", entry.Chain, entry.Address)
		ks.entries[key] = entry
	}

	return nil
}

// ExportKey exports an encrypted key as hex string (for backup)
func (ks *Keystore) ExportKey(chain ChainType, address string) (string, error) {
	ks.mu.RLock()
	key := fmt.Sprintf("%s:%s", chain, address)
	entry, exists := ks.entries[key]
	ks.mu.RUnlock()

	if !exists {
		return "", ErrKeyNotFound
	}

	data, err := json.Marshal(entry)
	if err != nil {
		return "", fmt.Errorf("failed to marshal entry: %w", err)
	}

	return hex.EncodeToString(data), nil
}

// ImportKey imports an encrypted key from hex string
func (ks *Keystore) ImportKey(hexData string) error {
	data, err := hex.DecodeString(hexData)
	if err != nil {
		return fmt.Errorf("invalid hex data: %w", err)
	}

	var entry KeystoreEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return fmt.Errorf("invalid entry format: %w", err)
	}

	ks.mu.Lock()
	key := fmt.Sprintf("%s:%s", entry.Chain, entry.Address)
	ks.entries[key] = &entry
	ks.mu.Unlock()

	if err := ks.save(); err != nil {
		return fmt.Errorf("failed to save keystore: %w", err)
	}

	logger.Info("Key imported to keystore",
		logger.String("chain", string(entry.Chain)),
		logger.String("address", entry.Address),
	)

	return nil
}

// Close closes the keystore
func (ks *Keystore) Close() error {
	return ks.save()
}
