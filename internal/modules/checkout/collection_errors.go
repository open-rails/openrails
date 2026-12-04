package checkout

import (
	"errors"
)

var (
	ErrCollectionValidation       = errors.New("collection validation failed")
	ErrCollectionNotFound         = errors.New("collection not found")
	ErrCollectionForbidden        = errors.New("collection access denied")
	ErrCollectionExpired          = errors.New("collection expired")
	ErrCollectionPending          = errors.New("collection request already pending")
	ErrCollectionConflict         = errors.New("collection conflict")
	ErrCollectionNotSolana        = errors.New("collection is not a solana session")
	ErrCollectionAlreadyCompleted = errors.New("collection already completed")
)
