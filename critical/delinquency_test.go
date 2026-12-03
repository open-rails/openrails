//go:build integration

package critical_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
)

// transitionOf is a delinquency event's from and to states.
func transitionOf(t *testing.T, e billing.Event) (from, to string) {
	t.Helper()
	var data struct {
		From string `json:"from_state"`
		To   string `json:"to_state"`
	}
	require.NoError(t, json.Unmarshal(e.Data, &data))
	return data.From, data.To
}

// eventsOf are the merchant's events of kind, in the order recorded.
func eventsOf(t *testing.T, client *openrails.Client, kind string) []billing.Event {
	t.Helper()
	page, err := invoke[*billing.EventPage](t.Context(), client, "ListEvents", billing.EventListParams{Types: []string{kind}, Limit: 100})
	require.NoError(t, err)
	return page.Events
}

// usageInvoicesOf are the customer's usage invoices, by due date.
func usageInvoicesOf(t *testing.T, a *authorityWorld, customer billing.CustomerID) []billing.Invoice {
	t.Helper()
	rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
	require.NoError(t, err)
	for _, o := range rows.Items {
		require.NotNil(t, o.Usage)
	}
	slices.SortFunc(rows.Items, func(x, y billing.Invoice) int { return x.Usage.DueAt.Compare(y.Usage.DueAt) })
	return rows.Items
}

// delinquencyRefusal is the delinquency refusal of a request the customer
// makes now, nil when admitted for it.
func delinquencyRefusal(t *testing.T, a *authorityWorld, customer billing.CustomerID) *billing.Refusal {
	t.Helper()
	out := syncUsage(t, a.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{computeView(customer)}})
	if r := out.LimitSets[0].Refusal; r != nil && r.DenyCode == billing.DenyDelinquentUnpaidInvoice {
		return r
	}
	return nil
}

