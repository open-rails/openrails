package openrails

import (
	"fmt"
	"sync"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/gateview"
	"github.com/open-rails/openrails/internal/modules/allowances"
)

// View bounds. None is a setting: the bound holds for any value, and only
// speed depends on them.
const (
	// viewFresh is how long a line decides freely after the sync that
	// answered it was sent; past it, its customer's requests are decided one
	// at a time until a sync answers again.
	viewFresh = 2 * allowances.SyncInterval
	// viewKeep is how long a view no request uses is kept.
	viewKeep = 10 * time.Minute
	// maxGateViews bounds the views a gate keeps; past it the least recently
	// used go.
	maxGateViews = 10_000
	// maxGateSets bounds the cached attributes-to-allowance-set map.
	maxGateSets = 100_000
)

type viewKey struct {
	customer billing.CustomerID
	currency string
}

// customerViews is everything a gate decides one customer's requests on:
// its currency views and the quota state they share, its allowance sets by
// request attributes, its pricing, and the unit scales its answers were read
// at. Its lock makes each request take from every allowance or from none, and
// a sync replaces all it answered of the customer at once under it.
type customerViews struct {
	id         billing.CustomerID
	mu         sync.Mutex
	currencies map[string]*custView
	quotas     map[quotaKey]*lineState
	sets       map[string]*parsedAllowanceSet
	prices     map[priceKey]*pricing
	scales     map[string]int
	// dropped is a customer evict let go: a decision holding it finds no view.
	dropped bool
}

type quotaKey struct{ allowance, unit, meter string }

// custView is the gate's view of one customer in one currency. Balances
// belong to this currency; resource allowance lines are shared by the customer.
type custView struct {
	*customerViews
	key     viewKey
	lines   map[string]*lineState
	visible []string
	// probing is a stale view deciding its one request until a sync answers.
	probing bool
	// tickets counts its open tickets, whose takes may sit in a window an
	// answer has since moved its line out of: evict keeps the view while any
	// is open.
	tickets int
	used    time.Time
	// malformed is why the last answer could not be read: it decides nothing
	// until an answer reads.
	malformed error
}

// parsedAllowanceSet holds a synced AllowanceSet with its CreditLine parsed to
// internal native units for hot-path admission decisions.
type parsedAllowanceSet struct {
	billing.AllowanceSet
	creditLine int64
}

// parseAllowanceSet reads a set's credit line, refusing one it cannot read
// exactly: never 0 in its place.
func parseAllowanceSet(s billing.AllowanceSet, unitScales map[string]int) (parsedAllowanceSet, error) {
	out := parsedAllowanceSet{AllowanceSet: s}
	if s.CreditLine == "" {
		return out, nil
	}
	n, err := parseAmount(s.CreditLine, string(s.Currency), unitScales)
	if err != nil {
		return out, fmt.Errorf("openrails: gate: allowance set credit_line: %w", err)
	}
	out.creditLine = n
	return out, nil
}

// parseAmount reads an answer's amount in unit at its scale.
func parseAmount(d catalog.Decimal, unit string, unitScales map[string]int) (int64, error) {
	scale, known := gateUnitScale(unitScales, unit)
	if !known {
		return 0, fmt.Errorf("no scale for %q", unit)
	}
	return d.ParseInt64(scale)
}

type parsedViewWindow struct {
	StartsAt  *time.Time
	EndsAt    *time.Time
	Remaining int64
}

type parsedViewAllowance struct {
	Allowance      string
	Meter          string
	Unit           string
	Scale          int
	Capacity       int64
	Used           int64
	Held           int64
	Remaining      int64
	DrainPerHour   int64
	WindowStartsAt *time.Time
	WindowEndsAt   *time.Time
	ResetsAt       *time.Time
	UsagePeriod    *catalog.UsagePeriod
	Overage        catalog.Overage
	Overrun        catalog.Overrun
	Next           *parsedViewWindow
}

