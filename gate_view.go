package openrails

import (
	"sync"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/gateview"
	"github.com/open-rails/openrails/internal/modules/limits"
)

// View bounds. None is a setting: the bound holds for any value, and only
// speed depends on them.
const (
	// viewFresh is how long a line decides freely after the sync that
	// answered it was sent; past it, its customer's requests are decided one
	// at a time until a sync answers again.
	viewFresh = 2 * limits.SyncInterval
	// viewKeep is how long a view no request uses is kept.
	viewKeep = 10 * time.Minute
	// maxGateViews bounds the views a gate keeps; past it the least recently
	// used go.
	maxGateViews = 10_000
	// maxGateSets bounds the cached attributes-to-limit-set map.
	maxGateSets = 100_000
)

type viewKey struct {
	customer billing.CustomerID
	currency string
}

// customerViews owns the local quota state shared by a customer's currency
// views. Its lock makes each request take from every limit or from none.
type customerViews struct {
	mu         sync.Mutex
	currencies map[string]*custView // guarded by gateState.vmu
	quotas     map[quotaKey]*lineState
}

type quotaKey struct{ limit, unit, meter string }

// custView is the gate's view of one customer in one currency. Balances
// belong to this currency; resource limit lines are shared by the customer.
type custView struct {
	*customerViews
	key     viewKey
	lines   map[string]*lineState
	visible []string
	// probing is a stale view deciding its one request until a sync answers.
	probing bool
	used    time.Time
}

