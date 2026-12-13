package riverjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/cadence"
	"github.com/open-rails/openrails/internal/shared/normalize"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const (
	QueueBilling  = "billing"
	QueueConverge = "converge"
	KindDunning   = "openrails.dunning"

	// dunningMerchantBatch is one page of the merchants with due work. The
	// work queue is indexed on the due-dunning predicate, so a pass costs its
	// ACTIVITY, never the size of the merchant directory.
	dunningMerchantBatch = 500
)

// dunningOutcome classifies what a dunning pass did with one subscription.
type dunningOutcome int

const (
	dunningOutcomeFailed dunningOutcome = iota
	dunningOutcomeSucceeded
	// dunningOutcomeWindowExpired: the dunning window passed. A past_due
	// subscription parks as unknown uncharged; one awaiting a card expires;
	// a provider-billed one whose grace ended unanswered is read by id.
	dunningOutcomeWindowExpired
	// dunningOutcomeMaterialized: the charge was queued as a provider
	// operation, which its own job runs (parked under a limited write posture).
	dunningOutcomeMaterialized
	// dunningOutcomeSettled: another replica's pass or a concurrent command
	// resolved the obligation between this pass's scan and its admission.
	dunningOutcomeSettled
	// dunningOutcomeRefused: the row was left as it was (held, refused,
	// unarmed); it is due again at the next pass.
	dunningOutcomeRefused
)

// DunningWorker is the due pass: per merchant with due work it queues past_due
// NMI retries as manual_rebill operations, admits due engine renewals to
// collection, ends memberships whose wait for a card outlived the dunning
// window, and asks the provider about a provider-billed row whose grace
// ended unanswered or whose renewal is overdue. It never waits on a provider:
// each operation's own job charges.
type DunningWorker struct {
	DB     *db.DB
	Config *billing.Config
	Clock  clockwork.Clock
	// Rails checks store-scoped rail readiness per merchant. Consulted at the
	// charge gate; the rebill handler re-resolves at charge time.
	Rails *rails.Registry
	// EngineCollections admits stored engine obligations; the existing
	// provider-intent fleet performs the accepted charge and receipt recovery.
	EngineCollections *checkout.Collector
	Lifecycle         *subscriptions.SubscriptionLifecycleService
	// Readers arms a PSP's reader: an overdue renewal is asked about only
	// where its PSP can be read. Zero arms nothing and asks anyway.
	Readers *reconcile.MerchantFetcherBuilder
	// DeferDelete queues the provider stop of a subscription the pass ends:
	// an NMI schedule is deleted when dunning fails.
	DeferDelete subscriptions.ProviderCancelScheduler
	Log         *slog.Logger
}

// storeArmsNMI reports whether the merchant-secrets store can arm an NMI
// client for the subscription's account. Resolver errors count as armable: a
// declared-but-unarmable account must reach the ledger and park with its loud
// fail-closed reason, not vanish in a silent skip.
func (w *DunningWorker) storeArmsNMI(ctx context.Context, sub *models.Subscription) bool {
	checker, ok := rails.As[rails.WriteReadinessChecker](w.Rails, models.RailNMI)
	if !ok {
		return false
	}
	armed, err := checker.CheckArmed(ctx, rails.PSPTarget{MerchantID: billing.MerchantID(sub.MerchantID), ID: sub.PspID, Rail: models.RailNMI})
	return armed || err != nil
}

// now returns the current time from the worker's clock
func (w *DunningWorker) now() time.Time { return timeutil.FirstClock(w.Clock).Now() }

// Pass runs the due work, queues the catch-up of each stale PSP, then asks
// the provider about overdue renewals of the PSPs that are not stale.
func (w *DunningWorker) Pass(ctx context.Context) error {
	now := w.now()
	return errors.Join(w.due(ctx), queueCatchUps(ctx, w.DB, now), w.overdueRenewals(ctx, now))
}

func (w *DunningWorker) due(ctx context.Context) error {
	// Charges fire only under a merchant's full write posture. Under readonly
	// and limited, the scan still applies local state decisions and stages
	// external actions (manual_rebill, subscription_collection,
	// nmi_schedule_pause, provider_cancel) into billing.actions, where the
	// outbox executor holds them parked on hold.controls with zero provider
	// writes. Nothing on this path cancels without a charge.
	if w.Rails == nil && w.EngineCollections == nil {
		w.Log.WarnContext(ctx, "NMI rail readiness checker not configured; skipping dunning run")
		return nil
	}

	// Merchants with due work come from the dunning work queue (ids only); the
	// scan and charge run inside each merchant's scope. w.now(), not SQL NOW(),
	// so tests can mock time.
	nmiRails, includeEngine := w.DueScope()
	now := w.now()
	var merchantIDs []uuid.UUID
	after := uuid.Nil
	for {
		page, err := w.DB.GenDirectory().ListDueDunningMerchants(ctx, gen.ListDueDunningMerchantsParams{
			Rails: nmiRails, Now: now, MerchantLimit: dunningMerchantBatch, IncludeEngine: includeEngine, AfterMerchantID: after,
		})
		if err != nil {
			return fmt.Errorf("query merchants with due subscriptions: %w", err)
		}
		merchantIDs = append(merchantIDs, page...)
		if len(page) < dunningMerchantBatch {
			break
		}
		after = page[len(page)-1]
	}
	if len(merchantIDs) == 0 {
		w.Log.DebugContext(ctx, "Dunning: no subscriptions due for retry")
		return nil
	}

	// Each merchant's due work is its own job, one at a time per merchant
	// across every replica: one queued takes it, and one running, which may
	// have read before this pass, gets one after it.
	return w.DB.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := w.DB.NewWithPgxTx(tx).Gen(ctx)
		for _, mid := range merchantIDs {
			if err := controls.QueueDue(ctx, q, mid); err != nil {
				return fmt.Errorf("merchant %s: %w", mid, err)
			}
		}
		return nil
	})
}

