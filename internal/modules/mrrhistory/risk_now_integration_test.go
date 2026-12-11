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
	annualPriceID := uuid.New()
	err := env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO billing.card_vaults (merchant_id, id, psp_id, kind) VALUES ($1, $2, $3, 'nmi')`,
			env.mid.UUID(), vaultID, env.pspB); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO billing.prices (
			merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits
		) VALUES ($1, $2, $3, 'annual-1', 'prodA:annual-1', 'fixed', 240000000, 'USD', 12, false, 1, 0)`,
			env.mid.UUID(), annualPriceID, env.prodA)
		return err
	})
	require.NoError(t, err)

	type subOpts struct {
		status      string
		priceID     uuid.UUID
		expMonth    int16
		expYear     int16
		periodStart *time.Time
		periodEnd   *time.Time
		railSubID   *string
	}
	tPtr := func(ts time.Time) *time.Time { return &ts }
	sPtr := func(s string) *string { return &s }

	seedCardSub := func(opts subOpts) (custID, pmID, subID uuid.UUID) {
		t.Helper()
		if opts.status == "" {
			opts.status = "active"
		}
		if opts.priceID == uuid.Nil {
			opts.priceID = env.priceA
		}
		custID = env.addCustomer(t)
		pmID = uuid.New()
		subID = uuid.New()
		itemID := uuid.New()
		started := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
		if opts.periodStart != nil {
			started = *opts.periodStart
		}
		err := env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO billing.payment_methods (
				merchant_id, id, customer_id, psp_id, rail, custodian, card_vault_id, charge_via, status, card_brand, card_last4, card_exp_month, card_exp_year
			) VALUES ($1, $2, $3, $4, 'nmi', 'nmi', $5, 'pan_proxy', 'active', 'visa', '4242', $6, $7)`,
				env.mid.UUID(), pmID, custID, env.pspB, vaultID, opts.expMonth, opts.expYear)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, psp_id, product_id, price_id, payment_method_id, status, rail, collection_policy, card_subscription,
				rail_subscription_id, current_period_starts_at, current_period_ends_at, provider_read_at, started_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'nmi', 'nmi_schedule', true, $9, $10, $11, $12, $13, $13, $12)`,
				env.mid.UUID(), subID, custID, env.pspB, env.prodA, opts.priceID, pmID, opts.status, opts.railSubID, opts.periodStart, opts.periodEnd, now, started)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO billing.subscription_items (
				merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, true, NULL, $7, $7)`,
				env.mid.UUID(), itemID, subID, custID, env.prodA, opts.priceID, started)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO billing.mrr_log (
				merchant_id, id, change_id, subscription_id, subscription_item_id, customer_id, kind, occurred_at,
				currency, product_id, price_id, mrr_before, mrr, cause, imported, returned
			) VALUES ($1, $2, $3, $4, $5, $6, 'level', $7, 'USD', $8, $9, 0, 20000000, 'subscribed', false, false)`,
				env.mid.UUID(), uuid.New(), uuid.New(), subID, itemID, custID, started, env.prodA, opts.priceID)
			return err
		})
		require.NoError(t, err)
		return custID, pmID, subID
	}

	addAttempt := func(custID uuid.UUID, subID, pmID *uuid.UUID, kind, outcome string, attemptedAt time.Time) {
		t.Helper()
		var cause, reason, action *string
		if outcome == "declined" {
			c, r, a := "customer", "expired_card", "fix_payment_method"
			cause, reason, action = &c, &r, &a
		}
		var renewalDueAt *time.Time
		if kind == "rebill" {
			renewalDueAt = &attemptedAt
		}
		err := env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO billing.payment_attempts (
				merchant_id, id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via,
				amount, currency, attempted_at, renewal_due_at, subscription_id, payment_method_id, step, outcome, decline_cause, reason, action
			) VALUES ($1, $2, $3, $4, 'nmi', $5, 'nmi_schedule', 'saved', 'provider_schedule', 'pull',
				20000000, 'USD', $6, $7, $8, $9, 'charge', $10, $11, $12, $13)`,
				env.mid.UUID(), uuid.New(), custID, env.pspB, kind, attemptedAt, renewalDueAt, subID, pmID, outcome, cause, reason, action)
			return err
		})
		require.NoError(t, err)
	}

	invNum := int64(0)
	addPayment := func(custID uuid.UUID, subID, pmID *uuid.UUID, reversalKind *string, refundedPayID *uuid.UUID, occurredAt time.Time) uuid.UUID {
		t.Helper()
		invNum++
		invID := uuid.New()
		payID := uuid.New()
		var status *string
		if reversalKind != nil {
			s := "succeeded"
			status = &s
		}
		err := env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.invoices (
				merchant_id, id, customer_id, number, origin, status, payment_status, collection_method, currency, subtotal, total, finalized_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, 'merchant', 'open', 'requires_payment_method', 'send_invoice', 'USD', 20000000, 20000000, $5, $5, $5)`,
				env.mid.UUID(), invID, custID, invNum, occurredAt); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.payments (
				merchant_id, id, customer_id, psp_id, rail, channel, transaction_id, invoice_id, subscription_id, payment_method_id,
				amount, currency, reversal_kind, refunded_payment_id, status, occurred_at
			) VALUES ($1, $2, $3, $4, 'nmi', 'rail', $5, $6, $7, $8, 20000000, 'USD', $9, $10, $11, $12)`,
				env.mid.UUID(), payID, custID, env.pspB, "tx-"+uuid.NewString(), invID, subID, pmID, reversalKind, refundedPayID, status, occurredAt)
			return err
		})
		require.NoError(t, err)
		return payID
	}

	addSchedule := func(railSubID string, lastBilledAt, nextBillingAt *time.Time) {
		t.Helper()
		err := env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO billing.provider_schedules (
				merchant_id, psp_id, rail, rail_subscription_id, status, last_billed_at, next_billing_at, observed_at, observation_source
			) VALUES ($1, $2, 'nmi', $3, 'active', $4, $5, $6, 'roster')`,
				env.mid.UUID(), env.pspB, railSubID, lastBilledAt, nextBillingAt, now)
			return err
		})
		require.NoError(t, err)
	}

	periodStart := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

	// 1. Expired card (11/2026, expires 2026-12-01), no post-expiry payment/attempt -> flagged card_expiring.
	_, _, subExpiredNoPay := seedCardSub(subOpts{expMonth: 11, expYear: 2026, periodStart: &periodStart, periodEnd: &periodEnd})

	// 2. Expired card (11/2026), approved rebill attempt on subscription_id after expiry -> NOT flagged.
	cust2, pm2, subAutoUpdatedBySub := seedCardSub(subOpts{expMonth: 11, expYear: 2026, periodStart: &periodStart, periodEnd: &periodEnd})
	addAttempt(cust2, &subAutoUpdatedBySub, &pm2, "rebill", "approved", time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC))

	// 3. Expired card (11/2026), approved non-verify attempt by payment_method_id only (no subscription_id) -> NOT flagged.
	cust3, pm3, subAutoUpdatedByAttemptPM := seedCardSub(subOpts{expMonth: 11, expYear: 2026, periodStart: &periodStart, periodEnd: &periodEnd})
	addAttempt(cust3, nil, &pm3, "collection", "approved", time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC))

	// 4. Expired card (11/2026), approved verify attempt after expiry -> STILL flagged (verify != charge).
	cust4, pm4, subVerifyOnly := seedCardSub(subOpts{expMonth: 11, expYear: 2026, periodStart: &periodStart, periodEnd: &periodEnd})
	addAttempt(cust4, &subVerifyOnly, &pm4, "verify", "approved", time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC))

	// 5. Expired card (11/2026), settled positive billing.payments on subscription_id after expiry -> NOT flagged.
	cust5, _, subAutoUpdatedByPaySub := seedCardSub(subOpts{expMonth: 11, expYear: 2026, periodStart: &periodStart, periodEnd: &periodEnd})
	addPayment(cust5, &subAutoUpdatedByPaySub, nil, nil, nil, time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC))

	// 6. Expired card (11/2026), settled positive billing.payments on payment_method_id after expiry -> NOT flagged.
	cust6, pm6, subAutoUpdatedByPayPM := seedCardSub(subOpts{expMonth: 11, expYear: 2026, periodStart: &periodStart, periodEnd: &periodEnd})
	addPayment(cust6, nil, &pm6, nil, nil, time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC))

	// 7. Expired card (11/2026), post-expiry dispute_reversal payment (reversal_kind != NULL) -> STILL flagged.
	cust7, pm7, subDisputeReversal := seedCardSub(subOpts{expMonth: 11, expYear: 2026, periodStart: &periodStart, periodEnd: &periodEnd})
	origPay7 := addPayment(cust7, &subDisputeReversal, &pm7, nil, nil, time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC))
	rev := "dispute_reversal"
	addPayment(cust7, &subDisputeReversal, &pm7, &rev, &origPay7, time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC))

	// 8. Expired card (11/2026), provider_schedules.last_billed_at >= card_expires_at -> NOT flagged.
	_, _, subAutoUpdatedBySched := seedCardSub(subOpts{expMonth: 11, expYear: 2026, periodStart: &periodStart, periodEnd: &periodEnd, railSubID: sPtr("nmi-sched-billed")})
	addSchedule("nmi-sched-billed", tPtr(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)), &periodEnd)

	// 9. Expired past_due card (11/2026, expires 2026-12-01) with current_period_ends_at in Nov 2026 (< card_expires_at <= now()) -> FLAGGED.
	novStart := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
	novEnd := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	_, _, subPastDueNovEnd := seedCardSub(subOpts{status: "past_due", expMonth: 11, expYear: 2026, periodStart: &novStart, periodEnd: &novEnd})

	// 10. Expired past_due card (07/2024), pre-expiry approval + post-expiry decline -> STILL flagged.
	cust10, pm10, subDeclinedOnly := seedCardSub(subOpts{status: "past_due", expMonth: 7, expYear: 2024, periodStart: &periodStart, periodEnd: &periodEnd})
	addAttempt(cust10, &subDeclinedOnly, &pm10, "rebill", "approved", time.Date(2024, 7, 15, 9, 0, 0, 0, time.UTC))
	addAttempt(cust10, &subDeclinedOnly, &pm10, "rebill", "declined", time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC))

	// 11. Expired card (11/2026), last approval BEFORE expiry (Nov 2026 < Dec 1, 2026) -> STILL flagged.
	cust11, pm11, subPreExpiryOnly := seedCardSub(subOpts{expMonth: 11, expYear: 2026, periodStart: &periodStart, periodEnd: &periodEnd})
	addAttempt(cust11, &subPreExpiryOnly, &pm11, "rebill", "approved", time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC))

	// 12. Card expiring at end of Dec 2026, before next renewal on Jan 5, 2027 -> STILL flagged.
	_, _, subExpiringSoon := seedCardSub(subOpts{
		expMonth:    12,
		expYear:     2026,
		periodStart: tPtr(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)),
		periodEnd:   tPtr(time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)),
	})

	// 13. Long-expired active NMI schedule (07/2024) with NULL current_period_starts_at and current_period_ends_at in Dec 2026 (>= card_expires_at + 1m) -> NOT flagged.
	_, _, subLongExpiredActiveNullStart := seedCardSub(subOpts{expMonth: 7, expYear: 2024, periodStart: nil, periodEnd: &periodEnd})

	// 14. Long-expired active NMI schedule (07/2024) with NULL starts/ends relying on provider_schedules.next_billing_at -> NOT flagged.
	_, _, subLongExpiredActiveSchedNext := seedCardSub(subOpts{expMonth: 7, expYear: 2024, periodStart: nil, periodEnd: nil, railSubID: sPtr("nmi-sched-next")})
	addSchedule("nmi-sched-next", nil, &periodEnd)

	// 15. Annual plan (12m), active, NULL start, exp 11/2026 (2026-12-01), next billing 2027-06-01 (< 12m after expiry) -> STILL flagged.
	_, _, subAnnualStillExpiring := seedCardSub(subOpts{
		priceID:     annualPriceID,
		expMonth:    11,
		expYear:     2026,
		periodStart: nil,
		periodEnd:   tPtr(time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)),
	})

	// 16. Annual plan (12m), active, NULL start, exp 11/2024 (2024-12-01), next billing 2027-06-01 (>= 12m after expiry) -> NOT flagged.
	_, _, subAnnualLongExpired := seedCardSub(subOpts{
		priceID:     annualPriceID,
		expMonth:    11,
		expYear:     2024,
		periodStart: nil,
		periodEnd:   tPtr(time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)),
	})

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

	// Flagged cases
	require.Equal(t, []string{"card_expiring"}, got[subExpiredNoPay])
	require.Equal(t, []string{"card_expiring"}, got[subVerifyOnly], "verify attempt must not suppress card_expiring")
	require.Equal(t, []string{"card_expiring"}, got[subDisputeReversal], "dispute_reversal payment must not suppress card_expiring")
	require.Equal(t, []string{"card_expiring"}, got[subPastDueNovEnd], "past_due sub with period end before card_expires_at <= now() must be flagged card_expiring")
	require.Equal(t, []string{"card_expiring"}, got[subDeclinedOnly], "post-expiry declined attempts on past_due must not suppress card_expiring")
	require.Equal(t, []string{"card_expiring"}, got[subPreExpiryOnly], "pre-expiry approvals must not suppress card_expiring")
	require.Equal(t, []string{"card_expiring"}, got[subExpiringSoon], "upcoming expiry before current_period_ends_at must be flagged card_expiring")
	require.Equal(t, []string{"card_expiring"}, got[subAnnualStillExpiring], "annual plan with next billing < 12m after expiry must remain flagged")

	// Suppressed cases
	require.NotContains(t, got, subAutoUpdatedBySub, "approved attempt on subscription_id >= card_expires_at must suppress")
	require.NotContains(t, got, subAutoUpdatedByAttemptPM, "approved non-verify attempt on payment_method_id >= card_expires_at must suppress")
	require.NotContains(t, got, subAutoUpdatedByPaySub, "settled payment on subscription_id >= card_expires_at must suppress")
	require.NotContains(t, got, subAutoUpdatedByPayPM, "settled payment on payment_method_id >= card_expires_at must suppress")
	require.NotContains(t, got, subAutoUpdatedBySched, "provider_schedules.last_billed_at >= card_expires_at must suppress")
	require.NotContains(t, got, subLongExpiredActiveNullStart, "long-expired active sub with NULL start and next billing >= expiry + cadence must suppress")
	require.NotContains(t, got, subLongExpiredActiveSchedNext, "long-expired active sub with provider_schedules.next_billing_at >= expiry + cadence must suppress")
	require.NotContains(t, got, subAnnualLongExpired, "long-expired annual active sub with next billing >= expiry + 12m must suppress")
}