func TestDelinquency(t *testing.T) {
	t.Run("OR-J26-S67/grace-at-the-due-date-and-delinquent-at-the-grace-end-are-read-at-once-and-told-once-at-their-instants", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, true, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.ArrearsGraceDays = ptr(2)
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		oneUsage(t, a.alpha, usageInput(customer, "owed-through-grace", 3))
		a.clock.Advance(time.Second)
		fleet := quietFleet(t, a.world)
		runUsageDue(t, fleet)
		due := oneUsageInvoice(t, a, customer).Usage.DueAt
		graceEnds := due.Add(48 * time.Hour)

		advanceTo(a.world, due.Add(time.Hour))
		require.False(t, runPass(t, fleet))
		grace := eventsOf(t, a.alpha, "delinquency.grace")
		require.Len(t, grace, 1, "the pass tells the invoice falling due")
		require.True(t, grace[0].OccurredAt.Equal(due), "dated at its due date, not the pass: %s", grace[0].OccurredAt)
		from, to := transitionOf(t, grace[0])
		require.Equal(t, []string{"current", "grace"}, []string{from, to})
		require.False(t, oneUsageInvoice(t, a, customer).Usage.Delinquent)
		require.Nil(t, delinquencyRefusal(t, a, customer), "grace refuses nothing")

		// Past the grace end, before any pass: every reader computes it.
		advanceTo(a.world, graceEnds.Add(time.Minute))
		require.True(t, oneUsageInvoice(t, a, customer).Usage.Delinquent, "read from the invoice, no pass needed")
		require.NotNil(t, delinquencyRefusal(t, a, customer), "admission refuses at once")
		require.Empty(t, eventsOf(t, a.alpha, "delinquency.entered"))

		require.False(t, runPass(t, fleet))
		entered := eventsOf(t, a.alpha, "delinquency.entered")
		require.Len(t, entered, 1)
		require.True(t, entered[0].OccurredAt.Equal(graceEnds), "dated at the grace end: %s", entered[0].OccurredAt)
		from, to = transitionOf(t, entered[0])
		require.Equal(t, []string{"grace", "delinquent"}, []string{from, to})
		require.Len(t, eventsOf(t, a.alpha, "account_delinquent"), 1, "the customer is told")

		a.clock.Advance(time.Hour)
		require.False(t, runPass(t, fleet))
		require.Len(t, eventsOf(t, a.alpha, "delinquency.grace"), 1, "told once")
		require.Len(t, eventsOf(t, a.alpha, "delinquency.entered"), 1, "told once")
		require.Len(t, eventsOf(t, a.alpha, "account_delinquent"), 1, "told once")
	})

	t.Run("OR-J26-S68", func(t *testing.T) {
		for _, disposition := range []string{"paid", "waived", "uncollectible"} {
			t.Run(disposition, func(t *testing.T) {
				a, p, customer := usageBillingWorld(t, true, func(w *world) {
					m := cfgMerchant(w.cfg, "alpha")
					m.ArrearsGraceDays = ptr(2)
					setCfgMerchant(&w.cfg, "alpha", m)
				})
				oneUsage(t, a.alpha, usageInput(customer, "settled-in-grace", 3))
				a.clock.Advance(time.Second)
				fleet := quietFleet(t, a.world)
				runUsageDue(t, fleet)
				invoice := oneUsageInvoice(t, a, customer)
				// Overdue an hour, and no pass has run since its due date.
				advanceTo(a.world, invoice.Usage.DueAt.Add(time.Hour))
				var err error
				switch disposition {
				case "paid":
					_, err = invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: 30_000_000, TransactionID: "bank-in-grace"})
				case "waived":
					_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "WaiveInvoiceBalance", invoice.ID)
				case "uncollectible":
					_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "MarkInvoiceUncollectible", invoice.ID)
				}
				require.NoError(t, err)
				told := func() (grace, cleared []billing.Event) {
					return eventsOf(t, a.alpha, "delinquency.grace"), eventsOf(t, a.alpha, "delinquency.cleared")
				}
				grace, cleared := told()
				require.Len(t, grace, 1, "the change tells the grace no pass told first")
				require.True(t, grace[0].OccurredAt.Equal(invoice.Usage.DueAt), "dated at the due date: %s", grace[0].OccurredAt)
				require.Len(t, cleared, 1, "the change clears the customer")
				from, to := transitionOf(t, cleared[0])
				require.Equal(t, []string{"grace", "current"}, []string{from, to})
				require.Empty(t, eventsOf(t, a.alpha, "account_delinquency_cleared"), "never delinquent, so not told of leaving it")
				require.Nil(t, delinquencyRefusal(t, a, customer))

				require.False(t, runPass(t, fleet))
				grace, cleared = told()
				require.Len(t, grace, 1)
				require.Len(t, cleared, 1)
				p.money(t, 0, 0)
			})
		}
	})

	t.Run("OR-J26-S69/a-debt-below-the-floor-stays-in-grace-and-the-invoice-that-reaches-it-makes-the-customer-delinquent-at-its-due-date", func(t *testing.T) {
		// No grace; the floor is $20, above the first invoice's $10.
		a, _, customer := usageBillingWorld(t, true, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.UsageBilling.Currencies[0].DelinquencyFloor = ptr(int64(20_000_000))
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		oneUsage(t, a.alpha, usageInput(customer, "below-the-floor", 1))
		fleet := quietFleet(t, a.world)
		a.clock.Advance(13 * time.Hour)
		runUsageDue(t, fleet)
		first := oneUsageInvoice(t, a, customer)
		require.EqualValues(t, 10_000_000, first.Total)

		advanceTo(a.world, first.Usage.DueAt.Add(30*time.Minute))
		require.False(t, oneUsageInvoice(t, a, customer).Usage.Delinquent, "below the floor its grace end makes no one delinquent")
		require.Nil(t, delinquencyRefusal(t, a, customer))

		// A second invoice, due while the first is still owed, reaches the
		// floor: usage of the billed day reaching the threshold is billed at
		// once (OR-J26-S56). Its creation tells the grace no pass told.
		a.clock.Advance(30 * time.Minute)
		late := usageInput(customer, "reaches-the-floor", 3)
		late.OccurredAt = time.Date(2026, 9, 24, 13, 0, 0, 0, time.UTC)
		oneUsage(t, a.alpha, late)
		runUsageDue(t, fleet)
		invoices := usageInvoicesOf(t, a, customer)
		require.Len(t, invoices, 2)
		second := invoices[1]
		require.EqualValues(t, 30_000_000, second.Total)
		grace := eventsOf(t, a.alpha, "delinquency.grace")
		require.Len(t, grace, 1)
		require.True(t, grace[0].OccurredAt.Equal(first.Usage.DueAt), "dated at the first due date: %s", grace[0].OccurredAt)

		advanceTo(a.world, second.Usage.DueAt.Add(time.Minute))
		for _, o := range usageInvoicesOf(t, a, customer) {
			require.True(t, o.Usage.Delinquent, "each overdue invoice reads its customer delinquent, before any pass")
		}
		require.NotNil(t, delinquencyRefusal(t, a, customer))
		require.False(t, runPass(t, fleet))
		entered := eventsOf(t, a.alpha, "delinquency.entered")
		require.Len(t, entered, 1)
		require.True(t, entered[0].OccurredAt.Equal(second.Usage.DueAt), "dated at the due date that reached the floor: %s", entered[0].OccurredAt)
		from, to := transitionOf(t, entered[0])
		require.Equal(t, []string{"grace", "delinquent"}, []string{from, to})

		// Paying the second leaves the first below the floor: grace again.
		_, err := invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: second.ID, Amount: 30_000_000, TransactionID: "second-paid"})
		require.NoError(t, err)
		grace = eventsOf(t, a.alpha, "delinquency.grace")
		require.Len(t, grace, 2)
		from, to = transitionOf(t, grace[1])
		require.Equal(t, []string{"delinquent", "grace"}, []string{from, to})
		require.False(t, usageInvoicesOf(t, a, customer)[0].Usage.Delinquent)
		require.Nil(t, delinquencyRefusal(t, a, customer))

		_, err = invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: first.ID, Amount: 10_000_000, TransactionID: "first-paid"})
		require.NoError(t, err)
		cleared := eventsOf(t, a.alpha, "delinquency.cleared")
		require.Len(t, cleared, 1)
		from, to = transitionOf(t, cleared[0])
		require.Equal(t, []string{"grace", "current"}, []string{from, to})

		a.clock.Advance(time.Hour)
		require.False(t, runPass(t, fleet))
		require.Len(t, eventsOf(t, a.alpha, "delinquency.grace"), 2)
		require.Len(t, eventsOf(t, a.alpha, "delinquency.entered"), 1)
		require.Len(t, eventsOf(t, a.alpha, "delinquency.cleared"), 1)
		require.Len(t, eventsOf(t, a.alpha, "account_delinquent"), 1)
		requireTypedHostFacts(t, eventLog(t, a.alpha))
	})
}
