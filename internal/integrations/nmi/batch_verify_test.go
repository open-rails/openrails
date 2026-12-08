package nmi

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/nmimock"
)

func TestOrderBatchLookupAndIsolation(t *testing.T) {
	mid := uuid.New()
	psp := uuid.New()
	otherPSP := uuid.New()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	gw := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
	vault := gw.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	sale := gw.AddSale(nmimock.Sale{Vault: vault, OrderID: "ord-hit", Amount: "10.00", At: now.Add(-time.Minute)})
	client := testBulkClient(t, gw)
	client.accountMerchantID = mid
	client.accountPSPID = psp

	// Warm the batch cache with one hit and one explicitly allowed empty order.
	batch := &OrderBatch{
		MerchantID: mid,
		PSPID:      psp,
		ByOrderID: map[string][]QueryTransaction{
			"ord-hit": {{TransactionID: sale.TransactionID, OrderID: "ord-hit"}},
		},
		AllowEmpty: map[string]bool{
			"ord-empty-allowed": true,
		},
		Orders: map[string]bool{
			"ord-hit":           true,
			"ord-empty-allowed": true,
			"ord-fallback":      true,
		},
	}
	ctx := WithOrderBatch(t.Context(), batch)

	searchesBefore := len(gw.Searches())

	// 1. Positive hit is served from the batch with zero HTTP calls.
	rep, err := client.TransactionReport(ctx, QueryFilter{OrderID: "ord-hit"})
	require.NoError(t, err)
	require.Len(t, rep.Transactions, 1)
	require.Equal(t, sale.TransactionID, rep.Transactions[0].TransactionID)
	require.Equal(t, searchesBefore, len(gw.Searches()), "positive hit must not hit NMI")

	// 2. Explicitly allowed empty order returns empty with zero HTTP calls.
	rep, err = client.TransactionReport(ctx, QueryFilter{OrderID: "ord-empty-allowed"})
	require.NoError(t, err)
	require.Empty(t, rep.Transactions)
	require.Equal(t, searchesBefore, len(gw.Searches()), "allowed empty must not hit NMI")

	// 3. Unlisted order (not in AllowEmpty) falls back to live exact query.php?order_id=...
	rep, err = client.TransactionReport(ctx, QueryFilter{OrderID: "ord-fallback"})
	require.NoError(t, err)
	require.Empty(t, rep.Transactions)
	require.Equal(t, searchesBefore+1, len(gw.Searches()), "unlisted order must fall back to live query")

	// 4. Non-pure-OrderID query bypasses the batch cache.
	searchesBefore = len(gw.Searches())
	_, err = client.TransactionReport(ctx, QueryFilter{OrderID: "ord-hit", ActionType: "sale"})
	require.NoError(t, err)
	require.Equal(t, searchesBefore+1, len(gw.Searches()), "filtered query must bypass order batch cache")

	// 5. Different PSP client never reads another PSP's batch cache.
	otherClient := *client
	otherClient.accountPSPID = otherPSP
	searchesBefore = len(gw.Searches())
	_, err = otherClient.TransactionReport(ctx, QueryFilter{OrderID: "ord-hit"})
	require.NoError(t, err)
	require.Equal(t, searchesBefore+1, len(gw.Searches()), "other PSP must never read foreign batch cache")

	// 6. Batch error propagates to batch orders without issuing per-order HTTP calls.
	wantErr := errors.New("nmi query unavailable")
	errBatch := &OrderBatch{
		MerchantID: mid,
		PSPID:      psp,
		Orders:     map[string]bool{"ord-err": true},
		Err:        wantErr,
	}
	searchesBefore = len(gw.Searches())
	_, err = client.TransactionReport(WithOrderBatch(t.Context(), errBatch), QueryFilter{OrderID: "ord-err"})
	require.ErrorIs(t, err, wantErr)
	require.Equal(t, searchesBefore, len(gw.Searches()), "batch error must not fall back to per-order HTTP calls")
}
