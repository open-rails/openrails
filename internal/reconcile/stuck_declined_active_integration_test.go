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
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/invariants"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/subscriptionderive"
	"github.com/open-rails/openrails/internal/subscriptionlog"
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
				return recordScheduleAttempts(payments.ObservedVia(ctx, "pull"), env.database.Gen(ctx), sub, []RemoteTransaction{txn})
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

	countSubAccessAfter := func(t *testing.T, env *orderTestEnv, custID, subID uuid.UUID, after time.Time) int {
		t.Helper()
		entSvc := entitlements.NewEntitlementService(env.database, clockwork.NewFakeClockAt(now))
		rows, _, err := entSvc.ListProductAccessPage(env.mctx, entitlements.ProductAccessFilter{
			Customers: []uuid.UUID{custID},
		}, nil, 50)
		require.NoError(t, err)
		n := 0
		for _, r := range rows {
			if r.SourceType == "subscription" && r.SourceID == subID.String() &&
				r.RevokedAt == nil && (r.EndsAt == nil || r.EndsAt.After(after)) {
				n++
			}
		}
		return n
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

	t.Run("expired_cycle_waits_for_a_current_schedule_read", func(t *testing.T) {
		env := setupOrderTestEnv(t, "stuck_expired_cycle", now)
		due := now.Add(-31 * 24 * time.Hour).Truncate(24 * time.Hour)
		_, subID, invID := seedImportedStuckActive(t, env, "nmi_expired_cycle",
			now.AddDate(0, -3, 0), due, due.Add(30*24*time.Hour), due.Add(9*time.Hour),
			"202", "Insufficient funds", true)

		settled, _, err := newVerifier(env).settleHotWindowSubscriptions(env.mctx, env.mid, env.pspID, now)
		require.NoError(t, err)
		require.Zero(t, settled)
		var resumed bool
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM `+env.schema+`.subscription_facts
			 WHERE merchant_id = $1 AND subscription_id = $2 AND fact_type = 'collection_resumed')`,
			env.mid.UUID(), subID).Scan(&resumed))
		require.False(t, resumed, "history alone cannot resume an expired cycle")
		var next *time.Time
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT next_collection_attempt_at FROM `+env.schema+`.invoices WHERE merchant_id = $1 AND id = $2`,
			env.mid.UUID(), invID).Scan(&next))
		require.Nil(t, next)
	})

	t.Run("soft_retryable_decline_within_6mo_enters_past_due_retrying_with_dunning_schedule", func(t *testing.T) {
		env := setupOrderTestEnv(t, "stuck_soft", now)
		// Recent decline (2d ago, within 12d window) and backlogged hot-window decline (20d ago, past 12d window).
		dueRecent := now.Add(-2 * 24 * time.Hour).Truncate(24 * time.Hour)
		rolledRecent := dueRecent.Add(30 * 24 * time.Hour)
		custRecent, subRecent, invRecent := seedImportedStuckActive(t, env, "nmi_soft_recent",
			now.AddDate(0, -3, 0), dueRecent, rolledRecent, dueRecent.Add(9*time.Hour),
			"200", "Insufficient funds", true)

		dueBacklog := now.Add(-20 * 24 * time.Hour).Truncate(24 * time.Hour)
		rolledBacklog := dueBacklog.Add(30 * 24 * time.Hour)
		custBacklog, subBacklog, invBacklog := seedImportedStuckActive(t, env, "nmi_soft_backlog",
			now.AddDate(0, -3, 0), dueBacklog, rolledBacklog, dueBacklog.Add(9*time.Hour),
			"200", "Insufficient funds", true)

		// Delayed-start subscription: declined on started_at with NO open invoice yet.
		dueDelayed := now.Add(-1 * 24 * time.Hour).Truncate(24 * time.Hour)
		rolledDelayed := dueDelayed.Add(30 * 24 * time.Hour)
		custDelayed, subDelayed, _ := seedImportedStuckActive(t, env, "nmi_soft_delayed",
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
			custID      uuid.UUID
			subID       uuid.UUID
			invID       uuid.UUID
			wantDue     time.Time
			wantResumed bool
		}{
			{"recent", custRecent, subRecent, invRecent, dueRecent, false},
			{"backlog_20d", custBacklog, subBacklog, invBacklog, dueBacklog, true},
			{"delayed_no_open_inv", custDelayed, subDelayed, uuid.Nil, dueDelayed, false},
		} {
			var status string
			var dunningState *string
			var periodEnd *time.Time
			require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
				`SELECT s.status,
				        `+env.schema+`.derive_dunning_state(s.status, s.collection_policy, dc.id IS NOT NULL, dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines),
				        s.current_period_ends_at
				 FROM `+env.schema+`.subscriptions s
				 LEFT JOIN LATERAL (
				     SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
				       FROM `+env.schema+`.invoices i
				      WHERE s.status = 'past_due' AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
				        AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
				        AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
				      ORDER BY i.created_at, i.id LIMIT 1
				 ) dc ON true
				 WHERE s.merchant_id = $1 AND s.id = $2`,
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
			require.Zero(t, countSubAccessAfter(t, env, tc.custID, tc.subID, tc.wantDue), "%s: unearned access through rolled future end must be revoked", tc.name)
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
		custID, subID, invID := seedImportedStuckActive(t, env, "nmi_hard_expired",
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
			`SELECT s.status,
			        `+env.schema+`.derive_dunning_state(s.status, s.collection_policy, dc.id IS NOT NULL, dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines),
			        s.current_period_ends_at
			 FROM `+env.schema+`.subscriptions s
			 LEFT JOIN LATERAL (
			     SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
			       FROM `+env.schema+`.invoices i
			      WHERE s.status = 'past_due' AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
			        AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
			        AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
			      ORDER BY i.created_at, i.id LIMIT 1
			 ) dc ON true
			 WHERE s.merchant_id = $1 AND s.id = $2`,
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
		require.Zero(t, countSubAccessAfter(t, env, custID, subID, dueAt))
		for name, r := range auditViolations(t, env) {
			require.Zero(t, r.ViolationCount, "invariant %s should have 0 violations", name)
		}
	})

	t.Run("unpaid_past_6mo_resume_cutoff_ends_unpaid_cutoff_revokes_access_and_queues_cancel", func(t *testing.T) {
		env := setupOrderTestEnv(t, "stuck_cutoff", now)
		dueAt := now.Add(-15 * 24 * time.Hour).Truncate(24 * time.Hour)
		rolledEnd := dueAt.Add(30 * 24 * time.Hour)
		// Started 12 months ago, zero approved payments.
		custID, subID, _ := seedImportedStuckActive(t, env, "nmi_cutoff_12m",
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

		require.Zero(t, countSubAccessAfter(t, env, custID, subID, now))

		for name, r := range auditViolations(t, env) {
			require.Zero(t, r.ViolationCount, "invariant %s should have 0 violations", name)
		}
	})

	t.Run("non_recoverable_decline_ends_immediately_revokes_access_and_queues_cancel", func(t *testing.T) {
		env := setupOrderTestEnv(t, "stuck_nonrec", now)
		dueFraud := now.Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		rolledFraud := dueFraud.Add(30 * 24 * time.Hour)
		custFraud, subFraud, _ := seedImportedStuckActive(t, env, "nmi_nonrec_fraud",
			now.AddDate(0, -2, 0), dueFraud, rolledFraud, dueFraud.Add(7*time.Hour),
			"253", "Pick up card - SF", true)

		dueStop := now.Add(-3 * 24 * time.Hour).Truncate(24 * time.Hour)
		rolledStop := dueStop.Add(30 * 24 * time.Hour)
		custStop, subStop, _ := seedImportedStuckActive(t, env, "nmi_nonrec_stop",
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

		for _, pair := range []struct{ custID, subID uuid.UUID }{{custFraud, subFraud}, {custStop, subStop}} {
			id := pair.subID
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

			require.Zero(t, countSubAccessAfter(t, env, pair.custID, id, now))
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

	t.Run("older_than_35d_declines_without_open_invoice_are_settled", func(t *testing.T) {
		env := setupOrderTestEnv(t, "stuck_old35d", now)
		invNum := int64(9100)
		seedPaidPayment := func(t *testing.T, custID, subID uuid.UUID, txnID string, paidAt time.Time) {
			t.Helper()
			invNum++
			invID := uuid.New()
			_, err := env.database.DataPool().Exec(t.Context(),
				`INSERT INTO `+env.schema+`.invoices (id, merchant_id, customer_id, subscription_id, psp_id, origin, status, payment_status, collection_method, collection_owner, subscription_bill_kind, currency, subtotal, total, number, period_starts_at, period_ends_at, due_at, finalized_at, completed_at, dunning_declines, dunning_transient_declines)
				 VALUES ($1, $2, $3, $4, $5, 'subscription', 'paid', 'succeeded', 'charge_automatically', 'nmi_schedule', 'renewal', 'USD', 10000000, 10000000, $6, $7, $8, $7, $7, $7, 0, 0)`,
				invID, env.mid.UUID(), custID, subID, env.pspID, invNum, paidAt, paidAt.Add(30*24*time.Hour))
			require.NoError(t, err)
			_, err = env.database.DataPool().Exec(t.Context(),
				`INSERT INTO `+env.schema+`.payments (id, merchant_id, customer_id, subscription_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, occurred_at)
				 VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'nmi', $7, 10000000, 'USD', $8)`,
				uuid.New(), env.mid.UUID(), custID, subID, invID, env.pspID, txnID, paidAt)
			require.NoError(t, err)
		}

		// 42d ago (> 35d hot_cutoff), current_period_starts_at IS NULL, no open renewal invoice.
		rolledSoft := now.Add(17 * 24 * time.Hour).Truncate(24 * time.Hour)
		dueSoft := rolledSoft.Add(-30 * 24 * time.Hour) // 13d ago
		declinedOld := now.Add(-42 * 24 * time.Hour)
		custSoft, subSoft, _ := seedImportedStuckActive(t, env, "nmi_old_soft",
			now.AddDate(0, -3, 0), dueSoft, rolledSoft, declinedOld,
			"202", "Insufficient funds", false)
		// Last approved payment 2.5 months ago (within 6m ResumeCutoff).
		seedPaidPayment(t, custSoft, subSoft, "tx_old_soft_paid", now.Add(-75*24*time.Hour))

		// >35d old fix_payment_method decline (223 expired_card) within 6m -> awaiting_method + nmi_schedule_pause.
		rolledHard := now.Add(18 * 24 * time.Hour).Truncate(24 * time.Hour)
		dueHard := rolledHard.Add(-30 * 24 * time.Hour)
		custHard, subHard, _ := seedImportedStuckActive(t, env, "nmi_old_hard",
			now.AddDate(0, -4, 0), dueHard, rolledHard, now.Add(-40*24*time.Hour),
			"223", "Expired card", false)
		_, err := env.database.DataPool().Exec(t.Context(),
			`UPDATE `+env.schema+`.payment_attempts SET reason = 'expired_card', action = 'fix_payment_method' WHERE merchant_id = $1 AND subscription_id = $2`,
			env.mid.UUID(), subHard)
		require.NoError(t, err)
		seedPaidPayment(t, custHard, subHard, "tx_old_hard_paid", now.Add(-90*24*time.Hour))

		// >35d old decline whose last approved payment was >12 months ago -> ended (unpaid_cutoff) + provider_cancel.
		rolledOldEnd := now.Add(5 * 24 * time.Hour).Truncate(24 * time.Hour)
		dueOldEnd := rolledOldEnd.Add(-30 * 24 * time.Hour)
		custOldEnd, subOldEnd, _ := seedImportedStuckActive(t, env, "nmi_old_cutoff",
			now.AddDate(-2, 0, 0), dueOldEnd, rolledOldEnd, now.AddDate(-1, 0, 0),
			"201", "Do Not Honor", false)
		seedPaidPayment(t, custOldEnd, subOldEnd, "tx_old_cutoff_paid", now.AddDate(-1, -1, 0))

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

		// subSoft -> past_due / resumed_backlog (multi-cycle unpaid NMI schedule
		// with future rolled next_billing_at preserves full retry budget via
		// detectNMIResumedCase and anchors next_collection_attempt_at).
		var status string
		var dunningState *string
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT s.status,
			        `+env.schema+`.derive_dunning_state(s.status, s.collection_policy, dc.id IS NOT NULL, dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines)
			 FROM `+env.schema+`.subscriptions s
			 LEFT JOIN LATERAL (
			     SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
			       FROM `+env.schema+`.invoices i
			      WHERE s.status = 'past_due' AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
			        AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
			        AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
			      ORDER BY i.created_at, i.id LIMIT 1
			 ) dc ON true
			 WHERE s.merchant_id = $1 AND s.id = $2`,
			env.mid.UUID(), subSoft).Scan(&status, &dunningState))
		require.Equal(t, "past_due", status)
		require.NotNil(t, dunningState)
		require.Equal(t, "resumed_backlog", *dunningState)

		// subHard -> past_due / awaiting_method + nmi_schedule_pause.
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT s.status,
			        `+env.schema+`.derive_dunning_state(s.status, s.collection_policy, dc.id IS NOT NULL, dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines)
			 FROM `+env.schema+`.subscriptions s
			 LEFT JOIN LATERAL (
			     SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
			       FROM `+env.schema+`.invoices i
			      WHERE s.status = 'past_due' AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
			        AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
			        AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
			      ORDER BY i.created_at, i.id LIMIT 1
			 ) dc ON true
			 WHERE s.merchant_id = $1 AND s.id = $2`,
			env.mid.UUID(), subHard).Scan(&status, &dunningState))
		require.Equal(t, "past_due", status)
		require.NotNil(t, dunningState)
		require.Equal(t, "awaiting_method", *dunningState)
		var pauseCnt int
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+env.schema+`.actions WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'nmi_schedule_pause'`,
			env.mid.UUID(), subHard).Scan(&pauseCnt))
		require.Equal(t, 1, pauseCnt)

		// subOldEnd -> ended (unpaid_cutoff) + provider_cancel.
		var endReason *string
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT status, end_reason FROM `+env.schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			env.mid.UUID(), subOldEnd).Scan(&status, &endReason))
		require.Equal(t, "ended", status)
		require.NotNil(t, endReason)
		require.Equal(t, "unpaid_cutoff", *endReason)
		var cancelCnt int
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+env.schema+`.actions WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'provider_cancel'`,
			env.mid.UUID(), subOldEnd).Scan(&cancelCnt))
		require.Equal(t, 1, cancelCnt)

		for name, r := range auditViolations(t, env) {
			require.Zero(t, r.ViolationCount, "invariant %s should have 0 violations after >35d settlement", name)
		}
	})

	t.Run("error_and_refused_active_subs_respect_resume_cutoff_and_dunning", func(t *testing.T) {
		env := setupOrderTestEnv(t, "stuck_errref", now)
		invNum := int64(9200)
		seedPaidPayment := func(t *testing.T, custID, subID uuid.UUID, txnID string, paidAt time.Time) {
			t.Helper()
			invNum++
			invID := uuid.New()
			_, err := env.database.DataPool().Exec(t.Context(),
				`INSERT INTO `+env.schema+`.invoices (id, merchant_id, customer_id, subscription_id, psp_id, origin, status, payment_status, collection_method, collection_owner, subscription_bill_kind, currency, subtotal, total, number, period_starts_at, period_ends_at, due_at, finalized_at, completed_at, dunning_declines, dunning_transient_declines)
				 VALUES ($1, $2, $3, $4, $5, 'subscription', 'paid', 'succeeded', 'charge_automatically', 'nmi_schedule', 'renewal', 'USD', 10000000, 10000000, $6, $7, $8, $7, $7, $7, 0, 0)`,
				invID, env.mid.UUID(), custID, subID, env.pspID, invNum, paidAt, paidAt.Add(30*24*time.Hour))
			require.NoError(t, err)
			_, err = env.database.DataPool().Exec(t.Context(),
				`INSERT INTO `+env.schema+`.payments (id, merchant_id, customer_id, subscription_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, occurred_at)
				 VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'nmi', $7, 10000000, 'USD', $8)`,
				uuid.New(), env.mid.UUID(), custID, subID, invID, env.pspID, txnID, paidAt)
			require.NoError(t, err)
		}

		// 1. Repeated 400 General error (outcome='error'), last approved 9 months ago (>6m ResumeCutoff) -> ended + provider_cancel.
		dueErr := now.Add(-20 * 24 * time.Hour).Truncate(24 * time.Hour)
		rolledErr := dueErr.Add(30 * 24 * time.Hour)
		custErr, subErr, invErr := seedImportedStuckActive(t, env, "nmi_err_400",
			now.AddDate(-1, 0, 0), dueErr, rolledErr, dueErr.Add(9*time.Hour),
			"400", "General error", true)
		_, err := env.database.DataPool().Exec(t.Context(),
			`UPDATE `+env.schema+`.payment_attempts SET outcome = 'error' WHERE merchant_id = $1 AND subscription_id = $2`,
			env.mid.UUID(), subErr)
		require.NoError(t, err)
		seedPaidPayment(t, custErr, subErr, "tx_err_paid_9m", now.AddDate(0, -9, 0))

		// 2. Repeated 410 Invalid merchant ID (outcome='refused'), last approved 12 months ago (>6m ResumeCutoff) -> ended + provider_cancel.
		dueRefOld := now.Add(-15 * 24 * time.Hour).Truncate(24 * time.Hour)
		rolledRefOld := dueRefOld.Add(30 * 24 * time.Hour)
		custRefOld, subRefOld, _ := seedImportedStuckActive(t, env, "nmi_ref_410",
			now.AddDate(-1, -3, 0), dueRefOld, rolledRefOld, dueRefOld.Add(9*time.Hour),
			"410", "Invalid merchant ID", true)
		_, err = env.database.DataPool().Exec(t.Context(),
			`UPDATE `+env.schema+`.payment_attempts SET outcome = 'refused' WHERE merchant_id = $1 AND subscription_id = $2`,
			env.mid.UUID(), subRefOld)
		require.NoError(t, err)
		seedPaidPayment(t, custRefOld, subRefOld, "tx_ref_paid_12m", now.AddDate(-1, 0, 0))

		// 3. 440 Invalid amount (outcome='refused'), last approved 3 months ago (<6m ResumeCutoff) -> past_due/retrying.
		dueRefRecent := now.Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		rolledRefRecent := dueRefRecent.Add(30 * 24 * time.Hour)
		custRefRecent, subRefRecent, invRefRecent := seedImportedStuckActive(t, env, "nmi_ref_440",
			now.AddDate(0, -6, 0), dueRefRecent, rolledRefRecent, dueRefRecent.Add(9*time.Hour),
			"440", "Invalid amount", true)
		_, err = env.database.DataPool().Exec(t.Context(),
			`UPDATE `+env.schema+`.payment_attempts SET outcome = 'refused' WHERE merchant_id = $1 AND subscription_id = $2`,
			env.mid.UUID(), subRefRecent)
		require.NoError(t, err)
		seedPaidPayment(t, custRefRecent, subRefRecent, "tx_ref_paid_3m", now.AddDate(0, -3, 0))
		_ = invErr

		before := auditViolations(t, env)
		require.Equal(t, int64(3), before[invariants.CheckDeclinedActiveSubscription].ViolationCount)

		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			return env.database.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: env.mid.UUID(), PspID: env.pspID, EventDomain: HistoryCursor, WatermarkAt: now.AddDate(0, -7, 0),
			})
		}))

		v := newVerifier(env)
		settled, hadDeferred, err := v.settleHotWindowSubscriptions(env.mctx, env.mid, env.pspID, now)
		require.NoError(t, err)
		require.Equal(t, 3, settled)
		require.True(t, hadDeferred)

		for _, endedID := range []uuid.UUID{subErr, subRefOld} {
			var status string
			var endReason *string
			require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
				`SELECT status, end_reason FROM `+env.schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
				env.mid.UUID(), endedID).Scan(&status, &endReason))
			require.Equal(t, "ended", status)
			require.NotNil(t, endReason)
			require.Equal(t, "unpaid_cutoff", *endReason)
			var cancelCnt int
			require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
				`SELECT count(*) FROM `+env.schema+`.actions WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'provider_cancel'`,
				env.mid.UUID(), endedID).Scan(&cancelCnt))
			require.Equal(t, 1, cancelCnt)
		}

		var status string
		var dunningState *string
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT s.status,
			        `+env.schema+`.derive_dunning_state(s.status, s.collection_policy, dc.id IS NOT NULL, dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines)
			 FROM `+env.schema+`.subscriptions s
			 LEFT JOIN LATERAL (
			     SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
			       FROM `+env.schema+`.invoices i
			      WHERE s.status = 'past_due' AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
			        AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
			        AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
			      ORDER BY i.created_at, i.id LIMIT 1
			 ) dc ON true
			 WHERE s.merchant_id = $1 AND s.id = $2`,
			env.mid.UUID(), subRefRecent).Scan(&status, &dunningState))
		require.Equal(t, "past_due", status)
		require.NotNil(t, dunningState)
		require.Equal(t, "resumed_backlog", *dunningState)
		var nextAttempt *time.Time
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT next_collection_attempt_at FROM `+env.schema+`.invoices WHERE merchant_id = $1 AND id = $2`,
			env.mid.UUID(), invRefRecent).Scan(&nextAttempt))
		require.NotNil(t, nextAttempt)

		for name, r := range auditViolations(t, env) {
			require.Zero(t, r.ViolationCount, "invariant %s should have 0 violations after error/refused settlement", name)
		}
	})

	t.Run("fix_payment_method_avs_zip_and_resumed_backlog_enter_awaiting_method_without_manual_rebill", func(t *testing.T) {
		env := setupOrderTestEnv(t, "stuck_fixpm", now)
		v := newVerifier(env)
		lc := v.lifecycle()

		// Case A (Bug 2b): 201 Do Not Honor + IssuerCode 05 + AVS N (incorrect_zip -> fix_payment_method)
		// via applyDunnedDecline must transition to awaiting_method + dunning_wait='payment_method'
		// + nmi_schedule_pause (NOT retrying with next_collection_attempt_at).
		dueAVS := now.Add(-3 * 24 * time.Hour).Truncate(24 * time.Hour)
		_, _, subAVS := env.seedSub(t, "nmi_avs_zip", "active", now.AddDate(0, -4, 0), dueAVS.Add(-30*24*time.Hour), dueAVS)
		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := env.database.NewWithPgxTx(tx)
			if _, err := tx.Exec(ctx, `UPDATE `+env.schema+`.subscriptions SET provider_read_at = $3 WHERE merchant_id = $1 AND id = $2`,
				env.mid.UUID(), subAVS, now.Add(-time.Hour)); err != nil {
				return err
			}
			return observed.AcceptTerms(ctx, txdb, "nmi_subscription:nmi_avs_zip", observed.Terms{
				SubscriptionID: subAVS,
				PriceID:        env.priceID,
				Amount:         23_000_000,
				Currency:       "USD",
				FromDue:        dueAVS,
				Hours:          720,
			}, now)
		}))
		subModelAVS, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(env.mctx, subAVS)
		require.NoError(t, err)
		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			return recordScheduleAttempts(payments.ObservedVia(ctx, "pull"), env.database.Gen(ctx), subModelAVS, []RemoteTransaction{{
				TransactionID:  "tx_avs_zip_201",
				SubscriptionID: "nmi_avs_zip",
				Type:           TransactionTypeDecline,
				Success:        false,
				AmountCents:    2300,
				Currency:       "USD",
				OccurredAt:     dueAVS.Add(9 * time.Hour),
				DeclineCode:    "201",
				DeclineReason:  "Do Not Honor",
				Answer: decline.Evidence{
					Rail:       "nmi",
					Code:       "201",
					Text:       "Do Not Honor",
					IssuerCode: "05",
					IssuerText: "DECLINE",
					AVS:        "N",
				},
				ObservedBill: &observed.Bill{
					Kind:        "renewal",
					SourceKind:  observed.SourceCycle,
					PeriodStart: dueAVS,
					PeriodEnd:   dueAVS.Add(30 * 24 * time.Hour),
				},
			}})
		}))
		resAVS, err := lc.ReprojectAndSync(env.mctx, env.database, subAVS, now, subscriptions.ReprojectOptions{
			ProviderRead:   &subscriptionderive.ProviderReadPayload{ReadAt: now},
			IgnorePSPStale: true,
		})
		require.NoError(t, err)
		require.True(t, resAVS.Changed)

		var status string
		var dunningState *string
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT s.status,
			        `+env.schema+`.derive_dunning_state(s.status, s.collection_policy, dc.id IS NOT NULL, dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines)
			 FROM `+env.schema+`.subscriptions s
			 LEFT JOIN LATERAL (
			     SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
			       FROM `+env.schema+`.invoices i
			      WHERE s.status = 'past_due' AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
			        AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
			        AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
			      ORDER BY i.created_at, i.id LIMIT 1
			 ) dc ON true
			 WHERE s.merchant_id = $1 AND s.id = $2`,
			env.mid.UUID(), subAVS).Scan(&status, &dunningState))
		require.Equal(t, "past_due", status)
		require.NotNil(t, dunningState)
		require.Equal(t, "awaiting_method", *dunningState, "201 + AVS N (incorrect_zip) must enter awaiting_method, not retrying")

		var wait *string
		var nextAttempt *time.Time
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT dunning_wait, next_collection_attempt_at FROM `+env.schema+`.invoices
			 WHERE merchant_id = $1 AND subscription_id = $2 AND status = 'open' AND subscription_bill_kind = 'renewal'`,
			env.mid.UUID(), subAVS).Scan(&wait, &nextAttempt))
		require.NotNil(t, wait)
		require.Equal(t, string(collection.WaitPaymentMethod), *wait)
		require.Nil(t, nextAttempt, "fix_payment_method case must never schedule an automatic retry attempt")

		var pauseCnt int
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+env.schema+`.actions WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'nmi_schedule_pause'`,
			env.mid.UUID(), subAVS).Scan(&pauseCnt))
		require.Equal(t, 1, pauseCnt)

		// Case B (Bug 2a): TransitionResume on an active NMI sub whose latest non-verify attempt
		// is 222 Account Closed (fix_payment_method) must transition directly to awaiting_method
		// + dunning_wait='payment_method' + nmi_schedule_pause (NEVER resumed_backlog with next_collection_attempt_at).
		resumeDue := now.Add(-25 * 24 * time.Hour).Truncate(24 * time.Hour)
		custRes, _, subRes := env.seedSub(t, "nmi_resumed_222", "active", now.AddDate(0, -4, 0), time.Time{}, resumeDue.Add(30*24*time.Hour))
		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := env.database.NewWithPgxTx(tx)
			if _, err := tx.Exec(ctx,
				`UPDATE `+env.schema+`.subscriptions SET current_period_starts_at = NULL, current_period_ends_at = NULL, provider_read_at = $3 WHERE merchant_id = $1 AND id = $2`,
				env.mid.UUID(), subRes, now.Add(-time.Hour)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+env.schema+`.payment_attempts
				 (id, merchant_id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via, outcome, decline_cause, reason, action, response_code, response_text, issuer_code, transaction_id, amount, currency, attempted_at, renewal_due_at, subscription_id, step)
				 VALUES ($1, $2, $3, $4, 'nmi', 'rebill', 'nmi_schedule', 'saved', 'provider_schedule', 'pull', 'declined', 'customer', 'invalid_account', 'fix_payment_method', '222', 'Account Closed', '46', 'tx_res_222', 23000000, 'USD', $5, $6, $7, '')`,
				uuid.New(), env.mid.UUID(), custRes, env.pspID, resumeDue.Add(9*time.Hour), resumeDue, subRes); err != nil {
				return err
			}
			return observed.AcceptTerms(ctx, txdb, "nmi_subscription:nmi_resumed_222", observed.Terms{
				SubscriptionID: subRes,
				PriceID:        env.priceID,
				Amount:         23_000_000,
				Currency:       "USD",
				FromDue:        resumeDue.Add(30 * 24 * time.Hour),
				Hours:          720,
			}, now)
		}))
		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			return subscriptionlog.AppendFact(ctx, gen.New(tx), subscriptionlog.FactParams{
				MerchantID:     env.mid.UUID(),
				SubscriptionID: subRes,
				FactType:       subscriptionlog.FactCollectionResumed,
				EffectiveAt:    now,
				ObservedAt:     now,
				DedupeKey:      "collection_resumed:nmi_resumed_222",
				Source:         "reconcile",
				Payload: map[string]any{
					"due":        resumeDue,
					"resumed_at": now,
				},
			})
		}))
		resRes, err := lc.ReprojectAndSync(env.mctx, env.database, subRes, now, subscriptions.ReprojectOptions{
			ProviderRead:   &subscriptionderive.ProviderReadPayload{ReadAt: now},
			IgnorePSPStale: true,
		})
		require.NoError(t, err)
		require.True(t, resRes.Changed)

		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT s.status,
			        `+env.schema+`.derive_dunning_state(s.status, s.collection_policy, dc.id IS NOT NULL, dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines)
			 FROM `+env.schema+`.subscriptions s
			 LEFT JOIN LATERAL (
			     SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
			       FROM `+env.schema+`.invoices i
			      WHERE s.status = 'past_due' AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
			        AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
			        AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
			      ORDER BY i.created_at, i.id LIMIT 1
			 ) dc ON true
			 WHERE s.merchant_id = $1 AND s.id = $2`,
			env.mid.UUID(), subRes).Scan(&status, &dunningState))
		require.Equal(t, "past_due", status)
		require.NotNil(t, dunningState)
		require.Equal(t, "awaiting_method", *dunningState, "resumed sub with 222 fix_payment_method must move to awaiting_method, not resumed_backlog")

		var endsAt *time.Time
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT dunning_wait, next_collection_attempt_at, dunning_ends_at FROM `+env.schema+`.invoices
			 WHERE merchant_id = $1 AND subscription_id = $2 AND status = 'open' AND subscription_bill_kind = 'renewal'`,
			env.mid.UUID(), subRes).Scan(&wait, &nextAttempt, &endsAt))
		require.NotNil(t, wait)
		require.Equal(t, string(collection.WaitPaymentMethod), *wait)
		require.Nil(t, nextAttempt, "resumed fix_payment_method sub must never leave next_collection_attempt_at set for manual_rebill")
		require.NotNil(t, endsAt)
		require.True(t, endsAt.After(now), "awaiting_method deadline must anchor from now so customer has a full recovery window")

		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+env.schema+`.actions WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'nmi_schedule_pause'`,
			env.mid.UUID(), subRes).Scan(&pauseCnt))
		require.Equal(t, 1, pauseCnt)

		// Case C: TransitionResume when an older 222 decline predates a newer settled
		// payment must NOT wrongly force awaiting_method (it resumes normally).
		resumePaidDue := now.Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		custResPaid, _, subResPaid := env.seedSub(t, "nmi_resumed_after_paid", "active", now.AddDate(0, -4, 0), time.Time{}, resumePaidDue.Add(30*24*time.Hour))
		lastPaidAt := now.Add(-40 * 24 * time.Hour)
		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := env.database.NewWithPgxTx(tx)
			if _, err := tx.Exec(ctx,
				`UPDATE `+env.schema+`.subscriptions SET current_period_starts_at = NULL, current_period_ends_at = NULL, provider_read_at = $3 WHERE merchant_id = $1 AND id = $2`,
				env.mid.UUID(), subResPaid, now.Add(-time.Hour)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+env.schema+`.payment_attempts
				 (id, merchant_id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via, outcome, decline_cause, reason, action, response_code, response_text, transaction_id, amount, currency, attempted_at, renewal_due_at, subscription_id, step)
				 VALUES ($1, $2, $3, $4, 'nmi', 'rebill', 'nmi_schedule', 'saved', 'provider_schedule', 'pull', 'declined', 'customer', 'invalid_account', 'fix_payment_method', '222', 'Account Closed', 'tx_old_222', 23000000, 'USD', $5, $6, $7, '')`,
				uuid.New(), env.mid.UUID(), custResPaid, env.pspID, lastPaidAt.Add(-30*24*time.Hour), lastPaidAt.Add(-30*24*time.Hour).Truncate(24*time.Hour), subResPaid); err != nil {
				return err
			}
			paidInvID := uuid.New()
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+env.schema+`.invoices (id, merchant_id, customer_id, subscription_id, psp_id, origin, status, payment_status, collection_method, collection_owner, subscription_bill_kind, currency, subtotal, total, number, period_starts_at, period_ends_at, due_at, finalized_at, completed_at, dunning_declines, dunning_transient_declines)
				 VALUES ($1, $2, $3, $4, $5, 'subscription', 'paid', 'succeeded', 'charge_automatically', 'nmi_schedule', 'renewal', 'USD', 23000000, 23000000, 9301, $6, $7, $6, $6, $6, 0, 0)`,
				paidInvID, env.mid.UUID(), custResPaid, subResPaid, env.pspID, lastPaidAt, lastPaidAt.Add(30*24*time.Hour)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+env.schema+`.payments (id, merchant_id, customer_id, subscription_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, occurred_at)
				 VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'nmi', 'tx_paid_newer', 23000000, 'USD', $7)`,
				uuid.New(), env.mid.UUID(), custResPaid, subResPaid, paidInvID, env.pspID, lastPaidAt); err != nil {
				return err
			}
			return observed.AcceptTerms(ctx, txdb, "nmi_subscription:nmi_resumed_after_paid", observed.Terms{
				SubscriptionID: subResPaid,
				PriceID:        env.priceID,
				Amount:         23_000_000,
				Currency:       "USD",
				FromDue:        resumePaidDue.Add(30 * 24 * time.Hour),
				Hours:          720,
			}, now)
		}))
		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			return subscriptionlog.AppendFact(ctx, gen.New(tx), subscriptionlog.FactParams{
				MerchantID:     env.mid.UUID(),
				SubscriptionID: subResPaid,
				FactType:       subscriptionlog.FactCollectionResumed,
				EffectiveAt:    now,
				ObservedAt:     now,
				DedupeKey:      "collection_resumed:nmi_resumed_after_paid",
				Source:         "reconcile",
				Payload: map[string]any{
					"period_start": lastPaidAt,
					"due":          resumePaidDue,
					"resumed_at":   now,
				},
			})
		}))
		resPaid, err := lc.ReprojectAndSync(env.mctx, env.database, subResPaid, now, subscriptions.ReprojectOptions{
			ProviderRead:   &subscriptionderive.ProviderReadPayload{ReadAt: now},
			IgnorePSPStale: true,
		})
		require.NoError(t, err)
		require.True(t, resPaid.Changed)
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT s.status,
			        `+env.schema+`.derive_dunning_state(s.status, s.collection_policy, dc.id IS NOT NULL, dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines)
			 FROM `+env.schema+`.subscriptions s
			 LEFT JOIN LATERAL (
			     SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
			       FROM `+env.schema+`.invoices i
			      WHERE s.status = 'past_due' AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
			        AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
			        AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
			      ORDER BY i.created_at, i.id LIMIT 1
			 ) dc ON true
			 WHERE s.merchant_id = $1 AND s.id = $2`,
			env.mid.UUID(), subResPaid).Scan(&status, &dunningState))
		require.Equal(t, "past_due", status)
		require.NotNil(t, dunningState)
		require.Equal(t, "resumed_backlog", *dunningState, "stale pre-payment 222 decline must not block resumed_backlog")
	})

	t.Run("ending_nmi_sub_voids_open_renewal_invoices_and_expiring_window_anchors_now", func(t *testing.T) {
		env := setupOrderTestEnv(t, "stuck_void_win", now)

		// 1. Unpaid past 6mo cutoff with an open nmi_schedule renewal invoice ->
		// ending via unpaid_cutoff must VOID the open renewal invoice and emit invoice.voided.
		dueCutoff := now.Add(-15 * 24 * time.Hour).Truncate(24 * time.Hour)
		_, subCutoff, invCutoff := seedImportedStuckActive(t, env, "nmi_void_cutoff",
			now.AddDate(-1, 0, 0), dueCutoff, dueCutoff.Add(30*24*time.Hour), dueCutoff.Add(9*time.Hour),
			"200", "Insufficient funds", true)

		// 2. Non-recoverable decline with an open nmi_schedule renewal invoice ->
		// ending via FailMembership must VOID the open renewal invoice and emit invoice.voided.
		dueNonRec := now.Add(-3 * 24 * time.Hour).Truncate(24 * time.Hour)
		_, subNonRec, invNonRec := seedImportedStuckActive(t, env, "nmi_void_nonrec",
			now.AddDate(0, -2, 0), dueNonRec, dueNonRec.Add(30*24*time.Hour), dueNonRec.Add(9*time.Hour),
			"253", "Fraud suspected", true)

		// 3. Decline 9.9 days old (only ~2h left before original 10d caseEnd, next retry 8d overdue):
		// ensureActiveDunningCaseWindow must anchor dunning_resumed_at and next_collection_attempt_at onto now.
		dueExpiring := now.Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		declinedExpiring := now.Add(-10*24*time.Hour + 2*time.Hour)
		_, subExpiring, invExpiring := seedImportedStuckActive(t, env, "nmi_expiring_window",
			now.AddDate(0, -2, 0), dueExpiring, dueExpiring.Add(30*24*time.Hour), declinedExpiring,
			"202", "Insufficient funds", true)

		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			return env.database.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: env.mid.UUID(), PspID: env.pspID, EventDomain: HistoryCursor, WatermarkAt: now.AddDate(0, -7, 0),
			})
		}))

		v := newVerifier(env)
		settled, _, err := v.settleHotWindowSubscriptions(env.mctx, env.mid, env.pspID, now)
		require.NoError(t, err)
		require.Equal(t, 3, settled)

		// Both ended subscriptions must have their open nmi_schedule renewal invoices VOIDED.
		for _, tc := range []struct {
			name  string
			subID uuid.UUID
			invID uuid.UUID
		}{
			{"unpaid_cutoff", subCutoff, invCutoff},
			{"non_recoverable", subNonRec, invNonRec},
		} {
			var subStatus, invStatus string
			var voidedAt, nextAttempt, dunningEndsAt *time.Time
			var dunningWait *string
			require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
				`SELECT status FROM `+env.schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
				env.mid.UUID(), tc.subID).Scan(&subStatus), tc.name)
			require.Equal(t, "ended", subStatus, tc.name)

			require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
				`SELECT status, voided_at, next_collection_attempt_at, dunning_wait, dunning_ends_at
				 FROM `+env.schema+`.invoices WHERE merchant_id = $1 AND id = $2`,
				env.mid.UUID(), tc.invID).Scan(&invStatus, &voidedAt, &nextAttempt, &dunningWait, &dunningEndsAt), tc.name)
			require.Equal(t, "void", invStatus, "%s: ended sub must void its open renewal invoice", tc.name)
			require.NotNil(t, voidedAt, tc.name)
			require.Nil(t, nextAttempt, tc.name)
			require.Nil(t, dunningWait, tc.name)
			require.Nil(t, dunningEndsAt, tc.name)

			var voidedEvents int
			require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
				`SELECT count(*) FROM `+env.schema+`.eventlog_events
				 WHERE merchant_id = $1 AND subject_id = $2 AND event_type = 'invoice.voided'`,
				env.mid.UUID(), "in_"+tc.invID.String()).Scan(&voidedEvents), tc.name)
			require.Equal(t, 1, voidedEvents, "%s: voiding open renewal invoice must emit invoice.voided", tc.name)
		}

		// The 9.9-day-old decline must have dunning_resumed_at and next_collection_attempt_at anchored at now.
		var resumedAt, nextAttempt *time.Time
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT dunning_resumed_at, next_collection_attempt_at FROM `+env.schema+`.invoices WHERE merchant_id = $1 AND id = $2`,
			env.mid.UUID(), invExpiring).Scan(&resumedAt, &nextAttempt))
		require.NotNil(t, resumedAt, "9.9d-old decline with <24h left must anchor dunning_resumed_at onto now")
		require.True(t, resumedAt.Equal(now))
		require.NotNil(t, nextAttempt)
		require.True(t, nextAttempt.Equal(now), "overdue retry on expiring window must anchor next_collection_attempt_at onto now")
		_ = subExpiring
	})
}
