package subscriptions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/subscriptionderive"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// ReprojectOptions configures ReprojectAndSync causal inputs and side effects.
type ReprojectOptions struct {
	// Attribution overrides the subscriptionlog attribution for this write.
	Attribution *subscriptionlog.Attribution
	// ProviderRead, when non-nil, appends a FactProviderReadSettled fact
	// idempotently before deriving and projecting the subscription.
	ProviderRead *subscriptionderive.ProviderReadPayload
	// CheckAccess checks hadLiveAccess before the write and records an
	// access-ended notification when live product access closes.
	CheckAccess bool
	// SuppressEndedNotice suppresses subscription_ended notices when an
	// external caller (such as converge NOTIFY) owns access-ended delivery.
	SuppressEndedNotice bool
	// SuppressCanceledNotice suppresses subscription_canceled notices (for
	// example mirrored external provider pauses).
	SuppressCanceledNotice bool
	// IgnorePSPStale treats the subscription's PSP as fresh during derivation.
	// Automatically enabled when ctx carries WithProviderRead covering sub.PspID.
	IgnorePSPStale bool
	// MerchantContext optionally reuses preloaded merchant derivation inputs.
	MerchantContext *subscriptionderive.MerchantContext
	// ReconcileManualRebill enables ReconcileActions for manual_rebill intents.
	ReconcileManualRebill bool
}

// ReprojectOutcome summarizes one ReprojectAndSync run.
type ReprojectOutcome struct {
	Before     *models.Subscription
	After      *models.Subscription
	Derived    subscriptionderive.DerivedSubscription
	Changed    bool
	Conclusive bool
}

// ReprojectAndSync derives a subscription's complete causal projection from
// primary-truth facts and synchronizes billing.subscriptions, its open renewal
// dunning case, outbound intents, customer notices, inbox resolutions,
// incidents/holds, access-shortening logs, customer dating, and convergence
// in a single merchant transaction under canonical customers -> subscriptions
// -> invoices lock order.
func (s *SubscriptionLifecycleService) ReprojectAndSync(
	ctx context.Context,
	d *db.DB,
	subID uuid.UUID,
	now time.Time,
	opts ReprojectOptions,
) (ReprojectOutcome, error) {
	if d == nil && s != nil {
		d = s.DB
	}
	if d == nil {
		return ReprojectOutcome{}, errors.New("reproject and sync: database is required")
	}
	if subID == uuid.Nil {
		return ReprojectOutcome{}, errors.New("reproject and sync: subscription_id is required")
	}
	if now.IsZero() {
		if s != nil {
			now = s.now().UTC()
		} else {
			now = time.Now().UTC()
		}
	} else {
		now = now.UTC()
	}

	var outcome ReprojectOutcome
	run := func(ctx context.Context, tx pgx.Tx, txdb *db.DB) error {
		var err error
		outcome, err = s.reprojectAndSyncTx(ctx, tx, txdb, subID, now, opts)
		return err
	}

	var err error
	if d.Tx() != nil {
		err = run(ctx, d.Tx(), d)
	} else {
		err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return run(ctx, tx, d.NewWithPgxTx(tx))
		})
	}
	if err != nil {
		return ReprojectOutcome{}, err
	}
	return outcome, nil
}

