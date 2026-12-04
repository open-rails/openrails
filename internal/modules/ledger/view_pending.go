package ledger

import (
	"context"
	"maps"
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
	// viewPendingFresh is how long a read is answered from: an account the
	// background did not read again since (idle on the replica, or its read
	// failed) is read with its next view.
	viewPendingFresh = 2*viewPendingRefresh + viewPendingRefresh/2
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
// replica's usage counts within about a second. A posting the replica
// commits forgets its account. Usage of a meter an allowance with overage
// charge includes is never added: what of it is included is judged over the
// meter's whole window by a read, so the account is forgotten, and its next
// view reads it.
type viewPending struct {
	root *Service

	mu       sync.Mutex
	accounts map[pendingKey]*pendingEntry
	// reading counts the reads in flight of each account; adds are what
	// committed meanwhile, numbered so a read applies those after it began.
	reading  map[pendingKey]int
	adds     map[pendingKey][]pendingAdd
	seq      uint64
	versions priceVersions
	running  bool
	closed   bool
	// refreshing are the merchants and currencies being read again.
	refreshing map[pendingKey]bool
}

type pendingKey struct {
	merchant, customer uuid.UUID
	currency           string
}

type pendingEntry struct {
	usage          *customerUsage
	readAt, usedAt time.Time
}

// pendingAdd is a committed event's line, numbered in commit order: a meter
// cell's, or a grace window's (grace set).
type pendingAdd struct {
	seq              uint64
	period           time.Time
	key              lineKey
	quantity, stated int64
	grace            *graceAdd
}

// graceAdd is what a committed failure counts in one grace window.
type graceAdd struct {
	id           graceID
	grace, units int64
}

// apply adds a to u.
func (a pendingAdd) apply(u *customerUsage) {
	if a.grace != nil {
		u.failed.add(a.grace.id, a.grace.grace, a.grace.units)
		return
	}
	u.total.add(a.period, a.key, a.quantity, a.stated)
}

func newViewPending(root *Service) *viewPending {
	return &viewPending{root: root, accounts: map[pendingKey]*pendingEntry{}, reading: map[pendingKey]int{},
		adds: map[pendingKey][]pendingAdd{}, versions: priceVersions{}, refreshing: map[pendingKey]bool{}}
}

// viewPendingUsage is each customer's pending usage in currency as views
// answer it, the customers being accounts queued for posting.
func (s *Service) viewPendingUsage(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, currency string, customers []uuid.UUID) (map[uuid.UUID]int64, error) {
	vp := s.views
	if vp == nil || len(customers) == 0 {
		return s.pendingUsage(ctx, q, merchantID, currency, customers)
	}
	now := time.Now() //openrails:clock ages the replica's in-memory copy (freshness, last use) by wall time; the read takes the engine clock
	usages := make(map[uuid.UUID]*customerUsage, len(customers))
	var cold []uuid.UUID
	vp.mu.Lock()
	for _, c := range customers {
		k := pendingKey{merchantID, c, currency}
		if e := vp.accounts[k]; e != nil && now.Sub(e.readAt) < viewPendingFresh {
			e.usedAt = now
			usages[c] = e.usage.clone()
			continue
		}
		cold = append(cold, c)
	}
	seq := vp.startReading(merchantID, currency, cold)
	vp.mu.Unlock()
	if len(cold) > 0 {
		read, err := s.readUsage(ctx, q, merchantID, currency, cold, s.now())
		vp.mu.Lock()
		if err == nil {
			for c, u := range read {
				usages[c] = vp.install(pendingKey{merchantID, c, currency}, u, seq, now, now).clone()
			}
			vp.trim()
		}
		vp.stopReading(merchantID, currency, cold)
		vp.mu.Unlock()
		if err != nil {
			return nil, err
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
// after the number it answers apply to what it reads.
func (vp *viewPending) startReading(merchantID uuid.UUID, currency string, customers []uuid.UUID) uint64 {
	for _, c := range customers {
		vp.reading[pendingKey{merchantID, c, currency}]++
	}
	return vp.seq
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

// install keeps what a read started after add seq found, with the adds
// committed since: an add the read already saw counts twice until the
// next read, which never leaves a view more to spend. A read that missed
// usage of a meter an allowance includes counts it whole for its view and is
// not kept.
func (vp *viewPending) install(k pendingKey, u *customerUsage, seq uint64, readAt, usedAt time.Time) *customerUsage {
	if prior := vp.accounts[k]; prior != nil && prior.readAt.After(readAt) {
		return prior.usage
	}
	missed := false
	for _, a := range vp.adds[k] {
		if a.seq <= seq {
			continue
		}
		if a.grace != nil {
			a.apply(u)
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
	vp.accounts[k] = &pendingEntry{usage: u, readAt: readAt, usedAt: usedAt}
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
			if known && a.grace == nil && entry.usage.charged[a.key.meter] {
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
		for _, l := range e.Limits {
			if _, grace, window, ok := eventstore.ParseGraceKey(l.Key); ok && l.WindowEndsAt != nil {
				add(pendingAdd{grace: &graceAdd{id: graceID{window, l.WindowStartsAt.UTC(), l.WindowEndsAt.UTC()}, grace: grace, units: l.Units}})
			}
		}
	}
}

// posted forgets an account a posting moved: its next view reads it.
func (vp *viewPending) posted(k pendingKey) {
	vp.mu.Lock()
	defer vp.mu.Unlock()
	delete(vp.accounts, k)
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
// forgets those idle; it ends when none is left.
func (vp *viewPending) run() {
	slots := make(chan struct{}, viewPendingReads)
	for {
		time.Sleep(viewPendingRefresh)
		due := map[pendingKey][]uuid.UUID{}
		now := time.Now() //openrails:clock paces the in-memory copy's background reads and idle eviction by wall time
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
	}
}

// refresh reads accounts again outside any request.
func (vp *viewPending) refresh(merchantID uuid.UUID, currency string, customers []uuid.UUID) {
	ctx, cancel := context.WithTimeout(merchant.WithID(context.Background(), billing.MerchantID(merchantID)), viewPendingBudget)
	defer cancel()
	s := vp.root
	readAt := time.Now() //openrails:clock stamps when the in-memory copy's background read began, for its wall-time freshness
	vp.mu.Lock()
	seq := vp.startReading(merchantID, currency, customers)
	vp.mu.Unlock()
	read, err := s.readUsage(ctx, s.db.Gen(ctx), merchantID, currency, customers, s.now())
	vp.mu.Lock()
	if err == nil {
		for c, u := range read {
			k := pendingKey{merchantID, c, currency}
			if e := vp.accounts[k]; e != nil {
				vp.install(k, u, seq, readAt, e.usedAt)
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
		vp.closed = true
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
	for id, w := range u.failed {
		out.failed[id] = &graceWindow{grace: w.grace, units: w.units}
	}
	maps.Copy(out.failedPosted, u.failedPosted)
	out.failedSince = u.failedSince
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
