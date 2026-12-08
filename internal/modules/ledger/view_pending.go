package ledger

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
)

// Views' pending usage timing. None is a setting.
const (
	// viewPendingRefresh is how often a replica reads again what it knows
	// of an account its views use: what other replicas stored and posted.
	viewPendingRefresh = time.Second
	// viewPendingIdleFresh is how long an idle account's read is answered
	// from: an account views left alone is read again on its next view once
	// this passes.
	viewPendingIdleFresh = 2*viewPendingRefresh + viewPendingRefresh/2
	// viewPendingFresh is how long an actively viewed account's read stays
	// fresh without triggering a foreground event-store read.
	viewPendingFresh = 5 * time.Second
	// viewPendingMaxStale is how long a cached read may still be served
	// while a background refresh for its merchant and currency is in flight
	// (stale-while-revalidate).
	viewPendingMaxStale = 15 * time.Second
	// viewPendingMerchantWide is the customer count at which a background
	// refresh issues one merchant-wide ClickHouse read instead of chunking
	// customer IDs.
	viewPendingMerchantWide = 500
	// viewPendingIdle forgets an account no view used for this long.
	viewPendingIdle = 10 * time.Minute
	// viewPendingMax bounds the accounts a replica keeps; past it a view
	// reads an account it does not know without keeping it.
	viewPendingMax = 100_000
	// viewPendingBudget bounds one background read; viewPendingReads how
	// many run at once, each merchant and currency on its own.
	viewPendingBudget = 30 * time.Second
	viewPendingReads  = 8
)

// viewPending is what a replica knows of the pending usage its views answer
// with: each account's event store totals and posted positions, read once,
// with the usage the replica's own syncs commit added as they commit. A
// sync's views read the event store only for an account the replica does
// not know; the rest are read again in the background, one read per
// merchant and currency at most once a viewPendingRefresh, so another
// replica's usage counts within about a second. While a background refresh is
// in flight, cached entries (which already include local replica commits) are
// served stale-while-revalidate up to viewPendingMaxStale. Concurrent cold
// reads for the same customer coalesce in-process via fetching.
type viewPending struct {
	root   *Service
	now    func() time.Time
	readFn func(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, currency string, customers []uuid.UUID, now time.Time,
		merchantWide bool, preloaded map[uuid.UUID][]gen.ListUsagePositionsRow, chargeSnap *ChargeSnapshot) (map[uuid.UUID]*customerUsage, error)

	mu       sync.Mutex
	accounts map[pendingKey]*pendingEntry
	// reading counts the reads in flight of each account; adds are what
	// committed meanwhile, numbered so a read applies those after it began.
	reading  map[pendingKey]int
	adds     map[pendingKey][]pendingAdd
	seq      uint64
	readID   uint64
	versions priceVersions
	running  bool
	closed   bool
	stop     chan struct{}
	// refreshing are the merchants and currencies being read again.
	refreshing map[pendingKey]bool
	// fetching coalesces concurrent foreground cold reads per account.
	fetching map[pendingKey]chan struct{}
	// postedGen tracks per-key posting generations incremented whenever
	// posted(k) commits, preventing a pre-posting cold read from polluting
	// the cache or pairing pre-posting balance with post-posting positions.
	postedGen    map[pendingKey]uint64
	postedFloor  uint64
	maxPostedGen uint64
}

type pendingKey struct {
	merchant, customer uuid.UUID
	currency           string
}

type pendingEntry struct {
	usage          *customerUsage
	readID         uint64
	readAt, usedAt time.Time
}

// pendingAdd is a committed event's line, numbered in commit order.
type pendingAdd struct {
	seq              uint64
	period           time.Time
	key              lineKey
	quantity, stated int64
}

// apply adds a to u.
func (a pendingAdd) apply(u *customerUsage) {
	u.total.add(a.period, a.key, a.quantity, a.stated)
}

