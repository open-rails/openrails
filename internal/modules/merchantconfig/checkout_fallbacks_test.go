package merchantconfig

import (
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/stretchr/testify/require"
)

func TestNormalizeCheckoutFallbacks(t *testing.T) {
	t.Run("normalizes keys and primaries to lowercase", func(t *testing.T) {
		got, err := NormalizeCheckoutFallbacks(map[string]billing.CheckoutFallback{
			" CCBill ": {For: []string{" Stripe ", "Mobius"}, AfterFailures: 2},
		})
		require.NoError(t, err)
		require.Equal(t, map[string]billing.CheckoutFallback{
			"ccbill": {For: []string{"stripe", "mobius"}, AfterFailures: 2},
		}, got)
	})

	t.Run("empty returns nil", func(t *testing.T) {
		got, err := NormalizeCheckoutFallbacks(nil)
		require.NoError(t, err)
		require.Nil(t, got)
	})

	t.Run("rejects invalid after_failures", func(t *testing.T) {
		_, err := NormalizeCheckoutFallbacks(map[string]billing.CheckoutFallback{
			"ccbill": {For: []string{"stripe"}, AfterFailures: 0},
		})
		require.ErrorContains(t, err, "after_failures")

		_, err = NormalizeCheckoutFallbacks(map[string]billing.CheckoutFallback{
			"ccbill": {For: []string{"stripe"}, AfterFailures: 101},
		})
		require.ErrorContains(t, err, "after_failures")
	})

	t.Run("rejects empty, self-referencing, duplicate, or invalid primaries", func(t *testing.T) {
		_, err := NormalizeCheckoutFallbacks(map[string]billing.CheckoutFallback{
			"ccbill": {For: nil, AfterFailures: 2},
		})
		require.ErrorContains(t, err, ".for")

		_, err = NormalizeCheckoutFallbacks(map[string]billing.CheckoutFallback{
			"ccbill": {For: []string{"ccbill"}, AfterFailures: 2},
		})
		require.ErrorContains(t, err, "cannot name itself")

		_, err = NormalizeCheckoutFallbacks(map[string]billing.CheckoutFallback{
			"ccbill": {For: []string{"stripe", "STRIPE"}, AfterFailures: 2},
		})
		require.ErrorContains(t, err, "repeats")

		_, err = NormalizeCheckoutFallbacks(map[string]billing.CheckoutFallback{
			"ccbill": {For: []string{"bad key!"}, AfterFailures: 2},
		})
		require.ErrorContains(t, err, "invalid PSP key")
	})

	t.Run("rejects duplicate keys ignoring case and too many entries", func(t *testing.T) {
		_, err := NormalizeCheckoutFallbacks(map[string]billing.CheckoutFallback{
			"ccbill": {For: []string{"stripe"}, AfterFailures: 2},
			"CCBill": {For: []string{"mobius"}, AfterFailures: 2},
		})
		require.ErrorContains(t, err, "listed twice")

		tooMany := make(map[string]billing.CheckoutFallback, MaxCheckoutFallbacks+1)
		for i := range MaxCheckoutFallbacks + 1 {
			tooMany[string(rune('a'+i))] = billing.CheckoutFallback{For: []string{"primary"}, AfterFailures: 1}
		}
		_, err = NormalizeCheckoutFallbacks(tooMany)
		require.ErrorContains(t, err, "at most")
	})

	t.Run("rejects 2-node and 3-node fallback cycles while allowing acyclic chains", func(t *testing.T) {
		_, err := NormalizeCheckoutFallbacks(map[string]billing.CheckoutFallback{
			"ccbill": {For: []string{"stripe"}, AfterFailures: 2},
			"stripe": {For: []string{"ccbill"}, AfterFailures: 2},
		})
		require.ErrorContains(t, err, "cycle")

		_, err = NormalizeCheckoutFallbacks(map[string]billing.CheckoutFallback{
			"a": {For: []string{"b"}, AfterFailures: 1},
			"b": {For: []string{"c"}, AfterFailures: 1},
			"c": {For: []string{"a"}, AfterFailures: 1},
		})
		require.ErrorContains(t, err, "cycle")

		got, err := NormalizeCheckoutFallbacks(map[string]billing.CheckoutFallback{
			"ccbill": {For: []string{"stripe"}, AfterFailures: 2},
			"stripe": {For: []string{"mobius"}, AfterFailures: 2},
		})
		require.NoError(t, err)
		require.Len(t, got, 2)
	})

	t.Run("names only the merchant's declared PSP keys", func(t *testing.T) {
		declared := []string{"mobius", "CCBill"}
		require.NoError(t, CheckCheckoutFallbackPSPs(map[string]billing.CheckoutFallback{
			"ccbill": {For: []string{"Mobius"}, AfterFailures: 2},
		}, declared))

		err := CheckCheckoutFallbackPSPs(map[string]billing.CheckoutFallback{
			"ccbill": {For: []string{"stripe"}, AfterFailures: 2},
		}, declared)
		require.ErrorContains(t, err, `checkout.fallbacks.ccbill.for: "stripe" is not a PSP key of the merchant (declared: ccbill, mobius)`)

		err = CheckCheckoutFallbackPSPs(map[string]billing.CheckoutFallback{
			"ccbil": {For: []string{"mobius"}, AfterFailures: 2},
		}, declared)
		require.ErrorContains(t, err, `checkout.fallbacks: "ccbil" is not a PSP key`)

		err = CheckCheckoutFallbackPSPs(map[string]billing.CheckoutFallback{
			"ccbill": {For: []string{"mobius"}, AfterFailures: 2},
		}, nil)
		require.ErrorContains(t, err, "(declared: none)")
	})

	t.Run("wired through Normalize", func(t *testing.T) {
		s, err := Normalize("Shop", billing.MerchantSettings{
			Checkout: &billing.MerchantCheckoutSettings{
				Fallbacks: map[string]billing.CheckoutFallback{
					"ccbill": {For: []string{"stripe"}, AfterFailures: 2},
				},
			},
		})
		require.NoError(t, err)
		require.Equal(t, map[string]billing.CheckoutFallback{
			"ccbill": {For: []string{"stripe"}, AfterFailures: 2},
		}, s.Config.CheckoutFallbacks)
	})
}
