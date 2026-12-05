package ledger

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
)

// A credit allowance issues its grants lazily (allowances/credit.go): a
// window's grant is written when the customer itself reads its wallet or
// spends from it in the window, or when a posting reaches usage stamped in
// it. Nothing sweeps customers; a window nobody used issues nothing. Views,
// gates and staff or host reads write nothing: they count what the windows
// owe, less what an ended window's grants hold beyond its usage
// (allowanceCredit). A posting falls due when a stamped window that
// issues a grant ends (heldCredit), so a gate-only customer's window posts
// against its own grant within minutes; one holding no level in it posts
// with its pricing period, unless its usage synced after it ended: then at
// once, at its end, so a later window's grant never pays it.

// creditDefs are defs' credit allowances in unit.
func creditDefs(defs []allowances.Definition, unit string) []allowances.Definition {
	var out []allowances.Definition
	for _, d := range defs {
		if d.Credit() && strings.EqualFold(d.Currency, unit) {
			out = append(out, d)
		}
	}
	return out
}

// creditGrant is a grant a credit allowance issued, as read back.
type creditGrant struct {
	window    allowances.Window
	issued    int64
	remaining int64
	expired   int64
}

// creditGrants are what credit allowances issued each customer, by
// allowance key, in window order.
type creditGrants map[uuid.UUID]map[string][]creditGrant

// readCreditGrants reads the grants the customers' credit allowances in unit
// issued for windows starting at or after from.
func readCreditGrants(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, unit string, from time.Time) (creditGrants, error) {
	rows, err := q.ListAllowanceWalletGrants(ctx, gen.ListAllowanceWalletGrantsParams{MerchantID: merchantID, CustomerIds: customers, Currency: unit, StartsFrom: from})
	if err != nil {
		return nil, err
	}
	out := creditGrants{}
	for _, r := range rows {
		if r.SourceID == nil {
			continue
		}
		rest, ok := strings.CutPrefix(*r.SourceID, allowances.CreditSource+":")
		key, _, found := strings.Cut(rest, ":")
		if !ok || !found {
			continue
		}
		g := creditGrant{window: allowances.Window{StartsAt: r.EffectiveAt.UTC()}, issued: r.Amount, remaining: r.Remaining, expired: r.Expired}
		if r.ExpiresAt != nil {
			end := r.ExpiresAt.UTC()
			g.window.EndsAt = &end
		}
		if out[r.CustomerID] == nil {
			out[r.CustomerID] = map[string][]creditGrant{}
		}
		out[r.CustomerID][key] = append(out[r.CustomerID][key], g)
	}
	return out, nil
}

// inWindow are the grants issued for the window starting at start.
func inWindow(grants []creditGrant, start time.Time) []creditGrant {
	var out []creditGrant
	for _, g := range grants {
		if g.window.StartsAt.Equal(start) {
			out = append(out, g)
		}
	}
	return out
}

// issuedLevel is what a window's grants issued.
func issuedLevel(grants []creditGrant) int64 {
	var n int64
	for _, g := range grants {
		n = satAdd(n, g.issued)
	}
	return n
}

// creditLookback is how far back a customer's credit stamps are read: as
// long as the store keeps one.
const creditLookback = eventstore.CreditRowsKept

// creditBook is what a unit's credit allowances have issued a set of
// customers and what decides what they owe, read once: the allowances, the
// customers' readers and anchors, the grants of the windows from from (the
// window now falls in, with back the one before, and every stamped window),
// the allowances' versions and the customers' levels over time. Views and
// the issuer read it alike.
type creditBook struct {
	defs     []allowances.Definition
	readers  map[uuid.UUID]allowances.Customer
	anchors  map[uuid.UUID]map[string]allowances.Anchors
	from     time.Time
	grants   creditGrants
	versions map[string][]allowances.Version
	history  map[uuid.UUID]allowances.History
	now      time.Time
}

