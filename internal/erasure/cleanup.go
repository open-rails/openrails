package erasure

import (
	"math"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
)

const KindCleanup = "openrails.customer_erasure_cleanup"

// CleanupArgs is the outstanding cleanup of one committed erasure action.
type CleanupArgs struct {
	MerchantID uuid.UUID `json:"merchant_id"`
	CustomerID uuid.UUID `json:"customer_id"`
	ErasureID  uuid.UUID `json:"erasure_id"`
}

func (CleanupArgs) Kind() string { return KindCleanup }

func (CleanupArgs) InsertOpts() river.InsertOpts {
	// Dependency failures snooze. Reserve River attempts for interrupted runs.
	return river.InsertOpts{Queue: "billing", MaxAttempts: math.MaxInt16}
}
