package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/normalize"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionderive"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// withCustomerLockedSubscription acquires the customer spend lock before the
// subscription row lock (canonical customers -> subscriptions lock order) so
// lifecycle paths that recompute customer access or touch invoices never
// deadlock against customer-first writers.
func withCustomerLockedSubscription(ctx context.Context, database *db.DB, snapshot *models.Subscription, apply func(context.Context, *db.DB, *models.Subscription) error) error {
	if database == nil || snapshot == nil {
		return errors.New("subscription mutation requires a database and subscription")
	}
	var current *models.Subscription
	err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		repo := NewSubscriptionRepo(txdb)
		merchantID, customerID := snapshot.MerchantID, snapshot.CustomerID
		if merchantID == uuid.Nil || customerID == uuid.Nil {
			observed, err := repo.GetByID(ctx, snapshot.ID)
			if err != nil {
				return err
			}
			merchantID, customerID = observed.MerchantID, observed.CustomerID
		}
		if _, err := txdb.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: customerID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var err error
		current, err = repo.GetByIDForUpdate(ctx, snapshot.ID)
		if err != nil {
			return err
		}
		return apply(ctx, txdb, current)
	})
	if err == nil {
		*snapshot = *current
	}
	return err
}

// ApplyLocalUnknown parks a subscription as `unknown` for provider pull to
// resolve. Entry is from `active` (period elapsed, no ownership evidence) or
// `past_due` (dunning stalled past grace). Access stays intact: no revoke on
// a guess. Clears grace/retry scheduling but keeps retry_attempts and
// last_retry_at as evidence. from narrows the entry statuses, checked under
// the row lock.
func (s *SubscriptionLifecycleService) ApplyLocalUnknown(ctx context.Context, dbb *db.DB, sub *models.Subscription, from ...models.SubscriptionStatus) error {
	if len(from) == 0 {
		from = []models.SubscriptionStatus{models.StatusActive, models.StatusPastDue}
	}
	belief := sub.CurrentPeriodEndsAt
	return withCustomerLockedSubscription(ctx, dbb, sub, func(ctx context.Context, dbb *db.DB, sub *models.Subscription) error {
		if !slices.Contains(from, sub.Status) || (sub.Status != models.StatusActive && sub.Status != models.StatusPastDue) {
			return nil // idempotent: only active/past_due rows (narrowed by from) enter verification limbo
		}
		if sub.Status == models.StatusPastDue {
			c, hasCase, err := LockCase(ctx, dbb, sub)
			if err != nil {
				return err
			}
			if collection.DeriveDunningState(sub.Status, sub.CollectionPolicy, c, hasCase) == models.DunningStateAwaitingMethod {
				return nil // awaiting_method rows never park as unverified
			}
		}
		if !samePeriodEnd(belief, sub.CurrentPeriodEndsAt) {
			return nil // the caller decided on a period that has since moved (a renewal landed)
		}
		var event lifecycle.Event = lifecycle.RenewalOverdue{}
		if sub.Status == models.StatusPastDue {
			event = lifecycle.DunningStale{}
		}
		now := s.now()
		applied, err := Transition(sub, event, now)
		if err != nil {
			return fmt.Errorf("apply local unverified %s: %w", sub.ID, err)
		}
		if len(applied) == 0 {
			return nil
		}
		if _, err := s.ApplyEffects(ctx, dbb, sub, applied, now, EffectOptions{}); err != nil {
			return fmt.Errorf("apply local unknown effects %s: %w", sub.ID, err)
		}
		if sub.Status == models.StatusPastDue && sub.CollectionPolicy == models.CollectionPolicyNMISchedule {
			if err := waitForProviderNextBill(ctx, dbb, sub, now); err != nil {
				return fmt.Errorf("apply local unknown: wait for provider %s: %w", sub.ID, err)
			}
		}
		if sub.LifecycleChanged() {
			if err := NewSubscriptionRepo(dbb).UpdateAt(ctx, sub, now); err != nil {
				return fmt.Errorf("apply local unknown: update subscription %s: %w", sub.ID, err)
			}
		}
		return nil
	})
}

const nmiProviderWaitGrace = 48 * time.Hour

// waitForProviderNextBill moves a past_due nmi_schedule case whose OpenRails
// recovery window closed into WaitProvider with dunning_ends_at anchored past
// NMI's next scheduled rebill, so the open case never sits stranded with NULL
// next_collection_attempt_at and NULL dunning_ends_at.
func waitForProviderNextBill(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) error {
	c, ok, err := LockCase(ctx, d, sub)
	if err != nil || !ok {
		return err
	}
	periodStart := time.Time{}
	if sub.CurrentPeriodEndsAt != nil {
		periodStart = sub.CurrentPeriodEndsAt.UTC()
	}
	nextBillingAt, err := NMINextBillingAt(ctx, d, sub, periodStart, c.PeriodEnd)
	if err != nil {
		return err
	}
	waitEnd := now.UTC().Add(nmiProviderWaitGrace)
	if !nextBillingAt.IsZero() && nextBillingAt.After(now.UTC()) {
		waitEnd = nextBillingAt.UTC().Add(nmiProviderWaitGrace)
	}
	fromDunning := collection.DeriveDunningState(sub.Status, sub.CollectionPolicy, c, true)
	c.Close()
	c.Wait = collection.WaitProvider
	c.EndsAt = &waitEnd
	if err := SaveCase(ctx, d, sub.MerchantID, c, now); err != nil {
		return err
	}
	toDunning := collection.DeriveDunningState(sub.Status, sub.CollectionPolicy, c, true)
	return RecordCasePhaseChange(ctx, d, sub, fromDunning, toDunning, now, subscriptionlog.By(ctx, lifecycle.Name(lifecycle.DunningStale{})))
}

