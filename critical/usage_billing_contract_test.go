//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

type usageDueJob struct{}

func (usageDueJob) Kind() string { return "openrails.usage_invoices" }

func runUsageDue(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	for range 2 {
		job, err := fleet.Insert(t.Context(), usageDueJob{}, &river.InsertOpts{Queue: queueBilling})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			row, err := fleet.JobGet(t.Context(), job.Job.ID)
			return err == nil && row.State == rivertype.JobStateCompleted
		}, 15*time.Second, 20*time.Millisecond)
	}
}

func usageBillingWorld(t *testing.T, manual bool, configure ...func(*world)) (*authorityWorld, *nmiJournal, billing.CustomerID) {
	t.Helper()
	a, p, customer := usageBillingAccount(t, manual, configure...)
	usageMeter(t, a.alpha, 10_000_000)
	return a, p, customer
}

// usageBillingAccount is alice with a saved card and a $30 USD credit line,
// billed on the 25th: the merchant's usage_billing terms bill it.
func usageBillingAccount(t *testing.T, manual bool, configure ...func(*world)) (*authorityWorld, *nmiJournal, billing.CustomerID) {
	t.Helper()
	changes := append([]func(*world){func(w *world) {
		w.clock.Advance(time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC).Sub(w.clock.Now()))
		m := cfgMerchant(w.cfg, "alpha")
		m.UsageBilling = &billing.UsageBillingSettings{BillingDay: 25, Currencies: []billing.UsageBillingCurrency{{Currency: "USD", CreditLimit: 30_000_000, MinimumInvoiceAmount: 1_000_000, DelinquencyFloor: ptr(int64(0))}}}
		m.ArrearsGraceDays = ptr(0)
		setCfgMerchant(&w.cfg, "alpha", m)
	}}, configure...)
	a, p := newNMIWorld(t, changes...)
	customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.Len(t, psps.Items, 1)
	status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID, Token: p.core.Tokenize(nmimock.Card{Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
	require.Equal(t, http.StatusCreated, status, string(raw))
	var saved billing.PaymentMethod
	require.NoError(t, json.Unmarshal(raw, &saved))
	setDefaultCard(t, a, a.aliceToken, saved.ID)
	if manual {
		_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{InvoiceProfile: catalog.Value(billing.InvoiceProfile{CollectionMethod: billing.CollectSendInvoice})})
		require.NoError(t, err)
	}
	return a, p, customer
}

// billedOwedSQL is the owed transactions a usage invoice ($1) bills, by
// their line: those stored after the previous usage invoice's cutoff, through
// its own.
const billedOwedSQL = `SELECT COALESCE(x.resource, x.source), x.owed, x.occurred_at
FROM %[1]s.invoices i
JOIN %[1]s.balance_transactions x ON x.merchant_id = i.merchant_id AND x.customer_id = i.customer_id AND x.currency = i.currency
WHERE i.id = $1 AND x.type IN ('owed_accrual', 'owed_reopened') AND x.owed > 0 AND x.created_at <= i.owed_through_at
  AND x.created_at > COALESCE((SELECT max(p.owed_through_at) FROM %[1]s.invoices p WHERE p.merchant_id = i.merchant_id
      AND p.customer_id = i.customer_id AND p.currency = i.currency AND p.origin = 'usage' AND p.owed_through_at < i.owed_through_at), '-infinity')
ORDER BY x.occurred_at, x.created_at`

// billedOwed is what the owed log says a usage invoice bills: each line's
// amount, and when the earliest of its owed occurred.
func billedOwed(t *testing.T, w *world, invoice billing.InvoiceID) (map[string]int64, time.Time) {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), fmt.Sprintf(billedOwedSQL, pgx.Identifier{w.schema}.Sanitize()), invoice.UUID())
	require.NoError(t, err)
	defer rows.Close()
	lines := map[string]int64{}
	var first time.Time
	for rows.Next() {
		var line string
		var owed int64
		var at time.Time
		require.NoError(t, rows.Scan(&line, &owed, &at))
		lines[line] += owed
		if first.IsZero() {
			first = at.UTC()
		}
	}
	require.NoError(t, rows.Err())
	return lines, first
}

// owedAccruedAt is when the earliest owed an invoice bills occurred.
func owedAccruedAt(t *testing.T, w *world, invoice billing.InvoiceID) time.Time {
	t.Helper()
	_, at := billedOwed(t, w, invoice)
	return at
}

// usageLines are a usage invoice's lines, by source.
func usageLines(invoice *billing.Invoice) map[string]int64 {
	out := map[string]int64{}
	for _, l := range invoice.Lines {
		if l.Source != nil {
			out[*l.Source] += l.Amount
		}
	}
	return out
}

// postUsageMonth ends the month the usage occurred: it posts, and what it
// leaves owed is billed as usage billing bills owed.
func postUsageMonth(t *testing.T, w *world, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	nextMonth(w)
	postDays(t, fleet)
}

// unscheduledAgreement is alice's collection agreement: one, in every
// currency.
func unscheduledAgreement(t *testing.T, a *authorityWorld) billing.Agreement {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/me/agreements", a.aliceToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var agreements billing.ListPage[billing.Agreement]
	require.NoError(t, json.Unmarshal(raw, &agreements))
	var found []billing.Agreement
	for _, agreement := range agreements.Items {
		if agreement.Kind == billing.MandateUnscheduled {
			found = append(found, agreement)
		}
	}
	require.Len(t, found, 1, "alice has one collection agreement")
	require.Nil(t, found[0].Currency, "it covers every currency")
	require.Nil(t, found[0].Subscription)
	return found[0]
}

// usageTermsIn adds the merchant's usage terms in currency, as its USD ones.
func usageTermsIn(currency catalog.Currency) func(*world) {
	return func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.UsageBilling.Currencies = append(m.UsageBilling.Currencies, billing.UsageBillingCurrency{Currency: currency, CreditLimit: 30_000_000,
			MinimumInvoiceAmount: 1_000_000, DelinquencyFloor: ptr(int64(0))})
		setCfgMerchant(&w.cfg, "alpha", m)
	}
}

// meterIn is a compute meter of its own priced in currency at amount a unit;
// usageIn is one report on it.
func meterIn(t *testing.T, client *openrails.Client, currency catalog.Currency, amount int64) {
	t.Helper()
	key := "compute-" + strings.ToLower(string(currency))
	product, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", billing.CreateProductParams{Key: "usage-" + key, DisplayName: "Usage " + key})
	require.NoError(t, err)
	price := billing.CreatePriceParams{ProductID: product.ID, Kind: catalog.PriceMetered, Currency: currency,
		Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: amount, DivideBy: 1}}}}}
	_, err = setMeterAndPrice(t.Context(), client, key, billing.SetMeterParams{EventType: key, ValueProperty: "units", Aggregation: catalog.AggregationSum}, price)
	require.NoError(t, err)
}

func usageIn(customer billing.CustomerID, currency catalog.Currency, id string, units int64) billing.UsageItem {
	in := usageInput(customer, id, units)
	in.Currency, in.EventType = currency, "compute-"+strings.ToLower(string(currency))
	return in
}