// DueMerchant runs one merchant's due work: what the hourly pass found due,
// or what a released control held (its writes or destructive arming), which
// does not wait for the hour.
func (w *DunningWorker) DueMerchant(ctx context.Context, mid uuid.UUID) error {
	if w.Rails == nil && w.EngineCollections == nil {
		return nil
	}
	run := w.newDueRun(w.now())
	err := run.merchant(ctx, mid)
	run.report(ctx, 1)
	return err
}

// dueRun is one run of the due work: its services, built once, and what it
// did.
type dueRun struct {
	w                                                                 *DunningWorker
	lifecycle                                                         *subscriptions.SubscriptionLifecycleService
	nmiRails                                                          []string
	includeEngine                                                     bool
	now                                                               time.Time
	total, success, failed, windowExpired, materialized, settledCount int
}

func (w *DunningWorker) newDueRun(now time.Time) *dueRun {
	priceSvc := catalog.NewPriceService(w.DB)
	productSvc := catalog.NewProductService(w.DB)
	entitlementSvc := entitlements.NewEntitlementService(w.DB, w.Clock)
	paymentSvc := payments.NewPaymentService(w.DB, w.Clock)
	lifecycle := subscriptions.NewSubscriptionLifecycleService(w.DB, productSvc, priceSvc, entitlementSvc, paymentSvc, w.Clock)
	lifecycle.SetConfig(w.Config)
	if w.DeferDelete != nil {
		lifecycle.SetProviderCancelScheduler(w.DeferDelete)
	}
	nmiRails, includeEngine := w.DueScope()
	return &dueRun{w: w, lifecycle: lifecycle, nmiRails: nmiRails, includeEngine: includeEngine, now: now}
}

func (r *dueRun) report(ctx context.Context, merchants int) {
	level := slog.LevelInfo
	if r.total == 0 {
		level = slog.LevelDebug
	}
	r.w.Log.Log(ctx, level, "Dunning: run completed", "merchants", merchants, "total", r.total, "success", r.success, "failed", r.failed, "window_expired", r.windowExpired, "materialized", r.materialized, "settled", r.settledCount)
}

// merchant runs mid's due work, in its scope. Each charge, ending and park
// is admitted once whichever run reaches it: the provider intents' unique
// keys hold one live collection per bill.
func (r *dueRun) merchant(ctx context.Context, mid uuid.UUID) error {
	w, lifecycle, nmiRails, includeEngine, now := r.w, r.lifecycle, r.nmiRails, r.includeEngine, r.now
	merchantID := billing.MerchantID(mid)
	// The pin AND the proof it took: every read and write below runs under
	// this merchant's openrails.merchant_id, exactly as a request would.
	return w.DB.RunInMerchantScope(ctx, merchantID, "dunning pass", func(mctx context.Context) error {
		repo := subscriptions.NewSubscriptionRepo(w.DB)
		dueSubscriptions, cursor, err := repo.ListDueDunningSubscriptions(mctx, nmiRails, now, includeEngine, nil)
		if err != nil {
			return fmt.Errorf("query due subscriptions: %w", err)
		}
		if len(dueSubscriptions) == 0 {
			return nil
		}
		posture := controls.View{DB: w.DB}.Posture(mctx, mid)
		readOnly := posture.ReadOnly()
		materialize := posture.Limited()
		if readOnly {
			w.noteOnce(mctx, dunningKey{merchantID.UUID(), "posture"}, "readonly: "+posture.Reason, slog.LevelWarn, "Readonly: dunning materializes decisions — external actions enqueue parked on hold.controls (zero provider writes); local state changes apply immediately", "count", len(dueSubscriptions), "reason", posture.Reason)
		} else if materialize {
			w.noteOnce(mctx, dunningKey{merchantID.UUID(), "posture"}, "limited: "+posture.Reason, slog.LevelWarn, "Limited: dunning materializes decisions — external actions enqueue parked on hold.controls (zero provider writes); local state changes apply immediately", "reason", posture.Reason)
		} else {
			dunningNoted.Clear(dunningKey{merchantID.UUID(), "posture"})
		}

		failed := apperr.NewTally("subscriptions")
		// Resumed cases charge first, in budget order, while the day's
		// budget lasts; the main pages below leave their charges alone.
		failed.Add("resumed cases", w.resumedPass(mctx, lifecycle, readOnly, materialize, now))
		// Page by (due instant, id): a row this pass leaves due is behind
		// the cursor, so it never hides later due work.
		for len(dueSubscriptions) > 0 {
			r.total += len(dueSubscriptions)
			w.Log.DebugContext(mctx, "Dunning: processing due subscriptions", "count", len(dueSubscriptions), "merchant_id", merchantID.String())
			for _, sub := range dueSubscriptions {
				outcome, processErr := w.processSubscription(mctx, &sub, lifecycle, readOnly, materialize, false)
				// One subscription's refusal never fails the pass: it becomes a
				// standing operator finding, and the row is due again at the
				// next pass; one left a day is the pass's overdue report.
				if err := w.recordSubscriptionOutcome(mctx, &sub, processErr); err != nil {
					failed.Add(sub.ID.String(), fmt.Errorf("record outcome: %w", err))
				}
				if outcome == dunningOutcomeRefused || processErr != nil {
					r.failed++
					continue
				}
				switch outcome {
				case dunningOutcomeSucceeded:
					r.success++
				case dunningOutcomeWindowExpired:
					r.windowExpired++
				case dunningOutcomeMaterialized:
					r.materialized++
				case dunningOutcomeSettled:
					r.settledCount++
				default:
					r.failed++
				}
			}
			if len(dueSubscriptions) < subscriptions.DueDunningBatch {
				break
			}
			after := cursor
			if dueSubscriptions, cursor, err = repo.ListDueDunningSubscriptions(mctx, nmiRails, now, includeEngine, &after); err != nil {
				return errors.Join(failed.Err(), fmt.Errorf("query due subscriptions: %w", err))
			}
		}
		return failed.Err()
	})
}

