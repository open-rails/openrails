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

// allowancesCatalog declares allowances two products' entitlements reach:
// pro a first-use five hours on a meter of its own and a first-use week,
// boost a smaller level of that week; bank-tokens is a meter no allowance
// counts yet.
const allowancesCatalog = `schema_version: 1
meters:
  input-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum, dimensions: {model: model}}
  session-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum, dimensions: {model: model}}
  bank-tokens: {event_type: bank, value_property: input_tokens, aggregation: sum}
allowances:
  five_hour: {meter: session-tokens, amount: "0", levels: [{entitlement: pro, amount: "1000"}], usage_period: {interval: "5 hours", anchor: first_use}, overrun: admit_while_positive}
  weekly: {meter: input-tokens, amount: "0", levels: [{entitlement: boost, amount: "1500"}, {entitlement: pro, amount: "5000"}], usage_period: {interval: "1 week", anchor: first_use}, overrun: admit_while_positive}
products:
  pro: {display_name: Pro, entitlements: [pro]}
  boost: {display_name: Boost, entitlements: [boost]}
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
			scale := catalog.UnitScale
			if line.Allowance == catalog.BalanceAllowance || line.Meter == catalog.RatedSpendMeter {
				scale = decScale(t, client, line.Unit)
			}
			require.Equal(t, parseDec(t, line.Capacity, scale)-parseDec(t, line.Used, scale)-parseDec(t, line.Held, scale), parseDec(t, line.Remaining, scale))
			return line
		}
	}
	t.Fatalf("customer %s has no limit %q", customer, key)
	return billing.CustomerAllowance{}
}

// setProductQuotaCapacity sets the amount of an allowance's last level, or
// of its base when it has none, keeping its other terms.
func setProductQuotaCapacity(t *testing.T, client *openrails.Client, key string, capacity int64) {
	t.Helper()
	prior, err := invoke[*billing.Allowance](t.Context(), client, "GetAllowance", key)
	require.NoError(t, err)
	params := billing.SetAllowanceParams{
		Amount: prior.Amount, Levels: prior.Levels, UsagePeriod: prior.UsagePeriod, Overage: prior.Overage, Overrun: prior.Overrun,
		MaxRolloverAmount: prior.MaxRolloverAmount, MinRolloverAmount: prior.MinRolloverAmount, PreserveOverageAtReset: prior.PreserveOverageAtReset,
		ExpectedRevision: &prior.Revision,
	}
	amount := catalog.AllowanceAmount(fmt.Sprint(capacity))
	if n := len(params.Levels); n > 0 {
		params.Levels[n-1].Amount = amount
	} else {
		params.Amount = amount
	}
	if prior.Meter != nil {
		params.Meter = *prior.Meter
	}
	_, err = invoke[*billing.Allowance](t.Context(), client, "SetAllowance", key, params)
	require.NoError(t, err)
}

func mustAllowances(t *testing.T, client *openrails.Client, customer billing.CustomerID) []billing.CustomerAllowance {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), client, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: customer})
	require.NoError(t, err)
	return page.Items
}

// allowanceKeys are the keys of the declared allowances among lines, in
// their order. Balance lines are left out: a customer has one for each
// wallet, real-currency account and unit it uses or can buy on account.
func allowanceKeys(lines []billing.CustomerAllowance) []string {
	out := []string{}
	for _, l := range lines {
		if l.Allowance != catalog.BalanceAllowance {
			out = append(out, l.Allowance)
		}
	}
	return out
}

// allowanceCapacities are the customer's lines' capacities by allowance key,
// balance lines aside.
func allowanceCapacities(lines []billing.CustomerAllowance) map[string]int64 {
	out := map[string]int64{}
	for _, l := range lines {
		if l.Allowance != catalog.BalanceAllowance {
			scale := catalog.UnitScale
			if l.Meter == catalog.RatedSpendMeter {
				scale = knownScale(l.Unit)
			}
			n, _ := l.Capacity.ParseInt64(scale)
			out[l.Allowance] = n
		}
	}
	return out
}

// allowanceLine is the customer's one line on the declared allowance key,
// whatever balance lines it has beside it.
func allowanceLine(t *testing.T, client *openrails.Client, customer billing.CustomerID, key string) billing.CustomerAllowance {
	t.Helper()
	var out []billing.CustomerAllowance
	for _, l := range mustAllowances(t, client, customer) {
		if l.Allowance == key {
			out = append(out, l)
		}
	}
	require.Len(t, out, 1, "one line on %s", key)
	return out[0]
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
		require.Equal(t, &catalog.UsagePeriod{Interval: "5 hours", Anchor: catalog.AnchorFirstUse, Kind: catalog.PeriodFixed}, five.UsagePeriod)
		require.Equal(t, catalog.OverrunAdmitWhilePositive, five.Overrun)
		require.Equal(t, catalog.OverageRefuse, five.Overage)
		require.Equal(t, ptr("session-tokens"), five.Meter)
		require.Equal(t, catalog.AllowanceAmount("0"), five.Amount)
		require.Equal(t, []catalog.AllowanceLevel{{Entitlement: "pro", Amount: "1000"}}, five.Levels)
		require.Equal(t, catalog.AllowanceAmount("0"), five.MaxRolloverAmount)
		weekly, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", "weekly")
		require.NoError(t, err)
		require.Equal(t, catalog.AllowanceAmount("5000"), weekly.Levels[1].Amount)

		first, err := invoke[*billing.ListPage[billing.Allowance]](t.Context(), a.alpha, "ListAllowances", billing.PageRequest{Limit: 1})
		require.NoError(t, err)
		require.Len(t, first.Items, 1)
		require.Equal(t, "five_hour", first.Items[0].Key)
		require.NotEmpty(t, first.Next)
		second, err := invoke[*billing.ListPage[billing.Allowance]](t.Context(), a.alpha, "ListAllowances", billing.PageRequest{Limit: 1, Cursor: first.Next})
		require.NoError(t, err)
		require.Equal(t, "weekly", second.Items[0].Key)

		dailyParams := billing.SetAllowanceParams{Meter: catalog.RatedSpendMeter, Amount: "0.0001 USD", UsagePeriod: &catalog.UsagePeriod{Interval: "1 month"}}
		daily, err := invoke[*billing.Allowance](t.Context(), a.alpha, "SetAllowance", "daily", dailyParams)
		require.NoError(t, err)
		require.Equal(t, catalog.OverrunRequireEstimate, daily.Overrun)
		require.EqualValues(t, 1, daily.Revision)
		require.Equal(t, ptr(catalog.RatedSpendMeter), daily.Meter)
		require.Equal(t, catalog.AllowanceAmount("0.0001 USD"), daily.Amount, "a currency amount reads back in major units")
		dailyParams.ExpectedRevision = ptr(int64(0))
		_, err = invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "daily", dailyParams)
		requireCode(t, err, billing.CodeRevisionMismatch)

		// A dashboard edit takes the allowance's current revision; the file,
		// applied again, puts its own terms back.
		edited, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "weekly", billing.SetAllowanceParams{Meter: *weekly.Meter, Amount: weekly.Amount, Levels: weekly.Levels,
			UsagePeriod: weekly.UsagePeriod, Overrun: catalog.OverrunRequireEstimate, ExpectedRevision: &weekly.Revision})
		require.NoError(t, err)
		require.Greater(t, edited.Revision, weekly.Revision)
		reconciled := applyAllowances(t, a.alphaRemote, allowancesCatalog+"  extra: {display_name: Extra}\n")
		require.Empty(t, reconciled.Failed)
		kept, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", "weekly")
		require.NoError(t, err)
		require.Equal(t, catalog.OverrunAdmitWhilePositive, kept.Overrun)
		allowanceProduct(t, a.alphaRemote, "extra")

		// A rollover allowance carries what is left up to its
		// max_rollover_amount at each reset.
		banked, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "banked", billing.SetAllowanceParams{Meter: "bank-tokens", Amount: "10",
			UsagePeriod: &catalog.UsagePeriod{Interval: "1 week"}, MaxRolloverAmount: "20"})
		require.NoError(t, err)
		require.Equal(t, catalog.AllowanceAmount("20"), banked.MaxRolloverAmount)
		status, raw := a.request(t, http.MethodGet, "/v1/catalog/allowances/banked", a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Contains(t, string(raw), `"max_rollover_amount":"20"`, "amounts travel as decimal strings")
		require.Contains(t, string(raw), `"usage_period":{"interval":"1 week","anchor":"calendar","kind":"fixed"}`, "the period reads back with its defaults")

		for _, invalid := range []string{
			"schema_version: 1\nmeters:\n  m: {event_type: e, aggregation: count}\nallowances:\n  x: {meter: m, amount: \"10\", rollover: true}\n",
			"schema_version: 1\nmeters:\n  m: {event_type: e, aggregation: count}\nallowances:\n  x: {meter: m, amount: \"10\", max_balance: 30}\n",
			"schema_version: 1\nmeters:\n  m: {event_type: e, aggregation: count}\nallowances:\n  x: {meter: m, issue_after_reset: {amount: 10}}\n",
			"schema_version: 1\nmeters:\n  m: {event_type: e, aggregation: count}\nallowances:\n  x: {meter: m, amount: \"10\", usage_period: {interval: \"1 hour\", window_seconds: 3600}}\n",
			"schema_version: 1\nallowances:\n  balance: {amount: \"1 CREDITS\"}\n",
			"schema_version: 1\nallowances:\n  spend: {amount: \"1 USD\", counts: [{meter: input-tokens}]}\n",
			"schema_version: 1\nallowances:\n  forever: {meter: m, amount: \"1\", usage_period: {kind: lifetime}}\n",
			"schema_version: 1\nproducts:\n  pro: {allowances: {weekly: \"-1\"}}\n",
			"schema_version: 1\nallowances:\n  weekly: {product: pro, meter: input-tokens, amount: \"1\"}\n",
			"schema_version: 1\nallowances:\n  weekly: {tier: free, meter: input-tokens, amount: \"1\"}\n",
		} {
			_, err := catalog.ParseApplicationYAML([]byte(invalid))
			require.Error(t, err, invalid)
		}
		week := &catalog.UsagePeriod{Interval: "1 week"}
		for key, params := range map[string]billing.SetAllowanceParams{
			"balance":   {Meter: "input-tokens", Amount: "1"},
			"spend":     {Meter: "input-tokens", Amount: "1 USD", UsagePeriod: week},
			"unmetered": {Meter: "undeclared", Amount: "1", UsagePeriod: week},
			"negative":  {Meter: "bank-tokens", Amount: "-2", UsagePeriod: week},
			"fraction":  {Meter: "bank-tokens", Amount: "1.0000001", UsagePeriod: week},
			"dollars":   {Amount: "10 USD", UsagePeriod: week},
			"minute":    {Meter: "bank-tokens", Amount: "1", UsagePeriod: &catalog.UsagePeriod{Interval: "1m"}},
			// What an allowance with overage charge includes lapses with its
			// window.
			"charged": {Meter: "bank-tokens", Amount: "1", UsagePeriod: week, Overage: catalog.OverageCharge, MaxRolloverAmount: "1"},
			// Rated spend keeps no window start of its own, and only a balance
			// rolls over.
			"first-spend":    {Meter: catalog.RatedSpendMeter, Amount: "1 USD", UsagePeriod: &catalog.UsagePeriod{Interval: "1 hour", Anchor: catalog.AnchorFirstUse}},
			"banked-spend":   {Meter: catalog.RatedSpendMeter, Amount: "1 USD", UsagePeriod: &catalog.UsagePeriod{Interval: "1 month"}, MaxRolloverAmount: "2 USD"},
			"banked-rate":    {Meter: "bank-tokens", Amount: "1", UsagePeriod: &catalog.UsagePeriod{Interval: "1 minute", Kind: catalog.PeriodRolling}, MaxRolloverAmount: "2"},
			"banked-counter": {Meter: "bank-tokens", Amount: "1", UsagePeriod: &catalog.UsagePeriod{Interval: "1 hour"}, MaxRolloverAmount: "2"},
			"banked-inverse": {Meter: "bank-tokens", Amount: "10", UsagePeriod: week, MaxRolloverAmount: "5", MinRolloverAmount: "6"},
		} {
			_, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", key, params)
			require.ErrorIs(t, err, billing.ErrInvalid, key)
			_, err = invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", key)
			require.ErrorIs(t, err, billing.ErrNotFound, key)
		}
		// An allowance naming an undeclared meter fails alone; the product
		// whose entitlement its level names applies.
		document, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  ghost: {display_name: Ghost, entitlements: [ghost]}\nallowances:\n  ghost_limit: {meter: undeclared, amount: \"0\", levels: [{entitlement: ghost, amount: \"1\"}], usage_period: {interval: \"1 week\"}}\n"))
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
		const document = "schema_version: 1\nmeters:\n  tokens: {event_type: chat, value_property: tokens, aggregation: sum}\nallowances:\n  weekly:\n    amount: \"100\"\n    meter: tokens\n    rate_cards: [{meter: tokens, price: {model: per_unit, per_unit: {unit_amount: \"1\"}}}]\n"
		_, err := catalog.ParseApplicationYAML([]byte(document))
		require.ErrorContains(t, err, `unknown field "rate_cards"`)
		status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, json.RawMessage(`{"schema_version": 1,
			"meters": {"tokens": {"event_type": "chat", "value_property": "tokens", "aggregation": "sum"}},
			"allowances": {"weekly": {"amount": "100", "meter": "tokens", "rate_cards": [{"meter": "tokens", "price": {"model": "per_unit", "per_unit": {"unit_amount": "1"}}}]}}}`))
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `unknown field \"rate_cards\"`, "the refusal names the field")
		_, err = invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", "weekly")
		requireCode(t, err, billing.CodeAllowanceNotFound)
		meters, err := invoke[*billing.ListPage[billing.Meter]](t.Context(), a.alphaRemote, "ListMeters", billing.PageRequest{})
		require.NoError(t, err)
		require.Empty(t, meters.Items, "the refused document applied nothing")

		applyAllowances(t, a.alphaRemote, strings.Replace(document, `rate_cards: [{meter: tokens, price: {model: per_unit, per_unit: {unit_amount: "1"}}}]`, `usage_period: {interval: "1 week"}`, 1))
		weekly, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", "weekly")
		require.NoError(t, err)
		require.Equal(t, ptr("tokens"), weekly.Meter)
	})

	t.Run("OR-J23-S08/the-last-qualifying-level-is-the-line-and-losing-the-product-ends-it", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, allowancesCatalog)
		customer := billing.CustomerID(uuid.New())
		none, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), w.alpha, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Equal(t, map[string]int64{"five_hour": 0, "weekly": 0}, allowanceCapacities(none.Items), "a base of zero with no level gives none, and binds")
		boosted := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, boosted, "boost", 24)
		only, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), w.alpha, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: boosted})
		require.NoError(t, err)
		require.Equal(t, map[string]int64{"five_hour": 0, "weekly": 1500 * catalog.Unit}, allowanceCapacities(only.Items), "boost's level gives the week alone")
		pro := grantAllowanceProduct(t, w.alpha, customer, "pro", 24*30)
		grantAllowanceProduct(t, w.alpha, customer, "boost", 24)
		page, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), w.alpha, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Equal(t, []string{"five_hour", "weekly"}, allowanceKeys(page.Items), "pro's levels give both keys")
		weekly := customerAllowance(t, w.alpha, customer, "weekly")
		same(t, billing.CustomerAllowance{CustomerID: customer, Allowance: "weekly", Meter: "input-tokens", Unit: "input_tokens", Capacity: decQty(5000 * catalog.Unit), Used: decQty(0), Held: decQty(0), Remaining: decQty(5000 * catalog.Unit)}, weekly,
			"pro's level, listed after boost's, is the customer's amount: never a sum")
		require.Equal(t, decQty(1000*catalog.Unit), customerAllowance(t, w.alpha, customer, "five_hour").Capacity)
		w.clock.Advance(25 * time.Hour)
		require.Equal(t, decQty(5000*catalog.Unit), customerAllowance(t, w.alpha, customer, "weekly").Capacity, "a lapsed product gives nothing")
		require.NoError(t, w.alpha.Access().Revoke(t.Context(), pro.ID, billing.RevokeProductAccessParams{Reason: "plan ended"}))
		ended, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), w.alpha, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Equal(t, map[string]int64{"five_hour": 0, "weekly": 0}, allowanceCapacities(ended.Items), "a revoked product gives nothing: each line refuses what it counts")
		other := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, other, "boost", 24)
		require.Equal(t, decQty(1500*catalog.Unit), customerAllowance(t, w.alpha, other, "weekly").Capacity, "capacity is per customer")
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
		require.Equal(t, decQty(5000*catalog.Unit), customerAllowance(t, a.alpha, customer, "weekly").Capacity)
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
		require.Equal(t, decQty(5000*catalog.Unit), weekly.Capacity)
		require.Nil(t, weekly.WindowStartsAt, "the refused request opens no first-use window")
	})

	t.Run("OR-J23-S11/allowance-reads-and-refills-stay-within-their-merchant-and-customer", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alphaRemote, strings.Replace(allowancesCatalog,
			`usage_period: {interval: "1 week", anchor: first_use}`, `usage_period: {interval: "1 week"}`, 1))
		applyAllowances(t, a.betaRemote, "schema_version: 1\nmeters:\n  input-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum}\n"+
			"allowances:\n  weekly: {meter: input-tokens, amount: \"0\", levels: [{entitlement: basic, amount: \"7\"}], usage_period: {interval: \"1 week\"}}\n"+
			"  spend: {meter: rated-spend, amount: \"0 USD\", levels: [{entitlement: basic, amount: \"0.000007 USD\"}], usage_period: {interval: \"1 week\"}}\n"+
			"products:\n  basic: {display_name: Basic, entitlements: [basic]}\n")
		alice, bob := billing.CustomerID(uuid.MustParse(a.alice.ID)), billing.CustomerID(uuid.MustParse(a.bob.ID))
		grantAllowanceProduct(t, a.alphaRemote, alice, "pro", 24*30)
		params := billing.RefillCustomerAllowanceParams{Allowance: "weekly", SourceID: "same-key", Reason: "support ticket"}
		alpha, err := invoke[*billing.CustomerAllowance](t.Context(), a.alphaRemote, "RefillCustomerAllowance", alice, params)
		require.NoError(t, err)
		require.Equal(t, decQty(5000*catalog.Unit), alpha.Capacity)

		foreign, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), a.betaRemote, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: alice})
		require.NoError(t, err)
		require.Equal(t, []string{"spend", "weekly"}, allowanceKeys(foreign.Items), "the other merchant lists its own allowances")
		for _, line := range foreign.Items {
			require.Equal(t, catalog.Decimal("0"), line.Capacity, "%s: only the merchant's own products raise its amounts", line.Allowance)
		}
		_, err = invoke[*billing.CustomerAllowance](t.Context(), a.betaRemote, "RefillCustomerAllowance", alice, params)
		requireCode(t, err, billing.CodeAllowanceNotGranted)
		grantAllowanceProduct(t, a.betaRemote, alice, "basic", 24*30)
		a.clock.Advance(time.Second)
		beta, err := invoke[*billing.CustomerAllowance](t.Context(), a.betaRemote, "RefillCustomerAllowance", alice, params)
		require.NoError(t, err)
		require.Equal(t, []string{"spend", "weekly"}, allowanceKeys(mustAllowances(t, a.betaRemote, alice)), "a merchant reads its own limits only")
		require.Equal(t, decQty(7*catalog.Unit), beta.Capacity)
		same(t, *alpha, customerAllowance(t, a.alphaRemote, alice, "weekly"), "the other merchant refilled its own balance")
		// Rated spend is a cap, never refilled.
		_, err = invoke[*billing.CustomerAllowance](t.Context(), a.betaRemote, "RefillCustomerAllowance", alice, billing.RefillCustomerAllowanceParams{Allowance: "spend", SourceID: "spend", Reason: "support ticket"})
		requireCode(t, err, billing.CodeInvalidParam)
		_, err = invoke[*billing.CustomerAllowance](t.Context(), a.betaRemote, "RefillCustomerAllowance", alice, billing.RefillCustomerAllowanceParams{Allowance: "five_hour", SourceID: "foreign", Reason: "support ticket"})
		requireCode(t, err, billing.CodeAllowanceNotFound)
		for _, line := range mustAllowances(t, a.alphaRemote, bob) {
			if line.Allowance != catalog.BalanceAllowance {
				require.Equal(t, catalog.Decimal("0"), line.Capacity, "%s: a customer's capacity is its own", line.Allowance)
			}
		}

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
		require.Equal(t, decQty(5000*catalog.Unit), own.Items[1].Capacity)
		require.Contains(t, string(raw), `"capacity":"5000"`, "quantities travel as decimal strings")
		require.Contains(t, string(raw), `"next_cursor":null`)

		grantAllowanceProduct(t, a.alphaRemote, bob, "boost", 24*30)
		status, raw = a.request(t, http.MethodGet, "/v1/me/allowances", a.bobToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var bobs billing.ListPage[billing.CustomerAllowance]
		require.NoError(t, json.Unmarshal(raw, &bobs))
		require.Equal(t, map[string]int64{"five_hour": 0, "weekly": 1500 * catalog.Unit}, allowanceCapacities(bobs.Items), "a customer reads the amounts its levels give it")
		for _, line := range bobs.Items {
			require.Equal(t, bob, line.CustomerID, "a customer reads only its own limits")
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
		applyAllowances(t, a.alphaRemote, `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
  work-month: {event_type: work, value_property: units, aggregation: sum}
products:
  free: {display_name: Free, tier_group: plans, tier_rank: 1, entitlements: [free]}
  pro: {display_name: Pro, tier_group: plans, tier_rank: 2, entitlements: [pro]}
  proplus: {display_name: ProPlus, tier_group: plans, tier_rank: 3, entitlements: [proplus]}
  metered: {display_name: Metered, prices: {work: {kind: metered, currency: USD, metered: {meter: work, pricing: {model: dynamic}}}}}
allowances:
  month: {meter: work-month, amount: "0", levels: [{entitlement: free, amount: "100"}], usage_period: {interval: "1 month"}}
  week: {meter: work, amount: "0", levels: [{entitlement: pro, amount: "60"}, {entitlement: proplus, amount: "100"}], usage_period: {interval: "1 week"}}
`)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, a.alphaRemote, customer, "free", 24*30)
		grantAllowanceProduct(t, a.alphaRemote, customer, "pro", 24*30)
		report := func(key string, units int64, admitted *time.Time) billing.UsageEvent {
			return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(),
				Currency: "USD", EventType: "work", Properties: billing.UsageProperties{"units": units}, Amount: ptr(decUSD(0)),
				Source: "critical", ID: key, AdmittedAt: admitted}
		}
		settleUsage(t, a.alpha, newStream(), report("usage", 55, nil))
		free := customerAllowance(t, a.alpha, customer, "month")
		require.Equal(t, decQty(55*catalog.Unit), free.Used)
		same(t, ptr(time.Date(start.Year(), start.Month()+1, 1, 0, 0, 0, 0, time.UTC)), free.ResetsAt)
		// The month and the week meter their own units: both bind.
		require.Equal(t, []string{"month", "week"}, allowanceKeys(mustAllowances(t, a.alpha, customer)))
		pro := customerAllowance(t, a.alpha, customer, "week")
		require.Equal(t, decQty(55*catalog.Unit), pro.Used)
		require.Equal(t, decQty(5*catalog.Unit), pro.Remaining)
		settleUsage(t, a.alpha, newStream(), report("finish-pro", 5, nil))
		require.Equal(t, decQty(0), customerAllowance(t, a.alpha, customer, "week").Remaining)
		require.Equal(t, decQty(40*catalog.Unit), customerAllowance(t, a.alpha, customer, "month").Remaining)
		grantAllowanceProduct(t, a.alphaRemote, customer, "proplus", 24*30)
		require.Equal(t, []string{"month", "week"}, allowanceKeys(mustAllowances(t, a.alpha, customer)),
			"proplus's level, listed last, raises the week")
		upgraded := customerAllowance(t, a.alpha, customer, "week")
		require.Equal(t, decQty(100*catalog.Unit), upgraded.Capacity)
		require.Equal(t, decQty(60*catalog.Unit), upgraded.Used, "what the week used stays used: the balance moved by the amounts' difference")
		require.Empty(t, storedBalances(t, a.world, customer), "the upgrade is read, never written, and the synced usage is the store's")
		require.Equal(t, decQty(40*catalog.Unit), upgraded.Remaining)
		same(t, ptr(monday), upgraded.WindowStartsAt)
		same(t, ptr(monday.AddDate(0, 0, 7)), upgraded.ResetsAt)

		admitted := a.clock.Now()
		heldLease := newStream()
		syncUsage(t, a.alpha, billing.SyncUsageParams{StreamID: heldLease, Holds: []billing.UsageHold{{CustomerID: customer, Allowance: "week", Unit: "work", Amount: decQty(9 * catalog.Unit)}}})
		a.clock.Advance(10 * time.Microsecond)
		path := "/v1/admin/customers/" + customer.String() + "/allowance-refills"
		params := billing.RefillCustomerAllowanceParams{Allowance: "week", SourceID: "new-allowance", Reason: "outage credit"}
		reset := func() billing.CustomerAllowance {
			status, raw := a.request(t, http.MethodPost, path, a.alphaKey.Secret, params)
			require.Equal(t, http.StatusOK, status, string(raw))
			var result billing.CustomerAllowance
			require.NoError(t, json.Unmarshal(raw, &result))
			return result
		}
		// Staff say why: a refill without a reason is refused and fills nothing.
		_, err := invoke[*billing.CustomerAllowance](t.Context(), a.alphaRemote, "RefillCustomerAllowance", customer, billing.RefillCustomerAllowanceParams{Allowance: "week", SourceID: "no-reason"})
		require.Equal(t, ptr("reason"), requireCode(t, err, billing.CodeInvalidParam).Param)
		require.Equal(t, decQty(60*catalog.Unit), customerAllowance(t, a.alpha, customer, "week").Used)
		// A refill fills the week's balance and keeps the calendar week; its
		// source_id is the refill's, whichever allowance names it.
		fresh := reset()
		require.Equal(t, upgraded.Capacity, fresh.Capacity)
		same(t, ptr(monday), fresh.WindowStartsAt)
		same(t, upgraded.ResetsAt, fresh.ResetsAt)
		require.Equal(t, decQty(0), fresh.Used)
		require.Equal(t, decQty(9*catalog.Unit), fresh.Held)
		require.Equal(t, decQty(91*catalog.Unit), fresh.Remaining)
		_, err = invoke[*billing.CustomerAllowance](t.Context(), a.alphaRemote, "RefillCustomerAllowance", customer, billing.RefillCustomerAllowanceParams{Allowance: "month", SourceID: params.SourceID, Reason: params.Reason})
		requireCode(t, err, billing.CodeIdempotencyKeyReused)

		// Usage admitted before the refill and settled after it is taken from
		// the refilled week: a calendar refill starts no window of its own.
		settleUsage(t, a.alpha, heldLease, report("capture-old-hold", 9, &admitted))
		require.Equal(t, decQty(9*catalog.Unit), customerAllowance(t, a.alpha, customer, "week").Used)
		a.clock.Advance(time.Second)
		settleUsage(t, a.alpha, newStream(), report("after-refill", 8, nil))
		replayed := reset()
		same(t, fresh.WindowStartsAt, replayed.WindowStartsAt)
		require.Equal(t, decQty(17*catalog.Unit), replayed.Used, "a replayed refill fills nothing again")
		require.Equal(t, decQty(0), replayed.Held)
		require.EqualValues(t, 77*catalog.Unit, readUsage(t, a.world, a.alpha.MerchantID()).Quantity)
	})
}
