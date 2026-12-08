package admissionstate

import (
	"math"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
)

// memory is the store in one process: the scripts' semantics under one
// lock, on the callers' clock. A customer's records go a day after their
// last write.
type memory struct {
	mu        sync.Mutex
	customers map[[2]uuid.UUID]*memCustomer
	streams   map[[2]uuid.UUID]map[uuid.UUID]bool
	ops       int
}

type memCustomer struct {
	takes   map[string]memTake
	holds   map[memHold]int64
	leases  map[uuid.UUID]time.Time
	rolling map[Throttle]map[int64]int64
	rate    map[Throttle]memRate
	written time.Time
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
	return &memory{customers: map[[2]uuid.UUID]*memCustomer{}, streams: map[[2]uuid.UUID]map[uuid.UUID]bool{}}
}

func (m *memory) customer(merchant, customer uuid.UUID, now time.Time, write bool) *memCustomer {
	if m.ops++; m.ops%4096 == 0 {
		for k, c := range m.customers {
			if now.Sub(c.written) > idle {
				delete(m.customers, k)
			}
		}
	}
	k := [2]uuid.UUID{merchant, customer}
	c := m.customers[k]
	if c == nil && write {
		c = &memCustomer{takes: map[string]memTake{}, holds: map[memHold]int64{}, leases: map[uuid.UUID]time.Time{}, rolling: map[Throttle]map[int64]int64{}, rate: map[Throttle]memRate{}}
		m.customers[k] = c
	}
	if c != nil && write {
		c.written = now
	}
	return c
}

func (m *memory) replace(merchant, stream uuid.UUID, now time.Time, holds []Hold) {
	m.mu.Lock()
	defer m.mu.Unlock()
	index := [2]uuid.UUID{merchant, stream}
	for customer := range m.streams[index] {
		if c := m.customer(merchant, customer, now, false); c != nil {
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
	delete(m.streams, index)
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
		c.leases[stream] = now.Add(Lease)
		if m.streams[index] == nil {
			m.streams[index] = map[uuid.UUID]bool{}
		}
		m.streams[index][h.Customer] = true
	}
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
		if n.Rate {
			r := c.rate[n.Throttle]
			at := max(r.at, n.At.UnixMilli())
			next := r.levelAt(at, clamp(n.Capacity), n.WindowSeconds) + float64(clamp(n.Units))
			if next <= 0 {
				delete(c.rate, n.Throttle)
			} else {
				c.rate[n.Throttle] = memRate{level: next, at: at}
			}
			continue
		}
		start := bucketOf(n.Throttle, n.At)
		if start+n.BucketSeconds()+int64(n.WindowSeconds) <= now.Unix() {
			continue
		}
		buckets := c.rolling[n.Throttle]
		if n.Units <= 0 {
			if buckets == nil {
				continue
			}
			cur, ok := buckets[start]
			if !ok {
				continue
			}
			next := cur + n.Units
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
		buckets[start] = clamp(buckets[start] + n.Units)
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
