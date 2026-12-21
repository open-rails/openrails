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
	publiccatalog "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/normalize"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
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
	// FailureContext, when non-nil, carries caller-supplied failure context
	// (prepared renewal amount, declined card ref, failure code/reason) so
	// FailMembership delegates notices, card refresh, and end-reason metadata
	// directly through ReprojectAndSync.
	FailureContext *FailMembershipParams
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
			now = timeutil.FirstClock().Now().UTC()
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
	lockedRow, err := q.GetSubscriptionByIDForUpdate(ctx, gen.GetSubscriptionByIDForUpdateParams{
		MerchantID: mid.UUID(),
		ID:         subID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ReprojectOutcome{}, ErrSubscriptionNotFound
		}
		return ReprojectOutcome{}, fmt.Errorf("reproject and sync: lock subscription %s: %w", subID, err)
	}
	before, err := repo.oneWithDetails(ctx, lockedRow)
	if err != nil {
		return ReprojectOutcome{}, fmt.Errorf("reproject and sync: load subscription details %s: %w", subID, err)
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
		payload := map[string]any{
			"read_at":                  readAt,
			"started_at":               startedPtr,
			"has_transaction_coverage": opts.ProviderRead.HasTransactionCoverage,
		}
		if opts.ProviderRead.TransactionWindowSince != nil && !opts.ProviderRead.TransactionWindowSince.IsZero() {
			payload["transaction_window_since"] = opts.ProviderRead.TransactionWindowSince.UTC().Format(time.RFC3339Nano)
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     before.MerchantID,
			SubscriptionID: before.ID,
			FactType:       subscriptionlog.FactProviderReadSettled,
			EffectiveAt:    readAt,
			ObservedAt:     now,
			DedupeKey:      "provider_read:" + readAt.Format(time.RFC3339Nano),
			Source:         "provider",
			Payload:        payload,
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
		mc.ApplyMerchantConfig(ctx, txdb)
	}
	if opts.IgnorePSPStale || providerReadCovers(ctx, before.PspID, now) {
		mc.SetPSPNotStale(before.PspID)
	}

	// Single-pass load & derive under the held locks: load inputs once, derive
	// once, sync the open renewal dunning case before updating the shadow row,
	// and apply the derived diff directly via ApplyDerivedInTx without a second
	// DB load or Derive pass.
	inputs, err := subscriptionderive.LoadBatchInputs(ctx, q, before.MerchantID, []gen.BillingSubscription{lockedRow}, now, mc)
	if err != nil {
		return ReprojectOutcome{}, fmt.Errorf("reproject and sync: load inputs for %s: %w", before.ID, err)
	}
	subscriptionlog.NormalizeInput(&inputs[0])
	derived := subscriptionderive.Derive(inputs[0])

	// Apply a due scheduled tier change on a provider-run NMI renewal before
	// projecting the row, so the renewed period adopts the new tier/price and
	// the renewal notice names the tier change.
	var scheduledFrom, scheduledTo *models.Product
	if before.Pending != nil &&
		before.CollectionPolicy != models.CollectionPolicyEngine &&
		rails.IsNMI(before.Rail) &&
		derived.Status.Live() &&
		derived.CurrentPeriodStartsAt != nil &&
		derived.CurrentPeriodEndsAt != nil &&
		before.CurrentPeriodEndsAt != nil &&
		derived.CurrentPeriodEndsAt.After(*before.CurrentPeriodEndsAt) &&
		before.Pending.IsDue(*derived.CurrentPeriodStartsAt) &&
		before.Pending.FromPriceID == before.PriceID {
		newPrice, perr := catalog.NewPriceService(txdb).GetByID(ctx, before.Pending.PriceID)
		if perr != nil {
			return ReprojectOutcome{}, fmt.Errorf("reproject and sync: scheduled tier price %s: %w", before.ID, perr)
		}
		toProd, perr := catalog.NewProductService(txdb).GetByID(ctx, newPrice.ProductID)
		if perr != nil {
			return ReprojectOutcome{}, fmt.Errorf("reproject and sync: scheduled tier product %s: %w", before.ID, perr)
		}
		fromProd, perr := catalog.NewProductService(txdb).GetByID(ctx, before.ProductID)
		if perr != nil {
			return ReprojectOutcome{}, fmt.Errorf("reproject and sync: scheduled tier previous product %s: %w", before.ID, perr)
		}
		scheduledFrom, scheduledTo = fromProd, toProd
		appAt, merr := monotonicFactTime(ctx, q, before.MerchantID, before.ID, now, subscriptionlog.FactScheduledChangeApplied)
		if merr != nil {
			return ReprojectOutcome{}, fmt.Errorf("reproject and sync: scheduled change fact time %s: %w", before.ID, merr)
		}
		pid := newPrice.ID
		prodID := toProd.ID
		if aerr := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     before.MerchantID,
			SubscriptionID: before.ID,
			FactType:       subscriptionlog.FactScheduledChangeApplied,
			EffectiveAt:    appAt,
			ObservedAt:     now,
			DedupeKey:      "scheduled_tier_apply:" + before.Pending.PriceID.String() + ":" + derived.CurrentPeriodStartsAt.UTC().Format(time.RFC3339Nano),
			Source:         "provider",
			PriceID:        &pid,
			ProductID:      &prodID,
			Payload: map[string]any{
				"from_price_id":                    before.Pending.FromPriceID,
				"price_id":                         newPrice.ID,
				"product_id":                       toProd.ID,
				"quantity":                         before.Pending.Quantity,
				"effective_at":                     derived.CurrentPeriodStartsAt.UTC(),
				"access_duration_hours_snapshot":   newPrice.AccessDurationHours,
				"provider_access_default_snapshot": newPrice.ProviderAccessDefault,
				"decision":                         "applied",
			},
		}); aerr != nil {
			return ReprojectOutcome{}, fmt.Errorf("reproject and sync: append scheduled_change_applied %s: %w", before.ID, aerr)
		}
		inputs[0].Facts = append(inputs[0].Facts, subscriptionderive.Fact{
			ID:          uuidutil.NewV7(),
			Type:        subscriptionderive.FactScheduledChangeApplied,
			EffectiveAt: appAt,
			ObservedAt:  now,
			Source:      "provider",
			ScheduledChange: &subscriptionderive.ScheduledChangePayload{
				FromPriceID:                   before.Pending.FromPriceID,
				PriceID:                       newPrice.ID,
				ProductID:                     toProd.ID,
				Quantity:                      CloneQuantity(before.Pending.Quantity),
				EffectiveAt:                   derived.CurrentPeriodStartsAt.UTC(),
				AccessDurationHoursSnapshot:   newPrice.AccessDurationHours,
				ProviderAccessDefaultSnapshot: newPrice.ProviderAccessDefault,
			},
		})
		derived = subscriptionderive.Derive(inputs[0])
	}
	if invErr := subscriptionderive.ValidateDerivedInvariants(derived); invErr != nil {
		return ReprojectOutcome{}, fmt.Errorf("reproject and sync: invariant validation failed for %s: %w", before.ID, invErr)
	}

	// 1. Sync open renewal invoice dunning case BEFORE updating the shadow row
	// so subscriptionlog.Changed derives to_dunning_state directly from billing.invoices.
	var (
		savedCase   collection.Case
		hasCase     bool
		caseChanged bool
	)
	if derived.Status == models.StatusPastDue &&
		derived.Dunning != nil && derived.Dunning.Open &&
		(derived.CollectionPolicy == models.CollectionPolicyEngine || derived.CollectionPolicy == models.CollectionPolicyNMISchedule) {
		caseSub := *before
		due := derived.Dunning.Due.UTC()
		caseSub.CurrentPeriodEndsAt = &due
		caseSub.CollectionPolicy = derived.CollectionPolicy
		c, cerr := openCaseAt(ctx, txdb, &caseSub, due, now)
		if cerr != nil {
			if derived.CollectionPolicy == models.CollectionPolicyNMISchedule && errors.Is(cerr, observed.ErrNoTerms) {
				// Paused or undated NMI schedules have no accepted terms to bill
				// a cycle invoice; continue projecting the derived shadow state.
			} else {
				return ReprojectOutcome{}, fmt.Errorf("reproject and sync: open dunning case for %s: %w", before.ID, cerr)
			}
		} else {
			if dunningCaseDiffers(c, *derived.Dunning) {
				applyDerivedDunningToCase(&c, *derived.Dunning)
				if err := SaveCase(ctx, txdb, before.MerchantID, c, now); err != nil {
					return ReprojectOutcome{}, err
				}
				caseChanged = true
			}
			savedCase = c
			hasCase = true
		}
	}

	// 2. Project billing.subscriptions directly from derived (zero second load/Derive).
	by := subscriptionlog.By(ctx, "reproject")
	if opts.Attribution != nil {
		by = *opts.Attribution
		if by.Decision == "" {
			by.Decision = "reproject"
		}
	} else if opts.FailureContext != nil {
		decisionName := "renewal_declined"
		if derived.TerminalHold != nil && derived.TerminalHold.Held {
			decisionName = "terminal_held"
		} else if derived.Status == models.StatusEnded && derived.Dunning != nil && derived.Dunning.TerminalOutcome == collection.Exhausted {
			decisionName = "dunning_exhausted"
		}
		by = subscriptionlog.By(ctx, decisionName)
		if derived.Status == models.StatusEnded && by.CancelReason == "" {
			reason := normalize.FromPtr(opts.FailureContext.FailureReason)
			if reason == "" {
				reason = "transaction_failure"
			}
			if derived.Dunning != nil && derived.Dunning.IssuerDeferred && !opts.FailureContext.Terminal {
				reason = CancelIssuerDeferred
			}
			by.CancelReason = reason
		}
	}
	by.FromDunningState = string(fromDunning)
	if derived.Status == models.StatusEnded && derived.EndReason != nil {
		cutoff := *derived.EndReason == models.EndReasonUnpaidCutoff
		exhaustedNMI := *derived.EndReason == models.EndReasonDunningExhausted &&
			derived.CollectionPolicy == models.CollectionPolicyNMISchedule && derived.Dunning != nil
		if cutoff && by.CancelReason == "" {
			by.CancelReason = CancelResumeCutoff
		}
		if before.Status.Live() && (cutoff || exhaustedNMI) {
			// Replay the local end before its provider stop is confirmed.
			reason := string(*derived.EndReason)
			if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
				MerchantID:     before.MerchantID,
				SubscriptionID: before.ID,
				FactType:       subscriptionlog.FactCancelRequested,
				EffectiveAt:    now,
				ObservedAt:     now,
				DedupeKey:      reason + ":" + now.Format(time.RFC3339Nano),
				Source:         "system",
				EndReason:      &reason,
				Reason:         by.CancelReason,
				Payload: map[string]any{
					"canceled_at": derived.CanceledAt,
					"ended_at":    derived.EndedAt,
				},
			}); err != nil {
				return ReprojectOutcome{}, fmt.Errorf("reproject and sync: record %s end for %s: %w", reason, before.ID, err)
			}
		}
	}
	if by.CancelReason == "" && derived.CancelReason != "" {
		by.CancelReason = derived.CancelReason
	}

	applyRes, err := subscriptionlog.ApplyDerivedInTx(
		ctx,
		txdb,
		lockedRow,
		derived,
		now,
		subscriptionlog.WithAttribution(by),
		subscriptionlog.WithSkipActions(),
	)
	if err != nil {
		return ReprojectOutcome{}, err
	}
	rowChanged := applyRes.Changed
	currentRow := applyRes.Row

	after, err := repo.oneWithDetails(ctx, currentRow)
	if err != nil {
		return ReprojectOutcome{}, fmt.Errorf("reproject and sync: hydrate subscription %s: %w", before.ID, err)
	}
	prevDue := before.CurrentPeriodEndsAt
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
	if err := s.syncDerivedIntents(ctx, tx, after, derived, now); err != nil {
		return ReprojectOutcome{}, err
	}

	// 5. Sync customer notices, inbox resolutions, and declined card refreshes.
	if err := s.syncDerivedNotices(ctx, tx, txdb, before, after, fromDunning, toDunning, derived, savedCase, hasCase, caseChanged, mc.Policy, hadLiveAccess, accessPolicy, scheduledFrom, scheduledTo, opts, now); err != nil {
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
		markImportRead := opts.ProviderRead != nil &&
			(before.ProviderReadAt == nil ||
				opts.ProviderRead.ReadAt.UTC().After(before.ProviderReadAt.UTC()) ||
				(before.Status != models.StatusEnded && after.Status == models.StatusEnded))
		if markImportRead {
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
	if after.Status == models.StatusEnded {
		appended, pendingFact, err := claimAndAppendPendingImportEnd(
			ctx,
			q,
			after.MerchantID,
			after.ID,
			after.Status,
			after.EndReason,
			after.CanceledAt,
			after.EndedAt,
			now,
		)
		if err != nil {
			return ReprojectOutcome{}, fmt.Errorf("reproject and sync: apply pending import end %s: %w", after.ID, err)
		}
		if appended {
			reprojAt := maxTime(now, pendingFact.EffectiveAt)
			inputs[0].Facts = append(inputs[0].Facts, pendingFact)
			inputs[0].Now = reprojAt
			derived = subscriptionderive.Derive(inputs[0])
			reprojRes, err := subscriptionlog.ApplyDerivedInTx(
				ctx,
				txdb,
				currentRow,
				derived,
				reprojAt,
				subscriptionlog.WithSkipActions(),
				subscriptionlog.WithSkipVerification(),
				subscriptionlog.WithAttribution(by),
			)
			if err != nil {
				return ReprojectOutcome{}, fmt.Errorf("reproject and sync: reproject pending import end %s: %w", after.ID, err)
			}
			updated, decErr := models.SubscriptionFromGen(reprojRes.Row)
			if decErr != nil {
				return ReprojectOutcome{}, fmt.Errorf("reproject and sync: decode pending import end %s: %w", after.ID, decErr)
			}
			after = updated
			if reprojRes.Changed {
				rowChanged = true
			}
		}
	}

	// 9. Customer convergence.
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
		(derived.CollectionPolicy == models.CollectionPolicyEngine ||
			derived.Status == models.StatusEnded ||
			derived.CancelAtPeriodEnd ||
			derived.Status == models.StatusPastDue ||
			(derived.CurrentPeriodEndsAt != nil && derived.CurrentPeriodEndsAt.After(now)))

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
	after *models.Subscription,
	derived subscriptionderive.DerivedSubscription,
	now time.Time,
) error {
	var sched ProviderCancelScheduler
	if s != nil {
		sched = s.providerCancel
	}
	var log *slog.Logger
	if s != nil {
		log = s.Log
	}

	for _, intent := range derived.DesiredIntents {
		switch intent.Kind {
		case subscriptionderive.IntentProviderCancel:
			if after.RailSubscriptionID == "" {
				continue
			}
			if sched == nil {
				if log != nil {
					log.WarnContext(ctx, "no provider-cancel scheduler wired: provider_cancel NOT queued", "subscription_id", after.ID, "rail", after.Rail)
				}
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
	scheduledFrom, scheduledTo *models.Product,
	opts ReprojectOptions,
	now time.Time,
) error {
	q := txdb.Gen(ctx)

	// 1. Resolve inbox notices cleared by this state transition.
	// Provider dunning that aged out of grace into unverified without a
	// confirmed renewal or resolution keeps its payment-failure notice open.
	canceling := after.CancelAtPeriodEnd && !before.CancelAtPeriodEnd
	unverifiedGraceExpiry := before.Status == models.StatusPastDue && after.Status == models.StatusActive && !after.CancelAtPeriodEnd && derived.UnverifiedRisk
	if !unverifiedGraceExpiry && (before.Status != after.Status || fromDunning != toDunning || canceling) {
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
			granted := &PeriodWindow{Start: start, End: end}
			noticeOpts := NoticeOptions{}
			if amt, curr, aerr := renewalNoticeAmount(ctx, q, after.MerchantID, latest); aerr != nil {
				return fmt.Errorf("reproject and sync: load renewal amount %s: %w", after.ID, aerr)
			} else if amt > 0 && curr != "" {
				noticeOpts.Notice.Amount = &amt
				noticeOpts.Notice.Currency = publiccatalog.Currency(curr)
			}
			if scheduledFrom != nil && scheduledTo != nil {
				noticeOpts.Notice.DowngradeApplied = true
				noticeOpts.Notice.NewProduct = scheduledTo.DisplayName
				noticeOpts.Notice.FromProductID = billing.ProductID(scheduledFrom.ID)
				noticeOpts.Notice.FromProductName = scheduledFrom.DisplayName
				noticeOpts.Notice.ToProductID = billing.ProductID(scheduledTo.ID)
				noticeOpts.Notice.ToProductName = scheduledTo.DisplayName
				if after.CurrentPeriodStartsAt != nil {
					at := after.CurrentPeriodStartsAt.UTC()
					noticeOpts.Notice.EffectiveAt = &at
				}
			}
			n := NoticeOf(after, models.NotificationSubscriptionRenewed, granted, noticeOpts, now)
			if err := CreateNotificationIfAbsent(ctx, txdb, n); err != nil {
				return fmt.Errorf("reproject and sync: queue renewed notice %s: %w", after.ID, err)
			}
		}
	}

	// 3. Payment failure / awaiting payment method notice + declined card refresh.
	emitFailureNotice := (after.Status == models.StatusPastDue &&
		derived.Dunning != nil && derived.Dunning.Open &&
		(derived.Dunning.TriggerAttempt != nil || (derived.Dunning.Wait == collection.WaitPaymentMethod && derived.Dunning.AdviceReason != "")) &&
		(before.Status != models.StatusPastDue || caseChanged || opts.FailureContext != nil)) ||
		(opts.FailureContext != nil && after.Status == models.StatusEnded && before.Status != models.StatusEnded)
	if emitFailureNotice {
		var att *subscriptionderive.AttemptFact
		if derived.Dunning != nil {
			att = derived.Dunning.TriggerAttempt
		}
		var params *FailMembershipParams
		switch {
		case opts.FailureContext != nil:
			params = opts.FailureContext
		case att != nil:
			code := att.FailureCode
			reason := att.FailureText
			if att.Classified != nil && att.Classified.Reason != "" {
				reason = string(att.Classified.Reason)
			}
			act := att.ActionOverride
			if act == "" && att.Classified != nil {
				act = att.Classified.Action
			}
			params = &FailMembershipParams{
				Rail:          after.Rail,
				FailureCode:   strPtrIfNonEmpty(code),
				FailureReason: strPtrIfNonEmpty(reason),
				Decline:       act,
				Classified:    att.Classified,
			}
		default:
			params = &FailMembershipParams{
				Rail:          after.Rail,
				FailureReason: strPtrIfNonEmpty(string(derived.Dunning.AdviceReason)),
				Decline:       decline.FixPaymentMethod,
			}
		}
		c := savedCase
		if !hasCase && derived.Dunning != nil {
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
				RetryReason:       derived.Dunning.RetryReason,
				ScheduledWindow:   derived.Dunning.ScheduledWindow,
			}
		}
		held := derived.TerminalHold != nil && derived.TerminalHold.Held
		needsUpdate := after.Status == models.StatusPastDue && derived.Dunning != nil && derived.Dunning.Wait == collection.WaitPaymentMethod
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
		declinedMethodRef := ""
		if opts.FailureContext != nil {
			declinedMethodRef = opts.FailureContext.DeclinedMethodRef
		}
		doRefresh := (att != nil || opts.FailureContext != nil) && needsUpdate && charged != nil && s != nil && s.DB != nil &&
			(decline.HolderMayHoldNewCard(billing.DeclineReason(data.FailureReason)) ||
				decline.HolderMayHoldNewCard(billing.DeclineReason(decline.ReasonFor(string(after.Rail), data.FailureCode))))
		if doRefresh {
			refreshArgs, doRefresh = declinedCardRefresh(ctx, txdb, after.MerchantID, *charged, declinedMethodRef)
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
		n := NoticeOf(after, models.NotificationSubscriptionCanceled, nil, NoticeOptions{EndedReason: endReasonToNoticeReason(after.EndReason)}, now)
		if err := CreateNotificationIfAbsent(ctx, txdb, n); err != nil {
			return fmt.Errorf("reproject and sync: queue canceled notice %s: %w", after.ID, err)
		}
	}

	// 5. Subscription ended notice + access-ended check.
	if after.Status == models.StatusEnded && before.Status != models.StatusEnded {
		endNoticeReason := endReasonToNoticeReason(after.EndReason)
		if (derived.Dunning != nil && derived.Dunning.TerminalOutcome == collection.NonRecoverable) ||
			(opts.FailureContext != nil && opts.FailureContext.Decline == decline.NonRecoverable) {
			endNoticeReason = SubscriptionEndReasonNonRecoverable
		}
		// When CheckAccess is enabled on an unreasoned provider-side end
		// (provider_ended / unknown), only emit an access-ended notice if live
		// product access actually closed — avoid emitting a silent "unknown"
		// notice or a spurious downgraded subscription_canceled notice when
		// another grant or subscription still retains live access.
		accessOnlyEnd := opts.CheckAccess && endNoticeReason == SubscriptionEndReasonUnknown
		if !opts.SuppressEndedNotice && !accessOnlyEnd {
			var noticeData models.NotificationData
			if after.EndReason != nil && (*after.EndReason == models.EndReasonDunningExhausted || *after.EndReason == models.EndReasonUnpaidCutoff) {
				failParams := opts.FailureContext
				if failParams == nil {
					failParams = &FailMembershipParams{}
				}
				amount, curr := renewalAmountDue(ctx, catalog.NewPriceService(txdb), after, failParams)
				noticeData.AmountDue, noticeData.Currency = amount, curr
				if opts.FailureContext != nil {
					noticeData.FailureCode = normalize.FromPtr(opts.FailureContext.FailureCode)
					noticeData.FailureReason = normalize.FromPtr(opts.FailureContext.FailureReason)
				} else if derived.Dunning != nil && derived.Dunning.TriggerAttempt != nil {
					noticeData.FailureCode = derived.Dunning.TriggerAttempt.FailureCode
					noticeData.FailureReason = derived.Dunning.TriggerAttempt.FailureText
				}
			}
			n := NoticeOf(after, models.NotificationSubscriptionEnded, nil, NoticeOptions{EndedReason: endNoticeReason, Notice: noticeData}, now)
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
				closedAt := now.UTC()
				if after.EndedAt != nil && !after.EndedAt.IsZero() && !after.EndedAt.Before(now.Add(-AccessEndedLookback)) {
					closedAt = after.EndedAt.UTC()
				}
				accessReason := endNoticeReason
				if accessReason == SubscriptionEndReasonUnknown {
					accessReason = SubscriptionEndReasonAccessEnded
				}
				if err := RecordAccessEnded(ctx, txdb, after.CustomerID, billing.ProductID(after.ProductID), billing.SubscriptionID(after.ID), closedAt, now, "subscription_reproject", accessReason); err != nil {
					return fmt.Errorf("reproject and sync: record access ended %s: %w", after.ID, err)
				}
			}
		}
	}

	return nil
}

func clearRenewalHandoffs(ctx context.Context, q *gen.Queries, sub *models.Subscription, due time.Time, before models.SubscriptionStatus, dunning *subscriptionderive.DerivedDunningCase) error {
	if due.IsZero() {
		return nil
	}
	settled := sub.Status == models.StatusEnded || sub.CurrentPeriodEndsAt != nil && !sub.CurrentPeriodEndsAt.Equal(due) ||
		before == models.StatusPastDue && sub.Status == models.StatusActive
	key := incidents.RenewalPeriodKey(sub.ID, due)
	if settled || dunning != nil && dunning.RetryHandoffResolved {
		if _, err := incidents.ClearSubject(ctx, q, sub.MerchantID, incidents.RenewalStalled, incidents.RenewalDiscarded, key); err != nil {
			return fmt.Errorf("clear discarded renewal %s: %w", key, err)
		}
		if sub.CollectionPolicy == models.CollectionPolicyEngine {
			if _, err := incidents.ClearSubject(ctx, q, sub.MerchantID, incidents.RenewalStalled, incidents.RenewalExpired, key); err != nil {
				return fmt.Errorf("clear expired renewal %s: %w", key, err)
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

	if before.CurrentPeriodEndsAt != nil {
		if err := clearRenewalHandoffs(ctx, q, after, *before.CurrentPeriodEndsAt, before.Status, derived.Dunning); err != nil {
			return err
		}
	}

	if derived.TerminalHold != nil && derived.TerminalHold.Held {
		h := derived.TerminalHold
		if !h.Stale && s != nil {
			action := fmt.Sprintf("subscription %s reached a terminal outcome but ending it was refused (%s); it waits %s with no further charges. %s", after.ID, h.Reason, after.Status, terminalVerificationRemedy)
			if err := s.raiseTerminalHeld(ctx, txdb, after, TerminalHold{Reason: h.Reason, Remedy: terminalVerificationRemedy}, action, nil); err != nil {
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

	if after.EndReason != nil && (after.EndReason.Terminal() || *after.EndReason == models.EndReasonUpgrade) {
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
			endReason := string(*after.EndReason)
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
		c.RetryReason != d.RetryReason ||
		c.ScheduledWindow != d.ScheduledWindow ||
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
	c.RetryReason = d.RetryReason
	c.ScheduledWindow = d.ScheduledWindow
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

func renewalNoticeAmount(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, span *subscriptionderive.PaidSpan) (int64, string, error) {
	if span == nil {
		return 0, "", nil
	}
	if span.InvoiceID != nil && *span.InvoiceID != uuid.Nil {
		inv, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: merchantID, ID: *span.InvoiceID})
		if err == nil && inv.Total > 0 {
			return inv.Total, inv.Currency, nil
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return 0, "", err
		}
	}
	if span.PaymentID != nil && *span.PaymentID != uuid.Nil {
		pay, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: merchantID, ID: *span.PaymentID})
		if err == nil && pay.Amount > 0 {
			return pay.Amount, pay.Currency, nil
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return 0, "", err
		}
	}
	return 0, "", nil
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

// ReprojectEngine projects an engine-owned subscription inside the caller's
// transaction from immutable facts, refreshes sub in place from the returned
// row and row_version, and runs post-projection hooks (inbox notice resolution,
// terminal-hold clearing, left-case closing, and customer convergence).
func ReprojectEngine(
	ctx context.Context,
	txdb *db.DB,
	sub *models.Subscription,
	now time.Time,
	by subscriptionlog.Attribution,
	extraOpts ...subscriptionlog.ReprojectOption,
) (subscriptionderive.DerivedSubscription, error) {
	derived, _, err := reprojectEngineWithPending(ctx, txdb, sub, now, by, extraOpts...)
	return derived, err
}

func reprojectEngineWithPending(
	ctx context.Context,
	txdb *db.DB,
	sub *models.Subscription,
	now time.Time,
	by subscriptionlog.Attribution,
	extraOpts ...subscriptionlog.ReprojectOption,
) (subscriptionderive.DerivedSubscription, uuid.UUID, error) {
	if txdb == nil || sub == nil {
		return subscriptionderive.DerivedSubscription{}, uuid.Nil, errors.New("reproject engine: transaction db and subscription are required")
	}
	if now.IsZero() {
		now = timeutil.FirstClock().Now().UTC()
	} else {
		now = now.UTC()
	}
	if by.FromDunningState == "" {
		by.FromDunningState = string(sub.LoadedDunningState())
		if by.FromDunningState == "" {
			by.FromDunningState = string(dunningStateOf(sub))
		}
	}

	opts := make([]subscriptionlog.ReprojectOption, 0, 2+len(extraOpts))
	opts = append(opts, subscriptionlog.WithSkipActions(), subscriptionlog.WithAttribution(by))
	opts = append(opts, extraOpts...)

	results, err := subscriptionlog.ReprojectInTx(ctx, txdb, sub.MerchantID, []uuid.UUID{sub.ID}, now, opts...)
	if err != nil {
		return subscriptionderive.DerivedSubscription{}, uuid.Nil, err
	}
	if len(results) == 0 {
		return subscriptionderive.DerivedSubscription{}, uuid.Nil, ErrSubscriptionNotFound
	}
	res := results[0]

	refreshed, err := models.SubscriptionFromGen(res.Row)
	if err != nil {
		return subscriptionderive.DerivedSubscription{}, uuid.Nil, fmt.Errorf("reproject engine: decode subscription %s: %w", sub.ID, err)
	}
	refreshed.DunningState = res.Derived.DunningState
	if refreshed.Status == models.StatusPastDue && refreshed.DunningState == nil {
		c, hasCase, cerr := LockCase(ctx, txdb, refreshed)
		if cerr != nil {
			return subscriptionderive.DerivedSubscription{}, uuid.Nil, cerr
		}
		refreshed.DunningState = collection.DeriveDunningStatePtr(refreshed.Status, refreshed.CollectionPolicy, c, hasCase)
	}

	// Copy projected fields onto sub while preserving sub's pre-write Loaded*
	// snapshot so subscriptionNoticesCleared, closeLeftCase, and StoppedBilling
	// evaluate against the pre-mutation state.
	copyProjectedSubscriptionFields(sub, refreshed)

	cleared, err := subscriptionNoticesCleared(ctx, txdb, sub)
	if err != nil {
		return subscriptionderive.DerivedSubscription{}, uuid.Nil, err
	}
	if len(cleared) > 0 {
		if err := notificationinbox.Resolve(ctx, txdb.Gen(ctx), sub.CustomerID, sub.UpdatedAt, cleared...); err != nil {
			return subscriptionderive.DerivedSubscription{}, uuid.Nil, err
		}
	}

	if err := clearRenewalHandoffs(ctx, txdb.Gen(ctx), sub, sub.LoadedPeriodEnd(), sub.LoadedStatus(), res.Derived.Dunning); err != nil {
		return subscriptionderive.DerivedSubscription{}, uuid.Nil, err
	}

	if sub.LifecycleChanged() || res.Changed {
		prevDue := sub.LoadedPeriodEnd()
		periodMoved := sub.CurrentPeriodEndsAt != nil && !sub.CurrentPeriodEndsAt.Equal(prevDue)
		if (sub.LoadedStatus() == models.StatusPastDue || periodMoved || sub.Status == models.StatusEnded) &&
			(sub.Status == models.StatusActive || sub.Status == models.StatusEnded) {
			if _, err := incidents.ClearSubject(ctx, txdb.Gen(ctx), sub.MerchantID, incidents.RenewalStalled, TerminalHeld, sub.ID.String()); err != nil {
				return subscriptionderive.DerivedSubscription{}, uuid.Nil, fmt.Errorf("reproject engine: resolve held terminal outcome for %s: %w", sub.ID, err)
			}
		}
		if err := closeLeftCase(ctx, txdb, sub); err != nil {
			return subscriptionderive.DerivedSubscription{}, uuid.Nil, err
		}
		stopped := sub.StoppedBilling()
		sub.RememberLifecycle()
		if err := jobargs.QueueCustomerConverge(ctx, txdb, billing.MerchantID(sub.MerchantID), sub.CustomerID); err != nil {
			return subscriptionderive.DerivedSubscription{}, uuid.Nil, err
		}
		if stopped {
			if err := jobargs.QueueCustomerConvergeEmailSharers(ctx, txdb, billing.MerchantID(sub.MerchantID), sub.CustomerID); err != nil {
				return subscriptionderive.DerivedSubscription{}, uuid.Nil, err
			}
		}
	} else {
		sub.RememberDunningState()
		sub.RecordHistoryDecision("")
		sub.SetCancelReason("")
	}

	return res.Derived, res.PendingChangeID, nil
}

func copyProjectedSubscriptionFields(dst, src *models.Subscription) {
	dst.ProductID = src.ProductID
	dst.PriceID = src.PriceID
	dst.AccessDurationHoursSnapshot = src.AccessDurationHoursSnapshot
	dst.ProviderAccessDefaultSnapshot = src.ProviderAccessDefaultSnapshot
	dst.Status = src.Status
	dst.DunningState = src.DunningState
	dst.CancelAtPeriodEnd = src.CancelAtPeriodEnd
	dst.StartedAt = src.StartedAt
	dst.EndedAt = src.EndedAt
	dst.CurrentPeriodStartsAt = src.CurrentPeriodStartsAt
	dst.CurrentPeriodEndsAt = src.CurrentPeriodEndsAt
	dst.CalendarAnchorAt = src.CalendarAnchorAt
	dst.Rail = src.Rail
	dst.PspID = src.PspID
	dst.RailSubscriptionID = src.RailSubscriptionID
	dst.PaymentMethodID = src.PaymentMethodID
	dst.EndReason = src.EndReason
	dst.CanceledAt = src.CanceledAt
	dst.DeletionScheduledAt = src.DeletionScheduledAt
	dst.Quantity = src.Quantity
	dst.CollectionPolicy = src.CollectionPolicy
	dst.Pending = src.Pending
	dst.ProviderTerms = src.ProviderTerms
	dst.ProviderReadAt = src.ProviderReadAt
	dst.RowVersion = src.RowVersion
	dst.UpdatedAt = src.UpdatedAt
	if dst.Price != nil && dst.Price.ID != src.PriceID {
		dst.Price = nil
	}
}

func engineFactPriority(factType string) int {
	switch factType {
	case subscriptionlog.FactOpeningAgreement:
		return 10
	case subscriptionlog.FactImportDeclared:
		return 11
	case subscriptionlog.FactScheduleBound:
		return 15
	case subscriptionlog.FactTakeoverCompleted:
		return 16
	case subscriptionlog.FactProviderReadSettled:
		return 20
	case subscriptionlog.FactProviderTermsObserved:
		return 21
	case subscriptionlog.FactPlanChanged:
		return 30
	case subscriptionlog.FactScheduledChangeSet:
		return 31
	case subscriptionlog.FactScheduledChangeApplied:
		return 32
	case subscriptionlog.FactScheduledChangeCanceled:
		return 33
	case subscriptionlog.FactRenewalReanchored:
		return 35
	case subscriptionlog.FactNMIPassOver:
		return 36
	case subscriptionlog.FactRenewalSkipped:
		return 37
	case subscriptionlog.FactCollectionResumed:
		return 38
	case subscriptionlog.FactRenewalMissed:
		return 39
	case subscriptionlog.FactCardAdviceObserved:
		return 40
	case subscriptionlog.FactPaymentMethodUpdated:
		return 41
	case subscriptionlog.FactRecurringAgreementRestored:
		return 42
	case subscriptionlog.FactCancelRequested:
		return 50
	case subscriptionlog.FactNoticeDisputed:
		return 51
	case subscriptionlog.FactResumeRequested:
		return 55
	case subscriptionlog.FactReinstateRequested:
		return 60
	case subscriptionlog.FactTerminalHoldRecorded:
		return 70
	case subscriptionlog.FactPruned:
		return 80
	default:
		return 90
	}
}

// monotonicFactTime ensures a newly appended fact sorts strictly after any
// already-recorded fact on the locked subscription whose causal priority would
// otherwise tie or outrank factType at the same timestamp (such as repeated
// mutations under a frozen clock).
func monotonicFactTime(ctx context.Context, q *gen.Queries, merchantID, subID uuid.UUID, at time.Time, factType string) (time.Time, error) {
	eff := at.UTC().Truncate(time.Microsecond)
	rows, err := q.ListSubscriptionFactsBySubscriptionIDs(ctx, gen.ListSubscriptionFactsBySubscriptionIDsParams{
		MerchantID:      merchantID,
		SubscriptionIds: []uuid.UUID{subID},
	})
	if err != nil {
		return time.Time{}, err
	}
	newPrio := engineFactPriority(factType)
	for i := range rows {
		if rows[i].FactType == subscriptionlog.FactProviderTermsObserved && factType != subscriptionlog.FactProviderTermsObserved {
			continue
		}
		existingAt := rows[i].EffectiveAt.UTC().Truncate(time.Microsecond)
		if existingAt.After(eff) {
			eff = existingAt.Add(time.Microsecond)
		} else if existingAt.Equal(eff) && engineFactPriority(rows[i].FactType) >= newPrio {
			eff = existingAt.Add(time.Microsecond)
		}
	}
	return eff, nil
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func utcTimePtr(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func sameIntPtrVal(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
