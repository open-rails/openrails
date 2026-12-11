//go:build integration

package critical_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// undateKnownThrough leaves alpha's PSP key never read and failing since
// failed: stale, with no evidence.
func undateKnownThrough(t *testing.T, a *authorityWorld, key string, failed time.Time) {
	t.Helper()
	staleKnownThrough(t, a, key, nil, failed)
}

// readThrough leaves alpha's PSP key last read at at and failing since: stale,
// known through at.
func readThrough(t *testing.T, a *authorityWorld, key string, at time.Time) {
	t.Helper()
	staleKnownThrough(t, a, key, &at, at)
}

// disconnectPSP restarts alpha's engine with PSP key's credentials removed,
// as an operator removing them does, and serves it: the PSP cannot be read.
func disconnectPSP(t *testing.T, a *authorityWorld, key string) {
	t.Helper()
	m := cfgMerchant(a.cfg, "alpha")
	psps := billing.PSPs{}
	for k, c := range m.PSPs {
		if k == key {
			c.Secrets = nil
		}
		psps[k] = c
	}
	m.PSPs = psps
	restartAlpha(t, a, m)
	require.False(t, pspReadable(t, a.alpha, key))
	// Its catch-up finds it cannot be read: stale from now.
	require.NoError(t, worldVerifier(a.world).CatchUp(t.Context(), a.alpha.MerchantID(), pspIDOf(t, a.alpha, key).UUID()))
}

// restartAlpha restarts alpha's engine on declaration m, as an operator
// changing it does, and serves it. No fleet runs on it.
func restartAlpha(t *testing.T, a *authorityWorld, m billing.MerchantDeclaration) {
	t.Helper()
	require.NoError(t, a.engine.Close(t.Context()))
	setCfgMerchant(&a.cfg, "alpha", m)
	var err error
	a.engine, err = embedded.New(t.Context(), a.cfg, a.deps)
	require.NoError(t, err)
	a.applyAllowances()
	a.alpha, err = declaredMerchant(a.engine, "alpha")
	require.NoError(t, err)
	a.beta, err = declaredMerchant(a.engine, "beta")
	require.NoError(t, err)
	a.serve(t)
	a.alphaRemote = a.remote(t, a.alpha.MerchantID(), a.alphaKey.Secret)
	a.betaRemote = a.remote(t, a.beta.MerchantID(), a.betaKey.Secret)
}

// readThenStale is alpha's NMI book imported and read at its as_of, its
// credentials removed since, and passed 24 days later, NMI having renewed
// every member meanwhile.
func readThenStale(t *testing.T) (*authorityWorld, legacyNMIBook) {
	t.Helper()
	a, p := newNMIWorld(t)
	b := importNMIBook(t, a, p, 3*24*time.Hour, 10*24*time.Hour)
	disconnectPSP(t, a, "nmi")
	fleet := quietFleet(t, a.world)
	catchUpsSettled(t, fleet)
	a.clock.Advance(24 * 24 * time.Hour)
	p.core.RunDue()
	require.NoError(t, p.persist(t.Context()))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	catchUpsSettled(t, fleet)
	return a, b
}

func staleKnownThrough(t *testing.T, a *authorityWorld, key string, readAt *time.Time, failed time.Time) {
	t.Helper()
	var psp billing.PSPID
	page, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	for _, item := range page.Items {
		if item.Key == key {
			psp = item.ID
		}
	}
	require.False(t, psp.IsZero(), "no PSP %s", key)
	table := pgx.Identifier{a.schema, "psp_sync_state"}.Sanitize()
	_, err = a.pool.Exec(t.Context(), "DELETE FROM "+table+" WHERE merchant_id = $1 AND psp_id = $2", a.alpha.MerchantID().UUID(), psp.UUID())
	require.NoError(t, err)
	_, err = a.pool.Exec(t.Context(), "INSERT INTO "+table+" (merchant_id, psp_id, read_at, failing_since, failed_at, failure, stale_since) VALUES ($1, $2, $3, $4, $4, 'not_configured', $4)",
		a.alpha.MerchantID().UUID(), psp.UUID(), readAt, failed)
	require.NoError(t, err)
}

