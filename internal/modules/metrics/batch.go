package metrics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"golang.org/x/sync/errgroup"
)

// MaxBatch caps the queries one batch asks: a full board (80 widgets, a
// tile with its sparkline and companions) fits in one.
const MaxBatch = 256

// batchParallel is how many workers run a batch's queries, in order: a
// batch holds at most this many of the pool's connections (capped to the
// pool's MaxConns in batchWorkers).
const batchParallel = 8

func (s *Service) batchWorkers() int {
	workers := batchParallel
	if s.db != nil && s.db.ReadPool() != nil && s.db.ReadPool().Config() != nil {
		if maxConns := int(s.db.ReadPool().Config().MaxConns); maxConns > 0 && maxConns < workers {
			workers = maxConns
		}
	}
	return max(1, workers)
}

// BatchAnswer is one query's answer, by its id: its result or why it has
// none. Currency is the page's currency when it was applied, Products the
// page's products.
type BatchAnswer struct {
	ID       string
	Currency string
	Products []string
	Result   *Result
	Invalid  *ValidationError
	Err      error
}

// Page is a batch's page as the server settled it: the currencies with
// activity in its range, the most cash first, the one applied, the products
// its figures may be narrowed to, and the PSPs' known-through at the read.
type Page struct {
	Range      RangeOut
	Timezone   string
	Currencies []string
	Currency   string
	Products   []billing.MetricsPageProduct
	Freshness  []billing.PSPKnownThrough
}

// Batch answers queries, each as soon as it is computed (answer is called
// from one goroutine at a time). They start in order, a few at once, so the
// first asked are answered first; identical queries are computed once. A
// page's currency (page.Currency, or the range's most cash when empty) is
// applied to each query whose measures all take one and whose filters name
// none, and its products (page.Products) to each whose measures all take
// product_id and whose filters name no product. With more than one product
// in view (those picked, else all the page's), a query of measures counting
// customers per product is split by product_group, never summed. Its
// settlement is answered first. allow refuses a plan the deployment cannot
// read.
type batchJob struct {
	ids       []string
	plan      *Plan
	applied   string
	products  []string
	cachedRes *Result
}

type mrrBatchGroup struct {
	asOf time.Time
	jobs []*batchJob
}

var errMRRBatchAbort = errors.New("metrics: abort shared mrr batch transaction")

// batchMemo deduplicates identical per-batch freshness (knownAt), delinquency,
// and MRR projection catch-up reads within a single Batch call without caching
// across HTTP requests.
type batchMemo struct {
	s *Service

	knownMu sync.Mutex
	knowns  map[knownKey]*knownFlight

	delMu sync.Mutex
	dels  map[time.Time]*delFlight

	catchUpMu sync.Mutex
	catchUps  map[catchUpKey]*catchUpFlight
}

type knownKey struct {
	from, to, asOf time.Time
}

type catchUpKey struct {
	merchantID uuid.UUID
	asOf       time.Time
}

type knownFlight struct {
	done chan struct{}
	k    *known
	err  error
}

type delFlight struct {
	done chan struct{}
	del  delinquentSet
	err  error
}

type catchUpFlight struct {
	done     chan struct{}
	ready    bool
	canceled bool
}

