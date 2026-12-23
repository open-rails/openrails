package eventstore

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/stretchr/testify/require"
)

func TestMigrationsSplitIntoDatabaseQualifiedStatements(t *testing.T) {
	migrations, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) == 0 || migrations[0].Name != "0001_usage.sql" {
		t.Fatalf("migrations = %+v", migrations)
	}
	for i, m := range migrations {
		if m.Version != uint32(i+1) {
			t.Fatalf("migration %s is version %d, not %d: versions run 1, 2, 3 …", m.Name, m.Version, i+1)
		}
	}
	s := &Store{database: "critical_x"}
	created := map[string]bool{}
	for _, m := range migrations {
		for _, stmt := range m.Statements {
			if strings.Contains(stmt, "--") {
				t.Fatalf("a comment reached a statement: %s", stmt)
			}
			resolved := s.resolve(stmt)
			if strings.Contains(resolved, databaseToken) || !strings.Contains(resolved, "`critical_x`.") {
				t.Fatalf("statement does not name the database: %s", resolved)
			}
			fields := strings.Fields(stmt)
			if len(fields) > 5 && fields[0] == "CREATE" && fields[1] == "TABLE" {
				created[fields[5]] = true
			}
		}
	}
	for _, name := range []string{"{database}.usage_events", "{database}.usage_periods", "{database}.limit_usage", "{database}.usage_history"} {
		if !created[name] {
			t.Errorf("no CREATE TABLE %s in %v", name, created)
		}
	}
}

func TestRollupReadGapHoldsOnlyUnresolvedAgedWindows(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	store := &Store{eventsKept: DefaultEventsKeptDays}
	r := rollupOf("usage_periods")
	recent, err := windowOf(now.Add(-time.Hour))
	require.NoError(t, err)
	aged, err := windowOf(now.Add(-3 * 24 * time.Hour))
	require.NoError(t, err)
	expired, err := windowOf(now.Add(-8 * 24 * time.Hour))
	require.NoError(t, err)

	require.NoError(t, store.rollupReadGap(r, 0, 0, now))
	require.NoError(t, store.rollupReadGap(r, recent, recent-1, now))
	require.NoError(t, store.rollupReadGap(r, aged, aged, now))
	for _, marks := range [][2]window{{aged, aged - 1}, {expired, expired}} {
		var gap *RollupGap
		err := store.rollupReadGap(r, marks[0], marks[1], now)
		require.ErrorAs(t, err, &gap)
		require.ErrorIs(t, err, ErrUnavailable)
		require.Equal(t, r.table, gap.Table)
	}
}

func TestNumberedMigrationsLoadInVersionOrder(t *testing.T) {
	file := func(body string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(body)} }
	migrations, err := loadMigrations(fstest.MapFS{
		"0010_late.sql":  file("SELECT 10;"),
		"0002_next.sql":  file("-- two\nSELECT 2;\nSELECT 3;"),
		"0001_first.sql": file("SELECT 1;"),
		"notes.md":       file("not a migration"),
	})
	require.NoError(t, err)
	var got []string
	for _, m := range migrations {
		got = append(got, fmt.Sprintf("%d %s %d", m.Version, m.Name, len(m.Statements)))
	}
	require.Equal(t, []string{"1 0001_first.sql 1", "2 0002_next.sql 2", "10 0010_late.sql 1"}, got)

	_, err = loadMigrations(fstest.MapFS{"0001_first.sql": file("SELECT 1;"), "0002_a.sql": file("SELECT 2;"), "0002_b.sql": file("SELECT 3;")})
	require.ErrorContains(t, err, "migrations 0002_a.sql and 0002_b.sql share version 2")
	_, err = loadMigrations(fstest.MapFS{"2_short.sql": file("SELECT 1;")})
	require.ErrorContains(t, err, "is not NNNN_name.sql")
	_, err = loadMigrations(fstest.MapFS{"0001_empty.sql": file("-- nothing\n")})
	require.ErrorContains(t, err, "has no statement")
}

func TestStatementsDropWholeLineComments(t *testing.T) {
	got := Statements("-- a; b\nCREATE TABLE a (x UInt8) ENGINE = Memory;\n  -- c\n\nSELECT 1;\n")
	want := []string{"CREATE TABLE a (x UInt8) ENGINE = Memory", "SELECT 1"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("Statements = %q", got)
	}
}

