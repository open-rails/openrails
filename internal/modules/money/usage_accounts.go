package money

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// UsageAccountDue is an account a sync's usage counts in, and the earliest
// instant of that usage: its posting is due an hour's grace after that
// instant's period ends.
type UsageAccountDue struct {
	Customer   uuid.UUID
	Currency   string
	OccurredAt time.Time
}

// openedAccounts are the accounts this replica opened and queued for
// posting, so later syncs of them write nothing ahead of their own
// transaction. A posting that dequeued one since has the sync's own
// transaction queue it again. Past openedAccountsKept it starts over.
type openedAccounts struct {
	mu   sync.Mutex
	seen map[openedAccount]struct{}
}

type openedAccount struct {
	merchant, customer uuid.UUID
	currency           string
}

const openedAccountsKept = 200_000

// NewUsageAccounts are the accounts items count in that this replica has
// not opened and queued, each with its items' earliest instant (now for an
// item naming none). It reads nothing.
func (s *MoneyService) NewUsageAccounts(ctx context.Context, merchantID uuid.UUID, items []billing.UsageItem, now time.Time) []UsageAccountDue {
	var out []UsageAccountDue
	index := map[openedAccount]int{}
	units := s.UsageCurrencies()
	for _, it := range items {
		currency := NormalizeCurrency(string(it.Currency))
		if it.CustomerID.IsZero() || (moneyutil.ValidateCurrency(currency) != nil && !units.Supported(ctx, currency)) {
			continue
		}
		k := openedAccount{merchantID, it.CustomerID.UUID(), currency}
		if s.opened.has(k) {
			continue
		}
		at := it.OccurredAt.UTC()
		if at.IsZero() {
			at = now
		}
		if i, ok := index[k]; ok {
			if at.Before(out[i].OccurredAt) {
				out[i].OccurredAt = at
			}
			continue
		}
		index[k] = len(out)
		out = append(out, UsageAccountDue{Customer: k.customer, Currency: currency, OccurredAt: at})
	}
	return out
}

// OpenUsageAccounts opens accounts, as a customer's first usage does, and
// queues their postings, in q's transaction: a short one of its own ahead of
// the sync's, so syncs that carry a new customer's first usage wait on each
// other only for it, never for each other's whole sync. Once it commits the
// replica knows them.
func (s *MoneyService) OpenUsageAccounts(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, accounts []UsageAccountDue) error {
	if len(accounts) == 0 {
		return nil
	}
	keys := make([]account, len(accounts))
	for i, a := range accounts {
		keys[i] = account{a.Customer, a.Currency}
	}
	_, anchors, err := s.openAccounts(ctx, q, merchantID, keys)
	if err != nil {
		return err
	}
	due := make(map[account]time.Time, len(accounts))
	var queued []account
	for _, a := range accounts {
		k := account{a.Customer, a.Currency}
		// Usage intake goes on to refuse is queued too: its posting finds
		// nothing and leaves the account.
		if _, end, err := anchors[k].period(a.OccurredAt); err == nil {
			due[k] = end.UTC().Add(UsageInvoiceGrace)
			queued = append(queued, k)
		}
	}
	slices.SortFunc(queued, func(x, y account) int {
		return cmp.Or(compareUUID(x.customer, y.customer), strings.Compare(x.currency, y.currency))
	})
	if err := queueUsage(ctx, q, merchantID, s.now(), queued, func(a account) time.Time { return due[a] }); err != nil {
		return err
	}
	mark := func(context.Context) {
		for _, a := range queued {
			s.opened.add(openedAccount{merchantID, a.customer, a.currency})
		}
	}
	if !db.AfterCommit(q, mark) {
		mark(ctx)
	}
	return nil
}

func (o *openedAccounts) has(k openedAccount) bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	_, ok := o.seen[k]
	return ok
}

func (o *openedAccounts) add(k openedAccount) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.seen) >= openedAccountsKept {
		o.seen = map[openedAccount]struct{}{}
	}
	o.seen[k] = struct{}{}
}
