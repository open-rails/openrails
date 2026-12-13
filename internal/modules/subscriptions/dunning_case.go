package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// A subscription's dunning case lives on the renewal invoice of its current
// due (collection.Case): the engine's own renewal, or the provider_cycle bill
// of an NMI schedule's cycle. The subscription keeps only its status.

// LockCase is sub's dunning case, locked after sub's own lock; false when
// its due has no open renewal invoice.
func LockCase(ctx context.Context, d *db.DB, sub *models.Subscription) (collection.Case, bool, error) {
	if sub == nil || sub.CurrentPeriodEndsAt == nil {
		return collection.Case{}, false, nil
	}
	inv, err := d.Gen(ctx).LockSubscriptionCase(ctx, gen.LockSubscriptionCaseParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, DueAt: sub.CurrentPeriodEndsAt.UTC()})
	if errors.Is(err, pgx.ErrNoRows) {
		return collection.Case{}, false, nil
	}
	if err != nil {
		return collection.Case{}, false, fmt.Errorf("lock the dunning case of %s: %w", sub.ID, err)
	}
	c, ok := collection.CaseOf(inv)
	return c, ok, nil
}

// SaveCase writes c onto its invoice.
func SaveCase(ctx context.Context, d *db.DB, merchantID uuid.UUID, c collection.Case, now time.Time) error {
	if _, err := d.Gen(ctx).SaveDunningCase(ctx, c.Save(merchantID, now)); err != nil {
		return fmt.Errorf("save the dunning case on invoice %s: %w", c.InvoiceID, err)
	}
	return nil
}

// RecordCasePhaseChange writes a pure dunning-phase transition onto
// subscription_changes, mrr_log, and host_events (and resolves an open card
// update notice when leaving awaiting_method) inside the same transaction as
// SaveCase when billing.subscriptions itself is not written.
func RecordCasePhaseChange(ctx context.Context, d *db.DB, sub *models.Subscription, fromDunning, toDunning models.DunningState, now time.Time, by subscriptionlog.Attribution) error {
	if sub == nil || sub.Status != models.StatusPastDue || fromDunning == toDunning {
		return nil
	}
	q := d.Gen(ctx)
	row, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: sub.MerchantID, ID: sub.ID})
	if err != nil {
		return fmt.Errorf("read subscription %s for dunning phase change: %w", sub.ID, err)
	}
	if err := subscriptionlog.RecordDunningPhaseChange(ctx, q, &row, fromDunning, toDunning, now, by); err != nil {
		return err
	}
	if toDunning != "" {
		ds := toDunning
		sub.DunningState = &ds
	} else {
		sub.DunningState = nil
	}
	sub.RememberDunningState()
	if fromDunning == models.DunningStateAwaitingMethod && toDunning != models.DunningStateAwaitingMethod {
		if err := notificationinbox.Resolve(ctx, q, sub.CustomerID, now, notice.Subscription(sub.ID, noticeCard)); err != nil {
			return err
		}
	}
	return nil
}

// CasesOf is the dunning case of each of subs that has one, by subscription.
func CasesOf(ctx context.Context, d *db.DB, merchantID uuid.UUID, subs ...*models.Subscription) (map[uuid.UUID]collection.Case, error) {
	return casesOfWith(ctx, d.Gen(ctx), merchantID, subs...)
}

func casesOfWith(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, subs ...*models.Subscription) (map[uuid.UUID]collection.Case, error) {
	ids := make([]uuid.UUID, 0, len(subs))
	for _, s := range subs {
		if s != nil && (s.CollectionPolicy == models.CollectionPolicyEngine || s.CollectionPolicy == models.CollectionPolicyNMISchedule) {
			ids = append(ids, s.ID)
		}
	}
	out := make(map[uuid.UUID]collection.Case, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.ListSubscriptionCases(ctx, gen.ListSubscriptionCasesParams{MerchantID: merchantID, SubscriptionIds: ids})
	if err != nil {
		return nil, fmt.Errorf("read dunning cases: %w", err)
	}
	for _, inv := range rows {
		if c, ok := collection.CaseOf(inv); ok && inv.SubscriptionID != nil {
			out[*inv.SubscriptionID] = c
		}
	}
	return out, nil
}

// closeLeftCase stops scheduling on the case of the due sub was read at
// once a lifecycle decision moved sub out of dunning or past that due:
// counts stay as evidence on the invoice. When sub ends or schedules a
// period-end cancellation, any open renewal invoices left unowed (including
// nmi_schedule / provider cycle bills that VoidEndedRenewalInvoices skips) are
// voided in the same transaction.
func closeLeftCase(ctx context.Context, d *db.DB, sub *models.Subscription) error {
	due := sub.LoadedPeriodEnd()
	moved := !due.IsZero() && (sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(due))
	inDunning := func(s models.SubscriptionStatus) bool {
		return s == models.StatusPastDue
	}
	left := sub.Status == models.StatusEnded || sub.CancelAtPeriodEnd ||
		inDunning(sub.LoadedStatus()) && !inDunning(sub.Status)
	if !moved && !left {
		return nil
	}
	if !due.IsZero() {
		if err := d.Gen(ctx).CloseSubscriptionCase(ctx, gen.CloseSubscriptionCaseParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, DueAt: due, Now: sub.UpdatedAt}); err != nil {
			return err
		}
	}
	if sub.Status == models.StatusEnded || sub.CancelAtPeriodEnd {
		if err := subscriptionlog.VoidPassedOverRenewals(ctx, d.Gen(ctx), gen.VoidPassedOverRenewalsParams{
			Now:            sub.UpdatedAt,
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			Due:            time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
		}); err != nil {
			return err
		}
	}
	return subscriptionlog.SupersedeUnsubmittedManualRebill(ctx, d.Gen(ctx), sub.MerchantID, sub.ID, nil, uuid.Nil, "subscription moved past missed renewal or left dunning", sub.UpdatedAt)
}

