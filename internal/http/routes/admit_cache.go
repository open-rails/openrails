package routes

import (
	"container/list"
	"sync"
	"time"

	"github.com/open-rails/openrails/billing"
)

const (
	admitCacheMaxEntries = 16384
	admitCacheTTL        = 5 * time.Minute
)

type admitKey struct {
	merchantID billing.MerchantID
	customerID billing.CustomerID
	issuer     string
	signedIn   bool
}

type admitEntry struct {
	key       admitKey
	expiresAt time.Time
}

// admitCache is a bounded LRU/TTL memo of recently admitted customers keyed by
// (merchantID, customerID, issuer, signedIn). Read-only customer routes (GET,
// HEAD) consult it to skip redundant db.AdmitCustomer writes on warm hits;
// write routes always hit db.AdmitCustomer and refresh the memo.
type admitCache struct {
	mu      sync.Mutex
	max     int
	ttl     time.Duration
	now     func() time.Time
	entries map[admitKey]*list.Element
	order   *list.List
}

func newAdmitCache(maxEntries int, ttl time.Duration) *admitCache {
	if maxEntries <= 0 {
		maxEntries = admitCacheMaxEntries
	}
	if ttl <= 0 {
		ttl = admitCacheTTL
	}
	return &admitCache{
		max:     maxEntries,
		ttl:     ttl,
		now:     time.Now,
		entries: make(map[admitKey]*list.Element),
		order:   list.New(),
	}
}

func (c *admitCache) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *admitCache) Has(key admitKey) bool {
	if c == nil {
		return false
	}
	now := c.currentTime()
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return false
	}
	entry := elem.Value.(admitEntry)
	if !now.Before(entry.expiresAt) {
		c.order.Remove(elem)
		delete(c.entries, key)
		return false
	}
	c.order.MoveToFront(elem)
	return true
}

func (c *admitCache) Add(key admitKey) {
	if c == nil {
		return
	}
	expiresAt := c.currentTime().Add(c.ttl)
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		elem.Value = admitEntry{key: key, expiresAt: expiresAt}
		c.order.MoveToFront(elem)
		return
	}
	elem := c.order.PushFront(admitEntry{key: key, expiresAt: expiresAt})
	c.entries[key] = elem
	for c.order.Len() > c.max {
		back := c.order.Back()
		if back == nil {
			break
		}
		evicted := back.Value.(admitEntry)
		c.order.Remove(back)
		delete(c.entries, evicted.key)
	}
}

func (c *admitCache) InvalidateMerchant(mid billing.MerchantID) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if mid.IsZero() {
		clear(c.entries)
		c.order.Init()
		return
	}
	for elem := c.order.Front(); elem != nil; {
		next := elem.Next()
		entry := elem.Value.(admitEntry)
		if entry.key.merchantID == mid {
			c.order.Remove(elem)
			delete(c.entries, entry.key)
		}
		elem = next
	}
}
