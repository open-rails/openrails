// Package archivewire defines the versioned, bounded merchant billing archive wire.
// It has no engine or database dependencies. PostgreSQL tables stream as COPY
// text lines; event-store tables carry SQL scalars as strings (or null) so an
// intermediate client never rounds money through float64.
package archivewire

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"regexp"
	"slices"
	"strings"
)

const (
	// Version is the merchant export format, the only one import reads.
	Version              = 11
	MaxBytes       int64 = 1 << 30
	MaxRecordBytes       = 8 << 20
)

// WireError reports a malformed, truncated, oversized or tampered archive stream.
type WireError struct {
	Err error
}

func (e *WireError) Error() string { return e.Err.Error() }
func (e *WireError) Unwrap() error { return e.Err }

func wireErr(msg string) error { return &WireError{Err: errors.New(msg)} }

func wireErrorf(format string, args ...any) error {
	return &WireError{Err: fmt.Errorf(format, args...)}
}

type Info struct {
	TenantID   string `json:"tenant_id,omitempty"`
	MerchantID string `json:"merchant_id"`
	Digest     string `json:"digest"`
	Rows       int64  `json:"rows"`
}

type Header struct {
	TenantID                 string `json:"tenant_id,omitempty"`
	CatalogRevision          int64  `json:"catalog_revision"`
	Kind                     string `json:"kind"`
	Version                  int    `json:"version"`
	MerchantID               string `json:"merchant_id"`
	SchemaDigest             string `json:"schema_digest"`
	Consistency              string `json:"consistency"`
	RequiredCutoverCondition string `json:"required_cutover_condition"`
}

type Record struct {
	Kind    string    `json:"kind"`
	Table   string    `json:"table,omitempty"`
	Columns []string  `json:"columns,omitempty"`
	Data    *string   `json:"data,omitempty"`
	Values  []*string `json:"values,omitempty"`
	Rows    *int64    `json:"rows,omitempty"`
	Digest  string    `json:"digest,omitempty"`
}

var (
	uuidPattern         = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	schemaDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func validHeader(h Header) bool {
	return (h.TenantID == "" || uuidPattern.MatchString(h.TenantID) && h.TenantID != "00000000-0000-0000-0000-000000000000") &&
		h.CatalogRevision >= 0 &&
		h.Kind == "header" &&
		h.Version == Version &&
		h.Consistency == "repeatable_read" &&
		h.RequiredCutoverCondition == "source_writers_stopped" &&
		uuidPattern.MatchString(h.MerchantID) &&
		h.MerchantID != "00000000-0000-0000-0000-000000000000" &&
		schemaDigestPattern.MatchString(h.SchemaDigest)
}

// ReadHeader verifies the canonical versioned header before a caller opens a
// database transaction. The returned reader retains the complete input stream.
func ReadHeader(src io.Reader) (Header, io.Reader, error) {
	reader := bufio.NewReader(src)
	line, err := reader.ReadSlice('\n')
	if err != nil {
		return Header{}, nil, wireErr("invalid archive header or unsupported version")
	}
	h, err := parseHeader(bytes.TrimSuffix(line, []byte("\n")))
	if err != nil {
		return Header{}, nil, err
	}
	return h, io.MultiReader(bytes.NewReader(bytes.Clone(line)), reader), nil
}

func parseHeader(line []byte) (Header, error) {
	var h Header
	if err := decodeCanonical(line, &h); err != nil || !validHeader(h) {
		return Header{}, wireErr("invalid archive header or unsupported version")
	}
	return h, nil
}

type streamState struct {
	info      Info
	digest    hash.Hash
	haveTable bool
	isCopy    bool
	finished  bool
}

func validateRecord(r Record, s *streamState) (bool, error) {
	switch r.Kind {
	case "table":
		if r.Table == "" || r.Data != nil || r.Values != nil || r.Rows != nil || r.Digest != "" {
			return false, wireErr("invalid archive table fields")
		}
		if len(r.Columns) > 0 {
			if r.Columns[0] != "merchant_id" {
				return false, wireErr("invalid archive copy table columns")
			}
			for _, col := range r.Columns {
				if col == "" {
					return false, wireErr("invalid archive copy table columns")
				}
			}
			s.isCopy = true
		} else {
			s.isCopy = false
		}
		s.haveTable = true
		return false, nil
	case "copy":
		if !s.haveTable || !s.isCopy || r.Table != "" || r.Columns != nil || r.Data == nil || r.Values != nil || r.Rows != nil || r.Digest != "" {
			return false, wireErr("invalid archive copy row shape")
		}
		if strings.ContainsAny(*r.Data, "\n\r") {
			return false, wireErr("archive copy row contains embedded newline")
		}
		first, _, _ := strings.Cut(*r.Data, "\t")
		if first != s.info.MerchantID {
			return false, wireErr("archive row belongs to another merchant")
		}
		s.info.Rows++
		return false, nil
	case "row":
		if !s.haveTable || s.isCopy || r.Table != "" || r.Columns != nil || r.Data != nil || r.Rows != nil || r.Digest != "" || len(r.Values) == 0 {
			return false, wireErr("invalid archive row shape")
		}
		if r.Values[0] == nil || *r.Values[0] != s.info.MerchantID {
			return false, wireErr("archive row belongs to another merchant")
		}
		s.info.Rows++
		return false, nil
	case "footer":
		if !s.haveTable || r.Table != "" || r.Columns != nil || r.Data != nil || r.Values != nil || r.Rows == nil || *r.Rows != s.info.Rows || r.Digest != hex.EncodeToString(s.digest.Sum(nil)) {
			return false, wireErr("archive footer count or digest mismatch")
		}
		s.info.Digest, s.finished = r.Digest, true
		return true, nil
	default:
		return false, wireErr("unknown archive record kind")
	}
}

func newScanner(src io.Reader) (*io.LimitedReader, *bufio.Scanner) {
	limited := &io.LimitedReader{R: src, N: MaxBytes + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 64<<10), MaxRecordBytes+1)
	scanner.Split(terminatedLine)
	return limited, scanner
}

func scannerErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, bufio.ErrTooLong) {
		return wireErr("archive exceeds byte limit")
	}
	var we *WireError
	if errors.As(err, &we) {
		return err
	}
	return fmt.Errorf("read archive: %w", err)
}

// Read verifies the complete stream, invoking callbacks while it reads. Callers
// performing writes MUST roll back when Read returns any error, including a
// missing footer or trailing bytes. Record callbacks receive table, copy and
// row records; storage-specific table order, row widths and values belong to
// the caller. Callbacks do not receive unrecognized fields.
func Read(src io.Reader, header func(Header) error, record func(Record) error) (Info, error) {
	return read(src, nil, header, record)
}

// CopyVerified forwards an archive without buffering it in memory. An error
// means the destination may contain a prefix and must not be treated as a
// successful archive. In particular, EOF is never a substitute for the footer.
// This verifies transport integrity, not the billing schema or stored values.
func CopyVerified(dst io.Writer, src io.Reader) (Info, error) {
	return read(src, dst, nil, nil)
}

func read(src io.Reader, dst io.Writer, onHeader func(Header) error, onRecord func(Record) error) (Info, error) {
	limited, scanner := newScanner(src)
	state := streamState{digest: sha256.New()}
	lineNo := 0
	for scanner.Scan() {
		line := scanner.Bytes()
		lineNo++
		if len(line)+1 > MaxRecordBytes || limited.N <= 0 {
			return state.info, wireErr("archive exceeds byte limit")
		}
		if state.finished {
			return state.info, wireErr("archive contains data after footer")
		}
		if lineNo == 1 {
			h, err := parseHeader(line)
			if err != nil {
				return state.info, err
			}
			state.info.MerchantID = h.MerchantID
			state.info.TenantID = h.TenantID
			if onHeader != nil {
				if err := onHeader(h); err != nil {
					return state.info, err
				}
			}
		} else {
			var r Record
			if err := decodeCanonical(line, &r); err != nil {
				return state.info, wireErrorf("invalid record %d: %w", lineNo, err)
			}
			isFooter, err := validateRecord(r, &state)
			if err != nil {
				return state.info, err
			}
			if onRecord != nil && !isFooter {
				if err := onRecord(r); err != nil {
					return state.info, err
				}
			}
		}
		if !state.finished {
			_, _ = state.digest.Write(line)
			_, _ = state.digest.Write([]byte{'\n'})
		}
		if dst != nil {
			if err := writeLine(dst, line); err != nil {
				return state.info, err
			}
		}
	}
	if err := scannerErr(scanner.Err()); err != nil {
		return state.info, err
	}
	if limited.N <= 0 {
		return state.info, wireErr("archive exceeds byte limit")
	}
	if !state.finished {
		return state.info, wireErr("archive truncated: missing footer")
	}
	return state.info, nil
}

