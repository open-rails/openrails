package abusestate

import (
	"container/heap"
	"sync"
	"time"
)

// table is a bounded map of expiring entries. A heap orders them by expiry,
// so each call drops only the entries that have expired since the last one,
// and a full table drops the entry closest to expiry: never a pass over every
// key. An entry may belong to a set, whose live members are counted.
type table struct {
	mu      sync.Mutex
	limit   int
	entries map[string]*entry
	expiry  expiryHeap
	sets    map[string]map[string]*entry
}

type entry struct {
	key     string
	set     string
	value   int64
	blob    []byte
	expires time.Time
	index   int
}

func newTable(limit int) *table {
	return &table{limit: limit, entries: map[string]*entry{}, sets: map[string]map[string]*entry{}}
}

// add adds n to key's value, starting at n until expires when key is absent.
func (t *table) add(key string, n int64, expires, now time.Time) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweep(now)
	if e, ok := t.entries[key]; ok {
		e.value += n
		return e.value
	}
	t.insert(key, "", n, expires)
	return n
}

// sub subtracts n from key's value, never dropping below 0 or creating an entry.
func (t *table) sub(key string, n int64, now time.Time) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweep(now)
	e, ok := t.entries[key]
	if !ok || e.value <= 0 {
		return 0
	}
	next := e.value - n
	if next <= 0 {
		t.drop(heap.Remove(&t.expiry, e.index).(*entry))
		return 0
	}
	e.value = next
	return e.value
}

// set holds key until expires.
func (t *table) set(key string, expires, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweep(now)
	if e, ok := t.entries[key]; ok {
		e.expires = expires
		heap.Fix(&t.expiry, e.index)
		return
	}
	t.insert(key, "", 1, expires)
}

// claimOnce holds key until expires if absent; returns true if claimed.
func (t *table) claimOnce(key string, expires, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweep(now)
	if _, ok := t.entries[key]; ok {
		return false
	}
	t.insert(key, "", 1, expires)
	return true
}

// mark holds member in set until expires, trimming oldest entries when
// maxMembers > 0.
func (t *table) mark(set, member string, expires, now time.Time, maxMembers int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweep(now)
	key := set + "\x00" + member
	if e, ok := t.entries[key]; ok {
		e.expires = expires
		heap.Fix(&t.expiry, e.index)
	} else {
		t.insert(key, set, 1, expires)
	}
	if maxMembers > 0 {
		for int64(len(t.sets[set])) > maxMembers {
			var oldest *entry
			for _, e := range t.sets[set] {
				if oldest == nil || e.expires.Before(oldest.expires) {
					oldest = e
				}
			}
			if oldest == nil {
				break
			}
			t.drop(heap.Remove(&t.expiry, oldest.index).(*entry))
		}
	}
}

// keep holds value under key until expires unless key holds one; it returns
// the value key holds.
func (t *table) keep(key string, value []byte, expires, now time.Time) []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweep(now)
	if e, ok := t.entries[key]; ok {
		return e.blob
	}
	t.insert(key, "", 0, expires)
	t.entries[key].blob = append([]byte(nil), value...)
	return t.entries[key].blob
}

func (t *table) deleteValue(key, value string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweep(now)
	if e := t.entries[key]; e != nil && string(e.blob) == value {
		t.drop(heap.Remove(&t.expiry, e.index).(*entry))
		return true
	}
	return false
}

// held is the instant key's slot opens when that is after at; ok=false when
// it is open.
func (t *table) held(key string, at int64, now time.Time) (int64, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweep(now)
	if e, ok := t.entries[key]; ok && e.value > at {
		return e.value, true
	}
	return 0, false
}

// claim takes key's slot when it is open at at, storing next until expires;
// otherwise it answers when the slot opens, ok=true.
func (t *table) claim(key string, at, next int64, expires, now time.Time) (int64, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweep(now)
	if e, ok := t.entries[key]; ok {
		if e.value > at {
			return e.value, true
		}
		e.value, e.expires = next, expires
		heap.Fix(&t.expiry, e.index)
		return 0, false
	}
	t.insert(key, "", next, expires)
	return 0, false
}

// reserve is Store.Reserve in memory, at the caller's instant at: the slot
// opens at the later of the stored instant and from; within ahead of at it
// is taken and stored spacing later.
func (t *table) reserve(key string, at, from, spacing, ahead int64, now time.Time) (int64, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweep(now)
	e, ok := t.entries[key]
	if ok && e.value > from {
		from = e.value
	}
	if from-at > ahead {
		return from, false
	}
	next := from + spacing
	expires := now.Add(max(2*time.Duration(next-at)*time.Millisecond, time.Second))
	if ok {
		e.value, e.expires = next, expires
		heap.Fix(&t.expiry, e.index)
	} else {
		t.insert(key, "", next, expires)
	}
	return from, true
}

// extend keeps key's slot shut until at least until.
func (t *table) extend(key string, until int64, expires, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweep(now)
	if e, ok := t.entries[key]; ok {
		if e.value >= until {
			return
		}
		e.value, e.expires = until, expires
		heap.Fix(&t.expiry, e.index)
		return
	}
	t.insert(key, "", until, expires)
}

// members is how many live members set holds.
func (t *table) members(set string, now time.Time) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweep(now)
	return len(t.sets[set])
}

// left is how long key has before it expires; zero when absent.
func (t *table) left(key string, now time.Time) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweep(now)
	if e, ok := t.entries[key]; ok {
		return e.expires.Sub(now)
	}
	return 0
}

func (t *table) remove(keys []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, key := range keys {
		if e, ok := t.entries[key]; ok {
			t.drop(heap.Remove(&t.expiry, e.index).(*entry))
		}
	}
}

// clear drops every entry held in the table.
func (t *table) clear() {
	t.mu.Lock()
	defer t.mu.Unlock()
	clear(t.entries)
	clear(t.sets)
	for i := range t.expiry {
		t.expiry[i] = nil
	}
	t.expiry = t.expiry[:0]
}

func (t *table) insert(key, set string, value int64, expires time.Time) {
	for len(t.entries) >= t.limit {
		t.drop(heap.Pop(&t.expiry).(*entry))
	}
	e := &entry{key: key, set: set, value: value, expires: expires}
	heap.Push(&t.expiry, e)
	t.entries[key] = e
	if set != "" {
		if t.sets[set] == nil {
			t.sets[set] = map[string]*entry{}
		}
		t.sets[set][key] = e
	}
}

// drop forgets e, already off the heap.
func (t *table) drop(e *entry) {
	delete(t.entries, e.key)
	if e.set == "" {
		return
	}
	delete(t.sets[e.set], e.key)
	if len(t.sets[e.set]) == 0 {
		delete(t.sets, e.set)
	}
}

// sweep drops the entries expired by now.
func (t *table) sweep(now time.Time) {
	for len(t.expiry) > 0 && !t.expiry[0].expires.After(now) {
		t.drop(heap.Pop(&t.expiry).(*entry))
	}
}

type expiryHeap []*entry

func (h expiryHeap) Len() int           { return len(h) }
func (h expiryHeap) Less(i, j int) bool { return h[i].expires.Before(h[j].expires) }
func (h expiryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index, h[j].index = i, j
}
func (h *expiryHeap) Push(x any) {
	e := x.(*entry)
	e.index = len(*h)
	*h = append(*h, e)
}
func (h *expiryHeap) Pop() any {
	old := *h
	e := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	return e
}
