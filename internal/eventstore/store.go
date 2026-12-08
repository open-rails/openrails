// Package eventstore is OpenRails' event store on ClickHouse (Deps.ClickHouse):
// raw events and the rollups ClickHouse materializes from them, while money
// stays in PostgreSQL. Usage is its first event family. A family is a table on
// one envelope (merchant_id, event_id, customer_id, occurred_at, ingested_at,
// source, id, a type and properties) with its own sort key, TTL and
// rollups; every key leads with merchant_id and every query names it, taken
// from the context.
//
// Its DDL is embedded migrations, applied by New (or Migrate) and recorded in
// the database's own schema_migrations. A store has an identity, created with
// it, that PostgreSQL records when it first attaches.
package eventstore

import (
	"cmp"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// databaseToken is how a migration names the store's database.
const databaseToken = "{database}"

// Migration is one embedded migration: its statements name the store's
// database {database}.
type Migration struct {
	Version    uint32
	Name       string
	Checksum   string
	Statements []string
}

var migrationName = regexp.MustCompile(`^(\d{4})_[a-z0-9_]+\.sql$`)

// Chain is this build's migration files.
func Chain() fs.FS {
	chain, _ := fs.Sub(migrationFiles, "migrations") // a valid directory name never fails
	return chain
}

// Migrations are this build's migrations in order.
func Migrations() ([]Migration, error) {
	return loadMigrations(Chain())
}

// loadMigrations reads chain's NNNN_name.sql files in order, one per version.
func loadMigrations(chain fs.FS) ([]Migration, error) {
	names, err := fs.Glob(chain, "*.sql")
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	out := make([]Migration, 0, len(names))
	for _, name := range names {
		m := migrationName.FindStringSubmatch(name)
		if m == nil {
			return nil, fmt.Errorf("eventstore: migration %s is not NNNN_name.sql", name)
		}
		version, _ := strconv.ParseUint(m[1], 10, 32)
		if n := len(out); n > 0 && out[n-1].Version == uint32(version) {
			return nil, fmt.Errorf("eventstore: migrations %s and %s share version %d", out[n-1].Name, name, version)
		}
		body, err := fs.ReadFile(chain, name)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(body)
		statements := Statements(string(body))
		if len(statements) == 0 {
			return nil, fmt.Errorf("eventstore: migration %s has no statement", name)
		}
		out = append(out, Migration{Version: uint32(version), Name: name, Checksum: hex.EncodeToString(sum[:]), Statements: statements})
	}
	return out, nil
}

// Statements splits a migration into its statements: whole-line -- comments
// are dropped, and a statement ends with a semicolon.
func Statements(body string) []string {
	var kept []string
	for line := range strings.Lines(body) {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			kept = append(kept, line)
		}
	}
	var out []string
	for stmt := range strings.SplitSeq(strings.Join(kept, ""), ";") {
		if stmt = strings.TrimSpace(stmt); stmt != "" {
			out = append(out, stmt)
		}
	}
	return out
}

// Store is the event store in one ClickHouse database. The host opens and
// closes its connection.
type Store struct {
	conn       driver.Conn
	database   string
	id         uuid.UUID
	eventsKept int
	down       atomic.Bool
	downCh     chan struct{}
}

// Availability is the last health probe's view of the attached store.
func (s *Store) Availability() error {
	if s.down.Load() {
		return ErrUnavailable
	}
	return nil
}

// DownSignal notifies a health monitor when a live store operation observes an
// outage so recovery probing starts immediately.
func (s *Store) DownSignal() <-chan struct{} { return s.downCh }

func (s *Store) markDown() {
	if !s.down.Swap(true) && s.downCh != nil {
		select {
		case s.downCh <- struct{}{}:
		default:
		}
	}
}

// DefaultEventsKeptDays is how long raw usage events are kept after
// ingestion unless the deployment says otherwise
// (Config.ClickHouse.EventsKeptDays).
const DefaultEventsKeptDays = 7

// DefaultRawEventsKeptDays is the minimum retention of decoupled
// raw_usage_events.
const DefaultRawEventsKeptDays = 30