// Reader is a synchronous pull-based archive stream reader designed to feed
// PostgreSQL COPY FROM directly without buffering a table in memory.
type Reader struct {
	limited   *io.LimitedReader
	scanner   *bufio.Scanner
	state     streamState
	lineNo    int
	readHdr   bool
	header    Header
	tableOpen bool
	tableCopy bool
	tableRows int64
	peeked    bool
	nextRec   Record
	err       error
}

// NewReader creates a pull-based archive reader over src.
func NewReader(src io.Reader) *Reader {
	limited, scanner := newScanner(src)
	return &Reader{
		limited: limited,
		scanner: scanner,
		state:   streamState{digest: sha256.New()},
	}
}

func (r *Reader) fail(err error) error {
	if r.err == nil {
		r.err = err
	}
	return r.err
}

// ReadHeader reads and validates the archive's header line. It must be called
// once before reading tables.
func (r *Reader) ReadHeader() (Header, error) {
	if r.err != nil {
		return Header{}, r.err
	}
	if r.readHdr {
		return Header{}, r.fail(wireErr("archive header already read"))
	}
	if !r.scanner.Scan() {
		if err := scannerErr(r.scanner.Err()); err != nil {
			return Header{}, r.fail(err)
		}
		return Header{}, r.fail(wireErr("invalid archive header or unsupported version"))
	}
	line := r.scanner.Bytes()
	r.lineNo++
	if len(line)+1 > MaxRecordBytes || r.limited.N <= 0 {
		return Header{}, r.fail(wireErr("archive exceeds byte limit"))
	}
	h, err := parseHeader(line)
	if err != nil {
		return Header{}, r.fail(err)
	}
	_, _ = r.state.digest.Write(line)
	_, _ = r.state.digest.Write([]byte{'\n'})
	r.header = h
	r.state.info.MerchantID = h.MerchantID
	r.state.info.TenantID = h.TenantID
	r.readHdr = true
	return h, nil
}

// peek ensures either r.peeked is true (with r.nextRec holding the next
// non-footer record), r.state.finished is true (footer validated and EOF
// confirmed), or an error is recorded and returned.
func (r *Reader) peek() error {
	if r.err != nil {
		return r.err
	}
	if r.peeked || r.state.finished {
		return nil
	}
	if !r.scanner.Scan() {
		if err := scannerErr(r.scanner.Err()); err != nil {
			return r.fail(err)
		}
		if r.limited.N <= 0 {
			return r.fail(wireErr("archive exceeds byte limit"))
		}
		return r.fail(wireErr("archive truncated: missing footer"))
	}
	line := r.scanner.Bytes()
	r.lineNo++
	if len(line)+1 > MaxRecordBytes || r.limited.N <= 0 {
		return r.fail(wireErr("archive exceeds byte limit"))
	}
	var rec Record
	if err := decodeCanonical(line, &rec); err != nil {
		return r.fail(wireErrorf("invalid record %d: %w", r.lineNo, err))
	}
	isFooter, err := validateRecord(rec, &r.state)
	if err != nil {
		return r.fail(err)
	}
	if isFooter {
		// Footer validated; confirm no trailing data exists.
		if r.scanner.Scan() {
			return r.fail(wireErr("archive contains data after footer"))
		}
		if err := scannerErr(r.scanner.Err()); err != nil {
			return r.fail(err)
		}
		if r.limited.N <= 0 {
			return r.fail(wireErr("archive exceeds byte limit"))
		}
		return nil
	}
	_, _ = r.state.digest.Write(line)
	_, _ = r.state.digest.Write([]byte{'\n'})
	r.nextRec = rec
	r.peeked = true
	return nil
}

