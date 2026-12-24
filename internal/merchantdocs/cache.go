package merchantdocs

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/logx"
)

// Recheck is how often an access reloads a Vault-held merchant, the bound on
// how late an edit made outside OpenRails is seen (edits through OpenRails
// reach every replica at once), and a merchant refusing a document, whose
// refusal may rest on what PostgreSQL held then.
const Recheck = 30 * time.Second

// loadTimeout bounds a load.
const loadTimeout = 30 * time.Second

// sourceWait bounds each read, write and readback. An acknowledged edit can
// return its saved revision while its reload continues.
const sourceWait = 10 * time.Second

// UnavailableRetryAfter is when a caller answered ErrUnavailable may try
// again.
const UnavailableRetryAfter = 5 * time.Second

// waitOnSource runs fn within sourceWait. Past it the source is unavailable;
// the caller's own end stays its own.
func waitOnSource[T any](ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
	wait, cancel := context.WithTimeout(ctx, sourceWait)
	defer cancel()
	out, err := fn(wait)
	if err != nil && ctx.Err() == nil && wait.Err() != nil {
		err = fmt.Errorf("%w: no answer within %s", ErrUnavailable, sourceWait)
	}
	return out, err
}

// SyncFunc reconciles a freshly loaded set with the identities Postgres
// records and returns the set to serve; it may move documents into
// Set.Rejected. previous is the set served before, zero on a first load.
type SyncFunc func(ctx context.Context, id billing.MerchantID, previous, loaded Set) (Set, error)

// Cache serves each merchant's configuration from memory, loaded on first
// use. Nothing sweeps every merchant: a Vault-held set, and one refusing a
// document, reloads in the background when an access finds it older than
// Recheck, or when another replica announces an edit. A failed reload keeps
// serving the cached set, so payments ride out a brief Vault outage.
type Cache struct {
	source Source
	now    func() time.Time
	base   context.Context
	stop   context.CancelFunc
	// reloads are the background reloads running; Close waits for them.
	reloads sync.WaitGroup

	mu             sync.Mutex
	reconcile      SyncFunc
	record         RecordFunc
	announce       func(context.Context, billing.MerchantID) error
	entries        map[billing.MerchantID]*entry
	admissions     *destructive.Admissions
	fingerprintKey []byte
	// hold refuses every load and write until Release.
	hold error
	Log  *slog.Logger
}

type entry struct {
	mu      sync.RWMutex
	set     Set
	loaded  bool
	checked time.Time
	// loading is the load running, begun the begun-th; failed is a first
	// load that failed, answered until loadRetry has passed.
	loading    *loading
	begun      uint64
	failed     error
	failedAt   time.Time
	refreshing atomic.Bool
	again      atomic.Bool
	// reloadFailing is a background reload failing since the last success.
	reloadFailing atomic.Bool
}

// loading is one load of a merchant's configuration, which its callers wait
// for.
type loading struct {
	seq  uint64
	done chan struct{}
	set  Set
	err  error
}

// loadRetry is how long a first load that failed answers its error before a
// caller starts another: a failure every caller would meet (a source or
// database out of reach) is not run again for each of them.
const loadRetry = 5 * time.Second

// NewCache serves source.
func NewCache(logger *slog.Logger, source Source) *Cache {
	base, stop := context.WithCancel(context.Background())
	return &Cache{source: source, now: time.Now, base: base, stop: stop, entries: map[billing.MerchantID]*entry{}, Log: logger}
}

// Source is where the configuration lives.
func (c *Cache) Source() Source { return c.source }

// Hold refuses every load and write with why until Release: the source is
// not ready to serve (Vault has not answered, so neither the admission gate
// nor the fingerprint key is set).
func (c *Cache) Hold(why error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hold = why
}

// Release ends Hold.
func (c *Cache) Release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hold = nil
}

func (c *Cache) held() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hold == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, c.hold)
}

// Rejected names, for each loaded merchant, the documents it does not serve
// and why, and its undeclared accounts that still hold billing.
func (c *Cache) Rejected() map[billing.MerchantID]map[string]string {
	c.mu.Lock()
	entries := maps.Clone(c.entries)
	c.mu.Unlock()
	out := map[billing.MerchantID]map[string]string{}
	for id, e := range entries {
		e.mu.RLock()
		if len(e.set.Rejected)+len(e.set.Undeclared) > 0 {
			out[id] = maps.Clone(e.set.Rejected)
			if out[id] == nil {
				out[id] = map[string]string{}
			}
			maps.Copy(out[id], e.set.Undeclared)
		}
		e.mu.RUnlock()
	}
	return out
}

