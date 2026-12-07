package usagestreams

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func TestFairGateSizing(t *testing.T) {
	for _, tc := range []struct {
		maxConns int
		total    int
		reserved int
	}{
		{0, 24, 6},
		{32, 24, 6},
		{8, 8, 2},
		{10, 8, 2},
		{100, 75, 18},
	} {
		g := NewFairGate(tc.maxConns)
		require.Equal(t, tc.total, g.TotalSlots(), "maxConns=%d", tc.maxConns)
		require.Equal(t, tc.reserved, g.ReservedSlots(), "maxConns=%d", tc.maxConns)
	}
}

func TestFairGateWorkConservingAndMultiTenantIsolation(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	g := NewFairGate(8) // total=8, reserved=2, cap under contention=6
	g.waitTimeout = 60 * time.Millisecond
	g.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	mA, mB := uuid.New(), uuid.New()

	// Single merchant gets 100% of totalSlots (work-conserving).
	releases := make([]func(), 0, 8)
	for range 8 {
		rel, err := g.Acquire(t.Context(), mA)
		require.NoError(t, err)
		releases = append(releases, rel)
	}
	// 9th times out cleanly with 503 service_unavailable.
	_, err := g.Acquire(t.Context(), mA)
	require.Error(t, err)
	var coded *apperr.Error
	require.ErrorAs(t, err, &coded)
	require.Equal(t, http.StatusServiceUnavailable, coded.Status)
	require.Equal(t, billing.CodeServiceUnavailable, coded.Code)

	for _, rel := range releases {
		rel()
	}

	// Activate merchant B so A is now contending.
	relB, err := g.Acquire(t.Context(), mB)
	require.NoError(t, err)
	relB()

	// Merchant A is capped at totalSlots - reservedSlots = 6 while B was active within 5s.
	relA := make([]func(), 0, 6)
	for range 6 {
		rel, err := g.Acquire(t.Context(), mA)
		require.NoError(t, err)
		relA = append(relA, rel)
	}
	_, err = g.Acquire(t.Context(), mA)
	require.ErrorIs(t, err, errFairGateBusy, "merchant A must be capped while merchant B is recently active")

	// Reserved slots (2) remain immediately available for merchant B!
	relB1, err := g.Acquire(t.Context(), mB)
	require.NoError(t, err)
	relB2, err := g.Acquire(t.Context(), mB)
	require.NoError(t, err)
	relB1()
	relB2()

	// Once activeWindow (5s) passes with B idle, A regains 100% of totalSlots.
	advance(fairActiveWindow + time.Second)
	relA7, err := g.Acquire(t.Context(), mA)
	require.NoError(t, err)
	relA8, err := g.Acquire(t.Context(), mA)
	require.NoError(t, err)
	relA7()
	relA8()
	for _, rel := range relA {
		rel()
	}
}

func TestFairGateWakesSmallestInFlightFirstWithFIFOTieBreak(t *testing.T) {
	g := NewFairGate(8) // total=8, reserved=2, cap=6
	g.waitTimeout = 2 * time.Second

	mA, mB, mC := uuid.New(), uuid.New(), uuid.New()
	// Fill all 8 slots: 5 for A, 3 for C.
	relA := make([]func(), 5)
	for i := range 5 {
		var err error
		relA[i], err = g.Acquire(t.Context(), mA)
		require.NoError(t, err)
	}
	relC := make([]func(), 3)
	for i := range 3 {
		var err error
		relC[i], err = g.Acquire(t.Context(), mC)
		require.NoError(t, err)
	}

	woken := make(chan string, 4)
	enqueue := func(label string, m uuid.UUID) {
		go func() {
			rel, err := g.Acquire(t.Context(), m)
			if err == nil {
				woken <- label
				// Hold briefly so subsequent wake sees updated inFlight.
				time.Sleep(40 * time.Millisecond)
				rel()
			}
		}()
	}

	// Enqueue A first (inFlight=5), then B1 (inFlight=0), then B2 (inFlight=0).
	enqueue("A", mA)
	time.Sleep(10 * time.Millisecond)
	enqueue("B1", mB)
	time.Sleep(10 * time.Millisecond)
	enqueue("B2", mB)
	time.Sleep(10 * time.Millisecond)

	// Release one slot: B1 (smallest inFlight=0, earliest seq) must wake before A!
	relA[0]()
	require.Equal(t, "B1", <-woken)

	// Release another slot while B1 holds 1, A holds 4, C holds 3: B2 (inFlight=1 < A's 4) wakes next!
	relA[1]()
	require.Equal(t, "B2", <-woken)

	// Release remaining slots: A wakes cleanly and no slots leak.
	for i := 2; i < 5; i++ {
		relA[i]()
	}
	for _, rel := range relC {
		rel()
	}
	require.Equal(t, "A", <-woken)

	// Wait briefly for held goroutines to release, then verify all 8 slots can
	// be acquired across merchants (A gets 6 under contention, B gets 2).
	time.Sleep(80 * time.Millisecond)
	var check []func()
	for range 6 {
		rel, err := g.Acquire(t.Context(), mA)
		require.NoError(t, err)
		check = append(check, rel)
	}
	for range 2 {
		rel, err := g.Acquire(t.Context(), mB)
		require.NoError(t, err)
		check = append(check, rel)
	}
	for _, rel := range check {
		rel()
	}
}

