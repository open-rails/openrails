//go:build integration

package critical_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/reconcile"
)

// MRR is read from its facts: a cancellation at period end is a movement
// dated at its end, written when it is decided and counted once that instant
// passes, with nothing run then.
func TestMRRFacts(t *testing.T) {
	t.Run("OR-J42-S34/a-cancel-at-period-end-counts-at-its-end-with-no-job-and-a-resume-before-then-removes-it", cancelCountsAtItsEnd)
	t.Run("OR-J42-S35/an-add-on-bought-before-the-end-turns-the-churn-into-contraction", addOnTurnsChurnIntoContraction)
	t.Run("OR-J42-S36/at-risk-mrr-follows-a-price-change-during-a-case", atRiskFollowsAPriceChange)
	t.Run("OR-J42-S57/a-history-a-provider-read-writes-is-the-history-the-live-changes-wrote", restatedHistoryIsTheLiveOne)
}

// usdOnly filters a metrics query to dollars.
var usdOnly = map[string][]string{"currency": {"USD"}}

// mrrThrough is a USD measure over the hour before to, read at the clock.
func mrrThrough(t *testing.T, a *authorityWorld, measure string, to time.Time) int64 {
	t.Helper()
	window := &billing.MetricsRange{From: to.Add(-time.Hour).Format(time.RFC3339), To: to.Format(time.RFC3339)}
	return whole(t, only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{measure}, Range: window, Filters: usdOnly}))[measure])
}

// subscriptionMRRRow is the subscription's MRR row as its writers left it:
// its level and its end.
func subscriptionMRRRow(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) (int64, *time.Time) {
	t.Helper()
	var level int64
	var ends *time.Time
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT mrr, ends_at FROM "+pgx.Identifier{a.schema, "subscription_mrr"}.Sanitize()+
		" WHERE merchant_id = $1 AND subscription_id = $2", a.alpha.MerchantID().UUID(), sub.UUID()).Scan(&level, &ends))
	return level, ends
}

func cancelCountsAtItsEnd(t *testing.T) {
	a, _, sub := purchasedMembership(t)
	alice := customerOf(a.alice)
	end := *sub.CurrentPeriodEndsAt
	began := a.clock.Now()
	scheduledChurn := func() map[string]int64 {
		t.Helper()
		ahead := &billing.MetricsRange{From: a.clock.Now().Format(time.RFC3339), To: end.Add(time.Second).Format(time.RFC3339)}
		return split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"scheduled_mrr"}, By: []string{"movement"}, Range: ahead, Filters: usdOnly}),
			"movement", "scheduled_mrr")
	}
	customerCancel(t, a, sub.ID)

	// MRR holds until the end, even read at an instant past it.
	require.EqualValues(t, dailyTenMRR, mrrThrough(t, a, "mrr", a.clock.Now().Add(time.Second)))
	require.EqualValues(t, dailyTenMRR, mrrThrough(t, a, "mrr", end.Add(time.Hour)), "a change ahead counts once its date passes")
	require.Equal(t, map[string]int64{"churn": -dailyTenMRR}, scheduledChurn())

	// A resume before the end removes it.
	a.clock.Advance(time.Hour)
	_, err := a.alpha.ResumeSubscription(t.Context(), sub.ID)
	require.NoError(t, err)
	require.Empty(t, scheduledChurn())
	require.EqualValues(t, dailyTenMRR, mrrThrough(t, a, "mrr", end.Add(2*time.Hour)))

	// Canceled again, the end passes with nothing run: MRR and the customer
	// are gone from that instant.
	a.clock.Advance(time.Hour)
	customerCancel(t, a, sub.ID)
	a.clock.Advance(end.Sub(a.clock.Now()) + time.Hour)
	require.Zero(t, mrrThrough(t, a, "mrr", a.clock.Now()), "the end counts with no job")
	require.Zero(t, mrrThrough(t, a, "subscribers", a.clock.Now()))
	require.EqualValues(t, dailyTenMRR, mrrThrough(t, a, "mrr", end), "MRR holds until the end")
	require.Equal(t, billing.SubscriptionMRR{Amount: 0, Currency: "USD"}, mrrOf(t, a.alpha, sub.ID))
	kinds := split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr_movements"}, By: []string{"movement"},
		Range: &billing.MetricsRange{From: began.Add(-time.Hour).Format(time.RFC3339), To: a.clock.Now().Format(time.RFC3339)}, Filters: usdOnly}), "movement", "mrr_movements")
	require.Equal(t, map[string]int64{"new": dailyTenMRR, "churn": -dailyTenMRR}, kinds)

	// The churn was written at the cancel, dated at the end, and the
	// subscription's row is as the cancel left it: no job touched it.
	moves := mrrMoves(t, a.world, a.alpha, alice)
	require.Equal(t, []string{mrrKind("USD", "new", dailyTenMRR), mrrKind("USD", "churn", -dailyTenMRR)}, mrrKinds(moves), "the resumed churn is gone")
	require.True(t, moves[1].Scheduled)
	require.True(t, moves[1].OccurredAt.Equal(end), "dated at the end, %s", moves[1].OccurredAt)
	require.Equal(t, -1, moves[1].Logo)
	require.NotNil(t, moves[1].Voluntary)
	require.True(t, *moves[1].Voluntary)
	level, ends := subscriptionMRRRow(t, a, sub.ID)
	require.EqualValues(t, dailyTenMRR, level)
	require.NotNil(t, ends)
	require.True(t, ends.Equal(end))
}

