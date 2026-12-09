package reconcile

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/rails"
)

// An incident action re-reads at the PSP what it acts on before it sends
// anything: the charge it refunds, the schedule it stops.

// ErrUnreadable is a PSP whose rail OpenRails cannot re-read the record on.
var ErrUnreadable = errors.New("this PSP's records cannot be read back one at a time")

// ErrNoStatus is a schedule read back with no status it states.
var ErrNoStatus = errors.New("the provider states no status for the schedule")

// ChargeStanding is what a PSP says now of one of its charges.
type ChargeStanding struct {
	// Settled: it holds the charge, approved.
	Settled bool
	// Reversed: refunded, voided or charged back there, wholly or in part.
	Reversed bool
}

// ReadCharge reads charge transactionID, made at paidAt, at psp now.
func (b MerchantFetcherBuilder) ReadCharge(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, transactionID string, paidAt time.Time) (ChargeStanding, error) {
	armed, provider, arming := b.ArmPSP(ctx, mid, psp)
	if arming != PSPArmed {
		return ChargeStanding{}, fmt.Errorf("read charge %s: its PSP is not armed", transactionID)
	}
	cr, ok := rails.As[ChargeReader](b.Rails, models.Rail(provider))
	if !ok {
		return ChargeStanding{}, ErrUnreadable
	}
	return cr.ReadCharge(ctx, armed, transactionID, paidAt)
}

// ProbeSchedule re-reads one provider schedule at psp now and returns its live
// RemoteSubscription snapshot (nil when absent/deleted at the provider) plus
// the resolved Provider rail. Returns ErrUnreadable if the rail has no prober
// or ErrNoStatus if the provider states no status.
func (b MerchantFetcherBuilder) ProbeSchedule(ctx context.Context, mid billing.MerchantID, pspID, localSubID uuid.UUID, railSubID string) (*RemoteSubscription, Provider, error) {
	return b.probeSchedule(ctx, mid, pspID, localSubID, railSubID, "")
}

func (b MerchantFetcherBuilder) probeSchedule(ctx context.Context, mid billing.MerchantID, pspID, localSubID uuid.UUID, railSubID, subacc string) (*RemoteSubscription, Provider, error) {
	armed, provider, arming := b.ArmPSP(ctx, mid, pspID)
	if arming != PSPArmed {
		return nil, provider, fmt.Errorf("read schedule %s: its PSP is not armed", railSubID)
	}
	prober := armed.Probers[provider]
	if prober == nil {
		return nil, provider, ErrUnreadable
	}
	snap, err := prober.ProbeSubscription(ctx, ProbeSubject{LocalID: localSubID, RailSubscriptionID: railSubID, Subaccount: subacc})
	if err != nil {
		return nil, provider, err
	}
	for i := range snap.Subscriptions {
		r := &snap.Subscriptions[i]
		if r.RailSubscriptionID != railSubID {
			continue
		}
		if r.Status == SubscriptionStatusUnknown {
			return nil, provider, ErrNoStatus
		}
		cp := *r
		return &cp, provider, nil
	}
	return nil, provider, nil
}

// ScheduleLive reports whether sub's provider still bills its schedule: the
// subscription it reads back is active or past due. Stripe answers a canceled
// one and CCBill one that no longer rebills by status, NMI by deleting it;
// one with no status it states is ErrNoStatus.
func (b MerchantFetcherBuilder) ScheduleLive(ctx context.Context, mid billing.MerchantID, sub *models.Subscription) (bool, error) {
	r, _, err := b.probeSchedule(ctx, mid, sub.PspID, sub.ID, sub.RailSubscriptionID, sub.CCBillSubacc())
	if err != nil || r == nil {
		return false, err
	}
	return remoteLive(r.Status), nil
}
