package auth

import (
	"context"
	"errors"
)

// ErrRegistrationClosed means an owner exists and registration is not enabled.
var ErrRegistrationClosed = errors.New("registration is closed")

// OwnerStorage persists the single owner account.
type OwnerStorage interface {
	// CreateFirstUser atomically inserts user as owner if no user exists.
	CreateFirstUser(ctx context.Context, user *User) (bool, error)
	IsOwner(ctx context.Context, userID string) (bool, error)
}

// RegisterUser creates the owner on an empty database. Later accounts are
// created only when allowMore is true, and are never owners.
func (s *UserService) RegisterUser(ctx context.Context, email, password string, allowMore bool) (*User, error) {
	owners, ok := s.storage.(OwnerStorage)
	if !ok {
		return nil, ErrRegistrationClosed
	}
	user, err := newUser(email, password)
	if err != nil {
		return nil, err
	}
	created, err := owners.CreateFirstUser(ctx, user)
	if err != nil {
		return nil, err
	}
	if created {
		return user, nil
	}
	if !allowMore {
		return nil, ErrRegistrationClosed
	}
	return s.CreateUser(ctx, email, password)
}

// IsOwner reports whether the account is the owner.
func (s *UserService) IsOwner(ctx context.Context, userID string) (bool, error) {
	owners, ok := s.storage.(OwnerStorage)
	if !ok {
		return false, nil
	}
	return owners.IsOwner(ctx, userID)
}
