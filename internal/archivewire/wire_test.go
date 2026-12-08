package archivewire

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

const (
	testMerchantID = "11111111-1111-4111-8111-111111111111"
	testOtherID    = "22222222-2222-4222-8222-222222222222"
)

func testSchemaDigest() string {
	sum := sha256.Sum256([]byte("test-schema"))
	return hex.EncodeToString(sum[:])
}

func ptr(s string) *string { return &s }

func buildSampleArchive(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := NewWriter(&buf, testMerchantID, "live", testSchemaDigest(), 7)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if err := w.TableWithColumns("customers", []string{"merchant_id", "id", "issuer"}); err != nil {
		t.Fatalf("TableWithColumns customers: %v", err)
	}
	if err := w.CopyLine(testMerchantID + "\t44444444-4444-4444-8444-444444444444\thttps://example.test"); err != nil {
		t.Fatalf("CopyLine 1: %v", err)
	}
	if err := w.CopyLine(testMerchantID + "\t55555555-5555-4555-8555-555555555555\t\\N"); err != nil {
		t.Fatalf("CopyLine 2: %v", err)
	}
	// Empty copy table.
	if err := w.TableWithColumns("products", []string{"merchant_id", "id"}); err != nil {
		t.Fatalf("TableWithColumns products: %v", err)
	}
	// Event store row table.
	if err := w.Table("event_store.usage_events"); err != nil {
		t.Fatalf("Table usage_events: %v", err)
	}
	if err := w.Row([]*string{ptr(testMerchantID), ptr(`{"event_id":"abc"}`)}); err != nil {
		t.Fatalf("Row: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return buf.Bytes()
}

func TestRoundTripReaderAndCopyVerified(t *testing.T) {
	raw := buildSampleArchive(t)

	// Verify CopyVerified matches exact bytes and counts.
	var copied bytes.Buffer
	info, err := CopyVerified(&copied, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("CopyVerified: %v", err)
	}
	if !bytes.Equal(copied.Bytes(), raw) {
		t.Fatalf("CopyVerified output differs from input")
	}
	if info.Rows != 3 || info.MerchantID != testMerchantID || info.Digest == "" {
		t.Fatalf("unexpected info: %+v", info)
	}

	// Verify ReadHeader retains full stream for pull-based Reader.
	hdr, full, err := ReadHeader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("ReadHeader: %v", err)
	}
	if hdr.SchemaDigest != testSchemaDigest() || hdr.Version != Version || hdr.Environment != "live" || hdr.CatalogRevision != 7 {
		t.Fatalf("unexpected header: %+v", hdr)
	}

	rd := NewReader(full)
	h2, err := rd.ReadHeader()
	if err != nil {
		t.Fatalf("Reader.ReadHeader: %v", err)
	}
	if h2 != hdr {
		t.Fatalf("header mismatch: %+v != %+v", h2, hdr)
	}

	// Table 1: customers (2 copy rows)
	name, cols, ok, err := rd.NextTable()
	if err != nil || !ok || name != "customers" || len(cols) != 3 {
		t.Fatalf("NextTable 1: name=%q cols=%v ok=%v err=%v", name, cols, ok, err)
	}
	has, err := rd.HasRows()
	if err != nil || !has {
		t.Fatalf("HasRows 1: has=%v err=%v", has, err)
	}
	// Read with tiny buffer (7 bytes) to test partial pending buffer draining.
	copyRd := rd.CopyReader(nil)
	var copyBuf bytes.Buffer
	small := make([]byte, 7)
	for {
		n, rerr := copyRd.Read(small)
		if n > 0 {
			copyBuf.Write(small[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			t.Fatalf("CopyReader.Read: %v", rerr)
		}
	}
	wantCopy := testMerchantID + "\t44444444-4444-4444-8444-444444444444\thttps://example.test\n" +
		testMerchantID + "\t55555555-5555-4555-8555-555555555555\t\\N\n"
	if copyBuf.String() != wantCopy {
		t.Fatalf("copy payload = %q, want %q", copyBuf.String(), wantCopy)
	}
	if rd.TableRows() != 2 {
		t.Fatalf("TableRows = %d, want 2", rd.TableRows())
	}

	// Table 2: products (empty copy table)
	name, cols, ok, err = rd.NextTable()
	if err != nil || !ok || name != "products" || len(cols) != 2 {
		t.Fatalf("NextTable 2: name=%q cols=%v ok=%v err=%v", name, cols, ok, err)
	}
	has, err = rd.HasRows()
	if err != nil || has {
		t.Fatalf("HasRows 2: has=%v err=%v", has, err)
	}

	// Table 3: event_store.usage_events (1 row)
	name, cols, ok, err = rd.NextTable()
	if err != nil || !ok || name != "event_store.usage_events" || len(cols) != 0 {
		t.Fatalf("NextTable 3: name=%q cols=%v ok=%v err=%v", name, cols, ok, err)
	}
	has, err = rd.HasRows()
	if err != nil || !has {
		t.Fatalf("HasRows 3: has=%v err=%v", has, err)
	}
	vals, ok, err := rd.NextRow()
	if err != nil || !ok || len(vals) != 2 || *vals[1] != `{"event_id":"abc"}` {
		t.Fatalf("NextRow 1: vals=%v ok=%v err=%v", vals, ok, err)
	}
	_, ok, err = rd.NextRow()
	if err != nil || ok {
		t.Fatalf("NextRow end: ok=%v err=%v", ok, err)
	}
	if rd.TableRows() != 1 {
		t.Fatalf("TableRows 3 = %d, want 1", rd.TableRows())
	}

	// End of tables -> footer verified.
	_, _, ok, err = rd.NextTable()
	if err != nil || ok {
		t.Fatalf("NextTable end: ok=%v err=%v", ok, err)
	}
	rdInfo, err := rd.Info()
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if rdInfo != info {
		t.Fatalf("Info mismatch: %+v != %+v", rdInfo, info)
	}
}

// A row hook rewrites the lines a COPY reads, and its refusal ends the
// stream and stays the reader's error. Skip verifies what it does not return.
func TestCopyReaderRowHookAndSkip(t *testing.T) {
	raw := buildSampleArchive(t)
	refused := errors.New("refused row")
	read := func(row func(string) (string, error)) (string, *Reader, error) {
		rd := NewReader(bytes.NewReader(raw))
		if _, err := rd.ReadHeader(); err != nil {
			t.Fatal(err)
		}
		if _, _, ok, err := rd.NextTable(); !ok || err != nil {
			t.Fatalf("NextTable: %v %v", ok, err)
		}
		out, err := io.ReadAll(rd.CopyReader(row))
		return string(out), rd, err
	}
	out, rd, err := read(func(data string) (string, error) { return data + "\tderived", nil })
	if err != nil || strings.Count(out, "\tderived\n") != 2 || rd.TableRows() != 2 {
		t.Fatalf("rewritten = %q, %v", out, err)
	}
	_, rd, err = read(func(data string) (string, error) {
		if strings.HasSuffix(data, `\N`) {
			return "", refused
		}
		return data, nil
	})
	if !errors.Is(err, refused) || !errors.Is(rd.Err(), refused) {
		t.Fatalf("refusal = %v, Err = %v", err, rd.Err())
	}
	if _, _, _, err := rd.NextTable(); !errors.Is(err, refused) {
		t.Fatalf("after a refusal NextTable = %v", err)
	}

	want, err := CopyVerified(io.Discard, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	rd = NewReader(bytes.NewReader(raw))
	if _, err := rd.ReadHeader(); err != nil {
		t.Fatal(err)
	}
	if info, err := rd.Skip(); err != nil || info != want {
		t.Fatalf("Skip = %+v, %v; want %+v", info, err, want)
	}
	rd = NewReader(bytes.NewReader(raw[:len(raw)-40]))
	if _, err := rd.ReadHeader(); err != nil {
		t.Fatal(err)
	}
	var we *WireError
	if _, err := rd.Skip(); !errors.As(err, &we) {
		t.Fatalf("Skip of a truncated archive = %v", err)
	}
}

func TestWireRejectionsReturnWireError(t *testing.T) {
	valid := buildSampleArchive(t)

	// Helper to resign an arbitrary list of lines with a valid footer.
	resign := func(lines []string, rows int64) []byte {
		var buf bytes.Buffer
		h := sha256.New()
		for _, l := range lines {
			buf.WriteString(l)
			buf.WriteByte('\n')
			_, _ = h.Write([]byte(l))
			_, _ = h.Write([]byte{'\n'})
		}
		footer, _ := json.Marshal(Record{Kind: "footer", Rows: &rows, Digest: hex.EncodeToString(h.Sum(nil))})
		buf.Write(footer)
		buf.WriteByte('\n')
		return buf.Bytes()
	}

	hdrBytes, _ := json.Marshal(Header{
		Kind: "header", Version: Version, MerchantID: testMerchantID, Environment: "live", SchemaDigest: testSchemaDigest(),
		Consistency: "repeatable_read", RequiredCutoverCondition: "source_writers_stopped",
	})
	hdrLine := string(hdrBytes)

	mustJSON := func(r Record) string {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	cases := []struct {
		name string
		data []byte
	}{
		{
			name: "missing_schema_digest",
			data: []byte(strings.Replace(string(valid), testSchemaDigest(), "", 1)),
		},
		{
			name: "uppercase_schema_digest",
			data: []byte(strings.Replace(string(valid), testSchemaDigest(), strings.ToUpper(testSchemaDigest()), 1)),
		},
		{
			name: "wrong_version",
			data: []byte(strings.Replace(string(valid), `"version":12`, `"version":11`, 1)),
		},
		{
			name: "missing_environment",
			data: []byte(strings.Replace(string(valid), `"environment":"live"`, `"environment":""`, 1)),
		},
		{
			name: "invalid_environment",
			data: []byte(strings.Replace(string(valid), `"environment":"live"`, `"environment":"sandbox"`, 1)),
		},
		{
			name: "copy_table_without_leading_merchant_id",
			data: resign([]string{hdrLine, mustJSON(Record{Kind: "table", Table: "t", Columns: []string{"id", "merchant_id"}})}, 0),
		},
		{
			name: "copy_line_wrong_merchant",
			data: resign([]string{
				hdrLine,
				mustJSON(Record{Kind: "table", Table: "t", Columns: []string{"merchant_id", "id"}}),
				mustJSON(Record{Kind: "copy", Data: ptr(testOtherID + "\t1")}),
			}, 1),
		},
		{
			name: "copy_line_dot_terminator",
			data: resign([]string{
				hdrLine,
				mustJSON(Record{Kind: "table", Table: "t", Columns: []string{"merchant_id", "id"}}),
				mustJSON(Record{Kind: "copy", Data: ptr(`\.`)}),
			}, 1),
		},
		{
			name: "copy_line_embedded_newline_injection",
			data: resign([]string{
				hdrLine,
				mustJSON(Record{Kind: "table", Table: "t", Columns: []string{"merchant_id", "id"}}),
				mustJSON(Record{Kind: "copy", Data: ptr(testMerchantID + "\t1\n" + testOtherID + "\t2")}),
			}, 1),
		},
		{
			name: "copy_line_embedded_cr",
			data: resign([]string{
				hdrLine,
				mustJSON(Record{Kind: "table", Table: "t", Columns: []string{"merchant_id", "id"}}),
				mustJSON(Record{Kind: "copy", Data: ptr(testMerchantID + "\t1\r")}),
			}, 1),
		},
		{
			name: "copy_record_in_row_table",
			data: resign([]string{
				hdrLine,
				mustJSON(Record{Kind: "table", Table: "event_store.usage_events"}),
				mustJSON(Record{Kind: "copy", Data: ptr(testMerchantID + "\t1")}),
			}, 1),
		},
		{
			name: "row_record_in_copy_table",
			data: resign([]string{
				hdrLine,
				mustJSON(Record{Kind: "table", Table: "t", Columns: []string{"merchant_id"}}),
				mustJSON(Record{Kind: "row", Values: []*string{ptr(testMerchantID)}}),
			}, 1),
		},
		{
			name: "non_canonical_empty_columns",
			data: resign([]string{hdrLine, `{"kind":"table","table":"t","columns":[]}`}, 0),
		},
		{
			name: "truncated_missing_footer",
			data: valid[:len(valid)-80],
		},
		{
			name: "trailing_bytes_after_footer",
			data: append(bytes.Clone(valid), []byte("extra\n")...),
		},
		{
			name: "tampered_digest",
			data: bytes.Replace(valid, []byte("https://example.test"), []byte("https://forged.test!"), 1),
		},
		{
			name: "missing_final_newline",
			data: bytes.TrimSuffix(valid, []byte("\n")),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Check CopyVerified
			_, err := CopyVerified(io.Discard, bytes.NewReader(tc.data))
			var we *WireError
			if !errors.As(err, &we) {
				t.Fatalf("CopyVerified: expected *WireError, got %T (%v)", err, err)
			}
			// Check pull-based Reader
			rd := NewReader(bytes.NewReader(tc.data))
			err = drainReader(rd)
			var we2 *WireError
			if !errors.As(err, &we2) {
				t.Fatalf("Reader: expected *WireError, got %T (%v)", err, err)
			}
		})
	}
}

func drainReader(rd *Reader) error {
	if _, err := rd.ReadHeader(); err != nil {
		return err
	}
	for {
		_, cols, ok, err := rd.NextTable()
		if err != nil {
			return err
		}
		if !ok {
			_, err := rd.Info()
			return err
		}
		if len(cols) > 0 {
			if _, err := io.Copy(io.Discard, rd.CopyReader(nil)); err != nil {
				return err
			}
		} else {
			for {
				_, has, err := rd.NextRow()
				if err != nil {
					return err
				}
				if !has {
					break
				}
			}
		}
	}
}

func TestWriterValidation(t *testing.T) {
	if _, err := NewWriter(io.Discard, testMerchantID, "live", "not-a-digest", 0); err == nil {
		t.Fatal("expected error for invalid schema_digest")
	}
	if _, err := NewWriter(io.Discard, testMerchantID, "sandbox", testSchemaDigest(), 0); err == nil {
		t.Fatal("expected error for invalid environment")
	}
	w, err := NewWriter(io.Discard, testMerchantID, "live", testSchemaDigest(), 0)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if err := w.TableWithColumns("t", []string{"id"}); err == nil {
		t.Fatal("expected error when columns[0] != merchant_id")
	}
	if err := w.TableWithColumns("t", []string{"merchant_id", "id"}); err != nil {
		t.Fatalf("TableWithColumns: %v", err)
	}
	if err := w.CopyLine(testOtherID + "\t1"); err == nil {
		t.Fatal("expected error for wrong merchant in CopyLine")
	}
	if err := w.CopyLine(testMerchantID + "\t1\n" + testMerchantID + "\t2"); err == nil {
		t.Fatal("expected error for embedded newline in CopyLine")
	}
	if err := w.Row([]*string{ptr(testMerchantID)}); err == nil {
		t.Fatal("expected error for Row on copy table")
	}
}
