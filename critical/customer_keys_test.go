//go:build integration

package critical_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// A customer's key is the merchant's own identifier for it: usage and the
// customer's usage reads may name the customer by it instead of its id.

// setKey sets customer's key, or clears it with null.
func setKey(t *testing.T, client *openrails.Client, customer billing.CustomerID, key catalog.Field[string]) (*billing.CustomerSettingsResult, error) {
	t.Helper()
	return client.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{Key: key})
}

// byKey is input naming its customer by key instead of id.
func byKey(input billing.UsageEvent, key string) billing.UsageEvent {
	input.CustomerID, input.CustomerKey = billing.CustomerID{}, key
	return input
}

func TestCustomerKeys(t *testing.T) {
	t.Run("OR-J07-S33/a-key-shaped-like-a-uuid-is-refused-and-two-customers-of-one-merchant-cannot-share-a-key", func(t *testing.T) {
		w := newWorld(t)
		alice, bob := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		id := uuid.NewString()
		for _, key := range []string{id, strings.ToUpper(id), strings.ReplaceAll(id, "-", ""), "urn:uuid:" + id, "{" + id + "}",
			"", strings.Repeat("k", billing.MaxCustomerKeyBytes+1), " padded", "padded ", "tab\tinside", "nul\x00inside", "zero​width", ".", ".."} {
			_, err := setKey(t, w.alpha, alice, catalog.Value(key))
			require.Equal(t, "key", *requireCode(t, err, billing.CodeInvalidParam).Param, "%q", key)
		}

		// A key is the customer's, on its record and in lists.
		saved, err := setKey(t, w.alpha, alice, catalog.Value("acct-42"))
		require.NoError(t, err)
		require.Equal(t, ptr("acct-42"), saved.Key)
		read, err := w.alpha.Customers().Get(t.Context(), alice)
		require.NoError(t, err)
		require.Equal(t, ptr("acct-42"), read.Key)
		listed, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), w.alpha, "ListCustomers", billing.CustomerListParams{IDs: []billing.CustomerID{alice}})
		require.NoError(t, err)
		require.Len(t, listed.Items, 1)
		require.Equal(t, ptr("acct-42"), listed.Items[0].Key)

		// Another customer of the merchant cannot hold it.
		saved, err = setKey(t, w.alpha, bob, catalog.Value(strings.Repeat("k", billing.MaxCustomerKeyBytes)))
		require.NoError(t, err)
		_, err = setKey(t, w.alpha, bob, catalog.Value("acct-42"))
		require.Equal(t, "key", *requireCode(t, err, billing.CodeCustomerKeyTaken).Param)
		read, err = w.alpha.Customers().Get(t.Context(), bob)
		require.NoError(t, err)
		require.Equal(t, saved.Key, read.Key, "bob keeps his own key")

		// Setting the same key again changes nothing, nor does an update
		// naming no key.
		_, err = setKey(t, w.alpha, alice, catalog.Value("acct-42"))
		require.NoError(t, err)
		saved, err = w.alpha.Customers().Update(t.Context(), alice, billing.UpdateCustomerParams{})
		require.NoError(t, err)
		require.Equal(t, ptr("acct-42"), saved.Key)

		// Keys are the merchant's own: another merchant's customer may hold it.
		_, err = setKey(t, w.beta, billing.CustomerID(uuid.New()), catalog.Value("acct-42"))
		require.NoError(t, err)
	})

	t.Run("OR-J07-S34/a-cleared-key-no-longer-resolves", func(t *testing.T) {
		w := newWorld(t)
		walletMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		_, err := setKey(t, w.alpha, customer, catalog.Value("acct-cleared"))
		require.NoError(t, err)
		stream := newStream()
		settleUsage(t, w.alpha, stream, byKey(walletInput(customer, "while-held", 1), "acct-cleared"))
		walletBalance(t, w.alpha, customer, 900, 100, 1000)
		report := billing.GetUsageParams{Currency: walletUnit}
		_, err = invoke[*billing.Usage](t.Context(), w.alpha, "GetUsage", "acct-cleared", report)
		require.NoError(t, err)

		saved, err := setKey(t, w.alpha, customer, catalog.Null[string]())
		require.NoError(t, err)
		require.Nil(t, saved.Key)
		read, err := w.alpha.Customers().Get(t.Context(), customer)
		require.NoError(t, err)
		require.Nil(t, read.Key)

		// Usage naming it is refused and charges nothing; a read by it finds
		// no one.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: []billing.UsageEvent{byKey(walletInput(customer, "after-clearing", 1), "acct-cleared")}})
		refused := refusedItem(t, out, 0)
		require.Equal(t, http.StatusNotFound, refused.Status)
		require.Equal(t, billing.CodeCustomerNotFound, refused.Error.Code)
		require.Equal(t, "events[0].customer_key", *refused.Error.Param)
		walletBalance(t, w.alpha, customer, 900, 100, 1000)
		_, err = invoke[*billing.Usage](t.Context(), w.alpha, "GetUsage", "acct-cleared", report)
		requireCode(t, err, billing.CodeCustomerNotFound)

		// Another customer may take it, and its account deletion lets it go.
		other := billing.CustomerID(uuid.New())
		_, err = setKey(t, w.alpha, other, catalog.Value("acct-cleared"))
		require.NoError(t, err)
		require.NoError(t, w.alpha.Customers().Delete(t.Context(), other))
		read, err = w.alpha.Customers().Get(t.Context(), other)
		require.NoError(t, err)
		require.Nil(t, read.Key, "an erasure clears the merchant's key for the customer")
		_, err = invoke[*billing.Usage](t.Context(), w.alpha, "GetUsage", "acct-cleared", report)
		requireCode(t, err, billing.CodeCustomerNotFound)
		_, err = setKey(t, w.alpha, customer, catalog.Value("acct-cleared"))
		require.NoError(t, err, "the key is free again")
	})
}