// DueScope is what the pass selects: the rails it collects, and whether it
// ends and admits engine renewals.
func (w *DunningWorker) DueScope() (rails []string, includeEngine bool) {
	rails = []string{string(models.RailNMI)}
	if w.EngineCollections != nil {
		rails = append(rails, string(models.RailStripe))
	}
	return rails, w.EngineCollections != nil
}

// DueBy reports a subscription the pass would select at at.
func (w *DunningWorker) DueBy(ctx context.Context, at time.Time) (bool, error) {
	rails, includeEngine := w.DueScope()
	ids, err := w.DB.GenDirectory().ListDueDunningMerchants(ctx, gen.ListDueDunningMerchantsParams{
		Rails: rails, Now: at, MerchantLimit: 1, IncludeEngine: includeEngine, AfterMerchantID: uuid.Nil,
	})
	return len(ids) > 0, err
}

// overdueRenewals moves each provider-billed subscription whose paid period
// ended before its rail's deadline to unverified, access kept:
// reconcile.NMIRebillDeadline for an NMI schedule, reconcile.PeriodGrace for
// Stripe and CCBill; and a provider-run past_due row unread a PeriodGrace past
// its period's end or its last read. Only a renewal advances the period; a
// payment recorded since is none. A clock reading is not evidence, so it only
// asks the provider: the verifier reads the row at once. The row leaves the
// due set.
// A stale PSP's renewals are not overdue; a PSP found unreadable here goes
// stale and its rows wait. Runs for readonly merchants too because it only
// queues read-only provider verification (billing.psp_reads), never writes.
func (w *DunningWorker) overdueRenewals(ctx context.Context, now time.Time) error {
	if w.Lifecycle == nil {
		return errors.New("overdue renewals: lifecycle not wired")
	}
	cutoffs := overdueCutoffs{nmi: now.Add(-reconcile.NMIRebillDeadline), other: now.Add(-reconcile.PeriodGrace)}
	failed := apperr.NewTally("merchants")
	after := uuid.Nil
	for {
		merchantIDs, err := w.DB.GenDirectory().ListOverdueRenewalMerchants(ctx, gen.ListOverdueRenewalMerchantsParams{
			NmiOverdueBefore: cutoffs.nmi, OverdueBefore: cutoffs.other, AfterMerchantID: after, MerchantLimit: dunningMerchantBatch,
		})
		if err != nil {
			return errors.Join(failed.Err(), fmt.Errorf("overdue renewals: list merchants: %w", err))
		}
		for _, mid := range merchantIDs {
			failed.Add(billing.MerchantID(mid).String(), w.overdueRenewalsForMerchant(ctx, mid, cutoffs))
		}
		if len(merchantIDs) < dunningMerchantBatch {
			return failed.Err()
		}
		after = merchantIDs[len(merchantIDs)-1]
	}
}

func (w *DunningWorker) overdueRenewalsForMerchant(ctx context.Context, mid uuid.UUID, cutoffs overdueCutoffs) error {
	return w.DB.RunInMerchantScope(ctx, billing.MerchantID(mid), "overdue renewals", func(ctx context.Context) error {
		return w.overdueMerchantRenewals(ctx, mid, cutoffs)
	})
}

// overdueCutoffs are the period ends a provider-billed renewal unpaid since
// is overdue before: NMI's, and Stripe's and CCBill's.
type overdueCutoffs struct{ nmi, other time.Time }

func (w *DunningWorker) overdueMerchantRenewals(ctx context.Context, mid uuid.UUID, cutoffs overdueCutoffs) error {
	readable := map[uuid.UUID]bool{}
	return w.overdue(ctx, w.DB, mid, cutoffs, func(psp uuid.UUID) bool {
		ok, seen := readable[psp]
		if !seen {
			ok = w.pspReadable(ctx, mid, psp)
			readable[psp] = ok
		}
		return ok
	}, func(row gen.ListOverdueRenewalsRow) error {
		var err error
		if row.Status == string(models.StatusPastDue) {
			// A provider-run past_due row its provider's grace left unread.
			_, err = w.Lifecycle.AskProviderPastGrace(ctx, w.DB, &models.Subscription{ID: row.ID, CurrentPeriodEndsAt: row.CurrentPeriodEndsAt}, w.now())
		} else {
			_, err = w.Lifecycle.AskProviderOverdueRenewal(ctx, w.DB, row.ID, *row.CurrentPeriodEndsAt)
		}
		if err != nil {
			return fmt.Errorf("subscription %s: %w", row.ID, err)
		}
		return nil
	})
}

// overdue pages mid's overdue renewals at cutoffs, calling fn for each whose
// PSP is readable. One fn refuses never stops the others.
func (w *DunningWorker) overdue(ctx context.Context, d *db.DB, mid uuid.UUID, cutoffs overdueCutoffs, readable func(uuid.UUID) bool, fn func(gen.ListOverdueRenewalsRow) error) error {
	failed := apperr.NewTally("overdue renewals")
	var afterAt time.Time
	afterID := uuid.Nil
	for {
		rows, err := d.Gen(ctx).ListOverdueRenewals(ctx, gen.ListOverdueRenewalsParams{
			MerchantID: mid, NmiOverdueBefore: cutoffs.nmi, OverdueBefore: cutoffs.other, AfterDueAt: afterAt, AfterID: afterID, RowLimit: subscriptions.DueDunningBatch,
		})
		if err != nil {
			return errors.Join(failed.Err(), err)
		}
		for _, row := range rows {
			if !readable(row.PspID) {
				continue
			}
			failed.Add(row.ID.String(), fn(row))
		}
		if len(rows) < subscriptions.DueDunningBatch {
			return failed.Err()
		}
		last := rows[len(rows)-1]
		afterAt, afterID = *last.CurrentPeriodEndsAt, last.ID
	}
}

