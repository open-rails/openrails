package usagestreams

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/retention"
)

func TestValidateRawUsageEvent(t *testing.T) {
	mid := billing.MerchantID(uuid.MustParse("11111111-1111-7111-8111-111111111111"))
	cust := billing.CustomerID(uuid.MustParse("22222222-2222-7222-8222-222222222222"))
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("accepts minimal event with no currency and no price", func(t *testing.T) {
		ev := billing.RawUsageEvent{
			ID:          "raw-1",
			Source:      "gateway",
			CustomerKey: "acct-42",
			EventType:   "tokens",
			Properties:  billing.UsageProperties{"tokens": json.Number("1500"), "model": "gpt-4o"},
		}
		eid := eventstore.EventID(mid, ev.Source, ev.ID)
		row, err := validateRawUsageEvent(mid, eid, ev, now, nil)
		require.NoError(t, err)
		require.Equal(t, eid, row.EventID)
		require.Nil(t, row.CustomerID)
		require.Equal(t, "acct-42", row.CustomerKey)
		require.Equal(t, "tokens", row.EventType)
		require.Equal(t, "", row.Currency)
		require.Nil(t, row.Stated)
		require.True(t, now.Equal(row.OccurredAt))
		require.JSONEq(t, `{"model":"gpt-4o","tokens":1500}`, row.Properties)
	})

	t.Run("accepts optional currency and amount", func(t *testing.T) {
		amt := catalog.Decimal("1.25")
		ev := billing.RawUsageEvent{
			ID:         "raw-2",
			CustomerID: cust,
			EventType:  "dynamic_call",
			Currency:   "usd",
			Amount:     &amt,
		}
		eid := eventstore.EventID(mid, "", ev.ID)
		row, err := validateRawUsageEvent(mid, eid, ev, now, nil)
		require.NoError(t, err)
		require.NotNil(t, row.CustomerID)
		require.Equal(t, cust, *row.CustomerID)
		require.Equal(t, "USD", row.Currency)
		require.NotNil(t, row.Stated)
		require.Equal(t, int64(1_250_000), *row.Stated)
		require.Equal(t, "{}", row.Properties)
	})

	t.Run("enforces customer_id XOR customer_key", func(t *testing.T) {
		_, err := validateRawUsageEvent(mid, uuid.New(), billing.RawUsageEvent{
			ID:        "no-cust",
			EventType: "tokens",
		}, now, nil)
		require.Error(t, err)
		status, details := Details(err)
		require.Equal(t, http.StatusBadRequest, status)
		require.Equal(t, billing.CodeInvalidParam, details.Code)

		_, err = validateRawUsageEvent(mid, uuid.New(), billing.RawUsageEvent{
			ID:          "both-cust",
			CustomerID:  cust,
			CustomerKey: "acct-42",
			EventType:   "tokens",
		}, now, nil)
		require.Error(t, err)
		status, details = Details(err)
		require.Equal(t, http.StatusBadRequest, status)
		require.Equal(t, billing.CodeInvalidParam, details.Code)
	})

	t.Run("rejects PAN in properties, invoker, or id", func(t *testing.T) {
		for name, ev := range map[string]billing.RawUsageEvent{
			"properties": {
				ID:         "pan-1",
				CustomerID: cust,
				EventType:  "tokens",
				Properties: billing.UsageProperties{"note": "4242424242424242"},
			},
			"invoker": {
				ID:         "pan-2",
				CustomerID: cust,
				EventType:  "tokens",
				Invoker:    "card-4242424242424242",
			},
			"id": {
				ID:         "4242424242424242",
				CustomerID: cust,
				EventType:  "tokens",
			},
		} {
			t.Run(name, func(t *testing.T) {
				_, err := validateRawUsageEvent(mid, uuid.New(), ev, now, nil)
				require.Error(t, err)
				status, details := Details(err)
				require.Equal(t, http.StatusBadRequest, status)
				require.Equal(t, billing.CodeInvalidParam, details.Code)
			})
		}
	})

	t.Run("rejects NUL bytes, invalid UTF-8, oversized properties, and out-of-window timestamps", func(t *testing.T) {
		_, err := validateRawUsageEvent(mid, uuid.New(), billing.RawUsageEvent{
			ID:         "nul\x00id",
			CustomerID: cust,
			EventType:  "tokens",
		}, now, nil)
		require.Error(t, err)

		_, err = validateRawUsageEvent(mid, uuid.New(), billing.RawUsageEvent{
			ID:         "bad-utf8",
			CustomerID: cust,
			EventType:  string([]byte{0xff, 0xfe}),
		}, now, nil)
		require.Error(t, err)

		_, err = validateRawUsageEvent(mid, uuid.New(), billing.RawUsageEvent{
			ID:         "too-big",
			CustomerID: cust,
			EventType:  "tokens",
			Properties: billing.UsageProperties{"blob": strings.Repeat("a", billing.MaxUsagePropertiesBytes+10)},
		}, now, nil)
		require.Error(t, err)

		_, err = validateRawUsageEvent(mid, uuid.New(), billing.RawUsageEvent{
			ID:         "too-old",
			CustomerID: cust,
			EventType:  "tokens",
			Timestamp:  now.Add(-retention.UsageIngestWindow - time.Second),
		}, now, nil)
		require.Error(t, err)

		_, err = validateRawUsageEvent(mid, uuid.New(), billing.RawUsageEvent{
			ID:         "too-future",
			CustomerID: cust,
			EventType:  "tokens",
			Timestamp:  now.Add(retention.UsageClockSkew + time.Second),
		}, now, nil)
		require.Error(t, err)
	})

	t.Run("rejects unknown JSON field strictly on RawUsageEvent", func(t *testing.T) {
		var ev billing.RawUsageEvent
		require.NoError(t, json.Unmarshal([]byte(`{"id":"raw-bad","source":"gw","event_type":"chat","bogus":1}`), &ev))
		require.Equal(t, "raw-bad", ev.ID)
		require.Equal(t, "gw", ev.Source)
		require.Error(t, ev.DecodeError())
	})
}

