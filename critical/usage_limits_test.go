//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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

// limitsCatalog declares limits two products grant: pro a session and a
// weekly window, boost a smaller weekly one on the same meter and window.
const limitsCatalog = `schema_version: 1
meters:
  input-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum, group_by: {model: model}}
limits:
  five_hour:
    capacity: '1000'
    meter: input-tokens
    unit: usage_units
    reset: {kind: session, window_seconds: 18000}
    overrun: admit_while_positive
  weekly:
    capacity: '5000'
    meter: input-tokens
    unit: usage_units
    reset: {kind: fixed, window_seconds: 604800, anchor: first_use}
    overrun: admit_while_positive
  boost_weekly:
    capacity: '1500'
    meter: input-tokens
    unit: usage_units
    reset: {kind: fixed, window_seconds: 604800, anchor: first_use}
    overrun: admit_while_positive
products:
  pro: {display_name: Pro, entitlements: [five_hour, weekly]}
  boost: {display_name: Boost, entitlements: [boost_weekly]}
`

func applyLimits(t *testing.T, client *openrails.Client, document string) *billing.CatalogApplicationReceipt {
	t.Helper()
	app, err := catalog.ParseApplicationYAML([]byte(document))
	require.NoError(t, err)
	receipt, err := client.Catalog().Apply(t.Context(), app)
	require.NoError(t, err)
	return receipt
}

func limitProduct(t *testing.T, client *openrails.Client, key string) billing.ProductID {
	t.Helper()
	products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), client, "ListProducts", billing.ProductListParams{Keys: []string{key}})
	require.NoError(t, err)
	require.Len(t, products.Items, 1)
	return products.Items[0].ID
}

func grantLimitProduct(t *testing.T, client *openrails.Client, customer billing.CustomerID, key string, hours int) billing.ProductAccessGrant {
	t.Helper()
	granted, err := client.Access().Grant(t.Context(), uuid.NewString(), []billing.CreateProductAccessParams{{CustomerID: customer, ProductID: limitProduct(t, client, key), Hours: ptr(hours), Reason: billing.GrantReasonComp}})
	require.NoError(t, err)
	require.Len(t, granted, 1)
	return granted[0]
}

func customerLimit(t *testing.T, client *openrails.Client, customer billing.CustomerID, key string) billing.CustomerLimit {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.CustomerLimit]](t.Context(), client, "ListCustomerLimits", billing.CustomerLimitListParams{CustomerID: customer})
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

func setProductQuotaCapacity(t *testing.T, client *openrails.Client, key string, capacity int64) {
	t.Helper()
	prior, err := invoke[*billing.Limit](t.Context(), client, "GetLimit", key)
	require.NoError(t, err)
	params := billing.SetLimitParams{
		Unit: prior.Unit, Capacity: capacity, Reset: prior.Reset,
		Overrun: prior.Overrun, ExpectedRevision: &prior.Revision,
	}
	params.Meter = prior.Meter
	_, err = invoke[*billing.Limit](t.Context(), client, "SetLimit", key, params)
	require.NoError(t, err)
}