// readerArming is psp's reader arming, read. Zero Readers arms every PSP.
func (w *DunningWorker) readerArming(ctx context.Context, mid, psp uuid.UUID) reconcile.PSPArming {
	if w.Readers == nil {
		return reconcile.PSPArmed
	}
	_, _, arming := w.Readers.ArmPSP(ctx, billing.MerchantID(mid), psp)
	return arming
}

// pspReadable reports whether psp's reader arms. One that cannot goes stale:
// what OpenRails knows of it stops at its last evidence, and its renewals are
// not overdue. Configuration that could not be read is asked again next pass.
func (w *DunningWorker) pspReadable(ctx context.Context, mid, psp uuid.UUID) bool {
	switch w.readerArming(ctx, mid, psp) {
	case reconcile.PSPArmed:
		return true
	case reconcile.PSPUnarmed:
		if err := reconcile.RecordPSPRead(ctx, w.DB, mid, psp, w.now(), reconcile.ErrPSPNotArmed); err != nil {
			w.Log.WarnContext(ctx, "overdue renewals: could not record the unreadable PSP", logx.Err(err), "psp_id", psp)
		}
	}
	return false
}

// dunningNoted is each standing dunning state this process logged: a state
// every hourly pass meets again logs once, and again when it changes.
var dunningNoted logx.States

// dunningKey is one merchant's or subscription's standing state.
type dunningKey struct {
	id   uuid.UUID
	what string
}

// noteOnce logs msg at level the first time key is in state, Debug after.
func (w *DunningWorker) noteOnce(ctx context.Context, key dunningKey, state string, level slog.Level, msg string, args ...any) {
	if !dunningNoted.Changed(key, state) {
		level = slog.LevelDebug
	}
	w.Log.Log(ctx, level, msg, args...)
}

// DuePassRefused is the renewal.stalled subject of subscriptions the due
// pass could not process, an item each.
const DuePassRefused = incidents.RenewalRefused

// recordSubscriptionOutcome raises or clears the subscription's due-pass
// refusal. Only a failure to record it is an error of the pass.
func (w *DunningWorker) recordSubscriptionOutcome(ctx context.Context, sub *models.Subscription, processErr error) error {
	q := w.DB.Gen(ctx)
	if processErr == nil {
		dunningNoted.Clear(dunningKey{sub.ID, "refused"})
		_, err := incidents.ClearSubject(ctx, q, sub.MerchantID, incidents.RenewalStalled, DuePassRefused, sub.ID.String())
		return err
	}
	w.noteOnce(ctx, dunningKey{sub.ID, "refused"}, apperr.Cause(processErr), slog.LevelError, "Dunning: subscription refused; recorded for review, the pass continues", logx.Err(processErr), "subscription_id", sub.ID)
	evidence, _ := json.Marshal(map[string]any{"subscription_id": sub.ID, "collection_policy": sub.CollectionPolicy, "rail": sub.Rail, "status": sub.Status, "error": processErr.Error()})
	action := fmt.Sprintf("the scheduled due pass could not renew or retry subscription %s (%s). It retries every pass; until the cause is fixed nothing is charged. A renewal past its grace waits for a person to charge it from now or end it: %s", sub.ID, sub.CollectionPolicy, processErr.Error())
	_, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: sub.MerchantID, Type: incidents.RenewalStalled, Subject: DuePassRefused,
		Action: action, Evidence: evidence}, incidents.Item{Key: sub.ID.String(), Body: evidence})
	return err
}

// DueKind is the due pass's step for one due subscription.
type DueKind string

const (
	// DueEnd ends it (DueStep.End): its wait or its case is over.
	DueEnd DueKind = "end"
	// DueAskPastGrace asks the provider about a provider-billed row whose
	// grace ended unanswered: it moves to unverified, access kept.
	DueAskPastGrace DueKind = "ask_past_grace"
	// DueEngineCollection admits an engine renewal or retry to collection.
	DueEngineCollection DueKind = "engine_collection"
	// DueManualRebill queues an NMI schedule's recovery charge.
	DueManualRebill DueKind = "manual_rebill"
	// DuePassOverNearNextBill gives up on collecting a missed NMI renewal
	// period when NMI's next scheduled rebill is within 72 hours, returning
	// the subscription to active without ending it or revoking access.
	DuePassOverNearNextBill DueKind = "pass_over_near_next_bill"
	// DueStale skips a charge older than the dunning window: the row moves
	// to unverified for a provider read, access kept.
	DueStale DueKind = "stale"
	// DueUnusableMethod parks a row whose stored card refs cannot be
	// charged as unverified: OpenRails' data, not a decline.
	DueUnusableMethod DueKind = "unusable_method"
	// DueUnknownCycle refuses a charge on a price with no billing cycle.
	DueUnknownCycle DueKind = "unknown_cycle"
	// DueAwaitCard opens the renewal invoice of an engine renewal whose card
	// cannot be charged, waiting for one (a paid enrollment whose card was
	// not stored).
	DueAwaitCard DueKind = "await_card"
	// DueSkip leaves the row as it is (DueStep.Reason); it is due again at
	// the next pass.
	DueSkip DueKind = "skip"
)

// DueStep is the due pass's decision on one due subscription.
type DueStep struct {
	Kind DueKind
	// End is the end a DueEnd step applies; DueAt is when it became due (zero
	// when immediate).
	End   subscriptions.DueEnd
	DueAt time.Time
	// Reason says why a DueSkip step leaves the row; Info marks one the pass
	// expects (a provider bills it itself).
	Reason string
	Info   bool
	// PeriodEnd and Window are a DueStale step's missed rebill and window.
	PeriodEnd time.Time
	Window    time.Duration
	// NextBillingAt is a DuePassOverNearNextBill step's upcoming NMI rebill.
	NextBillingAt time.Time
	// Cycle is a DueUnknownCycle step's error.
	Cycle error
	// Resumed marks a resumed case's step: its charges draw on the
	// merchant's daily budget.
	Resumed bool
}

