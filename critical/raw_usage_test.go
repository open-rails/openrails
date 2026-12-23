//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/erasure"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/open-rails/openrails/internal/service"
)

func runUsageRating(t *testing.T, fleet *river.Client[pgx.Tx], args riverjobs.UsageRatingArgs) {
	t.Helper()
	finished := finishPass(t, fleet, riverjobs.KindUsageRating, func() []int64 {
		job, err := fleet.Insert(t.Context(), args, nil)
		require.NoError(t, err)
		return []int64{job.Job.ID}
	})
	require.Len(t, finished, 1)
	require.Equal(t, river.EventKindJobCompleted, finished[0].Kind, "usage_rating failed: %+v", finished[0].Job.Errors)
}

func TestRawUsageIngestion(t *testing.T) {
	t.Run("OR-J24-S253/fresh-raw-usage-rates-after-an-early-invoice-in-the-same-period", func(t *testing.T) {
		a, customer := scheduledDollarUsage(t, "1")
		oneUsage(t, a.alpha, usageInput(customer, "first-statement", 1))
		a.clock.Advance(time.Minute)
		fleet := quietFleet(t, a.world)
		runUsageDue(t, fleet)
		first := oneUsageInvoice(t, a, customer)
		require.EqualValues(t, 1_000_000, parseUSD(t, first.Total))

		a.clock.Advance(time.Minute)
		event := billing.RawUsageEvent{ID: "next-statement", Source: "critical", CustomerID: customer,
			EventType: "compute", Currency: "USD", Timestamp: a.clock.Now(), Properties: billing.UsageProperties{"units": 1}}
		require.True(t, event.Timestamp.After(first.Usage.PeriodEndsAt))
		res, err := a.alpha.Usage().IngestRaw(t.Context(), billing.IngestRawUsageParams{Events: []billing.RawUsageEvent{event}})
		require.NoError(t, err)
		require.Equal(t, 1, res.Accepted)
		runUsageRating(t, fleet, riverjobs.UsageRatingArgs{MerchantID: a.alpha.MerchantID().UUID()})
		for failure, err := range a.alpha.Usage().ListRatingFailures(t.Context(), billing.UsageRatingFailureListParams{}) {
			require.NoError(t, err)
			t.Fatalf("fresh usage was refused: %+v", failure)
		}
		a.clock.Advance(time.Minute)
		runUsageDue(t, fleet)
		invoices := periodUsageInvoices(t, a.alpha, customer)
		require.Len(t, invoices, 2)
		require.Equal(t, first.ID, invoices[0].ID)
		for _, invoice := range invoices {
			require.EqualValues(t, 1_000_000, parseUSD(t, invoice.Total))
		}
		sameInstant(t, invoices[0].Lines[0].Usage.PeriodStartsAt, invoices[1].Lines[0].Usage.PeriodStartsAt, "tiers still use the same pricing period")
	})

	t.Run("zero-pg-tx-intake-unpriced-meter-queryable-immediately", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		customer := billing.CustomerID(uuid.New())

		// Declare meters with NO prices attached yet ("ingest before pricing").
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  tokens:
    event_type: ai_completion
    aggregation: sum
    value_property: $.usage.tokens
    dimensions:
      model: model
  requests:
    event_type: ai_completion
    aggregation: count
    dimensions:
      model: model
  peak_tokens:
    event_type: ai_completion
    aggregation: max
    value_property: $.usage.tokens
`)

		t0 := w.clock.Now().UTC()
		// Prove service.IngestRawUsage itself acquires ZERO PostgreSQL connections
		// (zero transactions, zero queries, zero locks at intake).
		rt := engine.Graph(w.engine).Runtime
		svc, err := service.New(rt.Log, rt)
		require.NoError(t, err)
		pgBeforeSvc := w.pool.Stat().AcquireCount()
		svcRes, err := svc.IngestRawUsage(merchant.WithID(t.Context(), w.alpha.MerchantID()), billing.IngestRawUsageParams{
			Events: []billing.RawUsageEvent{
				{
					ID:         "raw-1",
					Source:     "gateway",
					CustomerID: customer,
					EventType:  "ai_completion",
					Timestamp:  t0,
					Properties: billing.UsageProperties{
						"usage": map[string]any{"tokens": 120},
						"model": "gpt-4o",
					},
				},
			},
		}, nil)
		pgAfterSvc := w.pool.Stat().AcquireCount()
		require.NoError(t, err)
		require.Equal(t, 1, svcRes.Accepted)
		require.Equal(t, 0, svcRes.Refused)
		require.Equal(t, pgBeforeSvc, pgAfterSvc, "service.IngestRawUsage must acquire ZERO PostgreSQL connections")

		// Also ingest via the full SDK route (POST /v1/usage/raw, NoConn: true):
		// only the route gate's read-only merchant liveness check runs, and ZERO
		// Postgres customer/account/watermark rows are created.
		res, err := w.alpha.Usage().IngestRaw(t.Context(), billing.IngestRawUsageParams{
			Events: []billing.RawUsageEvent{
				{
					ID:         "raw-2",
					Source:     "gateway",
					CustomerID: customer,
					EventType:  "ai_completion",
					Timestamp:  t0.Add(time.Minute),
					Properties: billing.UsageProperties{
						"usage": map[string]any{"tokens": 80},
						"model": "claude-3",
					},
				},
				{
					ID:         "raw-3",
					Source:     "gateway",
					CustomerID: customer,
					EventType:  "ai_completion",
					Timestamp:  t0.Add(2 * time.Minute),
					Properties: billing.UsageProperties{
						"usage": map[string]any{"tokens": 200},
						"model": "gpt-4o",
					},
				},
			},
		})
		require.NoError(t, err)
		require.Equal(t, 2, res.Accepted)
		require.Equal(t, 0, res.Refused)
		require.Empty(t, res.Refusals)

		var pgCustomers int
		require.NoError(t, w.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+w.schema+".customers WHERE merchant_id = $1 AND id = $2",
			w.alpha.MerchantID().UUID(), customer.UUID()).Scan(&pgCustomers))
		require.Equal(t, 0, pgCustomers, "raw usage intake must not materialize customers in PostgreSQL")

		from := t0.Add(-time.Hour)
		to := t0.Add(time.Hour)

		// Immediately queryable via POST /v1/meters/{key}/query (sum, count, max, group_by).
		sumRes, err := w.alpha.Usage().QueryMeter(t.Context(), "tokens", billing.QueryMeterParams{
			CustomerID: &customer,
			From:       from,
			To:         to,
			GroupBy:    []string{"model"},
		})
		require.NoError(t, err)
		require.Len(t, sumRes.Data, 2)
		byModel := map[string]billing.MeterQueryRow{}
		for _, r := range sumRes.Data {
			byModel[r.Dimensions["model"]] = r
		}
		require.Equal(t, catalog.Decimal("80"), byModel["claude-3"].Value)
		require.Equal(t, int64(1), byModel["claude-3"].EventCount)
		require.Equal(t, catalog.Decimal("320"), byModel["gpt-4o"].Value)
		require.Equal(t, int64(2), byModel["gpt-4o"].EventCount)

		countRes, err := w.alpha.Usage().QueryMeter(t.Context(), "requests", billing.QueryMeterParams{
			CustomerID: &customer,
			From:       from,
			To:         to,
		})
		require.NoError(t, err)
		require.Len(t, countRes.Data, 1)
		require.Equal(t, catalog.Decimal("3"), countRes.Data[0].Value)
		require.Equal(t, int64(3), countRes.Data[0].EventCount)

		maxRes, err := w.alpha.Usage().QueryMeter(t.Context(), "peak_tokens", billing.QueryMeterParams{
			CustomerID: &customer,
			From:       from,
			To:         to,
		})
		require.NoError(t, err)
		require.Len(t, maxRes.Data, 1)
		require.Equal(t, catalog.Decimal("200"), maxRes.Data[0].Value)
		booksAudited(t, w)
	})

	t.Run("ingest-before-pricing-async-rating-invoices-exact-once-and-no-double-count", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		customer := billing.CustomerID(uuid.New())

		// Step 1: Declare meter ONLY (no price yet).
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  tokens:
    event_type: chat_raw
    aggregation: sum
    value_property: $.tokens
    dimensions:
      tier: tier
`)

		t0 := w.clock.Now().UTC()
		res, err := w.alpha.Usage().IngestRaw(t.Context(), billing.IngestRawUsageParams{
			Events: []billing.RawUsageEvent{
				{
					ID:         "ibp-1",
					Source:     "app",
					CustomerID: customer,
					EventType:  "chat_raw",
					Timestamp:  t0,
					Properties: billing.UsageProperties{"tokens": 100, "tier": "fast"},
				},
				{
					ID:         "ibp-2",
					Source:     "app",
					CustomerID: customer,
					EventType:  "chat_raw",
					Timestamp:  t0.Add(time.Minute),
					Properties: billing.UsageProperties{"tokens": 50, "tier": "fast"},
				},
			},
		})
		require.NoError(t, err)
		require.Equal(t, 2, res.Accepted)

		from := t0.Add(-time.Hour)
		to := t0.Add(time.Hour)

		// Before pricing: QueryMeter sees 150 tokens across 2 events from raw_usage_events.
		preQuery, err := w.alpha.Usage().QueryMeter(t.Context(), "tokens", billing.QueryMeterParams{
			CustomerID: &customer,
			From:       from,
			To:         to,
		})
		require.NoError(t, err)
		require.Len(t, preQuery.Data, 1)
		require.Equal(t, catalog.Decimal("150"), preQuery.Data[0].Value)
		require.Equal(t, int64(2), preQuery.Data[0].EventCount)

		// Step 2: Attach metered price ($0.01/token in USD) AFTER raw events were ingested.
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  tokens:
    event_type: chat_raw
    aggregation: sum
    value_property: $.tokens
    dimensions:
      tier: tier
products:
  metered:
    display_name: Metered Chat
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

		// Step 3: Run openrails.usage_rating worker via River fleet.
		fleet := quietFleet(t, w)
		runUsageRating(t, fleet, riverjobs.UsageRatingArgs{
			MerchantID: w.alpha.MerchantID().UUID(),
		})

		// After rating: events are stamped into usage_events and visible in rollups.
		wantUsage := billedUsage{Requests: 2, Quantity: qty("150"), PeriodQuantity: qty("150")}
		require.Equal(t, wantUsage, readUsage(t, w, w.alpha.MerchantID()))
		rollUp(t, w)
		require.Equal(t, wantUsage, readUsage(t, w, w.alpha.MerchantID()))

		// CRITICAL INVARIANT: QueryMeter MUST NOT double-count events that now
		// exist in both raw_usage_events and usage_events!
		postQuery, err := w.alpha.Usage().QueryMeter(t.Context(), "tokens", billing.QueryMeterParams{
			CustomerID: &customer,
			From:       from,
			To:         to,
		})
		require.NoError(t, err)
		require.Len(t, postQuery.Data, 1)
		require.Equal(t, catalog.Decimal("150"), postQuery.Data[0].Value)
		require.Equal(t, int64(2), postQuery.Data[0].EventCount)

		// Step 4: Period-end usage invoice bills exact 150 * $0.01 = $1.50 and booksAudited passes.
		nextMonth(w)
		postDays(t, fleet)
		invoices := periodUsageInvoices(t, w.alpha, customer)
		require.Len(t, invoices, 1)
		require.Equal(t, billing.InvoiceOpen, invoices[0].Status)
		require.Equal(t, catalog.Decimal("1.5"), invoices[0].Total)
		lines := meteredLines(t, invoices[0])
		require.Len(t, lines, 1)
		require.Equal(t, qty("150"), lines[0].quantity)
		booksAudited(t, w)
	})

	t.Run("idempotency-and-dedup-never-double-bills", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		customer := billing.CustomerID(uuid.New())
		declareMetered(t, w.alpha, `tokens: {event_type: dedup_evt, aggregation: sum}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.01 USD'}}}`)

		t0 := w.clock.Now().UTC()
		ev := billing.RawUsageEvent{
			ID:         "dup-1",
			Source:     "edge",
			CustomerID: customer,
			EventType:  "dedup_evt",
			Timestamp:  t0,
			Properties: billing.UsageProperties{"value": 40},
		}
		// Submit duplicate in the same batch AND again in a second batch.
		r1, err := w.alpha.Usage().IngestRaw(t.Context(), billing.IngestRawUsageParams{
			Events: []billing.RawUsageEvent{ev, ev},
		})
		require.NoError(t, err)
		require.Equal(t, 2, r1.Accepted)

		r2, err := w.alpha.Usage().IngestRaw(t.Context(), billing.IngestRawUsageParams{
			Events: []billing.RawUsageEvent{ev},
		})
		require.NoError(t, err)
		require.Equal(t, 1, r2.Accepted)

		// Run UsageRatingWorker twice over the full historical window.
		fleet := quietFleet(t, w)
		fromEpoch := time.Unix(0, 0).UTC()
		runUsageRating(t, fleet, riverjobs.UsageRatingArgs{
			MerchantID: w.alpha.MerchantID().UUID(),
			From:       &fromEpoch,
		})
		runUsageRating(t, fleet, riverjobs.UsageRatingArgs{
			MerchantID: w.alpha.MerchantID().UUID(),
			From:       &fromEpoch,
		})

		wantUsage := billedUsage{Requests: 1, Quantity: qty("40"), PeriodQuantity: qty("40")}
		require.Equal(t, wantUsage, readUsage(t, w, w.alpha.MerchantID()))
		rollUp(t, w)
		require.Equal(t, wantUsage, readUsage(t, w, w.alpha.MerchantID()))

		// QueryMeter counts it exactly once.
		qm, err := w.alpha.Usage().QueryMeter(t.Context(), "tokens", billing.QueryMeterParams{
			CustomerID: &customer,
			From:       t0.Add(-time.Hour),
			To:         t0.Add(time.Hour),
		})
		require.NoError(t, err)
		require.Len(t, qm.Data, 1)
		require.Equal(t, catalog.Decimal("40"), qm.Data[0].Value)
		require.Equal(t, int64(1), qm.Data[0].EventCount)

		nextMonth(w)
		postDays(t, fleet)
		invoices := periodUsageInvoices(t, w.alpha, customer)
		require.Len(t, invoices, 1)
		require.Equal(t, catalog.Decimal("0.4"), invoices[0].Total)
		booksAudited(t, w)
	})

	t.Run("rating-failures-recorded-with-incident-and-never-dropped-silently", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		knownCustomer := billing.CustomerID(uuid.New())
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  tokens:
    event_type: billed_evt
    aggregation: sum
    value_property: tokens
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
		res, err := w.alpha.Usage().IngestRaw(t.Context(), billing.IngestRawUsageParams{
			Events: []billing.RawUsageEvent{
				{
					ID:          "fail-unknown-key",
					Source:      "app",
					CustomerKey: "ghost-customer-key",
					EventType:   "billed_evt",
					Timestamp:   t0,
					Properties:  billing.UsageProperties{"tokens": 10},
				},
				{
					ID:         "fail-missing-prop",
					Source:     "app",
					CustomerID: knownCustomer,
					EventType:  "billed_evt",
					Timestamp:  t0.Add(time.Second),
					Properties: billing.UsageProperties{"other": "no-tokens-here"},
				},
				{
					ID:         "ok-event",
					Source:     "app",
					CustomerID: knownCustomer,
					EventType:  "billed_evt",
					Timestamp:  t0.Add(2 * time.Second),
					Properties: billing.UsageProperties{"tokens": 25},
				},
			},
		})
		require.NoError(t, err)
		require.Equal(t, 3, res.Accepted)

		fleet := quietFleet(t, w)
		runUsageRating(t, fleet, riverjobs.UsageRatingArgs{
			MerchantID: w.alpha.MerchantID().UUID(),
		})

		// The valid event was rated normally.
		wantUsage := billedUsage{Requests: 1, Quantity: qty("25"), PeriodQuantity: qty("25")}
		require.Equal(t, wantUsage, readUsage(t, w, w.alpha.MerchantID()))

		// Both unresolvable events are recorded in billing.usage_rating_failures
		// and exposed via GET /v1/usage/rating-failures.
		var failures []billing.UsageRatingFailure
		for f, err := range w.alpha.Usage().ListRatingFailures(t.Context(), billing.UsageRatingFailureListParams{}) {
			require.NoError(t, err)
			failures = append(failures, f)
		}
		require.Len(t, failures, 2)

		unknownKeyEID := eventstore.EventID(w.alpha.MerchantID(), "app", "fail-unknown-key").String()
		missingPropEID := eventstore.EventID(w.alpha.MerchantID(), "app", "fail-missing-prop").String()
		byEID := map[string]billing.UsageRatingFailure{}
		for _, f := range failures {
			byEID[f.EventID] = f
		}
		require.Equal(t, billing.CodeResourceNotFound, byEID[unknownKeyEID].Code)
		require.Equal(t, "ghost-customer-key", byEID[unknownKeyEID].CustomerKey)
		require.Nil(t, byEID[unknownKeyEID].CustomerID)
		require.Equal(t, 1, byEID[unknownKeyEID].Attempts)

		require.Equal(t, billing.CodeUsageValueMissing, byEID[missingPropEID].Code)
		require.NotNil(t, byEID[missingPropEID].CustomerID)
		require.Equal(t, knownCustomer, *byEID[missingPropEID].CustomerID)

		// Operator incident usage.rating_failed was raised for billed_evt.
		var openIncidents int
		err = w.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+w.schema+".incidents WHERE merchant_id = $1 AND type = $2 AND subject = $3 AND resolved_at IS NULL",
			w.alpha.MerchantID().UUID(), incidents.UsageRatingFailed, "billed_evt").Scan(&openIncidents)
		require.NoError(t, err)
		require.Equal(t, 1, openIncidents)

		// Now fix the missing customer_key by assigning "ghost-customer-key" to a
		// customer and re-run UsageRatingWorker: automatic dead-letter retry rates
		// the previously failed event, resolves usage_rating_failures.resolved_at,
		// and clears its incident item while leaving the missing-property failure open.
		ghostCustomer := billing.CustomerID(uuid.New())
		ghostKey := "ghost-customer-key"
		_, err = w.alpha.Customers().Update(t.Context(), ghostCustomer, billing.UpdateCustomerParams{Key: catalog.Value(ghostKey)})
		require.NoError(t, err)

		runUsageRating(t, fleet, riverjobs.UsageRatingArgs{
			MerchantID: w.alpha.MerchantID().UUID(),
		})

		// Both ok-event (25) and recovered fail-unknown-key (10) are now rated (35 total).
		wantRecovered := billedUsage{Requests: 2, Quantity: qty("35"), PeriodQuantity: qty("35")}
		require.Equal(t, wantRecovered, readUsage(t, w, w.alpha.MerchantID()))

		// Default ListRatingFailures now lists only the still-broken missing-property failure.
		var unresolvedAfter []billing.UsageRatingFailure
		for f, err := range w.alpha.Usage().ListRatingFailures(t.Context(), billing.UsageRatingFailureListParams{}) {
			require.NoError(t, err)
			unresolvedAfter = append(unresolvedAfter, f)
		}
		require.Len(t, unresolvedAfter, 1)
		require.Equal(t, missingPropEID, unresolvedAfter[0].EventID)

		// IncludeResolved shows fail-unknown-key with resolved_at populated.
		var allAfter []billing.UsageRatingFailure
		for f, err := range w.alpha.Usage().ListRatingFailures(t.Context(), billing.UsageRatingFailureListParams{IncludeResolved: true}) {
			require.NoError(t, err)
			allAfter = append(allAfter, f)
		}
		require.Len(t, allAfter, 2)
		var recoveredFailure *billing.UsageRatingFailure
		for i := range allAfter {
			if allAfter[i].EventID == unknownKeyEID {
				recoveredFailure = &allAfter[i]
			}
		}
		require.NotNil(t, recoveredFailure)
		require.NotNil(t, recoveredFailure.ResolvedAt)
		booksAudited(t, w)
	})

	t.Run("multi-event-type-per-type-watermarks-and-filtered-customer-group-merge", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		customer := billing.CustomerID(uuid.New())
		custKey := "multi-evt-cust"
		_, err := w.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{Key: catalog.Value(custKey)})
		require.NoError(t, err)

		// Initially only api_calls is priced; tokens is an unpriced meter.
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  api_calls:
    event_type: api_calls
    aggregation: count
  tokens:
    event_type: tokens
    aggregation: sum
    value_property: tokens