// Writable reports whether the configuration can change at runtime.
func (c *Cache) Writable() bool { return c != nil && c.source.Writable() }

// SetSync installs the reconciliation run on every load.
func (c *Cache) SetSync(f SyncFunc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reconcile = f
}

// SetAnnounce installs how an edit is announced to the other replicas.
func (c *Cache) SetAnnounce(f func(context.Context, billing.MerchantID) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.announce = f
}

// Close stops background reloads and waits for any running.
func (c *Cache) Close() {
	c.mu.Lock()
	c.stop()
	c.mu.Unlock()
	c.reloads.Wait()
}

func (c *Cache) entry(id billing.MerchantID) *entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[id]
	if !ok {
		e = &entry{}
		c.entries[id] = e
	}
	return e
}

// Get is the merchant's configuration.
func (c *Cache) Get(ctx context.Context, id billing.MerchantID) (Set, error) {
	e := c.entry(id)
	e.mu.RLock()
	set, loaded, checked := e.set, e.loaded, e.checked
	e.mu.RUnlock()
	if loaded {
		if c.due(set, checked) {
			c.refresh(id, e)
		}
		return set, nil
	}
	return c.load(ctx, id, e, false)
}

// due reports whether an access reloads a set loaded at checked: Recheck
// after, when Vault holds it or it refuses a document. A file serving whole
// never changes underneath.
func (c *Cache) due(set Set, checked time.Time) bool {
	return (c.source.Writable() || len(set.Rejected) > 0) && c.now().Sub(checked) >= Recheck
}

// Reload reads the merchant's configuration from its source now, waiting at
// most sourceWait.
func (c *Cache) Reload(ctx context.Context, id billing.MerchantID) (Set, error) {
	return waitOnSource(ctx, func(ctx context.Context) (Set, error) { return c.load(ctx, id, c.entry(id), true) })
}

// Invalidate reloads the merchant in the background: another replica
// announced an edit.
func (c *Cache) Invalidate(id billing.MerchantID) {
	c.mu.Lock()
	e, ok := c.entries[id]
	c.mu.Unlock()
	if ok {
		c.refresh(id, e)
	}
}

// Expire makes every cached merchant reload on its next use.
func (c *Cache) Expire() {
	c.mu.Lock()
	entries := make([]*entry, 0, len(c.entries))
	for _, e := range c.entries {
		entries = append(entries, e)
	}
	c.mu.Unlock()
	for _, e := range entries {
		e.mu.Lock()
		e.checked = time.Time{}
		e.mu.Unlock()
	}
}