// ErrNoCaseInvoice is a dunning case with no renewal invoice to run on: an
// engine renewal's caller opens its invoice first.
var ErrNoCaseInvoice = errors.New("the renewal has no open invoice to dun")

// openCase is sub's dunning case on its current due, locked: an engine
// renewal's invoice its caller opened, or an NMI schedule's cycle bill,
// recorded unpaid when NMI's receipt has not.
func openCase(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) (collection.Case, error) {
	if sub == nil || sub.CurrentPeriodEndsAt == nil {
		return collection.Case{}, fmt.Errorf("%w: subscription %s", ErrNoCaseInvoice, sub.ID)
	}
	return openCaseAt(ctx, d, sub, sub.CurrentPeriodEndsAt.UTC(), now)
}

func openCaseAt(ctx context.Context, d *db.DB, sub *models.Subscription, due, now time.Time) (collection.Case, error) {
	due = due.UTC()
	inv, err := d.Gen(ctx).LockSubscriptionCase(ctx, gen.LockSubscriptionCaseParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, DueAt: due})
	if err == nil {
		if c, ok := collection.CaseOf(inv); ok {
			return c, nil
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return collection.Case{}, fmt.Errorf("lock the dunning case of %s: %w", sub.ID, err)
	}
	if sub.CollectionPolicy != models.CollectionPolicyNMISchedule {
		return collection.Case{}, fmt.Errorf("%w: subscription %s", ErrNoCaseInvoice, sub.ID)
	}
	if _, err := observed.CycleInvoice(ctx, d, sub, due, now); err != nil {
		return collection.Case{}, fmt.Errorf("open the cycle invoice of %s: %w", sub.ID, err)
	}
	inv, err = d.Gen(ctx).LockSubscriptionCase(ctx, gen.LockSubscriptionCaseParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, DueAt: due})
	if errors.Is(err, pgx.ErrNoRows) {
		return collection.Case{}, fmt.Errorf("%w: subscription %s", ErrNoCaseInvoice, sub.ID)
	}
	if err != nil {
		return collection.Case{}, fmt.Errorf("lock the dunning case of %s: %w", sub.ID, err)
	}
	c, ok := collection.CaseOf(inv)
	if !ok {
		return collection.Case{}, fmt.Errorf("%w: subscription %s", ErrNoCaseInvoice, sub.ID)
	}
	return c, nil
}

// regrantDunningAccess applies the current access_during_dunning to a
// dunned member via deterministic access recomputation.
func regrantDunningAccess(ctx context.Context, d *db.DB, subscriptionID uuid.UUID, now time.Time) error {
	sub, err := NewSubscriptionRepo(d).GetByIDForUpdate(ctx, subscriptionID)
	if err != nil || sub.Status != models.StatusPastDue {
		return err
	}
	return entitlements.NewEntitlementService(d, clockwork.NewFakeClockAt(now)).RecomputeCustomerAccess(ctx, sub.CustomerID)
}

// CaseInvoiceFor is the open renewal invoice of sub's current due, its
// dunning case's, read without a lock; false when it has none.
func CaseInvoiceFor(ctx context.Context, d *db.DB, sub *models.Subscription) (gen.BillingInvoice, bool, error) {
	if sub == nil {
		return gen.BillingInvoice{}, false, nil
	}
	rows, err := d.Gen(ctx).ListSubscriptionCases(ctx, gen.ListSubscriptionCasesParams{MerchantID: sub.MerchantID, SubscriptionIds: []uuid.UUID{sub.ID}})
	if err != nil || len(rows) == 0 {
		return gen.BillingInvoice{}, false, err
	}
	return rows[0], true, nil
}

// CaseFor is sub's dunning case, read without a lock (a quote, a view);
// false when its due has no open renewal invoice.
func CaseFor(ctx context.Context, d *db.DB, sub *models.Subscription) (collection.Case, bool, error) {
	if sub == nil {
		return collection.Case{}, false, nil
	}
	cases, err := CasesOf(ctx, d, sub.MerchantID, sub)
	c, ok := cases[sub.ID]
	return c, ok, err
}

