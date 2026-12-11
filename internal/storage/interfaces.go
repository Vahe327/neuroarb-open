package storage

import (
	"time"

	"neuroarb/internal/api/auth"
)

// SettingsStorageInterface defines the interface for settings storage
type SettingsStorageInterface interface {
	auth.UserStorage
}

// WalletRecord represents a wallet record from database
type WalletRecord struct {
	ID           int64
	Chain        string
	Address      string
	EncryptedKey string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// WithdrawalRecord represents a withdrawal record
type WithdrawalRecord struct {
	ID        int64
	Chain     string
	Token     string
	Amount    string
	ToAddress string
	TxHash    string
	Status    string
	Error     string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// DatabaseClient interface that both sqlite and postgres clients implement
type DatabaseClient interface {
	GetUserStorage() (auth.UserStorage, error)
	GetSettingsStorageInterface() (SettingsStorageInterface, error)
	GetWallet(chain string) (*WalletRecord, error)
	GetWallets() ([]WalletRecord, error)
	SaveWallet(chain, address, encryptedKey string) error
	DeleteWallet(chain string) error
	SaveWithdrawal(chain, token, amount, toAddress string) (int64, error)
	UpdateWithdrawal(id int64, txHash, status, errMsg string) error
	GetWithdrawals(chain string, limit int) ([]WithdrawalRecord, error)
}
