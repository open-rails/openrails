//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchantdocs"
)

// Trust lives outside OpenRails: it earns no tier from what a customer paid.
// The merchant declares each currency's credit and collection terms and its
// abuse limits; a trust system reads what customers paid and sets each
// customer's own terms, limits and usage suspension, every change recorded
// with who made it and why. What customers buy stays in the catalog, with
// no customer's own amount.
func TestTrustOutside(t *testing.T) {
	t.Run("OR-J23-S158/a-document-naming-trust-tiers-is-refused-as-removed", trustTiersRemoved)
	t.Run("OR-J23-S159/a-customers-payment-summary-is-what-it-paid-net-of-refunds-and-chargebacks", paymentSummaries)
	t.Run("OR-J23-S127/a-document-naming-failed-usage-windows-is-refused-as-removed", failedUsageWindowsRemoved)
	t.Run("OR-J23-S160/a-document-naming-a-billing-policy-or-arrears-grace-is-refused-as-removed", billingPolicyRemoved)
	t.Run("OR-J23-S161/a-customers-own-collection-threshold-collects-its-arrears-and-its-changes-say-who-and-why", ownCollectionThreshold)
	t.Run("OR-J23-S162/a-suspended-customers-usage-is-refused-and-nothing-else-changes", usageSuspended)
	t.Run("OR-J23-S163/a-merchant-limit-refuses-past-its-amount-and-a-customers-own-amount-moves-it", merchantLimits)
	t.Run("OR-J23-S164/a-limit-counts-a-declared-meter-a-day-at-most-and-catalog-allowances-take-no-own-amount", limitDeclarations)
}

// refusedBecause is why alpha's merchant document is not served.
func refusedBecause(t *testing.T, a *authorityWorld) string {
	t.Helper()
	var reason string
	for _, f := range incidentsOf(t, a.alphaRemote, incidents.ConfigInvalid, merchantdocs.RefusedDocument, "") {
		if f.Subject == merchantdocs.RefusedDocument+"merchant" && f.Action != nil {
			reason = *f.Action
		}
	}
	return reason
}

// customerChanges are the customer's recorded changes, newest first.
func customerChanges(t *testing.T, a *authorityWorld, customer billing.CustomerID) []billing.LogEntry {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/admin/customers/"+customer.String()+"/changes", a.alphaKey.Secret, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var page billing.ListPage[billing.LogEntry]
	require.NoError(t, json.Unmarshal(raw, &page))
	return page.Items
}

// changedFields are an entry's fields, each {before, after}.
func changedFields(t *testing.T, e billing.LogEntry) map[string]map[string]any {
	t.Helper()
	var payload struct {
		Fields map[string]map[string]any `json:"fields"`
	}
	require.NoError(t, json.Unmarshal(e.Changes, &payload))
	return payload.Fields
}

// Trust tiers are gone: a merchant document or catalog naming them is
// refused rather than loaded without the limits it declares.
func trustTiersRemoved(t *testing.T) {
	_, _, err := openrails.ParseMerchantDocument([]byte("slug: shop\ndisplay_name: Shop\ntrust_tiers: [{name: builder, requirements: [{net_paid_amount: 5 USD}]}]\n"))
	require.ErrorContains(t, err, "removed: OpenRails has no trust tiers")
	for _, document := range []string{
		"schema_version: 1\ntier_entitlements: {builder: [perks]}\n",
		"schema_version: 1\nmeters:\n  calls: {event_type: call, aggregation: count}\nallowances:\n  calls: {meter: calls, amount: \"1\", levels: [{tier: builder, amount: \"9\"}]}\n",
	} {
		_, err := catalog.ParseApplicationYAML([]byte(document))
		require.ErrorContains(t, err, "trust tiers are gone", document)
	}

	a, _ := newPSPWorld(t)
	status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, json.RawMessage(`{"schema_version": 1, "tier_entitlements": {"builder": ["perks"]}}`))
	require.Equal(t, http.StatusBadRequest, status, string(raw))
	require.Contains(t, string(raw), "trust tiers are gone")
	status, raw = a.request(t, http.MethodPatch, "/v1/admin/customers/"+uuid.NewString(), a.alphaKey.Secret, map[string]any{"trust_levels": []any{map[string]any{"currency": "USD", "trust_level": "builder"}}})
	require.Equal(t, http.StatusBadRequest, status, string(raw))
	require.Contains(t, string(raw), "trust_levels")

	// In Vault too: the document is refused, the previous revision serving.
	servedMerchantDoc(t, a)
	editVaultDoc(t, a, "merchant", func(doc map[string]any) {
		doc["trust_tiers"] = []any{map[string]any{"name": "builder", "requirements": []any{map[string]any{"net_paid_amount": "5 USD"}}}}
	})
	eventuallyRefused(t, a, "merchant")
	require.Contains(t, refusedBecause(t, a), "trust_tiers: removed: OpenRails has no trust tiers")
}