// CollectSkippedRenewal hands OpenRails a period NMI's schedule skipped: the
// row enters dunning with its first attempt due now, so the due pass charges
// the rebill and a decline follows the merchant's schedule. The caller has
// proven the skip from NMI's records. Reports whether the row was handed over.
func (s *SubscriptionLifecycleService) CollectSkippedRenewal(ctx context.Context, dbb *db.DB, sub *models.Subscription) (bool, error) {
	belief := sub.CurrentPeriodEndsAt
	if belief == nil {
		return false, nil
	}
	collected := false
	err := withCustomerLockedSubscription(ctx, dbb, sub, func(ctx context.Context, dbb *db.DB, sub *models.Subscription) error {
		if !samePeriodEnd(belief, sub.CurrentPeriodEndsAt) {
			return nil
		}
		now := s.now()
		effects, err := Transition(sub, lifecycle.RenewalSkipped{PeriodStart: belief.UTC()}, now)
		if err != nil || len(effects) == 0 {
			return err
		}
		if _, err := s.ApplyEffects(ctx, dbb, sub, effects, now, EffectOptions{}); err != nil {
			return err
		}
		if err := NewSubscriptionRepo(dbb).UpdateAt(ctx, sub, now); err != nil {
			return err
		}
		// The skipped cycle's bill carries the case, its first charge due now.
		c, err := openCase(ctx, dbb, sub, now)
		if err != nil {
			return err
		}
		c.Close()
		c.NextAttemptAt = &now
		collected = true
		return SaveCase(ctx, dbb, sub.MerchantID, c, now)
	})
	return collected, err
}

// ResumeCollection opens a resumed dunning case on sub's renewal missed while
// OpenRails was not collecting, which the caller's provider read, newer than
// the pause, found unpaid on a live NMI schedule. The periods before due are
// passed over unbilled: the case collects the renewal due at due, under the
// merchant's current policy, with its first attempt due now. Its window runs
// from that attempt (CaseStart), so earlier declines spend none of it. A
// subscription no source dated (an import's first read) has no paid period
// to pass over. Reports whether the case opened.
func (s *SubscriptionLifecycleService) ResumeCollection(ctx context.Context, dbb *db.DB, sub *models.Subscription, due time.Time, lastPaid ...*time.Time) (bool, error) {
	belief := sub.CurrentPeriodEndsAt
	resumed := false
	err := withCustomerLockedSubscription(ctx, dbb, sub, func(ctx context.Context, dbb *db.DB, sub *models.Subscription) error {
		if (belief == nil) != (sub.CurrentPeriodEndsAt == nil) || !samePeriodEnd(belief, sub.CurrentPeriodEndsAt) || sub.CollectionPolicy != models.CollectionPolicyNMISchedule {
			return nil
		}
		var paid time.Time
		if belief != nil {
			paid = belief.UTC()
		}
		now := s.now()
		effects, err := Transition(sub, lifecycle.CollectionResumed{PeriodStart: paid, Due: due.UTC()}, now)
		if err != nil || len(effects) == 0 {
			return err
		}
		if sub.CurrentPeriodStartsAt == nil && sub.CurrentPeriodEndsAt != nil {
			for _, lp := range lastPaid {
				if lp != nil && !lp.IsZero() && !lp.After(now) && lp.Before(*sub.CurrentPeriodEndsAt) {
					t := lp.UTC()
					sub.CurrentPeriodStartsAt = &t
					break
				}
			}
		}
		if _, err := s.ApplyEffects(ctx, dbb, sub, effects, now, EffectOptions{}); err != nil {
			return err
		}
		if _, err := dbb.Gen(ctx).VoidPassedOverRenewals(ctx, gen.VoidPassedOverRenewalsParams{Now: now, MerchantID: sub.MerchantID, SubscriptionID: sub.ID, Due: due.UTC()}); err != nil {
			return fmt.Errorf("resume collection %s: void passed-over renewals: %w", sub.ID, err)
		}
		// The resumed cycle's bill carries the case; save it before UpdateAt so
		// subscriptionlog derives to_dunning_state = 'resumed_backlog' directly.
		c, err := openCaseAt(ctx, dbb, sub, due.UTC(), now)
		if err != nil {
			return err
		}
		c.Close()
		c.NextAttemptAt, c.ResumedAt = &now, &now
		if err := SaveCase(ctx, dbb, sub.MerchantID, c, now); err != nil {
			return err
		}
		sub.DunningState = collection.DeriveDunningStatePtr(sub.Status, sub.CollectionPolicy, c, true)
		if err := NewSubscriptionRepo(dbb).UpdateAt(ctx, sub, now); err != nil {
			return err
		}
		resumed = true
		return nil
	})
	return resumed, err
}

// ReanchorRenewal moves the next renewal boundary on a locked subscription to
// now. Its current period moves with it, one cycle long as before, so the
// renewal grace and any dunning keep matching it and the member keeps access.
func (s *SubscriptionLifecycleService) ReanchorRenewal(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time, calendar bool) error {
	shift := now.Sub(*sub.CurrentPeriodEndsAt)
	if sub.CollectionPolicy == models.CollectionPolicyEngine {
		var newStart *time.Time
		if sub.CurrentPeriodStartsAt != nil {
			start := sub.CurrentPeriodStartsAt.Add(shift).UTC()
			newStart = &start
		}
		if err := subscriptionlog.VoidPassedOverRenewals(ctx, d.Gen(ctx), gen.VoidPassedOverRenewalsParams{Now: now, MerchantID: sub.MerchantID, SubscriptionID: sub.ID, Due: now}); err != nil {
			return err
		}
		q := d.Gen(ctx)
		by := subscriptionlog.By(ctx, lifecycle.Name(lifecycle.RenewalReanchored{}))
		factAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, now, subscriptionlog.FactRenewalReanchored)
		if err != nil {
			return err
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			FactType:       subscriptionlog.FactRenewalReanchored,
			EffectiveAt:    factAt,
			ObservedAt:     now.UTC(),
			DedupeKey:      "reanchor:" + uuidutil.NewV7().String(),
			Source:         subscriptionlog.NormalizeFactSource(by.Origin, "admin"),
			Actor:          by.Actor,
			Executor:       by.Executor,
			OperationID:    by.OperationID,
			Payload: map[string]any{
				"at":               now.UTC(),
				"new_period_start": newStart,
				"calendar_anchor":  calendar || sub.CalendarAnchorAt != nil,
			},
		}); err != nil {
			return err
		}
		_, err = ReprojectEngine(ctx, d, sub, maxTime(now, factAt), by)
		return err
	}
	effects, err := Transition(sub, lifecycle.RenewalReanchored{At: now}, now)
	if err != nil {
		return err
	}
	if sub.CurrentPeriodStartsAt != nil {
		start := sub.CurrentPeriodStartsAt.Add(shift)
		sub.CurrentPeriodStartsAt = &start
	}
	if calendar || sub.CalendarAnchorAt != nil {
		sub.CalendarAnchorAt = &now
	}
	if _, err := s.ApplyEffects(ctx, d, sub, effects, now, EffectOptions{}); err != nil {
		return err
	}
	if err := subscriptionlog.VoidPassedOverRenewals(ctx, d.Gen(ctx), gen.VoidPassedOverRenewalsParams{Now: now, MerchantID: sub.MerchantID, SubscriptionID: sub.ID, Due: now}); err != nil {
		return err
	}
	return NewSubscriptionRepo(d).UpdateAt(ctx, sub, now)
}