func addOnTurnsChurnIntoContraction(t *testing.T) {
	a, provider, sub := purchasedMembership(t)
	alice := customerOf(a.alice)
	end := *sub.CurrentPeriodEndsAt
	began := a.clock.Now()
	weekly := mrrPlan(t, a.alpha, "s35-add-on", billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 7_000_000, BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
	customerCancel(t, a, sub.ID)

	// An add-on bought before the end: the customer keeps MRR past it.
	a.clock.Advance(time.Hour)
	buyMRRPlan(t, a, provider, weekly, 7_000_000, "s35-add-on")

	// The end passes with nothing run: she stays a customer, at the add-on,
	// and the plan's end is contraction, not churn.
	a.clock.Advance(end.Sub(a.clock.Now()) + time.Hour)
	require.EqualValues(t, weeklyMRR, mrrThrough(t, a, "mrr", a.clock.Now()), "the end counts with no job")
	require.EqualValues(t, 1, mrrThrough(t, a, "subscribers", a.clock.Now()))
	window := &billing.MetricsRange{From: began.Add(-time.Hour).Format(time.RFC3339), To: a.clock.Now().Format(time.RFC3339)}
	kinds := split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr_movements"}, By: []string{"movement"}, Range: window, Filters: usdOnly}),
		"movement", "mrr_movements")
	require.Equal(t, map[string]int64{"new": dailyTenMRR, "expansion": weeklyMRR, "contraction": -dailyTenMRR}, kinds, "no churn")

	// Written when the add-on was bought, the end's movement is contraction.
	moves := mrrMoves(t, a.world, a.alpha, alice)
	require.Equal(t, []string{mrrKind("USD", "new", dailyTenMRR), mrrKind("USD", "expansion", weeklyMRR), mrrKind("USD", "contraction", -dailyTenMRR)},
		mrrKinds(moves))
	require.True(t, moves[2].Scheduled)
	require.True(t, moves[2].OccurredAt.Equal(end))
	require.Equal(t, 0, moves[2].Logo)
	require.Equal(t, 0, moves[2].CustomerLogo)
	require.Nil(t, moves[2].Voluntary)
	require.Equal(t, int64(weeklyMRR), moves[2].After)
}

