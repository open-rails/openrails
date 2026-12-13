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
	hasItems     bool
	reversed     bool
}

func snapshotMovements(ms []Movement) []movementSnap {
	out := make([]movementSnap, len(ms))
	for i, m := range ms {
		vol := "nil"
		if m.Voluntary != nil {
			if *m.Voluntary {
				vol = "true"
			} else {
				vol = "false"
			}
		}
		out[i] = movementSnap{
			currency:          m.Currency,
			occurredAtMicro:   m.OccurredAt.UTC().UnixMicro(),
			delta:             m.Delta,
			mrrBefore:         m.MRRBefore,
			mrrAfter:          m.MRRAfter,
			logoDelta:         m.LogoDelta,
			customerLogoDelta: m.CustomerLogoDelta,
			cohortAtMicro:     m.CohortAt.UTC().UnixMicro(),
			cause:             m.Cause,
			kind:              m.Kind,
			voluntary:         vol,
			scheduled:         m.Scheduled,
		}
	}
	return out
}

func snapshotCancels(eps []CancelEpisode) []cancelSnap {
	out := make([]cancelSnap, len(eps))
	for i, e := range eps {
		out[i] = cancelSnap{
			endReason:    e.EndReason,
			decidedMicro: e.DecidedAt.UTC().UnixMicro(),
			endsMicro:    e.EndsAt.UTC().UnixMicro(),
			hasItems:     e.HasItems,
			reversed:     e.ReversedAt != nil,
		}
	}
	return out
}

func (e *projEnv) projectCustomerFromDB(t *testing.T, custID uuid.UUID) (ProjectedCustomer, CustomerRollups) {
	t.Helper()
	var proj ProjectedCustomer
	err := e.db.MerchantTx(e.mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		rows, err := q.ListCustomerMRRLogs(ctx, gen.ListCustomerMRRLogsParams{
			MerchantID:  e.mid.UUID(),
			CustomerIds: []uuid.UUID{custID},
		})
		if err != nil {
			return err
		}
		logs := make([]MRRLogRow, 0, len(rows))
		subSet := map[uuid.UUID]struct{}{}
		for _, r := range rows {
			subSet[r.SubscriptionID] = struct{}{}
			logs = append(logs, MRRLogRow{
				MerchantID:         r.MerchantID,
				ID:                 r.ID,
				SubscriptionID:     r.SubscriptionID,
				SubscriptionItemID: r.SubscriptionItemID,
				CustomerID:         r.CustomerID,
				Kind:               r.Kind,
				OccurredAt:         r.OccurredAt,
				ChangeID:           r.ChangeID,
				Currency:           r.Currency,
				ProductID:          r.ProductID,
				PriceID:            r.PriceID,
				MRRBefore:          r.MrrBefore,
				MRR:                r.Mrr,
				Cause:              r.Cause,
				Imported:           r.Imported,
				Returned:           r.Returned,
				Action:             r.Action,
				EndReason:          r.EndReason,
				DecidedAt:          r.DecidedAt,
				EndsAt:             r.EndsAt,
				RiskReason:         r.RiskReason,
			})
		}
		subIDs := make([]uuid.UUID, 0, len(subSet))
		for id := range subSet {
			subIDs = append(subIDs, id)
		}
		meta := CustomerMeta{SubPSP: map[uuid.UUID]uuid.UUID{}}
		if len(subIDs) > 0 {
			psps, err := q.ListCustomerMRRSubPSPs(ctx, gen.ListCustomerMRRSubPSPsParams{
				MerchantID:      e.mid.UUID(),
				SubscriptionIds: subIDs,
			})
			if err != nil {
				return err
			}
			for _, p := range psps {
				meta.SubPSP[p.ID] = p.PspID
			}
		}
		proj = ProjectCustomer(logs, meta)
		return nil
	})
	require.NoError(t, err)
	return proj, BuildCustomerRollups(proj.Movements, proj.MovementLines)
}

