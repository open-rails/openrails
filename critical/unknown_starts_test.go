//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/reconcile/converge"
)

// startlessBook is a live member's NMI schedule as a legacy book has it when
// it kept no start: its card, its paid-through and, when renewed is set, the
// renewal that paid through it.
func (c *claimWorld) startlessBook(t *testing.T, m claimed, source string, paid time.Time, renewed *time.Time) map[string]any {
	t.Helper()
	vault := c.p.core.Vault(m.vault)
	book := map[string]any{
		"as_of": c.now, "default_psp": map[string]any{"key": "nmi"},
		"customers": []any{map[string]any{"customer": m.customer}},
		"payment_methods": []any{map[string]any{"customer": m.customer, "rail": "nmi", "rail_customer_ref": m.vault, "rail_method_ref": vault.BillingID,
			"created_at": m.start}},
		"subscriptions": []any{map[string]any{"source_id": source, "customer": m.customer, "price": c.price, "rail": "nmi",
			"rail_subscription_id": m.schedule, "paid_through": paid,
			"payment_method":    map[string]any{"rail": "nmi", "rail_customer_ref": m.vault, "rail_method_ref": vault.BillingID},
			"accepted_schedule": map[string]any{"source_reference": "legacy-" + m.schedule, "amount": "10000000", "currency": "USD", "interval_hours": 168, "first_due_at": paid}}},
	}
	if renewed != nil {
		sale := c.p.core.AddScheduleSale(m.schedule, *renewed)
		book["transactions"] = []any{map[string]any{"rail_subscription_id": m.schedule, "transaction_id": sale.TransactionID, "type": "sale", "success": true,
			"amount": "10000000", "currency": "USD", "occurred_at": *renewed, "next_billing_at": paid}}
	}
	return book
}

// importJSONBook posts a book through the import format.
func (c *claimWorld) importJSONBook(t *testing.T, book map[string]any) *billing.BillingImportResult {
	t.Helper()
	require.NoError(t, c.p.persist(t.Context()))
	res, err := c.a.alpha.ImportBilling(t.Context(), declaredBook(t, book))
	require.NoError(t, err)
	return res
}

// near matches a timestamp column to at within a second.
const near = " BETWEEN $3::timestamptz - interval '1 second' AND $3::timestamptz + interval '1 second'"

// movementKinds is the customer's MRR movements as kind@instant.
func (c *claimWorld) movementKinds(t *testing.T, customer billing.CustomerID) map[string]time.Time {
	t.Helper()
	rows, err := c.a.pool.Query(t.Context(), "SELECT kind, occurred_at FROM "+pgx.Identifier{c.a.schema, "mrr_movements"}.Sanitize()+
		" WHERE merchant_id = $1 AND customer_id = $2 ORDER BY occurred_at", c.a.alpha.MerchantID().UUID(), customer.UUID())
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var kind string
		var at time.Time
		require.NoError(t, rows.Scan(&kind, &at))
		_, dup := out[kind]
		require.False(t, dup, "one %s movement", kind)
		out[kind] = at
	}
	require.NoError(t, rows.Err())
	return out
}

// findingEvidence is the evidence of the subscription's finding of kind.
func (c *claimWorld) findingEvidence(t *testing.T, kind string, sub uuid.UUID) map[string]any {
	t.Helper()
	var raw []byte
	require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT evidence FROM "+pgx.Identifier{c.a.schema, "reconciliation_findings"}.Sanitize()+
		" WHERE merchant_id = $1 AND finding_type = $2 AND subject_key = $3", c.a.alpha.MerchantID().UUID(), kind, "subscription:"+sub.String()).Scan(&raw))
	var evidence map[string]any
	require.NoError(t, json.Unmarshal(raw, &evidence))
	return evidence
}