func (s *SubscriptionLifecycleService) reprojectAndSyncTx(
	ctx context.Context,
	tx pgx.Tx,
	txdb *db.DB,
	subID uuid.UUID,
	now time.Time,
	opts ReprojectOptions,
) (ReprojectOutcome, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return ReprojectOutcome{}, err
	}
	q := txdb.Gen(ctx)

	// Canonical lock order: customers -> subscriptions -> invoices.
	discovered, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{
		MerchantID: mid.UUID(),
		ID:         subID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ReprojectOutcome{}, ErrSubscriptionNotFound
		}
		return ReprojectOutcome{}, fmt.Errorf("reproject and sync: load subscription %s: %w", subID, err)
	}
	if discovered.CustomerID != uuid.Nil {
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
			MerchantID: mid.UUID(),
			ID:         discovered.CustomerID,
		}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return ReprojectOutcome{}, fmt.Errorf("reproject and sync: lock customer %s: %w", discovered.CustomerID, err)
		}
	}

	var repo *SubscriptionRepo
	if s != nil {
		repo = NewSubscriptionRepo(txdb, s.Clock())
	} else {
		repo = NewSubscriptionRepo(txdb)
	}
	before, err := repo.GetByIDForUpdate(ctx, subID)
	if err != nil {
		return ReprojectOutcome{}, fmt.Errorf("reproject and sync: lock subscription %s: %w", subID, err)
	}

	fromDunning := dunningStateOf(before)

	var accessPolicy entitlements.DunningAccessPolicy
	var hadLiveAccess bool
	if opts.CheckAccess && before.ProductID != uuid.Nil {
		accessPolicy, err = entitlements.LoadDunningAccessPolicy(ctx, txdb)
		if err != nil {
			return ReprojectOutcome{}, fmt.Errorf("reproject and sync: load dunning access policy: %w", err)
		}
		hadLiveAccess, err = q.HasLiveProductAccess(ctx, gen.HasLiveProductAccessParams{
			MerchantID:           before.MerchantID,
			CustomerID:           before.CustomerID,
			ProductID:            before.ProductID,
			AtTime:               now,
			SuspendDuringDunning: accessPolicy.SuspendDuringDunning,
			SuspendWhenHeld:      accessPolicy.SuspendWhenHeld,
		})
		if err != nil {
			return ReprojectOutcome{}, fmt.Errorf("reproject and sync: check pre-write live access: %w", err)
		}
	}

	if opts.ProviderRead != nil {
		readAt := opts.ProviderRead.ReadAt.UTC()
		if readAt.IsZero() {
			readAt = now
		}
		var startedPtr *time.Time
		if opts.ProviderRead.StartedAt != nil && !opts.ProviderRead.StartedAt.IsZero() {
			t := opts.ProviderRead.StartedAt.UTC()
			startedPtr = &t
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     before.MerchantID,
			SubscriptionID: before.ID,
			FactType:       subscriptionlog.FactProviderReadSettled,
			EffectiveAt:    readAt,
			ObservedAt:     now,
			DedupeKey:      "provider_read:" + readAt.Format(time.RFC3339Nano),
			Source:         "provider",
			Payload: map[string]any{
				"read_at":    readAt,
				"started_at": startedPtr,
			},
		}); err != nil {
			return ReprojectOutcome{}, fmt.Errorf("reproject and sync: append provider_read_settled: %w", err)
		}
	}

	mc := opts.MerchantContext
	if mc == nil {
		mc, err = subscriptionderive.LoadMerchantContext(ctx, q, before.MerchantID, now)
		if err != nil {
			return ReprojectOutcome{}, fmt.Errorf("reproject and sync: load merchant context: %w", err)
		}
		mc.Policy = subscriptionderive.LoadDunningPolicy(ctx, txdb)
	}
	if opts.IgnorePSPStale || providerReadCovers(ctx, before.PspID, now) {
		mc.SetPSPNotStale(before.PspID)
	}

	// Pre-derive in memory under the held locks so we can sync the open renewal
	// invoice dunning case BEFORE subscriptionlog.UpdateAt runs (letting
	// subscriptionlog.Changed derive to_dunning_state directly from billing.invoices).
	lockedRow, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{
		MerchantID: before.MerchantID,
		ID:         before.ID,
	})
	if err != nil {
		return ReprojectOutcome{}, fmt.Errorf("reproject and sync: read locked row %s: %w", before.ID, err)
	}
	inputs, err := subscriptionderive.LoadBatchInputs(ctx, q, before.MerchantID, []gen.BillingSubscription{lockedRow}, now, mc)
	if err != nil {
		return ReprojectOutcome{}, fmt.Errorf("reproject and sync: load inputs for %s: %w", before.ID, err)
	}
	preDerived := subscriptionderive.Derive(inputs[0])
	if invErr := subscriptionderive.ValidateDerivedInvariants(preDerived); invErr != nil {
		return ReprojectOutcome{}, fmt.Errorf("reproject and sync: invariant validation failed for %s: %w", before.ID, invErr)
	}

	// 1. Sync open renewal invoice dunning case BEFORE UpdateAt.
	var (
		savedCase   collection.Case
		hasCase     bool
		caseChanged bool
	)
	if preDerived.Status == models.StatusPastDue &&
		preDerived.Dunning != nil && preDerived.Dunning.Open &&
		(preDerived.CollectionPolicy == models.CollectionPolicyEngine || preDerived.CollectionPolicy == models.CollectionPolicyNMISchedule) {
		caseSub := *before
		due := preDerived.Dunning.Due.UTC()
		caseSub.CurrentPeriodEndsAt = &due
		caseSub.CollectionPolicy = preDerived.CollectionPolicy
		c, cerr := openCaseAt(ctx, txdb, &caseSub, due, now)
		if cerr != nil {
			return ReprojectOutcome{}, fmt.Errorf("reproject and sync: open dunning case for %s: %w", before.ID, cerr)
		}
		if dunningCaseDiffers(c, *preDerived.Dunning) {
			applyDerivedDunningToCase(&c, *preDerived.Dunning)
			if err := SaveCase(ctx, txdb, before.MerchantID, c, now); err != nil {
				return ReprojectOutcome{}, err
			}
			caseChanged = true
		}
		savedCase = c
		hasCase = true
	}

	// 2. Project billing.subscriptions via subscriptionlog.ReprojectInTx.
	by := subscriptionlog.By(ctx, "reproject")
	if opts.Attribution != nil {
		by = *opts.Attribution
		if by.Decision == "" {
			by.Decision = "reproject"
		}
	}
	by.FromDunningState = string(fromDunning)

	repOpts := []subscriptionlog.ReprojectOption{
		subscriptionlog.WithMerchantContext(mc),
		subscriptionlog.WithAttribution(by),
		subscriptionlog.WithSkipActions(),
	}
	results, err := subscriptionlog.ReprojectInTx(ctx, txdb, before.MerchantID, []uuid.UUID{before.ID}, now, repOpts...)
	if err != nil {
		return ReprojectOutcome{}, err
	}
	var (
		derived    = preDerived
		rowChanged bool
	)
	if len(results) == 1 {
		derived = results[0].Derived
		rowChanged = results[0].Changed
	}

	after, err := repo.GetByID(ctx, before.ID)
	if err != nil {
		return ReprojectOutcome{}, fmt.Errorf("reproject and sync: reload subscription %s: %w", before.ID, err)
	}
	toDunning := dunningStateOf(after)

	// Pure dunning-phase change while status stayed past_due without a
	// billing.subscriptions row write.
	if !rowChanged && caseChanged && before.Status == models.StatusPastDue && after.Status == models.StatusPastDue && fromDunning != toDunning {
		if err := RecordCasePhaseChange(ctx, txdb, after, fromDunning, toDunning, now, by); err != nil {
			return ReprojectOutcome{}, err
		}
		toDunning = dunningStateOf(after)
	}

	// 3. Close/void/supersede stale dunning cases when leaving dunning or moving period end.
	prevDue := before.CurrentPeriodEndsAt
	periodMoved := prevDue != nil && (after.CurrentPeriodEndsAt == nil || !after.CurrentPeriodEndsAt.Equal(*prevDue))
	leftDunning := after.Status == models.StatusEnded || after.CancelAtPeriodEnd ||
		(before.Status == models.StatusPastDue && after.Status != models.StatusPastDue)
	if periodMoved || leftDunning {
		if prevDue != nil {
			if err := q.CloseSubscriptionCase(ctx, gen.CloseSubscriptionCaseParams{
				MerchantID:     after.MerchantID,
				SubscriptionID: after.ID,
				DueAt:          prevDue.UTC(),
				Now:            now,
			}); err != nil {
				return ReprojectOutcome{}, fmt.Errorf("reproject and sync: close dunning case %s: %w", after.ID, err)
			}
		}
		if after.Status == models.StatusEnded || after.CancelAtPeriodEnd {
			if err := subscriptionlog.VoidPassedOverRenewals(ctx, q, gen.VoidPassedOverRenewalsParams{
				Now:            now,
				MerchantID:     after.MerchantID,
				SubscriptionID: after.ID,
				Due:            time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
			}); err != nil {
				return ReprojectOutcome{}, fmt.Errorf("reproject and sync: void ended renewals %s: %w", after.ID, err)
			}
		} else if after.Status == models.StatusActive && after.CurrentPeriodEndsAt != nil && periodMoved {
			if err := subscriptionlog.VoidPassedOverRenewals(ctx, q, gen.VoidPassedOverRenewalsParams{
				Now:            now,
				MerchantID:     after.MerchantID,
				SubscriptionID: after.ID,
				Due:            after.CurrentPeriodEndsAt.UTC(),
			}); err != nil {
				return ReprojectOutcome{}, fmt.Errorf("reproject and sync: void passed-over renewals %s: %w", after.ID, err)
			}
		}
		if err := subscriptionlog.SupersedeUnsubmittedManualRebill(ctx, q, after.MerchantID, after.ID, nil, uuid.Nil, "subscription moved past missed renewal or left dunning", now); err != nil {
			return ReprojectOutcome{}, fmt.Errorf("reproject and sync: supersede manual rebill %s: %w", after.ID, err)
		}
	}

	// 4. Reconcile outbound intents.
	if err := s.syncDerivedIntents(ctx, tx, q, after, derived, opts, now); err != nil {
		return ReprojectOutcome{}, err
	}

	// 5. Sync customer notices, inbox resolutions, and declined card refreshes.
	if err := s.syncDerivedNotices(ctx, tx, txdb, before, after, fromDunning, toDunning, derived, savedCase, hasCase, caseChanged, mc.Policy, hadLiveAccess, accessPolicy, opts, now); err != nil {
		return ReprojectOutcome{}, err
	}

	// 6. Sync incidents and terminal holds.
	if err := s.syncDerivedIncidents(ctx, txdb, before, after, derived, now); err != nil {
		return ReprojectOutcome{}, err
	}

	// 7. Access shortening log + MRR restatement when ended/CAPE end moved earlier.
	if err := syncAccessShortened(ctx, q, before, after, by, now); err != nil {
		return ReprojectOutcome{}, err
	}

	// 8. DateCustomers + import record read marking on provider read settlement.
	if opts.ProviderRead != nil || (before.ProviderReadAt == nil && after.ProviderReadAt != nil) {
		if opts.ProviderRead != nil {
			if _, err := q.ReadSubscriptionImportRecords(ctx, gen.ReadSubscriptionImportRecordsParams{
				MerchantID: after.MerchantID,
				ID:         after.ID,
				Status:     string(after.Status),
			}); err != nil {
				return ReprojectOutcome{}, fmt.Errorf("reproject and sync: mark import records read %s: %w", after.ID, err)
			}
		}
		if err := dateCustomer(ctx, q, after.MerchantID, after.ID); err != nil {
			return ReprojectOutcome{}, fmt.Errorf("reproject and sync: date customer %s: %w", after.ID, err)
		}
	}

	// 9. Renewal grace (no-op, derived on read) + customer convergence.
	if s != nil {
		if err := s.EnsureRenewalGrace(ctx, txdb, after); err != nil {
			return ReprojectOutcome{}, err
		}
	}
	if rowChanged || caseChanged {
		if err := jobargs.QueueCustomerConverge(ctx, txdb, billing.MerchantID(after.MerchantID), after.CustomerID); err != nil {
			return ReprojectOutcome{}, fmt.Errorf("reproject and sync: queue customer converge %s: %w", after.ID, err)
		}
		stoppedBilling := before.Status.Live() && !before.CancelAtPeriodEnd && (after.Status == models.StatusEnded || after.CancelAtPeriodEnd)
		if stoppedBilling {
			if err := jobargs.QueueCustomerConvergeEmailSharers(ctx, txdb, billing.MerchantID(after.MerchantID), after.CustomerID); err != nil {
				return ReprojectOutcome{}, fmt.Errorf("reproject and sync: queue email sharer converge %s: %w", after.ID, err)
			}
		}
	}

	conclusive := !derived.UnverifiedRisk &&
		(derived.Status == models.StatusEnded ||
			derived.CancelAtPeriodEnd ||
			derived.CurrentPeriodEndsAt != nil ||
			derived.Status == models.StatusPastDue)

	return ReprojectOutcome{
		Before:     before,
		After:      after,
		Derived:    derived,
		Changed:    rowChanged || caseChanged,
		Conclusive: conclusive,
	}, nil
}

