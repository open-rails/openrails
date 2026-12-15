package ccbill

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/open-rails/openrails/internal/db/gen"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/reconcile"
)

type stubHistoryStore struct {
	marks             map[string]time.Time
	unknownStart      bool
	earliest          *time.Time
	wantActiveMembers bool
	rosterMark        *time.Time
	appliedMembers    []ccbillint.CCBillRecord
}

func (s *stubHistoryStore) refreshWatermark(context.Context) (time.Time, bool, error) {
	return time.Time{}, false, nil
}

func (s *stubHistoryStore) needsActiveMembers(context.Context) (bool, error) {
	return s.wantActiveMembers && s.rosterMark == nil, nil
}

func (s *stubHistoryStore) applyActiveMembers(_ context.Context, records []ccbillint.CCBillRecord, _ []string, _ time.Time) (bool, error) {
	s.appliedMembers = append(s.appliedMembers, records...)
	return len(records) > 0, nil
}

func (s *stubHistoryStore) setRosterMark(_ context.Context, at time.Time) error {
	t := at.UTC()
	s.rosterMark = &t
	return nil
}

func (s *stubHistoryStore) historyMark(_ context.Context, domain string) (time.Time, bool, error) {
	at, ok := s.marks[domain]
	return at, ok, nil
}

func (s *stubHistoryStore) setHistoryMark(_ context.Context, domain string, at time.Time) error {
	s.marks[domain] = at
	return nil
}

func (s *stubHistoryStore) historyFloor(context.Context) (*time.Time, error) {
	return boundedHistoryFloor(s.unknownStart, s.earliest), nil
}

func (s *stubHistoryStore) applyHistory(context.Context, []ccbillint.DataLinkExportRow, time.Time) error {
	return nil
}

func TestBoundedHistoryFloor(t *testing.T) {
	t.Run("unknown start caps at reconcile.HistoryFloor", func(t *testing.T) {
		got := boundedHistoryFloor(true, nil)
		require.NotNil(t, got)
		require.True(t, got.Equal(reconcile.HistoryFloor))
	})

	t.Run("nil or zero earliest returns nil when no start is unknown", func(t *testing.T) {
		require.Nil(t, boundedHistoryFloor(false, nil))
		zero := time.Time{}
		require.Nil(t, boundedHistoryFloor(false, &zero))
	})

	t.Run("valid earliest after HistoryFloor preserves earliest minus one day", func(t *testing.T) {
		earliest := time.Date(2026, 3, 10, 12, 30, 0, 0, time.UTC)
		got := boundedHistoryFloor(false, &earliest)
		require.NotNil(t, got)
		require.True(t, got.Equal(earliest.Add(-historyDay)))
	})

	t.Run("earliest near or before HistoryFloor clamps at HistoryFloor", func(t *testing.T) {
		nearFloor := reconcile.HistoryFloor.Add(6 * time.Hour)
		got := boundedHistoryFloor(false, &nearFloor)
		require.NotNil(t, got)
		require.True(t, got.Equal(reconcile.HistoryFloor))

		beforeFloor := time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)
		got = boundedHistoryFloor(false, &beforeFloor)
		require.NotNil(t, got)
		require.True(t, got.Equal(reconcile.HistoryFloor))
	})
}

func TestStepHistoryCapsAtHistoryFloorWithUnknownStart(t *testing.T) {
	mst := time.FixedZone("MST", -7*60*60)
	var mu sync.Mutex
	var requestedStarts []time.Time

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		startAt, err := time.ParseInLocation("20060102150405", r.PostForm.Get("startTime"), mst)
		require.NoError(t, err)
		mu.Lock()
		requestedStarts = append(requestedStarts, startAt.UTC())
		mu.Unlock()
		// Always return a row so HistoryQuiet never stops the walk; only
		// reconcile.HistoryFloor can bound it.
		_, _ = io.WriteString(w, `"REBILL","999999","0001","0123","2006-09-14","0425","10.00"`+"\n")
	}))
	t.Cleanup(server.Close)

	dl := ccbillint.NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
		ClientAccnum:     "999999",
		Subaccounts:      []string{"0001"},
		DatalinkUsername: "history-user",
		DatalinkPassword: "p",
		Environment:      billing.EnvironmentSandbox,
	})
	dl.BaseURL = server.URL

	startCursor := reconcile.HistoryFloor.Add(36 * time.Hour)
	store := &stubHistoryStore{
		unknownStart: true,
		marks: map[string]time.Time{
			reconcile.HistoryCursor: startCursor,
			reconcile.HistoryRows:   startCursor,
		},
	}

	wait, err := stepHistory(t.Context(), store, dl, startCursor)
	require.NoError(t, err)
	require.Zero(t, wait, "stepHistory must finish once cursor reaches reconcile.HistoryFloor")
	require.True(t, store.marks[reconcile.HistoryCursor].Equal(reconcile.HistoryFloor))
	require.Len(t, requestedStarts, 2)
	for _, ts := range requestedStarts {
		require.False(t, ts.Before(reconcile.HistoryFloor), "requested start %s must never precede HistoryFloor %s", ts, reconcile.HistoryFloor)
	}
	require.True(t, requestedStarts[0].Equal(reconcile.HistoryFloor.Add(12*time.Hour)))
	require.True(t, requestedStarts[1].Equal(reconcile.HistoryFloor))
}

