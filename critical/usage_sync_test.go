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
		Metered: &catalog.MeteredPrice{Meter: "compute", MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: amount, DivideBy: 1}}}}}
	_, err = setMeterAndPrice(t.Context(), client, "compute", billing.SetMeterParams{EventType: "compute", ValueProperty: "units", Aggregation: catalog.AggregationSum}, price)
	require.NoError(t, err)
	return product, price
}

// usageInput is one compute report of units for a customer; its number is
// given when it is sent.
func usageInput(customer billing.CustomerID, id string, units int64) billing.UsageItem {
	return billing.UsageItem{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD", EventType: "compute",
		Dimensions: map[string]int64{"units": units}, Source: "critical", SourceID: id, Metadata: map[string]any{"source": "host work receipt"}}
}

// newStream is a fresh stream id, as a gate or a batch job picks one: a UUIDv7
// of the real clock, which the world's clock may run ahead of or behind.
func newStream() billing.UsageStreamID { return billing.UsageStreamID(uuid.Must(uuid.NewV7())) }

// streamMintedAt is a UUIDv7 stream id minted at an instant.
func streamMintedAt(at time.Time) billing.UsageStreamID {
	id := uuid.Must(uuid.NewV7())
	ms := uint64(at.UnixMilli())
	for i := 0; i < 6; i++ {
		id[i] = byte(ms >> (40 - 8*i))
	}
	return billing.UsageStreamID(id)
}

// numbered numbers items from first on, in order. An item that names no
// time occurred when it settles.
func numbered(first int64, items ...billing.UsageItem) []billing.UsageItem {
	out := make([]billing.UsageItem, len(items))
	for i, item := range items {
		item.N = first + int64(i)
		out[i] = item
	}
	return out
}

// syncUsage is one usage sync that must succeed as a call.
func syncUsage(t *testing.T, client *openrails.Client, params billing.SyncUsageParams) *billing.SyncUsageResult {
	t.Helper()
	out, err := invoke[*billing.SyncUsageResult](t.Context(), client, "SyncUsage", params)
	require.NoError(t, err)
	require.Len(t, out.AllowanceSets, len(params.Views))
	return out
}

// settleUsage sends numbered items on a stream and requires that it settled every
// one.
func settleUsage(t *testing.T, client *openrails.Client, stream billing.UsageStreamID, items ...billing.UsageItem) *billing.SyncUsageResult {
	t.Helper()
	return settled(t, items, syncUsage(t, client, billing.SyncUsageParams{StreamID: stream, Usage: items}))
}

// resendUsage is settleUsage of a batch an earlier attempt sent with no
// answer, marked a resend as a gate marks it.
func resendUsage(t *testing.T, client *openrails.Client, stream billing.UsageStreamID, items ...billing.UsageItem) *billing.SyncUsageResult {
	t.Helper()
	return settled(t, items, syncUsage(t, client, billing.SyncUsageParams{StreamID: stream, Usage: items, Resend: true}))
}

// settled requires that out settled every item, none refused.
func settled(t *testing.T, items []billing.UsageItem, out *billing.SyncUsageResult) *billing.SyncUsageResult {
	t.Helper()
	for _, r := range out.Usage.Refused {
		require.Failf(t, "usage refused", "item %d: %d %+v", r.N, r.Status, r.Error)
	}
	require.Equal(t, items[len(items)-1].N, out.Usage.ThroughN)
	return out
}

// oneUsage settles one report on a stream of its own.
func oneUsage(t *testing.T, client *openrails.Client, input billing.UsageItem) billing.UsageStreamID {
	t.Helper()
	stream := newStream()
	settleUsage(t, client, stream, numbered(1, input)...)
	return stream
}

// refusedItem is the refusal of item n.
func refusedItem(t *testing.T, out *billing.SyncUsageResult, n int64) billing.UsageItemRefusal {
	t.Helper()
	for _, r := range out.Usage.Refused {
		if r.N == n {
			require.NotNil(t, r.Error)
			return r
		}
	}
	require.Failf(t, "item not refused", "item %d settled: %+v", n, out.Usage.Refused)
	return billing.UsageItemRefusal{}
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
		out = append(out, meteredLine{meter: *l.Usage.MeterKey, quantity: *l.Usage.Quantity, amount: l.Amount, forgiven: l.Usage.Forgiven})
	}
	return out
}

// usageDeductions are the customer's USD balance movements that posted usage,
// newest first: each names the usage invoice it billed.
func usageDeductions(t *testing.T, client *openrails.Client, customer billing.CustomerID) []billing.BalanceTransaction {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.BalanceTransaction]](t.Context(), client, "ListBalanceTransactions", customer, billing.BalanceTransactionListParams{Currency: "USD"})
	require.NoError(t, err)
	var out []billing.BalanceTransaction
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
func postedOn(t *testing.T, client *openrails.Client, tx billing.BalanceTransaction) *billing.Invoice {
	t.Helper()
	require.NotNil(t, tx.InvoiceID)
	invoice, err := client.Invoices().Get(t.Context(), *tx.InvoiceID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoiceOriginUsage, invoice.Origin)
	return invoice
}
