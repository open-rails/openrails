package ledger

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// Usage and running charges reach the balance in postings, and are billed on
// the period's usage invoice (internal/modules/invoices/usage): a draft per
// customer and currency, issued an hour's grace after its period ends.
// Until a posting takes them, a customer's balance deducts its pending usage
// (the event store's running totals less the posted positions, priced) and
// what its running charges accrued.
//
// A posting prices each period it takes usage of from the event store's
// running totals: per meter cell and price version, the price of the
// period's total (or, before a cut, of what occurred before it) less the
// price of what posted before, and records the total it took; and each
// running charge from its last posting. It adds both to the draft's
// lines and moves the balance at (usage_posting, usage_invoice:<id>,
// posting), every leg naming the invoice: net of what a period whose price
// fell gives back, the grants first, the rest due on the draft (its
// receivable moved with it); a net fall takes back what the draft has due,
// then is credited as a grant. In a merchant's unit, never owed, a fall first takes back what its
// period forgave, and what the grants cannot take is forgiven.
//
// The posting an hour after a period's end takes the usage of the periods
// that began before that end and the running charges through it, and issues
// the draft. A
// wallet grant's lapse, revocation or refund, an invoice paid from the
// balance and a merchant purge post into the draft first, so grants are spent
// in time order; a threshold, a chargeback, an agreement's end and an
// explicit close issue it early.

const usageInvoiceSourcePrefix = "usage_invoice:"

// zones caches loaded zones by name.
var zones sync.Map

// AccountingZone is the zone the merchant's months close in: its
// accounting.timezone, UTC when it names none or no configuration is bound.
// A configuration it cannot read is an error, never UTC.
func (s *Service) AccountingZone(ctx context.Context) (*time.Location, error) {
	cfg, _, err := merchantconfig.NewStore(s.db).Get(ctx)
	switch {
	case errors.Is(err, merchantconfig.ErrNoSettings):
		return time.UTC, nil
	case err != nil:
		return nil, err
	case cfg.AccountingTimezone == "" || cfg.AccountingTimezone == "UTC":
		return time.UTC, nil
	}
	if z, ok := zones.Load(cfg.AccountingTimezone); ok {
		return z.(*time.Location), nil
	}
	z, err := time.LoadLocation(cfg.AccountingTimezone)
	if err != nil {
		return nil, err
	}
	zones.Store(cfg.AccountingTimezone, z)
	return z, nil
}

// at is the service on a clock stopped at now.
func (s *Service) at(now time.Time) *Service {
	svc := *s
	svc.clock = timeutil.FirstClock(clockwork.NewFakeClockAt(now))
	return &svc
}

// eventStore is the event store usage is read from: the service's, else the
// one bound to q's transaction.
func (s *Service) eventStore(q *gen.Queries) *eventstore.Store {
	if s != nil && s.db != nil {
		if store := s.db.EventStore(); store != nil {
			return store
		}
	}
	return db.EventStoreOf(q)
}

var _ db.UsageLedger = (*Service)(nil)

// PostUsage posts, in q's transaction and at now, what a customer's usage
// and running charges in a currency cost and the balance has not taken: the
// usage that occurred before cut (all of it with a zero cut) and the running
// charges through through (none with a zero through), into the period's
// draft usage invoice. issue posts everything and issues the draft at once
// (a merchant purge).
func (s *Service) PostUsage(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, currency string, cut, through, now time.Time, issue bool) (bool, error) {
	if _, bound := merchant.FromContext(ctx); !bound {
		ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))
	}
	svc := s.WithDatabase(s.db.InTx(q)).at(now)
	if issue {
		invoice, err := svc.billUsageTx(ctx, q, merchantID, customer, currency, instant(now), billForced, nil)
		return invoice != nil, s.reportOverflow(ctx, err)
	}
	moved, err := svc.postUsageTx(ctx, q, merchantID, customer, currency, cut, through)
	return moved, s.reportOverflow(ctx, err)
}

// usageAccount is one customer's usage in a currency while a posting holds
// it: its draft usage invoice, locked, nil while none is open.
type usageAccount struct {
	merchant, customer uuid.UUID
	currency           string
	now                time.Time
	queued             bool
	// checked is when a posting last found nothing to post, the account
	// still queued.
	checked *time.Time
	draft   *gen.BillingInvoice
}

// lockUsage takes the customer's lock and its queued account's (every sync
// that queued the customer's usage committed, its usage in the store, and
// later ones wait), then its draft.
func (s *Service) lockUsage(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, currency string) (*usageAccount, error) {
	a, err := s.lockUsageDraft(ctx, q, merchantID, customer, currency)
	if err != nil {
		return nil, err
	}
	key := gen.LockUsagePostingParams{MerchantID: merchantID, CustomerID: customer, Currency: currency}
	switch row, err := q.LockUsagePosting(ctx, key); {
	case err == nil:
		a.queued, a.checked = true, row.PostCheckedAt
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, err
	}
	return a, nil
}

// lockUsageDraft takes the customer's lock and its draft usage invoice in
// currency, but not the account's posting queue: what bills the draft
// outside a posting (a failed usage charge, in a sync) never waits on the
// syncs that hold the account by key share.
func (s *Service) lockUsageDraft(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, currency string) (*usageAccount, error) {
	a := &usageAccount{merchant: merchantID, customer: customer, currency: currency, now: s.now()}
	// The merchant's configuration is read before the balance moves: a first
	// read loads it on its own connection, which must not wait for this
	// transaction's locks.
	if _, _, err := s.usageBillingConfig(ctx, currency); err != nil {
		return nil, err
	}
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: customer}); err != nil {
		return nil, err
	}
	draft, err := q.LockUsageDraft(ctx, gen.LockUsageDraftParams{MerchantID: merchantID, CustomerID: customer, Currency: currency})
	switch {
	case err == nil:
		a.draft = &draft
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, err
	}
	return a, nil
}

// postUsageTx is the forced cut: under the customer's lock, it first issues
// the drafts whose periods ended by the cut, then posts into the draft the
// usage before cut of the periods that began before the draft's end, and
// the running charges through through. A zero cut takes all usage; a cut
// before now (a grant's lapse) takes the lapse segments before it, in the
// periods that began before it.
func (s *Service) postUsageTx(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, currency string, cut, through time.Time) (bool, error) {
	if _, err := q.GetUsagePosting(ctx, gen.GetUsagePostingParams{MerchantID: merchantID, CustomerID: customer, Currency: currency}); errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	a, err := s.lockUsage(ctx, q, merchantID, customer, currency)
	if err != nil || !a.queued {
		return false, err
	}
	upTo := a.now
	if !cut.IsZero() {
		upTo = earlier(cut, a.now)
	}
	moved, err := s.closeEndedPeriods(ctx, q, a, upTo)
	if err != nil {
		return moved, err
	}
	if !through.IsZero() {
		through = instant(earlier(through, a.now))
	}
	took, err := s.take(ctx, q, a, cut, through)
	if err != nil {
		return moved, err
	}
	return moved || took, s.reschedule(ctx, q, a)
}

// pendingUsage is what a customer's account has that no posting took: its
// usage (the event store's running totals and the posted positions) and its
// running charges not posted through their stop.
type pendingUsage struct {
	usage   *customerUsage
	charges []gen.BillingRunningCharge
}

// pending reads what the account has that no posting took. A store out of
// reach fails the posting, which retries.
func (s *Service) pending(ctx context.Context, q *gen.Queries, a *usageAccount) (pendingUsage, error) {
	usage, err := s.readUsage(ctx, q, a.merchant, a.currency, []uuid.UUID{a.customer}, a.now)
	if err != nil {
		return pendingUsage{}, err
	}
	charges, err := q.ListUnpostedRunningCharges(ctx, gen.ListUnpostedRunningChargesParams{MerchantID: a.merchant, CustomerID: a.customer, Currency: a.currency})
	return pendingUsage{usage: usage[a.customer], charges: charges}, err
}