func TestStepHistoryStopsAtEarliestStartAfterHistoryFloor(t *testing.T) {
	mst := time.FixedZone("MST", -7*60*60)
	var requestedStarts []time.Time

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		startAt, err := time.ParseInLocation("20060102150405", r.PostForm.Get("startTime"), mst)
		require.NoError(t, err)
		requestedStarts = append(requestedStarts, startAt.UTC())
		_, _ = io.WriteString(w, `"REBILL","999999","0001","0123","2026-01-10","0425","10.00"`+"\n")
	}))
	t.Cleanup(server.Close)

	dl := ccbillint.NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
		ClientAccnum:     "999999",
		Subaccounts:      []string{"0001"},
		DatalinkUsername: "history-user-2",
		DatalinkPassword: "p",
		Environment:      billing.EnvironmentSandbox,
	})
	dl.BaseURL = server.URL

	earliest := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 1, 12, 0, 0, 0, 0, time.UTC)
	store := &stubHistoryStore{
		unknownStart: false,
		earliest:     &earliest,
		marks:        map[string]time.Time{},
	}

	wait, err := stepHistory(t.Context(), store, dl, now)
	require.NoError(t, err)
	require.Zero(t, wait)
	wantFloor := earliest.Add(-historyDay)
	require.True(t, store.marks[reconcile.HistoryCursor].Equal(wantFloor))
	require.Len(t, requestedStarts, 3)
	require.True(t, requestedStarts[len(requestedStarts)-1].Equal(wantFloor))
}

func TestStepHistorySpendsSlot1OnActiveMembersThenWalksHistory(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	mock := ccbillmock.New()
	t.Cleanup(mock.Close)
	mock.SetClock(clock)

	rebillDate := now.Add(20 * 24 * time.Hour)
	mock.AddMember(ccbillmock.Member{
		SubscriptionID: "0123456789000000001",
		Subaccount:     "0001",
		Username:       "alice",
		Email:          "alice@example.test",
		Signup:         now.Add(-40 * 24 * time.Hour),
		Rebill:         &rebillDate,
	})
	mock.AddRebill(ccbillmock.Rebill{
		SubscriptionID: "0123456789000000001",
		TransactionID:  "090001",
		At:             now.Add(-6 * time.Hour),
		Amount:         "23.00",
	})

	dl := ccbillint.NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
		ClientAccnum:     "945280",
		Subaccounts:      []string{"0001"},
		DatalinkUsername: "u",
		DatalinkPassword: "p",
		Environment:      billing.EnvironmentLive,
	})
	dl.BaseURL = mock.URL()
	dl.Pacing = ccbillint.Pacing{
		Slots: abusestate.New(slog.New(slog.DiscardHandler), nil),
		Now:   clock,
	}

	earliest := now.Add(-2 * 24 * time.Hour)
	store := &stubHistoryStore{
		wantActiveMembers: true,
		earliest:          &earliest,
		marks:             map[string]time.Time{},
	}

	// Slot #1: spends the hourly slot on ACTIVEMEMBERS and returns DataLinkInterval.
	wait, err := stepHistory(t.Context(), store, dl, now)
	require.NoError(t, err)
	require.Equal(t, ccbillint.DataLinkInterval, wait)
	require.NotNil(t, store.rosterMark)
	require.True(t, store.rosterMark.Equal(now))
	require.Len(t, store.appliedMembers, 1)
	require.Equal(t, "0123456789000000001", store.appliedMembers[0].SubscriptionID)

	reqs := mock.Requests()
	require.Len(t, reqs, 1)
	require.Equal(t, "ACTIVEMEMBERS", reqs[0].Types)

	// Calling again before the hourly slot reopens respects PacedError cleanly.
	wait, err = stepHistory(t.Context(), store, dl, now.Add(10*time.Minute))
	require.NoError(t, err)
	require.Positive(t, wait)
	require.Len(t, mock.Requests(), 1, "paced call must not hit CCBill within the hour")

	// Slot #2 (after 1h): skips ACTIVEMEMBERS and runs the first 24h backward transaction walk.
	now = now.Add(ccbillint.DataLinkInterval)
	wait, err = stepHistory(t.Context(), store, dl, now)
	require.NoError(t, err)
	require.Equal(t, ccbillint.DataLinkInterval, wait)

	reqs = mock.Requests()
	require.Len(t, reqs, 2)
	require.Equal(t, "ACTIVEMEMBERS", reqs[0].Types)
	require.Equal(t, "NEW,REBILL,CANCELLATION,EXPIRE,REFUND,CHARGEBACK", reqs[1].Types)
	require.Empty(t, mock.Unexpected())
}