// readCredit reads the credit book of the customers in unit at now: defs
// are the unit's credit allowances, stamps the windows the customers' usage
// was stamped in, by customer and allowance; with back the window before the
// current one is read too.
func (s *Service) readCredit(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, defs []allowances.Definition, customers []uuid.UUID, unit string, now time.Time,
	stamps map[uuid.UUID]map[string][]time.Time, back bool) (*creditBook, error) {
	b := &creditBook{defs: defs, anchors: map[uuid.UUID]map[string]allowances.Anchors{}, from: now, now: now}
	var err error
	if b.readers, err = s.allowanceReaders(ctx, q, merchantID, customers, defs, now); err != nil {
		return nil, err
	}
	for _, c := range customers {
		b.anchors[c] = map[string]allowances.Anchors{}
		for _, d := range defs {
			a := b.readers[c].Anchors(ctx, d)
			b.anchors[c][d.Key] = a
			w, err := allowances.CreditWindow(d, a, now)
			if err != nil {
				return nil, err
			}
			if back && !allowances.Never(d.UsagePeriod) {
				if w, err = allowances.CreditWindow(d, a, w.StartsAt.Add(-time.Microsecond)); err != nil {
					return nil, err
				}
			}
			b.from = earlier(b.from, w.StartsAt)
			for _, at := range stamps[c][d.Key] {
				b.from = earlier(b.from, at)
			}
		}
	}
	if b.grants, err = readCreditGrants(ctx, q, merchantID, customers, unit, b.from); err != nil {
		return nil, err
	}
	keys := make([]string, len(defs))
	for i, d := range defs {
		keys[i] = d.Key
	}
	if b.versions, err = allowances.LoadVersions(ctx, q, merchantID, keys); err != nil {
		return nil, err
	}
	if b.history, err = s.levelHistory(ctx, q, merchantID, customers, b.from); err != nil {
		return nil, err
	}
	return b, nil
}

// current is the window of d now falls in for customer c.
func (b *creditBook) current(c uuid.UUID, d allowances.Definition) (allowances.Window, error) {
	return allowances.CreditWindow(d, b.anchors[c][d.Key], b.now)
}

// level is d at the most the customer's levels gave it in w so far.
func (b *creditBook) level(c uuid.UUID, d allowances.Definition, w allowances.Window) allowances.Definition {
	return b.readers[c].CreditLevel(d, b.versions[d.Key], b.history[c], w, b.now)
}

