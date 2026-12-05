//go:build integration

package critical_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// An event's value may be a decimal, as the sender writes it: a JSON number
// or a numeric string in its meter's unit, read exactly into micro-units
// (millionths of the unit) and refused with more than six decimal places.
// Every quantity OpenRails reports is micro-units.

// storageDocument is a GB-hours meter priced by pricing.
func storageDocument(pricing string) string {
	return fmt.Sprintf(`schema_version: 1
meters:
  storage: {event_type: storage, value_property: gb_hours, aggregation: sum}
products:
  metered:
    display_name: Metered
    prices:
      storage: {kind: metered, currency: USD, metered: %s}
`, pricing)
}

// storageEvent is one storage event of the customer's, its value as the
// sender wrote it.
func storageEvent(customer billing.CustomerID, id string, gbHours any) billing.UsageEvent {
	return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: "USD", EventType: "storage",
		Properties: billing.UsageProperties{"gb_hours": gbHours}, Source: "critical", ID: id}
}

// meterQuantities are the customer's USD usage this hour by meter, in
// micro-units.
func meterQuantities(t *testing.T, w *world, client *openrails.Client, customer billing.CustomerID) map[string]int64 {
	t.Helper()
	now := w.clock.Now()
	report, err := invoke[*billing.Usage](t.Context(), client, "GetUsage", customer, billing.GetUsageParams{Currency: "USD", GroupBy: billing.UsageByMeter,
		From: now.Add(-time.Hour), To: now.Add(time.Hour)})
	require.NoError(t, err)
	out := map[string]int64{}
	for _, r := range report.Data {
		require.NotNil(t, r.Quantity)
		out[r.Key] = parseQty(t, *r.Quantity)
	}
	return out
}

// decimalCustomer is a customer who uses dollars with no dollar credit: what
// it uses is owed.
func decimalCustomer() billing.CustomerID { return billing.CustomerID(uuid.New()) }

// inWallet are events in walletUnit: usage a wallet pays.
func inWallet(events ...billing.UsageEvent) []billing.UsageEvent {
	for i := range events {
		events[i].Currency = walletUnit
	}
	return events
}

