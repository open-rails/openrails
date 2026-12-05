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
// window's grant is written when the customer's wallet in its unit is read
// or spent in it, or when a posting reaches usage stamped in it. Nothing
// sweeps customers; a window nobody used issues nothing. Views and gates
// write nothing: they count the current window's grant still owed
// (unissuedCredit). A posting falls due when a stamped window ends, so a
// gate-only customer's window posts against its own grant within minutes.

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

// creditGrant is a grant a credit allowance issued, as read back: what of
// it the window's level issued and what was carried over into it.
type creditGrant struct {
	window    allowances.Window
	issued    int64
	carried   int64
	remaining int64
	expired   int64
}

// based reports grants holding some of their window's level.
func based(grants []creditGrant) bool {
	return slices.ContainsFunc(grants, func(g creditGrant) bool { return g.issued > 0 })
}

// carriedOver reports grants holding what their window carried over.
func carriedOver(grants []creditGrant) bool {
	return slices.ContainsFunc(grants, func(g creditGrant) bool { return g.carried > 0 })
}

// creditGrants are what credit allowances issued each customer, by
// allowance key, in window order.
type creditGrants map[uuid.UUID]map[string][]creditGrant

// readCreditGrants reads, for each credit allowance key in froms, the grants
// it issued the customers in unit for windows starting at or after its from,
// and those of the last window before that issued, whatever its age.
func readCreditGrants(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, unit string, froms map[string]time.Time) (creditGrants, error) {
	out := creditGrants{}
	for _, key := range slices.Sorted(maps.Keys(froms)) {
		rows, err := q.ListAllowanceWalletGrants(ctx, gen.ListAllowanceWalletGrantsParams{MerchantID: merchantID, CustomerIds: customers, Currency: unit,
			Allowance: key, StartsFrom: froms[key]})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			g := creditGrant{window: allowances.Window{StartsAt: r.EffectiveAt.UTC(), Open: true}, issued: r.Amount - r.CarriedAmount, carried: r.CarriedAmount,
				remaining: r.Remaining, expired: r.Expired}
			if r.ExpiresAt != nil {
				end := r.ExpiresAt.UTC()
				g.window.EndsAt = &end
			}
			if out[r.CustomerID] == nil {
				out[r.CustomerID] = map[string][]creditGrant{}
			}
			out[r.CustomerID][key] = append(out[r.CustomerID][key], g)
		}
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

// issuedLevel is the level a window's grants issued: their amounts less
// what they carried over.
func issuedLevel(grants []creditGrant) int64 {
	var n int64
	for _, g := range grants {
		n = satAdd(n, g.issued)
	}
	return n
}

// windowsOf are the distinct windows grants were issued for, in order.
func windowsOf(grants []creditGrant) []allowances.Window {
	var out []allowances.Window
	for _, g := range grants {
		if !slices.ContainsFunc(out, func(w allowances.Window) bool { return w.StartsAt.Equal(g.window.StartsAt) }) {
			out = append(out, g.window)
		}
	}
	return out
}

// creditLookback is how far back a customer's credit stamps are read: as
// long as the store keeps one. Grants are read back whatever their age.
const creditLookback = eventstore.CreditRowsKept

// creditBook is what a unit's credit allowances have issued a set of
// customers and what decides what they owe, read once: the allowances, the
// customers' readers and anchors, each allowance's grants from its from (the
// window now falls in, or the first-use span before now, and every stamped
// window, with the last window before that issued), their versions and the
// customers' levels over time. Views and the issuer read it alike.
type creditBook struct {
	merchantID uuid.UUID
	defs       []allowances.Definition
	readers    map[uuid.UUID]allowances.Customer
	anchors    map[uuid.UUID]map[string]allowances.Anchors
	froms      map[string]time.Time
	grants     creditGrants
	versions   map[string][]allowances.Version
	history    map[uuid.UUID]allowances.History
	now        time.Time
}

// readCredit reads the credit book of the customers in unit at now: defs
// are the unit's credit allowances, stamps the windows the customers' usage
// was stamped in, by customer and allowance.
func (s *Service) readCredit(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, defs []allowances.Definition, customers []uuid.UUID, unit string, now time.Time,
	stamps map[uuid.UUID]map[string][]time.Time) (*creditBook, error) {
	b := &creditBook{merchantID: merchantID, defs: defs, anchors: map[uuid.UUID]map[string]allowances.Anchors{}, froms: map[string]time.Time{}, now: now}
	var err error
	if b.readers, err = s.allowanceReaders(ctx, q, merchantID, customers, defs, now); err != nil {
		return nil, err
	}
	for _, d := range defs {
		from := now
		switch {
		case allowances.Never(d.UsagePeriod):
			from = allowances.Epoch
		case d.UsagePeriod.FirstUse():
			from = now.Add(-creditSpan(d))
		}
		for _, c := range customers {
			if b.anchors[c] == nil {
				b.anchors[c] = map[string]allowances.Anchors{}
			}
			a, err := b.readers[c].Anchors(ctx, d)
			if err != nil {
				return nil, err
			}
			b.anchors[c][d.Key] = a
			if !allowances.Never(d.UsagePeriod) && !d.UsagePeriod.FirstUse() {
				w, err := allowances.CreditWindow(d, a, nil, now)
				if err != nil {
					return nil, err
				}
				from = earlier(from, w.StartsAt)
			}
			for _, at := range stamps[c][d.Key] {
				from = earlier(from, at)
			}
		}
		b.froms[d.Key] = from
	}
	if b.grants, err = readCreditGrants(ctx, q, merchantID, customers, unit, b.froms); err != nil {
		return nil, err
	}
	keys := make([]string, len(defs))
	for i, d := range defs {
		keys[i] = d.Key
	}
	if b.versions, err = allowances.LoadVersions(ctx, q, merchantID, keys); err != nil {
		return nil, err
	}
	// Levels are read from the earliest window a grant or carry reads: a
	// carry reads back through idle windows to the last that issued.
	historyFrom := now
	for _, d := range defs {
		historyFrom = earlier(historyFrom, b.froms[d.Key])
		if !rollsOver(d) {
			continue
		}
		for _, c := range customers {
			if issued := b.grants[c][d.Key]; len(issued) > 0 {
				historyFrom = earlier(historyFrom, issued[0].window.StartsAt)
			}
		}
	}
	if b.history, err = s.levelHistory(ctx, q, merchantID, customers, historyFrom); err != nil {
		return nil, err
	}
	return b, nil
}

// current is the window of d now falls in for customer c: for a first-use
// period, the last one its grants opened while it lasts.
func (b *creditBook) current(c uuid.UUID, d allowances.Definition) (allowances.Window, error) {
	return allowances.CreditWindow(d, b.anchors[c][d.Key], allowances.LatestWindow(windowsOf(b.grants[c][d.Key]), b.now), b.now)
}

// level is d at the most the customer's levels gave it in w so far.
func (b *creditBook) level(c uuid.UUID, d allowances.Definition, w allowances.Window) allowances.Definition {
	return b.readers[c].CreditLevel(d, b.versions[d.Key], b.history[c], w, b.now)
}

// chain is d's carry chain for customer c; used reports a window holding
// usage not yet posted against a grant (nil: none).
func (b *creditBook) chain(c uuid.UUID, d allowances.Definition, used func(allowances.Window) bool) creditChain {
	return creditChain{reader: b.readers[c], def: d, anchors: b.anchors[c][d.Key], versions: b.versions[d.Key], history: b.history[c],
		grants: b.grants[c][d.Key], now: b.now, used: used}
}

// IssueAllowanceCredit issues, in q's transaction at now, the grants the
// customer's credit allowances in unit owe it: for each window its usage in
// the unit was stamped in, with current the window now falls in (a read or
// spend of the wallet), and with carries the carry of each window already
// issued. A window's level issues at once: the most the customer's levels
// gave it at any instant of the window so far, less what it issued before.
// What the window before carried over is a grant of its own, written once
// that window's grants have lapsed (a late use of it may still draw them):
// at the lapse itself, or at the next issue. Windows issue in order, each
// once what lapsed before its start has settled (Book.settleBefore), so a
// carry reads the remaining the window before ended with and each window's
// usage posts against its own grants. It takes the units lock when a unit's
// first grant may follow, then the customer's.
func (s *Service) IssueAllowanceCredit(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, unit string, now time.Time, current, carries bool) error {
	if !IsMerchantUnit(unit) {
		return nil
	}
	if _, bound := merchant.FromContext(ctx); !bound {
		ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))
	}
	now = now.UTC().Truncate(time.Microsecond)
	defs, err := allowances.Definitions(ctx, q, merchantID)
	if err != nil {
		return err
	}
	defs = creditDefs(defs, unit)
	if len(defs) == 0 {
		return nil
	}
	carries = carries && slices.ContainsFunc(defs, rollsOver)
	svc := s.WithDatabase(s.db.InTx(q)).at(now)
	book := NewBook(q, merchantID, func() time.Time { return now })
	if _, err := book.UnitScale(ctx, unit); err != nil {
		return err
	}
	// A customer with no row holds nothing yet.
	if err := book.LockCustomer(ctx, customer); errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	// Stamped usage not yet posted queues its account: every posting issues
	// its windows first, so an account not queued has none left to issue.
	stamps := map[string][]time.Time{}
	_, err = q.GetUsagePosting(ctx, gen.GetUsagePostingParams{MerchantID: merchantID, CustomerID: customer, Currency: unit})
	queued := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if !queued && !current && !carries {
		return nil
	}
	kept := now.Add(-creditLookback)
	if store := svc.eventStore(q); store != nil && queued {
		rows, err := store.CreditUsage(ctx, []billing.CustomerID{billing.CustomerID(customer)}, kept)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if r.Units > 0 {
				stamps[r.Key] = append(stamps[r.Key], r.StartsAt)
			}
		}
	}
	if !current && !carries && len(stamps) == 0 {
		return nil
	}
	b, err := svc.readCredit(ctx, q, merchantID, defs, []uuid.UUID{customer}, unit, now, map[uuid.UUID]map[string][]time.Time{customer: stamps})
	if err != nil {
		return err
	}
	// What each allowance owes: its stamped windows, the current one, and the
	// carry of each window issued without one (carryOnly).
	type due struct {
		def       allowances.Definition
		window    allowances.Window
		carryOnly bool
	}
	var dues []due
	for _, d := range b.defs {
		known := windowsOf(b.grants[customer][d.Key])
		used, err := allowances.CreditUsed(d, b.anchors[customer][d.Key], known, stamps[d.Key])
		if err != nil {
			return err
		}
		if current {
			// A first-use window a stamp opened is the current one while it
			// lasts, issued or not.
			w, err := allowances.CreditWindow(d, b.anchors[customer][d.Key], allowances.LatestWindow(slices.Concat(known, used), now), now)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(used, func(u allowances.Window) bool { return u.StartsAt.Equal(w.StartsAt) }) {
				used = append(used, w)
			}
		}
		for _, w := range used {
			// A window before the stamps kept was settled when they were.
			if w.EndsAt != nil && w.EndsAt.Before(kept) {
				continue
			}
			dues = append(dues, due{def: d, window: w})
		}
		if !carries || !rollsOver(d) {
			continue
		}
		for _, w := range known {
			mine := inWindow(b.grants[customer][d.Key], w.StartsAt)
			if !based(mine) || carriedOver(mine) || w.EndsAt == nil || w.EndsAt.Before(kept) ||
				slices.ContainsFunc(used, func(u allowances.Window) bool { return u.StartsAt.Equal(w.StartsAt) }) {
				continue
			}
			dues = append(dues, due{def: d, window: w, carryOnly: true})
		}
	}
	slices.SortStableFunc(dues, func(a, b due) int { return a.window.StartsAt.Compare(b.window.StartsAt) })
	// The usage before a window posts first, against the grants it fell in
	// (each lapsed one at its lapse), once per window: the window's grants pay
	// for none of it, and the window before ends with its remaining.
	settled := map[time.Time]bool{}
	settleBefore := func(w allowances.Window) error {
		if settled[w.StartsAt] {
			return nil
		}
		settled[w.StartsAt] = true
		if err := book.settleBefore(ctx, customer, unit, w.StartsAt); err != nil {
			return err
		}
		b.grants, err = readCreditGrants(ctx, q, merchantID, []uuid.UUID{customer}, unit, b.froms)
		return err
	}
	// A carry waiting on its window's predecessor holds back the allowance's
	// later carries, which read what that window ended with.
	waiting := map[string]bool{}
	for _, d := range dues {
		key := d.def.Key
		level := b.level(customer, d.def, d.window)
		if level.Amount <= 0 {
			continue
		}
		issued := inWindow(b.grants[customer][key], d.window.StartsAt)
		if !d.carryOnly && level.Amount > issuedLevel(issued) {
			if !based(issued) && !allowances.Never(d.def.UsagePeriod) {
				if err := settleBefore(d.window); err != nil {
					return err
				}
				issued = inWindow(b.grants[customer][key], d.window.StartsAt)
			}
			if have := issuedLevel(issued); level.Amount > have {
				sourceID := allowances.CreditSourceID(key, d.window.StartsAt, 0)
				if based(issued) {
					sourceID = allowances.CreditSourceID(key, d.window.StartsAt, level.Amount)
				}
				if err := s.issueCreditGrant(ctx, q, book, b, customer, unit, d.def, d.window, sourceID, level.Amount-have, 0); err != nil {
					return err
				}
				issued = inWindow(b.grants[customer][key], d.window.StartsAt)
			}
		}
		if waiting[key] || level.Terms().MaxRollover <= 0 || allowances.Never(d.def.UsagePeriod) || carriedOver(issued) {
			continue
		}
		carried, ok, err := b.chain(customer, d.def, nil).carry(d.window, level.Terms())
		if err != nil {
			return err
		}
		if !ok && !settled[d.window.StartsAt] {
			// Its predecessor may have lapsed since it was last read.
			if err := settleBefore(d.window); err != nil {
				return err
			}
			if carried, ok, err = b.chain(customer, d.def, nil).carry(d.window, level.Terms()); err != nil {
				return err
			}
		}
		// Until the window before has lapsed what it carries is not known:
		// the carry waits, and views count the window's level alone.
		if !ok {
			waiting[key] = true
			continue
		}
		if carried > 0 {
			if err := s.issueCreditGrant(ctx, q, book, b, customer, unit, d.def, d.window, allowances.CreditCarrySourceID(key, d.window.StartsAt), carried, carried); err != nil {
				return err
			}
		}
	}
	return nil
}

