package utils

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestEncryptDecryptAESGCM(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	plaintext := []byte("secret arbitrage data")

	ciphertext, err := EncryptAESGCM(key, plaintext)
	if err != nil {
		t.Fatal(err)
	}

	if bytes.Equal(ciphertext, plaintext) {
		t.Error("ciphertext should not equal plaintext")
	}

	decrypted, err := DecryptAESGCM(key, ciphertext)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(decrypted, plaintext) {
		t.Errorf("decrypted = %q, want %q", decrypted, plaintext)
	}
}

func TestEncryptAESGCM_InvalidKey(t *testing.T) {
	_, err := EncryptAESGCM([]byte("short"), []byte("data"))
	if err != ErrInvalidKey {
		t.Errorf("expected ErrInvalidKey, got %v", err)
	}
}

func TestDecryptAESGCM_InvalidKey(t *testing.T) {
	_, err := DecryptAESGCM([]byte("short"), []byte("data"))
	if err != ErrInvalidKey {
		t.Errorf("expected ErrInvalidKey, got %v", err)
	}
}

func TestDecryptAESGCM_ShortCiphertext(t *testing.T) {
	key := make([]byte, 32)
	_, err := DecryptAESGCM(key, []byte("short"))
	if err != ErrInvalidCiphertext {
		t.Errorf("expected ErrInvalidCiphertext, got %v", err)
	}
}

func TestDecryptAESGCM_WrongKey(t *testing.T) {
	key1 := make([]byte, 32)
	key2 := make([]byte, 32)
	key2[0] = 0xFF

	ciphertext, err := EncryptAESGCM(key1, []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}

	_, err = DecryptAESGCM(key2, ciphertext)
	if err != ErrDecryptionFailed {
		t.Errorf("expected ErrDecryptionFailed, got %v", err)
	}
}

func TestEncryptDecryptWithPassword(t *testing.T) {
	password := "strong-password-123!"
	plaintext := []byte("private key material")

	encrypted, err := EncryptWithPassword(password, plaintext)
	if err != nil {
		t.Fatal(err)
	}

	if encrypted.Version != 1 {
		t.Errorf("version = %d, want 1", encrypted.Version)
	}
	if len(encrypted.Salt) != SaltLen {
		t.Errorf("salt length = %d, want %d", len(encrypted.Salt), SaltLen)
	}

	decrypted, err := DecryptWithPassword(password, encrypted)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(decrypted, plaintext) {
		t.Errorf("decrypted = %q, want %q", decrypted, plaintext)
	}
}

func TestDecryptWithPassword_WrongPassword(t *testing.T) {
	encrypted, err := EncryptWithPassword("correct", []byte("data"))
	if err != nil {
		t.Fatal(err)
	}

	_, err = DecryptWithPassword("wrong", encrypted)
	if err == nil {
		t.Error("expected error with wrong password")
	}
}

func TestEncryptDecryptPrivateKey(t *testing.T) {
	tmpDir := t.TempDir()
	keyFile := filepath.Join(tmpDir, "test.key")

	privKey := []byte("0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef")
	password := "test-password"

	err := EncryptPrivateKey(privKey, password, keyFile)
	if err != nil {
		t.Fatal(err)
	}

	// File should exist with restricted permissions
	info, err := os.Stat(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("file permissions = %o, want 0600", info.Mode().Perm())
	}

	decrypted, err := DecryptPrivateKey(keyFile, password)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(decrypted, privKey) {
		t.Error("decrypted key does not match original")
	}
}

func TestDecryptPrivateKey_FileNotFound(t *testing.T) {
	_, err := DecryptPrivateKey("/nonexistent/path", "pass")
	if err == nil {
		t.Error("expected error for missing file")
	}
}

func TestGenerateSalt(t *testing.T) {
	salt, err := GenerateSalt()
	if err != nil {
		t.Fatal(err)
	}
	if len(salt) != SaltLen {
		t.Errorf("salt length = %d, want %d", len(salt), SaltLen)
	}

	// Two salts should be different
	salt2, _ := GenerateSalt()
	if bytes.Equal(salt, salt2) {
		t.Error("two generated salts should differ")
	}
}

func TestGenerateNonce(t *testing.T) {
	nonce, err := GenerateNonce()
	if err != nil {
		t.Fatal(err)
	}
	if len(nonce) != NonceLen {
		t.Errorf("nonce length = %d, want %d", len(nonce), NonceLen)
	}
}