// DeferResumedAttempt moves a resumed case's due attempt to until, the next
// budget day, when the merchant's daily budget of resumed attempts is spent.
// The case's window runs from that attempt (CaseStart, CaseEnd), so it is
// delayed, never shortened.
func (s *SubscriptionLifecycleService) DeferResumedAttempt(ctx context.Context, dbb *db.DB, sub *models.Subscription, until time.Time) error {
	return withCustomerLockedSubscription(ctx, dbb, sub, func(ctx context.Context, dbb *db.DB, sub *models.Subscription) error {
		c, ok, err := LockCase(ctx, dbb, sub)
		if err != nil || !ok || c.ResumedAt == nil || sub.Status != models.StatusPastDue || c.NextAttemptAt == nil || !c.NextAttemptAt.Before(until) {
			return err
		}
		// Not yet attempted, its window still starts at the attempt.
		at := until.UTC()
		c.NextAttemptAt = &at
		if !c.Attempted() {
			c.ResumedAt = &at
		}
		return SaveCase(ctx, dbb, sub.MerchantID, c, s.now())
	})
}

// PassOverNMIDunningNearNextBill gives up on collecting the current missed
// renewal period of an nmi_schedule subscription when NMI's next scheduled
// rebill is within collection.NMIDunningCutoffBeforeNextBill (72 hours).
// It supersedes any unsubmitted system manual_rebill for the missed period,
// voids its open renewal invoice, and returns the subscription to active
// (dunning_state = NULL, current_period_ends_at = nextBillingAt) without ending
// the subscription, revoking access, or queuing a provider cancel, so NMI's
// scheduled rebill runs fresh on the next period. Reports whether the
// subscription transitioned.
func (s *SubscriptionLifecycleService) PassOverNMIDunningNearNextBill(ctx context.Context, dbb *db.DB, sub *models.Subscription) (bool, error) {
	belief := sub.CurrentPeriodEndsAt
	if belief == nil {
		return false, nil
	}
	passedOver := false
	err := withCustomerLockedSubscription(ctx, dbb, sub, func(ctx context.Context, dbb *db.DB, sub *models.Subscription) error {
		if sub.CollectionPolicy != models.CollectionPolicyNMISchedule || sub.Status != models.StatusPastDue || sub.CancelAtPeriodEnd || !samePeriodEnd(belief, sub.CurrentPeriodEndsAt) {
			return nil
		}
		c, ok, err := LockCase(ctx, dbb, sub)
		if err != nil || !ok || c.Wait != collection.WaitNone {
			return err
		}
		now := s.now()
		nextBillingAt, err := NMINextBillingAt(ctx, dbb, sub, belief.UTC(), c.PeriodEnd)
		if err != nil || nextBillingAt.IsZero() || !nextBillingAt.After(belief.UTC()) || !collection.WithinNMIDunningCutoff(now, nextBillingAt) {
			return err
		}
		// Supersede any parked/unsubmitted system manual_rebill; if one is
		// already submitted/in-flight or customer-initiated, let it finish.
		active, err := dbb.Gen(ctx).GetUnresolvedManualRebill(ctx, gen.GetUnresolvedManualRebillParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
		})
		if err == nil {
			reason := "nmi dunning skipped within 72h of next scheduled rebill"
			n, serr := dbb.Gen(ctx).SupersedeUnsubmittedSystemAction(ctx, gen.SupersedeUnsubmittedSystemActionParams{
				MerchantID: sub.MerchantID,
				ID:         active.ID,
				Reason:     reason,
			})
			if serr != nil {
				return serr
			}
			if n == 0 {
				return nil
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		next := nextBillingAt.UTC()
		if err := subscriptionlog.AppendFact(ctx, dbb.Gen(ctx), subscriptionlog.FactParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			FactType:       subscriptionlog.FactNMIPassOver,
			EffectiveAt:    now.UTC(),
			ObservedAt:     now.UTC(),
			DedupeKey:      fmt.Sprintf("nmi_pass_over:%s:%s", belief.UTC().Format(time.RFC3339), next.Format(time.RFC3339)),
			Source:         "system",
			Payload: map[string]any{
				"from_due":        belief.UTC().Format(time.RFC3339Nano),
				"next_billing_at": next.Format(time.RFC3339Nano),
			},
		}); err != nil {
			return err
		}
		out, err := s.ReprojectAndSync(ctx, dbb, sub.ID, now, ReprojectOptions{})
		if err != nil {
			return err
		}
		if out.After != nil {
			*sub = *out.After
		}
		passedOver = out.After != nil && out.After.Status == models.StatusActive
		return nil
	})
	return passedOver, err
}

// TerminalHeld is the renewal.stalled subject of terminal declines whose
// cancellation was refused, an item each.
const TerminalHeld = incidents.RenewalEndingsHeld

