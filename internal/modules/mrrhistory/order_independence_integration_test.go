//go:build integration

package mrrhistory

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/sqlschema"
)

type movementSnap struct {
	currency          string
	occurredAtMicro   int64
	delta             int64
	mrrBefore         int64
	mrrAfter          int64
	logoDelta         int32
	customerLogoDelta int32
	cohortAtMicro     int64
	cause             string
	kind              string
	voluntary         string
	scheduled         bool
}

type cancelSnap struct {
	endReason    string
	decidedMicro int64
	endsMicro    int64
	reversed     bool
}

func (e *projEnv) sqlMRRNowAt(t *testing.T, custID uuid.UUID, asOf time.Time) int64 {
	t.Helper()
	qSQL := WithProjection(`SELECT COALESCE(sum(mrr), 0)::bigint FROM mrr_now WHERE customer_id = $3`, "$1::uuid", "$2::timestamptz")
	rewritten, err := sqlschema.Rewrite(qSQL, e.schema)
	require.NoError(t, err)
	var total int64
	err = e.db.MerchantTx(e.mctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, rewritten, e.mid.UUID(), asOf, custID).Scan(&total)
	})
	require.NoError(t, err)
	return total
}

func (e *projEnv) sqlMovementsAt(t *testing.T, custID uuid.UUID, asOf time.Time) []movementSnap {
	t.Helper()
	qSQL := WithProjection(`SELECT currency, occurred_at, delta, mrr_before, mrr_after, logo_delta, customer_logo_delta, cohort_at, cause, kind, voluntary, scheduled
		FROM mrr_mv WHERE customer_id = $3 ORDER BY occurred_at, id`, "$1::uuid", "$2::timestamptz")
	rewritten, err := sqlschema.Rewrite(qSQL, e.schema)
	require.NoError(t, err)
	var out []movementSnap
	err = e.db.MerchantTx(e.mctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, rewritten, e.mid.UUID(), asOf, custID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var cur, cause, kind string
			var at, cohort time.Time
			var delta, before, after int64
			var logo, clogo int32
			var vol *bool
			var sched bool
			if err := rows.Scan(&cur, &at, &delta, &before, &after, &logo, &clogo, &cohort, &cause, &kind, &vol, &sched); err != nil {
				return err
			}
			vs := "nil"
			if vol != nil {
				if *vol {
					vs = "true"
				} else {
					vs = "false"
				}
			}
			out = append(out, movementSnap{
				currency:          cur,
				occurredAtMicro:   at.UTC().UnixMicro(),
				delta:             delta,
				mrrBefore:         before,
				mrrAfter:          after,
				logoDelta:         logo,
				customerLogoDelta: clogo,
				cohortAtMicro:     cohort.UTC().UnixMicro(),
				cause:             cause,
				kind:              kind,
				voluntary:         vs,
				scheduled:         sched,
			})
		}
		return rows.Err()
	})
	require.NoError(t, err)
	return out
}

func (e *projEnv) sqlCancelsAt(t *testing.T, custID uuid.UUID, asOf time.Time) []cancelSnap {
	t.Helper()
	qSQL := WithProjection(`SELECT end_reason, decided_at, ends_at, reversed_at IS NOT NULL
		FROM mrr_ep WHERE customer_id = $3 ORDER BY decided_at, id`, "$1::uuid", "$2::timestamptz")
	rewritten, err := sqlschema.Rewrite(qSQL, e.schema)
	require.NoError(t, err)
	var out []cancelSnap
	err = e.db.MerchantTx(e.mctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, rewritten, e.mid.UUID(), asOf, custID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var er string
			var dec, ends time.Time
			var rev bool
			if err := rows.Scan(&er, &dec, &ends, &rev); err != nil {
				return err
			}
			out = append(out, cancelSnap{
				endReason:    er,
				decidedMicro: dec.UTC().UnixMicro(),
				endsMicro:    ends.UTC().UnixMicro(),
				reversed:     rev,
			})
		}
		return rows.Err()
	})
	require.NoError(t, err)
	return out
}

