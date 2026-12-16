package ledger

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
)

const (
	dstDefaultCreditSeeds = 300
	dstDefaultCreditSteps = 80
)

type dstCreditConfig struct {
	seeds []uint64
	steps int
}

func loadDSTCreditConfig(t *testing.T) dstCreditConfig {
	t.Helper()
	steps := dstDefaultCreditSteps
	if raw := strings.TrimSpace(os.Getenv("OPENRAILS_DST_STEPS")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			t.Fatalf("invalid OPENRAILS_DST_STEPS=%q: %v", raw, err)
		}
		steps = v
	}
	if raw := strings.TrimSpace(os.Getenv("OPENRAILS_DST_SEED")); raw != "" {
		seed, err := strconv.ParseUint(raw, 0, 64)
		if err != nil {
			t.Fatalf("invalid OPENRAILS_DST_SEED=%q: %v", raw, err)
		}
		return dstCreditConfig{seeds: []uint64{seed}, steps: steps}
	}
	count := dstDefaultCreditSeeds
	if raw := strings.TrimSpace(os.Getenv("OPENRAILS_DST_SEEDS")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			t.Fatalf("invalid OPENRAILS_DST_SEEDS=%q: %v", raw, err)
		}
		count = v
	}
	seeds := make([]uint64, count)
	for i := range count {
		seeds[i] = uint64(i + 1)
	}
	return dstCreditConfig{seeds: seeds, steps: steps}
}

type dstGrant struct {
	ID            uuid.UUID
	OriginGrantID uuid.UUID
	Amount        int64
	Remaining     int64
	PaidAmount    int64
	Priority      int16
	FundingSource string
	Source        string
	Scope         GrantScope
	CreatedAt     time.Time
	ExpiresAt     *time.Time
	Hop           int
}

type dstDrawRecord struct {
	GrantID       uuid.UUID
	OriginGrantID uuid.UUID
	Amount        int64
	Basis         int64
	ReturnedFace  int64
	ReturnedBasis int64
	Priority      int16
	FundingSource string
	Source        string
	Scope         GrantScope
	ExpiresAt     *time.Time
}

type dstCreditWorld struct {
	seed     uint64
	rng      *rand.Rand
	clock    time.Time
	products []uuid.UUID
	meters   []string
	origins  []billing.InvoiceOrigin

	grants    []*dstGrant
	grantByID map[uuid.UUID]*dstGrant
	draws     []*dstDrawRecord
	history   []string
	nextSeq   int

	// Global conservation accumulators.
	totalMintedFace           int64
	totalSpentFace            int64
	totalExpiredBreakageFace  int64
	totalPaidIn               int64
	totalRecognizedSpendBasis int64
	totalBreakageBasis        int64
}

func newDSTCreditWorld(seed uint64) *dstCreditWorld {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC).
		Add(time.Duration(rng.IntN(90*24)) * time.Hour)

	w := &dstCreditWorld{
		seed:      seed,
		rng:       rng,
		clock:     base,
		grantByID: make(map[uuid.UUID]*dstGrant),
		meters:    []string{"tokens", "gpu_seconds", "api_calls"},
		origins: []billing.InvoiceOrigin{
			billing.InvoiceOriginCheckout,
			billing.InvoiceOriginMerchant,
			billing.InvoiceOriginSubscription,
			billing.InvoiceOriginUsage,
		},
	}
	w.products = []uuid.UUID{w.nextUUID(), w.nextUUID(), w.nextUUID()}
	return w
}

func (w *dstCreditWorld) nextUUID() uuid.UUID {
	var u uuid.UUID
	binary.BigEndian.PutUint64(u[0:8], w.rng.Uint64())
	binary.BigEndian.PutUint64(u[8:16], w.rng.Uint64())
	u[6] = (u[6] & 0x0f) | 0x40
	u[8] = (u[8] & 0x3f) | 0x80
	return u
}

func (w *dstCreditWorld) logStep(step int, msg string) {
	w.history = append(w.history, fmt.Sprintf("step=%02d now=%s %s", step, w.clock.UTC().Format(time.RFC3339), msg))
}

