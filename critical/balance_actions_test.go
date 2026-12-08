//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/stretchr/testify/require"
)

// lowAt600 sets a merchant low-balance line of 600 USD units.
func lowAt600(w *world) {
	m := cfgMerchant(w.cfg, "alpha")
	m.MerchantSettings.BalanceNotices = &billing.BalanceNoticeSettings{LowAmounts: []billing.BalanceNoticeAmount{{Currency: walletUnit, Amount: decCredits(600)}}}
	setCfgMerchant(&w.cfg, "alpha", m)
}

func lowNotices(t *testing.T, w *world, customer billing.CustomerID) int {
	t.Helper()
	balancesChecked(t, w)
	var count int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "eventlog_events"}.Sanitize()+
		" WHERE source = 'notification' AND subject_id = $1 AND event_type = 'balance_low'", customer.UUID().String()).Scan(&count))
	return count
}

func checkLowActions(t *testing.T, w *world, customer billing.CustomerID, count int) {
	t.Helper()
	require.Len(t, balanceFacts(t, w, customer, "balance.low"), count)
	require.Equal(t, count, lowNotices(t, w, customer))
	events, err := invoke[*billing.EventPage](t.Context(), w.alpha, "ListEvents", billing.EventListParams{Types: []string{"balance.low"}, Limit: 100})
	require.NoError(t, err)
	var published int
	for _, event := range events.Data {
		var data struct {
			CustomerID string `json:"customer_id"`
		}
		require.NoError(t, json.Unmarshal(event.Data, &data))
		if data.CustomerID == customer.String() {
			published++
		}
	}
	require.Equal(t, count, published)
}

func fundForBalance(t *testing.T, w *world, amount int64, expires *time.Time) (billing.CustomerID, billing.CreditGrantID) {
	t.Helper()
	customer := billing.CustomerID(uuid.New())
	grants, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(amount), Source: "critical", SourceID: "funding-" + customer.String(), ExpiresAt: expires}})
	require.NoError(t, err)
	return customer, grants[0].ID
}

func requireDepletedNotice(t *testing.T, w *world, customer billing.CustomerID, reason string) {
	t.Helper()
	require.Len(t, balanceFacts(t, w, customer, "balance.depleted"), 1)
	var notices, matching, low int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FILTER (WHERE event_type = 'balance_depleted'), count(*) FILTER (WHERE event_type = 'balance_depleted' AND coalesce(data->>'reason', '') = $2), count(*) FILTER (WHERE event_type = 'balance_low') FROM "+pgx.Identifier{w.schema, "eventlog_events"}.Sanitize()+
		" WHERE source = 'notification' AND subject_id = $1 AND event_type IN ('balance_depleted', 'balance_low')", customer.UUID().String(), reason).Scan(&notices, &matching, &low))
	require.Equal(t, 1, notices)
	require.Equal(t, 1, matching)
	require.Zero(t, low)
}

