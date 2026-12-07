package intents

import (
	"context"

	"github.com/open-rails/openrails/internal/db/gen"
)

// WithClaimForTest attaches an active claim for in to ctx in external tests
// that invoke intent handlers directly without going through Runner.
func WithClaimForTest(ctx context.Context, in gen.BillingAction) context.Context {
	ctx, _ = withClaim(ctx, in)
	return ctx
}