// earliest is the start of the oldest of it: the pricing period of usage
// not posted, as intake stamped it, else a running charge's last posting or
// a grace window's start, whose period the caller finds.
func (p pendingUsage) earliest() (at time.Time, stored, ok bool) {
	if p.usage != nil {
		at, stored = p.usage.earliest()
		if failed, ok := p.usage.earliestFailed(); ok && (at.IsZero() || failed.Before(at)) {
			at, stored = failed, false
		}
	}
	for _, c := range p.charges {
		if at.IsZero() || c.PostedThroughAt.Before(at) {
			at, stored = c.PostedThroughAt.UTC(), false
		}
	}
	return at, stored, !at.IsZero()
}

// draftPeriod is the open draft's period, or the one a new draft takes: from
// the later of the last issued usage invoice's end and the start of the
// oldest pending usage's pricing period (else fallback's), to the
// end of the pricing period that start falls in, or under usage terms to the
// account's bill date past that start (a moved anchor moves it). ok is false
// with neither.
func (s *Service) draftPeriod(ctx context.Context, q *gen.Queries, a *usageAccount, p pendingUsage, fallback time.Time) (start, end time.Time, ok bool, err error) {
	if a.draft != nil {
		return a.draft.PeriodStartsAt.UTC(), a.draft.PeriodEndsAt.UTC(), true, nil
	}
	at, stored, ok := p.earliest()
	if !ok {
		if fallback.IsZero() {
			return time.Time{}, time.Time{}, false, nil
		}
		at = fallback
	}
	start = at
	if !stored {
		if start, _, err = s.PricingPeriod(ctx, q, a.merchant, a.customer, a.currency, at); err != nil {
			return start, end, false, err
		}
	}
	last, err := lastIssuedUsageEnd(ctx, q, a)
	if err != nil {
		return start, end, false, err
	}
	start = later(start, last)
	if _, end, err = s.PricingPeriod(ctx, q, a.merchant, a.customer, a.currency, start); err != nil {
		return start, end, false, err
	}
	if _, cur, err := s.usageBillingConfig(ctx, a.currency); err != nil {
		return start, end, false, err
	} else if cur != nil {
		row, err := q.GetReceivable(ctx, gen.GetReceivableParams{MerchantID: a.merchant, CustomerID: a.customer, Currency: a.currency})
		switch {
		case err == nil && row.UsageNextBillAt != nil && row.UsageNextBillAt.After(start):
			end = row.UsageNextBillAt.UTC()
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return start, end, false, err
		}
	}
	if !end.After(start) {
		return start, end, false, fmt.Errorf("usage invoice period [%s, %s) is empty", start, end)
	}
	return start, end, true, nil
}

// closeEndedPeriods issues, in turn, each period's invoice whose period ended
// by upTo, as of its end: it posts the usage of the periods that began before
// the period's end and the running charges through it, drawing the grants live
// at that end (a grant lapsing later pays for it), then issues the draft (or
// carries one below the minimum into the next period).
func (s *Service) closeEndedPeriods(ctx context.Context, q *gen.Queries, a *usageAccount, upTo time.Time) (bool, error) {
	moved, _, err := s.closeEnded(ctx, q, a, upTo)
	return moved, err
}

// closeEnded is closeEndedPeriods, and what the account has that no posting
// took as its last read found it when nothing moved since: nil usage when
// it must be read again.
func (s *Service) closeEnded(ctx context.Context, q *gen.Queries, a *usageAccount, upTo time.Time) (bool, pendingUsage, error) {
	moved := false
	var last time.Time
	for {
		p, err := s.pending(ctx, q, a)
		if err != nil {
			return moved, pendingUsage{}, err
		}
		_, end, ok, err := s.draftPeriod(ctx, q, a, p, time.Time{})
		if err != nil || !ok || end.After(upTo) {
			return moved, p, err
		}
		// Each turn takes everything before end: a turn that billed nothing
		// leaves the next one later, or the same one empty.
		if a.draft == nil && end.Equal(last) {
			return moved, p, nil
		}
		last = end
		took, err := s.takePeriod(ctx, q, a, p, end)
		if err != nil {
			return moved, pendingUsage{}, err
		}
		moved = moved || took
		if a.draft == nil {
			continue
		}
		issued, err := s.issueDraft(ctx, q, a, end, billPeriodEnd)
		if err != nil || !issued {
			return moved, pendingUsage{}, err
		}
	}
}

// take posts into the draft the usage before cut of the periods that began
// before the draft's end, and the running charges through through.
func (s *Service) take(ctx context.Context, q *gen.Queries, a *usageAccount, cut, through time.Time) (bool, error) {
	p, err := s.pending(ctx, q, a)
	if err != nil {
		return false, err
	}
	if err := s.reportOverbilled(ctx, q, a, p.usage); err != nil {
		return false, err
	}
	_, end, ok, err := s.draftPeriod(ctx, q, a, p, time.Time{})
	if err != nil || !ok {
		return false, err
	}
	return s.post(ctx, q, a, p, end, cut, through, time.Time{})
}

// takePeriod posts, as of end, the usage of the periods that began before it
// and the running charges through it.
func (s *Service) takePeriod(ctx context.Context, q *gen.Queries, a *usageAccount, p pendingUsage, end time.Time) (bool, error) {
	at := earlier(end, a.now)
	return s.post(ctx, q, a, p, end, time.Time{}, at, at)
}

// post prices and bills what it takes of p: the usage of the periods that
// began before before, before cut (all of it with a zero cut), what the
// grace windows that began before both charge, and the running charges
// through through (none when zero), drawing the grants live just before
// liveAt (zero: the cut, never past now). It opens the draft when it bills
// something and none is open, and records the totals it took and the grace
// windows it charged as the posted positions; the rest stays pending.
func (s *Service) post(ctx context.Context, q *gen.Queries, a *usageAccount, p pendingUsage, before, cut, through, liveAt time.Time) (bool, error) {
	everything := cut.IsZero()
	if horizon := a.now.Add(retention.UsageClockSkew); everything || cut.After(horizon) {
		cut, everything = horizon, true
	}
	cut = instant(cut)
	if liveAt.IsZero() {
		liveAt = cut
	}
	liveAt = earlier(liveAt, a.now)
	r := &posting{cut: cut, liveAt: liveAt, through: through}
	// The draft's period, fixed before anything posts moves.
	var err error
	if r.start, r.end, _, err = s.draftPeriod(ctx, q, a, p, a.now); err != nil {
		return false, err
	}
	u := p.usage
	// A total past int64 prices nothing true: the account's postings fail.
	if err := overflowed(a, u); err != nil {
		return false, err
	}
	// Before a cut a posting takes what occurred before it: history's quarter
	// hours and the raw events of the last.
	var occurred periodTotals
	if !everything {
		if occurred, err = s.usageBefore(ctx, q, a, u, before, cut); err != nil {
			return false, err
		}
	}
	posted, taken := periodTotals{}, periodTotals{}
	ends := map[time.Time]time.Time{}
	for period, lines := range u.total {
		if !period.Before(before) || !everything && !period.Before(cut) || !u.unposted(period) {
			continue
		}
		for k, t := range lines {
			was := u.posted.get(period, k)
			target := *t
			if !everything {
				// What occurred before the cut (of a charged meter, what its
				// allowances leave of the buckets that end by it), never less
				// than what posted.
				o := occurred.get(period, k)
				target.quantity, target.stated = 0, 0
				switch {
				case u.charged[k.meter]:
					target.quantity = min(u.excessBefore(period, k, cut), t.quantity)
					target.stated = proRata(t.stated, target.quantity, t.quantity)
				case o != nil:
					target.quantity, target.stated = min(o.quantity, t.quantity), min(o.stated, t.stated)
				}
				if was != nil {
					target.quantity, target.stated = max(target.quantity, was.quantity), max(target.stated, was.stated)
				}
			}
			taken.set(period, k, target.quantity, target.stated)
			if was != nil {
				posted.set(period, k, was.quantity, was.stated)
			}
		}
		// A period is its start; its end is the account's now.
		if _, ends[period], err = s.PricingPeriod(ctx, q, a.merchant, a.customer, a.currency, period); err != nil {
			return false, err
		}
	}
	if len(ends) > 0 {
		versions, err := loadVersions(ctx, q, a.merchant, u.versionIDs())
		if err != nil {
			return false, err
		}
		if err := r.priceUsage(versions, posted, taken, ends); err != nil {
			return false, err
		}
	}
	// Running charges move first: a balance read no longer counts what the
	// posting takes of them.
	if !through.IsZero() {
		for _, c := range p.charges {
			if err := s.takeRunningCharge(ctx, q, r, c); err != nil {
				return false, err
			}
		}
	}
	r.takeFailed(u, earlier(before, cut))
	moved := false
	if len(r.lines) > 0 || len(r.charges) > 0 || len(r.failed) > 0 {
		if err := s.bill(ctx, q, a, r); err != nil {
			return false, err
		}
		moved = true
	}
	if err := s.recordFailed(ctx, q, a, u, r); err != nil {
		return moved, err
	}
	return moved, s.recordPositions(ctx, q, a, u, taken, ends)
}

