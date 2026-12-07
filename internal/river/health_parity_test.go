//go:build integration

package riverjobs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

// legacyReadHealthKinds executes the pre-rewrite ReadHealth query (with
// per-kind correlated subqueries over river_job) for exact parity verification.
func legacyReadHealthKinds(ctx context.Context, pool *pgxpool.Pool, schema string) ([]billing.WorkerHealth, *time.Time, error) {
	every := map[string]time.Duration{}
	for _, p := range Periodics {
		every[p.Args.Kind()] = p.Every
	}
	names := Kinds()
	timeouts := make([]float64, len(names))
	periodic := make([]bool, len(names))
	for i, kind := range names {
		timeouts[i] = Timeout(kind).Seconds()
		_, periodic[i] = every[kind]
	}
	jobs, leader := pgx.Identifier{schema, "river_job"}.Sanitize(), pgx.Identifier{schema, "river_leader"}.Sanitize()
	rows, err := pool.Query(ctx, `
WITH k AS (SELECT * FROM unnest($1::text[], $2::float8[], $3::bool[]) AS k(kind, timeout_secs, periodic)),
unfinished AS (
    SELECT j.kind,
           count(*) FILTER (WHERE j.state = 'running' AND j.attempted_at < now() - make_interval(secs => k.timeout_secs)) AS overrunning,
           count(*) FILTER (WHERE j.state = 'retryable') AS retryable,
           count(*) FILTER (WHERE j.state = 'discarded') AS discarded
    FROM `+jobs+` j JOIN k ON k.kind = j.kind
    WHERE j.state IN ('running', 'retryable', 'discarded')
    GROUP BY j.kind
)
SELECT k.kind, coalesce(u.overrunning, 0), coalesce(u.retryable, 0), coalesce(u.discarded, 0),
       CASE WHEN k.periodic THEN (SELECT max(j.finalized_at) FROM `+jobs+` j WHERE j.kind = k.kind AND j.state = 'completed') END,
       (SELECT j.errors[array_upper(j.errors, 1)] ->> 'error' FROM `+jobs+` j
         WHERE j.kind = k.kind AND j.state IN ('retryable', 'discarded') AND cardinality(j.errors) > 0
         ORDER BY j.attempted_at DESC NULLS LAST LIMIT 1),
       (SELECT l.elected_at FROM `+leader+` l WHERE l.expires_at > now() LIMIT 1)
FROM k LEFT JOIN unfinished u ON u.kind = k.kind
ORDER BY k.kind`, names, timeouts, periodic)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var kinds []billing.WorkerHealth
	var leaderAt *time.Time
	for rows.Next() {
		var k billing.WorkerHealth
		if err := rows.Scan(&k.Kind, &k.Overrunning, &k.Retryable, &k.Discarded, &k.LastCompletedAt, &k.LastError, &leaderAt); err != nil {
			return nil, nil, err
		}
		k.TimeoutSeconds = int64(Timeout(k.Kind) / time.Second)
		if d, ok := every[k.Kind]; ok {
			s := int64(d / time.Second)
			k.PeriodSeconds = &s
		}
		kinds = append(kinds, k)
	}
	return kinds, leaderAt, rows.Err()
}