// NMINextBillingAt returns NMI's next scheduled rebill instant for an
// nmi_schedule subscription currently dunning the period starting at
// periodStart. It prefers the earlier of the open renewal invoice's periodEnd
// and the live mirrored billing.provider_schedules.next_billing_at, ignoring
// any stale mirrored date at or before periodStart.
func NMINextBillingAt(ctx context.Context, d *db.DB, sub *models.Subscription, periodStart, periodEnd time.Time) (time.Time, error) {
	var next time.Time
	startUTC := periodStart.UTC()
	if !periodEnd.IsZero() && (periodStart.IsZero() || periodEnd.UTC().After(startUTC)) {
		next = periodEnd.UTC()
	}
	if sub == nil || sub.CollectionPolicy != models.CollectionPolicyNMISchedule || sub.RailSubscriptionID == "" || d == nil {
		return next, nil
	}
	ps, err := d.Gen(ctx).GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
		MerchantID:         sub.MerchantID,
		PspID:              sub.PspID,
		Rail:               string(sub.Rail),
		RailSubscriptionID: sub.RailSubscriptionID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return next, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("read provider schedule for %s: %w", sub.ID, err)
	}
	if (ps.Status == "active" || ps.Status == "past_due") && ps.NextBillingAt != nil && !ps.NextBillingAt.IsZero() {
		psNext := ps.NextBillingAt.UTC()
		if (periodStart.IsZero() || psNext.After(startUTC)) && (next.IsZero() || psNext.Before(next)) {
			next = psNext
		}
	}
	return next, nil
}

// DueInstant is when sub came due for the due pass, as its query orders it:
// its case's wait end, its next attempt, else its period's end.
func DueInstant(sub *models.Subscription, c collection.Case, ok bool) time.Time {
	switch {
	case ok && c.Wait != collection.WaitNone && c.EndsAt != nil:
		return c.EndsAt.UTC()
	case ok && c.NextAttemptAt != nil:
		return c.NextAttemptAt.UTC()
	case sub.CurrentPeriodEndsAt != nil:
		return sub.CurrentPeriodEndsAt.UTC()
	}
	return time.Time{}
}

// ReplanDunningPolicy re-plans a merchant's open dunning cases after its
// policy changed from before (nil: unknown, everything re-derived) to after:
// every decision reads the current policy, so the steps it derived move with
// it. When the schedule changed, a retry scheduled after a charged decline is
// spaced from that decline by the new interval, never before standing advice;
// one the new policy no longer allows keeps its time, and the due pass ends
// the case then (EndPolicySpent); a renewal's wait for a card ends the new
// window after its start. When access_during_dunning changed, every dunned
// member's access follows it. Bounded by the merchant's open cases.
func ReplanDunningPolicy(ctx context.Context, d *db.DB, merchantID uuid.UUID, before *collection.Policy, after collection.Policy, now time.Time) error {
	policy := after
	schedule := before == nil || !reflect.DeepEqual(before.Tiers, after.Tiers)
	access := before == nil || before.SuspendAccess != after.SuspendAccess
	if !schedule && !access {
		return nil
	}
	rows, err := d.Gen(ctx).ListDunningReplans(ctx, merchantID)
	if err != nil {
		return fmt.Errorf("list open dunning cases: %w", err)
	}
	for _, inv := range rows {
		c, ok := collection.CaseOf(inv)
		if !ok {
			continue
		}
		if access && c.Renewal && inv.SubscriptionID != nil {
			if err := regrantDunningAccess(ctx, d, *inv.SubscriptionID, now); err != nil {
				return err
			}
		}
		if !schedule {
			continue
		}
		switch {
		case c.Wait == collection.WaitNone && c.NextAttemptAt != nil && c.DeclinedAt != nil:
			next, ok, err := policy.NextAttemptAt(c.CycleHours(), c.Declines, *c.DeclinedAt)
			if err != nil || !ok {
				continue
			}
			if c.AdvisedAt != nil && c.AdvisedAt.After(next) {
				next = *c.AdvisedAt
			}
			c.NextAttemptAt = &next
		case c.Wait == collection.WaitPaymentMethod && c.Renewal:
			window, err := policy.Window(c.CycleHours())
			if err != nil {
				continue
			}
			end := c.Start().Add(window)
			c.EndsAt = &end
		default:
			continue
		}
		if err := SaveCase(ctx, d, merchantID, c, now); err != nil {
			return err
		}
	}
	return nil
}

// ReapplyHeldRenewalAccess re-derives the access of every active engine
// member after access_while_renewal_held changed: its renewal grace reads it.
// Each member is recomputed in its own transaction, so no lock outlives one
// member. Bounded by the merchant's active engine members.
func ReapplyHeldRenewalAccess(ctx context.Context, d *db.DB, merchantID uuid.UUID, now time.Time) error {
	customers, err := d.Gen(ctx).ListHeldRenewalCustomers(ctx, merchantID)
	if err != nil {
		return fmt.Errorf("list held renewal customers: %w", err)
	}
	ent := entitlements.NewEntitlementService(d)
	for _, customerID := range customers {
		if err := ent.RecomputeCustomerAccessAt(ctx, customerID, now); err != nil {
			return fmt.Errorf("recompute access for customer %s: %w", customerID, err)
		}
	}
	return nil
}
