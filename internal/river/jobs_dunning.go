package riverjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/money"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/cadence"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

const (
	QueueBilling = "billing"
	KindDunning  = "openrails.dunning"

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
	DB *db.DB
	// Leases holds each merchant's due lease; nil is DB.
	Leases *db.DB
	Config *billing.Config
	Clock  clockwork.Clock
	// NMIResolver arms store-scoped NMI clients per merchant. Consulted at the
	// charge gate; the rebill handler re-resolves at charge time.
	NMIResolver railresolve.NMIClientResolver
	// EngineCollections admits stored engine obligations; the existing
	// provider-intent fleet performs the accepted charge and receipt recovery.
	EngineCollections *money.MoneyService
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
	if w.NMIResolver == nil {
		return false
	}
	_, ok, err := w.NMIResolver.ResolveNMIClient(ctx, sub.MerchantID, &sub.PspID)
	return ok || err != nil
}

// now returns the current time from the worker's clock
func (w *DunningWorker) now() time.Time {
	if w.Clock != nil {
		return w.Clock.Now()
	}
	return time.Now()
}

// Pass runs the due work, queues the catch-up of each stale PSP, then asks
// the provider about overdue renewals of the PSPs that are not stale.
func (w *DunningWorker) Pass(ctx context.Context) error {
	now := w.now().UTC()
	return errors.Join(w.due(ctx), queueCatchUps(ctx, w.DB, now), w.overdueRenewals(ctx, now))
}

func (w *DunningWorker) due(ctx context.Context) error {
	// Charges fire only under a merchant's full write posture. Under limited
	// the scan still materializes its decisions: stale subscriptions park as
	// unknown and in-window charges enqueue as parked system-origin intents,
	// visible in `openrails intents`. Nothing on this path cancels without a
	// charge. Readonly (an exported or restored merchant, a copied book) only
	// observes.
	if w.NMIResolver == nil && w.EngineCollections == nil {
		w.Log.WarnContext(ctx, "NMI client resolver not configured; skipping dunning run")
		return nil
	}

	// Merchants with due work come from the dunning work queue (ids only); the
	// scan and charge run inside each merchant's scope. w.now(), not SQL NOW(),
	// so tests can mock time. A merchant whose rebills are held has its retries
	// and engine renewals unselected: they wait, untouched, until the release.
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

	run := w.newDueRun(now)
	merchantsFailed := failures.New("merchants")
	for _, mid := range merchantIDs {
		// A merchant's due run a change of its controls queued, holding its
		// lease, reads after that change: it does this merchant's work.
		if err := run.merchant(ctx, mid); err != nil && !errors.Is(err, errDueBusy) {
			// One merchant's failure must not abort the rest of the run.
			w.Log.ErrorContext(ctx, "Dunning: merchant pass failed; continuing", logx.Err(err), "merchant_id", mid.String())
			merchantsFailed.Add(mid.String(), err)
		}
	}
	run.report(ctx, len(merchantIDs))
	return merchantsFailed.Err()
}

// errDueBusy is a merchant's due work another run holds the lease on.
var errDueBusy = errors.New("the merchant's due work is running")