// PlanDue decides the pass's step for one due subscription at now, reading
// through d and writing nothing. DueEnd executes directly in an atomic
// Postgres transaction (without waiting on writes=readonly or
// destructive_armed=false), while any follow-up external provider_cancel is
// enqueued and gated in billing.actions.
func (w *DunningWorker) PlanDue(ctx context.Context, d *db.DB, sub *models.Subscription, limited bool, now time.Time) (DueStep, error) {
	end := func(e subscriptions.DueEnd, dueAt *time.Time) DueStep {
		step := DueStep{Kind: DueEnd, End: e}
		if dueAt != nil {
			step.DueAt = dueAt.UTC()
		}
		return step
	}
	c, hasCase, err := subscriptions.CaseFor(ctx, d, sub)
	if err != nil {
		return DueStep{}, err
	}
	if hasCase && c.Wait != collection.WaitNone && c.EndsAt != nil && !c.EndsAt.After(now) {
		switch c.Wait {
		case collection.WaitAdvice:
			// The network's advice allowed no retry before the next renewal:
			// the case ends there.
			return end(subscriptions.EndAdviceDeferred, c.EndsAt), nil
		case collection.WaitPaymentMethod:
			// The wait for a new card outlived its dunning window.
			return end(subscriptions.EndAwaitingMethod, c.EndsAt), nil
		case collection.WaitHeld:
			return end(subscriptions.EndHeldOutcome, c.EndsAt), nil
		case collection.WaitProvider:
			// NMI's own next charge was due and no read said renewed or
			// canceled: ask it.
			return DueStep{Kind: DueAskPastGrace}, nil
		}
	}
	if !hasCase && sub.CollectionPolicy == models.CollectionPolicyEngine && sub.Status == models.StatusPastDue {
		return DueStep{Kind: DueAwaitCard}, nil
	}
	if hasCase && sub.Status == models.StatusPastDue && c.NextAttemptAt != nil && !c.NextAttemptAt.After(now) {
		// A retry is due: under a lowered policy a case its charged declines
		// already spend ends now, uncharged.
		policy, err := subscriptions.DunningPolicy(ctx, d)
		if err != nil {
			return DueStep{}, err
		}
		if spent, err := c.Spent(policy); err == nil && spent {
			return end(subscriptions.EndPolicySpent, c.NextAttemptAt), nil
		}
	}
	if sub.CollectionPolicy == models.CollectionPolicyEngine {
		if w.EngineCollections == nil {
			return DueStep{Kind: DueSkip, Reason: "engine collections are not wired"}, nil
		}
		return DueStep{Kind: DueEngineCollection}, nil
	}
	if !hasCase {
		return DueStep{Kind: DueSkip, Reason: "past_due NMI schedule has no renewal invoice to dun"}, nil
	}
	ctx = db.WithPSPID(ctx, sub.PspID)
	railName := resolveSubscriptionRail(sub)
	if sub.CurrentPeriodEndsAt == nil || sub.CurrentPeriodEndsAt.IsZero() {
		return DueStep{Kind: DueSkip, Reason: "past_due subscription has no current period end; skipping rebill"}, nil
	}
	periodEnd := sub.CurrentPeriodEndsAt.UTC()
	// Charges are attempted only within the window derived from the price's
	// billing cycle: an older rebill (e.g. a months-stale legacy import) is
	// never surprise-charged by a catch-up run. Expiry skips the charge and
	// parks the row as `unverified` (access intact, out of the dunning queue)
	// for a targeted provider read. A lapsed date alone gives no evidence of
	// whether NMI renewed or ended the subscription. The case's cycle is its
	// renewal invoice's period, its policy the merchant's current one.
	policy, err := subscriptions.DunningPolicy(ctx, d)
	if err != nil {
		return DueStep{}, err
	}
	window, err := policy.Window(c.CycleHours())
	if err != nil {
		// Fail closed: no charge on a guessed cadence; the operator decides.
		return DueStep{Kind: DueUnknownCycle, Cycle: err}, nil
	}
	if sub.CollectionPolicy == models.CollectionPolicyNMISchedule && !subscriptionProviderAutoBilled(railName, sub) {
		nextBillingAt, err := subscriptions.NMINextBillingAt(ctx, d, sub, periodEnd, c.PeriodEnd)
		if err != nil {
			return DueStep{}, err
		}
		if !nextBillingAt.IsZero() && nextBillingAt.After(periodEnd) && collection.WithinNMIDunningCutoff(now, nextBillingAt) && !now.UTC().After(nextBillingAt.Add(reconcile.NMIRebillDeadline)) {
			return DueStep{Kind: DuePassOverNearNextBill, NextBillingAt: nextBillingAt}, nil
		}
	}
	caseEnd, err := c.End(policy)
	if err != nil {
		return DueStep{}, err
	}
	if now.UTC().After(caseEnd) {
		return DueStep{Kind: DueStale, PeriodEnd: periodEnd, Window: window}, nil
	}
	// The provider charges a provider-auto-billed subscription itself: never
	// manual-rebill it.
	if subscriptionProviderAutoBilled(railName, sub) {
		return DueStep{Kind: DueSkip, Info: true, Reason: "provider-auto-billed (vault-less) subscription; skipping rebill, awaiting provider-pull reconciliation"}, nil
	}
	if !w.storeArmsNMI(ctx, sub) {
		return DueStep{Kind: DueSkip, Reason: "NMI rail is not armed for this merchant; skipping"}, nil
	}
	if !limited {
		if pm := sub.PaymentMethod; pm == nil || pm.RailCustomerRef == "" || pm.RailMethodRef == "" {
			return DueStep{Kind: DueUnusableMethod}, nil
		}
	}
	return DueStep{Kind: DueManualRebill, Resumed: c.ResumedAt != nil}, nil
}

// nmiStep reports a step of an NMI schedule's recovery, taken with its PSP
// pinned.
func nmiStep(kind DueKind) bool {
	switch kind {
	case DueEnd, DueAskPastGrace, DueEngineCollection:
		return false
	}
	return true
}