// myBillingModes are alice's balances' billing modes, as GET /v1/me reads
// them.
func myBillingModes(t *testing.T, a *authorityWorld) map[catalog.Currency]billing.BillingMode {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/me", a.aliceToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var me billing.CustomerAccount
	require.NoError(t, json.Unmarshal(raw, &me))
	out := map[catalog.Currency]billing.BillingMode{}
	for _, b := range me.Balances {
		out[b.Currency] = b.BillingMode
	}
	return out
}

// usageDueAt is when the customer's USD usage account is next checked.
func usageDueAt(t *testing.T, w *world, customer billing.CustomerID) *time.Time {
	t.Helper()
	var due *time.Time
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT usage_due_at FROM "+pgx.Identifier{w.schema, "money_accounts"}.Sanitize()+
		" WHERE customer_id = $1 AND currency = 'USD'", customer.UUID()).Scan(&due))
	return due
}

// usageInvoices are the customer's usage invoices.
func usageInvoices(t *testing.T, client *openrails.Client, customer billing.CustomerID) []billing.Invoice {
	t.Helper()
	rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), client, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
	require.NoError(t, err)
	return rows.Items
}

// nextUsageBill is the customer's USD bill date, nil with nothing pending.
func nextUsageBill(t *testing.T, client *openrails.Client, customer billing.CustomerID) *time.Time {
	t.Helper()
	c, err := client.Customers().Get(t.Context(), customer)
	require.NoError(t, err)
	require.Len(t, c.Settings.UsageBilling, 1)
	return c.Settings.UsageBilling[0].NextBillAt
}

func oneUsageInvoice(t *testing.T, a *authorityWorld, customer billing.CustomerID) billing.Invoice {
	t.Helper()
	rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
	require.NoError(t, err)
	require.Len(t, rows.Items, 1)
	require.NotNil(t, rows.Items[0].Usage)
	return rows.Items[0]
}

