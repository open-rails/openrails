package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// A period whose price fell gives back what paid its lines, never one payer's
// share to the other: the credit that paid them comes back as credit, and in
// a real currency the cash that paid them comes off what is due or is
// refunded. Each fallen period splits its fall in the proportion its lines
// were paid: the credit they took less what earlier falls gave back as
// credit (invoice_lines.credit), against what they billed. In a merchant's
// unit, what credit did not pay was the wallet's overdraft.

// priceDropSource is the line of a fall's cash moved off the draft.
const priceDropSource = "price_drop"

// fallSplit is a posting's falls split by what paid them.
type fallSplit struct {
	// credit is each fallen period's credit share, by its start in
	// microseconds; unpaid is the falls' non-credit share in all (cash in a
	// real currency, overdraft in a merchant's unit).
	credit         map[int64]int64
	creditShare    int64
	unpaid, amount int64
	// invoices carry the fallen periods' lines.
	invoices []uuid.UUID
}

// splitFalls splits the posting's falls by what paid each fallen period's
// lines, and names the invoices carrying them.
func (s *Service) splitFalls(ctx context.Context, q *gen.Queries, a *usageAccount, r *posting) (fallSplit, error) {
	out := fallSplit{credit: map[int64]int64{}}
	var periods []time.Time
	for _, p := range r.periods {
		if p.amount < 0 {
			periods = append(periods, p.start)
		}
	}
	if len(periods) == 0 {
		return out, nil
	}
	rows, err := q.ListUsagePeriodPayers(ctx, gen.ListUsagePeriodPayersParams{MerchantID: a.merchant, CustomerID: a.customer, Periods: periods, Currency: a.currency})
	if err != nil {
		return out, err
	}
	paid := make(map[int64]gen.ListUsagePeriodPayersRow, len(rows))
	for _, row := range rows {
		paid[row.PeriodStartsAt.UnixMicro()] = row
		for _, id := range row.InvoiceIds {
			if !slices.Contains(out.invoices, id) {
				out.invoices = append(out.invoices, id)
			}
		}
	}
	for _, p := range r.periods {
		if p.amount >= 0 {
			continue
		}
		fall := -p.amount
		row := paid[p.start.UnixMicro()]
		credit := min(MulDiv(fall, min(row.Credit, row.Billed), row.Billed), max(row.Credit, 0), fall)
		out.credit[p.start.UnixMicro()] = credit
		out.creditShare = addSat(out.creditShare, credit)
		out.unpaid = addSat(out.unpaid, fall-credit)
		out.amount = addSat(out.amount, fall)
	}
	slices.SortFunc(out.invoices, compareUUID)
	return out, nil
}

// creditTake is what a fall's credit share takes of one grant usage drew.
type creditTake struct {
	grant  gen.ListUsageFallGrantsRow
	amount int64
}

// creditPlan is where a fall's credit share comes back from: the grants that
// paid the fallen periods' invoices, then those usage drew since the earliest
// fallen period began, each up to what usage drew of it less what earlier
// falls gave back of it or took of it lapsed; live ones first, newest draw
// first. Credit given back lives no longer than the credit that paid: what a
// lapsed grant paid comes back not at all. What no draw explains comes back
// never lapsing.
type creditPlan struct {
	live, lapsed []creditTake
	unexplained  int64
}

// back is what of the plan comes back as credit.
func (p creditPlan) back() int64 {
	n := p.unexplained
	for _, t := range p.live {
		n = addSat(n, t.amount)
	}
	return n
}

func (s *Service) planCredit(ctx context.Context, q *gen.Queries, a *usageAccount, amount int64, invoices []uuid.UUID, since time.Time) (creditPlan, error) {
	var plan creditPlan
	if amount <= 0 {
		return plan, nil
	}
	if invoices == nil {
		invoices = []uuid.UUID{}
	}
	drawn, err := q.ListUsageFallGrants(ctx, gen.ListUsageFallGrantsParams{MerchantID: a.merchant, CustomerID: a.customer, Currency: a.currency,
		Operation: string(OpUsagePosting), InvoiceIds: invoices, Since: since})
	if err != nil {
		return plan, err
	}
	lapsed := func(g gen.ListUsageFallGrantsRow) bool { return g.ExpiresAt != nil && !g.ExpiresAt.After(a.now) }
	left := amount
	for _, gone := range []bool{false, true} {
		for _, g := range drawn {
			if left == 0 {
				break
			}
			take := min(left, g.Drawn-g.GivenBack)
			if lapsed(g) != gone || take <= 0 {
				continue
			}
			left -= take
			if gone {
				plan.lapsed = append(plan.lapsed, creditTake{grant: g, amount: take})
			} else {
				plan.live = append(plan.live, creditTake{grant: g, amount: take})
			}
		}
	}
	plan.unexplained = left
	return plan, nil
}