// IssueAllowanceCredit issues, in q's transaction at now, the grants the
// customer's credit allowances in unit owe it: for each window its usage in
// the unit was stamped in, and with current the window now falls in (the
// customer's own read, or a spend). A window's grant holds the most the
// customer's levels gave it at any instant of the window so far, less what
// it issued before. Windows issue in start order, the usage before each
// posting first (Book.settleBefore), so a window's grants pay only for usage
// from its start. A stamped window that has ended posts its usage at its
// end (settles), after every window that began before that end issued
// (another allowance in the unit pays it too), so usage that reached it late
// draws only what was live in it, never a later window's grant; every
// posting issues first, so none takes that usage at a later instant.
//
// It looks at the usage account unlocked first: one not queued has nothing
// stamped to issue, so without current it takes no lock. Otherwise it takes
// the units lock when a unit's first grant may follow, then the customer's
// and its usage account's (Service.lockUsage), and reads the event store's
// stamps under them. idle reports an account found not queued: nothing was
// pending, so the transaction posts none of its usage, and what a sync
// stores meanwhile (it holds no lock on an account not queued) waits for the
// next posting, which issues first.
func (s *Service) IssueAllowanceCredit(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, unit string, now time.Time, current bool) (idle bool, err error) {
	if _, bound := merchant.FromContext(ctx); !bound {
		ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))
	}
	now = now.UTC().Truncate(time.Microsecond)
	defs, err := allowances.Definitions(ctx, q, merchantID)
	if err != nil {
		return false, err
	}
	defs = creditDefs(defs, unit)
	if len(defs) == 0 {
		return false, nil
	}
	if !current {
		switch _, err := q.GetUsagePosting(ctx, gen.GetUsagePostingParams{MerchantID: merchantID, CustomerID: customer, Currency: unit}); {
		case errors.Is(err, pgx.ErrNoRows):
			return true, nil
		case err != nil:
			return false, err
		}
	}
	svc := s.WithDatabase(s.db.InTx(q)).at(now)
	book := NewBook(q, merchantID, func() time.Time { return now })
	if _, err := book.UnitScale(ctx, unit); err != nil {
		return false, err
	}
	// The account's stamps are read under its lock, as a posting reads its
	// usage: every sync that stored usage of it has committed, and later ones
	// wait. Stamped usage not yet posted queues the account, and every
	// posting issues first, so an account not queued has no window left to
	// issue. A customer with no row holds nothing yet.
	a, err := svc.lockUsage(ctx, q, merchantID, customer, unit)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	queued, due := a.queued, a.due
	if !queued && !current {
		return true, nil
	}
	kept := now.Add(-creditLookback)
	stamps := map[string][]time.Time{}
	if store := svc.eventStore(q); store != nil && queued {
		rows, err := store.CreditUsage(ctx, []billing.CustomerID{billing.CustomerID(customer)}, kept)
		if err != nil {
			return false, err
		}
		for _, r := range rows {
			if r.Units > 0 {
				stamps[r.Key] = append(stamps[r.Key], r.StartsAt)
			}
		}
	}
	if !current && len(stamps) == 0 {
		return false, nil
	}
	b, err := svc.readCredit(ctx, q, merchantID, defs, []uuid.UUID{customer}, unit, now, map[uuid.UUID]map[string][]time.Time{customer: stamps}, false)
	if err != nil {
		return false, err
	}
	// What each allowance owes: its stamped windows, and the current one;
	// and the stamped windows that have ended.
	type owed struct {
		def    allowances.Definition
		window allowances.Window
	}
	var dues, ended []owed
	for _, d := range b.defs {
		used, err := allowances.CreditUsed(d, b.anchors[customer][d.Key], stamps[d.Key])
		if err != nil {
			return false, err
		}
		for _, w := range used {
			// A window before the stamps kept was settled when they were.
			if w.EndsAt != nil && w.EndsAt.Before(kept) {
				continue
			}
			dues = append(dues, owed{d, w})
			if w.EndsAt != nil && !w.EndsAt.After(now) {
				ended = append(ended, owed{d, w})
			}
		}
		if current {
			w, err := b.current(customer, d)
			if err != nil {
				return false, err
			}
			if !slices.ContainsFunc(used, func(u allowances.Window) bool { return u.StartsAt.Equal(w.StartsAt) }) {
				dues = append(dues, owed{d, w})
			}
		}
	}
	slices.SortStableFunc(dues, func(a, b owed) int { return a.window.StartsAt.Compare(b.window.StartsAt) })
	slices.SortStableFunc(ended, func(a, b owed) int { return a.window.EndsAt.Compare(*b.window.EndsAt) })
	// The usage before an instant posts once per issue: before a window's
	// first grant (its grants pay for none of it), and at a stamped window's
	// end. An idle account posts nothing; the grants that lapsed by then
	// still expire, so the next window's grant never stands beside them.
	settled := map[time.Time]bool{}
	settleBefore := func(at time.Time) error {
		if settled[at] {
			return nil
		}
		settled[at] = true
		if err := book.settleBefore(ctx, customer, unit, at, queued); err != nil {
			return err
		}
		b.grants, err = readCreditGrants(ctx, q, merchantID, []uuid.UUID{customer}, unit, b.from)
		return err
	}
	// An ended window's usage posts at its end, before anything posts it
	// later: while its grant has credit left (its fold delay, before it
	// lapses), and once its account fell due by its end (usage reached it
	// late). Every posting first comes here (Book.ExpireLapsedBy), so none
	// takes that usage at a later instant, against what is live then.
	postFrom := now
	if queued {
		postFrom = due.UTC().Add(-AllowanceFoldDelay)
	}
	settles := func(e owed) bool {
		if !e.window.EndsAt.Before(postFrom) {
			return true
		}
		for _, g := range inWindow(b.grants[customer][e.def.Key], e.window.StartsAt) {
			if g.remaining > 0 {
				return true
			}
		}
		return false
	}
	// Windows issue in start order, and a window's usage posts at its end
	// once every window that began before it has issued, whatever allowance
	// it is: the unit's allowances pay their windows' usage together.
	settleThrough := func(at time.Time) error {
		for len(ended) > 0 && !ended[0].window.EndsAt.After(at) {
			if e := ended[0]; settles(e) {
				if err := settleBefore(*e.window.EndsAt); err != nil {
					return err
				}
			}
			ended = ended[1:]
		}
		return nil
	}
	for _, d := range dues {
		key, w := d.def.Key, d.window
		if err := settleThrough(w.StartsAt); err != nil {
			return false, err
		}
		level := b.level(customer, d.def, w)
		issued := inWindow(b.grants[customer][key], w.StartsAt)
		if level.Amount <= issuedLevel(issued) {
			continue
		}
		if len(issued) == 0 && !allowances.Never(d.def.UsagePeriod) {
			if err := settleBefore(w.StartsAt); err != nil {
				return false, err
			}
			issued = inWindow(b.grants[customer][key], w.StartsAt)
		}
		if have := issuedLevel(issued); level.Amount > have {
			sourceID := allowances.CreditSourceID(key, w.StartsAt, 0)
			if len(issued) > 0 {
				sourceID = allowances.CreditSourceID(key, w.StartsAt, level.Amount)
			}
			if err := s.issueCreditGrant(ctx, q, book, b, merchantID, customer, unit, d.def, w, sourceID, level.Amount-have); err != nil {
				return false, err
			}
		}
	}
	return !queued, settleThrough(now)
}

