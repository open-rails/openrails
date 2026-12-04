package merchantarchive

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/archivewire"
)

func TestSchemaDigestInvarianceAndSensitivity(t *testing.T) {
	colsA := []columnPlan{
		{Name: "id", Type: "uuid", NotNull: true},
		{Name: "merchant_id", Type: "uuid", NotNull: true},
		{Name: "name", Type: "text", NotNull: false},
	}
	colsB := []columnPlan{
		{Name: "name", Type: "text", NotNull: false},
		{Name: "merchant_id", Type: "uuid", NotNull: true},
		{Name: "id", Type: "uuid", NotNull: true},
	}
	sortColumns(colsA)
	sortColumns(colsB)
	if colsA[0].Name != "merchant_id" || colsA[1].Name != "id" || colsA[2].Name != "name" {
		t.Fatalf("unexpected sortColumns order: %+v", colsA)
	}

	d1 := computeSchemaDigest([]tablePlan{{Name: "customers", Columns: colsA}})
	d2 := computeSchemaDigest([]tablePlan{{Name: "customers", Columns: colsB}})
	if d1 != d2 {
		t.Fatalf("schema digest should be attnum-order invariant: %s != %s", d1, d2)
	}
	if len(d1) != 64 {
		t.Fatalf("expected 64-hex digest, got %q", d1)
	}

	// Changing type or NOT NULL must change the digest.
	colsC := []columnPlan{
		{Name: "merchant_id", Type: "uuid", NotNull: true},
		{Name: "id", Type: "uuid", NotNull: true},
		{Name: "name", Type: "text", NotNull: true},
	}
	if d3 := computeSchemaDigest([]tablePlan{{Name: "customers", Columns: colsC}}); d3 == d1 {
		t.Fatalf("expected digest change when NotNull changes")
	}
}

func TestTopoSortDeterministicAndCycleFailsClosed(t *testing.T) {
	order, err := topoSort(
		[]string{"c", "b", "a"},
		[]fkEdge{{child: "c", parent: "a"}, {child: "b", parent: "a"}, {child: "c", parent: "b"}},
	)
	if err != nil {
		t.Fatalf("topoSort: %v", err)
	}
	want := []string{"a", "b", "c"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v", order, want)
	}

	// Self-edge is ignored; mutual cycle fails closed.
	if _, err := topoSort(
		[]string{"a", "b"},
		[]fkEdge{{child: "a", parent: "b"}, {child: "b", parent: "a"}},
	); err == nil {
		t.Fatal("expected cycle error")
	}
}

func TestBuildCopySQLSchemaQualifiedAndDeterministic(t *testing.T) {
	mid := billing.MerchantID(uuid.MustParse("11111111-1111-4111-8111-111111111111"))
	now := time.Date(2026, 6, 1, 12, 0, 0, 123456000, time.UTC)

	sub := tablePlan{
		Name: "subscriptions",
		Columns: []columnPlan{
			{Name: "merchant_id", Type: "uuid", NotNull: true},
			{Name: "id", Type: "uuid", NotNull: true},
			{Name: "status", Type: "text"},
		},
		Derived:   derivedColumns["subscriptions"],
		PKColumns: []string{"merchant_id", "id"},
	}
	copyTo := buildCopyToSQL("relocated_billing", sub, mid, now)
	if !strings.Contains(copyTo, `FROM "relocated_billing"."subscriptions" t`) || strings.Contains(copyTo, "unverified_reason") {
		t.Fatalf("COPY TO names the relocated schema and no derived column: %s", copyTo)
	}
	if !strings.Contains(copyTo, `ORDER BY t."merchant_id", t."id"`) {
		t.Fatalf("expected PK ORDER BY in COPY TO: %s", copyTo)
	}

	copyFrom := buildCopyFromSQL("relocated_billing", sub)
	wantFrom := `COPY "relocated_billing"."subscriptions" ("merchant_id", "id", "status", "unverified_reason", "card_subscription") FROM STDIN`
	if copyFrom != wantFrom {
		t.Fatalf("copyFrom = %q, want %q", copyFrom, wantFrom)
	}

	// Payments uses lineage CTE with relocated schema; its count reads every
	// merchant row, with no lineage.
	pay := tablePlan{
		Name:      "payments",
		Columns:   []columnPlan{{Name: "merchant_id", Type: "uuid"}, {Name: "id", Type: "uuid"}},
		PKColumns: []string{"merchant_id", "id"},
	}
	payTo := buildCopyToSQL("custom_schema", pay, mid, now)
	if !strings.Contains(payTo, `WITH RECURSIVE lineage AS`) || !strings.Contains(payTo, `FROM "custom_schema"."payments"`) || !strings.Contains(payTo, `ORDER BY l.depth, t.id`) {
		t.Fatalf("unexpected payments COPY TO: %s", payTo)
	}
	if count := buildCountSQL("custom_schema", pay, mid, now); count != `SELECT count(*) FROM "custom_schema"."payments" t WHERE t.merchant_id = '11111111-1111-4111-8111-111111111111'::uuid` {
		t.Fatalf("payments count = %s", count)
	}
	if count := buildCountSQL("billing", tablePlan{Name: "consumptions"}, mid, now); !strings.Contains(count, "t.window_ends_at > '2026-06-01T12:00:00.123456Z'::timestamptz") {
		t.Fatalf("consumptions count = %s", count)
	}

	// Table without PK orders by all columns text COLLATE "C" NULLS FIRST.
	wh := tablePlan{
		Name:    "webhook_events",
		Columns: []columnPlan{{Name: "merchant_id", Type: "uuid"}, {Name: "event_id", Type: "text"}},
	}
	whTo := buildCopyToSQL("billing", wh, mid, now)
	if !strings.Contains(whTo, `t."merchant_id"::text COLLATE "C" NULLS FIRST, t."event_id"::text COLLATE "C" NULLS FIRST`) {
		t.Fatalf("unexpected no-PK ORDER BY: %s", whTo)
	}
}