func (s *SubscriptionLifecycleService) syncDerivedIntents(
	ctx context.Context,
	tx pgx.Tx,
	q *gen.Queries,
	after *models.Subscription,
	derived subscriptionderive.DerivedSubscription,
	opts ReprojectOptions,
	now time.Time,
) error {
	var sched ProviderCancelScheduler
	if s != nil {
		sched = s.providerCancel
	}
	log := slog.Default()
	if s != nil && s.Log != nil {
		log = s.Log
	}

	wantManualRebill := false
	for _, intent := range derived.DesiredIntents {
		switch intent.Kind {
		case subscriptionderive.IntentProviderCancel:
			if after.RailSubscriptionID == "" {
				continue
			}
			if sched == nil {
				log.WarnContext(ctx, "no provider-cancel scheduler wired: provider_cancel NOT queued", "subscription_id", after.ID, "rail", after.Rail)
				continue
			}
			if err := sched.WithTx(tx).ScheduleProviderCancel(ctx, after, now); err != nil {
				return fmt.Errorf("reproject and sync: schedule provider cancel %s: %w", after.ID, err)
			}
		case subscriptionderive.IntentNMISchedulePause:
			if after.RailSubscriptionID == "" || sched == nil {
				continue
			}
			anchor := intent.IdempotencyKey
			if derived.Dunning != nil && derived.Dunning.TriggerAttemptID != nil {
				anchor = derived.Dunning.TriggerAttemptID.String()
			}
			if err := sched.WithTx(tx).HoldNMISchedule(ctx, after, intent.Pause, anchor, now); err != nil {
				return fmt.Errorf("reproject and sync: hold NMI schedule %s: %w", after.ID, err)
			}
		case subscriptionderive.IntentManualRebill:
			wantManualRebill = true
		}
	}

	if opts.ReconcileManualRebill && wantManualRebill {
		afterRow, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{
			MerchantID: after.MerchantID,
			ID:         after.ID,
		})
		if err != nil {
			return fmt.Errorf("reproject and sync: read row for manual_rebill reconciliation %s: %w", after.ID, err)
		}
		if _, err := subscriptionlog.ReconcileActions(ctx, q, afterRow, derived, now); err != nil {
			return fmt.Errorf("reproject and sync: reconcile manual_rebill %s: %w", after.ID, err)
		}
	}
	return nil
}