// Alice pays $10 twice and Bob $10 twice; one of Alice's is charged back
// and one of Bob's refunded. Each has paid $10 net since its first payment;
// a customer who never paid has no summary.
func paymentSummaries(t *testing.T) {
	s := newSales(t)
	alice, bob := billing.CustomerID(uuid.MustParse(s.a.alice.ID)), billing.CustomerID(uuid.MustParse(s.a.bob.ID))
	summary := func(customer billing.CustomerID) []billing.CustomerPaymentSummary {
		t.Helper()
		c, err := s.a.alpha.Customers().Get(t.Context(), customer)
		require.NoError(t, err)
		return c.PaymentSummaries
	}
	requirePaid := func(customer billing.CustomerID, net int64, first billing.Payment) {
		t.Helper()
		got := summary(customer)
		require.Len(t, got, 1)
		require.Equal(t, catalog.Currency("USD"), got[0].Currency)
		require.EqualValues(t, net, got[0].NetPaidAmount)
		require.NotNil(t, got[0].FirstPaidAt)
		sameInstant(t, first.CreatedAt, *got[0].FirstPaidAt, "the first settled payment")
	}

	first := s.buy(t, "summary-alice-1")
	charged := s.buy(t, "summary-alice-2")
	bobFirst := s.buyAs(t, s.a.bobToken, "summary-bob-1")
	refunded := s.buyAs(t, s.a.bobToken, "summary-bob-2")
	requirePaid(alice, amount("20 USD"), first)
	requirePaid(bob, amount("20 USD"), bobFirst)

	s.chargeback(t, charged.ID, "dp_summary")
	requirePaid(alice, amount("10 USD"), first)
	_, err := s.a.alpha.Payments().Refund(t.Context(), "summary-refund", refunded.ID, billing.RefundPaymentParams{Full: true, RefundReason: billing.RefundRequestedByCustomer})
	require.NoError(t, err)
	requirePaid(bob, amount("10 USD"), bobFirst)

	never := billing.CustomerID(uuid.New())
	require.NoError(t, s.a.alpha.Customers().Ensure(t.Context(), []billing.CustomerID{never}))
	require.Empty(t, summary(never))
}

// Failed usage's grace windows and delegated invokers' cutoffs are gone: a
// document naming them is refused rather than loaded without the abuse
// limits it declares.
func failedUsageWindowsRemoved(t *testing.T) {
	for key, refusal := range map[string]string{
		"delegated_invoker_wasted_spend_limits: [{key: burst, window_seconds: 900, limit: 5 USD}]":           "delegated_invoker_wasted_spend_limits: removed: OpenRails no longer bills failed usage",
		"billing_policy: {bad_spend_windows: [{key: hour, window_seconds: 3600, limit: 1 USD}]}":             "billing_policy: removed",
		"billing_policy: {levels: [{entitlement: t, bad_spend_windows: [], outstanding_cap_amount: 5 USD}]}": "billing_policy: removed",
	} {
		_, _, err := openrails.ParseMerchantDocument([]byte("slug: shop\ndisplay_name: Shop\n" + key + "\n"))
		require.ErrorContains(t, err, refusal, key)
	}

	// In Vault too: the document is refused, the previous revision serving.
	v, _ := newPSPWorld(t)
	servedMerchantDoc(t, v)
	editVaultDoc(t, v, "merchant", func(doc map[string]any) {
		doc["delegated_invoker_wasted_spend_limits"] = []any{map[string]any{"key": "burst", "window_seconds": 900, "limit": "5 USD"}}
	})
	eventuallyRefused(t, v, "merchant")
	require.Contains(t, refusedBecause(t, v), "delegated_invoker_wasted_spend_limits: removed: OpenRails no longer bills failed usage")
}