// A restore's COPY failure is the archive's when its reader refused a row or
// PostgreSQL could not read a value; an export's cast error stays a database
// failure.
func TestCopyFailuresClassify(t *testing.T) {
	var ae *Error
	wireWrapped := errors.Join(errors.New("copy failed"), &archivewire.WireError{Err: errors.New("bad line")})
	if !errors.As(classify(wireWrapped), &ae) || ae.Code != "invalid_artifact" {
		t.Fatalf("expected invalid_artifact for wrapped WireError, got %+v", ae)
	}
	if err := classify(&pgconn.PgError{Code: "22P02"}); !errors.As(err, &ae) || ae.Code != "database" {
		t.Fatalf("an export's cast error = %+v", ae)
	}
	if err := classify(&pgconn.PgError{Code: "23514"}); !errors.As(err, &ae) || ae.Code != "integrity" {
		t.Fatalf("expected integrity for 23514, got %+v", ae)
	}

	raw := sampleArchive(t, "customers", []string{"merchant_id", "id"}, testMerchant+"\t44444444-4444-4444-8444-444444444444")
	reader := archivewire.NewReader(bytes.NewReader(raw))
	if _, err := reader.ReadHeader(); err != nil {
		t.Fatal(err)
	}
	if err := copyFailure(reader, "customers", &pgconn.PgError{Code: "22P02"}); !errors.As(err, &ae) || ae.Code != "invalid_artifact" || ae.Table != "customers" {
		t.Fatalf("a value PostgreSQL cannot read = %v", err)
	}
	if err := copyFailure(reader, "customers", &pgconn.PgError{Code: "57014"}); errors.As(err, &ae) {
		t.Fatalf("a canceled COPY with no refusal = %v", err)
	}
	if _, _, _, err := reader.NextTable(); err != nil {
		t.Fatal(err)
	}
	refused := &Error{Code: "invalid_artifact", Table: "customers", Err: errors.New("a card number or a secret in customers.invoice_memo")}
	_, _ = reader.CopyReader(func(string) (string, error) { return "", refused }).Read(make([]byte, 64))
	if err := copyFailure(reader, "customers", &pgconn.PgError{Code: "57014"}); !errors.Is(err, refused) {
		t.Fatalf("a refused row = %v", err)
	}

	// A failed read of the local spool is the deployment's, not the archive's.
	lines := bytes.SplitAfterN(raw, []byte("\n"), 3)
	reader = archivewire.NewReader(io.MultiReader(bytes.NewReader(lines[0]), bytes.NewReader(lines[1]), iotest.ErrReader(errors.New("disk read failed"))))
	if _, err := reader.ReadHeader(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := reader.NextTable(); err != nil {
		t.Fatal(err)
	}
	_, _ = reader.CopyReader(nil).Read(make([]byte, 64))
	if err := copyFailure(reader, "customers", &pgconn.PgError{Code: "57014"}); !errors.As(err, &ae) || ae.Code != "database" {
		t.Fatalf("a spool read failure = %v", err)
	}
}

func TestCopyLineWriterScreensSplitAndMultiLineChunks(t *testing.T) {
	var out bytes.Buffer
	w, err := archivewire.NewWriterWithTenant(&out, testMerchant, "", strings.Repeat("a", 64), 0)
	if err != nil {
		t.Fatalf("NewWriterWithTenant: %v", err)
	}
	customers := testPlan("customers", "id uuid", "invoice_memo text")
	if err := w.TableWithColumns("customers", customers.ColumnNames()); err != nil {
		t.Fatalf("TableWithColumns: %v", err)
	}
	lw := &copyLineWriter{w: w, table: customers}
	// Split a single line across 2 writes, then coalesce 2 lines into 1 write.
	if _, err := lw.Write([]byte(testMerchant + "\t44444444-4444-4444-8444-444444444444\tro")); err != nil {
		t.Fatalf("Write 1: %v", err)
	}
	if _, err := lw.Write([]byte("w1\n" + testMerchant + "\t55555555-5555-4555-8555-555555555555\t\\N\n" + testMerchant + "\t66666666-6666-4666-8666-666666666666\trow3\n")); err != nil {
		t.Fatalf("Write 2: %v", err)
	}
	if lw.count != 3 || len(lw.buf) != 0 {
		t.Fatalf("count=%d buf=%q", lw.count, lw.buf)
	}
	_, err = lw.Write([]byte(testMerchant + "\t77777777-7777-4777-8777-777777777777\tcard 4111 1111 1111 1111\n"))
	var ae *Error
	if !errors.As(err, &ae) || ae.Code != "unsupported_state" || ae.Table != "customers" || strings.Contains(err.Error(), "4111") {
		t.Fatalf("a card number refuses the export: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	info, err := archivewire.CopyVerified(&bytes.Buffer{}, bytes.NewReader(out.Bytes()))
	if err != nil || info.Rows != 3 {
		t.Fatalf("CopyVerified: info=%+v err=%v", info, err)
	}
}

func sampleArchive(t *testing.T, table string, columns []string, lines ...string) []byte {
	t.Helper()
	var out bytes.Buffer
	w, err := archivewire.NewWriterWithTenant(&out, testMerchant, "", strings.Repeat("a", 64), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.TableWithColumns(table, columns); err != nil {
		t.Fatal(err)
	}
	for _, line := range lines {
		if err := w.CopyLine(line); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}
