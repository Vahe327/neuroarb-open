package keyvault

import (
	"errors"
	"strings"
	"testing"
)

const testKey = "4f3edf983ac636a65a842ce7c78d9aa706d3b113bce9c46f30d7d21715b23b1d"

func TestSealOpen(t *testing.T) {
	t.Setenv(PassphraseEnv, "test-passphrase")
	a, err := Seal("bsc", "0xA", testKey)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Seal("bsc", "0xA", testKey)
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("salt or nonce reused")
	}
	if !IsSealed(a) || strings.Contains(a, testKey) {
		t.Fatalf("not encrypted: %s", a)
	}
	if got, err := Open("bsc", "0xA", a); err != nil || got != testKey {
		t.Fatalf("Open = %q, %v", got, err)
	}

	tampered := []byte(a)
	tampered[len(tampered)-5] ^= 1
	for name, open := range map[string]func() (string, error){
		"other chain":   func() (string, error) { return Open("base", "0xA", a) },
		"other address": func() (string, error) { return Open("bsc", "0xB", a) },
		"tampered":      func() (string, error) { return Open("bsc", "0xA", string(tampered)) },
		"plaintext":     func() (string, error) { return Open("bsc", "0xA", testKey) },
		"truncated":     func() (string, error) { return Open("bsc", "0xA", prefix+"AAAA") },
	} {
		if _, err := open(); !errors.Is(err, ErrDecrypt) {
			t.Errorf("%s: want ErrDecrypt, got %v", name, err)
		}
	}

	t.Setenv(PassphraseEnv, "wrong")
	if _, err := Open("bsc", "0xA", a); !errors.Is(err, ErrDecrypt) {
		t.Errorf("wrong passphrase: %v", err)
	}
	t.Setenv(PassphraseEnv, "")
	if _, err := Seal("bsc", "0xA", testKey); !errors.Is(err, ErrNoPassphrase) {
		t.Errorf("Seal without passphrase: %v", err)
	}
}