// freshnessOf is the entry of PSP key in a metrics read's freshness.
func freshnessOf(t *testing.T, res *billing.MetricsResult, key string) billing.PSPKnownThrough {
	t.Helper()
	for _, f := range res.Freshness {
		if f.Key == key {
			return f
		}
	}
	t.Fatalf("no freshness for %s", key)
	return billing.PSPKnownThrough{}
}

// undatedReads queries a tile's and a chart's figures over window, under
// filters; MRR, which no psp filters, only without.
func undatedReads(t *testing.T, client *openrails.Client, window *billing.MetricsRange, filters map[string][]string) []*billing.MetricsResult {
	t.Helper()
	queries := []billing.QueryMetricsParams{
		{Measures: []string{"cash"}, Range: window, Filters: filters},
		{Measures: []string{"cash", "payments"}, By: []string{"time"}, Grain: "day", Range: window, Filters: filters},
	}
	if filters == nil {
		queries = append(queries, billing.QueryMetricsParams{Measures: []string{"mrr"}, Range: window})
	}
	var out []*billing.MetricsResult
	for _, q := range queries {
		res, err := invoke[*billing.MetricsResult](t.Context(), client, "QueryMetrics", q)
		require.NoError(t, err)
		out = append(out, res)
	}
	return out
}

// measureCells is every measure cell of res's rows.
func measureCells(res *billing.MetricsResult) []any {
	var out []any
	for _, row := range res.Rows {
		for i, c := range res.Columns {
			if c.Kind == "measure" {
				out = append(out, row[i])
			}
		}
	}
	return out
}

// pspIDOf is alpha's PSP key's id.
func pspIDOf(t *testing.T, client *openrails.Client, key string) billing.PSPID {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), client, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	for _, item := range page.Items {
		if item.Key == key {
			return item.ID
		}
	}
	t.Fatalf("no PSP %s", key)
	return billing.PSPID{}
}

// staleAndLive is alpha with an imported book on a connected NMI PSP, read
// through now; with stale, a second book first, on nmi, read at its as_of
// and its credentials removed since (the connected one is then live). NMI
// renewed every member meanwhile.
func staleAndLive(t *testing.T, stale bool, configure ...func(*world)) (a *authorityWorld, nmi, live legacyNMIBook) {
	t.Helper()
	// The world's card vault names nmi: without a stale book, nmi is the
	// connected PSP.
	liveKey := "nmi"
	if stale {
		liveKey = "live"
	}
	a, p := newNMIWorld(t, append([]func(*world){func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.PSPs = billing.PSPs{liveKey: billing.NMIPSP{GatewayID: "critical-" + liveKey, Environment: billing.EnvironmentTest, SecurityKey: "critical-nmi-key",
			WebhookSigningSecret: "critical-nmi-webhook", TokenizationKey: "critical-collect-key"}.PSPConfig()}
		if stale {
			m.PSPs["nmi"] = billing.NMIPSP{GatewayID: "critical-nmi", Environment: billing.EnvironmentTest, SecurityKey: "critical-stale-key",
				WebhookSigningSecret: "critical-stale-webhook", TokenizationKey: "critical-stale-collect"}.PSPConfig()
		}
		setCfgMerchant(&w.cfg, "alpha", m)
	}}, configure...)...)
	if stale {
		nmi = importNMIBookAs(t, a, p, "nmi", 3*24*time.Hour, 10*24*time.Hour)
	}
	live = importNMIBookAs(t, a, p, liveKey, 3*24*time.Hour)
	if stale {
		disconnectPSP(t, a, "nmi")
	}
	fleet := quietFleet(t, a.world)
	catchUpsSettled(t, fleet)
	if stale {
		// nmi was last read at its book's as_of and cannot be read since.
		readThrough(t, a, "nmi", nmi.asOf)
	}
	// What the books queued before the fleet started (live's history read
	// among it) runs before business time jumps: run after, it would read
	// the 24 days ahead as its own past.
	workSettled(t, fleet)
	a.clock.Advance(24 * 24 * time.Hour)
	p.core.RunDue()
	require.NoError(t, p.persist(t.Context()))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	renewalRead(t, a, fleet, live)
	catchUpsSettled(t, fleet)
	require.True(t, pspFreshness(t, a.alpha, liveKey).Current)
	return a, nmi, live
}