// NextTable advances to the next table record. When ok is false and err is nil,
// the archive footer has been verified and EOF reached cleanly.
func (r *Reader) NextTable() (name string, columns []string, ok bool, err error) {
	if r.err != nil {
		return "", nil, false, r.err
	}
	if !r.readHdr {
		return "", nil, false, r.fail(wireErr("archive header not read"))
	}
	if err := r.peek(); err != nil {
		return "", nil, false, err
	}
	if r.state.finished {
		r.tableOpen = false
		return "", nil, false, nil
	}
	if r.nextRec.Kind != "table" {
		return "", nil, false, r.fail(wireErr("previous archive table rows were not drained"))
	}
	rec := r.nextRec
	r.peeked = false
	r.nextRec = Record{}
	r.tableOpen = true
	r.tableCopy = len(rec.Columns) > 0
	r.tableRows = 0
	return rec.Table, rec.Columns, true, nil
}

// HasRows reports whether the current table has at least one row record
// remaining without consuming it.
func (r *Reader) HasRows() (bool, error) {
	if r.err != nil {
		return false, r.err
	}
	if !r.tableOpen {
		return false, r.fail(wireErr("no active archive table"))
	}
	if err := r.peek(); err != nil {
		return false, err
	}
	if r.state.finished {
		return false, nil
	}
	if r.tableCopy {
		return r.nextRec.Kind == "copy", nil
	}
	return r.nextRec.Kind == "row", nil
}

// TableRows returns the number of rows consumed from the active table so far.
func (r *Reader) TableRows() int64 {
	return r.tableRows
}

// CopyReader streams the current table's rows as newline-terminated
// PostgreSQL COPY text lines until the next table or footer. Each row's data
// passes through row first, which returns the line to send or refuses the
// row; a refusal ends the stream and stays the reader's Err.
func (r *Reader) CopyReader(row func(data string) (string, error)) io.Reader {
	if !r.tableOpen || !r.tableCopy {
		return errReader{err: r.fail(wireErr("active archive table is not a copy table"))}
	}
	return &copyTableReader{r: r, row: row}
}

// Err is the first error the reader met, a row's refusal included. A COPY
// that read a refused row reports only that it was canceled.
func (r *Reader) Err() error { return r.err }

