package nmi

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/pspimport"
	"github.com/open-rails/openrails/internal/reconcile"
)

func newMockNMIClient(t *testing.T, gateway *nmimock.Mock) *nmiint.NMIClient {
	t.Helper()
	client, err := nmiint.NewAccountClient(slog.New(slog.DiscardHandler), uuid.New(), uuid.New(), "gateway", &billing.NMIPSP{
		SecurityKey: "key",
		Environment: billing.EnvironmentTest,
	})
	require.NoError(t, err)
	client.LoopbackFixture = true
	client.V5BaseURL = "http://127.0.0.1:9/api/v5"
	client.DirectPostURL = "http://127.0.0.1:9/api/transact.php"
	client.QueryURL = "http://127.0.0.1:9/api/query.php"
	client.UseTransport(gateway.Transport())
	return client
}

func TestBootstrapReadPagesSubscriptionRosterAndSkipsPerSubGets(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	start := now.Add(-60 * 24 * time.Hour).Truncate(24 * time.Hour)
	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
	gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Days: 30})

	priceID := uuid.New()
	vaultBySub := map[uuid.UUID]string{}
	var subs []*models.Subscription

	// 150 live subscriptions (3 pages of GET /v5/subscriptions at 50/page).
	liveIDs := make([]uuid.UUID, 0, 150)
	for range 150 {
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(10 * 24 * time.Hour)})
		gateway.AddScheduleSale(sched, start)
		id := uuid.New()
		liveIDs = append(liveIDs, id)
		vaultBySub[id] = vault
		subs = append(subs, &models.Subscription{ID: id, RailSubscriptionID: sched, Status: models.StatusActive, PriceID: priceID})
	}

	// 50 already-canceled subscriptions with known price, start date, and vault:
	// absent from the non-empty live roster -> zero GET /v5/subscriptions/{id}
	// calls, while their transactions are still read in batched ScheduleTransactions.
	canceledKnownIDs := make([]uuid.UUID, 0, 50)
	for range 50 {
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(10 * 24 * time.Hour)})
		gateway.AddScheduleSale(sched, start)
		gateway.DeleteSchedule(sched)
		id := uuid.New()
		canceledKnownIDs = append(canceledKnownIDs, id)
		vaultBySub[id] = vault
		startedAt := start
		subs = append(subs, &models.Subscription{ID: id, RailSubscriptionID: sched, Status: models.StatusEnded, PriceID: priceID, StartedAt: &startedAt})
	}

	// 1 locally-canceled schedule missing StartedAt: must still probe by id to
	// recover its start date from NMI's deletion tombstone.
	undatedVault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	undatedSched := gateway.AddSchedule(nmimock.Schedule{Vault: undatedVault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(10 * 24 * time.Hour)})
	gateway.DeleteSchedule(undatedSched)
	undatedSubID := uuid.New()
	vaultBySub[undatedSubID] = undatedVault
	subs = append(subs, &models.Subscription{ID: undatedSubID, RailSubscriptionID: undatedSched, Status: models.StatusEnded, PriceID: priceID, StartedAt: nil})

	// 1 locally-unverified schedule deleted on NMI (tombstone): must probe by id.
	goneVault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	goneSched := gateway.AddSchedule(nmimock.Schedule{Vault: goneVault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(10 * 24 * time.Hour)})
	gateway.DeleteSchedule(goneSched)
	goneSubID := uuid.New()
	vaultBySub[goneSubID] = goneVault
	subs = append(subs, &models.Subscription{ID: goneSubID, RailSubscriptionID: goneSched, Status: models.StatusActive, PriceID: priceID})

	// 1 locally-unverified schedule forgotten on NMI (E_NOT_FOUND): must probe by id -> Unheld.
	unheldSubID := uuid.New()
	vaultBySub[unheldSubID] = goneVault
	subs = append(subs, &models.Subscription{ID: unheldSubID, RailSubscriptionID: "never-existed-sched", Status: models.StatusActive, PriceID: priceID})

	// 1 locally-canceled schedule with PriceID == uuid.Nil: must probe by id to recover PlanID.
	unpricedVault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	unpricedSched := gateway.AddSchedule(nmimock.Schedule{Vault: unpricedVault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(10 * 24 * time.Hour)})
	gateway.DeleteSchedule(unpricedSched)
	unpricedSubID := uuid.New()
	vaultBySub[unpricedSubID] = unpricedVault
	subs = append(subs, &models.Subscription{ID: unpricedSubID, RailSubscriptionID: unpricedSched, Status: models.StatusEnded, PriceID: uuid.Nil})

	client := newMockNMIClient(t, gateway)
	rosters := &vaultRosters{}
	merchantID, pspID := uuid.New(), uuid.New()
	reader := NewPSPReader(client, nil, rosters, merchantID, pspID, true, func() time.Time { return now }).(*nmiPSPReader)
	reader.vaultLookup = func(_ context.Context, batch []*models.Subscription) (map[uuid.UUID]string, error) {
		out := make(map[uuid.UUID]string, len(batch))
		for _, s := range batch {
			out[s.ID] = vaultBySub[s.ID]
		}
		return out, nil
	}

	all := map[uuid.UUID]*reconcile.PSPRead{}
	for i := 0; i < len(subs); i += reader.Batch() {
		batch := subs[i:min(i+reader.Batch(), len(subs))]
		for id, res := range reader.Read(t.Context(), batch, now) {
			all[id] = res
		}
	}

	reads := gateway.Reads()
	require.Equal(t, 3, reads["v5:subscriptions"], "150 live schedules paged once across all batches (50/page)")
	require.Equal(t, 4, reads["v5:subscriptions/{id}"], "only the 2 unverified absent rows, 1 unpriced canceled row, and 1 undated canceled row probed by id; 0 per-sub GETs for 150 live + 50 known canceled")

	for _, id := range liveIDs {
		r := all[id]
		require.NoError(t, r.Err)
		require.False(t, r.Unheld)
		require.NotNil(t, r.Terms)
		require.Equal(t, reconcile.SubscriptionStatusActive, r.Terms.Status)
		require.NotNil(t, r.Snapshot)
		require.Len(t, r.Snapshot.Subscriptions, 1)
		require.Len(t, r.Snapshot.Transactions, 1)
	}
	for _, id := range canceledKnownIDs {
		r := all[id]
		require.NoError(t, r.Err)
		require.False(t, r.Unheld)
		require.NotNil(t, r.Terms)
		require.Equal(t, reconcile.SubscriptionStatusExpired, r.Terms.Status)
		require.NotNil(t, r.Snapshot)
		require.Empty(t, r.Snapshot.Subscriptions)
		require.Len(t, r.Snapshot.Transactions, 1, "canceled schedule's historical charges were still read in batch")
	}
	require.NoError(t, all[goneSubID].Err)
	require.False(t, all[goneSubID].Unheld)
	require.Equal(t, reconcile.SubscriptionStatusExpired, all[goneSubID].Terms.Status)

	require.NoError(t, all[unheldSubID].Err)
	require.True(t, all[unheldSubID].Unheld, "E_NOT_FOUND on locally-unverified schedule stays Unheld")

	require.NoError(t, all[unpricedSubID].Err)
	require.False(t, all[unpricedSubID].Unheld)
	require.Equal(t, "monthly", all[unpricedSubID].Terms.PlanID, "unpriced canceled schedule recovered plan from tombstone")

	require.NoError(t, all[undatedSubID].Err)
	require.False(t, all[undatedSubID].Unheld)
	require.NotNil(t, all[undatedSubID].Terms.StartedAt, "undated canceled schedule recovered start date from tombstone")
	require.True(t, all[undatedSubID].Terms.StartedAt.Equal(start))
}

func TestBootstrapReadFallsBackWhenRosterEmptyOrNonBootstrap(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	start := now.Add(-30 * 24 * time.Hour).Truncate(24 * time.Hour)
	priceID := uuid.New()

	t.Run("empty_live_roster_falls_back_to_individual_probes", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		var subs []*models.Subscription
		vaultBySub := map[uuid.UUID]string{}
		for range 5 {
			vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(5 * 24 * time.Hour)})
			gateway.DeleteSchedule(sched)
			id := uuid.New()
			vaultBySub[id] = vault
			subs = append(subs, &models.Subscription{ID: id, RailSubscriptionID: sched, Status: models.StatusEnded, PriceID: priceID})
		}
		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, &vaultRosters{}, uuid.New(), uuid.New(), true, func() time.Time { return now }).(*nmiPSPReader)
		reader.vaultLookup = func(_ context.Context, _ []*models.Subscription) (map[uuid.UUID]string, error) {
			return vaultBySub, nil
		}

		got := reader.Read(t.Context(), subs, now)
		for _, s := range subs {
			require.NoError(t, got[s.ID].Err)
			require.NotNil(t, got[s.ID].Terms.StartedAt, "tombstone start recovered when live roster is empty")
		}
		require.Equal(t, 1, gateway.Reads()["v5:subscriptions"])
		require.Equal(t, 5, gateway.Reads()["v5:subscriptions/{id}"], "empty roster must fall back to per-subscription GETs")
	})

	t.Run("non_bootstrap_uses_individual_probes", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		var subs []*models.Subscription
		for range 5 {
			vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(5 * 24 * time.Hour)})
			subs = append(subs, &models.Subscription{ID: uuid.New(), RailSubscriptionID: sched, Status: models.StatusActive, PriceID: priceID})
		}
		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, &vaultRosters{}, uuid.New(), uuid.New(), false, func() time.Time { return now }).(*nmiPSPReader)

		got := reader.Read(t.Context(), subs, now)
		for _, s := range subs {
			require.NoError(t, got[s.ID].Err)
			require.Equal(t, reconcile.SubscriptionStatusActive, got[s.ID].Terms.Status)
		}
		require.Zero(t, gateway.Reads()["v5:subscriptions"], "non-bootstrap must not page full subscription roster")
		require.Equal(t, 5, gateway.Reads()["v5:subscriptions/{id}"])
	})
}

