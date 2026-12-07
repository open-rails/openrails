//go:build integration

package critical_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"
)

// Usage arrives in usage syncs: a test is its own batch job, with its own
// stream and numbering.

func setMeterAndPrice(ctx context.Context, client *openrails.Client, key string, meter billing.SetMeterParams, req billing.CreatePriceParams) (*billing.Meter, error) {
	if _, err := invoke[*billing.Meter](ctx, client, "SetMeter", key, meter); err != nil {
		return nil, err
	}
	req.Key, req.Metered.Meter = key, key
	if _, err := invoke[*billing.Price](ctx, client, "CreatePrice", req); err != nil {
		return nil, err
	}
	return invoke[*billing.Meter](ctx, client, "GetMeter", key)
}

func usageMeter(t *testing.T, client *openrails.Client, amount int64) (*billing.Product, billing.CreatePriceParams) {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", billing.CreateProductParams{Key: "usage-compute", DisplayName: "Usage compute"})
	require.NoError(t, err)
	price := billing.CreatePriceParams{ProductID: product.ID, Key: "compute", Kind: catalog.PriceMetered, Currency: "USD",
		Metered: &catalog.MeteredPrice{Meter: "compute", MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(amount), DivideBy: 1}}}}}
	_, err = setMeterAndPrice(t.Context(), client, "compute", billing.SetMeterParams{EventType: "compute", ValueProperty: "units", Aggregation: catalog.AggregationSum}, price)
	require.NoError(t, err)
	return product, price
}

// usageInput is one compute event of units for a customer.
func usageInput(customer billing.CustomerID, id string, units int64) billing.UsageEvent {
	return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: "USD", EventType: "compute",
		Properties: billing.UsageProperties{"units": units, "source": "host work receipt"}, Source: "critical", ID: id}
}

// newStream is a fresh stream id, as a gate or a batch job picks one: a UUIDv7
// of the real clock, which the world's clock may run ahead of or behind.
func newStream() billing.GateSessionID { return billing.GateSessionID(uuid.Must(uuid.NewV7())) }

// streamMintedAt is a UUIDv7 stream id minted at an instant.
func streamMintedAt(at time.Time) billing.GateSessionID {
	id := uuid.Must(uuid.NewV7())
	ms := uint64(at.UnixMilli())
	for i := 0; i < 6; i++ {
		id[i] = byte(ms >> (40 - 8*i))
	}
	return billing.GateSessionID(id)
}

// syncUsage is one usage sync that must succeed as a call.
func syncUsage(t *testing.T, client *openrails.Client, params billing.SyncUsageParams) *billing.SyncUsageResult {
	t.Helper()
	out, err := invoke[*billing.SyncUsageResult](t.Context(), client, "SyncUsage", params)
	require.NoError(t, err)
	require.Len(t, out.AllowanceSets, len(params.Views))
	return out
}

// settleUsage sends events on a stream and requires that it stored every
// one.
func settleUsage(t *testing.T, client *openrails.Client, stream billing.GateSessionID, items ...billing.UsageEvent) *billing.SyncUsageResult {
	t.Helper()
	return settled(t, items, syncUsage(t, client, billing.SyncUsageParams{SessionID: stream, Events: items}))
}

// resendUsage is settleUsage of a batch an earlier attempt sent with no
// answer, marked a resend as a gate marks it.
func resendUsage(t *testing.T, client *openrails.Client, stream billing.GateSessionID, items ...billing.UsageEvent) *billing.SyncUsageResult {
	t.Helper()
	return settled(t, items, syncUsage(t, client, billing.SyncUsageParams{SessionID: stream, Events: items, Resend: true}))
}

// settled requires that out refused none of its events.
func settled(t *testing.T, _ []billing.UsageEvent, out *billing.SyncUsageResult) *billing.SyncUsageResult {
	t.Helper()
	for _, r := range out.Refused {
		require.Failf(t, "usage refused", "event %d (%s): %d %+v", r.Index, r.ID, r.Status, r.Error)
	}
	return out
}

// oneUsage settles one report on a stream of its own.
func oneUsage(t *testing.T, client *openrails.Client, input billing.UsageEvent) billing.GateSessionID {
	t.Helper()
	stream := newStream()
	settleUsage(t, client, stream, input)
	return stream
}

// refusedItem is the refusal of the event at index i.
func refusedItem(t *testing.T, out *billing.SyncUsageResult, i int) billing.UsageEventRefusal {
	t.Helper()
	return refusedAt(t, out.Refused, i)
}

// refusedAt is the refusal of the event at index i among refused.
func refusedAt(t *testing.T, refused []billing.UsageEventRefusal, i int) billing.UsageEventRefusal {
	t.Helper()
	for _, r := range refused {
		if r.Index == i {
			require.NotNil(t, r.Error)
			return r
		}
	}
	require.Failf(t, "event not refused", "event %d stored: %+v", i, refused)
	return billing.UsageEventRefusal{}
}