// processSubscription takes one due subscription's next step. A resumed
// case's charge is taken only from its merchant's budget (budgeted).
func (w *DunningWorker) processSubscription(
	ctx context.Context,
	sub *models.Subscription,
	lifecycle *subscriptions.SubscriptionLifecycleService,
	readOnly, materialize, budgeted bool,
) (dunningOutcome, error) {
	step, err := w.PlanDue(ctx, w.DB, sub, materialize, w.now())
	if err != nil {
		return dunningOutcomeRefused, err
	}
	if step.Kind == DueManualRebill && step.Resumed && !budgeted {
		return dunningOutcomeSettled, nil // resumedPass took it, or moved it to the next budget day
	}
	logEntry := w.Log.With("subscription_id", sub.ID)
	if nmiStep(step.Kind) {
		ctx = db.WithPSPID(ctx, sub.PspID)
	}
	switch step.Kind {
	case DueEnd:
		return w.applySubscriptionEnd(ctx, lifecycle, sub, step.End)
	case DueAskPastGrace:
		if _, err := lifecycle.AskProviderPastGrace(ctx, w.DB, sub, w.now()); err != nil {
			return dunningOutcomeFailed, err
		}
		return dunningOutcomeWindowExpired, nil
	case DueEngineCollection:
		return w.admitEngineCollection(ctx, sub, lifecycle, readOnly, materialize)
	case DuePassOverNearNextBill:
		passedOver, err := lifecycle.PassOverNMIDunningNearNextBill(ctx, w.DB, sub)
		if err != nil {
			return dunningOutcomeFailed, err
		}
		if passedOver {
			logEntry.InfoContext(ctx, "Dunning: NMI next scheduled rebill is within 72h; gave up on missed period without ending subscription or revoking access", "next_billing_at", step.NextBillingAt)
		}
		return dunningOutcomeSettled, nil
	case DueAwaitCard:
		if readOnly || materialize {
			return dunningOutcomeRefused, nil
		}
		return w.awaitCard(ctx, sub, lifecycle, "payment_method_unusable")
	case DueSkip:
		// A skip is a standing state of the merchant: logged once per reason.
		level := slog.LevelWarn
		if step.Info {
			level = slog.LevelInfo
		}
		w.noteOnce(ctx, dunningKey{sub.MerchantID, "skip"}, step.Reason, level, "Dunning: "+step.Reason, "rail", sub.Rail, "subscription_id", sub.ID)
		return dunningOutcomeRefused, nil
	case DueUnknownCycle:
		w.noteOnce(ctx, dunningKey{sub.ID, "cycle"}, apperr.Cause(step.Cycle), slog.LevelError, "Dunning: subscription has no billing cycle; refusing to rebill", logx.Err(step.Cycle), "subscription_id", sub.ID, "price_id", sub.PriceID)
		if ferr := collection.RecordUnknownCycle(ctx, w.DB.Gen(ctx), sub.MerchantID, sub.ID.String(), "subscription", step.Cycle); ferr != nil {
			return dunningOutcomeRefused, errors.Join(step.Cycle, ferr)
		}
		return dunningOutcomeRefused, nil
	case DueStale:
		return w.parkStaleSubscription(ctx, logEntry, sub, lifecycle, step.PeriodEnd, step.Window)
	case DueUnusableMethod:
		methodErr := fmt.Errorf("local payment method unusable for rebill (payment_method_present=%t, rail=%s)", sub.PaymentMethod != nil, sub.Rail)
		if readOnly {
			return dunningOutcomeRefused, methodErr
		}
		if err := lifecycle.ApplyLocalUnknown(ctx, w.DB, sub); err != nil {
			logEntry.ErrorContext(ctx, "Dunning: failed to park subscription with unusable payment method", logx.Err(err))
			return dunningOutcomeFailed, fmt.Errorf("park subscription with unusable payment method: %w", err)
		}
		logEntry.ErrorContext(ctx, "Dunning: local payment-method data unusable for rebill (OUR row, not a provider decline); subscription PARKED as unknown — no attempt counted, no cancellation, no provider delete. Operator: reconcile the vault refs", "payment_method_present", sub.PaymentMethod != nil, "rail", sub.Rail)
		return dunningOutcomeFailed, methodErr
	}
	return w.enqueueManualRebill(ctx, logEntry, sub, lifecycle, materialize)
}

// applySubscriptionEnd executes a due local subscription ending directly in an
// atomic Postgres transaction (subscription row lock, premise re-check,
// stale-record guard, lifecycle transition, product_access recomputation, and
// enqueuing any follow-up external provider_cancel in billing.actions). Local
// endings execute regardless of writes=readonly or destructive_armed=false.
func (w *DunningWorker) applySubscriptionEnd(
	ctx context.Context,
	lifecycle *subscriptions.SubscriptionLifecycleService,
	sub *models.Subscription,
	e subscriptions.DueEnd,
) (dunningOutcome, error) {
	applied, err := lifecycle.ApplyDueEnd(ctx, w.DB, sub.ID, e)
	if err != nil {
		if errors.Is(err, subscriptions.ErrRecordStale) {
			return dunningOutcomeRefused, nil
		}
		return dunningOutcomeFailed, err
	}
	if !applied {
		return dunningOutcomeSettled, nil
	}
	return dunningOutcomeWindowExpired, nil
}