func TestBootstrapRosterTTLSlidesOnAccess(t *testing.T) {
	base := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return base }})
	vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: base, NextBilling: base.Add(30 * 24 * time.Hour)})
	client := newMockNMIClient(t, gateway)
	rosters := &vaultRosters{}
	mid, psp := uuid.New(), uuid.New()

	_, err := rosters.nmiSubs(t.Context(), client, mid, psp, base)
	require.NoError(t, err)
	require.Equal(t, 1, gateway.Reads()["v5:subscriptions"])
	require.Zero(t, gateway.Reads()["v5:customers"], "bootstrap roster must never dump full /v5/customers into RAM")

	// Access at +10h slides TTL forward (within 12h).
	_, err = rosters.nmiSubs(t.Context(), client, mid, psp, base.Add(10*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, gateway.Reads()["v5:subscriptions"])

	// Access at +20h (10h since last hit, < 24h max age) is still cached.
	_, err = rosters.nmiSubs(t.Context(), client, mid, psp, base.Add(20*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, gateway.Reads()["v5:subscriptions"])

	// Populate a second tenant at +20h so we can verify cross-key eviction.
	otherMid, otherPSP := uuid.New(), uuid.New()
	_, err = rosters.nmiSubs(t.Context(), client, otherMid, otherPSP, base.Add(20*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 2, gateway.Reads()["v5:subscriptions"])

	// Access at +25h (only 5h since last hit, but past 24h hard max-age cap)
	// must refresh the first tenant even under continuous sliding hits.
	_, err = rosters.nmiSubs(t.Context(), client, mid, psp, base.Add(25*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 3, gateway.Reads()["v5:subscriptions"])

	// Advance to +38h (18h idle for otherMid, 13h idle for mid): NewPSPReader
	// evicts all expired entries so stale tenants never leak heap.
	_ = NewPSPReader(client, nil, rosters, uuid.New(), uuid.New(), false, func() time.Time { return base.Add(38 * time.Hour) })
	rosters.mu.Lock()
	require.Empty(t, rosters.subsByID, "expired sub rosters must be evicted across all keys")
	rosters.mu.Unlock()
}

func TestSearchSchedulesMarksAllIncompleteSchedulesFailedOnBackoff(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})

	// 105 schedules with distinct vaults (3 batches: 50, 50, 5) + 2 without
	// vaults (alone) = 107 schedules total.
	var refs []nmiScheduleRef
	for i := range 105 {
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: now, NextBilling: now.Add(30 * 24 * time.Hour)})
		refs = append(refs, nmiScheduleRef{ID: sched, Vault: vault})
		_ = i
	}
	refs = append(refs, nmiScheduleRef{ID: "alone-1"}, nmiScheduleRef{ID: "alone-2"})

	gateway.TooManyRequests(func(r *http.Request) bool {
		return strings.HasSuffix(r.URL.Path, "/query.php")
	}, 1, 10*time.Minute)

	client := newMockNMIClient(t, gateway)
	var counts nmiReadCounts
	_, failed := searchSchedules(nmiint.Bulk(t.Context()), client, refs, func(string) time.Time { return now.Add(-24 * time.Hour) }, &counts)

	require.Equal(t, 1, counts.searches, "must abort after first batch backoff")
	require.Zero(t, counts.alone, "must not issue alone searches after backoff")
	require.Len(t, failed, len(refs), "every incomplete schedule must be marked failed so callers never treat aborted batches as zero transactions")
	for _, ref := range refs {
		_, isBackoff := reconcile.BackoffUntil(failed[ref.ID])
		require.True(t, isBackoff, "schedule %s must carry backoff error, got %v", ref.ID, failed[ref.ID])
	}
}

func TestReadCardsLoadsVaultRosterLazily(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
	client := newMockNMIClient(t, gateway)

	reader := &nmiPSPReader{client: client}
	var counts nmiReadCounts
	reader.readCards(t.Context(), []*nmiRead{
		{sub: &models.Subscription{ID: uuid.New()}, vault: "", out: &reconcile.PSPRead{}},
	}, &counts)
	require.Zero(t, counts.vaultCards, "readCards must not call GetCustomer when no schedule needs a vault")
	require.Zero(t, gateway.Reads()["v5:customers"], "readCards must never page /v5/customers")
	require.Zero(t, gateway.Reads()["v5:customers/{id}"], "readCards must not call /v5/customers/{id} when vault is empty")
}

func TestPSPReaderAbortsMidBatchOnBackoffAndCancel(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)

	t.Run("aborts_immediately_on_backoff", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		var subs []*models.Subscription
		for range 10 {
			vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: now, NextBilling: now.Add(30 * 24 * time.Hour)})
			subs = append(subs, &models.Subscription{ID: uuid.New(), RailSubscriptionID: sched, Status: models.StatusActive})
		}
		gateway.TooManyRequests(func(r *http.Request) bool {
			return strings.Contains(r.URL.Path, "/subscriptions/")
		}, 1, 10*time.Minute)

		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, nil, uuid.New(), uuid.New(), false, func() time.Time { return now }).(*nmiPSPReader)
		got := reader.Read(t.Context(), subs, now)

		arrivals := gateway.Arrivals()
		require.Len(t, arrivals, 1, "must abort batch immediately after backoff instead of hammering remaining 9 items")
		require.True(t, arrivals[0].Fault)
		_, hasBackoff := reconcile.BackoffUntil(got[subs[0].ID].Err)
		require.True(t, hasBackoff, "first item carries *nmi.Backoff: %v", got[subs[0].ID].Err)
		require.Empty(t, gateway.Searches(), "must not issue transaction searches after backoff abort")
	})

	t.Run("aborts_immediately_on_context_cancel", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		var subs []*models.Subscription
		for range 10 {
			vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: now, NextBilling: now.Add(30 * 24 * time.Hour)})
			subs = append(subs, &models.Subscription{ID: uuid.New(), RailSubscriptionID: sched, Status: models.StatusActive})
		}
		ctx, cancel := context.WithCancel(t.Context())
		var once sync.Once
		gateway.Intercept(func(r *http.Request) bool {
			return strings.Contains(r.URL.Path, "/subscriptions/")
		}, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
			once.Do(cancel)
			return serve(), nil
		})

		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, nil, uuid.New(), uuid.New(), false, func() time.Time { return now }).(*nmiPSPReader)
		_ = reader.Read(ctx, subs, now)

		require.Equal(t, 1, gateway.Reads()["v5:subscriptions/{id}"], "must abort loop immediately when ctx is canceled")
		require.Empty(t, gateway.Searches(), "must not issue transaction searches after cancel")
	})
}

func TestImportSourceRosterUsesChunkedReadSchedulesInsteadOfUnboundedRecurringReport(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
	gateway.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})

	const total = 120
	wantOrder := map[string]string{}
	wantEmail := map[string]string{}
	for i := range total {
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		email := "member-" + uuid.NewString()[:8] + "@example.com"
		gateway.EditVault(vault, func(v *nmimock.Vault) {
			v.Email = email
			v.FirstName = "First"
			v.LastName = "Last"
		})
		order := "ord-" + uuid.NewString()[:8]
		sched := gateway.AddSchedule(nmimock.Schedule{
			Vault:       vault,
			Plan:        "gold",
			Amount:      "20.00",
			Days:        30,
			Created:     now.Add(-10 * 24 * time.Hour),
			NextBilling: now.Add(20 * 24 * time.Hour),
			Order:       order,
			Email:       email,
		})
		wantOrder[sched] = order
		wantEmail[sched] = email
		_ = i
	}

	var mu sync.Mutex
	var queryForms []url.Values
	gateway.Intercept(func(r *http.Request) bool {
		return strings.HasSuffix(r.URL.Path, "/query.php")
	}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		form, _ := url.ParseQuery(string(body))
		mu.Lock()
		queryForms = append(queryForms, form)
		mu.Unlock()
		return serve(), nil
	})

	client := newMockNMIClient(t, gateway)
	src := &importSource{client: client, now: func() time.Time { return now }}
	records, err := src.Roster(t.Context())
	require.NoError(t, err)

	// Verify zero unbounded report_type=recurring requests and bounded chunks of <= 50.
	var chunks []int
	for _, form := range queryForms {
		if form.Get("report_type") != "recurring" {
			continue
		}
		rawIDs := strings.TrimSpace(form.Get("subscription_id"))
		require.NotEmpty(t, rawIDs, "must never issue an unbounded report_type=recurring without subscription_id")
		ids := strings.Split(rawIDs, ",")
		require.LessOrEqual(t, len(ids), nmiint.MaxQueryIDs)
		chunks = append(chunks, len(ids))
	}
	require.Equal(t, []int{50, 50, 20}, chunks, "120 subscriptions enriched in chunks of 50, 50, 20")

	// Verify every subscription preserved orderid, ponumber, email, name.
	subRecords := 0
	for _, rec := range records {
		if rec.Kind != billing.PSPImportSubscription {
			continue
		}
		subRecords++
		require.Contains(t, rec.Facts[pspimport.FactOrderID], wantOrder[rec.Ref])
		require.Contains(t, rec.Facts[pspimport.FactEmail], wantEmail[rec.Ref])
		require.Contains(t, rec.Facts[pspimport.FactName], "First Last")
	}
	require.Equal(t, total, subRecords)
}

func TestCycleWindowStartFallsBackWhenPeriodStartMissing(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	end := now.Add(-48 * time.Hour)

	got := cycleWindowStart(&models.Subscription{CurrentPeriodEndsAt: &end}, now)
	require.True(t, got.Equal(end.Add(-cycleFallbackLookback)), "got %s", got)

	gotNoBounds := cycleWindowStart(&models.Subscription{}, now)
	require.True(t, gotNoBounds.Equal(now.Add(-cycleFallbackLookback)), "got %s", gotNoBounds)

	start := end.Add(-30 * 24 * time.Hour)
	gotNormal := cycleWindowStart(&models.Subscription{CurrentPeriodStartsAt: &start, CurrentPeriodEndsAt: &end}, now)
	require.True(t, gotNormal.Equal(start.Add(15*24*time.Hour)), "got %s", gotNormal)
}