// calendarMonths prices alpha's usage by calendar month: nextMonth ends a
// period.
func calendarMonths(w *world) {
	m := cfgMerchant(w.cfg, "alpha")
	m.BillingPeriodBoundary = "calendar_month"
	setCfgMerchant(&w.cfg, "alpha", m)
}

// nextMonth moves the clock past the start of the next UTC month and the
// grace after it: under calendar months the month's usage is due to post.
func nextMonth(w *world) {
	now := w.clock.Now().UTC()
	w.clock.Advance(time.Date(now.Year(), now.Month()+1, 1, 1, 1, 0, 0, time.UTC).Sub(now))
}

// earlyInMonth moves the clock to the second day of the next UTC month: a
// scenario's usage stays in one month.
func earlyInMonth(w *world) {
	now := w.clock.Now().UTC()
	w.clock.Advance(time.Date(now.Year(), now.Month()+1, 2, 12, 0, 0, 0, time.UTC).Sub(now))
}

// nextDay moves the clock past the start of the next UTC day and the grace
// after it: a period that ends at that midnight is due to post.
func nextDay(w *world) {
	now := w.clock.Now().UTC()
	w.clock.Advance(time.Date(now.Year(), now.Month(), now.Day()+1, 1, 1, 0, 0, time.UTC).Sub(now))
}

// postDays runs a billing pass: every usage period that ended posts and its
// invoice is issued.
func postDays(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	runRegistered(t, fleet, "openrails.billing_pass", 1)
}

// periodless are a usage invoice's metered lines without their price version
// and pricing period, once each line's period is checked to hold at, when
// its usage occurred.
func periodless(t *testing.T, at time.Time, invoice *billing.Invoice) []meteredLine {
	t.Helper()
	var out []meteredLine
	for i, l := range invoice.Lines {
		if l.Usage == nil || l.Usage.MeterKey == nil {
			continue
		}
		require.True(t, !at.Before(l.Usage.PeriodStartsAt) && at.Before(l.Usage.PeriodEndsAt), "line %d's period %s to %s holds %s", i, l.Usage.PeriodStartsAt, l.Usage.PeriodEndsAt, at)
		require.NotNil(t, l.Usage.Quantity)
		out = append(out, meteredLine{
			meter:    *l.Usage.MeterKey,
			quantity: parseQty(t, *l.Usage.Quantity),
			amount:   parseDec(t, l.Amount, knownScale(string(invoice.Currency))),
		})
	}
	return out
}

// usageDeductions are the customer's wallet movements that posted usage,
// newest first: each names the usage invoice it billed.
func usageDeductions(t *testing.T, client *openrails.Client, customer billing.CustomerID) []billing.CreditTransaction {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.CreditTransaction]](t.Context(), client, "ListCreditTransactions", customer, billing.CreditTransactionListParams{Currency: walletUnit})
	require.NoError(t, err)
	var out []billing.CreditTransaction
	for _, tx := range page.Items {
		if strings.HasPrefix(tx.Source, "usage_invoice:") {
			require.NotNil(t, tx.InvoiceID, "a posting's movement names its invoice")
			require.Equal(t, "usage_invoice:"+tx.InvoiceID.UUID().String(), tx.Source)
			out = append(out, tx)
		}
	}
	return out
}

// postedOn is the usage invoice a posting's movement names.
func postedOn(t *testing.T, client *openrails.Client, tx billing.CreditTransaction) *billing.Invoice {
	t.Helper()
	require.NotNil(t, tx.InvoiceID)
	invoice, err := client.Invoices().Get(t.Context(), *tx.InvoiceID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoiceOriginUsage, invoice.Origin)
	return invoice
}

// walletMeter is usageMeter priced in walletUnit: usage a wallet pays.
func walletMeter(t *testing.T, client *openrails.Client, amount int64) (*billing.Product, billing.CreatePriceParams) {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", billing.CreateProductParams{Key: "usage-compute", DisplayName: "Usage compute"})
	require.NoError(t, err)
	price := billing.CreatePriceParams{ProductID: product.ID, Key: "compute", Kind: catalog.PriceMetered, Currency: walletUnit,
		Metered: &catalog.MeteredPrice{Meter: "compute", MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decCredits(amount), DivideBy: 1}}}}}
	_, err = setMeterAndPrice(t.Context(), client, "compute", billing.SetMeterParams{EventType: "compute", ValueProperty: "units", Aggregation: catalog.AggregationSum}, price)
	require.NoError(t, err)
	return product, price
}

// walletInput is usageInput in walletUnit.
func walletInput(customer billing.CustomerID, id string, units int64) billing.UsageEvent {
	in := usageInput(customer, id, units)
	in.Currency = walletUnit
	return in
}

// walletItems is unitItems in walletUnit.
func walletItems(customer billing.CustomerID, first int64, count int) []billing.UsageEvent {
	items := unitItems(customer, first, count)
	for i := range items {
		items[i].Currency = walletUnit
	}
	return items
}