func (w *dstCreditWorld) failf(t *testing.T, step int, format string, args ...any) {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "DST CREDIT FAILURE: OPENRAILS_DST_SEED=%d step=%d\n", w.seed, step)
	fmt.Fprintf(&b, "Invariant violation: "+format+"\n", args...)
	fmt.Fprintf(&b, "Totals: mintedFace=%d spentFace=%d breakageFace=%d | paidIn=%d recognizedSpend=%d breakageBasis=%d\n",
		w.totalMintedFace, w.totalSpentFace, w.totalExpiredBreakageFace,
		w.totalPaidIn, w.totalRecognizedSpendBasis, w.totalBreakageBasis)
	b.WriteString("History:\n")
	for _, h := range w.history {
		b.WriteString("  " + h + "\n")
	}
	t.Fatal(b.String())
}

func (w *dstCreditWorld) randomAmount() int64 {
	switch w.rng.IntN(5) {
	case 0:
		// Tiny odd/prime values to stress rounding and fractional basis conservation.
		return int64(1 + w.rng.IntN(29))
	case 1:
		return int64(1 + w.rng.IntN(1_000))
	case 2:
		return int64(1 + w.rng.IntN(100_000))
	case 3:
		return int64(1 + w.rng.IntN(10_000_000))
	default:
		return int64(1 + w.rng.IntN(100_000_000))
	}
}

func (w *dstCreditWorld) randomGrantScope() GrantScope {
	// 25% unrestricted, 75% scoped across 1..3 axes.
	if w.rng.IntN(4) == 0 {
		return GrantScope{}
	}
	var sc GrantScope
	useProd := w.rng.IntN(2) == 0
	useMeter := w.rng.IntN(2) == 0
	useOrigin := w.rng.IntN(2) == 0
	if !useProd && !useMeter && !useOrigin {
		useProd = true
	}
	if useProd {
		n := 1 + w.rng.IntN(2)
		for range n {
			sc.ProductIDs = append(sc.ProductIDs, w.products[w.rng.IntN(len(w.products))])
		}
	}
	if useMeter {
		n := 1 + w.rng.IntN(2)
		for range n {
			sc.MeterKeys = append(sc.MeterKeys, w.meters[w.rng.IntN(len(w.meters))])
		}
	}
	if useOrigin {
		n := 1 + w.rng.IntN(3)
		for range n {
			sc.Origins = append(sc.Origins, w.origins[w.rng.IntN(len(w.origins))])
		}
		if len(sc.MeterKeys) > 0 && !slices.Contains(sc.Origins, billing.InvoiceOriginUsage) {
			sc.Origins = append(sc.Origins, billing.InvoiceOriginUsage)
		}
	}
	return CanonicalizeGrantScope(sc)
}

func (w *dstCreditWorld) randomDrawScope() DrawScope {
	switch w.rng.IntN(6) {
	case 0:
		// Empty/unscoped line (e.g. shipping or fee) — only matches unrestricted grants.
		return DrawScope{}
	case 1:
		// Checkout line with or without product.
		var p *uuid.UUID
		if w.rng.IntN(4) != 0 {
			id := w.products[w.rng.IntN(len(w.products))]
			p = &id
		}
		return DrawScope{Origin: billing.InvoiceOriginCheckout, ProductID: p}
	case 2:
		// Subscription line.
		id := w.products[w.rng.IntN(len(w.products))]
		return DrawScope{Origin: billing.InvoiceOriginSubscription, ProductID: &id}
	case 3, 4:
		// Usage line with optional meter & product.
		var p *uuid.UUID
		if w.rng.IntN(4) != 0 {
			id := w.products[w.rng.IntN(len(w.products))]
			p = &id
		}
		meter := ""
		if w.rng.IntN(4) != 0 {
			meter = w.meters[w.rng.IntN(len(w.meters))]
		}
		return DrawScope{Origin: billing.InvoiceOriginUsage, ProductID: p, MeterKey: meter}
	default:
		// Merchant-origin line.
		var p *uuid.UUID
		if w.rng.IntN(2) == 0 {
			id := w.products[w.rng.IntN(len(w.products))]
			p = &id
		}
		return DrawScope{Origin: billing.InvoiceOriginMerchant, ProductID: p}
	}
}