func atRiskFollowsAPriceChange(t *testing.T) {
	a, _, sub := purchasedMembershipWith(t, 7*24)
	twenty, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: sub.ProductID, Key: "s36-twenty", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 20_000_000,
		BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
	require.NoError(t, err)
	var twentyID string
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id::text FROM "+pgx.Identifier{a.schema, "prices"}.Sanitize()+" WHERE merchant_id = $1 AND public_id = $2",
		a.alpha.MerchantID().UUID(), twenty.ID.String()).Scan(&twentyID))
	// 20.00 a week, 52 over 12 months, rounded once.
	const weeklyTwentyMRR = 86_666_667
	began := a.clock.Now()
	declined, repriced, recovered := began.Add(time.Hour), began.Add(2*time.Hour), began.Add(3*time.Hour)

	// The subscription's own writes, each as its writer dates it and records
	// its MRR: past due, moved to the larger price while past due, then paid.
	database, err := producerDB(a.pool, a.schema)
	require.NoError(t, err)
	write := func(at time.Time, set string, args ...any) {
		t.Helper()
		require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context, tx pgx.Tx) error {
			q, ids := gen.New(tx), []uuid.UUID{sub.ID.UUID()}
			old, err := q.ListMRRSubscriptions(ctx, gen.ListMRRSubscriptionsParams{MerchantID: a.alpha.MerchantID().UUID(), Ids: ids})
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "UPDATE billing.subscriptions SET "+set+", lifecycle_rev = lifecycle_rev + 1, updated_at = $3 WHERE merchant_id = $1 AND id = $2",
				append([]any{a.alpha.MerchantID().UUID(), sub.ID.UUID(), at}, args...)...); err != nil {
				return err
			}
			written, err := q.ListMRRSubscriptions(ctx, gen.ListMRRSubscriptionsParams{MerchantID: a.alpha.MerchantID().UUID(), Ids: ids})
			if err != nil {
				return err
			}
			return mrrhistory.Track(ctx, q, &old[0], &written[0], false)
		}))
	}
	write(declined, "status = 'past_due'")
	write(repriced, "price_id = $4::uuid", twentyID)
	write(recovered, "status = 'active'")
	a.clock.Advance(4 * time.Hour)

	at := func(edge time.Time, by ...string) map[string]int64 {
		t.Helper()
		return atRiskMRR(t, a.alpha, riskWindow(began, edge), by...)
	}
	require.Equal(t, map[string]int64{"USD": weeklyTenMRR}, at(declined.Add(30*time.Minute)))
	require.Equal(t, map[string]int64{"USD": weeklyTwentyMRR}, at(repriced.Add(30*time.Minute)), "at risk at the new price")
	require.Equal(t, map[string]int64{"USD past_due": weeklyTwentyMRR}, at(repriced.Add(30*time.Minute), "risk_reason"))
	require.Empty(t, at(recovered.Add(30*time.Minute)))
	require.Equal(t, []string{"past_due recovered [past_due past_due]"}, riskCases(t, a.world, a.alpha, sub.ID), "the change ends its episode at the old amount and begins one at the new")
	rows, err := a.pool.Query(t.Context(), "SELECT mrr_at_entry FROM "+pgx.Identifier{a.schema, "mrr_risk_episodes"}.Sanitize()+
		" WHERE merchant_id = $1 AND subscription_id = $2 AND reason = 'any' ORDER BY entered_at", a.alpha.MerchantID().UUID(), sub.ID.UUID())
	require.NoError(t, err)
	amounts, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	require.NoError(t, err)
	require.Equal(t, []int64{weeklyTenMRR, weeklyTwentyMRR}, amounts, "the case's MRR whatever its reasons, at each amount")
	require.Equal(t, map[string]float64{"USD": 1}, recoveryRate(t, a.alpha, riskWindow(began, a.clock.Now())))
}