// lineState is the last answer for one limit and what the gate has held in
// its windows. The key, unit and meter are immutable so pricing uses them
// outside the customer's lock.
type lineState struct {
	key, unit, meter string
	line             billing.ViewLimit
	// asOf is when the sync that answered the line was sent, by the gate's
	// clock; answeredAt the view's own instant, by OpenRails'.
	asOf, answeredAt time.Time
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

// take is what a decision took from one window of one limit; limit and
// unit name it without the view's lock.
type take struct {
	line        *lineState
	span        *span
	cost        int64
	limit, unit string
	// key is the line's in the shared view, when it decided the take.
	key string
}

func takeOf(l *lineState, s *span, cost int64) take {
	return take{line: l, span: s, cost: cost, limit: l.key, unit: l.unit}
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

// opensAtUse reports a limit whose window a use opens: a session, or a
// first-use fixed window.
func opensAtUse(r *catalog.LimitReset) bool {
	return r != nil && (r.Kind == catalog.ResetSession || r.Kind == catalog.ResetFixed && r.Anchor == catalog.AnchorFirstUse)
}

func before(now time.Time, end *time.Time) bool { return end == nil || now.Before(*end) }

// spanAt is the line's window a request at now counts in: the answered one
// while it lasts, else the next (a tile the view named, or a session opened
// at this use). ok is false when the gate does not know it.
func (l *lineState) spanAt(now time.Time) (*span, bool) {
	open := l.cur != nil && (l.cur.end != nil || !opensAtUse(l.line.Reset))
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
	case opensAtUse(l.line.Reset):
		remaining := l.line.Remaining
		if l.line.Next != nil {
			remaining = l.line.Next.Remaining
		}
		start := now.UTC().Truncate(time.Second)
		end := start.Add(time.Duration(l.line.Reset.WindowSeconds) * time.Second)
		l.next = &span{start: &start, end: &end, remaining: remaining, local: true, avail: remaining}
	default:
		return nil, false
	}
	return l.next, true
}

// room is what the window leaves for a request at now: the answered
// remaining, less what the gate holds in it, drained by running
// charges or refilled by a rate limit since the answer. The balance also has
// its credit line.
func (l *lineState) room(s *span, now time.Time, creditLine int64) int64 {
	r := s.remaining
	if s == l.cur && l.line.Reset != nil && l.line.Reset.Kind == catalog.ResetRate {
		level := limits.RateLevel(l.line.Used, l.line.Capacity, l.line.Reset.WindowSeconds, l.asOf, now)
		r = l.line.Capacity - level - l.line.Held
	}
	if l.line.Limit == catalog.BalanceLimit {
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
func (l *lineState) share(s *span, set billing.LimitSet, now time.Time, gates int) int64 {
	pool := s.avail
	if l.key == catalog.BalanceLimit {
		pool = satAdd(pool, set.CreditLine)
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

// decision is a view's verdict on one request and, admitted, its takes.
type decision struct {
	verdict verdict
	refusal *billing.Refusal
	takes   []take
	// shared are the lines the shared view decides, after the view.
	shared []sharedClaim
}

// decide takes a request's costs from every limit its set claims, or from
// none, against the view less what the gate holds: a limit refuses
// a request that does not fit it, and the first refusal in the set's order
// wins. Nothing is decided on the server, so what other gates admit unseen
// may take a limit past its line, by about what they admit in four sync
// intervals. Offline, a limit fits only within the gate's share of it, of a
// view answered about when the outage began. A stale view decides one
// request (probe) and holds the rest for a sync.
//
// With a shared view a take in a line's answered window is keyed there.
// Claiming, the view takes it without deciding it and the shared view
// decides; otherwise the shared view is told of it.
func (v *custView) decide(set billing.LimitSet, costs []int64, now time.Time, down outage, sh *sharedDecide) decision {
	offline := down.on()
	v.mu.Lock()
	defer v.mu.Unlock()
	v.used = now
	lines := make([]*lineState, len(set.Limits))
	stale := false
	for i, key := range set.Limits {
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
	for i, l := range lines {
		s, ok := l.spanAt(now)
		if !ok {
			return decision{verdict: verdictCold}
		}
		c := costs[i]
		awp := l.line.Overrun == catalog.OverrunAdmitWhilePositive
		takes[i] = takeOf(l, s, c)
		if sh != nil && s == l.cur {
			takes[i].key = sharedKey(sh.sv, sh.customer, l, s)
			if sh.claim {
				claim := sharedClaim{Claim: gateview.Claim{Key: takes[i].key, Cost: c, WhilePositive: awp, Answer: sharedAnswer(l, s.remaining)}, line: l, span: s}
				if l.key == catalog.BalanceLimit {
					claim.Credit = set.CreditLine
				}
				out.shared = append(out.shared, claim)
				continue
			}
		}
		r := l.room(s, now, set.CreditLine)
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
	return out
}

// refusalOf is the refusal a limit answers: the affordability code for
// balance or limit_reached with the resource limit and its reset.
func refusalOf(set billing.LimitSet, l *lineState, s *span, now time.Time) *billing.Refusal {
	if l.key == catalog.BalanceLimit {
		return &billing.Refusal{DenyCode: set.BalanceDenyCode}
	}
	key := l.line.Limit
	out := &billing.Refusal{DenyCode: billing.DenyLimitReached, Limit: &key, ResetsAt: l.line.ResetsAt}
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
func (v *custView) apply(view billing.View, sent time.Time) {
	v.probing = false
	if v.used.IsZero() {
		v.used = sent
	}
	v.visible = v.visible[:0]
	for _, nl := range view.Limits {
		key := quotaKey{limit: nl.Limit, unit: nl.Unit, meter: nl.Meter}
		var l *lineState
		if nl.Limit == catalog.BalanceLimit {
			l = v.lines[nl.Limit]
		} else {
			l = v.quotas[key]
		}
		if l == nil {
			l = &lineState{key: key.limit, unit: key.unit, meter: key.meter}
			if nl.Limit != catalog.BalanceLimit {
				v.quotas[key] = l
			}
		}
		v.lines[nl.Limit] = l
		v.visible = append(v.visible, nl.Limit)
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
		if nl.WindowStartsAt == nil && opensAtUse(nl.Reset) && l.next != nil && l.next.local {
			// A session the gate opened that no settlement has opened yet.
			l.next.remaining = nl.Remaining
		}
		l.cur, l.line, l.asOf, l.answeredAt = cur, nl, sent, view.AsOf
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

// display is the customer's resource quotas in the last view, including
// what the gate holds.
func (v *custView) display() []billing.CustomerLimit {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := time.Now()
	out := []billing.CustomerLimit{}
	for _, key := range v.visible {
		if key == catalog.BalanceLimit {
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
		out = append(out, billing.CustomerLimit{CustomerID: v.key.customer, Limit: l.line.Limit, Meter: l.line.Meter, Unit: l.line.Unit,
			Capacity: l.line.Capacity, Used: satAdd(satAdd(l.line.Capacity, -held), -remaining), Held: held,
			Remaining: remaining, WindowStartsAt: l.line.WindowStartsAt, ResetsAt: resets})
	}
	return out
}