func TestUnknownStarts(t *testing.T) {
	t.Run("OR-J58-S01/a-book-without-starts-stores-them-unknown-and-access-runs-to-the-paid-through", func(t *testing.T) {
		c := newClaimWorld(t)
		price, err := c.a.alpha.GetPrice(t.Context(), c.price)
		require.NoError(t, err)
		paid := c.now.Add(2 * claimDay)
		renewed := paid.Add(-7 * claimDay)
		// Alice is a member whose book kept her renewal and paid-through, not
		// when she began; another member's book keeps neither price nor start;
		// a comp's source kept no start either.
		m := c.schedule(t, c.now.Add(-40*claimDay), paid)
		m.customer = customerOf(c.a.alice)
		u := c.schedule(t, c.now.Add(-40*claimDay), paid)
		comped := billing.CustomerID(uuid.New())
		book := c.startlessBook(t, m, "unstarted", paid, &renewed)
		book["customers"] = append(book["customers"].([]any), map[string]any{"customer": u.customer}, map[string]any{"customer": comped})
		book["subscriptions"] = append(book["subscriptions"].([]any), map[string]any{"source_id": "unpriced", "customer": u.customer, "product": price.ProductID,
			"rail": "nmi", "rail_subscription_id": u.schedule, "paid_through": paid})
		book["admin_grants"] = []any{map[string]any{"customer": comped, "product": price.ProductID, "source_id": "legacy-comp"}}
		res := c.importJSONBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		sub := onlySubscription(t, c.a.alpha, m.customer)
		id := uuid.UUID(sub.ID)
		require.Nil(t, wire(t, sub, "started_at"), "no start is invented")
		require.Nil(t, wire(t, sub, "current_period_starts_at"), "no period start is derived")
		require.True(t, sub.CurrentPeriodEndsAt.Equal(paid), "its paid-through is kept: %s", sub.CurrentPeriodEndsAt)
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND started_at IS NULL AND first_seen_at"+near, id, renewed),
			"its start is unknown; the earliest evidence is its renewal")
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND current_period_starts_at IS NULL AND current_period_ends_at = $3", id, paid),
			"the paid-through less a cycle is no period start")
		unpriced := uuid.UUID(onlySubscription(t, c.a.alpha, u.customer).ID)
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND started_at IS NULL AND first_seen_at = $3 AND current_period_starts_at IS NULL", unpriced, c.now),
			"with no evidence, it is known from the book's as_of")

		// Access runs from the evidence to the paid-through, not after it.
		require.True(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "unverified keeps access")
		require.Equal(t, 1, c.count(t, "grants", "source_type = 'subscription' AND source_id = $2 AND event = 'grant' AND starts_at IS NULL AND first_seen_at = $3", id.String(), c.now),
			"the period's grant has no start, only its bound")
		require.Equal(t, 1, c.count(t, "product_access", "source_type = 'subscription' AND source_id = $2 AND starts_at = $3 AND ends_at = $4 AND deleted_at IS NULL", id.String(), c.now, paid),
			"its window is held from the import's as_of to the paid-through")
		require.Zero(t, c.count(t, "product_access", "source_type = 'subscription' AND source_id = $2 AND deleted_at IS NULL AND (ends_at IS NULL OR ends_at > $3)", id.String(), paid),
			"no paid access past the paid-through")
		require.Equal(t, 1, c.count(t, "product_access", "source_type = 'grace' AND source_id = $2 AND starts_at = $3 AND deleted_at IS NULL AND revoked_at IS NULL", unpriced.String(), paid),
			"an unpriced member keeps its renewal grace from the paid-through")

		// Her own access list shows no start for a window of unknown start.
		status, raw := c.a.request(t, http.MethodGet, "/v1/me/subscriptions", c.a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var mine struct {
			Data []map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal(raw, &mine))
		require.Len(t, mine.Data, 1)
		access, ok := mine.Data[0]["access"].(map[string]any)
		require.True(t, ok, "her subscription grants access: %s", raw)
		require.Contains(t, access, "starts_at")
		require.Nil(t, access["starts_at"], "the customer is shown no invented start")

		// The comp: no start, its bound the import's as_of, held from there.
		require.Equal(t, 1, c.count(t, "grants", "source_id = 'legacy-comp' AND event = 'grant' AND starts_at IS NULL AND first_seen_at = $2", c.now))
		require.Equal(t, 1, c.count(t, "product_access", "customer_id = $2 AND source_type = 'grant' AND starts_at = $3 AND deleted_at IS NULL", comped.UUID(), c.now))
		require.True(t, entitled(t, c.a.alpha, comped, "nmi:member"))
	})

	t.Run("OR-J58-S02/an-unknown-start-enters-mrr-as-opening-never-as-new", func(t *testing.T) {
		c := newClaimWorld(t)
		paid := c.now.Add(2 * claimDay)
		renewed := paid.Add(-7 * claimDay)
		m := c.schedule(t, c.now.Add(-40*claimDay), paid)
		n := c.schedule(t, c.now.Add(-40*claimDay), c.now.Add(3*claimDay))
		book := c.startlessBook(t, m, "renewed", paid, &renewed)
		other := c.startlessBook(t, n, "seen-at-import", c.now.Add(3*claimDay), nil)
		book["customers"] = append(book["customers"].([]any), other["customers"].([]any)...)
		book["payment_methods"] = append(book["payment_methods"].([]any), other["payment_methods"].([]any)...)
		book["subscriptions"] = append(book["subscriptions"].([]any), other["subscriptions"].([]any)...)
		res := c.importJSONBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		// Each opens at its earliest evidence: a renewal, else the as_of.
		require.Equal(t, []string{"opening"}, kindsOf(c.movementKinds(t, m.customer)), "an unknown start is never new")
		require.WithinDuration(t, renewed, c.movementKinds(t, m.customer)["opening"], time.Second)
		require.WithinDuration(t, c.now, c.movementKinds(t, n.customer)["opening"], time.Second)
		require.Equal(t, 2, c.count(t, "mrr_movement_lines", "cause = 'opening' AND imported"))
		require.Zero(t, c.count(t, "mrr_movement_lines", "cause = 'subscribed'"))

		mLevel, _ := subscriptionMRRRow(t, c.a, onlySubscription(t, c.a.alpha, m.customer).ID)
		nLevel, _ := subscriptionMRRRow(t, c.a, onlySubscription(t, c.a.alpha, n.customer).ID)
		require.Positive(t, mLevel)
		require.Zero(t, mrrThrough(t, c.a, "mrr", renewed.Add(-time.Hour)), "nothing is known before the evidence")
		require.EqualValues(t, mLevel, mrrThrough(t, c.a, "mrr", renewed.Add(time.Hour)), "MRR counts it from its evidence")
		require.EqualValues(t, mLevel+nLevel, mrrThrough(t, c.a, "mrr", c.now.Add(time.Hour)))

		// The month and the import's day hold no new MRR and no gained subscriber.
		window := &billing.MetricsRange{From: renewed.Add(-claimDay).Format(time.RFC3339), To: c.now.Add(time.Hour).Format(time.RFC3339)}
		moved := split(t, metricTable(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr_movements"}, By: []string{"movement"}, Range: window, Filters: usdOnly}),
			"movement", "mrr_movements")
		require.Equal(t, map[string]int64{"opening": mLevel + nLevel}, moved, "opening is its own movement, never new")
		gained := split(t, metricTable(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"subscriber_movements"}, By: []string{"movement"}, Range: window, Filters: usdOnly}),
			"movement", "subscriber_movements")
		require.Equal(t, map[string]int64{"opening": 2}, gained, "no subscriber gain")
		day := &billing.MetricsRange{From: c.now.Add(-time.Hour).Format(time.RFC3339), To: c.now.Add(time.Hour).Format(time.RFC3339)}
		onImportDay := split(t, metricTable(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr_movements"}, By: []string{"movement"}, Range: day, Filters: usdOnly}),
			"movement", "mrr_movements")
		require.Zero(t, onImportDay["new"], "nothing new on the import's day")

		// Their cohort is unknown: the retention table leaves them out.
		months := &billing.MetricsRange{From: renewed.AddDate(0, -1, 0).Format(time.DateOnly), To: c.now.Format(time.DateOnly)}
		for _, row := range metricTable(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"cohort_retention"}, By: []string{"cohort", "months_since_start", "basis"}, Range: months}) {
			require.Nil(t, row["cohort_retention"], "no cohort holds a customer of unknown start: %v", row)
		}
	})

	t.Run("OR-J58-S03/nmis-start-date-restates-the-opening-as-new-at-the-real-start", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-40 * claimDay)
		paid := c.now.Add(2 * claimDay)
		renewed := paid.Add(-7 * claimDay)
		m := c.schedule(t, start, paid)
		res := c.importJSONBook(t, c.startlessBook(t, m, "unstarted", paid, &renewed))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		id := uuid.UUID(onlySubscription(t, c.a.alpha, m.customer).ID)
		require.Equal(t, []string{"opening"}, kindsOf(c.movementKinds(t, m.customer)))

		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.import_recovery")
		began := start.UTC().Truncate(24 * time.Hour)
		require.Eventually(t, func() bool {
			return c.count(t, "subscriptions", "id = $2 AND started_at = $3 AND first_seen_at IS NULL", id, began) == 1
		}, 20*time.Second, 20*time.Millisecond, "NMI states the start; the bound goes with the unknown")
		kinds := c.movementKinds(t, m.customer)
		require.Equal(t, []string{"new"}, kindsOf(kinds), "the opening is restated, once")
		require.True(t, kinds["new"].Equal(began), "new at its real start: %s", kinds["new"])
		require.Equal(t, 1, c.count(t, "reconciliation_findings", "finding_type = 'life.import.start_unknown' AND subject_key = $2 AND resolved_at IS NOT NULL", "subscription:"+id.String()))
		window := &billing.MetricsRange{From: began.Add(-time.Hour).Format(time.RFC3339), To: c.now.Add(time.Hour).Format(time.RFC3339)}
		moved := split(t, metricTable(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"subscriber_movements"}, By: []string{"movement"}, Range: window, Filters: usdOnly}),
			"movement", "subscriber_movements")
		require.Equal(t, map[string]int64{"new": 1}, moved, "a gain at the real start, nothing opened")
	})

	t.Run("OR-J58-S04/a-provider-start-after-a-charge-the-record-holds-is-not-its-start", func(t *testing.T) {
		c := newClaimWorld(t)
		// NMI's schedule was created ten days ago; legacy charged the member
		// on it thirty days ago (a schedule moved over from another system).
		created := c.now.Add(-10 * claimDay)
		paid := c.now.Add(4 * claimDay)
		charged := c.now.Add(-30 * claimDay)
		m := c.schedule(t, created, paid)
		res := c.importJSONBook(t, c.startlessBook(t, m, "moved", paid, &charged))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		id := uuid.UUID(onlySubscription(t, c.a.alpha, m.customer).ID)
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND started_at IS NULL AND first_seen_at"+near, id, charged))

		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.import_recovery")
		require.Eventually(t, func() bool {
			_, read := c.findingEvidence(t, "life.import.start_unknown", id)["provider_start"]
			return read
		}, 20*time.Second, 20*time.Millisecond, "the recovery read NMI's start")
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND started_at IS NULL AND first_seen_at"+near, id, charged), "a start after its own charge is the schedule's, not its")
		require.Equal(t, 1, c.count(t, "reconciliation_findings", "finding_type = 'life.import.start_unknown' AND subject_key = $2 AND resolved_at IS NULL", "subscription:"+id.String()))
		evidence := c.findingEvidence(t, "life.import.start_unknown", id)
		require.Contains(t, evidence, "first_seen")
		require.Contains(t, evidence, "provider_start")
		require.Equal(t, []string{"opening"}, kindsOf(c.movementKinds(t, m.customer)), "nothing is restated")
	})

	t.Run("OR-J58-S05/an-undated-end-is-stored-unknown-and-nmis-later-charge-raises-its-bound-not-its-end", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-120 * claimDay)
		m := c.schedule(t, start, start.Add(7*claimDay))
		first := c.p.core.AddScheduleSale(m.schedule, start)
		last := c.p.core.AddScheduleSale(m.schedule, start.Add(7*claimDay))
		// NMI charged it once more than legacy logged.
		later := c.p.core.AddScheduleSale(m.schedule, start.Add(14*claimDay))
		c.p.core.DeleteSchedule(m.schedule)
		// Legacy logged the member's two charges, not when the subscription
		// began or ended.
		res := c.importBook(t, billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}, Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "undated-" + m.schedule, Customer: m.customer, Price: c.price, Rail: "nmi", RailSubscriptionID: m.schedule,
				End: &billing.DeclaredEnd{Reason: billing.EndUnknown}}},
			Transactions: []billing.DeclaredTransaction{
				{RailSubscriptionID: m.schedule, TransactionID: first.TransactionID, Type: "sale", Success: true, Amount: 10_000_000, Currency: "USD", OccurredAt: start},
				{RailSubscriptionID: m.schedule, TransactionID: last.TransactionID, Type: "sale", Success: true, Amount: 10_000_000, Currency: "USD", OccurredAt: last.At},
			}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, m.customer)
		id := uuid.UUID(sub.ID)
		require.Equal(t, billing.SubscriptionCanceled, sub.Status)
		require.Nil(t, wire(t, sub, "ended_at"), "no end is invented")
		require.Nil(t, wire(t, sub, "started_at"))
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND ended_at IS NULL AND last_seen_at"+near, id, last.At), "its latest evidence is its last charge")
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND started_at IS NULL AND first_seen_at"+near, id, start))
		require.False(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "an undated end grants nothing")
		require.Zero(t, c.count(t, "mrr_movements", "customer_id = $2", m.customer.UUID()), "no MRR and no churn while undated")
		require.Contains(t, c.findingEvidence(t, "life.import.end_unknown", id), "last_seen")

		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.import_recovery")
		require.Eventually(t, func() bool {
			return c.count(t, "subscriptions", "id = $2 AND started_at IS NOT NULL", id) == 1
		}, 20*time.Second, 20*time.Millisecond, "NMI's record is read")
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND ended_at IS NULL AND last_seen_at"+near, id, later.At),
			"NMI records its last charge, not when the schedule ended: the bound rises, the end stays unknown")
		require.Nil(t, wire(t, onlySubscription(t, c.a.alpha, m.customer), "ended_at"))
		require.Zero(t, c.count(t, "mrr_movements", "customer_id = $2", m.customer.UUID()), "still no MRR and no churn")
		require.Equal(t, 1, c.count(t, "reconciliation_findings", "finding_type = 'life.import.end_unknown' AND resolved_at IS NULL"), "its end waits for a later book")
		require.False(t, entitled(t, c.a.alpha, m.customer, "nmi:member"))
	})
	t.Run("OR-J58-S06/a-comparison-across-an-import-day-counts-only-real-movements", func(t *testing.T) {
		c := newClaimWorld(t)
		// Two members whose starts the book did not record open on the
		// import's day; a third began three days ago, in its first week.
		began := c.now.Add(-3 * claimDay)
		m := c.schedule(t, c.now.Add(-40*claimDay), c.now.Add(2*claimDay))
		n := c.schedule(t, c.now.Add(-40*claimDay), c.now.Add(4*claimDay))
		o := c.schedule(t, began, began.Add(7*claimDay))
		book := c.startlessBook(t, m, "opens-1", c.now.Add(2*claimDay), nil)
		for _, other := range []map[string]any{c.startlessBook(t, n, "opens-2", c.now.Add(4*claimDay), nil), c.startlessBook(t, o, "began", began.Add(7*claimDay), nil)} {
			book["customers"] = append(book["customers"].([]any), other["customers"].([]any)...)
			book["payment_methods"] = append(book["payment_methods"].([]any), other["payment_methods"].([]any)...)
			book["subscriptions"] = append(book["subscriptions"].([]any), other["subscriptions"].([]any)...)
		}
		subs := book["subscriptions"].([]any)
		subs[len(subs)-1].(map[string]any)["started_at"] = began
		res := c.importJSONBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		level, _ := subscriptionMRRRow(t, c.a, onlySubscription(t, c.a.alpha, o.customer).ID)
		require.Positive(t, level)
		week := &billing.MetricsRange{From: c.now.Add(-7 * claimDay).Format(time.RFC3339), To: c.now.Add(time.Hour).Format(time.RFC3339)}
		then, now := mrrThrough(t, c.a, "mrr", c.now.Add(-7*claimDay)), mrrThrough(t, c.a, "mrr", c.now.Add(time.Hour))
		require.Zero(t, then)
		require.EqualValues(t, 3*level, now, "the level holds all three")

		rows := metricTable(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"net_new_mrr"}, Range: week, Filters: usdOnly})
		require.Len(t, rows, 1)
		require.EqualValues(t, level, whole(t, rows[0]["net_new_mrr"]), "only the member who began is growth: the openings are no change")
		rows = metricTable(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"net_new_members"}, Range: week})
		require.Len(t, rows, 1)
		require.EqualValues(t, 1, whole(t, rows[0]["net_new_members"]), "one join: access that opened at the import's evidence is none")
	})
	t.Run("OR-J58-S07/a-start-filled-after-a-scheduled-end-passed-restates-once", func(t *testing.T) {
		c := newClaimWorld(t)
		// The member canceled at the period's end, which the book's horizon
		// had not reached: its start unknown, its churn a scheduled movement.
		asOf, ended, canceled, began := c.now.Add(-3*claimDay), c.now.Add(-claimDay), c.now.Add(-10*claimDay), c.now.Add(-60*claimDay)
		m := c.schedule(t, began, ended)
		book := c.startlessBook(t, m, "runway", ended, nil)
		book["as_of"] = asOf
		sub := book["subscriptions"].([]any)[0].(map[string]any)
		delete(sub, "accepted_schedule")
		sub["end"] = map[string]any{"at": ended, "reason": "user_canceled", "canceled_at": canceled}
		res := c.importJSONBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		id := uuid.UUID(onlySubscription(t, c.a.alpha, m.customer).ID)

		// A fresh import lands it unknown at once: its MRR opens at the
		// evidence, its grant has no start, and its churn waits for the end.
		require.Equal(t, []string{"churn", "opening"}, kindsOf(c.movementKinds(t, m.customer)))
		require.WithinDuration(t, canceled, c.movementKinds(t, m.customer)["opening"], time.Second, "it opens at its cancel, the earliest evidence")
		require.Equal(t, 1, c.count(t, "mrr_movements", "customer_id = $2 AND kind = 'churn' AND scheduled AND occurred_at"+near, m.customer.UUID(), ended))
		require.Equal(t, 1, c.count(t, "grants", "source_type = 'subscription' AND source_id = $2 AND event = 'grant' AND starts_at IS NULL AND first_seen_at = $3", id.String(), asOf),
			"its period's grant has no start, held from the book's horizon")

		// The end has passed; a later book states the start.
		sub["started_at"] = began
		book["as_of"] = c.now
		res = c.importJSONBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND started_at = $3 AND first_seen_at IS NULL", id, began))

		// Its history is written again from the real start: new there, its
		// churn once, at the end that passed; no level goes below none.
		kinds := c.movementKinds(t, m.customer)
		require.Equal(t, []string{"churn", "new"}, kindsOf(kinds), "the opening is gone, the end counted once")
		require.WithinDuration(t, began, kinds["new"], time.Second)
		require.WithinDuration(t, ended, kinds["churn"], time.Second)
		require.Zero(t, c.count(t, "mrr_movements", "mrr_before < 0 OR mrr_after < 0"))
		require.Zero(t, mrrThrough(t, c.a, "mrr", c.now.Add(time.Hour)), "it ended")
	})
	t.Run("OR-J58-S08/an-ended-multi-period-import-grants-no-window-it-cannot-show", func(t *testing.T) {
		c := newClaimWorld(t)
		// Ten weeks of a membership that ended ten days ago: the book kept its
		// start and end, not when its last period began, and no charge.
		began, ended, canceled := c.now.Add(-80*claimDay), c.now.Add(-10*claimDay), c.now.Add(-12*claimDay)
		m := c.schedule(t, began, ended)
		res := c.importBook(t, billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}, Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "ended-" + m.schedule, Customer: m.customer, Price: c.price, Rail: "nmi", RailSubscriptionID: m.schedule,
				StartedAt: began, PaidThrough: &ended, End: &billing.DeclaredEnd{At: ended, Reason: billing.EndUserCanceled, CanceledAt: &canceled}}}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		id := uuid.UUID(onlySubscription(t, c.a.alpha, m.customer).ID)
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND current_period_starts_at IS NULL AND current_period_ends_at = $3", id, ended),
			"its last period's start is unknown")
		require.Zero(t, c.count(t, "grants", "source_type = 'subscription' AND source_id = $2", id.String()),
			"a period that ended before the book with no charge of it shows no access: none is invented")
		require.False(t, entitled(t, c.a.alpha, m.customer, "nmi:member"))
		require.Equal(t, []string{"churn", "new"}, kindsOf(c.movementKinds(t, m.customer)), "its MRR history stands from its start to its end")

		// A live member whose grant is gone is a real repair; the ended
		// period is none, however often the merchant converges.
		live := c.schedule(t, c.now.Add(-40*claimDay), c.now.Add(5*claimDay))
		res = c.importJSONBook(t, c.startlessBook(t, live, "live-"+live.schedule, c.now.Add(5*claimDay), nil))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		liveID := uuid.UUID(onlySubscription(t, c.a.alpha, live.customer).ID)
		mid := c.a.alpha.MerchantID().UUID()
		table := func(name string) string { return pgx.Identifier{c.a.schema, name}.Sanitize() }
		exec := func(sql string, args ...any) {
			t.Helper()
			_, err := c.a.pool.Exec(t.Context(), sql, args...)
			require.NoError(t, err)
		}
		exec("DELETE FROM "+table("product_access")+" WHERE merchant_id = $1 AND source_type = 'subscription' AND source_id = $2", mid, liveID.String())
		exec("ALTER TABLE " + table("grants") + " DISABLE TRIGGER immutable_grants")
		exec("DELETE FROM "+table("grants")+" WHERE merchant_id = $1 AND source_type = 'subscription' AND source_id = $2", mid, liveID.String())
		exec("ALTER TABLE " + table("grants") + " ENABLE TRIGGER immutable_grants")
		require.Zero(t, c.count(t, "grants", "source_type = 'subscription' AND source_id = $2", liveID.String()))

		database, err := producerDB(c.a.pool, c.a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), c.a.alpha.MerchantID())
		for range 2 {
			_, err := converge.NewConvergeEngine(database, c.a.clock).Converge(ctx, converge.Scope{Merchant: c.a.alpha.MerchantID()})
			require.NoError(t, err)
		}
		require.Zero(t, c.count(t, "reconciliation_findings", "finding_type = 'derive.subscription.missing' AND subject_key = $2", "subscription:"+id.String()),
			"the ended period is no finding and no repair")
		require.Zero(t, c.count(t, "grants", "source_type = 'subscription' AND source_id = $2", id.String()))
		require.Equal(t, 1, c.count(t, "grants", "source_type = 'subscription' AND source_id = $2 AND event = 'grant'", liveID.String()),
			"the live member's grant is derived again")
		require.True(t, entitled(t, c.a.alpha, live.customer, "nmi:member"))
	})
	t.Run("OR-J58-S09/access-that-begins-on-a-renewal-grace-is-an-opening-not-a-join", func(t *testing.T) {
		c := newClaimWorld(t)
		price, err := c.a.alpha.GetPrice(t.Context(), c.price)
		require.NoError(t, err)
		// Ann's book kept her start and a paid-through three days gone with
		// no charge of it: her access shows only as the renewal grace from
		// it, which continues a period the record does not hold. Bea began
		// two days ago. Cal's membership ended before the book: no access
		// of his is recorded.
		paid, began, ended := c.now.Add(-3*claimDay), c.now.Add(-2*claimDay), c.now.Add(-5*claimDay)
		ann, bea, cal := c.schedule(t, c.now.Add(-40*claimDay), paid), c.schedule(t, began, began.Add(7*claimDay)), c.schedule(t, c.now.Add(-80*claimDay), ended)
		beaThrough, canceled := began.Add(7*claimDay), ended.Add(-4*claimDay)
		res := c.importBook(t, billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"},
			Customers: []billing.DeclaredCustomer{{Customer: ann.customer}, {Customer: bea.customer}, {Customer: cal.customer}},
			Subscriptions: []billing.DeclaredSubscription{
				{SourceID: "ann", Customer: ann.customer, Product: price.ProductID, Rail: "nmi", RailSubscriptionID: ann.schedule, StartedAt: ann.start, PaidThrough: &paid},
				{SourceID: "bea", Customer: bea.customer, Price: c.price, Rail: "nmi", RailSubscriptionID: bea.schedule, StartedAt: began, PaidThrough: &beaThrough},
				{SourceID: "cal", Customer: cal.customer, Price: c.price, Rail: "nmi", RailSubscriptionID: cal.schedule, StartedAt: cal.start, PaidThrough: &ended,
					End: &billing.DeclaredEnd{At: ended, Reason: billing.EndUserCanceled, CanceledAt: &canceled}}}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		annID := uuid.UUID(onlySubscription(t, c.a.alpha, ann.customer).ID).String()
		require.Zero(t, c.count(t, "product_access", "source_type = 'subscription' AND source_id = $2", annID), "her paid period is not in the record")
		require.Equal(t, 1, c.count(t, "product_access", "source_type = 'grace' AND source_id = $2 AND starts_at = $3 AND deleted_at IS NULL AND revoked_at IS NULL", annID, paid),
			"her renewal grace runs from the paid-through")
		require.Zero(t, c.count(t, "product_access", "customer_id = $2", cal.customer.UUID()), "none of Cal's access is recorded")

		week := &billing.MetricsRange{From: c.now.Add(-7 * claimDay).Format(time.RFC3339), To: c.now.Add(time.Hour).Format(time.RFC3339)}
		rows := metricTable(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"members"}, Range: week})
		require.Len(t, rows, 1)
		require.EqualValues(t, 2, whole(t, rows[0]["members"]), "Ann and Bea hold access")
		rows = metricTable(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"net_new_members"}, Range: week})
		require.Len(t, rows, 1)
		require.EqualValues(t, 1, whole(t, rows[0]["net_new_members"]), "Bea joined; Ann's grace is an opening and Cal moves nothing")
		var byState int64
		for _, row := range metricTable(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"net_new_members"}, By: []string{"member_state"}, Range: week}) {
			byState += whole(t, row["net_new_members"])
		}
		require.EqualValues(t, 1, byState, "the moves by state add up to the same change")
	})
}

// kindsOf is a movement map's kinds, sorted.
func kindsOf(m map[string]time.Time) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
