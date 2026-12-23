package ccbill

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/pspimport"
)

func TestCCBillSignupStaging(t *testing.T) {
	const subRef = "0123"
	rec := ccbillSignup(ccbillint.DataLinkExportRow{
		TransactionType: ccbillint.DataLinkTxnNew,
		Fields:          []string{"NEW", "999999", "0001", subRef, "20260929120000", "", "", "member", "", "", "", "", "", "", "member@example.test", "", "Y", "10.00", "30", "10.00", "30"},
	})
	require.Equal(t, billing.PSPImportSubscription, rec.Kind)
	require.Equal(t, subRef, rec.Ref)
	require.True(t, rec.Merge)
	require.Equal(t, []string{"member"}, rec.Facts[pspimport.FactUsername])
	require.Equal(t, []string{"member@example.test"}, rec.Facts[pspimport.FactEmail])

	raw, err := json.Marshal(rec.Data)
	require.NoError(t, err)
	var data pspimport.SubscriptionData
	require.NoError(t, json.Unmarshal(raw, &data))
	require.NotNil(t, data.Stated)
	require.Equal(t, "10.00", data.Stated.Decimal)
	require.Equal(t, 720, data.Stated.IntervalHours)
}

func TestCCBillHistoryWindowIsOneDay(t *testing.T) {
	src := &importSource{}
	require.Equal(t, 24*time.Hour, src.HistoryWindow())
}

func TestCCBillRosterPaidThrough(t *testing.T) {
	day := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 23, 23, 59, 59, 0, time.UTC)
	at := day.Add(12 * time.Hour)
	for _, tc := range []struct {
		name   string
		record ccbillint.CCBillRecord
		want   time.Time
	}{
		{"rebill date", ccbillint.CCBillRecord{NextBillingAt: &day}, end},
		{"expiry date", ccbillint.CCBillRecord{ExpiresAt: &day}, end},
		{"rebill timestamp", ccbillint.CCBillRecord{NextBillingAt: &at}, at},
		{"expiry timestamp", ccbillint.CCBillRecord{ExpiresAt: &at}, at},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := RemoteSubscription(tc.record).NextBillingAt
			require.NotNil(t, got)
			require.WithinDuration(t, tc.want, *got, 0)
		})
	}
}