func TestNMISubscriptionCallersUsePageSize50AndAdaptOnTimeout(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)

	seed := func(n int) (*nmimock.Mock, string) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Days: 30})
		var targetVault string
		for i := range n {
			vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			if i == n-1 {
				targetVault = vault
			}
			gateway.AddSchedule(nmimock.Schedule{
				Vault:       vault,
				Plan:        "monthly",
				Amount:      "10.00",
				Days:        30,
				Created:     now.Add(-10 * 24 * time.Hour),
				NextBilling: now.Add(20 * 24 * time.Hour),
			})
		}
		return gateway, targetVault
	}

	t.Run("readNMIRoster_halves_on_timeout_and_keeps_customers_at_100", func(t *testing.T) {
		gateway, _ := seed(65)
		var mu sync.Mutex
		var subPerPages, custPerPages []string
		gateway.Intercept(func(r *http.Request) bool {
			return r.URL.Path == "/api/v5/subscriptions" || r.URL.Path == "/api/v5/customers"
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			per := r.URL.Query().Get("per_page")
			mu.Lock()
			if r.URL.Path == "/api/v5/subscriptions" {
				subPerPages = append(subPerPages, per)
			} else {
				custPerPages = append(custPerPages, per)
			}
			mu.Unlock()
			if r.URL.Path == "/api/v5/subscriptions" && per == "50" {
				return nil, context.DeadlineExceeded
			}
			return serve(), nil
		})

		client := newMockNMIClient(t, gateway)
		fetcher := NewFetcher(client)
		snap, err := fetcher.Fetch(t.Context(), reconcile.FetchParams{ObservedAt: now})
		require.NoError(t, err)
		require.Len(t, snap.Subscriptions, 65)
		require.Equal(t, []string{"50", "25", "25", "25"}, subPerPages)
		require.Equal(t, []string{"100"}, custPerPages)
	})

	t.Run("importSource_uses_50_with_adaptive_halving_and_customers_100", func(t *testing.T) {
		gateway, _ := seed(60)
		var mu sync.Mutex
		var subPerPages, custPerPages []string
		gateway.Intercept(func(r *http.Request) bool {
			return r.URL.Path == "/api/v5/subscriptions" || r.URL.Path == "/api/v5/customers"
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			per := r.URL.Query().Get("per_page")
			mu.Lock()
			if r.URL.Path == "/api/v5/subscriptions" {
				subPerPages = append(subPerPages, per)
			} else {
				custPerPages = append(custPerPages, per)
			}
			mu.Unlock()
			if r.URL.Path == "/api/v5/subscriptions" && (per == "50" || per == "25") {
				return nil, context.DeadlineExceeded
			}
			return serve(), nil
		})

		client := newMockNMIClient(t, gateway)
		src := &importSource{client: client, now: func() time.Time { return now }}
		records, err := src.Roster(t.Context())
		require.NoError(t, err)

		subCount := 0
		for _, rec := range records {
			if rec.Kind == billing.PSPImportSubscription {
				subCount++
			}
		}
		require.Equal(t, 60, subCount)
		require.Equal(t, []string{"50", "25", "10", "10", "10", "10", "10", "10"}, subPerPages)
		require.Equal(t, []string{"100"}, custPerPages)
	})
}

func TestPSPReaderRosterFailureCachesErrorAndMarksProviderUnread(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)

	t.Run("rosterOnce_caches_transient_failure_and_marks_ErrProviderUnread", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		sale := gateway.AddSale(nmimock.Sale{Vault: vault, Amount: "10.00", At: now.Add(-time.Hour)})

		subHits := 0
		gateway.Intercept(func(r *http.Request) bool {
			return r.URL.Path == "/api/v5/subscriptions"
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			subHits++
			return &http.Response{
				StatusCode: http.StatusBadGateway,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"message":"bad gateway"}`)),
				Request:    r,
			}, nil
		})

		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, nil, uuid.New(), uuid.New(), false, func() time.Time { return now }).(*nmiPSPReader)

		_, err1 := reader.ChargeSchedules(t.Context(), []string{sale.TransactionID})
		require.Error(t, err1)
		require.ErrorIs(t, err1, reconcile.ErrProviderUnread, "transient roster failure must mark ErrProviderUnread so pass aborts")
		require.Equal(t, 1, subHits)

		// Second call in the same pass must reuse the cached failure instead of re-paging NMI.
		_, err2 := reader.ChargeSchedules(t.Context(), []string{sale.TransactionID})
		require.ErrorIs(t, err2, reconcile.ErrProviderUnread)
		require.Equal(t, 1, subHits, "cached roster failure must not re-hit /v5/subscriptions within the same pass")
	})

	t.Run("bootstrap_Read_caches_subs_failure_and_marks_ErrProviderUnread", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		subHits := 0
		gateway.Intercept(func(r *http.Request) bool {
			return r.URL.Path == "/api/v5/subscriptions"
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			subHits++
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"message":"unavailable"}`)),
				Request:    r,
			}, nil
		})

		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, &vaultRosters{}, uuid.New(), uuid.New(), true, func() time.Time { return now }).(*nmiPSPReader)

		batch1 := []*models.Subscription{{ID: uuid.New(), RailSubscriptionID: "sched-1", Status: models.StatusActive}}
		batch2 := []*models.Subscription{{ID: uuid.New(), RailSubscriptionID: "sched-2", Status: models.StatusActive}}

		res1 := reader.Read(t.Context(), batch1, now)
		require.ErrorIs(t, res1[batch1[0].ID].Err, reconcile.ErrProviderUnread)
		require.Equal(t, 1, subHits)

		res2 := reader.Read(t.Context(), batch2, now)
		require.ErrorIs(t, res2[batch2[0].ID].Err, reconcile.ErrProviderUnread)
		require.Equal(t, 1, subHits, "failed bootstrap roster must not be re-fetched on subsequent batches of the same pass")
	})

	t.Run("bootstrap_ChargeSchedules_reuses_vaultRosters_across_runs", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: now.Add(-time.Hour), NextBilling: now.Add(29 * 24 * time.Hour)})
		sale := gateway.AddSale(nmimock.Sale{Vault: vault, Amount: "10.00", At: now.Add(-time.Hour)})

		client := newMockNMIClient(t, gateway)
		rosters := &vaultRosters{}
		mid, psp := uuid.New(), uuid.New()

		reader1 := NewPSPReader(client, nil, rosters, mid, psp, true, func() time.Time { return now }).(*nmiPSPReader)
		reader2 := NewPSPReader(client, nil, rosters, mid, psp, true, func() time.Time { return now }).(*nmiPSPReader)

		_, err := reader1.ChargeSchedules(t.Context(), []string{sale.TransactionID})
		require.NoError(t, err)
		_, err = reader2.ChargeSchedules(t.Context(), []string{sale.TransactionID})
		require.NoError(t, err)

		require.Equal(t, 1, gateway.Reads()["v5:subscriptions"], "bootstrap ChargeSchedules must share cached subscription roster across runs")
		_ = sched
	})

	t.Run("rosterOnce_does_not_mark_ErrProviderUnread_or_poison_on_ctx_cancel", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: now, NextBilling: now.Add(30 * 24 * time.Hour)})
		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, nil, uuid.New(), uuid.New(), false, func() time.Time { return now }).(*nmiPSPReader)

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := reader.rosterOnce(canceled)
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, reconcile.ErrProviderUnread)

		// A fresh active context still succeeds because cancel did not poison rosterErr.
		roster, err := reader.rosterOnce(t.Context())
		require.NoError(t, err)
		require.Len(t, roster, 1)
	})

	t.Run("backoff_is_neither_tagged_ErrProviderUnread_nor_cached", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: now, NextBilling: now.Add(30 * 24 * time.Hour)})
		client := newMockNMIClient(t, gateway)

		backoffErr := &nmiint.Backoff{Until: now.Add(time.Minute), Cause: "rate limited"}
		subsCalls := 0
		reader := &nmiPSPReader{
			client: client,
			subs: func(context.Context) (map[string]nmiint.V5Subscription, error) {
				subsCalls++
				if subsCalls == 1 {
					return nil, backoffErr
				}
				return map[string]nmiint.V5Subscription{"sched-1": {ID: "sched-1"}}, nil
			},
		}

		// subsOnce: first call returns backoff untagged and uncached; second call succeeds.
		_, err := reader.subsOnce(t.Context())
		require.ErrorIs(t, err, backoffErr)
		require.NotErrorIs(t, err, reconcile.ErrProviderUnread)
		_, isBackoff := reconcile.BackoffUntil(err)
		require.True(t, isBackoff)
		subs, err := reader.subsOnce(t.Context())
		require.NoError(t, err)
		require.Len(t, subs, 1)

		// rosterOnce: 429 triggers *nmi.Backoff, neither tagged ErrProviderUnread nor cached.
		gateway.TooManyRequests(func(r *http.Request) bool {
			return r.URL.Path == "/api/v5/subscriptions"
		}, 1, 10*time.Minute)
		_, err = reader.rosterOnce(t.Context())
		require.Error(t, err)
		require.NotErrorIs(t, err, reconcile.ErrProviderUnread)
		_, isBackoff = reconcile.BackoffUntil(err)
		require.True(t, isBackoff)
		require.Nil(t, reader.rosterErr, "temporary Backoff must never be cached in rosterErr")
	})

	t.Run("credentials_rejected_401_preserves_PSPCredentialsRefused", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		gateway.Intercept(func(r *http.Request) bool {
			return r.URL.Path == "/api/v5/subscriptions"
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error_code":"E_UNAUTHORIZED","message":"invalid key"}`)),
				Request:    r,
			}, nil
		})

		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, nil, uuid.New(), uuid.New(), false, func() time.Time { return now }).(*nmiPSPReader)

		_, err := reader.rosterOnce(t.Context())
		require.Error(t, err)
		require.ErrorIs(t, err, reconcile.ErrProviderUnread)
		require.ErrorIs(t, err, nmiint.ErrCredentialsRejected)
		require.Equal(t, reconcile.PSPCredentialsRefused, reconcile.ReadFailureOf(err))
	})

	t.Run("ChargeSchedules_filters_malformed_charge_ids_without_marking_provider_unread", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: now.Add(-time.Hour), NextBilling: now.Add(29 * 24 * time.Hour)})
		sale := gateway.AddScheduleSale(sched, now.Add(-time.Hour))

		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, nil, uuid.New(), uuid.New(), false, func() time.Time { return now }).(*nmiPSPReader)

		// Malformed IDs mixed with a valid charge ID must not fail the batch or mark ErrProviderUnread.
		got, err := reader.ChargeSchedules(t.Context(), []string{"", "   ", "bad,charge", sale.TransactionID})
		require.NoError(t, err)
		require.Equal(t, sched, got[sale.TransactionID])
		_, hasBad := got["bad,charge"]
		require.False(t, hasBad)

		// All-malformed input returns empty map with nil error and zero NMI queries.
		gotEmpty, err := reader.ChargeSchedules(t.Context(), []string{"", "a,b"})
		require.NoError(t, err)
		require.Empty(t, gotEmpty)
	})
}

