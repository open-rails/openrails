//go:build integration

package critical_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/nmimock"
)

// newNMIAccounts is a claimWorld, configured, whose merchant also declares an
// NMI PSP for each of more, all served by the one NMI fake. It sells no plan
// yet.
func newNMIAccounts(t *testing.T, configure func(*world), more ...string) *claimWorld {
	t.Helper()
	a, p := newNMIWorld(t, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		for _, key := range more {
			m.PSPs[key] = embedded.NMIPSP{GatewayID: "critical-gateway-" + key, Environment: billing.EnvironmentTest, SecurityKey: "critical-nmi-key-" + key,
				WebhookSigningSecret: "critical-nmi-webhook-" + key, TokenizationKey: "critical-collect-key-" + key}.PSPConfig()
		}
		setCfgMerchant(&w.cfg, "alpha", m)
		if configure != nil {
			configure(w)
		}
	})
	return &claimWorld{a: a, p: p, now: a.clock.Now()}
}

// nmiPlanPrice is a product of its own sold on psp as NMI plan key, amount
// USD every days.
func nmiPlanPrice(t *testing.T, c *claimWorld, psp, key, amount string, days int) billing.PriceID {
	t.Helper()
	c.p.core.AddPlan(nmimock.Plan{ID: key, Name: key, Amount: amount, Days: days})
	product, err := invoke[*billing.Product](t.Context(), c.a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{"member:" + key}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), c.a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: psp + "-" + key, PSP: psp, PlanID: key, Currency: "USD"})
	require.NoError(t, err)
	return price.ID
}

// nmiStint is customer's NMI schedule on plan, begun at from and paid every
// days until next; a non-zero end is when NMI deleted it.
func nmiStint(c *claimWorld, customer billing.CustomerID, plan, amount string, days int, from, next, end time.Time) claimed {
	vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	id := c.p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: plan, Amount: amount, Days: days, Created: from, NextBilling: next, Order: "legacy-" + vault})
	for at := from; at.Before(next); at = at.AddDate(0, 0, days) {
		c.p.core.AddScheduleSale(id, at)
	}
	if !end.IsZero() {
		c.p.core.DeleteSchedule(id)
	}
	return claimed{customer: customer, schedule: id, vault: vault, start: from, end: end}
}

// readNMI settles what the merchant's book left its workers, with no fleet:
// NMI's reads of every subscription it landed.
func readNMI(t *testing.T, c *claimWorld) {
	t.Helper()
	settleImport(t, c.a.world)
	require.Zero(t, c.count(t, "subscriptions", "provider_read_at IS NULL"), "a read of NMI settles each subscription")
}

// Churn per PSP counts each PSP's subscriptions: of those adding MRR on it as
// the period began, the share whose MRR there went to none in it. A cancel
// its movement replaces on another PSP is churn on neither; the overall rate
// still counts customers.
func TestChurnByPSP(t *testing.T) {
	t.Run("OR-J53-S16/churn-per-psp-is-each-psps-subscriptions-and-a-move-between-psps-is-churn-on-neither", churnByPSP)
}