func (e *projEnv) lineTotals(t *testing.T, subID uuid.UUID) (netDelta int64, netSubDelta int32) {
	t.Helper()
	err := e.db.MerchantTx(e.mctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT COALESCE(sum(delta), 0)::bigint, COALESCE(sum(subscriber_delta), 0)::integer
			FROM billing.mrr_movement_lines WHERE merchant_id = $1 AND subscription_id = $2`,
			e.mid.UUID(), subID).Scan(&netDelta, &netSubDelta)
	})
	require.NoError(t, err)
	return netDelta, netSubDelta
}

var testOrderInvNum int64

func (e *projEnv) addPaidBill(t *testing.T, custID, subID, itemID, prodID, priceID uuid.UUID, periodStart, periodEnd time.Time, amount int64, months int32) {
	t.Helper()
	invID := uuid.New()
	testOrderInvNum++
	num := testOrderInvNum
	err := e.db.MerchantTx(e.mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO billing.invoices (
			merchant_id, id, customer_id, subscription_id, origin, status, payment_status, collection_method, collection_owner,
			number, currency, subtotal, total, period_starts_at, period_ends_at, due_at, finalized_at, completed_at, created_at, updated_at
		) VALUES ($1, $2, $3, $4, 'subscription', 'paid', 'succeeded', 'charge_automatically', 'provider',
			$5, 'USD', $6, $6, $7, $8, $7, $7, $7, $7, $7)`,
			e.mid.UUID(), invID, custID, subID, num, amount, periodStart, periodEnd)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO billing.invoice_lines (
			merchant_id, invoice_id, customer_id, position, subscription_id, subscription_item_id, product_id, price_id, ownership, quantity, unit_amount, amount, billing_interval_months, description, created_at
		) VALUES ($1, $2, $3, 1, $4, $5, $6, $7, 'extend', 1, $8, $8, $9, 'subscription renewal', $10)`,
			e.mid.UUID(), invID, custID, subID, itemID, prodID, priceID, amount, months, periodStart)
		return err
	})
	require.NoError(t, err)
}

func (e *projEnv) recordCancelChange(ctx context.Context, tx pgx.Tx, subID uuid.UUID, action, endReason string, canceledAt, endedAt, occurredAt time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO billing.subscription_changes (
		merchant_id, id, subscription_id, kind, from_status, to_status, end_reason, cancel_action, to_canceled_at, to_ended_at, origin, occurred_at
	) VALUES ($1, $2, $3, 'status', 'active', 'ended', $4, $5, $6, $7, 'customer', $8)`,
		e.mid.UUID(), uuid.Must(uuid.NewV7()), subID, endReason, action, canceledAt, endedAt, occurredAt)
	return err
}