func newViewPending(root *Service) *viewPending {
	return &viewPending{
		root:       root,
		now:        time.Now, //openrails:clock ages the replica's in-memory copy (freshness, last use) by wall time
		accounts:   map[pendingKey]*pendingEntry{},
		reading:    map[pendingKey]int{},
		adds:       map[pendingKey][]pendingAdd{},
		versions:   priceVersions{},
		stop:       make(chan struct{}),
		refreshing: map[pendingKey]bool{},
		fetching:   map[pendingKey]chan struct{}{},
		postedGen:  map[pendingKey]uint64{},
	}
}

func (vp *viewPending) clockNow() time.Time {
	if vp != nil && vp.now != nil {
		return vp.now()
	}
	return time.Now() //openrails:clock wall time fallback for in-memory view cache
}

// effectiveReadAt stamps a completed read's freshness timestamp: fast reads
// (<= viewPendingFresh/2) stamp doneAt so they are not born stale, while a
// genuinely slow read (> viewPendingFresh/2) stamps startedAt so it cannot
// mask cross-replica staleness.
func effectiveReadAt(startedAt, doneAt time.Time) time.Time {
	if doneAt.Sub(startedAt) > viewPendingFresh/2 {
		return startedAt
	}
	return doneAt
}

// postedGenOfLocked returns k's current posting generation. Callers hold vp.mu.
func (vp *viewPending) postedGenOfLocked(k pendingKey) uint64 {
	return max(vp.postedGen[k], vp.postedFloor)
}

// bumpPostedLocked advances k's posting generation while bounding map memory.
// Callers hold vp.mu.
func (vp *viewPending) bumpPostedLocked(k pendingKey) {
	if len(vp.postedGen) >= viewPendingMax {
		vp.postedFloor = vp.maxPostedGen + 1
		vp.maxPostedGen = vp.postedFloor
		clear(vp.postedGen)
	}
	next := max(vp.postedGen[k], vp.postedFloor) + 1
	vp.postedGen[k] = next
	if next > vp.maxPostedGen {
		vp.maxPostedGen = next
	}
}

// isFresh reports whether cached entry e can serve a view at now without
// triggering a foreground read. Callers hold vp.mu.
func (vp *viewPending) isFresh(e *pendingEntry, g pendingKey, now time.Time) bool {
	if e == nil {
		return false
	}
	age := now.Sub(e.readAt)
	if vp.refreshing[g] && age < viewPendingMaxStale {
		return true
	}
	if e.usedAt.After(e.readAt) && now.Sub(e.usedAt) < viewPendingIdleFresh {
		return age < viewPendingFresh
	}
	return age < viewPendingIdleFresh
}

// snapshotFresh captures cloned fresh entries directly from viewPending while
// the caller holds its PostgreSQL ReadSnapshot, and returns every remaining
// account (including any currently fetching) in cold along with its current
// posting generation so the caller can preload ListUsagePositions inside the
// same ReadSnapshot. This prevents a posting that commits between Phase 1 and
// Phase 2 from pairing pre-posting balance with post-posting usage_totals.
func (vp *viewPending) snapshotFresh(merchantID uuid.UUID, currency string, customers []uuid.UUID) (fresh map[uuid.UUID]*customerUsage, cold []uuid.UUID, gens map[uuid.UUID]uint64) {
	if vp == nil || len(customers) == 0 {
		return nil, customers, nil
	}
	now := vp.clockNow()
	g := pendingKey{merchant: merchantID, currency: currency}
	fresh = map[uuid.UUID]*customerUsage{}
	gens = map[uuid.UUID]uint64{}
	vp.mu.Lock()
	for _, c := range customers {
		k := pendingKey{merchantID, c, currency}
		if e := vp.accounts[k]; vp.isFresh(e, g, now) {
			e.usedAt = now
			fresh[c] = e.usage.clone()
			continue
		}
		cold = append(cold, c)
		gens[c] = vp.postedGenOfLocked(k)
	}
	vp.mu.Unlock()
	return fresh, cold, gens
}