// A billing policy's terms are each currency's usage terms now, with no
// levels: a document naming a billing policy, or the merchant-wide arrears
// grace, is refused, in a file, in Vault and over the API.
func billingPolicyRemoved(t *testing.T) {
	for _, key := range []string{
		"billing_policy: {outstanding_cap_amount: 20 USD}",
		"billing_policies: [{name: starter}]",
		"billing_policy_bindings: [{policy: starter}]",
		"arrears_grace_days: 7",
	} {
		_, _, err := openrails.ParseMerchantDocument([]byte("slug: shop\ndisplay_name: Shop\n" + key + "\n"))
		require.ErrorContains(t, err, ": removed: ", key)
	}
	_, _, err := openrails.ParseMerchantDocument([]byte("slug: shop\ndisplay_name: Shop\nbilling_policy: {outstanding_cap_amount: 20 USD}\n"))
	require.ErrorContains(t, err, "usage_billing.currencies sets each currency's credit_limit, collection_threshold, delinquency_grace_days and delinquency_floor")

	a, _ := newPSPWorld(t)
	status, raw := a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{"billing_policy": map[string]any{"outstanding_cap_amount": "20000000"}})
	require.Equal(t, http.StatusBadRequest, status, string(raw))
	require.Contains(t, string(raw), "billing_policy")

	servedMerchantDoc(t, a)
	editVaultDoc(t, a, "merchant", func(doc map[string]any) { doc["arrears_grace_days"] = 7 })
	eventuallyRefused(t, a, "merchant")
	require.Contains(t, refusedBecause(t, a), "arrears_grace_days: removed")
}

// The merchant collects dollar arrears at its $30 credit line. A trust
// system sets Alice's own $10 threshold, for a reason: her $20 of usage is
// invoiced and collected at once. Her changes say who set it and why; null
// gives her the merchant's again, and a change without a reason is refused.
func ownCollectionThreshold(t *testing.T) {
	a, _, customer := usageBillingWorld(t, false)
	threshold := func(reason string, value catalog.Field[int64]) error {
		_, err := a.alphaRemote.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{Reason: reason,
			UsageBilling: []billing.UsageBillingAccountUpdate{{Currency: "USD", CollectionThreshold: value}}})
		return err
	}
	require.Equal(t, "reason", *requireCode(t, threshold("", catalog.Value(amount("10 USD"))), billing.CodeInvalidParam).Param)
	require.NoError(t, threshold("pays on time", catalog.Value(amount("10 USD"))))

	oneUsage(t, a.alpha, usageInput(customer, "own-threshold-work", 2))
	a.clock.Advance(time.Second)
	fleet := startFleet(t, a.world)
	runUsageDue(t, fleet)
	eventually(t, func() bool {
		rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		return err == nil && len(rows.Items) == 1 && rows.Items[0].Status == billing.InvoicePaid
	}, 15*time.Second, 20*time.Millisecond, "her own threshold collects")
	require.EqualValues(t, amount("20 USD"), oneUsageInvoice(t, a, customer).Total)

	c, err := a.alpha.Customers().Get(t.Context(), customer)
	require.NoError(t, err)
	require.Len(t, c.Settings.UsageBilling, 1)
	require.Equal(t, ptr(amount("10 USD")), c.Settings.UsageBilling[0].CollectionThreshold)
	changes := customerChanges(t, a, customer)
	require.Len(t, changes, 1)
	require.Equal(t, ptr("pays on time"), changes[0].Reason)
	require.Contains(t, string(changes[0].Actor), "staff:", "the application that set it")
	require.Equal(t, map[string]any{"after": "10000000"}, changedFields(t, changes[0])["usage_billing.USD.collection_threshold"])

	require.NoError(t, threshold("back to the merchant's", catalog.Null[int64]()))
	c, err = a.alpha.Customers().Get(t.Context(), customer)
	require.NoError(t, err)
	require.Nil(t, c.Settings.UsageBilling[0].CollectionThreshold)
	changes = customerChanges(t, a, customer)
	require.Len(t, changes, 2)
	require.Equal(t, map[string]any{"before": "10000000"}, changedFields(t, changes[0])["usage_billing.USD.collection_threshold"])
}

