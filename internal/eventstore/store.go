// Package eventstore is OpenRails' event store on ClickHouse (Deps.ClickHouse):
// raw events and the rollups ClickHouse materializes from them, while money
// stays in PostgreSQL. Usage is its first event family. A family is a table on
// one envelope (merchant_id, event_id, customer_id, occurred_at, ingested_at,
// source, source_id, a type and properties) with its own sort key, TTL and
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

// Migrations are the embedded migrations in order.
func Migrations() ([]Migration, error) {
	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	out := make([]Migration, 0, len(names))
	for _, path := range names {
		name := strings.TrimPrefix(path, "migrations/")
		m := migrationName.FindStringSubmatch(name)
		if m == nil {
			return nil, fmt.Errorf("eventstore: migration %s is not NNNN_name.sql", name)
		}
		version, _ := strconv.ParseUint(m[1], 10, 32)
		body, err := migrationFiles.ReadFile(path)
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

// An insert is resent for at most ResendHorizon after its first send (a
// delivery older than it is parked, never inserted), so every table the
// store inserts into keeps the deduplication tokens of at least that long:
// ClickHouse keeps a table's last N block hashes (a non-replicated table's
// non_replicated_deduplication_window, a replicated one's
// replicated_deduplication_window, which async inserts use too) and, when
// replicated, none older than replicated_deduplication_window_seconds
// counted from its newest. At InsertRate inserts a second, the most a table
// takes, DedupWindow hashes span ResendHorizon; the migration keeps them
// DedupSeconds. Open refuses a table that keeps fewer.
const (
	ResendHorizon = time.Hour
	InsertRate    = 100
	DedupWindow   = InsertRate * uint64(ResendHorizon/time.Second)
	DedupSeconds  = 7 * 24 * 60 * 60
)

// Options is how Open prepares the database.
type Options struct {
	// Validate checks that every migration is applied and applies none: a
	// one-off command reads the store, it never migrates it.
	Validate bool
	Logger   *slog.Logger
	// Serialize runs the migration holding a lock every process migrating
	// the database takes (migrate.ClickHouseLock); nil runs it unlocked.
	Serialize func(ctx context.Context, migrate func() error) error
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
	if opts.EventsKeptDays < 0 {
		return nil, fmt.Errorf("eventstore: raw usage events must be kept at least a day, not %d", opts.EventsKeptDays)
	}
	s := &Store{conn: conn, database: database, eventsKept: cmp.Or(opts.EventsKeptDays, DefaultEventsKeptDays), downCh: make(chan struct{}, 1)}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	var err error
	switch {
	case opts.Validate:
		err = s.validate(ctx)
	case opts.Serialize != nil:
		err = opts.Serialize(ctx, func() error { return s.migrate(ctx, logger) })
	default:
		err = s.migrate(ctx, logger)
	}
	if err != nil {
		return nil, err
	}
	if err := s.deduplicates(ctx); err != nil {
		return nil, err
	}
	if s.id, err = s.identity(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// Migrate creates or upgrades database on conn: openrails.MigrateClickHouse.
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

// resolve names the store's database in a statement.
func (s *Store) resolve(stmt string) string {
	return strings.ReplaceAll(stmt, databaseToken, "`"+s.database+"`")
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

func (s *Store) migrate(ctx context.Context, logger *slog.Logger) error {
	migrations, err := Migrations()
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

// validate refuses a database Migrate has not prepared for this build.
func (s *Store) validate(ctx context.Context) error {
	migrations, err := Migrations()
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

// keepEvents sets usage_events' TTL to the deployment's EventsKeptDays.
// Parts are dropped whole, by day of ingestion.
func (s *Store) keepEvents(ctx context.Context, logger *slog.Logger) error {
	var engine string
	if err := s.conn.QueryRow(ctx, "SELECT engine_full FROM system.tables WHERE database = "+stringLiteral(s.database)+
		" AND name = 'usage_events'").Scan(&engine); err != nil {
		return fmt.Errorf("eventstore: read usage_events' TTL: %w", err)
	}
	want := eventsTTL(s.eventsKept)
	if strings.Contains(engine, want+" ") || strings.HasSuffix(engine, want) {
		return nil
	}
	if err := s.conn.Exec(ctx, s.resolve(fmt.Sprintf("ALTER TABLE {database}.usage_events MODIFY TTL toDateTime(ingested_at) + INTERVAL %d DAY", s.eventsKept))); err != nil {
		return fmt.Errorf("eventstore: keep raw usage events %d days: %w", s.eventsKept, err)
	}
	logger.InfoContext(ctx, "event store: raw usage events are kept", "database", s.database, "days", s.eventsKept)
	return nil
}

// dedupWindow is a setting of a table's insert deduplication window, the
// least it must be, and how a table's own value reads in its engine_full.
type dedupWindow struct {
	name       string
	least      uint64
	replicated bool
	set        *regexp.Regexp
}

func window(name string, least uint64, replicated bool) dedupWindow {
	return dedupWindow{name, least, replicated, regexp.MustCompile(`\b` + name + ` = (\d+)`)}
}

var dedupWindows = []dedupWindow{
	window("non_replicated_deduplication_window", DedupWindow, false),
	window("replicated_deduplication_window", DedupWindow, true),
	window("replicated_deduplication_window_seconds", DedupSeconds, true),
}

// deduplicates refuses a store any of whose tables keeps less of a
// deduplication window than DedupWindow: an insert retried there could count
// twice in a rollup. A table's own setting wins over the server's default.
func (s *Store) deduplicates(ctx context.Context) error {
	defaults := map[string]uint64{}
	err := s.query(ctx, "read deduplication defaults", "SELECT name, toUInt64(value) FROM system.merge_tree_settings WHERE name IN "+
		"('non_replicated_deduplication_window', 'replicated_deduplication_window', 'replicated_deduplication_window_seconds')",
		func(rows interface{ Scan(...any) error }) error {
			var name string
			var value uint64
			if err := rows.Scan(&name, &value); err != nil {
				return err
			}
			defaults[name] = value
			return nil
		})
	if err != nil {
		return err
	}
	type table struct{ name, engine, full string }
	var tables []table
	err = s.query(ctx, "read deduplication windows", "SELECT name, engine, engine_full FROM system.tables WHERE database = "+stringLiteral(s.database)+
		" AND engine LIKE '%MergeTree' AND name != 'schema_migrations' ORDER BY name", func(rows interface{ Scan(...any) error }) error {
		var t table
		if err := rows.Scan(&t.name, &t.engine, &t.full); err != nil {
			return err
		}
		tables = append(tables, t)
		return nil
	})
	if err != nil {
		return err
	}
	for _, t := range tables {
		replicated := strings.HasPrefix(t.engine, "Replicated") || strings.HasPrefix(t.engine, "Shared")
		for _, w := range dedupWindows {
			if w.replicated != replicated {
				continue
			}
			value := defaults[w.name]
			if m := w.set.FindStringSubmatch(t.full); m != nil {
				value, _ = strconv.ParseUint(m[1], 10, 64)
			}
			if value < w.least {
				return fmt.Errorf("eventstore: ClickHouse table %s.%s keeps %s = %d, at least %d is needed: a retried insert could count twice; "+
					"ALTER TABLE %s.%s MODIFY SETTING %s = %d", s.database, t.name, w.name, value, w.least, s.database, t.name, w.name, w.least)
			}
		}
	}
	return nil
}

func required(err error) error {
	return fmt.Errorf("%w; run openrails.MigrateClickHouse before application startup: %w", billing.ErrMigrationsRequired, err)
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