// restatedHistoryIsTheLiveOne gives two customers the same two
// subscriptions: one's are written as they happen, the other's land with no
// recorded start and a read of their provider states it. Each history is a
// membership from its start, an add-on bought later and the membership
// canceled at its period end: the same movements, at the same instants.
func restatedHistoryIsTheLiveOne(t *testing.T) {
	a, _ := newPaymentWorld(t)
	w := a.world
	ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
	mid := w.alpha.MerchantID().UUID()
	membership := mrrPlan(t, w.alpha, "s57-member", billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 30_000_000, BillingIntervalMonths: ptr(1)}})
	addOn := mrrPlan(t, w.alpha, "s57-addon", billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000, BillingIntervalMonths: ptr(1)}})
	priceRow := func(id billing.PriceID) (product, price uuid.UUID) {
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT product_id, id FROM "+pgx.Identifier{w.schema, "prices"}.Sanitize()+" WHERE merchant_id = $1 AND public_id = $2",
			mid, id.String()).Scan(&product, &price))
		return product, price
	}
	psps, err := w.alpha.ListPSPs(t.Context(), billing.PSPListParams{})
	require.NoError(t, err)
	require.NotEmpty(t, psps.Items)
	psp := psps.Items[0].ID.UUID()
	database, err := producerDB(w.pool, w.schema)
	require.NoError(t, err)

	now := w.clock.Now().Truncate(time.Second)
	started, addedOn, decided, ends := now.Add(-20*24*time.Hour), now.Add(-12*24*time.Hour), now.Add(-5*24*time.Hour), now.Add(10*24*time.Hour)
	type spec struct {
		price            billing.PriceID
		start, periodEnd time.Time
		canceled         bool
	}
	specs := []spec{{price: membership, start: started, periodEnd: ends, canceled: true}, {price: addOn, start: addedOn, periodEnd: addedOn.AddDate(0, 1, 0)}}
	insert := func(tx pgx.Tx, customer uuid.UUID, ref string, sp spec, known bool, at time.Time) uuid.UUID {
		product, price := priceRow(sp.price)
		status, cancelType, canceledAt, endedAt := "active", (*string)(nil), (*time.Time)(nil), (*time.Time)(nil)
		if sp.canceled && !known {
			status, cancelType, canceledAt, endedAt = "canceled", ptr("user"), &decided, &sp.periodEnd
		}
		startedAt := &sp.start
		if !known {
			startedAt = nil
		}
		var id uuid.UUID
		require.NoError(t, tx.QueryRow(t.Context(), "INSERT INTO billing.subscriptions (merchant_id, customer_id, product_id, price_id, status, rail, collection_policy, rail_subscription_id, psp_id,"+
			" started_at, current_period_starts_at, current_period_ends_at, canceled_at, ended_at, cancel_type, created_at, updated_at)"+
			" VALUES ($1, $2, $3, $4, $5, 'stripe', 'provider', $6, $7, $8, $9, $10, $11, $12, $13, $14, $14) RETURNING id",
			mid, customer, product, price, status, ref, psp, startedAt, sp.start, sp.periodEnd, canceledAt, endedAt, cancelType, at).Scan(&id))
		return id
	}
	// tracked runs one write of the subscriptions in a transaction, as their
	// writer records it.
	tracked := func(write func(tx pgx.Tx) []uuid.UUID, before []uuid.UUID) {
		require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			old := map[uuid.UUID]gen.BillingSubscription{}
			rows, err := q.ListMRRSubscriptions(ctx, gen.ListMRRSubscriptionsParams{MerchantID: mid, Ids: before})
			if err != nil {
				return err
			}
			for _, r := range rows {
				old[r.ID] = r
			}
			ids := write(tx)
			written, err := q.ListMRRSubscriptions(ctx, gen.ListMRRSubscriptionsParams{MerchantID: mid, Ids: ids})
			if err != nil {
				return err
			}
			var changes []mrrhistory.Change
			for i := range written {
				c := mrrhistory.Change{New: &written[i]}
				if o, ok := old[written[i].ID]; ok {
					c.Old = &o
				}
				changes = append(changes, c)
			}
			return mrrhistory.TrackAll(ctx, q, changes)
		}))
	}
	newCustomer := func() uuid.UUID {
		id := uuid.New()
		_, err := w.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{w.schema, "customers"}.Sanitize()+" (merchant_id, id) VALUES ($1, $2)", mid, id)
		require.NoError(t, err)
		return id
	}

	// Live: each change written as it happens.
	live := newCustomer()
	var member uuid.UUID
	tracked(func(tx pgx.Tx) []uuid.UUID {
		member = insert(tx, live, "s57-live-member", specs[0], true, started)
		return []uuid.UUID{member}
	}, nil)
	tracked(func(tx pgx.Tx) []uuid.UUID {
		return []uuid.UUID{insert(tx, live, "s57-live-addon", specs[1], true, addedOn)}
	}, nil)
	tracked(func(tx pgx.Tx) []uuid.UUID {
		_, err := tx.Exec(t.Context(), "UPDATE billing.subscriptions SET status = 'canceled', cancel_type = 'user', canceled_at = $3, ended_at = $4,"+
			" lifecycle_rev = lifecycle_rev + 1, updated_at = $3 WHERE merchant_id = $1 AND id = $2", mid, member, decided, ends)
		require.NoError(t, err)
		return []uuid.UUID{member}
	}, []uuid.UUID{member})

	// Read: landed as an import lands them, with no start, then each start
	// as a read of their provider states it.
	read := newCustomer()
	var landed []uuid.UUID
	tracked(func(tx pgx.Tx) []uuid.UUID {
		landed = []uuid.UUID{insert(tx, read, "s57-read-member", specs[0], false, now), insert(tx, read, "s57-read-addon", specs[1], false, now)}
		return landed
	}, nil)
	require.Empty(t, mrrMoves(t, w, w.alpha, billing.CustomerID(read)), "no movement before a read states the starts")
	for i, id := range landed {
		require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			reason, err := reconcile.FillSubscriptionUnknowns(ctx, database.NewWithPgxTx(tx), id, nil, &specs[i].start, now, nil)
			require.Empty(t, reason)
			return err
		}))
	}

	liveMoves, readMoves := mrrMoves(t, w, w.alpha, billing.CustomerID(live)), mrrMoves(t, w, w.alpha, billing.CustomerID(read))
	const memberMRR, addOnMRR = 30_000_000, 10_000_000
	require.Equal(t, []string{mrrKind("USD", "new", memberMRR), mrrKind("USD", "expansion", addOnMRR), mrrKind("USD", "contraction", -memberMRR)}, mrrKinds(liveMoves))
	require.Equal(t, liveMoves, readMoves, "the read's history is the live one: kinds, causes, levels, logos and instants")
	require.True(t, readMoves[2].Scheduled && readMoves[2].OccurredAt.Equal(ends), "the cancel's end is ahead, scheduled")
}