// A trust system suspends Alice's usage: a gate's view refuses her
// usage_suspended and an exact consumption takes nothing, while her card,
// her credit line and her access stay as they were. Lifting it admits her
// again, and both changes are recorded with their reasons.
func usageSuspended(t *testing.T) {
	a, _, customer := usageBillingWorld(t, true)
	applyAllowances(t, a.alpha, "schema_version: 1\nmeters:\n  votes: {event_type: vote, aggregation: count}\nallowances:\n  votes: {meter: votes, amount: \"10\", usage_period: {interval: \"1 week\"}}\n")
	holdEntitlementProduct(t, a.alpha, customer, "member")
	suspend := func(on bool, reason string) error {
		_, err := a.alphaRemote.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{UsageSuspended: &on, Reason: reason})
		return err
	}
	refusal := func() *billing.Refusal {
		t.Helper()
		out := syncUsage(t, a.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{computeView(customer)}})
		return out.AllowanceSets[0].Refusal
	}
	before, err := a.alpha.Customers().Get(t.Context(), customer)
	require.NoError(t, err)
	require.Nil(t, refusal())

	require.Equal(t, "reason", *requireCode(t, suspend(true, ""), billing.CodeInvalidParam).Param)
	require.NoError(t, suspend(true, "card testing from her account"))
	require.Equal(t, billing.DenyUsageSuspended, refusal().DenyCode)
	consumed := consumeOne(t, a.alpha, customer, "suspended-vote", "vote")
	require.Equal(t, billing.DenyUsageSuspended, consumed.Refusal.DenyCode)
	require.Zero(t, customerAllowance(t, a.alpha, customer, "votes").Used, "nothing was taken")

	after, err := a.alpha.Customers().Get(t.Context(), customer)
	require.NoError(t, err)
	require.NotNil(t, after.Settings.UsageSuspension)
	require.Equal(t, "card testing from her account", after.Settings.UsageSuspension.Reason)
	require.Equal(t, before.DefaultPaymentMethodID, after.DefaultPaymentMethodID, "her card stays")
	require.Equal(t, before.Settings.CreditLimits, after.Settings.CreditLimits, "her credit line stays")
	held, err := a.alpha.Access().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"member"}})
	require.NoError(t, err)
	require.True(t, held.Entitlements["member"], "her access stays")

	require.NoError(t, suspend(false, "cleared by review"))
	require.Nil(t, refusal())
	require.Nil(t, consumeOne(t, a.alpha, customer, "admitted-vote", "vote").Refusal)
	changes := customerChanges(t, a, customer)
	require.Len(t, changes, 2)
	require.Equal(t, ptr("cleared by review"), changes[0].Reason)
	require.Equal(t, ptr("card testing from her account"), changes[1].Reason)
}

// holdEntitlementProduct grants the customer a product granting key.
func holdEntitlementProduct(t *testing.T, c *openrails.Client, customer billing.CustomerID, key string) {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), c, "CreateProduct", billing.CreateProductParams{Key: "holds-" + key, DisplayName: key, Entitlements: []string{key}})
	require.NoError(t, err)
	_, err = c.Access().Grant(t.Context(), "holds-"+key, []billing.CreateProductAccessParams{{CustomerID: customer, ProductID: product.ID, Hours: ptr(24 * 30), Reason: billing.GrantReasonComp}})
	require.NoError(t, err)
}

// The merchant holds every customer to two API calls a minute. A third is
// refused, naming the limit. A trust system raises Alice's to five, for a
// reason: three more are admitted and the sixth refused, and her lines show
// her own amount. Inherit gives her the merchant's two again.
func merchantLimits(t *testing.T) {
	w := newWorld(t, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.Limits = map[string]billing.Limit{"calls-per-minute": {Meter: "api-calls", Amount: "2", UsagePeriod: billing.LimitPeriod{Interval: "1 minute"}}}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	applyAllowances(t, w.alpha, "schema_version: 1\nmeters:\n  api-calls: {event_type: api-call, aggregation: count}\n")
	startOfMinute(w)
	customer := billing.CustomerID(uuid.New())
	limit := "limit:calls-per-minute"
	call := func(key string) *billing.Refusal {
		t.Helper()
		return consumeOne(t, w.alpha, customer, key, "api-call").Refusal
	}
	require.Nil(t, call("call-1"))
	require.Nil(t, call("call-2"))
	refused := call("call-3")
	require.NotNil(t, refused)
	require.Equal(t, billing.DenyAllowanceExhausted, refused.DenyCode)
	require.Equal(t, &limit, refused.Allowance)

	own := func(update billing.CustomerLimitUpdate) error {
		_, err := w.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{Reason: "verified business", Limits: []billing.CustomerLimitUpdate{update}})
		return err
	}
	require.NoError(t, own(billing.CustomerLimitUpdate{Key: "calls-per-minute", Amount: "5"}))
	for _, key := range []string{"call-4", "call-5", "call-6"} {
		require.Nil(t, call(key), key)
	}
	require.Equal(t, &limit, call("call-7").Allowance)
	line := customerAllowance(t, w.alpha, customer, limit)
	require.EqualValues(t, qty("5"), line.Capacity)
	require.EqualValues(t, qty("5"), line.Used)
	c, err := w.alpha.Customers().Get(t.Context(), customer)
	require.NoError(t, err)
	require.Equal(t, []billing.CustomerLimit{{Key: "calls-per-minute", Amount: "5"}}, c.Settings.Limits)

	require.NoError(t, own(billing.CustomerLimitUpdate{Key: "calls-per-minute", Inherit: true}))
	require.EqualValues(t, qty("2"), customerAllowance(t, w.alpha, customer, limit).Capacity, "the merchant's again")
	c, err = w.alpha.Customers().Get(t.Context(), customer)
	require.NoError(t, err)
	require.Empty(t, c.Settings.Limits)
}

