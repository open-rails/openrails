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
	holds   map[memHold]int64
	leases  map[uuid.UUID]time.Time
	rolling map[Throttle]map[int64]int64
	rate    map[Throttle]float64 // when the level has drained, Unix ms
	written time.Time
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
		c = &memCustomer{holds: map[memHold]int64{}, leases: map[uuid.UUID]time.Time{}, rolling: map[Throttle]map[int64]int64{}, rate: map[Throttle]float64{}}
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
		c.holds[memHold{HoldKey{h.Limit, h.Unit}, stream}] = h.Amount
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
	c := m.customer(merchant, customer, now, true)
	for _, n := range counts {
		window := float64(n.WindowSeconds) * 1000
		if n.Rate {
			if capacity := clamp(n.Capacity); capacity > 0 {
				tat := math.Max(c.rate[n.Throttle], float64(n.At.UnixMilli())) + float64(clamp(n.Units))*window/float64(capacity)
				if tat > float64(now.UnixMilli()) {
					c.rate[n.Throttle] = tat
				}
			}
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
				if !slices.Contains(r.Except, h.stream) && c.leases[h.stream].After(now) {
					rd.Held[h.key] = addSat(rd.Held[h.key], amount)
				}
			}
			for j, t := range r.Throttles {
				if t.Rate {
					over := c.rate[t] - float64(now.UnixMilli())
					if capacity := clamp(r.Capacities[j]); capacity > 0 && over > 0 {
						rd.Levels[j].Used = int64(math.Ceil(over * float64(capacity) / (float64(t.WindowSeconds) * 1000)))
					}
					continue
				}
				from := fromOf(t, now)
				var oldest int64 = -1
				for start, units := range c.rolling[t] {
					if start < from {
						continue
					}
					rd.Levels[j].Used = clamp(rd.Levels[j].Used + units)
					if units != 0 && (oldest < 0 || start < oldest) {
						oldest = start
					}
				}
				if oldest >= 0 {
					at := time.Unix(oldest, 0).UTC()
					rd.Levels[j].Oldest = &at
				}
			}
		}
		out[i] = rd
	}
	return out
}
