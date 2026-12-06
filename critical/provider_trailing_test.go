//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	openrailshttp "github.com/open-rails/openrails/adapters/http"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// trailWorld is an import world whose providers also send their webhooks:
// Stripe through the fake's own signed delivery, NMI as signed notices.
type trailWorld struct {
	*importWorld
}

const (
	kindConverge = "openrails.subscription_converge"
	kindObserve  = "openrails.provider_object_observe"
	// kindPlace places a released cause's orphans again.
	kindPlace = "openrails.orphans_place"
)

// newTrailWorld is a running trail world; no PSP has an import yet.
func newTrailWorld(t *testing.T, psps ...string) *trailWorld {
	t.Helper()
	return trail(newImportWorld(t, psps...))
}

func trail(iw *importWorld) *trailWorld {
	tw := &trailWorld{importWorld: iw}
	if tw.stripe != nil {
		tw.stripe.SendWebhooksTo(tw.server.URL+"/v1/webhooks/stripe/acct_import", "whsec_import")
	}
	return tw
}

// settle runs every queued job of kinds now, instead of after its debounce,
// and waits until none is left to run.
func settle(t *testing.T, fleet *river.Client[pgx.Tx], kinds ...string) []*rivertype.JobRow {
	t.Helper()
	var jobs []*rivertype.JobRow
	eventually(t, func() bool {
		res, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(kinds...).First(200))
		if err != nil {
			return false
		}
		jobs = res.Jobs
		for _, j := range jobs {
			switch {
			case jobWaits(fleet, j):
				_, _ = fleet.JobRetry(t.Context(), j.ID)
				return false
			case j.State == rivertype.JobStateAvailable || j.State == rivertype.JobStateRunning || j.State == rivertype.JobStatePending:
				return false
			}
		}
		return true
	}, 60*time.Second, 100*time.Millisecond)
	return jobs
}

// completedOnce asserts every job of kinds completed on its first attempt:
// nothing burned River retries.
func completedOnce(t *testing.T, fleet *river.Client[pgx.Tx], kinds ...string) []*rivertype.JobRow {
	t.Helper()
	jobs := settle(t, fleet, kinds...)
	require.NotEmpty(t, jobs)
	for _, j := range jobs {
		require.Equal(t, rivertype.JobStateCompleted, j.State, "%s %d: %v", j.Kind, j.ID, j.Errors)
		require.Equal(t, 1, j.Attempt, "%s %d ran more than once: %v", j.Kind, j.ID, j.Errors)
	}
	return jobs
}

// lastJob is the newest job of kinds, 0 when there is none.
func lastJob(t *testing.T, fleet *river.Client[pgx.Tx], kinds ...string) int64 {
	t.Helper()
	res, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(kinds...).OrderBy(river.JobListOrderByID, river.SortOrderDesc).First(1))
	require.NoError(t, err)
	if len(res.Jobs) == 0 {
		return 0
	}
	return res.Jobs[0].ID
}

// failing runs the jobs of kinds queued after job id after now, and waits
// until one has run: it must have failed and wait to retry.
func failing(t *testing.T, fleet *river.Client[pgx.Tx], after int64, kinds ...string) *rivertype.JobRow {
	t.Helper()
	var ran *rivertype.JobRow
	eventually(t, func() bool {
		res, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(kinds...).First(200))
		if err != nil {
			return false
		}
		for _, j := range res.Jobs {
			switch {
			case j.ID <= after:
			case len(j.Errors) > 0 || j.FinalizedAt != nil:
				ran = j
				return true
			case j.State == rivertype.JobStateScheduled:
				_, _ = fleet.JobRetry(t.Context(), j.ID)
			}
		}
		return false
	}, 60*time.Second, 100*time.Millisecond)
	require.NotEmpty(t, ran.Errors, "%s %d ended %s without failing", ran.Kind, ran.ID, ran.State)
	require.Nil(t, ran.FinalizedAt, "%s %d gave up: %v", ran.Kind, ran.ID, ran.Errors)
	return ran
}

func (tw *trailWorld) send(t *testing.T, kind string, object stripemock.Object) string {
	t.Helper()
	id, err := tw.stripe.SendEvent(t.Context(), kind, object)
	require.NoError(t, err)
	return id
}

// invoicePaid is Stripe announcing the subscription's latest invoice paid.
func (tw *trailWorld) invoicePaid(t *testing.T, sub string) string {
	t.Helper()
	return tw.send(t, "invoice.paid", tw.stripe.Subscription(sub)["latest_invoice"].(stripemock.Object))
}

// orphans are alpha's open orphan records.
func (tw *trailWorld) orphans(t *testing.T) map[string]orphan {
	t.Helper()
	return openOrphans(t, tw.world)
}

// waiting are the provider subscriptions alpha's open orphan records hold,
// sorted; a history read may keep charges beside them at any time.
func (tw *trailWorld) waiting(t *testing.T) []string {
	t.Helper()
	var out []string
	for ref, o := range tw.orphans(t) {
		if strings.HasPrefix(o.Subject, "subscription:") {
			out = append(out, ref)
		}
	}
	slices.Sort(out)
	return out
}

// orphan is the open orphan record holding ref.
func (tw *trailWorld) orphan(t *testing.T, ref string) orphan {
	t.Helper()
	held := tw.orphans(t)
	o, ok := held[ref]
	require.True(t, ok, "no orphan holds %s: %+v", ref, held)
	return o
}

// incidentsOf are the open and resolved incidents of typ whose subject
// begins with prefix, by subject and by the item last seen, each also by the
// provider reference it names.
func (tw *trailWorld) incidentsOf(t *testing.T, typ, prefix string) map[string]billing.Incident {
	t.Helper()
	out := map[string]billing.Incident{}
	for _, state := range []billing.IncidentStatus{billing.IncidentResolved, billing.IncidentOpen} {
		for _, f := range incidentsOf(t, tw.alpha, typ, prefix, state) {
			if f.Subject != "" {
				out[f.Subject] = f
				out[causeRef(f.Subject)] = f
			}
			out[f.ItemKey] = f
			out[subjectRef(f.ItemKey)] = f
		}
	}
	return out
}

// distinctIncidents counts the incidents an incidentsOf map holds: each is
// keyed by its subject and by its last item.
func distinctIncidents(m map[string]billing.Incident) int {
	ids := map[billing.IncidentID]bool{}
	for _, f := range m {
		ids[f.ID] = true
	}
	return len(ids)
}

// pulled is a pull of what the PSP holds now: while it stages a
// subscription unlanded, the import owns it (the backlog rule).
func (tw *trailWorld) pulled(t *testing.T, key string) *billing.PSPImport {
	t.Helper()
	since := tw.clock.Now().Add(-24 * time.Hour)
	return tw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: key}, HistorySince: &since})
}

func (tw *trailWorld) stripeProduct(t *testing.T, key, entitlement string) billing.ProductID {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), tw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, TierGroup: new("membership"), Entitlements: []string{entitlement}})
	require.NoError(t, err)
	return product.ID
}

func (tw *trailWorld) mapStripe(t *testing.T, product billing.ProductID, key, ref string) *billing.Price {
	t.Helper()
	price, err := invoke[*billing.Price](t.Context(), tw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product, Key: key, PSP: "stripe", PriceID: ref})
	require.NoError(t, err)
	return price
}

