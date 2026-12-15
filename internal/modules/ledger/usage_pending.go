package ledger

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/retention"
)

// The event store's running totals (usage_periods) are what usage counts:
// intake stamps, the store sums, and a posting takes a period's total (of a
// meter allowances with overage charge include, what they leave of it:
// usage_excess.go), less what earlier postings took (usage_totals, the
// posted positions), so each event posts once and late usage on the next
// posting. Pending usage is that difference priced, per period never below
// zero: a volume tier's fall is credited when it posts, not before. What posted stays posted. A total below what
// posted (a store restored from an older copy) is read as what posted, and
// the posting raises usage.store_behind_postings.

// UsageReadLag is how long a read of the event store may miss an insert it
// acknowledged (a replica catching up, a copy committed late into a window
// the rollup job rechecks only eventstore.RecheckAfter later): a posting
// that found nothing to post dequeues its account only when a check this
// long after finds nothing either.
const UsageReadLag = eventstore.RecheckAfter + 10*time.Minute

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
	// total is what is billable: the store's totals, of a charged meter what
	// allowances leave of them, never below what posted.
	total  periodTotals
	posted periodTotals
	// charged are the meters an allowance with overage charge includes;
	// excess what they leave billable of each line, bucket by bucket.
	charged map[string]bool
	excess  []excessLine
	// moved are the charged lines usage that reached their buckets later
	// left below what posted of them.
	moved []movedLine
	// recorded is when each posted position was written.
	recorded map[periodLine]time.Time
	// behind are the posted lines the store's totals are under.
	behind []behindLine
	// overflow are the lines whose store total is past int64.
	overflow []periodLine
}

// periodLine is a line of a period.
type periodLine struct {
	period time.Time
	key    lineKey
}

// movedLine is a charged line owed less than posted of it: what posted,
// what its allowances leave of it, and what the meter's lines not yet
// posted could not take off, so stays overbilled.
type movedLine struct {
	line                     periodLine
	posted, owed, overbilled int64
}

// behindLine is a posted line the store's total is under: what the store
// holds, what posted and when.
type behindLine struct {
	stored, posted periodQuantity
	recorded       time.Time
}

// readUsage reads customers' running totals in a currency from the event
// store (its rollups and the raw events after them) and their posted
// positions, for the periods still open to usage. Without an event store
// there is no usage to read.
func (s *Service) readUsage(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, currency string, customers []uuid.UUID, now time.Time) (map[uuid.UUID]*customerUsage, error) {
	out := make(map[uuid.UUID]*customerUsage, len(customers))
	for _, c := range customers {
		out[c] = newCustomerUsage()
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
		line := periodLine{r.PeriodStartsAt.UTC(), lineKey{r.MeterKey, r.Cell, r.VersionID}}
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
		if u := out[r.CustomerID.UUID()]; u != nil {
			u.addStored(r)
		}
	}
	ex, err := s.readExcess(ctx, q, merchantID, customers, now)
	if err != nil {
		return nil, err
	}
	for c, u := range out {
		u.charged = ex.charged
		u.settle(ex.of(c, currency))
	}
	return out, nil
}

