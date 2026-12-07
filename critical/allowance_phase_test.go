//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/modules/allowances"
)

// Every fixed allowance window is the customer's own: the UTC calendar's
// grid (lengths from the epoch, weeks from a Monday, months from the 1st)
// shifted by a phase derived from the customer's id alone. Resets spread
// over the period, and a customer idle for months comes back to the same
// schedule with nothing stored for the gap. The customers below have the
// phases the allowances package's vectors pin, so these scenarios read
// their resets from the calendar, not from the code under test.
var (
	// saturdayEvening's weeks start Saturday 19:00, its hours at :31 and its
	// minutes at :31.
	saturdayEvening = billing.CustomerID(uuid.MustParse("00000000-0000-0000-0000-000000000001"))
	// sundayMorning's weeks start Sunday 04:00, its hours at :04.
	sundayMorning = billing.CustomerID(uuid.MustParse("0193a5b2-7c4e-7d1a-9f3b-2c5d6e7f8a90"))
	// the28th's months start on the 28th at 16:00.
	the28th = billing.CustomerID(uuid.MustParse("00000000-0000-0000-0000-00000000007b"))
)

// phaseCatalog has a vote a week, two calls a minute and a hundred pages a
// month, each on its own meter.
const phaseCatalog = `schema_version: 1
meters:
  votes: {event_type: vote, aggregation: count}
  calls: {event_type: call, aggregation: count}
  pages: {event_type: page, aggregation: count}
allowances:
  votes: {meter: votes, amount: "1", usage_period: {interval: "1 week"}}
  calls: {meter: calls, amount: "2", usage_period: {interval: "1 minute"}}
  pages: {meter: pages, amount: "100", usage_period: {interval: "1 month"}}
`

const week = 7 * 24 * time.Hour

// mondays is a Monday, where the calendar's weeks tile from.
var mondays = time.Date(1970, 1, 5, 0, 0, 0, 0, time.UTC)

// shifted is the start of the window of width that holds at, on the grid
// from origin shifted by offset.
func shifted(at, origin time.Time, offset, width time.Duration) time.Time {
	from := origin.Add(offset)
	return from.Add(at.Sub(from) / width * width)
}