// parseViewAllowance reads a line's amounts at its unit's scale; one it
// cannot read refuses the line, never reads as 0.
func parseViewAllowance(a billing.ViewAllowance, unitScales map[string]int) (parsedViewAllowance, error) {
	scale, _ := gateUnitScale(unitScales, a.Unit)
	var bad error
	parse := func(field string, d catalog.Decimal) int64 {
		if d == "" || bad != nil {
			return 0
		}
		n, err := parseAmount(d, a.Unit, unitScales)
		if err != nil {
			bad = fmt.Errorf("openrails: gate: allowance %q %s: %w", a.Allowance, field, err)
		}
		return n
	}
	out := parsedViewAllowance{
		Allowance:      a.Allowance,
		Meter:          a.Meter,
		Unit:           a.Unit,
		Scale:          scale,
		Capacity:       parse("capacity", a.Capacity),
		Used:           parse("used", a.Used),
		Held:           parse("held", a.Held),
		Remaining:      parse("remaining", a.Remaining),
		DrainPerHour:   parse("drain_per_hour", a.DrainPerHour),
		WindowStartsAt: a.WindowStartsAt,
		WindowEndsAt:   a.WindowEndsAt,
		ResetsAt:       a.ResetsAt,
		UsagePeriod:    a.UsagePeriod,
		Overage:        a.Overage,
		Overrun:        a.Overrun,
	}
	if a.Next != nil {
		out.Next = &parsedViewWindow{
			StartsAt:  a.Next.StartsAt,
			EndsAt:    a.Next.EndsAt,
			Remaining: parse("next.remaining", a.Next.Remaining),
		}
	}
	return out, bad
}

// lineState is the last answer for one allowance and what the gate has held in
// its windows. The key, unit and meter are immutable so pricing uses them
// outside the customer's lock.
type lineState struct {
	key, unit, meter string
	line             parsedViewAllowance
	// asOf is when the sync that answered the line was sent, by the gate's
	// clock; answeredAt the view's own instant, by OpenRails'; version,
	// coveredSeq and ownSeq are server-ordered transaction sequences; epoch
	// is the SharedEpoch sent on the sync that answered the line.
	asOf, answeredAt            time.Time
	version, coveredSeq, ownSeq int64
	epoch                       string
	// cur is the line's window as answered (no bounds: one that never ends);
	// next the window after it, once the gate decided in it.
	cur, next *span
}

// span is one window of a line and what the gate has in it: open tickets'
// takes and captured usage not yet settled. base and avail bound offline
// spending: what the gate had in it when the view was answered, and what
// was left for every gate's new requests (below zero when nothing was), of
// which each gate spends its share.
type span struct {
	start, end   *time.Time
	remaining    int64
	open, unsent int64
	base, avail  int64
}

// held is what the gate holds in the window: its open tickets' takes and
// its unsettled usage.
func (s *span) held() int64 { return s.open + s.unsent }

// take is what a decision took from one window of one allowance; allowance and
// unit name it without the view's lock.
type take struct {
	line            *lineState
	span            *span
	cost            int64
	allowance, unit string
	scale           int
	// key is the line's in the shared view, when it decided the take.
	key string
}

func takeOf(l *lineState, s *span, cost int64) take {
	return take{line: l, span: s, cost: cost, allowance: l.key, unit: l.unit, scale: l.line.Scale}
}

func newCustomerViews(id billing.CustomerID) *customerViews {
	return &customerViews{id: id, currencies: map[string]*custView{}, quotas: map[quotaKey]*lineState{},
		sets: map[string]*parsedAllowanceSet{}, prices: map[priceKey]*pricing{}, scales: map[string]int{}}
}

func (c *customerViews) view(k viewKey) *custView {
	v := c.currencies[k.currency]
	if v == nil {
		v = &custView{customerViews: c, key: k, lines: map[string]*lineState{}}
		c.currencies[k.currency] = v
	}
	return v
}

func before(now time.Time, end *time.Time) bool { return end == nil || now.Before(*end) }

// spanAt is the line's window a request at now counts in: the answered one
// while it lasts, else the next the view named. ok is false when the gate
// does not know it.
func (l *lineState) spanAt(now time.Time) (*span, bool) {
	if l.cur != nil && before(now, l.cur.end) {
		return l.cur, true
	}
	if l.next != nil && (l.next.start == nil || !now.Before(*l.next.start)) && before(now, l.next.end) {
		return l.next, true
	}
	if l.line.Next == nil || l.line.Next.StartsAt == nil {
		return nil, false
	}
	s := &span{start: l.line.Next.StartsAt, end: l.line.Next.EndsAt, remaining: l.line.Next.Remaining}
	if now.Before(*s.start) || !before(now, s.end) {
		return nil, false
	}
	s.avail = s.remaining
	l.next = s
	return l.next, true
}