// renewalRead waits for live's first member to be read renewed: active,
// paid past its due. Otherwise it fails naming what it last saw and the
// work left: the member, its queued reads and every unfinished job.
func renewalRead(t *testing.T, a *authorityWorld, fleet *river.Client[pgx.Tx], live legacyNMIBook) {
	t.Helper()
	var last string
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		sub, err := a.alpha.Subscriptions().Get(t.Context(), live.subs[0])
		if err != nil {
			last = err.Error()
			continue
		}
		if sub.Status == billing.SubscriptionActive && sub.CurrentPeriodEndsAt.After(live.dues[0]) {
			return
		}
		last = fmt.Sprintf("%s through %v", sub.Status, sub.CurrentPeriodEndsAt)
	}
	rows, err := a.pool.Query(t.Context(), "SELECT array_to_string(reasons, ','), due_at, attempts, coalesce(last_error, '') FROM "+pgx.Identifier{a.schema, "psp_reads"}.Sanitize()+" WHERE merchant_id = $1", a.alpha.MerchantID().UUID())
	require.NoError(t, err)
	var reads []string
	for rows.Next() {
		var reason, lastError string
		var due time.Time
		var attempts int
		require.NoError(t, rows.Scan(&reason, &due, &attempts, &lastError))
		reads = append(reads, fmt.Sprintf("%s due %s after %d: %s", reason, due.UTC().Format(time.RFC3339), attempts, lastError))
	}
	require.NoError(t, rows.Err())
	var verification string
	err = a.pool.QueryRow(t.Context(), "SELECT format('queued at %s, %s reads, last at %s: %s', created_at, attempts, last_read_at, last_error) FROM "+
		pgx.Identifier{a.schema, "psp_reads"}.Sanitize()+" WHERE merchant_id = $1 AND subscription_id = $2 AND 'unverified' = ANY(reasons)", a.alpha.MerchantID().UUID(), live.subs[0].UUID()).Scan(&verification)
	if err != nil {
		verification = err.Error()
	}
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().States(rivertype.JobStateAvailable, rivertype.JobStatePending,
		rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled).First(100))
	require.NoError(t, err)
	var waiting []string
	for _, j := range jobs.Jobs {
		waiting = append(waiting, fmt.Sprintf("%s %s at %s %v", j.Kind, j.State, j.ScheduledAt.UTC().Format(time.RFC3339), j.Errors))
	}
	var payments, changes []string
	rows, err = a.pool.Query(t.Context(), "SELECT occurred_at, amount, COALESCE(status, 'charge') FROM "+pgx.Identifier{a.schema, "payments"}.Sanitize()+
		" WHERE merchant_id = $1 AND subscription_id = $2 ORDER BY occurred_at", a.alpha.MerchantID().UUID(), live.subs[0].UUID())
	require.NoError(t, err)
	for rows.Next() {
		var at time.Time
		var amount int64
		var status string
		require.NoError(t, rows.Scan(&at, &amount, &status))
		payments = append(payments, fmt.Sprintf("%s %d %s", at.UTC().Format(time.RFC3339), amount, status))
	}
	require.NoError(t, rows.Err())
	rows, err = a.pool.Query(t.Context(), "SELECT kind, coalesce(from_status, ''), coalesce(to_status, ''), to_current_period_ends_at FROM "+pgx.Identifier{a.schema, "subscription_changes"}.Sanitize()+
		" WHERE merchant_id = $1 AND subscription_id = $2 ORDER BY occurred_at, id", a.alpha.MerchantID().UUID(), live.subs[0].UUID())
	require.NoError(t, err)
	for rows.Next() {
		var kind, from, to string
		var end *time.Time
		require.NoError(t, rows.Scan(&kind, &from, &to, &end))
		changes = append(changes, fmt.Sprintf("%s %s->%s through %v", kind, from, to, end))
	}
	require.NoError(t, rows.Err())
	t.Fatalf("live's renewal is not read: the member is %s (due %s, clock %s); verification %s; reads %q; jobs %q; payments %q; changes %q", last,
		live.dues[0].UTC().Format(time.RFC3339), a.clock.Now().UTC().Format(time.RFC3339), verification, reads, waiting, payments, changes)
}

