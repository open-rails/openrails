package ccbill

import (
	"context"
	"errors"
	"strings"

	"github.com/open-rails/openrails/internal/db/models"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/reconcile"
)

// SubscriptionProber probes one CCBill subscription via DataLink's per-record
// viewSubscriptionStatus. Read-only by construction.
type SubscriptionProber struct {
	Client *ccbillint.DataLinkClient
}

func (p *SubscriptionProber) ProbeSubscription(ctx context.Context, subj reconcile.ProbeSubject) (*reconcile.RemoteSnapshot, error) {
	if p.Client == nil {
		return nil, errors.New("ccbill datalink client not configured")
	}
	if strings.TrimSpace(subj.RailSubscriptionID) == "" {
		return nil, errors.New("rail subscription id is required")
	}
	res, err := p.Client.ViewSubscriptionStatus(ctx, subj.RailSubscriptionID)
	if err != nil {
		if errors.Is(err, ccbillint.ErrSubscriptionNotFound) {
			// results="-3" is CCBill's definitive "no record found" for this
			// subscription id: exhaustive for this subject. Wrong-account
			// answers (-4, ErrSubscriptionWrongAccount) stay errors so they
			// never end a subscription held on another account or subaccount.
			return &reconcile.RemoteSnapshot{
				Provider:     reconcile.ProviderCCBill,
				FetchedAt:    reconcile.ProbeObservedAt(subj),
				Coverage:     reconcile.SnapshotCoverage{SubscriptionsExhaustive: true},
				Capabilities: reconcile.Capabilities{Subscriptions: true},
			}, nil
		}
		return nil, err
	}
	snap := &reconcile.RemoteSnapshot{
		Provider:  reconcile.ProviderCCBill,
		FetchedAt: reconcile.ProbeObservedAt(subj),
		// The SMS answer names THIS subscription — exhaustive for this subject.
		Coverage:     reconcile.SnapshotCoverage{SubscriptionsExhaustive: true},
		Capabilities: reconcile.Capabilities{Subscriptions: true},
	}
	sub := reconcile.RemoteSubscription{
		RailSubscriptionID: subj.RailSubscriptionID,
		RawStatus:          res.RawStatus,
		Raw: reconcile.RawJSON(map[string]any{
			"source":     "ccbill_status_probe",
			"raw_status": res.RawStatus,
		}),
	}
	sub.Status = reconcile.SubscriptionStatusUnknown
	if rebilling, verr := res.Rebilling(); verr == nil {
		switch {
		case rebilling:
			sub.Status = reconcile.SubscriptionStatusActive
		case res.RawStatus == statusNotRebilling:
			// Not rebilling, paid time kept (stoppedRebillingOnly).
			sub.Status = reconcile.SubscriptionStatusCanceled
		default:
			sub.Status = reconcile.SubscriptionStatusExpired
		}
	}
	if exp, ok := res.ExpiresAt(); ok {
		e := exp
		sub.NextBillingAt = &e
	}
	if sub.Status == reconcile.SubscriptionStatusCanceled || sub.Status == reconcile.SubscriptionStatusExpired {
		sub.CancelKind = string(models.CancelTypeUnknown)
		if on, member := statusMemberCancel(res); member {
			sub.CancelKind, sub.CanceledAt = string(models.CancelTypeUser), on
		}
	}
	snap.Subscriptions = []reconcile.RemoteSubscription{sub}
	return snap, nil
}
