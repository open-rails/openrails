//go:build integration

package reconcile

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/invariants"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func TestSettleHotWindowDeclinedActiveNMISubscriptions(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	newVerifier := func(env *orderTestEnv) *Verifier {
		v := &Verifier{
			DB:          env.database,
			Clock:       clockwork.NewFakeClockAt(now),
			Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
			DeferDelete: intents.NewProviderCancelScheduler(env.database, intents.OriginSystem, "hot window declined active settlement"),
		}
		v.init()
		return v
	}

	// seedImportedStuckActive seeds an active NMI subscription matching an
	// imported row whose current_period_ends_at was stamped from NMI's rolled
	// future next_billing_at, current_period_starts_at = NULL, unearned
	// subscription access through rolledEnd, and an inert open renewal invoice
	// (dunning_declines = 0, next_collection_attempt_at = NULL) + declined
	// payment_attempts row.
	seedImportedStuckActive := func(
		t *testing.T,
		env *orderTestEnv,
		railSubID string,
		startedAt, dueAt, rolledEnd, declinedAt time.Time,
		responseCode, responseText string,
		createOpenInvoice bool,
	) (custID, subID, invID uuid.UUID) {
		t.Helper()
		custID, _, subID = env.seedSub(t, railSubID, "active", startedAt, time.Time{}, rolledEnd)
		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := env.database.NewWithPgxTx(tx)
			if _, err := tx.Exec(ctx,
				`UPDATE `+env.schema+`.subscriptions
				 SET current_period_starts_at = NULL, provider_read_at = $3
				 WHERE merchant_id = $1 AND id = $2`,
				env.mid.UUID(), subID, now.Add(-time.Hour)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+env.schema+`.product_access
				 (merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at, created_at, updated_at)
				 VALUES ($1, $2, $3, 'subscription', $4, $5, $6, $7, $7)`,
				env.mid.UUID(), custID, env.prodID, subID.String(), dueAt, rolledEnd, now); err != nil {
				return err
			}
			if err := observed.AcceptTerms(ctx, txdb, "nmi_subscription:"+railSubID, observed.Terms{
				SubscriptionID: subID,
				PriceID:        env.priceID,
				Amount:         10_000_000,
				Currency:       "USD",
				FromDue:        rolledEnd,
				Hours:          720,
			}, now); err != nil {
				return err
			}
			if createOpenInvoice {
				inv, err := observed.CycleInvoice(ctx, txdb, &models.Subscription{
					ID:                 subID,
					MerchantID:         env.mid.UUID(),
					CustomerID:         custID,
					PspID:              env.pspID,
					ProductID:          env.prodID,
					PriceID:            env.priceID,
					Rail:               models.RailNMI,
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					RailSubscriptionID: railSubID,
				}, dueAt, now)
				if err != nil {
					return err
				}
				invID = inv.ID
			}
			return nil
		}))

		if invID != uuid.Nil {
			require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
				sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
				if err != nil {
					return err
				}
				txn := RemoteTransaction{
					TransactionID:  "tx_" + railSubID,
					SubscriptionID: railSubID,
					Type:           TransactionTypeDecline,
					Success:        false,
					AmountCents:    1000,
					Currency:       "USD",
					OccurredAt:     declinedAt,
					DeclineCode:    responseCode,
					DeclineReason:  responseText,
					PlacedInvoice:  &invID,
					ObservedBill: &observed.Bill{
						Kind:        "renewal",
						SourceKind:  observed.SourceCycle,
						PeriodStart: dueAt,
						PeriodEnd:   rolledEnd,
					},
				}
				return RecordScheduleAttempts(payments.ObservedVia(ctx, "pull"), env.database.Gen(ctx), sub, []RemoteTransaction{txn})
			}))
		} else {
			// Earlier delayed-start declines were recorded as declined initial attempts without an open renewal invoice.
			_, err := env.database.DataPool().Exec(t.Context(),
				`INSERT INTO `+env.schema+`.payment_attempts
				 (id, merchant_id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via, outcome, decline_cause, reason, action, response_code, response_text, transaction_id, amount, currency, attempted_at, subscription_id, step)
				 VALUES ($1, $2, $3, $4, 'nmi', 'initial', 'nmi_schedule', 'saved', 'provider_schedule', 'pull', 'declined', 'issuer', 'insufficient_funds', 'retry', $5, $6, $7, 10000000, 'USD', $8, $9, '')`,
				uuid.New(), env.mid.UUID(), custID, env.pspID, responseCode, responseText, "tx_"+railSubID, declinedAt, subID)
			require.NoError(t, err)
		}
		return custID, subID, invID
	}

	auditViolations := func(t *testing.T, env *orderTestEnv) map[string]invariants.Result {
		t.Helper()
		res, err := invariants.NewAuditor(env.database).AuditMerchant(t.Context(), env.mid.UUID(), now)
		require.NoError(t, err)
		out := make(map[string]invariants.Result, len(res))
		for _, r := range res {
			out[r.Name] = r
		}
		return out
	}

	t.Run("soft_retryable_decline_within_6mo_enters_past_due_retrying_with_dunning_schedule", func(t *testing.T) {
		env := setupOrderTestEnv(t, "stuck_soft", now)
		// Recent decline (2d ago, within 12d window) and backlogged hot-window decline (20d ago, past 12d window).
		dueRecent := now.Add(-2 * 24 * time.Hour).Truncate(24 * time.Hour)
		rolledRecent := dueRecent.Add(30 * 24 * time.Hour)
		_, subRecent, invRecent := seedImportedStuckActive(t, env, "nmi_soft_recent",
			now.AddDate(0, -3, 0), dueRecent, rolledRecent, dueRecent.Add(9*time.Hour),
			"200", "Insufficient funds", true)

		dueBacklog := now.Add(-20 * 24 * time.Hour).Truncate(24 * time.Hour)
		rolledBacklog := dueBacklog.Add(30 * 24 * time.Hour)
		_, subBacklog, invBacklog := seedImportedStuckActive(t, env, "nmi_soft_backlog",
			now.AddDate(0, -3, 0), dueBacklog, rolledBacklog, dueBacklog.Add(9*time.Hour),
			"200", "Insufficient funds", true)

		// Delayed-start subscription: declined on started_at with NO open invoice yet.
		dueDelayed := now.Add(-1 * 24 * time.Hour).Truncate(24 * time.Hour)
		rolledDelayed := dueDelayed.Add(30 * 24 * time.Hour)
		_, subDelayed, _ := seedImportedStuckActive(t, env, "nmi_soft_delayed",
			dueDelayed, dueDelayed, rolledDelayed, dueDelayed.Add(9*time.Hour),
			"200", "Insufficient funds", false)

		// Before settlement, CheckDeclinedActiveSubscription must flag all 3 stuck rows.
		before := auditViolations(t, env)
		require.Equal(t, int64(3), before[invariants.CheckDeclinedActiveSubscription].ViolationCount)

		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			return env.database.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: env.mid.UUID(), PspID: env.pspID, EventDomain: HistoryCursor, WatermarkAt: now.Add(-HotHistoryWindow),
			})
		}))

		v := newVerifier(env)
		settled, hadDeferred, err := v.settleHotWindowSubscriptions(env.mctx, env.mid, env.pspID, now)
		require.NoError(t, err)
		require.Equal(t, 3, settled)
		require.True(t, hadDeferred)

		for _, tc := range []struct {
			name        string
			subID       uuid.UUID
			invID       uuid.UUID
			wantDue     time.Time
			wantResumed bool
		}{
			{"recent", subRecent, invRecent, dueRecent, false},
			{"backlog_20d", subBacklog, invBacklog, dueBacklog, true},
			{"delayed_no_open_inv", subDelayed, uuid.Nil, dueDelayed, false},
		} {
			var status string
			var dunningState *string
			var periodEnd *time.Time
			require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
				`SELECT status, dunning_state, current_period_ends_at FROM `+env.schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
				env.mid.UUID(), tc.subID).Scan(&status, &dunningState, &periodEnd))
			require.Equal(t, "past_due", status, tc.name)
			require.NotNil(t, dunningState, tc.name)
			require.Equal(t, "retrying", *dunningState, tc.name)
			require.NotNil(t, periodEnd, tc.name)
			require.True(t, periodEnd.Equal(tc.wantDue), "%s: want periodEnd=%s got=%s", tc.name, tc.wantDue, periodEnd)

			var declines int32
			var nextAttempt, resumedAt *time.Time
			var invID uuid.UUID
			require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
				`SELECT id, dunning_declines, next_collection_attempt_at, dunning_resumed_at
				 FROM `+env.schema+`.invoices
				 WHERE merchant_id = $1 AND subscription_id = $2 AND status = 'open' AND subscription_bill_kind = 'renewal'`,
				env.mid.UUID(), tc.subID).Scan(&invID, &declines, &nextAttempt, &resumedAt))
			if tc.invID != uuid.Nil {
				require.Equal(t, tc.invID, invID, tc.name)
			}
			require.Equal(t, int32(1), declines, tc.name)
			require.NotNil(t, nextAttempt, tc.name)
			if tc.wantResumed {
				require.NotNil(t, resumedAt, "%s: backlog decline past window must anchor dunning_resumed_at", tc.name)
				require.False(t, nextAttempt.Before(now), "%s: backlogged retry must be anchored at now", tc.name)
			}

			// Verify unearned access beyond due is revoked.
			var unearned int
			require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
				`SELECT count(*) FROM `+env.schema+`.product_access
				 WHERE merchant_id = $1 AND source_type = 'subscription' AND source_id = $2
				   AND revoked_at IS NULL AND deleted_at IS NULL AND ends_at > $3`,
				env.mid.UUID(), tc.subID.String(), tc.wantDue).Scan(&unearned))
			require.Zero(t, unearned, "%s: unearned access through rolled future end must be revoked", tc.name)
		}

		// All 8 invariants must now be clean.
		after := auditViolations(t, env)
		for name, r := range after {
			require.Zero(t, r.ViolationCount, "invariant %s should have 0 violations after settlement", name)
		}

		// Second pass is an idempotent no-op.
		settled2, hadDeferred2, err := v.settleHotWindowSubscriptions(env.mctx, env.mid, env.pspID, now)
		require.NoError(t, err)
		require.Zero(t, settled2)
		require.False(t, hadDeferred2)
	})

	t.Run("hard_fix_payment_method_decline_within_6mo_awaits_method_and_pauses_nmi_schedule", func(t *testing.T) {
		env := setupOrderTestEnv(t, "stuck_hard", now)
		dueAt := now.Add(-18 * 24 * time.Hour).Truncate(24 * time.Hour)
		rolledEnd := dueAt.Add(30 * 24 * time.Hour)
		_, subID, invID := seedImportedStuckActive(t, env, "nmi_hard_expired",
			now.AddDate(0, -2, 0), dueAt, rolledEnd, dueAt.Add(8*time.Hour),
			"223", "Expired card", true)

		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			return env.database.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: env.mid.UUID(), PspID: env.pspID, EventDomain: HistoryCursor, WatermarkAt: now.Add(-HotHistoryWindow),
			})
		}))

		v := newVerifier(env)
		settled, hadDeferred, err := v.settleHotWindowSubscriptions(env.mctx, env.mid, env.pspID, now)
		require.NoError(t, err)
		require.Equal(t, 1, settled)
		require.True(t, hadDeferred)

		var status string
		var dunningState *string
		var periodEnd *time.Time
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT status, dunning_state, current_period_ends_at FROM `+env.schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			env.mid.UUID(), subID).Scan(&status, &dunningState, &periodEnd))
		require.Equal(t, "past_due", status)
		require.NotNil(t, dunningState)
		require.Equal(t, "awaiting_method", *dunningState)
		require.NotNil(t, periodEnd)
		require.True(t, periodEnd.Equal(dueAt))

		var wait *string
		var endsAt, nextAttempt *time.Time
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT dunning_wait, dunning_ends_at, next_collection_attempt_at FROM `+env.schema+`.invoices WHERE merchant_id = $1 AND id = $2`,
			env.mid.UUID(), invID).Scan(&wait, &endsAt, &nextAttempt))
		require.NotNil(t, wait)
		require.Equal(t, string(collection.WaitPaymentMethod), *wait)
		require.Nil(t, nextAttempt)
		require.NotNil(t, endsAt)
		require.True(t, endsAt.After(now), "awaiting_method window must extend past now so customer can update their card")

		// nmi_schedule_pause must be queued in billing.actions.
		var pauseActions int
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+env.schema+`.actions
			 WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'nmi_schedule_pause'`,
			env.mid.UUID(), subID).Scan(&pauseActions))
		require.Equal(t, 1, pauseActions)

		// Unearned access revoked and all invariants clean.
		var unearned int
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+env.schema+`.product_access
			 WHERE merchant_id = $1 AND source_type = 'subscription' AND source_id = $2
			   AND revoked_at IS NULL AND deleted_at IS NULL AND ends_at > $3`,
			env.mid.UUID(), subID.String(), dueAt).Scan(&unearned))
		require.Zero(t, unearned)
		for name, r := range auditViolations(t, env) {
			require.Zero(t, r.ViolationCount, "invariant %s should have 0 violations", name)
		}
	})

	t.Run("unpaid_past_6mo_resume_cutoff_ends_unpaid_cutoff_revokes_access_and_queues_cancel", func(t *testing.T) {
		env := setupOrderTestEnv(t, "stuck_cutoff", now)
		dueAt := now.Add(-15 * 24 * time.Hour).Truncate(24 * time.Hour)
		rolledEnd := dueAt.Add(30 * 24 * time.Hour)
		// Started 12 months ago, zero approved payments.
		_, subID, _ := seedImportedStuckActive(t, env, "nmi_cutoff_12m",
			now.AddDate(-1, 0, 0), dueAt, rolledEnd, dueAt.Add(9*time.Hour),
			"200", "Insufficient funds", true)

		// Mark PSP stale to verify WithProviderRead lets verified history settlement apply.
		_, err := env.database.DataPool().Exec(t.Context(),
			`INSERT INTO `+env.schema+`.psp_sync_state (merchant_id, psp_id, stale_since) VALUES ($1, $2, $3)
			 ON CONFLICT (merchant_id, psp_id, card_vault_id) DO UPDATE SET stale_since = EXCLUDED.stale_since, read_at = NULL`,
			env.mid.UUID(), env.pspID, now.Add(-time.Hour))
		require.NoError(t, err)

		// HistoryCursor past ResumeCutoff (7 months ago).
		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			return env.database.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: env.mid.UUID(), PspID: env.pspID, EventDomain: HistoryCursor, WatermarkAt: now.AddDate(0, -7, 0),
			})
		}))

		v := newVerifier(env)
		settled, hadDeferred, err := v.settleHotWindowSubscriptions(env.mctx, env.mid, env.pspID, now)
		require.NoError(t, err)
		require.Equal(t, 1, settled)
		require.True(t, hadDeferred)

		var status string
		var endReason *string
		var endedAt, delAt *time.Time
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT status, end_reason, ended_at, deletion_scheduled_at FROM `+env.schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			env.mid.UUID(), subID).Scan(&status, &endReason, &endedAt, &delAt))
		require.Equal(t, "ended", status)
		require.NotNil(t, endReason)
		require.Equal(t, "unpaid_cutoff", *endReason)
		require.NotNil(t, endedAt)
		require.False(t, endedAt.After(now), "ended_at must not be in the future (got %s)", endedAt)
		require.NotNil(t, delAt)

		var cancelActions int
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+env.schema+`.actions
			 WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'provider_cancel'`,
			env.mid.UUID(), subID).Scan(&cancelActions))
		require.Equal(t, 1, cancelActions)

		var liveAccess int
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+env.schema+`.product_access
			 WHERE merchant_id = $1 AND source_type = 'subscription' AND source_id = $2
			   AND revoked_at IS NULL AND deleted_at IS NULL AND (ends_at IS NULL OR ends_at > $3)`,
			env.mid.UUID(), subID.String(), now).Scan(&liveAccess))
		require.Zero(t, liveAccess)

		for name, r := range auditViolations(t, env) {
			require.Zero(t, r.ViolationCount, "invariant %s should have 0 violations", name)
		}
	})

	t.Run("non_recoverable_decline_ends_immediately_revokes_access_and_queues_cancel", func(t *testing.T) {
		env := setupOrderTestEnv(t, "stuck_nonrec", now)
		dueFraud := now.Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		rolledFraud := dueFraud.Add(30 * 24 * time.Hour)
		_, subFraud, _ := seedImportedStuckActive(t, env, "nmi_nonrec_fraud",
			now.AddDate(0, -2, 0), dueFraud, rolledFraud, dueFraud.Add(7*time.Hour),
			"253", "Pick up card - SF", true)

		dueStop := now.Add(-3 * 24 * time.Hour).Truncate(24 * time.Hour)
		rolledStop := dueStop.Add(30 * 24 * time.Hour)
		_, subStop, _ := seedImportedStuckActive(t, env, "nmi_nonrec_stop",
			now.AddDate(0, -2, 0), dueStop, rolledStop, dueStop.Add(7*time.Hour),
			"200", "Customer requested stop of all recurring payments", true)

		// Even with stale_since open on psp_sync_state and HistoryCursor only at -35d,
		// non_recoverable declines must end immediately (never held as active).
		_, err := env.database.DataPool().Exec(t.Context(),
			`INSERT INTO `+env.schema+`.psp_sync_state (merchant_id, psp_id, stale_since) VALUES ($1, $2, $3)
			 ON CONFLICT (merchant_id, psp_id, card_vault_id) DO UPDATE SET stale_since = EXCLUDED.stale_since, read_at = NULL`,
			env.mid.UUID(), env.pspID, now.Add(-time.Hour))
		require.NoError(t, err)
		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			return env.database.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: env.mid.UUID(), PspID: env.pspID, EventDomain: HistoryCursor, WatermarkAt: now.Add(-HotHistoryWindow),
			})
		}))

		v := newVerifier(env)
		settled, hadDeferred, err := v.settleHotWindowSubscriptions(env.mctx, env.mid, env.pspID, now)
		require.NoError(t, err)
		require.Equal(t, 2, settled)
		require.True(t, hadDeferred)

		for _, id := range []uuid.UUID{subFraud, subStop} {
			var status string
			var endReason *string
			var endedAt, delAt *time.Time
			require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
				`SELECT status, end_reason, ended_at, deletion_scheduled_at FROM `+env.schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
				env.mid.UUID(), id).Scan(&status, &endReason, &endedAt, &delAt))
			require.Equal(t, "ended", status)
			require.NotNil(t, endReason)
			require.Equal(t, "dunning_exhausted", *endReason)
			require.NotNil(t, endedAt)
			require.False(t, endedAt.After(now))
			require.NotNil(t, delAt)

			var cancelActions int
			require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
				`SELECT count(*) FROM `+env.schema+`.actions
				 WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'provider_cancel'`,
				env.mid.UUID(), id).Scan(&cancelActions))
			require.Equal(t, 1, cancelActions)

			var liveAccess int
			require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
				`SELECT count(*) FROM `+env.schema+`.product_access
				 WHERE merchant_id = $1 AND source_type = 'subscription' AND source_id = $2
				   AND revoked_at IS NULL AND deleted_at IS NULL AND (ends_at IS NULL OR ends_at > $3)`,
				env.mid.UUID(), id.String(), now).Scan(&liveAccess))
			require.Zero(t, liveAccess)
		}

		for name, r := range auditViolations(t, env) {
			require.Zero(t, r.ViolationCount, "invariant %s should have 0 violations", name)
		}
	})

	t.Run("paid_and_passed_over_active_subscriptions_are_untouched", func(t *testing.T) {
		env := setupOrderTestEnv(t, "stuck_safe", now)
		dueAt := now.Add(-5 * 24 * time.Hour).Truncate(24 * time.Hour)
		rolledEnd := dueAt.Add(30 * 24 * time.Hour)

		// 1. Subscription whose cycle already has an approved payment stays active.
		custPaid, subPaid, _ := seedImportedStuckActive(t, env, "nmi_safe_paid",
			now.AddDate(0, -3, 0), dueAt, rolledEnd, dueAt.Add(9*time.Hour),
			"200", "Insufficient funds", false)
		paidInvID := uuid.New()
		_, err := env.database.DataPool().Exec(t.Context(),
			`INSERT INTO `+env.schema+`.invoices (id, merchant_id, customer_id, subscription_id, psp_id, origin, status, payment_status, collection_method, collection_owner, subscription_bill_kind, currency, subtotal, total, number, period_starts_at, period_ends_at, due_at, finalized_at, completed_at, dunning_declines, dunning_transient_declines)
			 VALUES ($1, $2, $3, $4, $5, 'subscription', 'paid', 'succeeded', 'charge_automatically', 'nmi_schedule', 'renewal', 'USD', 10000000, 10000000, 9001, $6, $7, $6, $6, $8, 0, 0)`,
			paidInvID, env.mid.UUID(), custPaid, subPaid, env.pspID, dueAt, rolledEnd, dueAt.Add(8*time.Hour))
		require.NoError(t, err)
		_, err = env.database.DataPool().Exec(t.Context(),
			`INSERT INTO `+env.schema+`.payments (id, merchant_id, customer_id, subscription_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, occurred_at)
			 VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'nmi', 'tx_paid_ok', 10000000, 'USD', $7)`,
			uuid.New(), env.mid.UUID(), custPaid, subPaid, paidInvID, env.pspID, dueAt.Add(8*time.Hour))
		require.NoError(t, err)

		// 2. Passed-over NMI subscription (missed renewal voided, current_period_ends_at advanced to nextBill) stays active.
		missedDue := now.Add(-28 * 24 * time.Hour).Truncate(24 * time.Hour)
		nextBill := now.Add(2 * 24 * time.Hour).Truncate(24 * time.Hour)
		_, subPassOver, voidInv := seedImportedStuckActive(t, env, "nmi_safe_passover",
			now.AddDate(0, -3, 0), missedDue, nextBill, missedDue.Add(2*time.Hour),
			"200", "Insufficient funds", true)
		_, err = env.database.DataPool().Exec(t.Context(),
			`UPDATE `+env.schema+`.invoices SET status = 'void', voided_at = $3 WHERE merchant_id = $1 AND id = $2`,
			env.mid.UUID(), voidInv, now.Add(-time.Hour))
		require.NoError(t, err)

		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			return env.database.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: env.mid.UUID(), PspID: env.pspID, EventDomain: HistoryCursor, WatermarkAt: now.Add(-HotHistoryWindow),
			})
		}))

		v := newVerifier(env)
		settled, hadDeferred, err := v.settleHotWindowSubscriptions(env.mctx, env.mid, env.pspID, now)
		require.NoError(t, err)
		require.Zero(t, settled)
		require.False(t, hadDeferred)

		for _, id := range []uuid.UUID{subPaid, subPassOver} {
			var status string
			require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
				`SELECT status FROM `+env.schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
				env.mid.UUID(), id).Scan(&status))
			require.Equal(t, "active", status)
		}
	})
}