func TestUsageByCustomerKey(t *testing.T) {
	t.Run("OR-J24-S132/a-usage-item-naming-its-customer-by-key-bills-that-customer", func(t *testing.T) {
		w := newWorld(t, calendarMonths, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.BillingPolicy = &billing.BillingPolicy{BillingPolicyTerms: billing.BillingPolicyTerms{BadSpendWindows: &[]billing.BudgetWindow{{Key: "hourly", WindowSeconds: 3600, Limit: 100, Currency: "USD"}}}}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		// Dollars, which the grace window counts in: owed, as no wallet
		// holds them.
		customer := billing.CustomerID(uuid.New())
		usageMeter(t, w.alpha, 100)
		_, err := setKey(t, w.alpha, customer, catalog.Value("acct-billed"))
		require.NoError(t, err)

		// Usage by key is the customer's: pending on its account and stored
		// under its id.
		settleUsage(t, w.alpha, newStream(), byKey(usageInput(customer, "by-key", 2), "acct-billed"))
		balance(t, w.alpha, customer, -200, 200, 0)
		require.Equal(t, [][]string{{customer.String(), "succeeded"}},
			storeRows(t, w, "SELECT toString(customer_id), toString(outcome) FROM {db}.usage_events FINAL WHERE merchant_id = {m}"))

		// A failed item by key is charged within the customer's own grace:
		// 100 forgiven, the 300 left owed at once.
		failed := byKey(usageInput(customer, "failed-by-key", 0), "acct-billed")
		failed.Outcome, failed.Amount = billing.UsageFailed, ptr(int64(400))
		settleUsage(t, w.alpha, newStream(), failed)
		balance(t, w.alpha, customer, -500, 200, 0)
		require.EqualValues(t, 300, owed(t, w.alpha, customer))

		// The period's end posts its usage to the customer.
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		balance(t, w.alpha, customer, -500, 0, 0)
		require.EqualValues(t, 500, owed(t, w.alpha, customer))
	})

	t.Run("OR-J24-S133/an-item-naming-an-unknown-key-is-refused-alone-and-the-rest-of-the-sync-settles", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		_, err := setKey(t, w.alpha, customer, catalog.Value("acct-known"))
		require.NoError(t, err)
		both := byKey(walletInput(customer, "both", 4), "acct-known")
		both.CustomerID = customer
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Events: []billing.UsageEvent{byKey(walletInput(customer, "known", 2), "acct-known"),
			byKey(walletInput(customer, "unknown", 3), "acct-unknown"),
			both,
			byKey(walletInput(customer, "uuid-shaped", 5), uuid.NewString()),
			walletInput(customer, "by-id", 1)}})
		require.Len(t, out.Refused, 3)
		for _, want := range []struct {
			index  int
			status int
			code   billing.ErrorCode
		}{{1, http.StatusNotFound, billing.CodeCustomerNotFound}, {2, http.StatusBadRequest, billing.CodeInvalidParam}, {3, http.StatusBadRequest, billing.CodeInvalidParam}} {
			refused := refusedItem(t, out, want.index)
			require.Equal(t, want.status, refused.Status, "event %d", want.index)
			require.Equal(t, want.code, refused.Error.Code, "event %d", want.index)
			require.Equal(t, fmt.Sprintf("events[%d].customer_key", want.index), *refused.Error.Param)
		}
		walletBalance(t, w.alpha, customer, 700, 300, 1000)
		require.Equal(t, [][]string{{"both", "invalid_param"}, {"unknown", "customer_not_found"}, {"uuid-shaped", "invalid_param"}},
			storeRows(t, w, "SELECT id, toString(refusal) FROM {db}.usage_events FINAL WHERE merchant_id = {m} AND outcome = 'refused' ORDER BY id"))
	})

	t.Run("OR-J24-S134/a-usage-read-by-key-answers-what-the-read-by-id-answers", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		// Any printable text is a key: its path segment is escaped.
		const key = "org/acct 7?ü"
		_, err := setKey(t, w.alpha, customer, catalog.Value(key))
		require.NoError(t, err)
		settleUsage(t, w.alpha, newStream(), walletInput(customer, "read-1", 2), byKey(walletInput(customer, "read-2", 3), key))

		now := w.clock.Now()
		report := billing.GetUsageParams{Currency: walletUnit, GroupBy: billing.UsageByEventType, From: now.Add(-time.Hour), To: now.Add(time.Hour)}
		byID, err := invoke[*billing.Usage](t.Context(), w.alpha, "GetUsage", customer, report)
		require.NoError(t, err)
		require.Len(t, byID.Rows, 1)
		require.EqualValues(t, 500, byID.Rows[0].Amount)
		require.EqualValues(t, 2, byID.Rows[0].EventCount)
		read, err := invoke[*billing.Usage](t.Context(), w.alpha, "GetUsage", key, report)
		require.NoError(t, err)
		same(t, *byID, *read)

		series := billing.GetUsageSeriesParams{Currency: walletUnit, Interval: billing.UsageByHour, From: now.Add(-time.Hour), To: now.Add(time.Hour)}
		seriesByID, err := invoke[*billing.UsageSeries](t.Context(), w.alpha, "GetUsageSeries", customer, series)
		require.NoError(t, err)
		seriesByKey, err := invoke[*billing.UsageSeries](t.Context(), w.alpha, "GetUsageSeries", key, series)
		require.NoError(t, err)
		same(t, *seriesByID, *seriesByKey)

		// A key no customer of the merchant holds finds no one; a reference no
		// key can be is malformed.
		_, err = invoke[*billing.Usage](t.Context(), w.beta, "GetUsage", key, report)
		requireCode(t, err, billing.CodeCustomerNotFound)
		_, err = invoke[*billing.Usage](t.Context(), w.alpha, "GetUsage", "acct-nobody", report)
		requireCode(t, err, billing.CodeCustomerNotFound)
		_, err = invoke[*billing.UsageSeries](t.Context(), w.alpha, "GetUsageSeries", "acct-nobody", series)
		requireCode(t, err, billing.CodeCustomerNotFound)
		_, err = invoke[*billing.Usage](t.Context(), w.alpha, "GetUsage", strings.Repeat("k", billing.MaxCustomerKeyBytes+1), report)
		requireCode(t, err, billing.CodeInvalidCustomerID)
	})
}