func TestUsageDecimals(t *testing.T) {
	t.Run("OR-J24-S172/a-quarter-gb-hour-bills-exactly-a-quarter-of-the-unit-price", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		applyAllowances(t, w.alpha, storageDocument(`{meter: storage, pricing: {model: per_unit, per_unit: {unit_amount: 0.10 USD}}}`))
		customer := decimalCustomer()
		at := w.clock.Now()
		// A numeric string, a JSON number and a quarter: 0.1 + 0.2 + 0.25 is
		// 0.55 GB-hours exactly, never 0.5500000000000000444 as floating
		// point adds it.
		body := fmt.Sprintf(`{"events":[
{"id":"a","event_type":"storage","customer_id":%[1]q,"currency":"USD","properties":{"gb_hours":"0.1"}},
{"id":"b","event_type":"storage","customer_id":%[1]q,"currency":"USD","properties":{"gb_hours":0.2}},
{"id":"c","event_type":"storage","customer_id":%[1]q,"currency":"USD","properties":{"gb_hours":"0.25"}}]}`, customer)
		require.Empty(t, postEvents(t, w.alpha, body).Refused)
		// 0.55 GB-hours at $0.10 is $0.055: 55,000 micros, owed.
		balance(t, w.alpha, customer, -55_000, 55_000, 0)
		same(t, map[string]int64{"storage": 550_000}, meterQuantities(t, w, w.alpha, customer), "reported in micro-units")
		// A lone quarter GB-hour is a quarter of the price: $0.025.
		quarter := decimalCustomer()
		require.Empty(t, createEvents(t, w.alpha, storageEvent(quarter, "quarter", "0.25")).Refused)
		balance(t, w.alpha, quarter, -25_000, 25_000, 0)

		fleet := quietFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 0, 55_000)
		invoices := periodUsageInvoices(t, w.alpha, customer)
		require.Len(t, invoices, 1)
		same(t, []meteredLine{{meter: "storage", quantity: 550_000, amount: 55_000}}, periodless(t, at, &invoices[0]))
	})

	t.Run("OR-J24-S173/a-value-with-seven-decimal-places-is-refused-and-one-with-six-is-accepted", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, storageDocument(`{meter: storage, pricing: {model: per_unit, per_unit: {unit_amount: 1 USD}}}`))
		customer := decimalCustomer()
		body := fmt.Sprintf(`{"events":[
{"id":"seven","event_type":"storage","customer_id":%[1]q,"currency":"USD","properties":{"gb_hours":"0.0000001"}},
{"id":"six","event_type":"storage","customer_id":%[1]q,"currency":"USD","properties":{"gb_hours":0.000001}},
{"id":"seven-number","event_type":"storage","customer_id":%[1]q,"currency":"USD","properties":{"gb_hours":1.0000005}},
{"id":"six-string","event_type":"storage","customer_id":%[1]q,"currency":"USD","properties":{"gb_hours":"2.123456"}},
{"id":"zeros","event_type":"storage","customer_id":%[1]q,"currency":"USD","properties":{"gb_hours":3.5000000}}]}`, customer)
		out := postEvents(t, w.alpha, body)
		require.Len(t, out.Refused, 2)
		for _, i := range []int{0, 2} {
			refused := refusedAt(t, out.Refused, i)
			require.Equal(t, http.StatusBadRequest, refused.Status)
			require.Equal(t, billing.CodeInvalidParam, refused.Error.Code)
			require.Equal(t, fmt.Sprintf("events[%d].properties.gb_hours", i), *refused.Error.Param)
		}
		// 0.000001 + 2.123456 + 3.5 (its trailing zeros are no places) at $1.
		balance(t, w.alpha, customer, -5_623_457, 5_623_457, 0)
		same(t, map[string]int64{"storage": 5_623_457}, meterQuantities(t, w, w.alpha, customer))
	})

	t.Run("OR-J24-S174/a-pre-aggregated-decimal-total-bills-the-same-as-its-decimal-events-on-a-sum-meter", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		// 1.5 GB-hours at 7 micros is 10.5, rounded once on the period's
		// total: each event's share telescopes to it.
		applyAllowances(t, w.alpha, storageDocument(`{meter: storage, pricing: {model: per_unit, per_unit: {unit_amount: 0.000007 USD}}}`))
		aggregated, individual := decimalCustomer(), decimalCustomer()
		at := w.clock.Now()
		require.Empty(t, createEvents(t, w.alpha, storageEvent(aggregated, "storage:2026-12-04T10", "1.5")).Refused)
		each := make([]billing.UsageEvent, 10)
		for i := range each {
			each[i] = storageEvent(individual, fmt.Sprintf("storage-%d", i), "0.15")
		}
		require.Empty(t, createEvents(t, w.alpha, each...).Refused)
		for _, customer := range []billing.CustomerID{aggregated, individual} {
			balance(t, w.alpha, customer, -11, 11, 0)
			same(t, map[string]int64{"storage": 1_500_000}, meterQuantities(t, w, w.alpha, customer))
		}

		fleet := quietFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		for _, customer := range []billing.CustomerID{aggregated, individual} {
			dollars(t, w.alpha, customer, 0, 11)
			invoices := periodUsageInvoices(t, w.alpha, customer)
			require.Len(t, invoices, 1)
			same(t, []meteredLine{{meter: "storage", quantity: 1_500_000, amount: 11}}, periodless(t, at, &invoices[0]))
		}
	})

	t.Run("OR-J24-S175/a-tier-boundary-and-included-units-on-a-decimal-quantity-bill-as-declared", func(t *testing.T) {
		w := newWorld(t)
		// Half a GB-hour a billing period free (an allowance with overage
		// charge), then $1 up to 1.5 billable GB-hours and $0.50 past them.
		applyAllowances(t, w.alpha, storageDocument(`{meter: storage, pricing: {model: tiered, tiered: {mode: graduated, tiers: [{up_to: '1.5', unit_amount: 1 USD}, {unit_amount: 0.50 USD}]}}}`))
		_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "storage-included", billing.SetAllowanceParams{Meter: "storage", Amount: "0.5",
			Overage: catalog.OverageCharge, UsagePeriod: &catalog.UsagePeriod{Interval: catalog.BillingPeriodInterval}})
		require.NoError(t, err)
		customer := decimalCustomer()
		for i, step := range []struct {
			gbHours string
			pending int64
		}{
			{"1.0", 500_000},   // 0.5 billable
			{"1.0", 1_500_000}, // 1.5 billable: at the boundary, all in the first band
			{"0.5", 1_750_000}, // 2.0 billable: 0.5 of it in the second band
		} {
			require.Empty(t, createEvents(t, w.alpha, storageEvent(customer, fmt.Sprintf("step-%d", i), step.gbHours)).Refused)
			balance(t, w.alpha, customer, -step.pending, step.pending, 0)
		}
		same(t, map[string]int64{"storage": 2_500_000}, meterQuantities(t, w, w.alpha, customer))
	})

	t.Run("OR-J24-S176/a-fractional-capacity-and-the-gates-cost-of-a-decimal-estimate-decide-as-declared", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, `schema_version: 1
meters:
  gpu: {event_type: render, value_property: hours, aggregation: sum}
allowances:
  gpu-day:
    meter: gpu
    amount: "0"
    levels: [{entitlement: plan, amount: "2.5"}]
    usage_period: {interval: "1 day"}
products:
  plan: {display_name: Plan, entitlements: [plan]}
  metered:
    display_name: Metered
    prices:
      gpu: {kind: metered, currency: CREDITS, metered: {meter: gpu, pricing: {model: per_unit, per_unit: {unit_amount: 0.40 CREDITS}}}}
`)
		// A cost or a count refuses on its own customer: a request past both
		// would name either. Each customer's day runs on an hour or more past
		// the clock, so a gate deciding on the wall clock stays in it.
		customer := func(funds int64) billing.CustomerID {
			c := billing.CustomerID(uuid.New())
			for nextReset(t, a.world, c, "1 day").Sub(a.clock.Now()) < time.Hour {
				c = billing.CustomerID(uuid.New())
			}
			grantAllowanceProduct(t, a.alpha, c, "plan", 48)
			fund(t, a.alpha, c, "funds", funds)
			return c
		}
		render := func(c billing.CustomerID, id, hours string) billing.AdmitParams {
			return billing.AdmitParams{RequestID: id, CustomerID: c, Invoker: c.String(), Currency: walletUnit,
				Usage: &billing.UsageEstimate{EventType: "render", Properties: billing.UsageProperties{"hours": hours}}}
		}
		g := newGate(t, a.alpha, openrails.GateDeps{})
		refuse := func(p billing.AdmitParams, code billing.DenyCode) {
			t.Helper()
			ticket, err := g.Admit(t.Context(), p)
			require.NoError(t, err)
			require.False(t, ticket.Allowed(), "%s admitted", p.RequestID)
			require.Equal(t, code, ticket.Refusal().DenyCode)
		}

		// 1.5 of 2.5 hours used: 1.25 more does not fit the day, 1.0 does.
		counted := customer(1000)
		require.NoError(t, gateAdmit(t, g, render(counted, "first", "1.5")).Capture(t.Context(), nil))
		refuse(render(counted, "too-long", "1.25"), billing.DenyAllowanceExhausted)
		require.NoError(t, gateAdmit(t, g, render(counted, "to-the-hour", "1.0")).Capture(t.Context(), nil))

		// 0.30 CREDITS buys 0.75 hours at 0.40: 0.8 costs 0.32.
		priced := customer(30)
		refuse(render(priced, "too-dear", "0.8"), billing.DenyInsufficientBalance)
		require.NoError(t, gateAdmit(t, g, render(priced, "exactly", "0.75")).Capture(t.Context(), nil))
		gateFlush(t, g)

		day := customerAllowance(t, a.alpha, counted, "gpu-day")
		require.EqualValues(t, 2_500_000, parseQty(t, day.Capacity))
		require.EqualValues(t, 2_500_000, parseQty(t, day.Used))
		require.EqualValues(t, 750_000, parseQty(t, customerAllowance(t, a.alpha, priced, "gpu-day").Used))
		walletBalance(t, a.alpha, counted, 900, 100, 1000)
		walletBalance(t, a.alpha, priced, 0, 30, 30)
	})

	t.Run("OR-J24-S177/one-value-bound-refuses-above-it-and-accepts-it-on-every-path", func(t *testing.T) {
		a := newAuthorityWorld(t)
		const bound = "9007199254.740992" // 2^53 micro-units
		applyAllowances(t, a.alpha, `schema_version: 1
meters:
  upload: {event_type: upload, value_property: mb, aggregation: sum}
  exact-upload: {event_type: exact-upload, value_property: mb, aggregation: sum}
allowances:
  uploads:
    meter: upload
    amount: "0"
    levels: [{entitlement: plan, amount: "9007199254.740992"}]
  exact-uploads:
    meter: exact-upload
    amount: "0"
    levels: [{entitlement: plan, amount: "9007199254.740992"}]
products:
  plan: {display_name: Plan, entitlements: [plan]}
  metered:
    display_name: Metered
    prices:
      upload: {kind: metered, currency: CREDITS, metered: {meter: upload, pricing: {model: per_unit, per_unit: {unit_amount: 0.01 CREDITS}}}}
`)
		// Each path on a customer of its own, the lifetime allowance whole.
		customer := func() billing.CustomerID {
			c := billing.CustomerID(uuid.New())
			grantAllowanceProduct(t, a.alpha, c, "plan", 48)
			fund(t, a.alpha, c, "funds", 10_000_000_000)
			return c
		}
		upload := func(c billing.CustomerID, id string, mb any) billing.UsageEvent {
			return billing.UsageEvent{CustomerID: c, Invoker: c.String(), Currency: walletUnit, EventType: "upload",
				Properties: billing.UsageProperties{"mb": mb}, Source: "critical", ID: id}
		}
		estimate := func(c billing.CustomerID, id string, mb any, strict bool) billing.AdmitParams {
			return billing.AdmitParams{RequestID: id, CustomerID: c, Invoker: c.String(), Currency: walletUnit, Strict: strict,
				Usage: &billing.UsageEstimate{EventType: "upload", Properties: billing.UsageProperties{"mb": mb}}}
		}
		used := func(c billing.CustomerID, key string) int64 {
			return parseQty(t, customerAllowance(t, a.alpha, c, key).Used)
		}
		g := newGate(t, a.alpha, openrails.GateDeps{})

		// A gate's estimate.
		estimated := customer()
		_, err := g.Admit(t.Context(), estimate(estimated, "above", "9007199254.740993", false))
		require.Equal(t, "usage.properties.mb", *requireCode(t, err, billing.CodeInvalidParam).Param)
		require.NoError(t, gateAdmit(t, g, estimate(estimated, "at", bound, false)).Release(t.Context()))

		// An exact consumption, decided on OpenRails, of a meter no price
		// prices: a priced meter's usage is the gate's (meter_priced).
		consumed := customer()
		consume := func(id string, mb any) billing.AdmitParams {
			p := estimate(consumed, id, mb, true)
			p.Usage.EventType = "exact-upload"
			return p
		}
		_, err = g.Admit(t.Context(), consume("consume-above", "9007199254.740993"))
		requireCode(t, err, billing.CodeInvalidParam)
		require.Zero(t, used(consumed, "exact-uploads"), "the refused consumption takes nothing")
		require.NoError(t, gateAdmit(t, g, consume("consume-at", bound)).Capture(t.Context(), nil))
		require.EqualValues(t, int64(1)<<53, used(consumed, "exact-uploads"))

		// A gate's capture: the store refuses the one above, as the events
		// route would, and counts the one at the bound. Flush returns the
		// refusal, and only it.
		captured := customer()
		above := gateAdmit(t, g, estimate(captured, "capture-above", "1", false))
		require.NoError(t, above.Capture(t.Context(), &billing.CaptureUsage{Properties: billing.UsageProperties{"mb": "9007199254.740993"}}))
		at := gateAdmit(t, g, estimate(captured, "capture-at", "1", false))
		require.NoError(t, at.Capture(t.Context(), &billing.CaptureUsage{Properties: billing.UsageProperties{"mb": bound}}))
		flush, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		err = g.Flush(flush)
		var joined interface{ Unwrap() []error }
		require.ErrorAs(t, err, &joined)
		require.Len(t, joined.Unwrap(), 1, "%v", err)
		require.ErrorContains(t, err, `usage event "capture-above"`)
		refusal := requireCode(t, err, billing.CodeInvalidParam)
		require.NotNil(t, refusal.Param, "%v", err)
		require.True(t, strings.HasSuffix(*refusal.Param, ".properties.mb"), *refusal.Param)
		require.EqualValues(t, 1, storeCount(t, a.world, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m} AND id = 'capture-above' AND outcome = 'refused'"))
		require.EqualValues(t, int64(1)<<53, used(captured, "uploads"))

		// The events route, rating and the allowance alike.
		sent := customer()
		out := createEvents(t, a.alpha, upload(sent, "above", "9007199254.740993"), upload(sent, "past-any-int64", "9223372036854775808"), upload(sent, "at", bound))
		require.Len(t, out.Refused, 2)
		for _, i := range []int{0, 1} {
			refused := refusedAt(t, out.Refused, i)
			require.Equal(t, billing.CodeInvalidParam, refused.Error.Code)
			require.Equal(t, fmt.Sprintf("events[%d].properties.mb", i), *refused.Error.Param)
		}
		uploads := customerAllowance(t, a.alpha, sent, "uploads")
		require.EqualValues(t, int64(1)<<53, parseQty(t, uploads.Used))
		require.EqualValues(t, 0, parseQty(t, uploads.Remaining))
		// 9,007,199,254.740992 MB at one native unit each rounds half up once.
		walletBalance(t, a.alpha, sent, 10_000_000_000-9_007_199_255, 9_007_199_255, 10_000_000_000)
	})

	t.Run("OR-J24-S199/a-period-total-past-int64-raises-its-incident-on-a-grants-lapse-and-other-customers-still-expire-and-post", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, walletUploadDocument)
		lapse := w.clock.Now().Add(time.Hour)
		grant := func(c billing.CustomerID) billing.WalletGrantID {
			grants, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: c, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "lapses", ExpiresAt: &lapse}})
			require.NoError(t, err)
			return grants[0].ID
		}
		overflowed, other := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		overflowedGrant, otherGrant := grant(overflowed), grant(other)
		require.Empty(t, createEvents(t, w.alpha, inWallet(overflowingUploads(overflowed)...)...).Refused)
		require.Empty(t, createEvents(t, w.alpha, inWallet(uploadEvent(other, "small", "2"))...).Refused)

		// The grants lapse: each posts its customer's usage before it first.
		w.clock.Advance(2 * time.Hour)
		fleet := startFleet(t, w)
		for range 2 {
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			overflowIncident(t, w.alpha, overflowed, walletUnit)
		}
		require.Zero(t, grantExpired(t, w.alpha, overflowedGrant), "its lapse waits on a usage nothing can price")
		require.Empty(t, usageDeductions(t, w.alpha, overflowed))
		require.EqualValues(t, 998, grantExpired(t, w.alpha, otherGrant), "the other lapse posted its 2 MB first")
		require.Len(t, usageDeductions(t, w.alpha, other), 1)
	})
	t.Run("OR-J24-S209/an-overflowed-account-due-for-usage-billing-raises-its-incident-and-the-pass-bills-the-others", func(t *testing.T) {
		a, _, alice := usageBillingAccount(t, false)
		applyAllowances(t, a.alpha, uploadDocument)
		overflowed := billing.CustomerID(uuid.New())
		require.Empty(t, createEvents(t, a.alpha, overflowingUploads(overflowed)...).Refused)
		// 5,000,000 MB at $0.000001 is $5, billed at the bill date.
		oneUsage(t, a.alpha, uploadEvent(alice, "alice", "5000000"))
		// The overflowed account is due first, as a crossing makes it.
		_, err := a.pool.Exec(t.Context(), `INSERT INTO `+pgx.Identifier{a.schema, "receivables"}.Sanitize()+` (merchant_id, customer_id, billing_mode, currency, usage_due_at)
			VALUES ($1, $2, 'arrears', 'USD', to_timestamp(0)) ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE SET usage_due_at = to_timestamp(0)`,
			a.alpha.MerchantID().UUID(), overflowed.UUID())
		require.NoError(t, err)

		fleet := startFleet(t, a.world)
		a.clock.Advance(12 * time.Hour)
		runUsageDue(t, fleet)
		overflowIncident(t, a.alpha, overflowed, "USD")
		eventually(t, func() bool {
			rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: alice})
			return err == nil && len(rows.Items) == 1 && rows.Items[0].Status == billing.InvoicePaid
		}, 15*time.Second, 20*time.Millisecond, "alice is billed past the overflowed account")
		require.Empty(t, usageInvoices(t, a.alpha, overflowed))
	})
}