// Serves reports whether the cache has loaded the merchant's configuration.
func (c *Cache) Serves(id billing.MerchantID) bool {
	c.mu.Lock()
	e, ok := c.entries[id]
	c.mu.Unlock()
	if !ok {
		return false
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.loaded
}

// Settled waits until the load of the merchant running now, if any, has
// stored what it read: a hook's follow-up that must see the set it was
// given served waits on it.
func (c *Cache) Settled(ctx context.Context, id billing.MerchantID) error {
	c.mu.Lock()
	e, ok := c.entries[id]
	c.mu.Unlock()
	if !ok {
		return nil
	}
	e.mu.RLock()
	l := e.loading
	e.mu.RUnlock()
	if l == nil {
		return nil
	}
	select {
	case <-l.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Forget drops the merchant: it was deleted.
func (c *Cache) Forget(id billing.MerchantID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, id)
}

// load reads the merchant's configuration from its source and reconciles it
// with PostgreSQL on the cache's own context, never the caller's: a load is
// the process's, so it neither joins the caller's transaction or connection
// nor ends when the caller gives up. Callers share the load running; a
// forced one waits for a load begun after it was asked for. Each caller waits
// within its own ctx.
func (c *Cache) load(ctx context.Context, id billing.MerchantID, e *entry, force bool) (Set, error) {
	if ctx.Value(loadOf{c, id}) != nil {
		// A read by the load's own reconciliation (an incident it raises
		// reading the merchant's settings) answers what is served, never
		// waiting on itself.
		e.mu.RLock()
		defer e.mu.RUnlock()
		if e.loaded {
			return e.set, nil
		}
		return e.set, fmt.Errorf("%w: its first load is reading it", ErrUnavailable)
	}
	e.mu.Lock()
	asked := e.begun
	for {
		if e.loaded && !force {
			set := e.set
			e.mu.Unlock()
			return set, nil
		}
		if !e.loaded && !force && e.failed != nil && c.now().Sub(e.failedAt) < loadRetry {
			set, err := e.set, e.failed
			e.mu.Unlock()
			return set, err
		}
		l := e.loading
		if l == nil {
			var err error
			if l, err = c.begin(id, e); err != nil {
				set := e.set
				e.mu.Unlock()
				return set, err
			}
		}
		e.mu.Unlock()
		select {
		case <-l.done:
		case <-ctx.Done():
			e.mu.RLock()
			set := e.set
			e.mu.RUnlock()
			return set, ctx.Err()
		}
		if !force || l.seq > asked {
			return l.set, l.err
		}
		// A forced load must read the source after it was asked for.
		e.mu.Lock()
	}
}

// loadOf marks the context of a load of one merchant.
type loadOf struct {
	cache *Cache
	id    billing.MerchantID
}

// begin starts a load of the merchant; e.mu is held.
func (c *Cache) begin(id billing.MerchantID, e *entry) (*loading, error) {
	c.mu.Lock()
	if c.base.Err() != nil {
		c.mu.Unlock()
		return nil, fmt.Errorf("%w: the merchant configuration cache is closed", ErrUnavailable)
	}
	c.reloads.Add(1)
	c.mu.Unlock()
	e.begun++
	l := &loading{seq: e.begun, done: make(chan struct{})}
	e.loading = l
	go func() {
		defer c.reloads.Done()
		ctx, cancel := context.WithTimeout(context.WithValue(c.base, loadOf{c, id}, true), loadTimeout)
		defer cancel()
		l.set, l.err = c.loadNow(ctx, id, e)
		e.mu.Lock()
		e.loading = nil
		e.mu.Unlock()
		close(l.done)
	}()
	return l, nil
}

// loadNow is one load: the source read, then the reconciliation.
func (c *Cache) loadNow(ctx context.Context, id billing.MerchantID, e *entry) (Set, error) {
	e.mu.RLock()
	previous := e.set
	e.mu.RUnlock()
	if err := c.held(); err != nil {
		return previous, err
	}
	set, err := c.source.Load(ctx, id)
	held := set.Revisions()
	maps.Copy(held, set.RefusedRevisions)
	c.mu.Lock()
	reconcile := c.reconcile
	c.mu.Unlock()
	if err == nil && reconcile != nil {
		set, err = reconcile(ctx, id, previous, set)
	}
	if err == nil {
		set.RefusedRevisions = refusedRevisions(set.Rejected, held)
	}
	now := c.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		if e.loaded {
			e.checked = now
		} else {
			e.failed, e.failedAt = err, now
		}
		return e.set, err
	}
	for path, why := range set.Rejected {
		if previous.Rejected[path] != why {
			c.Log.ErrorContext(ctx, "merchant config: a document is not served", "merchant_id", id.String(), "document", path, "reason", why)
		}
	}
	for path, why := range set.Undeclared {
		if previous.Undeclared[path] != why {
			c.Log.WarnContext(ctx, "merchant config: an undeclared account still holds billing", "merchant_id", id.String(), "account", path, "reason", why)
		}
	}
	e.set, e.loaded, e.checked, e.failed = set, true, now, nil
	return set, nil
}

// refusedRevisions are the source revisions, held, of the refused documents
// that have one: a file's documents have none.
func refusedRevisions(rejected map[string]string, held map[string]int64) map[string]int64 {
	var out map[string]int64
	for name := range rejected {
		if revision := held[name]; revision > 0 {
			if out == nil {
				out = map[string]int64{}
			}
			out[name] = revision
		}
	}
	return out
}

// refresh reloads in the background, once at a time; a request arriving
// during one runs another after it.
func (c *Cache) refresh(id billing.MerchantID, e *entry) {
	e.again.Store(true)
	if !e.refreshing.CompareAndSwap(false, true) {
		return
	}
	c.mu.Lock()
	if c.base.Err() != nil {
		c.mu.Unlock()
		e.refreshing.Store(false)
		return
	}
	c.reloads.Add(1)
	c.mu.Unlock()
	go func() {
		defer c.reloads.Done()
		defer e.refreshing.Store(false)
		for e.again.Swap(false) {
			if c.base.Err() != nil {
				return
			}
			ctx, cancel := context.WithTimeout(c.base, loadTimeout)
			_, err := c.load(ctx, id, e, true)
			cancel()
			// The first failure warns, its repeats are debug, the next
			// success says so once.
			switch {
			case err != nil && !e.reloadFailing.Swap(true):
				c.Log.WarnContext(ctx, "merchant config: reload failed; serving the cached configuration", logx.Err(err), "merchant_id", id.String())
			case err != nil:
				c.Log.DebugContext(ctx, "merchant config: reload failed; serving the cached configuration", logx.Err(err), "merchant_id", id.String())
			case e.reloadFailing.Swap(false):
				c.Log.InfoContext(ctx, "merchant config: reloads again", "merchant_id", id.String())
			}
		}
	}()
}

// WriteResult describes application of the saved revision. Set contains only
// validated readback, which can be older or newer than Revision.
type WriteResult struct {
	Set
	Revision int64
	Status   billing.ConfigurationApplicationStatus
}

func writeResult(set Set, name string, revision int64) WriteResult {
	status := billing.ConfigurationPending
	if set.RefusedRevisions[name] == revision && revision != 0 {
		status = billing.ConfigurationRefused
	} else if set.Revisions()[name] == revision {
		status = billing.ConfigurationApplied
	}
	return WriteResult{Set: set, Revision: revision, Status: status}
}

// readAfterWrite reloads the merchant and announces the committed edit.
func (c *Cache) readAfterWrite(ctx context.Context, id billing.MerchantID, name string, revision int64) WriteResult {
	set, err := c.Reload(ctx, id)
	result := writeResult(set, name, revision)
	if err != nil {
		result.Status = billing.ConfigurationPending
		c.Log.WarnContext(ctx, "merchant config: edit saved; reloading in the background", logx.Err(err), "merchant_id", id.String(), "document", name, "revision", revision)
		c.Invalidate(id)
	}
	c.mu.Lock()
	announce := c.announce
	c.mu.Unlock()
	if announce != nil {
		announceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sourceWait)
		defer cancel()
		if err := announce(announceCtx, id); err != nil {
			c.Log.WarnContext(ctx, "merchant config: announcing the edit failed; other replicas see it within the recheck", logx.Err(err), "merchant_id", id.String())
		}
	}
	return result
}

