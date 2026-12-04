package eventstore

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
)

// An allowance's usage is the limit_usage rows of its key: each window of
// its usage period, or each bucket of a window its first use opens or that
// follows the customer's anchors. Its
// balance is read from them until a fold burns a closed window into the
// customer's grant in PostgreSQL.

// AllowancePrefix leads an allowance's limit_usage key.
const AllowancePrefix = "allowance:"

// AllowanceRowsKept is how long an allowance window's units are kept after
// it ends (limit_usage's TTL); the fold job burns them in minutes.
const AllowanceRowsKept = 40 * 24 * time.Hour

// allowanceChunk bounds the customers one allowance read names: each is
// named four times in its raw tail's query, with its floor.
const allowanceChunk = 400

// AllowanceUsage are the customers' allowance rows of windows that end after
// each one's floor, and of every window without an end: a superset of what
// their grants have not folded, which the reader narrows.
func (s *Store) AllowanceUsage(ctx context.Context, floors map[billing.CustomerID]time.Time) ([]LimitRow, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	customers := make([]billing.CustomerID, 0, len(floors))
	for c := range floors {
		customers = append(customers, c)
	}
	slices.SortFunc(customers, func(a, b billing.CustomerID) int { return strings.Compare(a.String(), b.String()) })
	var out []LimitRow
	for chunk := range slices.Chunk(customers, allowanceChunk) {
		ids := make([]string, len(chunk))
		micros := make([]string, len(chunk))
		for i, c := range chunk {
			ids[i] = stringLiteral(uuid.UUID(c).String())
			micros[i] = "toInt64(" + strconv.FormatInt(floors[c].UTC().UnixMicro(), 10) + ")"
		}
		who := fmt.Sprintf("merchant_id = %s AND customer_id IN (%s)", mid, customerList(chunk))
		filter := fmt.Sprintf("%s AND startsWith(limit_key, %s) AND (window_ends_at IS NULL OR toUnixTimestamp64Micro(window_ends_at) > transform(toString(customer_id), [%s], [%s], toInt64(0)))",
			who, stringLiteral(AllowancePrefix), strings.Join(ids, ", "), strings.Join(micros, ", "))
		rows, err := s.limitRows(ctx, who, filter)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

// AllowanceWindowsEnded are the customers with an allowance window that
// ended in (from, to]: those whose grants a fold may move. A bucket of a
// window its first use opens ends where that window would, from the
// bucket's start. The rollup is read through limit_usage's projection by
// window end, so the read grows with the windows that ended, not with the
// windows the merchant keeps.
func (s *Store) AllowanceWindowsEnded(ctx context.Context, from, to time.Time) ([]billing.CustomerID, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	who := "merchant_id = " + mid
	filter := fmt.Sprintf("%s AND startsWith(limit_key, %s) AND window_ends_at > %s AND window_ends_at <= %s",
		who, stringLiteral(AllowancePrefix), timeLiteral(from), timeLiteral(to))
	var customer uuid.UUID
	seen := map[uuid.UUID]bool{}
	var out []billing.CustomerID
	err = s.readRollup(ctx, "read ended allowance windows", rollupOf("limit_usage"), who, func(src string) string {
		return `SELECT merchant_id, customer_id, max(rolled_through) FROM (` + src + `) WHERE ` + orMark(filter) + ` GROUP BY merchant_id, customer_id`
	}, []any{&customer}, func() {
		if !seen[customer] {
			seen[customer] = true
			out = append(out, billing.CustomerID(customer))
		}
	})
	return out, err
}

// AllowanceUnfolded reports whether the store holds usage of allowance key
// a fold may not have burnt into its grants: in a window that never ends, or
// that ends after after (zero: in any window).
func (s *Store) AllowanceUnfolded(ctx context.Context, key string, after time.Time) (bool, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return false, err
	}
	who := "merchant_id = " + mid
	filter := who + " AND limit_key = " + stringLiteral(AllowancePrefix+key)
	if !after.IsZero() {
		filter += " AND (window_ends_at IS NULL OR window_ends_at > " + timeLiteral(after) + ")"
	}
	var one uint8
	found := false
	err = s.readRollup(ctx, "read unfolded allowance usage", rollupOf("limit_usage"), who, func(src string) string {
		return `SELECT merchant_id, toUInt8(1), max(rolled_through) FROM (` + src + `) WHERE ` + orMark(filter) + ` GROUP BY merchant_id`
	}, []any{&one}, func() { found = true })
	return found, err
}

// MeterBuckets are the customers' usage history of meters, by quarter hour,
// meter cell, price version and pricing period, from each customer's floor:
// what an allowance with overage charge decides its included usage over, in
// time order.
func (s *Store) MeterBuckets(ctx context.Context, floors map[billing.CustomerID]time.Time, meters []string) ([]UsageBucket, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	if len(meters) == 0 {
		return nil, nil
	}
	named := make([]string, len(meters))
	for i, m := range meters {
		named[i] = stringLiteral(m)
	}
	customers := make([]billing.CustomerID, 0, len(floors))
	for c := range floors {
		customers = append(customers, c)
	}
	slices.SortFunc(customers, func(a, b billing.CustomerID) int { return strings.Compare(a.String(), b.String()) })
	var out []UsageBucket
	for chunk := range slices.Chunk(customers, allowanceChunk) {
		ids := make([]string, len(chunk))
		seconds := make([]string, len(chunk))
		for i, c := range chunk {
			ids[i] = stringLiteral(uuid.UUID(c).String())
			seconds[i] = "toInt64(" + strconv.FormatInt(floors[c].UTC().Unix(), 10) + ")"
		}
		who := fmt.Sprintf("merchant_id = %s AND customer_id IN (%s)", mid, customerList(chunk))
		filter := fmt.Sprintf("%s AND meter IN (%s) AND toInt64(toUnixTimestamp(bucket_at)) >= transform(toString(customer_id), [%s], [%s], toInt64(0))",
			who, strings.Join(named, ", "), strings.Join(ids, ", "), strings.Join(seconds, ", "))
		rows, err := s.historyBuckets(ctx, HistoryFilter{}, who, func(src string) string {
			return `SELECT merchant_id, customer_id, bucket_at AS b, currency, event_type, meter, cell, price_id, period_starts_at, '',
       sum(requests), sum(quantity), sum(stated), sum(failed_requests), sum(failed_amount), sum(forgiven), max(rolled_through)
FROM (` + src + `) WHERE ` + orMark(filter) + `
GROUP BY merchant_id, customer_id, b, currency, event_type, meter, cell, price_id, period_starts_at`
		})
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}