// viewPendingUsage is each customer's pending usage in currency as views
// answer it, the customers being accounts queued for posting.
func (s *Service) viewPendingUsage(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, currency string, customers []uuid.UUID,
	fresh map[uuid.UUID]*customerUsage, preloaded map[uuid.UUID][]gen.ListUsagePositionsRow, postedGens map[uuid.UUID]uint64, chargeSnap *ChargeSnapshot) (map[uuid.UUID]int64, error) {
	vp := s.views
	if vp == nil || len(customers) == 0 {
		return s.pendingUsage(ctx, q, merchantID, currency, customers)
	}
	usages := make(map[uuid.UUID]*customerUsage, len(customers))
	var remaining []uuid.UUID
	for _, c := range customers {
		if u, ok := fresh[c]; ok && u != nil {
			usages[c] = u
			continue
		}
		remaining = append(remaining, c)
	}
	g := pendingKey{merchant: merchantID, currency: currency}
	var direct []uuid.UUID
	for len(remaining) > 0 {
		now := vp.clockNow()
		var mine, wait []uuid.UUID
		var waitChs []chan struct{}
		var done chan struct{}
		var seq, readID uint64
		mineGens := map[uuid.UUID]uint64{}
		seenWait := map[chan struct{}]bool{}

		vp.mu.Lock()
		for _, c := range remaining {
			if _, ok := usages[c]; ok {
				continue
			}
			k := pendingKey{merchantID, c, currency}
			curGen := vp.postedGenOfLocked(k)
			if snapGen, hasSnap := postedGens[c]; hasSnap && curGen != snapGen {
				// A posting committed after this view's Phase 1 ReadSnapshot:
				// resolve directly against Phase 1's preloaded positions
				// without reusing or polluting the post-posting replica cache.
				direct = append(direct, c)
				continue
			}
			if e := vp.accounts[k]; vp.isFresh(e, g, now) {
				e.usedAt = now
				usages[c] = e.usage.clone()
				continue
			}
			if ch := vp.fetching[k]; ch != nil {
				wait = append(wait, c)
				if !seenWait[ch] {
					seenWait[ch] = true
					waitChs = append(waitChs, ch)
				}
				continue
			}
			if done == nil {
				done = make(chan struct{})
			}
			vp.fetching[k] = done
			mine = append(mine, c)
			mineGens[c] = curGen
		}
		if len(mine) > 0 {
			seq, readID = vp.startReading(merchantID, currency, mine)
		}
		vp.mu.Unlock()

		if len(mine) > 0 {
			startedAt := vp.clockNow()
			var read map[uuid.UUID]*customerUsage
			var err error
			func() {
				defer func() {
					doneAt := vp.clockNow()
					readAt := effectiveReadAt(startedAt, doneAt)
					vp.mu.Lock()
					if err == nil && read != nil {
						installedAny := false
						for c, u := range read {
							k := pendingKey{merchantID, c, currency}
							if vp.postedGenOfLocked(k) == mineGens[c] {
								usages[c] = vp.install(k, u, seq, readID, readAt, doneAt).clone()
								installedAny = true
							} else {
								// A posting committed while this read was in
								// flight: answer this caller's Phase 1 snapshot
								// without installing stale pre-posting totals.
								usages[c] = vp.applyAddsOnly(k, u, seq)
							}
						}
						if installedAny {
							vp.trim()
						}
					}
					vp.stopReading(merchantID, currency, mine)
					for _, c := range mine {
						k := pendingKey{merchantID, c, currency}
						if vp.fetching[k] == done {
							delete(vp.fetching, k)
						}
					}
					close(done)
					vp.mu.Unlock()
				}()
				if vp.readFn != nil {
					read, err = vp.readFn(ctx, q, merchantID, currency, mine, s.now(), false, preloaded, chargeSnap)
				} else {
					read, err = s.readViewUsage(ctx, q, merchantID, currency, mine, s.now(), false, preloaded, chargeSnap)
				}
			}()
			if err != nil {
				return nil, err
			}
		}
		if len(wait) == 0 {
			break
		}
		for _, ch := range waitChs {
			select {
			case <-ch:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		remaining = wait
	}
	if len(direct) > 0 {
		var read map[uuid.UUID]*customerUsage
		var err error
		if vp.readFn != nil {
			read, err = vp.readFn(ctx, q, merchantID, currency, direct, s.now(), false, preloaded, chargeSnap)
		} else {
			read, err = s.readViewUsage(ctx, q, merchantID, currency, direct, s.now(), false, preloaded, chargeSnap)
		}
		if err != nil {
			return nil, err
		}
		for c, u := range read {
			usages[c] = u
		}
	}
	vp.start()
	versions, err := vp.load(ctx, q, merchantID, usages)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]int64, len(usages))
	for c, u := range usages {
		if out[c], err = u.pending(versions); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// startReading marks a read of customers' accounts in flight: the adds
// after the number it answers apply to what it reads, and readID orders
// concurrent reads so an older slower read cannot overwrite a newer one.
func (vp *viewPending) startReading(merchantID uuid.UUID, currency string, customers []uuid.UUID) (uint64, uint64) {
	for _, c := range customers {
		vp.reading[pendingKey{merchantID, c, currency}]++
	}
	vp.readID++
	return vp.seq, vp.readID
}

func (vp *viewPending) stopReading(merchantID uuid.UUID, currency string, customers []uuid.UUID) {
	for _, c := range customers {
		k := pendingKey{merchantID, c, currency}
		if vp.reading[k]--; vp.reading[k] <= 0 {
			delete(vp.reading, k)
			delete(vp.adds, k)
		}
	}
}

// applyAddsOnly applies local commits recorded after seq to u without
// storing u in vp.accounts. Callers hold vp.mu.
func (vp *viewPending) applyAddsOnly(k pendingKey, u *customerUsage, seq uint64) *customerUsage {
	for _, a := range vp.adds[k] {
		if a.seq <= seq {
			continue
		}
		a.apply(u)
	}
	return u
}

// install keeps what a read started after add seq found, with the adds
// committed since: an add the read already saw counts twice until the
// next read, which never leaves a view more to spend. A read that missed
// usage of a meter an allowance includes counts it whole for its view and is
// not kept.
func (vp *viewPending) install(k pendingKey, u *customerUsage, seq, readID uint64, readAt, usedAt time.Time) *customerUsage {
	if prior := vp.accounts[k]; prior != nil && prior.readID > readID {
		return prior.usage
	}
	missed := false
	for _, a := range vp.adds[k] {
		if a.seq <= seq {
			continue
		}
		// Usage of a meter an allowance includes counts whole, as if none
		// were included, in the view that read it; the next view reads it.
		missed = missed || u.charged[a.key.meter]
		a.apply(u)
	}
	if missed {
		return u
	}
	if prev := vp.accounts[k]; prev != nil && prev.usedAt.After(usedAt) {
		usedAt = prev.usedAt
	}
	vp.accounts[k] = &pendingEntry{usage: u, readID: readID, readAt: readAt, usedAt: usedAt}
	return u
}

// trim forgets what is past viewPendingMax, the accounts used longest ago
// first. Callers hold mu.
func (vp *viewPending) trim() {
	over := len(vp.accounts) - viewPendingMax
	if over <= 0 {
		return
	}
	keys := make([]pendingKey, 0, len(vp.accounts))
	for k := range vp.accounts {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b pendingKey) int { return vp.accounts[a].usedAt.Compare(vp.accounts[b].usedAt) })
	for _, k := range keys[:over+viewPendingMax/10] {
		delete(vp.accounts, k)
	}
}

// committed adds a sync's committed events to the accounts the replica
// knows or reads.
func (vp *viewPending) committed(merchantID uuid.UUID, events []*eventstore.UsageEvent) {
	vp.mu.Lock()
	defer vp.mu.Unlock()
	for _, e := range events {
		if e == nil || e.Outcome == eventstore.UsageRefused || !postsUsage(*e) {
			continue
		}
		k := pendingKey{merchantID, e.CustomerID.UUID(), e.Currency}
		entry, known := vp.accounts[k]
		_, reading := vp.reading[k]
		if !known && !reading {
			continue
		}
		add := func(a pendingAdd) {
			vp.seq++
			a.seq = vp.seq
			if reading {
				vp.adds[k] = append(vp.adds[k], a)
			}
			// A known account's usage of a meter an allowance includes is read
			// again by its next view.
			if known && entry.usage.charged[a.key.meter] {
				delete(vp.accounts, k)
				known = false
			}
			if known {
				a.apply(entry.usage)
			}
		}
		period := e.PeriodStartsAt.UTC()
		for _, c := range e.Charges {
			add(pendingAdd{period: period, key: lineKey{c.Meter, c.Cell, c.PriceID}, quantity: c.Quantity, stated: c.Stated})
		}
	}
}

// posted forgets an account a posting moved and advances its posting
// generation so in-flight pre-posting reads cannot reinstall stale totals.
func (vp *viewPending) posted(k pendingKey) {
	vp.mu.Lock()
	defer vp.mu.Unlock()
	delete(vp.accounts, k)
	vp.bumpPostedLocked(k)
}

// load is the price versions the usages name, read once each.
func (vp *viewPending) load(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, usages map[uuid.UUID]*customerUsage) (priceVersions, error) {
	out := priceVersions{}
	var missing []uuid.UUID
	vp.mu.Lock()
	for _, u := range usages {
		for _, id := range u.versionIDs() {
			if v, ok := vp.versions[id]; ok {
				out[id] = v
			} else {
				missing = append(missing, id)
			}
		}
	}
	vp.mu.Unlock()
	if len(missing) == 0 {
		return out, nil
	}
	read, err := loadVersions(ctx, q, merchantID, missing)
	if err != nil {
		return nil, err
	}
	vp.mu.Lock()
	for id, v := range read {
		vp.versions[id], out[id] = v, v
	}
	vp.mu.Unlock()
	return out, nil
}

// start runs the background reads while any account is known.
func (vp *viewPending) start() {
	vp.mu.Lock()
	defer vp.mu.Unlock()
	if vp.running || vp.closed || len(vp.accounts) == 0 {
		return
	}
	vp.running = true
	go vp.run()
}

// run reads again, each viewPendingRefresh, the accounts views used since
// their last read, each merchant and currency apart from the others, and
// forgets those idle; it ends when none is left or CloseViews signals stop.
func (vp *viewPending) run() {
	slots := make(chan struct{}, viewPendingReads)
	timer := time.NewTimer(viewPendingRefresh)
	defer timer.Stop()
	for {
		select {
		case <-vp.stop:
			vp.mu.Lock()
			vp.running = false
			vp.mu.Unlock()
			return
		case <-timer.C:
		}
		due := map[pendingKey][]uuid.UUID{}
		now := vp.clockNow()
		vp.mu.Lock()
		for k, e := range vp.accounts {
			g := pendingKey{merchant: k.merchant, currency: k.currency}
			switch {
			case now.Sub(e.usedAt) > viewPendingIdle:
				delete(vp.accounts, k)
			case e.usedAt.After(e.readAt) && now.Sub(e.readAt) >= viewPendingRefresh && !vp.refreshing[g]:
				due[g] = append(due[g], k.customer)
			}
		}
		if len(vp.accounts) == 0 || vp.closed {
			vp.running = false
			vp.mu.Unlock()
			return
		}
		for g := range due {
			vp.refreshing[g] = true
		}
		vp.mu.Unlock()
		for g, customers := range due {
			go func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				vp.refresh(g.merchant, g.currency, customers)
				vp.mu.Lock()
				delete(vp.refreshing, g)
				vp.mu.Unlock()
			}()
		}
		timer.Reset(viewPendingRefresh)
	}
}

