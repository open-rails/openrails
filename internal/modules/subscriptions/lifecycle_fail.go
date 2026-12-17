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
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/shared/normalize"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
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
		if sub.CancelAtPeriodEnd || sub.CollectionPolicy == models.CollectionPolicyEngine {
			return nil
		}
		now := s.now()
		if sub.Status == models.StatusPastDue {
			if sub.CollectionPolicy == models.CollectionPolicyNMISchedule {
				if _, err := subscriptionlog.QueueVerification(ctx, dbb.Gen(ctx), sub.MerchantID, sub.ID, sub.PspID, now); err != nil {
					return fmt.Errorf("apply local unknown: queue verification %s: %w", sub.ID, err)
				}
				if err := waitForProviderNextBill(ctx, dbb, sub, now); err != nil {
					return fmt.Errorf("apply local unknown: wait for provider %s: %w", sub.ID, err)
				}
				return nil
			}
			by := subscriptionlog.By(ctx, "dunning_stale")
			out, err := s.ReprojectAndSync(ctx, dbb, sub.ID, now, ReprojectOptions{Attribution: &by})
			if err != nil {
				return fmt.Errorf("apply local unknown: reproject %s: %w", sub.ID, err)
			}
			if out.After != nil {
				*sub = *out.After
			}
			if !out.Derived.UnverifiedRisk {
				if _, err := subscriptionlog.QueueVerification(ctx, dbb.Gen(ctx), sub.MerchantID, sub.ID, sub.PspID, now); err != nil {
					return fmt.Errorf("apply local unknown: queue verification %s: %w", sub.ID, err)
				}
			}
			return nil
		}
		by := subscriptionlog.By(ctx, "renewal_overdue")
		out, err := s.ReprojectAndSync(ctx, dbb, sub.ID, now, ReprojectOptions{Attribution: &by})
		if err != nil {
			return fmt.Errorf("apply local unknown: reproject %s: %w", sub.ID, err)
		}
		if out.After != nil {
			*sub = *out.After
		}
		if sub.Status == models.StatusActive && !sub.CancelAtPeriodEnd && !out.Derived.UnverifiedRisk {
			if _, err := subscriptionlog.QueueVerification(ctx, dbb.Gen(ctx), sub.MerchantID, sub.ID, sub.PspID, now); err != nil {
				return fmt.Errorf("apply local unknown: queue verification %s: %w", sub.ID, err)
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
	return RecordCasePhaseChange(ctx, d, sub, fromDunning, toDunning, now, subscriptionlog.By(ctx, "dunning_stale"))
}

// ReanchorRenewal moves the next renewal boundary on a locked subscription to
// now. Its current period moves with it, one cycle long as before, so the
// renewal grace and any dunning keep matching it and the member keeps access.
func (s *SubscriptionLifecycleService) ReanchorRenewal(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time, calendar bool) error {
	if sub.CollectionPolicy != models.CollectionPolicyEngine {
		return fmt.Errorf("reanchor renewal %s: requires engine collection policy", sub.ID)
	}
	shift := now.Sub(*sub.CurrentPeriodEndsAt)
	var newStart *time.Time
	if sub.CurrentPeriodStartsAt != nil {
		start := sub.CurrentPeriodStartsAt.Add(shift).UTC()
		newStart = &start
	}
	if err := subscriptionlog.VoidPassedOverRenewals(ctx, d.Gen(ctx), gen.VoidPassedOverRenewalsParams{Now: now, MerchantID: sub.MerchantID, SubscriptionID: sub.ID, Due: now}); err != nil {
		return err
	}
	q := d.Gen(ctx)
	by := subscriptionlog.By(ctx, "renewal_reanchored")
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
// It supersedes any unsubmitted system manual_rebill. The subscription stays
// past_due waiting for NMI, with access governed by the dunning policy.
// Reports whether it recorded the pass-over and reprojected the subscription.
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
		passedOver = true
		return nil
	})
	return passedOver, err
}

// TerminalHeld is the renewal.stalled subject of terminal declines whose
// cancellation was refused, an item each.
const TerminalHeld = incidents.RenewalEndingsHeld

