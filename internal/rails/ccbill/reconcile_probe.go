package ccbill

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// SubscriptionProber probes one CCBill subscription via DataLink's per-record
// viewSubscriptionStatus. Read-only by construction; persists newly resolved
// CCBill subaccounts into subscriptions.rail_state["client_subacc"].
type SubscriptionProber struct {
	Client     *ccbillint.DataLinkClient
	DB         *db.DB
	MerchantID uuid.UUID
}

func (p *SubscriptionProber) ProbeSubscription(ctx context.Context, subj reconcile.ProbeSubject) (*reconcile.RemoteSnapshot, error) {
	if p.Client == nil {
		return nil, errors.New("ccbill datalink client not configured")
	}
	if strings.TrimSpace(subj.RailSubscriptionID) == "" {
		return nil, errors.New("rail subscription id is required")
	}
	res, resolvedSubacc, err := p.Client.ViewSubscriptionStatusWithSubaccount(ctx, subj.RailSubscriptionID, subj.Subaccount)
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
		if errors.Is(err, ccbillint.ErrSubscriptionWrongAccount) {
			return nil, fmt.Errorf("%w: %w", reconcile.ErrWrongProviderAccount, err)
		}
		return nil, err
	}
	observedAt := reconcile.ProbeObservedAt(subj)
	if resolvedSubacc != "" && resolvedSubacc != strings.TrimSpace(subj.Subaccount) && p.DB != nil && p.MerchantID != uuid.Nil && subj.LocalID != uuid.Nil {
		_, _ = subscriptionlog.SetCCBillSubacc(ctx, p.DB.Gen(ctx), gen.SetSubscriptionCCBillSubaccParams{
			MerchantID: p.MerchantID,
			ID:         subj.LocalID,
			Subacc:     resolvedSubacc,
			Now:        observedAt,
		})
	}
	snap := &reconcile.RemoteSnapshot{
		Provider:  reconcile.ProviderCCBill,
		FetchedAt: observedAt,
		// The SMS answer names THIS subscription — exhaustive for this subject.
		Coverage:     reconcile.SnapshotCoverage{SubscriptionsExhaustive: true},
		Capabilities: reconcile.Capabilities{Subscriptions: true},
	}
	sub := reconcile.RemoteSubscription{
		RailSubscriptionID: subj.RailSubscriptionID,
		PlanID:             resolvedSubacc,
		RawStatus:          res.RawStatus,
		Raw: reconcile.RawJSON(map[string]any{
			"source":        "ccbill_status_probe",
			"raw_status":    res.RawStatus,
			"client_subacc": resolvedSubacc,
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
		sub.EndReason = string(models.EndReasonUnknown)
		if on, member := statusMemberCancel(res); member {
			sub.EndReason, sub.CanceledAt = string(models.EndReasonUser), on
		}
	}
	snap.Subscriptions = []reconcile.RemoteSubscription{sub}
	return snap, nil
}
