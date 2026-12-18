package checkout

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/psphealth"
	"github.com/stretchr/testify/require"
)

func TestFilterFallbackOptions(t *testing.T) {
	stripeID := uuid.New()
	mobiusID := uuid.New()
	ccbillID := uuid.New()
	solanaID := uuid.New()

	keyOf := map[uuid.UUID]string{
		stripeID: "stripe",
		mobiusID: "mobius",
		ccbillID: "ccbill",
		solanaID: "solana",
	}

	shown := map[billing.PSPID]bool{
		billing.PSPID(stripeID): true,
		billing.PSPID(mobiusID): true,
		billing.PSPID(ccbillID): true,
		billing.PSPID(solanaID): true,
	}

	rules := map[string]billing.CheckoutFallback{
		"ccbill": {For: []string{"stripe"}, AfterFailures: 2},
	}

	opt := func(id uuid.UUID, rail billing.Rail, failed int) billing.PaymentOption {
		return billing.PaymentOption{
			PSPID:          billing.PSPID(id),
			Rail:           rail,
			Accepts:        []string{"new_card"},
			FailedAttempts: failed,
		}
	}

	t.Run("no rules leaves options unchanged", func(t *testing.T) {
		in := []billing.PaymentOption{
			opt(stripeID, billing.RailStripe, 0),
			opt(ccbillID, billing.RailCCBill, 0),
		}
		got := FilterFallbackOptions(nil, in, keyOf, shown)
		require.Equal(t, in, got)
	})

	t.Run("primary healthy hides fallback and keeps unrelated options", func(t *testing.T) {
		in := []billing.PaymentOption{
			opt(stripeID, billing.RailStripe, 0),
			opt(ccbillID, billing.RailCCBill, 0),
			opt(solanaID, billing.RailSolana, 0),
		}
		got := FilterFallbackOptions(rules, in, keyOf, shown)
		require.Len(t, got, 2)
		require.Equal(t, billing.PSPID(stripeID), got[0].PSPID)
		require.False(t, got[0].Fallback)
		require.Equal(t, billing.PSPID(solanaID), got[1].PSPID)
		require.False(t, got[1].Fallback)
	})

	t.Run("primary below threshold hides fallback", func(t *testing.T) {
		in := []billing.PaymentOption{
			opt(stripeID, billing.RailStripe, 1),
			opt(ccbillID, billing.RailCCBill, 0),
		}
		got := FilterFallbackOptions(rules, in, keyOf, shown)
		require.Len(t, got, 1)
		require.Equal(t, billing.PSPID(stripeID), got[0].PSPID)
		require.Equal(t, 1, got[0].FailedAttempts)
	})

	t.Run("primary at threshold reveals fallback marked as fallback", func(t *testing.T) {
		in := []billing.PaymentOption{
			opt(stripeID, billing.RailStripe, 2),
			opt(ccbillID, billing.RailCCBill, 0),
		}
		got := FilterFallbackOptions(rules, in, keyOf, shown)
		require.Len(t, got, 2)
		require.Equal(t, billing.PSPID(stripeID), got[0].PSPID)
		require.False(t, got[0].Fallback)
		require.Equal(t, billing.PSPID(ccbillID), got[1].PSPID)
		require.True(t, got[1].Fallback)
	})

	t.Run("primary above threshold reveals fallback", func(t *testing.T) {
		in := []billing.PaymentOption{
			opt(stripeID, billing.RailStripe, 5),
			opt(ccbillID, billing.RailCCBill, 0),
		}
		got := FilterFallbackOptions(rules, in, keyOf, shown)
		require.Len(t, got, 2)
		require.Equal(t, billing.PSPID(ccbillID), got[1].PSPID)
		require.True(t, got[1].Fallback)
	})

	t.Run("primary held or unavailable reveals fallback immediately", func(t *testing.T) {
		in := []billing.PaymentOption{
			opt(ccbillID, billing.RailCCBill, 0),
			opt(solanaID, billing.RailSolana, 0),
		}
		got := FilterFallbackOptions(rules, in, keyOf, shown)
		require.Len(t, got, 2)
		require.Equal(t, billing.PSPID(ccbillID), got[0].PSPID)
		require.True(t, got[0].Fallback)
		require.Equal(t, billing.PSPID(solanaID), got[1].PSPID)
		require.False(t, got[1].Fallback)
	})

	t.Run("a primary no browser can show reveals fallback", func(t *testing.T) {
		in := []billing.PaymentOption{
			opt(stripeID, billing.RailStripe, 0),
			opt(ccbillID, billing.RailCCBill, 0),
		}
		withheld := map[billing.PSPID]bool{billing.PSPID(stripeID): false, billing.PSPID(ccbillID): true}
		got := FilterFallbackOptions(rules, in, keyOf, withheld)
		require.Len(t, got, 2)
		require.Equal(t, billing.PSPID(ccbillID), got[1].PSPID)
		require.True(t, got[1].Fallback)
	})

	t.Run("multiple primaries sum failed attempts across offered primaries", func(t *testing.T) {
		multi := map[string]billing.CheckoutFallback{
			"CCBill": {For: []string{"Stripe", "Mobius"}, AfterFailures: 2},
		}
		// 1 failure on stripe, 0 on mobius -> total 1 < 2 -> hidden.
		below := []billing.PaymentOption{
			opt(stripeID, billing.RailStripe, 1),
			opt(mobiusID, billing.RailNMI, 0),
			opt(ccbillID, billing.RailCCBill, 0),
		}
		gotBelow := FilterFallbackOptions(multi, below, keyOf, shown)
		require.Len(t, gotBelow, 2)

		// 1 failure on stripe, 1 on mobius -> total 2 >= 2 -> revealed.
		at := []billing.PaymentOption{
			opt(stripeID, billing.RailStripe, 1),
			opt(mobiusID, billing.RailNMI, 1),
			opt(ccbillID, billing.RailCCBill, 0),
		}
		gotAt := FilterFallbackOptions(multi, at, keyOf, shown)
		require.Len(t, gotAt, 3)
		require.Equal(t, billing.PSPID(ccbillID), gotAt[2].PSPID)
		require.True(t, gotAt[2].Fallback)
	})
}

func TestRecoveryProbeTimeoutLeavesTimeToRecordFailure(t *testing.T) {
	const lease = 100 * time.Millisecond
	clock := clockwork.NewFakeClock()
	b := psphealth.NewBreaker(psphealth.WithClock(clock), psphealth.WithProbeTimeout(lease))
	cfg := psphealth.DefaultBreakerConfig()
	merchant, psp := uuid.New(), uuid.New()
	b.RecordFailure(t.Context(), merchant, psp, cfg, 0, true)

	deadline := b.ProbeDispatchDeadline()
	ok, _, token := b.AllowDispatch(t.Context(), merchant, psp, cfg, true)
	require.True(t, ok)
	ctx := context.WithValue(t.Context(), breakerProbeKey{}, dispatchProbe{token, deadline, cfg})
	providerCtx, cancel := breakerProviderContext(ctx)
	defer cancel()
	<-providerCtx.Done()
	require.ErrorIs(t, providerCtx.Err(), context.DeadlineExceeded)
	require.NoError(t, ctx.Err())
	clock.Advance(lease / 2)

	recordBreakerFailure(ctx, b, nil, merchant, psp, token, false)
	got := b.Status(ctx, merchant, psp)
	require.Equal(t, psphealth.StateOpen, got.State)
	require.Equal(t, 2, got.ConsecutiveOpens)
}