func (s *SubscriptionLifecycleService) syncDerivedNotices(
	ctx context.Context,
	tx pgx.Tx,
	txdb *db.DB,
	before, after *models.Subscription,
	fromDunning, toDunning models.DunningState,
	derived subscriptionderive.DerivedSubscription,
	savedCase collection.Case,
	hasCase, caseChanged bool,
	policy collection.Policy,
	hadLiveAccess bool,
	accessPolicy entitlements.DunningAccessPolicy,
	opts ReprojectOptions,
	now time.Time,
) error {
	q := txdb.Gen(ctx)

	// 1. Resolve inbox notices cleared by this state transition.
	canceling := after.CancelAtPeriodEnd && !before.CancelAtPeriodEnd
	if before.Status != after.Status || fromDunning != toDunning || canceling {
		asked := false
		if (after.Status == models.StatusEnded || canceling) && before.Status == models.StatusActive {
			var err error
			asked, err = notificationinbox.Open(ctx, q, after.CustomerID, notice.Subscription(after.ID, noticeCard))
			if err != nil {
				return fmt.Errorf("reproject and sync: check open card notice %s: %w", after.ID, err)
			}
		}
		afterView := *after
		afterView.DunningState = dunningPtr(toDunning)
		if before.CancelAtPeriodEnd {
			afterView.CancelAtPeriodEnd = true
			afterView.RememberLifecycle()
			afterView.CancelAtPeriodEnd = after.CancelAtPeriodEnd
		}
		cleared := clearedNotices(&afterView, before.Status, fromDunning, asked)
		if len(cleared) > 0 {
			if err := notificationinbox.Resolve(ctx, q, after.CustomerID, now, cleared...); err != nil {
				return fmt.Errorf("reproject and sync: resolve inbox notices %s: %w", after.ID, err)
			}
		}
	}

	// 2. Renewed notice when paid period advanced on a payment-backed span.
	if after.Status.Live() && after.CurrentPeriodEndsAt != nil &&
		before.CurrentPeriodEndsAt != nil && after.CurrentPeriodEndsAt.After(*before.CurrentPeriodEndsAt) {
		if latest := latestPaymentSpan(derived.PaidSpans); latest != nil && latest.End.Equal(after.CurrentPeriodEndsAt.UTC()) {
			start := time.Time{}
			if latest.Start != nil {
				start = latest.Start.UTC()
			}
			end := latest.End.UTC()
			granted := &lifecycle.GrantPeriod{Start: start, End: end}
			n := NoticeOf(after, lifecycle.NoticeRenewed, granted, EffectOptions{}, now)
			if err := CreateNotificationIfAbsent(ctx, txdb, n); err != nil {
				return fmt.Errorf("reproject and sync: queue renewed notice %s: %w", after.ID, err)
			}
		}
	}

	// 3. Payment failure / awaiting payment method notice + declined card refresh.
	if after.Status == models.StatusPastDue &&
		derived.Dunning != nil && derived.Dunning.Open &&
		derived.Dunning.TriggerAttempt != nil &&
		(before.Status != models.StatusPastDue || caseChanged) {
		att := derived.Dunning.TriggerAttempt
		code := att.FailureCode
		reason := att.FailureText
		if att.Classified != nil && att.Classified.Reason != "" {
			reason = string(att.Classified.Reason)
		}
		act := att.ActionOverride
		if act == "" && att.Classified != nil {
			act = att.Classified.Action
		}
		params := &FailMembershipParams{
			Rail:          after.Rail,
			FailureCode:   strPtrIfNonEmpty(code),
			FailureReason: strPtrIfNonEmpty(reason),
			Decline:       act,
			Classified:    att.Classified,
		}
		c := savedCase
		if !hasCase {
			c = collection.Case{
				Due:               derived.Dunning.Due,
				PeriodStart:       derived.Dunning.PeriodStart,
				PeriodEnd:         derived.Dunning.PeriodEnd,
				Renewal:           true,
				Method:            derived.Dunning.Method,
				NextAttemptAt:     derived.Dunning.NextAttemptAt,
				Declines:          derived.Dunning.Declines,
				TransientDeclines: derived.Dunning.TransientDeclines,
				DeclinedAt:        derived.Dunning.DeclinedAt,
				AdvisedAt:         derived.Dunning.AdvisedAt,
				Wait:              derived.Dunning.Wait,
				EndsAt:            derived.Dunning.EndsAt,
				ResumedAt:         derived.Dunning.ResumedAt,
			}
		}
		held := derived.TerminalHold != nil && derived.TerminalHold.Held
		needsUpdate := derived.Dunning.Wait == collection.WaitPaymentMethod
		eventType := models.NotificationPaymentMethodFailed
		if needsUpdate {
			eventType = models.NotificationPaymentMethodUpdateRequired
		}
		data := subscriptionFailureNotice(after, c, params, held)
		priceSvc := catalog.NewPriceService(txdb)
		data.AmountDue, data.Currency = renewalAmountDue(ctx, priceSvc, after, params)

		charged, cerr := PaymentMethodOf(ctx, q, after)
		if cerr != nil {
			return fmt.Errorf("reproject and sync: lookup payment method %s: %w", after.ID, cerr)
		}
		var refreshArgs payments.StoredCardRefreshArgs
		doRefresh := needsUpdate && charged != nil && s != nil && s.DB != nil &&
			(decline.HolderMayHoldNewCard(billing.DeclineReason(data.FailureReason)) ||
				decline.HolderMayHoldNewCard(billing.DeclineReason(decline.ReasonFor(string(after.Rail), data.FailureCode))))
		if doRefresh {
			refreshArgs, doRefresh = declinedCardRefresh(ctx, txdb, after.MerchantID, *charged, "")
		}
		if doRefresh {
			if err := queueDeclinedRefresh(ctx, s.DB, tx, refreshArgs); err != nil {
				return fmt.Errorf("reproject and sync: queue declined card refresh %s: %w", after.ID, err)
			}
			eventType = models.NotificationPaymentMethodFailed
			data.RetryStatus, data.RecoveryAction = billing.NotificationRetryUnknown, billing.NotificationRecoveryUpdatePaymentMethod
			data.NextAttemptAt = nil
		}
		var rerr error
		if data.RetriesLeft, rerr = retriesLeft(policy, c); rerr != nil {
			return rerr
		}
		n := &models.NotificationEvent{
			ID:         PaymentIssueNoticeID(after),
			CustomerID: after.CustomerID,
			EventType:  eventType,
			Data:       data,
			CreatedAt:  now,
			Ongoing:    inDunningStatus(after.Status),
		}
		if err := CreateNotificationIfAbsent(ctx, txdb, n); err != nil {
			return fmt.Errorf("reproject and sync: queue payment failure notice %s: %w", after.ID, err)
		}
	}

	// 4. Scheduled period-end cancel notice.
	if !opts.SuppressCanceledNotice && after.Status == models.StatusActive && after.CancelAtPeriodEnd && !before.CancelAtPeriodEnd {
		n := NoticeOf(after, lifecycle.NoticeCanceled, nil, EffectOptions{EndedReason: endReasonToNoticeReason(after.EndReason)}, now)
		if err := CreateNotificationIfAbsent(ctx, txdb, n); err != nil {
			return fmt.Errorf("reproject and sync: queue canceled notice %s: %w", after.ID, err)
		}
	}

	// 5. Subscription ended notice + access-ended check.
	if after.Status == models.StatusEnded && before.Status != models.StatusEnded {
		endNoticeReason := endReasonToNoticeReason(after.EndReason)
		if !opts.SuppressEndedNotice {
			var noticeData models.NotificationData
			if after.EndReason != nil && (*after.EndReason == models.EndReasonDunningExhausted || *after.EndReason == models.EndReasonUnpaidCutoff) {
				amount, curr := renewalAmountDue(ctx, catalog.NewPriceService(txdb), after, &FailMembershipParams{})
				noticeData.AmountDue, noticeData.Currency = amount, curr
				if derived.Dunning != nil && derived.Dunning.TriggerAttempt != nil {
					noticeData.FailureCode = derived.Dunning.TriggerAttempt.FailureCode
					noticeData.FailureReason = derived.Dunning.TriggerAttempt.FailureText
				}
			}
			n := NoticeOf(after, lifecycle.NoticeEnded, nil, EffectOptions{EndedReason: endNoticeReason, Notice: noticeData}, now)
			if err := CreateNotificationIfAbsent(ctx, txdb, n); err != nil {
				return fmt.Errorf("reproject and sync: queue ended notice %s: %w", after.ID, err)
			}
		}
		if opts.CheckAccess && hadLiveAccess && after.ProductID != uuid.Nil {
			stillLive, err := q.HasLiveProductAccess(ctx, gen.HasLiveProductAccessParams{
				MerchantID:           after.MerchantID,
				CustomerID:           after.CustomerID,
				ProductID:            after.ProductID,
				AtTime:               now,
				SuspendDuringDunning: accessPolicy.SuspendDuringDunning,
				SuspendWhenHeld:      accessPolicy.SuspendWhenHeld,
			})
			if err != nil {
				return fmt.Errorf("reproject and sync: check post-write live access %s: %w", after.ID, err)
			}
			if !stillLive {
				closedAt := now
				if after.EndedAt != nil && !after.EndedAt.IsZero() {
					closedAt = after.EndedAt.UTC()
				}
				if err := RecordAccessEnded(ctx, txdb, after.CustomerID, billing.ProductID(after.ProductID), billing.SubscriptionID(after.ID), closedAt, now, "subscription_reproject", endNoticeReason); err != nil {
					return fmt.Errorf("reproject and sync: record access ended %s: %w", after.ID, err)
				}
			}
		}
	}

	return nil
}