func (w *dstCreditWorld) addGrant(g *dstGrant) {
	w.grants = append(w.grants, g)
	w.grantByID[g.ID] = g
}

func (w *dstCreditWorld) opMint(t *testing.T, step int) {
	t.Helper()
	amount := w.randomAmount()
	var paid int64
	var funding FundingSource
	var source string
	switch w.rng.IntN(4) {
	case 0:
		// Free promotional / allowance grant.
		paid = 0
		funding = Grant
		if w.rng.IntN(2) == 0 {
			source = "promo"
		} else {
			source = "allowance"
		}
	case 1:
		// Discounted paid grant (partial basis).
		if amount > 1 {
			paid = 1 + w.rng.Int64N(amount-1)
		} else {
			paid = 1
		}
		funding = Purchase
		source = "purchase"
	case 2:
		// Full-face paid grant.
		paid = amount
		funding = Purchase
		source = "purchase"
	case 3:
		// Recurring subscription-included credit grant.
		if w.rng.IntN(2) == 0 {
			paid = amount
		} else if amount > 1 {
			paid = 1 + w.rng.Int64N(amount-1)
		} else {
			paid = 1
		}
		funding = Recurring
		source = "invoice"
	}

	prio := int16(1 + w.rng.IntN(3))
	scope := w.randomGrantScope()
	if err := ValidateGrantScope(scope); err != nil {
		w.failf(t, step, "generated invalid grant scope: %v", err)
	}
	var exp *time.Time
	if w.rng.IntN(3) != 0 {
		e := w.clock.Add(time.Duration(1+w.rng.IntN(45*24)) * time.Hour)
		exp = &e
	}
	// Occasionally tie CreatedAt with an existing grant to stress ID tiebreaker.
	createdAt := w.clock
	if len(w.grants) > 0 && w.rng.IntN(4) == 0 {
		createdAt = w.grants[w.rng.IntN(len(w.grants))].CreatedAt
	}

	id := w.nextUUID()
	g := &dstGrant{
		ID:            id,
		OriginGrantID: id,
		Amount:        amount,
		Remaining:     amount,
		PaidAmount:    paid,
		Priority:      prio,
		FundingSource: string(funding),
		Source:        source,
		Scope:         scope,
		CreatedAt:     createdAt,
		ExpiresAt:     exp,
	}
	w.addGrant(g)
	w.totalMintedFace += amount
	w.totalPaidIn += paid
	w.logStep(step, fmt.Sprintf("mint id=%s amt=%d paid=%d prio=%d scoped=%t exp=%v",
		id.String()[:8], amount, paid, prio, scope.IsScoped(), exp != nil))
}

func (w *dstCreditWorld) liveSpendableSnapshot() []SpendableGrant {
	out := make([]SpendableGrant, 0, len(w.grants))
	for _, g := range w.grants {
		if g.Remaining <= 0 {
			continue
		}
		if g.ExpiresAt != nil && !g.ExpiresAt.After(w.clock) {
			continue
		}
		var expCopy *time.Time
		if g.ExpiresAt != nil {
			t := *g.ExpiresAt
			expCopy = &t
		}
		out = append(out, SpendableGrant{
			ID:            g.ID,
			Priority:      g.Priority,
			ExpiresAt:     expCopy,
			CreatedAt:     g.CreatedAt,
			Available:     g.Remaining,
			FundingSource: g.FundingSource,
			Source:        g.Source,
			Scope:         CanonicalizeGrantScope(g.Scope),
		})
	}
	return out
}

func shuffleGrants(rng *rand.Rand, s []SpendableGrant) {
	for i := len(s) - 1; i > 0; i-- {
		j := rng.IntN(i + 1)
		s[i], s[j] = s[j], s[i]
	}
}

func grantEligibleForDraw(g SpendableGrant, excludeRecurring bool) bool {
	if g.Available <= 0 {
		return false
	}
	if excludeRecurring && (g.FundingSource == string(Recurring) || g.Source == "allowance") {
		return false
	}
	return true
}

func plansEqual(a, b ScopedDrawPlan) bool {
	return a.Total == b.Total &&
		slices.Equal(a.Credited, b.Credited) &&
		slices.Equal(a.Legs, b.Legs)
}