// takeFailed lists what each family of grace windows that began before
// before charges beyond what postings charged of it, to record on its root.
func (r *posting) takeFailed(u *customerUsage, before time.Time) {
	for _, f := range u.failedFamilies() {
		if f.unposted > 0 && f.start.Before(before) {
			r.failed = append(r.failed, postedFailure{id: f.root, amount: f.unposted})
		}
	}
}

// failedAmount is what the posting charges of failed usage.
func (r *posting) failedAmount() int64 {
	var out int64
	for _, f := range r.failed {
		out = addSat(out, f.amount)
	}
	return out
}

// recordFailed records what the posting charged of each family on its root,
// in their key order.
func (s *Service) recordFailed(ctx context.Context, q *gen.Queries, a *usageAccount, u *customerUsage, r *posting) error {
	if len(r.failed) == 0 {
		return nil
	}
	arg := gen.SetFailedUsagePositionsParams{MerchantID: a.merchant, CustomerID: a.customer, Currency: a.currency, Now: a.now}
	failed := slices.Clone(r.failed)
	slices.SortFunc(failed, func(x, y postedFailure) int {
		return cmp.Or(strings.Compare(x.id.window, y.id.window), x.id.start.Compare(y.id.start), x.id.end.Compare(y.id.end))
	})
	for _, f := range failed {
		arg.WindowKeys, arg.WindowStartsAts, arg.WindowEndsAts = append(arg.WindowKeys, f.id.window), append(arg.WindowStartsAts, f.id.start), append(arg.WindowEndsAts, f.id.end)
		arg.Chargeds = append(arg.Chargeds, addSat(u.failedPosted[f.id], f.amount))
	}
	s.viewPendingPosted(q, a.merchant, a.customer, a.currency)
	return q.SetFailedUsagePositions(ctx, arg)
}

// reportStore raises usage.store_behind_postings for each period whose
// store totals are below a position written at least UsageReadLag ago (a
// lagging replica is no evidence), and clears it for each period with
// positions and no line below. The posted positions stand either way:
// nothing posts or is credited back until the store passes them.
func (s *Service) reportStore(ctx context.Context, q *gen.Queries, a *usageAccount, u *customerUsage) error {
	if u == nil {
		return nil
	}
	behind := map[time.Time][]behindLine{}
	unsure := map[time.Time]bool{}
	for _, b := range u.behind {
		if a.now.Sub(b.recorded) >= UsageReadLag {
			behind[b.posted.period] = append(behind[b.posted.period], b)
		} else {
			unsure[b.posted.period] = true
		}
	}
	var caughtUp []string
	for period := range u.posted {
		if behind[period] == nil && !unsure[period] {
			caughtUp = append(caughtUp, storeBehindSubject(a, period))
		}
	}
	if len(caughtUp) > 0 {
		if _, err := incidents.Clear(ctx, q, a.merchant, incidents.UsageStoreBehind, caughtUp...); err != nil {
			return err
		}
	}
	periods := slices.SortedFunc(maps.Keys(behind), time.Time.Compare)
	for _, period := range periods {
		slices.SortFunc(behind[period], func(x, y behindLine) int { return compareLineKeys(x.posted.key, y.posted.key) })
		lines := make([]map[string]any, 0, len(behind[period]))
		for _, b := range behind[period] {
			lines = append(lines, map[string]any{"meter": b.posted.key.meter, "cell": b.posted.key.cell, "quantity": b.stored.quantity, "posted_quantity": b.posted.quantity,
				"stated_amount": strconv.FormatInt(b.stored.stated, 10), "posted_stated_amount": strconv.FormatInt(b.posted.stated, 10)})
		}
		customer := billing.CustomerID(a.customer).String()
		raw, err := json.Marshal(map[string]any{"customer_id": customer, "currency": a.currency, "period_starts_at": period.Format(time.RFC3339Nano), "lines": lines})
		if err != nil {
			return err
		}
		action := fmt.Sprintf("The event store's usage total for customer %s in %s, period starting %s, is below what OpenRails already posted on %d lines: "+
			"nothing more posts or is credited for the period until the store's total passes it. Check the store for a restore or lost ingestion.",
			customer, a.currency, period.Format(time.RFC3339), len(lines))
		if _, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: a.merchant, Type: incidents.UsageStoreBehind, Subject: storeBehindSubject(a, period),
			Action: action, Evidence: raw}); err != nil {
			return err
		}
	}
	return nil
}

// reportStraddles raises usage.failed_window_straddles about the account's
// families of grace windows whose left-out windows leave something
// uncharged: the sum, and each left-out window, its span and what it would
// charge beyond the shorter windows it holds.
func (s *Service) reportStraddles(ctx context.Context, q *gen.Queries, a *usageAccount, u *customerUsage) error {
	if u == nil {
		return nil
	}
	var total int64
	var windows []map[string]any
	for _, f := range u.failedFamilies() {
		if f.uncharged == 0 {
			continue
		}
		total = addSat(total, f.uncharged)
		for _, id := range slices.SortedFunc(maps.Keys(f.straddled), compareGraceIDs) {
			windows = append(windows, map[string]any{"window": id.window, "starts_at": id.start.Format(time.RFC3339Nano), "ends_at": id.end.Format(time.RFC3339Nano),
				"would_charge_amount": strconv.FormatInt(f.straddled[id], 10)})
		}
	}
	if total == 0 {
		return nil
	}
	customer := billing.CustomerID(a.customer).String()
	raw, err := json.Marshal(map[string]any{"customer_id": customer, "currency": a.currency, "uncharged_amount": strconv.FormatInt(total, 10), "windows": windows})
	if err != nil {
		return err
	}
	action := fmt.Sprintf("Customer %s's failed usage in %s holds %s micros beyond its grace that %d window(s) a billing policy edit left straddling a window of another length would charge: "+
		"they are left out of the charge rather than risk charging a failure twice. Decide whether to bill it another way.", customer, a.currency, strconv.FormatInt(total, 10), len(windows))
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: a.merchant, Type: incidents.UsageFailedWindowStraddles, Subject: customer + ":" + a.currency,
		Action: action, Evidence: raw})
	return err
}