// DefaultEventDedupKeptDays is the minimum retention of the merchant-wide
// usage_events_by_id deduplication index: 40 days, exceeding the 35-day usage
// ingest window (and raw_usage_events' 30-day retention) with a 5-day margin
// so deduplication and rollup anti-joins hold past raw usage_events expiry.
const DefaultEventDedupKeptDays = 40

// Usage is counted by ingest window: RollupWindow of the time the store took
// each copy of an event (ingested_at, ClickHouse's clock). An event counts in
// the window of its earliest copy, wherever and however late its others
// land. A window is rolled up once IngestMargin has passed after its end, and
// checked again from raw events once RecheckAfter has: a copy whose insert
// committed late is counted then, and a later copy it precedes is taken back
// from its own window's recheck. A window's own rows are kept LedgerKept: it
// can be rolled up again, and is only changed by the difference, while they
// are.
const (
	RollupWindow  = time.Minute
	IngestMargin  = 35 * time.Second
	RecheckAfter  = time.Hour
	LedgerKept    = 2 * 24 * time.Hour
	InsertTimeout = 20 * time.Second
)

// MinEventsKeptDays is the least raw retention: a window is rolled up again
// only while every copy of its events is still kept.
const MinEventsKeptDays = 3

// MaxEventsKeptDays bounds raw usage event retention: ten years, far inside
// what time.Duration holds.
const MaxEventsKeptDays = 3650

// Options is how Open prepares the database.
type Options struct {
	// Validate checks that every migration is applied and applies none: a
	// one-off command reads the store, it never migrates it.
	Validate bool
	Logger   *slog.Logger
	// Serialize runs the migration holding a lock every process migrating
	// the database takes (migrate.ClickHouseLock); nil runs it unlocked.
	Serialize func(ctx context.Context, migrate func() error) error
	// Chain is the migration files; nil is this build's (Chain).
	Chain fs.FS
	// EventsKeptDays is how long raw usage events are kept after ingestion;
	// 0 is DefaultEventsKeptDays. Migrating sets usage_events' TTL to it.
	EventsKeptDays int
}

