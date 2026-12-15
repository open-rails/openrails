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
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

type usageDueJob struct{}

func (usageDueJob) Kind() string { return "openrails.usage_invoices" }

func runUsageDue(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	// A usage sync's balance check runs on the replica after it answers, and
	// may queue the usage invoicing a crossing calls for: both finish first.
	eventually(t, func() bool {
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.usage_balances", "openrails.usage_invoices").
			States(rivertype.JobStateAvailable, rivertype.JobStateScheduled, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStatePending).First(1))
		return err == nil && len(jobs.Jobs) == 0
	}, 30*time.Second, 20*time.Millisecond, "the balance checks and the invoicing they queued finished")
	for range 2 {
		job, err := fleet.Insert(t.Context(), usageDueJob{}, &river.InsertOpts{Queue: queueBilling})
		require.NoError(t, err)
		eventually(t, func() bool {
			row, err := fleet.JobGet(t.Context(), job.Job.ID)
			return err == nil && row.State == rivertype.JobStateCompleted
		}, 15*time.Second, 20*time.Millisecond)
	}
}

func usageBillingWorld(t *testing.T, manual bool, configure ...func(*world)) (*authorityWorld, *nmiJournal, billing.CustomerID) {
	t.Helper()
	return usageBillingWorldAt(t, manual, 12*time.Hour, configure...)
}

func scheduledDollarUsage(t *testing.T, threshold string) (*authorityWorld, billing.CustomerID) {
	t.Helper()
	a, _, customer := usageBillingAccount(t, true, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.UsageBilling.Currencies[0].CreditLimit = money("100 USD")
		m.UsageBilling.Currencies[0].MinimumInvoiceAmount = "0"
		m.UsageBilling.Currencies[0].CollectionThreshold = ptr(catalog.Decimal(threshold))
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	usageMeter(t, a.alpha, 1_000_000)
	return a, customer
}

// usageBillingWorldAt is usageBillingWorld starting hour into the 24th: from
// 11:00 a running charge of 12 h 10 s stops before the bill date.
func usageBillingWorldAt(t *testing.T, manual bool, hour time.Duration, configure ...func(*world)) (*authorityWorld, *nmiJournal, billing.CustomerID) {
	t.Helper()
	a, p, customer := usageBillingAccountAt(t, manual, hour, configure...)
	usageMeter(t, a.alpha, 10_000_000)
	return a, p, customer
}

// usageBillingAccount is alice with a saved card and a $30 USD credit line,
// billed on the 25th: the merchant's usage_billing terms bill it. The clock
// starts at noon on the 24th.
func usageBillingAccount(t *testing.T, manual bool, configure ...func(*world)) (*authorityWorld, *nmiJournal, billing.CustomerID) {
	t.Helper()
	return usageBillingAccountAt(t, manual, 12*time.Hour, configure...)
}

// usageBillingAccountAt is usageBillingAccount starting hour into the 24th.
func usageBillingAccountAt(t *testing.T, manual bool, hour time.Duration, configure ...func(*world)) (*authorityWorld, *nmiJournal, billing.CustomerID) {
	t.Helper()
	changes := append([]func(*world){func(w *world) {
		w.clock.advanceTo(dayOfMonth(w.clock.Now(), 24).Add(hour))
		m := cfgMerchant(w.cfg, "alpha")
		m.UsageBilling = &billing.UsageBillingSettings{BillingDay: 25, Currencies: []billing.UsageBillingCurrency{{Currency: "USD", CreditLimit: money("30 USD"), MinimumInvoiceAmount: money("1 USD"),
			DelinquencyGraceDays: ptr(0), DelinquencyFloor: ptr(catalog.Decimal("0"))}}}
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

// vaultUsageBillingAccount is usageBillingAccount on a merchant whose
// configuration Vault holds, which an operator command reads too: alice's
// default card on its NMI PSP, a $30 USD credit line under the usage terms,
// usage at $10 a unit. configure runs as the world is built.
func vaultUsageBillingAccount(t *testing.T, configure ...func(*world)) (*authorityWorld, billing.CustomerID) {
	t.Helper()
	a, p := vaultNMIWorld(t, configure...)
	psp := takingPSP(t, a.alphaRemote, nmiAccount("nmi", "critical-gateway"))
	_, err := a.alphaRemote.Merchant().Update(t.Context(), billing.UpdateMerchantConfigurationParams{DisplayName: ptr("Alpha"), MerchantSettings: &billing.MerchantSettings{
		UsageBilling: &billing.UsageBillingSettings{BillingDay: 25, Currencies: []billing.UsageBillingCurrency{{Currency: "USD", CreditLimit: decUSD(30_000_000), MinimumInvoiceAmount: decUSD(1_000_000)}}}}})
	require.NoError(t, err)
	usageMeter(t, a.alpha, 10_000_000)
	status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psp.ID, Token: p.core.Tokenize(nmimock.Card{Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
	require.Equal(t, http.StatusCreated, status, string(raw))
	var saved billing.PaymentMethod
	require.NoError(t, json.Unmarshal(raw, &saved))
	setDefaultCard(t, a, a.aliceToken, saved.ID)
	return a, billing.CustomerID(uuid.MustParse(a.alice.ID))
}

// dayOfMonth is the first day-th of a month, 00:00 UTC, at or after at.
func dayOfMonth(at time.Time, day int) time.Time {
	at = at.UTC()
	d := time.Date(at.Year(), at.Month(), day, 0, 0, 0, 0, time.UTC)
	if d.Before(at) {
		d = time.Date(at.Year(), at.Month()+1, day, 0, 0, 0, 0, time.UTC)
	}
	return d
}

// billDate is a usage world's next bill date: the 25th, 00:00 UTC, at or
// after at.
func billDate(at time.Time) time.Time { return dayOfMonth(at, 25) }

// billedOwedSQL is what a usage invoice ($1) bills, by its line, with when
// each line's usage accrued: by its period's end, never after the posting
// that billed it nor before its invoice's period.
const billedOwedSQL = `SELECT COALESCE(l.source, ''), l.amount,
    GREATEST(LEAST(COALESCE(l.period_ends_at - interval '1 microsecond', l.created_at), l.created_at), i.period_starts_at)
FROM %[1]s.invoice_lines l JOIN %[1]s.invoices i ON i.merchant_id = l.merchant_id AND i.id = l.invoice_id
WHERE l.invoice_id = $1 AND l.amount > 0
ORDER BY 3, l.created_at`

// billedOwed is what a usage invoice bills: each line's amount, and when the
// earliest of its usage accrued.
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
	scale := knownScale(string(invoice.Currency))
	out := map[string]int64{}
	for _, l := range invoice.Lines {
		if l.Source != nil {
			n, err := l.Amount.ParseInt64(scale)
			if err != nil {
				panic(err)
			}
			out[*l.Source] += n
		}
	}
	return out
}

// postUsageMonth runs a billing pass at the next month's start, past the end
// of the period the usage occurred in (the 25th under the usage terms): the
// period's usage posts and its invoice is issued.
func postUsageMonth(t *testing.T, w *world, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	nextMonth(w)
	postDays(t, fleet)
}

// unscheduledMandate is alice's collection mandate: one, in every currency.
func unscheduledMandate(t *testing.T, a *authorityWorld) billing.Mandate {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/me/mandates", a.aliceToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var mandates billing.ListPage[billing.Mandate]
	require.NoError(t, json.Unmarshal(raw, &mandates))
	var found []billing.Mandate
	for _, mandate := range mandates.Items {
		if mandate.Kind == billing.MandateUnscheduled {
			found = append(found, mandate)
		}
	}
	require.Len(t, found, 1, "alice has one collection mandate")
	require.Nil(t, found[0].Currency, "it covers every currency")
	require.Nil(t, found[0].Subscription)
	return found[0]
}

// usageTermsIn adds the merchant's usage terms in currency, as its USD ones.
func usageTermsIn(currency catalog.Currency) func(*world) {
	return func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.UsageBilling.Currencies = append(m.UsageBilling.Currencies, billing.UsageBillingCurrency{Currency: currency, CreditLimit: decIn(30_000_000, currency),
			MinimumInvoiceAmount: decIn(1_000_000, currency), DelinquencyGraceDays: ptr(0), DelinquencyFloor: ptr(decIn(0, currency))})
		setCfgMerchant(&w.cfg, "alpha", m)
	}
}

// usdTerms changes alpha's USD usage terms.
func usdTerms(change func(*billing.UsageBillingCurrency)) func(*world) {
	return func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		for i := range m.UsageBilling.Currencies {
			if m.UsageBilling.Currencies[i].Currency == "USD" {
				change(&m.UsageBilling.Currencies[i])
			}
		}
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
		Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decIn(amount, currency), DivideBy: 1}}}}}
	_, err = setMeterAndPrice(t.Context(), client, key, billing.SetMeterParams{EventType: key, ValueProperty: "units", Aggregation: catalog.AggregationSum}, price)
	require.NoError(t, err)
}