// reportFinal raises usage.failed_usage_final about each family of the
// account's grace windows that went final with a charge no posting took:
// its span and what it charges beyond what postings charged of it.
func (s *Service) reportFinal(ctx context.Context, q *gen.Queries, a *usageAccount, u *customerUsage) error {
	if u == nil {
		return nil
	}
	customer := billing.CustomerID(a.customer).String()
	for _, f := range u.finalFamilies() {
		starts, ends := f.start.Format(time.RFC3339Nano), f.root.end.Format(time.RFC3339Nano)
		raw, err := json.Marshal(map[string]any{"customer_id": customer, "currency": a.currency, "starts_at": starts, "ends_at": ends,
			"uncharged_amount": strconv.FormatInt(f.unposted, 10), "posted_amount": strconv.FormatInt(f.posted, 10)})
		if err != nil {
			return err
		}
		action := fmt.Sprintf("Customer %s's failed usage in %s, in grace windows from %s to %s, holds %s micros beyond its grace that no posting charged before postings stopped reading the windows whole: "+
			"it is not charged. Find why the account did not post in time, and decide whether to bill it another way.", customer, a.currency, starts, ends, strconv.FormatInt(f.unposted, 10))
		if _, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: a.merchant, Type: incidents.UsageFailedFinal, Subject: customer + ":" + a.currency + ":" + starts,
			Action: action, Evidence: raw}); err != nil {
			return err
		}
	}
	return nil
}

// reportOverbilled raises usage.overbilled for each period with a charged
// line usage that reached its buckets after a posting left owed less than
// posted: what posted, what is owed and what stays overbilled, per line.
// Nothing is credited back: a person refunds it.
func (s *Service) reportOverbilled(ctx context.Context, q *gen.Queries, a *usageAccount, u *customerUsage) error {
	if u == nil || len(u.moved) == 0 {
		return nil
	}
	moved := map[time.Time][]movedLine{}
	for _, m := range u.moved {
		moved[m.line.period] = append(moved[m.line.period], m)
	}
	customer := billing.CustomerID(a.customer).String()
	for _, period := range slices.SortedFunc(maps.Keys(moved), time.Time.Compare) {
		lines := make([]map[string]any, 0, len(moved[period]))
		overbilled := int64(0)
		for _, m := range moved[period] {
			overbilled = addSat(overbilled, m.overbilled)
			lines = append(lines, map[string]any{"meter": m.line.key.meter, "cell": m.line.key.cell, "price_version": m.line.key.version.String(),
				"posted_quantity": strconv.FormatInt(m.posted, 10), "owed_quantity": strconv.FormatInt(m.owed, 10), "overbilled_quantity": strconv.FormatInt(m.overbilled, 10)})
		}
		raw, err := json.Marshal(map[string]any{"customer_id": customer, "currency": a.currency, "period_starts_at": period.Format(time.RFC3339Nano), "lines": lines})
		if err != nil {
			return err
		}
		action := fmt.Sprintf("Customer %s was overbilled for usage in %s, period starting %s: usage that arrived after a posting lowered what %d posted lines owe "+
			"under their allowances with overage charge. %d micro-units stay billed past what is owed (overbilled_quantity per line; the meter's lines not yet "+
			"posted took the rest off). OpenRails never credits it back: refund or credit the customer what the lines list.",
			customer, a.currency, period.Format(time.RFC3339), len(lines), overbilled)
		if _, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: a.merchant, Type: incidents.UsageOverbilled, Subject: storeBehindSubject(a, period),
			Action: action, Evidence: raw}); err != nil {
			return err
		}
	}
	return nil
}

// storeBehindSubject names a store-behind incident: <customer>:<currency>:<period>.
func storeBehindSubject(a *usageAccount, period time.Time) string {
	return billing.CustomerID(a.customer).String() + ":" + a.currency + ":" + period.UTC().Format(time.RFC3339Nano)
}

// usageBefore is what of the account's usage in the periods that began
// before before occurred before cut, from the oldest unposted period on.
func (s *Service) usageBefore(ctx context.Context, q *gen.Queries, a *usageAccount, u *customerUsage, before, cut time.Time) (periodTotals, error) {
	from, ok := u.earliest()
	out := periodTotals{}
	if !ok || !from.Before(before) || !from.Before(cut) {
		return out, nil
	}
	store := s.eventStore(q)
	if store == nil {
		return out, eventstore.Required("usage posting")
	}
	// The raw events of cut's quarter hour are kept EventsKept after they
	// arrived: a cut older than that takes its quarter hour from its start,
	// and the rest of it posts after.
	if bucket := cut.Truncate(eventstore.HistoryBucket); bucket.Before(a.now.Add(-store.EventsKept())) {
		cut = bucket
	}
	rows, err := store.UsageBefore(merchant.WithID(ctx, billing.MerchantID(a.merchant)), billing.CustomerID(a.customer), a.currency, from, cut)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out.add(r.PeriodStartsAt, lineKey{r.Meter, r.Cell, r.PriceID}, r.Quantity, r.Stated)
	}
	return out, nil
}

// recordPositions records, as the posted positions, the totals a posting
// took that moved.
func (s *Service) recordPositions(ctx context.Context, q *gen.Queries, a *usageAccount, u *customerUsage, taken periodTotals, ends map[time.Time]time.Time) error {
	arg := gen.SetUsagePositionsParams{MerchantID: a.merchant, CustomerID: a.customer, Currency: a.currency, Now: a.now}
	periods := make([]time.Time, 0, len(taken))
	for period := range taken {
		periods = append(periods, period)
	}
	slices.SortFunc(periods, func(x, y time.Time) int { return x.Compare(y) })
	for _, period := range periods {
		for _, t := range taken.quantities(period) {
			if was := u.posted.get(period, t.key); was != nil && was.quantity == t.quantity && was.stated == t.stated {
				continue
			}
			arg.PeriodStartsAts, arg.PeriodEndsAts = append(arg.PeriodStartsAts, period), append(arg.PeriodEndsAts, ends[period])
			arg.MeterKeys, arg.Cells, arg.PriceIds = append(arg.MeterKeys, t.key.meter), append(arg.Cells, t.key.cell), append(arg.PriceIds, t.key.version)
			arg.Quantities, arg.Stateds = append(arg.Quantities, t.quantity), append(arg.Stateds, t.stated)
		}
	}
	if len(arg.PeriodStartsAts) == 0 {
		return nil
	}
	s.viewPendingPosted(q, a.merchant, a.customer, a.currency)
	return q.SetUsagePositions(ctx, arg)
}

// reschedule leaves a queued account due an hour's grace after the end of its
// draft's period, or of the period a new draft would take, or of the first
// family of grace windows still open with a charge not posted if that is
// sooner (postingDue). With neither it
// is dequeued only when a check UsageReadLag after the first that found
// nothing finds nothing either: until then it stays queued, marked checked,
// because a store read can miss an insert it acknowledged for a while, and a
// sync that queues the account clears the mark. An account not queued is
// left as it is: a sync may be queueing it. Its read reports the store (reportStore).
func (s *Service) reschedule(ctx context.Context, q *gen.Queries, a *usageAccount) error {
	if !a.queued {
		return nil
	}
	p, err := s.pending(ctx, q, a)
	if err != nil {
		return err
	}
	if err := s.reportStore(ctx, q, a, p.usage); err != nil {
		return err
	}
	if err := s.reportStraddles(ctx, q, a, p.usage); err != nil {
		return err
	}
	if err := s.reportFinal(ctx, q, a, p.usage); err != nil {
		return err
	}
	_, end, ok, err := s.draftPeriod(ctx, q, a, p, time.Time{})
	if err != nil {
		return err
	}
	arg := gen.SetUsagePostingDueParams{Now: a.now, MerchantID: a.merchant, CustomerID: a.customer, Currency: a.currency}
	switch {
	case ok:
		if p.usage != nil {
			for _, f := range p.usage.failedFamilies() {
				if f.unposted > 0 && f.root.end.Before(end) && f.root.end.Add(UsageInvoiceGrace).After(a.now) {
					end = f.root.end
				}
			}
		}
		arg.DueAt = ptr(end.Add(UsageInvoiceGrace))
	case a.checked == nil || a.now.Sub(*a.checked) < UsageReadLag:
		checked := a.now
		if a.checked != nil {
			checked = *a.checked
		}
		arg.DueAt, arg.CheckedAt = ptr(checked.Add(UsageReadLag)), &checked
	}
	return q.SetUsagePostingDue(ctx, arg)
}