// startOfMinute moves the clock to a second into the next UTC minute.
func startOfMinute(w *world) {
	w.clock.advanceTo(w.clock.Now().UTC().Truncate(time.Minute).Add(time.Minute + time.Second))
}

// A limit names a meter the catalog declares, or rated-spend, and counts a
// meter per window of at most a day: one on an undeclared meter, over a
// week, or in a declared unit is refused, and the configuration reads back
// the limits it keeps. A customer's own amount names one of the merchant's
// limits: a catalog allowance takes none.
func limitDeclarations(t *testing.T) {
	a, _ := newPSPWorld(t)
	applyAllowances(t, a.alpha, "schema_version: 1\nmeters:\n  api-calls: {event_type: api-call, aggregation: count}\nallowances:\n  votes: {meter: api-calls, amount: \"10\", usage_period: {interval: \"1 week\"}}\n")
	configure := func(limits map[string]any) (int, string) {
		t.Helper()
		status, raw := a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{"limits": limits})
		return status, string(raw)
	}
	for limit, refusal := range map[string]map[string]any{
		"which the catalog does not declare": {"meter": "uploads", "amount": "10", "usage_period": map[string]any{"interval": "1 minute"}},
		"per window of at most a day":        {"meter": "api-calls", "amount": "10", "usage_period": map[string]any{"interval": "1 week"}},
		"a limit counts its meter's units":   {"meter": "api-calls", "amount": "10 CREDITS", "usage_period": map[string]any{"interval": "1 hour"}},
	} {
		status, raw := configure(map[string]any{"bad": refusal})
		require.Equal(t, http.StatusBadRequest, status, raw)
		require.Contains(t, raw, limit)
	}
	status, raw := configure(map[string]any{
		"calls-per-hour": map[string]any{"meter": "api-calls", "amount": "1000", "usage_period": map[string]any{"interval": "1 hour"}},
		"daily-spend":    map[string]any{"meter": "rated-spend", "amount": "50 USD", "usage_period": map[string]any{"interval": "1 day", "kind": "rolling"}},
	})
	require.Equal(t, http.StatusOK, status, raw)
	limits := merchantConfigState(t, a)["limits"].(map[string]any)
	require.Equal(t, "1000", limits["calls-per-hour"].(map[string]any)["amount"])
	require.Equal(t, "50 USD", limits["daily-spend"].(map[string]any)["amount"])

	customer := billing.CustomerID(uuid.New())
	for _, update := range []billing.CustomerLimitUpdate{{Key: "votes", Amount: "50"}, {Key: "unknown", Amount: "50"}} {
		_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{Reason: "raise", Limits: []billing.CustomerLimitUpdate{update}})
		refusal := requireCode(t, err, billing.CodeInvalidParam)
		require.Equal(t, "limits[0].key", *refusal.Param)
		require.Contains(t, refusal.Message, "never a catalog allowance")
	}
	_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{Reason: "raise", Limits: []billing.CustomerLimitUpdate{{Key: "daily-spend", Amount: "80"}}})
	require.Equal(t, "limits[0].amount", *requireCode(t, err, billing.CodeInvalidParam).Param, "spend is capped in dollars")
}