// room is what the window leaves for a request at now: the answered
// remaining, less what the gate holds in it, drained by running
// charges or refilled by a rate allowance since the answer. The balance also has
// its credit line.
func (l *lineState) room(s *span, now time.Time, creditLine int64) int64 {
	r := s.remaining
	if s == l.cur && l.line.UsagePeriod != nil && l.line.UsagePeriod.Rate() {
		level := allowances.RateLevel(l.line.Used, l.line.Capacity, l.line.UsagePeriod.Seconds(), l.asOf, now)
		r = l.line.Capacity - level - l.line.Held
	}
	if l.line.Allowance == catalog.BalanceAllowance {
		r = satAdd(r, -drained(l.line.DrainPerHour, now.Sub(l.asOf)))
		r = satAdd(r, creditLine)
	}
	return satAdd(r, -s.held())
}

func drained(perHour int64, d time.Duration) int64 {
	if perHour <= 0 || d <= 0 {
		return 0
	}
	n, err := ceilMulDiv(perHour, int64(d), int64(time.Hour))
	if err != nil {
		return maxGateAmount
	}
	return n
}

// share is this gate's part of what was left for every gate's new requests
// when the view was answered. The balance includes its credit line and
// accounts for charges since the answer.
func (l *lineState) share(s *span, set parsedAllowanceSet, now time.Time, gates int) int64 {
	pool := s.avail
	if l.key == catalog.BalanceAllowance {
		pool = satAdd(pool, set.creditLine)
		pool = satAdd(pool, -drained(l.line.DrainPerHour, now.Sub(l.asOf)))
	}
	return max(pool, 0) / int64(max(gates, 1))
}

// verdict is what a view decides of a request.
type verdict uint8

const (
	verdictLocal verdict = iota
	verdictRefuse
	verdictCold
	verdictWait
	verdictShort
)

// outage is what a gate knows of OpenRails being unreachable: since when
// (zero while it is reachable), and how many gates were live at its last
// answer.
type outage struct {
	since time.Time
	gates int
}

func (o outage) on() bool { return !o.since.IsZero() }

// decision is a view's verdict on one request and, admitted, its takes; err
// is a request its pricing refused.
type decision struct {
	verdict verdict
	refusal *billing.Refusal
	takes   []take
	err     error
	// shared are the lines the shared view decides, after the view.
	shared []sharedClaim
}

// pricer is what a request takes of each allowance, given what of each
// meter's usage allowances with overage charge still include.
type pricer func(included free) ([]int64, error)

// fixedCosts prices a request whatever is included.
func fixedCosts(costs []int64) pricer { return func(free) ([]int64, error) { return costs, nil } }

// charges reports a line of an allowance with overage charge: it includes
// what fits and refuses nothing.
func (l *lineState) charges() bool { return l.line.Overage == catalog.OverageCharge }

// included is what the charge lines among lines, in spans at now, still
// include of each meter's usage: the least room any of them that gives the
// customer an amount has.
func included(lines []*lineState, spans []*span, now time.Time) free {
	return func(meter string) int64 {
		room, found := int64(0), false
		for i, l := range lines {
			if !l.charges() || l.meter != meter || spans[i] == nil || l.line.Capacity == 0 {
				continue
			}
			if r := max(l.room(spans[i], now, 0), 0); !found || r < room {
				room = r
			}
			found = true
		}
		return room
	}
}

