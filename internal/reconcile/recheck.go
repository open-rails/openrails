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

// ScheduleLive reports whether sub's provider still bills its schedule.
func (b MerchantFetcherBuilder) ScheduleLive(ctx context.Context, mid billing.MerchantID, sub *models.Subscription) (bool, error) {
	armed, provider, arming := b.ArmPSP(ctx, mid, sub.PspID)
	if arming != PSPArmed {
		return false, fmt.Errorf("read schedule %s: its PSP is not armed", sub.RailSubscriptionID)
	}
	prober := armed.Probers[provider]
	if prober == nil {
		return false, ErrUnreadable
	}
	snap, err := prober.ProbeSubscription(ctx, ProbeSubject{LocalID: sub.ID, RailSubscriptionID: sub.RailSubscriptionID})
	if err != nil {
		return false, err
	}
	for _, r := range snap.Subscriptions {
		if r.RailSubscriptionID == sub.RailSubscriptionID {
			return true, nil
		}
	}
	return false, nil
}
