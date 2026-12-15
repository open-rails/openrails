package ccbill

import (
	"testing"

	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/stretchr/testify/require"
)

func TestCCBillReversalObservationIdentity(t *testing.T) {
	row := ccbill.DataLinkExportRow{TransactionType: ccbill.DataLinkTxnRefund,
		Fields: []string{"REFUND", "999999", "0001", "0123", "2026-12-12 05:00:00", "4.00"}}
	feed, ok := dataLinkReversal(row)
	require.True(t, ok)
	notice := ccbillNoticeReversal(payments.ReversalRefund, "0001", "123", "2026-12-12T06:00:00+01:00", "USD", 4_000_000, 400)
	require.True(t, feed.hasDataLinkIdentity())
	require.Equal(t, feed.receiptID(), notice.receiptID())
	other := notice
	other.subaccount = "0002"
	require.NotEqual(t, notice.receiptID(), other.receiptID())
	other = notice
	other.at = other.at.AddDate(0, 0, 1)
	require.NotEqual(t, notice.receiptID(), other.receiptID())
	other = notice
	other.currency = "EUR"
	require.False(t, other.hasDataLinkIdentity())
	row.Fields[4] = "2026-12-12"
	dated, ok := dataLinkReversal(row)
	require.True(t, ok)
	require.False(t, dated.hasDataLinkIdentity(), "a date does not identify the notice's event time")
}
