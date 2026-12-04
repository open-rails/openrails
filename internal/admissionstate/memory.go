package admissionstate

import (
	"math"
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
	holds   map[memHold]int64
	leases  map[uuid.UUID]time.Time
	rolling map[Throttle]map[int64]int64
	rate    map[Throttle]memRate
	written time.Time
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
		c = &memCustomer{holds: map[memHold]int64{}, leases: map[uuid.UUID]time.Time{}, rolling: map[Throttle]map[int64]int64{}, rate: map[Throttle]memRate{}}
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
				if h.stream == stream {
					delete(c.holds, h)
				}
			}
			delete(c.leases, stream)
		}
	}
	delete(m.streams, index)
	for _, h := range holds {
		c := m.customer(merchant, h.Customer, now, true)
		c.holds[memHold{HoldKey{h.Allowance, h.Unit}, stream}] = h.Amount
		c.leases[stream] = now.Add(Lease)
		if m.streams[index] == nil {
			m.streams[index] = map[uuid.UUID]bool{}
		}
		m.streams[index][h.Customer] = true
	}
}

func (m *memory) count(merchant, customer uuid.UUID, now time.Time, counts []Count) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.countLocked(merchant, customer, now, counts)
}

func (m *memory) countLocked(merchant, customer uuid.UUID, now time.Time, counts []Count) {
	c := m.customer(merchant, customer, now, true)
	for _, n := range counts {
		if n.Rate {
			r := c.rate[n.Throttle]
			at := max(r.at, n.At.UnixMilli())
			c.rate[n.Throttle] = memRate{level: math.Max(r.levelAt(at, clamp(n.Capacity), n.WindowSeconds)+float64(clamp(n.Units)), 0), at: at}
			continue
		}
		start := bucketOf(n.Throttle, n.At)
		if start+n.BucketSeconds()+int64(n.WindowSeconds) <= now.Unix() {
			continue
		}
		buckets := c.rolling[n.Throttle]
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
			for h, amount := range c.holds {
				if h.stream != r.Except && c.leases[h.stream].After(now) {
					rd.Held[h.key] = addSat(rd.Held[h.key], amount)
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

func (m *memory) take(merchant, customer uuid.UUID, now time.Time, takes []Take) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.customer(merchant, customer, now, true)
	for i, t := range takes {
		var held int64
		for h, amount := range c.holds {
			if h.key.Allowance == t.Allowance && c.leases[h.stream].After(now) {
				held = addSat(held, amount)
			}
		}
		left := clamp(t.Capacity) - c.level(t.Throttle, clamp(t.Capacity), now).Used - held
		if t.AdmitWhilePositive && left <= 0 || !t.AdmitWhilePositive && left < t.Units {
			return i
		}
	}
	counts := make([]Count, len(takes))
	for i, t := range takes {
		counts[i] = Count{Throttle: t.Throttle, Capacity: t.Capacity, At: now, Units: t.Units}
	}
	m.countLocked(merchant, customer, now, counts)
	return -1
}
