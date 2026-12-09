package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

const (
	// StillBillingActiveWindow bounds how recently a canceled non-terminal
	// subscription must have received a confirmed provider rail charge after
	// ended_at to be treated as an actively billing schedule.
	StillBillingActiveWindow = 60 * 24 * time.Hour

	// StillBillingRefundWindow bounds the refundable provider charge window
	// (e.g. NMI's 180-day refund cutoff) used for duplicate charge refunds.
	StillBillingRefundWindow = 180 * 24 * time.Hour

	// stillBillingFallbackCycle is the fallback period length when neither
	// provider next-billing date, invoice period, provider terms, price cadence,
	// nor access duration snapshot states a cycle.
	stillBillingFallbackCycle = 30 * 24 * time.Hour
)

// IsNonTerminalCanceled reports whether sub is locally canceled with a
// non-terminal cancel_type ('unknown', 'expired', 'failed_payment', or NULL)
// that can be refuted by confirmed subsequent provider charges.
func IsNonTerminalCanceled(sub *models.Subscription) bool {
	if sub == nil || sub.Status != models.StatusEnded {
		return false
	}
	if sub.CancelType == nil {
		return true
	}
	switch *sub.CancelType {
	case models.CancelTypeUnknown, models.CancelTypeExpired, models.CancelType("failed_payment"):
		return true
	}
	return false
}

// CanceledEndBoundary returns the instant after which a confirmed provider
// charge refutes a non-terminal cancellation (ended_at, falling back to
// canceled_at).
func CanceledEndBoundary(sub *models.Subscription) *time.Time {
	if sub == nil {
		return nil
	}
	if sub.EndedAt != nil {
		return sub.EndedAt
	}
	return sub.CanceledAt
}

// ReviveStillBillingSubscription restores a non-terminal canceled subscription
// proven to still be billing at its provider back to active, grants its active
// paid period access, restates MRR history, and optionally queues a provider
// read to synchronize exact schedule terms.
func ReviveStillBillingSubscription(
	ctx context.Context,
	database *db.DB,
	lc *subscriptions.SubscriptionLifecycleService,
	subID uuid.UUID,
	chargeAt time.Time,
	invoiceID *uuid.UUID,
	providerNextBilling *time.Time,
	now time.Time,
	queueRead bool,
) (bool, error) {
	if database == nil || lc == nil {
		return false, errors.New("revive still-billing subscription: db and lifecycle are required")
	}
	now = now.UTC()
	revived := false
	err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		repo := subscriptions.NewSubscriptionRepo(txdb)
		cur, err := repo.GetByIDForUpdate(ctx, subID)
		if err != nil {
			return fmt.Errorf("lock subscription %s: %w", subID, err)
		}
		if !IsNonTerminalCanceled(cur) {
			return nil
		}
		periodStart, periodEnd, err := stillBillingPeriod(ctx, q, cur, chargeAt, invoiceID, providerNextBilling)
		if err != nil {
			return err
		}
		effects, err := subscriptions.Transition(cur, lifecycle.Reinstate{PeriodStart: periodStart, PeriodEnd: periodEnd}, now)
		if err != nil {
			return fmt.Errorf("reinstate subscription %s: %w", cur.ID, err)
		}
		if _, err := lc.ApplyEffects(ctx, txdb, cur, effects, now, subscriptions.EffectOptions{}); err != nil {
			return fmt.Errorf("apply reinstate effects %s: %w", cur.ID, err)
		}
		if err := repo.UpdateAt(ctx, cur, now); err != nil {
			return fmt.Errorf("save reinstated subscription %s: %w", cur.ID, err)
		}
		if err := lc.EnsureRenewalGrace(ctx, txdb, cur); err != nil {
			return fmt.Errorf("recompute access for reinstated subscription %s: %w", cur.ID, err)
		}
		if err := mrrhistory.Restate(ctx, q, cur.MerchantID, []uuid.UUID{cur.ID}, now); err != nil {
			return fmt.Errorf("restate mrr for reinstated subscription %s: %w", cur.ID, err)
		}
		if queueRead && strings.TrimSpace(cur.RailSubscriptionID) != "" {
			if err := QueuePSPReads(ctx, txdb, cur.MerchantID, PSPReadRequested, []uuid.UUID{cur.ID}, now); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
				return fmt.Errorf("queue provider read for reinstated subscription %s: %w", cur.ID, err)
			}
		}
		if err := incidents.Applied(ctx, q, cur.MerchantID); err != nil {
			return fmt.Errorf("record revive approval: %w", err)
		}
		revived = true
		return nil
	})
	return revived, err
}

