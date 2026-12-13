package admissionstate

import (
	"container/heap"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	// maxMemoryCustomers and maxMemoryStreams cap the in-memory fallback so
	// high-cardinality traffic or rotating gate stream UUIDs cannot grow RAM
	// unboundedly without Redis (matching abusestate's 100k cap).
	maxMemoryCustomers = 100_000
	maxMemoryStreams   = 100_000
)

// memory is the store in one process: the scripts' semantics under one
// lock, on the callers' clock. A customer's records are retained until the
// latest of idle after their last write, their live rolling/fixed buckets,
// their rate drain-to-zero time, hold leases, and take expiries; capacity
// eviction separately bounds memory by least-recently-written customer.
type memory struct {
	mu           sync.Mutex
	maxCustomers int
	maxStreams   int
	customers    map[[2]uuid.UUID]*memCustomer
	customerHeap memCustomerHeap
	expireHeap   memCustomerExpireHeap
	streams      map[[2]uuid.UUID]*memStream
	streamHeap   memStreamHeap
}

type memSeenKey struct {
	throttle Throttle
	bucket   int64
	id       string
}

type memCustomer struct {
	key         [2]uuid.UUID
	takes       map[string]memTake
	holds       map[memHold]int64
	leases      map[uuid.UUID]time.Time
	rolling     map[Throttle]map[int64]int64
	rate        map[Throttle]memRate
	seen        map[memSeenKey]time.Time
	seenPruneAt int
	written     time.Time
	keepUntil   time.Time
	index       int
	expireIndex int
}

type memStream struct {
	key       [2]uuid.UUID
	customers map[uuid.UUID]bool
	expires   time.Time
	index     int
}

// memTake is a recorded take: its result, instant and the counters it
// took, until it lapses.
type memTake struct {
	refused int
	at      time.Time
	lapses  time.Time
	took    []Count
}

// memRate is a rate counter: its level in units at At (Unix ms).
type memRate struct {
	level float64
	at    int64
}

// levelAt is the level at ms, drained at capacity per window since At.
func (r memRate) levelAt(ms int64, capacity int64, windowSeconds int) float64 {
	if capacity <= 0 || ms <= r.at {
		return math.Max(r.level, 0)
	}
	return math.Max(r.level-float64(ms-r.at)*float64(capacity)/(float64(windowSeconds)*1000), 0)
}

type memHold struct {
	key    HoldKey
	stream uuid.UUID
}

func newMemory() *memory {
	return newMemoryWithLimits(maxMemoryCustomers, maxMemoryStreams)
}

func newMemoryWithLimits(maxCustomers, maxStreams int) *memory {
	return &memory{
		maxCustomers: maxCustomers,
		maxStreams:   maxStreams,
		customers:    map[[2]uuid.UUID]*memCustomer{},
		streams:      map[[2]uuid.UUID]*memStream{},
	}
}

func (m *memory) sweep(now time.Time) {
	for len(m.streamHeap) > 0 && !m.streamHeap[0].expires.After(now) {
		m.dropStream(heap.Pop(&m.streamHeap).(*memStream), now)
	}
	for len(m.expireHeap) > 0 && now.After(m.expireHeap[0].keepUntil) {
		m.removeCustomer(m.expireHeap[0])
	}
}

func (m *memory) removeCustomer(c *memCustomer) {
	delete(m.customers, c.key)
	heap.Remove(&m.customerHeap, c.index)
	heap.Remove(&m.expireHeap, c.expireIndex)
}

func (m *memory) extendKeepUntil(c *memCustomer, until time.Time) {
	if until.After(c.keepUntil) {
		c.keepUntil = until
		heap.Fix(&m.expireHeap, c.expireIndex)
	}
}

func (c *memCustomer) markSeen(sk memSeenKey, now, exp time.Time) bool {
	if prev, ok := c.seen[sk]; ok && prev.After(now) {
		return false
	}
	if len(c.seen) >= c.seenPruneAt {
		for k, e := range c.seen {
			if !e.After(now) {
				delete(c.seen, k)
			}
		}
		c.seenPruneAt = max(64, len(c.seen)*2)
	}
	c.seen[sk] = exp
	return true
}

