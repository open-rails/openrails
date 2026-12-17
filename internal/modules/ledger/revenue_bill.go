package ledger

import (
	"math/big"
	"slices"
	"strings"
	"time"
)

// Bill is a completed invoice's money in its currency: its lines, what was
// settled without gateway money, and the payments that brought it money
// with their settled reversals.
type Bill struct {
	Completed time.Time
	// Lines are in position order.
	Lines   []BillLine
	NonCash int64
	// Payments are the invoice's own first, then by when each was taken.
	Payments []Payment
}

// BillLine is one line of a bill. A line that buys credit takes no money
// here: its grant holds it. A provider's positive adjustment (tax, shipping)
// is no revenue: Skip.
type BillLine struct {
	Amount int64
	Credit bool
	Skip   bool
}

// Payment is money a bill took. Credit is what of it bought the bill's
// wallet grant.
type Payment struct {
	ID        string
	At        time.Time
	Amount    int64
	Credit    int64
	Reversals []Reversal
}

// ReversalKind is what a settled reversal of a payment is.
type ReversalKind string

const (
	ReversalRefund     ReversalKind = "refund"
	ReversalChargeback ReversalKind = "chargeback"
	ReversalDisputeWon ReversalKind = "dispute_reversal"
)

// Reversal is a settled reversal of a payment: a refund or chargeback that
// took Amount, or a won dispute's recovery that brought it back.
type Reversal struct {
	ID   string
	Kind ReversalKind
	// At is when it settled; Recorded when it was stored, which orders
	// recoveries against the chargebacks they restore.
	At, Recorded time.Time
	Amount       int64
	// Reverses names the debit repaid by a credit.
	Reverses string
	// Released is the money of the credit units its adjustment withdrew from
	// the payment's own grant: its cash returns that first, out of deferral.
	Released int64
}

// Applied is a bill's money as recognition reads it: each line's moves (nil
// for a line that takes none), when the bill was paid, and postings outside
// any line (a wallet grant's consumed share a reversal took).
type Applied struct {
	Paid  time.Time
	Lines [][]Move
	// NonCash is each line's share of the non-cash settlement: an
	// adjustment at Paid against the revenue its line recognises in full.
	NonCash  []int64
	Postings []Posting
}

// taken is what one reversal took, or a recovery brought back, per part:
// unapplied cash, the wallet grant's deferred and consumed money, and each
// line; move names each line's reversal move (from 1).
type taken struct {
	returned, creditDeferred, creditContra int64
	lines                                  []int64
	move                                   []int
}

func newTaken(n int) *taken { return &taken{lines: make([]int64, n), move: make([]int, n)} }

func (t *taken) total() int64 { return t.returned + t.creditDeferred + t.creditContra + sum(t.lines) }

func (t *taken) add(o *taken) {
	t.returned += o.returned
	t.creditDeferred += o.creditDeferred
	t.creditContra += o.creditContra
	for i := range t.lines {
		t.lines[i] += o.lines[i]
	}
}

// less is what of t brought leaves, never below nothing.
func (t *taken) less(brought *taken) *taken {
	out := newTaken(len(t.lines))
	out.returned = max(t.returned-brought.returned, 0)
	out.creditDeferred = max(t.creditDeferred-brought.creditDeferred, 0)
	out.creditContra = max(t.creditContra-brought.creditContra, 0)
	for i := range t.lines {
		out.lines[i] = max(t.lines[i]-brought.lines[i], 0)
	}
	copy(out.move, t.move)
	return out
}

// share is amount of t, spread over its parts in their proportions.
func (t *taken) share(amount int64) *taken {
	weights := append([]int64{t.returned, t.creditDeferred, t.creditContra}, t.lines...)
	parts := Spread(amount, weights)
	out := newTaken(len(t.lines))
	out.returned, out.creditDeferred, out.creditContra = parts[0], parts[1], parts[2]
	copy(out.lines, parts[3:])
	copy(out.move, t.move)
	return out
}

// allocation is a bill's money per line: its net price, and the parts of it
// the non-cash settlement and each payment paid.
type allocation struct {
	net, nonCash []int64
	cash         [][]int64
}

