//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/usagestreams"
	"github.com/open-rails/openrails/internal/retention"
)

// A usage event is its source and id, as Stripe's identifier and
// OpenMeter's id and source are: sent again, by the events route or a gate,
// it counts once while the store keeps raw events and is answered as its
// first copy was.

// createEvents sends a batch to the events route and requires the call to
// succeed.
func createEvents(t *testing.T, client *openrails.Client, events ...billing.UsageEvent) *billing.CreateUsageEventsResult {
	t.Helper()
	out, err := client.Usage().Create(t.Context(), billing.CreateUsageEventsParams{Events: events})
	require.NoError(t, err)
	return out
}

// postEvents sends a raw JSON body to the events route, as a host's own
// HTTP client would.
func postEvents(t *testing.T, client *openrails.Client, body string) *billing.CreateUsageEventsResult {
	t.Helper()
	var out billing.CreateUsageEventsResult
	require.NoError(t, internalengine.Send(t.Context(), client, "POST /v1/usage/events", nil, "", json.RawMessage(body), &out))
	return &out
}

// storedCopies is how many copies of the event id the store holds, every
// customer's.
func storedCopies(t *testing.T, w *world, id string) uint64 {
	t.Helper()
	return storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m} AND id = '"+id+"'")
}

// accountsOf counts the customer's customers and usage_accounts rows, and
// its queued postings: the usage accounts whose usage is due to post.
func accountsOf(t *testing.T, w *world, customer billing.CustomerID) (customers, accounts, postings int) {
	t.Helper()
	for table, n := range map[string]*int{"customers": &customers, "usage_accounts": &accounts} {
		column := "customer_id"
		if table == "customers" {
			column = "id"
		}
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, table}.Sanitize()+
			" WHERE merchant_id = $1 AND "+column+" = $2", w.alpha.MerchantID().UUID(), customer.UUID()).Scan(n))
	}
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "usage_accounts"}.Sanitize()+
		" WHERE merchant_id = $1 AND customer_id = $2 AND post_due_at IS NOT NULL", w.alpha.MerchantID().UUID(), customer.UUID()).Scan(&postings))
	return customers, accounts, postings
}