func TestResolveRawEventCurrency(t *testing.T) {
	usd := "USD"
	eur := "EUR"

	t.Run("infers single metered price currency", func(t *testing.T) {
		cur, err := resolveRawEventCurrency("tokens", []*string{&usd}, false, nil, "USD")
		require.NoError(t, err)
		require.Equal(t, "USD", cur)
	})

	t.Run("infers allowance-only unit meter fallback currency", func(t *testing.T) {
		cur, err := resolveRawEventCurrency("quota_calls", nil, true, []*string{nil}, "EUR")
		require.NoError(t, err)
		require.Equal(t, "EUR", cur)
	})

	t.Run("infers allowance-only single explicit currency", func(t *testing.T) {
		cur, err := resolveRawEventCurrency("spend_calls", nil, true, []*string{&eur}, "USD")
		require.NoError(t, err)
		require.Equal(t, "EUR", cur)
	})

	t.Run("refuses allowance-only event spanning multiple currencies", func(t *testing.T) {
		_, err := resolveRawEventCurrency("multi_calls", nil, true, []*string{&usd, &eur}, "USD")
		require.Error(t, err)
	})

	t.Run("refuses unpriced non-allowance event without currency", func(t *testing.T) {
		_, err := resolveRawEventCurrency("unpriced", nil, false, nil, "USD")
		require.Error(t, err)
	})
}

func TestClearResolvedIncidentsPropagatesError(t *testing.T) {
	// Missing merchant scope in context forces incidents.ClearOn to fail;
	// clearResolvedIncidents must propagate the error instead of swallowing it.
	err := (Syncer{}).clearResolvedIncidents(context.Background(), []gen.ResolveUsageRatingFailuresRow{
		{EventID: uuid.New(), EventType: "tokens"},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "clear usage.rating_failed incident")
}

func TestEventCurrencyWindows(t *testing.T) {
	cut := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	old, next, override := "USD", "EUR", "GBP"
	customer := uuid.New()
	rows := []gen.ListEventTypeCurrenciesRow{
		{Currency: &old, EffectiveUntil: &cut},
		{Currency: &next, EffectiveFrom: &cut},
		{Currency: &override, CustomerID: &customer, EffectiveFrom: &cut, RecordedAt: &cut},
	}
	require.Equal(t, []*string{&old}, eventCurrencies(rows, customer, cut.Add(-time.Microsecond), cut))
	require.Equal(t, []*string{&next}, eventCurrencies(rows, uuid.New(), cut, cut))
	require.Equal(t, []*string{&next}, eventCurrencies(rows, customer, cut, cut.Add(-time.Microsecond)))
	require.Equal(t, []*string{&next, &override}, eventCurrencies(rows, customer, cut, cut))
}
