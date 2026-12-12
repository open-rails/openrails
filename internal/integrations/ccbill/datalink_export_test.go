package ccbill

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-rails/openrails/billing"
)

func TestDataLinkWindowsAreADayAtMostAndContiguous(t *testing.T) {
	start := time.Date(2026, 11, 1, 6, 30, 0, 500_000_000, time.UTC)
	end := start.Add(50 * time.Hour)
	got := dataLinkWindows(start, end)
	want := [][2]time.Time{
		{start.Truncate(time.Second), start.Truncate(time.Second).Add(24*time.Hour - time.Second)},
		{start.Truncate(time.Second).Add(24 * time.Hour), start.Truncate(time.Second).Add(48*time.Hour - time.Second)},
		{start.Truncate(time.Second).Add(48 * time.Hour), end.Truncate(time.Second).Add(-time.Second)},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d windows, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if !got[i][0].Equal(want[i][0]) || !got[i][1].Equal(want[i][1]) {
			t.Errorf("window %d = %v, want %v", i, got[i], want[i])
		}
	}
	if w := dataLinkWindows(start, start.Add(time.Minute)); len(w) != 1 || w[0][1].Sub(w[0][0]) != time.Minute-time.Second {
		t.Errorf("a minute: %v", w)
	}
	if w := dataLinkWindows(start, start); len(w) != 0 {
		t.Errorf("an empty range asks nothing: %v", w)
	}
}

func TestDataLinkExportRowsReadTheGuidesDefaultColumns(t *testing.T) {
	signup := DataLinkExportRow{TransactionType: DataLinkTxnNew, Fields: []string{"NEW", "999999", "0000", "0123", "20240105103000", "Ann", "Lee", "ann", "pw",
		"1 Main", "Town", "AZ", "85001", "US", "ann@example.com", "", "ACTIVE", "2.95", "2", "23.00", "30", "Y", "VISA", "", ""}}
	got, ok := signup.Signup()
	want := Signup{Username: "ann", Email: "ann@example.com", InitialAmount: "2.95", InitialDays: 2, RecurringAmount: "23.00", RecurringDays: 30}
	if !ok || got != want || signup.SubscriptionID() != "0123" || signup.Timestamp() != "20240105103000" {
		t.Fatalf("NEW row read as %+v (%v)", got, ok)
	}
	expire := DataLinkExportRow{TransactionType: DataLinkTxnExpire, Fields: []string{"EXPIRE", "999999", "0000", "0123", "2024-04-05", "2024-03-20", "N"}}
	if expire.ExpireDate() != "2024-04-05" || expire.CancelDate() != "2024-03-20" {
		t.Fatalf("EXPIRE row read expire %q cancel %q", expire.ExpireDate(), expire.CancelDate())
	}
	if _, ok := expire.Signup(); ok {
		t.Fatal("an EXPIRE row is no signup")
	}
}

func TestFetchTransactionExportAccountLevelOmitsSubaccAndFilters(t *testing.T) {
	csvBody := strings.Join([]string{
		`"REBILL","945280","0001","sub_1","2026-11-28 00:00:00","tx_1","10.00"`,
		`"REBILL","945280","0002","sub_2","2026-11-28 00:00:00","tx_2","20.00"`,
	}, "\n") + "\n"

	var gotForm url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/data/main.cgi" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_ = r.ParseForm()
		gotForm = r.PostForm
		_, _ = io.WriteString(w, csvBody)
	}))
	t.Cleanup(server.Close)

	client := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
		ClientAccnum:     "945280",
		Subaccounts:      []string{"0002"},
		DatalinkUsername: "all-user",
		DatalinkPassword: "secret",
		Environment:      billing.EnvironmentSandbox,
	})
	client.BaseURL = server.URL
	client.LoopbackFixture = true

	start := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	rows, err := client.FetchTransactionExport(t.Context(), start, start.Add(time.Hour), []DataLinkTxnType{DataLinkTxnRebill})
	if err != nil {
		t.Fatalf("FetchTransactionExport: %v", err)
	}
	if gotForm.Has("clientSubacc") {
		t.Fatalf("account-level export unexpectedly sent clientSubacc=%q", gotForm.Get("clientSubacc"))
	}
	if len(rows) != 1 || rows[0].SubscriptionID() != "sub_2" || rows[0].Subaccount() != "0002" {
		t.Fatalf("got rows %+v, want only sub_2 on subaccount 0002", rows)
	}
}