// Skip reads the rest of the archive without returning it: every record and
// the footer are still verified.
func (r *Reader) Skip() (Info, error) {
	if !r.readHdr {
		return Info{}, r.fail(wireErr("archive header not read"))
	}
	for {
		if err := r.peek(); err != nil {
			return Info{}, err
		}
		if r.state.finished {
			return r.state.info, nil
		}
		r.peeked, r.nextRec = false, Record{}
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

type copyTableReader struct {
	r       *Reader
	row     func(string) (string, error)
	pending []byte
	done    bool
}

func (c *copyTableReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(c.pending) == 0 {
		if c.done {
			return 0, io.EOF
		}
		if err := c.r.peek(); err != nil {
			return 0, err
		}
		if c.r.state.finished || c.r.nextRec.Kind != "copy" {
			c.done = true
			return 0, io.EOF
		}
		data := *c.r.nextRec.Data
		c.r.peeked = false
		c.r.nextRec = Record{}
		if c.row != nil {
			line, err := c.row(data)
			if err != nil {
				return 0, c.r.fail(err)
			}
			data = line
		}
		c.r.tableRows++
		c.pending = append(c.pending[:0], data...)
		c.pending = append(c.pending, '\n')
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

// NextRow reads the next row record for a non-copy table (such as event_store.*).
// When ok is false and err is nil, the current table has no more rows.
func (r *Reader) NextRow() ([]*string, bool, error) {
	if r.err != nil {
		return nil, false, r.err
	}
	if !r.tableOpen || r.tableCopy {
		return nil, false, r.fail(wireErr("active archive table is not a row table"))
	}
	if err := r.peek(); err != nil {
		return nil, false, err
	}
	if r.state.finished || r.nextRec.Kind != "row" {
		return nil, false, nil
	}
	vals := r.nextRec.Values
	r.peeked = false
	r.nextRec = Record{}
	r.tableRows++
	return vals, true, nil
}

// Info verifies that the archive has reached and validated its footer with no
// trailing data, and returns the archive metadata.
func (r *Reader) Info() (Info, error) {
	if r.err != nil {
		return Info{}, r.err
	}
	if !r.readHdr {
		return Info{}, r.fail(wireErr("archive header not read"))
	}
	if !r.state.finished {
		if err := r.peek(); err != nil {
			return Info{}, err
		}
	}
	if !r.state.finished {
		return Info{}, r.fail(wireErr("archive has unread records before footer"))
	}
	return r.state.info, nil
}

func terminatedLine(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return 0, nil, wireErr("archive record is missing its final newline")
	}
	return 0, nil, nil
}

// Canonical JSON rejects duplicate fields, alternative numeric encodings,
// missing fields, whitespace and unknown fields by round-tripping the typed
// record. JSON embedded inside scalar strings remains exact text.
func decodeCanonical(raw []byte, value any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(value); err != nil {
		return err
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, canonical) {
		return errors.New("record is not canonical JSON")
	}
	return nil
}

func writeLine(w io.Writer, b []byte) error {
	n, err := w.Write(append(b, '\n'))
	if err == nil && n != len(b)+1 {
		return io.ErrShortWrite
	}
	return err
}

type Writer struct {
	w          io.Writer
	digest     hash.Hash
	bytes      int64
	rows       int64
	haveTable  bool
	isCopy     bool
	closed     bool
	merchantID string
}

// NewWriterWithTenant records the merchant's tenant and schema digest in the
// archive header; tenantID is empty for a merchant bound to no tenant.
func NewWriterWithTenant(w io.Writer, merchantID, tenantID, schemaDigest string, catalogRevision int64) (*Writer, error) {
	h := Header{
		TenantID:                 tenantID,
		Kind:                     "header",
		Version:                  Version,
		MerchantID:               merchantID,
		SchemaDigest:             schemaDigest,
		CatalogRevision:          catalogRevision,
		Consistency:              "repeatable_read",
		RequiredCutoverCondition: "source_writers_stopped",
	}
	if !validHeader(h) {
		return nil, wireErr("invalid archive header parameters")
	}
	a := &Writer{w: w, digest: sha256.New(), merchantID: merchantID}
	return a, a.write(h, true)
}

func (w *Writer) Table(name string) error {
	if w.closed || name == "" {
		return wireErr("invalid table record")
	}
	w.haveTable = true
	w.isCopy = false
	return w.write(Record{Kind: "table", Table: name}, true)
}

func (w *Writer) TableWithColumns(name string, columns []string) error {
	if w.closed || name == "" || len(columns) == 0 || columns[0] != "merchant_id" {
		return wireErr("invalid copy table record")
	}
	for _, col := range columns {
		if col == "" {
			return wireErr("invalid copy table record")
		}
	}
	w.haveTable = true
	w.isCopy = true
	return w.write(Record{Kind: "table", Table: name, Columns: slices.Clone(columns)}, true)
}

func (w *Writer) CopyLine(line string) error {
	if w.closed || !w.haveTable || !w.isCopy {
		return wireErr("invalid copy line state")
	}
	if strings.ContainsAny(line, "\n\r") {
		return wireErr("archive copy row contains embedded newline")
	}
	first, _, _ := strings.Cut(line, "\t")
	if first != w.merchantID {
		return wireErr("archive row belongs to another merchant")
	}
	if err := w.write(Record{Kind: "copy", Data: &line}, true); err != nil {
		return err
	}
	w.rows++
	return nil
}

func (w *Writer) Row(values []*string) error {
	if w.closed || !w.haveTable || w.isCopy || len(values) == 0 {
		return wireErr("invalid row shape")
	}
	if values[0] == nil || *values[0] != w.merchantID {
		return wireErr("archive row belongs to another merchant")
	}
	if err := w.write(Record{Kind: "row", Values: values}, true); err != nil {
		return err
	}
	w.rows++
	return nil
}

func (w *Writer) Close() error {
	if w.closed || !w.haveTable {
		return wireErr("archive tables incomplete")
	}
	w.closed = true
	return w.write(Record{Kind: "footer", Rows: &w.rows, Digest: hex.EncodeToString(w.digest.Sum(nil))}, false)
}

func (w *Writer) write(v any, hashed bool) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b)+1 > MaxRecordBytes || w.bytes+int64(len(b)+1) > MaxBytes {
		return wireErr("archive exceeds byte limit")
	}
	if err := writeLine(w.w, b); err != nil {
		return err
	}
	w.bytes += int64(len(b) + 1)
	if hashed {
		_, _ = w.digest.Write(b)
		_, _ = w.digest.Write([]byte{'\n'})
	}
	return nil
}