// refresh reads accounts again outside any request.
func (vp *viewPending) refresh(merchantID uuid.UUID, currency string, customers []uuid.UUID) {
	ctx, cancel := context.WithTimeout(merchant.WithID(context.Background(), billing.MerchantID(merchantID)), viewPendingBudget)
	defer cancel()
	s := vp.root
	startedAt := vp.clockNow()
	gens := make(map[uuid.UUID]uint64, len(customers))
	vp.mu.Lock()
	seq, readID := vp.startReading(merchantID, currency, customers)
	for _, c := range customers {
		gens[c] = vp.postedGenOfLocked(pendingKey{merchantID, c, currency})
	}
	vp.mu.Unlock()
	var read map[uuid.UUID]*customerUsage
	var err error
	if vp.readFn != nil {
		read, err = vp.readFn(ctx, nil, merchantID, currency, customers, s.now(), len(customers) >= viewPendingMerchantWide, nil, nil)
	} else {
		read, err = s.readViewUsage(ctx, s.db.Gen(ctx), merchantID, currency, customers, s.now(), len(customers) >= viewPendingMerchantWide, nil, nil)
	}
	doneAt := vp.clockNow()
	readAt := effectiveReadAt(startedAt, doneAt)
	vp.mu.Lock()
	if err == nil {
		for c, u := range read {
			k := pendingKey{merchantID, c, currency}
			if vp.postedGenOfLocked(k) != gens[c] {
				continue
			}
			if e := vp.accounts[k]; e != nil {
				vp.install(k, u, seq, readID, readAt, e.usedAt)
			}
		}
	}
	vp.stopReading(merchantID, currency, customers)
	vp.mu.Unlock()
	if err != nil && s.db != nil && s.db.Log != nil {
		s.db.Log.WarnContext(ctx, "views' pending usage: a background read failed; views keep what they knew", "merchant_id", merchantID, logx.Err(err))
	}
}