func TestUsageEvents(t *testing.T) {
	t.Run("OR-J24-S249/a-stored-event-with-a-slow-acknowledgment-returns-a-typed-retry", func(t *testing.T) {
		var conn *refusingInserts
		w := newWorld(t, calendarMonthsAtMonthEnd, refusable(&conn))
		usageMeter(t, w.alpha, 1_000_000)
		customer := billing.CustomerID(uuid.New())
		event := usageInput(customer, "slow-ack", 1)
		require.Empty(t, createEvents(t, w.alpha, usageInput(customer, "warm", 1)).Refused)
		req := billing.CreateUsageEventsParams{Events: []billing.UsageEvent{event}}

		conn.delayAck.Store(int64(6 * time.Second))
		var result billing.CreateUsageEventsResult
		err := internalengine.Send(t.Context(), w.alpha, "POST /v1/usage/events", nil, "", req, &result)
		requireUnavailable(t, err)
		require.EqualValues(t, 1, storedCopies(t, w, event.ID), "ClickHouse took the event before delaying its acknowledgment")

		storeAnswers(t, w)
		require.Empty(t, createEvents(t, w.alpha, event).Refused)
		require.EqualValues(t, 1, storedCopies(t, w, event.ID))
		fleet := quietFleet(t, w)
		nextDay(w)
		postDays(t, fleet)
		invoices := periodUsageInvoices(t, w.alpha, customer)
		require.Len(t, invoices, 1)
		require.EqualValues(t, 2_000_000, parseUSD(t, invoices[0].Total), "one dollar for each event, including the warm-up")
	})

	t.Run("OR-J24-S170/one-id-sent-twice-through-the-events-route-minutes-apart-counts-bills-and-takes-once", func(t *testing.T) {
		w, _ := exactlyOnceWorld(t, calendarMonths)
		customer := billing.CustomerID(uuid.New())
		event := usageInput(customer, "req-7f3a", 2)
		require.Empty(t, createEvents(t, w.alpha, event).Refused)
		balance(t, w.alpha, customer, -2, 2, 0)
		require.EqualValues(t, qty("2"), quotaUsed(t, w, customer))
		w.clock.Advance(5 * time.Minute)
		// The first send committed: its duplicate is answered as it was and
		// takes nothing of the metered entitlement again.
		require.Empty(t, createEvents(t, w.alpha, event).Refused, "the second copy is answered as the first was")
		require.EqualValues(t, 1, storedCopies(t, w, "req-7f3a"), "the store keeps one copy")
		balance(t, w.alpha, customer, -2, 2, 0)
		require.EqualValues(t, qty("2"), quotaUsed(t, w, customer), "the duplicate takes nothing again")

		fleet := quietFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 0, 2)
		require.EqualValues(t, 2, owed(t, w.alpha, customer), "it bills once")
	})

	t.Run("OR-J24-S171/a-retry-days-later-within-raw-retention-counts-once", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		event := walletInput(customer, "batch-row-1", 3)
		event.Timestamp = w.clock.Now()
		require.Empty(t, createEvents(t, w.alpha, event).Refused)
		// Its copy was taken 36 hours ago and its window has since rolled up.
		ageUsage(t, w, "id = 'batch-row-1'", 36*time.Hour)
		rollUp(t, w)
		w.clock.Advance(36 * time.Hour)
		require.Empty(t, createEvents(t, w.alpha, event).Refused)
		require.EqualValues(t, 1, storedCopies(t, w, "batch-row-1"))
		rollUp(t, w)
		require.Equal(t, billedUsage{Requests: 1, Quantity: qty("3"), PeriodQuantity: qty("3")}, readUsage(t, w, w.alpha.MerchantID()))
		walletBalance(t, w.alpha, customer, 700, 300, 1000)
	})

	t.Run("OR-J24-S154/one-id-through-a-gate-and-through-the-events-route-counts-once", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, gatePlan)
		customer := gateCustomer(t, a)
		client, _ := gateRemote(t, a)
		g := newGate(t, client, openrails.GateDeps{})
		// The gate captures request call-1: its event is call-1 from admit.
		_, err := admitCaptured(t.Context(), g, gateWork(customer, "call-1", 4))
		require.NoError(t, err)
		gateFlush(t, g)
		require.Equal(t, decQty(4*catalog.Unit), customerAllowance(t, a.alpha, customer, "weekly").Used)
		// The host's batch job reports the same call.
		out := createEvents(t, a.alpha, billing.UsageEvent{ID: "call-1", Source: "admit", CustomerID: customer, Invoker: customer.String(),
			EventType: "work", Currency: "USD", Properties: billing.UsageProperties{"units": 4}, Amount: ptr(decUSD(0))})
		require.Empty(t, out.Refused)
		require.EqualValues(t, 1, storedCopies(t, a.world, "call-1"))
		require.Equal(t, decQty(4*catalog.Unit), customerAllowance(t, a.alpha, customer, "weekly").Used, "it counts once")
		require.EqualValues(t, 1, readUsage(t, a.world, a.alpha.MerchantID()).Requests)
	})

	t.Run("OR-J24-S155/two-concurrent-requests-with-one-id-count-once", func(t *testing.T) {
		// Both calls look the id up before either commits, outside any
		// customer lock, so both store it: the store's reads, and the quota
		// derived from them, count the event once.
		w, _ := exactlyOnceWorld(t)
		holdMerges(t, w)
		customer, _ := fundedCustomer(t, w)
		event := usageInput(customer, "racing", 5)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			wg.Go(func() {
				_, errs[i] = w.alpha.Usage().Create(t.Context(), billing.CreateUsageEventsParams{Events: []billing.UsageEvent{event}})
			})
		}
		wg.Wait()
		require.NoError(t, errors.Join(errs...))
		require.EqualValues(t, 1, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}"))
		require.EqualValues(t, 1, readUsage(t, w, w.alpha.MerchantID()).Requests)
		balance(t, w.alpha, customer, -5, 5, 0)
		rollUp(t, w)
		// The compute quota counts the event's units once too.
		require.Equal(t, billedUsage{Requests: 1, Quantity: qty("5"), PeriodQuantity: qty("5"), Units: qty("5")}, readUsage(t, w, w.alpha.MerchantID()), "counted once in the rollups too")
		require.EqualValues(t, qty("5"), quotaUsed(t, w, customer), "the customer's quota is taken once")
	})

	t.Run("OR-J24-S156/an-event-with-no-id-is-stored-and-its-retry-counts-again", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		event := walletInput(customer, "", 1)
		event.Source = ""
		for range 2 {
			require.Empty(t, createEvents(t, w.alpha, event).Refused)
		}
		ids := storeRows(t, w, "SELECT id FROM {db}.usage_events FINAL WHERE merchant_id = {m} ORDER BY id")
		require.Len(t, ids, 2, "each send was given its own id")
		for _, id := range ids {
			parsed, err := uuid.Parse(id[0])
			require.NoError(t, err)
			require.EqualValues(t, 7, parsed.Version())
		}
		walletBalance(t, w.alpha, customer, 800, 200, 1000)
	})

	t.Run("OR-J24-S157/a-duplicate-of-a-refused-event-answers-the-same-refusal", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		late := walletInput(customer, "too-old", 1)
		late.Timestamp = w.clock.Now().Add(-retention.UsageIngestWindow - time.Hour)
		first := createEvents(t, w.alpha, late)
		refused := refusedAt(t, first.Refused, 0)
		require.Equal(t, "too-old", refused.ID)
		require.Equal(t, billing.CodeInvalidParam, refused.Error.Code)
		require.Equal(t, "events[0].timestamp", *refused.Error.Param)

		// Sent again, it is answered as its first copy was, now dated or not;
		// within one batch the first copy wins.
		dated := late
		dated.Timestamp = w.clock.Now()
		again := createEvents(t, w.alpha, walletInput(customer, "fine", 1), dated, dated)
		require.Len(t, again.Refused, 2)
		for i, r := range again.Refused {
			require.Equal(t, i+1, r.Index)
			require.Equal(t, refused.Status, r.Status)
			require.Equal(t, billing.CodeInvalidParam, r.Error.Code)
		}
		require.EqualValues(t, 1, storedCopies(t, w, "too-old"), "the refused copy is kept once")
		walletBalance(t, w.alpha, customer, 900, 100, 1000)
	})

	t.Run("OR-J24-S158/an-event-dated-five-days-back-through-the-events-route-counts-once", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		// Within raw retention less a day, so an earlier copy is still found.
		event := walletInput(customer, "backfill-5", 2)
		event.Timestamp = w.clock.Now().Add(-5 * 24 * time.Hour)
		for range 2 {
			require.Empty(t, createEvents(t, w.alpha, event).Refused)
		}
		rows := storeRows(t, w, "SELECT toString(occurred_at) FROM {db}.usage_events FINAL WHERE merchant_id = {m} AND id = 'backfill-5'")
		require.Len(t, rows, 1)
		at, err := time.Parse("2006-01-02 15:04:05.000000", rows[0][0])
		require.NoError(t, err)
		sameInstant(t, event.Timestamp.Truncate(time.Microsecond), at, "dated as sent")
		require.EqualValues(t, 1, readUsage(t, w, w.alpha.MerchantID()).Requests)
		walletBalance(t, w.alpha, customer, 800, 200, 1000)
	})

	t.Run("OR-J24-S159/a-gates-resend-past-raw-retention-less-a-day-is-refused-usage-expired", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, gatePlan)
		customer := gateCustomer(t, a)
		store, _ := usageStore(t, a.world)
		outbox := &memOutbox{items: map[billing.UsageEventRef]billing.OutboxItem{}}
		client, wire := gateRemote(t, a)
		g := newGate(t, client, openrails.GateDeps{Outbox: outbox})
		gateAdmit(t, g, gateWork(customer, "warm", 1)).Release(t.Context())
		gateFlush(t, g)
		// The gate records work it did before an outage as long as the store
		// keeps raw events: the process stops with it unsent.
		wire.down.Store(true)
		require.NoError(t, g.Record(t.Context(), billing.UsageEvent{ID: "old-work", CustomerID: customer, Invoker: customer.String(), Currency: "USD",
			EventType: "work", Properties: billing.UsageProperties{"units": 3}, Amount: ptr(decUSD(0)), Timestamp: a.clock.Now().Add(-store.EventsKept())}))
		stop, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		require.ErrorIs(t, g.Close(stop), openrails.ErrUnavailable)
		cancel()
		pending, err := outbox.Pending(t.Context())
		require.NoError(t, err)
		require.Len(t, pending, 1)
		stream := pending[0].SessionID
		storedAgo(t, a.world, stream, store.EventsKept())

		// A new process resends it on its stream, marked a resend: an earlier
		// copy may have been stored and dropped since, so it is refused.
		restartedClient, _ := gateRemote(t, a)
		newGate(t, restartedClient, openrails.GateDeps{Outbox: outbox})
		eventually(t, func() bool { return outbox.len() == 0 }, 10*time.Second, 50*time.Millisecond, "the refusal is acknowledged")
		require.Equal(t, [][]string{{"refused", "usage_expired"}},
			storeRows(t, a.world, "SELECT toString(outcome), toString(refusal) FROM {db}.usage_events WHERE merchant_id = {m} AND id = 'old-work'"))
		require.Equal(t, decQty(0), customerAllowance(t, a.alpha, customer, "weekly").Used, "it counts nowhere")
		openIncidentAbout(t, a.alpha, incidents.UsageBatchExpired, stream.String()+":old-work..old-work")
	})

	t.Run("OR-J24-S215/an-events-route-resend-past-raw-retention-less-a-day-is-refused-usage-expired-and-counts-once", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		store, _ := usageStore(t, w)
		// The store took req-1, dated eight days back, eight days ago: its
		// window rolled up and its raw copy expired since.
		event := walletInput(customer, "req-1", 3)
		event.Timestamp = w.clock.Now().Add(-store.EventsKept() - 24*time.Hour)
		oneUsage(t, w.alpha, event)
		ageUsage(t, w, "id = 'req-1'", 10*time.Minute)
		rollUp(t, w)
		ageUsage(t, w, "id = 'req-1'", store.EventsKept()+24*time.Hour)
		storeExec(t, w, "ALTER TABLE {db}.usage_events MATERIALIZE TTL SETTINGS mutations_sync = 2")
		require.Zero(t, storedCopies(t, w, "req-1"), "the raw copy expired")

		// Sent again on the events route, no copy is found: it is refused
		// alone, and the batch's other event is taken.
		out := createEvents(t, w.alpha, walletInput(customer, "req-2", 1), event)
		require.Len(t, out.Refused, 1)
		refused := refusedAt(t, out.Refused, 1)
		require.Equal(t, "req-1", refused.ID)
		require.Equal(t, http.StatusUnprocessableEntity, refused.Status)
		require.Equal(t, billing.CodeUsageExpired, refused.Error.Code)
		require.Equal(t, "events[1].timestamp", *refused.Error.Param)
		rollUp(t, w)
		require.Equal(t, billedUsage{Requests: 2, Quantity: 4 * catalog.Unit, PeriodQuantity: 4 * catalog.Unit}, readUsage(t, w, w.alpha.MerchantID()), "req-1 counts once")
		walletBalance(t, w.alpha, customer, 600, 400, 1000)
	})

	t.Run("OR-J24-S160/one-event-of-a-hundred-and-a-hundred-of-one-bill-the-same-on-a-sum-meter-and-count-one-and-a-hundred-on-a-count-meter", func(t *testing.T) {
		w := newWorld(t)
		aggregated, individual := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  tokens: {event_type: chat, aggregation: sum}
  requests: {event_type: chat, aggregation: count}
products:
  metered:
    display_name: Metered
    prices:
      tokens: {kind: metered, currency: USD, metered: {meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.000003 USD'}}}}
      requests: {kind: metered, currency: USD, metered: {meter: requests, pricing: {model: per_unit, per_unit: {unit_amount: '0.000001 USD'}}}}
`)
		// The aggregate's id is stable for its window, so its retry counts
		// once.
		window := chatEvent(aggregated, "gateway:tokens:2026-12-04T10", billing.UsageProperties{"value": 100})
		require.Empty(t, createEvents(t, w.alpha, window, window).Refused)
		each := make([]billing.UsageEvent, 100)
		for i := range each {
			each[i] = chatEvent(individual, fmt.Sprintf("request-%d", i), billing.UsageProperties{"value": 1})
		}
		require.Empty(t, createEvents(t, w.alpha, each...).Refused)
		// Tokens: 100 at 3 for each. Requests: one, against a hundred.
		balance(t, w.alpha, aggregated, -301, 301, 0)
		balance(t, w.alpha, individual, -400, 400, 0)
		byMeter := func(customer billing.CustomerID) map[string]int64 {
			t.Helper()
			now := w.clock.Now()
			report, err := invoke[*billing.Usage](t.Context(), w.alpha, "GetUsage", customer, billing.GetUsageParams{Currency: "USD", GroupBy: billing.UsageByMeter,
				From: now.Add(-time.Hour), To: now.Add(time.Hour)})
			require.NoError(t, err)
			out := map[string]int64{}
			for _, r := range report.Data {
				out[r.Key] = parseQty(t, *r.Quantity)
			}
			return out
		}
		same(t, map[string]int64{"tokens": qty("100"), "requests": qty("1")}, byMeter(aggregated))
		same(t, map[string]int64{"tokens": qty("100"), "requests": qty("100")}, byMeter(individual))
	})

	t.Run("OR-J24-S161/an-event-naming-its-customer-by-key-bills-that-customer", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		other, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		_, err := setKey(t, w.alpha, customer, catalog.Value("acct-42"))
		require.NoError(t, err)
		byKey := walletInput(billing.CustomerID{}, "keyed", 3)
		byKey.CustomerKey = "acct-42"
		unknown := walletInput(billing.CustomerID{}, "unknown", 1)
		unknown.CustomerKey = "acct-none"
		out := createEvents(t, w.alpha, byKey, unknown)
		require.Len(t, out.Refused, 1)
		refused := refusedAt(t, out.Refused, 1)
		require.Equal(t, http.StatusNotFound, refused.Status)
		require.Equal(t, billing.CodeResourceNotFound, refused.Error.Code)
		require.Equal(t, "events[1].customer_key", *refused.Error.Param)
		walletBalance(t, w.alpha, customer, 700, 300, 1000)
		walletBalance(t, w.alpha, other, 1000, 0, 1000)
	})

	t.Run("OR-J24-S162/a-stripe-shaped-and-an-openmeter-shaped-request-translated-price-as-their-meters-say", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		// A Stripe meter (value from payload.value) and an OpenMeter v3 meter
		// (value and dimension as JSONPath into data), each kept as it was.
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  llm-tokens: {event_type: llm_tokens, aggregation: sum}
  chat-tokens: {event_type: chat, aggregation: sum, value_property: $.tokens, dimensions: {model: $.model}}
products:
  metered:
    display_name: Metered
    prices:
      stripe: {kind: metered, currency: USD, metered: {meter: llm-tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.00001 USD'}}}}
      openmeter: {kind: metered, currency: USD, metered: {meter: chat-tokens, filter: {model: [gpt-x]}, pricing: {model: per_unit, per_unit: {unit_amount: '0.00001 USD'}}}}
`)
		at := w.clock.Now().UTC().Format(time.RFC3339)
		// Stripe's v2 stream event, renamed: identifier is id, event_name is
		// event_type, payload is properties with its customer taken out, and
		// the value stays a numeric string.
		stripe := fmt.Sprintf(`{"events":[{"id":"req_7f3a","event_type":"llm_tokens","timestamp":%q,"customer_id":%q,"properties":{"value":"12","model":"gpt-x"}}]}`, at, customer)
		require.Empty(t, postEvents(t, w.alpha, stripe).Refused)
		balance(t, w.alpha, customer, -120, 120, 0)
		// OpenMeter's CloudEvent, renamed: type is event_type, subject is
		// customer_id, time is timestamp, data is properties; id and source
		// stay, and sent again it counts once.
		openmeter := fmt.Sprintf(`{"events":[{"id":"req_7f3a","source":"api-gateway","event_type":"chat","timestamp":%q,"customer_id":%q,"properties":{"tokens":30,"model":"gpt-x"}}]}`, at, customer)
		for range 2 {
			require.Empty(t, postEvents(t, w.alpha, openmeter).Refused)
		}
		balance(t, w.alpha, customer, -420, 420, 0)
		// The same id from another source is another event.
		require.EqualValues(t, 2, storedCopies(t, w, "req_7f3a"))
	})

	t.Run("OR-J24-S163/a-resend-after-a-lost-answer-takes-an-allowance-once", func(t *testing.T) {
		// The allowance is derived from the stored events, which hold one copy
		// of each: the resend takes the allowance once.
		lostAnswer := func(t *testing.T, path string) {
			w, _ := exactlyOnceWorld(t, calendarMonths)
			customer, _ := fundedCustomer(t, w)
			stream := newStream()
			events := []billing.UsageEvent{usageInput(customer, "used-"+path, 5)}
			send := func(resend bool) error {
				if path == "events-route" {
					_, err := w.alpha.Usage().Create(t.Context(), billing.CreateUsageEventsParams{Events: events})
					return err
				}
				_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{SessionID: stream, Events: events, Resend: resend})
				return err
			}
			// The first attempt commits and its answer is lost.
			var lost sync.Once
			t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
				if site.Point == failpoint.Committed && (site.Kind == usagestreams.FailpointKind || site.Kind == usagestreams.EventsFailpointKind) {
					var err error
					lost.Do(func() { err = errors.New("the answer is lost after the commit") })
					return err
				}
				return nil
			}))
			require.Error(t, send(false))
			require.EqualValues(t, qty("5"), quotaUsed(t, w, customer))
			dollars(t, w.alpha, customer, 5, 0)
			require.NoError(t, send(true))
			require.EqualValues(t, qty("5"), quotaUsed(t, w, customer), "the customer's quota is taken once")
			dollars(t, w.alpha, customer, 5, 0)
			fleet := quietFleet(t, w)
			nextMonth(w)
			postDays(t, fleet)
			dollars(t, w.alpha, customer, 0, 5)
		}
		t.Run("gate-sync", func(t *testing.T) { lostAnswer(t, "gate-sync") })
		t.Run("events-route", func(t *testing.T) { lostAnswer(t, "events-route") })
	})

	t.Run("OR-J24-S164/a-batchs-statements-do-not-grow-with-its-events-and-carry-none-of-them", func(t *testing.T) {
		counter := &statementCounter{}
		w := newWorld(t, traced(t, counter))
		usageMeter(t, w.alpha, 1)
		customers := make([]billing.CustomerID, billing.MaxUsageEvents/2)
		warm := make([]billing.UsageEvent, len(customers))
		for i := range customers {
			customers[i] = billing.CustomerID(uuid.New())
			warm[i] = usageInput(customers[i], "first-use-"+strconv.Itoa(i), 1)
		}
		for first := 0; first < len(warm); first += 1000 {
			require.Empty(t, createEvents(t, w.alpha, warm[first:first+1000]...).Refused)
		}
		marker := "payload-" + uuid.NewString()[:8]
		counter.marker.Store(&marker)
		count := func(events []billing.UsageEvent) map[string]int {
			t.Helper()
			id := uuid.NewString()
			counter.mu.Lock()
			counter.ran, counter.carried = map[string]int{}, map[string]bool{}
			counter.mu.Unlock()
			counter.request.Store(&id)
			defer counter.request.Store(nil)
			body, err := json.Marshal(billing.CreateUsageEventsParams{Events: events})
			require.NoError(t, err)
			var out billing.CreateUsageEventsResult
			header := http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {id}}
			require.NoError(t, internalengine.Stream(t.Context(), w.alpha, http.MethodPost, "/v1/usage/events", strings.NewReader(string(body)), header, func(resp *http.Response) error {
				return json.NewDecoder(resp.Body).Decode(&out)
			}))
			require.Empty(t, out.Refused)
			counter.mu.Lock()
			defer counter.mu.Unlock()
			require.NotEmpty(t, counter.ran)
			require.Empty(t, counter.carried, "no statement carries an event's payload")
			ran := map[string]int{}
			for k, v := range counter.ran {
				ran[k] = v
			}
			return ran
		}
		few, many := make([]billing.UsageEvent, 10), make([]billing.UsageEvent, billing.MaxUsageEvents)
		for i := range many {
			many[i] = usageInput(customers[i/2], marker+"-"+strconv.Itoa(i), 1)
			many[i].Properties["note"] = marker
		}
		// Its own ids: a copy many sends again would take the stored-copy path.
		copy(few, many)
		for i := range few {
			few[i].ID += "-few"
		}
		require.Empty(t, statementsDiff(count(few), count(many)), "ten events of five customers and ten thousand of five thousand run the same statements")
	})

	t.Run("OR-J24-S165/the-events-route-stores-nothing-while-the-event-store-is-down", func(t *testing.T) {
		var conn *downConn
		w := newWorld(t, func(w *world) {
			conn = &downConn{Conn: w.deps.ClickHouse}
			w.deps.ClickHouse = conn
		})
		walletMeter(t, w.alpha, 1)
		known, _ := fundedCustomer(t, w)
		customer := billing.CustomerID(uuid.New())
		// A read that fails marks the store down.
		conn.down.Store(true)
		now := w.clock.Now()
		_, err := invoke[*billing.Usage](t.Context(), w.alpha, "GetUsage", known, billing.GetUsageParams{Currency: "USD", From: now.Add(-time.Hour), To: now.Add(time.Hour)})
		require.Error(t, err)
		store, _ := usageStore(t, w)
		require.Error(t, store.Availability())
		_, err = w.alpha.Usage().Create(t.Context(), billing.CreateUsageEventsParams{Events: []billing.UsageEvent{walletInput(customer, "while-down", 1)}})
		requireUnavailable(t, err)
		conn.down.Store(false)
		storeAnswers(t, w)
		require.Zero(t, storedCopies(t, w, "while-down"), "nothing was stored")
		customers, accounts, postings := accountsOf(t, w, customer)
		require.Zero(t, customers+accounts+postings, "nothing was opened")
	})

	t.Run("OR-J24-S166/a-refused-event-opens-no-customer-account-or-posting", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 1)
		refusals := map[string]func(*billing.UsageEvent){
			"no-event-type":   func(e *billing.UsageEvent) { e.EventType = "" },
			"long-event-type": func(e *billing.UsageEvent) { e.EventType = strings.Repeat("e", 256) },
			"negative-amount": func(e *billing.UsageEvent) { e.Amount = ptr(decUSD(-1)) },
			"long-invoker":    func(e *billing.UsageEvent) { e.Invoker = strings.Repeat("i", 256) },
			"array-property":  func(e *billing.UsageEvent) { e.Properties["tags"] = []any{"a"} },
			"too-many-props": func(e *billing.UsageEvent) {
				e.Properties["note"] = strings.Repeat("a", billing.MaxUsagePropertiesBytes)
			},
			"outside-the-window": func(e *billing.UsageEvent) { e.Timestamp = w.clock.Now().Add(-retention.UsageIngestWindow - time.Hour) },
		}
		for _, route := range []string{"sync", "events-route"} {
			var events []billing.UsageEvent
			var refused []billing.CustomerID
			for name, refuse := range refusals {
				customer := billing.CustomerID(uuid.New())
				e := usageInput(customer, route+"-"+name, 1)
				refuse(&e)
				events, refused = append(events, e), append(refused, customer)
			}
			taken := billing.CustomerID(uuid.New())
			events = append(events, usageInput(taken, route+"-taken", 1))
			var out []billing.UsageEventRefusal
			if route == "sync" {
				out = syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: newStream(), Events: events}).Refused
			} else {
				out = createEvents(t, w.alpha, events...).Refused
			}
			require.Len(t, out, len(refusals), route)
			for i, customer := range refused {
				customers, accounts, postings := accountsOf(t, w, customer)
				require.Zero(t, customers+accounts+postings, "%s: %s opened rows", route, events[i].ID)
			}
			customers, accounts, postings := accountsOf(t, w, taken)
			require.Equal(t, [3]int{1, 1, 1}, [3]int{customers, accounts, postings}, "%s: the taken event's customer, account and queued posting", route)
		}
	})

	t.Run("OR-J24-S167/a-resend-by-key-after-the-key-moved-counts-once-on-the-first-copys-customer", func(t *testing.T) {
		w, _ := exactlyOnceWorld(t)
		first, _ := fundedCustomer(t, w)
		second, _ := fundedCustomer(t, w)
		_, err := setKey(t, w.alpha, first, catalog.Value("acct-moving"))
		require.NoError(t, err)
		event := usageInput(billing.CustomerID{}, "keyed-work", 4)
		event.CustomerKey = "acct-moving"
		stream := newStream()
		// The store takes the attempt and its commit fails.
		failAfterStore(t, stream)
		_, err = invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{SessionID: stream, Events: []billing.UsageEvent{event}})
		require.Error(t, err)
		// The key moves before the gate resends.
		_, err = setKey(t, w.alpha, first, catalog.Null[string]())
		require.NoError(t, err)
		_, err = setKey(t, w.alpha, second, catalog.Value("acct-moving"))
		require.NoError(t, err)
		resendUsage(t, w.alpha, stream, event)
		require.EqualValues(t, 1, readUsage(t, w, w.alpha.MerchantID()).Requests, "the resend counts nothing again")
		balance(t, w.alpha, first, -4, 4, 0)
		balance(t, w.alpha, second, 0, 0, 0)
	})

	t.Run("OR-J24-S168/a-jsonpath-value-and-dimension-count-through-an-allowance-a-strict-admission-and-a-gate", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, `schema_version: 1
meters:
  tokens: {event_type: chat, aggregation: sum, value_property: $.usage.tokens, dimensions: {model: $.meta.model}}
  votes: {event_type: vote, aggregation: sum, value_property: $.cost.votes}
allowances:
  daily-tokens: {meter: tokens, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: "1 day"}}
  weekly-votes: {meter: votes, amount: "0", levels: [{entitlement: plan, amount: "10"}], usage_period: {interval: "1 week"}}
products:
  plan: {display_name: Plan, entitlements: [plan]}
  metered:
    display_name: Metered
    prices:
      tokens: {kind: metered, currency: USD, metered: {meter: tokens, filter: {model: [gpt-x]}, pricing: {model: per_unit, per_unit: {unit_amount: '0.000001 USD'}}}}
`)
		customer := clearCustomer(t, a.clock.Now(), time.Hour, "1 day", "1 week")
		onCredit(t, a.alpha, customer)
		grantAllowanceProduct(t, a.alpha, customer, "plan", 48)
		chat := func(model string, tokens int64) billing.UsageProperties {
			return billing.UsageProperties{"usage": map[string]any{"tokens": tokens}, "meta": map[string]any{"model": model}}
		}
		client, _ := gateRemote(t, a)
		g := newGate(t, client, openrails.GateDeps{})
		// The gate costs and counts the nested value; the price's filter reads
		// the nested dimension.
		for i, model := range []string{"gpt-x", "gpt-y"} {
			p := billing.AdmitParams{RequestID: "chat-" + model, CustomerID: customer, Invoker: customer.String(), Currency: "USD",
				Usage: &billing.UsageEstimate{EventType: "chat", Properties: chat(model, int64(30-10*i))}}
			ticket := gateAdmit(t, g, p)
			require.NoError(t, ticket.Capture(t.Context(), nil))
		}
		gateFlush(t, g)
		require.Equal(t, decQty(50*catalog.Unit), customerAllowance(t, a.alpha, customer, "daily-tokens").Used)
		balance(t, a.alpha, customer, -30, 30, 0)
		// The events route counts the same reading toward the allowance.
		require.Empty(t, createEvents(t, a.alpha, billing.UsageEvent{ID: "batch-chat", CustomerID: customer, Currency: "USD", EventType: "chat", Properties: chat("gpt-y", 5)}).Refused)
		require.Equal(t, decQty(55*catalog.Unit), customerAllowance(t, a.alpha, customer, "daily-tokens").Used)
		// A strict admission takes the nested value from its allowance.
		vote := gateAdmit(t, g, billing.AdmitParams{RequestID: "vote-1", CustomerID: customer, Invoker: customer.String(), Currency: "USD", Strict: true,
			Usage: &billing.UsageEstimate{EventType: "vote", Properties: billing.UsageProperties{"cost": map[string]any{"votes": 4}}}})
		require.NoError(t, vote.Capture(t.Context(), nil))
		require.Equal(t, decQty(4*catalog.Unit), customerAllowance(t, a.alpha, customer, "weekly-votes").Used)
	})

	t.Run("OR-J24-S185/a-gates-first-send-retried-with-the-same-id-takes-an-allowance-once", func(t *testing.T) {
		// Record returned nil, so the host records the event again under its
		// id; the gate sends it as a first send, which looks no id up. The
		// store counts each event once, and the allowance is derived from it.
		w, _ := exactlyOnceWorld(t, calendarMonths)
		customer, _ := fundedCustomer(t, w)
		g := newGate(t, w.alpha, openrails.GateDeps{})
		used := usageInput(customer, "retried-work", 5)
		for range 2 {
			require.NoError(t, g.Record(t.Context(), used))
			flush, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			require.NoError(t, g.Flush(flush))
			cancel()
		}
		require.EqualValues(t, 1, readUsage(t, w, w.alpha.MerchantID()).Requests, "the event counts once")
		require.EqualValues(t, qty("5"), quotaUsed(t, w, customer), "the customer's quota is taken once")
		dollars(t, w.alpha, customer, 5, 0)
		fleet := quietFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 0, 5)
	})

	t.Run("OR-J24-S232/usage-the-store-took-counts-in-rate-allowances-once-whether-its-commit-failed-or-its-answer-was-lost", func(t *testing.T) {
		// Rate allowances count in the admission store, not the event store:
		// what the store took counts once, and the resend that finds its copy
		// counts nothing again.
		counted := func(t *testing.T, kind string) {
			w := newWorld(t)
			applyAllowances(t, w.alpha, `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
allowances:
  rolling: {meter: work, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: "1 hour", kind: rolling}}
  rate: {meter: work, amount: "0", levels: [{entitlement: plan, amount: "600"}], usage_period: {interval: "10 minutes", kind: rate}}
products:
  plan: {display_name: Plan, entitlements: [plan]}
`)
			customer := billing.CustomerID(uuid.New())
			grantAllowanceProduct(t, w.alpha, customer, "plan", 24*90)
			stream := newStream()
			send := func(events []billing.UsageEvent, resend bool) error {
				if kind == usagestreams.EventsFailpointKind {
					_, err := w.alpha.Usage().Create(t.Context(), billing.CreateUsageEventsParams{Events: events})
					return err
				}
				_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{SessionID: stream, Events: events, Resend: resend})
				return err
			}
			used := func(units int64, why string) {
				t.Helper()
				for _, key := range []string{"rolling", "rate"} {
					require.Equal(t, decQty(units*catalog.Unit), customerAllowance(t, w.alpha, customer, key).Used, "%s: %s", key, why)
				}
			}
			// The first attempt's commit fails after the store took it; the
			// second commits and its answer is lost.
			for i, point := range []failpoint.Point{failpoint.AfterStore, failpoint.Committed} {
				var stop sync.Once
				t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
					var err error
					if site.Point == point && site.Kind == kind {
						stop.Do(func() { err = errors.New("the attempt stops at " + string(point)) })
					}
					return err
				}))
				events := []billing.UsageEvent{workReport(customer, string(point), 10)}
				require.Error(t, send(events, false))
				used(int64(10*(i+1)), "the store took the attempt")
				require.NoError(t, send(events, true))
				used(int64(10*(i+1)), "its resend counts nothing again")
			}
		}
		t.Run("gate-sync", func(t *testing.T) { counted(t, usagestreams.FailpointKind) })
		t.Run("events-route", func(t *testing.T) { counted(t, usagestreams.EventsFailpointKind) })
	})

	t.Run("OR-J24-S186/an-event-that-does-not-decode-is-refused-alone-not-its-batch", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		good := func(id string) string {
			return fmt.Sprintf(`{"id":%q,"customer_id":%q,"event_type":"compute","currency":%q,"properties":{"units":1}}`, id, customer, walletUnit)
		}
		events := strings.Join([]string{
			good("%s-good"),
			`{"id":"%s-bad-customer","customer_id":"not-a-customer","event_type":"compute","properties":{"units":1}}`,
			fmt.Sprintf(`{"id":"%%s-bad-time","customer_id":%q,"event_type":"compute","timestamp":"yesterday","properties":{"units":1}}`, customer),
			fmt.Sprintf(`{"id":"%%s-bad-type","customer_id":%q,"event_type":5,"properties":{"units":1}}`, customer),
			fmt.Sprintf(`{"id":"%%s-unknown","customer_id":%q,"event_type":"compute","colour":"red","properties":{"units":1}}`, customer),
		}, ",")
		check := func(route string, refused []billing.UsageEventRefusal) {
			t.Helper()
			require.Len(t, refused, 4, route)
			for i, want := range []struct {
				id    string
				code  billing.ErrorCode
				param string
			}{
				{"bad-customer", billing.CodeInvalidParam, "events[1]"},
				{"bad-time", billing.CodeInvalidParam, "events[2]"},
				{"bad-type", billing.CodeInvalidParam, "events[3].event_type"},
				{"unknown", billing.CodeUnknownField, "events[4].colour"},
			} {
				r := refusedAt(t, refused, i+1)
				require.Equal(t, route+"-"+want.id, r.ID, route)
				require.Equal(t, want.code, r.Error.Code, "%s %s", route, want.id)
				require.Equal(t, want.param, *r.Error.Param, "%s %s", route, want.id)
			}
		}
		check("events", postEvents(t, w.alpha, `{"events":[`+strings.ReplaceAll(events, "%s", "events")+`]}`).Refused)
		var synced billing.SyncUsageResult
		require.NoError(t, internalengine.Send(t.Context(), w.alpha, "POST /v1/usage/sync", nil, "",
			json.RawMessage(fmt.Sprintf(`{"session_id":%q,"events":[%s]}`, newStream(), strings.ReplaceAll(events, "%s", "sync"))), &synced))
		check("sync", synced.Refused)
		// Each good event is taken; the refused are stored refused.
		walletBalance(t, w.alpha, customer, 800, 200, 1000)
		require.EqualValues(t, 8, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m} AND outcome = 'refused'"))
	})

	t.Run("OR-J24-S169/a-meters-group-by-is-refused-naming-dimensions", func(t *testing.T) {
		w := newWorld(t)
		document := "schema_version: 1\nmeters:\n  tokens: {event_type: chat, aggregation: sum, group_by: [model]}\n"
		// A document is parsed so wherever it is applied from: a host's
		// command, the CLI or the catalog route.
		_, err := catalog.ParseApplicationYAML([]byte(document))
		require.ErrorContains(t, err, `field "group_by" was renamed "dimensions"`)
		_, err = catalog.ParseApplicationYAML([]byte(strings.Replace(document, "group_by: [model]", "dimensions: {model: model}", 1)))
		require.NoError(t, err)
		require.Empty(t, applyAllowances(t, w.alpha, strings.Replace(document, "group_by: [model]", "dimensions: {model: model}", 1)).Failed)
	})
}
