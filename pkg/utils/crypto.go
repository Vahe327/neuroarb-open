package utils

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"os"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/pbkdf2"
)

const (
	// Argon2 parameters
	Argon2Time    = 1
	Argon2Memory  = 64 * 1024
	Argon2Threads = 4
	Argon2KeyLen  = 32
	SaltLen       = 16
	NonceLen      = 12
)

var (
	ErrInvalidKey        = errors.New("invalid encryption key")
	ErrInvalidCiphertext = errors.New("invalid ciphertext")
	ErrDecryptionFailed  = errors.New("decryption failed")
)

// DeriveKey derives a 32-byte key from a password using Argon2id
func DeriveKey(password string, salt []byte) []byte {
	return argon2.IDKey(
		[]byte(password),
		salt,
		Argon2Time,
		Argon2Memory,
		Argon2Threads,
		Argon2KeyLen,
	)
}

// DeriveKeyPBKDF2 derives a 32-byte key from a password using PBKDF2-SHA256
func DeriveKeyPBKDF2(password string, salt []byte, iterations int) []byte {
	return pbkdf2.Key([]byte(password), salt, iterations, 32, sha256.New)
}

// GenerateSalt generates a random salt
func GenerateSalt() ([]byte, error) {
	salt := make([]byte, SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	return salt, nil
}

// GenerateNonce generates a random nonce for AES-GCM
func GenerateNonce() ([]byte, error) {
	nonce := make([]byte, NonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return nonce, nil
}

// EncryptAESGCM encrypts plaintext using AES-256-GCM
func EncryptAESGCM(key, plaintext []byte) ([]byte, error) {
	if len(key) != 32 {
		return nil, ErrInvalidKey
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	nonce, err := GenerateNonce()
	if err != nil {
		return nil, err
	}

	// Prepend nonce to ciphertext
	ciphertext := gcm.Seal(nonce, nonce, plaintext, nil)

	return ciphertext, nil
}

// DecryptAESGCM decrypts ciphertext using AES-256-GCM
func DecryptAESGCM(key, ciphertext []byte) ([]byte, error) {
	if len(key) != 32 {
		return nil, ErrInvalidKey
	}

	if len(ciphertext) < NonceLen {
		return nil, ErrInvalidCiphertext
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	nonce := ciphertext[:NonceLen]
	ciphertext = ciphertext[NonceLen:]

	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, ErrDecryptionFailed
	}

	return plaintext, nil
}

// EncryptedData holds encrypted data with metadata
type EncryptedData struct {
	Salt       []byte `json:"salt"`
	Ciphertext []byte `json:"ciphertext"`
	Version    int    `json:"version"`
}

// EncryptWithPassword encrypts data using a password
func EncryptWithPassword(password string, plaintext []byte) (*EncryptedData, error) {
	salt, err := GenerateSalt()
	if err != nil {
		return nil, err
	}

	key := DeriveKey(password, salt)

	ciphertext, err := EncryptAESGCM(key, plaintext)
	if err != nil {
		return nil, err
	}

	return &EncryptedData{
		Salt:       salt,
		Ciphertext: ciphertext,
		Version:    1,
	}, nil
}

// DecryptWithPassword decrypts data using a password
func DecryptWithPassword(password string, data *EncryptedData) ([]byte, error) {
	key := DeriveKey(password, data.Salt)

	return DecryptAESGCM(key, data.Ciphertext)
}

// EncryptPrivateKey encrypts a private key and saves to file
func EncryptPrivateKey(privateKey []byte, password, filepath string) error {
	encrypted, err := EncryptWithPassword(password, privateKey)
	if err != nil {
		return err
	}

	// Format: version(1) + salt(16) + ciphertext
	data := make([]byte, 0, 1+len(encrypted.Salt)+len(encrypted.Ciphertext))
	data = append(data, byte(encrypted.Version))
	data = append(data, encrypted.Salt...)
	data = append(data, encrypted.Ciphertext...)

	return os.WriteFile(filepath, data, 0600)
}

// DecryptPrivateKey loads and decrypts a private key from file
func DecryptPrivateKey(filepath, password string) ([]byte, error) {
	data, err := os.ReadFile(filepath)
	if err != nil {
		return nil, err
	}

	if len(data) < 1+SaltLen+NonceLen {
		return nil, ErrInvalidCiphertext
	}

	encrypted := &EncryptedData{
		Version:    int(data[0]),
		Salt:       data[1 : 1+SaltLen],
		Ciphertext: data[1+SaltLen:],
	}

	return DecryptWithPassword(password, encrypted)
}

// SecureRandomBytes generates cryptographically secure random bytes
func SecureRandomBytes(n int) ([]byte, error) {
	bytes := make([]byte, n)
	if _, err := io.ReadFull(rand.Reader, bytes); err != nil {
		return nil, err
	}
	return bytes, nil
}

// SecureRandomHex generates a hex-encoded random string
func SecureRandomHex(n int) (string, error) {
	bytes, err := SecureRandomBytes(n)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

// HashSHA256 computes SHA-256 hash
func HashSHA256(data []byte) []byte {
	h := sha256.Sum256(data)
	return h[:]
}

// HashSHA256Hex computes SHA-256 hash and returns hex string
func HashSHA256Hex(data []byte) string {
	return hex.EncodeToString(HashSHA256(data))
}

// EncodeBase64 encodes bytes to base64 string
func EncodeBase64(data []byte) string {
	return base64.StdEncoding.EncodeToString(data)
}

// DecodeBase64 decodes base64 string to bytes
func DecodeBase64(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(s)
}

// EncodeHex encodes bytes to hex string
func EncodeHex(data []byte) string {
	return hex.EncodeToString(data)
}

// DecodeHex decodes hex string to bytes
func DecodeHex(s string) ([]byte, error) {
	return hex.DecodeString(s)
}

// SecureCompare performs constant-time comparison of two byte slices
func SecureCompare(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}

	var result byte
	for i := 0; i < len(a); i++ {
		result |= a[i] ^ b[i]
	}

	return result == 0
}

// ZeroBytes securely zeros a byte slice
func ZeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// GenerateAPIToken generates a secure API token
func GenerateAPIToken() (string, error) {
	return SecureRandomHex(32)
}

// ValidateEncryptionKey validates that a key is suitable for AES-256
func ValidateEncryptionKey(key []byte) error {
	if len(key) != 32 {
		return ErrInvalidKey
	}
	return nil
}

// Decrypt decrypts hex-encoded data using AES-GCM with password-derived key
// encryptedHex and nonceHex should be hex-encoded
func Decrypt(encryptedHex, nonceHex, password string) ([]byte, error) {
	encrypted, err := hex.DecodeString(encryptedHex)
	if err != nil {
		return nil, err
	}

	nonce, err := hex.DecodeString(nonceHex)
	if err != nil {
		return nil, err
	}

	// Derive key from password using SHA-256 (for compatibility)
	key := HashSHA256([]byte(password))

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	return gcm.Open(nil, nonce, encrypted, nil)
}