func (w *dstCreditWorld) opDraw(t *testing.T, step int) {
	t.Helper()
	snap := w.liveSpendableSnapshot()
	if len(snap) == 0 {
		w.opMint(t, step)
		return
	}

	numLines := 1 + w.rng.IntN(5)
	allocs := make([]ScopedAllocation, numLines)
	var totalNeed int64
	for i := range numLines {
		amt := w.randomAmount()
		allocs[i] = ScopedAllocation{
			Scope:  w.randomDrawScope(),
			Amount: amt,
		}
		totalNeed += amt
	}

	excludeRecurring := w.rng.IntN(4) == 0
	useCap := w.rng.IntN(4) == 0
	maxTotal := int64(math.MaxInt64)
	if useCap {
		switch w.rng.IntN(3) {
		case 0:
			maxTotal = 0
		case 1:
			maxTotal = 1 + w.rng.Int64N(max(totalNeed, 1))
		case 2:
			maxTotal = totalNeed + 100
		}
	}

	// Shuffle snapshot twice to test strict determinism and input-order independence.
	snap1 := slices.Clone(snap)
	snap2 := slices.Clone(snap)
	shuffleGrants(w.rng, snap1)
	shuffleGrants(w.rng, snap2)

	var plan1, plan2 ScopedDrawPlan
	if useCap {
		plan1 = PlanScopedDrawCapped(snap1, allocs, excludeRecurring, maxTotal)
		plan2 = PlanScopedDrawCapped(snap2, allocs, excludeRecurring, maxTotal)
	} else {
		plan1 = PlanScopedDraw(snap1, allocs, excludeRecurring)
		plan2 = PlanScopedDraw(snap2, allocs, excludeRecurring)
	}

	// Invariant 6: Determinism across independent calls & input permutations.
	if !plansEqual(plan1, plan2) {
		w.failf(t, step, "non-deterministic PlanScopedDraw:\nplan1=%+v\nplan2=%+v", plan1, plan2)
	}

	// Verify plan structural invariants, scope isolation, and waterfall optimality.
	w.verifyDrawPlan(t, step, snap, allocs, excludeRecurring, maxTotal, plan1)

	// Apply plan legs to in-memory grants and accumulate exact ASC 606 basis.
	for _, leg := range plan1.Legs {
		g := w.grantByID[leg.GrantID]
		if g == nil {
			w.failf(t, step, "plan drew unknown grant %s", leg.GrantID)
		}
		if leg.Amount <= 0 || leg.Amount > g.Remaining {
			w.failf(t, step, "invalid leg amount %d for grant %s (remaining=%d)", leg.Amount, g.ID, g.Remaining)
		}
		beforeWorth := Worth(g.PaidAmount, g.Amount, g.Remaining)
		g.Remaining -= leg.Amount
		afterWorth := Worth(g.PaidAmount, g.Amount, g.Remaining)
		legBasis := beforeWorth - afterWorth
		if legBasis < 0 {
			w.failf(t, step, "negative spend basis %d on grant %s (before=%d after=%d)", legBasis, g.ID, beforeWorth, afterWorth)
		}

		w.totalSpentFace += leg.Amount
		w.totalRecognizedSpendBasis += legBasis

		var expCopy *time.Time
		if g.ExpiresAt != nil {
			et := *g.ExpiresAt
			expCopy = &et
		}
		w.draws = append(w.draws, &dstDrawRecord{
			GrantID:       g.ID,
			OriginGrantID: g.OriginGrantID,
			Amount:        leg.Amount,
			Basis:         legBasis,
			Priority:      g.Priority,
			FundingSource: g.FundingSource,
			Source:        g.Source,
			Scope:         CanonicalizeGrantScope(g.Scope),
			ExpiresAt:     expCopy,
		})
	}

	// Cross-check Spread exactness on credited allocations whenever plan.Total > 0.
	if plan1.Total > 0 {
		spreadAmt := 1 + w.rng.Int64N(plan1.Total)
		parts := Spread(spreadAmt, plan1.Credited)
		if sum(parts) != spreadAmt {
			w.failf(t, step, "Spread(%d, %v) summed to %d", spreadAmt, plan1.Credited, sum(parts))
		}
		for i, p := range parts {
			if p < 0 || p > plan1.Credited[i] {
				w.failf(t, step, "Spread part[%d]=%d out of bounds [0, %d]", i, p, plan1.Credited[i])
			}
		}
	}

	w.logStep(step, fmt.Sprintf("draw lines=%d need=%d exclRec=%t cap=%v total=%d legs=%d",
		numLines, totalNeed, excludeRecurring, useCap, plan1.Total, len(plan1.Legs)))
}

