package ccbill

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/config"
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

	client := NewDataLinkClient(slog.New(slog.DiscardHandler), &config.CCBillConfig{
		ClientAccNum:         "945280",
		ClientSubAcc:         "0002",
		DataLinkUsername:     "all-user",
		DataLinkPassword:     "secret",
		DataLinkAccountLevel: true,
		Sandbox:              true,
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
