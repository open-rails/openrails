package stripe

import (
	"context"
	"errors"
	"strings"

	"github.com/open-rails/openrails/internal/reconcile"
)

// SubscriptionProber wraps the per-subscription Stripe read
// (GET /v1/subscriptions/{id}?expand[]=latest_invoice) as a snapshot source.
type SubscriptionProber struct {
	Prober *HTTPStripeLivenessProber
}

func (p *SubscriptionProber) ProbeSubscription(ctx context.Context, subj reconcile.ProbeSubject) (*reconcile.RemoteSnapshot, error) {
	if p.Prober == nil {
		return nil, errors.New("stripe prober not configured")
	}
	if strings.TrimSpace(subj.RailSubscriptionID) == "" {
		return nil, errors.New("rail subscription id is required")
	}
	rec, err := p.Prober.ProbeSubscription(ctx, subj.RailSubscriptionID)
	if err != nil {
		return nil, err
	}
	return StripeSnapshotFromLiveness(subj.RailSubscriptionID, rec, reconcile.ProbeObservedAt(subj)), nil
}