// PutMerchant writes the merchant document at revision cas.
func (c *Cache) PutMerchant(ctx context.Context, id billing.MerchantID, doc Merchant, cas int64) (WriteResult, error) {
	return c.admittedWrite(ctx, id, MerchantDoc, doc, cas, func(ctx context.Context) (int64, error) {
		written, err := c.source.PutMerchant(ctx, id, doc, cas)
		return written.Revision, err
	})
}

// PutMessages writes the messages document at revision cas.
func (c *Cache) PutMessages(ctx context.Context, id billing.MerchantID, doc billing.MessageSettings, cas int64) (WriteResult, error) {
	return c.admittedWrite(ctx, id, MessagesDoc, doc, cas, func(ctx context.Context) (int64, error) {
		written, err := c.source.PutMessages(ctx, id, doc, cas)
		return written.Revision, err
	})
}

// PutPSP writes one PSP document at revision cas.
func (c *Cache) PutPSP(ctx context.Context, id billing.MerchantID, key string, doc PSP, cas int64) (WriteResult, error) {
	return c.admittedWrite(ctx, id, PSPDoc(key), doc, cas, func(ctx context.Context) (int64, error) {
		written, err := c.source.PutPSP(ctx, id, key, doc, cas)
		return written.Revision, err
	})
}

// PutNewPSP writes a new PSP and removes it if sync refuses its revision.
// onRefused reads the refusal before the compensating reload.
func (c *Cache) PutNewPSP(ctx context.Context, id billing.MerchantID, key string, doc PSP, onRefused func()) (WriteResult, error) {
	name := PSPDoc(key)
	return c.admittedWriteWithRollback(ctx, id, name, doc, 0, func(ctx context.Context) (int64, error) {
		written, err := c.source.PutPSP(ctx, id, key, doc, 0)
		return written.Revision, err
	}, func(result WriteResult) bool {
		onRefused()
		before, err := waitOnSource(ctx, func(ctx context.Context) (Set, error) { return c.source.Load(ctx, id) })
		if err == nil {
			err = c.recorded(ctx, id, name, before, nil, func() (int64, error) {
				_, err := waitOnSource(ctx, func(ctx context.Context) (struct{}, error) {
					current, err := c.source.Load(ctx, id)
					if err != nil {
						return struct{}{}, err
					}
					if _, rev := documentValue(current, name); rev != result.Revision {
						return struct{}{}, ErrRevisionMismatch
					}
					return struct{}{}, c.source.DeletePSP(ctx, id, key)
				})
				return 0, err
			})
		}
		if err != nil {
			c.Log.WarnContext(ctx, "merchant config: rolling back refused PSP creation failed", logx.Err(err), "merchant_id", id.String(), "document", name)
			return false
		}
		c.readAfterWrite(ctx, id, name, 0)
		return true
	})
}

