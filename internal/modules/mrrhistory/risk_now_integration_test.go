//go:build integration

package mrrhistory

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/sqlschema"
)

func TestRiskNowSQL_CardExpiringSuppressesAutoUpdatedCards(t *testing.T) {
	env := newProjEnv(t)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	vaultID := uuid.New()
	err := env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO billing.card_vaults (merchant_id, id, psp_id, kind) VALUES ($1, $2, $3, 'nmi')`,
			env.mid.UUID(), vaultID, env.pspB)
		return err
	})
	require.NoError(t, err)

	seedCardSub := func(expMonth, expYear int16, periodStart, periodEnd time.Time) (custID, pmID, subID uuid.UUID) {
		t.Helper()
		custID = env.addCustomer(t)
		pmID = uuid.New()
		subID = uuid.New()
		itemID := uuid.New()
		err := env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO billing.payment_methods (
				merchant_id, id, customer_id, psp_id, rail, custodian, card_vault_id, charge_via, status, card_brand, card_last4, card_exp_month, card_exp_year
			) VALUES ($1, $2, $3, $4, 'nmi', 'nmi', $5, 'pan_proxy', 'active', 'visa', '4242', $6, $7)`,
				env.mid.UUID(), pmID, custID, env.pspB, vaultID, expMonth, expYear)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, psp_id, product_id, price_id, payment_method_id, status, rail, collection_policy, card_subscription,
				current_period_starts_at, current_period_ends_at, provider_read_at, started_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, 'active', 'nmi', 'nmi_schedule', true, $8, $9, $10, $8, $8, $10)`,
				env.mid.UUID(), subID, custID, env.pspB, env.prodA, env.priceA, pmID, periodStart, periodEnd, now)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO billing.subscription_items (
				merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, true, NULL, $7, $7)`,
				env.mid.UUID(), itemID, subID, custID, env.prodA, env.priceA, periodStart)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO billing.mrr_log (
				merchant_id, id, change_id, subscription_id, subscription_item_id, customer_id, kind, occurred_at,
				currency, product_id, price_id, mrr_before, mrr, cause, imported, returned
			) VALUES ($1, $2, $3, $4, $5, $6, 'level', $7, 'USD', $8, $9, 0, 20000000, 'subscribed', false, false)`,
				env.mid.UUID(), uuid.New(), uuid.New(), subID, itemID, custID, periodStart, env.prodA, env.priceA)
			return err
		})
		require.NoError(t, err)
		return custID, pmID, subID
	}

	addAttempt := func(custID uuid.UUID, subID, pmID *uuid.UUID, outcome string, attemptedAt time.Time) {
		t.Helper()
		var cause, reason, action *string
		if outcome == "declined" {
			c, r, a := "customer", "expired_card", "fix_payment_method"
			cause, reason, action = &c, &r, &a
		}
		err := env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO billing.payment_attempts (
				merchant_id, id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via,
				amount, currency, attempted_at, renewal_due_at, subscription_id, payment_method_id, step, outcome, decline_cause, reason, action
			) VALUES ($1, $2, $3, $4, 'nmi', 'rebill', 'nmi_schedule', 'saved', 'provider_schedule', 'pull',
				20000000, 'USD', $5, $5, $6, $7, 'charge', $8, $9, $10, $11)`,
				env.mid.UUID(), uuid.New(), custID, env.pspB, attemptedAt, subID, pmID, outcome, cause, reason, action)
			return err
		})
		require.NoError(t, err)
	}

	periodStart := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

	// 1. Expired card (07/2024), no attempt after expiry -> flagged card_expiring.
	_, _, subExpiredNoPay := seedCardSub(7, 2024, periodStart, periodEnd)

	// 2. Expired card (07/2024), approved attempt on subscription_id after expiry (auto-updated) -> NOT flagged.
	cust2, pm2, subAutoUpdatedBySub := seedCardSub(7, 2024, periodStart, periodEnd)
	addAttempt(cust2, &subAutoUpdatedBySub, &pm2, "approved", time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC))

	// 3. Expired card (07/2024), only pre-expiry approval + post-expiry decline -> STILL flagged.
	cust3, pm3, subDeclinedOnly := seedCardSub(7, 2024, periodStart, periodEnd)
	addAttempt(cust3, &subDeclinedOnly, &pm3, "approved", time.Date(2024, 7, 15, 9, 0, 0, 0, time.UTC))
	addAttempt(cust3, &subDeclinedOnly, &pm3, "declined", time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC))

	// 4. Expired card (11/2026), last approval BEFORE expiry (Nov 2026 < Dec 1, 2026) -> STILL flagged.
	cust4, pm4, subPreExpiryOnly := seedCardSub(11, 2026, periodStart, periodEnd)
	addAttempt(cust4, &subPreExpiryOnly, &pm4, "approved", time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC))

	// 5. Card expiring at end of Dec 2026, before next renewal on Jan 5, 2027 -> STILL flagged.
	_, _, subExpiringSoon := seedCardSub(12, 2026, time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC))

	rawSQL := `SELECT r.subscription_id, r.reasons FROM ` +
		RiskNowSQL(NowSQL("billing.mrr_log", "r.merchant_id = $1::uuid", "$2::timestamptz"), "$3", "$4", "$5") + ` r`
	rewritten, err := sqlschema.Rewrite(rawSQL, env.schema)
	require.NoError(t, err)

	got := map[uuid.UUID][]string{}
	err = env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, rewritten, env.mid.UUID(), now, []uuid.UUID{}, []string{}, []time.Time{})
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var subID uuid.UUID
			var reasons []string
			if err := rows.Scan(&subID, &reasons); err != nil {
				return err
			}
			got[subID] = reasons
		}
		return rows.Err()
	})
	require.NoError(t, err)

	require.Equal(t, []string{"card_expiring"}, got[subExpiredNoPay])
	require.NotContains(t, got, subAutoUpdatedBySub, "subscription with approved attempt >= card_expires_at must not be flagged card_expiring")
	require.Equal(t, []string{"card_expiring"}, got[subDeclinedOnly], "post-expiry declined attempts must not suppress card_expiring")
	require.Equal(t, []string{"card_expiring"}, got[subPreExpiryOnly], "pre-expiry approvals must not suppress card_expiring")
	require.Equal(t, []string{"card_expiring"}, got[subExpiringSoon], "upcoming expiry before current_period_ends_at must be flagged card_expiring")
}