func (m *memory) dropStream(st *memStream, now time.Time) {
	delete(m.streams, st.key)
	merchant, stream := st.key[0], st.key[1]
	for customer := range st.customers {
		if c := m.customers[[2]uuid.UUID{merchant, customer}]; c != nil {
			for h := range c.holds {
				if h.stream == stream || !c.leases[h.stream].After(now) {
					delete(c.holds, h)
				}
			}
			delete(c.leases, stream)
			for s, exp := range c.leases {
				if !exp.After(now) {
					delete(c.leases, s)
				}
			}
		}
	}
}

func (m *memory) customer(merchant, customer uuid.UUID, now time.Time, write bool) *memCustomer {
	m.sweep(now)
	k := [2]uuid.UUID{merchant, customer}
	c := m.customers[k]
	if c == nil && write {
		for m.maxCustomers > 0 && len(m.customers) >= m.maxCustomers && len(m.customerHeap) > 0 {
			m.removeCustomer(m.customerHeap[0])
		}
		c = &memCustomer{
			key:         k,
			takes:       map[string]memTake{},
			holds:       map[memHold]int64{},
			leases:      map[uuid.UUID]time.Time{},
			rolling:     map[Throttle]map[int64]int64{},
			rate:        map[Throttle]memRate{},
			seen:        map[memSeenKey]time.Time{},
			seenPruneAt: 64,
			written:     now,
			keepUntil:   now.Add(idle),
		}
		heap.Push(&m.customerHeap, c)
		heap.Push(&m.expireHeap, c)
		m.customers[k] = c
		return c
	}
	if c != nil && write {
		c.written = now
		heap.Fix(&m.customerHeap, c.index)
		m.extendKeepUntil(c, now.Add(idle))
	}
	return c
}

func (m *memory) replace(merchant, stream uuid.UUID, now time.Time, holds []Hold) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweep(now)
	index := [2]uuid.UUID{merchant, stream}
	if prev, ok := m.streams[index]; ok {
		heap.Remove(&m.streamHeap, prev.index)
		m.dropStream(prev, now)
	}
	if len(holds) == 0 {
		return
	}
	for m.maxStreams > 0 && len(m.streams) >= m.maxStreams && len(m.streamHeap) > 0 {
		m.dropStream(heap.Pop(&m.streamHeap).(*memStream), now)
	}
	st := &memStream{
		key:       index,
		customers: make(map[uuid.UUID]bool, len(holds)),
		expires:   now.Add(Lease),
	}
	pruned := map[uuid.UUID]bool{}
	for _, h := range holds {
		c := m.customer(merchant, h.Customer, now, true)
		if !pruned[h.Customer] {
			pruned[h.Customer] = true
			for s, exp := range c.leases {
				if !exp.After(now) {
					delete(c.leases, s)
				}
			}
			for mh := range c.holds {
				if !c.leases[mh.stream].After(now) {
					delete(c.holds, mh)
				}
			}
		}
		c.holds[memHold{HoldKey{h.Allowance, h.Unit}, stream}] = h.Amount
		c.leases[stream] = st.expires
		m.extendKeepUntil(c, st.expires)
		st.customers[h.Customer] = true
	}
	heap.Push(&m.streamHeap, st)
	m.streams[index] = st
}

func (m *memory) countBatch(now time.Time, reqs []CountRequest) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, req := range reqs {
		if len(req.Counts) > 0 {
			m.countLocked(req.Merchant, req.Customer, now, req.Counts)
		}
	}
}

