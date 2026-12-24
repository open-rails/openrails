package merchants

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

// merchantCacheTTL bounds how long write-invalidated merchant directory and
// PSP/custodian identity rows stay warm in memory. Every local write invalidates
// the merchant immediately; the TTL bounds multi-replica propagation delay.
const merchantCacheTTL = 45 * time.Second

type directoryCacheEntry struct {
	active    bool
	env       billing.MerchantEnvironment
	pairedID  *billing.MerchantID
	expiresAt time.Time
}

type identityCacheEntry struct {
	pspRows       []gen.BillingPsp
	custodianRows []gen.BillingCardVault
	expiresAt     time.Time
}

type pspRejectionCode uint8

const (
	pspRejectNone pspRejectionCode = iota
	pspRejectOwnership
	pspRejectPlatformVaultMixedClass
	pspRejectPlatformVaultUnavailable
)

type merchantCache struct {
	mu            sync.RWMutex
	dir           map[billing.MerchantID]directoryCacheEntry
	identities    map[billing.MerchantID]identityCacheEntry
	pspRejections map[billing.MerchantID]map[string]pspRejectionCode
	now           func() time.Time
	// Invalidations so far, all merchants' and each one's: a fill fetched
	// before an invalidation is not stored after it.
	generation  uint64
	generations map[billing.MerchantID]uint64
}

// cacheGeneration is a merchant's invalidation count when a fill began.
type cacheGeneration struct{ all, merchant uint64 }

func (c *merchantCache) generationOf(id billing.MerchantID) cacheGeneration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return cacheGeneration{c.generation, c.generations[id]}
}

func (c *merchantCache) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *merchantCache) getDirectory(id billing.MerchantID) (directoryCacheEntry, bool) {
	now := c.currentTime()
	c.mu.RLock()
	entry, ok := c.dir[id]
	c.mu.RUnlock()
	if !ok || !now.Before(entry.expiresAt) {
		return directoryCacheEntry{}, false
	}
	return entry, true
}

func (c *merchantCache) setDirectory(id billing.MerchantID, entry directoryCacheEntry, seen cacheGeneration) {
	entry.expiresAt = c.currentTime().Add(merchantCacheTTL)
	c.mu.Lock()
	if seen != (cacheGeneration{c.generation, c.generations[id]}) {
		c.mu.Unlock()
		return
	}
	if c.dir == nil {
		c.dir = make(map[billing.MerchantID]directoryCacheEntry)
	}
	c.dir[id] = entry
	c.mu.Unlock()
}

func (c *merchantCache) getIdentities(id billing.MerchantID) ([]gen.BillingPsp, []gen.BillingCardVault, bool) {
	now := c.currentTime()
	c.mu.RLock()
	entry, ok := c.identities[id]
	c.mu.RUnlock()
	if !ok || !now.Before(entry.expiresAt) {
		return nil, nil, false
	}
	return entry.pspRows, entry.custodianRows, true
}

func (c *merchantCache) setIdentities(id billing.MerchantID, pspRows []gen.BillingPsp, custodianRows []gen.BillingCardVault, seen cacheGeneration) {
	entry := identityCacheEntry{
		pspRows:       slices.Clone(pspRows),
		custodianRows: slices.Clone(custodianRows),
		expiresAt:     c.currentTime().Add(merchantCacheTTL),
	}
	c.mu.Lock()
	if seen != (cacheGeneration{c.generation, c.generations[id]}) {
		c.mu.Unlock()
		return
	}
	if c.identities == nil {
		c.identities = make(map[billing.MerchantID]identityCacheEntry)
	}
	c.identities[id] = entry
	c.mu.Unlock()
}

func (c *merchantCache) setPSPRejections(id billing.MerchantID, codes map[string]pspRejectionCode) {
	c.mu.Lock()
	if len(codes) == 0 {
		delete(c.pspRejections, id)
	} else {
		if c.pspRejections == nil {
			c.pspRejections = make(map[billing.MerchantID]map[string]pspRejectionCode)
		}
		cp := make(map[string]pspRejectionCode, len(codes))
		for k, v := range codes {
			cp[k] = v
		}
		c.pspRejections[id] = cp
	}
	c.mu.Unlock()
}

func (c *merchantCache) getPSPRejection(id billing.MerchantID, docName string) pspRejectionCode {
	c.mu.RLock()
	code := c.pspRejections[id][docName]
	c.mu.RUnlock()
	return code
}

func (c *merchantCache) invalidate(id billing.MerchantID) {
	c.mu.Lock()
	if id.IsZero() {
		c.generation++
		clear(c.dir)
		clear(c.identities)
	} else {
		if c.generations == nil {
			c.generations = make(map[billing.MerchantID]uint64)
		}
		c.generations[id]++
		delete(c.dir, id)
		delete(c.identities, id)
	}
	c.mu.Unlock()
}

func cloneMerchantIDPtr(id *billing.MerchantID) *billing.MerchantID {
	if id == nil {
		return nil
	}
	cp := *id
	return &cp
}

// InvalidateCache drops cached directory and PSP/custodian identity rows for id
// (or for all merchants when id is zero).
func (s *Service) InvalidateCache(id billing.MerchantID) {
	if s == nil {
		return
	}
	s.cache.invalidate(id)
}

func (s *Service) loadDirectoryEntry(ctx context.Context, id billing.MerchantID) (directoryCacheEntry, bool, error) {
	if entry, ok := s.cache.getDirectory(id); ok {
		return entry, true, nil
	}
	seen := s.cache.generationOf(id)
	row, err := s.database.GenDirectory().GetMerchantDirectoryByID(ctx, id.UUID())
	if errors.Is(err, pgx.ErrNoRows) {
		return directoryCacheEntry{}, false, nil
	}
	if err != nil {
		return directoryCacheEntry{}, false, err
	}
	env, err := billing.NormalizeMerchantEnvironment(billing.MerchantEnvironment(row.Environment))
	if err != nil {
		return directoryCacheEntry{}, false, err
	}
	entry := directoryCacheEntry{
		active:   row.Status == string(StatusActive),
		env:      env,
		pairedID: pairedMerchantID(row.PairedMerchantID),
	}
	s.cache.setDirectory(id, entry, seen)
	return entry, true, nil
}

// IsMerchantLive reports whether id names an active merchant in the directory,
// serving warm reads from the write-invalidated merchant cache.
func (s *Service) IsMerchantLive(ctx context.Context, id billing.MerchantID) (bool, error) {
	if s == nil || s.database == nil {
		return false, errors.New("no database lists merchants")
	}
	if id.IsZero() {
		return false, nil
	}
	entry, found, err := s.loadDirectoryEntry(ctx, id)
	if err != nil || !found {
		return false, err
	}
	return entry.active, nil
}

// joinedSnapshot carries one merchant's already-loaded joined PSP/custodian
// snapshot across request-scoped callbacks (such as PublicPSPs -> PSPArmed) so
// every check inside one read sees the exact same snapshot with zero reloads.
type joinedSnapshotKey struct{}

type joinedSnapshot struct {
	id billing.MerchantID
	j  joined
}

func withJoinedSnapshot(ctx context.Context, id billing.MerchantID, j joined) context.Context {
	return context.WithValue(ctx, joinedSnapshotKey{}, joinedSnapshot{id: id, j: j})
}

func joinedFromContext(ctx context.Context, id billing.MerchantID) (joined, bool) {
	snap, ok := ctx.Value(joinedSnapshotKey{}).(joinedSnapshot)
	if !ok || snap.id != id {
		return joined{}, false
	}
	return snap.j, true
}