// Five customers, a month: on one NMI account Xavier, Yara and Zoe hold Gold
// ($20) as it begins; on another, Wes and Val hold a membership ($10). On its
// 15th Yara and Wes cancel, and Xavier moves from Gold to the other account's
// membership at the same instant, one movement. The first account loses one
// of three, the other one of two; the customers lose two of five, Xavier
// staying one. Their history is what a host's book declares and NMI's reads
// state.
func churnByPSP(t *testing.T) {
	c := newNMIAccounts(t, nil, "nmi-two")
	gold := nmiPlanPrice(t, c, "nmi", "gold", "20.00", 30)
	member := nmiPlanPrice(t, c, "nmi-two", "member", "10.00", 30)

	month := time.Date(c.now.Year(), c.now.Month()-10, 1, 0, 0, 0, 0, time.UTC)
	before, moved, after := month.AddDate(0, 0, -200), month.AddDate(0, 0, 14), month.AddDate(0, 0, 60)
	xavier, yara, zoe, wes, val := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
	book := billing.DeclaredBilling{}
	for _, cu := range []billing.CustomerID{xavier, yara, zoe, wes, val} {
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: cu})
	}
	n := 0
	stint := func(customer billing.CustomerID, psp string, price billing.PriceID, from, to time.Time) {
		n++
		plan, amount := "gold", "20.00"
		if psp == "nmi-two" {
			plan, amount = "member", "10.00"
		}
		m := nmiStint(c, customer, plan, amount, 30, from, to, to)
		book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: fmt.Sprintf("stint-%d", n), Customer: customer, Price: price, Rail: "nmi",
			RailSubscriptionID: m.schedule, PSP: billing.PSPRef{Key: psp}, End: &billing.DeclaredEnd{At: to, CancelType: billing.CancelTypeUser}})
	}
	stint(xavier, "nmi", gold, before, moved)
	stint(yara, "nmi", gold, before, moved)
	stint(zoe, "nmi", gold, before, after)
	stint(xavier, "nmi-two", member, moved, after)
	stint(wes, "nmi-two", member, before, moved)
	stint(val, "nmi-two", member, before, after)
	res := c.post(t, book)
	require.Len(t, res.Imported, len(book.Subscriptions), "%v", res.Reasons)
	readNMI(t, c)

	var move *mrrMove
	for _, m := range mrrMoves(t, c.a.world, c.a.alpha, xavier) {
		if m.OccurredAt.Equal(moved) {
			move = &m
		}
	}
	require.NotNil(t, move, "Xavier's move is a movement")
	require.Equal(t, "contraction", move.Kind)
	require.Equal(t, 2, move.Lines, "Gold ends and the other account's membership begins in one movement")

	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), c.a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	keys := map[string]string{}
	for _, p := range psps.Items {
		keys[p.ID.String()] = p.Key
	}
	window := &billing.MetricsRange{From: month.Format(time.DateOnly), To: month.AddDate(0, 1, -1).Format(time.DateOnly)}
	voluntary := map[string][]string{"churn_type": {"voluntary"}}
	rates := map[string]float64{}
	for _, row := range metricTable(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"subscriber_churn_rate"}, By: []string{"psp"}, Range: window, Filters: voluntary}) {
		rates[keys[fmt.Sprint(row["psp"])]] = fraction(t, row["subscriber_churn_rate"])
	}
	require.Equal(t, map[string]float64{"nmi": 1.0 / 3, "nmi-two": 0.5}, rates, "Yara of the first account's three, Wes of the other's two; Xavier's move is churn on neither")
	overall := only(t, metricTable(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"subscriber_churn_rate"}, Range: window, Filters: voluntary}))
	require.InDelta(t, 0.4, fraction(t, overall["subscriber_churn_rate"]), 1e-12, "two customers of five: the PSPs' rates do not sum to it")

	// Filtered to the first account, Xavier's replacement on the other still
	// clears his loss.
	var first string
	for id, key := range keys {
		if key == "nmi" {
			first = id
		}
	}
	filtered := only(t, metricTable(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"subscriber_churn_rate"}, Range: window,
		Filters: map[string][]string{"churn_type": {"voluntary"}, "psp": {first}}}))
	require.InDelta(t, 1.0/3, fraction(t, filtered["subscriber_churn_rate"]), 1e-12)
	byMonth := map[string]float64{}
	for _, row := range metricTable(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"subscriber_churn_rate"}, By: []string{"time"}, Grain: "month",
		Range: window, Filters: map[string][]string{"churn_type": {"voluntary"}, "psp": {first}}}) {
		byMonth[fmt.Sprint(row["time"])] = fraction(t, row["subscriber_churn_rate"])
	}
	require.Equal(t, map[string]float64{month.Format(time.RFC3339): 1.0 / 3}, byMonth, "by month the same")
}