// readViewUsage reads customers' running totals in a currency for admission
// views using the pre-aggregated view tail (Store.UsagePeriodsForView). When
// merchantWide is true, it issues one merchant-wide ClickHouse query pair
// instead of chunking customer IDs. When preloaded is non-nil, customers
// present in preloaded reuse the posted positions read inside the view's
// PostgreSQL snapshot without re-querying PostgreSQL. When chargeSnap is
// non-nil, overage-charge walks use the snapshot read inside ReadSnapshot
// instead of re-reading PostgreSQL.
func (s *Service) readViewUsage(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, currency string, customers []uuid.UUID, now time.Time,
	merchantWide bool, preloaded map[uuid.UUID][]gen.ListUsagePositionsRow, chargeSnap *ChargeSnapshot) (map[uuid.UUID]*customerUsage, error) {
	out := make(map[uuid.UUID]*customerUsage, len(customers))
	for _, c := range customers {
		out[c] = newCustomerUsage()
	}
	if len(customers) == 0 {
		return out, nil
	}
	store := s.eventStore(q)
	if store == nil {
		recorded, err := q.EventStoreRecorded(ctx)
		if err != nil || recorded {
			return nil, cmp.Or(err, eventstore.Required("usage not yet posted"))
		}
		return out, nil
	}
	since := usageOpenSince(now)
	var needPositions []uuid.UUID
	for _, c := range customers {
		if rows, ok := preloaded[c]; ok {
			for _, r := range rows {
				line := periodLine{r.PeriodStartsAt.UTC(), lineKey{r.MeterKey, r.Cell, r.VersionID}}
				out[c].posted.add(line.period, line.key, r.Quantity, r.Stated)
				out[c].recorded[line] = r.UpdatedAt
			}
			continue
		}
		needPositions = append(needPositions, c)
	}
	if len(needPositions) > 0 {
		posted, err := q.ListUsagePositions(ctx, gen.ListUsagePositionsParams{MerchantID: merchantID, CustomerIds: needPositions, Currency: currency, StartedFrom: since})
		if err != nil {
			return nil, err
		}
		for _, r := range posted {
			u := out[r.CustomerID]
			if u == nil {
				continue
			}
			line := periodLine{r.PeriodStartsAt.UTC(), lineKey{r.MeterKey, r.Cell, r.VersionID}}
			u.posted.add(line.period, line.key, r.Quantity, r.Stated)
			u.recorded[line] = r.UpdatedAt
		}
	}
	var ids []billing.CustomerID
	if !merchantWide {
		ids = make([]billing.CustomerID, len(customers))
		for i, c := range customers {
			ids[i] = billing.CustomerID(c)
		}
	}
	rows, err := store.UsagePeriodsForView(merchant.WithID(ctx, billing.MerchantID(merchantID)), ids, currency, since)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if u := out[r.CustomerID.UUID()]; u != nil {
			u.addStored(r)
		}
	}
	var ex *excess
	if chargeSnap != nil {
		if ex, err = s.resolveChargeWalk(ctx, q, chargeSnap, customers, false); err != nil {
			return nil, err
		}
	} else {
		if ex, err = s.readExcess(ctx, q, merchantID, customers, now); err != nil {
			return nil, err
		}
	}
	for c, u := range out {
		if ex != nil {
			u.charged = ex.charged
			u.settle(ex.of(c, currency))
		} else {
			u.settle(nil)
		}
	}
	return out, nil
}

func newCustomerUsage() *customerUsage {
	return &customerUsage{total: periodTotals{}, posted: periodTotals{}, recorded: map[periodLine]time.Time{}}
}

// addStored adds a store total; one past int64 is also an overflow line.
func (u *customerUsage) addStored(r eventstore.PeriodUsage) {
	line := periodLine{r.PeriodStartsAt.UTC(), lineKey{r.Meter, r.Cell, r.PriceID}}
	u.total.add(line.period, line.key, r.Quantity, r.Stated)
	if r.Overflow {
		u.overflow = append(u.overflow, line)
	}
}

// settle makes the totals billable: a line of a charged meter bills what
// allowances leave of it (excess), any other line its total; neither below
// what posted. A total below what posted (a store restored from an older
// copy) is recorded, and read as what posted. Where usage that reached a
// bucket later left a charged line below what posted of it (it moved what a
// bucket leaves between its lines), the meter's lines billing past what
// posted bill that much less, newest period first: a meter never bills past
// what its allowances leave.
func (u *customerUsage) settle(excess []excessLine) {
	u.excess = excess
	left := periodTotals{}
	for _, e := range excess {
		left.add(e.line.period, e.line.key, e.units, 0)
	}
	for period, lines := range u.posted {
		for k, p := range lines {
			t := u.total.get(period, k)
			if t == nil {
				t = &periodQuantity{period: period, key: k}
				u.total.set(period, k, 0, 0)
			}
			if t.quantity < p.quantity || t.stated < p.stated {
				u.behind = append(u.behind, behindLine{stored: *t, posted: *p, recorded: u.recorded[periodLine{period, k}]})
			}
		}
	}
	over := map[string]int64{}
	for period, lines := range u.total {
		for k, t := range lines {
			quantity, stated := t.quantity, t.stated
			if u.charged[k.meter] {
				quantity = 0
				if l := left.get(period, k); l != nil {
					quantity = min(l.quantity, t.quantity)
				}
				stated = proRata(t.stated, quantity, t.quantity)
			}
			if p := u.posted.get(period, k); p != nil {
				if u.charged[k.meter] && quantity < p.quantity && t.quantity >= p.quantity {
					over[k.meter] = addSat(over[k.meter], p.quantity-quantity)
					u.moved = append(u.moved, movedLine{line: periodLine{period, k}, posted: p.quantity, owed: quantity})
				}
				quantity, stated = max(quantity, p.quantity), max(stated, p.stated)
			}
			t.quantity, t.stated = quantity, stated
		}
	}
	for meter, o := range over {
		var lines []*periodQuantity
		for _, period := range u.total {
			for k, t := range period {
				if k.meter == meter {
					lines = append(lines, t)
				}
			}
		}
		slices.SortFunc(lines, func(a, b *periodQuantity) int {
			return cmp.Or(b.period.Compare(a.period), compareLineKeys(a.key, b.key))
		})
		for _, t := range lines {
			was := int64(0)
			if p := u.posted.get(t.period, t.key); p != nil {
				was = p.quantity
			}
			take := min(o, max(t.quantity-was, 0))
			if take == 0 {
				continue
			}
			t.stated = max(t.stated-proRata(t.stated, take, t.quantity), 0)
			t.quantity -= take
			if o -= take; o == 0 {
				break
			}
		}
		// What no line could take stays billed past what is owed.
		slices.SortFunc(u.moved, func(a, b movedLine) int {
			return cmp.Or(b.line.period.Compare(a.line.period), compareLineKeys(a.line.key, b.line.key))
		})
		for i := range u.moved {
			if m := &u.moved[i]; m.line.key.meter == meter && o > 0 {
				m.overbilled = min(o, m.posted-m.owed)
				o -= m.overbilled
			}
		}
	}
}

