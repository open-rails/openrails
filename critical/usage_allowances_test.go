//go:build integration

package critical_test

import (
	"encoding/json"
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

// allowancesCatalog declares metered entitlements two products grant: pro a
// session on a meter of its own and a weekly allowance, boost a smaller
// calendar week on the weekly's meter.
const allowancesCatalog = `schema_version: 1
meters:
  input-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum, dimensions: {model: model}}
  session-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum, dimensions: {model: model}}
entitlements:
  five_hour:
    issue_after_reset: {amount: '1000'}
    meter: session-tokens
    unit: usage_units
    usage_period: {kind: session, window_seconds: 18000}
    overrun: admit_while_positive
  weekly:
    issue_after_reset: {amount: '5000'}
    meter: input-tokens
    unit: usage_units
    usage_period: {kind: fixed, window_seconds: 604800, anchor: first_use}
    overrun: admit_while_positive
  boost_weekly:
    issue_after_reset: {amount: '1500'}
    meter: input-tokens
    unit: usage_units
    usage_period: {kind: week}
    overrun: admit_while_positive
products:
  pro: {display_name: Pro, entitlements: [five_hour, weekly]}
  boost: {display_name: Boost, entitlements: [boost_weekly]}
`

func applyAllowances(t *testing.T, client *openrails.Client, document string) *billing.CatalogApplicationReceipt {
	t.Helper()
	app, err := catalog.ParseApplicationYAML([]byte(document))
	require.NoError(t, err)
	receipt, err := declare(t, client, app)
	require.NoError(t, err)
	return receipt
}

func allowanceProduct(t *testing.T, client *openrails.Client, key string) billing.ProductID {
	t.Helper()
	products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), client, "ListProducts", billing.ProductListParams{Keys: []string{key}})
	require.NoError(t, err)
	require.Len(t, products.Items, 1)
	return products.Items[0].ID
}

func grantAllowanceProduct(t *testing.T, client *openrails.Client, customer billing.CustomerID, key string, hours int) billing.ProductAccessGrant {
	t.Helper()
	granted, err := client.Access().Grant(t.Context(), uuid.NewString(), []billing.CreateProductAccessParams{{CustomerID: customer, ProductID: allowanceProduct(t, client, key), Hours: ptr(hours), Reason: billing.GrantReasonComp}})
	require.NoError(t, err)
	require.Len(t, granted, 1)
	return granted[0]
}

func customerAllowance(t *testing.T, client *openrails.Client, customer billing.CustomerID, key string) billing.CustomerAllowance {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), client, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: customer})
	require.NoError(t, err)
	require.Empty(t, page.Next, "one page holds every limit")
	for _, line := range page.Items {
		require.Equal(t, customer, line.CustomerID)
		if line.Allowance == key {
			require.Equal(t, line.Capacity-line.Used-line.Held, line.Remaining)
			return line
		}
	}
	t.Fatalf("customer %s has no limit %q", customer, key)
	return billing.CustomerAllowance{}
}

func setProductQuotaCapacity(t *testing.T, client *openrails.Client, key string, capacity int64) {
	t.Helper()
	prior, err := invoke[*billing.Allowance](t.Context(), client, "GetAllowance", key)
	require.NoError(t, err)
	params := billing.SetAllowanceParams{
		Unit: prior.Unit, IssueAfterReset: catalog.IssueAfterReset{Amount: catalog.AllowanceAmount(capacity)}, UsagePeriod: prior.UsagePeriod,
		Overrun: prior.Overrun, Rollover: prior.Rollover, MaxBalance: prior.MaxBalance, ExpectedRevision: &prior.Revision,
	}
	params.Meter = prior.Meter
	_, err = invoke[*billing.Allowance](t.Context(), client, "SetAllowance", key, params)
	require.NoError(t, err)
}

func mustAllowances(t *testing.T, client *openrails.Client, customer billing.CustomerID) []billing.CustomerAllowance {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), client, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: customer})
	require.NoError(t, err)
	return page.Items
}