func TestStreamBootstrapPagesIncrementallyAndSkipsBulkCustomers(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	start := now.Add(-60 * 24 * time.Hour).Truncate(24 * time.Hour)
	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
	gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Days: 30})

	priceID := uuid.New()
	sharedVault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "9999"})
	subsByKey := map[string]*models.Subscription{}
	vaultBySub := map[uuid.UUID]string{}

	// 120 live schedules -> 3 pages (50, 50, 20). Index 0 and 60 share a vault
	// across pages 1 and 2 to verify cross-page sharedVaultReads deduplication.
	for i := range 120 {
		vault := sharedVault
		if i != 0 && i != 60 {
			vault = gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		}
		sched := gateway.AddSchedule(nmimock.Schedule{
			Vault:       vault,
			Plan:        "monthly",
			Amount:      "10.00",
			Days:        30,
			Created:     start,
			NextBilling: now.Add(10 * 24 * time.Hour),
		})
		gateway.AddScheduleSale(sched, start)
		id := uuid.New()
		subsByKey[sched] = &models.Subscription{ID: id, RailSubscriptionID: sched, Status: models.StatusActive, PriceID: priceID}
		vaultBySub[id] = vault
	}

	rosters := &vaultRosters{}
	mid, psp := uuid.New(), uuid.New()
	var subPages atomic.Int32
	var settledBeforePage2 int
	var settledTotal atomic.Int32
	gateway.Intercept(func(r *http.Request) bool {
		return r.URL.Path == "/api/v5/subscriptions"
	}, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
		p := subPages.Add(1)
		if p == 2 {
			// Page 1 must have been processed before page 2 is fetched, and
			// the partial roster must NOT yet be cached.
			settledBeforePage2 = int(settledTotal.Load())
			_, cached := rosters.cachedSubs(mid, psp, now)
			require.False(t, cached, "partial subscription roster must never be cached mid-stream")
		}
		return serve(), nil
	})

	client := newMockNMIClient(t, gateway)
	reader := NewPSPReader(client, nil, rosters, mid, psp, true, func() time.Time { return now }).(*nmiPSPReader)
	reader.vaultLookup = func(_ context.Context, batch []*models.Subscription) (map[uuid.UUID]string, error) {
		out := make(map[uuid.UUID]string, len(batch))
		for _, s := range batch {
			out[s.ID] = vaultBySub[s.ID]
		}
		return out, nil
	}
	reader.methodsLookup = func(_ context.Context, _ *models.Subscription, _ string) ([]gen.BillingPaymentMethod, error) {
		return nil, nil
	}

	// Owner decision (2026-12-06): Phase 1 StreamBootstrap skips inline
	// readCards (/v5/customers/{id}) and HistoryFloor readTransactions
	// (query.php) so the live roster pass completes in pure /v5/subscriptions
	// pagination while Phase 2a psp_history populates transactions in bulk.
	var pageSizes []int
	streamRes, err := reader.StreamBootstrap(t.Context(), reconcile.StreamingBootstrapOptions{DeferTransactions: true}, func(railKeys []string, pageReader reconcile.PSPReader) error {
		pageSizes = append(pageSizes, len(railKeys))
		batch := make([]*models.Subscription, 0, len(railKeys))
		for _, k := range railKeys {
			if sub := subsByKey[k]; sub != nil {
				batch = append(batch, sub)
			}
		}
		got := pageReader.Read(t.Context(), batch, now)
		for _, sub := range batch {
			r := got[sub.ID]
			require.NotNil(t, r)
			require.NoError(t, r.Err)
			require.Equal(t, reconcile.SubscriptionStatusActive, r.Terms.Status)
			require.True(t, r.TransactionsDeferred, "Phase 1 must defer HistoryFloor transaction reads to psp_history")
			require.Nil(t, r.Billed, "Phase 1 must skip inline GetCustomer card hydration")
			require.Empty(t, r.Snapshot.Transactions, "Phase 1 must skip per-subscription query.php pulls")
			require.False(t, r.Snapshot.Capabilities.Transactions)
		}
		settledTotal.Add(int32(len(batch)))
		return nil
	})
	require.NoError(t, err)
	require.True(t, streamRes.Handled)
	require.True(t, streamRes.DeferredTransactions)
	require.Equal(t, []int{50, 50, 20}, pageSizes)
	require.Equal(t, 50, settledBeforePage2, "page 1 rows must settle before page 2 starts")
	require.Equal(t, int32(120), settledTotal.Load())

	reads := gateway.Reads()
	require.Equal(t, 3, reads["v5:subscriptions"], "120 live schedules paged once (50/50/20)")
	require.Zero(t, reads["v5:subscriptions/{id}"], "zero per-subscription GETs during Phase 1")
	require.Zero(t, reads["v5:customers"], "Phase 1 must never trigger bulk /v5/customers dump")
	require.Zero(t, reads["v5:customers/{id}"], "Phase 1 must skip inline per-vault GetCustomer calls")
	require.Empty(t, gateway.Searches(), "Phase 1 must issue zero query.php transaction searches")

	// Complete live roster is now cached after has_more=false.
	cached, ok := rosters.cachedSubs(mid, psp, now)
	require.True(t, ok)
	require.Len(t, cached, 120)

	// Second StreamBootstrap call on warm cache returns Handled=false with 0 HTTP calls.
	beforeSecond := gateway.Reads()
	reader2 := NewPSPReader(client, nil, rosters, mid, psp, true, func() time.Time { return now }).(*nmiPSPReader)
	streamRes2, err := reader2.StreamBootstrap(t.Context(), reconcile.StreamingBootstrapOptions{DeferTransactions: true}, func([]string, reconcile.PSPReader) error {
		t.Fatal("onPage must not be called when subscription roster cache is warm")
		return nil
	})
	require.NoError(t, err)
	require.False(t, streamRes2.Handled)
	require.True(t, streamRes2.DeferredTransactions)
	require.True(t, reader2.skipTransactions, "warm cache after deferred streaming must skip HistoryFloor transaction reads for mismatch probes")
	require.True(t, reader2.skipCards, "warm cache after deferred streaming must skip inline GetCustomer card reads for mismatch probes")
	require.True(t, reader2.streamCards, "warm cache after streaming must keep streamCards enabled for mismatch probing")
	require.Equal(t, beforeSecond, gateway.Reads(), "warm cache must issue zero HTTP requests")
}

func TestStreamBootstrapNonDeferredAndPausedSchedule(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	start := now.Add(-20 * 24 * time.Hour).Truncate(24 * time.Hour)
	nextBill := now.Add(10 * 24 * time.Hour).Truncate(24 * time.Hour)

	t.Run("non_deferred_reads_transactions_and_cards", func(t *testing.T) {
		gateway := nmimock.New(nmimock.Options{Clock: func() time.Time { return now }})
		t.Cleanup(gateway.Close)
		gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Days: 30})
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: nextBill})
		gateway.AddScheduleSale(sched, start)

		mid, psp, subID := uuid.New(), uuid.New(), uuid.New()
		sub := &models.Subscription{ID: subID, MerchantID: mid, PspID: psp, RailSubscriptionID: sched, Status: models.StatusActive}
		rosters := &vaultRosters{}
		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, rosters, mid, psp, true, func() time.Time { return now }).(*nmiPSPReader)
		reader.vaultLookup = func(context.Context, []*models.Subscription) (map[uuid.UUID]string, error) {
			return map[uuid.UUID]string{subID: vault}, nil
		}
		reader.methodsLookup = func(context.Context, *models.Subscription, string) ([]gen.BillingPaymentMethod, error) {
			return []gen.BillingPaymentMethod{{ID: uuid.New(), RailCustomerRef: &vault}}, nil
		}

		res, err := reader.StreamBootstrap(t.Context(), reconcile.StreamingBootstrapOptions{DeferTransactions: false}, func(railKeys []string, pageReader reconcile.PSPReader) error {
			require.Equal(t, []string{sched}, railKeys)
			got := pageReader.Read(t.Context(), []*models.Subscription{sub}, now)
			require.NoError(t, got[subID].Err)
			require.False(t, got[subID].TransactionsDeferred, "non-deferred streaming must not defer transactions")
			require.NotEmpty(t, got[subID].Snapshot.Transactions, "non-deferred streaming must pull schedule transactions")
			require.NotEmpty(t, got[subID].Cards, "non-deferred streaming must read card metadata")
			return nil
		})
		require.NoError(t, err)
		require.True(t, res.Handled)
		require.False(t, res.DeferredTransactions)
		require.NotEmpty(t, gateway.Searches(), "non-deferred streaming must query transactions")
	})

	t.Run("paused_schedule_never_sets_transactions_deferred", func(t *testing.T) {
		gateway := nmimock.New(nmimock.Options{Clock: func() time.Time { return now }})
		t.Cleanup(gateway.Close)
		gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Days: 30})
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		activeSched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: nextBill})
		pausedSched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: nextBill, Paused: true})

		mid, psp := uuid.New(), uuid.New()
		activeSub := &models.Subscription{ID: uuid.New(), MerchantID: mid, PspID: psp, RailSubscriptionID: activeSched, Status: models.StatusActive}
		pausedSub := &models.Subscription{ID: uuid.New(), MerchantID: mid, PspID: psp, RailSubscriptionID: pausedSched, Status: models.StatusActive}
		rosters := &vaultRosters{}
		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, rosters, mid, psp, true, func() time.Time { return now }).(*nmiPSPReader)
		reader.vaultLookup = func(context.Context, []*models.Subscription) (map[uuid.UUID]string, error) {
			return map[uuid.UUID]string{activeSub.ID: vault, pausedSub.ID: vault}, nil
		}

		res, err := reader.StreamBootstrap(t.Context(), reconcile.StreamingBootstrapOptions{DeferTransactions: true}, func(_ []string, pageReader reconcile.PSPReader) error {
			got := pageReader.Read(t.Context(), []*models.Subscription{activeSub, pausedSub}, now)
			require.NoError(t, got[activeSub.ID].Err)
			require.True(t, got[activeSub.ID].TransactionsDeferred, "active non-paused schedule defers transactions")
			require.NoError(t, got[pausedSub.ID].Err)
			require.True(t, got[pausedSub.ID].Terms.Paused)
			require.False(t, got[pausedSub.ID].TransactionsDeferred, "paused NMI schedule must never set TransactionsDeferred")
			return nil
		})
		require.NoError(t, err)
		require.True(t, res.Handled)
		require.True(t, res.DeferredTransactions)
	})
}