func TestFetchTransactionExportRetriesWithoutCancellationOnLivePacedClient(t *testing.T) {
	csvBody := strings.Join([]string{
		`"REBILL","945280","0001","sub_1","2026-11-28 00:00:00","tx_1","10.00"`,
		`"EXPIRE","945280","0001","sub_2","2026-11-28","2026-11-15","N"`,
	}, "\n") + "\n"

	var mu sync.Mutex
	type recordedReq struct {
		accnum string
		types  string
		start  string
		end    string
	}
	var reqs []recordedReq
	var acceptCancellation atomic.Bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		rec := recordedReq{
			accnum: r.PostForm.Get("clientAccnum"),
			types:  r.PostForm.Get("transactionTypes"),
			start:  r.PostForm.Get("startTime"),
			end:    r.PostForm.Get("endTime"),
		}
		mu.Lock()
		reqs = append(reqs, rec)
		mu.Unlock()

		if !acceptCancellation.Load() && strings.Contains(rec.types, string(DataLinkTxnCancellation)) {
			_, _ = io.WriteString(w, "Error: Invalid or no transaction type(s).1781")
			return
		}
		_, _ = io.WriteString(w, csvBody)
	}))
	t.Cleanup(server.Close)

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	sharedSlots := &memorySlots{next: map[string]time.Time{}}
	var logBuf bytes.Buffer

	newLiveClient := func(accnum string) *DataLinkClient {
		c := NewDataLinkClient(slog.New(slog.NewTextHandler(&logBuf, nil)), &billing.CCBillPSP{
			ClientAccnum:     accnum,
			Subaccounts:      []string{"0001"},
			DatalinkUsername: "all-user",
			DatalinkPassword: "secret",
			Environment:      billing.EnvironmentLive,
		})
		c.BaseURL = server.URL
		c.LoopbackFixture = true
		c.Pacing = Pacing{Slots: sharedSlots, Now: clock}
		return c
	}

	c := newLiveClient("945280")
	if !c.Paced() {
		t.Fatal("expected live client to be paced")
	}

	start := now.Add(-time.Hour)
	rows, err := c.FetchTransactionExport(t.Context(), start, now, AllDataLinkTxnTypes)
	if err != nil {
		t.Fatalf("first FetchTransactionExport failed: %v", err)
	}
	if len(rows) != 2 || rows[0].TransactionType != DataLinkTxnRebill || rows[1].TransactionType != DataLinkTxnExpire {
		t.Fatalf("unexpected rows: %+v", rows)
	}
	if rows[1].ExpireDate() != "2026-11-28" || rows[1].CancelDate() != "2026-11-15" {
		t.Fatalf("EXPIRE dates = (%q, %q)", rows[1].ExpireDate(), rows[1].CancelDate())
	}
	if !strings.Contains(logBuf.String(), "level=WARN") || !strings.Contains(logBuf.String(), "CANCELLATION") {
		t.Fatalf("expected WARN log mentioning CANCELLATION, got: %s", logBuf.String())
	}

	mu.Lock()
	if len(reqs) != 2 {
		t.Fatalf("got %d requests on initial export, want 2: %+v", len(reqs), reqs)
	}
	if reqs[0].types != "REBILL,CANCELLATION,EXPIRE,REFUND,CHARGEBACK" {
		t.Fatalf("req[0].types = %q", reqs[0].types)
	}
	if reqs[1].types != "REBILL,EXPIRE,REFUND,CHARGEBACK" {
		t.Fatalf("req[1].types = %q", reqs[1].types)
	}
	if reqs[0].start != reqs[1].start || reqs[0].end != reqs[1].end {
		t.Fatalf("retry window changed: %+v vs %+v", reqs[0], reqs[1])
	}
	mu.Unlock()

	// The hourly pacing slot is still held for the rest of the hour.
	_, err = c.FetchTransactionExport(t.Context(), start, now, AllDataLinkTxnTypes)
	if wait, paced := PacedFor(err); !paced || wait != DataLinkInterval || !errors.Is(err, ErrDataLinkPaced) {
		t.Fatalf("expected hourly pacing after initial export, got err=%v wait=%v", err, wait)
	}

	// Next hour on a fresh client sharing Pacing.Slots omits CANCELLATION up front in 1 request.
	now = now.Add(DataLinkInterval)
	rows, err = newLiveClient("945280").FetchTransactionExport(t.Context(), now.Add(-time.Hour), now, AllDataLinkTxnTypes)
	if err != nil {
		t.Fatalf("second hour FetchTransactionExport failed: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	mu.Lock()
	if len(reqs) != 3 {
		t.Fatalf("got %d total requests after second hour, want 3: %+v", len(reqs), reqs)
	}
	if reqs[2].types != "REBILL,EXPIRE,REFUND,CHARGEBACK" {
		t.Fatalf("req[2].types = %q, want CANCELLATION omitted up front", reqs[2].types)
	}
	mu.Unlock()

	// A different account on the same server is unaffected and still sends CANCELLATION first.
	acceptCancellation.Store(true)
	_, err = newLiveClient("999999").FetchTransactionExport(t.Context(), now.Add(-time.Hour), now, AllDataLinkTxnTypes)
	if err != nil {
		t.Fatalf("other account FetchTransactionExport failed: %v", err)
	}
	mu.Lock()
	if len(reqs) != 4 || reqs[3].accnum != "999999" || reqs[3].types != "REBILL,CANCELLATION,EXPIRE,REFUND,CHARGEBACK" {
		t.Fatalf("other account request = %+v", reqs[3:])
	}
	mu.Unlock()

	// After the TTL expires, the original account tries CANCELLATION again and picks it up if enabled.
	now = now.Add(dataLinkCancellationUnsupportedTTL)
	_, err = newLiveClient("945280").FetchTransactionExport(t.Context(), now.Add(-time.Hour), now, AllDataLinkTxnTypes)
	if err != nil {
		t.Fatalf("post-TTL FetchTransactionExport failed: %v", err)
	}
	mu.Lock()
	if len(reqs) != 5 || reqs[4].types != "REBILL,CANCELLATION,EXPIRE,REFUND,CHARGEBACK" {
		t.Fatalf("post-TTL request = %+v", reqs[4:])
	}
	mu.Unlock()
}

func TestFetchTransactionExportRateLimitedOnCancellationRetrySchedulesCleanly(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch calls.Add(1) {
		case 1:
			_, _ = io.WriteString(w, "Error: Invalid or no transaction type(s).1781")
		case 2:
			_, _ = io.WriteString(w, "You have requested data within the last 60 minutes")
		default:
			if strings.Contains(r.PostForm.Get("transactionTypes"), string(DataLinkTxnCancellation)) {
				t.Errorf("call %d unexpectedly still sent CANCELLATION: %q", calls.Load(), r.PostForm.Get("transactionTypes"))
			}
			_, _ = io.WriteString(w, `"REBILL","945280","0001","sub_1","2026-11-28 00:00:00","tx_1","10.00"`+"\n")
		}
	}))
	t.Cleanup(server.Close)

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	sharedSlots := &memorySlots{next: map[string]time.Time{}}
	c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
		ClientAccnum:     "945280",
		Subaccounts:      []string{"0001"},
		DatalinkUsername: "all-user",
		DatalinkPassword: "secret",
		Environment:      billing.EnvironmentLive,
	})
	c.BaseURL = server.URL
	c.LoopbackFixture = true
	c.Pacing = Pacing{Slots: sharedSlots, Now: func() time.Time { return now }}

	_, err := c.FetchTransactionExport(t.Context(), now.Add(-time.Hour), now, AllDataLinkTxnTypes)
	if wait, paced := PacedFor(err); !paced || wait != DataLinkInterval || !errors.Is(err, ErrDataLinkPaced) {
		t.Fatalf("expected PacedError when retry hits server rate limit, got err=%v wait=%v", err, wait)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}

	// One hour later, CANCELLATION is already suppressed and the export succeeds in 1 call.
	now = now.Add(DataLinkInterval)
	rows, err := c.FetchTransactionExport(t.Context(), now.Add(-time.Hour), now, AllDataLinkTxnTypes)
	if err != nil {
		t.Fatalf("next-hour export failed: %v", err)
	}
	if len(rows) != 1 || calls.Load() != 3 {
		t.Fatalf("rows=%d calls=%d, want 1 and 3", len(rows), calls.Load())
	}
}