// FailMembership records a failed charge on a subscription.
func (s *SubscriptionLifecycleService) FailMembership(ctx context.Context, params *FailMembershipParams) error {
	if params == nil || params.SubscriptionID == nil || *params.SubscriptionID == uuid.Nil {
		return fmt.Errorf("subscription_id is required")
	}
	if params.FailureID == uuid.Nil {
		return fmt.Errorf("failure_id is required")
	}

	notifications := make([]*models.NotificationEvent, 0, 1)

	// Variables to capture from transaction for the deferred-delete log
	var subscriptionID uuid.UUID
	var userID string
	// Set inside the tx when a terminal cancellation must also stop the
	// remote NMI recurring subscription; the job is enqueued after commit.
	var scheduleDeferredDelete bool
	// Bucket 2: the customer must fix their card; drives the
	// payment_method_update_required notification below.
	var needsPaymentMethodUpdate bool
	var unknownCycle uuid.UUID

	s.Log.DebugContext(ctx, "Starting membership failure flow", "rail", params.Rail, "rail_subscription_id", params.SubscriptionID, "failure_reason", normalize.FromPtr(params.FailureReason), "failure_code", normalize.FromPtr(params.FailureCode))

	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		db := db.NewWithPgxTx(s.Log, tx)
		priceService := catalog.NewPriceService(db)
		subRepo := NewSubscriptionRepo(db, s.Clock())

		observed, err := subRepo.GetByID(ctx, *params.SubscriptionID)
		if err != nil {
			s.Log.WarnContext(ctx, "Failed to locate subscription for failure flow", logx.Err(err))
			return fmt.Errorf("subscription not found: %w", err)
		}
		if _, err := db.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: observed.MerchantID, ID: observed.CustomerID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		subscription, err := subRepo.GetByIDForUpdate(ctx, *params.SubscriptionID)
		if err != nil {
			s.Log.WarnContext(ctx, "Failed to locate subscription for failure flow", logx.Err(err))
			return fmt.Errorf("subscription not found: %w", err)
		}

		// A late event must preserve the existing cancellation and its terminal reason.
		if subscription.Status == models.StatusEnded || subscription.CancelAtPeriodEnd {
			return nil
		}
		if params.Expect != nil {
			c, _, err := LockCase(ctx, db, subscription)
			if err != nil {
				return err
			}
			if !params.Expect(subscription, c) {
				return nil
			}
		}

		subscriptionID = subscription.ID
		userID = subscription.CustomerID.String()
		scheduleDeferredDelete = false // reset in case the tx is retried
		needsPaymentMethodUpdate = false

		now := s.now()
		declined := now
		if !params.DeclinedAt.IsZero() && params.DeclinedAt.Before(now) {
			declined = params.DeclinedAt.UTC()
		}

		// One gate for every terminal outcome here. A terminal cancel revokes
		// entitlements and queues the irreversible cancel of the rail schedule
		// (never the stored payment method), so it needs a named certainty leg
		// and an open operator kill switch. Refused terminals park as
		// `unknown`: access intact, out of the dunning queue, for provider
		// verification.
		terminalRefusal := func(leg string) (TerminalHold, error) {
			switch {
			case params.TerminalBlocked != "":
				return TerminalHold{Reason: params.TerminalBlocked, Remedy: SwitchRemedy, Control: heldByArming(ctx, db, subscription.MerchantID)}, nil
			case leg == "":
				return TerminalHold{Reason: "no certainty leg named (collection.Certainty*): terminal cancellation requires provider truth, a non-retryable decline, or exhausted dunning attempts",
					Remedy: "Verify it at its provider, or end it by hand."}, nil
			}
			if hold, err := StaleRecord(ctx, db.Gen(ctx), subscription, now); err != nil || hold.Reason != "" {
				return hold, err
			}
			if params.HoldTerminal != nil {
				return params.HoldTerminal(), nil
			}
			return TerminalHold{}, nil
		}
		// Schedule exhaustion is certainty only when every failure was a real,
		// recorded charge attempt; attempts skipped for missing data exhaust
		// nothing.
		scheduleExhaustionLeg := func() string {
			if params.TerminalCertainty != "" {
				return params.TerminalCertainty
			}
			if params.AttemptRecorded {
				return collection.CertaintyDunningExhausted
			}
			return ""
		}
		// The state machine decides the status; the dunning decision
		// (collection.Decline) decides the case on the due's renewal invoice,
		// always under the merchant's current policy.
		periodStart := time.Time{}
		if subscription.CurrentPeriodEndsAt != nil {
			periodStart = subscription.CurrentPeriodEndsAt.UTC()
		}
		unpaidDue := false
		if params.UnpaidDue != nil && !params.UnpaidDue.IsZero() &&
			subscription.CollectionPolicy == models.CollectionPolicyNMISchedule &&
			subscription.Status == models.StatusActive &&
			subscription.CurrentPeriodEndsAt != nil &&
			params.UnpaidDue.UTC().Before(*subscription.CurrentPeriodEndsAt) {
			candidateDue := params.UnpaidDue.UTC()
			charges, cerr := db.Gen(ctx).ListRecordedSubscriptionCharges(ctx, gen.ListRecordedSubscriptionChargesParams{
				MerchantID:      subscription.MerchantID,
				SubscriptionIds: []uuid.UUID{subscription.ID},
				Since:           candidateDue.Add(-24 * time.Hour),
			})
			if cerr != nil {
				return cerr
			}
			paid := false
			for _, ch := range charges {
				if ch.Status == "succeeded" {
					paid = true
					break
				}
			}
			if !paid {
				periodStart = candidateDue
				unpaidDue = true
			}
		}
		if subscription.CollectionPolicy == models.CollectionPolicyEngine && params.Decline != decline.FixPaymentMethod && params.Decline != decline.NonRecoverable {
			accepted := params.Prepared
			if accepted == nil {
				return errors.New("engine failure requires its accepted renewal agreement")
			}
			if err := accepted.Validate(); err != nil {
				return err
			}
			if accepted.Rail != "" && accepted.Rail != subscription.Rail {
				return errors.New("engine failure rail contradicts its accepted agreement")
			}
			cycle := accepted.PeriodEnd.Sub(accepted.PeriodStart)
			if accepted.SubscriptionID != subscription.ID || accepted.CustomerID != subscription.CustomerID || accepted.PSPID != subscription.PspID || accepted.FromPriceID != subscription.PriceID || accepted.FromProductID != subscription.ProductID || cycle%time.Hour != 0 || !accepted.PeriodStart.Add(cycle).Equal(accepted.PeriodEnd) {
				return errors.New("engine failure cadence contradicts its accepted agreement")
			}
		}
		policy, err := DunningPolicy(ctx, db)
		if err != nil {
			return err
		}
		var c collection.Case
		if unpaidDue {
			c, err = openCaseAt(ctx, db, subscription, periodStart, now)
		} else {
			c, err = openCase(ctx, db, subscription, now)
		}
		if err != nil {
			return err
		}
		// The provider's whole answer, classified, as the usage engine reads
		// it; its decline code alone when the caller has no more.
		classified := decline.Classify(string(subscription.Rail), normalize.FromPtr(params.FailureCode))
		if params.Classified != nil {
			classified = *params.Classified
		}
		decision, err := collection.Decline(policy, c, collection.Answer{Decline: classified, Action: params.Decline, At: declined,
			RetryAfter: params.RetryAfter, Customer: params.CustomerAttempt && !params.Terminal, Terminal: params.Terminal,
			ProviderRetries: subscription.CollectionPolicy == models.CollectionPolicyNMISchedule, ProviderGraceEnds: params.GraceEndsAt.UTC()})
		if err != nil {
			// An unknown cycle fails closed: nothing is retried or ended on a
			// guessed cadence; the caller raises the operator finding.
			if errors.Is(err, collection.ErrUnknownCycle) {
				unknownCycle = subscription.MerchantID
			}
			return fmt.Errorf("fail membership %s: %w", subscription.ID, err)
		}
		var held TerminalHold
		var leg string
		var event lifecycle.Event
		switch decision.Outcome {
		case collection.AwaitMethod:
			// Bucket 2: the customer's fixable card. Charging stops, access and
			// the stored card are untouched, and a replaced card resumes
			// dunning. Not terminal, so no certainty leg is needed.
			event = lifecycle.RenewalDeclined{PeriodStart: periodStart, Bucket: lifecycle.FixMethod, At: now, UnpaidDue: unpaidDue}
			needsPaymentMethodUpdate = true
		case collection.NonRecoverable, collection.Exhausted:
			// Bucket 3, or a spent schedule: cancel at the rail, unless the kill
			// switch or a missing certainty leg holds the outcome.
			leg = params.TerminalCertainty
			if decision.Outcome == collection.Exhausted && !params.Terminal {
				leg = scheduleExhaustionLeg()
			}
			if held, err = terminalRefusal(leg); err != nil {
				return err
			}
			switch {
			case held.Reason != "":
				event = lifecycle.TerminalHeld{}
			case decision.Outcome == collection.NonRecoverable:
				event = lifecycle.RenewalDeclined{PeriodStart: periodStart, Bucket: lifecycle.NonRecoverable, At: now, UnpaidDue: unpaidDue}
			default:
				event = lifecycle.DunningExhausted{At: now}
			}
		case collection.Unchanged:
		default:
			// Bucket 1: a retry scheduled, deferred by advice, or left to
			// NMI's own next charge.
			event = lifecycle.RenewalDeclined{PeriodStart: periodStart, Bucket: lifecycle.Retry, At: now, UnpaidDue: unpaidDue}
		}
		if held.Reason != "" {
			s.Log.WarnContext(ctx, "Terminal cancellation REFUSED; the subscription waits with access intact and no provider delete queued", "subscription_id", subscription.ID, "failure_reason", normalize.FromPtr(params.FailureReason), "terminal_certainty", params.TerminalCertainty, "refusal", held.Reason)
		}

		deferred := decision.IssuerDeferred && !params.Terminal
		if subscription.CollectionPolicy == models.CollectionPolicyEngine {
			q := db.Gen(ctx)
			beforeVersion := subscription.RowVersion
			declinesBefore := c.Declines
			fromDunning := collection.DeriveDunningState(subscription.Status, subscription.CollectionPolicy, c, c.InvoiceID != uuid.Nil)

			var attemptID uuid.UUID
			if !params.AttemptRecorded && params.Decline == decline.FixPaymentMethod {
				reason := normalize.FromPtr(params.FailureCode)
				if reason == "" {
					reason = "payment_method_unusable"
				}
				if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
					MerchantID:     subscription.MerchantID,
					SubscriptionID: subscription.ID,
					FactType:       subscriptionlog.FactCardAdviceObserved,
					EffectiveAt:    declined.UTC(),
					ObservedAt:     now.UTC(),
					DedupeKey:      "await_method:" + params.FailureID.String(),
					Source:         "system",
					Payload: map[string]any{
						"reason": reason,
					},
				}); err != nil {
					return fmt.Errorf("fail membership %s: append card advice: %w", subscription.ID, err)
				}
			} else {
				var err error
				attemptID, err = ensureEngineDeclineAttempt(ctx, q, subscription, c.InvoiceID, periodStart, declinesBefore, declined, classified, params)
				if err != nil {
					return fmt.Errorf("fail membership %s: record decline attempt: %w", subscription.ID, err)
				}
			}

			lastFactAt := now.UTC()
			if held.Reason != "" {
				holdAt, err := monotonicFactTime(ctx, q, subscription.MerchantID, subscription.ID, maxTime(now, declined), subscriptionlog.FactTerminalHoldRecorded)
				if err != nil {
					return err
				}
				if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
					MerchantID:     subscription.MerchantID,
					SubscriptionID: subscription.ID,
					FactType:       subscriptionlog.FactTerminalHoldRecorded,
					EffectiveAt:    holdAt,
					ObservedAt:     now.UTC(),
					DedupeKey:      "terminal_hold:" + params.FailureID.String(),
					Source:         "system",
					Reason:         held.Reason,
					CertaintyLeg:   strPtrIfNonEmpty(leg),
					Payload: map[string]any{
						"reason":    held.Reason,
						"control":   held.Control,
						"certainty": leg,
						"stale":     held.Stale,
					},
				}); err != nil {
					return fmt.Errorf("fail membership %s: append terminal hold: %w", subscription.ID, err)
				}
				lastFactAt = maxTime(lastFactAt, holdAt)
			}

			c = decision.Case
			willEnd := held.Reason == "" && (decision.Outcome == collection.NonRecoverable || decision.Outcome == collection.Exhausted)
			if held.Reason != "" {
				// The engine's own obligation waits for the operator's arming.
				c.Wait, c.EndsAt = collection.WaitHeld, &now
			}
			decisionName := "renewal_declined"
			if event != nil {
				decisionName = lifecycle.Name(event)
			}
			by := subscriptionlog.By(ctx, decisionName)
			by.FromDunningState = string(fromDunning)
			if willEnd {
				reason := normalize.FromPtr(params.FailureReason)
				if reason == "" {
					reason = "transaction_failure"
				}
				if deferred {
					reason = CancelIssuerDeferred
				}
				by.CancelReason = reason
			}

			if !willEnd {
				// Save the case first so subscriptionlog derives the new dunning_state
				// directly from billing.invoices when projecting billing.subscriptions.
				if err := SaveCase(ctx, db, subscription.MerchantID, c, now); err != nil {
					return err
				}
			}

			var extraOpts []subscriptionlog.ReprojectOption
			if attemptID != uuid.Nil {
				extraOpts = append(extraOpts, subscriptionlog.WithInputMutator(func(in *subscriptionderive.Input) {
					for i := range in.Attempts {
						if in.Attempts[i].ID != attemptID {
							continue
						}
						if params.Classified != nil {
							cl := *params.Classified
							in.Attempts[i].Classified = &cl
						}
						if params.Decline != "" {
							in.Attempts[i].ActionOverride = params.Decline
						}
						if params.RetryAfter > 0 {
							in.Attempts[i].RetryAfter = params.RetryAfter
						}
						if params.Terminal {
							in.Attempts[i].Terminal = true
						}
						if params.CustomerAttempt && !params.Terminal {
							in.Attempts[i].CustomerAttempt = true
						}
						if !params.AttemptRecorded && params.TerminalCertainty == "" {
							in.Attempts[i].Unrecorded = true
						}
						break
					}
				}))
			}

			derived, err := ReprojectEngine(ctx, db, subscription, maxTime(now, lastFactAt), by, extraOpts...)
			if err != nil {
				s.Log.ErrorContext(ctx, "Failed to reproject subscription during failure flow", logx.Err(err), "subscription_id", subscription.ID)
				return fmt.Errorf("failed to update subscription: %w", err)
			}

			if subscription.Status == models.StatusPastDue {
				if derived.Dunning != nil && derived.Dunning.Open && dunningCaseDiffers(c, *derived.Dunning) {
					applyDerivedDunningToCase(&c, *derived.Dunning)
					if err := SaveCase(ctx, db, subscription.MerchantID, c, now); err != nil {
						return err
					}
					subscription.DunningState = collection.DeriveDunningStatePtr(subscription.Status, subscription.CollectionPolicy, c, true)
				}
				if subscription.RowVersion == beforeVersion {
					toDunning := dunningStateOf(subscription)
					if fromDunning != toDunning {
						if err := RecordCasePhaseChange(ctx, db, subscription, fromDunning, toDunning, now, by); err != nil {
							return err
						}
					}
				}
			} else {
				if err := SaveCase(ctx, db, subscription.MerchantID, c, now); err != nil {
					return err
				}
			}
		} else {
			var transitionEffects []lifecycle.Effect
			if event != nil {
				transitionEffects, err = Transition(subscription, event, now)
				if err != nil {
					return fmt.Errorf("fail membership %s: %w", subscription.ID, err)
				}
			}
			c = decision.Case
			if subscription.Status == models.StatusEnded {
				reason := normalize.FromPtr(params.FailureReason)
				if reason == "" {
					reason = "transaction_failure"
				}
				if deferred {
					reason = CancelIssuerDeferred
				}
				subscription.SetCancelReason(reason)
			}

			// A terminal cancel of an NMI-backed subscription must also stop the
			// rail schedule, or NMI rebills forever. The DeletionScheduledAt marker
			// and the nmi_delete intent commit in this transaction. The intent is
			// queued unconditionally; write mode, credentials and the breaker gate
			// execution. It is due after a cooling-off window, and the handler's
			// relevance check supersedes it if the row recovers.
			deferredDeleteAt := SystemDeferredDeleteAt(subscription, now)
			if subscription.Status == models.StatusEnded &&
				rails.RemoteDeleteOnTerminalCancel(subscription.Rail) &&
				subscription.RailSubscriptionID != "" {
				if s.providerCancel != nil {
					subscription.DeletionScheduledAt = &deferredDeleteAt
					scheduleDeferredDelete = true
				} else {
					s.Log.WarnContext(ctx, "no deferred-delete scheduler wired: nmi_delete intent NOT queued; remote rail subscription left alive (wiring gap)", "subscription_id", subscription.ID, "rail", subscription.Rail, "rail_subscription_id", subscription.RailSubscriptionID)
				}
			}

			if subscription.Status == models.StatusPastDue {
				// Save the case first so subscriptionlog derives the new dunning_state
				// directly from billing.invoices when writing billing.subscriptions.
				if err := SaveCase(ctx, db, subscription.MerchantID, c, now); err != nil {
					return err
				}
				subscription.DunningState = collection.DeriveDunningStatePtr(subscription.Status, subscription.CollectionPolicy, c, true)
				if err := subRepo.Update(ctx, subscription); err != nil {
					s.Log.ErrorContext(ctx, "Failed to update subscription during failure flow", logx.Err(err), "subscription_id", subscription.ID)
					return fmt.Errorf("failed to update subscription: %w", err)
				}
			} else {
				if err := subRepo.Update(ctx, subscription); err != nil {
					s.Log.ErrorContext(ctx, "Failed to update subscription during failure flow", logx.Err(err), "subscription_id", subscription.ID)
					return fmt.Errorf("failed to update subscription: %w", err)
				}
				if err := SaveCase(ctx, db, subscription.MerchantID, c, now); err != nil {
					return err
				}
			}
			for _, eff := range transitionEffects {
				if _, ok := eff.(lifecycle.ProbeProvider); ok {
					if _, err := subscriptionlog.QueueVerification(ctx, db.Gen(ctx), subscription.MerchantID, subscription.ID, subscription.PspID, now); err != nil {
						return fmt.Errorf("queue verification for %s: %w", subscription.ID, err)
					}
				}
			}
			// Enqueue the deferred delete in this transaction, atomically with
			// its DeletionScheduledAt marker.
			if scheduleDeferredDelete {
				if err := s.providerCancel.WithTx(tx).ScheduleNMIDelete(ctx, subscription.CustomerID.String(), subscription.ID, deferredDeleteAt); err != nil {
					return fmt.Errorf("enqueue deferred NMI delete with cancellation: %w", err)
				}
			}
			// NMI charges a schedule's card every cycle whatever it declined: one
			// the customer must replace is paused there until a new card pays.
			if subscription.Status == models.StatusPastDue && c.Wait == collection.WaitPaymentMethod && subscription.CollectionPolicy == models.CollectionPolicyNMISchedule && s.providerCancel != nil {
				if err := s.providerCancel.WithTx(tx).HoldNMISchedule(ctx, subscription, true, params.FailureID.String(), now); err != nil {
					return fmt.Errorf("pause the NMI schedule of %s: %w", subscription.ID, err)
				}
			}
		}

		// A terminal outcome the operator's switch (or a missing certainty
		// leg) refused is a standing finding: the member is neither charged
		// nor canceled until someone decides.
		if held.Control != "" {
			if err := holds.RaiseItem(ctx, db.Gen(ctx), holds.Control(subscription.MerchantID, held.Control, held.Reason), heldSubject(subscription.ID),
				map[string]any{"subscription_id": subscription.ID, "status": subscription.Status, "refusal": held.Reason, "failure_code": normalize.FromPtr(params.FailureCode)}); err != nil {
				return err
			}
		} else if held.Reason != "" && !held.Stale {
			action := fmt.Sprintf("subscription %s reached a terminal decline but ending it was refused (%s); it waits %s with no further charges. %s", subscription.ID, held.Reason, subscription.Status, held.Remedy)
			if err := s.raiseTerminalHeld(ctx, db, subscription, held, action, map[string]any{"failure_code": normalize.FromPtr(params.FailureCode)}, now); err != nil {
				return err
			}
		}
		s.Log.InfoContext(ctx, "Updated subscription during failure flow", "subscription_id", subscription.ID, "user_id", subscription.CustomerID.String(), "status", subscription.Status, "invoice_id", c.InvoiceID, "declines", c.Declines, "next_attempt_at", c.NextAttemptAt)

		// The ending is its own fact, naming its cause: failed payments, and
		// the payment that failed. It is the customer's confirmation.
		amountDue, currency := renewalAmountDue(ctx, priceService, subscription, params)
		if subscription.Status == models.StatusEnded {
			reason := SubscriptionEndReasonExpired
			if params.Decline == decline.NonRecoverable {
				reason = SubscriptionEndReasonNonRecoverable
			}
			notice := models.NotificationData{AmountDue: amountDue, Currency: currency, FailureCode: normalize.FromPtr(params.FailureCode), FailureReason: normalize.FromPtr(params.FailureReason)}
			ended, err := s.queueNotice(ctx, db, subscription, lifecycle.NoticeEnded, nil, EffectOptions{EndedReason: reason, Notice: notice}, s.now())
			if err != nil {
				return err
			}
			notifications = append(notifications, ended)
		}

		// A collection failure is a payment fact even when retries stop. The
		// access ledger independently publishes the actual membership expiry.
		eventType := models.NotificationPaymentMethodFailed
		data := subscriptionFailureNotice(subscription, c, params, held.Reason != "")
		data.AmountDue, data.Currency = amountDue, currency
		switch {
		case needsPaymentMethodUpdate:
			eventType = models.NotificationPaymentMethodUpdateRequired
		}

		// A decline that says the card was reissued first asks a holder that
		// must be asked (a vault charged by its own number) for the new card.
		// Every other holder charged its current card, so its customer is
		// asked now.
		charged, err := PaymentMethodOf(ctx, db.Gen(ctx), subscription)
		if err != nil {
			return err
		}
		var args payments.StoredCardRefreshArgs
		refresh := needsPaymentMethodUpdate && charged != nil &&
			(decline.HolderMayHoldNewCard(billing.DeclineReason(data.FailureReason)) ||
				decline.HolderMayHoldNewCard(billing.DeclineReason(decline.ReasonFor(string(subscription.Rail), data.FailureCode))))
		if refresh {
			args, refresh = declinedCardRefresh(ctx, db, subscription.MerchantID, *charged, params.DeclinedMethodRef)
		}
		if refresh {
			if err := queueDeclinedRefresh(ctx, s.DB, tx, args); err != nil {
				return fmt.Errorf("queue declined card refresh: %w", err)
			}
			// The decline is real, but the holder may have a reissued card.
			// Record the failure without declaring a customer fix required.
			eventType = models.NotificationPaymentMethodFailed
			data.RetryStatus, data.RecoveryAction = billing.NotificationRetryUnknown, billing.NotificationRecoveryUpdatePaymentMethod
			data.NextAttemptAt = nil
		}
		if data.RetriesLeft, err = retriesLeft(policy, c); err != nil {
			return err
		}
		// One payment-issue fact and email a case: its first failed
		// attempt's. Each attempt while the case lasts updates its inbox
		// notice in place.
		notification := &models.NotificationEvent{
			ID:         PaymentIssueNoticeID(subscription),
			CustomerID: subscription.CustomerID,
			EventType:  eventType,
			Data:       data,
			CreatedAt:  now,
			Ongoing:    inDunningStatus(subscription.Status),
		}
		if err := CreateNotificationIfAbsent(ctx, db, notification); err != nil {
			return fmt.Errorf("create payment failed notification: %w", err)
		}
		notifications = append(notifications, notification)

		return nil
	})

	if err != nil {
		if errors.Is(err, collection.ErrUnknownCycle) && unknownCycle != uuid.Nil {
			if ferr := collection.RecordUnknownCycle(ctx, s.DB.Gen(ctx), unknownCycle, params.SubscriptionID.String(), "subscription", err); ferr != nil {
				return errors.Join(err, ferr)
			}
		}
		return err
	}

	if scheduleDeferredDelete {
		// Enqueued inside the failure-flow transaction above; this is just
		// the operator-visible confirmation.
		s.Log.InfoContext(ctx, "scheduled deferred NMI delete after terminal payment failure (committed with the cancellation)", "subscription_id", subscriptionID, "user_id", userID)
	}

	return nil
}