func mustLimits(t *testing.T, client *openrails.Client, customer billing.CustomerID) []billing.CustomerLimit {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.CustomerLimit]](t.Context(), client, "ListCustomerLimits", billing.CustomerLimitListParams{CustomerID: customer})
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
		five, err := invoke[*billing.Limit](t.Context(), a.alphaRemote, "GetLimit", "five_hour")
		require.NoError(t, err)
		require.Equal(t, "usage_units", five.Unit)
		require.Equal(t, catalog.LimitReset{Kind: catalog.ResetSession, WindowSeconds: 18000}, five.Reset)
		require.Equal(t, catalog.OverrunAdmitWhilePositive, five.Overrun)
		require.Equal(t, "input-tokens", five.Meter)
		require.EqualValues(t, 1000, five.Capacity)
		weekly, err := invoke[*billing.Limit](t.Context(), a.alphaRemote, "GetLimit", "weekly")
		require.NoError(t, err)
		require.EqualValues(t, 5000, weekly.Capacity)

		first, err := invoke[*billing.ListPage[billing.Limit]](t.Context(), a.alpha, "ListLimits", billing.PageRequest{Limit: 1})
		require.NoError(t, err)
		require.Len(t, first.Items, 1)
		require.Equal(t, "boost_weekly", first.Items[0].Key)
		require.NotEmpty(t, first.Next)
		second, err := invoke[*billing.ListPage[billing.Limit]](t.Context(), a.alpha, "ListLimits", billing.PageRequest{Limit: 1, Cursor: first.Next})
		require.NoError(t, err)
		require.Equal(t, "five_hour", second.Items[0].Key)

		dailyParams := billing.SetLimitParams{Meter: catalog.RatedSpendMeter, Unit: "USD", Capacity: 100, Reset: catalog.LimitReset{Kind: catalog.ResetMonth}}
		daily, err := invoke[*billing.Limit](t.Context(), a.alpha, "SetLimit", "daily", dailyParams)
		require.NoError(t, err)
		require.Equal(t, catalog.OverrunRequireEstimate, daily.Overrun)
		require.EqualValues(t, 1, daily.Revision)
		require.Equal(t, catalog.RatedSpendMeter, daily.Meter)
		dailyParams.ExpectedRevision = ptr(int64(0))
		_, err = invoke[*billing.Limit](t.Context(), a.alphaRemote, "SetLimit", "daily", dailyParams)
		requireCode(t, err, billing.CodeRevisionMismatch)

		// A changed limit requires its current revision.
		edited, err := invoke[*billing.Limit](t.Context(), a.alphaRemote, "SetLimit", "weekly", billing.SetLimitParams{Meter: weekly.Meter, Unit: weekly.Unit, Capacity: weekly.Capacity, Reset: weekly.Reset, Overrun: catalog.OverrunRequireEstimate, ExpectedRevision: &weekly.Revision})
		require.NoError(t, err)
		require.Greater(t, edited.Revision, weekly.Revision)
		changed := limitsCatalog + "  extra: {display_name: Extra}\n"
		conflict := applyLimits(t, a.alphaRemote, changed)
		require.Len(t, conflict.Conflicts, 1)
		require.Equal(t, billing.CatalogObjectLimit, conflict.Conflicts[0].Object)
		require.Equal(t, "weekly", conflict.Conflicts[0].Key)
		require.Nil(t, conflict.Conflicts[0].ExpectedRevision)
		require.Equal(t, edited.Revision, *conflict.Conflicts[0].CurrentRevision)
		kept, err := invoke[*billing.Limit](t.Context(), a.alphaRemote, "GetLimit", "weekly")
		require.NoError(t, err)
		require.Equal(t, catalog.OverrunRequireEstimate, kept.Overrun)
		limitProduct(t, a.alphaRemote, "extra")
		changed = strings.Replace(changed, "  weekly:\n", fmt.Sprintf("  weekly:\n    expected_revision: %d\n", edited.Revision), 1)
		reconciled := applyLimits(t, a.alphaRemote, changed)
		require.Empty(t, reconciled.Conflicts)
		kept, err = invoke[*billing.Limit](t.Context(), a.alphaRemote, "GetLimit", "weekly")
		require.NoError(t, err)
		require.Equal(t, catalog.OverrunAdmitWhilePositive, kept.Overrun)

		for _, invalid := range []string{
			"schema_version: 1\nlimits:\n  balance: {unit: credits, reset: {kind: lifetime}}\n",
			"schema_version: 1\nlimits:\n  spend: {unit: USD, reset: {kind: lifetime}, counts: [{meter: input-tokens}]}\n",
			"schema_version: 1\nlimits:\n  tokens: {unit: requests, reset: {kind: lifetime}, counts: [{meter: input-tokens, per: -1}]}\n",
			"schema_version: 1\nlimits:\n  hourly: {unit: requests, reset: {kind: fixed, window_seconds: 3600}}\n",
			"schema_version: 1\nlimits:\n  forever: {unit: requests, reset: {kind: lifetime, window_seconds: 60}}\n",
			"schema_version: 1\nproducts:\n  pro: {limits: {weekly: \"-1\"}}\n",
			"schema_version: 1\nlimits:\n  weekly: {product: pro, meter: input-tokens, capacity: 1, reset: {kind: week}}\n",
			"schema_version: 1\nlimits:\n  weekly: {tier: free, meter: input-tokens, capacity: 1, reset: {kind: week}}\n",
		} {
			_, err := catalog.ParseApplicationYAML([]byte(invalid))
			require.Error(t, err, invalid)
		}
		for key, params := range map[string]billing.SetLimitParams{
			"balance":   {Unit: "credits", Reset: catalog.LimitReset{Kind: catalog.ResetLifetime}},
			"spend":     {Unit: "USD", Meter: "input-tokens", Reset: catalog.LimitReset{Kind: catalog.ResetLifetime}},
			"unmetered": {Unit: "requests", Meter: "undeclared", Reset: catalog.LimitReset{Kind: catalog.ResetLifetime}},
			"negative":  {Unit: "requests", Meter: "input-tokens", Capacity: -2, Reset: catalog.LimitReset{Kind: catalog.ResetLifetime}},
			"shouting":  {Unit: "Requests", Reset: catalog.LimitReset{Kind: catalog.ResetLifetime}},
		} {
			_, err := invoke[*billing.Limit](t.Context(), a.alphaRemote, "SetLimit", key, params)
			require.ErrorIs(t, err, billing.ErrInvalid, key)
			_, err = invoke[*billing.Limit](t.Context(), a.alphaRemote, "GetLimit", key)
			require.ErrorIs(t, err, billing.ErrNotFound, key)
		}
		document, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  ghost: {display_name: Ghost, entitlements: [ghost_limit]}\nlimits:\n  ghost_limit: {meter: undeclared, capacity: 1, reset: {kind: week}}\n"))
		require.NoError(t, err)
		_, err = a.alphaRemote.Catalog().Apply(t.Context(), document)
		require.ErrorIs(t, err, billing.ErrInvalid)
		ghosts, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alphaRemote, "ListProducts", billing.ProductListParams{Keys: []string{"ghost"}})
		require.NoError(t, err)
		require.Empty(t, ghosts.Items)

		_, err = invoke[*billing.Limit](t.Context(), a.alphaRemote, "GetLimit", "missing")
		requireCode(t, err, billing.CodeLimitNotFound)
		_, err = invoke[*billing.Limit](t.Context(), a.betaRemote, "GetLimit", "five_hour")
		requireCode(t, err, billing.CodeLimitNotFound)
		foreign, err := invoke[*billing.ListPage[billing.Limit]](t.Context(), a.betaRemote, "ListLimits", billing.PageRequest{})
		require.NoError(t, err)
		require.Empty(t, foreign.Items, "another merchant's catalog declares none of them")
	})

	t.Run("OR-J23-S68/a-catalog-file-with-a-misspelled-field-is-refused-naming-the-field-and-applies-nothing", func(t *testing.T) {
		a := newAuthorityWorld(t)
		file := filepath.Join(t.TempDir(), "catalog.yaml")
		require.NoError(t, os.WriteFile(file, []byte(`schema_version: 1
products:
  monthly-plan:
    display_name: Monthly plan
    entitlements: ["plan:monthly"]
    prices:
      monthly:
        kind: fixed
        fixed:
          amount: 9.99 USD
          biling_interval_months: 1
`), 0o600))
		out, err := hostCLICommand(t, a.world, nil, "catalog", "apply", file, "--merchant", "alpha").CombinedOutput()
		require.Error(t, err, "an operator's catalog with a typo is refused: %s", out)
		require.Contains(t, string(out), `unknown field "biling_interval_months"`)
		require.Contains(t, string(out), `did you mean "billing_interval_months"`)
		products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alphaRemote, "ListProducts", billing.ProductListParams{})
		require.NoError(t, err)
		for _, product := range products.Items {
			require.NotEqual(t, "monthly-plan", product.Key, "nothing applied: no one-off price stands in for the monthly one")
		}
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
		_, err = invoke[*billing.Limit](t.Context(), a.alphaRemote, "GetLimit", "weekly")
		requireCode(t, err, billing.CodeLimitNotFound)
		meters, err := invoke[*billing.ListPage[billing.Meter]](t.Context(), a.alphaRemote, "ListMeters", billing.PageRequest{})
		require.NoError(t, err)
		require.Empty(t, meters.Items, "the refused document applied nothing")

		applyLimits(t, a.alphaRemote, strings.Replace(document, `rate_cards: [{meter: tokens, price: {model: per_unit, per_unit: {unit_amount: "1"}}}]`, "capacity: 100\n    meter: tokens\nproducts:\n  pro: {display_name: Pro, entitlements: [weekly]}", 1))
		weekly, err := invoke[*billing.Limit](t.Context(), a.alphaRemote, "GetLimit", "weekly")
		require.NoError(t, err)
		require.Equal(t, "tokens", weekly.Meter)
	})

	t.Run("OR-J23-S08/the-largest-grant-on-a-meter-and-window-is-the-line-and-losing-the-product-ends-it", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, limitsCatalog)
		customer := billing.CustomerID(uuid.New())
		none, err := invoke[*billing.ListPage[billing.CustomerLimit]](t.Context(), w.alpha, "ListCustomerLimits", billing.CustomerLimitListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, limitKeys(none.Items), "nothing grants this customer a limit")
		boosted := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, boosted, "boost", 24)
		only, err := invoke[*billing.ListPage[billing.CustomerLimit]](t.Context(), w.alpha, "ListCustomerLimits", billing.CustomerLimitListParams{CustomerID: boosted})
		require.NoError(t, err)
		require.Equal(t, []string{"boost_weekly"}, limitKeys(only.Items), "a customer is subject only to the limits it is granted")
		pro := grantLimitProduct(t, w.alpha, customer, "pro", 24*30)
		grantLimitProduct(t, w.alpha, customer, "boost", 24)
		page, err := invoke[*billing.ListPage[billing.CustomerLimit]](t.Context(), w.alpha, "ListCustomerLimits", billing.CustomerLimitListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Equal(t, []string{"five_hour", "weekly"}, limitKeys(page.Items),
			"on one meter and window the largest grant is the line: weekly replaces boost_weekly; the session binds too")
		weekly := customerLimit(t, w.alpha, customer, "weekly")
		same(t, billing.CustomerLimit{CustomerID: customer, Limit: "weekly", Meter: "input-tokens", Unit: "usage_units", Capacity: 5000, Remaining: 5000}, weekly,
			"the larger grant is the customer's allowance")
		require.EqualValues(t, 1000, customerLimit(t, w.alpha, customer, "five_hour").Capacity)
		w.clock.Advance(25 * time.Hour)
		require.EqualValues(t, 5000, customerLimit(t, w.alpha, customer, "weekly").Capacity, "a lapsed product gives nothing")
		require.NoError(t, w.alpha.Access().Revoke(t.Context(), pro.ID, billing.RevokeProductAccessParams{Reason: "plan ended"}))
		ended, err := invoke[*billing.ListPage[billing.CustomerLimit]](t.Context(), w.alpha, "ListCustomerLimits", billing.CustomerLimitListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, limitKeys(ended.Items), "a revoked product gives nothing, and leaves the customer subject to no limit")
		other := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, other, "boost", 24)
		require.EqualValues(t, 1500, customerLimit(t, w.alpha, other, "boost_weekly").Capacity, "capacity is per customer")
	})

	t.Run("OR-J23-S09/customer-settings-cannot-replace-the-product-allowance", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyLimits(t, a.alphaRemote, limitsCatalog)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, a.alphaRemote, customer, "pro", 24*30)
		path := "/v1/admin/customers/" + customer.String()
		status, raw := a.request(t, http.MethodPatch, path, a.alphaKey.Secret,
			json.RawMessage(`{"limits":[{"limit":"weekly","capacity":"9000"}]}`))
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.EqualValues(t, 5000, customerLimit(t, a.alpha, customer, "weekly").Capacity)
	})

	t.Run("OR-J23-S10/staff-cannot-add-capacity-to-the-current-window", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyLimits(t, a.alphaRemote, limitsCatalog)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, a.alphaRemote, customer, "pro", 24*30)
		path := "/v1/admin/customers/" + customer.String() + "/limit-adjustments"
		status, raw := a.request(t, http.MethodPost, path, a.alphaKey.Secret,
			json.RawMessage(`{"limit":"weekly","amount":"50","source_id":"extra"}`))
		require.Equal(t, http.StatusNotFound, status, string(raw))
		weekly := customerLimit(t, a.alpha, customer, "weekly")
		require.EqualValues(t, 5000, weekly.Capacity)
		require.Nil(t, weekly.WindowStartsAt, "the refused request opens no first-use window")
	})

	t.Run("OR-J23-S11/limit-reads-stay-within-their-merchant-and-customer", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyLimits(t, a.alphaRemote, strings.Replace(limitsCatalog,
			"{kind: fixed, window_seconds: 604800, anchor: first_use}", "{kind: week}", 1))
		applyLimits(t, a.betaRemote, "schema_version: 1\nlimits:\n  weekly: {meter: rated-spend, unit: USD, capacity: 7, reset: {kind: week}}\nproducts:\n  basic: {display_name: Basic, entitlements: [weekly]}\n")
		alice, bob := billing.CustomerID(uuid.MustParse(a.alice.ID)), billing.CustomerID(uuid.MustParse(a.bob.ID))
		grantLimitProduct(t, a.alphaRemote, alice, "pro", 24*30)
		params := billing.ResetCustomerLimitParams{Limit: "weekly", SourceID: "same-key", Reason: "support ticket"}
		alpha, err := invoke[*billing.CustomerLimit](t.Context(), a.alphaRemote, "ResetCustomerLimit", alice, params)
		require.NoError(t, err)
		require.EqualValues(t, 5000, alpha.Capacity)

		foreign, err := invoke[*billing.ListPage[billing.CustomerLimit]](t.Context(), a.betaRemote, "ListCustomerLimits", billing.CustomerLimitListParams{CustomerID: alice})
		require.NoError(t, err)
		require.Empty(t, foreign.Items, "only the merchant's own products grant limits")
		grantLimitProduct(t, a.betaRemote, alice, "basic", 24*30)
		a.clock.Advance(time.Second)
		beta, err := invoke[*billing.CustomerLimit](t.Context(), a.betaRemote, "ResetCustomerLimit", alice, params)
		require.NoError(t, err)
		require.Equal(t, []string{"weekly"}, limitKeys(mustLimits(t, a.betaRemote, alice)), "a merchant reads its own limits only")
		require.EqualValues(t, 7, beta.Capacity)
		require.True(t, alpha.WindowStartsAt != nil && beta.WindowStartsAt != nil && !alpha.WindowStartsAt.Equal(*beta.WindowStartsAt), "each merchant's reset starts its own window")
		same(t, *alpha, customerLimit(t, a.alphaRemote, alice, "weekly"), "the other merchant reset its own boundary")
		_, err = invoke[*billing.CustomerLimit](t.Context(), a.betaRemote, "ResetCustomerLimit", alice, billing.ResetCustomerLimitParams{Limit: "five_hour", SourceID: "foreign", Reason: "support ticket"})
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
		reset := "/v1/admin/customers/" + alice.String() + "/limit-resets"
		for _, check := range []struct {
			token  string
			status int
		}{{"", 401}, {a.bobToken, 403}, {reader.Secret, 403}} {
			status, raw := a.request(t, http.MethodPost, reset, check.token, params)
			require.Equal(t, check.status, status, string(raw))
		}
		same(t, *alpha, customerLimit(t, a.alphaRemote, alice, "weekly"), "a refused reset leaves the boundary intact")
	})

	t.Run("OR-J23-S12/a-customer-reads-its-own-limits", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyLimits(t, a.alphaRemote, limitsCatalog)
		alice, bob := billing.CustomerID(uuid.MustParse(a.alice.ID)), billing.CustomerID(uuid.MustParse(a.bob.ID))
		grantLimitProduct(t, a.alphaRemote, alice, "pro", 24*30)
		staff, err := invoke[*billing.ListPage[billing.CustomerLimit]](t.Context(), a.alphaRemote, "ListCustomerLimits", billing.CustomerLimitListParams{CustomerID: alice})
		require.NoError(t, err)

		status, raw := a.request(t, http.MethodGet, "/v1/me/limits", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var own billing.ListPage[billing.CustomerLimit]
		require.NoError(t, json.Unmarshal(raw, &own))
		same(t, staff.Items, own.Items, "the customer sees what staff see")
		require.Equal(t, []string{"five_hour", "weekly"}, limitKeys(own.Items))
		require.EqualValues(t, 5000, own.Items[1].Capacity)
		require.Contains(t, string(raw), `"capacity":"5000"`, "units travel as decimal strings")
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
		a.clock.advanceTo(start)
		applyLimits(t, a.alphaRemote, `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
products:
  free: {display_name: Free, tier_group: plans, tier_rank: 1, entitlements: [free_month]}
  pro: {display_name: Pro, tier_group: plans, tier_rank: 2, entitlements: [pro_week]}
  proplus: {display_name: ProPlus, tier_group: plans, tier_rank: 3, entitlements: [proplus_week]}
  metered: {display_name: Metered, prices: {work: {kind: metered, currency: USD, metered: {meter: work, pricing: {model: dynamic}}}}}
limits:
  free_month: {meter: work, unit: units, capacity: 100, reset: {kind: month}}
  pro_week: {meter: work, unit: units, capacity: 60, reset: {kind: week}}
  proplus_week: {meter: work, unit: units, capacity: 100, reset: {kind: week}}
`)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, a.alphaRemote, customer, "free", 24*30)
		report := func(key string, units int64, admitted *time.Time) billing.UsageItem {
			return billing.UsageItem{N: 1, CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer,
				Currency: "USD", EventType: "work", Dimensions: map[string]int64{"units": units}, Amount: ptr(int64(0)),
				Source: "critical", SourceID: key, AdmittedAt: admitted}
		}
		settleUsage(t, a.alpha, newStream(), report("free-usage", 55, nil))
		free := customerLimit(t, a.alpha, customer, "free_month")
		require.EqualValues(t, 55, free.Used)
		same(t, ptr(time.Date(start.Year(), start.Month()+1, 1, 0, 0, 0, 0, time.UTC)), free.ResetsAt)

		grantLimitProduct(t, a.alphaRemote, customer, "pro", 24*30)
		// Settling usage opened the USD account, whose balance is also listed.
		// The month and the week are windows of their own: both bind.
		require.Equal(t, []string{catalog.BalanceLimit, "free_month", "pro_week"}, limitKeys(mustLimits(t, a.alpha, customer)))
		pro := customerLimit(t, a.alpha, customer, "pro_week")
		require.EqualValues(t, 55, pro.Used)
		require.EqualValues(t, 5, pro.Remaining)
		settleUsage(t, a.alpha, newStream(), report("finish-pro", 5, nil))
		require.Zero(t, customerLimit(t, a.alpha, customer, "pro_week").Remaining)
		require.EqualValues(t, 40, customerLimit(t, a.alpha, customer, "free_month").Remaining)
		grantLimitProduct(t, a.alphaRemote, customer, "proplus", 24*30)
		require.Equal(t, []string{catalog.BalanceLimit, "free_month", "proplus_week"}, limitKeys(mustLimits(t, a.alpha, customer)),
			"the larger weekly grant replaces the smaller")
		upgraded := customerLimit(t, a.alpha, customer, "proplus_week")
		require.EqualValues(t, 60, upgraded.Used)
		require.EqualValues(t, 40, upgraded.Remaining)
		same(t, ptr(monday.AddDate(0, 0, 7)), upgraded.ResetsAt)

		admitted := a.clock.Now()
		heldLease := newStream()
		syncUsage(t, a.alpha, billing.SyncUsageParams{StreamID: heldLease, Holds: []billing.UsageHold{{CustomerID: customer, Limit: "proplus_week", Unit: "units", Amount: 9}}})
		a.clock.Advance(10 * time.Microsecond)
		resetAt := a.clock.Now()
		path := "/v1/admin/customers/" + customer.String() + "/limit-resets"
		params := billing.ResetCustomerLimitParams{Limit: "proplus_week", SourceID: "new-allowance", Reason: "outage credit"}
		reset := func() billing.CustomerLimit {
			status, raw := a.request(t, http.MethodPost, path, a.alphaKey.Secret, params)
			require.Equal(t, http.StatusOK, status, string(raw))
			var result billing.CustomerLimit
			require.NoError(t, json.Unmarshal(raw, &result))
			return result
		}
		// Staff say why: a reset without a reason is refused and restarts nothing.
		_, err := invoke[*billing.CustomerLimit](t.Context(), a.alphaRemote, "ResetCustomerLimit", customer, billing.ResetCustomerLimitParams{Limit: "proplus_week", SourceID: "no-reason"})
		require.Equal(t, ptr("reason"), requireCode(t, err, billing.CodeInvalidParam).Param)
		same(t, upgraded.WindowStartsAt, customerLimit(t, a.alpha, customer, "proplus_week").WindowStartsAt)
		fresh := reset()
		require.Equal(t, upgraded.Capacity, fresh.Capacity)
		same(t, ptr(resetAt), fresh.WindowStartsAt)
		same(t, upgraded.ResetsAt, fresh.ResetsAt)
		require.Zero(t, fresh.Used)
		require.EqualValues(t, 9, fresh.Held)
		require.EqualValues(t, 91, fresh.Remaining)
		_, err = invoke[*billing.CustomerLimit](t.Context(), a.alphaRemote, "ResetCustomerLimit", customer, billing.ResetCustomerLimitParams{Limit: "free_month", SourceID: params.SourceID, Reason: params.Reason})
		requireCode(t, err, billing.CodeIdempotencyKeyReused)

		// This capture belongs to the previous boundary even though the reset
		// and its admission occurred in the same second.
		settleUsage(t, a.alpha, heldLease, report("capture-old-hold", 9, &admitted))
		require.Zero(t, customerLimit(t, a.alpha, customer, "proplus_week").Used)
		a.clock.Advance(time.Second)
		settleUsage(t, a.alpha, newStream(), report("after-reset", 8, nil))
		replayed := reset()
		same(t, fresh.WindowStartsAt, replayed.WindowStartsAt)
		require.EqualValues(t, 8, replayed.Used)
		require.Zero(t, replayed.Held)
		require.EqualValues(t, 77, storeCount(t, a.world, "SELECT toUInt64(sum(quantity)) FROM {db}.usage_history WHERE merchant_id = {m}"))
	})
}