func usageIn(customer billing.CustomerID, currency catalog.Currency, id string, units int64) billing.UsageEvent {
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
	for _, b := range me.CreditBalances {
		out[b.Currency] = b.Receivable.BillingMode
	}
	return out
}

// usageDueAt is when the customer's USD usage account is next checked.
func usageDueAt(t *testing.T, w *world, customer billing.CustomerID) *time.Time {
	t.Helper()
	balancesChecked(t, w)
	var due *time.Time
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT usage_due_at FROM "+pgx.Identifier{w.schema, "receivables"}.Sanitize()+
		" WHERE customer_id = $1 AND currency = 'USD'", customer.UUID()).Scan(&due))
	return due
}

// usageInvoices are the customer's issued invoices, newest first: a draft is
// a period still running.
func usageInvoices(t *testing.T, client *openrails.Client, customer billing.CustomerID) []billing.Invoice {
	t.Helper()
	rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), client, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
	require.NoError(t, err)
	return slices.DeleteFunc(rows.Items, func(i billing.Invoice) bool { return i.Status == billing.InvoiceDraft })
}

// usageDraft is the customer's draft usage invoice in currency, nil with none.
func usageDraft(t *testing.T, client *openrails.Client, customer billing.CustomerID, currency catalog.Currency) *billing.Invoice {
	t.Helper()
	rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), client, "ListInvoices", billing.InvoiceListParams{CustomerID: customer, Status: billing.InvoiceDraft})
	require.NoError(t, err)
	var out *billing.Invoice
	for i, invoice := range rows.Items {
		if invoice.Currency == currency {
			require.Nil(t, out, "one draft a currency")
			out = &rows.Items[i]
		}
	}
	return out
}

// nextUsageBill is the customer's USD bill date, nil with nothing pending.
func nextUsageBill(t *testing.T, client *openrails.Client, customer billing.CustomerID) *time.Time {
	t.Helper()
	c, err := client.Customers().Get(t.Context(), customer)
	require.NoError(t, err)
	require.Len(t, c.Settings.UsageBilling, 1)
	return c.Settings.UsageBilling[0].NextBillAt
}

// oneUsageInvoice is the customer's one issued usage invoice.
func oneUsageInvoice(t *testing.T, a *authorityWorld, customer billing.CustomerID) billing.Invoice {
	t.Helper()
	rows := usageInvoices(t, a.alpha, customer)
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].Usage)
	return rows[0]
}

