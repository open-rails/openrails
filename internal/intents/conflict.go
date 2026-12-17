package intents

import (
	"context"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// ConflictResolution reports how an active/unresolved action conflict was
// resolved during admission.
type ConflictResolution int

const (
	// ConflictReplay means the caller should replay the existing active action.
	ConflictReplay ConflictResolution = iota
	// ConflictSuperseded means a parked unsubmitted system action was
	// superseded so the caller may admit its new action.
	ConflictSuperseded
	// ConflictSkipped means a parked unsubmitted system action was superseded
	// because the obligation should be skipped; err carries the domain reason.
	ConflictSkipped
)

// ConflictPolicy parameterizes how ResolveConflict handles an existing
// unresolved action on the same subject.
type ConflictPolicy struct {
	CustomerInitiated bool
	SupersedeReason   string
	InProgressError   error
	// UnknownError, if non-nil, is returned instead of InProgressError when the
	// blocking action is in unknown_needs_verify.
	UnknownError error
	// SkipCheck, when non-nil on system-initiated admission, checks whether the
	// existing unsubmitted system action should be superseded and skipped.
	// Returning a non-empty reason requests supersession; skipErr is returned
	// with ConflictSkipped when supersession succeeds.
	SkipCheck func(ctx context.Context) (reason string, skipErr error, err error)
	// OnReplay, when non-nil on system-initiated admission, validates that the
	// existing action can be replayed for the current request.
	OnReplay func(active gen.BillingAction) error
}

// ResolveConflict unifies the active-action supersession and replay state
// machine shared by subscription_collection, manual_rebill, and
// invoice_collection admission.
func ResolveConflict(
	ctx context.Context,
	q *gen.Queries,
	merchantID uuid.UUID,
	active gen.BillingAction,
	policy ConflictPolicy,
) (ConflictResolution, error) {
	if policy.CustomerInitiated {
		if active.Origin == string(OriginSystem) {
			n, err := q.SupersedeUnsubmittedSystemAction(ctx, gen.SupersedeUnsubmittedSystemActionParams{
				MerchantID: merchantID,
				ID:         active.ID,
				Reason:     policy.SupersedeReason,
			})
			if err != nil {
				return ConflictReplay, err
			}
			if n == 1 {
				return ConflictSuperseded, nil
			}
		}
		if policy.UnknownError != nil && active.Status == StatusUnknownNeedsVerify {
			return ConflictReplay, policy.UnknownError
		}
		return ConflictReplay, policy.InProgressError
	}

	if policy.SkipCheck != nil {
		reason, skipErr, err := policy.SkipCheck(ctx)
		if err != nil {
			return ConflictReplay, err
		}
		if reason != "" {
			n, serr := q.SupersedeUnsubmittedSystemAction(ctx, gen.SupersedeUnsubmittedSystemActionParams{
				MerchantID: merchantID,
				ID:         active.ID,
				Reason:     reason,
			})
			if serr != nil {
				return ConflictReplay, serr
			}
			if n == 1 {
				return ConflictSkipped, skipErr
			}
		}
	}

	if policy.OnReplay != nil {
		if err := policy.OnReplay(active); err != nil {
			return ConflictReplay, err
		}
	}
	return ConflictReplay, nil
}