// DueMerchant runs one merchant's due work now, as the pass would: what a
// released control held (its rebills, writes or destructive arming) does not
// wait for the hour. errDueBusy while another run holds the merchant.
func (w *DunningWorker) DueMerchant(ctx context.Context, mid uuid.UUID) error {
	if w.NMIResolver == nil && w.EngineCollections == nil {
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
	notifSvc := subscriptions.NewNotificationService(w.DB)
	paymentSvc := payments.NewPaymentService(w.DB, w.Clock)
	lifecycle := subscriptions.NewSubscriptionLifecycleService(w.DB, productSvc, priceSvc, entitlementSvc, notifSvc, paymentSvc, w.Clock)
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

// merchant runs mid's due work, in its scope, under its due lease: one run of
// a merchant's due work at a time. errDueBusy while another holds it.
func (r *dueRun) merchant(ctx context.Context, mid uuid.UUID) error {
	w, lifecycle, nmiRails, includeEngine, now := r.w, r.lifecycle, r.nmiRails, r.includeEngine, r.now
	leases := w.Leases
	if leases == nil {
		leases = w.DB
	}
	lease, err := leases.TryDueLease(ctx, mid, db.RunLeaseTTL)
	if err != nil {
		return fmt.Errorf("due lease: %w", err)
	}
	if lease == nil {
		return errDueBusy
	}
	defer lease.Release()
	ctx = lease.Context()
	merchantID := billing.MerchantID(mid)
	// The pin AND the proof it took: every read and write below runs under
	// this merchant's openrails.merchant_id, exactly as a request would.
	return w.DB.RunInMerchantScope(ctx, merchantID, "dunning pass", func(mctx context.Context) error {
		repo := subscriptions.NewSubscriptionRepo(w.DB)
		dueSubscriptions, err := repo.ListDueDunningSubscriptions(mctx, nmiRails, now, includeEngine, nil)
		if err != nil {
			return fmt.Errorf("query due subscriptions: %w", err)
		}
		if len(dueSubscriptions) == 0 {
			return nil
		}
		posture := controls.View{DB: w.DB}.Posture(mctx, mid)
		if posture.ReadOnly() {
			r.total += len(dueSubscriptions)
			w.noteOnce(mctx, dunningKey{merchantID.UUID(), "posture"}, "readonly: "+posture.Reason, slog.LevelWarn, "Readonly: dunning observes due subscriptions only (no charges, no cancellations, no intents)", "count", len(dueSubscriptions), "reason", posture.Reason)
			return nil
		}
		materialize := posture.Limited()
		if materialize {
			w.noteOnce(mctx, dunningKey{merchantID.UUID(), "posture"}, "limited: "+posture.Reason, slog.LevelWarn, "Limited: dunning materializes decisions — stale subscriptions park as unknown, charge intents enqueue parked", "reason", posture.Reason)
		} else {
			dunningNoted.Clear(dunningKey{merchantID.UUID(), "posture"})
		}

		failed := failures.New("subscriptions")
		// Resumed cases charge first, in budget order, while the day's
		// budget lasts; the main pages below leave their charges alone.
		failed.Add("resumed cases", w.resumedPass(mctx, lifecycle, materialize, now))
		// Page by (due instant, id): a row this pass leaves due is behind
		// the cursor, so it never hides later due work.
		for len(dueSubscriptions) > 0 {
			r.total += len(dueSubscriptions)
			w.Log.DebugContext(mctx, "Dunning: processing due subscriptions", "count", len(dueSubscriptions), "merchant_id", merchantID.String())
			for _, sub := range dueSubscriptions {
				outcome, processErr := w.processSubscription(mctx, &sub, lifecycle, materialize, false)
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
			cursor := subscriptions.DueDunningCursorOf(&dueSubscriptions[len(dueSubscriptions)-1])
			if dueSubscriptions, err = repo.ListDueDunningSubscriptions(mctx, nmiRails, now, includeEngine, &cursor); err != nil {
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
// Stripe and CCBill. Only a renewal advances the period; a payment recorded
// since is none. A clock reading is not evidence, so it only asks the
// provider: the verifier reads the row at once. The row leaves the due set.
// A stale PSP's renewals are not overdue; a PSP found unreadable here goes
// stale and its rows wait.
func (w *DunningWorker) overdueRenewals(ctx context.Context, now time.Time) error {
	if w.Lifecycle == nil {
		return errors.New("overdue renewals: lifecycle not wired")
	}
	cutoffs := overdueCutoffs{nmi: now.Add(-reconcile.NMIRebillDeadline), other: now.Add(-reconcile.PeriodGrace)}
	postures := controls.View{DB: w.DB}
	failed := failures.New("merchants")
	after := uuid.Nil
	for {
		merchantIDs, err := w.DB.GenDirectory().ListOverdueRenewalMerchants(ctx, gen.ListOverdueRenewalMerchantsParams{
			NmiOverdueBefore: cutoffs.nmi, OverdueBefore: cutoffs.other, AfterMerchantID: after, MerchantLimit: dunningMerchantBatch,
		})
		if err != nil {
			return errors.Join(failed.Err(), fmt.Errorf("overdue renewals: list merchants: %w", err))
		}
		for _, mid := range merchantIDs {
			failed.Add(billing.MerchantID(mid).String(), w.DB.RunInMerchantScope(ctx, billing.MerchantID(mid), "overdue renewals", func(ctx context.Context) error {
				if p := postures.Posture(ctx, mid); p.ReadOnly() {
					return nil
				}
				return w.overdueMerchantRenewals(ctx, mid, cutoffs)
			}))
		}
		if len(merchantIDs) < dunningMerchantBatch {
			return failed.Err()
		}
		after = merchantIDs[len(merchantIDs)-1]
	}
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
		if _, err := w.Lifecycle.AskProviderOverdueRenewal(ctx, w.DB, row.ID, *row.CurrentPeriodEndsAt); err != nil {
			return fmt.Errorf("subscription %s: %w", row.ID, err)
		}
		return nil
	})
}

// PlanOverdueRenewals calls fn, reading through d and writing nothing, for
// each of mid's provider-billed renewals the pass would ask the provider
// about at now: its paid period ended before its rail's deadline, its PSP
// readable.
func (w *DunningWorker) PlanOverdueRenewals(ctx context.Context, d *db.DB, mid uuid.UUID, now time.Time, fn func(gen.ListOverdueRenewalsRow) error) error {
	cutoffs := overdueCutoffs{nmi: now.Add(-reconcile.NMIRebillDeadline), other: now.Add(-reconcile.PeriodGrace)}
	readable := map[uuid.UUID]bool{}
	return w.overdue(ctx, d, mid, cutoffs, func(psp uuid.UUID) bool {
		ok, seen := readable[psp]
		if !seen {
			ok = w.readerArming(ctx, mid, psp) == reconcile.PSPArmed
			readable[psp] = ok
		}
		return ok
	}, fn)
}

// overdue pages mid's overdue renewals at cutoffs, calling fn for each whose
// PSP is readable. One fn refuses never stops the others.
func (w *DunningWorker) overdue(ctx context.Context, d *db.DB, mid uuid.UUID, cutoffs overdueCutoffs, readable func(uuid.UUID) bool, fn func(gen.ListOverdueRenewalsRow) error) error {
	failed := failures.New("overdue renewals")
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
		if err := reconcile.RecordPSPRead(ctx, w.DB, mid, psp, w.now().UTC(), reconcile.ErrPSPNotArmed); err != nil {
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

// FindingDuePassRefused is a subscription the due pass could not process.
const FindingDuePassRefused = "life.due_pass.refused"

// recordSubscriptionOutcome raises or resolves the subscription's standing
// due-pass finding. Only a failure to record it is an error of the pass.
func (w *DunningWorker) recordSubscriptionOutcome(ctx context.Context, sub *models.Subscription, processErr error) error {
	q := w.DB.Gen(ctx)
	if processErr == nil {
		dunningNoted.Clear(dunningKey{sub.ID, "refused"})
		_, err := findings.Clear(ctx, q, sub.MerchantID, FindingDuePassRefused, sub.ID.String())
		return err
	}
	w.noteOnce(ctx, dunningKey{sub.ID, "refused"}, failures.Cause(processErr), slog.LevelError, "Dunning: subscription refused; recorded for review, the pass continues", logx.Err(processErr), "subscription_id", sub.ID)
	evidence, _ := json.Marshal(map[string]any{"subscription_id": sub.ID, "collection_policy": sub.CollectionPolicy, "rail": sub.Rail, "status": sub.Status, "error": processErr.Error()})
	action := fmt.Sprintf("the scheduled due pass could not renew or retry subscription %s (%s). It retries every pass; until the cause is fixed this member is neither charged nor extended: %s", sub.ID, sub.CollectionPolicy, processErr.Error())
	_, err := findings.Raise(ctx, q, findings.Observation{
		MerchantID: sub.MerchantID, FindingType: FindingDuePassRefused, SubjectKey: sub.ID.String(),
		Status: "requires_review", RecommendedAction: &action, Evidence: evidence,
	})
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
	// DueStale skips a charge older than the dunning window: the row moves
	// to unverified for a provider read, access kept.
	DueStale DueKind = "stale"
	// DueUnusableMethod parks a row whose stored card refs cannot be
	// charged as unverified: OpenRails' data, not a decline.
	DueUnusableMethod DueKind = "unusable_method"
	// DueUnknownCycle refuses a charge on a price with no billing cycle.
	DueUnknownCycle DueKind = "unknown_cycle"
	// DueSkip leaves the row as it is (DueStep.Reason); it is due again at
	// the next pass.
	DueSkip DueKind = "skip"
)

// DueStep is the due pass's decision on one due subscription.
type DueStep struct {
	Kind DueKind
	// End is the end a DueEnd step applies; Held is why it waits, empty when
	// it applies, and HeldBy the merchant's control that holds it (its writes
	// below full, its destructive actions disarmed).
	End    subscriptions.DueEnd
	Held   string
	HeldBy blocks.Cause
	// Reason says why a DueSkip step leaves the row; Info marks one the pass
	// expects (a provider bills it itself).
	Reason string
	Info   bool
	// PeriodEnd and Window are a DueStale step's missed rebill and window.
	PeriodEnd time.Time
	Window    time.Duration
	// Cycle is a DueUnknownCycle step's error.
	Cycle error
}

// PlanDue decides the pass's step for one due subscription at now, reading
// through d and writing nothing. limited is the merchant's write posture below
// full, under which no end applies.
func (w *DunningWorker) PlanDue(ctx context.Context, d *db.DB, sub *models.Subscription, limited bool, now time.Time) (DueStep, error) {
	end := func(e subscriptions.DueEnd) DueStep {
		step := DueStep{Kind: DueEnd, End: e}
		if limited {
			step.HeldBy, step.Held = blocks.MerchantLimited, "a limited write posture holds local terminal cancellations"
			return step
		}
		if gate := destructive.New(d).Check(ctx, sub.MerchantID); !gate.Allowed {
			step.Held = gate.Reason
			if c, err := controls.Load(ctx, d.Gen(ctx), sub.MerchantID); err == nil && !c.DestructiveArmed {
				step.HeldBy = blocks.MerchantDestructive
			}
		}
		return step
	}
	switch {
	case sub.AdviceDeferred():
		// The network's advice allowed no retry before the next renewal: the
		// case ends there.
		return end(subscriptions.EndAdviceDeferred), nil
	case sub.Status == models.StatusAwaitingMethod:
		// The wait for a new card outlived its dunning window.
		return end(subscriptions.EndAwaitingMethod), nil
	case sub.TerminalHeld():
		return end(subscriptions.EndHeldOutcome), nil
	case sub.Status == models.StatusPastDue && sub.NextRetryAt == nil && sub.CollectionPolicy != models.CollectionPolicyEngine:
		// Grace ended and the provider never said renewed or canceled: ask it.
		return DueStep{Kind: DueAskPastGrace}, nil
	case sub.CollectionPolicy == models.CollectionPolicyEngine:
		// The due query selects no engine renewal while rebills are held.
		if w.EngineCollections == nil {
			return DueStep{Kind: DueSkip, Reason: "engine collections are not wired"}, nil
		}
		return DueStep{Kind: DueEngineCollection}, nil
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
	// whether NMI renewed or ended the subscription.
	cycleHours := collection.BillingCycleHoursOf(sub.Price)
	if cycleHours <= 0 {
		if p, err := catalog.NewPriceService(d).GetByID(ctx, sub.PriceID); err == nil {
			cycleHours = collection.BillingCycleHoursOf(p)
		}
	}
	policy, err := subscriptions.CasePolicy(ctx, d, sub)
	if err != nil {
		return DueStep{}, err
	}
	window, err := policy.Window(cycleHours)
	if err != nil {
		// Fail closed: no charge on a guessed cadence; the operator decides.
		return DueStep{Kind: DueUnknownCycle, Cycle: err}, nil
	}
	caseEnd, err := subscriptions.CaseEnd(ctx, d, policy, sub, periodEnd, cycleHours)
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
	return DueStep{Kind: DueManualRebill}, nil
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
	materialize, budgeted bool,
) (dunningOutcome, error) {
	step, err := w.PlanDue(ctx, w.DB, sub, materialize, w.now())
	if err != nil {
		return dunningOutcomeRefused, err
	}
	if step.Kind == DueManualRebill && sub.ResumedAt != nil && !budgeted {
		return dunningOutcomeSettled, nil // resumedPass took it, or moved it to the next budget day
	}
	logEntry := w.Log.With("subscription_id", sub.ID)
	if nmiStep(step.Kind) {
		ctx = db.WithPSPID(ctx, sub.PspID)
	}
	switch step.Kind {
	case DueEnd:
		// A limited write posture never ends it locally; the operator sees
		// the held outcome.
		if _, err := lifecycle.EndDue(ctx, w.DB, sub, step.End, step.HeldBy, step.Held); err != nil {
			return dunningOutcomeFailed, err
		}
		if step.Held != "" {
			return dunningOutcomeRefused, nil
		}
		return dunningOutcomeWindowExpired, nil
	case DueAskPastGrace:
		if _, err := lifecycle.AskProviderPastGrace(ctx, w.DB, sub, w.now()); err != nil {
			return dunningOutcomeFailed, err
		}
		return dunningOutcomeWindowExpired, nil
	case DueEngineCollection:
		return w.admitEngineCollection(ctx, sub, lifecycle)
	case DueSkip:
		// A skip is a standing state of the merchant: logged once per reason.
		level := slog.LevelWarn
		if step.Info {
			level = slog.LevelInfo
		}
		w.noteOnce(ctx, dunningKey{sub.MerchantID, "skip"}, step.Reason, level, "Dunning: "+step.Reason, "rail", sub.Rail, "subscription_id", sub.ID)
		return dunningOutcomeRefused, nil
	case DueUnknownCycle:
		w.noteOnce(ctx, dunningKey{sub.ID, "cycle"}, failures.Cause(step.Cycle), slog.LevelError, "Dunning: subscription has no billing cycle; refusing to rebill", logx.Err(step.Cycle), "subscription_id", sub.ID, "price_id", sub.PriceID)
		if ferr := collection.RecordUnknownCycle(ctx, w.DB.Gen(ctx), sub.MerchantID, sub.ID.String(), "subscription", step.Cycle); ferr != nil {
			return dunningOutcomeRefused, errors.Join(step.Cycle, ferr)
		}
		return dunningOutcomeRefused, nil
	case DueStale:
		return w.parkStaleSubscription(ctx, logEntry, sub, lifecycle, step.PeriodEnd, step.Window), nil
	case DueUnusableMethod:
		if err := lifecycle.ApplyLocalUnknown(ctx, w.DB, sub); err != nil {
			logEntry.ErrorContext(ctx, "Dunning: failed to park subscription with unusable payment method", logx.Err(err))
			return dunningOutcomeFailed, nil
		}
		logEntry.ErrorContext(ctx, "Dunning: local payment-method data unusable for rebill (OUR row, not a provider decline); subscription PARKED as unknown — no attempt counted, no cancellation, no provider delete. Operator: reconcile the vault refs", "payment_method_present", sub.PaymentMethod != nil, "rail", sub.Rail)
		return dunningOutcomeFailed, nil
	}
	return w.enqueueManualRebill(ctx, logEntry, sub, lifecycle, materialize)
}

// resumedPass takes one page of the merchant's resumed cases due an attempt
// (renewals missed while OpenRails was not collecting), in budget order
// (ListDueResumedSubscriptions), while the day's budget of resumed attempts
// lasts (merchant setting resumed_attempts_per_day; the day is UTC). A charge
// the budget cannot take moves to the next budget day: the case's window
// runs from its attempt, so the budget delays it but never shortens it. Any
// other step (an end, a stale park) is taken whatever the budget.
func (w *DunningWorker) resumedPass(ctx context.Context, lifecycle *subscriptions.SubscriptionLifecycleService, materialize bool, now time.Time) error {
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
	failed := failures.New("resumed subscriptions")
	deferred := 0
	for i := range rows {
		sub := &rows[i]
		if int(used) >= budget {
			if step, err := w.PlanDue(ctx, w.DB, sub, materialize, now); err == nil && step.Kind == DueManualRebill {
				failed.Add(sub.ID.String(), lifecycle.DeferResumedAttempt(ctx, w.DB, sub, tomorrow))
				deferred++
				continue
			}
		}
		outcome, processErr := w.processSubscription(ctx, sub, lifecycle, materialize, true)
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
func (w *DunningWorker) admitEngineCollection(ctx context.Context, sub *models.Subscription, lifecycle *subscriptions.SubscriptionLifecycleService) (dunningOutcome, error) {
	_, err := w.EngineCollections.AdmitDueSubscriptionCollection(ctx, sub.ID, w.now())
	if errors.Is(err, subscriptions.ErrRenewalHeldByUpgrade) {
		return dunningOutcomeRefused, nil
	}
	if errors.Is(err, money.ErrEngineMethodUnusable) {
		// Only the member can fix this: their renewal is an open invoice
		// they pay with a usable card, on the dunning clock, under the
		// merchant's dunning access policy.
		w.Log.WarnContext(ctx, "renewal: the payment method cannot be charged; the member pays the renewal invoice", logx.Err(err), "subscription_id", sub.ID)
		opened := w.EngineCollections.OpenDueRenewalInvoice(ctx, sub.ID, w.now())
		reason, code := "payment_method_unusable", "payment_method_unusable"
		if errors.Is(err, charge.ErrAgreementRequired) {
			code = charge.AgreementRequiredCode
		}
		if err := lifecycle.FailMembership(ctx, &subscriptions.FailMembershipParams{Rail: sub.Rail, SubscriptionID: &sub.ID, FailureID: subscriptions.RenewalFailureID(sub, reason),
			FailureReason: &reason, FailureCode: &code, Decline: decline.FixPaymentMethod}); err != nil {
			return dunningOutcomeFailed, fmt.Errorf("await a payment method: %w", err)
		}
		if opened != nil {
			return dunningOutcomeFailed, fmt.Errorf("open the renewal invoice: %w", opened)
		}
		return dunningOutcomeFailed, nil
	}
	if errors.Is(err, money.ErrEngineCollectionNotDue) || errors.Is(err, controls.ErrRebillsHeld) {
		// Settled by another writer after this pass read it, or the
		// merchant's rebills were held since: nothing to do now.
		return dunningOutcomeSettled, nil
	}
	return dunningOutcomeMaterialized, err
}

// enqueueManualRebill queues an NMI schedule's recovery charge for its own
// job to run (parked under a limited write posture).
func (w *DunningWorker) enqueueManualRebill(ctx context.Context, logEntry *slog.Logger, sub *models.Subscription, lifecycle *subscriptions.SubscriptionLifecycleService, materialize bool) (dunningOutcome, error) {
	producer := intents.NewManualRebillHandler(w.DB, w.Config, w.NMIResolver, w.Clock)
	intent, err := producer.EnqueueScheduled(ctx, sub.ID)
	if errors.Is(err, charge.ErrAgreementRequired) {
		// Only the member can fix this: wait for a card they agree to.
		reason, code := "payment_method_unusable", charge.AgreementRequiredCode
		if err := lifecycle.FailMembership(ctx, &subscriptions.FailMembershipParams{Rail: sub.Rail, SubscriptionID: &sub.ID, FailureID: subscriptions.RenewalFailureID(sub, reason),
			FailureReason: &reason, FailureCode: &code, Decline: decline.FixPaymentMethod}); err != nil {
			return dunningOutcomeFailed, fmt.Errorf("await a payment method: %w", err)
		}
		return dunningOutcomeFailed, nil
	}
	if errors.Is(err, controls.ErrRebillsHeld) {
		return dunningOutcomeSettled, nil
	}
	if err != nil {
		w.noteOnce(ctx, dunningKey{sub.ID, "attempt"}, failures.Cause(err), slog.LevelWarn, "Dunning: subscription has no admissible recurring attempt", logx.Err(err), "subscription_id", sub.ID)
		return dunningOutcomeRefused, nil
	}
	if materialize {
		logEntry.DebugContext(ctx, "Dunning: accepted intent is parked until provider writes are enabled", "intent_id", intent.ID)
	}
	return dunningOutcomeMaterialized, nil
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
) dunningOutcome {
	if err := lifecycle.ApplyLocalUnknown(ctx, w.DB, sub); err != nil {
		logEntry.ErrorContext(ctx, "Dunning: failed to park stale subscription as unknown", logx.Err(err))
		return dunningOutcomeFailed
	}
	logEntry.WarnContext(ctx, "Dunning: rebill is older than the staleness window; charge skipped and subscription PARKED as unknown (access intact) for provider verification", "period_end", periodEnd, "window", cadence.FormatDuration(window))
	return dunningOutcomeWindowExpired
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