// Open creates or upgrades database on conn (with opts.Validate, checks it)
// and reads the store's identity.
func Open(ctx context.Context, conn driver.Conn, database string, opts Options) (*Store, error) {
	if conn == nil {
		return nil, errors.New("eventstore: a ClickHouse connection is required")
	}
	if opts.EventsKeptDays != 0 && (opts.EventsKeptDays < MinEventsKeptDays || opts.EventsKeptDays > MaxEventsKeptDays) {
		return nil, fmt.Errorf("eventstore: raw usage events must be kept %d to %d days, not %d", MinEventsKeptDays, MaxEventsKeptDays, opts.EventsKeptDays)
	}
	s := &Store{conn: conn, database: database, eventsKept: cmp.Or(opts.EventsKeptDays, DefaultEventsKeptDays), downCh: make(chan struct{}, 1)}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	chain := opts.Chain
	if chain == nil {
		chain = Chain()
	}
	var err error
	switch {
	case opts.Validate:
		err = s.validate(ctx, chain)
	case opts.Serialize != nil:
		err = opts.Serialize(ctx, func() error { return s.migrate(ctx, logger, chain) })
	default:
		err = s.migrate(ctx, logger, chain)
	}
	if err != nil {
		return nil, err
	}
	if s.id, err = s.identity(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// Migrate creates or upgrades database on conn: embedded.MigrateClickHouse.
func Migrate(ctx context.Context, conn driver.Conn, database string, opts Options) error {
	opts.Validate = false
	_, err := Open(ctx, conn, database, opts)
	return err
}

// ID is the store's identity: created with its database, kept by a backup and
// restore of it, new when the database is created again.
func (s *Store) ID() uuid.UUID { return s.id }

// EventsKept is how long raw usage events are kept after ingestion: what
// reads by invoker reach back to.
func (s *Store) EventsKept() time.Duration { return time.Duration(s.eventsKept) * 24 * time.Hour }

// RawEventsKeptDays is how many days raw_usage_events is kept: always at least
// DefaultRawEventsKeptDays (30) and never shorter than EventsKeptDays.
func (s *Store) RawEventsKeptDays() int { return max(s.eventsKept, DefaultRawEventsKeptDays) }

// RawEventsKept is how long raw_usage_events is kept.
func (s *Store) RawEventsKept() time.Duration {
	return time.Duration(s.RawEventsKeptDays()) * 24 * time.Hour
}

// EventDedupKeptDays is how many days usage_events_by_id is kept: always at
// least DefaultEventDedupKeptDays (40) and never shorter than EventsKeptDays.
func (s *Store) EventDedupKeptDays() int { return max(s.eventsKept, DefaultEventDedupKeptDays) }

// EventDedupKept is how long usage_events_by_id keeps event identities for
// deduplication past raw usage_events retention.
func (s *Store) EventDedupKept() time.Duration {
	return time.Duration(s.EventDedupKeptDays()) * 24 * time.Hour
}

// RequireEventsKept refuses a read of raw usage events from before what the
// store keeps at now: 400 usage_events_expired. A total that silently lost
// its start would mislead, so nothing is clamped.
func (s *Store) RequireEventsKept(now, from time.Time) error {
	if kept := now.UTC().Add(-s.EventsKept()); from.Before(kept) {
		return apperr.New(http.StatusBadRequest, billing.CodeUsageEventsExpired,
			fmt.Sprintf("usage by invoker reads raw usage events, kept %d days: from must be %s or later; group by event_type or meter to read further back",
				s.eventsKept, kept.Format(time.RFC3339))).WithParam("from")
	}
	return nil
}

// RequireMeterEventsKept refuses a meter dimension query whose window starts
// before raw usage event retention: 400 usage_events_expired.
func (s *Store) RequireMeterEventsKept(now, from time.Time) error {
	if kept := now.UTC().Add(-s.EventsKept()); from.Before(kept) {
		return apperr.New(http.StatusBadRequest, billing.CodeUsageEventsExpired,
			fmt.Sprintf("meter queries read raw usage events, kept %d days: from must be %s or later",
				s.eventsKept, kept.Format(time.RFC3339))).WithParam("from")
	}
	return nil
}

// DormantUsage is the config.invalid subject a merchant's dormant usage
// catalog opens on a deployment without an event store: meters and limits
// that serve nothing until one is attached, or a document without them
// removes them.
const DormantUsage = "dormant_usage"

// Required is the refusal of what needs the event store, on a deployment
// without one.
func Required(what string) error {
	return apperr.New(http.StatusConflict, billing.CodeEventStoreRequired, what+" needs the event store: the deployment has no ClickHouse (Deps.ClickHouse)")
}

// resolve names the store's database in a statement without modifying quoted
// string literals, quoted identifiers, or SQL comments.
func (s *Store) resolve(stmt string) string {
	if !strings.Contains(stmt, databaseToken) {
		return stmt
	}
	replacement := "`" + s.database + "`"
	var b strings.Builder
	b.Grow(len(stmt))
	for i := 0; i < len(stmt); {
		switch stmt[i] {
		case '\'':
			start := i
			i++
			for i < len(stmt) {
				if stmt[i] == '\\' && i+1 < len(stmt) {
					i += 2
					continue
				}
				if stmt[i] == '\'' {
					i++
					if i < len(stmt) && stmt[i] == '\'' {
						i++
						continue
					}
					break
				}
				i++
			}
			b.WriteString(stmt[start:i])
		case '"', '`':
			quote := stmt[i]
			start := i
			i++
			for i < len(stmt) {
				if stmt[i] == '\\' && i+1 < len(stmt) {
					i += 2
					continue
				}
				if stmt[i] == quote {
					i++
					if i < len(stmt) && stmt[i] == quote {
						i++
						continue
					}
					break
				}
				i++
			}
			b.WriteString(stmt[start:i])
		case '-':
			if i+1 < len(stmt) && stmt[i+1] == '-' {
				start := i
				for i < len(stmt) && stmt[i] != '\n' {
					i++
				}
				b.WriteString(stmt[start:i])
				continue
			}
			b.WriteByte(stmt[i])
			i++
		case '/':
			if i+1 < len(stmt) && stmt[i+1] == '*' {
				start := i
				i += 2
				for i+1 < len(stmt) && !(stmt[i] == '*' && stmt[i+1] == '/') {
					i++
				}
				if i+1 < len(stmt) {
					i += 2
				} else {
					i = len(stmt)
				}
				b.WriteString(stmt[start:i])
				continue
			}
			b.WriteByte(stmt[i])
			i++
		default:
			if strings.HasPrefix(stmt[i:], databaseToken) {
				b.WriteString(replacement)
				i += len(databaseToken)
				continue
			}
			b.WriteByte(stmt[i])
			i++
		}
	}
	return b.String()
}

// exec runs a statement. Racing replicas both create: the loser of IF NOT
// EXISTS may be told it exists.
func (s *Store) exec(ctx context.Context, stmt string) error {
	err := s.conn.Exec(ctx, s.resolve(stmt))
	if exists(err) {
		return nil
	}
	return err
}

// ClickHouse's TABLE_ALREADY_EXISTS and DATABASE_ALREADY_EXISTS; and the codes
// of a database or table that is not there.
const (
	codeTableExists     = 57
	codeDatabaseExists  = 82
	codeUnknownTable    = 60
	codeUnknownDatabase = 81
)

func exists(err error) bool {
	var ex *clickhouse.Exception
	return errors.As(err, &ex) && (ex.Code == codeTableExists || ex.Code == codeDatabaseExists)
}

func missing(err error) bool {
	var ex *clickhouse.Exception
	return errors.As(err, &ex) && (ex.Code == codeUnknownTable || ex.Code == codeUnknownDatabase)
}

const migrationsTable = `CREATE TABLE IF NOT EXISTS {database}.schema_migrations (
    version UInt32,
    name String,
    checksum String,
    applied_at DateTime64(6, 'UTC')
) ENGINE = ReplacingMergeTree(applied_at)
ORDER BY version`

// applied is each recorded migration's checksum, by version.
func (s *Store) applied(ctx context.Context) (map[uint32]string, error) {
	rows, err := s.conn.Query(ctx, s.resolve(`SELECT version, checksum FROM {database}.schema_migrations FINAL`))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uint32]string{}
	for rows.Next() {
		var version uint32
		var checksum string
		if err := rows.Scan(&version, &checksum); err != nil {
			return nil, err
		}
		out[version] = checksum
	}
	return out, rows.Err()
}

func (s *Store) migrate(ctx context.Context, logger *slog.Logger, chain fs.FS) error {
	migrations, err := loadMigrations(chain)
	if err != nil {
		return err
	}
	if err := s.exec(ctx, "CREATE DATABASE IF NOT EXISTS "+databaseToken); err != nil {
		return fmt.Errorf("eventstore: create database %s: %w", s.database, err)
	}
	if err := s.exec(ctx, migrationsTable); err != nil {
		return fmt.Errorf("eventstore: %w", err)
	}
	applied, err := s.applied(ctx)
	if err != nil {
		return fmt.Errorf("eventstore: read migrations: %w", err)
	}
	for _, m := range migrations {
		if checksum, ok := applied[m.Version]; ok {
			if checksum != m.Checksum {
				return fmt.Errorf("eventstore: ClickHouse database %s recorded migration %s with other content", s.database, m.Name)
			}
			continue
		}
		for _, stmt := range m.Statements {
			if err := s.exec(ctx, stmt); err != nil {
				return fmt.Errorf("eventstore: migration %s: %w", m.Name, err)
			}
		}
		if err := s.conn.Exec(ctx, s.resolve(`INSERT INTO {database}.schema_migrations (version, name, checksum, applied_at) VALUES (?, ?, ?, ?)`),
			m.Version, m.Name, m.Checksum, time.Now().UTC()); err != nil {
			return fmt.Errorf("eventstore: record migration %s: %w", m.Name, err)
		}
		logger.InfoContext(ctx, "event store: applied ClickHouse migration", "database", s.database, "migration", m.Name)
	}
	if err := s.keepEvents(ctx, logger); err != nil {
		return err
	}
	// The first to create the view names the store; later ones find it.
	return s.exec(ctx, fmt.Sprintf("CREATE VIEW IF NOT EXISTS %s.store AS SELECT toUUID('%s') AS id", databaseToken, uuidutil.NewV7()))
}

// validate refuses a database Migrate has not prepared with chain.
func (s *Store) validate(ctx context.Context, chain fs.FS) error {
	migrations, err := loadMigrations(chain)
	if err != nil {
		return err
	}
	applied, err := s.applied(ctx)
	if missing(err) {
		return required(fmt.Errorf("ClickHouse database %s is not migrated", s.database))
	}
	if err != nil {
		return fmt.Errorf("eventstore: read migrations: %w", err)
	}
	for _, m := range migrations {
		switch checksum, ok := applied[m.Version]; {
		case !ok:
			return required(fmt.Errorf("ClickHouse migration %s is not applied", m.Name))
		case checksum != m.Checksum:
			return required(fmt.Errorf("ClickHouse migration %s was applied with other content", m.Name))
		}
	}
	return nil
}

// eventsTTL is usage_events' TTL for days, as ClickHouse prints it.
func eventsTTL(days int) string {
	return fmt.Sprintf("TTL toDateTime(ingested_at) + toIntervalDay(%d)", days)
}

// keepEvents sets usage_events' TTL to EventsKeptDays, usage_events_by_id's to
// max(EventsKeptDays, DefaultEventDedupKeptDays) (40d), and raw_usage_events'
// to max(EventsKeptDays, DefaultRawEventsKeptDays) (30d) so deduplication
// covers the full 35-day ingest window and raw telemetry's lifetime. Parts are
// dropped whole, by day of ingestion.
func (s *Store) keepEvents(ctx context.Context, logger *slog.Logger) error {
	rows, err := s.conn.Query(ctx, "SELECT name, engine_full FROM system.tables WHERE database = "+stringLiteral(s.database)+
		" AND name IN ('usage_events', 'usage_events_by_id', 'raw_usage_events') ORDER BY name")
	if err != nil {
		return fmt.Errorf("eventstore: read usage_events' TTL: %w", err)
	}
	defer rows.Close()
	engines := map[string]string{}
	for rows.Next() {
		var name, engine string
		if err := rows.Scan(&name, &engine); err != nil {
			return fmt.Errorf("eventstore: read usage_events' TTL: %w", err)
		}
		engines[name] = engine
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("eventstore: read usage_events' TTL: %w", err)
	}
	if _, ok := engines["usage_events"]; !ok {
		return fmt.Errorf("eventstore: read usage_events' TTL: table usage_events not found")
	}
	type ttlTarget struct {
		table string
		days  int
	}
	targets := []ttlTarget{
		{table: "usage_events", days: s.eventsKept},
		{table: "usage_events_by_id", days: s.EventDedupKeptDays()},
		{table: "raw_usage_events", days: s.RawEventsKeptDays()},
	}
	changed := false
	for _, target := range targets {
		engine, ok := engines[target.table]
		if !ok {
			continue
		}
		want := eventsTTL(target.days)
		if strings.Contains(engine, want+" ") || strings.HasSuffix(engine, want) {
			continue
		}
		if err := s.conn.Exec(ctx, s.resolve(fmt.Sprintf("ALTER TABLE {database}.%s MODIFY TTL toDateTime(ingested_at) + INTERVAL %d DAY", target.table, target.days))); err != nil {
			return fmt.Errorf("eventstore: keep %s %d days: %w", target.table, target.days, err)
		}
		changed = true
	}
	if changed {
		logger.InfoContext(ctx, "event store: raw usage events are kept", "database", s.database, "days", s.eventsKept, "dedup_days", s.EventDedupKeptDays(), "raw_days", s.RawEventsKeptDays())
	}
	return nil
}

func required(err error) error {
	return fmt.Errorf("%w; run embedded.MigrateClickHouse before application startup: %w", billing.ErrMigrationsRequired, err)
}

func (s *Store) identity(ctx context.Context) (uuid.UUID, error) {
	var id uuid.UUID
	err := s.conn.QueryRow(ctx, s.resolve(`SELECT id FROM {database}.store`)).Scan(&id)
	switch {
	case missing(err):
		return uuid.Nil, required(fmt.Errorf("ClickHouse database %s has no store identity", s.database))
	case err != nil:
		return uuid.Nil, fmt.Errorf("eventstore: read identity: %w", err)
	}
	return id, nil
}