// resumedPass takes one page of the merchant's resumed cases due an attempt
// (renewals missed while OpenRails was not collecting), in budget order
// (ListDueResumedSubscriptions), while the day's budget of resumed attempts
// lasts (merchant setting resumed_attempts_per_day; the day is UTC). A charge
// the budget cannot take moves to the next budget day: the case's window
// runs from its attempt, so the budget delays it but never shortens it. Any
// other step (an end, a stale park) is taken whatever the budget. The count
// is read and spent by one run at a time: resumedPass runs only in the
// merchant's due run (DueMerchant), which runs one at a time per merchant
// across every replica (MerchantDueWorker).
func (w *DunningWorker) resumedPass(ctx context.Context, lifecycle *subscriptions.SubscriptionLifecycleService, readOnly, materialize bool, now time.Time) error {
	rows, err := subscriptions.NewSubscriptionRepo(w.DB).ListDueResumedSubscriptions(ctx, now)
	if err != nil || len(rows) == 0 {
		return err
	}
	budget, err := subscriptions.ResumedAttemptsPerDay(ctx, w.DB)
	if err != nil {
		return err
	}
	used, err := w.DB.Gen(ctx).CountResumedAttempts(ctx, gen.CountResumedAttemptsParams{MerchantID: rows[0].MerchantID, OriginReason: intents.ResumedRecoveryReason(now)})
	if err != nil {
		return err
	}
	tomorrow := now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	failed := apperr.NewTally("resumed subscriptions")
	deferred := 0
	for i := range rows {
		sub := &rows[i]
		if int(used) >= budget {
			if step, err := w.PlanDue(ctx, w.DB, sub, materialize, now); err == nil && step.Kind == DueManualRebill {
				if !readOnly && !materialize {
					failed.Add(sub.ID.String(), lifecycle.DeferResumedAttempt(ctx, w.DB, sub, tomorrow))
					deferred++
				}
				continue
			}
		}
		outcome, processErr := w.processSubscription(ctx, sub, lifecycle, readOnly, materialize, true)
		if err := w.recordSubscriptionOutcome(ctx, sub, processErr); err != nil {
			failed.Add(sub.ID.String(), fmt.Errorf("record outcome: %w", err))
		}
		if outcome == dunningOutcomeMaterialized {
			used++
		}
	}
	if deferred > 0 {
		w.noteOnce(ctx, dunningKey{rows[0].MerchantID, "budget"}, tomorrow.Format(time.DateOnly), slog.LevelInfo, "Dunning: the day's budget of resumed attempts is spent; the rest wait for the next budget day", "budget", budget, "deferred", deferred, "next_day", tomorrow)
	}
	return failed.Err()
}

// admitEngineCollection admits a due engine renewal or retry to collection.
func (w *DunningWorker) admitEngineCollection(ctx context.Context, sub *models.Subscription, lifecycle *subscriptions.SubscriptionLifecycleService, readOnly, materialize bool) (dunningOutcome, error) {
	_, err := w.EngineCollections.AdmitDueSubscriptionCollection(ctx, sub.ID, w.now())
	if errors.Is(err, subscriptions.ErrRenewalHeldByUpgrade) {
		return dunningOutcomeRefused, nil
	}
	if errors.Is(err, checkout.ErrEngineMethodUnusable) {
		if readOnly || materialize {
			return dunningOutcomeRefused, nil
		}
		// Only the member can fix this: their renewal is an open invoice
		// they pay with a usable card, on the dunning clock, under the
		// merchant's dunning access policy.
		w.Log.WarnContext(ctx, "renewal: the payment method cannot be charged; the member pays the renewal invoice", logx.Err(err), "subscription_id", sub.ID)
		code := "payment_method_unusable"
		if errors.Is(err, payments.ErrAgreementRequired) {
			code = payments.AgreementRequiredCode
		}
		return w.awaitCard(ctx, sub, lifecycle, code)
	}
	if errors.Is(err, checkout.ErrEngineCollectionNotDue) || errors.Is(err, checkout.ErrEngineCollectionSettledZero) {
		// Settled by another writer after this pass read it, settled inline at
		// zero total under a recurring discount, or operator-discarded for this
		// period: nothing to enqueue now.
		return dunningOutcomeSettled, nil
	}
	return dunningOutcomeMaterialized, err
}

// awaitCard opens the due renewal invoice of an engine member whose card
// cannot be charged, waiting for one: the case's deadline is its window's
// end. The invoice opens first: no case runs without it.
func (w *DunningWorker) awaitCard(ctx context.Context, sub *models.Subscription, lifecycle *subscriptions.SubscriptionLifecycleService, code string) (dunningOutcome, error) {
	if err := w.EngineCollections.OpenDueRenewalInvoice(ctx, sub.ID, w.now()); err != nil {
		return dunningOutcomeFailed, fmt.Errorf("open the renewal invoice: %w", err)
	}
	reason := "payment_method_unusable"
	if err := lifecycle.FailMembership(ctx, &subscriptions.FailMembershipParams{Rail: sub.Rail, SubscriptionID: &sub.ID, FailureID: subscriptions.RenewalFailureID(sub, reason),
		FailureReason: &reason, FailureCode: &code, Decline: decline.FixPaymentMethod}); err != nil {
		return dunningOutcomeFailed, fmt.Errorf("await a payment method: %w", err)
	}
	return dunningOutcomeFailed, nil
}

