package money

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/retention"
)

// The event store's running totals (usage_periods) are what usage counts:
// intake stamps, the store sums, and a posting takes a period's total less
// what earlier postings took (usage_totals, the posted positions), so each
// event posts once and late usage on the next posting. Pending usage is that
// difference priced, per period never below zero: a volume tier's fall is
// credited when it posts, not before. A total below what posted (a store
// restored from an older copy) is read as what posted: nothing is credited
// back, and the posting raises usage.store_behind_postings.

// UsageReadLag is how long a read of the event store may miss an insert it
// acknowledged (a replica catching up): a posting that found nothing to post
// dequeues its account only when a check this long after finds nothing
// either.
const UsageReadLag = 10 * time.Minute

// UsageInvoiceGrace is how long after a pricing period's end the period-end
// posting takes its usage and issues its invoice: late usage dated in the
// period still makes it. A forced cut, a usage-terms bill date and an
// explicit close bill at once.
const UsageInvoiceGrace = time.Hour

// usageOpenSince is the earliest period start usage is still read for: no
// usage reaches a period that started before it, and its posted positions
// are deleted a margin later (retention.UsageTotals).
func usageOpenSince(now time.Time) time.Time { return now.Add(-retention.UsageReadWindow) }

// customerUsage is one customer's usage in a currency: the store's running
// totals and the posted positions, by period (its start), meter cell and
// price version.
type customerUsage struct {
	total  periodTotals
	posted periodTotals
	// recorded is when each posted position was written.
	recorded map[periodLine]time.Time
	// behind are the posted lines the store's totals are under.
	behind []behindLine
}

// periodLine is a line of a period.
type periodLine struct {
	period time.Time
	key    lineKey
}

// behindLine is a posted line the store's total is under: what the store
// holds, what posted and when.
type behindLine struct {
	stored, posted periodQuantity
	recorded       time.Time
}

// readUsage reads customers' running totals in a currency from the event
// store, plus what awaiting holds of their usage awaiting delivery, and their
// posted positions, for the periods still open to usage.
// Without an event store there is no usage to read.
func (s *MoneyService) readUsage(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, currency string, customers []uuid.UUID, now time.Time,
	awaiting map[uuid.UUID][]eventstore.UsageEvent) (map[uuid.UUID]*customerUsage, error) {
	out := make(map[uuid.UUID]*customerUsage, len(customers))
	for _, c := range customers {
		out[c] = &customerUsage{total: periodTotals{}, posted: periodTotals{}, recorded: map[periodLine]time.Time{}}
	}
	if len(customers) == 0 {
		return out, nil
	}
	store := s.eventStore(q)
	if store == nil {
		// Usage is stored only in an event store: once one was recorded, a
		// deployment started without it cannot read its totals as none.
		recorded, err := q.EventStoreRecorded(ctx)
		if err != nil || recorded {
			return nil, cmp.Or(err, eventstore.Required("usage not yet posted"))
		}
		return out, nil
	}
	since := usageOpenSince(now)
	posted, err := q.ListUsagePositions(ctx, gen.ListUsagePositionsParams{MerchantID: merchantID, CustomerIds: customers, Currency: currency, StartedFrom: since})
	if err != nil {
		return nil, err
	}
	for _, r := range posted {
		u := out[r.CustomerID]
		if u == nil {
			continue
		}
		line := periodLine{r.PeriodStartsAt.UTC(), lineKey{r.MeterKey, r.Cell, r.PriceID}}
		u.posted.add(line.period, line.key, r.Quantity, r.Stated)
		u.recorded[line] = r.UpdatedAt
	}
	ids := make([]billing.CustomerID, len(customers))
	for i, c := range customers {
		ids[i] = billing.CustomerID(c)
	}
	rows, err := store.UsagePeriods(merchant.WithID(ctx, billing.MerchantID(merchantID)), ids, currency, since)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		u := out[r.CustomerID.UUID()]
		if u == nil {
			continue
		}
		u.total.add(r.PeriodStartsAt, lineKey{r.Meter, r.Cell, r.PriceID}, r.Quantity, r.Stated)
	}
	for c, events := range awaiting {
		u := out[c]
		if u == nil {
			continue
		}
		for _, e := range events {
			if e.Currency != currency || e.PeriodStartsAt.Before(since) {
				continue
			}
			for _, charge := range e.Charges {
				u.total.add(e.PeriodStartsAt.UTC(), lineKey{charge.Meter, charge.Cell, charge.PriceID}, charge.Quantity, charge.Stated)
			}
		}
	}
	for _, u := range out {
		u.settle()
	}
	return out, nil
}