func TestReadHealthParityAndPlan(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	schema := "river_health_parity_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	_, err = pool.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	migrator, err := rivermigrate.New(riverpgxv5.New(pool), &rivermigrate.Config{Schema: schema})
	require.NoError(t, err)
	_, err = migrator.Migrate(ctx, rivermigrate.DirectionUp, nil)
	require.NoError(t, err)

	jobsTable := pgx.Identifier{schema, "river_job"}.Sanitize()
	leaderTable := pgx.Identifier{schema, "river_leader"}.Sanitize()

	assertTimePtrEqual := func(want, got *time.Time, label string) {
		t.Helper()
		if want == nil {
			require.Nil(t, got, label)
			return
		}
		require.NotNil(t, got, label)
		require.True(t, want.Equal(*got), "%s: want %v got %v", label, *want, *got)
	}
	assertWorkerHealthEqual := func(want, got []billing.WorkerHealth) {
		t.Helper()
		require.Len(t, got, len(want))
		for i := range want {
			w, g := want[i], got[i]
			require.Equal(t, w.Kind, g.Kind)
			require.Equal(t, w.TimeoutSeconds, g.TimeoutSeconds)
			require.Equal(t, w.PeriodSeconds, g.PeriodSeconds)
			require.Equal(t, w.Overrunning, g.Overrunning)
			require.Equal(t, w.Retryable, g.Retryable)
			require.Equal(t, w.Discarded, g.Discarded)
			require.Equal(t, w.LastError, g.LastError)
			assertTimePtrEqual(w.LastCompletedAt, g.LastCompletedAt, w.Kind+".LastCompletedAt")
		}
	}

	// 1. Empty tables parity.
	gotEmpty, err := ReadHealth(ctx, pool, schema)
	require.NoError(t, err)
	wantEmpty, wantLeaderEmpty, err := legacyReadHealthKinds(ctx, pool, schema)
	require.NoError(t, err)
	assertWorkerHealthEqual(wantEmpty, gotEmpty.Kinds)
	assertTimePtrEqual(wantLeaderEmpty, gotEmpty.LeaderElectedAt, "empty LeaderElectedAt")
	require.Nil(t, gotEmpty.LastPass)
	require.Nil(t, gotEmpty.PassQueuedAt)

	// 2. Seed diverse states: periodic & non-periodic, overrunning vs healthy
	// running, retryable with multiple errors (including null error message on
	// newest error), discarded, completed, cancelled, available, plus leader.
	var periodicKind, periodicKind2 string
	periodicSet := map[string]bool{}
	for _, p := range Periodics {
		k := p.Args.Kind()
		periodicSet[k] = true
		if k != KindBillingPass {
			if periodicKind == "" {
				periodicKind = k
			} else if periodicKind2 == "" {
				periodicKind2 = k
			}
		}
	}
	require.NotEmpty(t, periodicKind)
	require.NotEmpty(t, periodicKind2)
	var nonPeriodicKind string
	for _, k := range Kinds() {
		if !periodicSet[k] {
			nonPeriodicKind = k
			break
		}
	}
	require.NotEmpty(t, nonPeriodicKind)

	now := time.Now().UTC().Truncate(time.Microsecond)
	electedAt := now.Add(-10 * time.Minute)
	_, err = pool.Exec(ctx, `INSERT INTO `+leaderTable+` (elected_at, expires_at, leader_id, name) VALUES ($1, $2, 'node-1', 'default')`,
		electedAt, now.Add(5*time.Minute))
	require.NoError(t, err)

	insertJob := func(kind, state string, createdAt time.Time, attemptedAt, finalizedAt *time.Time, errs []string, meta map[string]any) {
		t.Helper()
		metaJSON := []byte(`{}`)
		if meta != nil {
			var mErr error
			metaJSON, mErr = json.Marshal(meta)
			require.NoError(t, mErr)
		}
		_, err := pool.Exec(ctx, `INSERT INTO `+jobsTable+` (kind, state, args, created_at, attempted_at, finalized_at, errors, metadata, max_attempts, priority, queue, scheduled_at)
			VALUES ($1, $2::`+pgx.Identifier{schema, "river_job_state"}.Sanitize()+`, '{}'::jsonb, $3, $4, $5, $6::jsonb[], $7::jsonb, 25, 1, 'default', $3)`,
			kind, state, createdAt, attemptedAt, finalizedAt, errs, metaJSON)
		require.NoError(t, err)
	}

	ptr := func(ts time.Time) *time.Time { return &ts }
	overrunAt := now.Add(-Timeout(periodicKind) - time.Minute)
	recentAt := now.Add(-5 * time.Second)
	olderAt := now.Add(-20 * time.Minute)
	newerAt := now.Add(-10 * time.Minute)

	// Periodic kind 1: 1 overrunning, 1 healthy running, 2 retryable with different timestamps, 2 completed.
	insertJob(periodicKind, "running", overrunAt, ptr(overrunAt), nil, nil, nil)
	insertJob(periodicKind, "running", recentAt, ptr(recentAt), nil, nil, nil)
	insertJob(periodicKind, "retryable", olderAt, ptr(olderAt), nil, []string{`{"error":"older failure"}`}, nil)
	insertJob(periodicKind, "retryable", newerAt, ptr(newerAt), nil, []string{`{"error":"first"}`, `{"error":"newest failure"}`}, nil)
	insertJob(periodicKind, "completed", olderAt, ptr(olderAt), ptr(olderAt.Add(time.Second)), nil, nil)
	insertJob(periodicKind, "completed", newerAt, ptr(newerAt), ptr(newerAt.Add(time.Second)), nil, nil)

	// Periodic kind 2: newest failing error entry lacks "error" key -> NULL must win over older error.
	insertJob(periodicKind2, "discarded", olderAt, ptr(olderAt), ptr(olderAt), []string{`{"error":"stale error"}`}, nil)
	insertJob(periodicKind2, "retryable", newerAt, ptr(newerAt), nil, []string{`{"trace":"no error field"}`}, nil)

	// Non-periodic kind: completed jobs must NOT populate LastCompletedAt; discarded error should appear.
	insertJob(nonPeriodicKind, "completed", newerAt, ptr(newerAt), ptr(newerAt), nil, nil)
	insertJob(nonPeriodicKind, "discarded", olderAt, ptr(olderAt), ptr(olderAt), []string{`{"error":"terminal boom"}`}, nil)
	insertJob(nonPeriodicKind, "available", now, nil, nil, nil, nil)

	// Billing pass output + queued pass after it.
	passDone := now.Add(-3 * time.Minute)
	passQueued := now.Add(-1 * time.Minute)
	insertJob(KindBillingPass, "completed", passDone.Add(-time.Minute), ptr(passDone.Add(-30*time.Second)), ptr(passDone), nil, map[string]any{
		"output": map[string]any{"merchants": 3},
	})
	insertJob(KindBillingPass, "available", passQueued, nil, nil, nil, nil)

	// Bulk completed rows across all kinds so EXPLAIN reflects realistic table shape.
	allKinds := Kinds()
	_, err = pool.Exec(ctx, `INSERT INTO `+jobsTable+` (kind, state, args, created_at, attempted_at, finalized_at, max_attempts, priority, queue, scheduled_at)
		SELECT k, 'completed'::`+pgx.Identifier{schema, "river_job_state"}.Sanitize()+`, '{}'::jsonb,
		       $2::timestamptz - make_interval(mins => g), $2::timestamptz - make_interval(mins => g), $2::timestamptz - make_interval(mins => g),
		       25, 1, 'default', $2::timestamptz - make_interval(mins => g)
		FROM unnest($1::text[]) AS k
		CROSS JOIN generate_series(30, 129) AS g`, allKinds, now)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "ANALYZE "+jobsTable)
	require.NoError(t, err)

	got, err := ReadHealth(ctx, pool, schema)
	require.NoError(t, err)
	wantKinds, wantLeader, err := legacyReadHealthKinds(ctx, pool, schema)
	require.NoError(t, err)

	assertWorkerHealthEqual(wantKinds, got.Kinds)
	assertTimePtrEqual(wantLeader, got.LeaderElectedAt, "LeaderElectedAt")
	require.NotNil(t, got.LastPass)
	require.True(t, passDone.Equal(got.LastPass.FinishedAt), "last pass finished at: want %v got %v", passDone, got.LastPass.FinishedAt)
	require.NotNil(t, got.PassQueuedAt)
	require.True(t, passQueued.Equal(*got.PassQueuedAt), "pass queued at: want %v got %v", passQueued, *got.PassQueuedAt)

	// Spot-check specific invariants.
	byKind := map[string]billing.WorkerHealth{}
	for _, k := range got.Kinds {
		byKind[k.Kind] = k
	}
	require.Equal(t, int64(1), byKind[periodicKind].Overrunning)
	require.Equal(t, int64(2), byKind[periodicKind].Retryable)
	require.NotNil(t, byKind[periodicKind].LastError)
	require.Equal(t, "newest failure", *byKind[periodicKind].LastError)
	require.NotNil(t, byKind[periodicKind].LastCompletedAt)
	require.True(t, newerAt.Add(time.Second).Equal(*byKind[periodicKind].LastCompletedAt), "last completed at: want %v got %v", newerAt.Add(time.Second), *byKind[periodicKind].LastCompletedAt)
	require.Nil(t, byKind[periodicKind2].LastError)
	require.Nil(t, byKind[nonPeriodicKind].LastCompletedAt)
	require.NotNil(t, byKind[nonPeriodicKind].LastError)
	require.Equal(t, "terminal boom", *byKind[nonPeriodicKind].LastError)

	// Verify EXPLAIN (ANALYZE, BUFFERS) improvement: new single-grouped query
	// eliminates all per-kind SubPlans over river_job.
	names := Kinds()
	timeouts := make([]float64, len(names))
	periodic := make([]bool, len(names))
	for i, kind := range names {
		timeouts[i] = Timeout(kind).Seconds()
		periodic[i] = periodicSet[kind]
	}
	explainStats := func(q string) (execMs float64, bufHits int64, subPlans int) {
		var raw []byte
		require.NoError(t, pool.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+q, names, timeouts, periodic).Scan(&raw))
		var parsed []struct {
			ExecTime float64        `json:"Execution Time"`
			Plan     map[string]any `json:"Plan"`
		}
		require.NoError(t, json.Unmarshal(raw, &parsed))
		var walk func(n map[string]any)
		walk = func(n map[string]any) {
			if p, ok := n["Parent Relationship"].(string); ok && p == "SubPlan" {
				subPlans++
			}
			if h, ok := n["Shared Hit Blocks"].(float64); ok && bufHits == 0 {
				bufHits = int64(h)
			}
			if kids, ok := n["Plans"].([]any); ok {
				for _, k := range kids {
					if m, ok := k.(map[string]any); ok {
						walk(m)
					}
				}
			}
		}
		walk(parsed[0].Plan)
		return parsed[0].ExecTime, bufHits, subPlans
	}
	oldQ := `WITH k AS (SELECT * FROM unnest($1::text[], $2::float8[], $3::bool[]) AS k(kind, timeout_secs, periodic)),
unfinished AS (
    SELECT j.kind,
           count(*) FILTER (WHERE j.state = 'running' AND j.attempted_at < now() - make_interval(secs => k.timeout_secs)) AS overrunning,
           count(*) FILTER (WHERE j.state = 'retryable') AS retryable,
           count(*) FILTER (WHERE j.state = 'discarded') AS discarded
    FROM ` + jobsTable + ` j JOIN k ON k.kind = j.kind
    WHERE j.state IN ('running', 'retryable', 'discarded')
    GROUP BY j.kind
)
SELECT k.kind, coalesce(u.overrunning, 0), coalesce(u.retryable, 0), coalesce(u.discarded, 0),
       CASE WHEN k.periodic THEN (SELECT max(j.finalized_at) FROM ` + jobsTable + ` j WHERE j.kind = k.kind AND j.state = 'completed') END,
       (SELECT j.errors[array_upper(j.errors, 1)] ->> 'error' FROM ` + jobsTable + ` j
         WHERE j.kind = k.kind AND j.state IN ('retryable', 'discarded') AND cardinality(j.errors) > 0
         ORDER BY j.attempted_at DESC NULLS LAST LIMIT 1),
       now(),
       (SELECT l.elected_at FROM ` + leaderTable + ` l WHERE l.expires_at > now() LIMIT 1)
FROM k LEFT JOIN unfinished u ON u.kind = k.kind
ORDER BY k.kind`
	newQ := `WITH k AS (SELECT * FROM unnest($1::text[], $2::float8[], $3::bool[]) AS k(kind, timeout_secs, periodic)),
stats AS (
    SELECT j.kind,
           count(*) FILTER (WHERE j.state = 'running' AND j.attempted_at < now() - make_interval(secs => k.timeout_secs)) AS overrunning,
           count(*) FILTER (WHERE j.state = 'retryable') AS retryable,
           count(*) FILTER (WHERE j.state = 'discarded') AS discarded,
           max(j.finalized_at) FILTER (WHERE k.periodic AND j.state = 'completed') AS last_completed_at,
           (array_agg(j.errors[array_upper(j.errors, 1)] ->> 'error' ORDER BY j.attempted_at DESC NULLS LAST, j.id DESC)
               FILTER (WHERE j.state IN ('retryable', 'discarded') AND cardinality(j.errors) > 0))[1] AS last_error
    FROM ` + jobsTable + ` j
    JOIN k ON k.kind = j.kind
    WHERE j.state IN ('running', 'retryable', 'discarded')
       OR (k.periodic AND j.state = 'completed')
    GROUP BY j.kind
),
ldr AS (
    SELECT l.elected_at FROM ` + leaderTable + ` l WHERE l.expires_at > now() LIMIT 1
)
SELECT k.kind, coalesce(s.overrunning, 0), coalesce(s.retryable, 0), coalesce(s.discarded, 0),
       s.last_completed_at, s.last_error, now(), (SELECT elected_at FROM ldr)
FROM k LEFT JOIN stats s ON s.kind = k.kind
ORDER BY k.kind`
	oldMs, oldBuf, oldSub := explainStats(oldQ)
	newMs, newBuf, newSub := explainStats(newQ)
	t.Logf("ReadHealth EXPLAIN: OLD=%.2fms buffers=%d subplans=%d | NEW=%.2fms buffers=%d subplans=%d",
		oldMs, oldBuf, oldSub, newMs, newBuf, newSub)
	require.Greater(t, oldSub, 0)
	require.Equal(t, 0, newSub)
	require.Less(t, newBuf, oldBuf)
}
