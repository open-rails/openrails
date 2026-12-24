package ccbill

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/reconcile"
)

func TestArmPullWireClientTypeCheck(t *testing.T) {
	rail := New(Deps{Log: slog.Default()})
	mid := billing.MerchantID(uuid.New())
	scope := merchants.PSPScope{
		ID:          uuid.New(),
		Rail:        "ccbill",
		Environment: "sandbox",
		AccountID:   "999999",
		Settings:    map[string]any{"subaccounts": []string{"0000"}, "default_subaccount": "0000"},
	}
	baseOpts := func(wire any) reconcile.ArmOptions {
		return reconcile.ArmOptions{
			Log: slog.Default(),
			RequireSecret: func(_ context.Context, key string) (string, bool) {
				return "secret-" + key, true
			},
			WireClient: wire,
		}
	}

	t.Run("accepts valid callback", func(t *testing.T) {
		called := false
		armed := rail.ArmPull(t.Context(), mid, scope, baseOpts(func(dl *ccbillint.DataLinkClient) {
			called = true
			require.NotNil(t, dl)
		}))
		require.True(t, called)
		require.NotNil(t, armed.Fetcher)
		require.NotNil(t, armed.Prober)
	})

	t.Run("accepts nil and typed-nil callback", func(t *testing.T) {
		require.NotNil(t, rail.ArmPull(t.Context(), mid, scope, baseOpts(nil)).Fetcher)
		var typedNil func(*ccbillint.DataLinkClient)
		require.NotNil(t, rail.ArmPull(t.Context(), mid, scope, baseOpts(typedNil)).Fetcher)
	})

	t.Run("panics on wrong WireClient type", func(t *testing.T) {
		require.PanicsWithValue(t,
			"ccbill: ArmPull WireClient has type string, want func(*ccbill.DataLinkClient)",
			func() {
				rail.ArmPull(t.Context(), mid, scope, baseOpts("not-a-callback"))
			},
		)
	})
}

func TestRemoteTransactionKeepsAccountingCurrency(t *testing.T) {
	row := ccbillint.DataLinkExportRow{
		TransactionType: ccbillint.DataLinkTxnRebill,
		Fields:          []string{"REBILL", "999999", "0001", "0123", "2026-11-28", "0425", "10.00"},
	}
	rebill := RemoteTransaction(row)
	require.Equal(t, "425", rebill.TransactionID)
	require.Equal(t, "0123", rebill.SubscriptionID)
	require.Equal(t, "10.00", rebill.Amount)
	require.Equal(t, "USD", rebill.AccountingCurrency)
}

func TestDecideEnd(t *testing.T) {
	day := func(d int) *time.Time { at := time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC); return &at }
	paidEnd := time.Date(2026, 12, 20, 23, 59, 59, 0, time.UTC)
	noon := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		facts     endFacts
		reason    models.EndReason
		immediate bool
		paid      *time.Time
	}{
		{"cancel dated inside the paid time is the member's", endFacts{CanceledOn: day(10), PaidThrough: &paidEnd}, models.EndReasonUser, false, &paidEnd},
		{"cancel on the paid-through day is unknown", endFacts{CanceledOn: &noon, PaidThrough: &paidEnd}, models.EndReasonUnknown, false, &paidEnd},
		{"cancel with no paid time known is unknown", endFacts{CanceledOn: day(10)}, models.EndReasonUnknown, false, nil},
		{"ccbill's expiry wins over the local paid-through", endFacts{CanceledOn: day(10), ExpiresOn: day(5), PaidThrough: &paidEnd}, models.EndReasonUnknown, false, day(5)},
		{"stated failed rebill ends now", endFacts{CanceledOn: day(10), FailedRebill: true, PaidThrough: &paidEnd}, models.EndReasonDunningExhausted, true, &paidEnd},
		{"stated failed rebill on an expiry ends at the period end", endFacts{Ended: true, FailedRebill: true, PaidThrough: &paidEnd}, models.EndReasonDunningExhausted, false, &paidEnd},
		{"expiry names no cause", endFacts{Ended: true, PaidThrough: &paidEnd}, models.EndReasonUnknown, false, &paidEnd},
		{"status read of 1 is the member's", endFacts{PaidTimeLeft: true}, models.EndReasonUser, false, nil},
		{"refund or void returns the paid time", endFacts{Ended: true, CanceledOn: day(10), ExpiresOn: day(20), Reversed: true}, models.EndReasonUnknown, false, day(20)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			end := decideEnd(c.facts)
			require.Equal(t, c.reason, end.Reason)
			require.Equal(t, c.immediate, end.Immediate)
			requireSameInstant(t, c.paid, end.PaidThrough)
			requireSameInstant(t, c.facts.CanceledOn, end.CanceledAt)
		})
	}
}

func requireSameInstant(t *testing.T, want, got *time.Time) {
	t.Helper()
	if want == nil {
		require.Nil(t, got)
		return
	}
	require.NotNil(t, got)
	require.True(t, want.Equal(*got), "want %s, got %s", want, got)
}
