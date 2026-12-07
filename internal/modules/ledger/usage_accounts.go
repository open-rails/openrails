package ledger

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// UsageAccountDue is an account a sync's usage counts in, and the earliest
// instant of that usage: its posting is due an hour's grace after that
// instant's period ends.
type UsageAccountDue struct {
	Customer   uuid.UUID
	Currency   string
	OccurredAt time.Time
}

// openedAccounts caches, per replica:
//   - opened: accounts whose customer row and wallet row exist in PostgreSQL
//     (permanent once created, bounded by openedAccountsKept);
//   - queued: accounts this replica opened and queued for posting, each with
//     the instant its posting falls due (valid while now.Before(due), bounded
//     by queuedAccountsKept).
//
// opening coalesces concurrent pre-sync opens of the same account within this
// replica so concurrent syncs never collide on the same rows.
type openedAccounts struct {
	mu      sync.Mutex
	opened  map[openedAccount]struct{}
	queued  map[openedAccount]time.Time
	opening map[openedAccount]*openWait
}

type openWait struct {
	done chan struct{}
	ok   bool
}

type waitingAccount struct {
	account UsageAccountDue
	wait    *openWait
}

type openedAccount struct {
	merchant, customer uuid.UUID
	currency           string
}

const (
	openedAccountsKept = 500_000
	queuedAccountsKept = 200_000
)

func newOpenedAccounts() *openedAccounts {
	return &openedAccounts{
		opened:  map[openedAccount]struct{}{},
		queued:  map[openedAccount]time.Time{},
		opening: map[openedAccount]*openWait{},
	}
}

// NewUsageAccounts are the accounts items count in that this replica has
// not opened and queued, or whose posting has fallen due since, each with its
// items' earliest instant. The items passed UsageCurrencies.Check. It reads
// nothing.
func (s *Service) NewUsageAccounts(merchantID uuid.UUID, items []UsageItem, now time.Time) []UsageAccountDue {
	var out []UsageAccountDue
	index := map[openedAccount]int{}
	for _, it := range items {
		k := openedAccount{merchantID, it.Customer.UUID(), it.Currency}
		if s.opened.isQueued(k, now) {
			continue
		}
		at := it.OccurredAt.UTC()
		if i, ok := index[k]; ok {
			if at.Before(out[i].OccurredAt) {
				out[i].OccurredAt = at
			}
			continue
		}
		index[k] = len(out)
		out = append(out, UsageAccountDue{Customer: k.customer, Currency: it.Currency, OccurredAt: at})
	}
	return out
}