func allowanceKeys(lines []billing.CustomerAllowance) []string {
	out := []string{}
	for _, l := range lines {
		out = append(out, l.Allowance)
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

func TestUsageAllowances(t *testing.T) {
	t.Run("OR-J23-S07/allowances-declare-apply-and-refuse-invalid-terms", func(t *testing.T) {
		a := newAuthorityWorld(t)
		receipt := applyAllowances(t, a.alphaRemote, allowancesCatalog)
		require.Empty(t, receipt.Failed)
		five, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", "five_hour")
		require.NoError(t, err)
		require.Equal(t, "usage_units", five.Unit)
		require.Equal(t, catalog.UsagePeriod{Kind: catalog.PeriodSession, WindowSeconds: 18000}, five.UsagePeriod)
		require.Equal(t, catalog.OverrunAdmitWhilePositive, five.Overrun)
		require.Equal(t, "session-tokens", five.Meter)
		require.EqualValues(t, 1000, five.IssueAfterReset.Amount)
		require.False(t, five.Rollover)
		require.Nil(t, five.MaxBalance)
		weekly, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", "weekly")
		require.NoError(t, err)
		require.EqualValues(t, 5000, weekly.IssueAfterReset.Amount)

		first, err := invoke[*billing.ListPage[billing.Allowance]](t.Context(), a.alpha, "ListAllowances", billing.PageRequest{Limit: 1})
		require.NoError(t, err)
		require.Len(t, first.Items, 1)
		require.Equal(t, "boost_weekly", first.Items[0].Key)
		require.NotEmpty(t, first.Next)
		second, err := invoke[*billing.ListPage[billing.Allowance]](t.Context(), a.alpha, "ListAllowances", billing.PageRequest{Limit: 1, Cursor: first.Next})
		require.NoError(t, err)
		require.Equal(t, "five_hour", second.Items[0].Key)

		dailyParams := billing.SetAllowanceParams{Meter: catalog.RatedSpendMeter, Unit: "USD", IssueAfterReset: catalog.IssueAfterReset{Amount: 100}, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodMonth}}
		daily, err := invoke[*billing.Allowance](t.Context(), a.alpha, "SetAllowance", "daily", dailyParams)
		require.NoError(t, err)
		require.Equal(t, catalog.OverrunRequireEstimate, daily.Overrun)
		require.EqualValues(t, 1, daily.Revision)
		require.Equal(t, catalog.RatedSpendMeter, daily.Meter)
		dailyParams.ExpectedRevision = ptr(int64(0))
		_, err = invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "daily", dailyParams)
		requireCode(t, err, billing.CodeRevisionMismatch)

		// A dashboard edit takes the allowance's current revision; the file,
		// applied again, puts its own terms back.
		edited, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "weekly", billing.SetAllowanceParams{Meter: weekly.Meter, Unit: weekly.Unit, IssueAfterReset: weekly.IssueAfterReset, UsagePeriod: weekly.UsagePeriod, Overrun: catalog.OverrunRequireEstimate, ExpectedRevision: &weekly.Revision})
		require.NoError(t, err)
		require.Greater(t, edited.Revision, weekly.Revision)
		reconciled := applyAllowances(t, a.alphaRemote, allowancesCatalog+"  extra: {display_name: Extra}\n")
		require.Empty(t, reconciled.Failed)
		kept, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", "weekly")
		require.NoError(t, err)
		require.Equal(t, catalog.OverrunAdmitWhilePositive, kept.Overrun)
		allowanceProduct(t, a.alphaRemote, "extra")

		// A rollover entitlement adds its amount at each refill up to its
		// own max_balance.
		banked, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "banked", billing.SetAllowanceParams{Meter: "input-tokens", Unit: "usage_units", IssueAfterReset: catalog.IssueAfterReset{Amount: 10},
			UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodWeek}, Rollover: true, MaxBalance: ptr(int64(30))})
		require.NoError(t, err)
		require.True(t, banked.Rollover)
		require.Equal(t, ptr(int64(30)), banked.MaxBalance)
		status, raw := a.request(t, http.MethodGet, "/v1/catalog/allowances/banked", a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Contains(t, string(raw), `"rollover":true,"max_balance":"30"`, "max_balance travels as a decimal string")

		for _, invalid := range []string{
			"schema_version: 1\nmeters:\n  m: {event_type: e, aggregation: count}\nentitlements:\n  x: {meter: m, issue_after_reset: {amount: 10}, usage_period: {kind: week}, rollover: true}\n",
			"schema_version: 1\nmeters:\n  m: {event_type: e, aggregation: count}\nentitlements:\n  x: {meter: m, issue_after_reset: {amount: 10}, usage_period: {kind: week}, max_balance: 30}\n",
			"schema_version: 1\nmeters:\n  m: {event_type: e, aggregation: count}\nentitlements:\n  x: {meter: m, issue_after_reset: {amount: 10}, usage_period: {kind: week}, rollover: true, max_balance: 5}\n",
			"schema_version: 1\nentitlements:\n  balance: {unit: credits, usage_period: {kind: lifetime}}\n",
			"schema_version: 1\nentitlements:\n  spend: {unit: USD, usage_period: {kind: lifetime}, counts: [{meter: input-tokens}]}\n",
			"schema_version: 1\nentitlements:\n  tokens: {unit: requests, usage_period: {kind: lifetime}, counts: [{meter: input-tokens, per: -1}]}\n",
			"schema_version: 1\nentitlements:\n  hourly: {unit: requests, usage_period: {kind: fixed, window_seconds: 3600}}\n",
			"schema_version: 1\nentitlements:\n  forever: {unit: requests, usage_period: {kind: lifetime, window_seconds: 60}}\n",
			"schema_version: 1\nproducts:\n  pro: {allowances: {weekly: \"-1\"}}\n",
			"schema_version: 1\nentitlements:\n  weekly: {product: pro, meter: input-tokens, issue_after_reset: {amount: 1}, usage_period: {kind: week}}\n",
			"schema_version: 1\nentitlements:\n  weekly: {tier: free, meter: input-tokens, issue_after_reset: {amount: 1}, usage_period: {kind: week}}\n",
		} {
			_, err := catalog.ParseApplicationYAML([]byte(invalid))
			require.Error(t, err, invalid)
		}
		for key, params := range map[string]billing.SetAllowanceParams{
			"balance":   {Unit: "credits", UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodLifetime}},
			"spend":     {Unit: "USD", Meter: "input-tokens", UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodLifetime}},
			"unmetered": {Unit: "requests", Meter: "undeclared", UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodLifetime}},
			"negative":  {Unit: "requests", Meter: "input-tokens", IssueAfterReset: catalog.IssueAfterReset{Amount: -2}, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodLifetime}},
			"shouting":  {Unit: "Requests", UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodLifetime}},
			// Rated spend keeps no window start of its own, and only a metered
			// entitlement rolls over.
			"session-spend":  {Meter: catalog.RatedSpendMeter, Unit: "USD", IssueAfterReset: catalog.IssueAfterReset{Amount: 1}, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodSession, WindowSeconds: 3600}},
			"first-spend":    {Meter: catalog.RatedSpendMeter, Unit: "USD", IssueAfterReset: catalog.IssueAfterReset{Amount: 1}, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodFixed, WindowSeconds: 3600, Anchor: catalog.AnchorFirstUse}},
			"banked-spend":   {Meter: catalog.RatedSpendMeter, Unit: "USD", IssueAfterReset: catalog.IssueAfterReset{Amount: 1}, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodMonth}, Rollover: true, MaxBalance: ptr(int64(2))},
			"banked-rate":    {Meter: "input-tokens", Unit: "usage_units", IssueAfterReset: catalog.IssueAfterReset{Amount: 1}, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodRolling, WindowSeconds: 60}, Rollover: true, MaxBalance: ptr(int64(2))},
			"banked-unbound": {Meter: "input-tokens", Unit: "usage_units", IssueAfterReset: catalog.IssueAfterReset{Amount: 1}, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodWeek}, Rollover: true},
			"banked-short":   {Meter: "input-tokens", Unit: "usage_units", IssueAfterReset: catalog.IssueAfterReset{Amount: 10}, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodWeek}, Rollover: true, MaxBalance: ptr(int64(5))},
		} {
			_, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", key, params)
			require.ErrorIs(t, err, billing.ErrInvalid, key)
			_, err = invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", key)
			require.ErrorIs(t, err, billing.ErrNotFound, key)
		}
		// An allowance naming no meter fails alone; the product granting it applies.
		document, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  ghost: {display_name: Ghost, entitlements: [ghost_limit]}\nentitlements:\n  ghost_limit: {meter: undeclared, issue_after_reset: {amount: 1}, usage_period: {kind: week}}\n"))
		require.NoError(t, err)
		failedReceipt, err := declare(t, a.alphaRemote, document)
		requireCode(t, err, billing.CodeCatalogApplyFailed)
		require.Len(t, failedReceipt.Failed, 1)
		require.Equal(t, billing.CatalogObjectAllowance, failedReceipt.Failed[0].Object)
		require.Equal(t, "ghost_limit", failedReceipt.Failed[0].Key)
		_, err = invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", "ghost_limit")
		requireCode(t, err, billing.CodeAllowanceNotFound)
		allowanceProduct(t, a.alphaRemote, "ghost")

		_, err = invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", "missing")
		requireCode(t, err, billing.CodeAllowanceNotFound)
		_, err = invoke[*billing.Allowance](t.Context(), a.betaRemote, "GetAllowance", "five_hour")
		requireCode(t, err, billing.CodeAllowanceNotFound)
		foreign, err := invoke[*billing.ListPage[billing.Allowance]](t.Context(), a.betaRemote, "ListAllowances", billing.PageRequest{})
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
	t.Run("OR-J23-S36/a-catalog-naming-an-unknown-allowance-field-is-refused-and-applies-nothing", func(t *testing.T) {
		a := newAuthorityWorld(t)
		const document = "schema_version: 1\nmeters:\n  tokens: {event_type: chat, value_property: tokens, aggregation: sum}\nentitlements:\n  weekly:\n    unit: usage_units\n    usage_period: {kind: lifetime}\n    rate_cards: [{meter: tokens, price: {model: per_unit, per_unit: {unit_amount: \"1\"}}}]\n"
		_, err := catalog.ParseApplicationYAML([]byte(document))
		require.ErrorContains(t, err, `unknown field "rate_cards"`)
		status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, json.RawMessage(`{"schema_version": 1,
			"meters": {"tokens": {"event_type": "chat", "value_property": "tokens", "aggregation": "sum"}},
			"entitlements": {"weekly": {"unit": "usage_units", "usage_period": {"kind": "lifetime"}, "rate_cards": [{"meter": "tokens", "price": {"model": "per_unit", "per_unit": {"unit_amount": "1"}}}]}}}`))
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `unknown field \"rate_cards\"`, "the refusal names the field")
		_, err = invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", "weekly")
		requireCode(t, err, billing.CodeAllowanceNotFound)
		meters, err := invoke[*billing.ListPage[billing.Meter]](t.Context(), a.alphaRemote, "ListMeters", billing.PageRequest{})
		require.NoError(t, err)
		require.Empty(t, meters.Items, "the refused document applied nothing")

		applyAllowances(t, a.alphaRemote, strings.Replace(document, `rate_cards: [{meter: tokens, price: {model: per_unit, per_unit: {unit_amount: "1"}}}]`, "issue_after_reset: {amount: 100}\n    meter: tokens\nproducts:\n  pro: {display_name: Pro, entitlements: [weekly]}", 1))
		weekly, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", "weekly")
		require.NoError(t, err)
		require.Equal(t, "tokens", weekly.Meter)
	})

	t.Run("OR-J23-S08/the-largest-grant-on-a-meter-is-the-line-whatever-its-window-and-losing-the-product-ends-it", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, allowancesCatalog)
		customer := billing.CustomerID(uuid.New())
		none, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), w.alpha, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, allowanceKeys(none.Items), "nothing grants this customer a limit")
		boosted := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, boosted, "boost", 24)
		only, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), w.alpha, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: boosted})
		require.NoError(t, err)
		require.Equal(t, []string{"boost_weekly"}, allowanceKeys(only.Items), "a customer is subject only to the limits it is granted")
		pro := grantAllowanceProduct(t, w.alpha, customer, "pro", 24*30)
		grantAllowanceProduct(t, w.alpha, customer, "boost", 24)
		page, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), w.alpha, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Equal(t, []string{"five_hour", "weekly"}, allowanceKeys(page.Items),
			"on one meter the largest grant is the line whatever its window: weekly replaces boost's calendar week; the session's meter binds too")
		weekly := customerAllowance(t, w.alpha, customer, "weekly")
		same(t, billing.CustomerAllowance{CustomerID: customer, Allowance: "weekly", Meter: "input-tokens", Unit: "usage_units", Capacity: 5000, Remaining: 5000}, weekly,
			"the larger grant is the customer's allowance")
		require.EqualValues(t, 1000, customerAllowance(t, w.alpha, customer, "five_hour").Capacity)
		w.clock.Advance(25 * time.Hour)
		require.EqualValues(t, 5000, customerAllowance(t, w.alpha, customer, "weekly").Capacity, "a lapsed product gives nothing")
		require.NoError(t, w.alpha.Access().Revoke(t.Context(), pro.ID, billing.RevokeProductAccessParams{Reason: "plan ended"}))
		ended, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), w.alpha, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, allowanceKeys(ended.Items), "a revoked product gives nothing, and leaves the customer subject to no limit")
		other := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, other, "boost", 24)
		require.EqualValues(t, 1500, customerAllowance(t, w.alpha, other, "boost_weekly").Capacity, "capacity is per customer")
	})

	t.Run("OR-J23-S09/customer-settings-cannot-replace-the-product-allowance", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alphaRemote, allowancesCatalog)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, a.alphaRemote, customer, "pro", 24*30)
		path := "/v1/admin/customers/" + customer.String()
		status, raw := a.request(t, http.MethodPatch, path, a.alphaKey.Secret,
			json.RawMessage(`{"allowances":[{"allowance":"weekly","capacity":"9000"}]}`))
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.EqualValues(t, 5000, customerAllowance(t, a.alpha, customer, "weekly").Capacity)
	})

	t.Run("OR-J23-S10/staff-cannot-add-capacity-to-the-current-window", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alphaRemote, allowancesCatalog)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, a.alphaRemote, customer, "pro", 24*30)
		path := "/v1/admin/customers/" + customer.String() + "/allowance-adjustments"
		status, raw := a.request(t, http.MethodPost, path, a.alphaKey.Secret,
			json.RawMessage(`{"allowance":"weekly","amount":"50","source_id":"extra"}`))
		require.Equal(t, http.StatusNotFound, status, string(raw))
		weekly := customerAllowance(t, a.alpha, customer, "weekly")
		require.EqualValues(t, 5000, weekly.Capacity)
		require.Nil(t, weekly.WindowStartsAt, "the refused request opens no first-use window")
	})

	t.Run("OR-J23-S11/allowance-reads-and-refills-stay-within-their-merchant-and-customer", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alphaRemote, strings.Replace(allowancesCatalog,
			"{kind: fixed, window_seconds: 604800, anchor: first_use}", "{kind: week}", 1))
		applyAllowances(t, a.betaRemote, "schema_version: 1\nmeters:\n  input-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum}\n"+
			"limits:\n  weekly: {meter: input-tokens, unit: usage_units, issue_after_reset: {amount: 7}, usage_period: {kind: week}}\n  spend: {meter: rated-spend, unit: USD, issue_after_reset: {amount: 7}, usage_period: {kind: week}}\n"+
			"products:\n  basic: {display_name: Basic, entitlements: [weekly, spend]}\n")
		alice, bob := billing.CustomerID(uuid.MustParse(a.alice.ID)), billing.CustomerID(uuid.MustParse(a.bob.ID))
		grantAllowanceProduct(t, a.alphaRemote, alice, "pro", 24*30)
		params := billing.RefillCustomerAllowanceParams{Allowance: "weekly", SourceID: "same-key", Reason: "support ticket"}
		alpha, err := invoke[*billing.CustomerAllowance](t.Context(), a.alphaRemote, "RefillCustomerAllowance", alice, params)
		require.NoError(t, err)
		require.EqualValues(t, 5000, alpha.Capacity)

		foreign, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), a.betaRemote, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: alice})
		require.NoError(t, err)
		require.Empty(t, foreign.Items, "only the merchant's own products grant limits")
		_, err = invoke[*billing.CustomerAllowance](t.Context(), a.betaRemote, "RefillCustomerAllowance", alice, params)
		requireCode(t, err, billing.CodeAllowanceNotGranted)
		grantAllowanceProduct(t, a.betaRemote, alice, "basic", 24*30)
		a.clock.Advance(time.Second)
		beta, err := invoke[*billing.CustomerAllowance](t.Context(), a.betaRemote, "RefillCustomerAllowance", alice, params)
		require.NoError(t, err)
		require.Equal(t, []string{"spend", "weekly"}, allowanceKeys(mustAllowances(t, a.betaRemote, alice)), "a merchant reads its own limits only")
		require.EqualValues(t, 7, beta.Capacity)
		same(t, *alpha, customerAllowance(t, a.alphaRemote, alice, "weekly"), "the other merchant refilled its own balance")
		// Rated spend is a cap, never refilled.
		_, err = invoke[*billing.CustomerAllowance](t.Context(), a.betaRemote, "RefillCustomerAllowance", alice, billing.RefillCustomerAllowanceParams{Allowance: "spend", SourceID: "spend", Reason: "support ticket"})
		requireCode(t, err, billing.CodeInvalidParam)
		_, err = invoke[*billing.CustomerAllowance](t.Context(), a.betaRemote, "RefillCustomerAllowance", alice, billing.RefillCustomerAllowanceParams{Allowance: "five_hour", SourceID: "foreign", Reason: "support ticket"})
		requireCode(t, err, billing.CodeAllowanceNotFound)
		require.Empty(t, mustAllowances(t, a.alphaRemote, bob), "a customer's capacity is its own")

		reader, err := a.auth.CreateAPIKey(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.NewAPIKey{Name: "customer-reader", Role: a.reader})
		require.NoError(t, err)
		list := "/v1/app/allowances?" + url.Values{"customer_id": {alice.String()}}.Encode()
		for _, check := range []struct {
			token  string
			status int
		}{{"", 401}, {a.aliceToken, 403}, {reader.Secret, 403}} {
			status, raw := a.request(t, http.MethodGet, list, check.token, nil)
			require.Equal(t, check.status, status, string(raw))
		}
		reset := "/v1/admin/customers/" + alice.String() + "/allowance-refills"
		for _, check := range []struct {
			token  string
			status int
		}{{"", 401}, {a.bobToken, 403}, {reader.Secret, 403}} {
			status, raw := a.request(t, http.MethodPost, reset, check.token, params)
			require.Equal(t, check.status, status, string(raw))
		}
		same(t, *alpha, customerAllowance(t, a.alphaRemote, alice, "weekly"), "a refused refill leaves the balance intact")
	})

	t.Run("OR-J23-S12/a-customer-reads-its-own-allowances", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alphaRemote, allowancesCatalog)
		alice, bob := billing.CustomerID(uuid.MustParse(a.alice.ID)), billing.CustomerID(uuid.MustParse(a.bob.ID))
		grantAllowanceProduct(t, a.alphaRemote, alice, "pro", 24*30)
		staff, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), a.alphaRemote, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: alice})
		require.NoError(t, err)

		status, raw := a.request(t, http.MethodGet, "/v1/me/allowances", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var own billing.ListPage[billing.CustomerAllowance]
		require.NoError(t, json.Unmarshal(raw, &own))
		same(t, staff.Items, own.Items, "the customer sees what staff see")
		require.Equal(t, []string{"five_hour", "weekly"}, allowanceKeys(own.Items))
		require.EqualValues(t, 5000, own.Items[1].Capacity)
		require.Contains(t, string(raw), `"capacity":"5000"`, "units travel as decimal strings")
		require.Contains(t, string(raw), `"next_cursor":null`)

		grantAllowanceProduct(t, a.alphaRemote, bob, "boost", 24*30)
		status, raw = a.request(t, http.MethodGet, "/v1/me/allowances", a.bobToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var bobs billing.ListPage[billing.CustomerAllowance]
		require.NoError(t, json.Unmarshal(raw, &bobs))
		require.Equal(t, []string{"boost_weekly"}, allowanceKeys(bobs.Items), "a customer reads the limits it is granted")
		for _, line := range bobs.Items {
			require.Equal(t, bob, line.CustomerID, "a customer reads only its own limits")
			require.EqualValues(t, 1500, line.Capacity)
		}
		status, raw = a.request(t, http.MethodGet, "/v1/me/allowances", "", nil)
		require.Equal(t, http.StatusUnauthorized, status, string(raw))
	})
}