func (s *SubscriptionLifecycleService) syncDerivedIncidents(
	ctx context.Context,
	txdb *db.DB,
	before, after *models.Subscription,
	derived subscriptionderive.DerivedSubscription,
	now time.Time,
) error {
	q := txdb.Gen(ctx)

	if derived.TerminalHold != nil && derived.TerminalHold.Held {
		h := derived.TerminalHold
		if h.Control != "" {
			if err := holds.RaiseItem(ctx, q, holds.Control(after.MerchantID, h.Control, h.Reason), heldSubject(after.ID),
				map[string]any{"subscription_id": after.ID, "status": after.Status, "refusal": h.Reason}); err != nil {
				return fmt.Errorf("reproject and sync: raise control hold %s: %w", after.ID, err)
			}
		} else if !h.Stale && s != nil {
			action := fmt.Sprintf("subscription %s reached a terminal outcome but ending it was refused (%s); it waits %s with no further charges. %s", after.ID, h.Reason, after.Status, SwitchRemedy)
			if err := s.raiseTerminalHeld(ctx, txdb, after, TerminalHold{Reason: h.Reason, Remedy: SwitchRemedy}, action, nil, now); err != nil {
				return err
			}
		}
	} else {
		periodMoved := before.CurrentPeriodEndsAt != nil && after.CurrentPeriodEndsAt != nil && !after.CurrentPeriodEndsAt.Equal(*before.CurrentPeriodEndsAt)
		if (before.Status == models.StatusPastDue || periodMoved || after.Status == models.StatusEnded) &&
			(after.Status == models.StatusActive || after.Status == models.StatusEnded) {
			if _, err := incidents.ClearSubject(ctx, q, after.MerchantID, incidents.RenewalStalled, TerminalHeld, after.ID.String()); err != nil {
				return fmt.Errorf("reproject and sync: clear terminal hold %s: %w", after.ID, err)
			}
			for _, control := range []string{incidents.ControlDisarmed, incidents.ControlLimited} {
				if _, err := incidents.ClearSubject(ctx, q, after.MerchantID, incidents.HoldControls, control, heldSubject(after.ID)); err != nil {
					return fmt.Errorf("reproject and sync: clear control hold %s: %w", after.ID, err)
				}
			}
		}
	}

	if derived.Dunning != nil && derived.Dunning.UnknownCycle {
		if err := collection.RecordUnknownCycle(ctx, q, after.MerchantID, after.ID.String(), "subscription", &collection.UnknownCycleError{}); err != nil {
			return fmt.Errorf("reproject and sync: record unknown cycle %s: %w", after.ID, err)
		}
	}

	if derived.EvidenceFloored {
		subject := string(after.Rail) + ":subscription:" + after.ID.String()
		action := fmt.Sprintf("Provider evidence for %s subscription %s predates the merchant's evidence floor; it stays unverified for operator review.", after.Rail, after.ID)
		if _, err := incidents.Raise(ctx, q, incidents.Incident{
			Merchant: after.MerchantID,
			PSP:      &after.PspID,
			Type:     incidents.PullSubscriptionStale,
			Subject:  subject,
			Action:   action,
		}); err != nil {
			return fmt.Errorf("reproject and sync: record evidence floor finding %s: %w", after.ID, err)
		}
	}

	for _, payID := range derived.ChargeAfterCancelIDs {
		pay, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: after.MerchantID, ID: payID})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("reproject and sync: load charge-after-cancel payment %s: %w", payID, err)
		}
		if !incidents.WithinRefundWindow(pay.OccurredAt, now) {
			continue
		}
		endReason := ""
		if after.EndReason != nil {
			endReason = string(*after.EndReason)
		}
		action := incidents.ChargeAfterCancelAction(pay.Amount, pay.Currency, pay.OccurredAt, after.CanceledAt, endReason, nil)
		ev, err := json.Marshal(map[string]any{
			"subscription_id": billing.SubscriptionID(after.ID).String(),
			"payment_id":      billing.PaymentID(pay.ID).String(),
			"transaction_id":  pay.TransactionID,
			"amount":          pay.Amount,
			"currency":        pay.Currency,
			"occurred_at":     pay.OccurredAt.UTC(),
			"canceled_at":     after.CanceledAt,
			"end_reason":      endReason,
		})
		if err != nil {
			return err
		}
		if _, err := incidents.Raise(ctx, q, incidents.Incident{
			Merchant: after.MerchantID,
			PSP:      &after.PspID,
			Type:     incidents.PullChargeAfterCancel,
			Subject:  "payment:" + pay.ID.String(),
			Action:   action,
			Evidence: ev,
		}); err != nil {
			return fmt.Errorf("reproject and sync: raise charge-after-cancel %s: %w", payID, err)
		}
	}

	return nil
}

