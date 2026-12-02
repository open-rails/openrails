package payment

import (
	"errors"
)

var (
	ErrCollectionAttemptValidation       = errors.New("collection attempt validation failed")
	ErrCollectionAttemptNotFound         = errors.New("collection attempt not found")
	ErrCollectionAttemptForbidden        = errors.New("collection attempt access denied")
	ErrCollectionAttemptExpired          = errors.New("collection attempt expired")
	ErrCollectionAttemptPending          = errors.New("collection attempt request already pending")
	ErrCollectionAttemptConflict         = errors.New("collection attempt conflict")
	ErrCollectionAttemptNotSolana        = errors.New("collection attempt is not a solana session")
	ErrCollectionAttemptAlreadyCompleted = errors.New("collection attempt already completed")
)
