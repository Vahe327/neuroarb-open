package postgres

import (
	"errors"
	"fmt"

	"neuroarb/internal/keyvault"
)

// ErrPlaintextKey is returned when a caller tries to store an unencrypted key.
var ErrPlaintextKey = errors.New("refusing to store an unencrypted private key")

// EncryptPlaintextWalletKeys encrypts every stored key that is still plaintext
// and returns how many rows it changed. All rows are converted in one
// transaction, and each value is decrypted again before the commit.
func (c *Client) EncryptPlaintextWalletKeys() (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	tx, err := c.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin wallet key migration: %w", err)
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT id, chain, address, encrypted_key FROM wallets FOR UPDATE`)
	if err != nil {
		return 0, fmt.Errorf("read wallet keys: %w", err)
	}
	var pending []WalletRecord
	for rows.Next() {
		var w WalletRecord
		if err := rows.Scan(&w.ID, &w.Chain, &w.Address, &w.EncryptedKey); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan wallet key: %w", err)
		}
		if w.EncryptedKey != "" && !keyvault.IsSealed(w.EncryptedKey) {
			pending = append(pending, w)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, fmt.Errorf("read wallet keys: %w", err)
	}

	for _, w := range pending {
		sealed, err := keyvault.Seal(w.Chain, w.Address, w.EncryptedKey)
		if err != nil {
			return 0, fmt.Errorf("encrypt %s wallet key: %w", w.Chain, err)
		}
		if opened, err := keyvault.Open(w.Chain, w.Address, sealed); err != nil || opened != w.EncryptedKey {
			return 0, fmt.Errorf("verify %s wallet key: round trip failed", w.Chain)
		}
		if _, err := tx.Exec(`UPDATE wallets SET encrypted_key = $1, updated_at = CURRENT_TIMESTAMP WHERE id = $2`, sealed, w.ID); err != nil {
			return 0, fmt.Errorf("store encrypted %s wallet key: %w", w.Chain, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit wallet key migration: %w", err)
	}
	return len(pending), nil
}