// DeletePSP removes one PSP document at revision cas.
func (c *Cache) DeletePSP(ctx context.Context, id billing.MerchantID, key string, cas int64) (WriteResult, error) {
	return c.admittedWrite(ctx, id, PSPDoc(key), nil, cas, func(ctx context.Context) (int64, error) {
		return 0, c.source.DeletePSP(ctx, id, key)
	})
}

// PutCustodian writes one custodian document at revision cas.
func (c *Cache) PutCustodian(ctx context.Context, id billing.MerchantID, key string, doc Custodian, cas int64) (WriteResult, error) {
	return c.admittedWrite(ctx, id, CustodianDoc(key), doc, cas, func(ctx context.Context) (int64, error) {
		written, err := c.source.PutCustodian(ctx, id, key, doc, cas)
		return written.Revision, err
	})
}

// PutTaxProvider writes one external tax provider document at revision cas.
func (c *Cache) PutTaxProvider(ctx context.Context, id billing.MerchantID, key string, doc TaxProvider, cas int64) (WriteResult, error) {
	return c.admittedWrite(ctx, id, TaxProviderDoc(key), doc, cas, func(ctx context.Context) (int64, error) {
		written, err := c.source.PutTaxProvider(ctx, id, key, doc, cas)
		return written.Revision, err
	})
}

// PutShippingProvider writes one external shipping provider document at revision cas.
func (c *Cache) PutShippingProvider(ctx context.Context, id billing.MerchantID, key string, doc ShippingProvider, cas int64) (WriteResult, error) {
	return c.admittedWrite(ctx, id, ShippingProviderDoc(key), doc, cas, func(ctx context.Context) (int64, error) {
		written, err := c.source.PutShippingProvider(ctx, id, key, doc, cas)
		return written.Revision, err
	})
}

// Delete removes the merchant's named documents.
func (c *Cache) Delete(ctx context.Context, id billing.MerchantID, names []string) error {
	if err := c.held(); err != nil {
		return err
	}
	if err := c.source.Delete(ctx, id, names); err != nil {
		return err
	}
	c.Forget(id)
	return nil
}

// MerchantMessages is the messages document the merchant serves; none is
// the zero settings.
func (c *Cache) MerchantMessages(ctx context.Context, id billing.MerchantID) (billing.MessageSettings, error) {
	set, err := c.Get(ctx, id)
	if err != nil {
		return billing.MessageSettings{}, err
	}
	return set.Messages.Value, nil
}

// MerchantSettings is the merchant document's display name and settings.
// StoredCurrencies are the units the merchant's document declares in the
// source now, read past the cache (db.MerchantConfig).
func (c *Cache) StoredCurrencies(ctx context.Context, id billing.MerchantID) ([]billing.PricingUnit, error) {
	set, err := c.source.Load(ctx, id)
	if err != nil || !set.HasMerchant {
		return nil, err
	}
	return set.Merchant.Value.PricingUnits, nil
}

// MerchantNotifications is where the merchant document sends its customers'
// notices; nil when it names nowhere.
func (c *Cache) MerchantNotifications(ctx context.Context, id billing.MerchantID) (*billing.NotificationsConfig, error) {
	set, err := c.Get(ctx, id)
	if err != nil || set.Merchant.Value.Notifications == nil {
		return nil, err
	}
	n := *set.Merchant.Value.Notifications
	return &n, nil
}

// MerchantEventNotices is where the merchant document tells its host of new
// events; nil when it names nowhere.
func (c *Cache) MerchantEventNotices(ctx context.Context, id billing.MerchantID) (*billing.EventNoticesConfig, error) {
	set, err := c.Get(ctx, id)
	if err != nil || set.Merchant.Value.EventNotices == nil {
		return nil, err
	}
	n := *set.Merchant.Value.EventNotices
	return &n, nil
}

func (c *Cache) MerchantSettings(ctx context.Context, id billing.MerchantID) (string, billing.MerchantSettings, error) {
	set, err := c.Get(ctx, id)
	if err != nil {
		return "", billing.MerchantSettings{}, err
	}
	return set.Merchant.Value.DisplayName, set.Merchant.Value.MerchantSettings, nil
}
