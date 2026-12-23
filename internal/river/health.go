package riverjobs

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/eventnotice"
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
	rows, err := pool.Query(ctx, readHealthSQL(jobs, leader), names, timeouts, periodic, KindBillingPass, eventnotice.Kind)
	if err != nil {
		return Health{}, fmt.Errorf("job health: read %s: %w", jobs, err)
	}
	defer rows.Close()
	var h Health
	var passFinishedAt *time.Time
	var passOutput []byte
	for rows.Next() {
		var k billing.WorkerHealth
		if err := rows.Scan(
			&k.Kind, &k.Overrunning, &k.Retryable, &k.Discarded,
			&k.LastCompletedAt, &k.LastError, &h.CheckedAt, &h.LeaderElectedAt,
			&passFinishedAt, &passOutput, &h.PassQueuedAt, &k.TerminalFailures,
		); err != nil {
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
	if passFinishedAt != nil && len(passOutput) > 0 {
		run := PassRun{FinishedAt: *passFinishedAt}
		if err := json.Unmarshal(passOutput, &run.PassReport); err != nil {
			return Health{}, fmt.Errorf("job health: last billing pass report: %w", err)
		}
		h.LastPass = &run
	}
	return h, nil
}

// readHealthSQL returns the single indexed health query over river_job and
// river_leader: unfinished states use river_job_prioritized_fetching_index,
// while periodic completions and billing-pass lookups use the partial indexes
// created by migrate.EnsureRiverHealthIndexes so retained completed rows are
// never scanned.
func readHealthSQL(jobs, leader string) string {
	return `
WITH k AS (SELECT * FROM unnest($1::text[], $2::float8[], $3::bool[]) AS k(kind, timeout_secs, periodic)),
unfinished AS (
    SELECT j.kind,
           count(*) FILTER (WHERE j.state = 'running' AND j.attempted_at < now() - make_interval(secs => k.timeout_secs)) AS overrunning,
           count(*) FILTER (WHERE j.state = 'retryable') AS retryable,
           count(*) FILTER (WHERE j.state = 'discarded') AS discarded,
           (array_agg(j.errors[array_upper(j.errors, 1)] ->> 'error' ORDER BY j.attempted_at DESC NULLS LAST, j.id DESC)
               FILTER (WHERE j.state IN ('retryable', 'discarded') AND cardinality(j.errors) > 0))[1] AS last_error
    FROM ` + jobs + ` j
    JOIN k ON k.kind = j.kind
    WHERE j.state IN ('running', 'retryable', 'discarded')
    GROUP BY j.kind
),
ldr AS (
    SELECT l.elected_at FROM ` + leader + ` l WHERE l.expires_at > now() LIMIT 1
),
last_pass AS (
    SELECT j.finalized_at, j.metadata -> 'output' AS output
    FROM ` + jobs + ` j
    WHERE j.kind = $4 AND j.state IN ('completed', 'discarded') AND j.finalized_at IS NOT NULL AND j.metadata ? 'output'
    ORDER BY j.finalized_at DESC
    LIMIT 1
),
next_pass AS (
    SELECT min(j.created_at) AS queued_at
    FROM ` + jobs + ` j
    WHERE j.kind = $4
      AND ((SELECT finalized_at FROM last_pass) IS NULL OR j.created_at > (SELECT finalized_at FROM last_pass))
),
wake_failures AS (
    SELECT DISTINCT ON (j.args ->> 'merchant_id')
           j.args ->> 'merchant_id' AS merchant_id,
           CASE j.state WHEN 'discarded' THEN 'retry_exhausted' ELSE 'invalid_destination' END AS cause,
           j.finalized_at AS failed_at
    FROM ` + jobs + ` j
    WHERE j.kind = $5 AND j.state IN ('cancelled', 'discarded') AND j.finalized_at IS NOT NULL
      AND j.args ? 'merchant_id' AND NOT (j.metadata ? 'openrails_recovered')
    ORDER BY j.args ->> 'merchant_id', j.finalized_at DESC, j.id DESC
)
SELECT k.kind,
       coalesce(u.overrunning, 0),
       coalesce(u.retryable, 0),
       coalesce(u.discarded, 0),
       done.finalized_at,
       u.last_error,
       now(),
       (SELECT elected_at FROM ldr),
       (SELECT finalized_at FROM last_pass),
       (SELECT output FROM last_pass),
       (SELECT queued_at FROM next_pass),
       CASE WHEN k.kind = $5 THEN (SELECT jsonb_agg(w ORDER BY w.merchant_id) FROM wake_failures w) END
FROM k
LEFT JOIN unfinished u ON u.kind = k.kind
LEFT JOIN LATERAL (
    SELECT j.finalized_at
    FROM ` + jobs + ` j
    WHERE k.periodic AND j.kind = k.kind AND j.state = 'completed' AND j.finalized_at IS NOT NULL
    ORDER BY j.finalized_at DESC
    LIMIT 1
) done ON true
ORDER BY k.kind`
}
