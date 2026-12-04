//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/stretchr/testify/require"
)

// votesCatalog is a weekly vote every customer gets, ten at premium's level,
// and translation requests premium's level alone gives: allowances on
// meters no price prices.
const votesCatalog = `schema_version: 1
meters:
  translation-votes: {event_type: translation-vote, aggregation: count}
  translation-requests: {event_type: translation-request, aggregation: count}
allowances:
  votes: {meter: translation-votes, usage_period: {interval: "1 week"}, amount: "1", levels: [{entitlement: premium, amount: "10"}]}
  requests: {meter: translation-requests, usage_period: {interval: "1 week"}, amount: "0", levels: [{entitlement: premium, amount: "4"}]}
products:
  premium: {display_name: Premium, entitlements: [premium]}
`

// strict is a strict admission of one event of eventType for customer,
// requested as key.
func strict(customer billing.CustomerID, key, eventType string) billing.AdmitParams {
	return billing.AdmitParams{RequestID: key, CustomerID: customer, Strict: true, Usage: &billing.UsageEstimate{EventType: eventType}}
}

// vote consumes one vote of customer's under key.
func vote(t *testing.T, client *openrails.Client, customer billing.CustomerID, key string) *billing.Consumption {
	t.Helper()
	out, err := invoke[*billing.Consumption](t.Context(), client, "Consume", key, strict(customer, key, "translation-vote"))
	require.NoError(t, err)
	require.Equal(t, customer, out.CustomerID)
	require.Equal(t, map[string]int64{"translation-votes": catalog.Unit}, out.Units, "a vote takes one unit of the meter reading it, in micro-units")
	return out
}

// voteLine is the customer's one line on the votes meter.
func voteLine(t *testing.T, client *openrails.Client, customer billing.CustomerID) billing.CustomerAllowance {
	t.Helper()
	var out []billing.CustomerAllowance
	for _, line := range mustAllowances(t, client, customer) {
		if line.Meter == "translation-votes" {
			out = append(out, line)
		}
	}
	require.Len(t, out, 1, "one line per meter and window")
	return out[0]
}

// allowanceRow is a stored allowance grant: what it held at its window's
// start less exact consumptions; the event store's usage of the window is
// not in it.
type allowanceRow struct {
	Meter, Allowance string
	Remaining        int64
	WindowStartsAt   time.Time
}

// allowanceRows are the customer's stored allowance grants, by meter: what
// PostgreSQL keeps, which no read of the API shows.
func allowanceRows(t *testing.T, w *world, customer billing.CustomerID) []allowanceRow {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT meter_key, allowance_key, remaining, window_starts_at FROM "+pgx.Identifier{w.schema, "allowance_balances"}.Sanitize()+
		" WHERE merchant_id = $1 AND customer_id = $2 ORDER BY meter_key", w.alpha.MerchantID().UUID(), customer.UUID())
	require.NoError(t, err)
	defer rows.Close()
	out := []allowanceRow{}
	for rows.Next() {
		var r allowanceRow
		require.NoError(t, rows.Scan(&r.Meter, &r.Allowance, &r.Remaining, &r.WindowStartsAt))
		r.WindowStartsAt = r.WindowStartsAt.UTC()
		out = append(out, r)
	}
	require.NoError(t, rows.Err())
	return out
}

// reversalUnits are what a consumption's reversal gave back of each meter.
func reversalUnits(t *testing.T, w *world, id billing.ConsumptionID) map[string]int64 {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT meter_key, units FROM "+pgx.Identifier{w.schema, "allowance_log"}.Sanitize()+
		" WHERE merchant_id = $1 AND id = $2 AND type = 'reversal'", w.alpha.MerchantID().UUID(), id.UUID())
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var meter string
		var units int64
		require.NoError(t, rows.Scan(&meter, &units))
		out[meter] = units
	}
	require.NoError(t, rows.Err())
	return out
}

// aiPlans meter AI requests for one weekly allowance whose levels the
// plans' entitlements reach, the later winning: premium resets to ten, basic
// rolls over ten a week up to thirty, pro resets to twenty, and proroll
// rolls over twenty up to sixty. No plan, none.
const aiPlans = `schema_version: 1
meters:
  ai-requests: {event_type: ai-request, aggregation: count}
allowances:
  ai:
    meter: ai-requests
    usage_period: {interval: "1 week"}
    amount: "0"
    levels:
      - {entitlement: premium, amount: "10"}
      - {entitlement: basic, amount: "10", max_rollover_amount: "20"}
      - {entitlement: pro, amount: "20"}
      - {entitlement: proroll, amount: "20", max_rollover_amount: "40"}
products:
  basic: {display_name: Basic, entitlements: [basic]}
  premium: {display_name: Premium, entitlements: [premium]}
  pro: {display_name: Pro, entitlements: [pro]}
  proroll: {display_name: Pro rollover, entitlements: [proroll]}
`

// aiLine is the customer's one line on AI requests.
func aiLine(t *testing.T, client *openrails.Client, customer billing.CustomerID) billing.CustomerAllowance {
	t.Helper()
	lines := mustAllowances(t, client, customer)
	require.Len(t, lines, 1)
	return lines[0]
}