// issueCreditGrant writes one grant of a credit allowance's window, once at
// sourceID (a settlement before it may have written it: a nested wallet
// use), and adds it to b.
func (s *Service) issueCreditGrant(ctx context.Context, q *gen.Queries, book *Book, b *creditBook, merchantID, customer uuid.UUID, unit string, def allowances.Definition,
	w allowances.Window, sourceID string, amount int64) error {
	if _, err := q.GetWalletGrantBySourceID(ctx, gen.GetWalletGrantBySourceIDParams{MerchantID: merchantID, CustomerID: customer, SourceID: sourceID}); err == nil {
		return nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	description := fmt.Sprintf("%s from %s", def.Key, w.StartsAt.Format(time.RFC3339))
	if w.EndsAt != nil {
		description += " to " + w.EndsAt.Format(time.RFC3339)
	}
	if _, err := book.Issue(ctx, Issue{Customer: customer, Currency: unit, Amount: amount, Funding: Grant, Source: allowances.CreditSource, SourceID: sourceID,
		Invoker: "openrails", Description: &description, EffectiveAt: w.StartsAt, ExpiresAt: w.EndsAt}); err != nil {
		return fmt.Errorf("ledger: issue allowance %q's credit for %s: %w", def.Key, w.StartsAt.Format(time.RFC3339), err)
	}
	if b.grants[customer] == nil {
		b.grants[customer] = map[string][]creditGrant{}
	}
	b.grants[customer][def.Key] = append(b.grants[customer][def.Key], creditGrant{window: w, issued: amount, remaining: amount})
	return nil
}

// windowCredit is what a customer's credit allowances in a unit hold beside
// its stored balance: owed, issued nowhere yet; and lapsing, what an ended
// window's grants still hold beyond the usage they pay, which lapses with
// them and pays nothing later, past its lapse (AllowanceFoldDelay after the
// window) once lapseDue.
type windowCredit struct {
	owed, lapsing int64
	lapseDue      bool
}

// held is what a read counts beside the stored balance.
func (c windowCredit) held() int64 { return satSub(c.owed, c.lapsing) }

// allowanceCredit is what the customers' credit allowances in unit hold
// beside each one's stored balance at now (windowCredit). Owed: for the window
// now falls in, the most its levels gave it there so far less what it issued;
// for the window before, if it issued nothing though usage was stamped in it
// (a gate-only customer's, whose grant issues when it posts, minutes after it
// ends), what it owes up to what its usage costs, which its grant pays.
// Lapsing: what the window before's grants hold beyond its usage, so a read
// never counts it beside the next window's credit whether or not it lapsed
// yet. Read for all of them at once and written nowhere: views, gates and
// staff or host reads count it until the customer's own read, a spend or a
// posting issues and lapses it.
func (s *Service) allowanceCredit(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, unit string, now time.Time) (map[uuid.UUID]windowCredit, error) {
	out := make(map[uuid.UUID]windowCredit, len(customers))
	if len(customers) == 0 {
		return out, nil
	}
	defs, err := allowances.Definitions(ctx, q, merchantID)
	if err != nil {
		return nil, err
	}
	defs = creditDefs(defs, unit)
	if len(defs) == 0 {
		return out, nil
	}
	b, err := s.readCredit(ctx, q, merchantID, defs, customers, unit, now, nil, true)
	if err != nil {
		return nil, err
	}
	// An ended window: one that issued nothing, with what it owes; or one
	// whose grants hold left.
	type ended struct {
		window     allowances.Window
		owed, left int64
		key        string
	}
	before := map[uuid.UUID][]ended{}
	for _, c := range customers {
		for _, d := range b.defs {
			w, err := b.current(c, d)
			if err != nil {
				return nil, err
			}
			o := out[c]
			o.owed = satAdd(o.owed, max(b.level(c, d, w).Amount-issuedLevel(inWindow(b.grants[c][d.Key], w.StartsAt)), 0))
			out[c] = o
			if allowances.Never(d.UsagePeriod) {
				continue
			}
			prev, err := allowances.CreditWindow(d, b.anchors[c][d.Key], w.StartsAt.Add(-time.Microsecond))
			if err != nil {
				return nil, err
			}
			if issued := inWindow(b.grants[c][d.Key], prev.StartsAt); len(issued) > 0 {
				var left int64
				for _, g := range issued {
					left = satAdd(left, g.remaining)
				}
				if left > 0 {
					before[c] = append(before[c], ended{window: prev, left: left, key: d.Key})
				}
				continue
			}
			if owed := b.level(c, d, prev).Amount; owed > 0 {
				before[c] = append(before[c], ended{window: prev, owed: owed, key: d.Key})
			}
		}
	}
	if len(before) == 0 {
		return out, nil
	}
	// Whether usage was stamped in the windows that issued nothing.
	var stamped []billing.CustomerID
	for _, c := range customers {
		if slices.ContainsFunc(before[c], func(e ended) bool { return e.owed > 0 }) {
			stamped = append(stamped, billing.CustomerID(c))
		}
	}
	store := s.eventStore(q)
	var rows []eventstore.CreditRow
	if store != nil && len(stamped) > 0 {
		if rows, err = store.CreditUsage(ctx, stamped, now.Add(-creditLookback)); err != nil {
			return nil, err
		}
	}
	owed, left, ends := map[uuid.UUID]int64{}, map[uuid.UUID]int64{}, map[uuid.UUID]time.Time{}
	lapsed := map[uuid.UUID]bool{}
	for c, windows := range before {
		for _, e := range windows {
			switch {
			case e.left > 0:
				left[c] = satAdd(left[c], e.left)
				lapsed[c] = lapsed[c] || !now.Before(e.window.EndsAt.Add(AllowanceFoldDelay))
			case slices.ContainsFunc(rows, func(r eventstore.CreditRow) bool {
				return r.CustomerID.UUID() == c && r.Key == e.key && r.Units > 0 && r.StartsAt.Equal(e.window.StartsAt)
			}):
				owed[c] = satAdd(owed[c], e.owed)
			default:
				continue
			}
			ends[c] = later(ends[c], *e.window.EndsAt)
		}
	}
	pending := map[uuid.UUID]int64{}
	if store != nil {
		if pending, err = s.pendingBefore(ctx, q, merchantID, unit, ends, now); err != nil {
			return nil, err
		}
	}
	// The ended windows' credit pays their usage, the unissued first.
	for c := range ends {
		o, use := out[c], pending[c]
		paid := min(owed[c], use)
		o.owed = satAdd(o.owed, paid)
		o.lapsing = satSub(left[c], min(left[c], max(satSub(use, paid), 0)))
		o.lapseDue = o.lapsing > 0 && lapsed[c]
		out[c] = o
	}
	return out, nil
}

// CreditDue is what the customer's own read settles of its credit
// allowances in unit (allowanceCredit): what they owe it and have not
// issued, and whether an ended window's credit beyond its usage is past its
// lapse. Read in one snapshot without writing or locking, so the own read
// writes only when either is due.
func (s *Service) CreditDue(ctx context.Context, customer billing.CustomerID, unit string, now time.Time) (owed int64, lapse bool, err error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return 0, false, err
	}
	var credit map[uuid.UUID]windowCredit
	err = s.db.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		credit, err = s.WithDatabase(s.db.NewWithPgxTx(tx)).allowanceCredit(ctx, gen.New(tx), mid.UUID(), []uuid.UUID{customer.UUID()}, unit, now.UTC().Truncate(time.Microsecond))
		return err
	})
	c := credit[customer.UUID()]
	return c.owed, c.lapseDue, err
}