// allocate spreads a bill's negative lines over its positive ones, then, over
// the lines not done, its non-cash settlement and each payment in turn, until
// none lacks anything. A done line takes nothing.
func allocate(amounts []int64, done []bool, receipts []int64, nonCash int64) allocation {
	a := allocation{net: make([]int64, len(amounts)), cash: make([][]int64, len(receipts))}
	positive := make([]int64, len(amounts))
	var negative int64
	for i, v := range amounts {
		if v > 0 {
			positive[i] = v
		} else {
			negative -= v
		}
	}
	off := Spread(negative, positive)
	open := make([]int64, len(amounts))
	var total int64
	for i, v := range positive {
		a.net[i] = max(v-off[i], 0)
		if !done[i] {
			open[i] = a.net[i]
			total += open[i]
		}
	}
	a.nonCash = Spread(min(nonCash, total), open)
	need := make([]int64, len(amounts))
	var left int64
	for i := range need {
		need[i] = open[i] - a.nonCash[i]
		left += need[i]
	}
	for r, amount := range receipts {
		applied := min(amount, left)
		a.cash[r] = Spread(applied, need)
		for i, part := range a.cash[r] {
			need[i] -= part
		}
		left -= applied
	}
	return a
}

// payState is one payment's money as its bill and reversals moved it.
type payState struct {
	credit, unapplied int64
	excessLoss        big.Int
	held              []int64
	// legs is what each reversal took (a recovery: brought back);
	// brought what recoveries brought back of each chargeback.
	legs        map[string]*taken
	brought     map[string]*taken
	chargebacks []Reversal
}

// recover restores bounded funding after the payment's excess loss is covered.
// The credit names its debit; when losses overlap, the remaining funding can
// sit on another debit's legs.
func (s *payState) recover(r Reversal, n int) []*taken {
	if s.legs[r.Reverses] == nil {
		return nil
	}
	amount := r.Amount
	var remaining big.Int
	remaining.SetInt64(amount)
	if s.excessLoss.Cmp(&remaining) >= 0 {
		s.excessLoss.Sub(&s.excessLoss, &remaining)
		return nil
	}
	amount -= s.excessLoss.Int64()
	s.excessLoss.SetInt64(0)
	var out []*taken
	take := func(id string) {
		b := s.brought[id]
		if b == nil {
			b = newTaken(n)
			s.brought[id] = b
		}
		l := s.legs[id].less(b)
		portion := min(amount, l.total())
		if portion > 0 {
			part := l.share(portion)
			b.add(part)
			out = append(out, part)
			amount -= portion
		}
	}
	take(r.Reverses)
	for _, c := range s.chargebacks {
		if amount == 0 {
			break
		}
		if c.ID != r.Reverses {
			take(c.ID)
		}
	}
	return out
}

