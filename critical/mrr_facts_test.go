//go:build integration

package critical_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// MRR is read from its facts: a cancellation at period end is a movement
// dated at its end, written when it is decided and counted once that instant
// passes, with nothing run then.
func TestMRRFacts(t *testing.T) {
	t.Run("OR-J42-S34/a-cancel-at-period-end-counts-at-its-end-with-no-job-and-a-resume-before-then-removes-it", cancelCountsAtItsEnd)
	t.Run("OR-J42-S35/an-add-on-bought-before-the-end-turns-the-churn-into-contraction", addOnTurnsChurnIntoContraction)
	t.Run("OR-J42-S36/at-risk-mrr-follows-a-price-change-during-a-case", atRiskFollowsAPriceChange)
	t.Run("OR-J42-S57/a-history-a-provider-read-writes-is-the-history-the-live-changes-wrote", restatedHistoryIsTheLiveOne)
	t.Run("OR-J42-S60/cancel-resume-cancel-keeps-both-decisions-each-with-its-own-type-reason-and-actor", cancelResumeCancelKeepsBoth)
	t.Run("OR-J42-S61/nothing-is-written-at-a-period-end-and-no-fact-is-dated-ahead", nothingWrittenAtAnEnd)
	t.Run("OR-J42-S62/a-restate-writes-the-same-history-twice-and-the-log-refuses-any-other-change", restateIsIdempotent)
	t.Run("OR-J42-S63/two-subscriptions-of-one-customer-change-at-once-without-waiting-on-each-other", customerChangesDoNotWait)
	t.Run("OR-J42-S64/a-write-stamped-before-the-latest-fact-lands-after-it", lateStampedWritesLandInOrder)
}

// usdOnly filters a metrics query to dollars.
var usdOnly = map[string][]string{"currency": {"USD"}}

// mrrThrough is a USD measure over the hour before to, read at the clock.
func mrrThrough(t *testing.T, a *authorityWorld, measure string, to time.Time) int64 {
	t.Helper()
	window := &billing.MetricsRange{From: to.Add(-time.Hour).Format(time.RFC3339), To: to.Format(time.RFC3339)}
	return whole(t, only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{measure}, Range: window, Filters: usdOnly}))[measure])
}

// subscriptionMRRRow is the subscription's MRR at at as its log states it:
// what it adds while live and the end its cancel states, still ahead then.
func subscriptionMRRRow(t *testing.T, a *authorityWorld, sub billing.SubscriptionID, at time.Time) (int64, *time.Time) {
	t.Helper()
	rows := mrrDerived(t, a.world, a.alpha.MerchantID().UUID(), at, "SELECT level, ends_at FROM mrr_now WHERE subscription_id = $2", sub.UUID())
	defer rows.Close()
	require.True(t, rows.Next(), "the subscription has MRR facts")
	var level int64
	var ends *time.Time
	require.NoError(t, rows.Scan(&level, &ends))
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
	_, err := invoke[*billing.Subscription](t.Context(), a.alpha, "ResumeSubscription", sub.ID)
	require.NoError(t, err)
	require.Empty(t, scheduledChurn())
	require.EqualValues(t, dailyTenMRR, mrrThrough(t, a, "mrr", end.Add(2*time.Hour)))

	// Canceled again, the end passes with nothing run: MRR and the customer
	// are gone from that instant.
	a.clock.Advance(time.Hour)
	customerCancel(t, a, sub.ID)
	a.clock.advanceTo(end.Add(time.Hour))
	require.Zero(t, mrrThrough(t, a, "mrr", a.clock.Now()), "the end counts with no job")
	require.Zero(t, mrrThrough(t, a, "subscribers", a.clock.Now()))
	require.EqualValues(t, dailyTenMRR, mrrThrough(t, a, "mrr", end), "MRR holds until the end")
	same(t, billing.SubscriptionMRR{Amount: decUSD(0), Currency: "USD"}, mrrOf(t, a.alpha, sub.ID))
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
	level, ends := subscriptionMRRRow(t, a, sub.ID, a.clock.Now())
	require.EqualValues(t, dailyTenMRR, level)
	require.Nil(t, ends, "its end has passed")
	level, ends = subscriptionMRRRow(t, a, sub.ID, end.Add(-time.Second))
	require.EqualValues(t, dailyTenMRR, level)
	require.NotNil(t, ends, "the end its cancel states is ahead until it passes")
	require.True(t, ends.Equal(end))
}

