package eventstore

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
)

// Failed usage counts in limit_usage, never in a price: a customer's in each
// of its grace windows, keyed with the grace in force when it counted and the
// window's length, so a posting reads what a window holds beyond its grace
// from the store alone; a delegated invoker's in each of its cutoff windows,
// which admission reads.

// GracePrefix leads a grace window's limit_usage key, CutoffPrefix a cutoff
// window's.
const (
	GracePrefix  = "grace:"
	CutoffPrefix = "cutoff:"
)

// GraceRowsKept is how long a grace window's units are kept after it ends
// (limit_usage's TTL): past the last posting that can charge them.
const GraceRowsKept = 112 * 24 * time.Hour

// GraceKey names a customer's grace window among limit usage:
// grace:<currency>:<grace>:<seconds>:<window>. The grace and the length come
// before the window's key, which is the merchant's own text; with the length
// in it, a key a policy edit gave another length keeps its windows apart.
func GraceKey(currency string, grace int64, length time.Duration, window string) string {
	return GracePrefix + currency + ":" + strconv.FormatInt(grace, 10) + ":" + strconv.FormatInt(int64(length/time.Second), 10) + ":" + window
}

// CutoffKey names a delegated invoker's cutoff window among limit usage:
// cutoff:<currency>:<window>:<invoker>.
func CutoffKey(currency, window, invoker string) string {
	return CutoffPrefix + currency + ":" + window + ":" + invoker
}

// ParseGraceKey reads a grace window's key.
func ParseGraceKey(key string) (currency string, grace int64, window string, ok bool) {
	rest, found := strings.CutPrefix(key, GracePrefix)
	if !found {
		return "", 0, "", false
	}
	parts := strings.SplitN(rest, ":", 4)
	if len(parts) != 4 || parts[0] == "" || parts[3] == "" {
		return "", 0, "", false
	}
	grace, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || grace < 0 {
		return "", 0, "", false
	}
	if seconds, err := strconv.ParseInt(parts[2], 10, 64); err != nil || seconds <= 0 {
		return "", 0, "", false
	}
	return parts[0], grace, parts[3], true
}

// GraceRow is what failed usage holds in one grace window of a customer
// under one grace: Window is the policy's key for it.
type GraceRow struct {
	CustomerID       billing.CustomerID
	Window           string
	Grace            int64
	StartsAt, EndsAt time.Time
	Units            int64
}

// GraceUsage are the customers' grace rows in currency of windows that end
// after since.
func (s *Store) GraceUsage(ctx context.Context, customers []billing.CustomerID, currency string, since time.Time) ([]GraceRow, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	type key struct {
		customer uuid.UUID
		limit    string
		start    time.Time
	}
	type sum struct {
		end   time.Time
		units big.Int
	}
	sums := map[key]*sum{}
	var order []key
	for chunk := range slices.Chunk(customers, customerChunk) {
		who := fmt.Sprintf("merchant_id = %s AND customer_id IN (%s)", mid, customerList(chunk))
		filter := fmt.Sprintf("%s AND startsWith(limit_key, %s) AND window_ends_at > %s", who, stringLiteral(GracePrefix+currency+":"), timeLiteral(since))
		var customer uuid.UUID
		var limit string
		var start time.Time
		var end *time.Time
		var units big.Int
		err := s.readRollup(ctx, "read grace usage", rollupOf("limit_usage"), who, func(src string) string {
			return `SELECT merchant_id, customer_id, limit_key, window_starts_at, any(window_ends_at), sum(units), max(rolled_through) FROM (` + src + `)
WHERE ` + orMark(filter) + ` GROUP BY merchant_id, customer_id, limit_key, window_starts_at`
		}, []any{&customer, &limit, &start, &end, &units}, func() {
			if end == nil {
				return
			}
			k := key{customer, limit, start.UTC()}
			t := sums[k]
			if t == nil {
				t = &sum{end: end.UTC()}
				sums[k] = t
				order = append(order, k)
			}
			t.units.Add(&t.units, &units)
		})
		if err != nil {
			return nil, err
		}
	}
	out := make([]GraceRow, 0, len(order))
	for _, k := range order {
		_, grace, window, ok := ParseGraceKey(k.limit)
		if !ok {
			continue
		}
		out = append(out, GraceRow{CustomerID: billing.CustomerID(k.customer), Window: window, Grace: grace, StartsAt: k.start, EndsAt: sums[k].end, Units: saturate(&sums[k].units)})
	}
	return out, nil
}