func TestStreamBootstrapNeverCachesPartialRosterOnErrors(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	start := now.Add(-30 * 24 * time.Hour).Truncate(24 * time.Hour)

	seed := func(n int) (*nmimock.Mock, []string) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Days: 30})
		keys := make([]string, 0, n)
		for range n {
			vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(10 * 24 * time.Hour)})
			keys = append(keys, sched)
		}
		return gateway, keys
	}

	t.Run("ctx_cancel_mid_stream", func(t *testing.T) {
		gateway, _ := seed(120)
		ctx, cancel := context.WithCancel(t.Context())
		var pages int
		rosters := &vaultRosters{}
		mid, psp := uuid.New(), uuid.New()
		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, rosters, mid, psp, true, func() time.Time { return now }).(*nmiPSPReader)

		res, err := reader.StreamBootstrap(ctx, reconcile.StreamingBootstrapOptions{}, func([]string, reconcile.PSPReader) error {
			pages++
			cancel()
			return nil
		})
		require.False(t, res.Handled)
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, reconcile.ErrProviderUnread)
		require.Equal(t, 1, pages)
		_, cached := rosters.cachedSubs(mid, psp, now)
		require.False(t, cached, "canceled stream must never cache partial roster")
		require.Nil(t, reader.subsErr, "ctx cancel must not poison subsErr")
	})

	t.Run("backoff_429_mid_stream", func(t *testing.T) {
		gateway, _ := seed(120)
		var subHits atomic.Int32
		gateway.Intercept(func(r *http.Request) bool {
			return r.URL.Path == "/api/v5/subscriptions"
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			if subHits.Add(1) == 2 {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Content-Type": {"application/json"}, "Retry-After": {"600"}},
					Body:       io.NopCloser(strings.NewReader(`{"message":"rate limited"}`)),
					Request:    r,
				}, nil
			}
			return serve(), nil
		})
		rosters := &vaultRosters{}
		mid, psp := uuid.New(), uuid.New()
		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, rosters, mid, psp, true, func() time.Time { return now }).(*nmiPSPReader)

		var pages int
		res, err := reader.StreamBootstrap(t.Context(), reconcile.StreamingBootstrapOptions{}, func([]string, reconcile.PSPReader) error {
			pages++
			return nil
		})
		require.False(t, res.Handled)
		require.Error(t, err)
		_, hasBackoff := reconcile.BackoffUntil(err)
		require.True(t, hasBackoff, "429 must return Backoff, got %v", err)
		require.NotErrorIs(t, err, reconcile.ErrProviderUnread)
		require.Equal(t, 1, pages, "page 1 settled before page 2 429")
		_, cached := rosters.cachedSubs(mid, psp, now)
		require.False(t, cached, "429 stream must never cache partial roster")
		require.Nil(t, reader.subsErr, "temporary backoff must not poison subsErr")
	})

	t.Run("server_503_mid_stream", func(t *testing.T) {
		gateway, _ := seed(120)
		var subHits atomic.Int32
		gateway.Intercept(func(r *http.Request) bool {
			return r.URL.Path == "/api/v5/subscriptions"
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			if subHits.Add(1) == 2 {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"message":"unavailable"}`)),
					Request:    r,
				}, nil
			}
			return serve(), nil
		})
		rosters := &vaultRosters{}
		mid, psp := uuid.New(), uuid.New()
		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, rosters, mid, psp, true, func() time.Time { return now }).(*nmiPSPReader)

		var pages int
		res, err := reader.StreamBootstrap(t.Context(), reconcile.StreamingBootstrapOptions{}, func([]string, reconcile.PSPReader) error {
			pages++
			return nil
		})
		require.False(t, res.Handled)
		require.ErrorIs(t, err, reconcile.ErrProviderUnread)
		require.Equal(t, 1, pages)
		_, cached := rosters.cachedSubs(mid, psp, now)
		require.False(t, cached, "503 stream must never cache partial roster")
		require.ErrorIs(t, reader.subsErr, reconcile.ErrProviderUnread)

		// Second call reuses cached subsErr without hitting NMI again.
		res2, err2 := reader.StreamBootstrap(t.Context(), reconcile.StreamingBootstrapOptions{}, func([]string, reconcile.PSPReader) error {
			t.Fatal("must not call onPage after cached subsErr")
			return nil
		})
		require.False(t, res2.Handled)
		require.ErrorIs(t, err2, reconcile.ErrProviderUnread)
		require.Equal(t, int32(2), subHits.Load())
	})

	t.Run("pagination_incomplete_mid_stream_sets_subsFallback_and_avoids_repaging", func(t *testing.T) {
		gateway, keys := seed(120)
		var subHits atomic.Int32
		gateway.Intercept(func(r *http.Request) bool {
			return r.URL.Path == "/api/v5/subscriptions"
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			if subHits.Add(1) == 2 {
				// Valid HTTP 200 claiming has_more=true with empty next_cursor -> ErrSubscriptionPaginationIncomplete.
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"data":[],"has_more":true,"next_cursor":""}`)),
					Request:    r,
				}, nil
			}
			return serve(), nil
		})
		rosters := &vaultRosters{}
		mid, psp := uuid.New(), uuid.New()
		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, rosters, mid, psp, true, func() time.Time { return now }).(*nmiPSPReader)

		var pages int
		res, err := reader.StreamBootstrap(t.Context(), reconcile.StreamingBootstrapOptions{}, func([]string, reconcile.PSPReader) error {
			pages++
			return nil
		})
		require.NoError(t, err)
		require.False(t, res.Handled)
		require.Equal(t, 1, pages, "page 1 processed before page 2 truncation")
		require.True(t, reader.subsFallback, "must record subsFallback so Phase 2 does not re-hit /v5/subscriptions")
		_, cached := rosters.cachedSubs(mid, psp, now)
		require.False(t, cached, "truncated stream must never cache partial roster")

		// Phase 2 fallback via Read must probe by id without re-hitting /v5/subscriptions.
		sub := &models.Subscription{ID: uuid.New(), RailSubscriptionID: keys[len(keys)-1], Status: models.StatusActive}
		got := reader.Read(t.Context(), []*models.Subscription{sub}, now)
		require.NoError(t, got[sub.ID].Err)
		require.Equal(t, reconcile.SubscriptionStatusActive, got[sub.ID].Terms.Status)
		require.Equal(t, int32(2), subHits.Load(), "Phase 2 must not re-hit /v5/subscriptions after subsFallback")
		require.Equal(t, 1, gateway.Reads()["v5:subscriptions/{id}"])
	})

	t.Run("local_callback_error_is_not_wrapped_as_ErrProviderUnread", func(t *testing.T) {
		gateway, _ := seed(60)
		rosters := &vaultRosters{}
		mid, psp := uuid.New(), uuid.New()
		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, rosters, mid, psp, true, func() time.Time { return now }).(*nmiPSPReader)

		localErr := errors.New("local postgres timeout")
		res, err := reader.StreamBootstrap(t.Context(), reconcile.StreamingBootstrapOptions{}, func([]string, reconcile.PSPReader) error {
			return localErr
		})
		require.False(t, res.Handled)
		require.ErrorIs(t, err, localErr)
		require.NotErrorIs(t, err, reconcile.ErrProviderUnread, "local callback errors must never be misclassified as provider outages")
		_, cached := rosters.cachedSubs(mid, psp, now)
		require.False(t, cached)
		require.Nil(t, reader.subsErr)
	})
}

func TestReadCardsSkipsCompleteCanceledAndStreamCardsBehavior(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)

	strPtr := func(s string) *string { return &s }
	i16Ptr := func(v int16) *int16 { return &v }

	t.Run("skips_canceled_with_complete_linked_cards_but_reads_unlinked_incomplete_and_live", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		vCanceledComplete := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"})
		vCanceledIncomplete := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "2222"})
		vCanceledUnlinked := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "3333"})
		vLiveComplete := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4444"})

		pmID1, pmID2, pmID3 := uuid.New(), uuid.New(), uuid.New()
		subCanceledComplete := &models.Subscription{ID: uuid.New(), Status: models.StatusEnded, PaymentMethodID: &pmID1}
		subCanceledIncomplete := &models.Subscription{ID: uuid.New(), Status: models.StatusEnded, PaymentMethodID: &pmID2}
		subCanceledUnlinked := &models.Subscription{ID: uuid.New(), Status: models.StatusEnded, PaymentMethodID: nil}
		subLiveComplete := &models.Subscription{ID: uuid.New(), Status: models.StatusActive, PaymentMethodID: &pmID3}

		methodsBySub := map[uuid.UUID][]gen.BillingPaymentMethod{
			subCanceledComplete.ID: {{
				ID:           pmID1,
				CardBrand:    strPtr("visa"),
				CardLast4:    strPtr("1111"),
				CardExpMonth: i16Ptr(12),
				CardExpYear:  i16Ptr(2029),
			}},
			subCanceledIncomplete.ID: {{
				ID:        pmID2,
				CardBrand: strPtr("visa"),
				CardLast4: strPtr("2222"),
				// Missing CardExpMonth / CardExpYear.
			}},
			subCanceledUnlinked.ID: nil,
			subLiveComplete.ID: {{
				ID:           pmID3,
				CardBrand:    strPtr("visa"),
				CardLast4:    strPtr("4444"),
				CardExpMonth: i16Ptr(12),
				CardExpYear:  i16Ptr(2029),
			}},
		}

		client := newMockNMIClient(t, gateway)
		reader := &nmiPSPReader{
			client: client,
			methodsLookup: func(_ context.Context, sub *models.Subscription, _ string) ([]gen.BillingPaymentMethod, error) {
				return methodsBySub[sub.ID], nil
			},
		}

		// Case 1: Only canceled with complete linked card -> zero /v5/customers or GetCustomer calls!
		var counts nmiReadCounts
		rComplete := &nmiRead{sub: subCanceledComplete, vault: vCanceledComplete, out: &reconcile.PSPRead{}}
		reader.readCards(t.Context(), []*nmiRead{rComplete}, &counts)
		require.NoError(t, rComplete.out.Err)
		require.Zero(t, gateway.Reads()["v5:customers"], "complete linked canceled row must not trigger bulk vault roster")
		require.Zero(t, counts.vaultCards, "complete linked canceled row must not call GetCustomer")

		// Case 2: Incomplete canceled, unlinked canceled, and live complete all read their vaults via targeted GetCustomer.
		readerNonBootstrap := &nmiPSPReader{
			client: client,
			methodsLookup: func(_ context.Context, sub *models.Subscription, _ string) ([]gen.BillingPaymentMethod, error) {
				return methodsBySub[sub.ID], nil
			},
		}
		rIncomplete := &nmiRead{sub: subCanceledIncomplete, vault: vCanceledIncomplete, out: &reconcile.PSPRead{}}
		rUnlinked := &nmiRead{sub: subCanceledUnlinked, vault: vCanceledUnlinked, out: &reconcile.PSPRead{}}
		rLive := &nmiRead{sub: subLiveComplete, vault: vLiveComplete, out: &reconcile.PSPRead{}}
		var counts2 nmiReadCounts
		readerNonBootstrap.readCards(t.Context(), []*nmiRead{rComplete, rIncomplete, rUnlinked, rLive}, &counts2)
		require.NoError(t, rIncomplete.out.Err)
		require.NoError(t, rUnlinked.out.Err)
		require.NoError(t, rLive.out.Err)
		require.Equal(t, 3, counts2.vaultCards, "3 vaults read; complete linked canceled row skipped")
		require.Zero(t, gateway.Reads()["v5:customers"], "targeted reads must never dump /v5/customers")
		require.Len(t, rIncomplete.out.Cards, 1)
		require.NotNil(t, rUnlinked.out.Billed)
		require.Equal(t, "3333", rUnlinked.out.Billed.Card.Last4)
		require.Len(t, rLive.out.Cards, 1)
	})

	t.Run("streamCards_dedups_sharedVaultReads_and_propagates_backoff_without_caching_it", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		vCached := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "5555"})
		vFetch := gateway.AddVault(nmimock.Card{Brand: "mastercard", Last4: "6666"})
		vRateLimited := gateway.AddVault(nmimock.Card{Brand: "amex", Last4: "7777"})

		rosters := &vaultRosters{}
		mid, psp := uuid.New(), uuid.New()
		client := newMockNMIClient(t, gateway)
		shared := map[string]*vaultRead{
			vCached: {
				found: true,
				cards: []vaultCard{{BillingID: "b1", Card: models.Card{Brand: "visa", Last4: "5555", ExpMonth: 12, ExpYear: 2029}, Complete: true}},
			},
		}
		reader := &nmiPSPReader{
			client:           client,
			rosterCache:      rosters,
			merchantID:       mid,
			pspID:            psp,
			clock:            func() time.Time { return now },
			streamCards:      true,
			sharedVaultReads: shared,
			methodsLookup: func(_ context.Context, _ *models.Subscription, _ string) ([]gen.BillingPaymentMethod, error) {
				return nil, nil
			},
		}

		r1 := &nmiRead{sub: &models.Subscription{ID: uuid.New(), Status: models.StatusActive}, vault: vCached, out: &reconcile.PSPRead{}}
		r2 := &nmiRead{sub: &models.Subscription{ID: uuid.New(), Status: models.StatusActive}, vault: vFetch, out: &reconcile.PSPRead{}}
		var counts nmiReadCounts
		reader.readCards(t.Context(), []*nmiRead{r1, r2}, &counts)
		require.NoError(t, r1.out.Err)
		require.NoError(t, r2.out.Err)
		require.NotNil(t, r1.out.Billed)
		require.Equal(t, "5555", r1.out.Billed.Card.Last4)
		require.NotNil(t, r2.out.Billed)
		require.Equal(t, "6666", r2.out.Billed.Card.Last4)
		require.Equal(t, 1, counts.vaultCards, "cached vault skipped GetCustomer; only uncached vault fetched")
		require.Zero(t, gateway.Reads()["v5:customers"])

		// Backoff on a subsequent vault must propagate to r.out.Err and never be cached in sharedVaultReads.
		gateway.TooManyRequests(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/customers/"+vRateLimited)
		}, 1, 10*time.Minute)
		r3 := &nmiRead{sub: &models.Subscription{ID: uuid.New(), Status: models.StatusActive}, vault: vRateLimited, out: &reconcile.PSPRead{}}
		reader.readCards(t.Context(), []*nmiRead{r3}, &counts)
		require.Error(t, r3.out.Err)
		_, isBackoff := reconcile.BackoffUntil(r3.out.Err)
		require.True(t, isBackoff, "Backoff must propagate to r.out.Err, got %v", r3.out.Err)
		_, cachedErr := shared[vRateLimited]
		require.False(t, cachedErr, "Backoff must never be cached in sharedVaultReads")
	})
}