func (w *dstCreditWorld) verifyDrawPlan(
	t *testing.T,
	step int,
	snap []SpendableGrant,
	allocs []ScopedAllocation,
	excludeRecurring bool,
	maxTotal int64,
	plan ScopedDrawPlan,
) {
	t.Helper()
	if len(plan.Credited) != len(allocs) {
		w.failf(t, step, "len(Credited)=%d != len(allocs)=%d", len(plan.Credited), len(allocs))
	}
	var sumCredited int64
	for i, c := range plan.Credited {
		if c < 0 || c > allocs[i].Amount {
			w.failf(t, step, "Credited[%d]=%d out of bounds [0, %d]", i, c, allocs[i].Amount)
		}
		sumCredited += c
	}
	if sumCredited != plan.Total {
		w.failf(t, step, "sum(Credited)=%d != plan.Total=%d", sumCredited, plan.Total)
	}
	if maxTotal >= 0 && plan.Total > maxTotal {
		w.failf(t, step, "plan.Total=%d exceeded cap=%d", plan.Total, maxTotal)
	}

	snapByID := make(map[uuid.UUID]SpendableGrant, len(snap))
	for _, g := range snap {
		snapByID[g.ID] = g
	}

	drawnByID := make(map[uuid.UUID]int64, len(plan.Legs))
	var sumLegs int64
	for i, leg := range plan.Legs {
		if leg.Amount <= 0 {
			w.failf(t, step, "non-positive leg amount %d for grant %s", leg.Amount, leg.GrantID)
		}
		if _, dup := drawnByID[leg.GrantID]; dup {
			w.failf(t, step, "duplicate DrawLeg for grant %s (legs must merge per grant)", leg.GrantID)
		}
		g, ok := snapByID[leg.GrantID]
		if !ok {
			w.failf(t, step, "DrawLeg references non-live grant %s", leg.GrantID)
		}
		if !grantEligibleForDraw(g, excludeRecurring) {
			w.failf(t, step, "DrawLeg drew ineligible grant %s (funding=%s source=%s excludeRecurring=%t)",
				g.ID, g.FundingSource, g.Source, excludeRecurring)
		}
		if leg.Amount > g.Available {
			w.failf(t, step, "DrawLeg amount %d exceeds grant %s Available=%d", leg.Amount, g.ID, g.Available)
		}
		if i > 0 {
			prev := snapByID[plan.Legs[i-1].GrantID]
			if compareGrantsWaterfall(prev, g) >= 0 {
				w.failf(t, step, "DrawLegs out of canonical waterfall order: prev=%+v cur=%+v", prev, g)
			}
		}

		// Invariant 4 (Zero Scope Laundering): verify grant matches at least one
		// positive allocation and never exceeds the sum of matching allocations.
		var maxMatchable int64
		for _, a := range allocs {
			if a.Amount > 0 && MatchesScope(g.Scope, a.Scope) {
				maxMatchable += a.Amount
			}
		}
		if maxMatchable == 0 || leg.Amount > maxMatchable {
			w.failf(t, step, "SCOPE LAUNDERING: grant %s (scope=%+v) drew %d but max matchable across allocs is %d",
				g.ID, g.Scope, leg.Amount, maxMatchable)
		}

		drawnByID[leg.GrantID] = leg.Amount
		sumLegs += leg.Amount
	}
	if sumLegs != plan.Total {
		w.failf(t, step, "sum(Legs)=%d != plan.Total=%d", sumLegs, plan.Total)
	}

	// Independent canonical reference check for Invariant 4 (zero scope laundering
	// per micro-unit) and Invariant 5 (strict waterfall optimality).
	ordered := slices.Clone(snap)
	slices.SortFunc(ordered, compareGrantsWaterfall)

	// Check strict waterfall optimality: if any eligible grant gHi has unspent
	// balance while a strictly lower-precedence grant gLo was drawn, every
	// allocation matching gHi MUST be 100% funded.
	for hiIdx, gHi := range ordered {
		if !grantEligibleForDraw(gHi, excludeRecurring) {
			continue
		}
		unspent := gHi.Available - drawnByID[gHi.ID]
		if unspent <= 0 {
			continue
		}
		lowerDrawn := false
		for loIdx := hiIdx + 1; loIdx < len(ordered); loIdx++ {
			if drawnByID[ordered[loIdx].ID] > 0 {
				lowerDrawn = true
				break
			}
		}
		if lowerDrawn {
			for i, a := range allocs {
				if a.Amount > 0 && MatchesScope(gHi.Scope, a.Scope) && plan.Credited[i] < a.Amount {
					w.failf(t, step, "WATERFALL VIOLATION: higher-precedence eligible grant %s still has %d unspent while lower grant was drawn and matching alloc[%d] only received %d/%d",
						gHi.ID, unspent, i, plan.Credited[i], a.Amount)
				}
			}
		}
	}

	// Also verify no matching eligible grant was left unspent when an allocation
	// remained underfunded and global cap was not hit.
	if plan.Total < maxTotal {
		for i, a := range allocs {
			if plan.Credited[i] < a.Amount {
				for _, g := range ordered {
					if !grantEligibleForDraw(g, excludeRecurring) {
						continue
					}
					if MatchesScope(g.Scope, a.Scope) && drawnByID[g.ID] < g.Available {
						w.failf(t, step, "UNDERFUNDED ALLOCATION: alloc[%d] got %d/%d (below cap %d) while matching eligible grant %s has %d unspent",
							i, plan.Credited[i], a.Amount, maxTotal, g.ID, g.Available-drawnByID[g.ID])
					}
				}
			}
		}
	}
}