func (e *projEnv) sqlMRRNowAt(t *testing.T, custID uuid.UUID, asOf time.Time) int64 {
	t.Helper()
	qSQL := With(`SELECT COALESCE(sum(mrr), 0)::bigint FROM mrr_now WHERE customer_id = $3`, "$1::uuid", "$2::timestamptz")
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
	qSQL := With(`SELECT currency, occurred_at, delta, mrr_before, mrr_after, logo_delta, customer_logo_delta, cohort_at, cause, kind, voluntary, scheduled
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

func requireSameRollups(t *testing.T, a, b CustomerRollups) {
	t.Helper()
	diff := DiffCustomerRollups(a, b)
	require.Empty(t, diff.Hourly, "hourly rollups must match")
	require.Empty(t, diff.Cohort, "cohort rollups must match")
	require.Empty(t, diff.Retention, "retention rollups must match")
}

// TestOrderPermutationLiveRecordVsRestate proves that live Record(Mar 1, mrr_before=0)
// followed by Restate(Jan 1) converges to the exact same MRR timeline, point-in-time
// MRR, and rollups as Restate(Jan 1) followed by live Record(Mar 1).
func TestOrderPermutationLiveRecordVsRestate(t *testing.T) {
	env := newProjEnv(t)

	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	feb1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	mar1 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	mar15 := time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)
	apr1 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	apr15 := time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)

	t.Run("same price across live cutoff then cancel", func(t *testing.T) {
		run := func(liveFirst bool) (ProjectedCustomer, CustomerRollups, []movementSnap, [3]int64) {
			custID := env.addCustomer(t)
			initStart := jan1
			if liveFirst {
				initStart = mar1
			}
			subID, itemID := env.addSub(t, custID, env.pspA, env.prodA, env.priceA, "active", initStart)

			if liveFirst {
				// Live write arrives first at Mar 1 with mrr_before=0, mrr=2000.
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					q := gen.New(tx)
					rows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
					if err != nil {
						return err
					}
					return Record(ctx, q, nil, &rows[0], Who{Origin: "webhook"})
				}))
				// Historical bills and Jan 1 start arrive later, followed by Restate (twice for idempotency).
				env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, jan1, feb1, 2000, 1)
				env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, feb1, mar1, 2000, 1)
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET started_at = $3, updated_at = $4 WHERE merchant_id = $1 AND id = $2`,
						env.mid.UUID(), subID, jan1, mar15); err != nil {
						return err
					}
					q := gen.New(tx)
					if err := Restate(ctx, q, env.mid.UUID(), []uuid.UUID{subID}, mar15); err != nil {
						return err
					}
					return Restate(ctx, q, env.mid.UUID(), []uuid.UUID{subID}, mar15)
				}))
			} else {
				// Restate arrives first with Jan 1 start and bills, then live write at Mar 1.
				env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, jan1, feb1, 2000, 1)
				env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, feb1, mar1, 2000, 1)
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					return Restate(ctx, gen.New(tx), env.mid.UUID(), []uuid.UUID{subID}, mar1)
				}))
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					q := gen.New(tx)
					oldRows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
					if err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET current_period_starts_at = $3, current_period_ends_at = $4, updated_at = $3 WHERE merchant_id = $1 AND id = $2`,
						env.mid.UUID(), subID, mar1, apr1); err != nil {
						return err
					}
					newRows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
					if err != nil {
						return err
					}
					return Record(ctx, q, &oldRows[0], &newRows[0], Who{Origin: "webhook"})
				}))
			}

			// Both orders then cancel at Apr 1.
			require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
				q := gen.New(tx)
				oldRows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
				if err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET status = 'ended', dunning_state = NULL, end_reason = 'user', canceled_at = $3, ended_at = $3, updated_at = $3 WHERE merchant_id = $1 AND id = $2`,
					env.mid.UUID(), subID, apr1); err != nil {
					return err
				}
				newRows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
				if err != nil {
					return err
				}
				return Record(ctx, q, &oldRows[0], &newRows[0], Who{Origin: "customer"})
			}))

			proj, rollups := env.projectCustomerFromDB(t, custID)
			sqlMoves := env.sqlMovementsAt(t, custID, apr15)
			mrrPoints := [3]int64{
				env.sqlMRRNowAt(t, custID, feb1),
				env.sqlMRRNowAt(t, custID, mar15),
				env.sqlMRRNowAt(t, custID, apr15),
			}
			return proj, rollups, sqlMoves, mrrPoints
		}

		projA, rollupsA, sqlMovesA, mrrA := run(false)
		projB, rollupsB, sqlMovesB, mrrB := run(true)

		require.Equal(t, [3]int64{2000, 2000, 0}, mrrA)
		require.Equal(t, mrrA, mrrB, "point-in-time MRR at Feb 1, Mar 15, Apr 15 must match across arrival orders")
		require.Equal(t, snapshotMovements(projA.Movements), snapshotMovements(projB.Movements), "projected movements must match")
		require.Equal(t, sqlMovesA, sqlMovesB, "SQL Derived movements must match")
		require.Len(t, sqlMovesB, 2, "must have Jan 1 new and Apr 1 churn with no spurious Mar 1 movement")
		require.Equal(t, snapshotCancels(projA.CancelEpisodes), snapshotCancels(projB.CancelEpisodes))
		requireSameRollups(t, rollupsA, rollupsB)
	})

	t.Run("price expansion at live cutoff reconciles pre-cutoff span", func(t *testing.T) {
		run := func(liveFirst bool) (ProjectedCustomer, CustomerRollups, [2]int64) {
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
					q := gen.New(tx)
					rows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
					if err != nil {
						return err
					}
					return Record(ctx, q, nil, &rows[0], Who{Origin: "webhook"})
				}))
				env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, jan1, feb1, 2000, 1)
				env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, feb1, mar1, 2000, 1)
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET started_at = $3, updated_at = $4 WHERE merchant_id = $1 AND id = $2`,
						env.mid.UUID(), subID, jan1, mar15); err != nil {
						return err
					}
					return Restate(ctx, gen.New(tx), env.mid.UUID(), []uuid.UUID{subID}, mar15)
				}))
			} else {
				env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, jan1, feb1, 2000, 1)
				env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, feb1, mar1, 2000, 1)
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					return Restate(ctx, gen.New(tx), env.mid.UUID(), []uuid.UUID{subID}, mar1)
				}))
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					q := gen.New(tx)
					oldRows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
					if err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET price_id = $3, updated_at = $4 WHERE merchant_id = $1 AND id = $2`,
						env.mid.UUID(), subID, env.priceB, mar1); err != nil {
						return err
					}
					newRows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
					if err != nil {
						return err
					}
					return Record(ctx, q, &oldRows[0], &newRows[0], Who{Origin: "webhook"})
				}))
			}

			proj, rollups := env.projectCustomerFromDB(t, custID)
			return proj, rollups, [2]int64{env.sqlMRRNowAt(t, custID, feb1), env.sqlMRRNowAt(t, custID, mar15)}
		}

		projA, rollupsA, mrrA := run(false)
		projB, rollupsB, mrrB := run(true)

		require.Equal(t, [2]int64{2000, 3500}, mrrA)
		require.Equal(t, mrrA, mrrB)
		require.Len(t, projA.Movements, 2)
		require.Len(t, projB.Movements, 2)
		require.Equal(t, projA.Movements[0].Kind, projB.Movements[0].Kind)
		require.Equal(t, projA.Movements[0].Delta, projB.Movements[0].Delta)
		require.Equal(t, projA.Movements[1].Kind, projB.Movements[1].Kind)
		require.Equal(t, projA.Movements[1].Delta, projB.Movements[1].Delta)
		require.Equal(t, "new", projB.Movements[0].Kind)
		require.Equal(t, int64(2000), projB.Movements[0].Delta)
		require.Equal(t, "expansion", projB.Movements[1].Kind)
		require.Equal(t, int64(1500), projB.Movements[1].Delta)
		require.Equal(t, int64(2000), projB.Movements[1].MRRBefore)
		require.Equal(t, int64(3500), projB.Movements[1].MRRAfter)
		requireSameRollups(t, rollupsA, rollupsB)
	})

	t.Run("risk row before initial subscribed level does not clamp start forward", func(t *testing.T) {
		run := func(riskFirst bool) ([]movementSnap, [2]int64) {
			custID := env.addCustomer(t)
			subID := uuid.New()
			require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
				var priceArg any = env.priceA
				var startArg any = jan1
				if riskFirst {
					priceArg = nil
					startArg = nil
				}
				_, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
					merchant_id, id, customer_id, psp_id, product_id, price_id, status, rail, collection_policy, card_subscription, started_at, created_at, updated_at
				) VALUES ($1, $2, $3, $4, $5, $6, 'active', 'stripe', 'provider', false, $7, $8, $8)`,
					env.mid.UUID(), subID, custID, env.pspA, env.prodA, priceArg, startArg, mar1)
				return err
			}))

			if riskFirst {
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					return RecordUnverifiedRisk(ctx, gen.New(tx), env.mid.UUID(), []uuid.UUID{subID}, true, mar1)
				}))
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					q := gen.New(tx)
					oldRows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
					if err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET price_id = $3, started_at = $4, updated_at = $5 WHERE merchant_id = $1 AND id = $2`,
						env.mid.UUID(), subID, env.priceA, jan1, mar1); err != nil {
						return err
					}
					newRows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
					if err != nil {
						return err
					}
					return Record(ctx, q, &oldRows[0], &newRows[0], Who{Origin: "sync"})
				}))
			} else {
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					q := gen.New(tx)
					rows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
					if err != nil {
						return err
					}
					return Record(ctx, q, nil, &rows[0], Who{Origin: "sync"})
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
// via Record converges identically to pricing/starting first and ending later.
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

	run := func(m mode) (ProjectedCustomer, CustomerRollups, []movementSnap, [2]int64) {
		custID := env.addCustomer(t)
		subID := uuid.New()

		switch m {
		case pricedFirst:
			require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
					merchant_id, id, customer_id, psp_id, product_id, price_id, status, rail, collection_policy, card_subscription, started_at, created_at, updated_at
				) VALUES ($1, $2, $3, $4, $5, $6, 'active', 'stripe', 'provider', false, $7, $7, $7)`,
					env.mid.UUID(), subID, custID, env.pspA, env.prodA, env.priceA, jan1); err != nil {
					return err
				}
				q := gen.New(tx)
				rows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
				if err != nil {
					return err
				}
				return Record(ctx, q, nil, &rows[0], Who{Origin: "sync"})
			}))
			require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
				q := gen.New(tx)
				oldRows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
				if err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET status = 'ended', dunning_state = NULL, end_reason = 'user', canceled_at = $3, ended_at = $3, updated_at = $3 WHERE merchant_id = $1 AND id = $2`,
					env.mid.UUID(), subID, feb1); err != nil {
					return err
				}
				newRows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
				if err != nil {
					return err
				}
				return Record(ctx, q, &oldRows[0], &newRows[0], Who{Origin: "customer"})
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
				q := gen.New(tx)
				rows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
				if err != nil {
					return err
				}
				return Record(ctx, q, nil, &rows[0], Who{Origin: "customer"})
			}))
			// Populate PriceID and StartedAt later at Mar 1.
			require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
				q := gen.New(tx)
				oldRows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
				if err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET price_id = $3, started_at = $4, updated_at = $5 WHERE merchant_id = $1 AND id = $2`,
					env.mid.UUID(), subID, env.priceA, jan1, mar1); err != nil {
					return err
				}
				newRows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
				if err != nil {
					return err
				}
				return Record(ctx, q, &oldRows[0], &newRows[0], Who{Origin: "sync"})
			}))
		}

		proj, rollups := env.projectCustomerFromDB(t, custID)
		return proj, rollups, env.sqlMovementsAt(t, custID, mar1), [2]int64{env.sqlMRRNowAt(t, custID, jan15), env.sqlMRRNowAt(t, custID, mar1)}
	}

	projA, rollupsA, sqlMovesA, mrrA := run(pricedFirst)
	projB, rollupsB, sqlMovesB, mrrB := run(endedUnpricedUndatedFirst)
	projC, rollupsC, sqlMovesC, mrrC := run(endedUnpricedWithStartFirst)

	require.Equal(t, [2]int64{2000, 0}, mrrA)
	require.Equal(t, mrrA, mrrB)
	require.Equal(t, mrrA, mrrC)
	require.Equal(t, snapshotMovements(projA.Movements), snapshotMovements(projB.Movements))
	require.Equal(t, snapshotMovements(projA.Movements), snapshotMovements(projC.Movements))
	require.Equal(t, sqlMovesA, sqlMovesB)
	require.Equal(t, sqlMovesA, sqlMovesC)
	require.Len(t, sqlMovesB, 2)
	require.Equal(t, "new", sqlMovesB[0].kind)
	require.Equal(t, "churn", sqlMovesB[1].kind)
	require.Equal(t, snapshotCancels(projA.CancelEpisodes), snapshotCancels(projB.CancelEpisodes))
	require.Equal(t, snapshotCancels(projA.CancelEpisodes), snapshotCancels(projC.CancelEpisodes))
	requireSameRollups(t, rollupsA, rollupsB)
	requireSameRollups(t, rollupsA, rollupsC)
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
			q := gen.New(tx)
			rows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
			if err != nil {
				return err
			}
			if err := Record(ForRestate(ctx), q, nil, &rows[0], Who{Origin: "import"}); err != nil {
				return err
			}
			return Restate(ctx, q, env.mid.UUID(), []uuid.UUID{subID}, mar1)
		}))
		return env, ccPSP, custID, subID, itemID
	}

	t.Run("CCBill paid subscription converges across read-first and history-first", func(t *testing.T) {
		normProd := uuid.MustParse("00000000-0000-0000-0000-000000000001")
		normPSP := uuid.MustParse("00000000-0000-0000-0000-000000000002")
		normalizeRollups := func(r CustomerRollups, prodID, pspID uuid.UUID) CustomerRollups {
			out := newCustomerRollups()
			mapID := func(id, from, to uuid.UUID) uuid.UUID {
				if id == from {
					return to
				}
				return id
			}
			for k, v := range r.Hourly {
				k.ProductID = mapID(k.ProductID, prodID, normProd)
				k.PSPID = mapID(k.PSPID, pspID, normPSP)
				out.Hourly[k] = v
			}
			for k, v := range r.Cohort {
				k.ProductID = mapID(k.ProductID, prodID, normProd)
				out.Cohort[k] = v
			}
			for k, v := range r.Retention {
				k.ProductID = mapID(k.ProductID, prodID, normProd)
				out.Retention[k] = v
			}
			return out
		}

		run := func(readFirst bool) (ProjectedCustomer, CustomerRollups, [2]int64) {
			env, ccPSP, custID, subID, itemID := seedEndedCCBill(t)
			require.Equal(t, int64(2000), env.sqlMRRNowAt(t, custID, jan15), "book-imported ended sub starts with MRR")

			stampRead := func() {
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET provider_read_at = $3 WHERE merchant_id = $1 AND id = $2`,
						env.mid.UUID(), subID, mar1); err != nil {
						return err
					}
					return Restate(ctx, gen.New(tx), env.mid.UUID(), []uuid.UUID{subID}, mar1)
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
					return Restate(ctx, q, env.mid.UUID(), []uuid.UUID{subID}, mar1)
				}))
			}

			if readFirst {
				stampRead()
				// Before psp_history pulls bills, ProviderReadAt alone must NOT erase imported MRR!
				require.Equal(t, int64(2000), env.sqlMRRNowAt(t, custID, jan15), "ProviderReadAt before psp_history must preserve imported MRR")
				pullHistory()
			} else {
				pullHistory()
				stampRead()
			}

			proj, rollups := env.projectCustomerFromDB(t, custID)
			return proj, normalizeRollups(rollups, env.prodA, ccPSP), [2]int64{env.sqlMRRNowAt(t, custID, jan15), env.sqlMRRNowAt(t, custID, mar1)}
		}

		projA, rollupsA, mrrA := run(true)
		projB, rollupsB, mrrB := run(false)
		require.Equal(t, [2]int64{2000, 0}, mrrA)
		require.Equal(t, mrrA, mrrB)
		require.Equal(t, snapshotMovements(projA.Movements), snapshotMovements(projB.Movements))
		requireSameRollups(t, rollupsA, rollupsB)
	})

	t.Run("CCBill genuinely never-paid subscription clears only once history reaches StartedAt", func(t *testing.T) {
		run := func(readFirst bool) (ProjectedCustomer, [2]int64) {
			env, ccPSP, custID, subID, _ := seedEndedCCBill(t)

			stampRead := func() {
				require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET provider_read_at = $3 WHERE merchant_id = $1 AND id = $2`,
						env.mid.UUID(), subID, mar1); err != nil {
						return err
					}
					return Restate(ctx, gen.New(tx), env.mid.UUID(), []uuid.UUID{subID}, mar1)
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
					return Restate(ctx, q, env.mid.UUID(), []uuid.UUID{subID}, mar1)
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

			proj, _ := env.projectCustomerFromDB(t, custID)
			return proj, [2]int64{env.sqlMRRNowAt(t, custID, jan15), env.sqlMRRNowAt(t, custID, mar1)}
		}

		projA, mrrA := run(true)
		projB, mrrB := run(false)
		require.Equal(t, [2]int64{0, 0}, mrrA)
		require.Equal(t, mrrA, mrrB)
		require.Empty(t, projA.Movements)
		require.Empty(t, projB.Movements)
	})

	t.Run("NMI direct provider read without history mark still confirms never paid while partial history defers", func(t *testing.T) {
		env := newProjEnv(t)
		custID := env.addCustomer(t)
		subID := uuid.New()
		require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, psp_id, product_id, price_id, status, end_reason, rail, collection_policy, card_subscription, rail_subscription_id, started_at, canceled_at, ended_at, provider_read_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, 'ended', 'user', 'nmi', 'nmi_schedule', true, 'nmi-unpaid-1', $7, $8, $8, $9, $9, $9)`,
				env.mid.UUID(), subID, custID, env.pspB, env.prodA, env.priceA, jan1, feb1, mar1); err != nil {
				return err
			}
			// Partial history mark (> StartedAt) defers never-paid erasure.
			q := gen.New(tx)
			if err := q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID:  env.mid.UUID(),
				PspID:       env.pspB,
				EventDomain: "history",
				WatermarkAt: jan15,
			}); err != nil {
				return err
			}
			return Restate(ctx, q, env.mid.UUID(), []uuid.UUID{subID}, mar1)
		}))
		require.Equal(t, int64(2000), env.sqlMRRNowAt(t, custID, jan15), "partial NMI history defers erasure")

		// Completing history past StartedAt confirms never paid.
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
			return Restate(ctx, q, env.mid.UUID(), []uuid.UUID{subID}, mar1)
		}))
		require.Equal(t, int64(0), env.sqlMRRNowAt(t, custID, jan15), "completed NMI history confirms never paid")
	})

	t.Run("ended subscription with live level at ended_at and backfilled pre-cutoff start nets to zero MRR", func(t *testing.T) {
		env := newProjEnv(t)
		custID := env.addCustomer(t)

		jun12 := time.Date(2025, 6, 12, 9, 0, 24, 0, time.UTC)
		jul12 := time.Date(2025, 7, 12, 9, 0, 24, 0, time.UTC)
		sep10 := time.Date(2025, 9, 10, 0, 0, 0, 0, time.UTC)
		dec13 := time.Date(2026, 12, 13, 1, 5, 54, 0, time.UTC)

		// 1. Live level lands at Sep 10 with mrr_before=0, mrr=2000 (simulating
		// initial materialization before history ran).
		subID, itemID := env.addSub(t, custID, env.pspB, env.prodA, env.priceA, "active", sep10)
		require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			rows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
			if err != nil {
				return err
			}
			return Record(ctx, q, nil, &rows[0], Who{Origin: "reconcile"})
		}))

		// 2. Subscription ends at Sep 10 with provider_ended (recorded on Dec 13,
		// so cancel.occurred_at = Dec 13 and ends_at = Sep 10 == first live level).
		require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			before, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions
				SET status = 'ended', end_reason = 'provider_ended', canceled_at = $3, ended_at = $3, updated_at = $4
				WHERE merchant_id = $1 AND id = $2`,
				env.mid.UUID(), subID, sep10, dec13); err != nil {
				return err
			}
			after, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: env.mid.UUID(), Ids: []uuid.UUID{subID}})
			if err != nil {
				return err
			}
			return Record(ctx, q, &before[0], &after[0], Who{Origin: "reconcile"})
		}))

		// 3. History later discovers a Jun 12 paid bill, pulls started_at back to Jun 12,
		// and calls Restate (twice for idempotency).
		env.addPaidBill(t, custID, subID, itemID, env.prodA, env.priceA, jun12, jul12, 2000, 1)
		require.NoError(t, env.db.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE billing.subscriptions
				SET started_at = $3, updated_at = $4
				WHERE merchant_id = $1 AND id = $2`,
				env.mid.UUID(), subID, jun12, dec13); err != nil {
				return err
			}
			q := gen.New(tx)
			if err := Restate(ctx, q, env.mid.UUID(), []uuid.UUID{subID}, dec13); err != nil {
				return err
			}
			return Restate(ctx, q, env.mid.UUID(), []uuid.UUID{subID}, dec13)
		}))

		proj, _ := env.projectCustomerFromDB(t, custID)
		var netDelta int64
		var netSubDelta int32
		for _, ln := range proj.MovementLines {
			if ln.SubscriptionID == subID {
				netDelta += ln.Delta
				netSubDelta += ln.SubscriberDelta
			}
		}
		require.Zero(t, netDelta, "ended subscription must have 0 net MRR across movement lines")
		require.Zero(t, netSubDelta, "ended subscription must have 0 net subscriber_delta across movement lines")
		require.Len(t, proj.Movements, 2, "must have exactly new (+2000 on Jun 12) and churn (-2000 on Sep 10)")
		require.Equal(t, "new", proj.Movements[0].Kind)
		require.Equal(t, int64(2000), proj.Movements[0].Delta)
		require.Equal(t, "churn", proj.Movements[1].Kind)
		require.Equal(t, int64(-2000), proj.Movements[1].Delta)
		require.Equal(t, int64(0), proj.Movements[1].MRRAfter)

		require.Equal(t, int64(2000), env.sqlMRRNowAt(t, custID, jul12), "active during paid window")
		require.Equal(t, int64(0), env.sqlMRRNowAt(t, custID, dec13), "0 MRR after ended_at")
		require.Equal(t, snapshotMovements(proj.Movements), env.sqlMovementsAt(t, custID, dec13), "Go projector must match SQL Derived")
	})
}