// creditDue is when the account next falls due for a window of a credit
// allowance its usage was stamped in that has not ended and issues a grant
// (heldCredit): AllowanceFoldDelay after the earliest one ends; nil with
// none.
func (s *Service) creditDue(ctx context.Context, q *gen.Queries, a *usageAccount) (*time.Time, error) {
	defs, err := allowances.Definitions(ctx, q, a.merchant)
	if err != nil {
		return nil, err
	}
	if defs = creditDefs(defs, a.currency); len(defs) == 0 {
		return nil, nil
	}
	store := s.eventStore(q)
	if store == nil {
		return nil, nil
	}
	rows, err := store.CreditUsage(ctx, []billing.CustomerID{billing.CustomerID(a.customer)}, a.now)
	if err != nil {
		return nil, err
	}
	stamped := map[uuid.UUID][]creditWindow{}
	for _, r := range rows {
		if r.EndsAt != nil && r.Units > 0 {
			stamped[a.customer] = append(stamped[a.customer], creditWindow{r.Key, allowances.Window{StartsAt: r.StartsAt, EndsAt: r.EndsAt}})
		}
	}
	held, err := s.heldCredit(ctx, q, a.merchant, defs, stamped, a.now)
	if err != nil {
		return nil, err
	}
	var due *time.Time
	for _, w := range held[a.customer] {
		if at := w.window.EndsAt.Add(AllowanceFoldDelay); due == nil || at.Before(*due) {
			due = &at
		}
	}
	return due, nil
}