func (m *batchMemo) knownOf(ctx context.Context, plan *Plan) (*known, error) {
	key := knownKey{from: plan.From.UTC(), to: plan.To.UTC(), asOf: plan.AsOf.UTC()}
	m.knownMu.Lock()
	if f, ok := m.knowns[key]; ok {
		m.knownMu.Unlock()
		select {
		case <-f.done:
			if f.err != nil && ctx.Err() == nil && (errors.Is(f.err, context.Canceled) || errors.Is(f.err, context.DeadlineExceeded)) {
				return m.s.knownAt(ctx, plan)
			}
			return f.k, f.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f := &knownFlight{done: make(chan struct{})}
	m.knowns[key] = f
	m.knownMu.Unlock()
	defer close(f.done)
	f.k, f.err = m.s.knownAt(ctx, plan)
	return f.k, f.err
}

func (m *batchMemo) delOf(ctx context.Context, asOf time.Time) (delinquentSet, error) {
	key := asOf.UTC()
	m.delMu.Lock()
	if f, ok := m.dels[key]; ok {
		m.delMu.Unlock()
		select {
		case <-f.done:
			if f.err != nil && ctx.Err() == nil && (errors.Is(f.err, context.Canceled) || errors.Is(f.err, context.DeadlineExceeded)) {
				return m.s.delinquentAt(ctx, asOf)
			}
			return f.del, f.err
		case <-ctx.Done():
			return delinquentSet{}, ctx.Err()
		}
	}
	f := &delFlight{done: make(chan struct{})}
	m.dels[key] = f
	m.delMu.Unlock()
	defer close(f.done)
	f.del, f.err = m.s.delinquentAt(ctx, asOf)
	return f.del, f.err
}

func (m *batchMemo) catchUpOf(ctx context.Context, merchantID uuid.UUID, asOf time.Time) bool {
	key := catchUpKey{merchantID: merchantID, asOf: asOf.UTC()}
	m.catchUpMu.Lock()
	if f, ok := m.catchUps[key]; ok {
		m.catchUpMu.Unlock()
		select {
		case <-f.done:
			if f.canceled && ctx.Err() == nil {
				return m.s.catchUpMRR(ctx, merchantID, asOf)
			}
			return f.ready
		case <-ctx.Done():
			return false
		}
	}
	f := &catchUpFlight{done: make(chan struct{})}
	m.catchUps[key] = f
	m.catchUpMu.Unlock()
	defer close(f.done)
	f.ready = m.s.catchUpMRR(ctx, merchantID, asOf)
	f.canceled = ctx.Err() != nil
	return f.ready
}

func (m *batchMemo) figures(ctx context.Context, plan *Plan) (*Result, error) {
	return m.s.figuresWith(ctx, plan, true, m.catchUpOf)
}

func (m *batchMemo) figuresCTE(ctx context.Context, plan *Plan) (*Result, error) {
	return m.s.figuresCTEWith(ctx, plan, true)
}

func (m *batchMemo) execute(ctx context.Context, plan *Plan) (*Result, error) {
	plan = alignCohortPlan(plan)
	k, err := m.knownOf(ctx, plan)
	if err != nil {
		return nil, err
	}
	figuresFn := m.figures
	if k.hasUndatedHeld(plan) {
		figuresFn = func(ctx context.Context, p *Plan) (*Result, error) {
			return m.s.executeWithCatchUp(ctx, p, m.catchUpOf)
		}
	}
	res, err := figuresFn(ctx, plan)
	if err != nil {
		return nil, err
	}
	return m.s.finalizeFreshness(ctx, plan, k, res, figuresFn)
}

func (s *Service) Batch(ctx context.Context, now time.Time, page *billing.MetricsPage, queries []billing.MetricsBatchQuery,
	allow func(*Plan) error, settled func(Page), answer func(BatchAnswer)) error {
	zone, reg, err := s.zoneAndRegistry(ctx)
	if err != nil {
		return err
	}
	memo := &batchMemo{
		s:        s,
		knowns:   map[knownKey]*knownFlight{},
		dels:     map[time.Time]*delFlight{},
		catchUps: map[catchUpKey]*catchUpFlight{},
	}
	currency, picked, productIDs, inView := "", []string(nil), []string(nil), 0
	if page != nil {
		p, err := s.page(ctx, now, zone, page, allow, memo)
		if err != nil {
			return err
		}
		currency = p.Currency
		for _, product := range p.Products {
			if slices.Contains(page.Products, product.ID) {
				picked = append(picked, product.ID)
				for _, id := range product.ProductIDs {
					productIDs = append(productIDs, id.String())
				}
			}
		}
		inView = len(p.Products)
		if picked != nil {
			inView = len(picked)
		}
		settled(p)
	}
	var jobs []*batchJob
	byKey := map[string]*batchJob{}
	for _, q := range queries {
		query := q.Query
		applied, products, split := "", []string(nil), false
		if currency != "" && takesCurrency(&query) {
			query.Filters = withFilter(query.Filters, "currency", currency)
			applied = currency
		}
		if inView > 1 && splitsProducts(&query) {
			query.By, split = append(slices.Clone(query.By), "product_group"), true
		}
		if productIDs != nil && takesProducts(&query) {
			query.Filters = withFilter(query.Filters, "product_id", productIDs...)
			products = picked
		}
		plan, invalid := ValidateIn(&query, now, zone)
		if invalid == nil {
			plan = alignCohortPlan(plan)
		}
		if invalid == nil && split {
			// Its rows are each product's: the cap is each product's.
			plan.Limit *= inView
		}
		if invalid == nil {
			if err := allow(plan); err != nil {
				answer(BatchAnswer{ID: q.ID, Currency: applied, Products: products, Err: err})
				continue
			}
		} else {
			answer(BatchAnswer{ID: q.ID, Currency: applied, Products: products, Invalid: invalid})
			continue
		}
		key, _ := json.Marshal(query)
		if j, ok := byKey[string(key)]; ok {
			j.ids = append(j.ids, q.ID)
			continue
		}
		j := &batchJob{ids: []string{q.ID}, plan: plan, applied: applied, products: products}
		byKey[string(key)] = j
		jobs = append(jobs, j)
	}
	if len(jobs) == 0 {
		return nil
	}

	var mu sync.Mutex
	emit := func(j *batchJob, res *Result, err error) {
		mu.Lock()
		defer mu.Unlock()
		for i, id := range j.ids {
			a := BatchAnswer{ID: id, Currency: j.applied, Products: j.products, Err: err}
			if err == nil {
				a.Result = res
				if i > 0 {
					a.Result = clone(res)
				}
			}
			answer(a)
		}
	}
	executeJob := func(ctx context.Context, plan *Plan, cachedRes *Result) (*Result, error) {
		k, err := memo.knownOf(ctx, plan)
		if err != nil {
			return nil, err
		}
		figuresFn := memo.figures
		res := clone(cachedRes)
		if k.hasUndatedHeld(plan) {
			// Match Service.Execute: never serve or write cached pre-sync figures
			// while an affecting PSP is still undated.
			figuresFn = func(ctx context.Context, p *Plan) (*Result, error) {
				return s.executeWithCatchUp(ctx, p, memo.catchUpOf)
			}
			res = nil
		}
		if res == nil {
			res, err = figuresFn(ctx, plan)
			if err != nil {
				return nil, err
			}
		}
		return s.finalizeFreshness(ctx, plan, k, res, figuresFn)
	}
	executeJobCTE := func(ctx context.Context, plan *Plan) (*Result, error) {
		k, err := memo.knownOf(ctx, plan)
		if err != nil {
			return nil, err
		}
		figuresFn := memo.figuresCTE
		if k.hasUndatedHeld(plan) {
			figuresFn = s.executeCTE
		}
		res, err := figuresFn(ctx, plan)
		if err != nil {
			return nil, err
		}
		return s.finalizeFreshness(ctx, plan, k, res, figuresFn)
	}

	var mid uuid.UUID
	if id, err := merchant.Require(ctx); err == nil {
		mid = id.UUID()
	}
	schema := ""
	if s.db != nil && s.db.DataPool() != nil {
		schema = s.db.DataPool().Schema()
	}

	// Partition jobs: cache-missed Layer-1 MRR-log jobs share one
	// transaction-local ON COMMIT DROP temp-table snapshot per as-of instant,
	// while cache hits, in-flight keys, purely projected Layer-2/Layer-3 MRR
	// jobs (which need no temp tables once caught up), event-store, and
	// non-MRR jobs run on the parallel worker pool. Cold-cache batch jobs in
	// runMRRGroup intentionally do not acquire per-key s.cache.pending or Redis
	// compute locks while holding readTx open, avoiding multi-key lock-ordering
	// and pool-exhaustion deadlocks across concurrent batches; each result is
	// written via s.cache.putTTL as soon as it finishes.
	var poolJobs []*batchJob
	var mrrGroupOrder []*mrrBatchGroup
	mrrByAsOf := map[time.Time]*mrrBatchGroup{}
	for _, j := range jobs {
		if mid == uuid.Nil || !needsMRRLog(j.plan) || usesEventStore(j.plan) {
			poolJobs = append(poolJobs, j)
			continue
		}
		if ttl := s.cacheTTL(j.plan, mid, true); ttl > 0 {
			ck := cacheKey(schema, mid, j.plan)
			if hitRes, hit := s.cache.getTTL(ctx, ck, ttl); hit {
				j.cachedRes = hitRes
				poolJobs = append(poolJobs, j)
				continue
			}
			if s.cache.inFlight(ck) {
				poolJobs = append(poolJobs, j)
				continue
			}
		}
		if canUseProjection(j.plan) && !needsUnprojectedMRRLog(j.plan) && memo.catchUpOf(ctx, mid, j.plan.AsOf) {
			poolJobs = append(poolJobs, j)
			continue
		}
		key := j.plan.AsOf.UTC()
		g, ok := mrrByAsOf[key]
		if !ok {
			g = &mrrBatchGroup{asOf: j.plan.AsOf}
			mrrByAsOf[key] = g
			mrrGroupOrder = append(mrrGroupOrder, g)
		}
		g.jobs = append(g.jobs, j)
	}
	var mrrGroups []*mrrBatchGroup
	for _, g := range mrrGroupOrder {
		totalExecs := 0
		for _, j := range g.jobs {
			totalExecs += mrrLogExecutions(j.plan)
		}
		if len(g.jobs) == 1 && totalExecs < 2 {
			poolJobs = append(poolJobs, g.jobs[0])
			continue
		}
		mrrGroups = append(mrrGroups, g)
	}

	var wg sync.WaitGroup
	if len(mrrGroups) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, g := range mrrGroups {
				s.runMRRGroup(ctx, mid, schema, reg, g, memo, executeJob, executeJobCTE, emit)
			}
		}()
	}

	if len(poolJobs) > 0 {
		workers := s.batchWorkers()
		if len(mrrGroups) > 0 && workers > 1 {
			workers--
		}
		queue := make(chan *batchJob)
		for range min(workers, len(poolJobs)) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := range queue {
					res, err := executeJob(ctx, j.plan, j.cachedRes)
					emit(j, res, err)
				}
			}()
		}
		for _, j := range poolJobs {
			queue <- j
		}
		close(queue)
	}
	wg.Wait()
	return nil
}