func TestUsageBillingContracts(t *testing.T) {
	t.Run("OR-J26-S01", func(t *testing.T) {
		for _, profile := range []string{"threshold", "monthly-date"} {
			t.Run(profile, func(t *testing.T) {
				a, p, customer := usageBillingWorld(t, false)
				units, native, cents := int64(3), int64(30_000_000), int64(3000)
				if profile == "monthly-date" {
					units, native, cents = 2, 20_000_000, 2000
				}
				oneUsage(t, a.alpha, usageInput(customer, "unbilled-work", units))
				a.clock.Advance(time.Second)
				fleet := startFleet(t, a.world)
				if profile == "monthly-date" {
					runUsageDue(t, fleet)
					invoices, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
					require.NoError(t, err)
					require.Empty(t, invoices.Items)
					p.money(t, 0, 0)
					a.clock.Advance(12 * time.Hour)
				}
				runUsageDue(t, fleet)
				require.Eventually(t, func() bool {
					rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
					return err == nil && len(rows.Items) == 1 && rows.Items[0].Status == billing.InvoicePaid
				}, 15*time.Second, 20*time.Millisecond)
				invoice := oneUsageInvoice(t, a, customer)
				require.Equal(t, native, invoice.Total)
				require.Equal(t, native, invoice.Usage.AmountPaid)
				require.Zero(t, invoice.Usage.AmountDue)
				runUsageDue(t, fleet)
				require.Equal(t, invoice.ID, oneUsageInvoice(t, a, customer).ID)
				p.money(t, 1, cents)
				balance(t, a.alpha, customer, 0, 0, 0)
			})
		}
		for _, tc := range []struct {
			name                       string
			collectionThreshold        *int64
			loweredCreditLimit         int64
			loweredCollectionThreshold *int64
			waitsUnder                 string
		}{
			{
				name: "lowered-threshold", collectionThreshold: ptr(int64(25_000_000)),
				loweredCreditLimit: 30_000_000, loweredCollectionThreshold: ptr(int64(10_000_000)),
				waitsUnder: "$20 owed waits under a $25 threshold",
			},
			{
				name: "lowered-credit-limit", loweredCreditLimit: 15_000_000,
				waitsUnder: "$20 owed waits under a $30 credit limit",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Lowering the collection threshold or the credit limit bills
				// debt already above it, not at the bill date, without a restart.
				a, _ := newPSPWorld(t, func(w *world) {
					w.clock.Advance(time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC).Sub(w.clock.Now()))
				})
				state, err := a.alphaRemote.Merchant().Update(t.Context(), billing.UpdateMerchantConfigurationParams{DisplayName: ptr("Alpha"),
					MerchantSettings: &billing.MerchantSettings{UsageBilling: &billing.UsageBillingSettings{BillingDay: 25,
						Currencies: []billing.UsageBillingCurrency{{Currency: "USD", CreditLimit: 30_000_000, CollectionThreshold: tc.collectionThreshold, MinimumInvoiceAmount: 1_000_000}}}}})
				require.NoError(t, err)
				customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
				_, err = a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{InvoiceProfile: catalog.Value(billing.InvoiceProfile{CollectionMethod: billing.CollectSendInvoice})})
				require.NoError(t, err)
				usageMeter(t, a.alpha, 10_000_000)
				oneUsage(t, a.alpha, usageInput(customer, "below-old-threshold", 2))
				nextDay(a.world)
				fleet := quietFleet(t, a.world)
				postDays(t, fleet)
				runUsageDue(t, fleet)
				require.EqualValues(t, 20_000_000, owed(t, a.alpha, customer))
				rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
				require.NoError(t, err)
				require.Empty(t, rows.Items, tc.waitsUnder)
				state.UsageBilling.Currencies[0].CreditLimit = tc.loweredCreditLimit
				state.UsageBilling.Currencies[0].CollectionThreshold = tc.loweredCollectionThreshold
				_, err = a.alphaRemote.Merchant().Update(t.Context(), billing.UpdateMerchantConfigurationParams{MerchantSettings: &state.MerchantSettings})
				require.NoError(t, err)
				require.Eventually(t, func() bool {
					var due bool
					err := a.pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM `+pgx.Identifier{a.schema, "money_accounts"}.Sanitize()+`
					WHERE merchant_id = $1 AND customer_id = $2 AND currency = 'USD' AND usage_due_at <= $3)`,
						a.alpha.MerchantID().UUID(), customer.UUID(), a.clock.Now()).Scan(&due)
					return err == nil && due
				}, 10*time.Second, 20*time.Millisecond)
				runUsageDue(t, fleet)
				invoice := oneUsageInvoice(t, a, customer)
				require.Equal(t, billing.InvoiceOpen, invoice.Status)
				require.EqualValues(t, 20_000_000, invoice.Total)
			})
		}
	})
	t.Run("OR-J26-S02/a-merchant-without-usage-terms-bills-no-usage", func(t *testing.T) {
		a, p, customer := usageBillingWorld(t, false, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.UsageBilling = nil
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		oneUsage(t, a.alpha, usageInput(customer, "debt-without-opt-in", 3))
		fleet := startFleet(t, a.world)
		nextMonth(a.world)
		postDays(t, fleet)
		runUsageDue(t, fleet)
		invoices, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, invoices.Items)
		p.money(t, 0, 0)
		funds, err := invoke[*billing.Balance](t.Context(), a.alpha, "GetBalance", customer, billing.GetBalanceParams{Currency: "USD"})
		require.NoError(t, err)
		require.EqualValues(t, 30_000_000, funds.OwedAmount)
		require.Zero(t, funds.BalanceAmount)
	})
	t.Run("OR-J26-S03", func(t *testing.T) {
		for _, disposition := range []string{"paid", "waived", "uncollectible"} {
			t.Run(disposition, func(t *testing.T) {
				a, p, customer := usageBillingWorld(t, true)
				oneUsage(t, a.alpha, usageInput(customer, "finished-work", 3))
				fleet := startFleet(t, a.world)
				postUsageMonth(t, a.world, fleet)
				runUsageDue(t, fleet)
				invoice := oneUsageInvoice(t, a, customer)
				require.Equal(t, billing.InvoiceOpen, invoice.Status)
				var err error
				switch disposition {
				case "paid":
					_, err = invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: 30_000_000, TransactionID: "bank-receipt-one"})
				case "waived":
					_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "WaiveInvoiceBalance", invoice.ID)
				case "uncollectible":
					_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "MarkInvoiceUncollectible", invoice.ID)
				}
				require.NoError(t, err)
				before := oneUsageInvoice(t, a, customer)
				require.EqualValues(t, 30_000_000, before.Total)
				expectedStatus, expectedPaid, expectedDue, expectedOwed := billing.InvoicePaid, int64(30_000_000), int64(0), int64(0)
				switch disposition {
				case "waived":
					expectedStatus, expectedPaid, expectedDue = billing.InvoiceVoid, 0, 0
					require.NotNil(t, before.VoidedAt)
				case "uncollectible":
					expectedStatus, expectedPaid, expectedDue, expectedOwed = billing.InvoiceUncollectible, 0, 30_000_000, 30_000_000
					require.NotNil(t, before.UncollectibleAt)
				}
				require.Equal(t, expectedStatus, before.Status)
				require.Equal(t, expectedPaid, before.Usage.AmountPaid)
				require.Equal(t, expectedDue, before.Usage.AmountDue)
				funds, err := invoke[*billing.Balance](t.Context(), a.alpha, "GetBalance", customer, billing.GetBalanceParams{Currency: "USD"})
				require.NoError(t, err)
				require.Equal(t, expectedOwed, funds.OwedAmount)
				require.Zero(t, funds.BalanceAmount)
				a.clock.Advance(35 * 24 * time.Hour)
				runUsageDue(t, fleet)
				after := oneUsageInvoice(t, a, customer)
				require.Equal(t, before.ID, after.ID)
				require.Equal(t, expectedStatus, after.Status)
				require.Equal(t, expectedPaid, after.Usage.AmountPaid)
				require.Equal(t, expectedDue, after.Usage.AmountDue)
				funds, err = invoke[*billing.Balance](t.Context(), a.alpha, "GetBalance", customer, billing.GetBalanceParams{Currency: "USD"})
				require.NoError(t, err)
				require.Equal(t, expectedOwed, funds.OwedAmount)
				p.money(t, 0, 0)
			})
		}
	})
	t.Run("OR-J26-S04", func(t *testing.T) {
		for _, disposition := range []string{"paid", "waived"} {
			t.Run(disposition, func(t *testing.T) {
				a, p, customer := usageBillingWorld(t, true)
				oneUsage(t, a.alpha, usageInput(customer, "overdue-work", 3))
				fleet := startFleet(t, a.world)
				postUsageMonth(t, a.world, fleet)
				runUsageDue(t, fleet)
				a.clock.Advance(24 * time.Hour)
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				invoice := oneUsageInvoice(t, a, customer)
				require.True(t, invoice.Usage.Delinquent)
				var err error
				if disposition == "paid" {
					_, err = invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: 30_000_000, TransactionID: "bank-cleared"})
				} else {
					_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "WaiveInvoiceBalance", invoice.ID)
				}
				require.NoError(t, err)
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				require.False(t, oneUsageInvoice(t, a, customer).Usage.Delinquent)
				balance(t, a.alpha, customer, 0, 0, 0)
				events, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"delinquency.cleared"}, Limit: 100})
				require.NoError(t, err)
				require.Len(t, events.Events, 1)
				cleared := events.Events[0]
				require.Equal(t, "delinquency.cleared", cleared.Type)
				require.Equal(t, a.alpha.MerchantID(), cleared.MerchantID)
				require.Equal(t, customer.String(), cleared.Subject.ID)
				var transition struct {
					From     string `json:"from_state"`
					To       string `json:"to_state"`
					Currency string `json:"currency"`
				}
				err = json.Unmarshal(cleared.Data, &transition)
				require.NoError(t, err)
				require.Equal(t, "delinquent", transition.From)
				require.Equal(t, "current", transition.To)
				require.Equal(t, "USD", transition.Currency)
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				repeated, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"delinquency.cleared"}, Limit: 100})
				require.NoError(t, err)
				require.Len(t, repeated.Events, 1, "replaying evaluation must not emit another clearance")
				p.money(t, 0, 0)
			})
		}
	})
	t.Run("OR-J26-S50", func(t *testing.T) {
		for _, disposition := range []string{"paid", "waived", "uncollectible"} {
			t.Run(disposition, func(t *testing.T) {
				a, p, customer := usageBillingWorld(t, true)
				oneUsage(t, a.alpha, usageInput(customer, "settled-at-once", 3))
				fleet := startFleet(t, a.world)
				postUsageMonth(t, a.world, fleet)
				runUsageDue(t, fleet)
				a.clock.Advance(24 * time.Hour)
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				invoice := oneUsageInvoice(t, a, customer)
				require.True(t, invoice.Usage.Delinquent)
				var err error
				switch disposition {
				case "paid":
					_, err = invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: 30_000_000, TransactionID: "bank-at-once"})
				case "waived":
					_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "WaiveInvoiceBalance", invoice.ID)
				case "uncollectible":
					_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "MarkInvoiceUncollectible", invoice.ID)
				}
				require.NoError(t, err)
				cleared := func() int {
					events, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"delinquency.cleared"}, Limit: 100})
					require.NoError(t, err)
					return len(events.Events)
				}
				require.Equal(t, 1, cleared(), "the change itself clears the customer; no pass ran")
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				require.Equal(t, 1, cleared())
				p.money(t, 0, 0)
			})
		}
	})
	t.Run("OR-J26-S51/an-overdue-invoice-is-told-once-by-the-billing-pass", func(t *testing.T) {
		a, p, customer := usageBillingWorld(t, false)
		// The card declines, so the invoice stays unpaid past its due date.
		p.core.SetDecline("4242", "202")
		oneUsage(t, a.alpha, usageInput(customer, "billed-on-revocation", 3))
		// What the revocation bills is owed once the month's usage posts.
		fleet := startFleet(t, a.world)
		postUsageMonth(t, a.world, fleet)
		// Revoking the collection agreement bills what is owed so far.
		status, raw := a.request(t, http.MethodPost, "/v1/me/agreements/"+unscheduledAgreement(t, a).ID.String()+"/revoke", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Eventually(t, func() bool { return oneUsageInvoice(t, a, customer).Status == billing.InvoiceOpen }, 15*time.Second, 50*time.Millisecond,
			"the declined collection leaves the invoice open")
		a.clock.Advance(time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		notices, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"invoice_overdue"}, Limit: 100})
		require.NoError(t, err)
		require.Len(t, notices.Events, 1, "the billing pass tells the overdue invoice")
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		notices, err = invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"invoice_overdue"}, Limit: 100})
		require.NoError(t, err)
		require.Len(t, notices.Events, 1, "told once")
	})
	t.Run("OR-J26-S40/usage-pass-bills-past-a-full-page-of-due-accounts", func(t *testing.T) {
		a, p, customer := usageBillingWorld(t, false)
		// Two hundred accounts due ahead of Alice's fill the pass's first page.
		mid := a.alpha.MerchantID().UUID()
		_, err := a.pool.Exec(t.Context(), `WITH c AS (INSERT INTO `+pgx.Identifier{a.schema, "customers"}.Sanitize()+` (id, merchant_id)
			SELECT ('00000000-0000-0000-0000-' || lpad(to_hex(g), 12, '0'))::uuid, $1 FROM generate_series(1, 200) g RETURNING id)
			INSERT INTO `+pgx.Identifier{a.schema, "money_accounts"}.Sanitize()+` (merchant_id, customer_id, billing_mode, currency, usage_due_at)
			SELECT $1, id, 'arrears', 'USD', to_timestamp(0) FROM c`, mid)
		require.NoError(t, err)
		oneUsage(t, a.alpha, usageInput(customer, "past-the-first-page", 3))
		fleet := startFleet(t, a.world)
		postUsageMonth(t, a.world, fleet)
		require.Eventually(t, func() bool {
			rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
			return err == nil && len(rows.Items) == 1 && rows.Items[0].Status == billing.InvoicePaid
		}, 30*time.Second, 50*time.Millisecond, "the pass continues past its first page")
		require.Eventually(t, func() bool {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.usage_invoices").States(rivertype.JobStateCompleted).First(100))
			require.NoError(t, err)
			for _, job := range jobs.Jobs {
				var args struct {
					Bill *struct{} `json:"bill"`
				}
				require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
				if args.Bill != nil {
					return true
				}
			}
			return false
		}, 20*time.Second, 50*time.Millisecond, "a continuation job billed the second page")
		p.money(t, 1, 3000)
	})
	t.Run("OR-J26-S52/an-account-billed-in-full-waits-for-its-next-spend", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, false)
		oneUsage(t, a.alpha, usageInput(customer, "billed-in-full", 2))
		fleet := startFleet(t, a.world)
		a.clock.Advance(12 * time.Hour)
		runUsageDue(t, fleet)
		require.Eventually(t, func() bool {
			rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
			return err == nil && len(rows.Items) == 1 && rows.Items[0].Status == billing.InvoicePaid
		}, 15*time.Second, 20*time.Millisecond)
		nextBill := func() *time.Time {
			c, err := a.alpha.Customers().Get(t.Context(), customer)
			require.NoError(t, err)
			require.Len(t, c.Settings.UsageBilling, 1)
			return c.Settings.UsageBilling[0].NextBillAt
		}
		require.Nil(t, nextBill(), "nothing is pending, so no bill date wakes the account")
		oneUsage(t, a.alpha, usageInput(customer, "spent-again", 1))
		next := nextBill()
		require.NotNil(t, next)
		require.Equal(t, time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC), next.UTC())
	})
	t.Run("OR-J26-S73/a-restored-account-keeps-its-due-date-and-bills-once", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, false)
		// $30 reaches the credit line: the account is checked at once, and no
		// pass runs before the archive.
		syncUsage(t, a.alpha, billing.SyncUsageParams{StreamID: newStream(), Close: true, Usage: numbered(1, usageInput(customer, "pulled-forward", 3))})
		exported := usageDueAt(t, a.world, customer)
		require.NotNil(t, exported)
		require.False(t, exported.After(a.clock.Now()), "the crossing checks it at once, before its bill date")
		archive := archiveBytes(t, a.alpha)
		declaration := cfgMerchant(a.cfg, "alpha")
		require.NoError(t, a.engine.Close(context.Background()))

		// The destination restores an hour later: the due date is the one
		// exported, not the restore's.
		target, client := archiveTarget(t, a.world, func(w *world) {
			w.deps.NMITransport = a.deps.NMITransport
			advanceTo(w, a.clock.Now().Add(time.Hour))
		})
		_, err := importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		restored := usageDueAt(t, target, customer)
		require.NotNil(t, restored)
		require.True(t, exported.Equal(*restored), "restored due %s, exported %s", restored, exported)

		require.NoError(t, target.engine.Close(t.Context()))
		cfg := target.cfg
		cfg.Merchants = slices.Clone(target.cfg.Merchants)
		setCfgMerchant(&cfg, "restored-source", declaration)
		target.cfg = cfg
		target.engine, err = openrails.New(t.Context(), cfg, target.deps)
		require.NoError(t, err)
		client, err = target.engine.Merchant(a.alpha.MerchantID())
		require.NoError(t, err)
		hostCLI(t, target, "merchant", "writes", "full", "--merchant", "id:"+client.MerchantID().String(), "--by", "critical verified operator", "--reason", "the source is stopped")
		fleet := quietFleet(t, target)
		runUsageDue(t, fleet)
		runUsageDue(t, fleet)
		invoices := usageInvoices(t, client, customer)
		require.Len(t, invoices, 1, "billed at once, and once")
		require.EqualValues(t, 30_000_000, invoices[0].Total)
		require.Nil(t, nextUsageBill(t, client, customer), "nothing is left to bill")
	})
	t.Run("OR-J26-S74/a-bill-under-the-minimum-moves-its-date-a-month-and-does-not-repeat", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, false, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.UsageBilling.Currencies[0].MinimumInvoiceAmount = 15_000_000
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		oneUsage(t, a.alpha, usageInput(customer, "under-the-minimum", 1))
		require.Equal(t, time.Date(2026, 9, 25, 0, 0, 0, 0, time.UTC), nextUsageBill(t, a.alpha, customer).UTC())
		fleet := quietFleet(t, a.world)
		advanceTo(a.world, time.Date(2026, 9, 25, 1, 0, 0, 0, time.UTC))
		runUsageDue(t, fleet)
		require.Empty(t, usageInvoices(t, a.alpha, customer), "$10 is under the $15 minimum")
		require.EqualValues(t, 10_000_000, owed(t, a.alpha, customer), "the debt stays")
		require.Equal(t, time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC), nextUsageBill(t, a.alpha, customer).UTC())
		due := usageDueAt(t, a.world, customer)
		require.NotNil(t, due)
		require.Equal(t, time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC), due.UTC(), "next checked at its new bill date")
		a.clock.Advance(time.Hour)
		runUsageDue(t, fleet)
		require.Empty(t, usageInvoices(t, a.alpha, customer))
		require.Equal(t, time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC), nextUsageBill(t, a.alpha, customer).UTC(), "the check does not repeat before it")
		advanceTo(a.world, time.Date(2026, 10, 25, 1, 0, 0, 0, time.UTC))
		runUsageDue(t, fleet)
		require.Empty(t, usageInvoices(t, a.alpha, customer))
		require.Equal(t, time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC), nextUsageBill(t, a.alpha, customer).UTC())
	})
	t.Run("OR-J26-S75/a-threshold-crossed-after-a-bill-date-before-the-pass-bills-at-once", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, false)
		oneUsage(t, a.alpha, usageInput(customer, "before-the-date", 1))
		require.Equal(t, time.Date(2026, 9, 25, 0, 0, 0, 0, time.UTC), nextUsageBill(t, a.alpha, customer).UTC())
		advanceTo(a.world, time.Date(2026, 9, 25, 1, 0, 0, 0, time.UTC))
		oneUsage(t, a.alpha, usageInput(customer, "past-the-date", 2))
		fleet := quietFleet(t, a.world)
		runUsageDue(t, fleet)
		invoices := usageInvoices(t, a.alpha, customer)
		require.Len(t, invoices, 1, "one check bills the bill date and the crossing")
		require.EqualValues(t, 30_000_000, invoices[0].Total)
		runUsageDue(t, fleet)
		require.Len(t, usageInvoices(t, a.alpha, customer), 1)
	})
	t.Run("OR-J26-S76/an-anchor-moved-later-checks-the-old-date-and-bills-at-the-new-one", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, false)
		oneUsage(t, a.alpha, usageInput(customer, "anchored", 2))
		require.Equal(t, time.Date(2026, 9, 25, 0, 0, 0, 0, time.UTC), nextUsageBill(t, a.alpha, customer).UTC())
		_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{UsageBilling: []billing.UsageBillingAccountUpdate{
			{Currency: "USD", BillingAnchor: catalog.Value(time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC))}}})
		require.NoError(t, err)
		require.Equal(t, time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC), nextUsageBill(t, a.alpha, customer).UTC())
		due := usageDueAt(t, a.world, customer)
		require.NotNil(t, due)
		require.Equal(t, time.Date(2026, 9, 25, 0, 0, 0, 0, time.UTC), due.UTC(), "a later date leaves the check at the old one")
		fleet := quietFleet(t, a.world)
		advanceTo(a.world, time.Date(2026, 9, 25, 1, 0, 0, 0, time.UTC))
		runUsageDue(t, fleet)
		require.Empty(t, usageInvoices(t, a.alpha, customer), "the old date checks and bills nothing under the threshold")
		due = usageDueAt(t, a.world, customer)
		require.NotNil(t, due)
		require.Equal(t, time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC), due.UTC())
		advanceTo(a.world, time.Date(2026, 10, 5, 1, 0, 0, 0, time.UTC))
		runUsageDue(t, fleet)
		invoices := usageInvoices(t, a.alpha, customer)
		require.Len(t, invoices, 1)
		require.EqualValues(t, 20_000_000, invoices[0].Total)
	})
	t.Run("OR-J26-S53/usage-pass-queues-the-charge-without-waiting-on-the-gateway", func(t *testing.T) {
		a, p, customer := usageBillingWorld(t, false)
		hold := p.core.Hold(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/transact.php") }, nmimock.HoldRequest)
		defer hold.Release()
		oneUsage(t, a.alpha, usageInput(customer, "queued-collection", 3))
		fleet := startFleet(t, a.world)
		postUsageMonth(t, a.world, fleet)
		runUsageDue(t, fleet)
		select {
		case <-hold.Arrived():
		case <-time.After(20 * time.Second):
			t.Fatal("the queued collection never charged")
		}
		running := func(kind string) int {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(kind).States(rivertype.JobStateRunning))
			require.NoError(t, err)
			return len(jobs.Jobs)
		}
		require.Eventually(t, func() bool { return running("openrails.usage_invoices") == 0 }, 10*time.Second, 50*time.Millisecond,
			"no usage pass waits on the gateway")
		require.Equal(t, 1, running("openrails.provider_operation"), "the collection's own operation job charges")
		hold.Release()
		require.Eventually(t, func() bool {
			rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
			return err == nil && len(rows.Items) == 1 && rows.Items[0].Status == billing.InvoicePaid
		}, 15*time.Second, 20*time.Millisecond)
		p.money(t, 1, 3000)
	})
	t.Run("OR-J26-S54/a-running-charge-is-billed-through-the-bill-date-before-its-daily-posting", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, true)
		oneUsage(t, a.alpha, usageInput(customer, "before-the-bill-date", 1))
		_, err := a.alpha.Charges().Start(t.Context(), billing.StartRunningChargeParams{Reference: "through-the-bill-date", CustomerID: customer, Currency: "USD", RatePerHour: 360_000})
		require.NoError(t, err)
		// No billing pass runs, so no daily posting takes the charge first.
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		a.clock.Advance(12*time.Hour + 10*time.Second)
		runUsageDue(t, fleet)
		invoice := oneUsageInvoice(t, a, customer)
		// 10 USD of usage and 12 h 10 s at 0.36 USD an hour, to the pass.
		require.EqualValues(t, 14_321_000, invoice.Total)
		require.Equal(t, time.Date(2026, 9, 25, 0, 0, 10, 0, time.UTC), invoice.Usage.PeriodEndsAt.UTC().Truncate(time.Second))
	})
	t.Run("OR-J26-S64/running-charges-bill-on-the-merchants-usage-terms-without-clickhouse", func(t *testing.T) {
		// No host setting turns usage billing on, and the deployment has no
		// event store: the merchant's usage_billing terms bill its running
		// charges from PostgreSQL alone.
		a, _, customer := usageBillingAccount(t, true, func(w *world) { w.deps.ClickHouse = nil })
		_, err := a.alpha.Charges().Start(t.Context(), billing.StartRunningChargeParams{Reference: "without-the-store", CustomerID: customer, Currency: "USD", RatePerHour: 360_000})
		require.NoError(t, err)
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		// Starting the charge gave the account its bill date, the 25th.
		a.clock.Advance(12*time.Hour + 10*time.Second)
		runUsageDue(t, fleet)
		invoice := oneUsageInvoice(t, a, customer)
		// 12 h 10 s at 0.36 USD an hour, to the pass.
		require.EqualValues(t, 4_321_000, invoice.Total)
		require.Equal(t, time.Date(2026, 9, 25, 0, 0, 10, 0, time.UTC), invoice.Usage.PeriodEndsAt.UTC().Truncate(time.Second))
	})
	t.Run("OR-J26-S56/usage-reported-after-its-days-invoice-is-owed-after-that-invoice", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, true)
		oneUsage(t, a.alpha, usageInput(customer, "on-time", 1))
		fleet := quietFleet(t, a.world)
		a.clock.Advance(13 * time.Hour)
		runUsageDue(t, fleet)
		first := oneUsageInvoice(t, a, customer)
		require.EqualValues(t, 10_000_000, first.Total)
		// Usage of the billed day reported an hour after its invoice, enough to
		// reach the threshold: it is billed at once, in a period no invoice
		// billed.
		a.clock.Advance(time.Hour)
		late := usageInput(customer, "late", 3)
		late.OccurredAt = time.Date(2026, 9, 24, 13, 0, 0, 0, time.UTC)
		oneUsage(t, a.alpha, late)
		runUsageDue(t, fleet)
		rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, rows.Items, 2)
		second := rows.Items[0]
		if second.ID == first.ID {
			second = rows.Items[1]
		}
		require.NotNil(t, second.Usage)
		require.EqualValues(t, 30_000_000, second.Total)
		require.False(t, owedAccruedAt(t, a.world, second.ID).Before(first.Usage.PeriodEndsAt), "late usage is owed after the invoice that billed its day")
		require.True(t, second.Usage.PeriodEndsAt.After(first.Usage.PeriodEndsAt))
		require.False(t, second.Usage.PeriodStartsAt.After(late.OccurredAt), "its invoice's period covers it: %s", second.Usage.PeriodStartsAt)
	})
	t.Run("OR-J26-S57/a-period-that-ends-within-a-day-bills-that-days-usage-in-it", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, true)
		// The customer's periods turn at 14:00 on the 25th.
		_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{UsageBilling: []billing.UsageBillingAccountUpdate{{Currency: "USD",
			BillingAnchor: catalog.Value(time.Date(2026, 1, 25, 14, 0, 0, 0, time.UTC))}}})
		require.NoError(t, err)
		fleet := quietFleet(t, a.world)
		a.clock.Advance(22 * time.Hour)
		oneUsage(t, a.alpha, usageInput(customer, "before-the-turn", 1))
		// The bill date's pass, after the turn, posts the day so far: what
		// occurred before 14:00 is owed in the period that ended then.
		a.clock.Advance(5 * time.Hour)
		runUsageDue(t, fleet)
		invoice := oneUsageInvoice(t, a, customer)
		require.EqualValues(t, 10_000_000, invoice.Total)
		turn := time.Date(2026, 9, 25, 14, 0, 0, 0, time.UTC)
		require.True(t, invoice.Usage.PeriodStartsAt.Before(turn), "owed at %s, after its period ended", invoice.Usage.PeriodStartsAt)
	})
	t.Run("OR-J26-S63/a-usage-invoices-period-covers-the-usage-it-bills", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, true)
		occurred := a.clock.Now().UTC()
		oneUsage(t, a.alpha, usageInput(customer, "in-its-period", 3))
		// The usage reaches the credit line, so its bill is queued at once:
		// the month ends before a worker runs, or the bill races the clock.
		nextMonth(a.world)
		fleet := startFleet(t, a.world)
		// The close owes it at its pricing period's last instant; the invoice
		// that bills it states the period its charge came from.
		postDays(t, fleet)
		runUsageDue(t, fleet)
		invoice := oneUsageInvoice(t, a, customer)
		require.EqualValues(t, 30_000_000, invoice.Total)
		require.NotNil(t, invoice.Usage)
		require.False(t, invoice.Usage.PeriodStartsAt.After(occurred), "the period %s..%s covers the usage at %s",
			invoice.Usage.PeriodStartsAt, invoice.Usage.PeriodEndsAt, occurred)
		require.True(t, occurred.Before(invoice.Usage.PeriodEndsAt))
		require.False(t, invoice.Usage.PeriodEndsAt.Before(a.clock.Now()), "and runs to its bill: %s, now %s", invoice.Usage.PeriodEndsAt, a.clock.Now())
	})
	t.Run("OR-J26-S58/revoking-the-agreement-bills-todays-usage", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, false)
		oneUsage(t, a.alpha, usageInput(customer, "today", 3))
		// No day ended and no pass ran: the revocation posts today's usage on
		// its own clock and bills it.
		a.clock.Advance(time.Second)
		status, raw := a.request(t, http.MethodPost, "/v1/me/agreements/"+unscheduledAgreement(t, a).ID.String()+"/revoke", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var revoked billing.AgreementRevocation
		require.NoError(t, json.Unmarshal(raw, &revoked))
		require.Len(t, revoked.UsageInvoices, 1, "the final bill")
		require.EqualValues(t, 30_000_000, revoked.UsageInvoices[0].Total)
		require.Equal(t, revoked.UsageInvoices[0].ID, oneUsageInvoice(t, a, customer).ID)
	})
	t.Run("OR-J26-S59/a-declined-usage-collection-retries-on-the-merchants-dunning-policy", func(t *testing.T) {
		// Every tier's first retry differs from the built-in schedule's (1 and 2 days).
		a, p, customer := usageBillingWorld(t, false, dunningPolicy(billing.DunningPolicy{Tiers: []billing.DunningTier{
			{MaxCycleHours: 96}, {MaxCycleHours: 672, RetryAfterHours: []int{12, 36}}, {RetryAfterHours: []int{36, 84, 132, 204}},
		}}))
		p.core.SetDecline("4242", "202")
		oneUsage(t, a.alpha, usageInput(customer, "declined-collection", 3))
		a.clock.Advance(time.Second)
		fleet := startFleet(t, a.world)
		declinedAt := a.clock.Now()
		runUsageDue(t, fleet)
		var invoice billing.Invoice
		require.Eventually(t, func() bool {
			rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
			if err != nil || len(rows.Items) != 1 || rows.Items[0].Usage == nil {
				return false
			}
			invoice = rows.Items[0]
			return invoice.Payment.LastPaymentError != nil
		}, 15*time.Second, 20*time.Millisecond, "the collection is declined")
		require.Equal(t, billing.InvoiceOpen, invoice.Status, "a retryable decline keeps the invoice open")
		retry := 12 * time.Hour
		if cycle := invoice.Usage.PeriodEndsAt.Sub(invoice.Usage.PeriodStartsAt); cycle >= 672*time.Hour {
			retry = 36 * time.Hour
		}
		require.NotNil(t, invoice.Usage.NextCollectionAttemptAt)
		require.Equal(t, declinedAt.Add(retry), *invoice.Usage.NextCollectionAttemptAt, "the merchant's schedule sets the retry")
	})
	t.Run("OR-J26-S60/a-policys-delinquency-floor-holds-only-debt-in-its-currency", func(t *testing.T) {
		// The policy's floor is a million euros; the debt is in dollars.
		a, _, customer := usageBillingWorld(t, true, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.BillingPolicies = []billing.BillingPolicy{{Name: "euro-floor",
				DelinquencyGraceDays: ptr(0), DelinquencyAmountFloor: ptr(int64(1_000_000_000_000)), PolicyCurrency: "EUR"}}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{BillingPolicy: catalog.Value("euro-floor")})
		require.NoError(t, err)
		oneUsage(t, a.alpha, usageInput(customer, "overdue-in-dollars", 3))
		fleet := startFleet(t, a.world)
		postUsageMonth(t, a.world, fleet)
		runUsageDue(t, fleet)
		a.clock.Advance(24 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.True(t, oneUsageInvoice(t, a, customer).Usage.Delinquent, "dollar debt is held to the dollar floor, not the policy's euro one")
	})
	t.Run("OR-J26-S61/a-policys-cap-in-another-currency-binds-no-dollar-money", func(t *testing.T) {
		// A yen policy caps debt at ¥1,000 and collects at ¥1,000; the dollar
		// account has its own $5,000 line and collects at $30.
		a, p, customer := usageBillingWorld(t, false, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.UsageBilling.Currencies = []billing.UsageBillingCurrency{{Currency: "USD", CreditLimit: 5_000_000_000, MinimumInvoiceAmount: 1_000_000,
				CollectionThreshold: ptr(int64(30_000_000)), DelinquencyFloor: ptr(int64(0))}}
			m.BillingPolicies = []billing.BillingPolicy{{Name: "yen", PolicyCurrency: "JPY", OutstandingCapAmount: 10_000_000, CollectionThresholdAmount: ptr(int64(10_000_000))}}
			m.BillingPolicyBindings = []billing.BillingPolicyBinding{{PolicyName: "yen"}}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		// $30 of dollar usage reaches the dollar threshold and is collected at
		// once: the yen threshold, at the fixture's rate of 1 $1,000, withholds
		// nothing.
		oneUsage(t, a.alpha, usageInput(customer, "dollar-work", 3))
		a.clock.Advance(time.Second)
		fleet := startFleet(t, a.world)
		runUsageDue(t, fleet)
		require.Eventually(t, func() bool {
			rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
			return err == nil && len(rows.Items) == 1 && rows.Items[0].Status == billing.InvoicePaid
		}, 15*time.Second, 20*time.Millisecond, "the dollar threshold collects")
		require.EqualValues(t, 30_000_000, oneUsageInvoice(t, a, customer).Total)
		p.money(t, 1, 3000)
		// A $1,500 request is within the dollar line, which the yen cap does
		// not bind.
		out := syncUsage(t, a.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{computeView(customer)}})
		set := out.LimitSets[0]
		require.Nil(t, set.Refusal)
		require.GreaterOrEqual(t, lineOf(t, viewOf(t, out, customer), catalog.BalanceLimit).Remaining+set.CreditLine, int64(1_500_000_000))
	})
	t.Run("OR-J26-S30/a-view-applies-the-customers-own-delinquency-policy", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, true, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.ArrearsGraceDays = ptr(30)
			m.BillingPolicies = []billing.BillingPolicy{{Name: "strict", DelinquencyGraceDays: ptr(0), DelinquencyAmountFloor: ptr(int64(0)), PolicyCurrency: "USD"}}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{BillingPolicy: catalog.Value("strict")})
		require.NoError(t, err)
		oneUsage(t, a.alpha, usageInput(customer, "overdue-under-strict-policy", 3))
		fleet := startFleet(t, a.world)
		postUsageMonth(t, a.world, fleet)
		runUsageDue(t, fleet)
		a.clock.Advance(24 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.True(t, oneUsageInvoice(t, a, customer).Usage.Delinquent, "the customer's policy has no grace")
		out := syncUsage(t, a.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{computeView(customer)}})
		require.NotNil(t, out.LimitSets[0].Refusal)
		require.Equal(t, billing.DenyDelinquentUnpaidInvoice, out.LimitSets[0].Refusal.DenyCode)
	})
	t.Run("OR-J26-S70/eur-usage-is-collected-on-the-one-default-card", func(t *testing.T) {
		a, p, customer := usageBillingAccount(t, false, usageTermsIn("EUR"))
		meterIn(t, a.alpha, "EUR", 10_000_000)
		// Thirty euros reach the euro credit line, which the one default
		// card extends: billed and collected at once.
		oneUsage(t, a.alpha, usageIn(customer, "EUR", "euro-work", 3))
		a.clock.Advance(time.Second)
		fleet := startFleet(t, a.world)
		runUsageDue(t, fleet)
		var invoice billing.Invoice
		require.Eventually(t, func() bool {
			rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
			if err != nil || len(rows.Items) != 1 {
				return false
			}
			invoice = rows.Items[0]
			return invoice.Status == billing.InvoicePaid
		}, 15*time.Second, 20*time.Millisecond, "the euro invoice is collected")
		require.Equal(t, catalog.Currency("EUR"), invoice.Currency)
		require.EqualValues(t, 30_000_000, invoice.Total)
		p.money(t, 1, 3000)
		var euros []nmimock.Sale
		for _, sale := range p.core.Sales() {
			if sale.Currency == "EUR" {
				euros = append(euros, sale)
			}
		}
		require.Len(t, euros, 1)
		require.Equal(t, "30.00", euros[0].Amount)
		require.Equal(t, "4242", euros[0].Card.Last4, "the default card")
	})
	t.Run("OR-J26-S71/one-revocation-bills-and-holds-every-currency-until-the-default-is-set-again", func(t *testing.T) {
		a, _, customer := usageBillingAccount(t, false, usageTermsIn("EUR"))
		usageMeter(t, a.alpha, 10_000_000)
		meterIn(t, a.alpha, "EUR", 10_000_000)
		oneUsage(t, a.alpha, usageInput(customer, "dollar-work", 1))
		oneUsage(t, a.alpha, usageIn(customer, "EUR", "euro-work", 1))
		a.clock.Advance(time.Second)
		agreement := unscheduledAgreement(t, a)
		require.NotNil(t, agreement.PaymentMethodID)
		status, raw := a.request(t, http.MethodPost, "/v1/me/agreements/"+agreement.ID.String()+"/revoke", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var revoked billing.AgreementRevocation
		require.NoError(t, json.Unmarshal(raw, &revoked))
		totals := map[catalog.Currency]int64{}
		for _, invoice := range revoked.UsageInvoices {
			totals[invoice.Currency] = invoice.Total
		}
		require.Equal(t, map[catalog.Currency]int64{"USD": 10_000_000, "EUR": 10_000_000}, totals, "one final bill per currency")
		require.Equal(t, map[catalog.Currency]billing.BillingMode{"USD": billing.BillingModePrepaid, "EUR": billing.BillingModePrepaid}, myBillingModes(t, a),
			"each balance spends only what it holds")
		status, raw = a.request(t, http.MethodGet, "/v1/me", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var me billing.CustomerAccount
		require.NoError(t, json.Unmarshal(raw, &me))
		require.Equal(t, agreement.PaymentMethodID, me.DefaultPaymentMethodID, "the card stays the default")

		// Setting the same card again is a new agreement: arrears in both.
		setDefaultCard(t, a, a.aliceToken, *agreement.PaymentMethodID)
		require.NotEqual(t, agreement.ID, unscheduledAgreement(t, a).ID)
		require.Equal(t, map[catalog.Currency]billing.BillingMode{"USD": billing.BillingModeArrears, "EUR": billing.BillingModeArrears}, myBillingModes(t, a))
	})
	t.Run("OR-J26-S72/a-usdc-account-stays-prepaid-with-a-default-card-and-no-card-is-charged", func(t *testing.T) {
		a, p, customer := usageBillingAccount(t, false, usageTermsIn("USDC"))
		_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{
			{CustomerID: customer, Currency: "USD", Amount: 1_000_000, Source: "merchant", SourceID: "held-usd"},
			{CustomerID: customer, Currency: "USDC", Amount: 1_000_000, Source: "merchant", SourceID: "held-usdc"},
		})
		require.NoError(t, err)
		// A card charges fiat only: the default extends credit in dollars,
		// none in USDC, under the same usage terms.
		require.Equal(t, map[catalog.Currency]billing.BillingMode{"USD": billing.BillingModeArrears, "USDC": billing.BillingModePrepaid}, myBillingModes(t, a))
		usdc, err := invoke[*billing.Balance](t.Context(), a.alphaRemote, "GetBalance", customer, billing.GetBalanceParams{Currency: "USDC"})
		require.NoError(t, err)
		require.Equal(t, billing.BillingModePrepaid, usdc.BillingMode)
		over := reservation(customer, "usdc-over", 5_000_000)
		over.Currency = "USDC"
		refused := admitOne(t, a.alpha, over)
		require.False(t, refused.Allowed(), "only the USDC it holds")
		require.Contains(t, []billing.DenyCode{billing.DenyInsufficientBalance, billing.DenyInsufficientCredit}, refused.Refusal().DenyCode)
		require.True(t, admitOne(t, a.alpha, reservation(customer, "usd-over", 5_000_000)).Allowed(), "the dollar line takes it")
		p.money(t, 0, 0)
		for _, sale := range p.core.Sales() {
			require.NotEqual(t, "USDC", sale.Currency, "no card is charged in USDC")
		}
	})
	t.Run("OR-J26-S77/after-a-revocation-a-later-usage-invoice-is-not-charged", func(t *testing.T) {
		a, p, customer := usageBillingWorld(t, false)
		agreement := unscheduledAgreement(t, a)
		status, raw := a.request(t, http.MethodPost, "/v1/me/agreements/"+agreement.ID.String()+"/revoke", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		fleet := startFleet(t, a.world)
		// Usage reported while revoked overdraws the balance and is billed at
		// the credit line, but no card is charged for it.
		billed := func(n int, id string) billing.Invoice {
			t.Helper()
			oneUsage(t, a.alpha, usageInput(customer, id, 3))
			a.clock.Advance(time.Second)
			runUsageDue(t, fleet)
			var invoice billing.Invoice
			require.Eventually(t, func() bool {
				rows := usageInvoices(t, a.alpha, customer)
				if len(rows) != n {
					return false
				}
				invoice = rows[0]
				return true
			}, 15*time.Second, 20*time.Millisecond, "the usage is billed")
			runUsageDue(t, fleet)
			return invoice
		}
		first := billed(1, "revoked-usage")
		require.Equal(t, billing.InvoiceOpen, first.Status)
		p.money(t, 0, 0)

		// The customer pays it in person with the default card: that restores
		// no collection agreement.
		status, raw = payMyRenewal(t, a, first, *agreement.PaymentMethodID, "pays-itself")
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Eventually(t, func() bool {
			invoice, err := a.alpha.Invoices().Get(t.Context(), first.ID)
			return err == nil && invoice.Status == billing.InvoicePaid
		}, 15*time.Second, 20*time.Millisecond)
		p.money(t, 1, 3000)
		status, raw = a.request(t, http.MethodGet, "/v1/me/agreements", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var live billing.ListPage[billing.Agreement]
		require.NoError(t, json.Unmarshal(raw, &live))
		require.False(t, slices.ContainsFunc(live.Items, func(m billing.Agreement) bool { return m.Kind == billing.MandateUnscheduled }))

		// A later invoice waits for the customer.
		later := billed(2, "later-usage")
		current, err := a.alpha.Invoices().Get(t.Context(), later.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, current.Status)
		require.Nil(t, current.Payment.PaymentID)
		p.money(t, 1, 3000)
	})
	t.Run("OR-J26-S65/customer-balances-show-the-admitted-mode-prepaid-without-a-card-and-arrears-with-one", func(t *testing.T) {
		a, _, alice := usageBillingAccount(t, false)
		bob := billing.CustomerID(uuid.MustParse(a.bob.ID))
		_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{
			{CustomerID: bob, Currency: "USD", Amount: 1_000_000, Source: "merchant", SourceID: "usage-mode"},
			{CustomerID: alice, Currency: "USD", Amount: 1_000_000, Source: "merchant", SourceID: "usage-mode"},
		})
		require.NoError(t, err)
		for _, customer := range []billing.CustomerID{bob, alice} {
			var settings int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(a.world, "money_accounts")+" WHERE merchant_id=$1 AND customer_id=$2 AND billing_mode IS NOT NULL",
				a.alpha.MerchantID().UUID(), customer.UUID()).Scan(&settings))
			require.Zero(t, settings, "no settings write chose a mode: alice's default card is the customer's, in no currency")
		}
		for _, customer := range []struct {
			id         billing.CustomerID
			token      string
			mode       billing.BillingMode
			creditLine int64
		}{
			{bob, a.bobToken, billing.BillingModePrepaid, 0},
			{alice, a.aliceToken, billing.BillingModeArrears, 30_000_000},
		} {
			admin, err := invoke[*billing.Balance](t.Context(), a.alphaRemote, "GetBalance", customer.id, billing.GetBalanceParams{Currency: "USD"})
			require.NoError(t, err)
			require.Equal(t, customer.mode, admin.BillingMode)
			require.EqualValues(t, 1_000_000, admin.BalanceAmount)
			status, raw := a.request(t, http.MethodGet, "/v1/me", customer.token, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var me billing.CustomerAccount
			require.NoError(t, json.Unmarshal(raw, &me))
			require.Len(t, me.Balances, 1)
			require.Equal(t, catalog.Currency("USD"), me.Balances[0].Currency)
			require.Equal(t, customer.mode, me.Balances[0].BillingMode)
			limits, err := invoke[*billing.ListPage[billing.CustomerLimit]](t.Context(), a.alphaRemote, "ListCustomerLimits", billing.CustomerLimitListParams{CustomerID: customer.id})
			require.NoError(t, err)
			require.Empty(t, limits.Next)
			var balanceLine billing.CustomerLimit
			for _, line := range limits.Items {
				if line.Limit == catalog.BalanceLimit && line.Unit == "USD" {
					balanceLine = line
					break
				}
			}
			require.Equal(t, catalog.BalanceLimit, balanceLine.Limit)
			require.Equal(t, admin.BalanceAmount+customer.creditLine, balanceLine.Capacity)
		}
	})
}
