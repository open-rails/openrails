//go:build integration

package reconcile

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func TestDelayedStartNMIDeclineOnStartedAtTransitionsPastDueAndRevokesAccess(t *testing.T) {
	now := time.Date(2026, 12, 13, 0, 30, 0, 0, time.UTC)
	startDate := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	nextBill := time.Date(2027, 1, 11, 0, 0, 0, 0, time.UTC)

	t.Run("backward_walked_delayed_start_decline_on_started_at_duns_and_revokes_access", func(t *testing.T) {
		env := setupOrderTestEnv(t, "delayed_dec_dun", now)
		custID, _, subID := env.seedSub(t, "nmi_delayed_dec_1", "active", startDate, time.Time{}, nextBill)

		// Phase 1 accepted NMI's advanced next_billing_date (2027-01-11) while
		// sub.StartedAt is still NMI's delayed start_date (2026-12-12) and granted
		// an unearned 30-day subscription access window through 2027-01-11.
		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := env.database.NewWithPgxTx(tx)
			if _, err := tx.Exec(ctx,
				`UPDATE `+env.schema+`.subscriptions SET current_period_starts_at = NULL WHERE merchant_id = $1 AND id = $2`,
				env.mid.UUID(), subID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+env.schema+`.product_access (merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at, created_at, updated_at)
				 VALUES ($1, $2, $3, 'subscription', $4, $5, $6, $7, $7)`,
				env.mid.UUID(), custID, env.prodID, subID.String(), startDate, nextBill, now); err != nil {
				return err
			}
			return observed.AcceptTerms(ctx, txdb, "nmi_subscription:nmi_delayed_dec_1", observed.Terms{
				SubscriptionID: subID,
				PriceID:        env.priceID,
				Amount:         10_000_000,
				Currency:       "USD",
				FromDue:        nextBill,
				Hours:          720,
			}, now)
		}))

		lc := newTestLifecycle(env.database, now)
		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
			if err != nil {
				return err
			}
			txns := []RemoteTransaction{{
				TransactionID:  "tx_delayed_dec_1",
				SubscriptionID: "nmi_delayed_dec_1",
				Type:           TransactionTypeDecline,
				Success:        false,
				AmountCents:    1000,
				Currency:       "USD",
				OccurredAt:     startDate.Add(9*time.Hour + 4*time.Minute),
				DeclineCode:    "200",
				DeclineReason:  "Insufficient funds",
			}}
			if _, err := BackfillSubscriptionPayments(ctx, env.database, sub, txns, now, HistoryLookback); err != nil {
				return err
			}
			if err := RecordScheduleAttempts(payments.ObservedVia(ctx, "pull"), env.database.Gen(ctx), sub, txns); err != nil {
				return err
			}
			return RenewFromRecordedCharges(ctx, env.database, lc, subID, txns, now)
		}))

		// 1. Open renewal invoice created for [2026-12-12, 2027-01-11).
		var invID uuid.UUID
		var invStatus, billKind string
		var invStart, invEnd time.Time
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT id, status, subscription_bill_kind, period_starts_at, period_ends_at
			 FROM `+env.schema+`.invoices
			 WHERE merchant_id = $1 AND subscription_id = $2`,
			env.mid.UUID(), subID).Scan(&invID, &invStatus, &billKind, &invStart, &invEnd))
		require.Equal(t, "open", invStatus)
		require.Equal(t, "renewal", billKind)
		require.True(t, invStart.Equal(startDate))
		require.True(t, invEnd.Equal(nextBill))

		// 2. Declined attempt linked to the open renewal invoice and due date.
		var attKind, attOutcome string
		var attDue *time.Time
		var attInvID *uuid.UUID
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT kind, outcome, renewal_due_at, invoice_id
			 FROM `+env.schema+`.payment_attempts
			 WHERE merchant_id = $1 AND subscription_id = $2`,
			env.mid.UUID(), subID).Scan(&attKind, &attOutcome, &attDue, &attInvID))
		require.Equal(t, "rebill", attKind)
		require.Equal(t, "declined", attOutcome)
		require.NotNil(t, attDue)
		require.True(t, attDue.Equal(startDate))
		require.NotNil(t, attInvID)
		require.Equal(t, invID, *attInvID)

		// 3. Subscription transitioned to past_due and rewound current_period_ends_at to startDate.
		var status string
		var dunningState *string
		var periodEnd *time.Time
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT s.status,
			        `+env.schema+`.derive_dunning_state(
			            s.status, s.collection_policy, dc.id IS NOT NULL,
			            dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines
			        ),
			        s.current_period_ends_at
			 FROM `+env.schema+`.subscriptions s
			 LEFT JOIN LATERAL (
			     SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
			       FROM `+env.schema+`.invoices i
			      WHERE s.status = 'past_due'
			        AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
			        AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal'
			        AND i.collection_owner = s.collection_policy
			        AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
			      ORDER BY i.created_at, i.id LIMIT 1
			 ) dc ON true
			 WHERE s.merchant_id = $1 AND s.id = $2`,
			env.mid.UUID(), subID).Scan(&status, &dunningState, &periodEnd))
		require.Equal(t, "past_due", status)
		require.NotNil(t, dunningState)
		require.Equal(t, "retrying", *dunningState)
		require.NotNil(t, periodEnd)
		require.True(t, periodEnd.Equal(startDate))

		// 4. Unearned 30-day subscription access window through 2027-01-11 is revoked.
		var unearnedAccess int
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*)
			 FROM `+env.schema+`.product_access
			 WHERE merchant_id = $1 AND source_type = 'subscription' AND source_id = $2
			   AND revoked_at IS NULL AND deleted_at IS NULL AND ends_at > $3`,
			env.mid.UUID(), subID.String(), startDate).Scan(&unearnedAccess))
		require.Zero(t, unearnedAccess, "unearned 30-day subscription access through 2027-01-11 must be revoked")
	})

	t.Run("same_day_declined_initial_attempt_with_approved_initial_payment_stays_active", func(t *testing.T) {
		env := setupOrderTestEnv(t, "delayed_dec_paid_init", now)
		_, _, subID := env.seedSub(t, "nmi_init_paid_1", "active", startDate, startDate, nextBill)

		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			return observed.AcceptTerms(ctx, env.database.NewWithPgxTx(tx), "nmi_subscription:nmi_init_paid_1", observed.Terms{
				SubscriptionID: subID,
				PriceID:        env.priceID,
				Amount:         10_000_000,
				Currency:       "USD",
				FromDue:        nextBill,
				Hours:          720,
			}, now)
		}))

		lc := newTestLifecycle(env.database, now)
		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
			if err != nil {
				return err
			}
			approved := []RemoteTransaction{{
				TransactionID:  "tx_init_ok_1",
				SubscriptionID: "nmi_init_paid_1",
				Type:           TransactionTypeSale,
				Success:        true,
				AmountCents:    1000,
				Currency:       "USD",
				OccurredAt:     startDate.Add(9*time.Hour + 2*time.Minute),
			}}
			if _, err := BackfillSubscriptionPayments(ctx, env.database, sub, approved, now, HistoryLookback); err != nil {
				return err
			}
			txns := []RemoteTransaction{{
				TransactionID:  "tx_init_dec_1",
				SubscriptionID: "nmi_init_paid_1",
				Type:           TransactionTypeDecline,
				Success:        false,
				AmountCents:    1000,
				Currency:       "USD",
				OccurredAt:     startDate.Add(9 * time.Hour),
				DeclineCode:    "200",
				DeclineReason:  "Declined",
			}}
			if _, err := BackfillSubscriptionPayments(ctx, env.database, sub, txns, now, HistoryLookback); err != nil {
				return err
			}
			if err := RecordScheduleAttempts(payments.ObservedVia(ctx, "pull"), env.database.Gen(ctx), sub, txns); err != nil {
				return err
			}
			return RenewFromRecordedCharges(ctx, env.database, lc, subID, txns, now)
		}))

		var openInv int
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+env.schema+`.invoices WHERE merchant_id = $1 AND subscription_id = $2 AND status = 'open'`,
			env.mid.UUID(), subID).Scan(&openInv))
		require.Zero(t, openInv, "same-day declined initial attempt with approved signup payment must not open a renewal invoice")

		var status string
		var periodEnd time.Time
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT status, current_period_ends_at FROM `+env.schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			env.mid.UUID(), subID).Scan(&status, &periodEnd))
		require.Equal(t, "active", status)
		require.True(t, periodEnd.Equal(nextBill))

		var initAttempts int
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+env.schema+`.payment_attempts WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'initial' AND outcome = 'declined'`,
			env.mid.UUID(), subID).Scan(&initAttempts))
		require.Equal(t, 1, initAttempts)
	})
}