// uploadDocument is an upload meter priced at $0.000001 a MB.
const uploadDocument = `schema_version: 1
meters:
  upload: {event_type: upload, value_property: mb, aggregation: sum}
products:
  metered:
    display_name: Metered
    prices:
      upload: {kind: metered, currency: USD, metered: {meter: upload, pricing: {model: per_unit, per_unit: {unit_amount: 0.000001 USD}}}}
`

// walletUploadDocument is uploadDocument in walletUnit, a native unit a MB.
const walletUploadDocument = `schema_version: 1
meters:
  upload: {event_type: upload, value_property: mb, aggregation: sum}
products:
  metered:
    display_name: Metered
    prices:
      upload: {kind: metered, currency: CREDITS, metered: {meter: upload, pricing: {model: per_unit, per_unit: {unit_amount: 0.01 CREDITS}}}}
`

// uploadEvent is one upload of the customer's, mb as the sender wrote it.
func uploadEvent(c billing.CustomerID, id, mb string) billing.UsageEvent {
	return billing.UsageEvent{CustomerID: c, Invoker: c.String(), Currency: "USD", EventType: "upload",
		Properties: billing.UsageProperties{"mb": mb}, Source: "critical", ID: id}
}

// overflowingUploads are 1,025 uploads at the bound: together past what an
// int64 counts, 2^63 micro-units and more.
func overflowingUploads(c billing.CustomerID) []billing.UsageEvent {
	events := make([]billing.UsageEvent, 1025)
	for i := range events {
		events[i] = uploadEvent(c, fmt.Sprintf("bulk-%d", i), "9007199254.740992")
	}
	return events
}

// overflowIncident requires the customer's one usage.total_overflow
// incident, for its period in currency.
func overflowIncident(t *testing.T, client *openrails.Client, c billing.CustomerID, currency string) {
	t.Helper()
	found := incidentsOf(t, client, "usage.total_overflow", c.String()+":"+currency+":", "")
	require.Len(t, found, 1, "one incident for the period, however many passes")
	require.Equal(t, "high", found[0].Severity)
}
