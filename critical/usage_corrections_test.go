//go:build integration

package critical_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

func requireStatusCode(t *testing.T, err error, status int, code billing.ErrorCode) {
	t.Helper()
	require.Error(t, err)
	var se *billing.StatusError
	require.True(t, errors.As(err, &se), "expected *billing.StatusError, got %T: %v", err, err)
	require.Equal(t, status, se.Status, "unexpected status for error: %v", err)
	require.Equal(t, code, se.Code, "unexpected error code for error: %v", err)
}

func TestUsageCorrections(t *testing.T) {
	t.Run("amend-open-period-updates-rollups-meter-queries-and-invoice", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		customer := billing.CustomerID(uuid.New())
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  tokens:
    event_type: chat
    aggregation: sum
    value_property: $.usage.tokens
    dimensions:
      model: model
  max_tokens:
    event_type: chat
    aggregation: max
    value_property: $.usage.tokens
  latest_tokens:
    event_type: chat
    aggregation: latest
    value_property: $.usage.tokens
  unique_actors:
    event_type: chat
    aggregation: unique_count
    value_property: $.actor
products:
  metered:
    display_name: Metered
    prices:
      usage:
        kind: metered
        currency: USD
        metered:
          meter: tokens
          pricing:
            model: per_unit
            per_unit:
              unit_amount: '0.01 USD'
`)

		t0 := w.clock.Now().UTC()
		e1 := billing.UsageEvent{
			ID:         "amend-e1",
			Source:     "api",
			CustomerID: customer,
			Currency:   "USD",
			EventType:  "chat",
			Timestamp:  t0,
			Properties: billing.UsageProperties{
				"usage": map[string]any{"tokens": 100},
				"model": "gpt-4",
				"actor": "alice",
			},
		}
		e2 := billing.UsageEvent{
			ID:         "amend-e2",
			Source:     "api",
			CustomerID: customer,
			Currency:   "USD",
			EventType:  "chat",
			Timestamp:  t0.Add(time.Minute),
			Properties: billing.UsageProperties{
				"usage": map[string]any{"tokens": 50},
				"model": "gpt-4",
				"actor": "bob",
			},
		}
		require.Empty(t, createEvents(t, w.alpha, e1, e2).Refused)

		// Reject immutable customer_id / currency change.
		_, err := w.alpha.Usage().AmendEvent(t.Context(), "amend-e1", billing.AmendUsageEventParams{
			Source:     "api",
			CustomerID: billing.CustomerID(uuid.New()),
			Reason:     "attempted customer swap",
		}, openrails.WithIdempotencyKey("bad-cust"))
		requireStatusCode(t, err, http.StatusBadRequest, billing.CodeInvalidParam)

		_, err = w.alpha.Usage().AmendEvent(t.Context(), "amend-e1", billing.AmendUsageEventParams{
			Source:   "api",
			Currency: "EUR",
			Reason:   "attempted currency swap",
		}, openrails.WithIdempotencyKey("bad-cur"))
		requireStatusCode(t, err, http.StatusBadRequest, billing.CodeInvalidParam)

		// Reject PAN in reason or properties.
		_, err = w.alpha.Usage().AmendEvent(t.Context(), "amend-e1", billing.AmendUsageEventParams{
			Source: "api",
			Reason: "card 4242424242424242 leaked",
		}, openrails.WithIdempotencyKey("bad-pan-reason"))
		requireStatusCode(t, err, http.StatusBadRequest, billing.CodeInvalidParam)

		_, err = w.alpha.Usage().AmendEvent(t.Context(), "amend-e1", billing.AmendUsageEventParams{
			Source:     "api",
			Properties: billing.UsageProperties{"note": "4242424242424242"},
			Reason:     "pan in props",
		}, openrails.WithIdempotencyKey("bad-pan-props"))
		requireStatusCode(t, err, http.StatusBadRequest, billing.CodeInvalidParam)

		// Amend e1: tokens 100 -> 20, model gpt-4 -> claude, actor alice -> carol,
		// and timestamp moved after e2 so e1 becomes the latest event.
		amendedTS := t0.Add(2 * time.Minute)
		amendParams := billing.AmendUsageEventParams{
			Source:    "api",
			Timestamp: &amendedTS,
			Properties: billing.UsageProperties{
				"usage": map[string]any{"tokens": 20},
				"model": "claude",
				"actor": "carol",
			},
			Reason: "correct overcounted tokens and model tag",
		}
		corr, err := w.alpha.Usage().AmendEvent(t.Context(), "amend-e1", amendParams, openrails.WithIdempotencyKey("amend-1"))
		require.NoError(t, err)
		require.Equal(t, 1, corr.Revision)
		require.Equal(t, billing.UsageCorrectionAmend, corr.Action)
		require.Equal(t, "amend-e1", corr.EventID)
		require.Equal(t, "api", corr.Source)
		require.Equal(t, customer, corr.CustomerID)
		require.NotNil(t, corr.After)
		require.Equal(t, "claude", corr.After.Properties["model"])

		// Idempotent replay returns the exact same receipt.
		replay, err := w.alpha.Usage().AmendEvent(t.Context(), "amend-e1", amendParams, openrails.WithIdempotencyKey("amend-1"))
		require.NoError(t, err)
		require.Equal(t, corr.ID, replay.ID)
		require.Equal(t, corr.Revision, replay.Revision)

		// Reusing Idempotency-Key with a different payload is refused 422 idempotency_key_reused.
		differentParams := amendParams
		differentParams.Reason = "different reason"
		_, err = w.alpha.Usage().AmendEvent(t.Context(), "amend-e1", differentParams, openrails.WithIdempotencyKey("amend-1"))
		requireStatusCode(t, err, http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused)

		// QueryMeter: sum grouped by model sees only 20 (claude) and 50 (gpt-4).
		from, to := t0.Add(-time.Hour), t0.Add(time.Hour)
		sumRes, err := w.alpha.Usage().QueryMeter(t.Context(), "tokens", billing.QueryMeterParams{
			CustomerID: &customer,
			From:       from,
			To:         to,
			GroupBy:    []string{"model"},
		})
		require.NoError(t, err)
		require.Len(t, sumRes.Data, 2)
		byModel := map[string]billing.MeterQueryRow{}
		for _, row := range sumRes.Data {
			byModel[row.Dimensions["model"]] = row
		}
		require.Equal(t, catalog.Decimal("20"), byModel["claude"].Value)
		require.Equal(t, int64(1), byModel["claude"].EventCount)
		require.Equal(t, catalog.Decimal("50"), byModel["gpt-4"].Value)
		require.Equal(t, int64(1), byModel["gpt-4"].EventCount)

		// Non-additive QueryMeter: max=50 (100 excluded!), latest=20, unique_count=2 (bob, carol; alice excluded!).
		maxRes, err := w.alpha.Usage().QueryMeter(t.Context(), "max_tokens", billing.QueryMeterParams{
			CustomerID: &customer,
			From:       from,
			To:         to,
		})
		require.NoError(t, err)
		require.Len(t, maxRes.Data, 1)
		require.Equal(t, catalog.Decimal("50"), maxRes.Data[0].Value)
		require.Equal(t, int64(2), maxRes.Data[0].EventCount)

		latestRes, err := w.alpha.Usage().QueryMeter(t.Context(), "latest_tokens", billing.QueryMeterParams{
			CustomerID: &customer,
			From:       from,
			To:         to,
		})
		require.NoError(t, err)
		require.Len(t, latestRes.Data, 1)
		require.Equal(t, catalog.Decimal("20"), latestRes.Data[0].Value)

		uniqRes, err := w.alpha.Usage().QueryMeter(t.Context(), "unique_actors", billing.QueryMeterParams{
			CustomerID: &customer,
			From:       from,
			To:         to,
		})
		require.NoError(t, err)
		require.Len(t, uniqRes.Data, 1)
		require.Equal(t, catalog.Decimal("2"), uniqRes.Data[0].Value)

		// Usage periods & history reflect exact amended total before and after rollup.
		wantUsage := billedUsage{Requests: 2, Quantity: qty("70"), PeriodQuantity: qty("70")}
		require.Equal(t, wantUsage, readUsage(t, w, w.alpha.MerchantID()))
		rollUp(t, w)
		require.Equal(t, wantUsage, readUsage(t, w, w.alpha.MerchantID()))

		// Period-end usage invoice bills the exact amended total (70 * $0.01 = $0.70 = 70 cents).
		fleet := quietFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		invoices := periodUsageInvoices(t, w.alpha, customer)
		require.Len(t, invoices, 1)
		require.Equal(t, billing.InvoiceOpen, invoices[0].Status)
		require.Equal(t, catalog.Decimal("0.7"), invoices[0].Total)
		lines := meteredLines(t, invoices[0])
		require.Len(t, lines, 1)
		require.Equal(t, qty("70"), lines[0].quantity)
		booksAudited(t, w)
	})

	t.Run("void-open-period-zeroes-totals-and-enforces-idempotency-and-double-void-guard", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		customer := billing.CustomerID(uuid.New())
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.01 USD'}}}`)

		t0 := w.clock.Now().UTC()
		ev := billing.UsageEvent{
			ID:         "void-e1",
			CustomerID: customer,
			Currency:   "USD",
			EventType:  "chat",
			Timestamp:  t0,
			Properties: billing.UsageProperties{"value": 40},
		}
		require.Empty(t, createEvents(t, w.alpha, ev).Refused)
		require.Equal(t, billedUsage{Requests: 1, Quantity: qty("40"), PeriodQuantity: qty("40")}, readUsage(t, w, w.alpha.MerchantID()))

		voidParams := billing.VoidUsageEventParams{Reason: "duplicate ingestion from upstream retry"}
		corr, err := w.alpha.Usage().VoidEvent(t.Context(), "void-e1", voidParams, openrails.WithIdempotencyKey("void-1"))
		require.NoError(t, err)
		require.Equal(t, 1, corr.Revision)
		require.Equal(t, billing.UsageCorrectionVoid, corr.Action)
		require.Nil(t, corr.After)

		// Totals drop to 0 in raw tail, rolled-up state, and after Rebuild.
		require.Equal(t, billedUsage{Requests: 0, Quantity: 0, PeriodQuantity: 0}, readUsage(t, w, w.alpha.MerchantID()))
		rollUp(t, w)
		require.Equal(t, billedUsage{Requests: 0, Quantity: 0, PeriodQuantity: 0}, readUsage(t, w, w.alpha.MerchantID()))

		// Rebuild over recent ingest window keeps totals exact 0.
		store, storeCtx := usageStore(t, w)
		now := storeNow(t, w)
		require.NoError(t, store.Rebuild(storeCtx, now.Add(-10*time.Minute), now.Add(time.Minute)))
		require.Equal(t, billedUsage{Requests: 0, Quantity: 0, PeriodQuantity: 0}, readUsage(t, w, w.alpha.MerchantID()))

		// QueryMeter returns no rows for the voided event.
		qm, err := w.alpha.Usage().QueryMeter(t.Context(), "tokens", billing.QueryMeterParams{
			CustomerID: &customer,
			From:       t0.Add(-time.Hour),
			To:         t0.Add(time.Hour),
		})
		require.NoError(t, err)
		require.Empty(t, qm.Data)

		// Second void with a new key returns 409 usage_event_voided.
		_, err = w.alpha.Usage().VoidEvent(t.Context(), "void-e1", voidParams, openrails.WithIdempotencyKey("void-2"))
		requireStatusCode(t, err, http.StatusConflict, billing.CodeUsageEventVoided)

		// Amend after void also returns 409 usage_event_voided.
		_, err = w.alpha.Usage().AmendEvent(t.Context(), "void-e1", billing.AmendUsageEventParams{
			Properties: billing.UsageProperties{"value": 10},
			Reason:     "cannot resurrect voided event",
		}, openrails.WithIdempotencyKey("amend-after-void"))
		requireStatusCode(t, err, http.StatusConflict, billing.CodeUsageEventVoided)

		// Idempotent replay with original key returns original receipt.
		replay, err := w.alpha.Usage().VoidEvent(t.Context(), "void-e1", voidParams, openrails.WithIdempotencyKey("void-1"))
		require.NoError(t, err)
		require.Equal(t, corr.ID, replay.ID)
		require.Equal(t, billing.UsageCorrectionVoid, replay.Action)

		// Non-existent event returns 404 resource_not_found.
		_, err = w.alpha.Usage().VoidEvent(t.Context(), "does-not-exist", voidParams, openrails.WithIdempotencyKey("void-missing"))
		requireStatusCode(t, err, http.StatusNotFound, billing.CodeResourceNotFound)

		booksAudited(t, w)
	})

	t.Run("amend-and-void-after-period-end-invoice-issuance-refused-with-usage-period-closed", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		customer := billing.CustomerID(uuid.New())
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.01 USD'}}}`)

		tMonth1 := w.clock.Now().UTC()
		ev1 := billing.UsageEvent{
			ID:         "closed-e1",
			CustomerID: customer,
			Currency:   "USD",
			EventType:  "chat",
			Timestamp:  tMonth1,
			Properties: billing.UsageProperties{"value": 100},
		}
		require.Empty(t, createEvents(t, w.alpha, ev1).Refused)

		fleet := quietFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)

		invoices := periodUsageInvoices(t, w.alpha, customer)
		require.Len(t, invoices, 1)
		require.Equal(t, billing.InvoiceOpen, invoices[0].Status)
		require.Equal(t, catalog.Decimal("1"), invoices[0].Total)

		// Amend and void against closed period are refused 409 usage_period_closed.
		_, err := w.alpha.Usage().AmendEvent(t.Context(), "closed-e1", billing.AmendUsageEventParams{
			Properties: billing.UsageProperties{"value": 50},
			Reason:     "late edit",
		}, openrails.WithIdempotencyKey("closed-amend"))
		requireStatusCode(t, err, http.StatusConflict, billing.CodeUsagePeriodClosed)

		_, err = w.alpha.Usage().VoidEvent(t.Context(), "closed-e1", billing.VoidUsageEventParams{
			Reason: "late void",
		}, openrails.WithIdempotencyKey("closed-void"))
		requireStatusCode(t, err, http.StatusConflict, billing.CodeUsagePeriodClosed)

		// An event in the new open month cannot be amended to move its timestamp
		// into the closed prior month.
		ev2 := billing.UsageEvent{
			ID:         "open-e2",
			CustomerID: customer,
			Currency:   "USD",
			EventType:  "chat",
			Timestamp:  w.clock.Now().UTC(),
			Properties: billing.UsageProperties{"value": 10},
		}
		require.Empty(t, createEvents(t, w.alpha, ev2).Refused)

		_, err = w.alpha.Usage().AmendEvent(t.Context(), "open-e2", billing.AmendUsageEventParams{
			Timestamp: &tMonth1,
			Reason:    "move back into closed month",
		}, openrails.WithIdempotencyKey("move-into-closed"))
		requireStatusCode(t, err, http.StatusConflict, billing.CodeUsagePeriodClosed)

		// Issued invoice remains completely untouched.
		after := periodUsageInvoices(t, w.alpha, customer)
		require.Len(t, after, 1)
		require.Equal(t, invoices[0].ID, after[0].ID)
		require.Equal(t, catalog.Decimal("1"), after[0].Total)
		booksAudited(t, w)
	})

	t.Run("downward-amend-or-void-below-posted-usage-totals-refused-upward-amend-allowed", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		walletMeter(t, w.alpha, 1)
		customer, _ := fundedCustomer(t, w)
		lapse := w.clock.Now().UTC().Add(time.Hour).Truncate(time.Second)
		grants, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: customer,
			Currency:   walletUnit,
			Amount:     decCredits(100),
			Source:     "critical",
			SourceID:   "lapsing-corr",
			ExpiresAt:  &lapse,
		}})
		require.NoError(t, err)
		lapsing := grants[0]

		w.clock.advanceTo(lapse.Add(30 * time.Minute))
		before := walletInput(customer, "posted-e1", 60)
		before.Timestamp = lapse.Add(-30 * time.Minute)
		after := walletInput(customer, "unposted-e2", 25)
		after.Timestamp = lapse.Add(10 * time.Minute)
		require.Empty(t, createEvents(t, w.alpha, before, after).Refused)

		// Trigger mid-period posting via grant lapse so billing.usage_totals records qty=60
		// while the period's usage invoice is still a draft.
		fleet := quietFleet(t, w)
		require.False(t, runPass(t, fleet))
		eventually(t, func() bool { return grantExpired(t, w.alpha, lapsing.ID) > 0 }, 15*time.Second, 50*time.Millisecond)

		drafts := periodUsageInvoices(t, w.alpha, customer)
		require.Len(t, drafts, 1)
		require.Equal(t, billing.InvoiceDraft, drafts[0].Status)

		// Total in ClickHouse is 85 (60 + 25), posted in billing.usage_totals is 60.
		// Voiding posted-e1 (-60 -> total 25 < 60) must fail with 409 usage_already_posted.
		_, err = w.alpha.Usage().VoidEvent(t.Context(), "posted-e1", billing.VoidUsageEventParams{
			Source: before.Source,
			Reason: "void below posted",
		}, openrails.WithIdempotencyKey("posted-void"))
		requireStatusCode(t, err, http.StatusConflict, billing.CodeUsageAlreadyPosted)

		// Downward amend of posted-e1 from 60 -> 30 (total 55 < 60) must fail with 409 usage_already_posted.
		_, err = w.alpha.Usage().AmendEvent(t.Context(), "posted-e1", billing.AmendUsageEventParams{
			Source:     before.Source,
			Properties: billing.UsageProperties{"units": 30},
			Reason:     "downward below posted",
		}, openrails.WithIdempotencyKey("posted-down"))
		requireStatusCode(t, err, http.StatusConflict, billing.CodeUsageAlreadyPosted)

		// Upward amend of posted-e1 from 60 -> 80 (total 105 >= 60) in the same open period succeeds!
		corr, err := w.alpha.Usage().AmendEvent(t.Context(), "posted-e1", billing.AmendUsageEventParams{
			Source:     before.Source,
			Properties: billing.UsageProperties{"units": 80},
			Reason:     "upward adjustment in open period",
		}, openrails.WithIdempotencyKey("posted-up"))
		require.NoError(t, err)
		require.Equal(t, 1, corr.Revision)

		// Period end posts the delta (105 - 60 = 45) onto the same invoice -> total 105.
		nextDay(w)
		require.False(t, runPass(t, fleet))
		invoices := periodUsageInvoices(t, w.alpha, customer)
		require.Len(t, invoices, 1)
		require.Equal(t, billing.InvoicePaid, invoices[0].Status)
		require.Equal(t, decCredits(105), invoices[0].Total)
		booksAudited(t, w)
	})

	t.Run("backfill-historical-open-period-succeeds-and-closed-period-refuses", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		now := w.clock.Now().UTC()

		customer := billing.CustomerID(uuid.New())
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.01 USD'}}}`)

		// Keep the event in an already ended month and past the regular route's window.
		lastMonth := now.AddDate(0, 0, -20)
		if previousMonthEnd := time.Date(now.Year(), now.Month(), 1, 12, 0, 0, 0, time.UTC).AddDate(0, 0, -1); previousMonthEnd.Before(lastMonth) {
			lastMonth = previousMonthEnd
		}
		// Regular POST /v1/usage/events refuses the historical event as usage_expired.
		regularRes := createEvents(t, w.alpha, billing.UsageEvent{
			ID:         "too-old-for-regular",
			CustomerID: customer,
			Currency:   "USD",
			EventType:  "chat",
			Timestamp:  lastMonth,
			Properties: billing.UsageProperties{"value": 10},
		})
		require.Len(t, regularRes.Refused, 1)
		require.Equal(t, billing.CodeUsageExpired, regularRes.Refused[0].Error.Code)

		// Backfill accepts the historical event in an open period.
		bfParams := billing.CreateUsageBackfillParams{
			Reason: "recover 20-day-old pipeline outage",
			Events: []billing.UsageEvent{{
				ID:         "bf-open-1",
				CustomerID: customer,
				Currency:   "USD",
				EventType:  "chat",
				Timestamp:  lastMonth,
				Properties: billing.UsageProperties{"value": 75},
			}},
		}
		bf, err := w.alpha.Usage().CreateBackfill(t.Context(), bfParams, openrails.WithIdempotencyKey("bf-open-key"))
		require.NoError(t, err)
		require.Equal(t, billing.UsageBackfillCompleted, bf.Status)
		require.Equal(t, 1, bf.TotalEvents)
		require.Equal(t, 1, bf.AcceptedCount)
		require.Equal(t, 0, bf.RefusedCount)
		require.Empty(t, bf.Refused)

		// GetBackfill returns the persisted job.
		fetched, err := w.alpha.Usage().GetBackfill(t.Context(), bf.ID)
		require.NoError(t, err)
		require.Equal(t, bf.ID, fetched.ID)
		require.Equal(t, billing.UsageBackfillCompleted, fetched.Status)
		require.Equal(t, 1, fetched.AcceptedCount)

		// Idempotent replay returns the same job.
		replayed, err := w.alpha.Usage().CreateBackfill(t.Context(), bfParams, openrails.WithIdempotencyKey("bf-open-key"))
		require.NoError(t, err)
		require.Equal(t, bf.ID, replayed.ID)

		// Close the period containing lastMonth (already past its month end
		// + grace) by running usage posting to issue its usage invoice.
		fleet := quietFleet(t, w)
		w.clock.Advance(ledger.UsageInvoiceGrace)
		postDays(t, fleet)
		invoices := periodUsageInvoices(t, w.alpha, customer)
		require.Len(t, invoices, 1)
		require.Equal(t, billing.InvoiceOpen, invoices[0].Status)
		require.Equal(t, catalog.Decimal("0.75"), invoices[0].Total)

		// Backfill into the now-closed period refuses the event with 409 usage_period_closed.
		closedBF, err := w.alpha.Usage().CreateBackfill(t.Context(), billing.CreateUsageBackfillParams{
			Reason: "late backfill into closed period",
			Events: []billing.UsageEvent{{
				ID:         "bf-closed-1",
				CustomerID: customer,
				Currency:   "USD",
				EventType:  "chat",
				Timestamp:  lastMonth.Add(time.Hour),
				Properties: billing.UsageProperties{"value": 50},
			}},
		}, openrails.WithIdempotencyKey("bf-closed-key"))
		require.NoError(t, err)
		require.Equal(t, billing.UsageBackfillCompleted, closedBF.Status)
		require.Equal(t, 0, closedBF.AcceptedCount)
		require.Equal(t, 1, closedBF.RefusedCount)
		require.Len(t, closedBF.Refused, 1)
		require.Equal(t, http.StatusConflict, closedBF.Refused[0].Status)
		require.Equal(t, billing.CodeUsagePeriodClosed, closedBF.Refused[0].Error.Code)

		// Non-existent backfill returns 404 resource_not_found.
		_, err = w.alpha.Usage().GetBackfill(t.Context(), billing.UsageBackfillID(uuid.New()))
		requireStatusCode(t, err, http.StatusNotFound, billing.CodeResourceNotFound)

		booksAudited(t, w)
	})

	t.Run("async-backfill-resolves-customer-key-and-preserves-decode-errors", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		quietFleet(t, w)
		now := w.clock.Now().UTC()
		twentyDaysAgo := now.AddDate(0, 0, -20)

		customer := billing.CustomerID(uuid.New())
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.01 USD'}}}`)
		_, err := w.alpha.Customers().Create(t.Context(), billing.CreateCustomerParams{CustomerID: customer})
		require.NoError(t, err)
		_, err = w.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{
			Key: catalog.Value("cust-key-async"),
		})
		require.NoError(t, err)

		// PAN inside backfill event properties is rejected before queuing or ClickHouse write.
		_, err = w.alpha.Usage().CreateBackfill(t.Context(), billing.CreateUsageBackfillParams{
			Reason: "pan leak check",
			Events: []billing.UsageEvent{{
				ID:         "bf-pan-1",
				CustomerID: customer,
				Currency:   "USD",
				EventType:  "chat",
				Timestamp:  twentyDaysAgo,
				Properties: billing.UsageProperties{"note": "4242424242424242"},
			}},
		}, openrails.WithIdempotencyKey("bf-pan-key"))
		requireStatusCode(t, err, http.StatusBadRequest, billing.CodeInvalidParam)

		// Build 1,001 events (> UsageBackfillSyncLimit = 1,000):
		// - index 0: addressed by customer_key only (no customer_id), value=10
		// - index 1: invalid JSON field -> DecodeError preserved through async worker
		// - index 2..1000: 999 valid events addressed by customer_id, value=1 each
		var badDecode billing.UsageEvent
		require.NoError(t, json.Unmarshal([]byte(`{"id":"bf-bad-decode","bogus_field":123}`), &badDecode))
		require.Error(t, badDecode.DecodeError())

		events := make([]billing.UsageEvent, 0, billing.UsageBackfillSyncLimit+1)
		events = append(events, billing.UsageEvent{
			ID:          "bf-async-key-0",
			CustomerKey: "cust-key-async",
			Currency:    "USD",
			EventType:   "chat",
			Timestamp:   twentyDaysAgo,
			Properties:  billing.UsageProperties{"value": 10},
		})
		events = append(events, badDecode)
		for i := 2; i <= billing.UsageBackfillSyncLimit; i++ {
			events = append(events, billing.UsageEvent{
				ID:         fmt.Sprintf("bf-async-%d", i),
				CustomerID: customer,
				Currency:   "USD",
				EventType:  "chat",
				Timestamp:  twentyDaysAgo.Add(time.Duration(i) * time.Millisecond),
				Properties: billing.UsageProperties{"value": 1},
			})
		}

		bf, err := w.alpha.Usage().CreateBackfill(t.Context(), billing.CreateUsageBackfillParams{
			Reason: "async historical pipeline recovery",
			Events: events,
		}, openrails.WithIdempotencyKey("bf-async-key"))
		require.NoError(t, err)
		require.Equal(t, billing.UsageBackfillQueued, bf.Status)
		require.Equal(t, billing.UsageBackfillSyncLimit+1, bf.TotalEvents)

		// Wait for River's UsageBackfillWorker to complete the job.
		var done *billing.UsageBackfill
		eventually(t, func() bool {
			cur, err := w.alpha.Usage().GetBackfill(t.Context(), bf.ID)
			if err != nil {
				return false
			}
			if cur.Status == billing.UsageBackfillCompleted || cur.Status == billing.UsageBackfillFailed {
				done = cur
				return true
			}
			return false
		}, 30*time.Second, 50*time.Millisecond, "async usage backfill job must complete")
		require.NotNil(t, done)
		require.Equal(t, billing.UsageBackfillCompleted, done.Status, "last_error=%v", done.LastError)
		require.Equal(t, billing.UsageBackfillSyncLimit, done.AcceptedCount)
		require.Equal(t, 1, done.RefusedCount)
		require.Len(t, done.Refused, 1)
		require.Equal(t, 1, done.Refused[0].Index)
		require.Equal(t, "bf-bad-decode", done.Refused[0].ID)
		require.Equal(t, http.StatusBadRequest, done.Refused[0].Status)
		require.NotNil(t, done.Refused[0].Error)
		require.Equal(t, billing.CodeUnknownField, done.Refused[0].Error.Code)
		require.NotNil(t, done.Refused[0].Error.Param)
		require.Equal(t, "events[1].bogus_field", *done.Refused[0].Error.Param)

		// Total quantity = 10 (from customer_key event) + 999 = 1,009.
		wantQty := qty("1009")
		require.Equal(t, billedUsage{Requests: 1000, Quantity: wantQty, PeriodQuantity: wantQty}, readUsage(t, w, w.alpha.MerchantID()))
		booksAudited(t, w)
	})

	t.Run("customer-erasure-scrubs-correction-snapshots-while-keeping-immutability", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		customer := billing.CustomerID(uuid.New())
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.01 USD'}}}`)

		t0 := w.clock.Now().UTC()
		ev := billing.UsageEvent{
			ID:         "erase-e1",
			Source:     "api",
			CustomerID: customer,
			Currency:   "USD",
			EventType:  "chat",
			Invoker:    "alice@example.com",
			Timestamp:  t0,
			Properties: billing.UsageProperties{"value": 30, "email": "alice@example.com"},
		}
		require.Empty(t, createEvents(t, w.alpha, ev).Refused)

		bob := "bob@example.com"
		corr, err := w.alpha.Usage().AmendEvent(t.Context(), "erase-e1", billing.AmendUsageEventParams{
			Source:     "api",
			Invoker:    &bob,
			Properties: billing.UsageProperties{"value": 50, "email": "bob@example.com"},
			Reason:     "correct token count",
		}, openrails.WithIdempotencyKey("erase-amend-1"))
		require.NoError(t, err)

		table := pgx.Identifier{w.schema, "usage_event_corrections"}.Sanitize()
		var beforeRaw, afterRaw []byte
		err = w.pool.QueryRow(t.Context(),
			"SELECT before_snapshot, after_snapshot FROM "+table+" WHERE merchant_id = $1 AND id = $2",
			w.alpha.MerchantID().UUID(), corr.ID.UUID()).Scan(&beforeRaw, &afterRaw)
		require.NoError(t, err)
		var beforeMap, afterMap map[string]any
		require.NoError(t, json.Unmarshal(beforeRaw, &beforeMap))
		require.NoError(t, json.Unmarshal(afterRaw, &afterMap))
		require.Equal(t, "alice@example.com", beforeMap["invoker"])
		require.Equal(t, "bob@example.com", afterMap["invoker"])
		require.Contains(t, beforeMap, "properties")
		require.Contains(t, afterMap, "properties")

		// Trigger rejects arbitrary UPDATEs and DELETEs on usage_event_corrections.
		_, err = w.pool.Exec(t.Context(),
			"UPDATE "+table+" SET reason = 'tampered' WHERE merchant_id = $1 AND id = $2",
			w.alpha.MerchantID().UUID(), corr.ID.UUID())
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "23514", pgErr.Code)

		_, err = w.pool.Exec(t.Context(),
			"DELETE FROM "+table+" WHERE merchant_id = $1 AND id = $2",
			w.alpha.MerchantID().UUID(), corr.ID.UUID())
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "23514", pgErr.Code)

		// Customer erasure scrubs invoker and properties from correction snapshots
		// while preserving financial charges and audit history.
		_, err = w.alpha.Customers().Delete(t.Context(), customer)
		require.NoError(t, err)

		err = w.pool.QueryRow(t.Context(),
			"SELECT before_snapshot, after_snapshot FROM "+table+" WHERE merchant_id = $1 AND id = $2",
			w.alpha.MerchantID().UUID(), corr.ID.UUID()).Scan(&beforeRaw, &afterRaw)
		require.NoError(t, err)
		beforeMap, afterMap = nil, nil
		require.NoError(t, json.Unmarshal(beforeRaw, &beforeMap))
		require.NoError(t, json.Unmarshal(afterRaw, &afterMap))
		require.NotContains(t, beforeMap, "invoker")
		require.NotContains(t, beforeMap, "properties")
		require.NotContains(t, afterMap, "invoker")
		require.NotContains(t, afterMap, "properties")
		require.NotEmpty(t, beforeMap["charges"])
		require.NotEmpty(t, afterMap["charges"])
		booksAudited(t, w)
	})

	t.Run("concurrent-same-idempotency-key-void-replays-and-crash-recovery-checks-content", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		customer := billing.CustomerID(uuid.New())
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.01 USD'}}}`)

		// PAN in externalID path parameter is refused with 400 invalid_param.
		_, err := w.alpha.Usage().VoidEvent(t.Context(), "4242424242424242", billing.VoidUsageEventParams{
			Reason: "pan in id",
		}, openrails.WithIdempotencyKey("pan-id-void"))
		requireStatusCode(t, err, http.StatusBadRequest, billing.CodeInvalidParam)

		t0 := w.clock.Now().UTC()
		evConcurrent := billing.UsageEvent{
			ID:         "concurrent-void-e1",
			CustomerID: customer,
			Currency:   "USD",
			EventType:  "chat",
			Timestamp:  t0,
			Properties: billing.UsageProperties{"value": 25},
		}
		evOrphan := billing.UsageEvent{
			ID:         "orphan-crash-e1",
			CustomerID: customer,
			Currency:   "USD",
			EventType:  "chat",
			Timestamp:  t0.Add(time.Second),
			Properties: billing.UsageProperties{"value": 30},
		}
		evMatch := billing.UsageEvent{
			ID:         "match-crash-e1",
			CustomerID: customer,
			Currency:   "USD",
			EventType:  "chat",
			Timestamp:  t0.Add(2 * time.Second),
			Properties: billing.UsageProperties{"value": 40},
		}
		require.Empty(t, createEvents(t, w.alpha, evConcurrent, evOrphan, evMatch).Refused)

		// Fire two concurrent VoidEvent calls with the same Idempotency-Key.
		// Both must return 200 OK with the identical correction receipt (never 409 usage_event_voided).
		const workers = 2
		results := make([]*billing.UsageEventCorrection, workers)
		errs := make([]error, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				results[idx], errs[idx] = w.alpha.Usage().VoidEvent(t.Context(), "concurrent-void-e1", billing.VoidUsageEventParams{
					Reason: "concurrent void retry",
				}, openrails.WithIdempotencyKey("concurrent-void-key"))
			}(i)
		}
		close(start)
		wg.Wait()
		for i := range workers {
			require.NoError(t, errs[i], "worker %d failed", i)
			require.NotNil(t, results[i])
		}
		require.Equal(t, results[0].ID, results[1].ID)
		require.Equal(t, 1, results[0].Revision)
		require.Equal(t, 1, results[1].Revision)

		// Crash-recovery check 1: an orphaned pos(rev=1) row already in ClickHouse
		// must cause VoidEvent to fail loudly instead of committing a divergent PG row.
		store, storeCtx := usageStore(t, w)
		mid := w.alpha.MerchantID()
		orphanRootID := eventstore.EventID(mid, "", "orphan-crash-e1")
		orphanRoot, found, err := store.LookupUsageEvent(storeCtx, orphanRootID)
		require.NoError(t, err)
		require.True(t, found)
		orphanPos := orphanRoot
		orphanPos.EventID = eventstore.CorrectionEventID(mid, orphanRootID, 1, true)
		orphanPos.Sign = 1
		orphanPos.Revision = 1
		orphanPos.SupersedesEventID = orphanRootID
		require.NoError(t, store.InsertUsage(storeCtx, []eventstore.UsageEvent{orphanPos}))

		_, err = w.alpha.Usage().VoidEvent(t.Context(), "orphan-crash-e1", billing.VoidUsageEventParams{
			Reason: "void with orphan pos",
		}, openrails.WithIdempotencyKey("orphan-void-key"))
		require.Error(t, err)
		table := pgx.Identifier{w.schema, "usage_event_corrections"}.Sanitize()
		var count int
		require.NoError(t, w.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+table+" WHERE merchant_id = $1 AND root_event_id = $2",
			mid.UUID(), orphanRootID).Scan(&count))
		require.Equal(t, 0, count, "conflicting orphan pos row must not commit a Postgres correction")

		// Crash-recovery check 2: an exact matching neg(rev=1) row already in ClickHouse
		// recovers idempotently without duplicating the compensating row.
		matchRootID := eventstore.EventID(mid, "", "match-crash-e1")
		matchRoot, found, err := store.LookupUsageEvent(storeCtx, matchRootID)
		require.NoError(t, err)
		require.True(t, found)
		matchNeg := matchRoot
		matchNeg.EventID = eventstore.CorrectionEventID(mid, matchRootID, 1, false)
		matchNeg.Sign = -1
		matchNeg.Revision = 1
		matchNeg.SupersedesEventID = matchRootID
		matchNeg.Charges = append([]eventstore.UsageCharge(nil), matchRoot.Charges...)
		for i := range matchNeg.Charges {
			matchNeg.Charges[i].Quantity = -matchNeg.Charges[i].Quantity
			matchNeg.Charges[i].Stated = -matchNeg.Charges[i].Stated
		}
		require.NoError(t, store.InsertUsage(storeCtx, []eventstore.UsageEvent{matchNeg}))

		recovered, err := w.alpha.Usage().VoidEvent(t.Context(), "match-crash-e1", billing.VoidUsageEventParams{
			Reason: "recover after CH write and PG rollback",
		}, openrails.WithIdempotencyKey("match-void-key"))
		require.NoError(t, err)
		require.Equal(t, 1, recovered.Revision)
		require.Equal(t, billing.UsageCorrectionVoid, recovered.Action)
		// QueryMeter for match-crash-e1's customer excludes both voided events; only orphan-crash-e1 remains (30 + 30 from manually inserted orphanPos = 60).
		qm, err := w.alpha.Usage().QueryMeter(t.Context(), "tokens", billing.QueryMeterParams{
			CustomerID: &customer,
			From:       t0.Add(-time.Hour),
			To:         t0.Add(time.Hour),
		})
		require.NoError(t, err)
		require.Len(t, qm.Data, 1)
		require.Equal(t, catalog.Decimal("60"), qm.Data[0].Value)
	})

	t.Run("concurrent-sync-backfill-same-idempotency-key-never-duplicates-or-leaks", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		now := w.clock.Now().UTC()
		twentyDaysAgo := now.AddDate(0, 0, -20)
		custA := billing.CustomerID(uuid.New())
		custB := billing.CustomerID(uuid.New())
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.01 USD'}}}`)

		sameParams := billing.CreateUsageBackfillParams{
			Reason: "concurrent sync backfill",
			Events: []billing.UsageEvent{{
				ID:         "bf-conc-same",
				CustomerID: custA,
				Currency:   "USD",
				EventType:  "chat",
				Timestamp:  twentyDaysAgo,
				Properties: billing.UsageProperties{"value": 55},
			}},
		}
		const workers = 3
		jobs := make([]*billing.UsageBackfill, workers)
		errs := make([]error, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				jobs[idx], errs[idx] = w.alpha.Usage().CreateBackfill(t.Context(), sameParams, openrails.WithIdempotencyKey("bf-conc-key"))
			}(i)
		}
		close(start)
		wg.Wait()
		for i := range workers {
			require.NoError(t, errs[i], "worker %d failed", i)
			require.NotNil(t, jobs[i])
			require.Equal(t, jobs[0].ID, jobs[i].ID)
			require.Equal(t, billing.UsageBackfillCompleted, jobs[i].Status)
		}

		// Reusing the same Idempotency-Key with a different customer/event must
		// fail 422 idempotency_key_reused and NEVER write custB's event to ClickHouse.
		_, err := w.alpha.Usage().CreateBackfill(t.Context(), billing.CreateUsageBackfillParams{
			Reason: "conflicting payload",
			Events: []billing.UsageEvent{{
				ID:         "bf-conc-conflict",
				CustomerID: custB,
				Currency:   "USD",
				EventType:  "chat",
				Timestamp:  twentyDaysAgo,
				Properties: billing.UsageProperties{"value": 99},
			}},
		}, openrails.WithIdempotencyKey("bf-conc-key"))
		requireStatusCode(t, err, http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused)

		// ClickHouse has ONLY custA's 55 units — zero duplicate, zero leaked custB event.
		require.Equal(t, billedUsage{Requests: 1, Quantity: qty("55"), PeriodQuantity: qty("55")}, readUsage(t, w, w.alpha.MerchantID()))
		booksAudited(t, w)
	})
}