// takeRunningCharge moves c's posting to the posting's instant, no later
// than its stop, and lists what that adds. An instant not past its last
// posting leaves it. The row moves before the balance does, so the accrual
// read from it no longer counts what is being posted.
func (s *Service) takeRunningCharge(ctx context.Context, q *gen.Queries, r *posting, c gen.BillingRunningCharge) error {
	end := r.through
	if c.StoppedAt != nil && c.StoppedAt.Before(end) {
		end = c.StoppedAt.UTC()
	}
	if !end.After(c.PostedThroughAt) {
		return nil
	}
	total, err := RunningChargeTotal(c.RatePerHour, c.StartedAt, end)
	if err != nil {
		return err
	}
	amount := total - c.PostedAmount
	if amount < 0 {
		return fmt.Errorf("running charge %s: posting through %s is behind its posted amount", c.ID, end)
	}
	if _, err := q.PostRunningCharge(ctx, gen.PostRunningChargeParams{MerchantID: c.MerchantID, ID: c.ID, Through: end, PostedAmount: total, Now: s.now()}); errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("running charge %s changed under the customer lock", c.ID)
	} else if err != nil {
		return err
	}
	if amount > 0 {
		r.charges = append(r.charges, postedCharge{runningChargeID: c.ID, reference: c.Reference, startsAt: c.PostedThroughAt.UTC(), endsAt: end, amount: amount})
	}
	return nil
}

// posting is what one posting takes, before it is billed: its usage lines
// in period order, each period's net, its running charges and what its grace
// windows charge.
type posting struct {
	// cut bounds the usage taken, liveAt the grants drawn; through is the
	// running charges' instant, zero when none post.
	cut, liveAt, through time.Time
	// start and end are the period of the draft it bills into.
	start, end time.Time
	lines      []postedLine
	periods    []periodNet
	charges    []postedCharge
	failed     []postedFailure
}

// postedFailure is what a posting charges of one family of grace windows,
// recorded on id, its root.
type postedFailure struct {
	id     graceID
	amount int64
}

// periodNet is one period's lines on a posting: lines[first:last], summing
// to amount.
type periodNet struct {
	start       time.Time
	first, last int
	amount      int64
}

// postedLine is what a posting added for one meter cell under one price
// version in a pricing period, and of it what a merchant's unit forgave
// (negative: took back).
type postedLine struct {
	periodStartsAt, periodEndsAt time.Time
	postingLine
	forgiven int64
}

// postedCharge is what a running charge accrued from its last posting to
// endsAt.
type postedCharge struct {
	runningChargeID  uuid.UUID
	reference        string
	startsAt, endsAt time.Time
	amount           int64
}

// priceUsage lists, per period with usage taken, what the price of its
// settled total adds to the price of what posted before: what its earlier
// postings billed, which sum to that price.
func (r *posting) priceUsage(versions priceVersions, posted, taken periodTotals, ends map[time.Time]time.Time) error {
	periods := make([]time.Time, 0, len(ends))
	for p := range ends {
		periods = append(periods, p)
	}
	slices.SortFunc(periods, func(a, b time.Time) int { return a.Compare(b) })
	for _, period := range periods {
		target, err := versions.priceQuantities(taken.quantities(period))
		if err != nil {
			return err
		}
		before, err := versions.priceQuantities(posted.quantities(period))
		if err != nil {
			return err
		}
		lines, amount := postingDelta(target[period], before[period])
		if len(lines) == 0 {
			continue
		}
		net := periodNet{start: period, first: len(r.lines), amount: amount}
		for _, l := range lines {
			r.lines = append(r.lines, postedLine{periodStartsAt: period, periodEndsAt: ends[period], postingLine: l})
		}
		net.last = len(r.lines)
		r.periods = append(r.periods, net)
	}
	return nil
}

// spent is what the posting spends: the periods whose price rose, the
// running charges and failed usage. credited is what it credits: the periods
// whose price fell.
func (r *posting) spent() (spent, credited int64) {
	spent = r.failedAmount()
	for _, p := range r.periods {
		if p.amount > 0 {
			spent = addSat(spent, p.amount)
		} else {
			credited = addSat(credited, -p.amount)
		}
	}
	for _, c := range r.charges {
		spent = addSat(spent, c.amount)
	}
	return spent, credited
}

// forgive shares what a merchant's unit could not take across the periods
// whose price rose, by their amounts, and each period's share across its
// positive lines, to the largest remainder.
func (r *posting) forgive(amount int64) {
	var rose []int
	var weights []int64
	for i, p := range r.periods {
		if p.amount > 0 {
			rose, weights = append(rose, i), append(weights, p.amount)
		}
	}
	for i, part := range largestRemainder(amount, weights) {
		r.shareForgiven(r.periods[rose[i]], part)
	}
}

// settle decides what the posting moves: what it spends and what it credits.
// In a merchant's unit a falling period takes back what it forgave before,
// the rest of the fall is credited, and the rises are spent from the grants and
// that credit, forgiving what neither holds; spendable is what the grants hold,
// forgave each falling period's earlier forgiveness. Elsewhere nothing is
// forgiven.
func (r *posting) settle(unit bool, spendable int64, forgave map[time.Time]int64) (spend, credit int64) {
	spend, credit = r.spent()
	if !unit {
		return spend, credit
	}
	credit -= r.takeBack(forgave)
	forgiven := max(spend-addSat(spendable, credit), 0)
	r.forgive(forgiven)
	return spend - forgiven, credit
}

// takeBack takes back of each period whose price fell what it forgave before,
// at most its fall, from its negative lines; and answers what it took.
func (r *posting) takeBack(forgave map[time.Time]int64) int64 {
	var total int64
	for _, p := range r.periods {
		if p.amount >= 0 {
			continue
		}
		back := min(-p.amount, max(forgave[p.start], 0))
		r.shareForgiven(p, -back)
		total = addSat(total, back)
	}
	return total
}

// shareForgiven shares amount (either sign) across a period's lines of its
// sign, by their amounts, to the largest remainder.
func (r *posting) shareForgiven(p periodNet, amount int64) {
	sign := int64(1)
	if amount < 0 {
		sign = -1
	}
	var idx []int
	var weights []int64
	for i := p.first; i < p.last; i++ {
		if a := r.lines[i].Amount * sign; a > 0 {
			idx, weights = append(idx, i), append(weights, a)
		}
	}
	for i, part := range largestRemainder(amount*sign, weights) {
		r.lines[idx[i]].forgiven += part * sign
	}
}