func TestReadRecordsParallelGetSubscriptionPreservesOrderCountsAndAbort(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	start := now.Add(-30 * 24 * time.Hour).Truncate(24 * time.Hour)

	t.Run("parallel_probes_preserve_order_counts_and_404_semantics", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Days: 30})

		var reads []*nmiRead
		var wantHeldOrder []string
		for i := range 12 {
			vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			sched := gateway.AddSchedule(nmimock.Schedule{
				Vault:       vault,
				Plan:        "monthly",
				Amount:      "10.00",
				Days:        30,
				Created:     start,
				NextBilling: now.Add(15 * 24 * time.Hour),
			})
			if i%3 == 0 {
				gateway.DeleteSchedule(sched)
			}
			reads = append(reads, &nmiRead{
				sub:   &models.Subscription{ID: uuid.New(), RailSubscriptionID: sched, Status: models.StatusActive},
				vault: vault,
				out:   &reconcile.PSPRead{},
			})
			wantHeldOrder = append(wantHeldOrder, sched)
		}
		// Mix in E_RESOURCE_NOT_FOUND (nmimock default), legacy E_NOT_FOUND, and E_ROUTE_NOT_FOUND.
		missingLive := &nmiRead{sub: &models.Subscription{ID: uuid.New(), RailSubscriptionID: "missing-resource", Status: models.StatusActive}, out: &reconcile.PSPRead{}}
		missingLegacy := &nmiRead{sub: &models.Subscription{ID: uuid.New(), RailSubscriptionID: "missing-legacy", Status: models.StatusActive}, out: &reconcile.PSPRead{}}
		badRoute := &nmiRead{sub: &models.Subscription{ID: uuid.New(), RailSubscriptionID: "bad-route", Status: models.StatusActive}, out: &reconcile.PSPRead{}}
		reads = append(reads, missingLive, missingLegacy, badRoute)

		var inFlight, peakInFlight atomic.Int32
		gateway.Intercept(func(r *http.Request) bool {
			return strings.Contains(r.URL.Path, "/subscriptions/")
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			cur := inFlight.Add(1)
			for {
				prev := peakInFlight.Load()
				if cur <= prev || peakInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)
			time.Sleep(150 * time.Millisecond)
			switch {
			case strings.HasSuffix(r.URL.Path, "/missing-legacy"):
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"type":"notFound","error_code":"E_NOT_FOUND","message":"not found"}`)),
					Request:    r,
				}, nil
			case strings.HasSuffix(r.URL.Path, "/bad-route"):
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"type":"notFound","error_code":"E_ROUTE_NOT_FOUND","message":"route not found"}`)),
					Request:    r,
				}, nil
			}
			return serve(), nil
		})

		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, nil, uuid.New(), uuid.New(), false, func() time.Time { return now }).(*nmiPSPReader)
		var counts nmiReadCounts
		held, aborted := reader.readRecords(nmiint.Bulk(t.Context()), reads, now, &counts)
		require.False(t, aborted)
		require.Equal(t, len(reads), counts.records)
		require.GreaterOrEqual(t, peakInFlight.Load(), int32(2), "fallback GetSubscription probes must execute concurrently")
		require.LessOrEqual(t, peakInFlight.Load(), int32(maxConcurrentScheduleReads))

		gotOrder := make([]string, len(held))
		for i, h := range held {
			gotOrder[i] = h.schedule()
		}
		require.Equal(t, wantHeldOrder, gotOrder, "held order must deterministically match reads order")

		require.NoError(t, missingLive.out.Err)
		require.True(t, missingLive.out.Unheld)
		require.NoError(t, missingLegacy.out.Err)
		require.True(t, missingLegacy.out.Unheld)
		require.ErrorIs(t, badRoute.out.Err, nmiint.ErrV5NotFound)
		require.NotErrorIs(t, badRoute.out.Err, nmiint.ErrV5Missing)
		require.False(t, badRoute.out.Unheld)
	})

	t.Run("aborts_early_on_401_and_503_marking_all_rows_provider_unread", func(t *testing.T) {
		for _, status := range []int{http.StatusUnauthorized, http.StatusServiceUnavailable} {
			name := http.StatusText(status)
			t.Run(name, func(t *testing.T) {
				gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
				var reads []*nmiRead
				for range 10 {
					vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
					sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(10 * 24 * time.Hour)})
					reads = append(reads, &nmiRead{
						sub:   &models.Subscription{ID: uuid.New(), RailSubscriptionID: sched, Status: models.StatusActive},
						vault: vault,
						out:   &reconcile.PSPRead{},
					})
				}
				var hits atomic.Int32
				gateway.Intercept(func(r *http.Request) bool {
					return strings.Contains(r.URL.Path, "/subscriptions/")
				}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
					hits.Add(1)
					return &http.Response{
						StatusCode: status,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error_code":"E_FAIL","message":"fail"}`)),
						Request:    r,
					}, nil
				})

				client := newMockNMIClient(t, gateway)
				reader := NewPSPReader(client, nil, nil, uuid.New(), uuid.New(), false, func() time.Time { return now }).(*nmiPSPReader)
				var counts nmiReadCounts
				held, aborted := reader.readRecords(nmiint.Bulk(t.Context()), reads, now, &counts)
				require.True(t, aborted)
				require.Nil(t, held)
				require.GreaterOrEqual(t, hits.Load(), int32(1))
				require.LessOrEqual(t, hits.Load(), int32(2), "must abort immediately after first %s without hammering remaining probes", name)
				require.Less(t, hits.Load(), int32(len(reads)))
				for _, r := range reads {
					require.ErrorIs(t, r.out.Err, reconcile.ErrProviderUnread)
					if status == http.StatusUnauthorized {
						require.Equal(t, reconcile.PSPCredentialsRefused, reconcile.ReadFailureOf(r.out.Err))
					}
				}
			})
		}
	})
}