// declinedCardRefresh is the refresh a card declined as expired or reissued
// gets first when its holder must be asked (a vault charged by the card's own
// number), decided from the stored card alone. Every other holder already
// charged its current card. The job reads the vault's arming and asks the
// customer when it is not armed.
func declinedCardRefresh(ctx context.Context, d *db.DB, merchantID, methodID uuid.UUID, chargedRef string) (payments.StoredCardRefreshArgs, bool) {
	method, err := d.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: merchantID, ID: methodID})
	if err != nil || !payments.AsksForUpdates(method) {
		return payments.StoredCardRefreshArgs{}, false
	}
	return payments.StoredCardRefreshFor(method, true, chargedRef), true
}

// queueDeclinedRefresh queues a declined card's refresh in tx. A refresh of
// the card still waiting reads after this commits; one already running may
// have asked before it, so the decline gets its own after it.
func queueDeclinedRefresh(ctx context.Context, d *db.DB, tx pgx.Tx, args payments.StoredCardRefreshArgs) error {
	for range 4 {
		opts := args.InsertOpts()
		res, err := d.InsertRiverJobTx(ctx, tx, args, &opts)
		if err != nil || res == nil || !res.UniqueSkippedAsDuplicate || res.Job == nil || res.Job.State != rivertype.JobStateRunning {
			return err
		}
		args.After = res.Job.ID
	}
	// Four running at once: this decline's ask is left to them.
	return nil
}

