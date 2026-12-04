//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/stretchr/testify/require"
)

func TestUsageContracts(t *testing.T) {
	t.Run("OR-J24-S01/replay-retains-one-immutable-rated-event", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		customer, _ := fundedCustomer(t, w)
		usageMeter(t, w.alpha, 100)
		stream := newStream()
		items := []billing.UsageEvent{usageInput(customer, "stable-event", 2)}
		settleUsage(t, w.alpha, stream, items...)
		balance(t, w.alpha, customer, 800, 200, 1000)

		// A lost reply resends the event, marked so: its stored copy answers
		// and nothing is taken again.
		replay := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: items, Resend: true})
		require.Empty(t, replay.Refused)
		balance(t, w.alpha, customer, 800, 200, 1000)

		// A changed payload under the same id is not compared: the first
		// copy stands and nothing is taken again.
		for _, change := range []func(*billing.UsageEvent){
			func(u *billing.UsageEvent) { u.Properties = billing.UsageProperties{"units": 99} },
			func(u *billing.UsageEvent) { u.Outcome, u.Amount = billing.UsageFailed, ptr(int64(201)) },
		} {
			changed := items[0]
			change(&changed)
			out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: []billing.UsageEvent{changed}, Resend: true})
			require.Empty(t, out.Refused)
		}
		balance(t, w.alpha, customer, 800, 200, 1000)

		// The month's usage posts once, at the month's end, on its invoice.
		fleet := startFleet(t, w)
		used := w.clock.Now()
		nextMonth(w)
		postDays(t, fleet)
		balance(t, w.alpha, customer, 800, 0, 800)
		ledger, err := invoke[*billing.ListPage[billing.WalletTransaction]](t.Context(), w.alpha, "ListWalletTransactions", customer, billing.WalletTransactionListParams{Currency: "USD"})
		require.NoError(t, err)
		require.Len(t, ledger.Items, 2, "the grant and one usage deduction")
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 1)
		require.EqualValues(t, -200, deductions[0].Amount)
		same(t, []meteredLine{{meter: "compute", quantity: 2 * catalog.Unit, amount: 200}}, periodless(t, used, postedOn(t, w.alpha, deductions[0])))
		postDays(t, fleet)
		require.Len(t, usageDeductions(t, w.alpha, customer), 1, "a posted month posts nothing again")
	})

	t.Run("OR-J24-S02/late-event-uses-ingest-price-and-prior-event-stays-pinned", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		_, params := usageMeter(t, w.alpha, 100)
		stream := newStream()
		original := []billing.UsageEvent{usageInput(customer, "before-price-edit", 2)}
		settleUsage(t, w.alpha, stream, original...)
		balance(t, w.alpha, customer, 800, 200, 1000)
		params.Metered.Pricing.PerUnit.UnitAmount = 300
		_, err := invoke[*billing.Price](t.Context(), w.alpha, "CreatePrice", params)
		require.NoError(t, err)
		late := usageInput(customer, "late-after-price-edit", 2)
		late.Timestamp = w.clock.Now().Add(-time.Hour)
		settleUsage(t, w.alpha, stream, late)
		balance(t, w.alpha, customer, 200, 800, 1000)
		// The first event stays as it was taken: its resend charges nothing.
		replay := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: original, Resend: true})
		require.Empty(t, replay.Refused)
		balance(t, w.alpha, customer, 200, 800, 1000)
		changed := billing.SetMeterParams{EventType: "compute", ValueProperty: "different-units", Aggregation: catalog.AggregationSum}
		_, err = invoke[*billing.Meter](t.Context(), w.alpha, "SetMeter", "compute", changed)
		require.ErrorIs(t, err, billing.ErrConflict, "settled usage pins the meter's reading")
		var outside []billing.UsageEvent
		for i, at := range []time.Time{w.clock.Now().Add(-36 * 24 * time.Hour), w.clock.Now().Add(time.Hour)} {
			invalid := usageInput(customer, fmt.Sprintf("outside-%d", i), 2)
			invalid.Timestamp = at
			outside = append(outside, invalid)
		}
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: outside})
		require.Len(t, out.Refused, 2, "a refused event is stored refused")
		for i := range 2 {
			refused := refusedItem(t, out, i)
			require.Equal(t, http.StatusBadRequest, refused.Status)
			require.Equal(t, billing.CodeInvalidParam, refused.Error.Code)
			require.Equal(t, fmt.Sprintf("events[%d].timestamp", i), *refused.Error.Param)
			require.Equal(t, "timestamp must be within the last 35 days and not in the future", refused.Error.Message)
		}
		balance(t, w.alpha, customer, 200, 800, 1000)
	})

	t.Run("OR-J24-S03/batch-item-errors-preserve-neighbors-and-merchant-boundary", func(t *testing.T) {
		a := newAuthorityWorld(t)
		usageMeter(t, a.alphaRemote, 100)
		alice, bob := billing.CustomerID(uuid.MustParse(a.alice.ID)), billing.CustomerID(uuid.MustParse(a.bob.ID))
		_, err := invoke[*billing.Balance](t.Context(), a.alphaRemote, "GetBalance", alice, billing.GetBalanceParams{})
		require.Equal(t, "currency", *requireCode(t, err, billing.CodeInvalidParam).Param)
		status, raw := a.request(t, http.MethodGet, "/v1/me/usage", a.aliceToken, nil)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		var missing struct {
			Error billing.ErrorDetails `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &missing))
		require.Equal(t, billing.CodeInvalidParam, missing.Error.Code)
		require.Equal(t, "currency", *missing.Error.Param)
		stream := newStream()
		items := []billing.UsageEvent{usageInput(alice, "alice-good", 2), usageInput(billing.CustomerID{}, "invalid-customer", 5), usageInput(bob, "bob-good", 3)}
		out := syncUsage(t, a.alphaRemote, billing.SyncUsageParams{StreamID: stream, Events: items})
		require.Len(t, out.Refused, 1)
		refused := refusedItem(t, out, 1)
		require.Equal(t, http.StatusBadRequest, refused.Status)
		require.Equal(t, billing.CodeInvalidParam, refused.Error.Code)

		// Another merchant's credential names another stream under the same id:
		// it sees none of the first merchant's events.
		foreign := syncUsage(t, a.betaRemote, billing.SyncUsageParams{StreamID: stream, Events: []billing.UsageEvent{usageInput(billing.CustomerID(uuid.New()), "beta-own", 1)}})
		require.Empty(t, foreign.Refused)
		status, raw = a.request(t, http.MethodPost, "/v1/app/usage/sync", a.aliceToken, billing.SyncUsageParams{StreamID: stream, Events: items})
		require.Equal(t, http.StatusForbidden, status, string(raw))

		report := func(token string) billing.Usage {
			q := url.Values{"currency": {"USD"}, "group_by": {"event_type"}}
			status, raw := a.request(t, http.MethodGet, "/v1/me/usage?"+q.Encode(), token, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var page billing.Usage
			require.NoError(t, json.Unmarshal(raw, &page))
			return page
		}
		own := report(a.aliceToken)
		require.Len(t, own.Rows, 1)
		require.EqualValues(t, 200, own.Rows[0].Amount)
		require.EqualValues(t, 1, own.Rows[0].EventCount)
		require.EqualValues(t, 300, report(a.bobToken).Rows[0].Amount)
	})

	t.Run("OR-J24-S04/grouped-pagination-retains-exact-customer-totals", func(t *testing.T) {
		a := newAuthorityWorld(t)
		usageMeter(t, a.alphaRemote, 10)
		alice, bob := billing.CustomerID(uuid.MustParse(a.alice.ID)), billing.CustomerID(uuid.MustParse(a.bob.ID))
		var items []billing.UsageEvent
		for i, row := range []struct {
			invoker string
			units   int64
		}{{"alpha", 10}, {"alpha", 20}, {"beta", 40}, {"gamma", 5}} {
			input := usageInput(alice, fmt.Sprintf("report-%d", i), row.units)
			input.Invoker = row.invoker
			items = append(items, input)
		}
		foreign := usageInput(bob, "foreign-report", 90)
		foreign.Invoker = "foreign"
		settleUsage(t, a.alphaRemote, newStream(), append(items, foreign)...)
		q := url.Values{"currency": {"USD"}, "group_by": {"invoker"}, "from": {a.clock.Now().Add(-time.Hour).Format(time.RFC3339Nano)}, "to": {a.clock.Now().Add(time.Hour).Format(time.RFC3339Nano)}, "limit": {"1"}}
		var all []billing.UsageRow
		var firstCursor string
		for i := 0; i < 3; i++ {
			status, raw := a.request(t, http.MethodGet, "/v1/me/usage?"+q.Encode(), a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var page billing.Usage
			require.NoError(t, json.Unmarshal(raw, &page))
			require.Equal(t, alice, page.CustomerID)
			require.Len(t, page.Rows, 1)
			all = append(all, page.Rows...)
			if i < 2 {
				require.NotNil(t, page.NextCursor)
				q.Set("cursor", *page.NextCursor)
				if i == 0 {
					firstCursor = *page.NextCursor
				}
			} else {
				require.Nil(t, page.NextCursor)
			}
		}
		require.Equal(t, []string{"beta", "alpha", "gamma"}, []string{all[0].Key, all[1].Key, all[2].Key})
		require.Equal(t, []int64{400, 300, 50}, []int64{all[0].Amount, all[1].Amount, all[2].Amount})
		require.Equal(t, []int64{1, 2, 1}, []int64{all[0].EventCount, all[1].EventCount, all[2].EventCount})
		q.Set("cursor", firstCursor)
		status, raw := a.request(t, http.MethodGet, "/v1/me/usage?"+q.Encode(), a.bobToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var scoped billing.Usage
		require.NoError(t, json.Unmarshal(raw, &scoped))
		require.Equal(t, bob, scoped.CustomerID)
		require.Empty(t, scoped.Rows, "a pagination position cannot select another customer's groups")
		q.Del("cursor")
		status, raw = a.request(t, http.MethodGet, "/v1/me/usage?"+q.Encode(), a.bobToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &scoped))
		require.Len(t, scoped.Rows, 1)
		require.Equal(t, "foreign", scoped.Rows[0].Key)
		require.EqualValues(t, 900, scoped.Rows[0].Amount)
		q.Set("group_by", "resource")
		status, raw = a.request(t, http.MethodGet, "/v1/me/usage?"+q.Encode(), a.aliceToken, nil)
		require.Equal(t, http.StatusBadRequest, status, "usage keeps no free-form resource to group by: %s", raw)
	})

	t.Run("OR-J24-S05/charged-failure-replayed-past-raw-retention-is-refused-expired-and-charges-once", func(t *testing.T) {
		w := newWorld(t, behindWall(36*24*time.Hour, "the event store keeps raw events, and dates a stream's stores, by real time"), func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.BillingPolicy = &billing.BillingPolicy{BillingPolicyTerms: billing.BillingPolicyTerms{BadSpendWindows: &[]billing.BudgetWindow{{Key: "hourly", WindowSeconds: 3600, Limit: 100, Currency: "USD"}}}}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		customer := billing.CustomerID(uuid.New())
		grant := func(id string, amount int64) {
			_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: "USD", Amount: amount, Source: "critical", SourceID: id}})
			require.NoError(t, err)
		}
		failed := func(id string, amount int64) billing.UsageEvent {
			v := usageInput(customer, id, 0)
			v.Outcome, v.Amount = billing.UsageFailed, ptr(amount)
			return v
		}
		grant("grant-a", 300)
		stream := newStream()
		first := []billing.UsageEvent{failed("failed-once", 400)}
		first[0].Timestamp = w.clock.Now()
		settleUsage(t, w.alpha, stream, first...)
		// 300 past the 100 of grace is pending in its window: intake moves
		// no balance.
		balance(t, w.alpha, customer, 0, 300, 300)
		ledger, err := invoke[*billing.ListPage[billing.WalletTransaction]](t.Context(), w.alpha, "ListWalletTransactions", customer, billing.WalletTransactionListParams{Currency: "USD"})
		require.NoError(t, err)
		require.Len(t, ledger.Items, 1, "the grant alone")

		// Past raw retention grant A is empty and grant B funds the customer. The
		// gate's resend, marked so, could repeat a copy the store has dropped:
		// it is refused usage_expired, changed or not, and charges nothing.
		w.clock.Advance(36 * 24 * time.Hour)
		storedAgo(t, w, stream, 36*24*time.Hour)
		grant("grant-b", 1000)
		changed := first[0]
		changed.Amount = ptr(int64(500))
		for _, resend := range [][]billing.UsageEvent{{changed}, first} {
			out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: resend, Resend: true})
			require.Equal(t, billing.CodeUsageExpired, refusedItem(t, out, 0).Error.Code)
		}
		balance(t, w.alpha, customer, 1000, 300, 1300)

		// The resend counted nothing toward this window's grace.
		settleUsage(t, w.alpha, stream, failed("failed-next", 100))
		balance(t, w.alpha, customer, 1000, 300, 1300)

		// The first period's posting charges its window's 300, once.
		postDays(t, startFleet(t, w))
		balance(t, w.alpha, customer, 1000, 0, 1000)
		require.EqualValues(t, 300, failedCharged(t, w, customer))
	})
	t.Run("OR-J24-S36/a-meter-correction-holds-only-its-own-merchants-usage", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 100)
		usageMeter(t, w.beta, 100)
		customer, own := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		_, err := w.beta.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: "USD", Amount: 1000, Source: "critical", SourceID: "funded"}})
		require.NoError(t, err)
		_, err = w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: own, Currency: "USD", Amount: 1000, Source: "critical", SourceID: "funded"}})
		require.NoError(t, err)
		// Alpha's correction stops while it holds its usage fence.
		held, release := make(chan struct{}), make(chan struct{})
		var hold, open sync.Once
		t.Cleanup(failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
			if site.Point == failpoint.AfterFence && site.Kind == ledger.MeterCorrectionFailpointKind {
				hold.Do(func() { close(held) })
				<-release
			}
			return nil
		}))
		t.Cleanup(func() { open.Do(func() { close(release) }) })
		changed := billing.SetMeterParams{EventType: "compute", ValueProperty: "corrected-units", Aggregation: catalog.AggregationSum}
		corrected := make(chan error, 1)
		go func() {
			_, err := invoke[*billing.Meter](t.Context(), w.alpha, "SetMeter", "compute", changed)
			corrected <- err
		}()
		select {
		case <-held:
		case err := <-corrected:
			t.Fatalf("the correction finished without holding its fence: %v", err)
		case <-time.After(20 * time.Second):
			t.Fatal("the correction never reached its fence")
		}
		// Alpha's own settlement waits for the correction's transaction (its
		// usage sync first reads the merchant row the correction holds for its
		// catalog revision, before it would reach the fence).
		fence := "openrails.usage_activity:" + w.alpha.MerchantID().UUID().String() + ":compute"
		var correction int
		require.NoError(t, w.pool.QueryRow(t.Context(), `SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND granted
			AND classid::bigint = (hashtextextended($1, 0) >> 32) & 4294967295 AND objid::bigint = hashtextextended($1, 0) & 4294967295`, fence).Scan(&correction))
		settled := make(chan error, 1)
		go func() {
			_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: newStream(), Events: []billing.UsageEvent{usageInput(own, "alpha-during-correction", 2)}})
			settled <- err
		}()
		eventually(t, func() bool {
			var waiting int
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid))", correction).Scan(&waiting))
			return waiting > 0
		}, 20*time.Second, 20*time.Millisecond, "alpha's settlement waits for its own merchant's correction")
		select {
		case err := <-settled:
			t.Fatalf("alpha's settlement finished while its correction was open: %v", err)
		default:
		}
		// Beta settles usage while alpha's correction is open.
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		out, err := invoke[*billing.SyncUsageResult](ctx, w.beta, "SyncUsage", billing.SyncUsageParams{StreamID: newStream(), Events: []billing.UsageEvent{usageInput(customer, "beta-during-correction", 2)}})
		require.NoError(t, err, "another merchant's settlement waits for nothing")
		require.Empty(t, out.Refused)
		balance(t, w.beta, customer, 800, 200, 1000)
		open.Do(func() { close(release) })
		require.NoError(t, <-corrected)
		require.NoError(t, <-settled, "and settles once the correction commits")
		meter, err := invoke[*billing.Meter](t.Context(), w.alpha, "GetMeter", "compute")
		require.NoError(t, err)
		require.Equal(t, "corrected-units", meter.ValueProperty)
	})
}
