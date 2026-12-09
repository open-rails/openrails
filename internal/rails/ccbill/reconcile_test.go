package ccbill

import (
	"context"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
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
