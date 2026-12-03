package subscriptions

import (
	"context"
	"fmt"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// DunningPolicy is the merchant's current dunning schedule, read on the
// caller's merchant-scoped handle. No case keeps a policy of its own: an open
// case follows a policy edit from its next scheduled step.
func DunningPolicy(ctx context.Context, d *db.DB) (collection.Policy, error) {
	cfg, _, err := merchantconfig.NewStore(d).Get(ctx)
	if err != nil {
		return collection.Policy{}, fmt.Errorf("load dunning policy: %w", err)
	}
	return collection.PolicyOf(cfg.DunningPolicy)
}

// ResumedAttemptsPerDay is the merchant's daily budget of resumed dunning
// attempts, read on the caller's merchant-scoped handle.
func ResumedAttemptsPerDay(ctx context.Context, d *db.DB) (int, error) {
	cfg, _, err := merchantconfig.NewStore(d).Get(ctx)
	if err != nil {
		return 0, fmt.Errorf("load resumed attempts budget: %w", err)
	}
	if cfg.ResumedAttemptsPerDay == nil {
		return collection.DefaultResumedAttemptsPerDay, nil
	}
	return *cfg.ResumedAttemptsPerDay, nil
}