func TestFetchTransactionExportAllTypesRejectedReturnsErrorWithoutLoop(t *testing.T) {
	for _, tc := range []struct {
		name      string
		types     []DataLinkTxnType
		wantCalls int32
	}{
		{
			name:      "only cancellation requested",
			types:     []DataLinkTxnType{DataLinkTxnCancellation},
			wantCalls: 1,
		},
		{
			name:      "server still rejects after stripping cancellation",
			types:     []DataLinkTxnType{DataLinkTxnRebill, DataLinkTxnCancellation},
			wantCalls: 2,
		},
		{
			name:      "cancellation not in request",
			types:     []DataLinkTxnType{DataLinkTxnRebill},
			wantCalls: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_, _ = io.WriteString(w, "Error: Invalid or no transaction type(s).1781")
			}))
			t.Cleanup(server.Close)

			c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
				ClientAccnum:     "945280",
				Subaccounts:      []string{"0001"},
				DatalinkUsername: "all-user",
				DatalinkPassword: "secret",
				Environment:      billing.EnvironmentLive,
			})
			c.BaseURL = server.URL
			c.LoopbackFixture = true
			c.Pacing = Pacing{Slots: &memorySlots{next: map[string]time.Time{}}}

			start := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
			_, err := c.FetchTransactionExport(t.Context(), start, start.Add(time.Hour), tc.types)
			if !errors.Is(err, ErrDataLinkInvalidTxnTypes) {
				t.Fatalf("err = %v, want ErrDataLinkInvalidTxnTypes", err)
			}
			if got := calls.Load(); got != tc.wantCalls {
				t.Fatalf("calls = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}

func TestFetchTransactionExportSendsAndParsesCancellationWhenAccepted(t *testing.T) {
	var calls atomic.Int32
	var gotTypes string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = r.ParseForm()
		gotTypes = r.PostForm.Get("transactionTypes")
		_, _ = io.WriteString(w, `"CANCELLATION","945280","0001","sub_c","2026-12-01","2026-11-28","N"`+"\n")
	}))
	t.Cleanup(server.Close)

	c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
		ClientAccnum:     "945280",
		Subaccounts:      []string{"0001"},
		DatalinkUsername: "all-user",
		DatalinkPassword: "secret",
		Environment:      billing.EnvironmentLive,
	})
	c.BaseURL = server.URL
	c.LoopbackFixture = true
	c.Pacing = Pacing{Slots: &memorySlots{next: map[string]time.Time{}}}

	start := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	rows, err := c.FetchTransactionExport(t.Context(), start, start.Add(time.Hour), AllDataLinkTxnTypes)
	if err != nil {
		t.Fatalf("FetchTransactionExport: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
	if gotTypes != "REBILL,CANCELLATION,EXPIRE,REFUND,CHARGEBACK" {
		t.Fatalf("transactionTypes = %q", gotTypes)
	}
	if len(rows) != 1 || rows[0].TransactionType != DataLinkTxnCancellation || rows[0].SubscriptionID() != "sub_c" || rows[0].ExpireDate() != "2026-12-01" || rows[0].CancelDate() != "2026-11-28" {
		t.Fatalf("unexpected CANCELLATION row: %+v", rows)
	}
}

func TestFetchTransactionExportProcessFallbackAndMultiWindowOmitsCancellation(t *testing.T) {
	var mu sync.Mutex
	var seenTypes []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		types := r.PostForm.Get("transactionTypes")
		mu.Lock()
		seenTypes = append(seenTypes, types)
		mu.Unlock()
		if strings.Contains(types, string(DataLinkTxnCancellation)) {
			_, _ = io.WriteString(w, "Error: Invalid or no transaction type(s).1781")
			return
		}
		_, _ = io.WriteString(w, `"REBILL","945280","0001","sub_1","2026-11-28 00:00:00","tx_1","10.00"`+"\n")
	}))
	t.Cleanup(server.Close)

	newSandboxClient := func() *DataLinkClient {
		c := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
			ClientAccnum:     "945280",
			Subaccounts:      []string{"0001"},
			DatalinkUsername: "all-user",
			DatalinkPassword: "secret",
			Environment:      billing.EnvironmentSandbox,
		})
		c.BaseURL = server.URL
		c.LoopbackFixture = true
		return c
	}

	// 48h range = 2 windows. Window 1 hits rejection and retries; window 2 omits CANCELLATION immediately.
	start := time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)
	rows, err := newSandboxClient().FetchTransactionExport(t.Context(), start, start.Add(48*time.Hour), AllDataLinkTxnTypes)
	if err != nil {
		t.Fatalf("first multi-window export failed: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}

	// A second client with nil Pacing.Slots shares process-level memory for the same (baseURL, clientAccnum).
	rows, err = newSandboxClient().FetchTransactionExport(t.Context(), start, start.Add(time.Hour), AllDataLinkTxnTypes)
	if err != nil {
		t.Fatalf("subsequent export failed: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}

	want := []string{
		"REBILL,CANCELLATION,EXPIRE,REFUND,CHARGEBACK",
		"REBILL,EXPIRE,REFUND,CHARGEBACK",
		"REBILL,EXPIRE,REFUND,CHARGEBACK",
		"REBILL,EXPIRE,REFUND,CHARGEBACK",
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(seenTypes, want) {
		t.Fatalf("seenTypes = %v, want %v", seenTypes, want)
	}
}
