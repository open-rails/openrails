package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
)

// UsageTotalOverflow refuses a posting: the store's total of one or more of
// the account's meter cells is past what an int64 counts in micro-units, so
// no price of it is true. The account's postings fail, and only its, until a
// person bills the periods another way (usage.total_overflow).
type UsageTotalOverflow struct {
	Merchant, Customer uuid.UUID
	Currency           string
	lines              []periodLine
}

// Is matches db.ErrUsageTotalOverflow, for code that holds only a db.UsageLedger.
func (e *UsageTotalOverflow) Is(target error) bool { return target == db.ErrUsageTotalOverflow }

func (e *UsageTotalOverflow) Error() string {
	cells := make([]string, 0, len(e.lines))
	for _, l := range e.lines {
		cells = append(cells, fmt.Sprintf("%s %s/%s", l.period.Format(time.RFC3339), l.key.meter, l.key.cell))
	}
	return fmt.Sprintf("usage of customer %s in %s is past what OpenRails counts (usage.total_overflow): %s",
		billing.CustomerID(e.Customer), e.Currency, strings.Join(cells, ", "))
}

// overflowed is the posting refusal of a's usage u, nil when no total of it
// overflows.
func overflowed(a *usageAccount, u *customerUsage) error {
	if u == nil || len(u.overflow) == 0 {
		return nil
	}
	return &UsageTotalOverflow{Merchant: a.merchant, Customer: a.customer, Currency: a.currency, lines: u.overflow}
}

// incidents are e's usage.total_overflow incidents, one per period: the same
// lines make the same incidents, which Raise keeps one of per subject.
func (e *UsageTotalOverflow) incidents() ([]incidents.Incident, error) {
	byPeriod := map[time.Time][]periodLine{}
	for _, l := range e.lines {
		byPeriod[l.period] = append(byPeriod[l.period], l)
	}
	customer := billing.CustomerID(e.Customer).String()
	out := make([]incidents.Incident, 0, len(byPeriod))
	for _, period := range slices.SortedFunc(maps.Keys(byPeriod), time.Time.Compare) {
		lines := byPeriod[period]
		slices.SortFunc(lines, func(x, y periodLine) int { return compareLineKeys(x.key, y.key) })
		cells := make([]map[string]string, 0, len(lines))
		for _, l := range lines {
			cells = append(cells, map[string]string{"meter": l.key.meter, "cell": l.key.cell, "price_version": l.key.version.String()})
		}
		raw, err := json.Marshal(map[string]any{"customer_id": customer, "currency": e.Currency, "period_starts_at": period.Format(time.RFC3339Nano), "lines": cells})
		if err != nil {
			return nil, err
		}
		action := fmt.Sprintf("Customer %s's usage in %s, period starting %s, is past 9.2 trillion units of a meter on %d lines: "+
			"its postings fail. Bill the period another way, and meter it in a larger unit from now on.", customer, e.Currency, period.Format(time.RFC3339), len(lines))
		out = append(out, incidents.Incident{Merchant: e.Merchant, Type: incidents.UsageTotalOverflow,
			Subject: customer + ":" + e.Currency + ":" + period.UTC().Format(time.RFC3339Nano), Action: action, Evidence: raw})
	}
	return out, nil
}

// reportOverflow raises the incidents of a posting err refused for
// overflow, in a transaction of their own on s's pool: the posting's, and its
// caller's, roll back. Any other err is returned as it is.
func (s *Service) reportOverflow(ctx context.Context, err error) error {
	var over *UsageTotalOverflow
	if !errors.As(err, &over) {
		return err
	}
	found, ierr := over.incidents()
	if ierr == nil {
		ierr = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			for _, in := range found {
				if _, err := incidents.Raise(ctx, gen.New(tx), in); err != nil {
					return err
				}
			}
			return nil
		})
	}
	return errors.Join(err, ierr)
}

// reportOverflowOf is reportOverflow on the root ledger bound to q's
// database, for a posting run on a service bound to a caller's transaction.
func reportOverflowOf(ctx context.Context, q *gen.Queries, err error) error {
	if root, ok := db.UsageLedgerOf(q).(*Service); ok && err != nil {
		return root.reportOverflow(ctx, err)
	}
	return err
}