func (w *dstCreditWorld) opReturn(t *testing.T, step int) {
	t.Helper()
	var candidates []*dstDrawRecord
	for _, d := range w.draws {
		if d.Amount-d.ReturnedFace > 0 {
			candidates = append(candidates, d)
		}
	}
	if len(candidates) == 0 {
		w.opMint(t, step)
		return
	}
	rec := candidates[w.rng.IntN(len(candidates))]
	avail := rec.Amount - rec.ReturnedFace
	var retFace int64
	if avail == 1 || w.rng.IntN(3) == 0 {
		retFace = avail
	} else {
		retFace = 1 + w.rng.Int64N(avail)
	}

	newReturnedFace := rec.ReturnedFace + retFace
	newReturnedBasis := Share(rec.Basis, newReturnedFace, rec.Amount)
	retBasis := newReturnedBasis - rec.ReturnedBasis
	if retBasis < 0 || newReturnedBasis > rec.Basis {
		w.failf(t, step, "invalid return basis: retBasis=%d newReturnedBasis=%d rec.Basis=%d", retBasis, newReturnedBasis, rec.Basis)
	}
	if newReturnedFace == rec.Amount && newReturnedBasis != rec.Basis {
		w.failf(t, step, "full return basis drift: returned %d != original %d", newReturnedBasis, rec.Basis)
	}
	rec.ReturnedFace = newReturnedFace
	rec.ReturnedBasis = newReturnedBasis

	w.totalSpentFace -= retFace
	w.totalRecognizedSpendBasis -= retBasis

	var expCopy *time.Time
	if rec.ExpiresAt != nil {
		et := *rec.ExpiresAt
		expCopy = &et
	}
	lapsed := expCopy != nil && !expCopy.After(w.clock)

	id := w.nextUUID()
	replacement := &dstGrant{
		ID:            id,
		OriginGrantID: rec.OriginGrantID,
		Amount:        retFace,
		Remaining:     retFace,
		PaidAmount:    retBasis,
		Priority:      rec.Priority,
		FundingSource: rec.FundingSource,
		Source:        UsageReversal,
		Scope:         CanonicalizeGrantScope(rec.Scope),
		CreatedAt:     w.clock,
		ExpiresAt:     expCopy,
	}
	if lapsed {
		replacement.Remaining = 0
		w.totalExpiredBreakageFace += retFace
		w.totalBreakageBasis += retBasis
	}
	w.addGrant(replacement)
	w.logStep(step, fmt.Sprintf("return from=%s face=%d basis=%d lapsed=%t scoped=%t",
		rec.GrantID.String()[:8], retFace, retBasis, lapsed, replacement.Scope.IsScoped()))
}

