package merchantconfig

import (
	"testing"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/psphealth"
	"github.com/stretchr/testify/require"
)

func intPtr(v int) *int { return &v }

func TestNormalizePaymentFailover(t *testing.T) {
	t.Run("nil returns nil", func(t *testing.T) {
		got, err := NormalizePaymentFailover(nil)
		require.NoError(t, err)
		require.Nil(t, got)
	})

	t.Run("valid defaults applied when omitted", func(t *testing.T) {
		got, err := NormalizePaymentFailover(&billing.PaymentFailoverSettings{
			Enabled:         true,
			FailoverPSPKeys: []string{" NMI-Backup ", "Stripe-BT"},
		})
		require.NoError(t, err)
		require.NotNil(t, got)
		require.True(t, got.Enabled)
		require.Equal(t, DefaultFailoverMaxHops, got.MaxHops)
		require.Equal(t, []string{"nmi-backup", "stripe-bt"}, got.FailoverPSPKeys)
		require.False(t, got.CascadeInsufficientFunds)
		require.False(t, got.AllowMIT)
		require.False(t, got.CircuitBreaker.Enabled)
		require.Equal(t, int(psphealth.DefaultWindow/time.Second), got.CircuitBreaker.WindowSeconds)
		require.Equal(t, psphealth.DefaultMinSamples, got.CircuitBreaker.MinSamples)
		require.Equal(t, psphealth.DefaultErrorRatePercent, got.CircuitBreaker.ErrorRatePercent)
		require.Equal(t, int(psphealth.DefaultCooldown/time.Second), got.CircuitBreaker.CooldownSeconds)
	})

	t.Run("accepts explicit valid max_hops, rules, cascade_reasons, and circuit_breaker", func(t *testing.T) {
		got, err := NormalizePaymentFailover(&billing.PaymentFailoverSettings{
			Enabled:                  true,
			MaxHops:                  intPtr(2),
			FailoverPSPKeys:          []string{"nmi-backup", "stripe-bt"},
			CascadeReasons:           []billing.DeclineReason{"Processing_Error", "do_not_honor"},
			CascadeInsufficientFunds: true,
			AllowMIT:                 true,
			Rules: []billing.PaymentFailoverRule{
				{
					Match:           billing.PSPRoutingMatch{Currency: catalog.Currency("usd")},
					FailoverPSPKeys: []string{"Stripe-BT"},
				},
				{
					Match:           billing.PSPRoutingMatch{},
					FailoverPSPKeys: []string{"NMI-Backup"},
				},
			},
			CircuitBreaker: &billing.PSPCircuitBreakerSettings{
				Enabled:          true,
				WindowSeconds:    120,
				MinSamples:       10,
				ErrorRatePercent: 60,
				CooldownSeconds:  30,
			},
		})
		require.NoError(t, err)
		require.Equal(t, 2, got.MaxHops)
		require.Equal(t, []billing.DeclineReason{billing.DeclineProcessingError, billing.DeclineDoNotHonor}, got.CascadeReasons)
		require.True(t, got.CascadeInsufficientFunds)
		require.True(t, got.AllowMIT)
		require.Len(t, got.Rules, 2)
		require.Equal(t, catalog.Currency("USD"), got.Rules[0].Match.Currency)
		require.Equal(t, []string{"stripe-bt"}, got.Rules[0].FailoverPSPKeys)
		require.True(t, got.CircuitBreaker.Enabled)
		require.Equal(t, 120, got.CircuitBreaker.WindowSeconds)
		require.Equal(t, 10, got.CircuitBreaker.MinSamples)
		require.Equal(t, 60, got.CircuitBreaker.ErrorRatePercent)
		require.Equal(t, 30, got.CircuitBreaker.CooldownSeconds)

		bc := BreakerConfigOf(got)
		require.True(t, bc.Enabled)
		require.Equal(t, 120*time.Second, bc.Window)
		require.Equal(t, 10, bc.MinSamples)
		require.Equal(t, 60, bc.ErrorRatePercent)
		require.Equal(t, 30*time.Second, bc.Cooldown)
	})

	t.Run("rejects max_hops out of bounds", func(t *testing.T) {
		_, err := NormalizePaymentFailover(&billing.PaymentFailoverSettings{
			Enabled: true,
			MaxHops: intPtr(-1),
		})
		require.ErrorContains(t, err, "max_hops")

		_, err = NormalizePaymentFailover(&billing.PaymentFailoverSettings{
			Enabled: true,
			MaxHops: intPtr(MaxFailoverHops + 1),
		})
		require.ErrorContains(t, err, "max_hops")
	})

	t.Run("rejects duplicate or invalid PSP keys", func(t *testing.T) {
		_, err := NormalizePaymentFailover(&billing.PaymentFailoverSettings{
			Enabled:         true,
			FailoverPSPKeys: []string{"nmi-backup", "NMI-Backup"},
		})
		require.ErrorContains(t, err, "repeats")

		_, err = NormalizePaymentFailover(&billing.PaymentFailoverSettings{
			Enabled:         true,
			FailoverPSPKeys: []string{"bad key!"},
		})
		require.ErrorContains(t, err, "invalid PSP key")

		_, err = NormalizePaymentFailover(&billing.PaymentFailoverSettings{
			Enabled: true,
			Rules: []billing.PaymentFailoverRule{
				{Match: billing.PSPRoutingMatch{Currency: "USD"}, FailoverPSPKeys: nil},
			},
		})
		require.ErrorContains(t, err, "at least one PSP key")
	})

	t.Run("refuses hard-blocked, unknown, duplicate, or insufficient_funds cascade_reasons loudly", func(t *testing.T) {
		for _, reason := range []billing.DeclineReason{
			billing.DeclineFraudulent,
			billing.DeclineStolenCard,
			billing.DeclineIncorrectCVC,
			billing.DeclineAuthenticationRequired,
			billing.DeclineDuplicateTransaction,
			billing.DeclineStopRecurring,
		} {
			_, err := NormalizePaymentFailover(&billing.PaymentFailoverSettings{
				Enabled:        true,
				CascadeReasons: []billing.DeclineReason{reason},
			})
			require.ErrorContains(t, err, "hard-blocked", "reason=%s", reason)
		}

		_, err := NormalizePaymentFailover(&billing.PaymentFailoverSettings{
			Enabled:        true,
			CascadeReasons: []billing.DeclineReason{billing.DeclineInsufficientFunds},
		})
		require.ErrorContains(t, err, "cascade_insufficient_funds")

		_, err = NormalizePaymentFailover(&billing.PaymentFailoverSettings{
			Enabled:        true,
			CascadeReasons: []billing.DeclineReason{billing.DeclineUnknown},
		})
		require.ErrorContains(t, err, "unknown")

		_, err = NormalizePaymentFailover(&billing.PaymentFailoverSettings{
			Enabled:        true,
			CascadeReasons: []billing.DeclineReason{"not_a_real_reason"},
		})
		require.ErrorContains(t, err, "unrecognized")

		_, err = NormalizePaymentFailover(&billing.PaymentFailoverSettings{
			Enabled:        true,
			CascadeReasons: []billing.DeclineReason{billing.DeclineDoNotHonor, "DO_NOT_HONOR"},
		})
		require.ErrorContains(t, err, "repeats")
	})

	t.Run("rejects unreachable rules after catch-all", func(t *testing.T) {
		_, err := NormalizePaymentFailover(&billing.PaymentFailoverSettings{
			Enabled: true,
			Rules: []billing.PaymentFailoverRule{
				{Match: billing.PSPRoutingMatch{}, FailoverPSPKeys: []string{"nmi-backup"}},
				{Match: billing.PSPRoutingMatch{Currency: "USD"}, FailoverPSPKeys: []string{"stripe-bt"}},
			},
		})
		require.ErrorContains(t, err, "unreachable")
	})

	t.Run("rejects out-of-range circuit_breaker thresholds", func(t *testing.T) {
		_, err := NormalizePaymentFailover(&billing.PaymentFailoverSettings{
			Enabled:        true,
			CircuitBreaker: &billing.PSPCircuitBreakerSettings{Enabled: true, WindowSeconds: 5},
		})
		require.ErrorContains(t, err, "window_seconds")

		_, err = NormalizePaymentFailover(&billing.PaymentFailoverSettings{
			Enabled:        true,
			CircuitBreaker: &billing.PSPCircuitBreakerSettings{Enabled: true, MinSamples: -1},
		})
		require.ErrorContains(t, err, "min_samples")

		_, err = NormalizePaymentFailover(&billing.PaymentFailoverSettings{
			Enabled:        true,
			CircuitBreaker: &billing.PSPCircuitBreakerSettings{Enabled: true, ErrorRatePercent: 101},
		})
		require.ErrorContains(t, err, "error_rate_percent")

		_, err = NormalizePaymentFailover(&billing.PaymentFailoverSettings{
			Enabled:        true,
			CircuitBreaker: &billing.PSPCircuitBreakerSettings{Enabled: true, CooldownSeconds: 9999},
		})
		require.ErrorContains(t, err, "cooldown_seconds")
	})

	t.Run("CheckPaymentFailoverPSPs refuses undeclared PSP keys", func(t *testing.T) {
		cfg, err := NormalizePaymentFailover(&billing.PaymentFailoverSettings{
			Enabled:         true,
			FailoverPSPKeys: []string{"nmi-backup"},
			Rules: []billing.PaymentFailoverRule{
				{Match: billing.PSPRoutingMatch{Currency: "USD"}, FailoverPSPKeys: []string{"stripe-bt"}},
			},
		})
		require.NoError(t, err)

		require.NoError(t, CheckPaymentFailoverPSPs(cfg, []string{"nmi-primary", "NMI-Backup", "stripe-bt"}))

		err = CheckPaymentFailoverPSPs(cfg, []string{"nmi-primary", "stripe-bt"})
		require.ErrorContains(t, err, `payment_failover.failover_psp_keys: "nmi-backup" is not a PSP key`)

		err = CheckPaymentFailoverPSPs(cfg, []string{"nmi-primary", "nmi-backup"})
		require.ErrorContains(t, err, `payment_failover.rules[0].failover_psp_keys: "stripe-bt" is not a PSP key`)

		err = CheckPaymentFailoverPSPs(cfg, nil)
		require.ErrorContains(t, err, "(declared: none)")
	})

	t.Run("wired through Normalize", func(t *testing.T) {
		s, err := Normalize("Shop", billing.MerchantSettings{
			PaymentFailover: &billing.PaymentFailoverSettings{
				Enabled:         true,
				FailoverPSPKeys: []string{"nmi-backup"},
				AllowMIT:        true,
			},
		})
		require.NoError(t, err)
		require.NotNil(t, s.Config.PaymentFailover)
		require.True(t, s.Config.PaymentFailover.Enabled)
		require.True(t, s.Config.PaymentFailover.AllowMIT)
		require.Equal(t, DefaultFailoverMaxHops, s.Config.PaymentFailover.MaxHops)
	})
}
