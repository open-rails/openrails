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
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/reconcile"
)

type stubHistoryStore struct {
	marks        map[string]time.Time
	unknownStart bool
	earliest     *time.Time
}

func (s *stubHistoryStore) refreshWatermark(context.Context) (time.Time, bool, error) {
	return time.Time{}, false, nil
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