// issueCreditGrant writes one grant of a credit allowance's window, once at
// sourceID (a settlement before it may have written it: a nested wallet
// use), carried of its amount carried over, and adds it to b.
func (s *Service) issueCreditGrant(ctx context.Context, q *gen.Queries, book *Book, b *creditBook, customer uuid.UUID, unit string, def allowances.Definition, w allowances.Window,
	sourceID string, amount, carried int64) error {
	if _, err := q.GetWalletGrantBySourceID(ctx, gen.GetWalletGrantBySourceIDParams{MerchantID: b.merchantID, CustomerID: customer, SourceID: sourceID}); err == nil {
		return nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	description := fmt.Sprintf("%s from %s", def.Key, w.StartsAt.Format(time.RFC3339))
	if w.EndsAt != nil {
		description += " to " + w.EndsAt.Format(time.RFC3339)
	}
	if carried > 0 {
		description += ", carried over"
	}
	if _, err := book.Issue(ctx, Issue{Customer: customer, Currency: unit, Amount: amount, Funding: Grant, Source: allowances.CreditSource, SourceID: sourceID,
		Invoker: "openrails", Description: &description, EffectiveAt: w.StartsAt, ExpiresAt: w.EndsAt, Carried: &carried}); err != nil {
		return fmt.Errorf("ledger: issue allowance %q's credit for %s: %w", def.Key, w.StartsAt.Format(time.RFC3339), err)
	}
	if b.grants[customer] == nil {
		b.grants[customer] = map[string][]creditGrant{}
	}
	b.grants[customer][def.Key] = append(b.grants[customer][def.Key], creditGrant{window: w, issued: amount - carried, carried: carried, remaining: amount})
	return nil
}

// rollsOver reports a credit allowance whose base or a level carries over.
func rollsOver(d allowances.Definition) bool {
	return d.MaxRolloverAmount > 0 || slices.ContainsFunc(d.Levels, func(l allowances.Level) bool { return l.MaxRolloverAmount != nil && *l.MaxRolloverAmount > 0 })
}

// creditChain reads back what the windows before one of a credit
// allowance's ended with, for its carry: its grants (with the last window
// that issued, whatever its age) and the customer's levels over time.
type creditChain struct {
	reader   allowances.Customer
	def      allowances.Definition
	anchors  allowances.Anchors
	versions []allowances.Version
	history  allowances.History
	grants   []creditGrant
	now      time.Time
	// used reports a window whose usage has not posted against a grant yet:
	// what it ended with is not known.
	used func(w allowances.Window) bool
}

// maxCarryWindows bounds the idle windows a carry reads back.
const maxCarryWindows = 1000

// carry is what window w keeps, under terms t, of what the window before it
// ended with. Nothing is banked before the first window that issued: with
// none before w, w carries nothing. A window that issued ended with what its
// grants lapsed with. One that issued nothing was idle (a used window issues
// before the next): it ended with what its level gave it plus its own carry,
// read back to the last window that issued, or one whose level gave nothing,
// which ends the chain with nothing. A level at or above what its successor
// may keep saturates the chain there. A first-use period's window before is
// the last one opened. ok is false where a window before has not settled.
func (c creditChain) carry(w allowances.Window, t allowances.Terms) (carried int64, ok bool, err error) {
	if t.MaxRollover <= 0 || allowances.Never(c.def.UsagePeriod) {
		return 0, true, nil
	}
	last := allowances.LatestWindow(windowsOf(c.grants), w.StartsAt.Add(-time.Microsecond))
	if last == nil {
		return 0, true, nil
	}
	if c.def.UsagePeriod.FirstUse() {
		end, ok := c.ended(inWindow(c.grants, last.StartsAt))
		if !ok {
			return 0, false, nil
		}
		return t.Carry(end), true, nil
	}
	var idle []int64
	var terms []allowances.Terms
	need, end := t.MaxRollover, int64(0)
	for cur := w; len(idle) < maxCarryWindows; {
		prev, err := allowances.CreditWindow(c.def, c.anchors, nil, cur.StartsAt.Add(-time.Microsecond))
		if err != nil {
			return 0, false, err
		}
		if !prev.StartsAt.Before(cur.StartsAt) {
			break
		}
		if !prev.StartsAt.After(last.StartsAt) {
			if end, ok = c.ended(inWindow(c.grants, last.StartsAt)); !ok {
				return 0, false, nil
			}
			break
		}
		if c.used != nil && c.used(prev) {
			return 0, false, nil
		}
		level := c.reader.CreditLevel(c.def, c.versions, c.history, prev, c.now)
		if level.Amount <= 0 {
			break
		}
		if level.Amount >= need {
			end = need
			break
		}
		idle, terms = append(idle, level.Amount), append(terms, level.Terms())
		if need = level.Terms().MaxRollover; need <= 0 {
			break
		}
		cur = prev
	}
	for i := len(idle) - 1; i >= 0; i-- {
		end = satAdd(idle[i], terms[i].Carry(end))
	}
	return t.Carry(end), true, nil
}

// ended is what a window's grants lapsed with, once all have settled.
func (c creditChain) ended(grants []creditGrant) (int64, bool) {
	var end int64
	for _, g := range grants {
		if g.window.EndsAt == nil || g.window.EndsAt.After(c.now) || g.remaining > 0 {
			return 0, false
		}
		end = satAdd(end, g.expired)
	}
	return end, true
}

// unissuedCredit is what the customers' credit allowances in unit owe each
// for the window now falls in and have not issued: the most its levels gave
// it there so far less what the window issued, and its carry once the
// window before has settled, until its carry grant is written. Read for all of them at once and written nowhere:
// views and gates count it as held until a read, spend or posting issues it,
// and a read issues only where it is owed.
func (s *Service) unissuedCredit(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, unit string, now time.Time) (map[uuid.UUID]int64, error) {
	out := make(map[uuid.UUID]int64, len(customers))
	if !IsMerchantUnit(unit) || len(customers) == 0 {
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
	b, err := s.readCredit(ctx, q, merchantID, defs, customers, unit, now, nil)
	if err != nil {
		return nil, err
	}
	used, err := s.unissuedUse(ctx, q, customers, b)
	if err != nil {
		return nil, err
	}
	for _, c := range customers {
		for _, d := range b.defs {
			w, err := b.current(c, d)
			if err != nil {
				return nil, err
			}
			level := b.level(c, d, w)
			if level.Amount <= 0 {
				continue
			}
			mine := inWindow(b.grants[c][d.Key], w.StartsAt)
			owed := max(level.Amount-issuedLevel(mine), 0)
			if !carriedOver(mine) {
				// Until a window before settles, a view counts no carry.
				carried, ok, err := b.chain(c, d, used[c][d.Key]).carry(w, level.Terms())
				if err != nil {
					return nil, err
				}
				if ok {
					owed = satAdd(owed, carried)
				}
			}
			out[c] = satAdd(out[c], owed)
		}
	}
	return out, nil
}

// OwesCredit reports whether the customer's credit allowances in unit owe
// it anything for the window now falls in (unissuedCredit), read in one
// snapshot without writing or locking: a read of the wallet issues only
// then.
func (s *Service) OwesCredit(ctx context.Context, customer billing.CustomerID, unit string, now time.Time) (bool, error) {
	if !IsMerchantUnit(unit) {
		return false, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	var owed map[uuid.UUID]int64
	err = s.db.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		owed, err = s.WithDatabase(s.db.NewWithPgxTx(tx)).unissuedCredit(ctx, gen.New(tx), mid.UUID(), []uuid.UUID{customer.UUID()}, unit, now.UTC().Truncate(time.Microsecond))
		return err
	})
	return owed[customer.UUID()] > 0, err
}

// unissuedUse reports, for the customers whose carry may read back through
// a window that issued nothing (a rollover allowance whose current window
// and the one before issued nothing), which windows hold usage stamped but
// not yet posted against a grant: one read of the event store for all of
// them.
func (s *Service) unissuedUse(ctx context.Context, q *gen.Queries, customers []uuid.UUID, b *creditBook) (map[uuid.UUID]map[string]func(allowances.Window) bool, error) {
	out := map[uuid.UUID]map[string]func(allowances.Window) bool{}
	store := s.eventStore(q)
	if store == nil {
		return out, nil
	}
	var read []billing.CustomerID
	for _, c := range customers {
		if slices.ContainsFunc(b.defs, func(d allowances.Definition) bool {
			if !rollsOver(d) || d.UsagePeriod.FirstUse() || allowances.Never(d.UsagePeriod) {
				return false
			}
			w, err := allowances.CreditWindow(d, b.anchors[c][d.Key], nil, b.now)
			if err != nil || len(inWindow(b.grants[c][d.Key], w.StartsAt)) > 0 {
				return false
			}
			prev, err := allowances.CreditWindow(d, b.anchors[c][d.Key], nil, w.StartsAt.Add(-time.Microsecond))
			return err == nil && len(inWindow(b.grants[c][d.Key], prev.StartsAt)) == 0
		}) {
			read = append(read, billing.CustomerID(c))
		}
	}
	if len(read) == 0 {
		return out, nil
	}
	rows, err := store.CreditUsage(ctx, read, b.now.Add(-creditLookback))
	if err != nil {
		return nil, err
	}
	stamps := map[uuid.UUID]map[string][]time.Time{}
	for _, r := range rows {
		if r.Units <= 0 {
			continue
		}
		c := r.CustomerID.UUID()
		if stamps[c] == nil {
			stamps[c] = map[string][]time.Time{}
		}
		stamps[c][r.Key] = append(stamps[c][r.Key], r.StartsAt)
	}
	for c, byKey := range stamps {
		out[c] = map[string]func(allowances.Window) bool{}
		for key, starts := range byKey {
			out[c][key] = func(w allowances.Window) bool {
				return slices.ContainsFunc(starts, func(at time.Time) bool { return !at.Before(w.StartsAt) && (w.EndsAt == nil || at.Before(*w.EndsAt)) })
			}
		}
	}
	return out, nil
}

// creditSpan bounds a credit allowance's window: its usage period's length,
// a calendar month's at most 31 days.
func creditSpan(d allowances.Definition) time.Duration {
	if p := d.UsagePeriod; p.Months() > 0 {
		return time.Duration(p.Months()) * 31 * 24 * time.Hour
	}
	return time.Duration(d.UsagePeriod.Seconds()) * time.Second
}

// creditDue is when the account next falls due for a window of a credit
// allowance its usage was stamped in that has not ended: AllowanceFoldDelay
// after the earliest one ends; nil with none.
func (s *Service) creditDue(ctx context.Context, q *gen.Queries, a *usageAccount) (*time.Time, error) {
	if !IsMerchantUnit(a.currency) {
		return nil, nil
	}
	defs, err := allowances.Definitions(ctx, q, a.merchant)
	if err != nil || len(creditDefs(defs, a.currency)) == 0 {
		return nil, err
	}
	store := s.eventStore(q)
	if store == nil {
		return nil, nil
	}
	rows, err := store.CreditUsage(ctx, []billing.CustomerID{billing.CustomerID(a.customer)}, a.now)
	if err != nil {
		return nil, err
	}
	var due *time.Time
	for _, r := range rows {
		if r.EndsAt == nil || r.Units <= 0 || !slices.ContainsFunc(creditDefs(defs, a.currency), func(d allowances.Definition) bool { return d.Key == r.Key }) {
			continue
		}
		if at := r.EndsAt.Add(AllowanceFoldDelay); due == nil || at.Before(*due) {
			due = &at
		}
	}
	return due, nil
}
