package openrails

import (
	"sync"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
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

// customerViews owns the local quota state shared by a customer's currency
// views. Its lock makes each request take from every allowance or from none.
type customerViews struct {
	mu         sync.Mutex
	currencies map[string]*custView // guarded by gateState.vmu
	quotas     map[quotaKey]*lineState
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
	used    time.Time
}

// parsedAllowanceSet holds a synced AllowanceSet with its CreditLine parsed to
// internal native units for hot-path admission decisions.
type parsedAllowanceSet struct {
	billing.AllowanceSet
	creditLine int64
}

func parseAllowanceSet(s billing.AllowanceSet, unitScales map[string]int) parsedAllowanceSet {
	var creditLine int64
	if s.CreditLine != "" {
		if v, err := s.CreditLine.ParseInt64(gateUnitScale(unitScales, string(s.Currency))); err == nil {
			creditLine = v
		}
	}
	return parsedAllowanceSet{AllowanceSet: s, creditLine: creditLine}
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

func parseViewAllowance(a billing.ViewAllowance, unitScales map[string]int) parsedViewAllowance {
	scale := gateUnitScale(unitScales, a.Unit)
	parse := func(d catalog.Decimal) int64 {
		if d == "" {
			return 0
		}
		v, _ := d.ParseInt64(scale)
		return v
	}
	out := parsedViewAllowance{
		Allowance:      a.Allowance,
		Meter:          a.Meter,
		Unit:           a.Unit,
		Scale:          scale,
		Capacity:       parse(a.Capacity),
		Used:           parse(a.Used),
		Held:           parse(a.Held),
		Remaining:      parse(a.Remaining),
		DrainPerHour:   parse(a.DrainPerHour),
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
			Remaining: parse(a.Next.Remaining),
		}
	}
	return out
}

// lineState is the last answer for one allowance and what the gate has held in
// its windows. The key, unit and meter are immutable so pricing uses them
// outside the customer's lock.
type lineState struct {
	key, unit, meter string
	line             parsedViewAllowance
	// asOf is when the sync that answered the line was sent, by the gate's
	// clock.
	asOf time.Time
	// cur is the line's window as answered (no bounds: one that never ends);
	// next the window after it, once the gate decided in it, or a session the
	// gate opened.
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
	local        bool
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
}

func takeOf(l *lineState, s *span, cost int64) take {
	return take{line: l, span: s, cost: cost, allowance: l.key, unit: l.unit, scale: l.line.Scale}
}

func newCustomerViews() *customerViews {
	return &customerViews{currencies: map[string]*custView{}, quotas: map[quotaKey]*lineState{}}
}

func (c *customerViews) view(k viewKey) *custView {
	v := c.currencies[k.currency]
	if v == nil {
		v = &custView{customerViews: c, key: k, lines: map[string]*lineState{}}
		c.currencies[k.currency] = v
	}
	return v
}

// opensAtUse reports an allowance whose window a use opens: anchored to the
// first use.
func opensAtUse(r *catalog.UsagePeriod) bool { return r != nil && r.FirstUse() }

func before(now time.Time, end *time.Time) bool { return end == nil || now.Before(*end) }

// spanAt is the line's window a request at now counts in: the answered one
// while it lasts, else the next (a tile the view named, or a first-use window
// this use opens, on billing's bucket). ok is false when the gate does not
// know it.
func (l *lineState) spanAt(now time.Time) (*span, bool) {
	open := l.cur != nil && (l.cur.end != nil || !opensAtUse(l.line.UsagePeriod))
	if open && before(now, l.cur.end) {
		return l.cur, true
	}
	if l.next != nil && (l.next.start == nil || !now.Before(*l.next.start)) && before(now, l.next.end) {
		return l.next, true
	}
	switch {
	case l.line.Next != nil && l.line.Next.StartsAt != nil:
		s := &span{start: l.line.Next.StartsAt, end: l.line.Next.EndsAt, remaining: l.line.Next.Remaining}
		if now.Before(*s.start) || !before(now, s.end) {
			return nil, false
		}
		s.avail = s.remaining
		l.next = s
	case opensAtUse(l.line.UsagePeriod):
		remaining := l.line.Remaining
		if l.line.Next != nil {
			remaining = l.line.Next.Remaining
		}
		// Opened where billing opens it: the bucket now falls in.
		start := allowances.FirstUseStart(*l.line.UsagePeriod, now)
		end := start.Add(time.Duration(l.line.UsagePeriod.Seconds()) * time.Second)
		l.next = &span{start: &start, end: &end, remaining: remaining, local: true, avail: remaining}
	default:
		return nil, false
	}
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

// decide takes a request's costs from every allowance its set claims, or from
// none, against the view less what the gate holds: an allowance refuses
// a request that does not fit it, and the first refusal in the set's order
// wins; one with overage charge refuses nothing, and its money costs only
// what is past it. Nothing is decided on the server, so what other gates admit unseen
// may take an allowance past its line, by about what they admit in four sync
// intervals. Offline, an allowance fits only within the gate's share of it, of a
// view answered about when the outage began. A stale view decides one
// request (probe) and holds the rest for a sync.
func (v *custView) decide(set parsedAllowanceSet, price pricer, now time.Time, down outage) decision {
	offline := down.on()
	v.mu.Lock()
	defer v.mu.Unlock()
	v.used = now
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
	}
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

// apply takes in a sync's answer for the view: its view, sent at sent by the
// gate's clock. A line keeps its window (and what the gate has in it) while
// the answer names the same one; a tile or session the gate already moved
// into becomes the answered window.
func (v *custView) apply(view billing.View, sent time.Time, unitScales map[string]int) {
	v.probing = false
	if v.used.IsZero() {
		v.used = sent
	}
	v.visible = v.visible[:0]
	for _, raw := range view.Allowances {
		nl := parseViewAllowance(raw, unitScales)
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
		case l.next != nil && nl.WindowStartsAt != nil && (sameTime(l.next.start, nl.WindowStartsAt) || l.next.local):
			cur, l.next = l.next, nil
		default:
			cur = &span{}
		}
		cur.start, cur.end, cur.remaining, cur.local = nl.WindowStartsAt, nl.WindowEndsAt, nl.Remaining, false
		if nl.WindowStartsAt == nil && opensAtUse(nl.UsagePeriod) && l.next != nil && l.next.local {
			// A session the gate opened that no settlement has opened yet.
			l.next.remaining = nl.Remaining
		}
		l.cur, l.line, l.asOf = cur, nl, sent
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

// freeOf is what the charge lines among lines still include of each meter's
// usage, as the view stands now, with what own (a ticket's takes) holds of
// each given back.
func (v *custView) freeOf(lines []*lineState, now time.Time, own []take) free {
	v.mu.Lock()
	defer v.mu.Unlock()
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