// settle reads a total below what posted, none included, as what posted,
// each of quantity and stated at least its posted part, recording it, and
// gives every posted line a total.
func (u *customerUsage) settle() {
	for period, lines := range u.posted {
		for k, p := range lines {
			t := u.total.get(period, k)
			if t != nil && t.quantity >= p.quantity && t.stated >= p.stated {
				continue
			}
			if t == nil {
				t = &periodQuantity{period: period, key: k}
			}
			if t.quantity < p.quantity || t.stated < p.stated {
				u.behind = append(u.behind, behindLine{stored: *t, posted: *p, recorded: u.recorded[periodLine{period, k}]})
			}
			u.total.set(period, k, max(t.quantity, p.quantity), max(t.stated, p.stated))
		}
	}
}

// unposted reports a period whose total differs from what posted.
func (u *customerUsage) unposted(period time.Time) bool {
	for k, t := range u.total[period] {
		if p := u.posted.get(period, k); p == nil || p.quantity != t.quantity || p.stated != t.stated {
			return true
		}
	}
	return false
}

// earliest is the start of the oldest period with usage not posted.
func (u *customerUsage) earliest() (time.Time, bool) {
	var at time.Time
	for period := range u.total {
		if u.unposted(period) && (at.IsZero() || period.Before(at)) {
			at = period
		}
	}
	return at, !at.IsZero()
}

// versionIDs are the price versions its totals and positions name.
func (u *customerUsage) versionIDs() []uuid.UUID {
	var ids []uuid.UUID
	for _, t := range []periodTotals{u.total, u.posted} {
		for _, lines := range t {
			for k := range lines {
				ids = append(ids, k.version)
			}
		}
	}
	return ids
}

// pending is what its usage not posted costs: per period, the price of the
// total less the price of what posted, never below zero.
func (u *customerUsage) pending(versions priceVersions) (int64, error) {
	var out int64
	for period := range u.total {
		if !u.unposted(period) {
			continue
		}
		target, err := versions.priceQuantities(u.total.quantities(period))
		if err != nil {
			return 0, err
		}
		before, err := versions.priceQuantities(u.posted.quantities(period))
		if err != nil {
			return 0, err
		}
		_, amount := postingDelta(target[period], before[period])
		out = addSat(out, max(amount, 0))
	}
	return out, nil
}

// pendingUsage is what each customer's usage in a currency costs that no
// posting took: the event store's totals, with what awaiting holds of its
// usage awaiting delivery, less what posted. Only accounts queued for posting
// or with usage awaiting delivery can have any, so callers name those alone.
func (s *MoneyService) pendingUsage(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, currency string, customers []uuid.UUID,
	awaiting map[uuid.UUID][]eventstore.UsageEvent) (map[uuid.UUID]int64, error) {
	out := make(map[uuid.UUID]int64, len(customers))
	for chunk := range slices.Chunk(customers, pendingChunk) {
		usage, err := s.readUsage(ctx, q, merchantID, currency, chunk, s.now(), awaiting)
		if err != nil {
			return nil, err
		}
		var ids []uuid.UUID
		for _, u := range usage {
			ids = append(ids, u.versionIDs()...)
		}
		versions, err := loadVersions(ctx, q, merchantID, ids)
		if err != nil {
			return nil, err
		}
		for c, u := range usage {
			if out[c], err = u.pending(versions); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// pendingChunk bounds the customers one read of the event store names.
const pendingChunk = 1000

// PendingUsage is what a customer's usage in a currency costs that no posting
// took (db.UsageLedger): none unless its account is queued for posting or it
// has usage awaiting delivery, else priced from the event store's running
// totals with that usage counted from its envelopes. Only a store out of
// reach fails the read.
func (s *MoneyService) PendingUsage(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, currency string) (int64, error) {
	if pending, ok := s.known[UsageAccount{Customer: customer, Currency: currency}]; ok {
		return pending, nil
	}
	awaiting, err := awaitingUsage(ctx, q, merchantID, []uuid.UUID{customer})
	if err != nil {
		return 0, err
	}
	if !slices.ContainsFunc(awaiting[customer], func(e eventstore.UsageEvent) bool { return e.Currency == currency }) {
		if _, err := q.GetUsagePosting(ctx, gen.GetUsagePostingParams{MerchantID: merchantID, CustomerID: customer, Currency: currency}); errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		} else if err != nil {
			return 0, err
		}
	}
	pending, err := s.pendingUsage(ctx, q, merchantID, currency, []uuid.UUID{customer}, awaiting)
	return pending[customer], err
}

// awaitingUsage are the customers' priced events awaiting delivery, as their
// envelopes hold them: what balance and spend reads count until the store
// takes them. An envelope the store took and whose delete has not committed
// is counted twice for that moment: pending usage overstated, never
// understated.
func awaitingUsage(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID) (map[uuid.UUID][]eventstore.UsageEvent, error) {
	if len(customers) == 0 {
		return nil, nil
	}
	rows, err := q.ListUsageAwaitingDelivery(ctx, gen.ListUsageAwaitingDeliveryParams{MerchantID: merchantID, CustomerIds: customers})
	if err != nil {
		return nil, err
	}
	out := map[uuid.UUID][]eventstore.UsageEvent{}
	for _, raw := range rows {
		var events []eventstore.UsageEvent
		if err := json.Unmarshal(raw, &events); err != nil {
			return nil, fmt.Errorf("decode usage awaiting delivery: %w", err)
		}
		for _, e := range events {
			if c := e.CustomerID.UUID(); len(e.Charges) > 0 && slices.Contains(customers, c) {
				out[c] = append(out[c], e)
			}
		}
	}
	return out, nil
}

// awaitingDelivery are the customers with usage awaiting delivery.
func awaitingDelivery(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID) (map[uuid.UUID]bool, error) {
	if len(customers) == 0 {
		return nil, nil
	}
	rows, err := q.PendingUsageDeliveryCustomers(ctx, gen.PendingUsageDeliveryCustomersParams{MerchantID: merchantID, CustomerIds: customers})
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]bool, len(rows))
	for _, c := range rows {
		out[c] = true
	}
	return out, nil
}