// bill adds the posting to the draft (opening it when none is) and moves the
// balance, every leg naming the invoice: net of the falls, the grants first and
// the rest owed, split by period and meter, each dated before its period's
// end and when its usage was taken, and by running charges, dated before the
// posting's instant, never before the end of the customer's last issued
// usage invoice; a net fall takes back what the draft has owed, the rest
// credited as a grant. In a merchant's unit, never owed, a period whose price
// fell takes back what it forgave before, what the grants cannot take is
// bought on account up to the customer's line in its policy currency
// (buyOnAccount), and the rest forgiven.
func (s *Service) bill(ctx context.Context, q *gen.Queries, a *usageAccount, r *posting) error {
	if err := s.openDraftFor(ctx, q, a, r.start, r.end); err != nil {
		return err
	}
	invoice := a.draft.ID
	now := a.now
	book := *s
	book.clock = timeutil.FirstClock(clockwork.NewFakeClockAt(now))
	accrued := r.through
	if accrued.IsZero() {
		accrued = r.liveAt
	}
	book.posting = &ledgerPosting{accruedAsOf: accrued, liveAt: r.liveAt, invoice: invoice}
	unit := IsMerchantUnit(a.currency)
	var spendable int64
	var forgave map[time.Time]int64
	var account onAccount
	if unit {
		var err error
		if spendable, err = book.spendableUnits(ctx, q, a.merchant, a.customer, a.currency); err != nil {
			return err
		}
		need, falls := r.spent()
		if falls > 0 {
			if forgave, err = periodForgiveness(ctx, q, a, r); err != nil {
				return err
			}
		}
		// What the wallet cannot pay is bought on account where the
		// customer's policy has a line and a list price for the unit.
		if need > spendable {
			reads, err := s.newLineReads(ctx, q, a.merchant, []uuid.UUID{a.customer})
			if err != nil {
				return err
			}
			if account, err = s.unitOnAccount(ctx, q, reads, a.customer, a.currency); err != nil {
				return err
			}
		}
	}
	spend, credit := r.settle(unit, addSat(spendable, account.units), forgave)
	for _, l := range r.lines {
		var cell *string
		if l.key.cell != "" {
			c := l.key.cell
			cell = &c
		}
		if err := q.AddUsageMeteredLine(ctx, gen.AddUsageMeteredLineParams{MerchantID: a.merchant, ID: uuidutil.NewV7(), InvoiceID: invoice, CustomerID: a.customer,
			Source: meteredSource(l.key.meter), Amount: l.Amount, PriceID: l.key.version, Cell: cell, PeriodStartsAt: l.periodStartsAt, PeriodEndsAt: l.periodEndsAt,
			Quantity: l.Quantity, Forgiven: l.forgiven, Now: now}); err != nil {
			return err
		}
	}
	for _, c := range r.charges {
		if err := q.AddUsageChargeLine(ctx, gen.AddUsageChargeLineParams{MerchantID: a.merchant, ID: uuidutil.NewV7(), InvoiceID: invoice, CustomerID: a.customer,
			Description: c.reference, Amount: c.amount, RunningChargeID: c.runningChargeID, StartsAt: c.startsAt, EndsAt: c.endsAt, Now: now}); err != nil {
			return err
		}
	}
	if failed := r.failedAmount(); failed > 0 {
		if err := q.AddUsageFailedLine(ctx, gen.AddUsageFailedLineParams{MerchantID: a.merchant, ID: uuidutil.NewV7(), InvoiceID: invoice, CustomerID: a.customer,
			Amount: failed, Now: now}); err != nil {
			return err
		}
	}
	coord := Coord{Operation: OpUsagePosting, Source: usageInvoiceSourcePrefix + invoice.String(), SourceID: uuidutil.NewV7().String()}
	net := spend - credit
	if unit && net > spendable {
		if err := book.buyOnAccount(ctx, q, a, account, net-spendable, coord); err != nil {
			return err
		}
	}
	var due int64
	switch {
	case net > 0:
		key := MustIdempotencyKey(coord.Operation, coord.Source, coord.SourceID)
		spent, owed, applied, err := book.spendBalanceThenOwedTx(ctx, q, billing.CustomerID(a.customer), a.customer.String(), a.currency, key, net)
		if err != nil {
			return err
		}
		if spent > 0 && !applied {
			return fmt.Errorf("usage invoice %s: the wallet already held posting %s", invoice, coord.SourceID)
		}
		due = owed
	case net < 0:
		// A fall takes back first what the draft still has due, then gives
		// the rest back: in a unit as a grant; in a real currency, which no
		// wallet holds, off the customer's issued invoices, or refunded.
		due = -min(-net, usage.Due(*a.draft))
		if rest := -net + due; rest > 0 {
			if unit {
				if err := s.creditFall(ctx, q, a, coord, rest); err != nil {
					return err
				}
			} else {
				if err := s.creditBack(ctx, q, a, coord, rest); err != nil {
					return err
				}
				net += rest
			}
		}
	}
	draft, err := usage.AddDraftAmounts(ctx, s.db.InTx(q), a.merchant, invoice, net, due, now)
	if err != nil {
		return err
	}
	a.draft = &draft
	if due > 0 {
		return s.queueUsageBilling(ctx, q, a.customer, a.currency)
	}
	return nil
}

func meteredSource(meter string) string { return "metered:" + meter }

// failedUsageSource is the usage invoice line of what failed usage held
// beyond its grace windows.
const failedUsageSource = "failed_usage"

// lastIssuedUsageEnd is where the account's last issued usage invoice ends;
// zero with none issued.
func lastIssuedUsageEnd(ctx context.Context, q *gen.Queries, a *usageAccount) (time.Time, error) {
	end, err := q.LatestIssuedUsageInvoiceEnd(ctx, gen.LatestIssuedUsageInvoiceEndParams{MerchantID: a.merchant, CustomerID: a.customer, Currency: a.currency})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, nil
	}
	return end.UTC(), err
}

// openDraft opens the account's draft when none is, for the period a new
// draft takes.
func (s *Service) openDraft(ctx context.Context, q *gen.Queries, a *usageAccount) error {
	if a.draft != nil {
		return nil
	}
	p, err := s.pending(ctx, q, a)
	if err != nil {
		return err
	}
	start, end, _, err := s.draftPeriod(ctx, q, a, p, a.now)
	if err != nil {
		return err
	}
	return s.openDraftFor(ctx, q, a, start, end)
}

// openDraftFor opens the account's draft for [start, end) when none is,
// collected as usageCollectionMethod says.
func (s *Service) openDraftFor(ctx context.Context, q *gen.Queries, a *usageAccount, start, end time.Time) error {
	if a.draft != nil {
		return nil
	}
	method, err := s.usageCollectionMethod(ctx, q, a)
	if err != nil {
		return err
	}
	draft, err := usage.CreateDraft(ctx, s.db.InTx(q), a.merchant, a.customer, a.currency, start, end, method, a.now)
	if err != nil {
		return err
	}
	a.draft, a.queued, a.checked = &draft, true, nil
	// Due at its period's end and grace, or earlier: a due an earlier
	// period's pending usage set never moves later.
	return q.QueueUsagePosting(ctx, gen.QueueUsagePostingParams{MerchantID: a.merchant, Now: a.now,
		CustomerIds: []uuid.UUID{a.customer}, Currencies: []string{a.currency}, DueAts: []time.Time{end.Add(UsageInvoiceGrace)}})
}

// periodForgiveness is what the usage invoices of each period whose price
// fell forgave of it, net.
func periodForgiveness(ctx context.Context, q *gen.Queries, a *usageAccount, r *posting) (map[time.Time]int64, error) {
	var periods []time.Time
	for _, p := range r.periods {
		if p.amount < 0 {
			periods = append(periods, p.start)
		}
	}
	rows, err := q.SumUsagePeriodForgiveness(ctx, gen.SumUsagePeriodForgivenessParams{MerchantID: a.merchant, CustomerID: a.customer, Currency: a.currency, Periods: periods})
	if err != nil {
		return nil, err
	}
	out := make(map[time.Time]int64, len(rows))
	for _, row := range rows {
		out[row.PeriodStartsAt.UTC()] = row.Forgiven
	}
	return out, nil
}

// creditFall credits what a posting's falls gave back beyond what the draft
// owed, as a grant that never lapses, naming the invoice.
func (s *Service) creditFall(ctx context.Context, q *gen.Queries, a *usageAccount, coord Coord, amount int64) error {
	// The revenue it takes back is the grant's, worth its units at face.
	invoice := a.draft.ID
	if _, err := NewBook(q, a.merchant, func() time.Time { return a.now }).GiveBack(ctx, a.customer, a.currency, amount, coord, coord.SourceID, &invoice); err != nil {
		return fmt.Errorf("usage invoice %s: give the usage back: %w", invoice, err)
	}
	return db.MarkBalanceChanged(ctx, q, a.merchant, a.customer, a.currency)
}

// periodTotals are a customer's usage by period, meter cell and price
// version: the store's running totals, or the posted positions.
type periodTotals map[time.Time]map[lineKey]*periodQuantity

func (p periodTotals) add(period time.Time, k lineKey, quantity, stated int64) {
	q := p.get(period, k)
	if q == nil {
		p.set(period, k, quantity, stated)
		return
	}
	q.quantity, q.stated = addSat(q.quantity, quantity), addSat(q.stated, stated)
}