func (w *dstCreditWorld) opAdvanceAndExpire(t *testing.T, step int) {
	t.Helper()
	delta := time.Duration(1+w.rng.IntN(20*24)) * time.Hour
	w.clock = w.clock.Add(delta)

	expiredCount := 0
	rolledCount := 0
	// Snapshot slice length so newly minted rollover grants whose new expiry is
	// in the future are not re-scanned in the same tick.
	n := len(w.grants)
	for i := range n {
		g := w.grants[i]
		if g.Remaining <= 0 || g.ExpiresAt == nil || g.ExpiresAt.After(w.clock) {
			continue
		}
		var rolloverCap int64
		switch w.rng.IntN(3) {
		case 0:
			rolloverCap = 0 // full breakage
		case 1:
			if g.Remaining > 1 {
				rolloverCap = 1 + w.rng.Int64N(g.Remaining-1) // partial rollover + breakage
			}
		case 2:
			rolloverCap = g.Remaining + int64(w.rng.IntN(1000)) // full rollover (zero breakage)
		}

		prevRemaining := g.Remaining
		beforeWorth := Worth(g.PaidAmount, g.Amount, prevRemaining)
		roll, broken, rollPaid, brokenWorth := RolloverSplit(g.PaidAmount, g.Amount, prevRemaining, rolloverCap)

		if roll+broken != prevRemaining {
			w.failf(t, step, "RolloverSplit face mismatch: roll=%d + broken=%d != remaining=%d", roll, broken, prevRemaining)
		}
		if rollPaid+brokenWorth != beforeWorth {
			w.failf(t, step, "RolloverSplit basis mismatch: rollPaid=%d + brokenWorth=%d != Worth=%d (paid=%d amt=%d rem=%d cap=%d)",
				rollPaid, brokenWorth, beforeWorth, g.PaidAmount, g.Amount, prevRemaining, rolloverCap)
		}
		// Verify exact movement sequence: Rollover (-roll, 0 breakage), Expire (-broken, brokenWorth breakage).
		if gotBreak := Worth(g.PaidAmount, g.Amount, broken) - Worth(g.PaidAmount, g.Amount, 0); gotBreak != brokenWorth {
			w.failf(t, step, "RolloverSplit movement breakage mismatch: got=%d want=%d", gotBreak, brokenWorth)
		}

		g.Remaining = 0
		w.totalExpiredBreakageFace += broken
		w.totalBreakageBasis += brokenWorth
		expiredCount++

		if roll > 0 {
			newExp := w.clock.Add(time.Duration(24+w.rng.IntN(30*24)) * time.Hour)
			funding := string(Grant)
			if rollPaid > 0 {
				funding = string(Purchase)
			}
			id := w.nextUUID()
			w.addGrant(&dstGrant{
				ID:            id,
				OriginGrantID: g.OriginGrantID,
				Amount:        roll,
				Remaining:     roll,
				PaidAmount:    rollPaid,
				Priority:      g.Priority,
				FundingSource: funding,
				Source:        "commit_rollover",
				Scope:         CanonicalizeGrantScope(g.Scope),
				CreatedAt:     w.clock,
				ExpiresAt:     &newExp,
				Hop:           g.Hop + 1,
			})
			rolledCount++
		}
	}
	w.logStep(step, fmt.Sprintf("clock +%s expired=%d rolled=%d", delta, expiredCount, rolledCount))
}

