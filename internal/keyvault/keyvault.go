// Package keyvault encrypts wallet private keys at rest with AES-256-GCM under a
// key derived from NEUROARB_ENCRYPTION_KEY with Argon2id and a per-value salt.
package keyvault

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"

	"neuroarb/pkg/utils"
)

// PassphraseEnv names the environment variable that holds the encryption secret.
const PassphraseEnv = "NEUROARB_ENCRYPTION_KEY"

const prefix = "enc:v1:"

var (
	// ErrNoPassphrase means keys can be neither stored nor used.
	ErrNoPassphrase = errors.New(PassphraseEnv + " is not set")
	// ErrDecrypt means a wrong passphrase, a damaged value or a value bound to another wallet.
	ErrDecrypt = errors.New("cannot decrypt wallet key")
)

// Configured reports whether the encryption secret is set.
func Configured() bool {
	return os.Getenv(PassphraseEnv) != ""
}

// IsSealed reports whether a stored value is in the encrypted format.
func IsSealed(value string) bool {
	return strings.HasPrefix(value, prefix)
}

// Seal encrypts a private key and binds it to its chain and address.
func Seal(chain, address, privateKey string) (string, error) {
	passphrase := os.Getenv(PassphraseEnv)
	if passphrase == "" {
		return "", ErrNoPassphrase
	}
	salt, err := utils.GenerateSalt()
	if err != nil {
		return "", err
	}
	gcm, err := newGCM(passphrase, salt)
	if err != nil {
		return "", err
	}
	nonce, err := utils.GenerateNonce()
	if err != nil {
		return "", err
	}
	out := append(append([]byte{}, salt...), nonce...)
	out = gcm.Seal(out, nonce, []byte(privateKey), associated(chain, address))
	return prefix + base64.StdEncoding.EncodeToString(out), nil
}

// Open decrypts a value produced by Seal. Plaintext values are rejected.
func Open(chain, address, sealed string) (string, error) {
	passphrase := os.Getenv(PassphraseEnv)
	if passphrase == "" {
		return "", ErrNoPassphrase
	}
	if !IsSealed(sealed) {
		return "", fmt.Errorf("%w: value is not encrypted", ErrDecrypt)
	}
	raw, err := base64.StdEncoding.DecodeString(sealed[len(prefix):])
	if err != nil || len(raw) < utils.SaltLen+utils.NonceLen {
		return "", ErrDecrypt
	}
	salt := raw[:utils.SaltLen]
	nonce := raw[utils.SaltLen : utils.SaltLen+utils.NonceLen]
	gcm, err := newGCM(passphrase, salt)
	if err != nil {
		return "", err
	}
	plain, err := gcm.Open(nil, nonce, raw[utils.SaltLen+utils.NonceLen:], associated(chain, address))
	if err != nil {
		return "", ErrDecrypt
	}
	return string(plain), nil
}

func newGCM(passphrase string, salt []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(utils.DeriveKey(passphrase, salt))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func associated(chain, address string) []byte {
	return []byte(chain + "\x00" + address)
}