// nmiNotice posts a signed NMI webhook to server.
func nmiNotice(t *testing.T, server string, id, kind string, body map[string]any) {
	t.Helper()
	body["merchant"] = map[string]string{"id": "critical-import-gateway"}
	raw, err := json.Marshal(map[string]any{"event_id": id, "event_type": kind, "event_body": body})
	require.NoError(t, err)
	at := fmt.Sprint(time.Now().Unix())
	h := hmac.New(sha256.New, []byte("critical-import-webhook"))
	_, _ = h.Write([]byte(at + "."))
	_, _ = h.Write(raw)
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server+"/v1/webhooks/nmi/critical-import-gateway", bytes.NewReader(raw))
	require.NoError(t, err)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Webhook-Signature", "t="+at+",s="+hex.EncodeToString(h.Sum(nil)))
	res, err := http.DefaultClient.Do(r)
	require.NoError(t, err)
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	require.Equal(t, http.StatusOK, res.StatusCode, string(out))
}

// ownVault makes customer the owner of an NMI vault's card in OpenRails.
func (tw *trailWorld) ownVault(t *testing.T, customer billing.CustomerID, vault string) {
	t.Helper()
	_, err := tw.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: tw.clock.Now(), DefaultPSP: billing.PSPRef{Key: "nmi"},
		Customers:      []billing.DeclaredCustomer{{Customer: customer}},
		PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card-" + vault, Customer: customer, Rail: "nmi", PSP: billing.PSPRef{Key: "nmi"}, RailCustomerRef: vault, RailMethodRef: tw.nmi.Vault(vault).BillingID}}})
	require.NoError(t, err)
}

// nmiSchedule is a live NMI schedule on plan billing vault, paid once.
func (tw *trailWorld) nmiSchedule(t *testing.T, vault, plan, amount string) string {
	t.Helper()
	start := tw.clock.Now().Add(-2 * 24 * time.Hour).Truncate(24 * time.Hour)
	id := tw.nmi.AddSchedule(nmimock.Schedule{Vault: vault, Plan: plan, Amount: amount, Days: 30, Created: start, NextBilling: start.AddDate(0, 0, 30), Order: "legacy-" + vault})
	tw.nmi.AddScheduleSale(id, start)
	return id
}

// paidAmounts are the customer's payment amounts in micros, ascending.
func paidAmounts(t *testing.T, tw *trailWorld, customer billing.CustomerID) []int64 {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), tw.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
	require.NoError(t, err)
	out := make([]int64, 0, len(page.Items))
	for _, p := range page.Items {
		out = append(out, parseDec(t, p.Amount, knownScale(string(p.Currency))))
	}
	slices.Sort(out)
	return out
}

// awaitActive waits for the read of NMI an adoption queues (psp_reads): it
// accepts the schedule's terms and records its charge. The Verifier may date
// the row active first, from NMI's recurring report, which states no terms to
// place the charge on.
func awaitActive(t *testing.T, tw *trailWorld, customer billing.CustomerID) {
	t.Helper()
	queued := "SELECT count(*) FROM " + pgx.Identifier{tw.schema, "psp_reads"}.Sanitize() + " r JOIN " + pgx.Identifier{tw.schema, "subscriptions"}.Sanitize() +
		" s ON s.merchant_id = r.merchant_id AND s.id = r.subscription_id WHERE s.customer_id = $1"
	eventually(t, func() bool {
		var reads int
		if err := tw.pool.QueryRow(t.Context(), queued, customer.UUID()).Scan(&reads); err != nil || reads > 0 {
			return false
		}
		subs := tw.subscriptions(t, customer)
		for _, s := range subs {
			if s.Status != billing.SubscriptionActive {
				return false
			}
		}
		return len(subs) > 0
	}, time.Minute, 100*time.Millisecond, "the adoption's read of NMI settles it")
}

