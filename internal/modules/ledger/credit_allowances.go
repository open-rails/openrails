package ledger

import (
	"context"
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
// issued for windows starting at or after from, and for any that never ends.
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
		g := creditGrant{window: allowances.Window{StartsAt: r.EffectiveAt.UTC(), Open: true}, issued: r.Amount - r.CarriedAmount, remaining: r.Remaining, expired: r.Expired}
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

// creditLookback is how far back a customer's credit stamps and grants are
// read: as long as the store keeps a stamp.
const creditLookback = eventstore.CreditRowsKept

// IssueAllowanceCredit issues, in q's transaction at now, the grants the
// customer's credit allowances in unit owe it: for each window its usage in
// the unit was stamped in, and with current the window now falls in (a read
// or spend of the wallet). A window's grant holds the most the customer's
// levels gave it at any instant of the window so far, less what it issued
// before; its first grant adds what the window before carried over. Windows
// issue in order, each once what lapsed before its start has settled
// (Book.expireLapsedBy), so a carry reads the remaining the window before
// ended with and each window's usage posts against its own grant. It takes
// the units lock when a unit's first grant may follow, then the customer's.
func (s *Service) IssueAllowanceCredit(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, unit string, now time.Time, current bool) error {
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
	if !queued && !current {
		return nil
	}
	if store := svc.eventStore(q); store != nil && queued {
		rows, err := store.CreditUsage(ctx, []billing.CustomerID{billing.CustomerID(customer)}, now.Add(-creditLookback))
		if err != nil {
			return err
		}
		for _, r := range rows {
			if r.Units > 0 {
				stamps[r.Key] = append(stamps[r.Key], r.StartsAt)
			}
		}
	}
	from := now.Add(-creditLookback)
	grants, err := readCreditGrants(ctx, q, merchantID, []uuid.UUID{customer}, unit, from)
	if err != nil {
		return err
	}
	readers, err := svc.allowanceReaders(ctx, q, merchantID, []uuid.UUID{customer}, defs, now)
	if err != nil {
		return err
	}
	reader := readers[customer]
	// What each allowance owes: its stamped windows, and the current one.
	type due struct {
		def     allowances.Definition
		anchors allowances.Anchors
		window  allowances.Window
	}
	var dues []due
	historyFrom := now
	for _, d := range defs {
		anchors, err := reader.Anchors(ctx, d)
		if err != nil {
			return err
		}
		known := windowsOf(grants[customer][d.Key])
		used, err := allowances.CreditUsed(d, anchors, known, stamps[d.Key])
		if err != nil {
			return err
		}
		if current {
			w, err := allowances.CreditWindow(d, anchors, allowances.LatestWindow(slices.Concat(known, used), now), now)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(used, func(u allowances.Window) bool { return u.StartsAt.Equal(w.StartsAt) }) {
				used = append(used, w)
			}
		}
		for _, w := range used {
			// A window before the stamps kept was settled when they were.
			if w.EndsAt != nil && w.EndsAt.Before(from) {
				continue
			}
			dues = append(dues, due{d, anchors, w})
			if w.StartsAt.Before(historyFrom) {
				historyFrom = w.StartsAt
			}
		}
	}
	if len(dues) == 0 {
		return nil
	}
	slices.SortStableFunc(dues, func(a, b due) int { return a.window.StartsAt.Compare(b.window.StartsAt) })
	keys := make([]string, len(defs))
	for i, d := range defs {
		keys[i] = d.Key
	}
	versions, err := allowances.LoadVersions(ctx, q, merchantID, keys)
	if err != nil {
		return err
	}
	history, err := svc.levelHistory(ctx, q, merchantID, []uuid.UUID{customer}, historyFrom)
	if err != nil {
		return err
	}
	for _, d := range dues {
		level := reader.CreditLevel(d.def, versions[d.def.Key], history[customer], d.window, now)
		issued := inWindow(grants[customer][d.def.Key], d.window.StartsAt)
		have := issuedLevel(issued)
		if level.Amount <= have {
			continue
		}
		carried := int64(0)
		if len(issued) == 0 && !allowances.Never(d.def.UsagePeriod) {
			// The usage before the window posts first, against the grants it
			// fell in (each lapsed one at its lapse): the window's grant pays
			// for none of it, and the window before ends with its remaining.
			if err := book.settleBefore(ctx, customer, unit, d.window.StartsAt); err != nil {
				return err
			}
			if grants, err = readCreditGrants(ctx, q, merchantID, []uuid.UUID{customer}, unit, from); err != nil {
				return err
			}
			prior, err := previousWindow(d.def, d.anchors, d.window, grants[customer][d.def.Key])
			if err != nil {
				return err
			}
			var remaining int64
			for _, g := range prior {
				remaining = satAdd(remaining, g.expired)
			}
			carried = level.Terms().Carry(remaining)
		}
		sourceID := allowances.CreditSourceID(d.def.Key, d.window.StartsAt, 0)
		if len(issued) > 0 {
			sourceID = allowances.CreditSourceID(d.def.Key, d.window.StartsAt, level.Amount)
		}
		// A settlement above may have issued it (a nested wallet use).
		if _, err := q.GetWalletGrantBySourceID(ctx, gen.GetWalletGrantBySourceIDParams{MerchantID: merchantID, CustomerID: customer, SourceID: sourceID}); err == nil {
			continue
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		description := fmt.Sprintf("%s from %s", d.def.Key, d.window.StartsAt.Format(time.RFC3339))
		if d.window.EndsAt != nil {
			description += " to " + d.window.EndsAt.Format(time.RFC3339)
		}
		grant, err := book.Issue(ctx, Issue{Customer: customer, Currency: unit, Amount: satAdd(level.Amount-have, carried), Funding: Grant,
			Source: allowances.CreditSource, SourceID: sourceID, Invoker: "openrails", Description: &description,
			EffectiveAt: d.window.StartsAt, ExpiresAt: d.window.EndsAt, Carried: &carried})
		if err != nil {
			return fmt.Errorf("ledger: issue allowance %q's credit for %s: %w", d.def.Key, d.window.StartsAt.Format(time.RFC3339), err)
		}
		if grants[customer] == nil {
			grants[customer] = map[string][]creditGrant{}
		}
		grants[customer][d.def.Key] = append(grants[customer][d.def.Key], creditGrant{window: d.window, issued: grant.Amount - carried, remaining: grant.Amount})
	}
	return nil
}

// previousWindow are the grants of the window before w: the one ending
// where w starts, or for a first-use period the last one opened before it.
func previousWindow(d allowances.Definition, anchors allowances.Anchors, w allowances.Window, grants []creditGrant) ([]creditGrant, error) {
	var start time.Time
	if d.UsagePeriod.FirstUse() {
		last := allowances.LatestWindow(windowsOf(grants), w.StartsAt.Add(-time.Microsecond))
		if last == nil {
			return nil, nil
		}
		start = last.StartsAt
	} else {
		if allowances.Never(d.UsagePeriod) {
			return nil, nil
		}
		prev, err := allowances.CreditWindow(d, anchors, nil, w.StartsAt.Add(-time.Microsecond))
		if err != nil {
			return nil, err
		}
		start = prev.StartsAt
	}
	return inWindow(grants, start), nil
}

// unissuedCredit is what the customers' credit allowances in unit owe each
// for the window now falls in and have not issued: the most its levels gave
// it there so far, with the carry of a window before that has settled, less
// what the window issued. Read for all of them at once and written nowhere:
// views and gates count it as held until a read, spend or posting issues it.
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
	readers, err := s.allowanceReaders(ctx, q, merchantID, customers, defs, now)
	if err != nil {
		return nil, err
	}
	// The windows before the current ones are read too, for their carry.
	from := now
	anchors := map[uuid.UUID]map[string]allowances.Anchors{}
	for _, c := range customers {
		anchors[c] = map[string]allowances.Anchors{}
		for _, d := range defs {
			a, err := readers[c].Anchors(ctx, d)
			if err != nil {
				return nil, err
			}
			anchors[c][d.Key] = a
			if allowances.Never(d.UsagePeriod) {
				continue
			}
			start := now.Add(-2 * creditSpan(d))
			if !d.UsagePeriod.FirstUse() {
				w, err := allowances.CreditWindow(d, a, nil, now)
				if err != nil {
					return nil, err
				}
				start = w.StartsAt.Add(-creditSpan(d))
			}
			if start.Before(from) {
				from = start
			}
		}
	}
	grants, err := readCreditGrants(ctx, q, merchantID, customers, unit, from)
	if err != nil {
		return nil, err
	}
	keys := make([]string, len(defs))
	for i, d := range defs {
		keys[i] = d.Key
	}
	versions, err := allowances.LoadVersions(ctx, q, merchantID, keys)
	if err != nil {
		return nil, err
	}
	historyFrom := from
	if slices.ContainsFunc(defs, func(d allowances.Definition) bool { return allowances.Never(d.UsagePeriod) }) {
		historyFrom = allowances.Epoch
	}
	history, err := s.levelHistory(ctx, q, merchantID, customers, historyFrom)
	if err != nil {
		return nil, err
	}
	for _, c := range customers {
		reader := readers[c]
		for _, d := range defs {
			issued := grants[c][d.Key]
			w, err := allowances.CreditWindow(d, anchors[c][d.Key], allowances.LatestWindow(windowsOf(issued), now), now)
			if err != nil {
				return nil, err
			}
			level := reader.CreditLevel(d, versions[d.Key], history[c], w, now)
			mine := inWindow(issued, w.StartsAt)
			owed := level.Amount - issuedLevel(mine)
			if owed <= 0 {
				continue
			}
			if len(mine) == 0 {
				if prior, err := previousWindow(d, anchors[c][d.Key], w, issued); err == nil && len(prior) > 0 && settled(prior, now) {
					var remaining int64
					for _, g := range prior {
						remaining = satAdd(remaining, g.expired)
					}
					owed = satAdd(owed, level.Terms().Carry(remaining))
				}
			}
			out[c] = satAdd(out[c], owed)
		}
	}
	return out, nil
}

// creditSpan bounds a credit allowance's window: its usage period's length,
// a billing period's at most a month.
func creditSpan(d allowances.Definition) time.Duration {
	switch p := d.UsagePeriod; {
	case p.Seconds() > 0:
		return time.Duration(p.Seconds()) * time.Second
	case p.Months() > 0:
		return time.Duration(p.Months()) * 31 * 24 * time.Hour
	}
	return 31 * 24 * time.Hour
}

// settled reports grants that all lapsed by now and expired what was left.
func settled(grants []creditGrant, now time.Time) bool {
	for _, g := range grants {
		if g.window.EndsAt == nil || g.window.EndsAt.After(now) || g.remaining > 0 {
			return false
		}
	}
	return true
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