// creditWindow is a window of credit allowance key.
type creditWindow struct {
	key    string
	window allowances.Window
}

// heldCredit are the stamped windows of defs' credit allowances that issue,
// or owe, the customer a grant: those whose amount its levels gave it was
// above 0 at some instant from the window's start through now
// (Customer.CreditLevel). The rest fall due with their pricing period: no
// grant of theirs needs their usage posted at their end. One read for every
// customer; none for a window that is open now of an allowance every
// customer holds.
func (s *Service) heldCredit(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, defs []allowances.Definition, stamped map[uuid.UUID][]creditWindow,
	now time.Time) (map[uuid.UUID][]creditWindow, error) {
	byKey := map[string]allowances.Definition{}
	for _, d := range defs {
		if d.Credit() {
			byKey[d.Key] = d
		}
	}
	out, unsure := map[uuid.UUID][]creditWindow{}, map[uuid.UUID][]creditWindow{}
	same := func(w creditWindow) func(creditWindow) bool {
		return func(h creditWindow) bool { return h.key == w.key && h.window.StartsAt.Equal(w.window.StartsAt) }
	}
	from := now
	for c, windows := range stamped {
		for _, w := range windows {
			d, ok := byKey[w.key]
			switch {
			case !ok || slices.ContainsFunc(out[c], same(w)) || slices.ContainsFunc(unsure[c], same(w)):
			case d.Amount > 0 && !now.Before(w.window.StartsAt) && (w.window.EndsAt == nil || now.Before(*w.window.EndsAt)):
				out[c] = append(out[c], w)
			default:
				unsure[c] = append(unsure[c], w)
				from = earlier(from, w.window.StartsAt)
			}
		}
	}
	if len(unsure) == 0 {
		return out, nil
	}
	read := slices.Collect(maps.Keys(unsure))
	readers, err := s.allowanceReaders(ctx, q, merchantID, read, defs, now)
	if err != nil {
		return nil, err
	}
	versions, err := allowances.LoadVersions(ctx, q, merchantID, slices.Collect(maps.Keys(byKey)))
	if err != nil {
		return nil, err
	}
	history, err := s.levelHistory(ctx, q, merchantID, read, from)
	if err != nil {
		return nil, err
	}
	for c, windows := range unsure {
		for _, w := range windows {
			d := byKey[w.key]
			if readers[c].CreditLevel(d, versions[d.Key], history[c], w.window, now).Amount > 0 {
				out[c] = append(out[c], w)
			}
		}
	}
	return out, nil
}
