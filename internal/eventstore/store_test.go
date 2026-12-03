package eventstore

import (
	"math"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestMigrationsSplitIntoDatabaseQualifiedStatements(t *testing.T) {
	migrations, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) != 7 || migrations[0].Name != "0001_usage.sql" || migrations[1].Name != "0002_usage_intake.sql" ||
		migrations[2].Name != "0003_usage_history_hours.sql" || migrations[3].Name != "0004_usage_history_order.sql" ||
		migrations[4].Version != 5 || migrations[4].Name != "0005_usage_history_quarter_hours.sql" ||
		migrations[5].Version != 6 || migrations[5].Name != "0006_drop_usage_quantities.sql" ||
		migrations[6].Version != 7 || migrations[6].Name != "0007_usage_stream_id.sql" {
		t.Fatalf("migrations = %+v", migrations)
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
	for _, name := range []string{"{database}.usage_intake", "{database}.usage_events", "{database}.limit_usage", "{database}.usage_history"} {
		if !created[name] {
			t.Errorf("no CREATE TABLE %s in %v", name, created)
		}
	}
}

func TestStatementsDropWholeLineComments(t *testing.T) {
	got := Statements("-- a; b\nCREATE TABLE a (x UInt8) ENGINE = Memory;\n  -- c\n\nSELECT 1;\n")
	want := []string{"CREATE TABLE a (x UInt8) ENGINE = Memory", "SELECT 1"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("Statements = %q", got)
	}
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