// runMRRGroup executes a group of cache-missed MRR-log jobs sharing one as-of
// instant inside a single readTx with ON COMMIT DROP temp tables, streaming
// finished answers on a separate goroutine so the transaction never stalls on
// Redis or HTTP I/O. Any jobs held back by stale PSPs finalize their cutAt
// reads after the primary transaction commits, also batching cut reads per
// distinct cut timestamp. If PostgreSQL refuses temp tables (read-only tx,
// missing TEMP privilege, or disk full), remaining jobs fall back cleanly to
// direct CTE execution.
func (s *Service) runMRRGroup(ctx context.Context, mid uuid.UUID, schema string, reg currency.Registry, g *mrrBatchGroup,
	memo *batchMemo,
	executeJob func(context.Context, *Plan, *Result) (*Result, error),
	executeJobCTE func(context.Context, *Plan) (*Result, error),
	emit func(*batchJob, *Result, error)) {

	// Pre-fetch per-job freshness and delinquency outside readTx so the shared
	// transaction never opens nested transactions.
	ks := make([]*known, len(g.jobs))
	kErrs := make([]error, len(g.jobs))
	wantDel := false
	for i, j := range g.jobs {
		ks[i], kErrs[i] = memo.knownOf(ctx, j.plan)
		if kErrs[i] == nil && needsDelinquent(j.plan) {
			wantDel = true
		}
	}
	var del delinquentSet
	hasDel := false
	var delErr error
	if wantDel {
		del, delErr = memo.delOf(ctx, g.asOf)
		if delErr == nil {
			hasDel = true
		}
	}

	// Emit pre-tx freshness or delinquency errors immediately so failed jobs
	// never run inside readTx, write to the cache, or abort healthy peers.
	runJobs := make([]*batchJob, 0, len(g.jobs))
	runKs := make([]*known, 0, len(g.jobs))
	for i, j := range g.jobs {
		if kErrs[i] != nil {
			emit(j, nil, kErrs[i])
			continue
		}
		if delErr != nil && needsDelinquent(j.plan) {
			emit(j, nil, delErr)
			continue
		}
		runJobs = append(runJobs, j)
		runKs = append(runKs, ks[i])
	}
	if len(runJobs) == 0 {
		return
	}

	type readyJob struct {
		job *batchJob
		res *Result
		k   *known
	}
	ready := make(chan readyJob, len(runJobs))
	var held []readyJob
	var deliverWG sync.WaitGroup
	deliverWG.Add(1)
	go func() {
		defer deliverWG.Done()
		for rj := range ready {
			if !rj.k.hasUndatedHeld(rj.job.plan) {
				if ttl := s.cacheTTL(rj.job.plan, mid, true); ttl > 0 {
					s.cache.putTTL(ctx, cacheKey(schema, mid, rj.job.plan), rj.res, ttl)
				}
			}
			if !needsFreshnessCut(rj.job.plan, rj.k) {
				res, err := s.finalizeFreshness(ctx, rj.job.plan, rj.k, rj.res, memo.figures)
				emit(rj.job, res, err)
				continue
			}
			held = append(held, rj)
		}
	}()
	var finishDeliverOnce sync.Once
	finishDeliver := func() {
		finishDeliverOnce.Do(func() {
			close(ready)
			deliverWG.Wait()
		})
	}
	defer finishDeliver()

	anyProjected := slices.ContainsFunc(runJobs, func(j *batchJob) bool { return canUseProjection(j.plan) })
	anyUnprojected := slices.ContainsFunc(runJobs, func(j *batchJob) bool { return needsUnprojectedMRRLog(j.plan) })
	catchUpReady := anyProjected && (!anyUnprojected || s.db.HasReadPool()) && memo.catchUpOf(ctx, mid, g.asOf)

	stopIdx := -1
	var stopErr error
	sent := 0
	var txErr error
	usedSnapshot := false
	if catchUpReady {
		txErr = s.readSnapshotTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			consistent, chkErr := mrrhistory.IsProjectedSnapshotConsistent(ctx, tx, mid, g.asOf)
			if chkErr != nil || !consistent {
				return errProjectionStale
			}
			usedSnapshot = true
			sess := newMRRSession(tx, mid, g.asOf, del, hasDel, reg, true, true, false)
			for i, j := range runJobs {
				if err := ctx.Err(); err != nil {
					stopIdx, stopErr = i, err
					return err
				}
				res, err := s.executeInSession(ctx, sess, j.plan)
				if err != nil {
					stopIdx, stopErr = i, err
					return errMRRBatchAbort
				}
				ready <- readyJob{job: j, res: res, k: runKs[i]}
				sent = i + 1
			}
			return nil
		})
	}
	if !usedSnapshot {
		if s.db.HasReadPool() {
			txErr = mrrhistory.ErrTempTableUnavailable
		} else {
			txErr = s.readTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				sess := newMRRSession(tx, mid, g.asOf, del, hasDel, reg, true, false, true)
				for i, j := range runJobs {
					if err := ctx.Err(); err != nil {
						stopIdx, stopErr = i, err
						return err
					}
					res, err := s.executeInSession(ctx, sess, j.plan)
					if err != nil {
						stopIdx, stopErr = i, err
						return errMRRBatchAbort
					}
					ready <- readyJob{job: j, res: res, k: runKs[i]}
					sent = i + 1
				}
				return sess.drop(ctx)
			})
		}
	}
	finishDeliver()

	tempUnavailable := errors.Is(stopErr, mrrhistory.ErrTempTableUnavailable) || errors.Is(txErr, mrrhistory.ErrTempTableUnavailable)
	if txErr != nil {
		switch {
		case stopIdx >= 0 && tempUnavailable:
			for _, j := range runJobs[stopIdx:] {
				if err := ctx.Err(); err != nil {
					emit(j, nil, err)
					continue
				}
				res, err := executeJobCTE(ctx, j.plan)
				emit(j, res, err)
			}
		case stopIdx >= 0:
			emit(runJobs[stopIdx], nil, stopErr)
			for _, j := range runJobs[stopIdx+1:] {
				if err := ctx.Err(); err != nil {
					emit(j, nil, err)
					continue
				}
				res, err := executeJob(ctx, j.plan, nil)
				emit(j, res, err)
			}
		case tempUnavailable:
			for _, j := range runJobs[sent:] {
				if err := ctx.Err(); err != nil {
					emit(j, nil, err)
					continue
				}
				res, err := executeJobCTE(ctx, j.plan)
				emit(j, res, err)
			}
		default:
			for _, j := range runJobs[sent:] {
				emit(j, nil, txErr)
			}
		}
	}

	if len(held) == 0 {
		return
	}

	// Stage 2: precompute unambiguous cache-missed MRR cutAt plans grouped by
	// cut timestamp so heldBuckets / lastKnown also share one temp-table scan
	// per cut instant.
	cutKeyOf := func(p *Plan) string {
		return cacheKey(schema, mid, p) + "@" + p.AsOf.UTC().Format(time.RFC3339Nano)
	}
	precomputed := map[string]*Result{}
	if !tempUnavailable {
		type cutEntry struct {
			plan     *Plan
			cutKey   string
			cacheKey string
		}
		type cutGroup struct {
			asOf    time.Time
			entries []cutEntry
		}
		var cutOrder []*cutGroup
		cutByAsOf := map[time.Time]*cutGroup{}
		seenCut := map[string]bool{}
		for _, rj := range held {
			for _, cp := range plannedCutPlans(rj.job.plan, rj.k) {
				ck := cutKeyOf(cp)
				if seenCut[ck] {
					continue
				}
				seenCut[ck] = true
				if !needsMRRLog(cp) || usesEventStore(cp) {
					continue
				}
				cacheK := cacheKey(schema, mid, cp)
				if ttl := s.cacheTTL(cp, mid, true); ttl > 0 {
					if cachedRes, hit := s.cache.getTTL(ctx, cacheK, ttl); hit {
						precomputed[ck] = cachedRes
						continue
					}
					if s.cache.inFlight(cacheK) {
						continue
					}
				}
				ak := cp.AsOf.UTC()
				cg, ok := cutByAsOf[ak]
				if !ok {
					cg = &cutGroup{asOf: cp.AsOf}
					cutByAsOf[ak] = cg
					cutOrder = append(cutOrder, cg)
				}
				cg.entries = append(cg.entries, cutEntry{plan: cp, cutKey: ck, cacheKey: cacheK})
			}
		}
		for _, cg := range cutOrder {
			if tempUnavailable {
				break
			}
			totalExecs := 0
			wantCutDel := false
			for _, e := range cg.entries {
				totalExecs += mrrLogExecutions(e.plan)
				if needsDelinquent(e.plan) {
					wantCutDel = true
				}
			}
			if len(cg.entries) == 1 && totalExecs < 2 {
				continue
			}
			var delCut delinquentSet
			hasDelCut := false
			if wantCutDel {
				var err error
				delCut, err = memo.delOf(ctx, cg.asOf)
				if err != nil {
					continue
				}
				hasDelCut = true
			}
			type computedCut struct {
				entry cutEntry
				res   *Result
			}
			anyCutProjected := slices.ContainsFunc(cg.entries, func(e cutEntry) bool { return canUseProjection(e.plan) })
			anyCutUnprojected := slices.ContainsFunc(cg.entries, func(e cutEntry) bool { return needsUnprojectedMRRLog(e.plan) })
			cutCatchUpReady := anyCutProjected && (!anyCutUnprojected || s.db.HasReadPool()) && memo.catchUpOf(ctx, mid, cg.asOf)
			var computed []computedCut
			var cutErr error
			usedCutSnapshot := false
			if cutCatchUpReady {
				_ = s.readSnapshotTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
					consistent, chkErr := mrrhistory.IsProjectedSnapshotConsistent(ctx, tx, mid, cg.asOf)
					if chkErr != nil || !consistent {
						return errProjectionStale
					}
					usedCutSnapshot = true
					sess := newMRRSession(tx, mid, cg.asOf, delCut, hasDelCut, reg, true, true, false)
					for _, e := range cg.entries {
						if ctx.Err() != nil {
							return ctx.Err()
						}
						res, err := s.executeInSession(ctx, sess, e.plan)
						if err != nil {
							cutErr = err
							return errMRRBatchAbort
						}
						computed = append(computed, computedCut{entry: e, res: res})
					}
					return nil
				})
			}
			if !usedCutSnapshot {
				if s.db.HasReadPool() {
					cutErr = mrrhistory.ErrTempTableUnavailable
				} else {
					_ = s.readTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
						sess := newMRRSession(tx, mid, cg.asOf, delCut, hasDelCut, reg, true, false, true)
						for _, e := range cg.entries {
							if ctx.Err() != nil {
								return ctx.Err()
							}
							res, err := s.executeInSession(ctx, sess, e.plan)
							if err != nil {
								cutErr = err
								return errMRRBatchAbort
							}
							computed = append(computed, computedCut{entry: e, res: res})
						}
						return sess.drop(ctx)
					})
				}
			}
			if errors.Is(cutErr, mrrhistory.ErrTempTableUnavailable) {
				tempUnavailable = true
			}
			for _, c := range computed {
				precomputed[c.entry.cutKey] = c.res
				if ttl := s.cacheTTL(c.entry.plan, mid, true); ttl > 0 {
					s.cache.putTTL(ctx, c.entry.cacheKey, c.res, ttl)
				}
			}
		}
	}

	fallbackFigures := memo.figures
	if tempUnavailable {
		fallbackFigures = memo.figuresCTE
	}
	figuresFn := func(ctx context.Context, p *Plan) (*Result, error) {
		if res, ok := precomputed[cutKeyOf(p)]; ok {
			return clone(res), nil
		}
		return fallbackFigures(ctx, p)
	}
	for _, rj := range held {
		res, err := s.finalizeFreshness(ctx, rj.job.plan, rj.k, rj.res, figuresFn)
		emit(rj.job, res, err)
	}
}