// decideLocked takes a request's costs from every allowance its set claims,
// or from none, against the view less what the gate holds: an allowance
// refuses a request that does not fit it, and the first refusal in the set's
// order wins; one with overage charge refuses nothing, and its money costs
// only what is past it. Nothing is decided on the server, so what other gates
// admit unseen may take an allowance past its line, by about what they admit
// in four sync intervals. Offline, an allowance fits only within the gate's
// share of it, of a view answered about when the outage began. A stale view
// decides one request (probe) and holds the rest for a sync. The customer's
// lock is held.
//
// With a shared view every take (current or next window) is keyed there.
// Claiming, the view takes it without deciding it and the shared view
// decides; otherwise the shared view is told of it.
func (v *custView) decideLocked(set parsedAllowanceSet, price pricer, now time.Time, down outage, sh *sharedDecide) decision {
	offline := down.on()
	v.used = now
	if v.malformed != nil {
		return decision{err: v.malformed}
	}
	lines := make([]*lineState, len(set.Allowances))
	stale := false
	for i, key := range set.Allowances {
		if lines[i] = v.lines[key]; lines[i] == nil {
			return decision{verdict: verdictCold}
		}
		stale = stale || now.Sub(lines[i].asOf) > viewFresh
	}
	if stale && !offline && v.probing {
		return decision{verdict: verdictWait}
	}
	out := decision{verdict: verdictLocal}
	takes := make([]take, len(lines))
	spans := make([]*span, len(lines))
	for i, l := range lines {
		s, ok := l.spanAt(now)
		if !ok {
			return decision{verdict: verdictCold}
		}
		spans[i] = s
	}
	costs, err := price(included(lines, spans, now))
	if err != nil {
		return decision{err: err}
	}
	for i, l := range lines {
		s, c := spans[i], costs[i]
		awp := l.line.Overrun == catalog.OverrunAdmitWhilePositive
		takes[i] = takeOf(l, s, c)
		if l.charges() {
			continue
		}
		if sh != nil {
			takes[i].key = sharedKey(sh.sv, sh.customer, l, s)
			if sh.claim {
				claim := sharedClaim{Claim: gateview.Claim{Key: takes[i].key, Cost: c, WhilePositive: awp, Answer: sharedAnswer(l, s)}, line: l, span: s}
				if l.key == catalog.BalanceAllowance {
					claim.Credit = set.creditLine
				}
				out.shared = append(out.shared, claim)
				continue
			}
		}
		r := l.room(s, now, set.creditLine)
		if awp && r <= 0 || !awp && r < c {
			if out.verdict != verdictRefuse {
				out = decision{verdict: verdictRefuse, refusal: refusalOf(set, l, s, now)}
			}
			continue
		}
		if out.verdict == verdictRefuse {
			continue
		}
		if offline {
			// A view older than the outage does not know what was left.
			if l.asOf.Before(down.since.Add(-viewFresh)) {
				out.verdict = verdictShort
				continue
			}
			spent := satAdd(s.held(), -s.base)
			share := l.share(s, set, now, down.gates)
			if awp && spent >= share || !awp && satAdd(spent, c) > share {
				out.verdict = verdictShort
			}
			continue
		}
	}
	if out.verdict != verdictLocal {
		return out
	}
	if stale && !offline {
		v.probing = true
	}
	out.takes = takes
	for _, t := range out.takes {
		t.span.open = satAdd(t.span.open, t.cost)
		if !sh.claiming() {
			sh.sv.Move(t.key, t.cost)
		}
	}
	v.tickets++
	return out
}

// refusalOf is the refusal an allowance answers: the affordability code for
// balance, allowance_not_granted for one that gives the customer none, or
// allowance_exhausted with the resource allowance and its reset.
func refusalOf(set parsedAllowanceSet, l *lineState, s *span, now time.Time) *billing.Refusal {
	if l.key == catalog.BalanceAllowance {
		return &billing.Refusal{DenyCode: set.BalanceDenyCode}
	}
	key := l.line.Allowance
	if l.line.Capacity == 0 {
		return &billing.Refusal{DenyCode: billing.DenyAllowanceNotGranted, Allowance: &key}
	}
	out := &billing.Refusal{DenyCode: billing.DenyAllowanceExhausted, Allowance: &key, ResetsAt: l.line.ResetsAt}
	if s.end != nil {
		out.ResetsAt = s.end
	}
	if out.ResetsAt != nil {
		retry := ceilSeconds(out.ResetsAt.Sub(now))
		out.RetryAfterSeconds = &retry
	}
	return out
}

func ceilSeconds(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	s := int64(d / time.Second)
	if d%time.Second > 0 {
		s++
	}
	return s
}

// parsedView is an answer's view read at its units' scales, before any
// lock; err is why it could not be read.
type parsedView struct {
	lines      []parsedViewAllowance
	asOf       time.Time
	version    int64
	coveredSeq int64
	ownSeq     int64
	epoch      string
	err        error
}

// parseView reads an answer's view whole, or not at all.
func parseView(view billing.View, unitScales map[string]int, commitSeq int64, epoch string) parsedView {
	out := parsedView{
		lines:      make([]parsedViewAllowance, len(view.Allowances)),
		asOf:       view.AsOf,
		version:    view.Version,
		coveredSeq: view.CoveredSeq,
		ownSeq:     commitSeq,
		epoch:      epoch,
	}
	for i, raw := range view.Allowances {
		var err error
		if out.lines[i], err = parseViewAllowance(raw, unitScales); err != nil {
			return parsedView{err: err}
		}
	}
	return out
}