func addOnTurnsChurnIntoContraction(t *testing.T) {
	a, provider, sub := purchasedMembership(t)
	alice := customerOf(a.alice)
	end := *sub.CurrentPeriodEndsAt
	began := a.clock.Now()
	weekly := mrrPlan(t, a.alpha, "s35-add-on", billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(7_000_000), BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
	customerCancel(t, a, sub.ID)

	// An add-on bought before the end: the customer keeps MRR past it.
	a.clock.Advance(time.Hour)
	buyMRRPlan(t, a, provider, weekly, 7_000_000, "s35-add-on")

	// The end passes with nothing run: she stays a customer, at the add-on,
	// and the plan's end is contraction, not churn.
	a.clock.advanceTo(end.Add(time.Hour))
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
	twenty, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: sub.ProductID, Key: "s36-twenty", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000),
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
			old, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: a.alpha.MerchantID().UUID(), Ids: ids})
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "UPDATE billing.subscriptions SET "+set+", row_version = row_version + 1, updated_at = $3 WHERE merchant_id = $1 AND id = $2",
				append([]any{a.alpha.MerchantID().UUID(), sub.ID.UUID(), at}, args...)...); err != nil {
				return err
			}
			written, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: a.alpha.MerchantID().UUID(), Ids: ids})
			if err != nil {
				return err
			}
			return subscriptionlog.Changed(ctx, q, &old[0], &written[0], subscriptionlog.By(ctx, ""))
		}))
	}
	// Open a retrying renewal invoice for the subscription's current period end so
	// derived dunning_state is 'retrying' (risk_reason = 'past_due') rather than
	// 'awaiting_method' when status becomes 'past_due'.
	require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO billing.invoices (
				merchant_id, customer_id, subscription_id, number, origin, subscription_bill_kind,
				collection_owner, status, payment_status, collection_method, currency, subtotal, total,
				period_starts_at, period_ends_at, due_at, dunning_declines, dunning_transient_declines,
				finalized_at, created_at, updated_at
			) SELECT
				s.merchant_id, s.customer_id, s.id, 999901, 'subscription', 'renewal',
				s.collection_policy, 'open', 'requires_payment_method', 'charge_automatically', 'USD', 10000000, 10000000,
				s.current_period_ends_at, s.current_period_ends_at + interval '7 days', s.current_period_ends_at, 1, 0,
				$3, $3, $3
			FROM billing.subscriptions s
			WHERE s.merchant_id = $1 AND s.id = $2`,
			a.alpha.MerchantID().UUID(), sub.ID.UUID(), declined)
		return err
	}))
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
	amounts, err := pgx.CollectRows(mrrDerived(t, a.world, a.alpha.MerchantID().UUID(), a.clock.Now(),
		"SELECT amount::bigint FROM mrr_rk WHERE subscription_id = $2 AND reason = 'any' AND amount > 0 ORDER BY at", sub.ID.UUID()), pgx.RowTo[int64])
	require.NoError(t, err)
	require.Equal(t, []int64{weeklyTenMRR, weeklyTwentyMRR}, amounts, "the case's MRR whatever its reasons, at each amount")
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
	membership := mrrPlan(t, w.alpha, "s57-member", billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(30_000_000), BillingIntervalMonths: ptr(1)}})
	addOn := mrrPlan(t, w.alpha, "s57-addon", billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalMonths: ptr(1)}})
	priceRow := func(id billing.PriceID) (product, price uuid.UUID) {
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT product_id, id FROM "+pgx.Identifier{w.schema, "prices"}.Sanitize()+" WHERE merchant_id = $1 AND public_id = $2",
			mid, id.String()).Scan(&product, &price))
		return product, price
	}
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), w.alpha, "ListPSPs", billing.PSPListParams{})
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
		status, endReason, canceledAt, endedAt := "active", (*string)(nil), (*time.Time)(nil), (*time.Time)(nil)
		if sp.canceled && !known {
			status, endReason, canceledAt, endedAt = "ended", ptr("user"), &decided, &sp.periodEnd
		}
		startedAt := &sp.start
		if !known {
			startedAt = nil
		}
		var id uuid.UUID
		require.NoError(t, tx.QueryRow(t.Context(), "INSERT INTO billing.subscriptions (merchant_id, customer_id, product_id, price_id, status, rail, collection_policy, card_subscription, rail_subscription_id, psp_id,"+
			" started_at, current_period_starts_at, current_period_ends_at, canceled_at, ended_at, end_reason, created_at, updated_at)"+
			" VALUES ($1, $2, $3, $4, $5, 'stripe', 'provider', false, $6, $7, $8, $9, $10, $11, $12, $13, $14, $14) RETURNING id",
			mid, customer, product, price, status, ref, psp, startedAt, sp.start, sp.periodEnd, canceledAt, endedAt, endReason, at).Scan(&id))
		return id
	}
	// tracked runs one write of the subscriptions in a transaction, as their
	// writer records it.
	tracked := func(write func(tx pgx.Tx) []uuid.UUID, before []uuid.UUID) {
		require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			old := map[uuid.UUID]gen.BillingSubscription{}
			rows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: mid, Ids: before})
			if err != nil {
				return err
			}
			for _, r := range rows {
				old[r.ID] = r
			}
			ids := write(tx)
			written, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: mid, Ids: ids})
			if err != nil {
				return err
			}
			for i := range written {
				var before *gen.BillingSubscription
				if o, ok := old[written[i].ID]; ok {
					before = &o
				}
				if err := subscriptionlog.Changed(ctx, q, before, &written[i], subscriptionlog.By(ctx, "")); err != nil {
					return err
				}
			}
			return nil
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
		_, err := tx.Exec(t.Context(), "UPDATE billing.subscriptions SET status = 'ended', end_reason = 'user', canceled_at = $3, ended_at = $4,"+
			" row_version = row_version + 1, updated_at = $3 WHERE merchant_id = $1 AND id = $2", mid, member, decided, ends)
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
	same(t, liveMoves, readMoves, "the read's history is the live one: kinds, causes, levels, logos and instants")
	require.True(t, readMoves[2].Scheduled && readMoves[2].OccurredAt.Equal(ends), "the cancel's end is ahead, scheduled")
}

// cancelResumeCancelKeepsBoth: a customer cancels at period end, staff
// resume it, then staff cancel it with a reason. Each decision is a cancel
// row of its own, never overwritten: its type, reason and who made it.
func cancelResumeCancelKeepsBoth(t *testing.T) {
	a, _, sub := purchasedMembership(t)
	mid := a.alpha.MerchantID().UUID()
	began := a.clock.Now()
	customerCancel(t, a, sub.ID)
	a.clock.Advance(time.Hour)
	_, err := invoke[*billing.Subscription](t.Context(), a.alpha, "ResumeSubscription", sub.ID)
	require.NoError(t, err)
	a.clock.Advance(time.Hour)
	const reason = "S60: account closed by support"
	_, err = a.alpha.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: reason})
	require.NoError(t, err)

	decisions := cancelDecisions(t, a.world, mid, sub.ID.UUID())
	require.Len(t, decisions, 3, "%+v", decisions)
	first, resumed, second := decisions[0], decisions[1], decisions[2]
	require.Equal(t, "decided", first.Action)
	require.Equal(t, "user", first.EndReason)
	require.Empty(t, first.Reason, "a customer's own words are not a staff reason")
	require.Equal(t, "user", first.Origin)
	require.NotEmpty(t, first.Actor)
	require.Equal(t, "reversed", resumed.Action)
	require.Equal(t, "decided", second.Action)
	require.Equal(t, "merchant", second.EndReason)
	require.Equal(t, reason, second.Reason)
	require.NotEqual(t, first.Actor, second.Actor)
	counts := split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cancellations"}, By: []string{"reversed"},
		Range: &billing.MetricsRange{From: began.Add(-time.Hour).Format(time.RFC3339), To: a.clock.Now().Add(time.Second).Format(time.RFC3339)}}), "reversed", "cancellations")
	require.Equal(t, map[string]int64{"true": 1, "false": 1}, counts, "both decisions count, the first reversed")
}

// nothingWrittenAtAnEnd: a cancel at period end writes its decision when it
// is made, dated then; the end passes and the billing pass runs with nothing
// written, and no fact is ever dated after the clock.
func nothingWrittenAtAnEnd(t *testing.T) {
	a, _, sub := purchasedMembership(t)
	mid := a.alpha.MerchantID().UUID()
	end := *sub.CurrentPeriodEndsAt
	ahead := func() int {
		t.Helper()
		var n int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(a.world, "subscription_changes")+" WHERE merchant_id = $1 AND occurred_at > $2",
			mid, a.clock.Now()).Scan(&n))
		return n
	}
	customerCancel(t, a, sub.ID)
	require.Zero(t, ahead(), "the end ahead is the cancel row's to_ended_at, no fact dated then")
	written := mrrLog(t, a.world, mid, sub.ID.UUID())
	decisions := cancelDecisions(t, a.world, mid, sub.ID.UUID())
	require.Len(t, decisions, 1)
	require.Equal(t, "decided", decisions[0].Action)
	require.Equal(t, "user", decisions[0].EndReason)

	fleet := startFleet(t, a.world)
	a.clock.advanceTo(end.Add(time.Hour))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	require.Equal(t, written, mrrLog(t, a.world, mid, sub.ID.UUID()), "nothing is written at the end")
	same(t, decisions, cancelDecisions(t, a.world, mid, sub.ID.UUID()), "no new cancel row is written at the end")
	require.Zero(t, ahead())
	require.Zero(t, mrrThrough(t, a, "mrr", a.clock.Now()), "the end counts from the cancel row")
	require.EqualValues(t, dailyTenMRR, mrrThrough(t, a, "mrr", end))
}

// rawMRR writes engine-run card subscriptions (seats are theirs alone) of
// one plan as their writers do, each change recorded in its transaction.
type rawMRR struct {
	w                   *world
	database            *db.DB
	ctx                 context.Context
	mid                 uuid.UUID
	product, price, psp uuid.UUID
}

func newRawMRR(t *testing.T, key string) rawMRR {
	t.Helper()
	a, _ := newPaymentWorld(t)
	w := a.world
	r := rawMRR{w: w, ctx: merchant.WithID(t.Context(), w.alpha.MerchantID()), mid: w.alpha.MerchantID().UUID()}
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), w.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.NotEmpty(t, psps.Items)
	r.psp = psps.Items[0].ID.UUID()
	r.database, err = producerDB(w.pool, w.schema)
	require.NoError(t, err)
	return r.onPlan(t, key)
}

// onPlan is r writing subscriptions of a new plan of the same terms: a
// customer holds one engine-run subscription of a product.
func (r rawMRR) onPlan(t *testing.T, key string) rawMRR {
	t.Helper()
	id := mrrPlan(t, r.w.alpha, key, billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(30_000_000), BillingIntervalMonths: ptr(1)}})
	require.NoError(t, r.w.pool.QueryRow(t.Context(), "SELECT product_id, id FROM "+booksTable(r.w, "prices")+" WHERE merchant_id = $1 AND public_id = $2",
		r.mid, id.String()).Scan(&r.product, &r.price))
	return r
}

func (r rawMRR) customer(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := r.w.pool.Exec(t.Context(), "INSERT INTO "+booksTable(r.w, "customers")+" (merchant_id, id) VALUES ($1, $2)", r.mid, id)
	require.NoError(t, err)
	return id
}

// insert writes an active subscription of the customer, started at start
// (none when nil), and records it.
func (r rawMRR) insert(t *testing.T, customer uuid.UUID, start *time.Time, at time.Time) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, r.database.MerchantTx(r.ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "INSERT INTO billing.subscriptions (merchant_id, customer_id, product_id, price_id, status, rail, collection_policy, card_subscription, psp_id,"+
			" started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at)"+
			" VALUES ($1, $2, $3, $4, 'active', 'stripe', 'engine', true, $5, $6, $7, $8, $9, $9) RETURNING id",
			r.mid, customer, r.product, r.price, r.psp, start, at, at.AddDate(0, 1, 0), at).Scan(&id); err != nil {
			return err
		}
		q := gen.New(tx)
		written, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: r.mid, Ids: []uuid.UUID{id}})
		if err != nil {
			return err
		}
		return subscriptionlog.Changed(ctx, q, nil, &written[0], subscriptionlog.By(ctx, ""))
	}))
	return id
}

// change sets set (its arguments from $4) on the subscription, stamped at at,
// in tx and records it.
func (r rawMRR) change(ctx context.Context, tx pgx.Tx, id uuid.UUID, at time.Time, set string, args ...any) error {
	q, ids := gen.New(tx), []uuid.UUID{id}
	old, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: r.mid, Ids: ids})
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE billing.subscriptions SET "+set+", row_version = row_version + 1, updated_at = $3 WHERE merchant_id = $1 AND id = $2",
		append([]any{r.mid, id, at}, args...)...); err != nil {
		return err
	}
	written, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: r.mid, Ids: ids})
	if err != nil {
		return err
	}
	return subscriptionlog.Changed(ctx, q, &old[0], &written[0], subscriptionlog.By(ctx, ""))
}

// restateIsIdempotent: a read states a subscription's start and its MRR
// projection is derived; a second rebuild writes the exact same projection
// (including deterministic UUIDv5 IDs), while subscription_changes remains
// strictly append-only.
func restateIsIdempotent(t *testing.T) {
	r := newRawMRR(t, "s62-member")
	w := r.w
	now := w.clock.Now().Truncate(time.Second)
	start := now.Add(-20 * 24 * time.Hour)
	customer := r.customer(t)
	id := r.insert(t, customer, nil, now.Add(-time.Hour))
	other := r.insert(t, r.customer(t), nil, now.Add(-time.Hour))
	for _, sub := range []uuid.UUID{id, other} {
		require.NoError(t, r.database.MerchantTx(r.ctx, func(ctx context.Context, tx pgx.Tx) error {
			reason, err := reconcile.FillSubscriptionUnknowns(ctx, r.database.NewWithPgxTx(tx), sub, nil, &start, now, nil)
			require.Empty(t, reason)
			return err
		}))
	}
	w.clock.Advance(time.Hour)
	require.NoError(t, r.database.MerchantTx(r.ctx, func(ctx context.Context, tx pgx.Tx) error {
		return r.change(ctx, tx, id, w.clock.Now(), "quantity = 2")
	}))
	history := func() []string {
		t.Helper()
		rows, err := w.pool.Query(t.Context(), `SELECT l.id || ' ' || l.occurred_at || ' ' || l.currency || ' ' || l.mrr_before || '->' || l.mrr_after || ' ' || l.cause || ' ' || l.seq
			FROM `+booksTable(w, "mrr_movement_lines")+` l
			WHERE l.merchant_id = $1 AND l.subscription_id = $2 ORDER BY l.occurred_at, l.seq, l.id`, r.mid, id)
		require.NoError(t, err)
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		return out
	}
	written, moves := history(), mrrMoves(t, w, w.alpha, billing.CustomerID(customer))
	require.Equal(t, []string{mrrKind("USD", "new", 30_000_000), mrrKind("USD", "expansion", 30_000_000)}, mrrKinds(moves))
	require.NoError(t, r.database.MerchantTx(r.ctx, func(ctx context.Context, tx pgx.Tx) error {
		return mrrhistory.RebuildSubscriptionsMRR(ctx, gen.New(tx), r.mid, []uuid.UUID{id}, w.clock.Now())
	}))
	require.Equal(t, written, history(), "a second rebuild writes the exact same projection")
	same(t, moves, mrrMoves(t, w, w.alpha, billing.CustomerID(customer)))

	// Primary truth (subscription_changes) refuses any mutation or truncation.
	changes := booksTable(w, "subscription_changes")
	refused := func(why string, sql string) {
		t.Helper()
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
		var args []any
		if strings.Contains(sql, "$1") {
			args = []any{r.mid, id}
		}
		_, err = tx.Exec(t.Context(), sql, args...)
		var pgErr *pgconn.PgError
		require.True(t, errors.As(err, &pgErr), "%s: %v", why, err)
		require.Equal(t, "23514", pgErr.Code, why)
	}
	refused("an update of subscription_changes", "UPDATE "+changes+" SET origin = origin WHERE merchant_id = $1 AND subscription_id = $2")
	refused("a delete of subscription_changes", "DELETE FROM "+changes+" WHERE merchant_id = $1 AND subscription_id = $2")
	refused("a truncate of subscription_changes", "TRUNCATE "+changes)
}

// customerChangesDoNotWait: two different customers change at once without
// waiting on each other, and two concurrent changes to one customer's
// subscriptions serialize cleanly without deadlock or lost movements.
func customerChangesDoNotWait(t *testing.T) {
	r := newRawMRR(t, "s63-member")
	w := r.w
	now := w.clock.Now().Truncate(time.Second)
	started := now.Add(-10 * 24 * time.Hour)
	customer := r.customer(t)
	otherCustomer := r.customer(t)
	first := r.insert(t, customer, &started, started)
	second := r.onPlan(t, "s63-other").insert(t, customer, &started, started)
	otherSub := r.insert(t, otherCustomer, &started, started)
	w.clock.Advance(time.Hour)
	at := w.clock.Now()

	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- r.database.MerchantTx(r.ctx, func(ctx context.Context, tx pgx.Tx) error {
			if err := r.change(ctx, tx, first, at, "quantity = 2"); err != nil {
				close(held)
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	// Another customer's change commits immediately without waiting on customer's lock.
	err := r.database.MerchantTx(r.ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '2s'"); err != nil {
			return err
		}
		return r.change(ctx, tx, otherSub, at, "quantity = 2")
	})
	require.NoError(t, err, "another customer's change waits on nothing the first holds")

	// A concurrent change to the same customer's second subscription serializes
	// cleanly once the first transaction commits, with no deadlock or lost movement.
	sameDone := make(chan error, 1)
	go func() {
		sameDone <- r.database.MerchantTx(r.ctx, func(ctx context.Context, tx pgx.Tx) error {
			return r.change(ctx, tx, second, at, "quantity = 2")
		})
	}()
	close(release)
	require.NoError(t, <-done)
	require.NoError(t, <-sameDone)
	require.Equal(t, []string{mrrKind("USD", "new", 30_000_000), mrrKind("USD", "expansion", 30_000_000), mrrKind("USD", "expansion", 30_000_000),
		mrrKind("USD", "expansion", 30_000_000)}, mrrKinds(mrrMoves(t, w, w.alpha, billing.CustomerID(customer))), "every change counts, a movement each transaction")
}

// lateStampedWritesLandInOrder: a writer stamped by an earlier clock (SQL
// now() at its transaction's start, another instance's) commits after a
// later write under the subscription's lock. Its facts land after the latest:
// the level chain counts every seat change in order, and an amended end
// after its decision moves the end.
func lateStampedWritesLandInOrder(t *testing.T) {
	r := newRawMRR(t, "s64-member")
	w := r.w
	base := w.clock.Now().Truncate(time.Second)
	started := base.Add(-10 * 24 * time.Hour)
	customer := r.customer(t)
	id := r.insert(t, customer, &started, started)
	write := func(at time.Time, set string, args ...any) {
		t.Helper()
		require.NoError(t, r.database.MerchantTx(r.ctx, func(ctx context.Context, tx pgx.Tx) error { return r.change(ctx, tx, id, at, set, args...) }))
	}
	write(base.Add(3*time.Hour), "quantity = 2")
	write(base.Add(1*time.Hour), "quantity = 3")
	write(base.Add(4*time.Hour), "quantity = 1")
	decided, ends, amended := base.Add(6*time.Hour), base.Add(20*24*time.Hour), base.Add(15*24*time.Hour)
	write(decided, "status = 'ended', end_reason = 'user', canceled_at = $4, ended_at = $5", decided, ends)
	write(base.Add(5*time.Hour), "ended_at = $4", amended)
	w.clock.Advance(7 * time.Hour)

	var at []time.Time
	rows, err := w.pool.Query(t.Context(), "SELECT occurred_at FROM "+booksTable(w, "subscription_changes")+" WHERE merchant_id = $1 AND subscription_id = $2 ORDER BY id", r.mid, id)
	require.NoError(t, err)
	at, err = pgx.CollectRows(rows, pgx.RowTo[time.Time])
	require.NoError(t, err)
	for i := 1; i < len(at); i++ {
		require.False(t, at[i].Before(at[i-1]), "fact %d is dated before the one appended before it: %v", i, at)
	}
	decisions := cancelDecisions(t, w, r.mid, id)
	require.Len(t, decisions, 2)
	require.Equal(t, "amended", decisions[1].Action)
	require.True(t, decisions[1].EndsAt.Equal(amended))

	now := mrrDerived(t, w, r.mid, w.clock.Now(), "SELECT level, mrr, ends_at FROM mrr_now WHERE subscription_id = $2", id)
	defer now.Close()
	require.True(t, now.Next())
	var level, mrr int64
	var endsAt *time.Time
	require.NoError(t, now.Scan(&level, &mrr, &endsAt))
	now.Close()
	require.EqualValues(t, 30_000_000, level, "one seat at the last write")
	require.EqualValues(t, 30_000_000, mrr, "it adds until its amended end")
	require.NotNil(t, endsAt)
	require.True(t, endsAt.Equal(amended), "the amended end is the end: %s", endsAt)
	sum, err := pgx.CollectExactlyOneRow(mrrDerived(t, w, r.mid, w.clock.Now(), "SELECT COALESCE(sum(delta), 0)::bigint FROM mrr_ln WHERE subscription_id = $2 AND occurred_at <= $3",
		id, w.clock.Now()), pgx.RowTo[int64])
	require.NoError(t, err)
	require.EqualValues(t, 30_000_000, sum, "the level chain sums to the level: no change is counted twice or lost")
	churn, err := pgx.CollectRows(mrrDerived(t, w, r.mid, settledBy(t, w), "SELECT occurred_at FROM mrr_mv WHERE customer_id = $2 AND kind = 'churn'", customer),
		pgx.RowTo[time.Time])
	require.NoError(t, err)
	require.Len(t, churn, 1)
	require.True(t, churn[0].Equal(amended), "the churn falls at the amended end: %s", churn[0])
}