// aiSpend consumes n AI requests of the customer's, each refused nothing.
func aiSpend(t *testing.T, client *openrails.Client, customer billing.CustomerID, key string, n int) {
	t.Helper()
	for i := range n {
		k := fmt.Sprintf("%s-%d", key, i)
		out, err := invoke[*billing.Consumption](t.Context(), client, "Consume", k, strict(customer, k, "ai-request"))
		require.NoError(t, err)
		require.Nil(t, out.Refusal, k)
	}
}

// mondayAfter is the UTC Monday midnight after at.
func mondayAfter(at time.Time) time.Time {
	day := at.UTC().Truncate(24 * time.Hour)
	return day.AddDate(0, 0, 7-(int(day.Weekday())+6)%7)
}

func TestAllowances(t *testing.T) {
	t.Run("OR-J23-S60/every-customer-gets-the-base-amount-and-a-second-vote-is-refused-until-monday", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alphaRemote, votesCatalog)
		// A customer OpenRails has never seen gets the base amount.
		customer := billing.CustomerID(uuid.New())
		line := voteLine(t, a.alphaRemote, customer)
		reset := mondayAfter(a.clock.Now())
		same(t, billing.CustomerAllowance{CustomerID: customer, Allowance: "votes", Meter: "translation-votes", Unit: "translation_votes",
			Capacity: catalog.Unit, Remaining: catalog.Unit, WindowStartsAt: ptr(reset.AddDate(0, 0, -7)), ResetsAt: ptr(reset)}, line)

		first := vote(t, a.alphaRemote, customer, "vote-1")
		require.Nil(t, first.Refusal)
		require.False(t, first.ID.IsZero())
		require.NotNil(t, first.ConsumedAt)
		require.Len(t, first.Allowances, 1)
		require.EqualValues(t, catalog.Unit, first.Allowances[0].Used)
		require.Zero(t, first.Allowances[0].Remaining)

		second := vote(t, a.alphaRemote, customer, "vote-2")
		require.NotNil(t, second.Refusal, "the second vote of the week")
		require.Equal(t, billing.DenyAllowanceExhausted, second.Refusal.DenyCode)
		require.Equal(t, ptr("votes"), second.Refusal.Allowance)
		same(t, ptr(reset), second.Refusal.ResetsAt)
		require.NotNil(t, second.Refusal.RetryAfterSeconds)
		require.Positive(t, *second.Refusal.RetryAfterSeconds)
		require.True(t, second.ID.IsZero(), "a refusal records nothing")
		require.Nil(t, second.ConsumedAt)
		require.EqualValues(t, catalog.Unit, voteLine(t, a.alphaRemote, customer).Used, "a refusal takes nothing")

		// Premium's level alone gives translation requests: a base of 0
		// refuses them.
		requests, err := invoke[*billing.Consumption](t.Context(), a.alphaRemote, "Consume", "request-1", strict(customer, "request-1", "translation-request"))
		require.NoError(t, err)
		require.Equal(t, billing.DenyAllowanceNotGranted, requests.Refusal.DenyCode)
		require.Equal(t, ptr("requests"), requests.Refusal.Allowance)
		require.Nil(t, requests.Refusal.ResetsAt, "a reset gives none either")
		require.Len(t, requests.Allowances, 1)
		require.Zero(t, requests.Allowances[0].Capacity)

		// The signed-in customer reads its own line.
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		status, raw := a.request(t, http.MethodGet, "/v1/me/allowances", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Contains(t, string(raw), `"allowance":"votes"`)
		require.Contains(t, string(raw), `"meter":"translation-votes"`)
		require.Equal(t, "votes", voteLine(t, a.alphaRemote, alice).Allowance)
	})

	t.Run("OR-J23-S61/a-products-level-raises-the-base-and-both-read-one-used-count", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, votesCatalog)
		customer := billing.CustomerID(uuid.New())
		require.Nil(t, vote(t, w.alpha, customer, "free-vote").Refusal)
		grant := grantAllowanceProduct(t, w.alpha, customer, "premium", 24*30)
		lines := mustAllowances(t, w.alpha, customer)
		require.Equal(t, []string{"requests", "votes"}, allowanceKeys(lines), "premium's level gives requests and raises votes")
		premium := voteLine(t, w.alpha, customer)
		require.EqualValues(t, 10*catalog.Unit, premium.Capacity)
		require.EqualValues(t, catalog.Unit, premium.Used, "the vote cast before the upgrade counts")
		require.EqualValues(t, 9*catalog.Unit, premium.Remaining)
		for i := range 9 {
			out := vote(t, w.alpha, customer, fmt.Sprintf("premium-vote-%d", i))
			require.Nil(t, out.Refusal, "vote %d", i)
		}
		require.Equal(t, ptr("votes"), vote(t, w.alpha, customer, "eleventh").Refusal.Allowance)

		// Losing premium reads the same week's count against the base.
		require.NoError(t, w.alpha.Access().Revoke(t.Context(), grant.ID, billing.RevokeProductAccessParams{Reason: "plan ended"}))
		require.Equal(t, []string{"requests", "votes"}, allowanceKeys(mustAllowances(t, w.alpha, customer)))
		require.Zero(t, customerAllowance(t, w.alpha, customer, "requests").Capacity, "requests are back at the base's 0")
		free := voteLine(t, w.alpha, customer)
		require.EqualValues(t, catalog.Unit, free.Capacity)
		require.EqualValues(t, 10*catalog.Unit, free.Used)
		require.EqualValues(t, -9*catalog.Unit, free.Remaining)
		require.Equal(t, billing.DenyAllowanceExhausted, vote(t, w.alpha, customer, "after-downgrade").Refusal.DenyCode)

		// A base raised mid-week reads what the week used: the larger amount
		// gives its difference, not its whole.
		prior, err := invoke[*billing.Allowance](t.Context(), w.alpha, "GetAllowance", "votes")
		require.NoError(t, err)
		_, err = invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "votes", billing.SetAllowanceParams{Meter: "translation-votes", Amount: "12",
			Levels: prior.Levels, UsagePeriod: prior.UsagePeriod, ExpectedRevision: &prior.Revision})
		require.NoError(t, err)
		gift := voteLine(t, w.alpha, customer)
		require.Equal(t, "votes", gift.Allowance)
		require.EqualValues(t, 10*catalog.Unit, gift.Used)
		require.EqualValues(t, 2*catalog.Unit, gift.Remaining)
		require.Nil(t, vote(t, w.alpha, customer, "gift-1").Refusal)
		require.Nil(t, vote(t, w.alpha, customer, "gift-2").Refusal)
		require.Equal(t, ptr("votes"), vote(t, w.alpha, customer, "gift-3").Refusal.Allowance)
	})

	t.Run("OR-J23-S62/a-weekly-allowance-resets-at-monday-midnight-utc", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, votesCatalog)
		monday := mondayAfter(w.clock.Now())
		w.clock.advanceTo(monday.Add(-time.Second))
		customer := billing.CustomerID(uuid.New())
		require.Nil(t, vote(t, w.alpha, customer, "sunday").Refusal)
		refused := vote(t, w.alpha, customer, "sunday-again")
		same(t, ptr(monday), refused.Refusal.ResetsAt)
		require.EqualValues(t, 1, *refused.Refusal.RetryAfterSeconds)

		w.clock.advanceTo(monday)
		line := voteLine(t, w.alpha, customer)
		same(t, ptr(monday), line.WindowStartsAt)
		require.Zero(t, line.Used)
		require.Nil(t, vote(t, w.alpha, customer, "monday").Refusal, "the week turned at Monday 00:00 UTC")
		same(t, ptr(monday.AddDate(0, 0, 7)), vote(t, w.alpha, customer, "monday-again").Refusal.ResetsAt)
	})

	t.Run("OR-J23-S63/forty-concurrent-votes-take-exactly-ten", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alphaRemote, votesCatalog)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, a.alphaRemote, customer, "premium", 24*30)
		var mu sync.Mutex
		taken, refused := 0, 0
		var wg sync.WaitGroup
		for i := range 40 {
			client := a.alpha
			if i%2 == 1 {
				client = a.alphaRemote
			}
			wg.Go(func() {
				out, err := invoke[*billing.Consumption](t.Context(), client, "Consume", fmt.Sprintf("race-%d", i), strict(customer, fmt.Sprintf("race-%d", i), "translation-vote"))
				if err != nil {
					t.Errorf("consume %d: %v", i, err)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if out.Refusal == nil {
					taken++
				} else if out.Refusal.DenyCode == billing.DenyAllowanceExhausted {
					refused++
				}
			})
		}
		wg.Wait()
		require.Equal(t, 10, taken, "exactly the allowance, in process and over HTTP alike")
		require.Equal(t, 30, refused)
		line := voteLine(t, a.alphaRemote, customer)
		require.EqualValues(t, 10*catalog.Unit, line.Used)
		require.Zero(t, line.Remaining)
	})

	t.Run("OR-J23-S64/a-reversed-vote-comes-back-unless-refilled-and-a-retry-replays-its-consumption", func(t *testing.T) {
		var conn *downConn
		a := newAuthorityWorld(t, func(w *world) {
			conn = &downConn{Conn: w.deps.ClickHouse}
			w.deps.ClickHouse = conn
		})
		applyAllowances(t, a.alphaRemote, votesCatalog)
		customer := billing.CustomerID(uuid.New())
		body := strict(customer, "", "translation-vote")
		consume := func(key string) (int, billing.Consumption) {
			status, raw := a.request(t, http.MethodPost, "/v1/app/consumptions", a.alphaKey.Secret, body, map[string]string{"Idempotency-Key": key})
			var out billing.Consumption
			if status < 300 {
				require.NoError(t, json.Unmarshal(raw, &out), string(raw))
			}
			return status, out
		}
		status, first := consume("vote")
		require.Equal(t, http.StatusCreated, status)
		status, again := consume("vote")
		require.Equal(t, http.StatusOK, status, "a retry answers the consumption it took")
		require.Equal(t, first.ID, again.ID)
		same(t, first.ConsumedAt, again.ConsumedAt)
		require.EqualValues(t, catalog.Unit, voteLine(t, a.alphaRemote, customer).Used, "once")
		status, _ = a.request(t, http.MethodPost, "/v1/app/consumptions", a.alphaKey.Secret, body)
		require.Equal(t, http.StatusBadRequest, status, "the Idempotency-Key is required")
		_, err := invoke[*billing.Consumption](t.Context(), a.alphaRemote, "Consume", "vote", strict(customer, "vote", "translation-request"))
		requireCode(t, err, billing.CodeIdempotencyKeyReused)
		refused, err := invoke[*billing.Consumption](t.Context(), a.alphaRemote, "Consume", "second", body)
		require.NoError(t, err)
		require.Equal(t, billing.DenyAllowanceExhausted, refused.Refusal.DenyCode)

		// The action failed: the vote comes back, and the next takes it.
		reversed, err := invoke[*billing.Consumption](t.Context(), a.alphaRemote, "ReverseConsumption", first.ID)
		require.NoError(t, err)
		require.Equal(t, first.ID, reversed.ID)
		require.NotNil(t, reversed.ReversedAt)
		require.Zero(t, reversed.Allowances[0].Used)
		again2, err := invoke[*billing.Consumption](t.Context(), a.alphaRemote, "ReverseConsumption", first.ID)
		require.NoError(t, err)
		same(t, reversed.ReversedAt, again2.ReversedAt, "reversing again answers it reversed")
		retried, err := invoke[*billing.Consumption](t.Context(), a.alphaRemote, "Consume", "vote", body)
		require.NoError(t, err)
		require.Equal(t, first.ID, retried.ID, "a reversed consumption still replays")
		require.NotNil(t, retried.ReversedAt)
		third := vote(t, a.alphaRemote, customer, "third")
		require.Nil(t, third.Refusal)
		require.EqualValues(t, catalog.Unit, voteLine(t, a.alphaRemote, customer).Used)

		// The event store out of reach, perhaps why the action failed: a
		// balance is derived from its usage, so a consumption is refused
		// unavailable and takes nothing, while a reversal, which gives back
		// to the stored grant alone, still commits.
		conn.down.Store(true)
		_, err = invoke[*billing.Consumption](t.Context(), a.alphaRemote, "Consume", "down", body)
		requireUnavailable(t, err)
		reversedThird, err := invoke[*billing.Consumption](t.Context(), a.alphaRemote, "ReverseConsumption", third.ID)
		require.NoError(t, err)
		require.NotNil(t, reversedThird.ReversedAt)
		require.Empty(t, reversedThird.Allowances, "its lines wait for the store")
		conn.down.Store(false)
		// Usage fails fast until the health probe hears the store again.
		storeAnswers(t, a.world)
		require.Zero(t, voteLine(t, a.alphaRemote, customer).Used, "the reversal committed")

		// A vote reversed after a staff refill gives nothing back: the
		// refill restored it already, and the week holds its one vote.
		before := vote(t, a.alphaRemote, customer, "before-refill")
		require.Nil(t, before.Refusal)
		_, err = invoke[*billing.CustomerAllowance](t.Context(), a.alphaRemote, "RefillCustomerAllowance", customer, billing.RefillCustomerAllowanceParams{Allowance: "votes", SourceID: "refill", Reason: "support ticket"})
		require.NoError(t, err)
		afterRefill, err := invoke[*billing.Consumption](t.Context(), a.alphaRemote, "ReverseConsumption", before.ID)
		require.NoError(t, err)
		require.NotNil(t, afterRefill.ReversedAt)
		line := voteLine(t, a.alphaRemote, customer)
		require.EqualValues(t, catalog.Unit, line.Remaining, "one vote a week, not two")
		require.Equal(t, map[string]int64{"translation-votes": 0}, reversalUnits(t, a.world, before.ID), "the reversal gave nothing back")

		_, err = invoke[*billing.Consumption](t.Context(), a.alphaRemote, "ReverseConsumption", billing.ConsumptionID(uuid.Must(uuid.NewV7())))
		requireCode(t, err, billing.CodeConsumptionNotFound)
		_, err = invoke[*billing.Consumption](t.Context(), a.betaRemote, "ReverseConsumption", first.ID)
		requireCode(t, err, billing.CodeConsumptionNotFound)
		_, err = invoke[*billing.Consumption](t.Context(), a.alphaRemote, "Consume", "unknown", strict(customer, "unknown", "undeclared"))
		requireCode(t, err, billing.CodeInvalidParam)
	})

	t.Run("OR-J23-S65/a-gates-unpriced-vote-is-billed-nothing-and-taken-from-the-balance-a-consumption-spends", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alphaRemote, votesCatalog)
		meterForCapture(t, a.world)
		customer := billing.CustomerID(uuid.New())
		// No balance: a priced request is refused it; a vote, which no
		// metered price prices, costs nothing and spends no balance.
		g := newGate(t, a.alpha, openrails.GateDeps{})
		priced, err := g.Admit(t.Context(), computeSpend(customer, "priced", 1_000_000))
		require.NoError(t, err)
		require.False(t, priced.Allowed())
		voteRequest := billing.AdmitParams{RequestID: "gate-vote", CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer,
			Currency: "USD", Usage: &billing.UsageEstimate{EventType: "translation-vote"}}
		ticket := gateAdmit(t, g, voteRequest)
		require.NoError(t, ticket.Capture(t.Context(), new(billing.CaptureUsage{})))
		gateFlush(t, g)
		require.EqualValues(t, catalog.Unit, voteLine(t, a.alpha, customer).Used, "the gate's vote counts in the allowance")
		// The sync stored nothing: its vote is the event store's, which the
		// balance an exact consumption spends is derived from.
		require.Empty(t, allowanceRows(t, a.world, customer))
		require.Equal(t, billing.DenyAllowanceExhausted, vote(t, a.alpha, customer, "exact-after-gate").Refusal.DenyCode, "one balance, two speeds")
		voteRequest.RequestID = "gate-vote-2"
		refused, err := g.Admit(t.Context(), voteRequest)
		require.NoError(t, err)
		require.Equal(t, billing.DenyAllowanceExhausted, refused.Refusal().DenyCode)
		voteRequest.RequestID, voteRequest.Usage.EventType = "gate-request", "translation-request"
		ungranted, err := g.Admit(t.Context(), voteRequest)
		require.NoError(t, err)
		require.Equal(t, billing.DenyAllowanceNotGranted, ungranted.Refusal().DenyCode)
		// An event type no meter reads, a typo, is not free.
		voteRequest.RequestID, voteRequest.Usage.EventType = "gate-typo", "translation-vot"
		_, err = g.Admit(t.Context(), voteRequest)
		requireCode(t, err, billing.CodeUsageNotPriced)
		walletBalance(t, a.alpha, customer, 0, 0, 0)
		report, err := invoke[*billing.Usage](t.Context(), a.alpha, "GetUsage", customer, billing.GetUsageParams{Currency: "USD", GroupBy: billing.UsageByEventType,
			From: a.clock.Now().Add(-time.Hour), To: a.clock.Now().Add(time.Hour)})
		require.NoError(t, err)
		require.Equal(t, []billing.UsageRow{{Key: "translation-vote", EventCount: 1}}, report.Rows, "shown at amount 0")

		_, err = invoke[*billing.Consumption](t.Context(), a.alpha, "Consume", "compute", strict(customer, "compute", "compute"))
		requireCode(t, err, billing.CodeMeterPriced)
	})

	t.Run("OR-J23-S66/restrictions-stack-and-a-meters-balance-and-rate-allowance-both-bind", func(t *testing.T) {
		w := newWorld(t, goldTrust)
		w.clock.advanceTo(nextWeekday(w, time.Monday))
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  translation-votes: {event_type: translation-vote, aggregation: count}
allowances:
  votes-daily: {meter: translation-votes, amount: "2", usage_period: {interval: "1 day", kind: rolling}}
  votes-weekly: {meter: translation-votes, amount: "3", usage_period: {interval: "1 week"}}
  spend-everyone: {meter: rated-spend, amount: "0.003 USD", usage_period: {interval: "1 month"}}
  spend-gold: {meter: rated-spend, amount: "0.003 USD", levels: [{tier: gold, amount: "0.001 USD"}], usage_period: {interval: "1 month"}}
`)
		meterForCaptureIn(t, w, "USD")
		customer := billing.CustomerID(uuid.New())
		// A rate allowance and an allowance on one meter: the rolling day's two,
		// then the week's third.
		require.Equal(t, []string{"spend-everyone", "spend-gold", "votes-daily", "votes-weekly"}, allowanceKeys(mustAllowances(t, w.alpha, customer)))
		require.EqualValues(t, 3000, customerAllowance(t, w.alpha, customer, "spend-gold").Capacity, "below gold, spend-gold's base binds no tighter than everyone's")
		require.Nil(t, vote(t, w.alpha, customer, "one").Refusal)
		require.Nil(t, vote(t, w.alpha, customer, "two").Refusal)
		require.Equal(t, ptr("votes-daily"), vote(t, w.alpha, customer, "three").Refusal.Allowance)
		w.clock.Advance(25 * time.Hour)
		require.Nil(t, vote(t, w.alpha, customer, "next-day").Refusal, "the rolling day has passed")
		require.Equal(t, ptr("votes-weekly"), vote(t, w.alpha, customer, "fourth").Refusal.Allowance, "the week binds too")

		// Rated-spend restrictions all apply: the gold tier's level lowers
		// spend-gold, whose smaller cap binds beside every customer's.
		// Dollars are spent on a credit line, opened before the tier: the
		// caps bind, not the balance.
		onCredit(t, w.alpha, customer)
		setCustomerTier(t, w, customer, "USD", "gold")
		require.Equal(t, []string{"spend-everyone", "spend-gold"}, func() []string {
			var out []string
			for _, key := range allowanceKeys(mustAllowances(t, w.alpha, customer)) {
				if key == "spend-everyone" || key == "spend-gold" {
					out = append(out, key)
				}
			}
			return out
		}())
		requireAllowanceExhausted(t, admitOne(t, w.alpha, dollarSpend(customer, "past-gold", 2000)), "spend-gold")
		require.True(t, admitOne(t, w.alpha, dollarSpend(customer, "within", 900)).Allowed())
	})

	t.Run("OR-J23-S67/allowances-need-no-event-store", func(t *testing.T) {
		a := newAuthorityWorld(t, withoutEventStore)
		require.False(t, usageFlag(t, a))
		applyAllowances(t, a.alphaRemote, votesCatalog)
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		require.Nil(t, vote(t, a.alphaRemote, alice, "no-store").Refusal)
		require.Equal(t, billing.DenyAllowanceExhausted, vote(t, a.alpha, alice, "no-store-again").Refusal.DenyCode)
		line := voteLine(t, a.alphaRemote, alice)
		require.EqualValues(t, catalog.Unit, line.Used)
		status, raw := a.request(t, http.MethodGet, "/v1/me/allowances", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Contains(t, string(raw), `"used":"1000000"`, "a vote is a million micro-units")

		// Staff restart the week; meters and allowances are edited without one.
		reset, err := invoke[*billing.CustomerAllowance](t.Context(), a.alphaRemote, "RefillCustomerAllowance", alice, billing.RefillCustomerAllowanceParams{Allowance: "votes", SourceID: "no-store", Reason: "support ticket"})
		require.NoError(t, err)
		require.Zero(t, reset.Used)
		require.Nil(t, vote(t, a.alphaRemote, alice, "after-reset").Refusal)
		_, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "SetMeter", "translation-votes", billing.SetMeterParams{EventType: "translation-vote", Aggregation: catalog.AggregationCount})
		require.NoError(t, err)
		weekly, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", "votes")
		require.NoError(t, err)
		_, err = invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "votes", billing.SetAllowanceParams{Meter: *weekly.Meter, Amount: weekly.Amount,
			Levels: []catalog.AllowanceLevel{{Entitlement: ptr("premium"), Amount: "12"}}, UsagePeriod: weekly.UsagePeriod, ExpectedRevision: &weekly.Revision})
		require.NoError(t, err)

		// Usage reporting and metered prices still need one.
		_, err = invoke[*billing.SyncUsageResult](t.Context(), a.alphaRemote, "SyncUsage", billing.SyncUsageParams{StreamID: newStream()})
		requireNoStore(t, err)
	})

	t.Run("OR-J23-S80/a-rollover-allowance-carries-up-to-its-max-rollover-amount-each-week", func(t *testing.T) {
		w := newWorld(t)
		w.clock.advanceTo(nextWeekday(w, time.Wednesday))
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  ai-requests: {event_type: ai-request, aggregation: count}
allowances:
  ai-weekly: {meter: ai-requests, amount: "10", usage_period: {interval: "1 week"}, max_rollover_amount: "20"}
`)
		customer := billing.CustomerID(uuid.New())
		line := func() billing.CustomerAllowance {
			t.Helper()
			lines := mustAllowances(t, w.alpha, customer)
			require.Len(t, lines, 1)
			return lines[0]
		}
		spend := func(key string, n int) {
			t.Helper()
			for i := range n {
				out, err := invoke[*billing.Consumption](t.Context(), w.alpha, "Consume", fmt.Sprintf("%s-%d", key, i), strict(customer, fmt.Sprintf("%s-%d", key, i), "ai-request"))
				require.NoError(t, err)
				require.Nil(t, out.Refusal, "%s %d", key, i)
			}
		}
		// A first week holds one refill; the line's capacity is the most it
		// can hold.
		first := line()
		require.EqualValues(t, 30*catalog.Unit, first.Capacity)
		require.EqualValues(t, 10*catalog.Unit, first.Remaining)
		spend("week-one", 4)
		require.EqualValues(t, 6*catalog.Unit, line().Remaining)

		// Each Monday carries what is left, up to twenty, and adds ten.
		w.clock.advanceTo(mondayAfter(w.clock.Now()))
		require.EqualValues(t, 16*catalog.Unit, line().Remaining, "six carried and ten added")
		w.clock.advanceTo(mondayAfter(w.clock.Now()).AddDate(0, 0, 7))
		require.EqualValues(t, 30*catalog.Unit, line().Remaining, "two more weeks stop at twenty carried and ten added")
		w.clock.advanceTo(mondayAfter(w.clock.Now()))
		require.EqualValues(t, 30*catalog.Unit, line().Remaining, "a full allowance refills nothing")

		// Thirty spend; the thirty-first waits for the next Monday's ten.
		spend("full", 30)
		refused, err := invoke[*billing.Consumption](t.Context(), w.alpha, "Consume", "past", strict(customer, "past", "ai-request"))
		require.NoError(t, err)
		require.Equal(t, billing.DenyAllowanceExhausted, refused.Refusal.DenyCode)
		same(t, ptr(mondayAfter(w.clock.Now())), refused.Refusal.ResetsAt)
		w.clock.advanceTo(mondayAfter(w.clock.Now()))
		require.EqualValues(t, 10*catalog.Unit, line().Remaining)

		// The rollover amounts travel with the declaration, the minimum never
		// past the maximum.
		got, err := invoke[*billing.Allowance](t.Context(), w.alpha, "GetAllowance", "ai-weekly")
		require.NoError(t, err)
		require.Equal(t, catalog.AllowanceAmount("20"), got.MaxRolloverAmount)
		require.Equal(t, catalog.AllowanceAmount("0"), got.MinRolloverAmount)
		_, err = invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "ai-weekly", billing.SetAllowanceParams{Meter: "ai-requests", Amount: "10",
			UsagePeriod: &catalog.UsagePeriod{Interval: "1 week"}, MaxRolloverAmount: "5", MinRolloverAmount: "6"})
		requireCode(t, err, billing.CodeInvalidParam)
	})

	t.Run("OR-J23-S81/an-idle-customer-writes-nothing-and-its-first-vote-stores-one-balance", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, votesCatalog)
		customer := billing.CustomerID(uuid.New())
		// Weeks of reads refill nothing they store.
		for range 3 {
			require.EqualValues(t, catalog.Unit, voteLine(t, w.alpha, customer).Remaining)
			w.clock.advanceTo(mondayAfter(w.clock.Now()))
		}
		require.Empty(t, allowanceRows(t, w, customer), "reads write no row")

		require.Nil(t, vote(t, w.alpha, customer, "first").Refusal)
		monday := mondayAfter(w.clock.Now()).AddDate(0, 0, -7)
		want := []allowanceRow{{Meter: "translation-votes", Allowance: "votes", Remaining: 0, WindowStartsAt: monday}}
		same(t, want, allowanceRows(t, w, customer), "one row: the balance as of this week's refill")
		w.clock.advanceTo(mondayAfter(w.clock.Now()).AddDate(0, 0, 14))
		require.EqualValues(t, catalog.Unit, voteLine(t, w.alpha, customer).Remaining, "two weeks later the read refills it")
		same(t, want, allowanceRows(t, w, customer), "and still writes nothing")
	})

	t.Run("OR-J23-S82/one-keys-levels-never-add-up-the-last-qualifying-applies-and-a-second-allowance-on-its-meter-binds-at-its-own-bound", func(t *testing.T) {
		w := newWorld(t)
		w.clock.advanceTo(nextWeekday(w, time.Monday))
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  translation-votes: {event_type: translation-vote, aggregation: count}
allowances:
  votes: {meter: translation-votes, amount: "1", usage_period: {interval: "1 week"}, levels: [{entitlement: premium, amount: "10"}, {entitlement: supporter, amount: "3"}]}
products:
  premium: {display_name: Premium, entitlements: [premium]}
  supporter: {display_name: Supporter, entitlements: [supporter]}
`)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "premium", 24*30)
		grantAllowanceProduct(t, w.alpha, customer, "supporter", 24*30)
		line := voteLine(t, w.alpha, customer)
		require.Equal(t, "votes", line.Allowance, "one line per key")
		require.EqualValues(t, 3*catalog.Unit, line.Capacity, "supporter's level is listed last: neither the sum of fourteen nor premium's larger ten")
		for i := range 3 {
			require.Nil(t, vote(t, w.alpha, customer, fmt.Sprintf("vote-%d", i)).Refusal, "vote %d", i)
		}
		require.Equal(t, ptr("votes"), vote(t, w.alpha, customer, "fourth").Refusal.Allowance)

		// A second allowance keeping a balance of the meter binds too, at its
		// own bound: it never adds to the first.
		_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "votes-extra", billing.SetAllowanceParams{Meter: "translation-votes", Amount: "5",
			UsagePeriod: &catalog.UsagePeriod{Interval: "1 week"}})
		require.NoError(t, err)
		require.EqualValues(t, 5*catalog.Unit, customerAllowance(t, w.alpha, customer, "votes-extra").Remaining, "its own grant: the votes before it were the other's")
		require.Equal(t, ptr("votes"), vote(t, w.alpha, customer, "fifth").Refusal.Allowance, "the first still binds")
	})

	t.Run("OR-J23-S83/an-idle-rollover-allowance-banks-nothing-before-its-first-use-and-a-spent-one-banks-its-refills", func(t *testing.T) {
		w := newWorld(t)
		w.clock.advanceTo(nextWeekday(w, time.Wednesday))
		applyAllowances(t, w.alpha, aiPlans)
		idle, spender := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, idle, "basic", 24*60)
		grantAllowanceProduct(t, w.alpha, spender, "basic", 24*60)
		aiSpend(t, w.alpha, spender, "week-zero", 1)
		require.EqualValues(t, 10*catalog.Unit, aiLine(t, w.alpha, idle).Remaining)
		require.EqualValues(t, 9*catalog.Unit, aiLine(t, w.alpha, spender).Remaining)

		// Three Mondays later the spender's stored balance has rolled over to
		// thirty; the idle one, never stored, holds this week's ten: nothing is
		// banked before a grant's first use.
		w.clock.advanceTo(mondayAfter(w.clock.Now()).AddDate(0, 0, 14))
		require.EqualValues(t, 10*catalog.Unit, aiLine(t, w.alpha, idle).Remaining, "no refills banked before its first use")
		require.EqualValues(t, 30*catalog.Unit, aiLine(t, w.alpha, spender).Remaining)
		require.Empty(t, allowanceRows(t, w, idle), "and the idle customer still stores nothing")
	})

	t.Run("OR-J23-S84/a-level-change-applies-to-the-current-week-and-past-weeks-reset-under-the-stored-terms", func(t *testing.T) {
		w := newWorld(t)
		t0 := nextWeekday(w, time.Wednesday)
		w.clock.advanceTo(t0)
		applyAllowances(t, w.alpha, aiPlans)
		banked, rolled, downgraded := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, banked, "basic", 24*60)
		grantAllowanceProduct(t, w.alpha, rolled, "premium", 24*60)
		grantAllowanceProduct(t, w.alpha, downgraded, "basic", 24*60)
		proroll := grantAllowanceProduct(t, w.alpha, downgraded, "proroll", 24*60)
		aiSpend(t, w.alpha, rolled, "premium", 3)
		aiSpend(t, w.alpha, downgraded, "proroll", 1)
		require.EqualValues(t, 60*catalog.Unit, aiLine(t, w.alpha, downgraded).Capacity, "proroll's level is the last it qualifies for")

		// Thursday: basic, listed after premium, wins and keeps premium's
		// seven; losing proroll mid-week reads the week's one used against
		// basic's ten.
		w.clock.advanceTo(t0.AddDate(0, 0, 1))
		grantAllowanceProduct(t, w.alpha, rolled, "basic", 24*60)
		require.NoError(t, w.alpha.Access().Revoke(t.Context(), proroll.ID, billing.RevokeProductAccessParams{Reason: "downgrade"}))
		require.EqualValues(t, 30*catalog.Unit, aiLine(t, w.alpha, rolled).Capacity, "basic's level")
		require.EqualValues(t, 7*catalog.Unit, aiLine(t, w.alpha, rolled).Remaining)
		require.EqualValues(t, 30*catalog.Unit, aiLine(t, w.alpha, downgraded).Capacity)
		require.EqualValues(t, 9*catalog.Unit, aiLine(t, w.alpha, downgraded).Remaining, "the new amount less what the week used")

		// Two Mondays on: the weeks since each balance was stored reset under
		// the terms it was stored with, and the current week takes basic's.
		// Proroll's 19 rolled to 59, held to basic's thirty; premium's 7 reset
		// to ten each week, never rolling over; banked, never stored, holds
		// this week's ten.
		w.clock.advanceTo(t0.AddDate(0, 0, 14))
		require.EqualValues(t, 30*catalog.Unit, aiLine(t, w.alpha, downgraded).Remaining, "basic's thirty, not proroll's sixty")
		require.EqualValues(t, 10*catalog.Unit, aiLine(t, w.alpha, rolled).Remaining, "premium's weeks never rolled over")
		require.EqualValues(t, 10*catalog.Unit, aiLine(t, w.alpha, banked).Remaining, "nothing banked before its first use")
		aiSpend(t, w.alpha, banked, "banked", 5)

		// Thursday: five left under basic, then pro, twenty a week without
		// rollover: the week's amount moves by the difference.
		w.clock.advanceTo(t0.AddDate(0, 0, 15))
		grantAllowanceProduct(t, w.alpha, banked, "pro", 24*60)
		require.EqualValues(t, 20*catalog.Unit, aiLine(t, w.alpha, banked).Capacity, "pro's level")
		require.EqualValues(t, 15*catalog.Unit, aiLine(t, w.alpha, banked).Remaining)
		w.clock.advanceTo(t0.AddDate(0, 0, 21))
		require.EqualValues(t, 10*catalog.Unit, aiLine(t, w.alpha, rolled).Remaining, "its stored premium terms, until a spend stores basic's")
		w.clock.advanceTo(t0.AddDate(0, 0, 29))
		require.EqualValues(t, 20*catalog.Unit, aiLine(t, w.alpha, banked).Remaining, "pro's refills reset to twenty, never basic's")
		aiSpend(t, w.alpha, banked, "pro", 1)
		require.EqualValues(t, 19*catalog.Unit, aiLine(t, w.alpha, banked).Remaining)
	})

	t.Run("OR-J23-S85/a-sync-racing-exact-consumptions-takes-every-use-once", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alphaRemote, `schema_version: 1
meters:
  translation-votes: {event_type: translation-vote, aggregation: count}
allowances:
  votes-bulk: {meter: translation-votes, amount: "1000", usage_period: {interval: "1 week"}}
`)
		customer := billing.CustomerID(uuid.New())
		require.Nil(t, vote(t, a.alpha, customer, "first").Refusal)
		g := newGate(t, a.alpha, openrails.GateDeps{})
		var wg sync.WaitGroup
		for i := range 20 {
			wg.Go(func() {
				key := fmt.Sprintf("exact-%d", i)
				out, err := invoke[*billing.Consumption](t.Context(), a.alphaRemote, "Consume", key, strict(customer, key, "translation-vote"))
				if err != nil || out.Refusal != nil {
					t.Errorf("consume %d: %v %+v", i, err, out)
				}
			})
		}
		wg.Go(func() {
			for i := range 20 {
				ticket, err := g.Admit(t.Context(), billing.AdmitParams{RequestID: fmt.Sprintf("gate-%d", i), CustomerID: customer, Invoker: customer.String(),
					InvokerType: billing.InvokerTypeCustomer, Currency: "USD", Usage: &billing.UsageEstimate{EventType: "translation-vote"}})
				if err != nil || !ticket.Allowed() {
					t.Errorf("gate %d: %v", i, err)
					return
				}
				if err := ticket.Capture(t.Context(), new(billing.CaptureUsage{})); err != nil {
					t.Errorf("capture %d: %v", i, err)
					return
				}
				if i%5 == 4 {
					if err := g.Flush(t.Context()); err != nil {
						t.Errorf("flush %d: %v", i, err)
					}
				}
			}
		})
		wg.Wait()
		gateFlush(t, g)
		line := voteLine(t, a.alpha, customer)
		require.EqualValues(t, 41*catalog.Unit, line.Used, "one vote, twenty exact and twenty synced: none lost or taken twice")
		// The grant holds the exact ones; the synced ones are the store's.
		same(t, []allowanceRow{{Meter: "translation-votes", Allowance: "votes-bulk", Remaining: 979 * catalog.Unit, WindowStartsAt: mondayAfter(a.clock.Now()).AddDate(0, 0, -7)}},
			allowanceRows(t, a.world, customer))
	})
}