func syncAccessShortened(
	ctx context.Context,
	q *gen.Queries,
	before, after *models.Subscription,
	by subscriptionlog.Attribution,
	now time.Time,
) error {
	oldEnd := accessBoundaryOf(before)
	newEnd := accessBoundaryOf(after)
	if oldEnd == nil || newEnd == nil || !newEnd.Before(*oldEnd) {
		return nil
	}
	by.Decision = DecisionProviderPaidThrough
	if err := subscriptionlog.AccessShortened(ctx, q, after.MerchantID, after.ID, oldEnd, *newEnd, now.UTC(), by); err != nil {
		return fmt.Errorf("reproject and sync: log access shortened %s: %w", after.ID, err)
	}
	if err := mrrhistory.RebuildSubscriptionsMRR(ctx, q, after.MerchantID, []uuid.UUID{after.ID}, now); err != nil {
		return fmt.Errorf("reproject and sync: rebuild mrr after shortening %s: %w", after.ID, err)
	}
	return nil
}

func accessBoundaryOf(sub *models.Subscription) *time.Time {
	if sub == nil {
		return nil
	}
	if sub.Status == models.StatusEnded && sub.EndedAt != nil {
		t := sub.EndedAt.UTC()
		return &t
	}
	if sub.Status == models.StatusActive && sub.CancelAtPeriodEnd && sub.CurrentPeriodEndsAt != nil {
		t := sub.CurrentPeriodEndsAt.UTC()
		return &t
	}
	return nil
}