func TestResolveSkipsQuotedLiteralsAndComments(t *testing.T) {
	s := &Store{database: "billing_db"}
	stmt := "SELECT * FROM {database}.usage_events WHERE event_type = " +
		stringLiteral("foo{database}bar") +
		" AND source = " + stringLiteral(`it's \{database}\`) +
		" AND note = 'escaped''{database}' /* {database} */ -- {database}\nAND id IN (SELECT id FROM {database}.usage_events)"
	got := s.resolve(stmt)
	want := "SELECT * FROM `billing_db`.usage_events WHERE event_type = 'foo{database}bar'" +
		` AND source = 'it\'s \\{database}\\'` +
		" AND note = 'escaped''{database}' /* {database} */ -- {database}\nAND id IN (SELECT id FROM `billing_db`.usage_events)"
	require.Equal(t, want, got)
}

func TestLiteralsAreFormattedValues(t *testing.T) {
	id := uuid.MustParse("01938e4a-0000-7000-8000-000000000001")
	if got := uuidLiteral(id); got != "toUUID('01938e4a-0000-7000-8000-000000000001')" {
		t.Fatal(got)
	}
	at := time.Date(2026, 11, 24, 1, 2, 3, 123456789, time.FixedZone("x", 3600))
	if got := timeLiteral(at); got != "toDateTime64('2026-11-24 00:02:03.123456', 6, 'UTC')" {
		t.Fatal(got)
	}
}

func TestUnitSumsSaturateToInt64(t *testing.T) {
	sum := func(xs ...int64) *big.Int {
		n := new(big.Int)
		for _, x := range xs {
			n.Add(n, big.NewInt(x))
		}
		return n
	}
	for _, c := range []struct {
		sum  *big.Int
		want int64
	}{
		{sum(200, 300), 500},
		{sum(-200, 3), -197},
		{sum(math.MaxInt64), math.MaxInt64},
		{sum(math.MaxInt64, 1), math.MaxInt64},
		{sum(math.MaxInt64, math.MaxInt64), math.MaxInt64},
		{sum(math.MinInt64), math.MinInt64},
		{sum(math.MinInt64, -1), math.MinInt64},
	} {
		if got := saturate(c.sum); got != c.want {
			t.Errorf("saturate(%s) = %d, want %d", c.sum, got, c.want)
		}
	}
}

// A period total past int64, its quantity or its stated amount, is clamped
// and flagged: a posting refuses it rather than bill the clamp.
func TestPeriodSumsFlagATotalPastInt64(t *testing.T) {
	past := new(big.Int).Add(big.NewInt(math.MaxInt64), big.NewInt(1))
	for _, c := range []struct {
		quantity, stated *big.Int
		q, s             int64
		over             bool
	}{
		{big.NewInt(9_223_372_036_854_775_807), big.NewInt(0), math.MaxInt64, 0, false},
		{past, big.NewInt(5), math.MaxInt64, 5, true},
		{big.NewInt(3), past, 3, math.MaxInt64, true},
	} {
		q, s, over := periodSums(c.quantity, c.stated)
		if q != c.q || s != c.s || over != c.over {
			t.Errorf("periodSums(%s, %s) = %d, %d, %v; want %d, %d, %v", c.quantity, c.stated, q, s, over, c.q, c.s, c.over)
		}
	}
}

type fakeConn struct {
	driver.Conn
	id       uuid.UUID
	pingErr  error
	queryErr error
	execErr  error
	batchErr error
	queries  int
	execs    int
	batches  int
}

func (c *fakeConn) Ping(context.Context) error { return c.pingErr }

func (c *fakeConn) Query(context.Context, string, ...any) (driver.Rows, error) {
	c.queries++
	if c.queryErr != nil {
		return nil, c.queryErr
	}
	return &emptyRows{}, nil
}

func (c *fakeConn) QueryRow(context.Context, string, ...any) driver.Row {
	return idRow{id: c.id}
}

func (c *fakeConn) Exec(context.Context, string, ...any) error {
	c.execs++
	return c.execErr
}

func (c *fakeConn) PrepareBatch(context.Context, string, ...driver.PrepareBatchOption) (driver.Batch, error) {
	c.batches++
	if c.batchErr != nil {
		return nil, c.batchErr
	}
	return &noopBatch{}, nil
}

type emptyRows struct{ driver.Rows }

func (*emptyRows) Next() bool   { return false }
func (*emptyRows) Err() error   { return nil }
func (*emptyRows) Close() error { return nil }

type idRow struct {
	driver.Row
	id uuid.UUID
}

func (r idRow) Scan(dest ...any) error {
	*(dest[0].(*uuid.UUID)) = r.id
	return nil
}

type noopBatch struct{ driver.Batch }

func (*noopBatch) Append(...any) error { return nil }
func (*noopBatch) Send() error         { return nil }
func (*noopBatch) Abort() error        { return nil }

func TestLiveOutageMarksStoreUnavailableUntilProbeRecovers(t *testing.T) {
	storeID := uuid.New()
	mid := billing.MerchantID(uuid.New())
	customer := billing.CustomerID(uuid.New())
	ctx := merchant.WithID(t.Context(), mid)
	transportErr := errors.New("connection refused")
	before := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sampleEvent := UsageEvent{EventID: uuid.New(), CustomerID: customer, Currency: "USD", EventType: "compute", Outcome: UsageSucceeded}

	t.Run("InsertUsage marks down and gates subsequent calls", func(t *testing.T) {
		conn := &fakeConn{id: storeID, batchErr: transportErr}
		s := &Store{conn: conn, database: "billing", id: storeID, downCh: make(chan struct{}, 1)}

		err := s.InsertUsage(ctx, []UsageEvent{sampleEvent})
		require.ErrorIs(t, err, ErrUnavailable)
		require.ErrorIs(t, s.Availability(), ErrUnavailable)
		select {
		case <-s.DownSignal():
		default:
			t.Fatal("expected DownSignal to be notified on outage")
		}

		// Subsequent live calls fast-fail without hitting ClickHouse.
		require.ErrorIs(t, s.InsertUsage(ctx, []UsageEvent{sampleEvent}), ErrUnavailable)
		_, err = s.UsageExists(ctx, []string{"compute"})
		require.ErrorIs(t, err, ErrUnavailable)
		require.ErrorIs(t, s.EraseCustomer(ctx, customer, "", before), ErrUnavailable)
		require.Equal(t, 1, conn.batches)
		require.Zero(t, conn.queries)
		require.Zero(t, conn.execs)

		// Recovery via ProbeAvailability verifies store identity and clears down.
		conn.batchErr = nil
		require.NoError(t, s.ProbeAvailability(t.Context()))
		require.NoError(t, s.Availability())
		require.NoError(t, s.InsertUsage(ctx, []UsageEvent{sampleEvent}))
		require.Equal(t, 2, conn.batches)
	})

	t.Run("query marks down on transport outage but not on query exception or canceled context", func(t *testing.T) {
		conn := &fakeConn{id: storeID, queryErr: &clickhouse.Exception{Code: 60, Message: "unknown table"}}
		s := &Store{conn: conn, database: "billing", id: storeID, downCh: make(chan struct{}, 1)}

		_, err := s.UsageExists(ctx, []string{"compute"})
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrUnavailable)
		require.NoError(t, s.Availability())

		canceled, cancel := context.WithCancel(ctx)
		cancel()
		conn.queryErr = transportErr
		_, err = s.UsageExists(canceled, []string{"compute"})
		require.Error(t, err)
		require.NoError(t, s.Availability(), "canceled caller must not mark the store down")

		_, err = s.UsageExists(ctx, []string{"compute"})
		require.ErrorIs(t, err, ErrUnavailable)
		require.ErrorIs(t, s.Availability(), ErrUnavailable)
	})

	t.Run("EraseCustomer checks availability and marks down on outage", func(t *testing.T) {
		conn := &fakeConn{id: storeID, execErr: transportErr}
		s := &Store{conn: conn, database: "billing", id: storeID, downCh: make(chan struct{}, 1)}

		require.ErrorIs(t, s.EraseCustomer(ctx, customer, "", before), ErrUnavailable)
		require.ErrorIs(t, s.Availability(), ErrUnavailable)
		require.Equal(t, 1, conn.execs)

		// Already down: EraseCustomer fast-fails without touching ClickHouse.
		require.ErrorIs(t, s.EraseCustomer(ctx, customer, "", before), ErrUnavailable)
		require.Equal(t, 1, conn.execs)

		conn.execErr = nil
		require.NoError(t, s.ProbeAvailability(t.Context()))
		require.NoError(t, s.EraseCustomer(ctx, customer, "", before))
		// 1 failed attempt + 2 statements on usage_events + 2 statements on raw_usage_events.
		require.Equal(t, 5, conn.execs)
	})
}

func TestOpenBoundsEventsKeptDays(t *testing.T) {
	conn := &fakeConn{}
	for _, bad := range []int{-1, MinEventsKeptDays - 1, MaxEventsKeptDays + 1, 106752} {
		_, err := Open(t.Context(), conn, "billing", Options{EventsKeptDays: bad})
		require.Error(t, err, "EventsKeptDays=%d", bad)
	}
}
