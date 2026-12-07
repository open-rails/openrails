package nmi

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/models"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/pspimport"
	"github.com/open-rails/openrails/internal/reconcile"
)

func newMockNMIClient(t *testing.T, gateway *nmimock.Mock) *nmiint.NMIClient {
	t.Helper()
	client, err := nmiint.NewAccountClient(slog.New(slog.DiscardHandler), uuid.New(), uuid.New(), "gateway", &config.NMIProviderSettings{
		SecurityKey: "key",
		Environment: config.EnvironmentTest,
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
		subs = append(subs, &models.Subscription{ID: id, RailSubscriptionID: sched, Status: models.StatusUnverified, PriceID: priceID})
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
		subs = append(subs, &models.Subscription{ID: id, RailSubscriptionID: sched, Status: models.StatusCanceled, PriceID: priceID, StartedAt: &startedAt})
	}

	// 1 locally-canceled schedule missing StartedAt: must still probe by id to
	// recover its start date from NMI's deletion tombstone.
	undatedVault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	undatedSched := gateway.AddSchedule(nmimock.Schedule{Vault: undatedVault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(10 * 24 * time.Hour)})
	gateway.DeleteSchedule(undatedSched)
	undatedSubID := uuid.New()
	vaultBySub[undatedSubID] = undatedVault
	subs = append(subs, &models.Subscription{ID: undatedSubID, RailSubscriptionID: undatedSched, Status: models.StatusCanceled, PriceID: priceID, StartedAt: nil})

	// 1 locally-unverified schedule deleted on NMI (tombstone): must probe by id.
	goneVault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	goneSched := gateway.AddSchedule(nmimock.Schedule{Vault: goneVault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(10 * 24 * time.Hour)})
	gateway.DeleteSchedule(goneSched)
	goneSubID := uuid.New()
	vaultBySub[goneSubID] = goneVault
	subs = append(subs, &models.Subscription{ID: goneSubID, RailSubscriptionID: goneSched, Status: models.StatusUnverified, PriceID: priceID})

	// 1 locally-unverified schedule forgotten on NMI (E_NOT_FOUND): must probe by id -> Unheld.
	unheldSubID := uuid.New()
	vaultBySub[unheldSubID] = goneVault
	subs = append(subs, &models.Subscription{ID: unheldSubID, RailSubscriptionID: "never-existed-sched", Status: models.StatusUnverified, PriceID: priceID})

	// 1 locally-canceled schedule with PriceID == uuid.Nil: must probe by id to recover PlanID.
	unpricedVault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	unpricedSched := gateway.AddSchedule(nmimock.Schedule{Vault: unpricedVault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: now.Add(10 * 24 * time.Hour)})
	gateway.DeleteSchedule(unpricedSched)
	unpricedSubID := uuid.New()
	vaultBySub[unpricedSubID] = unpricedVault
	subs = append(subs, &models.Subscription{ID: unpricedSubID, RailSubscriptionID: unpricedSched, Status: models.StatusCanceled, PriceID: uuid.Nil})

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
			subs = append(subs, &models.Subscription{ID: id, RailSubscriptionID: sched, Status: models.StatusCanceled, PriceID: priceID})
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
	_, err = rosters.nmi(t.Context(), client, mid, psp, base)
	require.NoError(t, err)
	require.Equal(t, 1, gateway.Reads()["v5:subscriptions"])
	require.Equal(t, 1, gateway.Reads()["v5:customers"])

	// Access at +10h slides both TTLs forward (within 12h).
	_, err = rosters.nmiSubs(t.Context(), client, mid, psp, base.Add(10*time.Hour))
	require.NoError(t, err)
	_, err = rosters.nmi(t.Context(), client, mid, psp, base.Add(10*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, gateway.Reads()["v5:subscriptions"])
	require.Equal(t, 1, gateway.Reads()["v5:customers"])

	// Access at +20h (10h since last hit, < 24h max age) is still cached.
	_, err = rosters.nmiSubs(t.Context(), client, mid, psp, base.Add(20*time.Hour))
	require.NoError(t, err)
	_, err = rosters.nmi(t.Context(), client, mid, psp, base.Add(20*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, gateway.Reads()["v5:subscriptions"])
	require.Equal(t, 1, gateway.Reads()["v5:customers"])

	// Populate a second tenant at +20h so we can verify cross-key eviction.
	otherMid, otherPSP := uuid.New(), uuid.New()
	_, err = rosters.nmiSubs(t.Context(), client, otherMid, otherPSP, base.Add(20*time.Hour))
	require.NoError(t, err)
	_, err = rosters.nmi(t.Context(), client, otherMid, otherPSP, base.Add(20*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 2, gateway.Reads()["v5:subscriptions"])
	require.Equal(t, 2, gateway.Reads()["v5:customers"])

	// Access at +25h (only 5h since last hit, but past 24h hard max-age cap)
	// must refresh the first tenant even under continuous sliding hits.
	_, err = rosters.nmiSubs(t.Context(), client, mid, psp, base.Add(25*time.Hour))
	require.NoError(t, err)
	_, err = rosters.nmi(t.Context(), client, mid, psp, base.Add(25*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 3, gateway.Reads()["v5:subscriptions"])
	require.Equal(t, 3, gateway.Reads()["v5:customers"])

	// Advance to +38h (18h idle for otherMid, 13h idle for mid): NewPSPReader
	// evicts all expired entries across both maps so stale tenants never leak heap.
	_ = NewPSPReader(client, nil, rosters, uuid.New(), uuid.New(), false, func() time.Time { return base.Add(38 * time.Hour) })
	rosters.mu.Lock()
	require.Empty(t, rosters.byID, "expired vault rosters must be evicted across all keys")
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

	vaultCalls := 0
	reader := &nmiPSPReader{
		client: client,
		vaults: func(context.Context) (map[string][]vaultCard, error) {
			vaultCalls++
			return map[string][]vaultCard{}, nil
		},
	}
	var counts nmiReadCounts
	reader.readCards(t.Context(), []*nmiRead{
		{sub: &models.Subscription{ID: uuid.New()}, vault: "", out: &reconcile.PSPRead{}},
	}, &counts)
	require.Zero(t, vaultCalls, "readCards must not page /v5/customers when no schedule needs a vault")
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

	t.Run("checkout_scanRemoteSubscriptions_uses_50_and_adapts", func(t *testing.T) {
		gateway, targetVault := seed(60)
		var mu sync.Mutex
		var subPerPages []string
		gateway.Intercept(func(r *http.Request) bool {
			return r.URL.Path == "/api/v5/subscriptions"
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			per := r.URL.Query().Get("per_page")
			mu.Lock()
			subPerPages = append(subPerPages, per)
			mu.Unlock()
			if per == "50" {
				return nil, context.DeadlineExceeded
			}
			return serve(), nil
		})

		client := newMockNMIClient(t, gateway)
		matches, err := scanRemoteSubscriptions(t.Context(), client, targetVault, "monthly")
		require.NoError(t, err)
		require.Len(t, matches, 1)
		require.Equal(t, targetVault, matches[0].CustomerVaultID)
		require.Equal(t, []string{"50", "25", "25", "25"}, subPerPages)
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

		batch1 := []*models.Subscription{{ID: uuid.New(), RailSubscriptionID: "sched-1", Status: models.StatusUnverified}}
		batch2 := []*models.Subscription{{ID: uuid.New(), RailSubscriptionID: "sched-2", Status: models.StatusUnverified}}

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
		vaultCalls := 0
		reader := &nmiPSPReader{
			client: client,
			subs: func(context.Context) (map[string]nmiint.V5Subscription, error) {
				subsCalls++
				if subsCalls == 1 {
					return nil, backoffErr
				}
				return map[string]nmiint.V5Subscription{"sched-1": {ID: "sched-1"}}, nil
			},
			vaults: func(context.Context) (map[string][]vaultCard, error) {
				vaultCalls++
				if vaultCalls == 1 {
					return nil, backoffErr
				}
				return map[string][]vaultCard{"vault-1": {}}, nil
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

		// vaultsOnce: first call returns backoff untagged and uncached; second call succeeds.
		_, err = reader.vaultsOnce(t.Context())
		require.ErrorIs(t, err, backoffErr)
		require.NotErrorIs(t, err, reconcile.ErrProviderUnread)
		cards, err := reader.vaultsOnce(t.Context())
		require.NoError(t, err)
		require.Len(t, cards, 1)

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
