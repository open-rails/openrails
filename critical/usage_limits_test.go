//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/stretchr/testify/require"
)

// limitsCatalog declares independent allowances for two products.
const limitsCatalog = `schema_version: 1
meters:
  input-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum, group_by: {model: model}}
limits:
  five_hour:
    product: pro
    capacity: '1000'
    meter: input-tokens
    unit: usage_units
    reset: {kind: session, window_seconds: 18000}
    overrun: admit_while_positive
  weekly:
    product: pro
    capacity: '5000'
    meter: input-tokens
    unit: usage_units
    reset: {kind: fixed, window_seconds: 604800, anchor: first_use}
    overrun: admit_while_positive
  boost_weekly:
    product: boost
    capacity: '1500'
    meter: input-tokens
    unit: usage_units
    reset: {kind: fixed, window_seconds: 604800, anchor: first_use}
    overrun: admit_while_positive
products:
  pro: {display_name: Pro}
  boost: {display_name: Boost}
`

func applyLimits(t *testing.T, client *openrails.Client, document string) *billing.CatalogApplicationReceipt {
	t.Helper()
	app, err := catalog.ParseApplicationYAML([]byte(document))
	require.NoError(t, err)
	receipt, err := client.ApplyCatalog(t.Context(), app)
	require.NoError(t, err)
	return receipt
}

func limitProduct(t *testing.T, client *openrails.Client, key string) billing.ProductID {
	t.Helper()
	products, err := client.ListProducts(t.Context(), billing.ProductListParams{Keys: []string{key}})
	require.NoError(t, err)
	require.Len(t, products.Items, 1)
	return products.Items[0].ID
}

func grantLimitProduct(t *testing.T, client *openrails.Client, customer billing.CustomerID, key string, hours int) billing.ProductAccessGrant {
	t.Helper()
	granted, err := client.CreateProductAccess(t.Context(), uuid.NewString(), []billing.CreateProductAccessParams{{CustomerID: customer, ProductID: limitProduct(t, client, key), Hours: ptr(hours), Reason: billing.GrantReasonComp}})
	require.NoError(t, err)
	require.Len(t, granted, 1)
	return granted[0]
}

func customerLimit(t *testing.T, client *openrails.Client, customer billing.CustomerID, key string) billing.CustomerLimit {
	t.Helper()
	page, err := client.ListCustomerLimits(t.Context(), billing.CustomerLimitListParams{CustomerID: customer})
	require.NoError(t, err)
	require.Empty(t, page.Next, "one page holds every limit")
	for _, line := range page.Items {
		require.Equal(t, customer, line.CustomerID)
		if line.Limit == key {
			require.Equal(t, line.Capacity-line.Used-line.Held, line.Remaining)
			return line
		}
	}
	t.Fatalf("customer %s has no limit %q", customer, key)
	return billing.CustomerLimit{}
}

func mustLimits(t *testing.T, client *openrails.Client, customer billing.CustomerID) []billing.CustomerLimit {
	t.Helper()
	page, err := client.ListCustomerLimits(t.Context(), billing.CustomerLimitListParams{CustomerID: customer})
	require.NoError(t, err)
	return page.Items
}

func limitKeys(lines []billing.CustomerLimit) []string {
	out := []string{}
	for _, l := range lines {
		out = append(out, l.Limit)
	}
	return out
}

func requireCode(t *testing.T, err error, code billing.ErrorCode) *billing.StatusError {
	t.Helper()
	var failure *billing.StatusError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, code, failure.Code, failure.Message)
	return failure
}