func (m *memory) countLocked(merchant, customer uuid.UUID, now time.Time, counts []Count) {
	c := m.customer(merchant, customer, now, true)
	for _, n := range counts {
		units := clamp(n.Units)
		if units == 0 {
			continue
		}
		if n.Rate {
			r := c.rate[n.Throttle]
			at := max(r.at, n.At.UnixMilli())
			capVal := clamp(n.Capacity)
			next := r.levelAt(at, capVal, n.WindowSeconds) + float64(units)
			keepMS := idle.Milliseconds()
			if capVal > 0 {
				keepMS = int64(math.Ceil(next*float64(n.WindowSeconds)*1000/float64(capVal))) + at - now.UnixMilli() + 1000
			}
			if next <= 0 || keepMS <= 0 {
				if units < 0 && n.ID != "" {
					dedupMS := max(at+int64(n.WindowSeconds)*1000-now.UnixMilli(), 1000)
					dedupUntil := now.Add(time.Duration(dedupMS) * time.Millisecond)
					if !c.markSeen(memSeenKey{throttle: n.Throttle, bucket: 0, id: n.ID}, now, dedupUntil) {
						continue
					}
					m.extendKeepUntil(c, dedupUntil)
				}
				delete(c.rate, n.Throttle)
				continue
			}
			drainUntil := now.Add(time.Duration(keepMS) * time.Millisecond)
			if n.ID != "" {
				dedupMS := max(keepMS, at+int64(n.WindowSeconds)*1000-now.UnixMilli())
				dedupUntil := now.Add(time.Duration(dedupMS) * time.Millisecond)
				if !c.markSeen(memSeenKey{throttle: n.Throttle, bucket: 0, id: n.ID}, now, dedupUntil) {
					continue
				}
				m.extendKeepUntil(c, dedupUntil)
			}
			c.rate[n.Throttle] = memRate{level: next, at: at}
			m.extendKeepUntil(c, drainUntil)
			continue
		}
		start := bucketOf(n.Throttle, n.At)
		expSec := start + n.BucketSeconds() + int64(n.WindowSeconds)
		if expSec <= now.Unix() {
			continue
		}
		exp := time.Unix(expSec, 0).UTC()
		if n.ID != "" {
			if !c.markSeen(memSeenKey{throttle: n.Throttle, bucket: start, id: n.ID}, now, exp) {
				continue
			}
			m.extendKeepUntil(c, exp)
		}
		buckets := c.rolling[n.Throttle]
		if units <= 0 {
			if buckets == nil {
				continue
			}
			cur, ok := buckets[start]
			if !ok {
				continue
			}
			next := cur + units
			if next <= 0 {
				delete(buckets, start)
				if len(buckets) == 0 {
					delete(c.rolling, n.Throttle)
				}
			} else {
				buckets[start] = clamp(next)
			}
			continue
		}
		if buckets == nil {
			buckets = map[int64]int64{}
			c.rolling[n.Throttle] = buckets
		}
		if _, ok := buckets[start]; !ok {
			from := fromOf(n.Throttle, now)
			for b := range buckets {
				if b < from {
					delete(buckets, b)
				}
			}
		}
		buckets[start] = clamp(buckets[start] + units)
		m.extendKeepUntil(c, exp)
	}
}

func (m *memory) read(now time.Time, reqs []ReadRequest) []Read {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Read, len(reqs))
	for i, r := range reqs {
		rd := Read{Held: map[HoldKey]int64{}, Levels: make([]Level, len(r.Throttles))}
		c := m.customer(r.Merchant, r.Customer, now, false)
		if c != nil {
			if !r.SkipHolds {
				for h, amount := range c.holds {
					if h.stream != r.Except && c.leases[h.stream].After(now) {
						rd.Held[h.key] = addSat(rd.Held[h.key], amount)
					}
				}
			}
			for j, t := range r.Throttles {
				rd.Levels[j] = c.level(t, clamp(r.Capacities[j]), now)
			}
		}
		out[i] = rd
	}
	return out
}

// level is a throttle's level at now at capacity.
func (c *memCustomer) level(t Throttle, capacity int64, now time.Time) Level {
	if t.Rate {
		return Level{Used: int64(math.Ceil(c.rate[t].levelAt(now.UnixMilli(), capacity, t.WindowSeconds) - 1e-6))}
	}
	var out Level
	from := fromOf(t, now)
	var oldest int64 = -1
	for start, units := range c.rolling[t] {
		if start < from {
			continue
		}
		out.Used = clamp(out.Used + units)
		if units != 0 && (oldest < 0 || start < oldest) {
			oldest = start
		}
	}
	if oldest >= 0 {
		at := time.Unix(oldest, 0).UTC()
		out.Oldest = &at
	}
	return out
}