func (w *dstCreditWorld) assertConservation(t *testing.T, step int) {
	t.Helper()
	var totalRemainingFace int64
	var totalRemainingBasis int64

	for _, g := range w.grants {
		// Invariant 1: Zero negative balances & remaining bounded by amount.
		if g.Remaining < 0 || g.Remaining > g.Amount {
			w.failf(t, step, "grant %s invalid remaining=%d (amount=%d)", g.ID, g.Remaining, g.Amount)
		}
		if g.PaidAmount < 0 {
			w.failf(t, step, "grant %s negative PaidAmount=%d", g.ID, g.PaidAmount)
		}
		remBasis := Worth(g.PaidAmount, g.Amount, g.Remaining)
		if remBasis < 0 || remBasis > g.PaidAmount {
			w.failf(t, step, "grant %s invalid Worth=%d (paid=%d amt=%d rem=%d)", g.ID, remBasis, g.PaidAmount, g.Amount, g.Remaining)
		}
		totalRemainingFace += g.Remaining
		totalRemainingBasis += remBasis

		// Anti-laundering check: every derived grant (return or rollover) must preserve
		// the exact canonical scope of its origin grant.
		orig := w.grantByID[g.OriginGrantID]
		if orig == nil {
			w.failf(t, step, "grant %s references missing origin %s", g.ID, g.OriginGrantID)
		}
		if !grantScopesEqual(orig.Scope, g.Scope) {
			w.failf(t, step, "SCOPE LAUNDERING ON DERIVED GRANT: grant %s (source=%s hop=%d) scope=%+v != origin %s scope=%+v",
				g.ID, g.Source, g.Hop, g.Scope, orig.ID, orig.Scope)
		}
	}

	// Invariant 2: Exact face-value conservation to the micro-unit.
	accountedFace := totalRemainingFace + w.totalSpentFace + w.totalExpiredBreakageFace
	if accountedFace != w.totalMintedFace {
		w.failf(t, step, "FACE VALUE CONSERVATION LEAK: minted=%d != remaining(%d) + spent(%d) + breakage(%d) = %d (diff=%d)",
			w.totalMintedFace, totalRemainingFace, w.totalSpentFace, w.totalExpiredBreakageFace, accountedFace, w.totalMintedFace-accountedFace)
	}

	// Invariant 3: Exact ASC 606 paid cost-basis conservation to the micro-unit.
	accountedBasis := totalRemainingBasis + w.totalRecognizedSpendBasis + w.totalBreakageBasis
	if accountedBasis != w.totalPaidIn {
		w.failf(t, step, "ASC 606 PAID BASIS CONSERVATION LEAK: paidIn=%d != remainingBasis(%d) + spendBasis(%d) + breakageBasis(%d) = %d (diff=%d)",
			w.totalPaidIn, totalRemainingBasis, w.totalRecognizedSpendBasis, w.totalBreakageBasis, accountedBasis, w.totalPaidIn-accountedBasis)
	}
}

func grantScopesEqual(a, b GrantScope) bool {
	ca, cb := CanonicalizeGrantScope(a), CanonicalizeGrantScope(b)
	return slices.Equal(ca.ProductIDs, cb.ProductIDs) &&
		slices.Equal(ca.MeterKeys, cb.MeterKeys) &&
		slices.Equal(ca.Origins, cb.Origins)
}

func TestDSTCreditWaterfallAndASC606(t *testing.T) {
	cfg := loadDSTCreditConfig(t)
	for _, seed := range cfg.seeds {
		w := newDSTCreditWorld(seed)
		func() {
			defer func() {
				if r := recover(); r != nil {
					w.failf(t, len(w.history)-1, "PANIC: %v", r)
				}
			}()

			// Seed initial grants so draws have rich contention right away.
			for range 3 {
				w.opMint(t, 0)
			}
			w.assertConservation(t, 0)

			for step := 1; step <= cfg.steps; step++ {
				roll := w.rng.IntN(100)
				switch {
				case roll < 30:
					w.opMint(t, step)
				case roll < 65:
					w.opDraw(t, step)
				case roll < 82:
					w.opReturn(t, step)
				default:
					w.opAdvanceAndExpire(t, step)
				}
				w.assertConservation(t, step)
			}

			// Final sweep: advance far enough to expire all bounded grants and verify
			// final conservation after full drain/rollover/breakage.
			w.clock = w.clock.Add(365 * 24 * time.Hour)
			w.opAdvanceAndExpire(t, cfg.steps+1)
			w.assertConservation(t, cfg.steps+1)
		}()
	}
}