// StoreUsage has the event store take a delivery's usage (insert) in q's
// transaction (db.UsageLedger). First it queues the posting of each account
// its priced usage counts in, due an hour's grace after the end of the
// usage's earliest period, holding the accounts already queued by key share:
// a posting, which locks its account for update, either finished before the
// store took the usage or waits for this transaction and then sees it. Those
// balances (alerts, the collection threshold) are checked once it has
// committed. The insert is last: nothing that can fail for any reason but
// PostgreSQL's runs between it and the commit, so a store that took the
// usage is asked to take it again only by a retry, under its token.
func (s *MoneyService) StoreUsage(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, events []eventstore.UsageEvent, insert func() error) error {
	ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))
	due := map[account]time.Time{}
	var accounts []account
	for _, e := range events {
		if len(e.Charges) == 0 {
			continue
		}
		a := account{e.CustomerID.UUID(), e.Currency}
		d := e.PeriodEndsAt.UTC().Add(UsageInvoiceGrace)
		if have, ok := due[a]; !ok {
			accounts = append(accounts, a)
			due[a] = d
		} else if d.Before(have) {
			due[a] = d
		}
	}
	slices.SortFunc(accounts, func(x, y account) int {
		return cmp.Or(compareUUID(x.customer, y.customer), strings.Compare(x.currency, y.currency))
	})
	if err := queueUsage(ctx, q, merchantID, s.now(), accounts, func(a account) time.Time { return due[a] }); err != nil {
		return err
	}
	changed := make([]UsageAccount, len(accounts))
	for i, a := range accounts {
		changed[i] = UsageAccount{Customer: a.customer, Currency: a.currency}
	}
	if err := checkAfterCommit(ctx, q, UsageBalancesArgs{MerchantID: merchantID, Accounts: changed, Usage: true}); err != nil {
		return err
	}
	return insert()
}

// queueUsage queues each account's usage for posting, due when due says, in
// accounts' (customer, currency) order. Most accounts are already queued due
// no later: those are only held, by key share, so a posting (which locks the
// row for update) waits for this transaction, and deliveries never wait on
// each other. The rest, and those a posting marked checked, are written.
func queueUsage(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, now time.Time, accounts []account, due func(account) time.Time) error {
	if len(accounts) == 0 {
		return nil
	}
	share := gen.ShareUsagePostingParams{MerchantID: merchantID}
	for _, a := range accounts {
		share.CustomerIds, share.Currencies = append(share.CustomerIds, a.customer), append(share.Currencies, a.currency)
	}
	held, err := q.ShareUsagePosting(ctx, share)
	if err != nil {
		return err
	}
	have := make(map[account]gen.ShareUsagePostingRow, len(held))
	for _, h := range held {
		have[account{h.CustomerID, h.Currency}] = h
	}
	write := gen.QueueUsagePostingParams{MerchantID: merchantID, Now: now}
	for _, a := range accounts {
		d := due(a)
		// A checked account is written: its mark is cleared, so the posting
		// that found nothing does not dequeue it.
		if h, ok := have[a]; ok && !h.Checked && !d.Before(h.DueAt) {
			continue
		}
		write.CustomerIds, write.Currencies, write.DueAts = append(write.CustomerIds, a.customer), append(write.Currencies, a.currency), append(write.DueAts, d)
	}
	if len(write.CustomerIds) == 0 {
		return nil
	}
	return q.QueueUsagePosting(ctx, write)
}

func ptr[T any](v T) *T { return &v }