func TestUsageLimits(t *testing.T) {
	t.Run("OR-J23-S07/limits-declare-apply-and-refuse-invalid-terms", func(t *testing.T) {
		a := newAuthorityWorld(t)
		receipt := applyLimits(t, a.alphaRemote, limitsCatalog)
		require.Empty(t, receipt.Conflicts)
		five, err := a.alphaRemote.GetLimit(t.Context(), "five_hour")
		require.NoError(t, err)
		require.Equal(t, "usage_units", five.Unit)
		require.Equal(t, catalog.LimitReset{Kind: catalog.ResetSession, WindowSeconds: 18000}, five.Reset)
		require.Equal(t, catalog.OverrunAdmitWhilePositive, five.Overrun)
		require.Equal(t, ptr("input-tokens"), five.Meter)
		require.Equal(t, "pro", five.ProductKey)
		require.Equal(t, limitProduct(t, a.alphaRemote, "pro"), five.ProductID)
		require.EqualValues(t, 1000, five.Capacity)
		weekly, err := a.alphaRemote.GetLimit(t.Context(), "weekly")
		require.NoError(t, err)
		require.Equal(t, "pro", weekly.ProductKey)
		require.EqualValues(t, 5000, weekly.Capacity)

		first, err := a.alpha.ListLimits(t.Context(), billing.PageRequest{Limit: 1})
		require.NoError(t, err)
		require.Len(t, first.Items, 1)
		require.Equal(t, "boost_weekly", first.Items[0].Key)
		require.NotEmpty(t, first.Next)
		second, err := a.alpha.ListLimits(t.Context(), billing.PageRequest{Limit: 1, Cursor: first.Next})
		require.NoError(t, err)
		require.Equal(t, "five_hour", second.Items[0].Key)

		dailyParams := billing.SetLimitParams{Product: "pro", Unit: "USD", Capacity: 100, Reset: catalog.LimitReset{Kind: catalog.ResetMonth}}
		daily, err := a.alpha.SetLimit(t.Context(), "daily", dailyParams)
		require.NoError(t, err)
		require.Equal(t, catalog.OverrunRequireEstimate, daily.Overrun)
		require.EqualValues(t, 1, daily.Revision)
		require.Nil(t, daily.Meter)
		dailyParams.ExpectedRevision = ptr(int64(0))
		_, err = a.alphaRemote.SetLimit(t.Context(), "daily", dailyParams)
		requireCode(t, err, billing.CodeRevisionMismatch)

		// A changed limit requires its current revision.
		edited, err := a.alphaRemote.SetLimit(t.Context(), "weekly", billing.SetLimitParams{Product: weekly.ProductKey, Meter: *weekly.Meter, Unit: weekly.Unit, Capacity: weekly.Capacity, Reset: weekly.Reset, Overrun: catalog.OverrunRequireEstimate, ExpectedRevision: &weekly.Revision})
		require.NoError(t, err)
		require.Greater(t, edited.Revision, weekly.Revision)
		changed := limitsCatalog + "  extra: {display_name: Extra}\n"
		conflict := applyLimits(t, a.alphaRemote, changed)
		require.Len(t, conflict.Conflicts, 1)
		require.Equal(t, billing.CatalogObjectLimit, conflict.Conflicts[0].Object)
		require.Equal(t, "weekly", conflict.Conflicts[0].Key)
		require.Nil(t, conflict.Conflicts[0].ExpectedRevision)
		require.Equal(t, edited.Revision, *conflict.Conflicts[0].CurrentRevision)
		kept, err := a.alphaRemote.GetLimit(t.Context(), "weekly")
		require.NoError(t, err)
		require.Equal(t, catalog.OverrunRequireEstimate, kept.Overrun)
		require.Equal(t, "pro", kept.ProductKey)
		limitProduct(t, a.alphaRemote, "extra")
		changed = strings.Replace(changed, "  weekly:\n", fmt.Sprintf("  weekly:\n    expected_revision: %d\n", edited.Revision), 1)
		reconciled := applyLimits(t, a.alphaRemote, changed)
		require.Empty(t, reconciled.Conflicts)
		kept, err = a.alphaRemote.GetLimit(t.Context(), "weekly")
		require.NoError(t, err)
		require.Equal(t, catalog.OverrunAdmitWhilePositive, kept.Overrun)

		for _, invalid := range []string{
			"schema_version: 1\nlimits:\n  balance: {unit: credits, reset: {kind: lifetime}}\n",
			"schema_version: 1\nlimits:\n  spend: {unit: USD, reset: {kind: lifetime}, counts: [{meter: input-tokens}]}\n",
			"schema_version: 1\nlimits:\n  tokens: {unit: requests, reset: {kind: lifetime}, counts: [{meter: input-tokens, per: -1}]}\n",
			"schema_version: 1\nlimits:\n  hourly: {unit: requests, reset: {kind: fixed, window_seconds: 3600}}\n",
			"schema_version: 1\nlimits:\n  forever: {unit: requests, reset: {kind: lifetime, window_seconds: 60}}\n",
			"schema_version: 1\nproducts:\n  pro: {limits: {weekly: \"-1\"}}\n",
		} {
			_, err := catalog.ParseApplicationYAML([]byte(invalid))
			require.Error(t, err, invalid)
		}
		for key, params := range map[string]billing.SetLimitParams{
			"balance":   {Product: "pro", Unit: "credits", Reset: catalog.LimitReset{Kind: catalog.ResetLifetime}},
			"spend":     {Product: "pro", Unit: "USD", Meter: "input-tokens", Reset: catalog.LimitReset{Kind: catalog.ResetLifetime}},
			"unmetered": {Product: "pro", Unit: "requests", Meter: "undeclared", Reset: catalog.LimitReset{Kind: catalog.ResetLifetime}},
			"negative":  {Product: "pro", Unit: "requests", Meter: "input-tokens", Capacity: -2, Reset: catalog.LimitReset{Kind: catalog.ResetLifetime}},
			"unbound":   {Product: "undeclared", Unit: "requests", Meter: "input-tokens", Reset: catalog.LimitReset{Kind: catalog.ResetWeek}},
			"shouting":  {Product: "pro", Unit: "Requests", Reset: catalog.LimitReset{Kind: catalog.ResetLifetime}},
		} {
			_, err := a.alphaRemote.SetLimit(t.Context(), key, params)
			require.ErrorIs(t, err, billing.ErrInvalid, key)
			_, err = a.alphaRemote.GetLimit(t.Context(), key)
			require.ErrorIs(t, err, billing.ErrNotFound, key)
		}
		document, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  ghost: {display_name: Ghost}\nlimits:\n  ghost_limit: {product: unknown, meter: input-tokens, capacity: 1, reset: {kind: week}}\n"))
		require.NoError(t, err)
		_, err = a.alphaRemote.ApplyCatalog(t.Context(), document)
		require.ErrorIs(t, err, billing.ErrInvalid)
		ghosts, err := a.alphaRemote.ListProducts(t.Context(), billing.ProductListParams{Keys: []string{"ghost"}})
		require.NoError(t, err)
		require.Empty(t, ghosts.Items)

		_, err = a.alphaRemote.GetLimit(t.Context(), "missing")
		requireCode(t, err, billing.CodeLimitNotFound)
		_, err = a.betaRemote.GetLimit(t.Context(), "five_hour")
		requireCode(t, err, billing.CodeLimitNotFound)
		foreign, err := a.betaRemote.ListLimits(t.Context(), billing.PageRequest{})
		require.NoError(t, err)
		require.Empty(t, foreign.Items, "another merchant's catalog declares none of them")
	})

	t.Run("OR-J23-S36/a-catalog-naming-an-unknown-limit-field-is-refused-and-applies-nothing", func(t *testing.T) {
		a := newAuthorityWorld(t)
		const document = "schema_version: 1\nmeters:\n  tokens: {event_type: chat, value_property: tokens, aggregation: sum}\nlimits:\n  weekly:\n    unit: usage_units\n    reset: {kind: lifetime}\n    rate_cards: [{meter: tokens, price: {model: per_unit, per_unit: {unit_amount: \"1\"}}}]\n"
		_, err := catalog.ParseApplicationYAML([]byte(document))
		require.ErrorContains(t, err, `unknown field "rate_cards"`)
		status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, json.RawMessage(`{"schema_version": 1,
			"meters": {"tokens": {"event_type": "chat", "value_property": "tokens", "aggregation": "sum"}},
			"limits": {"weekly": {"unit": "usage_units", "reset": {"kind": "lifetime"}, "rate_cards": [{"meter": "tokens", "price": {"model": "per_unit", "per_unit": {"unit_amount": "1"}}}]}}}`))
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `unknown field \"rate_cards\"`, "the refusal names the field")
		_, err = a.alphaRemote.GetLimit(t.Context(), "weekly")
		requireCode(t, err, billing.CodeLimitNotFound)
		meters, err := a.alphaRemote.ListMeters(t.Context(), billing.PageRequest{})
		require.NoError(t, err)
		require.Empty(t, meters.Items, "the refused document applied nothing")

		applyLimits(t, a.alphaRemote, strings.Replace(document, `rate_cards: [{meter: tokens, price: {model: per_unit, per_unit: {unit_amount: "1"}}}]`, "product: pro\n    capacity: 100\n    meter: tokens\nproducts:\n  pro: {display_name: Pro}", 1))
		weekly, err := a.alphaRemote.GetLimit(t.Context(), "weekly")
		require.NoError(t, err)
		require.Equal(t, ptr("tokens"), weekly.Meter)
	})

	t.Run("OR-J23-S08/live-products-each-give-their-own-allowance", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, limitsCatalog)
		customer := billing.CustomerID(uuid.New())
		none, err := w.alpha.ListCustomerLimits(t.Context(), billing.CustomerLimitListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, limitKeys(none.Items), "a customer no product or override gives capacity is subject to no limit")
		boosted := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, boosted, "boost", 24)
		only, err := w.alpha.ListCustomerLimits(t.Context(), billing.CustomerLimitListParams{CustomerID: boosted})
		require.NoError(t, err)
		require.Equal(t, []string{"boost_weekly"}, limitKeys(only.Items), "a customer is subject only to the limits it is granted")
		pro := grantLimitProduct(t, w.alpha, customer, "pro", 24*30)
		grantLimitProduct(t, w.alpha, customer, "boost", 24)
		page, err := w.alpha.ListCustomerLimits(t.Context(), billing.CustomerLimitListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Equal(t, []string{"boost_weekly", "five_hour", "weekly"}, limitKeys(page.Items), "every limit the customer is granted, by key")
		weekly := customerLimit(t, w.alpha, customer, "weekly")
		require.Equal(t, billing.CustomerLimit{CustomerID: customer, Limit: "weekly", Unit: "usage_units", Capacity: 5000, Remaining: 5000}, weekly,
			"a second product keeps its own allowance")
		require.EqualValues(t, 1000, customerLimit(t, w.alpha, customer, "five_hour").Capacity)
		w.clock.Advance(25 * time.Hour)
		require.EqualValues(t, 5000, customerLimit(t, w.alpha, customer, "weekly").Capacity, "a lapsed product gives nothing")
		require.NoError(t, w.alpha.RevokeProductAccess(t.Context(), pro.ID, billing.RevokeProductAccessParams{Reason: "plan ended"}))
		ended, err := w.alpha.ListCustomerLimits(t.Context(), billing.CustomerLimitListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, limitKeys(ended.Items), "a revoked product gives nothing, and leaves the customer subject to no limit")
		other := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, other, "boost", 24)
		require.EqualValues(t, 1500, customerLimit(t, w.alpha, other, "boost_weekly").Capacity, "capacity is per customer")
	})

	t.Run("OR-J23-S09/an-override-replaces-the-products-capacity", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, limitsCatalog)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, customer, "pro", 24*30)
		grantLimitProduct(t, w.alpha, customer, "boost", 24*30)
		require.EqualValues(t, 5000, customerLimit(t, w.alpha, customer, "weekly").Capacity)
		saved, err := w.alpha.UpdateCustomer(t.Context(), customer, billing.UpdateCustomerParams{Limits: []billing.LimitOverride{{Limit: "weekly", Capacity: 200}}})
		require.NoError(t, err)
		require.Equal(t, []billing.LimitOverride{{Limit: "weekly", Capacity: 200}}, saved.Settings.Limits)
		weekly := customerLimit(t, w.alpha, customer, "weekly")
		require.EqualValues(t, 200, weekly.Capacity, "an override replaces the product's allowance")
		require.EqualValues(t, 200, weekly.Remaining)
		require.EqualValues(t, 1000, customerLimit(t, w.alpha, customer, "five_hour").Capacity, "a limit with no override keeps its product's allowance")
		_, err = w.alpha.UpdateCustomer(t.Context(), customer, billing.UpdateCustomerParams{Limits: []billing.LimitOverride{{Limit: "weekly", Capacity: 0}}})
		require.NoError(t, err)
		require.Zero(t, customerLimit(t, w.alpha, customer, "weekly").Capacity, "an override of zero gives none")
		saved, err = w.alpha.UpdateCustomer(t.Context(), customer, billing.UpdateCustomerParams{Limits: []billing.LimitOverride{{Limit: "weekly", Inherit: true}}})
		require.NoError(t, err)
		require.Empty(t, saved.Settings.Limits)
		require.EqualValues(t, 5000, customerLimit(t, w.alpha, customer, "weekly").Capacity, "inherit restores the product's allowance")

		_, err = w.alpha.UpdateCustomer(t.Context(), customer, billing.UpdateCustomerParams{Limits: []billing.LimitOverride{{Limit: "undeclared", Capacity: 1}}})
		failure := requireCode(t, err, billing.CodeLimitNotFound)
		require.NotNil(t, failure.Param)
		require.Equal(t, "limits[0].limit", *failure.Param)
		for _, invalid := range [][]billing.LimitOverride{
			{{Limit: "balance", Capacity: 1}},
			{{Limit: "weekly", Capacity: -1}},
			{{Limit: "weekly", Inherit: true, Capacity: 5}},
			{{Limit: "weekly", Capacity: 1}, {Limit: "weekly", Capacity: 2}},
		} {
			_, err := w.alpha.UpdateCustomer(t.Context(), customer, billing.UpdateCustomerParams{Limits: invalid})
			require.ErrorIs(t, err, billing.ErrInvalid)
		}
		require.EqualValues(t, 5000, customerLimit(t, w.alpha, customer, "weekly").Capacity, "a refused change writes nothing")
	})

	t.Run("OR-J23-S10/an-adjustment-adds-to-the-current-window-only", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
limits:
  hourly:
    product: plan
    capacity: '100'
    meter: work
    unit: requests
    reset: {kind: fixed, window_seconds: 3600, anchor: first_use}
  session:
    product: plan
    capacity: '10'
    meter: work
    unit: requests
    reset: {kind: session, window_seconds: 600}
  ever:
    product: plan
    capacity: '1000'
    meter: work
    unit: requests
    reset: {kind: lifetime}
  burst:
    product: plan
    capacity: '5'
    meter: work
    unit: requests
    reset: {kind: rate, window_seconds: 60}
products:
  plan: {display_name: Plan}
`)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, customer, "plan", 24*30)
		require.Nil(t, customerLimit(t, w.alpha, customer, "hourly").WindowStartsAt, "no use, no window")
		opened := w.clock.Now().UTC().Truncate(time.Second)
		adjusted, err := w.alpha.AdjustCustomerLimit(t.Context(), customer, billing.AdjustCustomerLimitParams{Limit: "hourly", Amount: 50, SourceID: "adjust-1"})
		require.NoError(t, err)
		require.EqualValues(t, 150, adjusted.Capacity)
		require.EqualValues(t, 150, adjusted.Remaining)
		require.NotNil(t, adjusted.WindowStartsAt)
		require.True(t, opened.Equal(*adjusted.WindowStartsAt), "the adjustment opens the window: %s", adjusted.WindowStartsAt)
		require.True(t, opened.Add(time.Hour).Equal(*adjusted.ResetsAt))
		adjusted, err = w.alpha.AdjustCustomerLimit(t.Context(), customer, billing.AdjustCustomerLimitParams{Limit: "hourly", Amount: -20, SourceID: "adjust-2"})
		require.NoError(t, err)
		require.EqualValues(t, 130, adjusted.Capacity, "adjustments add up in the window")
		retried, err := w.alpha.AdjustCustomerLimit(t.Context(), customer, billing.AdjustCustomerLimitParams{Limit: "hourly", Amount: -20, SourceID: "adjust-2"})
		require.NoError(t, err)
		require.Equal(t, adjusted, retried, "a retry with the same source_id answers the line and adds nothing")
		_, err = w.alpha.AdjustCustomerLimit(t.Context(), customer, billing.AdjustCustomerLimitParams{Limit: "hourly", Amount: -25, SourceID: "adjust-2"})
		requireCode(t, err, billing.CodeIdempotencyKeyReused)
		_, err = w.alpha.AdjustCustomerLimit(t.Context(), customer, billing.AdjustCustomerLimitParams{Limit: "hourly", Amount: 5})
		require.ErrorIs(t, err, billing.ErrInvalid, "an adjustment names its source_id")
		require.EqualValues(t, 130, customerLimit(t, w.alpha, customer, "hourly").Capacity, "neither changed the window")
		w.clock.Advance(30 * time.Minute)
		require.Equal(t, *adjusted, customerLimit(t, w.alpha, customer, "hourly"), "the window keeps its adjustments")
		w.clock.Advance(31 * time.Minute)
		next := customerLimit(t, w.alpha, customer, "hourly")
		require.EqualValues(t, 100, next.Capacity, "the next window starts from the products' capacity")
		require.True(t, opened.Add(time.Hour).Equal(*next.WindowStartsAt), "fixed windows tile from the first: %s", next.WindowStartsAt)
		require.True(t, opened.Add(2*time.Hour).Equal(*next.ResetsAt))

		ever, err := w.alpha.AdjustCustomerLimit(t.Context(), customer, billing.AdjustCustomerLimitParams{Limit: "ever", Amount: 500, SourceID: "adjust-3"})
		require.NoError(t, err)
		require.EqualValues(t, 1500, ever.Capacity)
		require.Nil(t, ever.WindowStartsAt)
		require.Nil(t, ever.ResetsAt)
		session, err := w.alpha.AdjustCustomerLimit(t.Context(), customer, billing.AdjustCustomerLimitParams{Limit: "session", Amount: 5, SourceID: "adjust-4"})
		require.NoError(t, err)
		require.EqualValues(t, 15, session.Capacity)
		require.NotNil(t, session.WindowStartsAt, "an adjustment opens a session")
		w.clock.Advance(48 * time.Hour)
		require.EqualValues(t, 1500, customerLimit(t, w.alpha, customer, "ever").Capacity, "a lifetime limit has one window")
		ended := customerLimit(t, w.alpha, customer, "session")
		require.EqualValues(t, 10, ended.Capacity, "an ended session's adjustment ends with it")
		require.Nil(t, ended.WindowStartsAt)

		_, err = w.alpha.AdjustCustomerLimit(t.Context(), customer, billing.AdjustCustomerLimitParams{Limit: "burst", Amount: 5, SourceID: "adjust-5"})
		require.ErrorIs(t, err, billing.ErrInvalid, "a rate limit refills on its own")
		_, err = w.alpha.AdjustCustomerLimit(t.Context(), customer, billing.AdjustCustomerLimitParams{Limit: "hourly", Amount: 0, SourceID: "adjust-6"})
		require.ErrorIs(t, err, billing.ErrInvalid)
		_, err = w.alpha.AdjustCustomerLimit(t.Context(), customer, billing.AdjustCustomerLimitParams{Limit: "undeclared", Amount: 5, SourceID: "adjust-7"})
		requireCode(t, err, billing.CodeLimitNotFound)
		require.EqualValues(t, 5, customerLimit(t, w.alpha, customer, "burst").Capacity)
	})

	t.Run("OR-J23-S11/limit-reads-stay-within-their-merchant-and-customer", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyLimits(t, a.alphaRemote, limitsCatalog)
		applyLimits(t, a.betaRemote, "schema_version: 1\nlimits:\n  weekly: {product: basic, unit: USD, capacity: 7, reset: {kind: week}}\nproducts:\n  basic: {display_name: Basic}\n")
		alice, bob := billing.CustomerID(uuid.MustParse(a.alice.ID)), billing.CustomerID(uuid.MustParse(a.bob.ID))
		grantLimitProduct(t, a.alphaRemote, alice, "pro", 24*30)
		_, err := a.alphaRemote.AdjustCustomerLimit(t.Context(), alice, billing.AdjustCustomerLimitParams{Limit: "weekly", Amount: 100, SourceID: "adjust-8"})
		require.NoError(t, err)
		require.EqualValues(t, 5100, customerLimit(t, a.alphaRemote, alice, "weekly").Capacity)

		foreign, err := a.betaRemote.ListCustomerLimits(t.Context(), billing.CustomerLimitListParams{CustomerID: alice})
		require.NoError(t, err)
		require.Empty(t, foreign.Items, "another merchant's products and adjustments count nowhere else")
		grantLimitProduct(t, a.betaRemote, alice, "basic", 24*30)
		_, err = a.betaRemote.AdjustCustomerLimit(t.Context(), alice, billing.AdjustCustomerLimitParams{Limit: "weekly", Amount: 3, SourceID: "adjust-9"})
		require.NoError(t, err)
		require.Equal(t, []string{"weekly"}, limitKeys(mustLimits(t, a.betaRemote, alice)), "a merchant reads its own limits only")
		require.EqualValues(t, 10, customerLimit(t, a.betaRemote, alice, "weekly").Capacity)
		require.EqualValues(t, 5100, customerLimit(t, a.alphaRemote, alice, "weekly").Capacity)
		_, err = a.betaRemote.AdjustCustomerLimit(t.Context(), alice, billing.AdjustCustomerLimitParams{Limit: "five_hour", Amount: 3, SourceID: "adjust-10"})
		requireCode(t, err, billing.CodeLimitNotFound)
		require.Empty(t, mustLimits(t, a.alphaRemote, bob), "a customer's capacity is its own")

		reader, err := a.auth.CreateAPIKey(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.NewAPIKey{Name: "customer-reader", Role: a.reader})
		require.NoError(t, err)
		list := "/v1/app/limits?" + url.Values{"customer_id": {alice.String()}}.Encode()
		for _, check := range []struct {
			token  string
			status int
		}{{"", 401}, {a.aliceToken, 403}, {reader.Secret, 403}} {
			status, raw := a.request(t, http.MethodGet, list, check.token, nil)
			require.Equal(t, check.status, status, string(raw))
		}
		adjust := "/v1/admin/customers/" + alice.String() + "/limit-adjustments"
		for _, check := range []struct {
			token  string
			status int
		}{{"", 401}, {a.bobToken, 403}, {reader.Secret, 403}} {
			status, raw := a.request(t, http.MethodPost, adjust, check.token, billing.AdjustCustomerLimitParams{Limit: "weekly", Amount: 1000, SourceID: "adjust-11"})
			require.Equal(t, check.status, status, string(raw))
		}
		require.EqualValues(t, 5100, customerLimit(t, a.alphaRemote, alice, "weekly").Capacity, "a refused adjustment adds nothing")
	})

	t.Run("OR-J23-S12/a-customer-reads-its-own-limits", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyLimits(t, a.alphaRemote, limitsCatalog)
		alice, bob := billing.CustomerID(uuid.MustParse(a.alice.ID)), billing.CustomerID(uuid.MustParse(a.bob.ID))
		grantLimitProduct(t, a.alphaRemote, alice, "pro", 24*30)
		_, err := a.alphaRemote.AdjustCustomerLimit(t.Context(), alice, billing.AdjustCustomerLimitParams{Limit: "weekly", Amount: 250, SourceID: "adjust-12"})
		require.NoError(t, err)
		staff, err := a.alphaRemote.ListCustomerLimits(t.Context(), billing.CustomerLimitListParams{CustomerID: alice})
		require.NoError(t, err)

		status, raw := a.request(t, http.MethodGet, "/v1/me/limits", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var own billing.ListPage[billing.CustomerLimit]
		require.NoError(t, json.Unmarshal(raw, &own))
		require.Equal(t, staff.Items, own.Items, "the customer sees what staff see")
		require.Equal(t, []string{"five_hour", "weekly"}, limitKeys(own.Items))
		require.EqualValues(t, 5250, own.Items[1].Capacity)
		require.Contains(t, string(raw), `"capacity":"5250"`, "units travel as decimal strings")
		require.Contains(t, string(raw), `"next_cursor":null`)

		grantLimitProduct(t, a.alphaRemote, bob, "boost", 24*30)
		status, raw = a.request(t, http.MethodGet, "/v1/me/limits", a.bobToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var bobs billing.ListPage[billing.CustomerLimit]
		require.NoError(t, json.Unmarshal(raw, &bobs))
		require.Equal(t, []string{"boost_weekly"}, limitKeys(bobs.Items), "a customer reads the limits it is granted")
		for _, line := range bobs.Items {
			require.Equal(t, bob, line.CustomerID, "a customer reads only its own limits")
			require.EqualValues(t, 1500, line.Capacity)
		}
		status, raw = a.request(t, http.MethodGet, "/v1/me/limits", "", nil)
		require.Equal(t, http.StatusUnauthorized, status, string(raw))
	})
}

func TestCalendarProductLimits(t *testing.T) {
	t.Run("OR-J23-S51/calendar-product-allowances-keep-usage-on-upgrade-and-reset-at-the-admission-boundary", func(t *testing.T) {
		a := newAuthorityWorld(t)
		today := a.clock.Now().UTC().Truncate(24 * time.Hour)
		monday := today.AddDate(0, 0, (int(time.Monday)-int(today.Weekday())+7)%7)
		start := monday.Add(14*time.Hour + 100*time.Millisecond)
		advanceTo(a.world, start)
		applyLimits(t, a.alphaRemote, `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
products:
  free: {display_name: Free, tier_group: plans, tier_rank: 1}
  pro: {display_name: Pro, tier_group: plans, tier_rank: 2}
  proplus: {display_name: ProPlus, tier_group: plans, tier_rank: 3}
  metered: {display_name: Metered, prices: {work: {kind: metered, currency: USD, metered: {meter: work, pricing: {model: dynamic}}}}}
limits:
  free_month: {product: free, meter: work, unit: units, capacity: 100, reset: {kind: month}}
  pro_week: {product: pro, meter: work, unit: units, capacity: 60, reset: {kind: week}}
  proplus_week: {product: proplus, meter: work, unit: units, capacity: 100, reset: {kind: week}}
`)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, a.alphaRemote, customer, "free", 24*30)
		report := func(key string, units int64, admitted *time.Time) billing.LeaseUsage {
			return billing.LeaseUsage{N: 1, CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer,
				Currency: "USD", EventType: "work", Dimensions: map[string]int64{"units": units}, Amount: ptr(int64(0)),
				Source: "critical", SourceID: key, AdmittedAt: admitted}
		}
		settleUsage(t, a.alpha, newLease(), report("free-usage", 55, nil))
		free := customerLimit(t, a.alpha, customer, "free_month")
		require.EqualValues(t, 55, free.Used)
		require.Equal(t, ptr(time.Date(start.Year(), start.Month()+1, 1, 0, 0, 0, 0, time.UTC)), free.ResetsAt)

		grantLimitProduct(t, a.alphaRemote, customer, "pro", 24*30)
		// Settling usage opened the USD account, whose balance is also listed.
		require.Equal(t, []string{catalog.BalanceLimit, "pro_week"}, limitKeys(mustLimits(t, a.alpha, customer)))
		pro := customerLimit(t, a.alpha, customer, "pro_week")
		require.EqualValues(t, 55, pro.Used)
		require.EqualValues(t, 5, pro.Remaining)
		settleUsage(t, a.alpha, newLease(), report("finish-pro", 5, nil))
		require.Zero(t, customerLimit(t, a.alpha, customer, "pro_week").Remaining)
		grantLimitProduct(t, a.alphaRemote, customer, "proplus", 24*30)
		require.Equal(t, []string{catalog.BalanceLimit, "proplus_week"}, limitKeys(mustLimits(t, a.alpha, customer)))
		upgraded := customerLimit(t, a.alpha, customer, "proplus_week")
		require.EqualValues(t, 60, upgraded.Used)
		require.EqualValues(t, 40, upgraded.Remaining)
		require.Equal(t, ptr(monday.AddDate(0, 0, 7)), upgraded.ResetsAt)

		admitted := a.clock.Now()
		heldLease := newLease()
		syncLease(t, a.alpha, billing.SyncLeasesParams{LeaseID: heldLease, InFlight: []billing.InFlight{{CustomerID: customer, Limit: "proplus_week", Unit: "units", Amount: 9}}})
		a.clock.Advance(10 * time.Microsecond)
		resetAt := a.clock.Now()
		path := "/v1/admin/customers/" + customer.String() + "/limit-resets"
		params := billing.ResetCustomerLimitParams{Limit: "proplus_week", SourceID: "new-allowance"}
		reset := func() billing.CustomerLimit {
			status, raw := a.request(t, http.MethodPost, path, a.alphaKey.Secret, params)
			require.Equal(t, http.StatusOK, status, string(raw))
			var result billing.CustomerLimit
			require.NoError(t, json.Unmarshal(raw, &result))
			return result
		}
		fresh := reset()
		require.Equal(t, ptr(resetAt), fresh.WindowStartsAt)
		require.Equal(t, upgraded.ResetsAt, fresh.ResetsAt)
		require.Zero(t, fresh.Used)
		require.EqualValues(t, 9, fresh.Held)
		require.EqualValues(t, 91, fresh.Remaining)

		// This capture belongs to the previous boundary even though the reset
		// and its admission occurred in the same second.
		settleUsage(t, a.alpha, heldLease, report("capture-old-hold", 9, &admitted))
		require.Zero(t, customerLimit(t, a.alpha, customer, "proplus_week").Used)
		a.clock.Advance(time.Second)
		settleUsage(t, a.alpha, newLease(), report("after-reset", 8, nil))
		replayed := reset()
		require.Equal(t, fresh.WindowStartsAt, replayed.WindowStartsAt)
		require.EqualValues(t, 8, replayed.Used)
		require.Zero(t, replayed.Held)
		require.EqualValues(t, 77, storeCount(t, a.world, "SELECT toUInt64(sum(quantity)) FROM {db}.usage_history WHERE merchant_id = {m}"))
	})
}