func (p periodTotals) set(period time.Time, k lineKey, quantity, stated int64) {
	if p[period] == nil {
		p[period] = map[lineKey]*periodQuantity{}
	}
	p[period][k] = &periodQuantity{period: period, key: k, quantity: quantity, stated: stated}
}

func (p periodTotals) get(period time.Time, k lineKey) *periodQuantity {
	return p[period][k]
}

// quantities are one period's totals, in line order.
func (p periodTotals) quantities(period time.Time) []periodQuantity {
	out := make([]periodQuantity, 0, len(p[period]))
	for _, q := range p[period] {
		out = append(out, *q)
	}
	slices.SortFunc(out, func(a, b periodQuantity) int { return compareLineKeys(a.key, b.key) })
	return out
}

// postingDelta is what a period's price adds to the price of what posted
// before, line by line, and in all.
func postingDelta(target, posted map[lineKey]*postingLine) ([]postingLine, int64) {
	keys := make([]lineKey, 0, len(target)+len(posted))
	for k := range target {
		keys = append(keys, k)
	}
	for k := range posted {
		if _, ok := target[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, compareLineKeys)
	var out []postingLine
	var total int64
	for _, k := range keys {
		var t, p postingLine
		if v := target[k]; v != nil {
			t = *v
		}
		if v := posted[k]; v != nil {
			p = *v
		}
		d := postingLine{key: k, Quantity: t.Quantity - p.Quantity, Stated: t.Stated - p.Stated, Amount: t.Amount - p.Amount}
		if d == (postingLine{key: k}) {
			continue
		}
		total = addSat(total, d.Amount)
		out = append(out, d)
	}
	return out, total
}

// PostDueUsage closes, in its own transaction, a customer's usage periods in
// a currency that ended an hour's grace (UsageInvoiceGrace) before now, so
// late usage dated in them still makes their invoice: grants that lapsed
// expire first, each once what came before its lapse posted; then each
// ended period's usage and running charges post and its invoice is issued.
// Then the families of grace windows that ended an hour's grace before now
// post into the draft (postEndedFamilies).
func (s *Service) PostDueUsage(ctx context.Context, customer uuid.UUID, currency string, now time.Time) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	var posted bool
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		svc, q := s.WithDatabase(s.db.NewWithPgxTx(tx)).at(now), gen.New(tx)
		if _, err := svc.walletGrants(q, mid.UUID()).ExpireLapsedBy(ctx, customer, currency, now); err != nil {
			return err
		}
		a, err := svc.lockUsage(ctx, q, mid.UUID(), customer, currency)
		if err != nil || !a.queued {
			return err
		}
		var p pendingUsage
		if posted, p, err = svc.closeEnded(ctx, q, a, a.now.Add(-UsageInvoiceGrace)); err != nil {
			return err
		}
		took, err := svc.postEndedFamilies(ctx, q, a, p)
		if err != nil {
			return err
		}
		posted = posted || took
		return svc.reschedule(ctx, q, a)
	})
	return posted, s.reportOverflow(ctx, err)
}

// postEndedFamilies posts into the draft, as of now, what each family of
// grace windows whose windows all ended an hour's grace before now charges
// that postings have not: its failures are in, and it must post before the
// read range passes its start, however long its period runs. The account's
// other usage waits for its period's end. p is what the account has that no
// posting took, read again when its usage is nil.
func (s *Service) postEndedFamilies(ctx context.Context, q *gen.Queries, a *usageAccount, p pendingUsage) (bool, error) {
	var err error
	if p.usage == nil {
		if p, err = s.pending(ctx, q, a); err != nil {
			return false, err
		}
	}
	ended := a.now.Add(-UsageInvoiceGrace)
	var due []failedFamily
	for _, f := range p.usage.failedFamilies() {
		if f.unposted > 0 && !f.root.end.After(ended) {
			due = append(due, f)
		}
	}
	if len(due) == 0 {
		return false, nil
	}
	r := &posting{cut: instant(a.now), liveAt: a.now}
	if r.start, r.end, _, err = s.draftPeriod(ctx, q, a, p, a.now); err != nil {
		return false, err
	}
	for _, f := range due {
		if f.start.Before(r.end) {
			r.failed = append(r.failed, postedFailure{id: f.root, amount: f.unposted})
		}
	}
	if len(r.failed) == 0 {
		return false, nil
	}
	if err := s.bill(ctx, q, a, r); err != nil {
		return false, err
	}
	return true, s.recordFailed(ctx, q, a, p.usage, r)
}

// How a draft is issued: at its period's end (carried into the next period
// while its due is below the minimum invoice), early on a threshold (left a
// draft below it), or forced whatever its due.
type billMode int

const (
	billPeriodEnd billMode = iota
	billEarly
	billForced
)

// BillUsageNow posts, in its own transaction, everything a customer's usage
// and running charges in a currency cost through now, and issues the draft
// at once: before the customer's agreement ends. Nil when nothing was billed.
func (s *Service) BillUsageNow(ctx context.Context, customer uuid.UUID, currency string, now time.Time) (*gen.BillingInvoice, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var out *gen.BillingInvoice
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = s.WithDatabase(s.db.NewWithPgxTx(tx)).at(now).billUsageTx(ctx, gen.New(tx), mid.UUID(), customer, currency, instant(now), billForced, nil)
		return err
	})
	return out, s.reportOverflow(ctx, err)
}

// billUsageTx posts everything a customer's usage in a currency cost and its
// running charges through end (no later than now), lets also add to the
// draft (a chargeback's line), then issues the draft with its period ending
// at end. Grants that lapsed by now expire first. Nil when no draft was open
// or mode left it a draft.
func (s *Service) billUsageTx(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, currency string, end time.Time, mode billMode,
	also func(a *usageAccount) error) (*gen.BillingInvoice, error) {
	if _, err := s.walletGrants(q, merchantID).ExpireLapsedBy(ctx, customer, currency, s.now()); err != nil {
		return nil, err
	}
	a, err := s.lockUsage(ctx, q, merchantID, customer, currency)
	if err != nil {
		return nil, err
	}
	if a.queued {
		if _, err := s.closeEndedPeriods(ctx, q, a, a.now); err != nil {
			return nil, err
		}
		if _, err := s.take(ctx, q, a, time.Time{}, earlier(end, a.now)); err != nil {
			return nil, err
		}
	}
	if also != nil {
		if err := also(a); err != nil {
			return nil, err
		}
	}
	if a.draft == nil {
		return nil, nil
	}
	// The period ends at end, never past the draft's own end nor at its start.
	end = later(earlier(end, a.draft.PeriodEndsAt.UTC()), a.draft.PeriodStartsAt.Add(time.Microsecond))
	draft := a.draft
	issued, err := s.issueDraft(ctx, q, a, end, mode)
	if err != nil {
		return nil, err
	}
	if err := s.reschedule(ctx, q, a); err != nil {
		return nil, err
	}
	if !issued {
		return nil, nil
	}
	invoice, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: merchantID, ID: draft.ID})
	return &invoice, err
}

