package riverjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/open-rails/openrails/billing"
)

// Health is OpenRails' jobs as River's own tables in one schema hold them.
type Health struct {
	// CheckedAt is the database's clock.
	CheckedAt time.Time
	// LeaderElectedAt is when the schema's River leader, which schedules
	// periodic passes and rescues crashed jobs, was elected; nil when none
	// holds the lease.
	LeaderElectedAt *time.Time
	Kinds           []billing.WorkerHealth
	// LastPass is the newest billing pass that ran to its end; nil when none
	// did.
	LastPass *PassRun
	// PassQueuedAt is when the oldest billing pass queued after LastPass was
	// queued; nil when there is none.
	PassQueuedAt *time.Time
}

// PassRun is one billing pass that ran to its end.
type PassRun struct {
	FinishedAt time.Time
	PassReport
}

// ReadHealth reads every OpenRails job kind from River's tables in schema:
// its jobs running past their timeout, waiting to retry or discarded, a
// periodic kind's last completion and the newest error, and the last billing
// pass's report and when the first pass after it was queued. It writes
// nothing. River's tables are not in the sqlc schema, so the SQL is here.
func ReadHealth(ctx context.Context, pool *pgxpool.Pool, schema string) (Health, error) {
	if pool == nil {
		return Health{}, fmt.Errorf("job health: no pool")
	}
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
stats AS (
    SELECT j.kind,
           count(*) FILTER (WHERE j.state = 'running' AND j.attempted_at < now() - make_interval(secs => k.timeout_secs)) AS overrunning,
           count(*) FILTER (WHERE j.state = 'retryable') AS retryable,
           count(*) FILTER (WHERE j.state = 'discarded') AS discarded,
           max(j.finalized_at) FILTER (WHERE k.periodic AND j.state = 'completed') AS last_completed_at,
           (array_agg(j.errors[array_upper(j.errors, 1)] ->> 'error' ORDER BY j.attempted_at DESC NULLS LAST, j.id DESC)
               FILTER (WHERE j.state IN ('retryable', 'discarded') AND cardinality(j.errors) > 0))[1] AS last_error
    FROM `+jobs+` j
    JOIN k ON k.kind = j.kind
    WHERE j.state IN ('running', 'retryable', 'discarded')
       OR (k.periodic AND j.state = 'completed')
    GROUP BY j.kind
),
ldr AS (
    SELECT l.elected_at FROM `+leader+` l WHERE l.expires_at > now() LIMIT 1
)
SELECT k.kind,
       coalesce(s.overrunning, 0),
       coalesce(s.retryable, 0),
       coalesce(s.discarded, 0),
       s.last_completed_at,
       s.last_error,
       now(),
       (SELECT elected_at FROM ldr)
FROM k LEFT JOIN stats s ON s.kind = k.kind
ORDER BY k.kind`, names, timeouts, periodic)
	if err != nil {
		return Health{}, fmt.Errorf("job health: read %s: %w", jobs, err)
	}
	defer rows.Close()
	var h Health
	for rows.Next() {
		var k billing.WorkerHealth
		if err := rows.Scan(&k.Kind, &k.Overrunning, &k.Retryable, &k.Discarded, &k.LastCompletedAt, &k.LastError, &h.CheckedAt, &h.LeaderElectedAt); err != nil {
			return Health{}, fmt.Errorf("job health: %w", err)
		}
		k.TimeoutSeconds = int64(Timeout(k.Kind) / time.Second)
		if d, ok := every[k.Kind]; ok {
			s := int64(d / time.Second)
			k.PeriodSeconds = &s
		}
		h.Kinds = append(h.Kinds, k)
	}
	if err := rows.Err(); err != nil {
		return Health{}, fmt.Errorf("job health: %w", err)
	}
	var run PassRun
	var output []byte
	err = pool.QueryRow(ctx, `SELECT j.finalized_at, j.metadata -> 'output' FROM `+jobs+` j
WHERE j.kind = $1 AND j.state IN ('completed', 'discarded') AND j.metadata ? 'output'
ORDER BY j.finalized_at DESC LIMIT 1`, KindBillingPass).Scan(&run.FinishedAt, &output)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return Health{}, fmt.Errorf("job health: last billing pass: %w", err)
	default:
		if err := json.Unmarshal(output, &run.PassReport); err != nil {
			return Health{}, fmt.Errorf("job health: last billing pass report: %w", err)
		}
		h.LastPass = &run
	}
	var after *time.Time
	if h.LastPass != nil {
		after = &h.LastPass.FinishedAt
	}
	if err := pool.QueryRow(ctx, `SELECT min(j.created_at) FROM `+jobs+` j
WHERE j.kind = $1 AND ($2::timestamptz IS NULL OR j.created_at > $2)`, KindBillingPass, after).Scan(&h.PassQueuedAt); err != nil {
		return Health{}, fmt.Errorf("job health: queued billing passes: %w", err)
	}
	return h, nil
}