func TestUsageBillingContracts(t *testing.T) {
	t.Run("OR-J26-S90/scheduled-usage-bills-wait-for-late-events-in-the-grace-hour", func(t *testing.T) {
		a, customer := scheduledDollarUsage(t, "100")
		bill := billDate(a.clock.Now())
		lapse := bill.Add(15 * time.Minute)
		grants, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: customer, Currency: "USD", Amount: "5", Source: "critical", SourceID: "grace-lapse", ExpiresAt: &lapse,
		}})
		require.NoError(t, err)
		oneUsage(t, a.alpha, usageInput(customer, "before-bill", 1))
		fleet := quietFleet(t, a.world)
		a.clock.advanceTo(bill.Add(10 * time.Minute))
		runUsageDue(t, fleet)
		require.Empty(t, usageInvoices(t, a.alpha, customer))
		sameInstant(t, bill, *nextUsageBill(t, a.alpha, customer), "the grace stays outside the pricing period")

		a.clock.advanceTo(bill.Add(20 * time.Minute))
		postDays(t, fleet)
		eventually(t, func() bool { return grantExpired(t, a.alpha, grants[0].ID) > 0 }, 15*time.Second, 50*time.Millisecond)
		require.Empty(t, usageInvoices(t, a.alpha, customer), "settling the lapse did not issue the invoice")
		draft := usageDraft(t, a.alpha, customer, "USD")
		require.NotNil(t, draft)
		require.EqualValues(t, 1_000_000, parseUSD(t, draft.Usage.AmountPaid))

		late := usageInput(customer, "during-grace", 1)
		late.Timestamp = bill.Add(-time.Minute)
		oneUsage(t, a.alpha, late)
		a.clock.advanceTo(bill.Add(61 * time.Minute))
		runUsageDue(t, fleet)
		invoice := oneUsageInvoice(t, a, customer)
		require.Equal(t, draft.ID, invoice.ID)
		require.EqualValues(t, 2_000_000, parseUSD(t, invoice.Total))
		sameInstant(t, bill, invoice.Usage.PeriodEndsAt)
	})

	t.Run("OR-J26-S91/moving-the-anchor-moves-the-draft-that-already-used-credit", func(t *testing.T) {
		a, customer := scheduledDollarUsage(t, "100")
		bill := billDate(a.clock.Now())
		newBill := dayOfMonth(bill, 27)
		lapse := bill.Add(-2 * time.Hour)
		grants, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: customer, Currency: "USD", Amount: "5", Source: "critical", SourceID: "before-old-bill", ExpiresAt: &lapse,
		}})
		require.NoError(t, err)
		oneUsage(t, a.alpha, usageInput(customer, "on-the-lapsing-grant", 1))
		fleet := quietFleet(t, a.world)
		a.clock.advanceTo(lapse.Add(time.Minute))
		postDays(t, fleet)
		eventually(t, func() bool { return grantExpired(t, a.alpha, grants[0].ID) > 0 }, 15*time.Second, 50*time.Millisecond)
		draft := usageDraft(t, a.alpha, customer, "USD")
		require.NotNil(t, draft)
		require.Nil(t, draft.Number)
		require.EqualValues(t, 1_000_000, parseUSD(t, draft.Usage.AmountPaid))
		sameInstant(t, bill, draft.Usage.PeriodEndsAt)

		_, err = a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{UsageBilling: []billing.UsageBillingAccountUpdate{
			{Currency: "USD", BillingAnchor: catalog.Value(newBill)},
		}})
		require.NoError(t, err)
		a.clock.advanceTo(bill.Add(2 * time.Hour))
		oneUsage(t, a.alpha, usageInput(customer, "after-old-bill", 1))
		postDays(t, fleet)
		runUsageDue(t, fleet)
		require.Empty(t, usageInvoices(t, a.alpha, customer))
		moved := usageDraft(t, a.alpha, customer, "USD")
		require.NotNil(t, moved)
		require.Equal(t, draft.ID, moved.ID)
		sameInstant(t, draft.Usage.PeriodStartsAt, moved.Usage.PeriodStartsAt)
		sameInstant(t, newBill, moved.Usage.PeriodEndsAt)
		sameInstant(t, newBill, moved.Lines[0].Usage.PeriodEndsAt)

		a.clock.advanceTo(newBill.Add(time.Hour))
		runUsageDue(t, fleet)
		invoice := oneUsageInvoice(t, a, customer)
		require.Equal(t, draft.ID, invoice.ID)
		require.EqualValues(t, 2_000_000, parseUSD(t, invoice.Total))
		require.EqualValues(t, 1_000_000, parseUSD(t, invoice.Usage.AmountPaid))
		sameInstant(t, newBill, invoice.Usage.PeriodEndsAt)
	})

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
				fleet := quietFleet(t, a.world)
				if profile == "monthly-date" {
					runUsageDue(t, fleet)
					invoices, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
					require.NoError(t, err)
					require.Empty(t, invoices.Items, "under the threshold nothing posts before the period's end")
					p.money(t, 0, 0)
					a.clock.Advance(13 * time.Hour)
				}
				runUsageDue(t, fleet)
				eventually(t, func() bool {
					rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
					return err == nil && len(rows.Items) == 1 && rows.Items[0].Status == billing.InvoicePaid
				}, 15*time.Second, 20*time.Millisecond)
				invoice := oneUsageInvoice(t, a, customer)
				require.Equal(t, native, parseUSD(t, invoice.Total))
				require.Equal(t, native, parseUSD(t, invoice.Usage.AmountPaid))
				require.Zero(t, parseUSD(t, invoice.Usage.AmountDue))
				runUsageDue(t, fleet)
				require.Equal(t, invoice.ID, oneUsageInvoice(t, a, customer).ID)
				p.money(t, 1, cents)
				balance(t, a.alpha, customer, 0, 0, 0)
			})
		}
		for _, tc := range []struct {
			name                       string
			collectionThreshold        *catalog.Decimal
			loweredCreditLimit         catalog.Decimal
			loweredCollectionThreshold *catalog.Decimal
			waitsUnder                 string
		}{
			{
				name: "lowered-threshold", collectionThreshold: ptr(decUSD(25_000_000)),
				loweredCreditLimit: decUSD(30_000_000), loweredCollectionThreshold: ptr(decUSD(10_000_000)),
				waitsUnder: "$20 owed waits under a $25 threshold",
			},
			{
				name: "lowered-credit-limit", loweredCreditLimit: decUSD(15_000_000),
				waitsUnder: "$20 owed waits under a $30 credit limit",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Lowering the collection threshold or the credit limit bills
				// debt already above it, not at the bill date, without a restart.
				a, _ := newPSPWorld(t, func(w *world) {
					w.clock.advanceTo(dayOfMonth(w.clock.Now(), 10).Add(12 * time.Hour))
				})
				state, err := a.alphaRemote.Merchant().Update(t.Context(), billing.UpdateMerchantConfigurationParams{DisplayName: ptr("Alpha"),
					MerchantSettings: &billing.MerchantSettings{UsageBilling: &billing.UsageBillingSettings{BillingDay: 25,
						Currencies: []billing.UsageBillingCurrency{{Currency: "USD", CreditLimit: decUSD(30_000_000), CollectionThreshold: tc.collectionThreshold, MinimumInvoiceAmount: decUSD(1_000_000)}}}}})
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
				// The period runs: the $20 is pending, not yet owed.
				funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: "USD"})
				require.NoError(t, err)
				require.Equal(t, [2]int64{20_000_000, 0}, [2]int64{parseUSD(t, funds.PendingAmount), owedOf(funds)})
				require.Empty(t, usageInvoices(t, a.alpha, customer), tc.waitsUnder)
				state.UsageBilling.Currencies[0].CreditLimit = tc.loweredCreditLimit
				state.UsageBilling.Currencies[0].CollectionThreshold = tc.loweredCollectionThreshold
				_, err = a.alphaRemote.Merchant().Update(t.Context(), billing.UpdateMerchantConfigurationParams{MerchantSettings: &state.MerchantSettings})
				require.NoError(t, err)
				eventually(t, func() bool {
					var due bool
					err := a.pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM `+pgx.Identifier{a.schema, "receivables"}.Sanitize()+`
					WHERE merchant_id = $1 AND customer_id = $2 AND currency = 'USD' AND usage_due_at <= $3)`,
						a.alpha.MerchantID().UUID(), customer.UUID(), a.clock.Now()).Scan(&due)
					return err == nil && due
				}, 10*time.Second, 20*time.Millisecond)
				runUsageDue(t, fleet)
				invoice := oneUsageInvoice(t, a, customer)
				require.Equal(t, billing.InvoiceOpen, invoice.Status)
				require.EqualValues(t, 20_000_000, parseUSD(t, invoice.Total))
			})
		}
	})
	t.Run("OR-J26-S02/a-merchant-without-usage-terms-bills-usage-as-owed-and-never-charges-it", func(t *testing.T) {
		a, p, customer := usageBillingWorld(t, false, calendarMonths, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.UsageBilling = nil
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		// Credit in a unit pays none of a real currency's usage.
		_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(10_000_000), Source: "critical", SourceID: "ten"}})
		require.NoError(t, err)
		oneUsage(t, a.alpha, usageInput(customer, "debt-without-opt-in", 3))
		fleet := quietFleet(t, a.world)
		nextMonth(a.world)
		postDays(t, fleet)
		runUsageDue(t, fleet)
		// The period's invoice is all due, sent to the customer: the saved
		// card is never charged.
		invoice := oneUsageInvoice(t, a, customer)
		require.Equal(t, billing.InvoiceOpen, invoice.Status)
		require.EqualValues(t, 30_000_000, parseUSD(t, invoice.Total))
		require.Equal(t, [2]int64{0, 30_000_000}, [2]int64{parseUSD(t, invoice.Usage.AmountPaid), parseUSD(t, invoice.Usage.AmountDue)})
		require.Equal(t, billing.CollectSendInvoice, invoice.Usage.CollectionMethod)
		require.Nil(t, invoice.Usage.NextCollectionAttemptAt)
		runUsageDue(t, fleet)
		p.money(t, 0, 0)
		funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: "USD"})
		require.NoError(t, err)
		require.EqualValues(t, 30_000_000, owedOf(funds))
		require.Zero(t, parseUSD(t, funds.Balance))
		held, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: walletUnit})
		require.NoError(t, err)
		require.EqualValues(t, 10_000_000, parseCredits(t, held.Balance), "the credit is untouched")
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
					_, err = invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: decUSD(30_000_000), TransactionID: "bank-receipt-one"})
				case "waived":
					_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "WaiveInvoiceBalance", invoice.ID)
				case "uncollectible":
					_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "MarkInvoiceUncollectible", invoice.ID)
				}
				require.NoError(t, err)
				before := oneUsageInvoice(t, a, customer)
				require.EqualValues(t, 30_000_000, parseUSD(t, before.Total))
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
				require.Equal(t, expectedPaid, parseUSD(t, before.Usage.AmountPaid))
				require.Equal(t, expectedDue, parseUSD(t, before.Usage.AmountDue))
				funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: "USD"})
				require.NoError(t, err)
				require.Equal(t, expectedOwed, owedOf(funds))
				require.Zero(t, parseUSD(t, funds.Balance))
				a.clock.Advance(35 * 24 * time.Hour)
				runUsageDue(t, fleet)
				after := oneUsageInvoice(t, a, customer)
				require.Equal(t, before.ID, after.ID)
				require.Equal(t, expectedStatus, after.Status)
				require.Equal(t, expectedPaid, parseUSD(t, after.Usage.AmountPaid))
				require.Equal(t, expectedDue, parseUSD(t, after.Usage.AmountDue))
				funds, err = invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: "USD"})
				require.NoError(t, err)
				require.Equal(t, expectedOwed, owedOf(funds))
				p.money(t, 0, 0)
			})
		}
	})
	t.Run("OR-J26-S04", func(t *testing.T) {
		for _, disposition := range []string{"paid", "waived"} {
			t.Run(disposition, func(t *testing.T) {
				a, p, customer := usageBillingWorld(t, true)
				oneUsage(t, a.alpha, usageInput(customer, "overdue-work", 3))
				fleet := quietFleet(t, a.world)
				postUsageMonth(t, a.world, fleet)
				runUsageDue(t, fleet)
				a.clock.Advance(24 * time.Hour)
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				invoice := oneUsageInvoice(t, a, customer)
				require.True(t, invoice.Usage.Delinquent)
				var err error
				if disposition == "paid" {
					_, err = invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: decUSD(30_000_000), TransactionID: "bank-cleared"})
				} else {
					_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "WaiveInvoiceBalance", invoice.ID)
				}
				require.NoError(t, err)
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				require.False(t, oneUsageInvoice(t, a, customer).Usage.Delinquent)
				balance(t, a.alpha, customer, 0, 0, 0)
				events, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"delinquency.cleared"}, Limit: 100})
				require.NoError(t, err)
				require.Len(t, events.Data, 1)
				cleared := events.Data[0]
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
				require.Len(t, repeated.Data, 1, "replaying evaluation must not emit another clearance")
				p.money(t, 0, 0)
			})
		}
	})
	t.Run("OR-J26-S50", func(t *testing.T) {
		for _, disposition := range []string{"paid", "waived", "uncollectible"} {
			t.Run(disposition, func(t *testing.T) {
				a, p, customer := usageBillingWorld(t, true)
				oneUsage(t, a.alpha, usageInput(customer, "settled-at-once", 3))
				fleet := quietFleet(t, a.world)
				postUsageMonth(t, a.world, fleet)
				runUsageDue(t, fleet)
				a.clock.Advance(24 * time.Hour)
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				invoice := oneUsageInvoice(t, a, customer)
				require.True(t, invoice.Usage.Delinquent)
				var err error
				switch disposition {
				case "paid":
					_, err = invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: decUSD(30_000_000), TransactionID: "bank-at-once"})
				case "waived":
					_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "WaiveInvoiceBalance", invoice.ID)
				case "uncollectible":
					_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "MarkInvoiceUncollectible", invoice.ID)
				}
				require.NoError(t, err)
				cleared := func() int {
					events, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"delinquency.cleared"}, Limit: 100})
					require.NoError(t, err)
					return len(events.Data)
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
		// The period's end bills the usage; revoking the collection agreement
		// then bills nothing more.
		fleet := quietFleet(t, a.world)
		postUsageMonth(t, a.world, fleet)
		status, raw := a.request(t, http.MethodPost, "/v1/me/mandates/"+unscheduledMandate(t, a).ID.String()+"/revoke", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		// The invoice is open while its collection runs too, and the pass tells
		// none with a collection in flight: wait for the collection's outcome.
		eventually(t, func() bool {
			return operationsIdle(t, fleet) && oneUsageInvoice(t, a, customer).Status == billing.InvoiceOpen
		}, 15*time.Second, 50*time.Millisecond,
			"the declined collection leaves the invoice open")
		a.clock.Advance(time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Len(t, loggedFacts(t, a.world, "invoice_overdue"), 1, "the billing pass tells the overdue invoice")
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Len(t, loggedFacts(t, a.world, "invoice_overdue"), 1, "told once")
	})
	t.Run("OR-J26-S40/usage-pass-bills-past-a-full-page-of-due-accounts", func(t *testing.T) {
		a, p, customer := usageBillingWorld(t, false)
		// Two hundred accounts due ahead of Alice's fill the pass's first page.
		mid := a.alpha.MerchantID().UUID()
		_, err := a.pool.Exec(t.Context(), `WITH c AS (INSERT INTO `+pgx.Identifier{a.schema, "customers"}.Sanitize()+` (id, merchant_id)
			SELECT ('00000000-0000-0000-0000-' || lpad(to_hex(g), 12, '0'))::uuid, $1 FROM generate_series(1, 200) g RETURNING id)
			INSERT INTO `+pgx.Identifier{a.schema, "receivables"}.Sanitize()+` (merchant_id, customer_id, billing_mode, currency, usage_due_at)
			SELECT $1, id, 'arrears', 'USD', to_timestamp(0) FROM c`, mid)
		require.NoError(t, err)
		oneUsage(t, a.alpha, usageInput(customer, "past-the-first-page", 3))
		fleet := startFleet(t, a.world)
		postUsageMonth(t, a.world, fleet)
		eventually(t, func() bool {
			rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
			return err == nil && len(rows.Items) == 1 && rows.Items[0].Status == billing.InvoicePaid
		}, 30*time.Second, 50*time.Millisecond, "the pass continues past its first page")
		eventually(t, func() bool {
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
		bill := billDate(a.clock.Now())
		oneUsage(t, a.alpha, usageInput(customer, "billed-in-full", 2))
		fleet := startFleet(t, a.world)
		a.clock.Advance(13 * time.Hour)
		runUsageDue(t, fleet)
		eventually(t, func() bool {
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
		sameInstant(t, bill.AddDate(0, 1, 0), next.UTC())
	})
	t.Run("OR-J26-S73/a-restored-account-keeps-its-due-date-and-bills-once", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, false)
		// $30 reaches the credit line: the account is checked at once, and no
		// pass runs before the archive.
		syncUsage(t, a.alpha, billing.SyncUsageParams{SessionID: newStream(), Close: true, Events: []billing.UsageEvent{usageInput(customer, "pulled-forward", 3)}})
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
			w.clock.advanceTo(a.clock.Now().Add(time.Hour))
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
		target.engine, err = embedded.New(t.Context(), cfg, target.deps)
		require.NoError(t, err)
		client, err = target.engine.Merchant(a.alpha.MerchantID())
		require.NoError(t, err)
		hostCLI(t, target, "merchant", "writes", "full", "--merchant", "id:"+client.MerchantID().String(), "--by", "critical verified operator", "--reason", "the source is stopped")
		fleet := quietFleet(t, target)
		runUsageDue(t, fleet)
		runUsageDue(t, fleet)
		invoices := usageInvoices(t, client, customer)
		require.Len(t, invoices, 1, "billed at once, and once")
		require.EqualValues(t, 30_000_000, parseUSD(t, invoices[0].Total))
		require.Nil(t, nextUsageBill(t, client, customer), "nothing is left to bill")
	})
	t.Run("OR-J26-S74/a-bill-under-the-minimum-moves-its-date-a-month-and-does-not-repeat", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, false, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.UsageBilling.Currencies[0].MinimumInvoiceAmount = decUSD(15_000_000)
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		bill := billDate(a.clock.Now())
		oneUsage(t, a.alpha, usageInput(customer, "under-the-minimum", 1))
		sameInstant(t, bill, nextUsageBill(t, a.alpha, customer).UTC())
		fleet := quietFleet(t, a.world)
		a.clock.advanceTo(bill.Add(time.Hour))
		runUsageDue(t, fleet)
		require.Empty(t, usageInvoices(t, a.alpha, customer), "$10 is under the $15 minimum")
		require.EqualValues(t, 10_000_000, owed(t, a.alpha, customer), "the debt stays")
		carried := func(end time.Time) {
			t.Helper()
			draft := usageDraft(t, a.alpha, customer, "USD")
			require.NotNil(t, draft, "the period's draft carries the debt")
			require.True(t, draft.Usage.PeriodEndsAt.Equal(end), "into the next period: %s", draft.Usage.PeriodEndsAt)
			require.EqualValues(t, 10_000_000, parseUSD(t, draft.Usage.AmountDue))
		}
		carried(bill.AddDate(0, 1, 0))
		sameInstant(t, bill.AddDate(0, 1, 0), nextUsageBill(t, a.alpha, customer).UTC())
		due := usageDueAt(t, a.world, customer)
		require.NotNil(t, due)
		sameInstant(t, bill.AddDate(0, 1, 0), due.UTC(), "next checked at its new bill date")
		a.clock.Advance(time.Hour)
		runUsageDue(t, fleet)
		require.Empty(t, usageInvoices(t, a.alpha, customer))
		sameInstant(t, bill.AddDate(0, 1, 0), nextUsageBill(t, a.alpha, customer).UTC(), "the check does not repeat before it")
		a.clock.advanceTo(bill.AddDate(0, 1, 0).Add(time.Hour))
		runUsageDue(t, fleet)
		require.Empty(t, usageInvoices(t, a.alpha, customer))
		carried(bill.AddDate(0, 2, 0))
		sameInstant(t, bill.AddDate(0, 2, 0), nextUsageBill(t, a.alpha, customer).UTC())
	})
	t.Run("OR-J26-S75/a-threshold-crossed-after-a-bill-date-before-the-pass-bills-at-once", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, false)
		bill := billDate(a.clock.Now())
		oneUsage(t, a.alpha, usageInput(customer, "before-the-date", 1))
		sameInstant(t, bill, nextUsageBill(t, a.alpha, customer).UTC())
		a.clock.advanceTo(bill.Add(time.Hour))
		oneUsage(t, a.alpha, usageInput(customer, "past-the-date", 2))
		fleet := quietFleet(t, a.world)
		runUsageDue(t, fleet)
		// One check bills the period that ended and the crossing, each on its
		// period's invoice.
		invoices := periodUsageInvoices(t, a.alpha, customer)
		require.Len(t, invoices, 2, "one check bills the bill date and the crossing")
		ended, crossing := invoices[0], invoices[1]
		require.Equal(t, [2]int64{10_000_000, 20_000_000}, [2]int64{parseUSD(t, ended.Total), parseUSD(t, crossing.Total)})
		require.True(t, ended.Usage.PeriodEndsAt.Equal(bill) && crossing.Usage.PeriodStartsAt.Equal(bill), "%s, %s", ended.Usage.PeriodEndsAt, crossing.Usage.PeriodStartsAt)
		require.Nil(t, usageDraft(t, a.alpha, customer, "USD"))
		runUsageDue(t, fleet)
		require.Len(t, usageInvoices(t, a.alpha, customer), 2)
	})
	t.Run("OR-J26-S76/an-anchor-moved-later-checks-the-old-date-and-bills-at-the-new-one", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, false)
		bill := billDate(a.clock.Now())
		anchor := dayOfMonth(bill, 5)
		oneUsage(t, a.alpha, usageInput(customer, "anchored", 2))
		sameInstant(t, bill, nextUsageBill(t, a.alpha, customer).UTC())
		_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{UsageBilling: []billing.UsageBillingAccountUpdate{
			{Currency: "USD", BillingAnchor: catalog.Value(anchor)}}})
		require.NoError(t, err)
		sameInstant(t, anchor, nextUsageBill(t, a.alpha, customer).UTC())
		due := usageDueAt(t, a.world, customer)
		require.NotNil(t, due)
		sameInstant(t, bill, due.UTC(), "a later date leaves the check at the old one")
		fleet := quietFleet(t, a.world)
		a.clock.advanceTo(bill.Add(time.Hour))
		runUsageDue(t, fleet)
		require.Empty(t, usageInvoices(t, a.alpha, customer), "the old date checks and bills nothing under the threshold")
		due = usageDueAt(t, a.world, customer)
		require.NotNil(t, due)
		sameInstant(t, anchor, due.UTC())
		a.clock.advanceTo(anchor.Add(time.Hour))
		runUsageDue(t, fleet)
		invoices := usageInvoices(t, a.alpha, customer)
		require.Len(t, invoices, 1)
		require.EqualValues(t, 20_000_000, parseUSD(t, invoices[0].Total))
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
		eventually(t, func() bool { return running("openrails.usage_invoices") == 0 }, 10*time.Second, 50*time.Millisecond,
			"no usage pass waits on the gateway")
		require.Equal(t, 1, running("openrails.provider_operation"), "the collection's own operation job charges")
		hold.Release()
		eventually(t, func() bool {
			rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
			return err == nil && len(rows.Items) == 1 && rows.Items[0].Status == billing.InvoicePaid
		}, 15*time.Second, 20*time.Millisecond)
		p.money(t, 1, 3000)
	})
	t.Run("OR-J26-S54/a-running-charge-is-billed-through-its-periods-end-at-the-bill-date", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, true)
		bill := billDate(a.clock.Now())
		oneUsage(t, a.alpha, usageInput(customer, "before-the-bill-date", 1))
		_, err := a.alpha.UsageSessions().Start(t.Context(), billing.StartUsageSessionParams{Reference: "through-the-bill-date", CustomerID: customer, Currency: "USD", RatePerHour: decUSD(360_000)})
		require.NoError(t, err)
		// No billing pass runs: the usage-billing check closes the period.
		fleet := quietFleet(t, a.world)
		a.clock.Advance(13*time.Hour + 10*time.Second)
		runUsageDue(t, fleet)
		invoice := oneUsageInvoice(t, a, customer)
		// 10 USD of usage and 12 h at 0.36 USD an hour, to the period's end.
		require.EqualValues(t, 14_320_000, parseUSD(t, invoice.Total))
		require.True(t, invoice.Usage.PeriodEndsAt.Equal(bill), "%s", invoice.Usage.PeriodEndsAt)
		lines := chargeLines(invoice)
		require.Len(t, lines, 1)
		require.True(t, lines[0].Usage.PeriodEndsAt.Equal(bill), "the charge through the period's end: %s", lines[0].Usage.PeriodEndsAt)
		// The hour and ten seconds since belong to the next period's draft.
		draft := usageDraft(t, a.alpha, customer, "USD")
		require.NotNil(t, draft)
		require.EqualValues(t, 361_000, parseUSD(t, draft.Total))
	})
	t.Run("OR-J26-S64/running-charges-bill-on-the-merchants-usage-terms-without-clickhouse", func(t *testing.T) {
		// No host setting turns usage billing on, and the deployment has no
		// event store: the merchant's usage_billing terms bill its running
		// charges from PostgreSQL alone.
		a, _, customer := usageBillingAccount(t, true, func(w *world) { w.deps.ClickHouse = nil })
		bill := billDate(a.clock.Now())
		_, err := a.alpha.UsageSessions().Start(t.Context(), billing.StartUsageSessionParams{Reference: "without-the-store", CustomerID: customer, Currency: "USD", RatePerHour: decUSD(360_000)})
		require.NoError(t, err)
		fleet := quietFleet(t, a.world)
		// Starting the charge gave the account its bill date, the 25th.
		a.clock.Advance(13*time.Hour + 10*time.Second)
		runUsageDue(t, fleet)
		invoice := oneUsageInvoice(t, a, customer)
		// 12 h at 0.36 USD an hour, to the period's end.
		require.EqualValues(t, 4_320_000, parseUSD(t, invoice.Total))
		require.True(t, invoice.Usage.PeriodEndsAt.Equal(bill), "%s", invoice.Usage.PeriodEndsAt)
	})
	t.Run("OR-J26-S56/usage-reported-after-its-days-invoice-is-owed-after-that-invoice", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, true)
		start := a.clock.Now()
		oneUsage(t, a.alpha, usageInput(customer, "on-time", 1))
		fleet := quietFleet(t, a.world)
		a.clock.Advance(13 * time.Hour)
		runUsageDue(t, fleet)
		first := oneUsageInvoice(t, a, customer)
		require.EqualValues(t, 10_000_000, parseUSD(t, first.Total))
		// Usage of the billed day reported an hour after its invoice, enough to
		// reach the threshold: it is billed at once, on the next period's
		// invoice, its line naming its own period.
		a.clock.Advance(time.Hour)
		late := usageInput(customer, "late", 3)
		late.Timestamp = start.Add(time.Hour)
		oneUsage(t, a.alpha, late)
		runUsageDue(t, fleet)
		rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, rows.Items, 2)
		require.Nil(t, usageDraft(t, a.alpha, customer, "USD"))
		second := rows.Items[0]
		if second.ID == first.ID {
			second = rows.Items[1]
		}
		require.NotNil(t, second.Usage)
		require.EqualValues(t, 30_000_000, parseUSD(t, second.Total))
		require.False(t, owedAccruedAt(t, a.world, second.ID).Before(first.Usage.PeriodEndsAt), "late usage is owed after the invoice that billed its day")
		require.True(t, second.Usage.PeriodEndsAt.After(first.Usage.PeriodEndsAt))
		require.True(t, second.Usage.PeriodStartsAt.Equal(first.Usage.PeriodEndsAt), "the next period's invoice: %s", second.Usage.PeriodStartsAt)
		same(t, []meteredLine{{meter: "compute", quantity: qty("3"), amount: 30_000_000}}, periodless(t, late.Timestamp, &second), "its line's period covers it")
	})
	t.Run("OR-J26-S57/a-period-that-ends-within-a-day-bills-that-days-usage-in-it", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, true)
		turn := billDate(a.clock.Now()).Add(14 * time.Hour)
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
		require.EqualValues(t, 10_000_000, parseUSD(t, invoice.Total))
		require.True(t, invoice.Usage.PeriodStartsAt.Before(turn), "owed at %s, after its period ended", invoice.Usage.PeriodStartsAt)
	})
	t.Run("OR-J26-S63/a-usage-invoices-period-covers-the-usage-it-bills", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, true)
		occurred := a.clock.Now().UTC()
		bill := billDate(occurred)
		oneUsage(t, a.alpha, usageInput(customer, "in-its-period", 3))
		// The usage reaches the credit line, so its bill is queued at once:
		// the month ends before a worker runs, or the bill races the clock.
		nextMonth(a.world)
		fleet := startFleet(t, a.world)
		// The period's end owes it at the period's last instant; the invoice
		// that bills it states that period.
		postDays(t, fleet)
		runUsageDue(t, fleet)
		invoice := oneUsageInvoice(t, a, customer)
		require.EqualValues(t, 30_000_000, parseUSD(t, invoice.Total))
		require.NotNil(t, invoice.Usage)
		require.False(t, invoice.Usage.PeriodStartsAt.After(occurred), "the period %s..%s covers the usage at %s",
			invoice.Usage.PeriodStartsAt, invoice.Usage.PeriodEndsAt, occurred)
		require.True(t, occurred.Before(invoice.Usage.PeriodEndsAt))
		require.True(t, invoice.Usage.PeriodEndsAt.Equal(bill), "and ends with its pricing period, before the posting that billed it: %s",
			invoice.Usage.PeriodEndsAt)
	})
	t.Run("OR-J26-S58/revoking-the-agreement-bills-todays-usage", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, false)
		oneUsage(t, a.alpha, usageInput(customer, "today", 3))
		// The period runs and no pass ran: the revocation posts today's usage
		// on its own clock and bills it.
		a.clock.Advance(time.Second)
		status, raw := a.request(t, http.MethodPost, "/v1/me/mandates/"+unscheduledMandate(t, a).ID.String()+"/revoke", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var revoked billing.MandateRevocation
		require.NoError(t, json.Unmarshal(raw, &revoked))
		require.Len(t, revoked.UsageInvoices, 1, "the final bill")
		require.EqualValues(t, 30_000_000, parseUSD(t, revoked.UsageInvoices[0].Total))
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
		eventually(t, func() bool {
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
		sameInstant(t, declinedAt.Add(retry), *invoice.Usage.NextCollectionAttemptAt, "the merchant's schedule sets the retry")
	})
	t.Run("OR-J26-S60/a-currencys-delinquency-floor-holds-only-debt-in-it", func(t *testing.T) {
		// The euro terms' floor is a million euros; the debt is in dollars.
		a, _, customer := usageBillingWorld(t, true, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.UsageBilling.Currencies = append(m.UsageBilling.Currencies, billing.UsageBillingCurrency{Currency: "EUR", CreditLimit: money("30 EUR"),
				DelinquencyGraceDays: ptr(0), DelinquencyFloor: ptr(money("1000000 EUR"))})
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		oneUsage(t, a.alpha, usageInput(customer, "overdue-in-dollars", 3))
		fleet := quietFleet(t, a.world)
		postUsageMonth(t, a.world, fleet)
		runUsageDue(t, fleet)
		a.clock.Advance(24 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.True(t, oneUsageInvoice(t, a, customer).Usage.Delinquent, "dollar debt is held to the dollar floor, not the euro one")
	})
	t.Run("OR-J26-S61/a-currencys-cap-binds-no-money-in-another", func(t *testing.T) {
		// The yen terms cap debt at ¥1,000 and collect at ¥1,000; the dollar
		// terms lend $5,000 and collect at $30.
		a, p, customer := usageBillingWorld(t, false, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.UsageBilling.Currencies = []billing.UsageBillingCurrency{{Currency: "USD", CreditLimit: money("5000 USD"), MinimumInvoiceAmount: money("1 USD"),
				CollectionThreshold: ptr(money("30 USD")), DelinquencyFloor: ptr(catalog.Decimal("0"))},
				{Currency: "JPY", CreditLimit: money("1000 JPY"), CollectionThreshold: ptr(money("1000 JPY"))}}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		// $30 of dollar usage reaches the dollar threshold and is collected at
		// once: the yen threshold, at the fixture's rate of 1 $1,000, withholds
		// nothing.
		oneUsage(t, a.alpha, usageInput(customer, "dollar-work", 3))
		a.clock.Advance(time.Second)
		fleet := startFleet(t, a.world)
		runUsageDue(t, fleet)
		eventually(t, func() bool {
			rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
			return err == nil && len(rows.Items) == 1 && rows.Items[0].Status == billing.InvoicePaid
		}, 15*time.Second, 20*time.Millisecond, "the dollar threshold collects")
		require.EqualValues(t, 30_000_000, parseUSD(t, oneUsageInvoice(t, a, customer).Total))
		p.money(t, 1, 3000)
		// A $1,500 request is within the dollar line, which the yen cap does
		// not bind.
		out := syncUsage(t, a.alpha, billing.SyncUsageParams{SessionID: newStream(), Views: []billing.ViewParams{computeView(customer)}})
		set := out.AllowanceSets[0]
		require.Nil(t, set.Refusal)
		require.GreaterOrEqual(t, parseUSD(t, lineOf(t, viewOf(t, out, customer), catalog.BalanceAllowance).Remaining)+parseUSD(t, set.CreditLine), int64(1_500_000_000))
	})
	t.Run("OR-J26-S30/a-view-applies-the-customers-own-delinquency-terms", func(t *testing.T) {
		// The merchant grants 30 days' grace; the customer's own terms none.
		a, _, customer := usageBillingWorld(t, true, usdTerms(func(c *billing.UsageBillingCurrency) { c.DelinquencyGraceDays = ptr(30) }))
		_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{Reason: "chargebacks elsewhere",
			UsageBilling: []billing.UsageBillingAccountUpdate{{Currency: "USD", DelinquencyGraceDays: catalog.Value(0), DelinquencyFloor: catalog.Value(decUSD(0))}}})
		require.NoError(t, err)
		oneUsage(t, a.alpha, usageInput(customer, "overdue-under-strict-policy", 3))
		fleet := quietFleet(t, a.world)
		postUsageMonth(t, a.world, fleet)
		runUsageDue(t, fleet)
		a.clock.Advance(24 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.True(t, oneUsageInvoice(t, a, customer).Usage.Delinquent, "the customer's own terms give no grace")
		out := syncUsage(t, a.alpha, billing.SyncUsageParams{SessionID: newStream(), Views: []billing.ViewParams{computeView(customer)}})
		require.NotNil(t, out.AllowanceSets[0].Refusal)
		require.Equal(t, billing.DenyDelinquentUnpaidInvoice, out.AllowanceSets[0].Refusal.DenyCode)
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
		eventually(t, func() bool {
			rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
			if err != nil || len(rows.Items) != 1 {
				return false
			}
			invoice = rows.Items[0]
			return invoice.Status == billing.InvoicePaid
		}, 15*time.Second, 20*time.Millisecond, "the euro invoice is collected")
		require.Equal(t, catalog.Currency("EUR"), invoice.Currency)
		require.EqualValues(t, 30_000_000, parseDec(t, invoice.Total, knownScale("EUR")))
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
	t.Run("OR-J26-S83/yen-usage-is-collected-in-whole-yen", func(t *testing.T) {
		a, p, customer := usageBillingAccount(t, false, usageTermsIn("JPY"))
		meterIn(t, a.alpha, "JPY", 10_000_000)
		// Three units at ¥1,000 reach the ¥3,000 credit line: billed and
		// collected at once.
		oneUsage(t, a.alpha, usageIn(customer, "JPY", "yen-work", 3))
		a.clock.Advance(time.Second)
		fleet := startFleet(t, a.world)
		runUsageDue(t, fleet)
		var invoice billing.Invoice
		eventually(t, func() bool {
			rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
			if err != nil || len(rows.Items) != 1 {
				return false
			}
			invoice = rows.Items[0]
			return invoice.Status == billing.InvoicePaid
		}, 15*time.Second, 20*time.Millisecond, "the yen invoice is collected")
		require.Equal(t, catalog.Currency("JPY"), invoice.Currency)
		require.EqualValues(t, 30_000_000, parseDec(t, invoice.Total, knownScale("JPY")))
		var yen []nmimock.Sale
		for _, sale := range p.core.Sales() {
			if sale.Currency == "JPY" {
				yen = append(yen, sale)
			}
		}
		require.Len(t, yen, 1)
		require.Equal(t, "3000.00", yen[0].Amount, "NMI takes major units: ¥3,000, never ¥30")
		require.Equal(t, "4242", yen[0].Card.Last4, "the default card")
	})
	t.Run("OR-J26-S71/one-revocation-bills-and-holds-every-currency-until-the-default-is-set-again", func(t *testing.T) {
		a, _, customer := usageBillingAccount(t, false, usageTermsIn("EUR"))
		usageMeter(t, a.alpha, 10_000_000)
		meterIn(t, a.alpha, "EUR", 10_000_000)
		oneUsage(t, a.alpha, usageInput(customer, "dollar-work", 1))
		oneUsage(t, a.alpha, usageIn(customer, "EUR", "euro-work", 1))
		a.clock.Advance(time.Second)
		mandate := unscheduledMandate(t, a)
		require.NotNil(t, mandate.PaymentMethodID)
		status, raw := a.request(t, http.MethodPost, "/v1/me/mandates/"+mandate.ID.String()+"/revoke", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var revoked billing.MandateRevocation
		require.NoError(t, json.Unmarshal(raw, &revoked))
		totals := map[catalog.Currency]int64{}
		for _, invoice := range revoked.UsageInvoices {
			totals[invoice.Currency] = parseDec(t, invoice.Total, knownScale(string(invoice.Currency)))
		}
		require.Equal(t, map[catalog.Currency]int64{"USD": amount("10 USD"), "EUR": amount("10 EUR")}, totals, "one final bill per currency")
		require.Equal(t, map[catalog.Currency]billing.BillingMode{"USD": billing.BillingModePrepaid, "EUR": billing.BillingModePrepaid}, myBillingModes(t, a),
			"each balance spends only what it holds")
		status, raw = a.request(t, http.MethodGet, "/v1/me", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var me billing.CustomerAccount
		require.NoError(t, json.Unmarshal(raw, &me))
		require.Equal(t, mandate.PaymentMethodID, me.DefaultPaymentMethodID, "the card stays the default")

		// Setting the same card again is a new mandate: arrears in both.
		setDefaultCard(t, a, a.aliceToken, *mandate.PaymentMethodID)
		require.NotEqual(t, mandate.ID, unscheduledMandate(t, a).ID)
		require.Equal(t, map[catalog.Currency]billing.BillingMode{"USD": billing.BillingModeArrears, "EUR": billing.BillingModeArrears}, myBillingModes(t, a))
	})
	t.Run("OR-J26-S72/a-usdc-account-stays-prepaid-with-a-default-card-and-no-card-is-charged", func(t *testing.T) {
		a, p, customer := usageBillingAccount(t, false, usageTermsIn("USDC"))
		// A card charges fiat only: the default extends credit in dollars,
		// none in USDC, under the same usage terms.
		mode := func(currency catalog.Currency) billing.BillingMode {
			t.Helper()
			w, err := invoke[*billing.CreditBalance](t.Context(), a.alphaRemote, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: currency})
			require.NoError(t, err)
			return w.Receivable.BillingMode
		}
		require.Equal(t, billing.BillingModeArrears, mode("USD"))
		require.Equal(t, billing.BillingModePrepaid, mode("USDC"))
		over := reservation(customer, "usdc-over", amount("5 USD"))
		over.Currency = "USDC"
		refused := admitOne(t, a.alpha, over)
		require.False(t, refused.Allowed(), "no line and no wallet in USDC")
		require.Contains(t, []billing.DenyCode{billing.DenyInsufficientBalance, billing.DenyInsufficientCredit}, refused.Refusal().DenyCode)
		require.True(t, admitOne(t, a.alpha, reservation(customer, "usd-over", amount("5 USD"))).Allowed(), "the dollar line takes it")
		p.money(t, 0, 0)
		for _, sale := range p.core.Sales() {
			require.NotEqual(t, "USDC", sale.Currency, "no card is charged in USDC")
		}
	})
	t.Run("OR-J26-S77/after-a-revocation-a-later-usage-invoice-is-not-charged", func(t *testing.T) {
		a, p, customer := usageBillingWorld(t, false)
		mandate := unscheduledMandate(t, a)
		status, raw := a.request(t, http.MethodPost, "/v1/me/mandates/"+mandate.ID.String()+"/revoke", a.aliceToken, nil)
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
			eventually(t, func() bool {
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
		status, raw = payMyRenewal(t, a, first, *mandate.PaymentMethodID, "pays-itself")
		require.Equal(t, http.StatusOK, status, string(raw))
		eventually(t, func() bool {
			invoice, err := a.alpha.Invoices().Get(t.Context(), first.ID)
			return err == nil && invoice.Status == billing.InvoicePaid
		}, 15*time.Second, 20*time.Millisecond)
		p.money(t, 1, 3000)
		status, raw = a.request(t, http.MethodGet, "/v1/me/mandates", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var live billing.ListPage[billing.Mandate]
		require.NoError(t, json.Unmarshal(raw, &live))
		require.False(t, slices.ContainsFunc(live.Items, func(m billing.Mandate) bool { return m.Kind == billing.MandateUnscheduled }))

		// A later invoice waits for the customer.
		later := billed(2, "later-usage")
		current, err := a.alpha.Invoices().Get(t.Context(), later.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, current.Status)
		require.Nil(t, current.Payment.PaymentID)
		p.money(t, 1, 3000)
	})
	t.Run("OR-J26-S87/a-customer-paying-in-person-with-a-card-that-has-no-agreement-stores-it-with-that-payment", func(t *testing.T) {
		a, p, customer := usageBillingWorld(t, true)
		oneUsage(t, a.alpha, usageInput(customer, "in-person", 3))
		fleet := quietFleet(t, a.world)
		postUsageMonth(t, a.world, fleet)
		runUsageDue(t, fleet)
		invoice := oneUsageInvoice(t, a, customer)
		require.Equal(t, billing.InvoiceOpen, invoice.Status)

		// A card imported from the gateway's vault carries no agreement.
		vault := p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"})
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		imported, err := a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: a.clock.Now(), DefaultPSP: billing.PSPRef{Key: psps.Items[0].Key},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card-" + vault, Customer: customer, Rail: "nmi", RailCustomerRef: vault, RailMethodRef: p.core.Vault(vault).BillingID}}})
		require.NoError(t, err)
		require.Empty(t, imported.Blocked, "%v", imported.Reasons)
		var card uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+booksTable(a.world, "payment_methods")+" WHERE merchant_id = $1 AND rail_customer_ref = $2",
			a.alpha.MerchantID().UUID(), vault).Scan(&card))
		mandates := func() []string {
			rows, err := a.pool.Query(t.Context(), "SELECT kind || ':' || status || ':' || COALESCE(initial_transaction_id, '') FROM "+booksTable(a.world, "mandates")+
				" WHERE merchant_id = $1 AND payment_method_id = $2", a.alpha.MerchantID().UUID(), card)
			require.NoError(t, err)
			out, err := pgx.CollectRows(rows, pgx.RowTo[string])
			require.NoError(t, err)
			return out
		}
		require.Empty(t, mandates(), "the imported card has no agreement")

		// The customer, present, pays with it: the payment stores the card.
		status, raw := payMyRenewal(t, a, invoice, billing.PaymentMethodID(card), "in-person")
		require.Equal(t, http.StatusOK, status, string(raw))
		eventually(t, func() bool {
			current, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
			return err == nil && current.Status == billing.InvoicePaid
		}, 15*time.Second, 20*time.Millisecond, "the payment pays the invoice")
		p.money(t, 1, 3000)
		sale := lastSale(t, p, "1111")
		require.Equal(t, vault, sale.Vault)
		require.Equal(t, "customer", sale.InitiatedBy, "the customer initiates it")
		require.Equal(t, "stored", sale.Indicator, "as the card's storing transaction")
		require.Empty(t, sale.Initial, "citing no earlier one")
		require.Equal(t, []string{"card_on_file:active:" + sale.TransactionID}, mandates(), "the payment is the card's agreement")
	})
	t.Run("OR-J26-S65/customer-balances-show-the-admitted-mode-prepaid-without-a-card-and-arrears-with-one", func(t *testing.T) {
		a, _, alice := usageBillingAccount(t, false)
		bob := billing.CustomerID(uuid.MustParse(a.bob.ID))
		_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{
			{CustomerID: bob, Currency: walletUnit, Amount: decCredits(1_000_000), Source: "merchant", SourceID: "usage-mode"},
			{CustomerID: alice, Currency: walletUnit, Amount: decCredits(1_000_000), Source: "merchant", SourceID: "usage-mode"},
		})
		require.NoError(t, err)
		for _, customer := range []billing.CustomerID{bob, alice} {
			var settings int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(a.world, "receivables")+" WHERE merchant_id=$1 AND customer_id=$2 AND billing_mode IS NOT NULL",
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
			// No wallet holds dollars: what the customer may spend in USD is its
			// line, in the mode admission takes.
			admin, err := invoke[*billing.CreditBalance](t.Context(), a.alphaRemote, "GetCreditBalance", customer.id, billing.GetCreditBalanceParams{Currency: "USD"})
			require.NoError(t, err)
			require.Equal(t, customer.mode, admin.Receivable.BillingMode)
			require.Zero(t, parseUSD(t, admin.Balance))
			status, raw := a.request(t, http.MethodGet, "/v1/me", customer.token, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var me billing.CustomerAccount
			require.NoError(t, json.Unmarshal(raw, &me))
			require.Len(t, me.CreditBalances, 1)
			require.Equal(t, catalog.Currency(walletUnit), me.CreditBalances[0].Currency, "the wallet the grant opened")
			require.Nil(t, me.CreditBalances[0].Receivable, "nothing is owed in a unit")
			if customer.creditLine > 0 {
				require.True(t, admitOne(t, a.alpha, reservation(customer.id, "usd-line", customer.creditLine/2)).Allowed(), "the dollar line admits")
			}
		}
	})
}