func (e *projEnv) recordPriceChange(ctx context.Context, tx pgx.Tx, subID, fromPrice, toPrice uuid.UUID, occurredAt time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO billing.subscription_changes (
		merchant_id, id, subscription_id, kind, from_price_id, to_price_id, from_quantity, to_quantity, origin, occurred_at
	) VALUES ($1, $2, $3, 'price', $4, $5, 1, 1, 'webhook', $6)`,
		e.mid.UUID(), uuid.Must(uuid.NewV7()), subID, fromPrice, toPrice, occurredAt)
	return err
}

// TestOrderPermutationLiveRecordVsRebuild proves that live writes followed by
// historical bill backfill and RebuildSubscriptionsMRR converge identically to
// history-first followed by live writes.
func TestOrderPermutationLiveRecordVsRebuild(t *testing.T) {
	env := newProjEnv(t)

	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	feb1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	mar1 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	mar15 := time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)
	apr1 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	apr15 := time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)

	t.Run("same price across live cutoff then cancel", func(t *testing.T) {
		run := func(liveFirst bool) ([]movementSnap, []cancelSnap, [3]int64) {
			custID := env.addCustomer(t)
			initStart := jan1
			if liveFirst {
				initStart = mar1
			}
			subID, itemID := env.addSub(t, custID, env.pspA, env.prodA, env.priceA, "active", initStart)

			if liveFirst {
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					return RebuildCustomerMRR(ctx, gen.New(tx), env.mid.UUID(), custID)
				}))
				env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, jan1, feb1, 2000, 1)
				env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, feb1, mar1, 2000, 1)
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET started_at = $3, updated_at = $4 WHERE merchant_id = $1 AND id = $2`,
						env.mid.UUID(), subID, jan1, mar15); err != nil {
						return err
					}
					q := gen.New(tx)
					if err := RebuildSubscriptionsMRR(ctx, q, env.mid.UUID(), []uuid.UUID{subID}, mar15); err != nil {
						return err
					}
					return RebuildSubscriptionsMRR(ctx, q, env.mid.UUID(), []uuid.UUID{subID}, mar15)
				}))
			} else {
				env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, jan1, feb1, 2000, 1)
				env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, feb1, mar1, 2000, 1)
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					return RebuildSubscriptionsMRR(ctx, gen.New(tx), env.mid.UUID(), []uuid.UUID{subID}, mar1)
				}))
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET current_period_starts_at = $3, current_period_ends_at = $4, updated_at = $3 WHERE merchant_id = $1 AND id = $2`,
						env.mid.UUID(), subID, mar1, apr1); err != nil {
						return err
					}
					return RebuildCustomerMRR(ctx, gen.New(tx), env.mid.UUID(), custID)
				}))
			}

			require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET status = 'ended', end_reason = 'user', canceled_at = $3, ended_at = $3, updated_at = $3 WHERE merchant_id = $1 AND id = $2`,
					env.mid.UUID(), subID, apr1); err != nil {
					return err
				}
				if err := env.recordCancelChange(ctx, tx, subID, "decided", "user", apr1, apr1, apr1); err != nil {
					return err
				}
				return RebuildCustomerMRR(ctx, gen.New(tx), env.mid.UUID(), custID)
			}))

			return env.sqlMovementsAt(t, custID, apr15),
				env.sqlCancelsAt(t, custID, apr15),
				[3]int64{
					env.sqlMRRNowAt(t, custID, feb1),
					env.sqlMRRNowAt(t, custID, mar15),
					env.sqlMRRNowAt(t, custID, apr15),
				}
		}

		movesA, cancelsA, mrrA := run(false)
		movesB, cancelsB, mrrB := run(true)

		require.Equal(t, [3]int64{2000, 2000, 0}, mrrA)
		require.Equal(t, mrrA, mrrB, "point-in-time MRR at Feb 1, Mar 15, Apr 15 must match across arrival orders")
		require.Equal(t, movesA, movesB, "derived movements must match")
		require.Len(t, movesB, 2, "must have Jan 1 new and Apr 1 churn with no spurious Mar 1 movement")
		require.Equal(t, cancelsA, cancelsB)
	})

	t.Run("price expansion at live cutoff reconciles pre-cutoff span", func(t *testing.T) {
		run := func(liveFirst bool) ([]movementSnap, [2]int64) {
			custID := env.addCustomer(t)
			initPrice := env.priceA // 2000
			initStart := jan1
			if liveFirst {
				initPrice = env.priceB // 3500
				initStart = mar1
			}
			subID, itemID := env.addSub(t, custID, env.pspA, env.prodA, initPrice, "active", initStart)

			if liveFirst {
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					return RebuildCustomerMRR(ctx, gen.New(tx), env.mid.UUID(), custID)
				}))
				env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, jan1, feb1, 2000, 1)
				env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, feb1, mar1, 2000, 1)
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET started_at = $3, updated_at = $4 WHERE merchant_id = $1 AND id = $2`,
						env.mid.UUID(), subID, jan1, mar15); err != nil {
						return err
					}
					return RebuildSubscriptionsMRR(ctx, gen.New(tx), env.mid.UUID(), []uuid.UUID{subID}, mar15)
				}))
			} else {
				env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, jan1, feb1, 2000, 1)
				env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, feb1, mar1, 2000, 1)
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					return RebuildSubscriptionsMRR(ctx, gen.New(tx), env.mid.UUID(), []uuid.UUID{subID}, mar1)
				}))
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET price_id = $3, updated_at = $4 WHERE merchant_id = $1 AND id = $2`,
						env.mid.UUID(), subID, env.priceB, mar1); err != nil {
						return err
					}
					if err := env.recordPriceChange(ctx, tx, subID, env.priceA, env.priceB, mar1); err != nil {
						return err
					}
					return RebuildCustomerMRR(ctx, gen.New(tx), env.mid.UUID(), custID)
				}))
			}

			return env.sqlMovementsAt(t, custID, mar15), [2]int64{env.sqlMRRNowAt(t, custID, feb1), env.sqlMRRNowAt(t, custID, mar15)}
		}

		movesA, mrrA := run(false)
		movesB, mrrB := run(true)

		require.Equal(t, [2]int64{2000, 3500}, mrrA)
		require.Equal(t, mrrA, mrrB)
		require.Len(t, movesA, 2)
		require.Len(t, movesB, 2)
		require.Equal(t, movesA[0].kind, movesB[0].kind)
		require.Equal(t, movesA[0].delta, movesB[0].delta)
		require.Equal(t, movesA[1].kind, movesB[1].kind)
		require.Equal(t, movesA[1].delta, movesB[1].delta)
		require.Equal(t, "new", movesB[0].kind)
		require.Equal(t, int64(2000), movesB[0].delta)
		require.Equal(t, "expansion", movesB[1].kind)
		require.Equal(t, int64(1500), movesB[1].delta)
		require.Equal(t, int64(2000), movesB[1].mrrBefore)
		require.Equal(t, int64(3500), movesB[1].mrrAfter)
	})

	t.Run("risk row before initial subscribed level does not clamp start forward", func(t *testing.T) {
		run := func(riskFirst bool) ([]movementSnap, [2]int64) {
			custID := env.addCustomer(t)
			subID := uuid.New()
			itemID := uuid.New()
			require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
				var priceArg any = env.priceA
				var startArg any = jan1
				if riskFirst {
					priceArg = nil
					startArg = nil
				}
				if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
					merchant_id, id, customer_id, psp_id, product_id, price_id, status, rail, collection_policy, card_subscription, started_at, created_at, updated_at
				) VALUES ($1, $2, $3, $4, $5, $6, 'active', 'stripe', 'provider', false, $7, $8, $8)`,
					env.mid.UUID(), subID, custID, env.pspA, env.prodA, priceArg, startArg, mar1); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `INSERT INTO billing.subscription_items (
					merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
				) VALUES ($1, $2, $3, $4, $5, $6, true, 1, $7, $7)`,
					env.mid.UUID(), itemID, subID, custID, env.prodA, priceArg, mar1)
				return err
			}))

			if riskFirst {
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					return RecordUnverifiedRisk(ctx, gen.New(tx), env.mid.UUID(), []uuid.UUID{subID}, true, mar1)
				}))
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET price_id = $3, started_at = $4, updated_at = $5 WHERE merchant_id = $1 AND id = $2`,
						env.mid.UUID(), subID, env.priceA, jan1, mar1); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `UPDATE billing.subscription_items SET price_id = $3 WHERE merchant_id = $1 AND id = $2`,
						env.mid.UUID(), itemID, env.priceA); err != nil {
						return err
					}
					return RebuildCustomerMRR(ctx, gen.New(tx), env.mid.UUID(), custID)
				}))
			} else {
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					return RebuildCustomerMRR(ctx, gen.New(tx), env.mid.UUID(), custID)
				}))
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					return RecordUnverifiedRisk(ctx, gen.New(tx), env.mid.UUID(), []uuid.UUID{subID}, true, mar1)
				}))
			}

			return env.sqlMovementsAt(t, custID, mar15), [2]int64{env.sqlMRRNowAt(t, custID, feb1), env.sqlMRRNowAt(t, custID, mar15)}
		}

		movesA, mrrA := run(false)
		movesB, mrrB := run(true)
		require.Equal(t, [2]int64{2000, 2000}, mrrA)
		require.Equal(t, mrrA, mrrB)
		require.Equal(t, movesA, movesB)
	})
}