func TestProviderTrailing(t *testing.T) {
	t.Run("OR-J15-S08/stripe-price-event-raises-one-incident", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_pulled", "Pulled")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_pulled", Product: "prod_pulled", Amount: 900, Interval: "month"})
		tw.clock.Advance(time.Minute)
		tw.pulled(t, "stripe")

		tw.stripe.AddProduct("prod_new", "New")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_new", Product: "prod_new", Amount: 1200, Interval: "month"})
		created := tw.send(t, "price.created", stripemock.Object{"id": "price_new", "object": "price"})
		completedOnce(t, tw.fleet, kindObserve)
		catalog := tw.catalog(t, billing.ProviderCatalogListParams{PSP: "stripe"})
		require.Equal(t, "12.00", *catalog["price_new"].Terms.StatedAmount)
		unmapped := tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:")
		require.Equal(t, 1, distinctIncidents(unmapped))
		incident := unmapped["price_new"]
		require.Equal(t, "high", incident.Severity)
		require.Nil(t, incident.ResolvedAt)
		require.Equal(t, incident.ID, *catalog["price_new"].Incident)

		require.NoError(t, tw.stripe.Redeliver(t.Context(), created))
		for range 3 {
			tw.send(t, "price.updated", stripemock.Object{"id": "price_new", "object": "price"})
		}
		jobs := completedOnce(t, tw.fleet, kindObserve)
		require.Len(t, jobs, 2, "the redelivery is deduplicated and the burst coalesces into one read")
		unmapped = tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:")
		require.Equal(t, 1, distinctIncidents(unmapped), "a redelivery and a burst add nothing")
		require.Equal(t, incident.ID, unmapped["price_new"].ID)

		tw.stripe.SetPriceActive("price_new", false)
		tw.send(t, "price.updated", stripemock.Object{"id": "price_new", "object": "price"})
		completedOnce(t, tw.fleet, kindObserve)
		require.NotNil(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:")["price_new"].ResolvedAt, "a retired price nothing waits on is resolved")

		tw.stripe.SetPriceActive("price_pulled", false)
		tw.send(t, "price.updated", stripemock.Object{"id": "price_pulled", "object": "price"})
		tw.stripe.SetPriceActive("price_pulled", true)
		tw.send(t, "price.updated", stripemock.Object{"id": "price_pulled", "object": "price"})
		completedOnce(t, tw.fleet, kindObserve)
		require.NotContains(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:"), "price_pulled", "the pull's backlog is the import's to list")
	})

	t.Run("OR-J15-S09/stripe-unmapped-signup-waits-then-lands-once", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_gold", "Gold")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_gold", Product: "prod_gold", Amount: 1500, Interval: "month"})
		start := tw.clock.Now().Add(-time.Hour)
		customer := tw.stripe.AddCustomer(tw.alice.Email, "Alice", nil)
		sub := tw.stripe.AddSubscription(customer, "pm_alice", "price_gold", 1500, start, start.AddDate(0, 1, 0))
		tw.stripe.TagSubscription(sub, "user_id", tw.alice.ID, start)
		event := tw.invoicePaid(t, sub)
		completedOnce(t, tw.fleet, kindConverge)

		orphans := tw.orphans(t)
		require.Len(t, orphans, 1)
		o := tw.orphan(t, sub)
		require.Equal(t, "price.unmapped", o.Kind)
		require.Equal(t, "price.unmapped:"+tw.psp(t, "stripe").UUID().String()+":price_gold", o.Cause)
		require.Equal(t, "price_gold", o.Evidence["price"])
		incident := tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:")["price_gold"]
		require.Equal(t, "high", incident.Severity)
		require.EqualValues(t, 1, incident.OpenItems)
		require.Empty(t, tw.subscriptions(t, customerOf(tw.alice)))
		require.Equal(t, "15.00", o.Evidence["terms"].(map[string]any)["amount"], "its record keeps the price as the subscription states it")
		require.EqualValues(t, 1, tw.catalog(t, billing.ProviderCatalogListParams{PSP: "stripe"})["price_gold"].Waiting)

		product := tw.stripeProduct(t, "gold", "member:gold")
		require.False(t, tw.entitled(t, customerOf(tw.alice), "member:gold"))
		price := tw.mapStripe(t, product, "stripe-gold", "price_gold")
		completedOnce(t, tw.fleet, kindPlace, kindConverge)
		subs := tw.subscriptions(t, customerOf(tw.alice))
		require.Len(t, subs, 1)
		require.Equal(t, price.ID, *subs[0].PriceID)
		require.Equal(t, billing.SubscriptionActive, subs[0].Status)
		require.True(t, tw.entitled(t, customerOf(tw.alice), "member:gold"))
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), tw.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customerOf(tw.alice)})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1, "its bill is recorded once")
		require.Empty(t, tw.orphans(t), "it landed: its record cleared")
		require.NotNil(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:")["price_gold"].ResolvedAt, "the incident resolves with its last item")

		require.NoError(t, tw.stripe.Redeliver(t.Context(), event))
		tw.invoicePaid(t, sub)
		completedOnce(t, tw.fleet, kindConverge)
		require.Len(t, tw.subscriptions(t, customerOf(tw.alice)), 1)
		payments, err = invoke[*billing.ListPage[billing.Payment]](t.Context(), tw.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customerOf(tw.alice)})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1)
		require.Empty(t, tw.orphans(t))

		// A second subscription for the product she holds lands beside it:
		// Stripe bills it either way.
		second := tw.stripe.AddSubscription(customer, "pm_alice", "price_gold", 1500, start, start.AddDate(0, 1, 0))
		tw.stripe.TagSubscription(second, "user_id", tw.alice.ID, start)
		tw.invoicePaid(t, second)
		completedOnce(t, tw.fleet, kindConverge)
		require.Empty(t, tw.orphans(t), "nothing waits")
		require.NotContains(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "customer.unlinked:"), second)
		both := tw.subscriptions(t, customerOf(tw.alice))
		require.Len(t, both, 2)
		require.ElementsMatch(t, []string{sub, second}, []string{*both[0].RailSubscriptionID, *both[1].RailSubscriptionID})
	})

	t.Run("OR-J15-S10/stripe-unlinked-customer-waits-and-lands-on-link", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_gold", "Gold")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_gold", Product: "prod_gold", Amount: 1500, Interval: "month"})
		product := tw.stripeProduct(t, "gold", "member:gold")
		tw.mapStripe(t, product, "stripe-gold", "price_gold")
		start := tw.clock.Now().Add(-time.Hour)
		customer := tw.stripe.AddCustomer(tw.bob.Email, "Bob", nil)
		sub := tw.stripe.AddSubscription(customer, "pm_bob", "price_gold", 1500, start, start.AddDate(0, 1, 0))
		tw.invoicePaid(t, sub)
		completedOnce(t, tw.fleet, kindConverge)

		o := tw.orphan(t, sub)
		require.Equal(t, "customer.unlinked", o.Kind)
		require.Equal(t, customer, causeRef(o.Cause))
		require.Equal(t, customer, o.Evidence["customer"])
		incident := tw.incidentsOf(t, incidents.OrphanUnplaced, "customer.unlinked:")[sub]
		require.Equal(t, "high", incident.Severity)
		require.Nil(t, incident.ResolvedAt)
		require.Empty(t, tw.subscriptions(t, customerOf(tw.bob)))

		tw.send(t, "checkout.session.completed", stripemock.Object{"id": "cs_link_bob", "object": "checkout.session", "mode": "setup", "status": "complete",
			"customer": customer, "metadata": map[string]string{"user_id": tw.bob.ID}})
		completedOnce(t, tw.fleet, kindPlace, kindConverge)
		subs := tw.subscriptions(t, customerOf(tw.bob))
		require.Len(t, subs, 1)
		require.True(t, tw.entitled(t, customerOf(tw.bob), "member:gold"))
		require.Empty(t, tw.orphans(t))
		require.NotNil(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "customer.unlinked:")[sub].ResolvedAt)
	})

	t.Run("OR-J15-S11/stripe-move-to-unmapped-price-keeps-tier", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		for _, p := range []struct {
			product, price string
			amount         int64
		}{{"prod_basic", "price_basic", 900}, {"prod_pro", "price_pro", 1900}} {
			tw.stripe.AddProduct(p.product, p.product)
			tw.stripe.AddPrice(stripemock.Price{ID: p.price, Product: p.product, Amount: p.amount, Interval: "month"})
		}
		basic := tw.mapStripe(t, tw.stripeProduct(t, "basic", "member:basic"), "stripe-basic", "price_basic")
		start := tw.clock.Now().Add(-24 * time.Hour)
		customer := tw.stripe.AddCustomer(tw.alice.Email, "Alice", nil)
		sub := tw.stripe.AddSubscription(customer, "pm_alice", "price_basic", 900, start, start.AddDate(0, 1, 0))
		tw.stripe.TagSubscription(sub, "user_id", tw.alice.ID, start)
		tw.invoicePaid(t, sub)
		completedOnce(t, tw.fleet, kindConverge)
		held := tw.subscriptions(t, customerOf(tw.alice))
		require.Len(t, held, 1)
		require.Equal(t, basic.ID, *held[0].PriceID)

		tw.stripe.PortalPriceChangePaid(sub, "price_pro", 1900, 1000)
		tw.send(t, "customer.subscription.updated", tw.stripe.Subscription(sub))
		completedOnce(t, tw.fleet, kindConverge)
		kept, err := tw.alpha.Subscriptions().Get(t.Context(), held[0].ID)
		require.NoError(t, err)
		require.Equal(t, basic.ID, *kept.PriceID, "the paid tier stays")
		require.Equal(t, billing.SubscriptionActive, kept.Status)
		require.True(t, tw.entitled(t, customerOf(tw.alice), "member:basic"))
		o := tw.orphan(t, sub)
		require.Equal(t, "price.unmapped", o.Kind)
		require.Equal(t, "price_pro", o.Evidence["price"])
		require.Equal(t, held[0].ID.UUID().String(), o.Evidence["subscription_id"])
		require.Equal(t, "high", tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:")["price_pro"].Severity)

		pro := tw.mapStripe(t, tw.stripeProduct(t, "pro", "member:pro"), "stripe-pro", "price_pro")
		completedOnce(t, tw.fleet, kindPlace, kindConverge)
		moved, err := tw.alpha.Subscriptions().Get(t.Context(), held[0].ID)
		require.NoError(t, err)
		require.Equal(t, pro.ID, *moved.PriceID, "one tier move")
		require.Len(t, tw.subscriptions(t, customerOf(tw.alice)), 1)
		require.True(t, tw.entitled(t, customerOf(tw.alice), "member:pro"))
		require.Empty(t, tw.orphans(t), "converged, its record cleared")
		require.NotNil(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:")["price_pro"].ResolvedAt)
		require.Equal(t, []int64{9_000_000, 10_000_000}, paidAmounts(t, tw, customerOf(tw.alice)), "the deferred proration bill lands once its price is mapped")

		// A one-off item on an unmapped price defers its bill and keeps the
		// held subscription waiting on that price; mapping it lands the bill.
		tw.stripe.AddProduct("prod_addon", "Add-on")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_addon", Product: "prod_addon", Amount: 500, Interval: "month"})
		tw.send(t, "invoice.paid", tw.stripe.ChargeInvoiceItem(sub, "price_addon", 500))
		completedOnce(t, tw.fleet, kindConverge)
		addon := tw.orphan(t, sub)
		require.Equal(t, "price.unmapped", addon.Kind)
		require.Equal(t, "price_addon", addon.Evidence["price"])
		require.Equal(t, "high", tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:")["price_addon"].Severity)
		require.Equal(t, []int64{9_000_000, 10_000_000}, paidAmounts(t, tw, customerOf(tw.alice)), "the add-on bill waits")
		tw.mapStripe(t, tw.stripeProduct(t, "addon", "member:addon"), "stripe-addon", "price_addon")
		completedOnce(t, tw.fleet, kindPlace, kindConverge)
		require.Equal(t, []int64{5_000_000, 9_000_000, 10_000_000}, paidAmounts(t, tw, customerOf(tw.alice)))
		require.Empty(t, tw.orphans(t))
		moved, err = tw.alpha.Subscriptions().Get(t.Context(), held[0].ID)
		require.NoError(t, err)
		require.Equal(t, pro.ID, *moved.PriceID, "an add-on never moves the tier")
	})

	t.Run("OR-J15-S12/mapping-during-converge-strands-no-orphan", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_gold", "Gold")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_gold", Product: "prod_gold", Amount: 1500, Interval: "month"})
		product := tw.stripeProduct(t, "gold", "member:gold")
		start := tw.clock.Now().Add(-time.Hour)
		customer := tw.stripe.AddCustomer(tw.alice.Email, "Alice", nil)
		sub := tw.stripe.AddSubscription(customer, "pm_alice", "price_gold", 1500, start, start.AddDate(0, 1, 0))
		tw.stripe.TagSubscription(sub, "user_id", tw.alice.ID, start)
		// Converge reads no price: the mapping lands while it reads the
		// subscription, whose price it resolves after.
		var reads atomic.Int32
		gate := tw.stripe.Hold(func(r *http.Request) bool {
			return r.Method == http.MethodGet && r.URL.Path == "/v1/subscriptions/"+sub && reads.Add(1) == 1
		}, stripemock.HoldRequest)
		defer gate.Release()
		tw.invoicePaid(t, sub)
		jobs, err := tw.fleet.JobList(t.Context(), river.NewJobListParams().Kinds(kindConverge))
		require.NoError(t, err)
		require.Len(t, jobs.Jobs, 1)
		_, err = tw.fleet.JobRetry(t.Context(), jobs.Jobs[0].ID)
		require.NoError(t, err)
		select {
		case <-gate.Arrived():
		case <-time.After(30 * time.Second):
			t.Fatal("converge never read the subscription")
		}
		price := tw.mapStripe(t, product, "stripe-gold", "price_gold")
		gate.Release()
		completedOnce(t, tw.fleet, kindPlace, kindConverge)
		subs := tw.subscriptions(t, customerOf(tw.alice))
		require.Len(t, subs, 1)
		require.Equal(t, price.ID, *subs[0].PriceID)
		require.Empty(t, tw.orphans(t), "no orphan is stranded")
		require.Empty(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:"), "converge read the mapping made while it read Stripe")

		// A keep and a fix that race past each other take no lock: the fix's
		// release finds nothing yet and the keep read the price unmapped. The
		// recheck of the open orphan causes places what they stranded: here a
		// binding written with no release at all.
		tw.stripe.AddProduct("prod_silver", "Silver")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_silver", Product: "prod_silver", Amount: 900, Interval: "month"})
		tw.stripe.AddPrice(stripemock.Price{ID: "price_bronze", Product: "prod_silver", Amount: 900, Interval: "month"})
		bobSub := tw.stripe.AddSubscription(tw.stripe.AddCustomer(tw.bob.Email, "Bob", nil), "pm_bob", "price_silver", 900, start, start.AddDate(0, 1, 0))
		tw.stripe.TagSubscription(bobSub, "user_id", tw.bob.ID, start)
		tw.invoicePaid(t, bobSub)
		completedOnce(t, tw.fleet, kindConverge)
		require.Equal(t, "price.unmapped", tw.orphan(t, bobSub).Kind)
		tw.mapStripe(t, tw.stripeProduct(t, "silver", "member:silver"), "stripe-silver", "price_bronze")
		_, err = tw.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{tw.schema, "price_psp_bindings"}.Sanitize()+" SET price_ref = 'price_silver' WHERE merchant_id = $1 AND price_ref = 'price_bronze'",
			tw.alpha.MerchantID().UUID())
		require.NoError(t, err)
		require.Equal(t, "price.unmapped", tw.orphan(t, bobSub).Kind, "nothing released it")
		runRegistered(t, tw.fleet, "openrails.hold_recheck", 1)
		completedOnce(t, tw.fleet, kindPlace, kindConverge)
		require.Len(t, tw.subscriptions(t, customerOf(tw.bob)), 1)
		require.Empty(t, tw.orphans(t), "no orphan is stranded")
	})

	t.Run("OR-J15-S13/nmi-unheld-subscription-adopts-or-waits", func(t *testing.T) {
		tw := newTrailWorld(t, "nmi")
		tw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		tw.nmi.AddPlan(nmimock.Plan{ID: "silver", Name: "Silver", Amount: "10.00", Days: 30})
		product, err := invoke[*billing.Product](t.Context(), tw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "gold", DisplayName: "Gold", Entitlements: []string{"member:gold"}})
		require.NoError(t, err)
		gold, err := invoke[*billing.Price](t.Context(), tw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-gold", PSP: "nmi", PlanID: "gold"})
		require.NoError(t, err)

		// (d) With no import yet, an unmapped plan's subscription waits on it
		// with its incident; once an import stages the schedule unlanded, the
		// import's review holds it and its item leaves.
		early := tw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"})
		earlySub := tw.nmiSchedule(t, early, "silver", "10.00")
		nmiNotice(t, tw.server.URL, "evt_early", "recurring.subscription.add", map[string]any{"subscription_id": earlySub})
		completedOnce(t, tw.fleet, kindConverge)
		require.Equal(t, "price.unmapped", tw.orphan(t, earlySub).Kind, "no import holds it")
		require.Equal(t, "high", tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:")["silver"].Severity)
		imp := tw.pulled(t, "nmi")
		require.Equal(t, billing.PSPImportUnmatched, tw.records(t, imp.ID)[earlySub].Status)
		nmiNotice(t, tw.server.URL, "evt_early_again", "recurring.subscription.update", map[string]any{"subscription_id": earlySub})
		completedOnce(t, tw.fleet, kindConverge)
		require.NotContains(t, tw.orphans(t), earlySub, "the import stages it unlanded")
		require.NotNil(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:")["silver"].ResolvedAt, "its last record left")

		// (a) One owner, mapped plan: adopted once.
		aliceVault := tw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		tw.ownVault(t, customerOf(tw.alice), aliceVault)
		adopted := tw.nmiSchedule(t, aliceVault, "gold", "20.00")
		reads := tw.nmi.Reads()["v5:plans/{id}"]
		verified := tw.nmi.Reads()["query:recurring"]
		nmiNotice(t, tw.server.URL, "evt_adopt", "recurring.subscription.add", map[string]any{"subscription_id": adopted})
		nmiNotice(t, tw.server.URL, "evt_adopt_sale", "transaction.sale.success", map[string]any{"transaction_id": "t1", "subscription": map[string]any{"subscription_id": adopted}})
		completedOnce(t, tw.fleet, kindConverge)
		awaitActive(t, tw, customerOf(tw.alice))
		// The adoption lands unverified with its read queued, which owns it:
		// the Verifier does not read it too, and its sale is placed, never
		// left an unresolved bill.
		require.Equal(t, verified, tw.nmi.Reads()["query:recurring"], "the Verifier reads no row its queued read owns")
		require.Empty(t, tw.incidentsOf(t, incidents.PullBillUnresolved, ""), "no charge waits as an unresolved bill")
		subs := tw.subscriptions(t, customerOf(tw.alice))
		require.Len(t, subs, 1)
		require.Equal(t, gold.ID, *subs[0].PriceID)
		require.Equal(t, adopted, *subs[0].RailSubscriptionID)
		require.Equal(t, billing.SubscriptionActive, subs[0].Status)
		require.True(t, tw.entitled(t, customerOf(tw.alice), "member:gold"))
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), tw.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customerOf(tw.alice)})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1, "the provider's sale lands once")
		require.Equal(t, reads, tw.nmi.Reads()["v5:plans/{id}"], "a plan the pull observed is not read again")
		require.Empty(t, tw.waiting(t), "no subscription waits")

		// A second schedule for a product the owner already holds is adopted
		// beside it: NMI bills it either way.
		twice := tw.nmiSchedule(t, aliceVault, "gold", "20.00")
		nmiNotice(t, tw.server.URL, "evt_twice", "recurring.subscription.add", map[string]any{"subscription_id": twice})
		completedOnce(t, tw.fleet, kindConverge)
		require.Empty(t, tw.waiting(t), "no subscription waits")
		require.NotContains(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "customer.unlinked:"), twice)
		both := tw.subscriptions(t, customerOf(tw.alice))
		require.Len(t, both, 2)
		require.ElementsMatch(t, []string{adopted, twice}, []string{*both[0].RailSubscriptionID, *both[1].RailSubscriptionID})

		// (b) A vault no one owns waits on its link.
		stranger := tw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "2222"})
		unowned := tw.nmiSchedule(t, stranger, "gold", "20.00")
		nmiNotice(t, tw.server.URL, "evt_unowned", "recurring.subscription.add", map[string]any{"subscription_id": unowned})
		completedOnce(t, tw.fleet, kindConverge)
		o := tw.orphan(t, unowned)
		require.Equal(t, "customer.unlinked", o.Kind)
		require.Equal(t, stranger, causeRef(o.Cause))
		require.Equal(t, "high", tw.incidentsOf(t, incidents.OrphanUnplaced, "customer.unlinked:")[stranger].Severity, "its vault's incident")

		// (c) An unmapped plan's subscription waits; mapping it lands it.
		tw.nmi.AddPlan(nmimock.Plan{ID: "bronze", Name: "Bronze", Amount: "5.00", Days: 30})
		bobVault := tw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "3333"})
		tw.ownVault(t, customerOf(tw.bob), bobVault)
		bronzeSub := tw.nmiSchedule(t, bobVault, "bronze", "5.00")
		reads = tw.nmi.Reads()["v5:plans/{id}"]
		nmiNotice(t, tw.server.URL, "evt_bronze", "recurring.subscription.add", map[string]any{"subscription_id": bronzeSub})
		completedOnce(t, tw.fleet, kindConverge)
		require.Equal(t, reads, tw.nmi.Reads()["v5:plans/{id}"], "converge reads no plan: the schedule states it")
		o = tw.orphan(t, bronzeSub)
		require.Equal(t, "price.unmapped", o.Kind)
		require.Equal(t, "bronze", o.Evidence["price"])
		require.Equal(t, "5.00", o.Evidence["terms"].(map[string]any)["amount"], "its record keeps the schedule's copy of the plan")
		require.Equal(t, "high", tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:")["bronze"].Severity)
		bronzeProduct, err := invoke[*billing.Product](t.Context(), tw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "bronze", DisplayName: "Bronze", Entitlements: []string{"member:bronze"}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), tw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: bronzeProduct.ID, Key: "nmi-bronze", PSP: "nmi", PlanID: "bronze"})
		require.NoError(t, err)
		require.Equal(t, reads+1, tw.nmi.Reads()["v5:plans/{id}"], "mapping reads the plan once")
		completedOnce(t, tw.fleet, kindPlace, kindConverge)
		require.Len(t, tw.subscriptions(t, customerOf(tw.bob)), 1)
		require.True(t, tw.entitled(t, customerOf(tw.bob), "member:bronze"))
		require.NotNil(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:")["bronze"].ResolvedAt)

		// (e) An invoice id is no subscription: dropped. The unowned vault's
		// subscription still waits; the history keeps the sales on vaults no
		// customer holds beside it, as charges.
		nmiNotice(t, tw.server.URL, "evt_order", "transaction.sale.success", map[string]any{"transaction_id": "t9", "order_id": "one-off-order-9"})
		completedOnce(t, tw.fleet, kindConverge)
		require.Equal(t, []string{unowned}, tw.waiting(t), "the unowned vault's subscription still waits")
	})

	t.Run("OR-J15-S14/an-orphan-an-import-lands-clears", func(t *testing.T) {
		tw := newTrailWorld(t, "nmi")
		tw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		product, err := invoke[*billing.Product](t.Context(), tw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "gold", DisplayName: "Gold", Entitlements: []string{"member:gold"}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), tw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-gold", PSP: "nmi", PlanID: "gold"})
		require.NoError(t, err)
		vault := tw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		sub := tw.nmiSchedule(t, vault, "gold", "20.00")
		nmiNotice(t, tw.server.URL, "evt_unlinked", "recurring.subscription.add", map[string]any{"subscription_id": sub})
		completedOnce(t, tw.fleet, kindConverge)
		require.Equal(t, "customer.unlinked", tw.orphan(t, sub).Kind)

		imp := tw.pulled(t, "nmi")
		recs := tw.records(t, imp.ID)
		require.Equal(t, billing.PSPImportUnmatched, recs[sub].Status)
		require.NoError(t, tw.link(t, imp.ID, billing.LinkPSPImportParams{Links: []billing.PSPImportLink{{Record: recs[vault].ID, Customer: new(customerOf(tw.alice))}}}))
		recs = tw.apply(t, imp.ID)
		require.Contains(t, []billing.PSPImportRecordStatus{billing.PSPImportAwaitingRead, billing.PSPImportRead}, recs[sub].Status, "it landed: %v", deref(recs[sub].Reason))
		subs := tw.subscriptions(t, customerOf(tw.alice))
		require.Len(t, subs, 1)
		// Linking the vault also places the sale a history read kept on it.
		settle(t, tw.fleet, kindPlace, kindConverge)
		require.Empty(t, tw.orphans(t), "landing it cleared its record")
		require.NotNil(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "customer.unlinked:")[vault].ResolvedAt)
		require.Len(t, tw.subscriptions(t, customerOf(tw.alice)), 1)
	})

	t.Run("OR-J15-S15/shared-merchant-two-hosts-land-once", func(t *testing.T) {
		tw := newTrailWorld(t, "nmi")
		tw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		// A second host on the same schema and merchant, with its own workers.
		replica, err := embedded.New(t.Context(), tw.cfg, tw.deps)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, replica.Close(context.Background())) })
		mux := http.NewServeMux()
		require.NoError(t, openrailshttp.Mount(mux, replica, embedded.Routes{Auth: tw.auth.Authenticator(), RouteGroups: embedded.RouteGroups{Admin: true, Catalog: true, MerchantConfig: true, Metrics: true, Programmatic: true}}))
		second := httptest.NewServer(mux)
		t.Cleanup(second.Close)
		engineRiver(t, replica, billingWorkers(2))
		require.NoError(t, replica.Start(t.Context()))

		vault := tw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		tw.ownVault(t, customerOf(tw.alice), vault)
		sub := tw.nmiSchedule(t, vault, "gold", "20.00")
		for _, host := range []string{tw.server.URL, second.URL} {
			nmiNotice(t, host, "evt_shared", "recurring.subscription.add", map[string]any{"subscription_id": sub})
		}
		nmiNotice(t, second.URL, "evt_shared_sale", "transaction.sale.success", map[string]any{"transaction_id": "t1", "subscription": map[string]any{"subscription_id": sub}})
		completedOnce(t, tw.fleet, kindConverge)
		require.Len(t, tw.orphans(t), 1, "one orphan")

		product, err := invoke[*billing.Product](t.Context(), tw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "gold", DisplayName: "Gold", Entitlements: []string{"member:gold"}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), tw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-gold", PSP: "nmi", PlanID: "gold"})
		require.NoError(t, err)
		nmiNotice(t, second.URL, "evt_shared_update", "recurring.subscription.update", map[string]any{"subscription_id": sub})
		completedOnce(t, tw.fleet, kindPlace, kindConverge)
		require.Len(t, tw.subscriptions(t, customerOf(tw.alice)), 1, "one subscription")
		awaitActive(t, tw, customerOf(tw.alice))
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), tw.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customerOf(tw.alice)})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1, "one payment")
		require.Empty(t, tw.orphans(t))
	})

	t.Run("OR-J15-S17/stripe-unlinked-before-any-import-waits-with-its-incident", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_gold", "Gold")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_gold", Product: "prod_gold", Amount: 1500, Interval: "month"})
		tw.mapStripe(t, tw.stripeProduct(t, "gold", "member:gold"), "stripe-gold", "price_gold")
		start := tw.clock.Now().Add(-time.Hour)
		customer := tw.stripe.AddCustomer(tw.bob.Email, "Bob", nil)
		sub := tw.stripe.AddSubscription(customer, "pm_bob", "price_gold", 1500, start, start.AddDate(0, 1, 0))
		tw.invoicePaid(t, sub)
		completedOnce(t, tw.fleet, kindConverge)
		require.Equal(t, "customer.unlinked", tw.orphan(t, sub).Kind, "no import exists, so none holds it")
		incident := tw.incidentsOf(t, incidents.OrphanUnplaced, "customer.unlinked:")[sub]
		require.Equal(t, "high", incident.Severity, "its item raises its incident")
		require.Nil(t, incident.ResolvedAt)

		tw.send(t, "checkout.session.completed", stripemock.Object{"id": "cs_link_bob", "object": "checkout.session", "mode": "subscription", "status": "complete",
			"customer": customer, "subscription": sub, "metadata": map[string]string{"user_id": tw.bob.ID}})
		completedOnce(t, tw.fleet, kindPlace, kindConverge)
		subs := tw.subscriptions(t, customerOf(tw.bob))
		require.Len(t, subs, 1, "the link lands it at once")
		require.True(t, tw.entitled(t, customerOf(tw.bob), "member:gold"))
		require.Empty(t, tw.orphans(t))
		require.NotNil(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "customer.unlinked:")[sub].ResolvedAt)
	})

	t.Run("OR-J15-S18/held-stripe-subscription-ends-only-on-resource-missing", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_gold", "Gold")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_gold", Product: "prod_gold", Amount: 1500, Interval: "month"})
		tw.mapStripe(t, tw.stripeProduct(t, "gold", "member:gold"), "stripe-gold", "price_gold")
		start := tw.clock.Now().Add(-time.Hour)
		customer := tw.stripe.AddCustomer(tw.alice.Email, "Alice", nil)
		sub := tw.stripe.AddSubscription(customer, "pm_alice", "price_gold", 1500, start, start.AddDate(0, 1, 0))
		tw.stripe.TagSubscription(sub, "user_id", tw.alice.ID, start)
		tw.invoicePaid(t, sub)
		completedOnce(t, tw.fleet, kindConverge)
		held := subscriptionOf(t, tw.importWorld, customerOf(tw.alice), sub)
		armDestructive(t, tw.authorityWorld, true)

		read := func(r *http.Request) bool {
			return r.Method == http.MethodGet && r.URL.Path == "/v1/subscriptions/"+sub
		}
		tw.stripe.Intercept(read, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return answer(r, http.StatusNotFound, `{"error":{"type":"invalid_request_error","message":"Unrecognized request URL (GET: /v1/subscriptions/`+sub+`)"}}`), nil
		})
		after := lastJob(t, tw.fleet, kindConverge)
		tw.send(t, "customer.subscription.updated", tw.stripe.Subscription(sub))
		job := failing(t, tw.fleet, after, kindConverge)
		require.Contains(t, job.Errors[len(job.Errors)-1].Error, "404")
		current, err := tw.alpha.Subscriptions().Get(t.Context(), held.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status, "a 404 that is not resource_missing ends nothing")
		require.True(t, tw.entitled(t, customerOf(tw.alice), "member:gold"))

		tw.stripe.ClearIntercepts()
		tw.stripe.Intercept(read, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return answer(r, http.StatusNotFound, `{"error":{"type":"invalid_request_error","code":"resource_missing","message":"No such subscription: '`+sub+`'"}}`), nil
		})
		jobs := settle(t, tw.fleet, kindConverge)
		require.Equal(t, rivertype.JobStateCompleted, jobs[len(jobs)-1].State, "%v", jobs[len(jobs)-1].Errors)
		current, err = tw.alpha.Subscriptions().Get(t.Context(), held.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionCanceled, current.Status, "resource_missing is Stripe's word that it is gone")
	})

	t.Run("OR-J15-S19/held-nmi-subscription-ends-only-on-its-tombstone", func(t *testing.T) {
		tw := newTrailWorld(t, "nmi")
		tw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		product, err := invoke[*billing.Product](t.Context(), tw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "gold", DisplayName: "Gold", Entitlements: []string{"member:gold"}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), tw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-gold", PSP: "nmi", PlanID: "gold"})
		require.NoError(t, err)
		vault := tw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		tw.ownVault(t, customerOf(tw.alice), vault)
		sub := tw.nmiSchedule(t, vault, "gold", "20.00")
		nmiNotice(t, tw.server.URL, "evt_adopt", "recurring.subscription.add", map[string]any{"subscription_id": sub})
		completedOnce(t, tw.fleet, kindConverge)
		awaitActive(t, tw, customerOf(tw.alice))
		held := subscriptionOf(t, tw.importWorld, customerOf(tw.alice), sub)
		armDestructive(t, tw.authorityWorld, true)

		read := func(r *http.Request) bool {
			return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/subscriptions/"+sub)
		}
		tw.nmi.Intercept(read, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return answer(r, http.StatusNotFound, `{"type":"notFound","error_code":"E_ROUTE_NOT_FOUND","message":"route not found"}`), nil
		})
		after := lastJob(t, tw.fleet, kindConverge)
		nmiNotice(t, tw.server.URL, "evt_misrouted", "recurring.subscription.update", map[string]any{"subscription_id": sub})
		job := failing(t, tw.fleet, after, kindConverge)
		require.Contains(t, job.Errors[len(job.Errors)-1].Error, "404")
		current, err := tw.alpha.Subscriptions().Get(t.Context(), held.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status, "E_ROUTE_NOT_FOUND ends nothing")
		require.True(t, tw.entitled(t, customerOf(tw.alice), "member:gold"))

		// NMI's E_NOT_FOUND says it never held the id under this key: no
		// evidence the schedule ended.
		tw.nmi.ClearIntercepts()
		tw.nmi.Intercept(read, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return answer(r, http.StatusNotFound, `{"type":"notFound","error_code":"E_NOT_FOUND","message":"not found"}`), nil
		})
		jobs := settle(t, tw.fleet, kindConverge)
		require.Equal(t, rivertype.JobStateCompleted, jobs[len(jobs)-1].State, "%v", jobs[len(jobs)-1].Errors)
		current, err = tw.alpha.Subscriptions().Get(t.Context(), held.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status, "E_NOT_FOUND ends nothing")
		require.True(t, tw.entitled(t, customerOf(tw.alice), "member:gold"))

		// The schedule's deletion tombstone is NMI's word that it is gone.
		tw.nmi.ClearIntercepts()
		tw.nmi.DeleteSchedule(sub)
		nmiNotice(t, tw.server.URL, "evt_deleted", "recurring.subscription.delete", map[string]any{"subscription_id": sub})
		eventually(t, func() bool {
			current, err := tw.alpha.Subscriptions().Get(t.Context(), held.ID)
			return err == nil && current.Status == billing.SubscriptionCanceled
		}, 20*time.Second, 20*time.Millisecond, "its tombstone ends it")
	})

	t.Run("OR-J15-S20/nmi-schedule-with-no-plan-raises-an-incident-and-keeps-no-orphan", func(t *testing.T) {
		tw := newTrailWorld(t, "nmi")
		staged := tw.nmiSchedule(t, tw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"}), "", "10.00")
		imp := tw.pulled(t, "nmi")
		require.Contains(t, tw.records(t, imp.ID), staged)
		nmiNotice(t, tw.server.URL, "evt_staged", "recurring.subscription.add", map[string]any{"subscription_id": staged})
		completedOnce(t, tw.fleet, kindConverge)
		require.Empty(t, tw.incidentsOf(t, incidents.OrphanUnattributed, ""), "the import lists the plan-less schedule it stages")

		later := tw.nmiSchedule(t, tw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "2222"}), "", "10.00")
		nmiNotice(t, tw.server.URL, "evt_later", "recurring.subscription.add", map[string]any{"subscription_id": later})
		completedOnce(t, tw.fleet, kindConverge)
		unattributed := tw.incidentsOf(t, incidents.OrphanUnattributed, "")
		require.Equal(t, 1, distinctIncidents(unattributed))
		incident := unattributed[later]
		require.Equal(t, "high", incident.Severity)
		require.Nil(t, incident.ResolvedAt)
		require.Equal(t, "plan_missing", incident.Subject)
		require.Equal(t, "plan_missing", incident.Evidence["reason"])
		require.Equal(t, "subscription:"+later, incident.ItemKey, "the incident names the schedule")
		require.NotNil(t, incident.Action, "the incident says what to do")
		require.Empty(t, tw.waiting(t), "no fix of a cause could place it")

		nmiNotice(t, tw.server.URL, "evt_later_again", "recurring.subscription.update", map[string]any{"subscription_id": later})
		completedOnce(t, tw.fleet, kindConverge)
		unattributed = tw.incidentsOf(t, incidents.OrphanUnattributed, "")
		require.Equal(t, 1, distinctIncidents(unattributed))
		require.Equal(t, incident.ID, unattributed[later].ID, "another event raises nothing new")

		tw.nmi.DeleteSchedule(later)
		nmiNotice(t, tw.server.URL, "evt_later_gone", "recurring.subscription.update", map[string]any{"subscription_id": later})
		completedOnce(t, tw.fleet, kindConverge)
		require.NotNil(t, tw.incidentsOf(t, incidents.OrphanUnattributed, "")[later].ResolvedAt, "a schedule gone at NMI settles it")
	})

	t.Run("OR-J15-S21/an-import-holds-what-it-stages-until-it-is-applied-fails-or-is-deleted", func(t *testing.T) {
		tw := newTrailWorld(t, "nmi")
		tw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		product, err := invoke[*billing.Product](t.Context(), tw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "gold", DisplayName: "Gold", Entitlements: []string{"member:gold"}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), tw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-gold", PSP: "nmi", PlanID: "gold"})
		require.NoError(t, err)
		refuseNMI(tw.nmi, "critical-import-key")
		tw.await(t, tw.started(t, "nmi").ID, billing.PSPImportFailed)
		tw.nmi.ClearIntercepts()

		sub := tw.nmiSchedule(t, tw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "2222"}), "gold", "20.00")
		nmiNotice(t, tw.server.URL, "evt_unowned", "recurring.subscription.add", map[string]any{"subscription_id": sub})
		completedOnce(t, tw.fleet, kindConverge)
		require.Equal(t, "customer.unlinked", tw.orphan(t, sub).Kind, "a failed import holds nothing")
		require.Nil(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "customer.unlinked:")[sub].ResolvedAt)

		// A pull that has not staged it holds nothing either: it stays an
		// orphan, and that pull failing changes nothing.
		arrived, refuse := make(chan struct{}), make(chan struct{})
		var once sync.Once
		tw.nmi.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/customers")
		},
			func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
				once.Do(func() { close(arrived) })
				select {
				case <-refuse:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				return answer(r, http.StatusUnauthorized, `{"type":"unauthorized","error_code":"E_UNAUTHORIZED","message":"unauthorized"}`), nil
			})
		pulling := tw.started(t, "nmi")
		select {
		case <-arrived:
		case <-time.After(30 * time.Second):
			t.Fatal("the pull never read the roster")
		}
		nmiNotice(t, tw.server.URL, "evt_while_pulling", "recurring.subscription.update", map[string]any{"subscription_id": sub})
		completedOnce(t, tw.fleet, kindConverge)
		require.Equal(t, "customer.unlinked", tw.orphan(t, sub).Kind, "a pull that staged nothing holds nothing")
		close(refuse)
		tw.await(t, pulling.ID, billing.PSPImportFailed)
		require.Equal(t, "customer.unlinked", tw.orphan(t, sub).Kind)

		// Its pull staging it unlanded, the import's review holds it: its
		// item leaves and the incident resolves.
		tw.nmi.ClearIntercepts()
		imp := tw.pulled(t, "nmi")
		require.Equal(t, billing.PSPImportUnmatched, tw.records(t, imp.ID)[sub].Status)
		nmiNotice(t, tw.server.URL, "evt_staged", "recurring.subscription.update", map[string]any{"subscription_id": sub})
		completedOnce(t, tw.fleet, kindConverge)
		require.NotContains(t, tw.orphans(t), sub, "its pull stages it unlanded")
		require.NotNil(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "customer.unlinked:")[sub].ResolvedAt)

		// Deleting the import hands what it staged to its orphans, from what
		// it staged, with no provider read.
		reads := len(tw.nmi.Calls())
		require.NoError(t, invokeErr(t.Context(), tw.api, "DeletePSPImport", imp.ID))
		o := tw.orphan(t, sub)
		require.Equal(t, "customer.unlinked", o.Kind, "the deleted import's staged subscription is an orphan again")
		require.Equal(t, imp.ID.UUID().String(), o.Evidence["import"])
		require.Nil(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "customer.unlinked:")[sub].ResolvedAt, "its incident opens again")
		require.Equal(t, reads, len(tw.nmi.Calls()), "handing over reads nothing at NMI")
	})
	t.Run("OR-J15-S130/stripe-catalog-events-keep-bindings-and-an-unmapped-price-true-from-a-live-read", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_gold", "Gold")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_gold", Product: "prod_gold", Amount: 1500, Interval: "month"})
		gold := tw.mapStripe(t, tw.stripeProduct(t, "gold", "member:gold"), "stripe-gold", "price_gold")
		require.False(t, gold.Provider.Retired)
		retired := func() bool {
			t.Helper()
			got, err := invoke[*billing.Price](t.Context(), tw.alpha, "GetPrice", gold.ID)
			require.NoError(t, err)
			return got.Provider.Retired
		}

		// A price Stripe creates, live and unmapped, raises its own record
		// with the terms a read of it states.
		tw.stripe.AddProduct("prod_new", "New")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_new", Product: "prod_new", Amount: 1200, Interval: "month"})
		tw.send(t, "price.created", stripemock.Object{"id": "price_new", "object": "price"})
		completedOnce(t, tw.fleet, kindObserve)
		o := tw.orphan(t, "price_new")
		require.Equal(t, "price.unmapped", o.Kind)
		terms, ok := o.Evidence["terms"].(map[string]any)
		require.True(t, ok, "its record keeps what the read saw: %+v", o.Evidence)
		require.Equal(t, "12.00", terms["amount"])
		require.Equal(t, "USD", terms["currency"])
		require.EqualValues(t, 1, terms["interval_months"])
		require.Equal(t, "prod_new", terms["product_ref"])

		// Stripe archives it: the read clears its record.
		tw.stripe.SetPriceActive("price_new", false)
		tw.send(t, "price.updated", stripemock.Object{"id": "price_new", "object": "price"})
		completedOnce(t, tw.fleet, kindObserve)
		require.NotContains(t, tw.orphans(t), "price_new")
		require.NotNil(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:")["price_new"].ResolvedAt)

		// The bound price's product archived, then restored: each event reads
		// the bound price and flags, then clears, its binding.
		reads := tw.stripe.Reads("/v1/prices/price_gold")
		tw.stripe.SetProductActive("prod_gold", false)
		tw.send(t, "product.updated", stripemock.Object{"id": "prod_gold", "object": "product"})
		completedOnce(t, tw.fleet, kindObserve)
		require.Equal(t, reads+1, tw.stripe.Reads("/v1/prices/price_gold"), "a product's event reads its bound price")
		require.True(t, retired())
		tw.stripe.SetProductActive("prod_gold", true)
		tw.send(t, "product.updated", stripemock.Object{"id": "prod_gold", "object": "product"})
		completedOnce(t, tw.fleet, kindObserve)
		require.False(t, retired())

		// The bound price archived flags it and raises nothing.
		tw.stripe.SetPriceActive("price_gold", false)
		tw.send(t, "price.updated", stripemock.Object{"id": "price_gold", "object": "price"})
		completedOnce(t, tw.fleet, kindObserve)
		require.True(t, retired())
		require.NotContains(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:"), "price_gold")
	})

	t.Run("OR-J15-S131/an-orphan-on-a-deleted-nmi-plan-maps-on-its-records-terms", func(t *testing.T) {
		tw := newTrailWorld(t, "nmi")
		tw.nmi.AddPlan(nmimock.Plan{ID: "bronze", Name: "Bronze", Amount: "5.00", Days: 30})
		vault := tw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "3333"})
		tw.ownVault(t, customerOf(tw.bob), vault)
		sub := tw.nmiSchedule(t, vault, "bronze", "5.00")
		nmiNotice(t, tw.server.URL, "evt_bronze", "recurring.subscription.add", map[string]any{"subscription_id": sub})
		completedOnce(t, tw.fleet, kindConverge)
		require.Equal(t, "price.unmapped", tw.orphan(t, sub).Kind)

		// NMI deletes the plan, which no import staged: mapping it takes the
		// terms the schedule stated, kept on its record, and lands it.
		tw.nmi.RemovePlan("bronze")
		product, err := invoke[*billing.Product](t.Context(), tw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "bronze", DisplayName: "Bronze", Entitlements: []string{"member:bronze"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), tw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-bronze", PSP: "nmi", PlanID: "bronze", Archived: true})
		require.NoError(t, err, "a plan gone from the gateway maps on what its orphan's schedule stated")
		require.Equal(t, decUSD(5_000_000), price.UnitAmount)
		require.Equal(t, 720, *price.BillingIntervalHours)
		completedOnce(t, tw.fleet, kindPlace, kindConverge)
		subs := tw.subscriptions(t, customerOf(tw.bob))
		require.Len(t, subs, 1)
		require.Equal(t, price.ID, *subs[0].PriceID)
		require.True(t, tw.entitled(t, customerOf(tw.bob), "member:bronze"))
		require.NotNil(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:")["bronze"].ResolvedAt)
	})

	t.Run("OR-J15-S132/a-stripe-price-made-since-the-pull-is-raised-whichever-event-its-read-follows", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_old", "Old")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_old", Product: "prod_old", Amount: 900, Interval: "month"})
		tw.clock.Advance(time.Minute)
		tw.pulled(t, "stripe")

		// A price made after the pull whose update arrives before its create:
		// the one read both coalesce into raises it.
		tw.stripe.AddProduct("prod_new", "New")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_new", Product: "prod_new", Amount: 1200, Interval: "month"})
		tw.send(t, "price.updated", stripemock.Object{"id": "price_new", "object": "price"})
		tw.send(t, "price.created", stripemock.Object{"id": "price_new", "object": "price"})
		require.Len(t, completedOnce(t, tw.fleet, kindObserve), 1, "both events coalesce into one read")
		require.Equal(t, "price.unmapped", tw.orphan(t, "price_new").Kind)

		// One the pull saw is the import's to list, even announced as created.
		tw.send(t, "price.created", stripemock.Object{"id": "price_old", "object": "price"})
		completedOnce(t, tw.fleet, kindObserve)
		require.NotContains(t, tw.orphans(t), "price_old")
		require.NotContains(t, tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:"), "price_old")
	})
}
