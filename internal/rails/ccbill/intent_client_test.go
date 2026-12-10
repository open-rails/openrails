package ccbill

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
)

type stubRailConfigSource struct {
	proc *config.ResolvedPSP
}

func (s stubRailConfigSource) Armed(context.Context, string) (bool, error) { return true, nil }
func (s stubRailConfigSource) RailConfig(context.Context, string, string) (*config.ResolvedPSP, error) {
	return s.proc, nil
}
func (s stubRailConfigSource) CustodianConfig(context.Context, string, string) (*config.ResolvedCustodian, error) {
	return nil, nil
}

func TestDataLinkForMerchantWiresPacing(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	slots := abusestate.New(slog.New(slog.DiscardHandler), nil)
	pacing := ccbillint.Pacing{
		Slots: slots,
		Now:   func() time.Time { return now },
	}
	src := stubRailConfigSource{
		proc: &config.ResolvedPSP{
			Rail:        "ccbill",
			Environment: config.EnvironmentLive,
			AccountID:   "945280",
			CCBill: &billing.CCBillPSP{
				ClientAccnum:      "945280",
				Subaccounts:       []string{"0001"},
				DefaultSubaccount: "0001",
				DatalinkUsername:  "dl-user",
				DatalinkPassword:  "dl-password",
			},
		},
	}

	dl, err := dataLinkForMerchant(t.Context(), slog.New(slog.DiscardHandler), false, src, "", pacing)
	require.NoError(t, err)
	require.Equal(t, ccbillint.Slots(slots), dl.Pacing.Slots)
	require.NotNil(t, dl.Pacing.Now)
	require.True(t, dl.Pacing.Now().Equal(now))
}

func TestCCBillIntentAdaptersWirePacing(t *testing.T) {
	clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	slots := abusestate.New(slog.New(slog.DiscardHandler), nil)
	pacing := ccbillint.Pacing{
		Slots: slots,
		Now:   clock.Now,
	}
	d := &db.DB{Log: slog.New(slog.DiscardHandler)}

	cancelAdapter := NewCCBillCancelAdapter(d, nil, clock, "", pacing)
	require.Equal(t, ccbillint.Slots(slots), cancelAdapter.Pacing.Slots)
	require.NotNil(t, cancelAdapter.Pacing.Now)

	refundAdapter, ok := NewCCBillRefundAdapter(d, nil, clock, "", pacing).(*ccbillRefundAdapter)
	require.True(t, ok)
	require.Equal(t, ccbillint.Slots(slots), refundAdapter.Pacing.Slots)
	require.NotNil(t, refundAdapter.Pacing.Now)
}