// TestOrderPermutationEndedFirstVsPricedFirst proves that recording an ended
// subscription before its PriceID/StartedAt are known and populating them later
// converges identically to pricing/starting first and ending later.
func TestOrderPermutationEndedFirstVsPricedFirst(t *testing.T) {
	env := newProjEnv(t)

	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	jan15 := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	feb1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	mar1 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	type mode int
	const (
		pricedFirst mode = iota
		endedUnpricedUndatedFirst
		endedUnpricedWithStartFirst
	)

	run := func(m mode) ([]movementSnap, []cancelSnap, [2]int64) {
		custID := env.addCustomer(t)
		subID := uuid.New()
		itemID := uuid.New()

		switch m {
		case pricedFirst:
			require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
					merchant_id, id, customer_id, psp_id, product_id, price_id, status, rail, collection_policy, card_subscription, started_at, created_at, updated_at
				) VALUES ($1, $2, $3, $4, $5, $6, 'active', 'stripe', 'provider', false, $7, $7, $7)`,
					env.mid.UUID(), subID, custID, env.pspA, env.prodA, env.priceA, jan1); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `INSERT INTO billing.subscription_items (
					merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
				) VALUES ($1, $2, $3, $4, $5, $6, true, 1, $7, $7)`,
					env.mid.UUID(), itemID, subID, custID, env.prodA, env.priceA, jan1); err != nil {
					return err
				}
				return RebuildCustomerMRR(ctx, gen.New(tx), env.mid.UUID(), custID)
			}))
			require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET status = 'ended', end_reason = 'user', canceled_at = $3, ended_at = $3, updated_at = $3 WHERE merchant_id = $1 AND id = $2`,
					env.mid.UUID(), subID, feb1); err != nil {
					return err
				}
				if err := env.recordCancelChange(ctx, tx, subID, "decided", "user", feb1, feb1, feb1); err != nil {
					return err
				}
				return RebuildCustomerMRR(ctx, gen.New(tx), env.mid.UUID(), custID)
			}))

		case endedUnpricedUndatedFirst, endedUnpricedWithStartFirst:
			var initStart any
			if m == endedUnpricedWithStartFirst {
				initStart = jan1
			}
			require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
					merchant_id, id, customer_id, psp_id, product_id, price_id, status, end_reason, rail, collection_policy, card_subscription, started_at, canceled_at, ended_at, created_at, updated_at
				) VALUES ($1, $2, $3, $4, $5, NULL, 'ended', 'user', 'stripe', 'provider', false, $6, $7, $7, $7, $7)`,
					env.mid.UUID(), subID, custID, env.pspA, env.prodA, initStart, feb1); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `INSERT INTO billing.subscription_items (
					merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
				) VALUES ($1, $2, $3, $4, $5, NULL, true, 1, $6, $6)`,
					env.mid.UUID(), itemID, subID, custID, env.prodA, feb1); err != nil {
					return err
				}
				if err := env.recordCancelChange(ctx, tx, subID, "decided", "user", feb1, feb1, feb1); err != nil {
					return err
				}
				return RebuildCustomerMRR(ctx, gen.New(tx), env.mid.UUID(), custID)
			}))
			require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET price_id = $3, started_at = $4, updated_at = $5 WHERE merchant_id = $1 AND id = $2`,
					env.mid.UUID(), subID, env.priceA, jan1, mar1); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE billing.subscription_items SET price_id = $3 WHERE merchant_id = $1 AND id = $2`,
					env.mid.UUID(), itemID, env.priceA); err != nil {
					return err
				}
				return RebuildCustomerMRR(ctx, gen.New(tx), env.mid.UUID(), custID)
			}))
		}

		return env.sqlMovementsAt(t, custID, mar1), env.sqlCancelsAt(t, custID, mar1), [2]int64{env.sqlMRRNowAt(t, custID, jan15), env.sqlMRRNowAt(t, custID, mar1)}
	}

	movesA, cancelsA, mrrA := run(pricedFirst)
	movesB, cancelsB, mrrB := run(endedUnpricedUndatedFirst)
	movesC, cancelsC, mrrC := run(endedUnpricedWithStartFirst)

	require.Equal(t, [2]int64{2000, 0}, mrrA)
	require.Equal(t, mrrA, mrrB)
	require.Equal(t, mrrA, mrrC)
	require.Equal(t, movesA, movesB)
	require.Equal(t, movesA, movesC)
	require.Len(t, movesB, 2)
	require.Equal(t, "new", movesB[0].kind)
	require.Equal(t, "churn", movesB[1].kind)
	require.Equal(t, cancelsA, cancelsB)
	require.Equal(t, cancelsA, cancelsC)
}

// TestOrderPermutationProviderReadAtVsPSPHistory proves that stamping ProviderReadAt
// on an ended CCBill subscription before psp_history scans its lifetime does not erase
// imported MRR history, and both psp_reads -> psp_history and psp_history -> psp_reads
// converge identically for both paid and genuinely never-paid ended subscriptions.
func TestOrderPermutationProviderReadAtVsPSPHistory(t *testing.T) {
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	jan15 := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	feb1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	mar1 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	dec15 := time.Date(2025, 12, 15, 0, 0, 0, 0, time.UTC)

	seedEndedCCBill := func(t *testing.T) (*projEnv, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) {
		t.Helper()
		env := newProjEnv(t)
		ccPSP := uuid.New()
		custID := env.addCustomer(t)
		subID := uuid.New()
		itemID := uuid.New()
		require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id)
				VALUES ($1, $2, 'ccbill-main', 'ccbill', 'test', '945280')`, env.mid.UUID(), ccPSP); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, psp_id, product_id, price_id, status, end_reason, rail, collection_policy, card_subscription, rail_subscription_id, started_at, canceled_at, ended_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, 'ended', 'user', 'ccbill', 'provider', false, 'cc-sub-1', $7, $8, $8, $9, $9)`,
				env.mid.UUID(), subID, custID, ccPSP, env.prodA, env.priceA, jan1, feb1, mar1); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.subscription_items (
				merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, true, NULL, $7, $7)`,
				env.mid.UUID(), itemID, subID, custID, env.prodA, env.priceA, mar1); err != nil {
				return err
			}
			if err := env.recordCancelChange(ctx, tx, subID, "decided", "user", feb1, feb1, mar1); err != nil {
				return err
			}
			return RebuildSubscriptionsMRR(ctx, gen.New(tx), env.mid.UUID(), []uuid.UUID{subID}, mar1)
		}))
		return env, ccPSP, custID, subID, itemID
	}

	t.Run("CCBill paid subscription converges across read-first and history-first", func(t *testing.T) {
		run := func(readFirst bool) ([]movementSnap, [2]int64) {
			env, ccPSP, custID, subID, itemID := seedEndedCCBill(t)
			require.Equal(t, int64(2000), env.sqlMRRNowAt(t, custID, jan15), "book-imported ended sub starts with MRR")

			stampRead := func() {
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET provider_read_at = $3 WHERE merchant_id = $1 AND id = $2`,
						env.mid.UUID(), subID, mar1); err != nil {
						return err
					}
					return RebuildSubscriptionsMRR(ctx, gen.New(tx), env.mid.UUID(), []uuid.UUID{subID}, mar1)
				}))
			}
			pullHistory := func() {
				env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, jan1, feb1, 2000, 1)
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					q := gen.New(tx)
					if err := q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
						MerchantID:  env.mid.UUID(),
						PspID:       ccPSP,
						EventDomain: "history",
						WatermarkAt: dec15,
					}); err != nil {
						return err
					}
					return RebuildSubscriptionsMRR(ctx, q, env.mid.UUID(), []uuid.UUID{subID}, mar1)
				}))
			}

			if readFirst {
				stampRead()
				require.Equal(t, int64(2000), env.sqlMRRNowAt(t, custID, jan15), "ProviderReadAt before psp_history must preserve imported MRR")
				pullHistory()
			} else {
				pullHistory()
				stampRead()
			}

			return env.sqlMovementsAt(t, custID, mar1), [2]int64{env.sqlMRRNowAt(t, custID, jan15), env.sqlMRRNowAt(t, custID, mar1)}
		}

		movesA, mrrA := run(true)
		movesB, mrrB := run(false)
		require.Equal(t, [2]int64{2000, 0}, mrrA)
		require.Equal(t, mrrA, mrrB)
		require.Equal(t, movesA, movesB)
	})

	t.Run("CCBill genuinely never-paid subscription clears only once history reaches StartedAt", func(t *testing.T) {
		run := func(readFirst bool) ([]movementSnap, [2]int64) {
			env, ccPSP, custID, subID, _ := seedEndedCCBill(t)

			stampRead := func() {
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET provider_read_at = $3 WHERE merchant_id = $1 AND id = $2`,
						env.mid.UUID(), subID, mar1); err != nil {
						return err
					}
					return RebuildSubscriptionsMRR(ctx, gen.New(tx), env.mid.UUID(), []uuid.UUID{subID}, mar1)
				}))
			}
			advanceHistory := func(mark time.Time) {
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					q := gen.New(tx)
					if err := q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
						MerchantID:  env.mid.UUID(),
						PspID:       ccPSP,
						EventDomain: "history",
						WatermarkAt: mark,
					}); err != nil {
						return err
					}
					return RebuildSubscriptionsMRR(ctx, q, env.mid.UUID(), []uuid.UUID{subID}, mar1)
				}))
			}

			if readFirst {
				stampRead()
				require.Equal(t, int64(2000), env.sqlMRRNowAt(t, custID, jan15), "preserved before history starts")
				advanceHistory(jan15)
				require.Equal(t, int64(2000), env.sqlMRRNowAt(t, custID, jan15), "preserved while history mark > StartedAt")
				advanceHistory(dec15)
			} else {
				advanceHistory(dec15)
				stampRead()
			}

			return env.sqlMovementsAt(t, custID, mar1), [2]int64{env.sqlMRRNowAt(t, custID, jan15), env.sqlMRRNowAt(t, custID, mar1)}
		}

		movesA, mrrA := run(true)
		movesB, mrrB := run(false)
		require.Equal(t, [2]int64{0, 0}, mrrA)
		require.Equal(t, mrrA, mrrB)
		require.Empty(t, movesA)
		require.Empty(t, movesB)
	})

	t.Run("NMI direct provider read without history mark still confirms never paid while partial history defers", func(t *testing.T) {
		env := newProjEnv(t)
		custID := env.addCustomer(t)
		subID := uuid.New()
		itemID := uuid.New()
		require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, psp_id, product_id, price_id, status, end_reason, rail, collection_policy, card_subscription, rail_subscription_id, started_at, canceled_at, ended_at, provider_read_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, 'ended', 'user', 'nmi', 'nmi_schedule', true, 'nmi-unpaid-1', $7, $8, $8, $9, $9, $9)`,
				env.mid.UUID(), subID, custID, env.pspB, env.prodA, env.priceA, jan1, feb1, mar1); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.subscription_items (
				merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, true, NULL, $7, $7)`,
				env.mid.UUID(), itemID, subID, custID, env.prodA, env.priceA, mar1); err != nil {
				return err
			}
			q := gen.New(tx)
			if err := q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID:  env.mid.UUID(),
				PspID:       env.pspB,
				EventDomain: "history",
				WatermarkAt: jan15,
			}); err != nil {
				return err
			}
			return RebuildSubscriptionsMRR(ctx, q, env.mid.UUID(), []uuid.UUID{subID}, mar1)
		}))
		require.Equal(t, int64(2000), env.sqlMRRNowAt(t, custID, jan15), "partial NMI history defers erasure")

		require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			if err := q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID:  env.mid.UUID(),
				PspID:       env.pspB,
				EventDomain: "history",
				WatermarkAt: dec15,
			}); err != nil {
				return err
			}
			return RebuildSubscriptionsMRR(ctx, q, env.mid.UUID(), []uuid.UUID{subID}, mar1)
		}))
		require.Equal(t, int64(0), env.sqlMRRNowAt(t, custID, jan15), "completed NMI history confirms never paid")
	})

	t.Run("ended subscription with backfilled pre-cutoff start nets to zero MRR", func(t *testing.T) {
		env := newProjEnv(t)
		custID := env.addCustomer(t)

		jun12 := time.Date(2025, 6, 12, 9, 0, 24, 0, time.UTC)
		jul12 := time.Date(2025, 7, 12, 9, 0, 24, 0, time.UTC)
		sep10 := time.Date(2025, 9, 10, 0, 0, 0, 0, time.UTC)
		dec13 := time.Date(2026, 12, 13, 1, 5, 54, 0, time.UTC)

		subID, itemID := env.addSub(t, custID, env.pspB, env.prodA, env.priceA, "active", sep10)
		require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			return RebuildCustomerMRR(ctx, gen.New(tx), env.mid.UUID(), custID)
		}))

		require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions
				SET status = 'ended', end_reason = 'provider_ended', canceled_at = $3, ended_at = $3, updated_at = $4
				WHERE merchant_id = $1 AND id = $2`,
				env.mid.UUID(), subID, sep10, dec13); err != nil {
				return err
			}
			if err := env.recordCancelChange(ctx, tx, subID, "decided", "provider_ended", sep10, sep10, dec13); err != nil {
				return err
			}
			return RebuildCustomerMRR(ctx, gen.New(tx), env.mid.UUID(), custID)
		}))

		env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, jun12, jul12, 2000, 1)
		require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions
				SET started_at = $3, updated_at = $4
				WHERE merchant_id = $1 AND id = $2`,
				env.mid.UUID(), subID, jun12, dec13); err != nil {
				return err
			}
			q := gen.New(tx)
			if err := RebuildSubscriptionsMRR(ctx, q, env.mid.UUID(), []uuid.UUID{subID}, dec13); err != nil {
				return err
			}
			return RebuildSubscriptionsMRR(ctx, q, env.mid.UUID(), []uuid.UUID{subID}, dec13)
		}))

		netDelta, netSubDelta := env.lineTotals(t, subID)
		require.Zero(t, netDelta, "ended subscription must have 0 net MRR across movement lines")
		require.Zero(t, netSubDelta, "ended subscription must have 0 net subscriber_delta across movement lines")

		moves := env.sqlMovementsAt(t, custID, dec13)
		require.Len(t, moves, 2, "must have exactly new (+2000 on Jun 12) and churn (-2000 on Sep 10)")
		require.Equal(t, "new", moves[0].kind)
		require.Equal(t, int64(2000), moves[0].delta)
		require.Equal(t, "churn", moves[1].kind)
		require.Equal(t, int64(-2000), moves[1].delta)
		require.Equal(t, int64(0), moves[1].mrrAfter)

		require.Equal(t, int64(2000), env.sqlMRRNowAt(t, custID, jul12), "active during paid window")
		require.Equal(t, int64(0), env.sqlMRRNowAt(t, custID, dec13), "0 MRR after ended_at")
	})
}
