package eventstore

import (
	"cmp"
	"context"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
)

// Usage priced in a credit allowance's unit is stamped in the window of the
// allowance it falls in (a first-use window's bucket, a moving window's grid
// bucket, ending where its window ends): the limit_usage rows keyed
// CreditPrefix+<allowance>. A window holding one was used, so the ledger
// issues its grant before that usage posts.

// CreditPrefix leads a credit allowance's limit_usage key.
const CreditPrefix = "credit:"

// CreditRowsKept is how long a credit allowance's stamp is kept after its
// window ends (limit_usage's TTL): the posting due at that end reads it.
const CreditRowsKept = 40 * 24 * time.Hour

// CreditRow is a credit allowance's stamp: Key is the allowance's, Units the
// uses it marks; EndsAt is nil for a window that never ends.
type CreditRow struct {
	CustomerID billing.CustomerID
	Key        string
	StartsAt   time.Time
	EndsAt     *time.Time
	Units      int64
}

// CreditUsage are the customers' credit allowance stamps whose windows end
// after since or never, in order.
func (s *Store) CreditUsage(ctx context.Context, customers []billing.CustomerID, since time.Time) ([]CreditRow, error) {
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
		end   *time.Time
		units big.Int
	}
	sums := map[key]*sum{}
	var order []key
	for chunk := range slices.Chunk(customers, customerChunk) {
		who := fmt.Sprintf("merchant_id = %s AND customer_id IN (%s)", mid, customerList(chunk))
		filter := fmt.Sprintf("%s AND startsWith(limit_key, %s) AND (window_ends_at IS NULL OR window_ends_at > %s)", who, stringLiteral(CreditPrefix), timeLiteral(since))
		var customer uuid.UUID
		var limit string
		var start time.Time
		var end *time.Time
		var units big.Int
		err := s.readRollup(ctx, "read credit allowance stamps", rollupOf("limit_usage"), who, func(src string) string {
			return `SELECT merchant_id, customer_id, limit_key, window_starts_at, any(window_ends_at), sum(units), max(rolled_through) FROM (` + src + `)
WHERE ` + orMark(filter) + ` GROUP BY merchant_id, customer_id, limit_key, window_starts_at`
		}, []any{&customer, &limit, &start, &end, &units}, func() {
			k := key{customer, limit, start.UTC()}
			t := sums[k]
			if t == nil {
				t = &sum{}
				sums[k] = t
				order = append(order, k)
			}
			if end != nil {
				e := end.UTC()
				t.end = &e
			}
			t.units.Add(&t.units, &units)
		})
		if err != nil {
			return nil, err
		}
	}
	out := make([]CreditRow, 0, len(order))
	for _, k := range order {
		allowance, ok := strings.CutPrefix(k.limit, CreditPrefix)
		if !ok {
			continue
		}
		out = append(out, CreditRow{CustomerID: billing.CustomerID(k.customer), Key: allowance, StartsAt: k.start, EndsAt: sums[k].end, Units: saturate(&sums[k].units)})
	}
	slices.SortFunc(out, func(a, b CreditRow) int {
		return cmp.Or(strings.Compare(a.CustomerID.String(), b.CustomerID.String()), strings.Compare(a.Key, b.Key), a.StartsAt.Compare(b.StartsAt))
	})
	return out, nil
}
