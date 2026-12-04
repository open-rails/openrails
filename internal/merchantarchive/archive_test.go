package merchantarchive

import (
	"bytes"
	"errors"
	"strings"
	"testing"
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
			{Name: "unverified_reason", Type: "text"},
		},
		PKColumns: []string{"merchant_id", "id"},
	}
	copyTo := buildCopyToSQL("relocated_billing", sub, mid, now)
	if !strings.Contains(copyTo, `FROM "relocated_billing"."subscriptions" t`) {
		t.Fatalf("expected relocated schema in COPY TO: %s", copyTo)
	}
	if !strings.Contains(copyTo, "CASE WHEN t.status = 'unverified' THEN 'awaiting_provider' ELSE NULL END") {
		t.Fatalf("expected unverified_reason expression in COPY TO: %s", copyTo)
	}
	if !strings.Contains(copyTo, `ORDER BY t."merchant_id", t."id"`) {
		t.Fatalf("expected PK ORDER BY in COPY TO: %s", copyTo)
	}

	copyFrom := buildCopyFromSQL("relocated_billing", sub)
	wantFrom := `COPY "relocated_billing"."subscriptions" ("merchant_id", "id", "unverified_reason") FROM STDIN`
	if copyFrom != wantFrom {
		t.Fatalf("copyFrom = %q, want %q", copyFrom, wantFrom)
	}

	// Payments uses lineage CTE with relocated schema.
	pay := tablePlan{
		Name:      "payments",
		Columns:   []columnPlan{{Name: "merchant_id", Type: "uuid"}, {Name: "id", Type: "uuid"}},
		PKColumns: []string{"merchant_id", "id"},
	}
	payTo := buildCopyToSQL("custom_schema", pay, mid, now)
	if !strings.Contains(payTo, `WITH RECURSIVE lineage AS`) || !strings.Contains(payTo, `FROM "custom_schema"."payments"`) || !strings.Contains(payTo, `ORDER BY l.depth, t.id`) {
		t.Fatalf("unexpected payments COPY TO: %s", payTo)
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

func TestClassifyErrors(t *testing.T) {
	wireWrapped := errors.Join(errors.New("copy failed"), &archivewire.WireError{Err: errors.New("bad line")})
	var ae *Error
	if !errors.As(classify(wireWrapped), &ae) || ae.Code != "invalid_artifact" {
		t.Fatalf("expected invalid_artifact for wrapped WireError, got %+v", ae)
	}
	for _, sqlstate := range []string{"22P02", "22P04", "22007"} {
		err := classify(&pgconn.PgError{Code: sqlstate})
		if !errors.As(err, &ae) || ae.Code != "invalid_artifact" {
			t.Fatalf("sqlstate %s: expected invalid_artifact, got %+v", sqlstate, ae)
		}
	}
	if err := classify(&pgconn.PgError{Code: "23514"}); !errors.As(err, &ae) || ae.Code != "integrity" {
		t.Fatalf("expected integrity for 23514, got %+v", ae)
	}
}

func TestCopyLineWriterHandlesSplitAndMultiLineChunks(t *testing.T) {
	mid := "11111111-1111-4111-8111-111111111111"
	var out bytes.Buffer
	w, err := archivewire.NewWriterWithTenant(&out, mid, "", strings.Repeat("a", 64), 0)
	if err != nil {
		t.Fatalf("NewWriterWithTenant: %v", err)
	}
	if err := w.TableWithColumns("customers", []string{"merchant_id", "id"}); err != nil {
		t.Fatalf("TableWithColumns: %v", err)
	}
	lw := &copyLineWriter{w: w, table: "customers"}
	// Split a single line across 2 writes, then coalesce 2 lines into 1 write.
	if _, err := lw.Write([]byte(mid + "\trow")); err != nil {
		t.Fatalf("Write 1: %v", err)
	}
	if _, err := lw.Write([]byte("1\n" + mid + "\trow2\n" + mid + "\trow3\n")); err != nil {
		t.Fatalf("Write 2: %v", err)
	}
	if lw.count != 3 || len(lw.buf) != 0 {
		t.Fatalf("count=%d buf=%q", lw.count, lw.buf)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	info, err := archivewire.CopyVerified(&bytes.Buffer{}, bytes.NewReader(out.Bytes()))
	if err != nil || info.Rows != 3 {
		t.Fatalf("CopyVerified: info=%+v err=%v", info, err)
	}
}