// CloseViews ends the replica's background reads of views' pending usage.
func (s *Service) CloseViews() {
	if vp := s.views; vp != nil {
		vp.mu.Lock()
		if !vp.closed {
			vp.closed = true
			if vp.stop != nil {
				close(vp.stop)
			}
		}
		vp.mu.Unlock()
	}
}

// clone copies the usage a view prices outside the lock.
func (u *customerUsage) clone() *customerUsage {
	out := newCustomerUsage()
	out.charged = u.charged
	for _, from := range []struct{ src, dst periodTotals }{{u.total, out.total}, {u.posted, out.posted}} {
		for period, lines := range from.src {
			for k, q := range lines {
				from.dst.set(period, k, q.quantity, q.stated)
			}
		}
	}
	return out
}

// viewPendingCommitted has the replica's views count a sync's committed
// events.
func (s *Service) viewPendingCommitted(q *gen.Queries, merchantID uuid.UUID, events []*eventstore.UsageEvent) {
	if vp := s.views; vp != nil && len(events) > 0 {
		if !db.AfterCommit(q, func(context.Context) { vp.committed(merchantID, events) }) {
			vp.committed(merchantID, events)
		}
	}
}

// viewPendingPosted has the replica's views read an account a posting moved
// once it commits.
func (s *Service) viewPendingPosted(q *gen.Queries, merchantID, customer uuid.UUID, currency string) {
	if vp := s.views; vp != nil {
		k := pendingKey{merchantID, customer, currency}
		if !db.AfterCommit(q, func(context.Context) { vp.posted(k) }) {
			vp.posted(k)
		}
	}
}