// ensureEngineDeclineAttempt checks whether a failed attempt for params.FailureID
// already exists on billing.payment_attempts (e.g. written by recordEngineAttempt)
// and inserts one idempotently when absent (e.g. awaitCard or Solana pull failure)
// so causal derivation replays the exact decline sequence.
func ensureEngineDeclineAttempt(
	ctx context.Context,
	q *gen.Queries,
	sub *models.Subscription,
	invoiceID uuid.UUID,
	periodStart time.Time,
	declinesBefore int,
	declinedAt time.Time,
	classified decline.Result,
	params *FailMembershipParams,
) (uuid.UUID, error) {
	existing, err := q.ListSubscriptionAttemptsForDerivation(ctx, gen.ListSubscriptionAttemptsForDerivationParams{
		MerchantID:      sub.MerchantID,
		SubscriptionIds: []uuid.UUID{sub.ID},
	})
	if err != nil {
		return uuid.Nil, err
	}
	for i := len(existing) - 1; i >= 0; i-- {
		a := existing[i]
		if a.Kind == "verify" || a.Outcome == "approved" {
			continue
		}
		if a.ActionID != nil && *a.ActionID == params.FailureID {
			return a.ID, nil
		}
	}

	attemptID := uuidutil.NewV7()
	source := "openrails"
	if params.CustomerAttempt && !params.Terminal {
		source = "customer"
	}
	action := classified.Action.String()
	if params.Decline != "" {
		action = params.Decline.String()
	}
	cause := string(classified.Cause)
	reason := string(classified.Reason)
	if reason == "" {
		reason = normalize.FromPtr(params.FailureReason)
	}
	outcome := string(classified.Outcome())
	if outcome == "" {
		outcome = string(billing.AttemptDeclined)
	}
	var invPtr *uuid.UUID
	if invoiceID != uuid.Nil {
		id := invoiceID
		invPtr = &id
	}
	var duePtr *time.Time
	if !periodStart.IsZero() {
		d := periodStart.UTC()
		duePtr = &d
	}
	var amount int64
	var currency *string
	if params.Prepared != nil {
		amount = params.Prepared.Amount
		if params.Prepared.Currency != "" {
			c := params.Prepared.Currency
			currency = &c
		}
	}
	subID := sub.ID
	if _, err := q.InsertPaymentAttempt(ctx, gen.InsertPaymentAttemptParams{
		ID:             attemptID,
		MerchantID:     sub.MerchantID,
		CustomerID:     sub.CustomerID,
		PspID:          sub.PspID,
		Rail:           string(sub.Rail),
		Kind:           string(payments.RebillKind(params.CustomerAttempt && !params.Terminal, declinesBefore)),
		Owner:          string(payments.OwnerEngine),
		CardEntry:      "saved",
		Source:         source,
		ObservedVia:    "response",
		Outcome:        outcome,
		DeclineCause:   strPtrIfNonEmpty(cause),
		Reason:         strPtrIfNonEmpty(reason),
		Action:         strPtrIfNonEmpty(action),
		ResponseCode:   params.FailureCode,
		ResponseText:   params.FailureReason,
		Amount:         amount,
		Currency:       currency,
		AttemptedAt:    declinedAt.UTC(),
		SubscriptionID: &subID,
		InvoiceID:      invPtr,
		Step:           "fail:" + params.FailureID.String(),
		RenewalDueAt:   duePtr,
	}); err != nil {
		return uuid.Nil, err
	}
	return attemptID, nil
}