// EnsureUsageAccounts opens and queues every account in accounts, coalescing
// concurrent callers within this replica so each account is opened by at most
// one pre-sync transaction at a time. Callers waiting on a peer hold no
// database connection while waiting; if the peer fails they retry.
func (s *Service) EnsureUsageAccounts(ctx context.Context, merchantID uuid.UUID, accounts []UsageAccountDue, now time.Time,
	openTx func(ctx context.Context, mine []UsageAccountDue) error) error {
	if len(accounts) == 0 {
		return nil
	}
	if s.opened == nil {
		return openTx(ctx, accounts)
	}
	remaining := accounts
	for len(remaining) > 0 {
		mine, wait, waits, owned := s.opened.claim(merchantID, remaining, now)
		if len(mine) > 0 {
			var err error
			ok := false
			func() {
				defer func() { s.opened.release(merchantID, mine, owned, ok) }()
				err = openTx(ctx, mine)
				ok = err == nil
			}()
			if err != nil {
				return err
			}
		}
		if len(wait) == 0 {
			return nil
		}
		for _, w := range waits {
			select {
			case <-w.done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		var retry []UsageAccountDue
		for _, entry := range wait {
			if !entry.wait.ok {
				retry = append(retry, entry.account)
			}
		}
		remaining = retry
	}
	return nil
}

// OpenUsageAccounts opens accounts, as a customer's first usage does, and
// queues their postings, in q's transaction: a short one of its own ahead of
// the sync's, so syncs that carry a new customer's first usage wait on each
// other only for it, never for each other's whole sync. Once it commits the
// replica knows them.
func (s *Service) OpenUsageAccounts(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, accounts []UsageAccountDue) error {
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
	if len(queued) > 0 {
		params := gen.QueueUsagePostingIfEarlierParams{
			MerchantID:  merchantID,
			Now:         s.now(),
			CustomerIds: make([]uuid.UUID, len(queued)),
			Currencies:  make([]string, len(queued)),
			DueAts:      make([]time.Time, len(queued)),
		}
		for i, a := range queued {
			params.CustomerIds[i] = a.customer
			params.Currencies[i] = a.currency
			params.DueAts[i] = due[a]
		}
		if err := q.QueueUsagePostingIfEarlier(ctx, params); err != nil {
			return err
		}
	}
	mark := func(context.Context) {
		for _, a := range queued {
			s.opened.markQueued(openedAccount{merchantID, a.customer, a.currency}, due[a])
		}
	}
	if !db.AfterCommit(q, mark) {
		mark(ctx)
	}
	return nil
}

// isOpened reports whether the replica already ensured k's customer and wallet rows.
func (o *openedAccounts) isOpened(k openedAccount) bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	_, ok := o.opened[k]
	return ok
}

// markOpened records accounts whose customer and wallet rows are committed.
func (o *openedAccounts) markOpened(merchantID uuid.UUID, accounts []account) {
	if o == nil || len(accounts) == 0 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.opened)+len(accounts) > openedAccountsKept {
		drop := openedAccountsKept / 8
		for a := range o.opened {
			if drop == 0 {
				break
			}
			delete(o.opened, a)
			drop--
		}
	}
	for _, a := range accounts {
		o.opened[openedAccount{merchantID, a.customer, a.currency}] = struct{}{}
	}
}

// isQueued reports that the replica queued k's posting, due after now.
func (o *openedAccounts) isQueued(k openedAccount, now time.Time) bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	due, ok := o.queued[k]
	return ok && now.Before(due)
}

func (o *openedAccounts) markQueued(k openedAccount, due time.Time) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.queued) >= queuedAccountsKept {
		// Map iteration order is random: this forgets a random eighth.
		drop := queuedAccountsKept / 8
		for a := range o.queued {
			if drop == 0 {
				break
			}
			delete(o.queued, a)
			drop--
		}
	}
	o.queued[k] = due
	if len(o.opened) < openedAccountsKept {
		o.opened[k] = struct{}{}
	}
}

// claim partitions accounts into mine (claimed by this caller under owned) and
// wait (already being opened by a peer). Accounts already queued past now are
// skipped.
func (o *openedAccounts) claim(merchantID uuid.UUID, accounts []UsageAccountDue, now time.Time) (mine []UsageAccountDue, wait []waitingAccount, waits []*openWait, owned *openWait) {
	o.mu.Lock()
	defer o.mu.Unlock()
	seenWait := map[*openWait]bool{}
	for _, a := range accounts {
		k := openedAccount{merchantID, a.Customer, a.Currency}
		if due, ok := o.queued[k]; ok && now.Before(due) {
			continue
		}
		if w := o.opening[k]; w != nil {
			wait = append(wait, waitingAccount{account: a, wait: w})
			if !seenWait[w] {
				seenWait[w] = true
				waits = append(waits, w)
			}
			continue
		}
		if owned == nil {
			owned = &openWait{done: make(chan struct{})}
		}
		o.opening[k] = owned
		mine = append(mine, a)
	}
	return mine, wait, waits, owned
}

func (o *openedAccounts) release(merchantID uuid.UUID, mine []UsageAccountDue, owned *openWait, ok bool) {
	if o == nil || owned == nil {
		return
	}
	o.mu.Lock()
	owned.ok = ok
	for _, a := range mine {
		k := openedAccount{merchantID, a.Customer, a.Currency}
		if o.opening[k] == owned {
			delete(o.opening, k)
		}
	}
	close(owned.done)
	o.mu.Unlock()
}