func TestFairGateContextCancelLeavesNoSlotLeak(t *testing.T) {
	g := NewFairGate(8)
	mA := uuid.New()
	rels := make([]func(), 8)
	for i := range 8 {
		var err error
		rels[i], err = g.Acquire(t.Context(), mA)
		require.NoError(t, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, err := g.Acquire(ctx, mA)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	for _, rel := range rels {
		rel()
	}
	// All 8 slots are free again.
	for i := range 8 {
		var err error
		rels[i], err = g.Acquire(t.Context(), mA)
		require.NoError(t, err)
	}
	for _, rel := range rels {
		rel()
	}
}

func TestFairGateWakesWaitersWhenContentionWindowExpires(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	g := NewFairGate(8) // total=8, reserved=2, cap under contention=6
	g.waitTimeout = 2 * time.Second
	g.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	mA, mB := uuid.New(), uuid.New()
	// Make B recently active so A is capped at 6.
	relB, err := g.Acquire(t.Context(), mB)
	require.NoError(t, err)
	relB()

	relA := make([]func(), 6)
	for i := range 6 {
		relA[i], err = g.Acquire(t.Context(), mA)
		require.NoError(t, err)
	}

	// Enqueue a 7th request for A while B's activeWindow is still hot.
	w7Done := make(chan func(), 1)
	go func() {
		rel, err := g.Acquire(t.Context(), mA)
		if err == nil {
			w7Done <- rel
		}
	}()
	// Wait until w7 is queued in g.waiters.
	require.Eventually(t, func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return len(g.waiters) == 1
	}, time.Second, 5*time.Millisecond)

	// Advance past B's activeWindow (5s); now an 8th arrival for A must wake w7
	// immediately and acquire slot 8 itself instead of blocking with free slots.
	advance(fairActiveWindow + time.Second)
	rel8, err := g.Acquire(t.Context(), mA)
	require.NoError(t, err)

	select {
	case rel7 := <-w7Done:
		rel7()
	case <-time.After(time.Second):
		t.Fatal("queued waiter w7 was not woken when contention window expired")
	}
	rel8()
	for _, rel := range relA {
		rel()
	}
}

func TestFairGatePrunesExpiredLastActiveUnderMultiTenantLoad(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	g := NewFairGate(8)
	g.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	// Hold two busy merchants concurrently in flight the entire time.
	m1, m2 := uuid.New(), uuid.New()
	rel1, err := g.Acquire(t.Context(), m1)
	require.NoError(t, err)
	rel2, err := g.Acquire(t.Context(), m2)
	require.NoError(t, err)

	// Ephemeral merchants each do one quick sync.
	for range 20 {
		rel, err := g.Acquire(t.Context(), uuid.New())
		require.NoError(t, err)
		rel()
	}
	g.mu.Lock()
	require.Equal(t, 22, len(g.lastActive))
	g.mu.Unlock()

	// Advance past activeWindow while m1 and m2 remain concurrently in flight.
	advance(fairActiveWindow + time.Second)
	rel1b, err := g.Acquire(t.Context(), m1)
	require.NoError(t, err)
	rel1b()

	g.mu.Lock()
	require.Equal(t, 2, len(g.lastActive), "expired ephemeral merchants must be pruned even when >=2 merchants remain in flight")
	g.mu.Unlock()

	rel1()
	rel2()
}

func TestJSONSizeMatchesMarshalLength(t *testing.T) {
	samples := []any{
		&billing.SyncUsageResult{
			Session: billing.GateSession{ID: billing.GateSessionID(uuid.Must(uuid.NewV7())), ExpiresAt: time.Now().UTC()},
			Gates:   3,
			Views:   []billing.View{},
			AllowanceSets: []*billing.AllowanceSet{
				nil,
				{CustomerID: billing.CustomerID(uuid.New()), Currency: catalog.Currency("USD"), Allowances: []string{catalog.BalanceAllowance}, CreditLine: "100.00"},
			},
			RefusedViews: []billing.ViewRefusal{},
			Pricing:      []billing.ViewPricing{},
		},
		billing.View{
			CustomerID: billing.CustomerID(uuid.New()),
			Currency:   catalog.Currency("USD"),
			AsOf:       time.Now().UTC(),
			Allowances: []billing.ViewAllowance{{Allowance: catalog.BalanceAllowance, Unit: "USD", Remaining: "42.50"}},
		},
		map[string]int{"USD": 2, "credits": 6},
		billing.ViewRefusal{Index: 1, Status: 400, Error: &billing.ErrorDetails{Code: "invalid_request", Message: "a < b & c > d"}},
	}
	for _, v := range samples {
		raw, err := json.Marshal(v)
		require.NoError(t, err)
		require.Equal(t, len(raw), jsonSize(v))
	}
}
