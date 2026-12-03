package main

import (
	"bufio"
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// StepLoad is what Postgres and ClickHouse did over a ramp step's measured
// window. Rates are a second; Postgres's counters are the whole database's.
type StepLoad struct {
	// Stored is usage events every merchant got into ClickHouse.
	Stored float64 `json:"stored_events"`

	// PGWriteXacts are transactions that wrote (each assigned a
	// transaction id); PGCommits every commit, reads included.
	PGWriteXacts float64 `json:"pg_write_xacts"`
	PGCommits    float64 `json:"pg_commits"`
	PGRollbacks  float64 `json:"pg_rollbacks"`
	PGInserted   float64 `json:"pg_tuples_inserted"`
	PGUpdated    float64 `json:"pg_tuples_updated"`
	PGDeleted    float64 `json:"pg_tuples_deleted"`
	PGWALBytes   float64 `json:"pg_wal_bytes"`
	PGWALRecords float64 `json:"pg_wal_records"`
	PGWALFPI     float64 `json:"pg_wal_full_page_images"`
	// Sessions, sampled each second: client connections, active ones and
	// those waiting on a lock, at most.
	PGConns       int64 `json:"pg_connections_max"`
	PGActive      int64 `json:"pg_active_max"`
	PGLockWaiters int64 `json:"pg_lock_waiters_max"`
	// PGLockWaits are lock waits past 100 ms the server logged, the longest
	// PGLockWaitMaxMS; -1 when not measured.
	PGLockWaits     int64   `json:"pg_lock_waits_over_100ms"`
	PGLockWaitMaxMS float64 `json:"pg_lock_wait_max_ms"`

	CHInserts      float64 `json:"ch_insert_queries"`
	CHInsertErrors int64   `json:"ch_insert_errors"`
	CHInsertP50MS  float64 `json:"ch_insert_p50_ms"`
	CHInsertP99MS  float64 `json:"ch_insert_p99_ms"`
	// CHNewParts are parts created by table, CHMerges merges; CHMaxParts
	// the most active parts of one partition, sampled each second.
	CHNewParts map[string]float64 `json:"ch_new_parts"`
	CHMerges   float64            `json:"ch_merges"`
	CHMaxParts uint64             `json:"ch_max_parts_in_partition"`
	// Asynchronous insert flushes: how many, their rows, and how long an
	// insert waited in the buffer for its flush.
	CHFlushes     float64 `json:"ch_flushes"`
	CHFlushRows   float64 `json:"ch_flushed_rows"`
	CHFlushErrors int64   `json:"ch_flush_errors"`
	CHFlushP50MS  float64 `json:"ch_flush_p50_ms"`
	CHFlushP99MS  float64 `json:"ch_flush_p99_ms"`
	CHFlushMaxMS  float64 `json:"ch_flush_max_ms"`
	// CHViewRows are rows each materialized view read.
	CHViewRows map[string]float64 `json:"ch_view_read_rows"`

	// RedisCommands are the commands Redis processed, every client's.
	RedisCommands float64 `json:"redis_commands"`

	Errors []string `json:"errors,omitempty"`
}

func (l *StepLoad) tuples() float64 { return l.PGInserted + l.PGUpdated + l.PGDeleted }

func (l *StepLoad) note(format string, args ...any) {
	l.Errors = append(l.Errors, fmt.Sprintf(format, args...))
}

// meter measures a world's ramp steps: counters at both ends of a step's
// window, sessions and parts each second within it.
type meter struct {
	e        *env
	database string
	from     pgCounters
	stored   int64
	redis    int64
	load     *StepLoad
	cpErr    error
}

type pgCounters struct {
	commits, rollbacks, inserted, updated, deleted, xid, wal, walRecords, walFPI int64
}

// checkpoint starts a step with a Postgres checkpoint: no timed one lands
// in its window, and every step writes its first page images alike.
func (m *meter) checkpoint(ctx context.Context) {
	_, m.cpErr = m.e.pool.Exec(ctx, "CHECKPOINT")
}

func (m *meter) begin(ctx context.Context) {
	m.load = &StepLoad{PGLockWaits: -1}
	if m.cpErr != nil {
		m.load.note("checkpoint: %v", m.cpErr)
	}
	var err error
	if m.from, err = m.e.pgCounters(ctx); err != nil {
		m.load.note("postgres counters: %v", err)
	}
	if m.stored, err = m.e.countEvents(ctx, m.database); err != nil {
		m.load.note("stored events: %v", err)
	}
	if m.redis, err = m.e.redisCommands(ctx); err != nil {
		m.load.note("redis commands: %v", err)
	}
}

func (m *meter) tick(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 900*time.Millisecond)
	defer cancel()
	l := m.load
	var conns, active, waiters int64
	if err := m.e.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE backend_type = 'client backend'),
  count(*) FILTER (WHERE backend_type = 'client backend' AND state = 'active'), count(*) FILTER (WHERE wait_event_type = 'Lock')