func providerReadCovers(ctx context.Context, pspID uuid.UUID, at time.Time) bool {
	if pspID == uuid.Nil {
		return false
	}
	r, ok := ctx.Value(providerReadKey{}).(providerRead)
	return ok && r.psp == pspID && !r.at.Before(at.UTC())
}

func dunningCaseDiffers(c collection.Case, d subscriptionderive.DerivedDunningCase) bool {
	method := d.Method
	if method == "" {
		method = collection.MethodChargeAutomatically
	}
	curMethod := c.Method
	if curMethod == "" {
		curMethod = collection.MethodChargeAutomatically
	}
	return c.Declines != d.Declines ||
		c.TransientDeclines != d.TransientDeclines ||
		c.Wait != d.Wait ||
		curMethod != method ||
		!sameTimePtrMicro(c.DeclinedAt, d.DeclinedAt) ||
		!sameTimePtrMicro(c.AdvisedAt, d.AdvisedAt) ||
		!sameTimePtrMicro(c.NextAttemptAt, d.NextAttemptAt) ||
		!sameTimePtrMicro(c.EndsAt, d.EndsAt) ||
		!sameTimePtrMicro(c.ResumedAt, d.ResumedAt)
}

func applyDerivedDunningToCase(c *collection.Case, d subscriptionderive.DerivedDunningCase) {
	if d.Method != "" {
		c.Method = d.Method
	} else if c.Method == "" {
		c.Method = collection.MethodChargeAutomatically
	}
	c.Declines = d.Declines
	c.TransientDeclines = d.TransientDeclines
	c.DeclinedAt = cloneTimePtrUTC(d.DeclinedAt)
	c.AdvisedAt = cloneTimePtrUTC(d.AdvisedAt)
	c.NextAttemptAt = cloneTimePtrUTC(d.NextAttemptAt)
	c.Wait = d.Wait
	c.EndsAt = cloneTimePtrUTC(d.EndsAt)
	c.ResumedAt = cloneTimePtrUTC(d.ResumedAt)
}

