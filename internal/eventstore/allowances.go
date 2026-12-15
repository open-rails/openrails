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

// An allowance's usage is the limit_usage rows of its key: each of the
// customer's windows of its usage period, or each grid bucket of a window
// that follows the pricing periods. Its balance is read from them until a
// fold burns a closed window into the customer's grant in PostgreSQL.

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
	return s.allowanceUsage(ctx, floors, false)
}

// AllowanceUsageForView reads customers' allowance rows for admission views
// from limit_usage (rolled up) plus the pre-aggregated limit_usage_tail for
// unrolled windows. Exact reads (folds, customer balance reads) use
// AllowanceUsage instead.
func (s *Store) AllowanceUsageForView(ctx context.Context, floors map[billing.CustomerID]time.Time) ([]LimitRow, error) {
	return s.allowanceUsage(ctx, floors, true)
}

func (s *Store) allowanceUsage(ctx context.Context, floors map[billing.CustomerID]time.Time, view bool) ([]LimitRow, error) {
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
		var rows []LimitRow
		if view {
			rows, err = s.limitRowsView(ctx, filter)
		} else {
			rows, err = s.limitRows(ctx, who, filter)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

// AllowanceWindowsEnded are the customers with an allowance window that
// ended in (from, to]: those whose grants a fold may move. A grid bucket
// ends where its longest window would, from the bucket's start. The
// rollup's granules holding no window that ended then
// are skipped (limit_usage's by_window_end), so the read grows with the
// windows that ended, not with the windows the merchant keeps.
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
		return `SELECT merchant_id, customer_id, ` + rollupReadMarks + ` FROM (` + src + `) WHERE ` + orMark(filter) + ` GROUP BY merchant_id, customer_id`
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
		return `SELECT merchant_id, toUInt8(1), ` + rollupReadMarks + ` FROM (` + src + `) WHERE ` + orMark(filter) + ` GROUP BY merchant_id`
	}, []any{&one}, func() { found = true })
	return found, err
}