// workSettled waits until the fleet's billing queue has nothing to run within
// the next half minute of its River clock: no job waiting, running, or
// snoozed or retrying for sooner.
func workSettled(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	var due []string
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Queues(queueBilling).States(rivertype.JobStateAvailable, rivertype.JobStatePending,
			rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled).First(100))
		require.NoError(t, err)
		due = due[:0]
		soon := riverNow(fleet).Add(30 * time.Second)
		for _, j := range jobs.Jobs {
			if j.ScheduledAt.Before(soon) {
				due = append(due, fmt.Sprintf("%s %s", j.Kind, j.State))
			}
		}
		if len(due) == 0 {
			return
		}
	}
	t.Fatalf("the queued work never settled: %q", due)
}

// cashByDay is the cash series over window under filters, by bucket.
func cashByDay(t *testing.T, client *openrails.Client, window *billing.MetricsRange, filters map[string][]string) map[time.Time]any {
	t.Helper()
	out := map[time.Time]any{}
	for _, row := range metricTable(t, client, billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"time"}, Grain: "day", Range: window, Filters: filters}) {
		bucket, err := time.Parse(time.RFC3339, row["time"].(string))
		require.NoError(t, err)
		out[bucket] = row["cash"]
	}
	return out
}

func TestKnownThroughMetrics(t *testing.T) {
	t.Run("OR-J42-S46/a-total-is-known-only-through-its-earliest-psp-and-a-figure-is-its-last-known-value", func(t *testing.T) {
		a, nmi, live := staleAndLive(t, true)
		now := a.clock.Now().UTC()
		window := &billing.MetricsRange{From: nmi.asOf.Add(-30 * 24 * time.Hour).Format(time.RFC3339), To: now.Add(time.Second).Format(time.RFC3339)}

		// The total is unknown from nmi's known-through, though live's
		// renewal is known: never zero, never carried forward.
		total := cashByDay(t, a.alpha, window, nil)
		var known, unknown int
		for bucket, cash := range total {
			if bucket.Before(nmi.asOf) {
				require.NotNil(t, cash, "cash on %s is known", bucket)
				known++
				continue
			}
			require.Nil(t, cash, "cash on %s sums nmi, past its known-through", bucket)
			unknown++
		}
		require.Positive(t, known)
		require.Positive(t, unknown)
		mrr, err := invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"mrr"}, By: []string{"time"}, Grain: "day", Range: window})
		require.NoError(t, err)
		require.NotNil(t, mrr.KnownThrough)
		require.True(t, mrr.KnownThrough.Equal(nmi.asOf), "the series turns unknown at nmi's known-through, not %s", mrr.KnownThrough)
		for _, row := range mrr.Rows {
			bucket, err := time.Parse(time.RFC3339, row[0].(string))
			require.NoError(t, err)
			if !bucket.Before(nmi.asOf) {
				require.Nil(t, row[len(row)-1], "MRR on %s is unknown, not carried forward", bucket)
			}
		}

		// Filtered to live, its own series is complete, its renewal in it.
		only := map[string][]string{"psp": {pspIDOf(t, a.alpha, "live").String()}}
		series := cashByDay(t, a.alpha, window, only)
		var after int64
		for bucket, cash := range series {
			require.NotNil(t, cash, "live's cash on %s is known", bucket)
			if !bucket.Before(nmi.asOf) {
				after += whole(t, cash)
			}
		}
		require.EqualValues(t, 10_000_000, after, "live's renewal after nmi's known-through counts in its own series")
		res, err := invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"time"}, Grain: "day", Range: window, Filters: only})
		require.NoError(t, err)
		require.Nil(t, res.KnownThrough, "live is complete")

		// A figure is its last known value, as of nmi's known-through.
		for _, measure := range []string{"mrr", "subscribers"} {
			res, err := invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{measure}, Range: &billing.MetricsRange{Last: "30d"}})
			require.NoError(t, err)
			require.NotNil(t, res.KnownThrough, measure)
			require.True(t, res.KnownThrough.Equal(nmi.asOf), "%s as of nmi's known-through, not %s", measure, res.KnownThrough)
			rows := metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{measure}, Range: &billing.MetricsRange{Last: "30d"}})
			require.Len(t, rows, 1)
			want := int64(3)
			if measure == "mrr" {
				want = 3 * 10_000_000
			}
			require.EqualValues(t, want, whole(t, rows[0][measure]), "%s of every member as of nmi's known-through", measure)
		}
		_ = live
	})

	t.Run("OR-J42-S54/a-series-bucket-a-stale-psps-known-through-falls-in-reads-through-it-as-the-figure-does", func(t *testing.T) {
		a, nmi, live := staleAndLive(t, true)
		now := a.clock.Now().UTC()
		window := &billing.MetricsRange{From: nmi.asOf.Add(-30 * 24 * time.Hour).Format(time.RFC3339), To: now.Add(time.Second).Format(time.RFC3339)}
		figure := whole(t, only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, Range: window}))["cash"])
		// One bucket holds nmi's known-through and live's renewal after it:
		// it reads through the known-through, as the figure does, never the
		// renewal nmi's gap may hide others beside.
		var series int64
		var sawKnownBucket bool
		for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"time"}, Grain: "year", Range: window}) {
			bucket, err := time.Parse(time.RFC3339, row["time"].(string))
			require.NoError(t, err)
			if !bucket.Before(nmi.asOf) {
				require.Nil(t, row["cash"], "a bucket starting at or after the known-through is unknown")
				continue
			}
			require.NotNil(t, row["cash"], "the bucket of the known-through is known through it")
			sawKnownBucket = true
			series += whole(t, row["cash"])
		}
		require.True(t, sawKnownBucket, "the year bucket holding nmi's known-through is present")
		require.Equal(t, figure, series, "the chart and the figure agree")
		require.True(t, live.dues[0].After(nmi.asOf), "live renewed after nmi's known-through")

		// So does a level: its bucket reads it at the known-through, as its
		// figure is.
		usd := map[string][]string{"currency": {"USD"}}
		level := whole(t, only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr"}, Range: window, Filters: usd}))["mrr"])
		var last any
		for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr"}, By: []string{"time"}, Grain: "year", Range: window, Filters: usd}) {
			if row["mrr"] != nil {
				last = row["mrr"]
			}
		}
		require.NotNil(t, last, "the bucket of the known-through is known through it")
		require.Equal(t, level, whole(t, last), "MRR's chart ends at its figure")
	})
	t.Run("OR-J42-S47/with-every-psp-current-no-figure-is-dated-and-no-point-is-missing", func(t *testing.T) {
		a, _, live := staleAndLive(t, false)
		now := a.clock.Now().UTC()
		window := &billing.MetricsRange{From: live.asOf.Add(-30 * 24 * time.Hour).Format(time.RFC3339), To: now.Add(time.Second).Format(time.RFC3339)}
		for bucket, cash := range cashByDay(t, a.alpha, window, nil) {
			require.NotNil(t, cash, "cash on %s is known", bucket)
		}
		for _, q := range []billing.QueryMetricsParams{
			{Measures: []string{"mrr"}, Range: &billing.MetricsRange{Last: "30d"}},
			{Measures: []string{"mrr"}, By: []string{"time"}, Grain: "day", Range: window},
		} {
			res, err := invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", q)
			require.NoError(t, err)
			require.Nil(t, res.KnownThrough)
			for _, cell := range measureCells(res) {
				require.NotNil(t, cell)
			}
		}
	})

	t.Run("OR-J42-S48/console-notes-what-is-out-of-date-beside-the-range-and-draws-it-missing", func(t *testing.T) {
		// The console judges a figure stale on the browser's wall clock: the
		// world's 24 days end before it, its day still at UTC midnight.
		a, _, _ := staleAndLive(t, true, func(w *world) {
			behindWall(26*24*time.Hour, "the console judges staleness on the browser's wall clock")(w)
			w.clock.advanceTo(w.clock.nextLocalMidnight(time.UTC))
		})
		staff := consoleStaff(t, a, "console-metrics", billing.MerchantMetricsRead, billing.MerchantConfigRead)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}}, nil, "console-dashboard-notes-what-is-out-of-date")
		require.NotZero(t, counts["POST /v1/metrics/batch"], "the dashboard reads its widgets")
	})

	t.Run("OR-J42-S45/a-psp-with-data-and-no-known-through-reads-null-and-dates-no-figure", func(t *testing.T) {
		// legacy's book is never read: it adds nothing to any figure, and the
		// figures summing it are unknown. nmi's is read at its as_of, its
		// credentials removed since.
		a, p := newNMIWorld(t, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.PSPs = billing.PSPs{
				"nmi": billing.NMIPSP{GatewayID: "critical-nmi", Environment: billing.EnvironmentTest, SecurityKey: "critical-nmi-key",
					WebhookSigningSecret: "critical-nmi-webhook", TokenizationKey: "critical-collect-key"}.PSPConfig(),
				"legacy": billing.NMIPSP{GatewayID: "critical-legacy", Environment: billing.EnvironmentTest}.PSPConfig(),
			}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		legacy := importNMIBookAs(t, a, p, "legacy", 5*24*time.Hour)
		a.clock.Advance(24 * time.Hour)
		b := importNMIBookAs(t, a, p, "nmi", 3*24*time.Hour)
		disconnectPSP(t, a, "nmi")
		fleet := quietFleet(t, a.world)
		catchUpsSettled(t, fleet)
		readThrough(t, a, "nmi", b.asOf)
		require.True(t, legacy.asOf.Before(b.asOf))
		// legacy was never read.
		undateKnownThrough(t, a, "legacy", a.clock.Now().UTC())
		f := pspFreshness(t, a.alpha, "legacy")
		require.True(t, f.HasData)
		require.False(t, f.Current)
		require.Nil(t, f.KnownThrough, "no evidence: null, never a zero instant")
		require.Equal(t, billing.KnownThroughNone, f.Source)
		require.Equal(t, billing.PSPNotConfigured, f.Cause)

		now := a.clock.Now().UTC()
		window := &billing.MetricsRange{From: legacy.asOf.Add(-30 * 24 * time.Hour).Format(time.RFC3339), To: now.Add(time.Second).Format(time.RFC3339)}
		// Filtering to the undated PSP alone yields unknown throughout, dated by
		// no instant (never a zero instant).
		legacyOnly := map[string][]string{"psp": {pspIDOf(t, a.alpha, "legacy").String()}}
		for _, res := range undatedReads(t, a.alpha, window, legacyOnly) {
			require.Nil(t, freshnessOf(t, res, "legacy").KnownThrough)
			require.Nil(t, res.KnownThrough, "no zero instant: %v", res.KnownThrough)
			for _, cell := range measureCells(res) {
				require.Nil(t, cell, "the undated PSP alone is unknown")
			}
		}
		// Combined All PSPs with one dated PSP (nmi) and one undated PSP (legacy)
		// computes the partial bound from nmi through nmi's known-through while
		// reporting legacy's nil KnownThrough in Freshness (Owner decision 2026-12-11).
		for _, res := range undatedReads(t, a.alpha, window, nil) {
			require.Nil(t, freshnessOf(t, res, "legacy").KnownThrough)
			require.NotNil(t, res.KnownThrough)
			require.True(t, res.KnownThrough.Equal(b.asOf), "partial bound dated by nmi's known-through, not %v", res.KnownThrough)
		}
		// The dated PSP alone is known through its own as_of.
		nmi := map[string][]string{"psp": {pspIDOf(t, a.alpha, "nmi").String()}}
		for _, res := range undatedReads(t, a.alpha, window, nmi) {
			require.NotNil(t, res.KnownThrough)
			require.True(t, res.KnownThrough.Equal(b.asOf), "its own known-through, not %s", res.KnownThrough)
		}

		// With no PSP dated, nothing dates the figures.
		undateKnownThrough(t, a, "nmi", a.clock.Now().UTC())
		for _, filters := range []map[string][]string{nil, nmi} {
			for _, res := range undatedReads(t, a.alpha, window, filters) {
				for _, f := range res.Freshness {
					require.True(t, f.HasData)
					require.Nil(t, f.KnownThrough, "%s has no known-through", f.Key)
				}
				require.Nil(t, res.KnownThrough, "no zero instant: %v", res.KnownThrough)
				for _, cell := range measureCells(res) {
					require.Nil(t, cell)
				}
			}
		}
	})

	t.Run("OR-J42-S44/a-stale-psps-metrics-are-the-best-data-known-marked-never-read-as-churn", func(t *testing.T) {
		a, b := readThenStale(t)
		// nmi was last read at its book's as_of and cannot be read since.
		readThrough(t, a, "nmi", b.asOf)
		now := a.clock.Now().UTC()
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		psp := psps.Items[0].ID

		// NMI's own record of a cycle due inside the gap, as a pull would leave
		// it: missed. Nobody could see it, so no rebill rate counts it.
		sub, err := a.alpha.Subscriptions().Get(t.Context(), b.subs[0])
		require.NoError(t, err)
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "subscription_changes"}.Sanitize()+
			` (merchant_id, subscription_id, kind, occurred_at, decision, from_current_period_ends_at)
			VALUES ($1, $2, 'renewal_missed', $4, 'provider_stalled', $3)`,
			a.alpha.MerchantID().UUID(), sub.ID.UUID(), b.dues[0], b.dues[0].Add(25*time.Hour))
		require.NoError(t, err)

		window := &billing.MetricsRange{From: b.asOf.Add(-30 * 24 * time.Hour).Format(time.RFC3339), To: now.Add(time.Second).Format(time.RFC3339)}
		res, err := invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"cash", "payments"}, By: []string{"time"}, Grain: "day", Range: window})
		require.NoError(t, err)

		// Every read reports each PSP's known-through.
		require.Len(t, res.Freshness, 1)
		f := res.Freshness[0]
		require.Equal(t, psp, f.PSPID)
		require.Equal(t, "nmi", f.Key)
		require.False(t, f.Current)
		require.True(t, f.HasData)
		require.Equal(t, billing.PSPNotConfigured, f.Cause)
		require.NotNil(t, f.KnownThrough, "known through its last read")
		require.True(t, f.KnownThrough.Equal(b.asOf))
		require.NotNil(t, res.KnownThrough, "incomplete from the known-through")
		require.True(t, res.KnownThrough.Equal(b.asOf))
		// What staleness touches is counted beside at-risk, not in it.
		require.Len(t, f.Awaiting, 1)
		require.Equal(t, "USD", string(f.Awaiting[0].Currency))
		require.EqualValues(t, 2, f.Awaiting[0].Subscriptions, "both renewals came due unseen")
		require.Positive(t, parseUSD(t, f.Awaiting[0].MRR))
		require.Empty(t, atRiskMRR(t, a.alpha, riskWindow(b.asOf, now.Add(time.Second))))

		// Cash and payments after the known-through are missing, never zero.
		var known, missing int
		for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash", "payments"}, By: []string{"time"}, Grain: "day", Range: window}) {
			bucket, err := time.Parse(time.RFC3339, row["time"].(string))
			require.NoError(t, err)
			if bucket.Before(b.asOf) {
				require.NotNil(t, row["cash"], "cash on %s is known", bucket)
				require.NotNil(t, row["payments"])
				known++
				continue
			}
			require.Nil(t, row["cash"], "cash on %s is unknown, not zero", bucket)
			require.Nil(t, row["payments"])
			missing++
		}
		require.Positive(t, known)
		require.Positive(t, missing)

		// MRR carries the last known state forward: each subscription adds
		// what it did, all of it awaiting the provider.
		var carried int64
		for _, id := range b.subs {
			sub, err := a.alpha.Subscriptions().Get(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionActive, sub.Status)
			require.NotNil(t, sub.MRR)
			require.Positive(t, parseUSD(t, sub.MRR.Amount))
			carried += parseUSD(t, sub.MRR.Amount)
		}
		require.Equal(t, decUSD(carried), f.Awaiting[0].MRR)

		// The rebill due in the gap is left out of every rebill count.
		rebills := metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"rebills"}, Range: window})
		for _, row := range rebills {
			require.Zero(t, whole(t, row["rebills"]), "a renewal nobody could see is no rebill")
		}
	})
}