func TestBalanceActions(t *testing.T) {
	setup := func(t *testing.T) *world {
		w := newWorld(t, lowAt600)
		meterForCapture(t, w)
		return w
	}
	usage := func(customer billing.CustomerID, key string, amount int64) billing.SyncUsageParams {
		item := walletInput(customer, key, 1)
		item.Amount = ptr(decCredits(amount))
		return billing.SyncUsageParams{SessionID: newStream(), Events: []billing.UsageEvent{item}}
	}
	t.Run("OR-J25-S40", func(t *testing.T) {
		t.Run("a-sync-whose-answer-was-lost-alerts-once-and-its-resend-not-again", func(t *testing.T) {
			w := setup(t)
			customer, _ := fundForBalance(t, w, 1000, nil)
			request := usage(customer, "crossing-usage", 500)
			failAfterCommit(t, request.SessionID)
			_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", request)
			require.Error(t, err)
			// It committed with its usage stored: the balance counts it, and
			// the check after its commit records the crossing.
			walletBalance(t, w.alpha, customer, 500, 500, 1000)
			eventually(t, func() bool { return lowNotices(t, w, customer) == 1 }, 10*time.Second, 50*time.Millisecond, "the crossing is told")
			settleUsage(t, w.alpha, request.SessionID, request.Events...)
			walletBalance(t, w.alpha, customer, 500, 500, 1000)
			checkLowActions(t, w, customer, 1)
		})
		t.Run("refund-commits-its-alert", func(t *testing.T) {
			m := newMixedSale(t, lowAt600)
			payment := m.buy(t, "pack-low-refund")
			fund(t, m.a.alpha, m.customer, "kept", 300)
			_, err := m.a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "Return the credit pack"}, openrails.WithIdempotencyKey("pack-low-return"))
			require.NoError(t, err)
			walletBalance(t, m.a.alpha, m.customer, 300, 0, 300)
			checkLowActions(t, m.a.world, m.customer, 1)
		})
		t.Run("expiry-commits-its-alert-at-the-grant-deadline", func(t *testing.T) {
			w := newWorld(t, futureNoon, lowAt600)
			fleet := quietFleet(t, w)
			lapse := w.clock.Now().Add(time.Hour)
			customer, grant := fundForBalance(t, w, 1000, &lapse)
			fund(t, w.alpha, customer, "kept", 300)
			job := balanceDeadline(t, fleet, customer, lapse)
			require.True(t, lapse.Equal(job.ScheduledAt))
			w.clock.advanceTo(lapse)
			runBalanceDeadline(t, fleet, job)
			require.EqualValues(t, 1000, grantExpired(t, w.alpha, grant))
			checkLowActions(t, w, customer, 1)
		})
		t.Run("a-deduction-before-the-expiry-post-does-not-tell-an-unposted-balance", func(t *testing.T) {
			w := newWorld(t, futureNoon, lowAt600)
			meterForCapture(t, w)
			fleet := quietFleet(t, w)
			lapse := w.clock.Now().Add(time.Hour)
			customer, _ := fundForBalance(t, w, 1000, &lapse)
			fund(t, w.alpha, customer, "kept", 300)
			job := balanceDeadline(t, fleet, customer, lapse)
			w.clock.advanceTo(lapse.Add(time.Second))
			spend(t, w.alpha, customer, "while-expiry-is-pending", 10)
			for _, event := range balanceFacts(t, w, customer, "balance.low") {
				require.Equal(t, "290", event["available_amount"], "a low event reflects the settled available amount, stored in native units")
			}
			runBalanceDeadline(t, fleet, job)
			checkLowActions(t, w, customer, 1)
			out := balanceFacts(t, w, customer, "balance.low")
			require.Equal(t, "290", out[0]["available_amount"])
		})
	})
	t.Run("OR-J25-S41/a-debit-that-crosses-no-line-enqueues-no-alert", func(t *testing.T) {
		w := setup(t)
		customer, _ := fundForBalance(t, w, 1000, nil)
		spend(t, w.alpha, customer, "above-the-line", 399)
		walletBalance(t, w.alpha, customer, 601, 399, 1000)
		checkLowActions(t, w, customer, 0)
	})
	t.Run("OR-J25-S42/an-alert-write-failure-is-retried-and-told-once", func(t *testing.T) {
		w := setup(t)
		customer, _ := fundForBalance(t, w, 1000, nil)
		restore := storageFault(t, w, w.schema, "eventlog_events", "NEW.source = 'notification' AND NEW.event_type = 'balance_low'")
		// The usage settles; its balance is checked after it committed, and
		// that check fails.
		request := usage(customer, "crossing-while-failing", 500)
		settleUsage(t, w.alpha, request.SessionID, request.Events...)
		walletBalance(t, w.alpha, customer, 500, 500, 1000)
		checkLowActions(t, w, customer, 0)
		// The check is a job queued with the usage, which runs once the
		// write succeeds.
		restore()
		quietFleet(t, w)
		eventually(t, func() bool { return lowNotices(t, w, customer) == 1 }, 30*time.Second, 100*time.Millisecond, "the queued check tells the crossing")
		checkLowActions(t, w, customer, 1)
	})
	t.Run("OR-J25-S43/expiry-without-pending-usage-needs-no-event-store", func(t *testing.T) {
		var conn *downConn
		w := newWorld(t, lowAt600, func(w *world) {
			conn = &downConn{Conn: w.deps.ClickHouse}
			w.deps.ClickHouse = conn
		})
		fleet := quietFleet(t, w)
		lapse := w.clock.Now().Add(time.Hour)
		customer, grant := fundForBalance(t, w, 1000, &lapse)
		fund(t, w.alpha, customer, "kept", 300)
		conn.down.Store(true)
		w.clock.advanceTo(lapse.Add(time.Minute))
		require.False(t, runPass(t, fleet))
		require.EqualValues(t, 1000, grantExpired(t, w.alpha, grant))
		walletBalance(t, w.alpha, customer, 300, 0, 300)
	})
	t.Run("OR-J25-S44/depletion-tells-the-host-and-the-customer-and-expiry-has-a-reason", func(t *testing.T) {
		w := setup(t)
		fleet := quietFleet(t, w)
		lapse := w.clock.Now().Add(time.Hour)
		customer, _ := fundForBalance(t, w, 1000, &lapse)
		w.clock.advanceTo(lapse.Add(time.Second))
		require.False(t, runPass(t, fleet))
		requireDepletedNotice(t, w, customer, "expired")

		m := newMixedSale(t, lowAt600)
		payment := m.buy(t, "pack-refund")
		walletBalance(t, m.a.alpha, m.customer, 25_000_000, 0, 25_000_000)
		_, err := m.a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "Return the credit pack"}, openrails.WithIdempotencyKey("pack-return"))
		require.NoError(t, err)
		walletBalance(t, m.a.alpha, m.customer, 0, 0, 0)
		requireDepletedNotice(t, m.a.world, m.customer, "")
	})
	t.Run("OR-J25-S50/a-lapsing-grant-with-a-running-charge-tells-the-host", func(t *testing.T) {
		w := newWorld(t, futureNoon)
		fleet := quietFleet(t, w)
		lapse := w.clock.Now().Add(100 * time.Second)
		customer, grant := fundForBalance(t, w, 1000, &lapse)
		_, err := w.alpha.UsageSessions().Start(t.Context(), billing.StartUsageSessionParams{Reference: "lapse-running-balance", CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(3600)})
		require.NoError(t, err)
		w.clock.advanceTo(lapse.Add(time.Second))
		require.False(t, runPass(t, fleet))
		require.EqualValues(t, 900, grantExpired(t, w.alpha, grant))
		requireDepletedNotice(t, w, customer, "expired")
	})
	t.Run("OR-J25-S52/an-alert-is-told-once-a-crossing-and-re-arms-above-its-line-or-at-a-new-line", func(t *testing.T) {
		w := setup(t)
		customer, _ := fundForBalance(t, w, 1000, nil)
		depleted := func() int { return len(balanceFacts(t, w, customer, "balance.depleted")) }
		spend(t, w.alpha, customer, "first-crossing", 500)
		checkLowActions(t, w, customer, 1)
		w.clock.Advance(time.Second)
		spend(t, w.alpha, customer, "still-low", 10)
		checkLowActions(t, w, customer, 1)
		// Back above the line, the alert re-arms: the next crossing is told.
		fund(t, w.alpha, customer, "above-the-line", 600)
		w.clock.Advance(time.Second)
		spend(t, w.alpha, customer, "second-crossing", 600)
		walletBalance(t, w.alpha, customer, 490, 1110, 1600)
		checkLowActions(t, w, customer, 2)
		w.clock.Advance(time.Second)
		spend(t, w.alpha, customer, "spent-out", 490)
		require.Equal(t, 1, depleted())
		checkLowActions(t, w, customer, 2)
		// A changed low line re-tells low at it, and never depleted.
		setLine := func(amount *int64) {
			t.Helper()
			var dec *catalog.Decimal
			if amount != nil {
				dec = ptr(decCredits(*amount))
			}
			_, err := w.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{LowBalanceLines: []billing.LowBalanceLine{{Currency: walletUnit, Amount: dec}}})
			require.NoError(t, err)
		}
		setLine(ptr(int64(700)))
		checkLowActions(t, w, customer, 3)
		require.Equal(t, 1, depleted(), "depleted ignores the low line")
		// A line changed back is a new line too.
		setLine(nil)
		checkLowActions(t, w, customer, 4)
		require.Equal(t, 1, depleted())
	})
	t.Run("concurrent-debits-send-one-alert-and-funding-rearms-it", func(t *testing.T) {
		w := setup(t)
		customer, _ := fundForBalance(t, w, 1000, nil)
		start := make(chan struct{})
		settled := make(chan error, 2)
		for _, key := range []string{"one", "two"} {
			request := usage(customer, key, 300)
			go func() {
				<-start
				_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", request)
				settled <- err
			}()
		}
		close(start)
		for range 2 {
			require.NoError(t, <-settled)
		}
		walletBalance(t, w.alpha, customer, 400, 600, 1000)
		checkLowActions(t, w, customer, 1)
		w.clock.Advance(time.Second)
		spend(t, w.alpha, customer, "still-low", 10)
		checkLowActions(t, w, customer, 1)
		fund(t, w.alpha, customer, "recover", 600)
		w.clock.Advance(time.Second)
		spend(t, w.alpha, customer, "next-crossing", 400)
		walletBalance(t, w.alpha, customer, 590, 1010, 1600)
		checkLowActions(t, w, customer, 2)
	})

	t.Run("OR-J25-S303/a-balance-check-waits-on-no-account-whose-alerts-it-leaves-as-they-are", func(t *testing.T) {
		w := setup(t)
		customer, _ := fundForBalance(t, w, 1000, nil)
		// The account's first usage queues its posting, writing its row; a
		// queued account is only held by key share.
		syncUsage(t, w.alpha, usage(customer, "queued", 50))
		// Another transaction holds the account until it commits, as a spend
		// or another sync's check of it does.
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(t.Context(), "SELECT 1 FROM "+pgx.Identifier{w.schema, "credit_balances"}.Sanitize()+
			" WHERE merchant_id = $1 AND customer_id = $2 AND currency = $3 FOR NO KEY UPDATE", w.alpha.MerchantID().UUID(), customer.UUID(), walletUnit)
		require.NoError(t, err)
		// Above the line, the sync's check reads the account's alerts and
		// changes nothing: it does not wait.
		started := time.Now()
		syncUsage(t, w.alpha, usage(customer, "above-the-line", 100))
		require.Less(t, time.Since(started), time.Second, "the check waits on no account whose alerts stay")
		checkLowActions(t, w, customer, 0)
		require.NoError(t, tx.Rollback(t.Context()))
		// At the line, it tells the crossing once.
		syncUsage(t, w.alpha, usage(customer, "to-the-line", 250))
		walletBalance(t, w.alpha, customer, 600, 400, 1000)
		checkLowActions(t, w, customer, 1)
	})
}