// giveCredit gives back, naming the draft, what of the plan comes back as
// credit beyond what the posting's rises took of it at once (netted): the
// live grants' credit lapsing with each, newest draw first, then what no draw
// explains, never lapsing; and records what it took of lapsed grants.
func (s *Service) giveCredit(ctx context.Context, q *gen.Queries, a *usageAccount, coord Coord, plan creditPlan, netted int64) error {
	invoice := a.draft.ID
	book := NewBook(q, a.merchant, func() time.Time { return a.now })
	give := plan.back() - netted
	moved := len(plan.lapsed) > 0
	for _, t := range plan.live {
		take := min(t.amount, give)
		if take <= 0 {
			break
		}
		give -= take
		if _, err := book.GiveBack(ctx, a.customer, a.currency, take, coord, fallKey(coord, t.grant), t.grant.ExpiresAt, &invoice); err != nil {
			return err
		}
		moved = true
	}
	if give > 0 {
		if _, err := book.GiveBack(ctx, a.customer, a.currency, give, coord, coord.SourceID, nil, &invoice); err != nil {
			return err
		}
		moved = true
	}
	for _, t := range plan.lapsed {
		if _, err := book.GiveBackLapsed(ctx, a.customer, a.currency, t.amount, coord, fallKey(coord, t.grant), t.grant.EffectiveAt, *t.grant.ExpiresAt, &invoice); err != nil {
			return err
		}
	}
	if !moved {
		return nil
	}
	return db.MarkBalanceChanged(ctx, q, a.merchant, a.customer, a.currency)
}

// fallKey is the once-only key of what a fall gives back of a grant usage
// drew: the posting, the grant, and the grant its credit first came from
// (itself unless it is usage given back) when known.
func fallKey(coord Coord, g gen.ListUsageFallGrantsRow) string {
	key := coord.SourceID + ":" + g.ID.String()
	origin := g.ID.String()
	if g.Source == UsageReversal {
		origin = ""
		if g.SourceID != nil {
			if parts := strings.Split(*g.SourceID, ":"); len(parts) >= 2 {
				origin = parts[len(parts)-1]
			}
		}
	}
	if origin == "" {
		return key
	}
	return key + ":" + origin
}

// returnCash returns, in a real currency, the cash share of a fall that the
// draft's own due could not take: off the customer's issued invoices still
// due, newest first, as a dated line on each; then refunded on the payments
// that paid its usage, through their rail (an item for staff where none
// can); beyond those, a staff incident. Cash never comes back as credit.
func (s *Service) returnCash(ctx context.Context, q *gen.Queries, a *usageAccount, coord Coord, amount int64) error {
	left := amount
	issued, err := q.ListIssuedUsageInvoicesDue(ctx, gen.ListIssuedUsageInvoicesDueParams{MerchantID: a.merchant, CustomerID: a.customer, Currency: a.currency})
	if err != nil {
		return err
	}
	for _, invoice := range issued {
		if left == 0 {
			break
		}
		if invoice.ID == a.draft.ID {
			continue
		}
		off := min(usage.Due(invoice), left)
		if off <= 0 {
			continue
		}
		if _, err := usage.WriteDownIssued(ctx, s.db.InTx(q), invoice, off, priceDropSource, "price drop", a.now); err != nil {
			return err
		}
		left -= off
	}
	if left > 0 {
		source, err := uuid.Parse(coord.SourceID)
		if err != nil {
			return err
		}
		paid, err := q.ListCustomerCashSettlements(ctx, gen.ListCustomerCashSettlementsParams{MerchantID: a.merchant, CustomerID: a.customer, Currency: a.currency})
		if err != nil {
			return err
		}
		for _, p := range paid {
			if left == 0 {
				break
			}
			refund := min(max(p.Settled-p.Returned-p.Reversed, 0), left)
			if refund <= 0 {
				continue
			}
			if RefundOverpaid == nil {
				return errors.New("ledger: no overpayment refunder is installed")
			}
			if err := RefundOverpaid(ctx, s.db.InTx(q), p.ID, source, refund, s.clock); err != nil {
				return err
			}
			left -= refund
		}
	}
	if left > 0 {
		raw, err := json.Marshal(map[string]any{"customer_id": a.customer.String(), "currency": a.currency, "invoice_id": a.draft.ID.String(),
			"posting": coord.SourceID, "amount": strconv.FormatInt(left, 10)})
		if err != nil {
			return err
		}
		if _, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: a.merchant, Type: incidents.ChargeUnexpected, Subject: incidents.ChargeOverpaid, Severity: incidents.High,
			Action:   "A usage price drop returned cash that no invoice was due and no payment can refund: refund the customer, and dismiss the item saying how.",
			Evidence: raw}, incidents.Item{Key: coord.SourceID, Body: raw}); err != nil {
			return err
		}
	}
	return q.AddUsagePriceDropLine(ctx, gen.AddUsagePriceDropLineParams{MerchantID: a.merchant, ID: uuidutil.NewV7(), InvoiceID: a.draft.ID, CustomerID: a.customer,
		Description: "price drop returned on earlier invoices", Source: priceDropSource, Amount: amount, Now: a.now})
}

// lineCredits is what credit paid of each of the posting's lines and running
// charges: of what rose, paid, in line order (periods in order, then the
// running charges); of each fallen period, its credit share given back
// across its falling lines.
func (r *posting) lineCredits(paid int64, fallen map[int64]int64) (lines, charges []int64) {
	lines = make([]int64, len(r.lines))
	for _, p := range r.periods {
		left := min(paid, max(p.amount, 0))
		paid -= left
		if p.amount < 0 {
			left = fallen[p.start.UnixMicro()]
		}
		for i := p.first; i < p.last && left > 0; i++ {
			switch amount := r.lines[i].Amount; {
			case p.amount > 0 && amount > 0:
				lines[i] = min(amount, left)
				left -= lines[i]
			case p.amount < 0 && amount < 0:
				back := min(-amount, left)
				lines[i] = -back
				left -= back
			}
		}
	}
	charges = make([]int64, len(r.charges))
	for i, c := range r.charges {
		charges[i] = min(c.amount, paid)
		paid -= charges[i]
	}
	return lines, charges
}