// FailMembership records a failed renewal charge (or card-advice pause) as an
// immutable primary fact and projects the resulting lifecycle, dunning case,
// outbound intents, customer notices, and incidents through ReprojectAndSync.
func (s *SubscriptionLifecycleService) FailMembership(ctx context.Context, params *FailMembershipParams) error {
	if params == nil || params.SubscriptionID == nil || *params.SubscriptionID == uuid.Nil {
		return fmt.Errorf("subscription_id is required")
	}
	if params.FailureID == uuid.Nil {
		return fmt.Errorf("failure_id is required")
	}

	var unknownCycle uuid.UUID

	s.Log.DebugContext(ctx, "Starting membership failure flow", "rail", params.Rail, "rail_subscription_id", params.SubscriptionID, "failure_reason", normalize.FromPtr(params.FailureReason), "failure_code", normalize.FromPtr(params.FailureCode))

	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := db.NewWithPgxTx(s.Log, tx)
		subRepo := NewSubscriptionRepo(txdb, s.Clock())

		observed, err := subRepo.GetByID(ctx, *params.SubscriptionID)
		if err != nil {
			s.Log.WarnContext(ctx, "Failed to locate subscription for failure flow", logx.Err(err))
			return fmt.Errorf("subscription not found: %w", err)
		}
		if _, err := txdb.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: observed.MerchantID, ID: observed.CustomerID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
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
			c, _, err := LockCase(ctx, txdb, subscription)
			if err != nil {
				return err
			}
			if !params.Expect(subscription, c) {
				return nil
			}
		}

		now := s.now()
		declined := now
		if !params.DeclinedAt.IsZero() && params.DeclinedAt.Before(now) {
			declined = params.DeclinedAt.UTC()
		}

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
			charges, cerr := txdb.Gen(ctx).ListRecordedSubscriptionCharges(ctx, gen.ListRecordedSubscriptionChargesParams{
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

		var c collection.Case
		if unpaidDue {
			c, err = openCaseAt(ctx, txdb, subscription, periodStart, now)
		} else {
			c, err = openCase(ctx, txdb, subscription, now)
		}
		if err != nil {
			if errors.Is(err, collection.ErrUnknownCycle) {
				unknownCycle = subscription.MerchantID
			}
			return err
		}
		if c.CycleHours() <= 0 && !params.Terminal && params.Decline != decline.NonRecoverable && params.Decline != decline.FixPaymentMethod {
			unknownCycle = subscription.MerchantID
			return fmt.Errorf("fail membership %s: %w", subscription.ID, &collection.UnknownCycleError{})
		}

		classified := decline.Classify(string(subscription.Rail), normalize.FromPtr(params.FailureCode))
		if params.Classified != nil {
			classified = *params.Classified
		}
		q := txdb.Gen(ctx)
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
			if _, err := ensureDeclineAttempt(ctx, q, subscription, c.InvoiceID, periodStart, c.Declines, declined, classified, params); err != nil {
				return fmt.Errorf("fail membership %s: record decline attempt: %w", subscription.ID, err)
			}
		}

		out, err := s.ReprojectAndSync(ctx, txdb, subscription.ID, now, ReprojectOptions{
			IgnorePSPStale: !RecordHoldsEnds(subscription),
			FailureContext: params,
		})
		if err != nil {
			s.Log.ErrorContext(ctx, "Failed to reproject subscription during failure flow", logx.Err(err), "subscription_id", subscription.ID)
			return fmt.Errorf("failed to update subscription: %w", err)
		}
		if out.After != nil {
			s.Log.InfoContext(ctx, "Updated subscription during failure flow", "subscription_id", out.After.ID, "user_id", out.After.CustomerID.String(), "status", out.After.Status, "invoice_id", c.InvoiceID)
		}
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

// ensureDeclineAttempt checks whether a failed attempt for params.FailureID
// already exists on billing.payment_attempts (e.g. written by recordEngineAttempt
// or RecordRebillAttempt) and inserts one idempotently when absent (e.g.
// Solana pull failure) so causal derivation replays the exact decline sequence.
func ensureDeclineAttempt(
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
	owner := payments.OwnerEngine
	switch sub.CollectionPolicy {
	case models.CollectionPolicyNMISchedule:
		owner = payments.OwnerNMISchedule
	case models.CollectionPolicyProvider:
		owner = payments.OwnerProvider
	}
	subID := sub.ID
	if _, err := q.InsertPaymentAttempt(ctx, gen.InsertPaymentAttemptParams{
		ID:             attemptID,
		MerchantID:     sub.MerchantID,
		CustomerID:     sub.CustomerID,
		PspID:          sub.PspID,
		Rail:           string(sub.Rail),
		Kind:           string(payments.RebillKind(params.CustomerAttempt && !params.Terminal, declinesBefore)),
		Owner:          string(owner),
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
