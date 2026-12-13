package ccbill

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

func TestActiveMembersReadsDocumentedAndCompactProjections(t *testing.T) {
	full := []string{
		"ACTIVEMEMBERS", "999999", "0001", "0123", "20260105103000", "Fixture", "Member", "member",
		"private fixture field", "private fixture address", "Town", "AZ", "85001", "US",
		"member@example.test", "", "Y", "2.95", "2", "23.00", "30", "Y", "2026-02-06", "VISA", "RECURRING", "", "2026-03-08", "",
	}
	compact := []string{"ACTIVEMEMBERS", "999999", "0001", "0123", "20260105103000", "member", "member@example.test", "Y", "2026-02-06", "2026-03-08"}
	client := &DataLinkClient{Log: slog.Default()}
	read := func(t *testing.T, row []string) ([]CCBillRecord, error) {
		t.Helper()
		var body bytes.Buffer
		writer := csv.NewWriter(&body)
		require.NoError(t, writer.Write(row))
		writer.Flush()
		return client.ProcessCSVData(t.Context(), body.String())
	}
	for name, row := range map[string][]string{"documented": full, "compact": compact} {
		t.Run(name, func(t *testing.T) {
			records, err := read(t, row)
			require.NoError(t, err)
			require.Len(t, records, 1)
			m := records[0]
			require.Equal(t, "member", m.Username)
			require.Equal(t, "member@example.test", m.Email)
			require.True(t, IsDataLinkActiveStatus(m.Status))
			require.WithinDuration(t, time.Date(2026, 1, 5, 10, 30, 0, 0, time.UTC), m.StartedAt, 0)
			require.WithinDuration(t, time.Date(2026, 2, 6, 0, 0, 0, 0, time.UTC), *m.NextBillingAt, 0)
			require.WithinDuration(t, time.Date(2026, 3, 8, 0, 0, 0, 0, time.UTC), *m.ExpiresAt, 0)
			evidence, err := json.Marshal(m)
			require.NoError(t, err)
			if name == "documented" {
				require.Equal(t, "23.00", m.RecurringAmount)
				require.Equal(t, 30, m.RecurringPeriodDays)
				require.Equal(t, "VISA", m.CardType)
				require.JSONEq(t, `{"subscription_id":"0123","subaccount":"0001","status":"Y","started_at":"2026-01-05T10:30:00Z","next_billing_at":"2026-02-06T00:00:00Z","expires_at":"2026-03-08T00:00:00Z","recurring_amount":"23.00","recurring_period_days":30,"card_type":"VISA"}`, string(evidence))
			} else {
				require.Empty(t, m.RecurringAmount)
				require.Zero(t, m.RecurringPeriodDays)
				require.Empty(t, m.CardType)
				require.JSONEq(t, `{"subscription_id":"0123","subaccount":"0001","status":"Y","started_at":"2026-01-05T10:30:00Z","next_billing_at":"2026-02-06T00:00:00Z","expires_at":"2026-03-08T00:00:00Z"}`, string(evidence))
			}
		})
	}
	t.Run("unknown projection", func(t *testing.T) {
		got, err := read(t, full[:len(full)-1])
		require.Error(t, err)
		require.Empty(t, got)
	})
	t.Run("invalid compact date", func(t *testing.T) {
		compact[8] = "unknown date"
		got, err := read(t, compact)
		require.Error(t, err)
		require.Empty(t, got)
	})
}

func TestFetchActiveMembersAccountLevelOmitsSubaccAndFilters(t *testing.T) {
	csvBody := strings.Join([]string{
		`"ACTIVEMEMBERS","945280","0001","sub_1","20260105103000","u1","u1@example.test","Y","2026-02-06","2026-03-08"`,
		`"ACTIVEMEMBERS","945280","0002","sub_2","20260105103000","u2","u2@example.test","Y","2026-02-06","2026-03-08"`,
	}, "\n") + "\n"

	var gotForm url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/data/main.cgi", r.URL.Path)
		require.NoError(t, r.ParseForm())
		gotForm = r.PostForm
		_, _ = io.WriteString(w, csvBody)
	}))
	t.Cleanup(server.Close)

	client := NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
		ClientAccnum:     "945280",
		Subaccounts:      []string{"0001"},
		DatalinkUsername: "all-user",
		DatalinkPassword: "secret",
		Environment:      billing.EnvironmentSandbox,
	})
	client.BaseURL = server.URL
	client.LoopbackFixture = true

	records, err := client.FetchActiveMembers(t.Context())
	require.NoError(t, err)
	require.False(t, gotForm.Has("clientSubacc"), "account-level export must omit clientSubacc")
	require.Equal(t, "945280", gotForm.Get("clientAccnum"))
	require.Len(t, records, 1)
	require.Equal(t, "sub_1", records[0].SubscriptionID)
	require.Equal(t, "0001", records[0].Subaccount)
}