// issueDraft issues the account's draft with its period ending at end, due
// after the customer's net terms and collected as its invoice profile says;
// false when mode keeps it a draft: below the minimum invoice at its period's
// end it carries into the next period, and early it stays as it is.
func (s *Service) issueDraft(ctx context.Context, q *gen.Queries, a *usageAccount, end time.Time, mode billMode) (bool, error) {
	draft := *a.draft
	due := usage.Due(draft)
	if mode != billForced {
		// A period that cost nothing bills nothing: its draft carries, as one
		// whose due is below the minimum invoice does.
		carry := draft.Total == 0
		if !carry && due > 0 {
			minimum, err := s.minimumInvoice(ctx, q, a)
			if err != nil {
				return false, err
			}
			carry = due < minimum
		}
		if carry {
			if mode == billEarly {
				return false, nil
			}
			_, next, err := s.PricingPeriod(ctx, q, a.merchant, a.customer, a.currency, end)
			if err != nil {
				return false, err
			}
			if !next.After(end) {
				return false, fmt.Errorf("usage invoice %s: the period after %s is empty", draft.ID, end)
			}
			if err := q.ExtendUsageDraft(ctx, gen.ExtendUsageDraftParams{MerchantID: a.merchant, ID: draft.ID, PeriodEndsAt: next, Now: a.now}); err != nil {
				return false, err
			}
			ends := next
			a.draft.PeriodEndsAt, a.draft.DueAt = &ends, &ends
			return false, nil
		}
	}
	method, err := s.usageCollectionMethod(ctx, q, a)
	if err != nil {
		return false, err
	}
	terms := usage.Terms{PeriodEnd: end, DueAt: a.now, CollectionMethod: method}
	profiles, err := InvoiceProfilesTx(ctx, q, a.merchant, []uuid.UUID{a.customer})
	if err != nil {
		return false, err
	}
	if profile := profiles[a.customer]; profile != nil {
		if profile.NetTermsDays > 0 {
			terms.DueAt = a.now.Add(time.Duration(profile.NetTermsDays) * 24 * time.Hour)
		}
		terms.PONumber, terms.Memo, terms.Tax, terms.BillingContacts = nilIfEmpty(profile.PONumber), nilIfEmpty(profile.Memo), profile.Tax, profile.BillingContacts
	}
	invoice, err := usage.Issue(ctx, s.db.InTx(q), draft, terms, a.now)
	if err != nil {
		return false, err
	}
	a.draft = nil
	if due <= 0 {
		return true, nil
	}
	data, err := json.Marshal(billing.NotificationData{InvoiceID: billing.InvoiceID(invoice.ID), AmountDue: &due, Currency: catalog.Currency(a.currency), DueAt: &terms.DueAt,
		CollectionMethod: billing.InvoiceCollectionMethod(terms.CollectionMethod)})
	if err != nil {
		return false, err
	}
	if _, err := billingfact.Record(ctx, q, billingfact.Fact{
		ID:         uuidutil.DerivedV7(uuidutil.TimeOf(invoice.ID), uuidutil.DeterministicNamespace, uuidutil.Name("order_due", a.merchant.String(), invoice.ID.String())),
		MerchantID: a.merchant, CustomerID: a.customer,
		EventType: string(models.NotificationInvoiceDue), Data: data, CreatedAt: a.now,
	}); err != nil {
		return false, fmt.Errorf("invoice due notification: %w", err)
	}
	return true, nil
}

// UsageTermCurrencies are the currencies the merchant's usage terms cover:
// only their usage invoices are ever charged automatically.
func (s *Service) UsageTermCurrencies(ctx context.Context) ([]string, error) {
	cfg, _, err := s.usageBillingConfig(ctx, "")
	if err != nil || cfg == nil {
		return nil, err
	}
	out := make([]string, 0, len(cfg.Currencies))
	for _, c := range cfg.Currencies {
		out = append(out, string(c.Currency))
	}
	return out, nil
}

// usageCollectionMethod is how the account's usage invoice is collected: as
// the customer's invoice profile says (charged automatically by default)
// under the merchant's usage terms in its currency; without them nothing is
// charged, and funding or a remittance pays what the balance did not.
func (s *Service) usageCollectionMethod(ctx context.Context, q *gen.Queries, a *usageAccount) (string, error) {
	_, cur, err := s.usageBillingConfig(ctx, a.currency)
	if err != nil || cur == nil {
		return CollectionSendInvoice, err
	}
	profiles, err := InvoiceProfilesTx(ctx, q, a.merchant, []uuid.UUID{a.customer})
	if err != nil {
		return "", err
	}
	if profile := profiles[a.customer]; profile != nil {
		if m, err := normalizeCollectionMethod(profile.CollectionMethod); err == nil {
			return m, nil
		}
	}
	return CollectionChargeAutomatically, nil
}

// minimumInvoice is the least a usage invoice of the account bills: its own,
// else the merchant's usage terms' in the currency, else none.
func (s *Service) minimumInvoice(ctx context.Context, q *gen.Queries, a *usageAccount) (int64, error) {
	_, cur, err := s.usageBillingConfig(ctx, a.currency)
	if err != nil {
		return 0, err
	}
	row, err := q.GetReceivable(ctx, gen.GetReceivableParams{MerchantID: a.merchant, CustomerID: a.customer, Currency: a.currency})
	if errors.Is(err, pgx.ErrNoRows) {
		return usageMinimumInvoice(gen.BillingReceivable{}, cur), nil
	}
	if err != nil {
		return 0, err
	}
	return usageMinimumInvoice(row, cur), nil
}

// FinalizeUsage closes [from, to) for one customer and currency at now, the
// caller's clock: its usage and running charges post through its end, and
// the period's draft is issued with its period ending at to, due after the
// customer's net terms. A second close of the same window answers the first
// invoice. Nil when nothing was billed.
func (s *Service) FinalizeUsage(ctx context.Context, customer billing.CustomerID, currency string, from, to, now time.Time) (*gen.BillingInvoice, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("ledger service not initialized")
	}
	if customer.IsZero() {
		return nil, fmt.Errorf("customer required")
	}
	if !to.After(from) {
		return nil, fmt.Errorf("invalid period: to must be after from")
	}
	cur := normalizeCurrency(currency)
	if err := RequireBillingCurrency(cur); err != nil {
		return nil, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		return ensureCustomer(ctx, s.db.Gen(ctx), mid.UUID(), customer.UUID())
	}); err != nil {
		return nil, err
	}
	var out *gen.BillingInvoice
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		// Concurrent closes and money writes serialize on the customer.
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: customer.UUID()}); err != nil {
			return fmt.Errorf("lock usage customer: %w", err)
		}
		existing, err := q.GetUsageInvoiceOfWindow(ctx, gen.GetUsageInvoiceOfWindowParams{MerchantID: mid.UUID(), CustomerID: customer.UUID(), Currency: cur,
			PeriodEndsAt: to.UTC(), WindowStartsAt: from.UTC()})
		if err == nil {
			out = &existing
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		out, err = s.WithDatabase(s.db.NewWithPgxTx(tx)).at(now).billUsageTx(ctx, q, mid.UUID(), customer.UUID(), cur, to.UTC(), billForced, nil)
		return err
	})
	return out, s.reportOverflow(ctx, err)
}

// billReopened bills what a chargeback reopened on a usage invoice of its
// own (reopens_payment_id), its one chargeback line, issued at once whatever
// its minimum: the period's draft and its usage are left as they are.
func billReopened(ctx context.Context, d *db.DB, merchantID, customerID uuid.UUID, currency string, amount int64, chargeback uuid.UUID, now time.Time) error {
	svc := NewService(d, nil).at(now)
	q := d.Gen(ctx)
	a, err := svc.lockUsageDraft(ctx, q, merchantID, customerID, currency)
	if err != nil {
		return err
	}
	method, err := svc.usageCollectionMethod(ctx, q, a)
	if err != nil {
		return err
	}
	claim, err := usage.CreateReopened(ctx, d, merchantID, customerID, currency, chargeback, method, a.now)
	if err != nil {
		return err
	}
	if err := q.AddUsageChargebackLine(ctx, gen.AddUsageChargebackLineParams{MerchantID: merchantID, ID: uuidutil.NewV7(), InvoiceID: claim.ID, CustomerID: customerID,
		Amount: amount, Now: a.now}); err != nil {
		return err
	}
	if claim, err = usage.AddDraftAmounts(ctx, d, merchantID, claim.ID, amount, amount, a.now); err != nil {
		return err
	}
	draft := a.draft
	a.draft = &claim
	_, err = svc.issueDraft(ctx, q, a, claim.PeriodEndsAt.UTC(), billForced)
	a.draft = draft
	return reportOverflowOf(ctx, q, err)
}