// Apply allocates a bill's money as it was applied: each line's net of the
// negative lines, the non-cash settlement, then each payment in turn until
// no line lacks anything; the bill is paid when the last money it took
// arrived, or when it completed if earlier. A reversal takes the payment's
// wallet grant first, then its unapplied cash, then each line it funds pro
// rata; a recovery brings back its chargeback's parts in their proportions.
// Reversals settled before the bill completed take credit and unapplied cash
// only.
func (b Bill) Apply() Applied {
	n := len(b.Lines)
	amounts, done := make([]int64, n), make([]bool, n)
	for i, l := range b.Lines {
		if l.Skip || l.Credit {
			done[i] = true
			continue
		}
		amounts[i] = l.Amount
	}
	ps := make([]*payState, len(b.Payments))
	for r, p := range b.Payments {
		credit := min(max(p.Credit, 0), p.Amount)
		ps[r] = &payState{credit: credit, unapplied: p.Amount - credit, held: make([]int64, n), legs: map[string]*taken{}, brought: map[string]*taken{}}
	}
	out := Applied{Lines: make([][]Move, n)}
	applied := false
	preCompletionChanged := false
	var cachedAlloc *allocation
	apply := func() {
		var a allocation
		if cachedAlloc != nil && !preCompletionChanged {
			a = *cachedAlloc
		} else {
			receipts := make([]int64, len(b.Payments))
			for r := range b.Payments {
				receipts[r] = max(ps[r].unapplied, 0)
			}
			a = allocate(amounts, done, receipts, b.NonCash)
		}
		var last time.Time
		for r, p := range b.Payments {
			if c := sum(a.cash[r]); c > 0 {
				ps[r].unapplied -= c
				for i, v := range a.cash[r] {
					ps[r].held[i] += v
				}
				if p.At.After(last) {
					last = p.At
				}
			}
		}
		paid := b.Completed
		if !last.IsZero() && last.Before(paid) {
			paid = last
		}
		out.Paid = paid.UTC().Truncate(time.Microsecond)
		for i := range n {
			funded := a.nonCash[i]
			for r := range b.Payments {
				funded += a.cash[r][i]
			}
			if funded > 0 {
				out.Lines[i] = append(out.Lines[i], Move{At: out.Paid, Amount: funded})
			}
		}
		out.NonCash = a.nonCash
		applied = true
	}

	type event struct {
		payment int
		r       Reversal
	}
	var events []event
	for i, p := range b.Payments {
		for _, r := range p.Reversals {
			events = append(events, event{i, r})
		}
	}
	if len(events) == 0 {
		apply()
		return out
	}
	slices.SortStableFunc(events, func(x, y event) int {
		if c := x.r.At.Compare(y.r.At); c != 0 {
			return c
		}
		if c := x.r.Recorded.Compare(y.r.Recorded); c != 0 {
			return c
		}
		// At one instant a recovery follows the chargebacks it may restore.
		if xw, yw := x.r.Kind == ReversalDisputeWon, y.r.Kind == ReversalDisputeWon; xw != yw {
			if xw {
				return 1
			}
			return -1
		}
		return strings.Compare(x.r.ID, y.r.ID)
	})
	// Effective completion is when the last payment that funds the bill
	// arrived, or b.Completed if earlier, matching out.Paid in apply().
	// Cache the allocation so apply() reuses it directly whenever no reversal
	// precedes completion.
	completed := b.Completed
	if len(b.Payments) > 0 {
		receipts := make([]int64, len(b.Payments))
		for r := range b.Payments {
			receipts[r] = max(ps[r].unapplied, 0)
		}
		a := allocate(amounts, done, receipts, b.NonCash)
		cachedAlloc = &a
		var last time.Time
		for r, p := range b.Payments {
			if sum(a.cash[r]) > 0 && p.At.After(last) {
				last = p.At
			}
		}
		if !last.IsZero() && last.Before(completed) {
			completed = last
		}
	}
	completed = completed.UTC().Truncate(time.Microsecond)
	for _, e := range events {
		at := e.r.At.UTC().Truncate(time.Microsecond)
		if !applied && !at.Before(completed) {
			apply()
		}
		s := ps[e.payment]
		beforeUnapplied := s.unapplied
		switch e.r.Kind {
		case ReversalRefund, ReversalChargeback:
			account := Refunds
			if e.r.Kind == ReversalChargeback {
				account = Chargebacks
			}
			t := newTaken(n)
			x := e.r.Amount
			if c := min(x, max(s.credit, 0)); c > 0 {
				released := max(e.r.Released, 0)
				t.creditDeferred = min(c, released)
				t.creditContra = c - t.creditDeferred
				// Money the adjustment withdrew beyond the cash returned
				// leaves deferral with no cash.
				out.Postings = appendPosting(out.Postings, at, account, released-t.creditDeferred)
				out.Postings = appendPosting(out.Postings, at, account, -t.creditContra)
				s.credit -= c
				x -= c
			}
			fromUnapplied := min(x, max(s.unapplied, 0))
			parts := Spread(min(x-fromUnapplied, sum(s.held)), s.held)
			t.returned = fromUnapplied
			s.unapplied -= fromUnapplied
			s.excessLoss.Add(&s.excessLoss, big.NewInt(x-fromUnapplied-sum(parts)))
			for i, v := range parts {
				if v > 0 {
					s.held[i] -= v
					t.lines[i] = v
					out.Lines[i] = append(out.Lines[i], Move{At: at, Amount: -v, Account: account})
					t.move[i] = len(out.Lines[i])
				}
			}
			s.legs[e.r.ID] = t
			if e.r.Kind == ReversalChargeback {
				s.chargebacks = append(s.chargebacks, e.r)
			}
		case ReversalDisputeWon:
			for _, part := range s.recover(e.r, n) {
				s.unapplied += part.returned + part.creditDeferred
				s.credit += part.creditContra
				out.Postings = appendPosting(out.Postings, at, Chargebacks, part.creditContra)
				for i, v := range part.lines {
					if v > 0 {
						s.held[i] += v
						out.Lines[i] = append(out.Lines[i], Move{At: at, Amount: v, Account: Chargebacks, Of: part.move[i]})
					}
				}
			}
		}
		if !applied && s.unapplied != beforeUnapplied {
			preCompletionChanged = true
		}
	}
	if !applied {
		apply()
	}
	return out
}

func appendPosting(ps []Posting, at time.Time, account Account, amount int64) []Posting {
	if amount == 0 {
		return ps
	}
	return append(ps, Posting{At: at, Account: account, Amount: amount})
}
