package ccbill

import (
	"bufio"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DataLink transaction-type batch exports: per-event CSV batches over a date
// range (signups, rebills, cancellations, expirations, refunds, chargebacks).
// Columns follow the DataLink guide's default fields after the type and
// account (https://ccbill.com/doc/?p=173): column 0 = type, 3 = subscription
// id; NEW 4 = timestamp, 7 = username, 14 = email, 17/18 = initial amount and
// days, 19/20 = recurring amount and days; REBILL 5 = transaction id,
// 6 = amount; REFUND/CHARGEBACK 5 = amount; CANCELLATION/EXPIRE 4 = expire
// date, 5 = cancel date; CHARGEBACK 4 = timestamp. Amounts are accounting
// amounts, which the guide defines in USD whatever the member was billed in;
// recurring and initial periods are days. An account can customize the
// columns. Unvalidated against a live account: the typed accessors are
// best-effort, the verbatim Fields authoritative.
type DataLinkTxnType string

// DataLinkAccountingCurrency is the currency of the default export's
// accounting amounts. The member's billed amount and currency are separate.
const DataLinkAccountingCurrency = "USD"

const (
	DataLinkTxnNew          DataLinkTxnType = "NEW"
	DataLinkTxnRebill       DataLinkTxnType = "REBILL"
	DataLinkTxnCancellation DataLinkTxnType = "CANCELLATION"
	DataLinkTxnExpire       DataLinkTxnType = "EXPIRE"
	DataLinkTxnRefund       DataLinkTxnType = "REFUND"
	DataLinkTxnChargeback   DataLinkTxnType = "CHARGEBACK"
)

// ErrDataLinkInvalidTxnTypes is returned when CCBill DataLink refuses the
// requested transactionTypes parameter (for example, an account where
// CANCELLATION is not accepted in transaction-type batch exports).
var ErrDataLinkInvalidTxnTypes = errors.New("ccbill datalink: invalid or no transaction types")

// dataLinkCancellationUnsupportedTTL is how long an account known to reject
// CANCELLATION omits it from batch exports before probing again.
const dataLinkCancellationUnsupportedTTL = 7 * 24 * time.Hour

// AllDataLinkTxnTypes is every supported batch-export type, for callers that
// want the full event feed over a window.
var AllDataLinkTxnTypes = []DataLinkTxnType{
	DataLinkTxnRebill,
	DataLinkTxnCancellation,
	DataLinkTxnExpire,
	DataLinkTxnRefund,
	DataLinkTxnChargeback,
}

// dataLinkTimeFormat is the startTime/endTime layout (YYYYMMDDHHMMSS).
const dataLinkTimeFormat = "20060102150405"

// dataLinkLocation is the timezone DataLink's startTime/endTime are sent in:
// US Mountain Standard Time (Arizona, no DST), where CCBill operates.
// UNCONFIRMED: the DataLink guide names no zone; see timeZone.
var dataLinkLocation = time.FixedZone("MST", -7*60*60)

// maxDataLinkWindow is the longest range one export answers: CCBill refuses
// a startTime to endTime range over 24 hours.
const maxDataLinkWindow = 24 * time.Hour

// dataLinkWindows splits [start, end) into export requests of whole seconds:
// at most maxDataLinkWindow each, an inclusive endTime the second before the
// next startTime.
func dataLinkWindows(start, end time.Time) [][2]time.Time {
	start, end = start.Truncate(time.Second), end.Truncate(time.Second)
	var out [][2]time.Time
	for from := start; from.Before(end); {
		to := from.Add(maxDataLinkWindow)
		if to.After(end) {
			to = end
		}
		out = append(out, [2]time.Time{from, to.Add(-time.Second)})
		from = to
	}
	return out
}

// DataLinkExportRow is one CSV row from a transaction-type batch export. The
// full row is preserved in Fields (quoted columns, in order); the typed
// accessors decode the per-type column meanings documented above.
type DataLinkExportRow struct {
	TransactionType DataLinkTxnType
	Fields          []string
}

// field returns the i-th CSV column, trimmed, or "" when the row is short.
func (r DataLinkExportRow) field(i int) string {
	if i < 0 || i >= len(r.Fields) {
		return ""
	}
	return strings.TrimSpace(r.Fields[i])
}

// Subaccount returns the CCBill subaccount column (column 2, every type).
func (r DataLinkExportRow) Subaccount() string { return r.field(2) }

// SubscriptionID returns the CCBill subscription id (column 3, every type).
func (r DataLinkExportRow) SubscriptionID() string { return r.field(3) }

// Timestamp returns the event timestamp column (column 4) verbatim.
func (r DataLinkExportRow) Timestamp() string { return r.field(4) }

// ExpireDate is a CANCELLATION or EXPIRE row's expire date (column 4), when
// the time paid for ends; "" for other types.
func (r DataLinkExportRow) ExpireDate() string {
	switch r.TransactionType {
	case DataLinkTxnCancellation, DataLinkTxnExpire:
		return r.field(4)
	default:
		return ""
	}
}

// CancelDate is a CANCELLATION or EXPIRE row's cancel date (column 5), when
// the member stopped rebilling; "" when it expired without a cancel.
func (r DataLinkExportRow) CancelDate() string {
	switch r.TransactionType {
	case DataLinkTxnCancellation, DataLinkTxnExpire:
		return r.field(5)
	default:
		return ""
	}
}

// Signup is a NEW row's member and terms: USD accounting amounts in major
// units and periods in whole days.
type Signup struct {
	Username, Email                string
	InitialAmount, RecurringAmount string
	InitialDays, RecurringDays     int
}

// Signup reads a NEW row; false for any other type.
func (r DataLinkExportRow) Signup() (Signup, bool) {
	if r.TransactionType != DataLinkTxnNew {
		return Signup{}, false
	}
	days := func(i int) int {
		n, err := strconv.Atoi(r.field(i))
		if err != nil || n < 0 {
			return 0
		}
		return n
	}
	return Signup{Username: r.field(7), Email: r.field(14), InitialAmount: r.field(17), InitialDays: days(18),
		RecurringAmount: r.field(19), RecurringDays: days(20)}, true
}

// TransactionID returns the per-charge transaction id for REBILL rows
// (column 5), spelled as TransactionID spells it. Empty for other types,
// which don't carry one.
func (r DataLinkExportRow) TransactionID() string {
	if r.TransactionType == DataLinkTxnRebill {
		return TransactionID(r.field(5))
	}
	return ""
}

// Amount returns the row's USD accounting amount as the raw decimal: column 6
// for REBILL, column 5 for REFUND/CHARGEBACK, "" for types without an amount.
func (r DataLinkExportRow) Amount() string {
	switch r.TransactionType {
	case DataLinkTxnRebill:
		return r.field(6)
	case DataLinkTxnRefund, DataLinkTxnChargeback:
		return r.field(5)
	default:
		return ""
	}
}

func (c *DataLinkClient) cancellationUnsupportedKey() string {
	key := "ccbill:datalink:no_cancellation:" + c.ClientAccNum
	base := strings.TrimRight(c.BaseURL, "/")
	if base != "" && base != defaultDataLinkBaseURL {
		host := base
		if u, err := url.Parse(base); err == nil && u.Host != "" {
			host = strings.ToLower(u.Host) + u.Path
		} else {
			host = strings.ToLower(host)
		}
		key += ":" + host
	}
	return key
}

func (c *DataLinkClient) cancellationUnsupported(ctx context.Context) bool {
	_, held := c.slots().Opens(ctx, c.cancellationUnsupportedKey(), c.now())
	return held
}

func (c *DataLinkClient) markCancellationUnsupported(ctx context.Context) {
	now := c.now()
	c.slots().Claim(context.WithoutCancel(ctx), c.cancellationUnsupportedKey(), now, now.Add(dataLinkCancellationUnsupportedTTL))
}

func withoutDataLinkTxnType(types []DataLinkTxnType, omit DataLinkTxnType) []DataLinkTxnType {
	out := make([]DataLinkTxnType, 0, len(types))
	for _, t := range types {
		if strings.EqualFold(strings.TrimSpace(string(t)), string(omit)) {
			continue
		}
		out = append(out, t)
	}
	return out
}

func joinDataLinkTxnTypes(types []DataLinkTxnType) string {
	names := make([]string, 0, len(types))
	for _, t := range types {
		names = append(names, string(t))
	}
	return strings.Join(names, ",")
}

// FetchTransactionExport pulls the requested transaction-type batches over
// [start, end), one request per day at most (dataLinkWindows), in CCBill's
// MST clock; a live account's range is one day at most. Rows of unrequested
// types are returned too, so nothing in the export is dropped.
//
// Some CCBill accounts reject CANCELLATION in transactionTypes with
// "Error: Invalid or no transaction type(s)" even though EXPIRE already carries
// both expire and cancel dates. When CANCELLATION is requested alongside other
// types and DataLink refuses transactionTypes, FetchTransactionExport records
// the account's incompatibility and immediately retries the window without
// CANCELLATION (reusing the already-claimed pacing slot).
func (c *DataLinkClient) FetchTransactionExport(ctx context.Context, start, end time.Time, types []DataLinkTxnType) ([]DataLinkExportRow, error) {
	if len(types) == 0 {
		return nil, fmt.Errorf("at least one transaction type is required")
	}
	if start.IsZero() || end.IsZero() {
		return nil, fmt.Errorf("start and end times are required")
	}
	if end.Before(start) {
		return nil, fmt.Errorf("end time precedes start time")
	}

	windows := dataLinkWindows(start, end)
	if c.Paced() && len(windows) > 1 {
		return nil, fmt.Errorf("ccbill datalink: a live account answers one day an hour; read [%s, %s) a day at a time", start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339))
	}

	activeTypes := types
	withoutCancellation := withoutDataLinkTxnType(types, DataLinkTxnCancellation)
	canDropCancellation := len(withoutCancellation) > 0 && len(withoutCancellation) < len(types)
	if canDropCancellation && c.cancellationUnsupported(ctx) {
		activeTypes = withoutCancellation
		canDropCancellation = false
	}

	var rows []DataLinkExportRow
	parse := func(br *bufio.Reader) error {
		parsed, err := parseDataLinkExportCSVReader(br)
		if err != nil {
			return err
		}
		for _, row := range parsed {
			switch row.TransactionType {
			case DataLinkTxnRefund, DataLinkTxnChargeback:
				if row.field(1) != c.ClientAccNum {
					return fmt.Errorf("CCBill DataLink reversal belongs to another client account")
				}
			}
			if c.allowsSubaccount(row.Subaccount()) {
				rows = append(rows, row)
			}
		}
		return nil
	}

	for _, window := range windows {
		formData := url.Values{}
		formData.Set("transactionTypes", joinDataLinkTxnTypes(activeTypes))
		formData.Set("startTime", window[0].In(dataLinkLocation).Format(dataLinkTimeFormat))
		formData.Set("endTime", window[1].In(dataLinkLocation).Format(dataLinkTimeFormat))
		err := c.streamDataLinkAttempt(ctx, formData, true, parse)
		if errors.Is(err, ErrDataLinkInvalidTxnTypes) && canDropCancellation {
			c.markCancellationUnsupported(ctx)
			c.log().WarnContext(ctx, "CCBill DataLink rejected CANCELLATION transaction type; retrying export without CANCELLATION because EXPIRE already carries cancel and expire dates",
				"client_accnum", c.ClientAccNum,
				"error", err.Error(),
			)
			activeTypes = withoutCancellation
			canDropCancellation = false
			formData.Set("transactionTypes", joinDataLinkTxnTypes(activeTypes))
			err = c.streamDataLinkAttempt(ctx, formData, false, parse)
		}
		if err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// parseDataLinkExportCSVReader decodes a transaction-export CSV stream. An
// empty stream (no events in the window) yields zero rows.
func parseDataLinkExportCSVReader(r io.Reader) ([]DataLinkExportRow, error) {
	reader := csv.NewReader(r)
	reader.FieldsPerRecord = -1

	var rows []DataLinkExportRow
	for {
		record, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading datalink export CSV: %w", err)
		}
		if len(record) == 0 || (len(record) == 1 && strings.TrimSpace(record[0]) == "") {
			continue
		}
		rows = append(rows, DataLinkExportRow{
			TransactionType: DataLinkTxnType(strings.TrimSpace(record[0])),
			Fields:          record,
		})
	}
	return rows, nil
}