// enqueueManualRebill queues an NMI schedule's recovery charge into
// billing.actions for its own job to run (parked on hold.controls under
// readonly or limited write postures, with zero provider writes).
func (w *DunningWorker) enqueueManualRebill(ctx context.Context, logEntry *slog.Logger, sub *models.Subscription, lifecycle *subscriptions.SubscriptionLifecycleService, materialize bool) (dunningOutcome, error) {
	intent, err := intents.EnqueueScheduledManualRebill(ctx, w.DB, w.Clock, sub.ID)
	if errors.Is(err, payments.ErrMandateMissing) && sub.CollectionPolicy == models.CollectionPolicyNMISchedule {
		// Imported Phase-1-deferred NMI subscriptions may have settled payments
		// before their recurring mandate row was materialized. Hydrate from
		// billing.payments on demand and retry admission once before parking.
		if hydrateErr := w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return reconcile.ReadRecurringAgreement(ctx, w.DB.NewWithPgxTx(tx), sub.ID, nil, w.now())
		}); hydrateErr != nil {
			if !errors.Is(hydrateErr, reconcile.ErrAgreementConflict) {
				logEntry.WarnContext(ctx, "Dunning: on-demand recurring mandate hydration failed", logx.Err(hydrateErr))
			}
		} else {
			intent, err = intents.EnqueueScheduledManualRebill(ctx, w.DB, w.Clock, sub.ID)
		}
	}
	if errors.Is(err, intents.ErrRebillNearNextBill) {
		if _, perr := lifecycle.PassOverNMIDunningNearNextBill(ctx, w.DB, sub); perr != nil {
			return dunningOutcomeFailed, perr
		}
		return dunningOutcomeSettled, nil
	}
	if errors.Is(err, payments.ErrMandateMissing) && sub.CollectionPolicy == models.CollectionPolicyNMISchedule {
		// Never pause a working provider-owned NMI schedule or start
		// awaiting_method termination solely because a local mandate row has
		// not been hydrated yet (e.g. history backfill still catching up).
		// Once the PSP is caught up, surface renewal.stalled instead of
		// silently looping forever.
		w.noteOnce(ctx, dunningKey{sub.ID, "mandate_missing"}, "missing", slog.LevelWarn, "Dunning: local recurring mandate not yet hydrated for NMI schedule; skipping rebill without pausing schedule", logx.Err(err), "subscription_id", sub.ID)
		if w.pspCaughtUp(ctx, sub.MerchantID, sub.PspID) {
			return dunningOutcomeRefused, err
		}
		return dunningOutcomeRefused, nil
	}
	if errors.Is(err, payments.ErrAgreementRequired) {
		// Only the member can fix an explicitly revoked/reconsent mandate: wait
		// for a card they agree to and stage nmi_schedule_pause into the outbox
		// (where the executor parks it on hold.controls under readonly/limited).
		reason, code := "payment_method_unusable", payments.AgreementRequiredCode
		if err := lifecycle.FailMembership(ctx, &subscriptions.FailMembershipParams{Rail: sub.Rail, SubscriptionID: &sub.ID, FailureID: subscriptions.RenewalFailureID(sub, reason),
			FailureReason: &reason, FailureCode: &code, Decline: decline.FixPaymentMethod}); err != nil {
			return dunningOutcomeFailed, fmt.Errorf("await a payment method: %w", err)
		}
		return dunningOutcomeFailed, nil
	}
	if errors.Is(err, intents.ErrRebillNotRetryable) || errors.Is(err, intents.ErrRebillInProgress) {
		w.noteOnce(ctx, dunningKey{sub.ID, "attempt"}, apperr.Cause(err), slog.LevelWarn, "Dunning: subscription has no admissible recurring attempt", logx.Err(err), "subscription_id", sub.ID)
		return dunningOutcomeRefused, nil
	}
	if err != nil {
		w.noteOnce(ctx, dunningKey{sub.ID, "attempt"}, apperr.Cause(err), slog.LevelWarn, "Dunning: subscription has no admissible recurring attempt", logx.Err(err), "subscription_id", sub.ID)
		return dunningOutcomeRefused, err
	}
	if materialize {
		logEntry.DebugContext(ctx, "Dunning: accepted intent is parked until provider writes are enabled", "intent_id", intent.ID)
	}
	return dunningOutcomeMaterialized, nil
}

// pspCaughtUp reports whether pspID has completed initial catch-up and is not
// currently stale.
func (w *DunningWorker) pspCaughtUp(ctx context.Context, merchantID, pspID uuid.UUID) bool {
	rows, err := w.DB.Gen(ctx).ListPSPFreshness(ctx, gen.ListPSPFreshnessParams{
		MerchantID: merchantID,
		PspID:      &pspID,
	})
	if err != nil {
		return false
	}
	for _, f := range rows {
		if f.PspID == pspID {
			return f.StaleSince == nil && f.CaughtUpAt != nil
		}
	}
	return false
}

// parkStaleSubscription skips the charge of a past_due subscription whose
// missed rebill is older than the dunning window. The unverified transition
// queues a read of the subscription, keeping the customer's access while the
// provider result is unknown.
func (w *DunningWorker) parkStaleSubscription(
	ctx context.Context,
	logEntry *slog.Logger,
	sub *models.Subscription,
	lifecycle *subscriptions.SubscriptionLifecycleService,
	periodEnd time.Time,
	window time.Duration,
) (dunningOutcome, error) {
	if err := lifecycle.ApplyLocalUnknown(ctx, w.DB, sub); err != nil {
		logEntry.ErrorContext(ctx, "Dunning: failed to park stale subscription as unknown", logx.Err(err))
		return dunningOutcomeFailed, err
	}
	logEntry.WarnContext(ctx, "Dunning: rebill is older than the staleness window; charge skipped and subscription PARKED as unknown (access intact) for provider verification", "period_end", periodEnd, "window", cadence.FormatDuration(window))
	return dunningOutcomeWindowExpired, nil
}

// subscriptionProviderAutoBilled reports whether the provider bills this
// subscription itself, so OpenRails must not manual-rebill or terminate it
// (see rails.Descriptor.AutoBilled).
func subscriptionProviderAutoBilled(rail string, sub *models.Subscription) bool {
	return rails.AutoBilled(models.Rail(rail), sub)
}

func resolveSubscriptionRail(sub *models.Subscription) string {
	if sub == nil {
		return ""
	}

	if p := normalizeRail(sub.Rail); p != "" {
		return p
	}
	if sub.PaymentMethod != nil {
		if p := normalizeRail(sub.PaymentMethod.Rail); p != "" {
			return p
		}
	}
	return ""
}

func normalizeRail(value interface{}) string {
	switch v := value.(type) {
	case *string:
		if v == nil {
			return ""
		}
		return normalizeRail(*v)
	case string:
		return normalize.Lower(v)
	case models.Rail:
		// models.Rail does not match `case string` in a type switch; without
		// this case every subscription resolves to no rail and is never
		// rebilled.
		return normalize.Lower(string(v))
	default:
		return ""
	}
}
