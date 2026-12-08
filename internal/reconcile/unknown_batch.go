package reconcile

import (
	"context"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
)

// UnknownBatchVerifier verifies a set of open unknown_needs_verify actions
// using prefetched provider evidence carried on ctx.
type UnknownBatchVerifier func(ctx context.Context, mid billing.MerchantID, ids []uuid.UUID) error

type unknownBatchVerifierKey struct{}

// WithUnknownBatchVerifier attaches fn to ctx so PSP batch reads can resolve
// observed unknown_needs_verify actions directly from the batch evidence.
func WithUnknownBatchVerifier(ctx context.Context, fn UnknownBatchVerifier) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, unknownBatchVerifierKey{}, fn)
}

// UnknownBatchVerifierFrom returns the batch verifier attached to ctx, or nil.
func UnknownBatchVerifierFrom(ctx context.Context) UnknownBatchVerifier {
	fn, _ := ctx.Value(unknownBatchVerifierKey{}).(UnknownBatchVerifier)
	return fn
}