func TestStepHistoryActiveMembersRespectsPacedErrorWithoutSettingRosterMark(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	mock := ccbillmock.New()
	t.Cleanup(mock.Close)
	mock.SetClock(clock)

	slots := abusestate.New(slog.New(slog.DiscardHandler), nil)
	dl := ccbillint.NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
		ClientAccnum:     "945280",
		Subaccounts:      []string{"0001"},
		DatalinkUsername: "u",
		DatalinkPassword: "p",
		Environment:      billing.EnvironmentLive,
	})
	dl.BaseURL = mock.URL()
	dl.Pacing = ccbillint.Pacing{Slots: slots, Now: clock}

	// Pre-consume the hourly slot so ACTIVEMEMBERS hits a PacedError.
	_, err := dl.FetchActiveMembers(t.Context())
	require.NoError(t, err)
	require.Len(t, mock.Requests(), 1)

	store := &stubHistoryStore{
		wantActiveMembers: true,
		unknownStart:      true,
		marks:             map[string]time.Time{},
	}

	wait, err := stepHistory(t.Context(), store, dl, now.Add(5*time.Minute))
	require.NoError(t, err)
	require.Positive(t, wait)
	require.Nil(t, store.rosterMark, "paced ACTIVEMEMBERS must not stamp the roster mark")
	require.Empty(t, store.appliedMembers)
	require.Len(t, mock.Requests(), 1)
}

func TestStepHistoryDoesNotMarkAnEmptyRoster(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	mock := ccbillmock.New()
	t.Cleanup(mock.Close)
	mock.AddMember(ccbillmock.Member{SubscriptionID: "123", Subaccount: "0002", Signup: now.Add(-historyDay)})
	dl := ccbillint.NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
		ClientAccnum: "945280", Subaccounts: []string{"0001"}, Environment: billing.EnvironmentSandbox,
		DatalinkUsername: "u", DatalinkPassword: "p",
	})
	dl.BaseURL = mock.URL()
	store := &stubHistoryStore{wantActiveMembers: true, marks: map[string]time.Time{}}
	_, err := stepHistory(t.Context(), store, dl, now)
	require.NoError(t, err)
	require.Nil(t, store.rosterMark)
}

func TestActiveMembersRejectsTruncationAndConflictingRows(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	next := now.Add(5 * historyDay)
	first := ccbillint.CCBillRecord{SubscriptionID: "0123", Subaccount: "0001", StartedAt: now.Add(-20 * historyDay), NextBillingAt: &next, Status: "Y"}
	duplicate := first
	duplicate.SubscriptionID = "123"
	baseline := []gen.CountCCBillLiveSubscriptionsBySubaccountRow{{Subaccount: "0001", Members: 11}, {Subaccount: "0002", Members: 100}}
	members, conflicts := activeMemberRoster([]ccbillint.CCBillRecord{first, duplicate}, now)
	require.Len(t, members, 1)
	require.Empty(t, conflicts)
	require.False(t, plausibleActiveMembers(members, conflicts, baseline, []string{"0001"}))

	second := first
	second.SubscriptionID = "0124"
	members, conflicts = activeMemberRoster([]ccbillint.CCBillRecord{first, second}, now)
	require.True(t, plausibleActiveMembers(members, conflicts, baseline, []string{"0001"}))
	require.False(t, plausibleActiveMembers(members, conflicts, baseline, []string{"0001", "0002"}))

	duplicate.ExpiresAt = new(next.Add(-historyDay))
	members, conflicts = activeMemberRoster([]ccbillint.CCBillRecord{first, duplicate, second}, now)
	require.Contains(t, members, "124")
	require.NotContains(t, members, "123")
	require.False(t, plausibleActiveMembers(members, conflicts, nil, []string{"0001"}))
}

func TestStepHistoryRejectedRosterLeavesTheNextPacedSlotForTransactions(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	mock := ccbillmock.New()
	t.Cleanup(mock.Close)
	mock.SetClock(clock)
	logger := slog.New(slog.DiscardHandler)
	dl := ccbillint.NewDataLinkClient(logger, &billing.CCBillPSP{
		ClientAccnum: "945280", Subaccounts: []string{"0001"}, Environment: billing.EnvironmentLive,
		DatalinkUsername: "u", DatalinkPassword: "p",
	})
	dl.BaseURL = mock.URL()
	dl.Pacing = ccbillint.Pacing{Slots: abusestate.New(logger, nil), Now: clock}
	earliest := now.Add(-historyDay)
	store := &stubHistoryStore{wantActiveMembers: true, earliest: &earliest, marks: map[string]time.Time{}}

	wait, err := stepHistory(t.Context(), store, dl, now)
	require.NoError(t, err)
	require.Equal(t, ccbillint.DataLinkInterval, wait)
	require.Nil(t, store.rosterMark)

	now = now.Add(wait)
	_, err = stepHistory(t.Context(), store, dl, now)
	require.NoError(t, err)
	requests := mock.Requests()
	require.Len(t, requests, 2)
	require.Equal(t, "ACTIVEMEMBERS", requests[0].Types)
	require.Contains(t, requests[1].Types, "REBILL")
	require.Nil(t, store.rosterMark)
}