products:
  api:
    display_name: API
    prices:
      calls:
        kind: metered
        currency: USD
        metered:
          meter: api_calls
          pricing:
            model: per_unit
            per_unit:
              unit_amount: '0.02 USD'
`)

		t0 := w.clock.Now().UTC()
		// Ingest both an api_calls event AND unpriced tokens events (one by customer_id,
		// one by customer_key) at T0.
		res, err := w.alpha.Usage().IngestRaw(t.Context(), billing.IngestRawUsageParams{
			Events: []billing.RawUsageEvent{
				{
					ID:         "call-1",
					Source:     "gw",
					CustomerID: customer,
					EventType:  "api_calls",
					Timestamp:  t0,
				},
				{
					ID:         "tok-1",
					Source:     "gw",
					CustomerID: customer,
					EventType:  "tokens",
					Timestamp:  t0,
					Properties: billing.UsageProperties{"tokens": 60},
				},
				{
					ID:          "tok-2",
					Source:      "gw",
					CustomerKey: custKey,
					EventType:   "tokens",
					Timestamp:   t0.Add(time.Second),
					Properties:  billing.UsageProperties{"tokens": 40},
				},
			},
		})
		require.NoError(t, err)
		require.Equal(t, 3, res.Accepted)

		// Run UsageRatingWorker: api_calls rates and establishes its watermark,
		// while tokens stays unrated and has NO watermark yet.
		fleet := quietFleet(t, w)
		runUsageRating(t, fleet, riverjobs.UsageRatingArgs{
			MerchantID: w.alpha.MerchantID().UUID(),
		})
		require.Equal(t, billedUsage{Requests: 1, Quantity: qty("1"), PeriodQuantity: qty("1")}, readUsage(t, w, w.alpha.MerchantID()))

		// Filtered QueryMeter with group_by=["customer_id"] must merge the
		// customer_id-attributed row (60) and key-attributed raw row (40) into
		// ONE group for customer (100 total across 2 events).
		mergedQ, err := w.alpha.Usage().QueryMeter(t.Context(), "tokens", billing.QueryMeterParams{
			CustomerID: &customer,
			From:       t0.Add(-time.Hour),
			To:         t0.Add(time.Hour),
			GroupBy:    []string{"customer_id"},
		})
		require.NoError(t, err)
		require.Len(t, mergedQ.Data, 1)
		require.NotNil(t, mergedQ.Data[0].CustomerID)
		require.Equal(t, customer, *mergedQ.Data[0].CustomerID)
		require.Equal(t, catalog.Decimal("100"), mergedQ.Data[0].Value)
		require.Equal(t, int64(2), mergedQ.Data[0].EventCount)

		// Now attach a metered price to tokens AFTER api_calls' watermark already moved.
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  api_calls:
    event_type: api_calls
    aggregation: count
  tokens:
    event_type: tokens
    aggregation: sum
    value_property: tokens
products:
  api:
    display_name: API
    prices:
      calls:
        kind: metered
        currency: USD
        metered:
          meter: api_calls
          pricing:
            model: per_unit
            per_unit:
              unit_amount: '0.02 USD'
  llm:
    display_name: LLM
    prices:
      toks:
        kind: metered
        currency: USD
        metered:
          meter: tokens
          pricing:
            model: per_unit
            per_unit:
              unit_amount: '0.01 USD'
`)

		// Next UsageRatingWorker run picks up the pre-ingested tokens events
		// because watermarks are tracked independently per (merchant_id, event_type)!
		runUsageRating(t, fleet, riverjobs.UsageRatingArgs{
			MerchantID: w.alpha.MerchantID().UUID(),
		})
		require.Equal(t, billedUsage{Requests: 3, Quantity: qty("101"), PeriodQuantity: qty("101")}, readUsage(t, w, w.alpha.MerchantID()))

		// QueryMeter still counts each tokens event exactly once (100 across 2 events).
		postMergedQ, err := w.alpha.Usage().QueryMeter(t.Context(), "tokens", billing.QueryMeterParams{
			CustomerID: &customer,
			From:       t0.Add(-time.Hour),
			To:         t0.Add(time.Hour),
			GroupBy:    []string{"customer_id"},
		})
		require.NoError(t, err)
		require.Len(t, postMergedQ.Data, 1)
		require.Equal(t, catalog.Decimal("100"), postMergedQ.Data[0].Value)
		require.Equal(t, int64(2), postMergedQ.Data[0].EventCount)

		// Period-end invoice bills exact $0.02 (1 api_call) + $1.00 (100 tokens) = $1.02.
		nextMonth(w)
		postDays(t, fleet)
		invoices := periodUsageInvoices(t, w.alpha, customer)
		require.Len(t, invoices, 1)
		require.Equal(t, catalog.Decimal("1.02"), invoices[0].Total)
		booksAudited(t, w)
	})

	t.Run("OR-J24-S265/erasure-scrubs-staged-backfills-and-keeps-the-preview-confirmable", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		ctx := t.Context()
		earlyInMonth(w)
		at := w.clock.Now()
		usageMeter(t, w.alpha, 1_000_000)
		customer := billing.CustomerID(uuid.New())
		require.NoError(t, w.alpha.Customers().Ensure(ctx, []billing.CustomerID{customer}))
		original := usageInput(customer, "original", 50)
		original.Timestamp = at
		require.Empty(t, createEvents(t, w.alpha, original).Refused)
		fleet := quietFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)

		preview := func(id string) *billing.UsageBackfill {
			t.Helper()
			late := usageInput(customer, id, 30)
			late.Timestamp = at.Add(time.Hour)
			late.Invoker = "personal-invoker"
			late.Properties["note"] = "personal-metadata"
			bad := usageInput(customer, id+"-refused", 1)
			bad.Timestamp = late.Timestamp
			bad.Properties["units"] = "personal-refusal-data"
			bf, err := w.alpha.Usage().CreateBackfill(ctx, billing.CreateUsageBackfillParams{
				Reason: "late usage", ClosedPeriodMode: billing.UsageBackfillClosedPeriodPreview,
				Events: []billing.UsageEvent{late, bad},
			})
			require.NoError(t, err)
			require.Equal(t, billing.UsageBackfillPendingConfirmation, bf.Status)
			require.Len(t, bf.Diffs, 1)
			require.Equal(t, decUSD(30_000_000), bf.Diffs[0].DiffAmount)
			require.Len(t, bf.Refused, 1)
			return bf
		}
		staged := func(bf *billing.UsageBackfill) string {
			t.Helper()
			var events string
			require.NoError(t, w.pool.QueryRow(ctx, "SELECT staged_events::text FROM "+
				pgx.Identifier{w.schema, "usage_backfill_diffs"}.Sanitize()+" WHERE merchant_id = $1 AND backfill_id = $2",
				w.alpha.MerchantID().UUID(), bf.ID.UUID()).Scan(&events))
			return events
		}
		discarded := preview("discarded")
		_, err := w.alpha.Usage().DiscardBackfill(ctx, discarded.ID, billing.DiscardUsageBackfillParams{Reason: "canceled preview"})
		require.NoError(t, err)
		pending := preview("pending")
		// Simulate a retained preview refusal with an event value in its diagnostic.
		_, err = w.pool.Exec(ctx, "UPDATE "+pgx.Identifier{w.schema, "usage_backfill_jobs"}.Sanitize()+
			" SET refused_details = jsonb_set(refused_details, '{0,error,message}', to_jsonb($3::text)) WHERE merchant_id = $1 AND id = $2",
			w.alpha.MerchantID().UUID(), discarded.ID.UUID(), "personal-refusal-data")
		require.NoError(t, err)
		for _, bf := range []*billing.UsageBackfill{discarded, pending} {
			require.Contains(t, staged(bf), "personal-metadata")
			require.Contains(t, staged(bf), "personal-invoker")
		}

		receipt, err := w.alpha.Customers().Delete(ctx, customer)
		require.NoError(t, err)
		require.Equal(t, billing.CustomerErasureCommitted, receipt.State)
		later := preview("after-erasure")
		for _, bf := range []*billing.UsageBackfill{discarded, pending, later} {
			evidence := staged(bf)
			require.NotContains(t, evidence, "personal-metadata")
			require.NotContains(t, evidence, "personal-invoker")
			var events []eventstore.UsageEvent
			require.NoError(t, json.Unmarshal([]byte(evidence), &events))
			require.Len(t, events, 1)
			require.Len(t, events[0].Charges, 1)
			require.Equal(t, qty("30"), events[0].Charges[0].Quantity)
			scrubbed, err := w.alpha.Usage().GetBackfill(ctx, bf.ID)
			require.NoError(t, err)
			require.Len(t, scrubbed.Refused, 1)
			require.Equal(t, bf.Refused[0].ID, scrubbed.Refused[0].ID)
			require.Equal(t, bf.Refused[0].Error.Code, scrubbed.Refused[0].Error.Code)
			require.Equal(t, string(scrubbed.Refused[0].Error.Code), scrubbed.Refused[0].Error.Message)
		}
		applied, err := w.alpha.Usage().ApplyBackfill(ctx, pending.ID, billing.ApplyUsageBackfillParams{
			ExpectedDiffDigest: *pending.DiffDigest,
		}, openrails.WithIdempotencyKey("confirm-scrubbed"))
		require.NoError(t, err)
		require.Equal(t, billing.UsageBackfillCompleted, applied.Status)
		invoice, err := w.alpha.Invoices().Get(ctx, *applied.Diffs[0].AdjustmentInvoiceID)
		require.NoError(t, err)
		require.Equal(t, decUSD(30_000_000), invoice.Total)
		var invoker, properties string
		require.NoError(t, w.deps.ClickHouse.QueryRow(ctx, "SELECT invoker, properties FROM `"+
			w.schema+"`.usage_events FINAL WHERE merchant_id = ? AND id = ?", w.alpha.MerchantID().UUID(), "pending").Scan(&invoker, &properties))
		require.Empty(t, invoker)
		require.NotContains(t, properties, "personal-metadata")
	})

	t.Run("OR-J07-S43/usage-erasure-waits-for-a-recorded-store-to-return", func(t *testing.T) {
		w := newWorld(t, func(w *world) { withoutEventStore(w) })
		ctx := t.Context()
		conn := criticalClickHouse(t, w.schema)
		restart := func(attached bool) {
			t.Helper()
			require.NoError(t, w.engine.Close(ctx))
			w.deps.ClickHouse = nil
			if attached {
				w.deps.ClickHouse = conn
			}
			var err error
			w.engine, err = embedded.New(ctx, w.cfg, w.deps)
			require.NoError(t, err)
			w.alpha, err = declaredMerchant(w.engine, "alpha")
			require.NoError(t, err)
		}
		jobs := func(fleet *river.Client[pgx.Tx]) []*rivertype.JobRow {
			t.Helper()
			result, err := fleet.JobList(ctx, river.NewJobListParams().Kinds(erasure.KindUsage))
			require.NoError(t, err)
			return result.Jobs
		}

		unused := billing.CustomerID(uuid.New())
		require.NoError(t, w.alpha.Customers().Ensure(ctx, []billing.CustomerID{unused}))
		_, err := w.alpha.Customers().Delete(ctx, unused)
		require.NoError(t, err)
		require.Empty(t, jobs(hostFleet(t, w)), "the deployment has never attached a store")

		restart(true)
		customer := billing.CustomerID(uuid.New())
		const key = "detached-store-key"
		_, err = w.alpha.Customers().Update(ctx, customer, billing.UpdateCustomerParams{Key: catalog.Value(key)})
		require.NoError(t, err)
		mid := w.alpha.MerchantID()
		ingested, err := w.alpha.Usage().IngestRaw(ctx, billing.IngestRawUsageParams{
			Events: []billing.RawUsageEvent{{ID: "before-detach", Source: "web", CustomerKey: key,
				EventType: "usage", Timestamp: w.clock.Now().Add(-time.Minute), Invoker: "private",
				Properties: billing.UsageProperties{"tokens": 1}}},
		})
		require.NoError(t, err)
		require.Equal(t, 1, ingested.Accepted)
		restart(false)
		receipt, err := w.alpha.Customers().Delete(ctx, customer)
		require.NoError(t, err)
		require.Equal(t, billing.CustomerErasureCommitted, receipt.State)
		detached := quietFleet(t, w)
		queued := jobs(detached)
		require.Len(t, queued, 1, "erasure records the scrub while the store is detached")
		jobID := queued[0].ID
		eventually(t, func() bool {
			job, err := detached.JobGet(ctx, jobID)
			require.NoError(t, err)
			return job.State == rivertype.JobStateScheduled
		}, 10*time.Second, 100*time.Millisecond, "the worker snoozes while detached")
		require.NoError(t, detached.Stop(ctx))

		restart(true)
		attached := quietFleet(t, w)
		w.clock.Advance(time.Hour)
		eventually(t, func() bool {
			job, err := attached.JobGet(ctx, jobID)
			require.NoError(t, err)
			return job.State == rivertype.JobStateCompleted
		}, 20*time.Second, 100*time.Millisecond, "the queued scrub completes after reattachment")
		var invoker, properties, customerKey string
		var erased uint8
		require.NoError(t, conn.QueryRow(ctx, "SELECT invoker, properties, customer_key, erased FROM `"+
			w.schema+"`.raw_usage_events FINAL WHERE merchant_id = ? AND id = ?", mid.UUID(), "before-detach").
			Scan(&invoker, &properties, &customerKey, &erased))
		require.Empty(t, invoker)
		require.Equal(t, "{}", properties)
		require.Empty(t, customerKey)
		require.Equal(t, uint8(1), erased)
	})

	t.Run("OR-J24-S264/queued-erasure-preserves-raw-events-for-a-reused-key", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		old, next := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		const key = "reusable"
		setKey := func(customer billing.CustomerID) {
			t.Helper()
			_, err := w.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{Key: catalog.Value(key)})
			require.NoError(t, err)
		}
		ingest := func(id string) {
			t.Helper()
			result, err := w.alpha.Usage().IngestRaw(t.Context(), billing.IngestRawUsageParams{
				Events: []billing.RawUsageEvent{{ID: id, Source: "web", CustomerKey: key, EventType: "usage",
					Timestamp: w.clock.Now().Add(-time.Minute), Invoker: id, Properties: billing.UsageProperties{"tokens": 1}}},
			})
			require.NoError(t, err)
			require.Equal(t, 1, result.Accepted)
		}
		setKey(old)
		ingest("old-owner")
		_, err := w.alpha.Customers().Delete(t.Context(), old)
		require.NoError(t, err)
		setKey(next)
		ingest("new-owner")

		quietFleet(t, w)
		read := func(id string) (key, invoker string, erased uint8) {
			t.Helper()
			require.NoError(t, w.deps.ClickHouse.QueryRow(t.Context(), "SELECT customer_key, invoker, erased FROM `"+
				w.schema+"`.raw_usage_events FINAL WHERE merchant_id = ? AND id = ?", w.alpha.MerchantID().UUID(), id).Scan(&key, &invoker, &erased))
			return
		}
		eventually(t, func() bool {
			_, _, erased := read("old-owner")
			return erased == 1
		}, 15*time.Second, 100*time.Millisecond, "the queued erasure runs")
		gotKey, invoker, erased := read("new-owner")
		require.Equal(t, key, gotKey)
		require.Equal(t, "new-owner", invoker)
		require.Zero(t, erased)
	})

	t.Run("pan-rejection-and-gdpr-erasure-scrubs-raw-usage-and-rating-failures", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		customer := billing.CustomerID(uuid.New())
		custKey := "gdpr-cust-key-1"

		// Create customer with customer_key.
		_, err := w.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{Key: catalog.Value(custKey)})
		require.NoError(t, err)

		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  tokens:
    event_type: gdpr_evt
    aggregation: sum
    value_property: tokens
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
		// Submit a batch containing: (1) PAN-bearing event (refused), (2) raw event
		// by customer_id with invoker + PII properties, (3) raw event by customer_key
		// missing value_property (will land in usage_rating_failures with customer_key).
		res, err := w.alpha.Usage().IngestRaw(t.Context(), billing.IngestRawUsageParams{
			Events: []billing.RawUsageEvent{
				{
					ID:         "pan-event",
					Source:     "web",
					CustomerID: customer,
					EventType:  "gdpr_evt",
					Timestamp:  t0,
					Properties: billing.UsageProperties{"card": "4242424242424242", "tokens": 10},
				},
				{
					ID:         "pii-by-id",
					Source:     "web",
					CustomerID: customer,
					EventType:  "gdpr_evt",
					Invoker:    "alice@example.com",
					Timestamp:  t0.Add(time.Second),
					Properties: billing.UsageProperties{"tokens": 15, "email": "alice@example.com"},
				},
				{
					ID:          "pii-by-key-fail",
					Source:      "web",
					CustomerKey: custKey,
					EventType:   "gdpr_evt",
					Invoker:     "alice-key@example.com",
					Timestamp:   t0.Add(2 * time.Second),
					Properties:  billing.UsageProperties{"note": "missing tokens", "email": "alice@example.com"},
				},
			},
		})
		require.NoError(t, err)
		require.Equal(t, 2, res.Accepted)
		require.Equal(t, 1, res.Refused)
		require.Len(t, res.Refusals, 1)
		require.Equal(t, 0, res.Refusals[0].Index)
		require.Equal(t, http.StatusBadRequest, res.Refusals[0].Status)
		require.Equal(t, billing.CodeInvalidParam, res.Refusals[0].Error.Code)

		fleet := quietFleet(t, w)
		runUsageRating(t, fleet, riverjobs.UsageRatingArgs{
			MerchantID: w.alpha.MerchantID().UUID(),
		})

		// Verify failure row currently holds customer_key before erasure.
		failEID := eventstore.EventID(w.alpha.MerchantID(), "web", "pii-by-key-fail")
		var beforeKey string
		err = w.pool.QueryRow(t.Context(),
			"SELECT customer_key FROM "+w.schema+".usage_rating_failures WHERE merchant_id = $1 AND event_id = $2",
			w.alpha.MerchantID().UUID(), failEID).Scan(&beforeKey)
		require.NoError(t, err)
		require.Equal(t, custKey, beforeKey)

		// Trigger GDPR customer erasure and wait for usage_erasure job if queued.
		_, err = w.alpha.Customers().Delete(t.Context(), customer)
		require.NoError(t, err)
		// Run any queued usage_erasure worker to completion.
		eventually(t, func() bool {
			var unErased uint64
			q := "SELECT count() FROM `" + w.schema + "`.raw_usage_events FINAL WHERE merchant_id = toUUID('" +
				w.alpha.MerchantID().String() + "') AND (invoker != '' OR properties != '{}' OR customer_key != '' OR erased = 0)"
			if err := w.deps.ClickHouse.QueryRow(t.Context(), q).Scan(&unErased); err != nil {
				return false
			}
			return unErased == 0
		}, 15*time.Second, 100*time.Millisecond, "raw_usage_events must be completely scrubbed by GDPR erasure")

		// Verify billing.usage_rating_failures.customer_key was scrubbed to ''.
		var afterKey string
		err = w.pool.QueryRow(t.Context(),
			"SELECT customer_key FROM "+w.schema+".usage_rating_failures WHERE merchant_id = $1 AND event_id = $2",
			w.alpha.MerchantID().UUID(), failEID).Scan(&afterKey)
		require.NoError(t, err)
		require.Equal(t, "", afterKey)

		// Verify raw_usage_events rows on disk have invoker='', properties='{}', customer_key='', erased=1.
		rows, err := w.deps.ClickHouse.Query(t.Context(),
			"SELECT invoker, properties, customer_key, erased FROM `"+w.schema+"`.raw_usage_events FINAL WHERE merchant_id = toUUID('"+w.alpha.MerchantID().String()+"')")
		require.NoError(t, err)
		defer rows.Close()
		rowCount := 0
		for rows.Next() {
			var inv, props, ckey string
			var erased uint8
			require.NoError(t, rows.Scan(&inv, &props, &ckey, &erased))
			require.Equal(t, "", inv)
			var parsed map[string]any
			require.NoError(t, json.Unmarshal([]byte(props), &parsed))
			require.Empty(t, parsed)
			require.Equal(t, "", ckey)
			require.Equal(t, uint8(1), erased)
			rowCount++
		}
		require.NoError(t, rows.Err())
		require.Equal(t, 2, rowCount)
		booksAudited(t, w)
	})
}