// apply takes in a sync's answer for the view, read by parseView, sent at
// sent by the gate's clock. A line keeps its window (and what the gate has in
// it) while the answer names the same one; a tile or session the gate already
// moved into becomes the answered window. An answer with an amount it cannot
// read is taken whole or not at all: the view then decides nothing until one
// reads. The customer's lock is held.
func (v *custView) apply(view parsedView, sent time.Time) {
	v.probing = false
	if v.used.IsZero() {
		v.used = sent
	}
	if view.err != nil {
		v.malformed = view.err
		return
	}
	v.malformed = nil
	v.visible = v.visible[:0]
	for _, nl := range view.lines {
		key := quotaKey{allowance: nl.Allowance, unit: nl.Unit, meter: nl.Meter}
		var l *lineState
		if nl.Allowance == catalog.BalanceAllowance {
			l = v.lines[nl.Allowance]
		} else {
			l = v.quotas[key]
		}
		if l == nil {
			l = &lineState{key: key.allowance, unit: key.unit, meter: key.meter}
			if nl.Allowance != catalog.BalanceAllowance {
				v.quotas[key] = l
			}
		}
		v.lines[nl.Allowance] = l
		v.visible = append(v.visible, nl.Allowance)
		same := l.cur != nil && sameTime(l.cur.start, nl.WindowStartsAt)
		var cur *span
		switch {
		case same:
			cur = l.cur
		case l.next != nil && nl.WindowStartsAt != nil && sameTime(l.next.start, nl.WindowStartsAt):
			cur, l.next = l.next, nil
		default:
			cur = &span{}
		}
		cur.start, cur.end, cur.remaining = nl.WindowStartsAt, nl.WindowEndsAt, nl.Remaining
		l.cur, l.line, l.asOf, l.answeredAt = cur, nl, sent, view.asOf
		l.version, l.coveredSeq, l.ownSeq, l.epoch = view.version, view.coveredSeq, view.ownSeq, view.epoch
		for _, s := range []*span{cur, l.next} {
			if s != nil {
				s.base, s.avail = s.held(), l.room(s, sent, 0)
			}
		}
	}
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// freeOfLocked is what the charge lines among lines still include of each
// meter's usage, as the view stands now, with what own (a ticket's takes)
// holds of each given back. The customer's lock is held.
func (v *custView) freeOfLocked(lines []*lineState, now time.Time, own []take) free {
	rooms := map[string]int64{}
	found := map[string]bool{}
	for _, l := range lines {
		s, ok := l.spanAt(now)
		if !ok || !l.charges() || l.line.Capacity == 0 {
			continue
		}
		r := l.room(s, now, 0)
		for _, t := range own {
			if t.line == l && t.span == s {
				r = satAdd(r, t.cost)
			}
		}
		if r = max(r, 0); !found[l.meter] || r < rooms[l.meter] {
			rooms[l.meter] = r
		}
		found[l.meter] = true
	}
	return func(meter string) int64 { return rooms[meter] }
}

// display is the customer's resource quotas in the last view, including
// what the gate holds.
func (v *custView) display() []billing.CustomerAllowance {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := time.Now()
	out := []billing.CustomerAllowance{}
	for _, key := range v.visible {
		if key == catalog.BalanceAllowance {
			continue
		}
		l := v.lines[key]
		remaining, held := l.line.Remaining, l.line.Held
		if s, ok := l.spanAt(now); ok {
			remaining = satAdd(s.remaining, -s.held())
			held = satAdd(held, s.open)
		}
		resets := l.line.WindowEndsAt
		if resets == nil {
			resets = l.line.ResetsAt
		}
		out = append(out, billing.CustomerAllowance{CustomerID: v.key.customer, Allowance: l.line.Allowance, Meter: l.line.Meter, Unit: l.line.Unit,
			Capacity: catalog.FormatDecimal(l.line.Capacity, l.line.Scale), Used: catalog.FormatDecimal(satAdd(satAdd(l.line.Capacity, -held), -remaining), l.line.Scale), Held: catalog.FormatDecimal(held, l.line.Scale),
			Remaining: catalog.FormatDecimal(remaining, l.line.Scale), WindowStartsAt: l.line.WindowStartsAt, ResetsAt: resets})
	}
	return out
}