func TestSecureRandomBytes(t *testing.T) {
	bytes1, err := SecureRandomBytes(32)
	if err != nil {
		t.Fatal(err)
	}
	if len(bytes1) != 32 {
		t.Errorf("length = %d, want 32", len(bytes1))
	}

	bytes2, _ := SecureRandomBytes(32)
	if bytes.Equal(bytes1, bytes2) {
		t.Error("two random byte slices should differ")
	}
}

func TestSecureRandomHex(t *testing.T) {
	hex, err := SecureRandomHex(16)
	if err != nil {
		t.Fatal(err)
	}
	if len(hex) != 32 { // 16 bytes = 32 hex chars
		t.Errorf("hex length = %d, want 32", len(hex))
	}
}

func TestHashSHA256(t *testing.T) {
	hash := HashSHA256([]byte("test"))
	if len(hash) != 32 {
		t.Errorf("hash length = %d, want 32", len(hash))
	}

	// Same input should produce same hash
	hash2 := HashSHA256([]byte("test"))
	if !bytes.Equal(hash, hash2) {
		t.Error("same input should produce same hash")
	}

	// Different input should produce different hash
	hash3 := HashSHA256([]byte("test2"))
	if bytes.Equal(hash, hash3) {
		t.Error("different input should produce different hash")
	}
}

func TestHashSHA256Hex(t *testing.T) {
	hex := HashSHA256Hex([]byte("test"))
	if len(hex) != 64 { // 32 bytes = 64 hex chars
		t.Errorf("hex length = %d, want 64", len(hex))
	}
}

func TestEncodeDecodeBase64(t *testing.T) {
	data := []byte("hello world")
	encoded := EncodeBase64(data)
	decoded, err := DecodeBase64(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decoded, data) {
		t.Error("base64 round trip failed")
	}
}

func TestEncodeDecodeHex(t *testing.T) {
	data := []byte{0xde, 0xad, 0xbe, 0xef}
	encoded := EncodeHex(data)
	if encoded != "deadbeef" {
		t.Errorf("hex = %s, want deadbeef", encoded)
	}

	decoded, err := DecodeHex(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decoded, data) {
		t.Error("hex round trip failed")
	}
}

func TestSecureCompare(t *testing.T) {
	a := []byte("password123")
	b := []byte("password123")
	c := []byte("password124")
	d := []byte("short")

	if !SecureCompare(a, b) {
		t.Error("identical slices should compare equal")
	}
	if SecureCompare(a, c) {
		t.Error("different slices should not compare equal")
	}
	if SecureCompare(a, d) {
		t.Error("different length slices should not compare equal")
	}
}

func TestZeroBytes(t *testing.T) {
	data := []byte{1, 2, 3, 4, 5}
	ZeroBytes(data)
	for i, b := range data {
		if b != 0 {
			t.Errorf("byte[%d] = %d, want 0", i, b)
		}
	}
}

func TestValidateEncryptionKey(t *testing.T) {
	validKey := make([]byte, 32)
	if err := ValidateEncryptionKey(validKey); err != nil {
		t.Errorf("valid key should pass: %v", err)
	}

	invalidKey := make([]byte, 16)
	if err := ValidateEncryptionKey(invalidKey); err != ErrInvalidKey {
		t.Errorf("expected ErrInvalidKey, got %v", err)
	}
}

func TestGenerateAPIToken(t *testing.T) {
	token, err := GenerateAPIToken()
	if err != nil {
		t.Fatal(err)
	}
	if len(token) != 64 { // 32 bytes = 64 hex chars
		t.Errorf("token length = %d, want 64", len(token))
	}
}

func TestDeriveKey(t *testing.T) {
	key := DeriveKey("password", []byte("saltsaltsaltsalt"))
	if len(key) != Argon2KeyLen {
		t.Errorf("key length = %d, want %d", len(key), Argon2KeyLen)
	}

	// Same inputs should produce same key
	key2 := DeriveKey("password", []byte("saltsaltsaltsalt"))
	if !bytes.Equal(key, key2) {
		t.Error("same inputs should produce same key")
	}

	// Different password should produce different key
	key3 := DeriveKey("different", []byte("saltsaltsaltsalt"))
	if bytes.Equal(key, key3) {
		t.Error("different password should produce different key")
	}
}

func BenchmarkDeriveKey(b *testing.B) {
	salt := []byte("saltsaltsaltsalt")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		DeriveKey("benchmark-password", salt)
	}
}

func BenchmarkEncryptAESGCM(b *testing.B) {
	key := make([]byte, 32)
	plaintext := make([]byte, 1024)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		EncryptAESGCM(key, plaintext)
	}
}