// page settles a page: its range as resolved, and its currency, the one
// asked, else the range's with the most cash (major units); currencies with
// activity there come first by cash, then those customers hold in the
// merchant's own units. With the event store out of reach the currency asked
// is kept, listed last if missing: its activity may be usage alone.
func (s *Service) page(ctx context.Context, now time.Time, zone *time.Location, page *billing.MetricsPage, allow func(*Plan) error, memo *batchMemo) (Page, error) {
	withoutUsage := []string{"cash", "credits_sold", "mrr"}
	activity := billing.QueryMetricsParams{Measures: append(withoutUsage, "usage_charged"), By: []string{"currency"}, Range: &page.Range}
	plan, invalid := ValidateIn(&activity, now, zone)
	usageUnknown := false
	if invalid == nil {
		if err := allow(plan); err != nil {
			// A store known to be down refuses before it is asked.
			usageUnknown = errors.Is(err, eventstore.ErrUnavailable)
			activity.Measures = withoutUsage
			plan, invalid = ValidateIn(&activity, now, zone)
		}
	}
	if invalid != nil {
		return Page{}, invalid
	}
	held := billing.QueryMetricsParams{Measures: []string{"balance"}, By: []string{"currency"}, Range: &page.Range,
		Filters: map[string][]string{"account": {"customer_units"}}}
	heldPlan, heldInvalid := ValidateIn(&held, now, zone)

	execute := s.Execute
	if memo != nil {
		execute = memo.execute
	}

	var (
		activityRes *Result
		heldRes     *Result
		products    []billing.MetricsPageProduct
	)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		res, err := execute(gctx, plan)
		if errors.Is(err, eventstore.ErrUnavailable) {
			// The store out of reach fails only the usage lines: the page's
			// currencies are settled from what PostgreSQL holds.
			usageUnknown = true
			fallback := billing.QueryMetricsParams{Measures: withoutUsage, By: []string{"currency"}, Range: &page.Range}
			fallbackPlan, _ := ValidateIn(&fallback, now, zone)
			res, err = execute(gctx, fallbackPlan)
		}
		if err != nil {
			return err
		}
		activityRes = res
		return nil
	})
	if heldInvalid == nil {
		g.Go(func() error {
			res, err := execute(gctx, heldPlan)
			if err != nil {
				return err
			}
			heldRes = res
			return nil
		})
	}
	g.Go(func() error {
		prods, err := s.products(gctx)
		if err != nil {
			return err
		}
		products = prods
		return nil
	})
	if err := g.Wait(); err != nil {
		return Page{}, err
	}

	currencies, err := rankPageCurrencies(activityRes)
	if err != nil {
		return Page{}, err
	}
	out := Page{Range: activityRes.Range, Timezone: activityRes.Timezone, Freshness: activityRes.Freshness, Products: products, Currencies: currencies}
	if heldRes != nil {
		for _, r := range heldRes.Rows {
			if code, _ := r[0].(string); code != "" && !slices.Contains(out.Currencies, code) {
				out.Currencies = append(out.Currencies, code)
			}
		}
	}
	out.Currency = string(page.Currency)
	if asked, ok := moneyutil.LookupCurrency(out.Currency); ok && usageUnknown {
		out.Currency = asked.Code
		if !slices.Contains(out.Currencies, out.Currency) {
			out.Currencies = append(out.Currencies, out.Currency)
		}
	}
	if out.Currency == "" || !slices.Contains(out.Currencies, out.Currency) {
		out.Currency = ""
		if len(out.Currencies) > 0 {
			out.Currency = out.Currencies[0]
		}
	}
	return out, nil
}

