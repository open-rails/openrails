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
// window now falls in and every stamped window), the allowances' versions and
// the customers' levels over time, from from or further back. Views and the
// issuer read it alike.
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
// was stamped in, by customer and allowance. With kept, the levels reach back
// to every window that ended at or after it (creditBook.heldEnded).
func (s *Service) readCredit(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, defs []allowances.Definition, customers []uuid.UUID, unit string, now time.Time,
	stamps map[uuid.UUID]map[string][]time.Time, kept time.Time) (*creditBook, error) {
	b := &creditBook{defs: defs, anchors: map[uuid.UUID]map[string]allowances.Anchors{}, from: now, now: now}
	levelsFrom := now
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
			b.from = earlier(b.from, w.StartsAt)
			for _, at := range stamps[c][d.Key] {
				b.from = earlier(b.from, at)
			}
			if !kept.IsZero() && !allowances.Never(d.UsagePeriod) {
				if w, err = allowances.CreditWindow(d, a, kept.Add(-time.Microsecond)); err != nil {
					return nil, err
				}
				levelsFrom = earlier(levelsFrom, w.StartsAt)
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
	if b.history, err = s.levelHistory(ctx, q, merchantID, customers, earlier(b.from, levelsFrom)); err != nil {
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

// endedLevel is an ended window of allowance key and the most the
// customer's levels gave it there.
type endedLevel struct {
	key    string
	window allowances.Window
	level  int64
}

// heldEnded are d's windows that ended by now, at or after kept, in which
// the customer's levels gave it credit: no other ended window can owe it any.
// The book's levels reach back to them (readCredit with kept).
func (b *creditBook) heldEnded(c uuid.UUID, d allowances.Definition, kept time.Time) ([]endedLevel, error) {
	if allowances.Never(d.UsagePeriod) {
		return nil, nil
	}
	var out []endedLevel
	a := b.anchors[c][d.Key]
	w, err := allowances.CreditWindow(d, a, kept.Add(-time.Microsecond))
	for ; err == nil && w.EndsAt != nil && !w.EndsAt.After(b.now); w, err = allowances.CreditWindow(d, a, *w.EndsAt) {
		if level := b.level(c, d, w).Amount; level > 0 {
			out = append(out, endedLevel{d.Key, w, level})
		}
	}
	return out, err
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
	b, err := svc.readCredit(ctx, q, merchantID, defs, []uuid.UUID{customer}, unit, now, map[uuid.UUID]map[string][]time.Time{customer: stamps}, time.Time{})
	if err != nil {
		return false, err
	}
	plan, err := planAllowanceWindows(b, customer, stamps, kept, now, current)
	if err != nil {
		return false, err
	}
	dues, ended := plan.dues, plan.ended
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
	settles := func(e owedWindow) bool {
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

// owedWindow is one allowance definition and window planned for credit
// issuance or read-time owed-credit evaluation.
type owedWindow struct {
	def    allowances.Definition
	window allowances.Window
}

// allowanceWindowPlan is the pure window-planning result shared by
// IssueAllowanceCredit (write path) and allowanceCreditDefs (read path).
type allowanceWindowPlan struct {
	dues    []owedWindow // stamped windows + current window (if requested), sorted by StartsAt
	ended   []owedWindow // stamped windows ended by now (and >= kept), sorted by EndsAt
	current []owedWindow // current window for each definition (when includeCurrent)
}

func planAllowanceWindows(
	b *creditBook,
	customer uuid.UUID,
	stamps map[string][]time.Time,
	kept, now time.Time,
	includeCurrent bool,
) (allowanceWindowPlan, error) {
	var plan allowanceWindowPlan
	for _, d := range b.defs {
		used, err := allowances.CreditUsed(d, b.anchors[customer][d.Key], stamps[d.Key])
		if err != nil {
			return allowanceWindowPlan{}, err
		}
		for _, w := range used {
			// A window before the stamps kept was settled when they were.
			if w.EndsAt != nil && w.EndsAt.Before(kept) {
				continue
			}
			ow := owedWindow{def: d, window: w}
			plan.dues = append(plan.dues, ow)
			if w.EndsAt != nil && !w.EndsAt.After(now) {
				plan.ended = append(plan.ended, ow)
			}
		}
		if includeCurrent {
			w, err := b.current(customer, d)
			if err != nil {
				return allowanceWindowPlan{}, err
			}
			ow := owedWindow{def: d, window: w}
			plan.current = append(plan.current, ow)
			if !slices.ContainsFunc(used, func(u allowances.Window) bool { return u.StartsAt.Equal(w.StartsAt) }) {
				plan.dues = append(plan.dues, ow)
			}
		}
	}
	slices.SortStableFunc(plan.dues, func(a, b owedWindow) int { return a.window.StartsAt.Compare(b.window.StartsAt) })
	slices.SortStableFunc(plan.ended, func(a, b owedWindow) int { return a.window.EndsAt.Compare(*b.window.EndsAt) })
	return plan, nil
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

// endedCreditEntry is an ended allowance window's (or usage reversal's)
// unissued credit (owed) and already-issued remaining credit (left) across
// [startsAt, endsAt).
type endedCreditEntry struct {
	startsAt time.Time
	endsAt   time.Time
	owed     int64
	left     int64
}

// resolveEndedCredit computes how much unissued credit (owed) and already-issued
// remaining credit (lapsing) across ended windows is owed or lapses at now,
// given cumulative unposted usage pendingAt[t] before every boundary instant t
// (startsAt and endsAt). Elementary intervals [points[k], points[k+1]) each hold
// exact per-interval unposted demand; entries are matched earliest-deadline-first
// (narrowest first at the same deadline) so usage before an entry's startsAt is
// never covered and usage in overlapping windows is never double-counted.
func resolveEndedCredit(entries []endedCreditEntry, pendingAt map[time.Time]int64, now time.Time) (owed, lapsing int64, lapseDue bool) {
	if len(entries) == 0 {
		return 0, 0, false
	}
	var points []time.Time
	for _, e := range entries {
		if e.endsAt.After(e.startsAt) {
			points = append(points, e.startsAt, e.endsAt)
		}
	}
	slices.SortFunc(points, time.Time.Compare)
	points = slices.CompactFunc(points, time.Time.Equal)

	rem := make([]int64, max(len(points)-1, 0))
	if pendingAt != nil {
		for k := 0; k < len(points)-1; k++ {
			rem[k] = max(satSub(pendingAt[points[k+1]], pendingAt[points[k]]), 0)
		}
	}

	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(a, b endedCreditEntry) int {
		if c := a.endsAt.Compare(b.endsAt); c != 0 {
			return c
		}
		// Narrower (later-starting) windows first at the same cutoff so wider
		// windows can still cover earlier unpaid usage.
		return b.startsAt.Compare(a.startsAt)
	})
	for _, e := range sorted {
		lo, hi := 0, 0
		if e.endsAt.After(e.startsAt) {
			lo, _ = slices.BinarySearchFunc(points, e.startsAt, time.Time.Compare)
			hi, _ = slices.BinarySearchFunc(points, e.endsAt, time.Time.Compare)
		}
		take := func(limit int64) int64 {
			var used int64
			for k := lo; k < hi && used < limit; k++ {
				if rem[k] <= 0 {
					continue
				}
				d := min(rem[k], satSub(limit, used))
				rem[k] -= d
				used = satAdd(used, d)
			}
			return used
		}
		paidOwed := take(e.owed)
		owed = satAdd(owed, paidOwed)
		paidLeft := take(e.left)
		if lapse := satSub(e.left, paidLeft); lapse > 0 {
			lapsing = satAdd(lapsing, lapse)
			if !now.Before(e.endsAt.Add(AllowanceFoldDelay)) {
				lapseDue = true
			}
		}
	}
	return owed, lapsing, lapseDue
}

// allowanceCredit is what the customers' credit allowances in unit hold
// beside each one's stored balance at now (windowCredit). Owed: for the window
// now falls in, the most its levels gave it there so far less what it issued;
// for any ended window with stamped unposted usage that still owes credit (a
// gate-only customer's, whose grant issues when it posts), what it owes up to
// what its usage costs, which its grant pays. Lapsing: what every ended
// allowance or usage-reversal grant still holds beyond the usage it pays,
// however many windows ago it ended, so a read never counts it beside the next
// window's credit whether or not it lapsed yet. Read for all of them at once
// and written nowhere: views, gates and staff or host reads count it until the
// customer's own read, a spend or a posting issues and lapses it.
func (s *Service) allowanceCredit(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, unit string, now time.Time) (map[uuid.UUID]windowCredit, error) {
	if len(customers) == 0 {
		return map[uuid.UUID]windowCredit{}, nil
	}
	defs, err := allowances.Definitions(ctx, q, merchantID)
	if err != nil {
		return nil, err
	}
	return s.allowanceCreditDefs(ctx, q, merchantID, creditDefs(defs, unit), customers, unit, now)
}

func (s *Service) allowanceCreditDefs(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, defs []allowances.Definition, customers []uuid.UUID, unit string, now time.Time) (map[uuid.UUID]windowCredit, error) {
	out := make(map[uuid.UUID]windowCredit, len(customers))
	if len(customers) == 0 || len(defs) == 0 {
		return out, nil
	}
	now = now.UTC().Truncate(time.Microsecond)
	if _, bound := merchant.FromContext(ctx); !bound {
		ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))
	}
	defKeys := make(map[string]bool, len(defs))
	for _, d := range defs {
		defKeys[d.Key] = true
	}
	kept := now.Add(-creditLookback)
	store := s.eventStore(q)
	queued := map[uuid.UUID]bool{}
	var queuedIDs []uuid.UUID
	if store != nil {
		var err error
		if queuedIDs, err = q.ListQueuedUsageAccounts(ctx, gen.ListQueuedUsageAccountsParams{MerchantID: merchantID, Currency: unit, CustomerIds: customers}); err != nil {
			return nil, err
		}
		for _, c := range queuedIDs {
			queued[c] = true
		}
	}
	// An ended window adds owed credit only for a queued customer's usage
	// stamped in it, and only while its levels gave it more than it issued.
	// The book reads levels back to the oldest window kept; only the grants
	// of windows a level gave credit in are read further back, and only the
	// stamps of customers with one still short are read from the store.
	var back time.Time
	if len(queuedIDs) > 0 {
		back = kept
	}
	b, err := s.readCredit(ctx, q, merchantID, defs, customers, unit, now, nil, back)
	if err != nil {
		return nil, err
	}
	held := map[uuid.UUID][]endedLevel{}
	from := b.from
	for _, c := range queuedIDs {
		for _, d := range b.defs {
			ws, err := b.heldEnded(c, d, kept)
			if err != nil {
				return nil, err
			}
			for _, w := range ws {
				held[c] = append(held[c], w)
				from = earlier(from, w.window.StartsAt)
			}
		}
	}
	if from.Before(b.from) {
		older, err := readCreditGrants(ctx, q, merchantID, slices.Collect(maps.Keys(held)), unit, from)
		if err != nil {
			return nil, err
		}
		maps.Copy(b.grants, older)
	}
	var owing []billing.CustomerID
	for _, c := range queuedIDs {
		if slices.ContainsFunc(held[c], func(w endedLevel) bool { return w.level > issuedLevel(inWindow(b.grants[c][w.key], w.window.StartsAt)) }) {
			owing = append(owing, billing.CustomerID(c))
		}
	}
	stamps := map[uuid.UUID]map[string][]time.Time{}
	if len(owing) > 0 {
		rows, err := store.CreditUsage(ctx, owing, kept)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if r.Units <= 0 || !defKeys[r.Key] || r.EndsAt == nil || r.EndsAt.After(now) || r.EndsAt.Before(kept) {
				continue
			}
			c := r.CustomerID.UUID()
			if stamps[c] == nil {
				stamps[c] = map[string][]time.Time{}
			}
			stamps[c][r.Key] = append(stamps[c][r.Key], r.StartsAt)
		}
	}
	endedGrants, err := q.ListEndedAllowanceWalletGrants(ctx, gen.ListEndedAllowanceWalletGrantsParams{
		MerchantID: merchantID, CustomerIds: customers, Currency: unit, AsOf: now,
	})
	if err != nil {
		return nil, err
	}
	type bounds struct {
		startsAt, endsAt time.Time
	}
	merged := map[uuid.UUID]map[bounds]*endedCreditEntry{}
	addEnded := func(c uuid.UUID, startsAt, endsAt time.Time, owed, left int64) {
		k := bounds{startsAt: startsAt.UTC(), endsAt: endsAt.UTC()}
		if merged[c] == nil {
			merged[c] = map[bounds]*endedCreditEntry{}
		}
		e := merged[c][k]
		if e == nil {
			e = &endedCreditEntry{startsAt: k.startsAt, endsAt: k.endsAt}
			merged[c][k] = e
		}
		e.owed = satAdd(e.owed, owed)
		e.left = satAdd(e.left, left)
	}
	for _, g := range endedGrants {
		addEnded(g.CustomerID, g.EffectiveAt, g.ExpiresAt, 0, g.Remaining)
	}
	for _, c := range customers {
		plan, err := planAllowanceWindows(b, c, stamps[c], kept, now, true)
		if err != nil {
			return nil, err
		}
		o := out[c]
		for _, cur := range plan.current {
			o.owed = satAdd(o.owed, max(b.level(c, cur.def, cur.window).Amount-issuedLevel(inWindow(b.grants[c][cur.def.Key], cur.window.StartsAt)), 0))
		}
		out[c] = o
		for _, ew := range plan.ended {
			if allowances.Never(ew.def.UsagePeriod) {
				continue
			}
			if unissued := max(b.level(c, ew.def, ew.window).Amount-issuedLevel(inWindow(b.grants[c][ew.def.Key], ew.window.StartsAt)), 0); unissued > 0 {
				addEnded(c, ew.window.StartsAt, *ew.window.EndsAt, unissued, 0)
			}
		}
	}
	if len(merged) == 0 {
		return out, nil
	}
	entriesByCustomer := make(map[uuid.UUID][]endedCreditEntry, len(merged))
	cutoffsByCustomer := map[uuid.UUID][]time.Time{}
	for c, byBounds := range merged {
		entries := make([]endedCreditEntry, 0, len(byBounds))
		for _, e := range byBounds {
			entries = append(entries, *e)
		}
		var cutoffs []time.Time
		if store != nil && queued[c] {
			for _, e := range entries {
				if e.endsAt.After(e.startsAt) {
					cutoffs = append(cutoffs, e.startsAt, e.endsAt)
				}
			}
		}
		if len(cutoffs) == 0 {
			owed, lapsing, lapseDue := resolveEndedCredit(entries, nil, now)
			o := out[c]
			o.owed = satAdd(o.owed, owed)
			o.lapsing = satAdd(o.lapsing, lapsing)
			o.lapseDue = o.lapseDue || lapseDue
			out[c] = o
			continue
		}
		slices.SortFunc(cutoffs, time.Time.Compare)
		entriesByCustomer[c] = entries
		cutoffsByCustomer[c] = slices.CompactFunc(cutoffs, time.Time.Equal)
	}
	pending, err := s.pendingBefore(ctx, q, merchantID, unit, cutoffsByCustomer, now)
	if err != nil {
		return nil, err
	}
	for c := range cutoffsByCustomer {
		owed, lapsing, lapseDue := resolveEndedCredit(entriesByCustomer[c], pending[c], now)
		o := out[c]
		o.owed = satAdd(o.owed, owed)
		o.lapsing = satAdd(o.lapsing, lapsing)
		o.lapseDue = o.lapseDue || lapseDue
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