FROM pg_stat_activity`).Scan(&conns, &active, &waiters); err == nil {
		l.PGConns, l.PGActive, l.PGLockWaiters = max(l.PGConns, conns), max(l.PGActive, active), max(l.PGLockWaiters, waiters)
	}
	var parts uint64
	if err := m.e.ch.QueryRow(ctx, "SELECT max(c) FROM (SELECT count() c FROM system.parts WHERE database = ? AND active GROUP BY table, partition)", m.database).Scan(&parts); err == nil {
		l.CHMaxParts = max(l.CHMaxParts, parts)
	}
}

// end is the step's load over its el seconds.
func (m *meter) end(ctx context.Context, el float64) *StepLoad {
	l := m.load
	to, err := m.e.pgCounters(ctx)
	if err != nil {
		l.note("postgres counters: %v", err)
	} else if m.from.xid > 0 {
		f := m.from
		rate := func(a, b int64) float64 { return float64(b-a) / el }
		l.PGWriteXacts, l.PGCommits, l.PGRollbacks = rate(f.xid, to.xid), rate(f.commits, to.commits), rate(f.rollbacks, to.rollbacks)
		l.PGInserted, l.PGUpdated, l.PGDeleted = rate(f.inserted, to.inserted), rate(f.updated, to.updated), rate(f.deleted, to.deleted)
		l.PGWALBytes, l.PGWALRecords, l.PGWALFPI = rate(f.wal, to.wal), rate(f.walRecords, to.walRecords), rate(f.walFPI, to.walFPI)
	}
	if stored, err := m.e.countEvents(ctx, m.database); err != nil {
		l.note("stored events: %v", err)
	} else {
		l.Stored = float64(stored-m.stored) / el
	}
	if n, err := m.e.redisCommands(ctx); err != nil {
		l.note("redis commands: %v", err)
	} else {
		l.RedisCommands = float64(n-m.redis) / el
	}
	return l
}

// redisCommands is the commands Redis has processed since it started; 0
// without a Redis.
func (e *env) redisCommands(ctx context.Context) (int64, error) {
	if e.rdb == nil {
		return 0, nil
	}
	info, err := e.rdb.Info(ctx, "stats").Result()
	if err != nil {
		return 0, err
	}
	for line := range strings.SplitSeq(info, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "total_commands_processed:"); ok {
			return strconv.ParseInt(v, 10, 64)
		}
	}
	return 0, fmt.Errorf("no total_commands_processed in INFO stats")
}

// pgCounters reads the database's cumulative work: its transactions and
// tuples (pg_stat_database), the transaction ids assigned, and the WAL
// written (its position, and pg_stat_wal's records and full-page images).
func (e *env) pgCounters(ctx context.Context) (pgCounters, error) {
	var c pgCounters
	err := e.pool.QueryRow(ctx, `SELECT d.xact_commit, d.xact_rollback, d.tup_inserted, d.tup_updated, d.tup_deleted,
  pg_snapshot_xmax(pg_current_snapshot())::text::bigint, pg_wal_lsn_diff(pg_current_wal_lsn(), '0/0')::bigint, w.wal_records, w.wal_fpi
FROM pg_stat_database d CROSS JOIN pg_stat_wal w WHERE d.datname = current_database()`).Scan(
		&c.commits, &c.rollbacks, &c.inserted, &c.updated, &c.deleted, &c.xid, &c.wal, &c.walRecords, &c.walFPI)
	return c, err
}

// stepLogs adds what ClickHouse's system logs and, when lockWaits,
// Postgres's log hold for each metered step's window.
func (e *env) stepLogs(ctx context.Context, w *WorldResult, database string, lockWaits bool) {
	if err := e.ch.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		w.fail("flush ClickHouse logs: %v", err)
	}
	for i := range w.Steps {
		st := &w.Steps[i]
		if st.Load == nil {
			continue
		}
		e.chStepLogs(ctx, st, database)
		if !lockWaits {
			st.Load.note("postgres lock waits: not logged past 100 ms")
		} else if n, longest, err := e.pgLockWaits(ctx, st.From, st.To); err != nil {
			st.Load.note("postgres lock waits: %v", err)
		} else {
			st.Load.PGLockWaits, st.Load.PGLockWaitMaxMS = n, longest
		}
	}
}

func (e *env) chStepLogs(ctx context.Context, st *Step, database string) {
	l := st.Load
	el := st.To.Sub(st.From).Seconds()
	window := " BETWEEN " + timeLit(st.From) + " AND " + timeLit(st.To)
	var inserts, insertErrors uint64
	if err := e.ch.QueryRow(ctx, `SELECT countIf(type = 'QueryFinish'), countIf(type != 'QueryFinish'),
  ifNotFinite(quantileIf(0.5)(query_duration_ms, type = 'QueryFinish'), 0), ifNotFinite(quantileIf(0.99)(query_duration_ms, type = 'QueryFinish'), 0)