// products are the merchant's priced products as customers hold them: a
// tier group once, else each product; those on sale first, by name.
func (s *Service) products(ctx context.Context) ([]billing.MetricsPageProduct, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var rows []gen.ListDashboardProductsRow
	err = s.readTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err = gen.New(tx).ListDashboardProducts(ctx, mid.UUID())
		return err
	})
	if err != nil {
		return nil, err
	}
	return GroupDashboardProducts(rows), nil
}

// GroupDashboardProducts groups priced products as customers hold them: a
// tier group once, else each product; those on sale first, by name.
func GroupDashboardProducts(rows []gen.ListDashboardProductsRow) []billing.MetricsPageProduct {
	out := []billing.MetricsPageProduct{}
	at := map[string]int{}
	for _, r := range rows {
		id, name := billing.ProductID(r.ID).String(), r.DisplayName
		if r.TierGroup != nil {
			id, name = "tier_group:"+*r.TierGroup, *r.TierGroup
		}
		i, ok := at[id]
		if !ok {
			i, at[id] = len(out), len(out)
			out = append(out, billing.MetricsPageProduct{ID: id, Name: name, Archived: true})
		}
		out[i].Archived = out[i].Archived && r.Archived
		out[i].ProductIDs = append(out[i].ProductIDs, billing.ProductID(r.ID))
	}
	slices.SortStableFunc(out, func(a, b billing.MetricsPageProduct) int {
		if a.Archived != b.Archived {
			if a.Archived {
				return 1
			}
			return -1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// takesCurrency reports a query whose measures all take a currency filter
// and that names none.
func takesCurrency(q *billing.QueryMetricsParams) bool {
	if len(q.Measures) == 0 || q.Filters["currency"] != nil {
		return false
	}
	for _, name := range q.Measures {
		m, ok := measureByName[name]
		if !ok || !slices.Contains(m.Dims, "currency") {
			return false
		}
	}
	return true
}

// takesProducts reports a query whose measures all take a product_id filter
// and that names no product.
func takesProducts(q *billing.QueryMetricsParams) bool {
	if len(q.Measures) == 0 || q.Filters["product_id"] != nil || q.Filters["product_group"] != nil {
		return false
	}
	for _, name := range q.Measures {
		m, ok := measureByName[name]
		if !ok || !slices.Contains(m.Dims, "product_id") {
			return false
		}
	}
	return true
}

// splitsProducts reports a query whose measures all count customers per
// product and take product_group, and that neither groups nor filters by a
// product.
func splitsProducts(q *billing.QueryMetricsParams) bool {
	if len(q.Measures) == 0 {
		return false
	}
	for _, d := range []string{"product_id", "product_group"} {
		if slices.Contains(q.By, d) || q.Filters[d] != nil {
			return false
		}
	}
	for _, name := range q.Measures {
		m, ok := measureByName[name]
		if !ok || !m.PerProduct || !slices.Contains(m.Dims, "product_group") {
			return false
		}
	}
	return true
}

func withFilter(filters map[string][]string, dim string, values ...string) map[string][]string {
	out := make(map[string][]string, len(filters)+1)
	for k, v := range filters {
		out[k] = v
	}
	out[dim] = values
	return out
}

// rankPageCurrencies orders activityRes's currencies by descending cash in
// major units, handling both live MoneyCell values and JSON-cached decimal
// strings without double-scaling.
func rankPageCurrencies(activityRes *Result) ([]string, error) {
	type row struct {
		currency string
		cash     *big.Rat
	}
	cash := slices.IndexFunc(activityRes.Columns, func(c Column) bool { return c.Name == "cash" })
	rows := make([]row, 0, len(activityRes.Rows))
	for _, r := range activityRes.Rows {
		code, _ := r[0].(string)
		amount := new(big.Rat)
		if cash >= 0 {
			var err error
			amount, err = cellMajorAmount(r[cash], code)
			if err != nil {
				return nil, err
			}
		}
		rows = append(rows, row{code, amount})
	}
	slices.SortStableFunc(rows, func(a, b row) int { return b.cash.Cmp(a.cash) })
	var out []string
	if len(rows) > 0 {
		out = make([]string, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.currency)
		}
	}
	return out, nil
}

// cellMajorAmount is a money cell's exact major-unit amount: 0 for an empty
// cell, scaling native-unit MoneyCell/int64 values by their decimal scale and
// parsing JSON-cached decimal strings directly as major units.
func cellMajorAmount(v any, currency string) (*big.Rat, error) {
	switch c := v.(type) {
	case nil:
		return new(big.Rat), nil
	case MoneyCell:
		return scaleDownRat(new(big.Rat).SetInt64(c.Amount), c.Scale), nil
	case string:
		r, ok := new(big.Rat).SetString(c)
		if !ok {
			return nil, fmt.Errorf("metrics: cell %q is not a decimal", c)
		}
		return r, nil
	case int64:
		r := new(big.Rat).SetInt64(c)
		if scale, ok := moneyutil.CurrencyScale(currency); ok {
			return scaleDownRat(r, scale), nil
		}
		return r, nil
	case json.Number:
		r, ok := new(big.Rat).SetString(string(c))
		if !ok {
			return nil, fmt.Errorf("metrics: cell %q is not a number", c)
		}
		if scale, ok := moneyutil.CurrencyScale(currency); ok {
			return scaleDownRat(r, scale), nil
		}
		return r, nil
	}
	return nil, fmt.Errorf("metrics: cell of type %T is not a money amount", v)
}

func scaleDownRat(r *big.Rat, scale int) *big.Rat {
	if scale <= 0 {
		return r
	}
	denom := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)
	return r.Quo(r, new(big.Rat).SetInt(denom))
}