func TestCalendarProductAllowances(t *testing.T) {
	t.Run("OR-J23-S51/calendar-allowances-keep-usage-on-upgrade-and-a-staff-refill-fills-the-week", func(t *testing.T) {
		a := newAuthorityWorld(t)
		today := a.clock.Now().UTC().Truncate(24 * time.Hour)
		monday := today.AddDate(0, 0, (int(time.Monday)-int(today.Weekday())+7)%7)
		start := monday.Add(14*time.Hour + 100*time.Millisecond)
		a.clock.advanceTo(start)
		// A month and a week on one meter cannot say which is larger: the
		// document is refused.
		mixed, err := catalog.ParseApplicationYAML([]byte(`schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
entitlements:
  free_month: {meter: work, unit: units, issue_after_reset: {amount: 100}, usage_period: {kind: month}}
  pro_week: {meter: work, unit: units, issue_after_reset: {amount: 60}, usage_period: {kind: week}}
`))
		require.NoError(t, err)
		refused, err := declare(t, a.alphaRemote, mixed)
		requireCode(t, err, billing.CodeCatalogApplyFailed)
		var failed []string
		for _, f := range refused.Failed {
			require.Contains(t, f.Message, "share a reset")
			failed = append(failed, f.Key)
		}
		require.Equal(t, []string{"free_month", "pro_week"}, failed)
		applyAllowances(t, a.alphaRemote, `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
  work-month: {event_type: work, value_property: units, aggregation: sum}
products:
  free: {display_name: Free, tier_group: plans, tier_rank: 1, entitlements: [free_month]}
  pro: {display_name: Pro, tier_group: plans, tier_rank: 2, entitlements: [pro_week]}
  proplus: {display_name: ProPlus, tier_group: plans, tier_rank: 3, entitlements: [proplus_week]}
  metered: {display_name: Metered, prices: {work: {kind: metered, currency: USD, metered: {meter: work, pricing: {model: dynamic}}}}}
entitlements:
  free_month: {meter: work-month, unit: units, issue_after_reset: {amount: 100}, usage_period: {kind: month}}
  pro_week: {meter: work, unit: units, issue_after_reset: {amount: 60}, usage_period: {kind: week}}
  proplus_week: {meter: work, unit: units, issue_after_reset: {amount: 100}, usage_period: {kind: week}}
`)
		_, err = invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "free_month", billing.SetAllowanceParams{Meter: "work", Unit: "units", IssueAfterReset: catalog.IssueAfterReset{Amount: 100},
			UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodMonth}})
		requireCode(t, err, billing.CodeAllowanceUsagePeriodMismatch)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, a.alphaRemote, customer, "free", 24*30)
		grantAllowanceProduct(t, a.alphaRemote, customer, "pro", 24*30)
		report := func(key string, units int64, admitted *time.Time) billing.UsageItem {
			return billing.UsageItem{N: 1, CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer,
				Currency: "USD", EventType: "work", Dimensions: map[string]int64{"units": units}, Amount: ptr(int64(0)),
				Source: "critical", SourceID: key, AdmittedAt: admitted}
		}
		settleUsage(t, a.alpha, newStream(), report("usage", 55, nil))
		free := customerAllowance(t, a.alpha, customer, "free_month")
		require.EqualValues(t, 55, free.Used)
		same(t, ptr(time.Date(start.Year(), start.Month()+1, 1, 0, 0, 0, 0, time.UTC)), free.ResetsAt)
		// Settling usage opened the USD account, whose balance is also listed.
		// The month and the week meter their own units: both bind.
		require.Equal(t, []string{catalog.BalanceAllowance, "free_month", "pro_week"}, allowanceKeys(mustAllowances(t, a.alpha, customer)))
		pro := customerAllowance(t, a.alpha, customer, "pro_week")
		require.EqualValues(t, 55, pro.Used)
		require.EqualValues(t, 5, pro.Remaining)
		settleUsage(t, a.alpha, newStream(), report("finish-pro", 5, nil))
		require.Zero(t, customerAllowance(t, a.alpha, customer, "pro_week").Remaining)
		require.EqualValues(t, 40, customerAllowance(t, a.alpha, customer, "free_month").Remaining)
		grantAllowanceProduct(t, a.alphaRemote, customer, "proplus", 24*30)
		require.Equal(t, []string{catalog.BalanceAllowance, "free_month", "proplus_week"}, allowanceKeys(mustAllowances(t, a.alpha, customer)),
			"the larger weekly grant replaces the smaller")
		upgraded := customerAllowance(t, a.alpha, customer, "proplus_week")
		require.EqualValues(t, 60, upgraded.Used, "what the week used stays used: the balance moved by the capacities' difference")
		same(t, storedBalance{Key: "pro_week", Balance: 0, RefilledAt: monday}, storedBalances(t, a.world, customer)["work"],
			"the upgrade is read, never written: the stored balance is pro's")
		require.EqualValues(t, 40, upgraded.Remaining)
		same(t, ptr(monday), upgraded.WindowStartsAt)
		same(t, ptr(monday.AddDate(0, 0, 7)), upgraded.ResetsAt)

		admitted := a.clock.Now()
		heldLease := newStream()
		syncUsage(t, a.alpha, billing.SyncUsageParams{StreamID: heldLease, Holds: []billing.UsageHold{{CustomerID: customer, Allowance: "proplus_week", Unit: "units", Amount: 9}}})
		a.clock.Advance(10 * time.Microsecond)
		path := "/v1/admin/customers/" + customer.String() + "/allowance-refills"
		params := billing.RefillCustomerAllowanceParams{Allowance: "proplus_week", SourceID: "new-allowance", Reason: "outage credit"}
		reset := func() billing.CustomerAllowance {
			status, raw := a.request(t, http.MethodPost, path, a.alphaKey.Secret, params)
			require.Equal(t, http.StatusOK, status, string(raw))
			var result billing.CustomerAllowance
			require.NoError(t, json.Unmarshal(raw, &result))
			return result
		}
		// Staff say why: a refill without a reason is refused and fills nothing.
		_, err = invoke[*billing.CustomerAllowance](t.Context(), a.alphaRemote, "RefillCustomerAllowance", customer, billing.RefillCustomerAllowanceParams{Allowance: "proplus_week", SourceID: "no-reason"})
		require.Equal(t, ptr("reason"), requireCode(t, err, billing.CodeInvalidParam).Param)
		require.EqualValues(t, 60, customerAllowance(t, a.alpha, customer, "proplus_week").Used)
		// A refill fills the week's balance and keeps the calendar week; a
		// refill naming the smaller grant fills the one that applies.
		fresh := reset()
		require.Equal(t, upgraded.Capacity, fresh.Capacity)
		same(t, ptr(monday), fresh.WindowStartsAt)
		same(t, upgraded.ResetsAt, fresh.ResetsAt)
		require.Zero(t, fresh.Used)
		require.EqualValues(t, 9, fresh.Held)
		require.EqualValues(t, 91, fresh.Remaining)
		_, err = invoke[*billing.CustomerAllowance](t.Context(), a.alphaRemote, "RefillCustomerAllowance", customer, billing.RefillCustomerAllowanceParams{Allowance: "free_month", SourceID: params.SourceID, Reason: params.Reason})
		requireCode(t, err, billing.CodeIdempotencyKeyReused)

		// Usage admitted before the refill and settled after it is taken from
		// the refilled week: a calendar refill starts no window of its own.
		settleUsage(t, a.alpha, heldLease, report("capture-old-hold", 9, &admitted))
		require.EqualValues(t, 9, customerAllowance(t, a.alpha, customer, "proplus_week").Used)
		a.clock.Advance(time.Second)
		settleUsage(t, a.alpha, newStream(), report("after-refill", 8, nil))
		replayed := reset()
		same(t, fresh.WindowStartsAt, replayed.WindowStartsAt)
		require.EqualValues(t, 17, replayed.Used, "a replayed refill fills nothing again")
		require.Zero(t, replayed.Held)
		require.EqualValues(t, 77, readUsage(t, a.world, a.alpha.MerchantID()).Quantity)
	})
}