func stillBillingPeriod(
	ctx context.Context,
	q *gen.Queries,
	sub *models.Subscription,
	chargeAt time.Time,
	invoiceID *uuid.UUID,
	providerNextBilling *time.Time,
) (time.Time, time.Time, error) {
	start := chargeAt.UTC()
	if providerNextBilling != nil && providerNextBilling.After(start) {
		return start, providerNextBilling.UTC(), nil
	}
	if invoiceID != nil && *invoiceID != uuid.Nil {
		inv, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: sub.MerchantID, ID: *invoiceID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return time.Time{}, time.Time{}, fmt.Errorf("load invoice %s for revival: %w", *invoiceID, err)
		}
		if err == nil && inv.PeriodEndsAt != nil && inv.PeriodEndsAt.After(start) {
			end := inv.PeriodEndsAt.UTC()
			if inv.PeriodStartsAt != nil && inv.PeriodStartsAt.Before(end) {
				start = inv.PeriodStartsAt.UTC()
			}
			return start, end, nil
		}
	}
	if t := sub.ProviderTerms; t != nil {
		if t.Months > 0 {
			return start, start.AddDate(0, t.Months, 0), nil
		}
		if t.Hours > 0 {
			return start, start.Add(time.Duration(t.Hours) * time.Hour), nil
		}
	}
	if sub.PriceID != uuid.Nil {
		pr, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.PriceID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return time.Time{}, time.Time{}, fmt.Errorf("load price %s for revival: %w", sub.PriceID, err)
		}
		if err == nil {
			if pr.BillingIntervalMonths != nil && *pr.BillingIntervalMonths > 0 {
				return start, start.AddDate(0, int(*pr.BillingIntervalMonths), 0), nil
			}
			if pr.BillingIntervalHours != nil && *pr.BillingIntervalHours > 0 {
				return start, start.Add(time.Duration(*pr.BillingIntervalHours) * time.Hour), nil
			}
		}
	}
	if sub.AccessDurationHoursSnapshot != nil && *sub.AccessDurationHoursSnapshot > 0 {
		return start, start.Add(time.Duration(*sub.AccessDurationHoursSnapshot) * time.Hour), nil
	}
	return start, start.Add(stillBillingFallbackCycle), nil
}

// maybeReviveSoloCanceledOnRead revives a solo still-billing non-terminal
// canceled subscription when a provider read confirms the provider schedule is
// live, a confirmed unrefunded recent rail payment landed after ended_at, and
// the customer holds NO other live subscription on the same product/tier group
// or overlapping entitlement. Subscriptions with a live peer are NEVER
// auto-revived here — they remain for operator-approved duplicate resolution.
func maybeReviveSoloCanceledOnRead(
	ctx context.Context,
	d *db.DB,
	lc *subscriptions.SubscriptionLifecycleService,
	w *PGLocalWriter,
	sub *models.Subscription,
	read *PSPRead,
	now time.Time,
) (*models.Subscription, bool, error) {
	if !IsNonTerminalCanceled(sub) || read == nil || read.Err != nil || read.Unheld || read.Terms == nil {
		return sub, false, nil
	}
	if !remoteLive(read.Terms.Status) || read.Terms.Paused {
		return sub, false, nil
	}
	// A readonly merchant is observed, never mutated locally.
	if (controls.View{DB: d}).Posture(ctx, sub.MerchantID).ReadOnly() {
		return sub, false, nil
	}
	end := CanceledEndBoundary(sub)
	if end == nil {
		return sub, false, nil
	}
	q := d.Gen(ctx)
	latest, err := q.GetLatestStillBillingCharge(ctx, gen.GetLatestStillBillingChargeParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
		AfterAt:        end.UTC(),
		Since:          now.UTC().Add(-StillBillingActiveWindow),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return sub, false, nil
	}
	if err != nil {
		return sub, false, fmt.Errorf("read latest still-billing charge %s: %w", sub.ID, err)
	}
	if sub.ProviderEndedAt != nil && !sub.ProviderEndedAt.Before(latest.OccurredAt) {
		return sub, false, nil
	}
	stopped, err := q.HasProviderCancelSucceededSince(ctx, gen.HasProviderCancelSucceededSinceParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
		Since:          latest.OccurredAt,
	})
	if err != nil {
		return sub, false, fmt.Errorf("check provider cancel %s: %w", sub.ID, err)
	}
	if stopped {
		return sub, false, nil
	}
	prod, err := q.GetProductByID(ctx, gen.GetProductByIDParams{ID: sub.ProductID, MerchantID: sub.MerchantID})
	if err != nil {
		return sub, false, fmt.Errorf("load product %s: %w", sub.ProductID, err)
	}
	entitlements := prod.Entitlements
	if entitlements == nil {
		entitlements = []string{}
	}
	hasPeer, err := q.HasOtherLivePeerSubscription(ctx, gen.HasOtherLivePeerSubscriptionParams{
		MerchantID:   sub.MerchantID,
		CustomerID:   sub.CustomerID,
		ExcludeID:    sub.ID,
		ProductID:    sub.ProductID,
		TierGroup:    prod.TierGroup,
		Entitlements: entitlements,
	})
	if err != nil {
		return sub, false, fmt.Errorf("check live peer subscriptions for %s: %w", sub.ID, err)
	}
	if hasPeer {
		return sub, false, nil
	}
	revived, err := ReviveStillBillingSubscription(ctx, d, lc, sub.ID, latest.OccurredAt, latest.InvoiceID, read.Terms.NextBillingAt, now, false)
	if err != nil || !revived {
		return sub, false, err
	}
	repo := subscriptions.NewSubscriptionRepo(d)
	updated, err := acceptReadTerms(ctx, w, repo, sub, read.Terms)
	if err != nil {
		return sub, true, err
	}
	return updated, true, nil
}