func sameTimePtrMicro(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.UTC().Truncate(time.Microsecond).Equal(b.UTC().Truncate(time.Microsecond))
}

func cloneTimePtrUTC(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func dunningPtr(s models.DunningState) *models.DunningState {
	if s == "" {
		return nil
	}
	cp := s
	return &cp
}

func latestPaymentSpan(spans []subscriptionderive.PaidSpan) *subscriptionderive.PaidSpan {
	var best *subscriptionderive.PaidSpan
	for i := range spans {
		sp := &spans[i]
		if !sp.FromPayment || sp.End.IsZero() {
			continue
		}
		if best == nil || sp.End.After(best.End) {
			best = sp
		}
	}
	return best
}

func endReasonToNoticeReason(er *models.EndReason) SubscriptionEndReason {
	if er == nil {
		return SubscriptionEndReasonUnknown
	}
	switch *er {
	case models.EndReasonUser:
		return SubscriptionEndReasonUserCancel
	case models.EndReasonMerchant:
		return SubscriptionEndReasonAdmin
	case models.EndReasonDunningExhausted, models.EndReasonUnpaidCutoff:
		return SubscriptionEndReasonExpired
	case models.EndReasonChargeback:
		return SubscriptionEndReasonChargeback
	case models.EndReasonRefund:
		return SubscriptionEndReasonRefund
	default:
		return SubscriptionEndReasonUnknown
	}
}

func strPtrIfNonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	cp := s
	return &cp
}