// excessBefore is what allowances leave billable of a charged line in the
// buckets that end by cut.
func (u *customerUsage) excessBefore(period time.Time, k lineKey, cut time.Time) int64 {
	out := int64(0)
	for _, e := range u.excess {
		if e.line.period.Equal(period) && e.line.key == k && !e.end.After(cut) {
			out = addSat(out, e.units)
		}
	}
	return out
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

// hasNonMonotonicUnposted reports whether any unposted period line uses a
// pricing model where over-counting duplicates in the pre-aggregated view tail
// could under-state pending cost: volume tiers (higher quantity can drop into
// a cheaper unit-price band) or dynamic pricing on a charged allowance meter
// (pro-rata averaging can decrease with a lower-priced duplicate).
func (u *customerUsage) hasNonMonotonicUnposted(versions priceVersions) bool {
	for period, lines := range u.total {
		if !u.unposted(period) {
			continue
		}
		for k := range lines {
			vc, ok := versions[k.version]
			if !ok {
				return true
			}
			p := vc.card.Price
			if p.Model == catalog.ModelTiered && p.Tiered != nil && p.Tiered.Mode == catalog.TierModeVolume {
				return true
			}
			if p.Model == catalog.ModelDynamic && u.charged[k.meter] {
				return true
			}
		}
	}
	return false
}

// pendingUsage is what each customer's usage in a currency costs that no
// posting took: the event store's totals less what posted. Only accounts
// queued for posting can have any (the sync that stores usage queues its
// account), so callers name those alone.
func (s *Service) pendingUsage(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, currency string, customers []uuid.UUID) (map[uuid.UUID]int64, error) {
	// One read of each source for all of them: the store's reads chunk the
	// customers they name themselves.
	usage, err := s.readUsage(ctx, q, merchantID, currency, customers, s.now())
	if err != nil {
		return nil, err
	}
	out, _, err := s.pricePendingUsage(ctx, q, merchantID, usage)
	return out, err
}

// pendingUsageForView prices queued customers' pending usage from the
// pre-aggregated view tail (Store.UsagePeriodsForView) instead of scanning raw
// usage_events. Used for conservative screening; exact decisions re-read via
// pendingUsage. forceVerify flags customers whose unposted lines use a
// non-monotonic pricing model (volume tiers or charged dynamic meters), where
// duplicate over-counting in the view tail is not guaranteed to bound pending
// cost from above.
func (s *Service) pendingUsageForView(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, currency string, customers []uuid.UUID, merchantWide bool) (map[uuid.UUID]int64, map[uuid.UUID]bool, error) {
	usage, err := s.readViewUsage(ctx, q, merchantID, currency, customers, s.now(), merchantWide, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	return s.pricePendingUsage(ctx, q, merchantID, usage)
}

func (s *Service) pricePendingUsage(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, usage map[uuid.UUID]*customerUsage) (map[uuid.UUID]int64, map[uuid.UUID]bool, error) {
	out := make(map[uuid.UUID]int64, len(usage))
	var forceVerify map[uuid.UUID]bool
	var ids []uuid.UUID
	for _, u := range usage {
		ids = append(ids, u.versionIDs()...)
	}
	versions, err := loadVersions(ctx, q, merchantID, ids)
	if err != nil {
		return nil, nil, err
	}
	for c, u := range usage {
		if out[c], err = u.pending(versions); err != nil {
			return nil, nil, err
		}
		if u.hasNonMonotonicUnposted(versions) {
			if forceVerify == nil {
				forceVerify = map[uuid.UUID]bool{}
			}
			forceVerify[c] = true
		}
	}
	return out, forceVerify, nil
}

// PendingUsage is what a customer's usage in a currency costs that no posting
// took (db.UsageLedger): none unless its account is queued for posting, else
// priced from the event store's totals. Only a store out of reach fails the
// read.
func (s *Service) PendingUsage(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, currency string) (int64, error) {
	if pending, ok := s.known[UsageAccount{Customer: customer, Currency: currency}]; ok {
		return pending, nil
	}
	if _, err := q.GetUsagePosting(ctx, gen.GetUsagePostingParams{MerchantID: merchantID, CustomerID: customer, Currency: currency}); errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	pending, err := s.pendingUsage(ctx, q, merchantID, currency, []uuid.UUID{customer})
	return pending[customer], err
}

// QueueUsage queues, in the transaction of the sync that stores events, the
// posting of each account their priced usage or grace windows count in
// (postsUsage), due when the earliest of them is (postingDue), holding the
// accounts already queued by key share: a posting, which locks its account
// for update, either finished before the store took the usage or waits for
// the sync to commit (its insert is the sync's last step before) and then
// sees it. Those balances (alerts, the collection threshold) are checked
// once it has committed.
func (s *Service) QueueUsage(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, events []eventstore.UsageEvent) error {
	ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))
	now := s.now()
	held, err := s.heldCreditOf(ctx, q, merchantID, events, now)
	if err != nil {
		return err
	}
	due := map[account]time.Time{}
	var accounts []account
	for _, e := range events {
		if !postsUsage(e) {
			continue
		}
		a := account{e.CustomerID.UUID(), e.Currency}
		d := postingDue(e, held[a.customer], now)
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
	if err := queueUsage(ctx, q, merchantID, now, accounts, func(a account) time.Time { return due[a] }); err != nil {
		return err
	}
	changed := make([]UsageAccount, len(accounts))
	for i, a := range accounts {
		changed[i] = UsageAccount{Customer: a.customer, Currency: a.currency}
	}
	if len(changed) == 0 {
		return nil
	}
	return checkAfterCommit(ctx, q, UsageBalancesArgs{MerchantID: merchantID, Accounts: changed, Usage: true})
}

// postingDue is when an event's posting falls due: an hour's grace after its
// pricing period ends, or AllowanceFoldDelay after the window of a credit
// allowance it used ends if that is sooner and the window issues a grant
// (held), so the grant is issued and the window's usage posts against it. A
// window that ended by now (usage synced late) falls due at its end whatever
// the customer's level in it, so its usage posts at that end before a later
// window's grant can pay it.
func postingDue(e eventstore.UsageEvent, held []creditWindow, now time.Time) time.Time {
	due := e.PeriodEndsAt.UTC().Add(UsageInvoiceGrace)
	for _, l := range e.Limits {
		key, ok := strings.CutPrefix(l.Key, eventstore.CreditPrefix)
		if !ok || l.WindowEndsAt == nil || now.Before(*l.WindowEndsAt) &&
			!slices.ContainsFunc(held, func(w creditWindow) bool { return w.key == key && w.window.StartsAt.Equal(l.WindowStartsAt) }) {
			continue
		}
		if end := l.WindowEndsAt.UTC().Add(AllowanceFoldDelay); end.Before(due) {
			due = end
		}
	}
	return due
}

// heldCreditOf are the credit windows open at now events' usage was stamped
// in that issue their customers a grant (heldCredit), by customer: read once
// for every customer, in a constant number of statements, and not at all for
// an ended window (postingDue).
func (s *Service) heldCreditOf(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, events []eventstore.UsageEvent, now time.Time) (map[uuid.UUID][]creditWindow, error) {
	stamped := map[uuid.UUID][]creditWindow{}
	for _, e := range events {
		if !postsUsage(e) {
			continue
		}
		for _, l := range e.Limits {
			if key, ok := strings.CutPrefix(l.Key, eventstore.CreditPrefix); ok && l.WindowEndsAt != nil && now.Before(*l.WindowEndsAt) {
				c := e.CustomerID.UUID()
				stamped[c] = append(stamped[c], creditWindow{key, allowances.Window{StartsAt: l.WindowStartsAt.UTC(), EndsAt: ptr(l.WindowEndsAt.UTC())}})
			}
		}
	}
	if len(stamped) == 0 {
		return nil, nil
	}
	defs, err := allowances.Definitions(ctx, q, merchantID)
	if err != nil {
		return nil, err
	}
	return s.heldCredit(ctx, q, merchantID, defs, stamped, now)
}

// postsUsage reports an event a posting takes: priced usage.
func postsUsage(e eventstore.UsageEvent) bool {
	return len(e.Charges) > 0
}

// queueUsage queues each account's usage for posting, due when due says, in
// accounts' (customer, currency) order. Most accounts are already queued due
// no later: those are only held, by key share, so a posting (which locks the
// row for update) waits for this transaction, and syncs never wait on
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