func (m *memory) take(merchant, customer uuid.UUID, now time.Time, id string, takes []Take) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.customer(merchant, customer, now, true)
	if rec, ok := c.takes[id]; ok && now.Before(rec.lapses) {
		return rec.refused
	}
	for k, rec := range c.takes {
		if !now.Before(rec.lapses) {
			delete(c.takes, k)
		}
	}
	refused := -1
	for i, t := range takes {
		var held int64
		for h, amount := range c.holds {
			if h.key.Allowance == t.Allowance && c.leases[h.stream].After(now) {
				held = addSat(held, amount)
			}
		}
		left := clamp(t.Capacity) - c.level(t.Throttle, clamp(t.Capacity), now).Used - held
		if t.AdmitWhilePositive && left <= 0 || !t.AdmitWhilePositive && left < t.Units {
			refused = i
			break
		}
	}
	rec := memTake{refused: refused, at: now, lapses: now.Add(keepTake(takes))}
	if refused < 0 {
		rec.took = distinct(takes, now, 1)
		m.countLocked(merchant, customer, now, rec.took)
	}
	c.takes[id] = rec
	m.extendKeepUntil(c, rec.lapses)
	return refused
}

func (m *memory) release(merchant, customer uuid.UUID, now time.Time, id string, fixedOnly, apply bool) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.customer(merchant, customer, now, false)
	if c == nil {
		return nil
	}
	rec, ok := c.takes[id]
	if !ok || rec.refused >= 0 || !now.Before(rec.lapses) {
		if apply {
			delete(c.takes, id)
		}
		return nil
	}
	var gave []string
	var back []Count
	for _, n := range rec.took {
		if givesBack(n.Throttle, rec.at, now, fixedOnly) {
			back = append(back, Count{Throttle: n.Throttle, Capacity: n.Capacity, At: rec.at, Units: -n.Units})
			if !slices.Contains(gave, n.Meter) {
				gave = append(gave, n.Meter)
			}
		}
	}
	if apply {
		delete(c.takes, id)
		m.countLocked(merchant, customer, now, back)
	}
	return gave
}

// distinct are takes as counts at at, one per counter, sign their direction.
func distinct(takes []Take, at time.Time, sign int64) []Count {
	var out []Count
	for _, t := range takes {
		if !slices.ContainsFunc(out, func(c Count) bool { return c.Throttle == t.Throttle }) {
			out = append(out, Count{Throttle: t.Throttle, Capacity: t.Capacity, At: at, Units: sign * t.Units})
		}
	}
	return out
}

type memCustomerHeap []*memCustomer

func (h memCustomerHeap) Len() int           { return len(h) }
func (h memCustomerHeap) Less(i, j int) bool { return h[i].written.Before(h[j].written) }
func (h memCustomerHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index, h[j].index = i, j
}
func (h *memCustomerHeap) Push(x any) {
	c := x.(*memCustomer)
	c.index = len(*h)
	*h = append(*h, c)
}
func (h *memCustomerHeap) Pop() any {
	old := *h
	c := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	return c
}

type memCustomerExpireHeap []*memCustomer

func (h memCustomerExpireHeap) Len() int           { return len(h) }
func (h memCustomerExpireHeap) Less(i, j int) bool { return h[i].keepUntil.Before(h[j].keepUntil) }
func (h memCustomerExpireHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].expireIndex, h[j].expireIndex = i, j
}
func (h *memCustomerExpireHeap) Push(x any) {
	c := x.(*memCustomer)
	c.expireIndex = len(*h)
	*h = append(*h, c)
}
func (h *memCustomerExpireHeap) Pop() any {
	old := *h
	c := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	return c
}

type memStreamHeap []*memStream

func (h memStreamHeap) Len() int           { return len(h) }
func (h memStreamHeap) Less(i, j int) bool { return h[i].expires.Before(h[j].expires) }
func (h memStreamHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index, h[j].index = i, j
}
func (h *memStreamHeap) Push(x any) {
	s := x.(*memStream)
	s.index = len(*h)
	*h = append(*h, s)
}
func (h *memStreamHeap) Pop() any {
	old := *h
	s := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	return s
}
