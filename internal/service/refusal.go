package service

import (
	"errors"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// RefusalOf is the answer to a typed refusal, nil for any other error. A
// write posture refusal is retryable, never an internal failure.
func RefusalOf(err error) *api.APIError {
	if errors.Is(err, destructive.ErrHeld) {
		out := api.Coded(billing.CodeRateLimitExceeded, destructive.ErrHeld.Error()).WithMetadata(map[string]any{"retry_after_seconds": int64(destructive.HeldRetryAfter / time.Second)})
		out.RetryAfter = destructive.HeldRetryAfter
		return out
	}
	if errors.Is(err, destructive.ErrConflict) {
		return api.Coded(billing.CodeIdempotencyKeyReused, "the operation identity already names another destructive action")
	}

	// A refusal a billing type answered, as its Validate does.
	var status *billing.StatusError
	if errors.As(err, &status) && status.Status < 500 {
		out := api.NewAPIError(status.Status, status.Type, status.Code, status.Message)
		if status.Param != nil {
			out.WithParam(*status.Param)
		}
		return out
	}

	// A coded refusal a service already answered in the wire's terms, a
	// provider's 502 among them.
	var coded *api.APIError
	if errors.As(err, &coded) {
		return coded
	}
	var refusal *apperr.Error
	if !errors.As(err, &refusal) {
		return nil
	}
	out := api.NewAPIError(refusal.Status, api.TypeForCode(refusal.Status, refusal.Code), refusal.Code, err.Error())
	if refusal.Status >= 500 {
		out.Message = refusal.Error()
		out.WithCause(err)
	}
	if refusal.Param != "" {
		out.WithParam(refusal.Param)
	}
	if len(refusal.Metadata) > 0 {
		out.Metadata = refusal.Metadata
	}
	return out
}