func TestBatchXMLSyntaxErrorIsolatesSingleCorruptSchedule(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	start := now.Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)

	t.Run("searchSchedules_bisects_and_isolates_corrupt_xml", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Days: 30})

		var refs []nmiScheduleRef
		for range 10 {
			vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(20 * 24 * time.Hour)})
			gateway.AddScheduleSale(sched, start)
			refs = append(refs, nmiScheduleRef{ID: sched, Vault: vault})
		}
		badID := refs[6].ID

		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			form, _ := url.ParseQuery(string(body))
			if slices.Contains(strings.Split(form.Get("subscription_id"), ","), badID) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/xml"}},
					Body:       io.NopCloser(strings.NewReader(`<?xml version="1.0"?><nm_response><transaction><transaction_id>truncated`)),
					Request:    r,
				}, nil
			}
			return serve(), nil
		})

		client := newMockNMIClient(t, gateway)
		var counts nmiReadCounts
		txns, failed := searchSchedules(nmiint.Bulk(t.Context()), client, refs, func(string) time.Time { return start.Add(-time.Hour) }, &counts)

		require.Len(t, failed, 1, "only the single corrupt schedule may fail")
		var syntaxErr *xml.SyntaxError
		require.ErrorAs(t, failed[badID], &syntaxErr)
		require.NotErrorIs(t, failed[badID], reconcile.ErrProviderUnread)
		for _, ref := range refs {
			if ref.ID == badID {
				continue
			}
			require.NoError(t, failed[ref.ID], "healthy schedule %s must not be poisoned", ref.ID)
			require.Len(t, txns[ref.ID], 1, "healthy schedule %s must keep its transaction", ref.ID)
		}
	})

	t.Run("Verify_isolates_recurring_and_sales_xml_syntax_errors_without_provider_unread", func(t *testing.T) {
		for _, corruptReport := range []string{"recurring", "transaction"} {
			t.Run("corrupt_"+corruptReport, func(t *testing.T) {
				gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
				gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Days: 30})

				var subs []*models.Subscription
				vaults := map[uuid.UUID]string{}
				for range 6 {
					vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
					sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(20 * 24 * time.Hour)})
					gateway.AddScheduleSale(sched, start)
					id := uuid.New()
					vaults[id] = vault
					subs = append(subs, &models.Subscription{ID: id, RailSubscriptionID: sched, Status: models.StatusActive})
				}
				badSub := subs[4]

				gateway.Intercept(func(r *http.Request) bool {
					return strings.HasSuffix(r.URL.Path, "/query.php")
				}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
					body, _ := io.ReadAll(r.Body)
					r.Body = io.NopCloser(bytes.NewReader(body))
					form, _ := url.ParseQuery(string(body))
					isRecurring := form.Get("report_type") == "recurring"
					matchesReport := (corruptReport == "recurring" && isRecurring) || (corruptReport == "transaction" && !isRecurring)
					if matchesReport && slices.Contains(strings.Split(form.Get("subscription_id"), ","), badSub.RailSubscriptionID) {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"text/xml"}},
							Body:       io.NopCloser(strings.NewReader(`<?xml version="1.0"?><nm_response><broken`)),
							Request:    r,
						}, nil
					}
					return serve(), nil
				})

				client := newMockNMIClient(t, gateway)
				reader := NewPSPReader(client, nil, nil, uuid.New(), uuid.New(), false, func() time.Time { return now }).(*nmiPSPReader)
				reader.vaultLookup = func(_ context.Context, _ []*models.Subscription) (map[uuid.UUID]string, error) {
					return vaults, nil
				}

				got, err := reader.Verify(t.Context(), subs, now)
				require.NoError(t, err, "deterministic XML syntax error must not surface as provider-wide Verify error")
				require.Len(t, got, len(subs))
				var syntaxErr *xml.SyntaxError
				require.ErrorAs(t, got[badSub.ID].Err, &syntaxErr)
				require.NotErrorIs(t, got[badSub.ID].Err, reconcile.ErrProviderUnread)

				for _, s := range subs {
					if s.ID == badSub.ID {
						continue
					}
					require.NoError(t, got[s.ID].Err, "healthy schedule %s must verify cleanly", s.RailSubscriptionID)
					require.NotNil(t, got[s.ID].Snapshot)
					require.Len(t, got[s.ID].Snapshot.Subscriptions, 1)
					require.Len(t, got[s.ID].Snapshot.Transactions, 1)
				}
			})
		}
	})

	t.Run("Verify_aborts_immediately_on_mid_bisection_503_outage", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Days: 30})

		var subs []*models.Subscription
		vaults := map[uuid.UUID]string{}
		for range 4 {
			vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(20 * 24 * time.Hour)})
			id := uuid.New()
			vaults[id] = vault
			subs = append(subs, &models.Subscription{ID: id, RailSubscriptionID: sched, Status: models.StatusActive})
		}

		var calls atomic.Int32
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			if calls.Add(1) == 1 {
				// First full batch triggers XML syntax error -> enters bisection.
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/xml"}},
					Body:       io.NopCloser(strings.NewReader(`<?xml version="1.0"?><nm_response><broken`)),
					Request:    r,
				}, nil
			}
			// Mid-bisection provider outage (503) must abort Verify immediately.
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     http.Header{"Content-Type": {"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("service unavailable")),
				Request:    r,
			}, nil
		})

		client := newMockNMIClient(t, gateway)
		reader := NewPSPReader(client, nil, nil, uuid.New(), uuid.New(), false, func() time.Time { return now }).(*nmiPSPReader)
		reader.vaultLookup = func(_ context.Context, _ []*models.Subscription) (map[uuid.UUID]string, error) {
			return vaults, nil
		}

		got, err := reader.Verify(t.Context(), subs, now)
		require.Nil(t, got)
		require.Error(t, err)
		require.Equal(t, int32(2), calls.Load(), "must abort immediately on mid-bisection 503 instead of masking outage as per-schedule failures")
	})
}

func TestVerifyReadsV5ForUnacceptedSchedulePreservingPausedAndTerms(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	start := now.Add(-60 * 24 * time.Hour).Truncate(24 * time.Hour)
	nextBill := now.Add(20 * 24 * time.Hour).Truncate(24 * time.Hour)

	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
	gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "23.00", Days: 30})
	vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})

	pausedSched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: nextBill, Paused: true})
	unacceptedSched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: nextBill})
	acceptedSched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: nextBill})
	gateway.AddScheduleSale(pausedSched, start)
	gateway.AddScheduleSale(unacceptedSched, start)
	gateway.AddScheduleSale(acceptedSched, start)

	priceID := uuid.New()
	pausedSub := &models.Subscription{ID: uuid.New(), PriceID: priceID, RailSubscriptionID: pausedSched, Status: models.StatusActive, CollectionPolicy: models.CollectionPolicyNMISchedule}
	unacceptedSub := &models.Subscription{ID: uuid.New(), PriceID: priceID, RailSubscriptionID: unacceptedSched, Status: models.StatusActive, CollectionPolicy: models.CollectionPolicyNMISchedule}
	acceptedSub := &models.Subscription{
		ID: uuid.New(), PriceID: priceID, RailSubscriptionID: acceptedSched, Status: models.StatusActive, CollectionPolicy: models.CollectionPolicyNMISchedule,
		ProviderTerms: &models.ProviderTerms{Source: "nmi_subscription:" + acceptedSched, PriceID: priceID, Amount: 23_000_000, Currency: "USD", Hours: 720},
	}

	client := newMockNMIClient(t, gateway)
	reader := NewPSPReader(client, nil, nil, uuid.New(), uuid.New(), false, func() time.Time { return now }).(*nmiPSPReader)
	reader.vaultLookup = func(context.Context, []*models.Subscription) (map[uuid.UUID]string, error) {
		return map[uuid.UUID]string{pausedSub.ID: vault, unacceptedSub.ID: vault, acceptedSub.ID: vault}, nil
	}

	got, err := reader.Verify(t.Context(), []*models.Subscription{pausedSub, unacceptedSub, acceptedSub}, now)
	require.NoError(t, err)
	require.Len(t, got, 3)

	// Paused unaccepted schedule must carry Paused=true from v5 rather than
	// losing pause state via XML report_type=recurring.
	require.NoError(t, got[pausedSub.ID].Err)
	require.NotNil(t, got[pausedSub.ID].Terms)
	require.True(t, got[pausedSub.ID].Terms.Paused)
	require.Len(t, got[pausedSub.ID].Snapshot.Subscriptions, 1)
	require.True(t, got[pausedSub.ID].Snapshot.Subscriptions[0].Paused)

	// Unpaused unaccepted schedule must carry full v5 recurring terms so
	// readBatch can accept ProviderTerms during Verify.
	require.NoError(t, got[unacceptedSub.ID].Err)
	require.NotNil(t, got[unacceptedSub.ID].Terms)
	require.False(t, got[unacceptedSub.ID].Terms.Paused)
	require.Equal(t, "23.00", got[unacceptedSub.ID].Terms.Amount)
	require.Equal(t, 30, got[unacceptedSub.ID].Terms.IntervalDays)
	require.NotNil(t, got[unacceptedSub.ID].Terms.NextBillingAt)

	// Accepted schedule keeps the fast XML recurring-report path without v5 GET.
	require.NoError(t, got[acceptedSub.ID].Err)
	require.Nil(t, got[acceptedSub.ID].Terms)
	require.Len(t, got[acceptedSub.ID].Snapshot.Subscriptions, 1)
	require.Equal(t, 2, gateway.Reads()["v5:subscriptions/{id}"], "only the two unaccepted schedules read v5")
}

func TestStreamBootstrapWarmCacheMismatchSkipsTransactionsAndCards(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	start := now.Add(-60 * 24 * time.Hour).Truncate(24 * time.Hour)
	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
	gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Days: 30})

	priceID := uuid.New()
	liveVault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	liveSched := gateway.AddSchedule(nmimock.Schedule{Vault: liveVault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(10 * 24 * time.Hour)})
	gateway.AddScheduleSale(liveSched, start)

	tombVault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"})
	tombSched := gateway.AddSchedule(nmimock.Schedule{Vault: tombVault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(10 * 24 * time.Hour)})
	gateway.AddScheduleSale(tombSched, start)
	gateway.DeleteSchedule(tombSched)

	mid, psp := uuid.New(), uuid.New()
	rosters := &vaultRosters{}
	client := newMockNMIClient(t, gateway)

	// Run 1: Phase 1 streaming warms rosterCache with DeferTransactions=true.
	reader1 := NewPSPReader(client, nil, rosters, mid, psp, true, func() time.Time { return now }).(*nmiPSPReader)
	res1, err := reader1.StreamBootstrap(t.Context(), reconcile.StreamingBootstrapOptions{DeferTransactions: true}, func([]string, reconcile.PSPReader) error {
		return nil
	})
	require.NoError(t, err)
	require.True(t, res1.Handled)
	require.True(t, res1.DeferredTransactions)

	// Run 2 (deferred mismatch probing): must probe tombstone via v5 GET only,
	// issuing zero query.php searches and zero GetCustomer vault calls even when
	// the customer has stored payment methods on file.
	tombSub := &models.Subscription{ID: uuid.New(), MerchantID: mid, PspID: psp, RailSubscriptionID: tombSched, Status: models.StatusActive, PriceID: priceID}
	reader2 := NewPSPReader(client, nil, rosters, mid, psp, true, func() time.Time { return now }).(*nmiPSPReader)
	reader2.vaultLookup = func(context.Context, []*models.Subscription) (map[uuid.UUID]string, error) {
		return map[uuid.UUID]string{tombSub.ID: tombVault}, nil
	}
	reader2.methodsLookup = func(context.Context, *models.Subscription, string) ([]gen.BillingPaymentMethod, error) {
		return []gen.BillingPaymentMethod{{ID: uuid.New(), RailCustomerRef: &tombVault}}, nil
	}
	res2, err := reader2.StreamBootstrap(t.Context(), reconcile.StreamingBootstrapOptions{DeferTransactions: true}, func([]string, reconcile.PSPReader) error {
		t.Fatal("warm cache must not re-stream")
		return nil
	})
	require.NoError(t, err)
	require.False(t, res2.Handled)
	require.True(t, res2.DeferredTransactions)

	got2 := reader2.Read(t.Context(), []*models.Subscription{tombSub}, now)
	require.NoError(t, got2[tombSub.ID].Err)
	require.Equal(t, reconcile.SubscriptionStatusExpired, got2[tombSub.ID].Terms.Status)
	require.Equal(t, 1, gateway.Reads()["v5:subscriptions/{id}"])
	require.Zero(t, gateway.Reads()["v5:customers/{id}"], "deferred mismatch probe must skip GetCustomer vault reads")
	require.Empty(t, gateway.Searches(), "deferred mismatch probe must skip query.php HistoryFloor searches")

	// Run 3 (non-deferred, e.g. post-catch-up manual read): still reads
	// transactions and cards normally on the warm cache.
	reader3 := NewPSPReader(client, nil, rosters, mid, psp, true, func() time.Time { return now }).(*nmiPSPReader)
	reader3.vaultLookup = reader2.vaultLookup
	reader3.methodsLookup = reader2.methodsLookup
	res3, err := reader3.StreamBootstrap(t.Context(), reconcile.StreamingBootstrapOptions{DeferTransactions: false}, func([]string, reconcile.PSPReader) error {
		t.Fatal("warm cache must not re-stream")
		return nil
	})
	require.NoError(t, err)
	require.False(t, res3.Handled)
	require.False(t, res3.DeferredTransactions)

	got3 := reader3.Read(t.Context(), []*models.Subscription{tombSub}, now)
	require.NoError(t, got3[tombSub.ID].Err)
	require.NotEmpty(t, got3[tombSub.ID].Snapshot.Transactions, "non-deferred read must still pull schedule transactions")
	require.NotEmpty(t, got3[tombSub.ID].Cards, "non-deferred read must still read card metadata")
	require.Equal(t, 1, gateway.Reads()["v5:customers/{id}"])
	require.NotEmpty(t, gateway.Searches())
}