FROM system.query_log WHERE type != 'QueryStart' AND query_kind = 'Insert' AND has(databases, ?) AND event_time_microseconds`+window, database).Scan(
		&inserts, &insertErrors, &l.CHInsertP50MS, &l.CHInsertP99MS); err != nil {
		l.note("query_log: %v", err)
	}
	l.CHInserts, l.CHInsertErrors = float64(inserts)/el, int64(insertErrors)
	l.CHNewParts = map[string]float64{}
	rows, err := e.ch.Query(ctx, `SELECT table, countIf(event_type = 'NewPart'), countIf(event_type = 'MergeParts')
FROM system.part_log WHERE database = ? AND event_time_microseconds`+window+` GROUP BY table`, database)
	if err != nil {
		l.note("part_log: %v", err)
	} else {
		for rows.Next() {
			var table string
			var parts, merges uint64
			if rows.Scan(&table, &parts, &merges) == nil {
				l.CHNewParts[table] = float64(parts) / el
				l.CHMerges += float64(merges) / el
			}
		}
		_ = rows.Close()
	}
	var flushes, flushRows, flushErrors uint64
	if err := e.ch.QueryRow(ctx, `SELECT uniqExactIf(flush_query_id, status = 'Ok'), sumIf(rows, status = 'Ok'), countIf(status != 'Ok'),
  ifNotFinite(quantileIf(0.5)(wait, status = 'Ok'), 0), ifNotFinite(quantileIf(0.99)(wait, status = 'Ok'), 0), toFloat64(maxIf(wait, status = 'Ok'))
FROM (SELECT *, (toUnixTimestamp64Micro(flush_time_microseconds) - toUnixTimestamp64Micro(event_time_microseconds)) / 1000 AS wait
  FROM system.asynchronous_insert_log WHERE database = ? AND event_time_microseconds`+window+`)`, database).Scan(
		&flushes, &flushRows, &flushErrors, &l.CHFlushP50MS, &l.CHFlushP99MS, &l.CHFlushMaxMS); err != nil {
		l.note("asynchronous_insert_log: %v", err)
	}
	l.CHFlushes, l.CHFlushRows, l.CHFlushErrors = float64(flushes)/el, float64(flushRows)/el, int64(flushErrors)
	l.CHViewRows = map[string]float64{}
	rows, err = e.ch.Query(ctx, `SELECT view_name, sum(read_rows) FROM system.query_views_log
WHERE startsWith(view_name, ?) AND event_time_microseconds`+window+` GROUP BY view_name`, database+".")
	if err != nil {
		l.note("query_views_log: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var view string
		var read uint64
		if rows.Scan(&view, &read) == nil {
			l.CHViewRows[strings.TrimPrefix(view, database+".")] = float64(read) / el
		}
	}
}

// lockWaitLog is a wait log_lock_waits reports once it passes
// deadlock_timeout, and again when the lock is acquired.
var lockWaitLog = regexp.MustCompile(`process \d+ (still waiting for|acquired) .* after ([0-9.]+) ms`)

// pgLockWaits counts the lock waits past deadlock_timeout Postgres logged
// between from and to (lockLogging sets it to 100 ms), and the longest.
func (e *env) pgLockWaits(ctx context.Context, from, to time.Time) (int64, float64, error) {
	if e.plan.PostgresContainer == "" {
		return -1, 0, fmt.Errorf("no postgres_container to read the log of")
	}
	out, err := dockerOutput(ctx, "logs", "--since", from.Format(time.RFC3339Nano), "--until", to.Format(time.RFC3339Nano), e.plan.PostgresContainer)
	if err != nil {
		return -1, 0, err
	}
	n, longest := lockWaitsIn(out)
	return n, longest, nil
}

func lockWaitsIn(log string) (waits int64, longestMS float64) {
	sc := bufio.NewScanner(strings.NewReader(log))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		m := lockWaitLog.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		if m[1] == "still waiting for" {
			waits++
		}
		if v, err := strconv.ParseFloat(m[2], 64); err == nil {
			longestMS = max(longestMS, v)
		}
	}
	return waits, longestMS
}

// lockLogging has the database's new sessions log every lock wait past
// 100 ms until the returned func undoes it.
func (e *env) lockLogging(ctx context.Context) (func(), error) {
	var name string
	if err := e.pool.QueryRow(ctx, "SELECT current_database()").Scan(&name); err != nil {
		return func() {}, err
	}
	db := pgx.Identifier{name}.Sanitize()
	undo := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = e.pool.Exec(ctx, "ALTER DATABASE "+db+" RESET deadlock_timeout")
		_, _ = e.pool.Exec(ctx, "ALTER DATABASE "+db+" RESET log_lock_waits")
	}
	for _, set := range []string{"log_lock_waits = on", "deadlock_timeout = '100ms'"} {
		if _, err := e.pool.Exec(ctx, "ALTER DATABASE "+db+" SET "+set); err != nil {
			undo()
			return func() {}, err
		}
	}
	return undo, nil
}