func TestAllowancePhases(t *testing.T) {
	t.Run("OR-J23-S179/two-customers-weekly-windows-differ-and-each-keeps-its-own-across-a-long-idle-gap", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, phaseCatalog)
		w.clock.advanceTo(nextWeekday(w, time.Saturday))
		weeks := map[billing.CustomerID]time.Time{
			saturdayEvening: shifted(w.clock.Now(), mondays, 139*time.Hour, week),
			sundayMorning:   shifted(w.clock.Now(), mondays, 148*time.Hour, week),
		}
		require.False(t, weeks[saturdayEvening].Equal(weeks[sundayMorning]), "their weeks start apart")
		for customer, start := range weeks {
			line := customerAllowance(t, w.alpha, customer, "votes")
			sameInstant(t, start, *line.WindowStartsAt)
			sameInstant(t, start.Add(week), *line.ResetsAt)
			require.Nil(t, consumeOne(t, w.alpha, customer, uuid.NewString(), "vote").Refusal)
			refused := consumeOne(t, w.alpha, customer, uuid.NewString(), "vote").Refusal
			require.NotNil(t, refused)
			require.Equal(t, billing.DenyAllowanceExhausted, refused.DenyCode)
			sameInstant(t, start.Add(week), *refused.ResetsAt)
		}

		// Saturday 19:00 resets one customer; the other waits for Sunday
		// 04:00.
		w.clock.advanceTo(weeks[saturdayEvening].Add(week + time.Second))
		require.Nil(t, consumeOne(t, w.alpha, saturdayEvening, uuid.NewString(), "vote").Refusal)
		require.NotNil(t, consumeOne(t, w.alpha, sundayMorning, uuid.NewString(), "vote").Refusal)
		w.clock.advanceTo(weeks[sundayMorning].Add(week + time.Second))
		require.Nil(t, consumeOne(t, w.alpha, sundayMorning, uuid.NewString(), "vote").Refusal)

		// Twenty weeks and three days idle: each comes back to its own
		// week, full, though its grant was stored months ago.
		w.clock.Advance(20*week + 3*24*time.Hour)
		for customer, start := range weeks {
			line := customerAllowance(t, w.alpha, customer, "votes")
			require.Zero(t, line.WindowStartsAt.Sub(start)%week, "the same weekday and hour")
			sameInstant(t, shifted(w.clock.Now(), start, 0, week), *line.WindowStartsAt)
			require.Equal(t, decQty(qty("1")), line.Remaining)
			require.Nil(t, consumeOne(t, w.alpha, customer, uuid.NewString(), "vote").Refusal)
		}
	})

	t.Run("OR-J23-S174/a-monthly-window-starts-by-the-28th-in-every-month", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, phaseCatalog)
		now := w.clock.Now().UTC()
		feb := time.Date(now.Year()+1, time.February, 28, 20, 0, 0, 0, time.UTC)
		w.clock.advanceTo(feb)
		line := customerAllowance(t, w.alpha, the28th, "pages")
		sameInstant(t, time.Date(feb.Year(), time.February, 28, 16, 0, 0, 0, time.UTC), *line.WindowStartsAt)
		sameInstant(t, time.Date(feb.Year(), time.March, 28, 16, 0, 0, 0, time.UTC), *line.ResetsAt)

		// Any customer's month starts on the hour by the 28th and runs a
		// calendar month.
		for range 20 {
			line := customerAllowance(t, w.alpha, billing.CustomerID(uuid.New()), "pages")
			start := line.WindowStartsAt.UTC()
			require.LessOrEqual(t, start.Day(), 28, "%s", start)
			require.Zero(t, start.Sub(start.Truncate(time.Hour)))
			sameInstant(t, start.AddDate(0, 1, 0), *line.ResetsAt)
			require.False(t, w.clock.Now().Before(start))
		}
	})

	t.Run("OR-J23-S175/a-credit-allowance-issues-each-of-the-customers-own-weeks", func(t *testing.T) {
		w, _ := creditsWorld(t, apiCredits)
		customer := sundayMorning
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*60)
		start := shifted(w.clock.Now(), mondays, 148*time.Hour, week)
		ownRead(t, w, customer)
		issued := issuedCredits(t, w, customer)
		require.Len(t, issued, 1)
		requireWeek(t, issued[0], start, 100*credit)

		w.clock.advanceTo(start.Add(week - time.Minute))
		ownRead(t, w, customer)
		require.Len(t, issuedCredits(t, w, customer), 1, "its own week has not ended")
		w.clock.advanceTo(start.Add(week + time.Minute))
		ownRead(t, w, customer)
		issued = issuedCredits(t, w, customer)
		require.Len(t, issued, 2)
		requireWeek(t, issued[1], start.Add(week), 100*credit)
	})

	t.Run("OR-J23-S176/a-minute-window-resets-at-the-customers-own-second", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, phaseCatalog)
		at := w.clock.Now().UTC().Truncate(time.Minute).Add(time.Minute + 29*time.Second)
		w.clock.advanceTo(at)
		call := func() *billing.Refusal {
			return consumeOne(t, w.alpha, saturdayEvening, uuid.NewString(), "call").Refusal
		}
		require.Nil(t, call())
		require.Nil(t, call())
		refused := call()
		require.NotNil(t, refused)
		require.Equal(t, billing.DenyAllowanceExhausted, refused.DenyCode)
		sameInstant(t, at.Add(2*time.Second), *refused.ResetsAt)
		line := customerAllowance(t, w.alpha, saturdayEvening, "calls")
		sameInstant(t, at.Add(-58*time.Second), *line.WindowStartsAt)

		w.clock.advanceTo(at.Add(2 * time.Second))
		require.Nil(t, call(), "its minute turned at :31")
	})

	t.Run("OR-J23-S177/a-merchant-limits-windows-are-each-customers-own", func(t *testing.T) {
		w := newWorld(t, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.Limits = map[string]billing.Limit{"calls-per-hour": {Meter: "api-calls", Amount: "1", UsagePeriod: billing.LimitPeriod{Interval: "1 hour"}}}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		applyAllowances(t, w.alpha, "schema_version: 1\nmeters:\n  api-calls: {event_type: api-call, aggregation: count}\n")
		at := w.clock.Now().UTC().Truncate(time.Hour).Add(time.Hour + 3*time.Minute + 30*time.Second)
		w.clock.advanceTo(at)
		limit := "limit:calls-per-hour"
		resets := map[billing.CustomerID]time.Time{sundayMorning: at.Add(30 * time.Second), saturdayEvening: at.Add(27*time.Minute + 30*time.Second)}
		for customer, reset := range resets {
			require.Nil(t, consumeOne(t, w.alpha, customer, uuid.NewString(), "api-call").Refusal)
			refused := consumeOne(t, w.alpha, customer, uuid.NewString(), "api-call").Refusal
			require.NotNil(t, refused)
			require.Equal(t, &limit, refused.Allowance)
			sameInstant(t, reset, *refused.ResetsAt)
			sameInstant(t, reset.Add(-time.Hour), *customerAllowance(t, w.alpha, customer, limit).WindowStartsAt)
		}

		w.clock.advanceTo(at.Add(time.Minute))
		require.Nil(t, consumeOne(t, w.alpha, sundayMorning, uuid.NewString(), "api-call").Refusal, "its hour turned at :04")
		require.Equal(t, &limit, consumeOne(t, w.alpha, saturdayEvening, uuid.NewString(), "api-call").Refusal.Allowance, "its hour turns at :31")
	})

	t.Run("OR-J23-S178/a-document-naming-a-usage-period-anchor-is-refused-as-removed", func(t *testing.T) {
		for _, anchor := range []string{"calendar", "subscription", "first_use"} {
			_, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nmeters:\n  votes: {event_type: vote, aggregation: count}\nallowances:\n  votes: {meter: votes, amount: \"1\", usage_period: {interval: \"1 week\", anchor: " + anchor + "}}\n"))
			require.ErrorContains(t, err, "usage_period.anchor is gone", anchor)
		}
		a, _ := newPSPWorld(t)
		status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, json.RawMessage(`{"schema_version": 1, "meters": {"votes": {"event_type": "vote", "aggregation": "count"}},
			"allowances": {"votes": {"meter": "votes", "amount": "1", "usage_period": {"interval": "5 hours", "anchor": "first_use"}}}}`))
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), "usage_period.anchor is gone")
	})
}

// customerWindow is the customer's window of a fixed usage period of
// interval that holds at, as every reader places it.
func customerWindow(t testing.TB, customer billing.CustomerID, interval string, at time.Time) (start, end time.Time) {
	t.Helper()
	p, err := catalog.UsagePeriod{Interval: interval}.Normalized()
	require.NoError(t, err)
	window, err := allowances.Locate(p, allowances.Anchors{Customer: customer.UUID()}, at)
	require.NoError(t, err)
	return window.StartsAt, *window.EndsAt
}

// nextReset is when the customer's window of interval that holds the
// world's now ends.
func nextReset(t testing.TB, w *world, customer billing.CustomerID, interval string) time.Time {
	t.Helper()
	_, end := customerWindow(t, customer, interval, w.clock.Now())
	return end
}

// startOfWindow moves the clock a second into the customer's next window of
// interval and answers that window's start.
func startOfWindow(w *world, customer billing.CustomerID, interval string) time.Time {
	w.clock.t.Helper()
	start := nextReset(w.clock.t, w, customer, interval)
	w.clock.advanceTo(start.Add(time.Second))
	return start
}