func TestSearchSchedulesUsesRecurringScheduleIDAndParallelAloneFallback(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	start := now.Add(-30 * 24 * time.Hour).Truncate(24 * time.Hour)

	t.Run("attributes_recurring_original_transaction_id_without_alone_fallback", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		var refs []nmiScheduleRef
		for i := range 10 {
			vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(15 * 24 * time.Hour)})
			refs = append(refs, nmiScheduleRef{ID: sched, Vault: vault})
			_ = i
		}
		// Return one live-NMI-shaped recurring transaction for refs[0] with empty
		// <subscription_id>, an unrecognized vault, and schedule ID in
		// <original_transaction_id> with source="recurring". The other 9 schedules
		// have zero transactions: none should fall back to alone!
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			xmlBody := `<?xml version="1.0" encoding="UTF-8"?><nm_response><transaction>` +
				`<transaction_id>txn_rec_1</transaction_id>` +
				`<original_transaction_id>` + refs[0].ID + `</original_transaction_id>` +
				`<customerid>unrecognized-rotated-vault</customerid>` +
				`<condition>complete</condition><currency>USD</currency>` +
				`<action><amount>10.00</amount><action_type>sale</action_type><date>20261110120000</date><success>1</success><source>recurring</source></action>` +
				`</transaction></nm_response>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/xml"}},
				Body:       io.NopCloser(strings.NewReader(xmlBody)),
				Request:    r,
			}, nil
		})

		client := newMockNMIClient(t, gateway)
		var counts nmiReadCounts
		txns, failed := searchSchedules(nmiint.Bulk(t.Context()), client, refs, func(string) time.Time { return start.Add(-time.Hour) }, &counts)

		require.Empty(t, failed)
		require.Equal(t, 1, counts.searches)
		require.Zero(t, counts.alone, "RecurringScheduleID match must not trigger unplaced alone fallback")
		require.Len(t, txns[refs[0].ID], 1)
		require.Equal(t, "txn_rec_1", txns[refs[0].ID][0].TransactionID)
	})

	t.Run("parallel_alone_fallback_runs_concurrently_within_bound", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		var refs []nmiScheduleRef
		for range 8 {
			vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(15 * 24 * time.Hour)})
			gateway.AddScheduleSale(sched, start)
			// Vault == "" routes directly into alone.
			refs = append(refs, nmiScheduleRef{ID: sched})
		}

		var inFlight, peakInFlight atomic.Int32
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
			cur := inFlight.Add(1)
			for {
				prev := peakInFlight.Load()
				if cur <= prev || peakInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)
			// Exceed NMI's 100ms bulkSpacing so overlapping workers stay in flight concurrently.
			time.Sleep(250 * time.Millisecond)
			return serve(), nil
		})

		client := newMockNMIClient(t, gateway)
		var counts nmiReadCounts
		txns, failed := searchSchedules(nmiint.Bulk(t.Context()), client, refs, func(string) time.Time { return start.Add(-time.Hour) }, &counts)

		require.Empty(t, failed)
		require.Zero(t, counts.searches)
		require.Equal(t, len(refs), counts.alone)
		require.GreaterOrEqual(t, peakInFlight.Load(), int32(2), "alone fallback must execute concurrently")
		require.LessOrEqual(t, peakInFlight.Load(), int32(maxConcurrentScheduleReads))
		for _, ref := range refs {
			require.Len(t, txns[ref.ID], 1, "schedule %s must keep its transaction", ref.ID)
		}
	})

	t.Run("parallel_alone_fallback_aborts_on_backoff_and_marks_remaining_failed", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		var refs []nmiScheduleRef
		for range 16 {
			vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(15 * 24 * time.Hour)})
			refs = append(refs, nmiScheduleRef{ID: sched})
		}

		gateway.TooManyRequests(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, 1, 10*time.Minute)

		client := newMockNMIClient(t, gateway)
		var counts nmiReadCounts
		_, failed := searchSchedules(nmiint.Bulk(t.Context()), client, refs, func(string) time.Time { return start.Add(-time.Hour) }, &counts)

		require.Less(t, counts.alone, len(refs), "alone fallback must abort promptly on backoff")
		require.Len(t, failed, len(refs), "every incomplete schedule must be marked failed with backoff")
		for _, ref := range refs {
			_, isBackoff := reconcile.BackoffUntil(failed[ref.ID])
			require.True(t, isBackoff, "schedule %s must carry backoff error, got %v", ref.ID, failed[ref.ID])
		}
	})

	t.Run("parallel_alone_fallback_aborts_on_context_cancel", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		refs := []nmiScheduleRef{{ID: "alone-c1"}, {ID: "alone-c2"}, {ID: "alone-c3"}}

		ctx, cancel := context.WithCancel(nmiint.Bulk(t.Context()))
		cancel()

		client := newMockNMIClient(t, gateway)
		var counts nmiReadCounts
		_, failed := searchSchedules(ctx, client, refs, func(string) time.Time { return start.Add(-time.Hour) }, &counts)

		require.Zero(t, counts.alone, "canceled context must issue zero alone queries")
		require.Len(t, failed, len(refs))
		for _, ref := range refs {
			require.ErrorIs(t, failed[ref.ID], context.Canceled)
		}
	})

	t.Run("unplaced_updated_vault_approval_requeries_alone_even_when_earlier_decline_placed", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		v1 := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"})
		v2 := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "2222"})
		s1 := gateway.AddSchedule(nmimock.Schedule{Vault: v1, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(15 * 24 * time.Hour)})
		s2 := gateway.AddSchedule(nmimock.Schedule{Vault: v2, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(15 * 24 * time.Hour)})
		refs := []nmiScheduleRef{{ID: s1, Vault: v1}, {ID: s2, Vault: v2}}

		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			_ = r.ParseForm()
			subParam := r.FormValue("subscription_id")
			var xmlBody string
			switch {
			case strings.Contains(subParam, ","):
				// Batch response: s1 has an earlier decline on old vault v1,
				// PLUS a newer approved renewal on updated vault v_new with no
				// subscription_id tag (unplaced!).
				xmlBody = `<?xml version="1.0" encoding="UTF-8"?><nm_response>` +
					`<transaction><transaction_id>txn_decl_old</transaction_id><customerid>` + v1 + `</customerid><condition>failed</condition><currency>USD</currency>` +
					`<action><amount>10.00</amount><action_type>sale</action_type><date>20261110100000</date><success>0</success><response_code>200</response_code><source>recurring</source></action></transaction>` +
					`<transaction><transaction_id>txn_approved_new_vault</transaction_id><customerid>vault_updated_new</customerid><condition>complete</condition><currency>USD</currency>` +
					`<action><amount>10.00</amount><action_type>sale</action_type><date>20261112120000</date><success>1</success><source>recurring</source></action></transaction>` +
					`</nm_response>`
			case subParam == s1:
				// Single-schedule fallback returns both the earlier decline and the new-vault approval.
				xmlBody = `<?xml version="1.0" encoding="UTF-8"?><nm_response>` +
					`<transaction><transaction_id>txn_decl_old</transaction_id><customerid>` + v1 + `</customerid><condition>failed</condition><currency>USD</currency>` +
					`<action><amount>10.00</amount><action_type>sale</action_type><date>20261110100000</date><success>0</success><response_code>200</response_code><source>recurring</source></action></transaction>` +
					`<transaction><transaction_id>txn_approved_new_vault</transaction_id><customerid>vault_updated_new</customerid><condition>complete</condition><currency>USD</currency>` +
					`<action><amount>10.00</amount><action_type>sale</action_type><date>20261112120000</date><success>1</success><source>recurring</source></action></transaction>` +
					`</nm_response>`
			default:
				xmlBody = `<?xml version="1.0" encoding="UTF-8"?><nm_response></nm_response>`
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/xml"}},
				Body:       io.NopCloser(strings.NewReader(xmlBody)),
				Request:    r,
			}, nil
		})

		client := newMockNMIClient(t, gateway)
		var counts nmiReadCounts
		txns, failed := searchSchedules(nmiint.Bulk(t.Context()), client, refs, func(string) time.Time { return start.Add(-time.Hour) }, &counts)

		require.Empty(t, failed)
		require.Equal(t, 1, counts.searches)
		require.Equal(t, 2, counts.alone, "both schedules lacking a current approved charge must be re-queried alone")
		var gotIDs []string
		for _, txn := range txns[s1] {
			gotIDs = append(gotIDs, txn.TransactionID)
		}
		require.Contains(t, gotIDs, "txn_approved_new_vault", "updated-vault approved renewal must never be dropped behind an earlier decline")
	})
}
