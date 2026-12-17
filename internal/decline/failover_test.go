package decline

import (
	"slices"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/stretchr/testify/require"
)

func allBillingDeclineReasons() []billing.DeclineReason {
	all := slices.Clone(billing.DeclineReasons())
	if !slices.Contains(all, billing.DeclinePaymentPageExpired) {
		all = append(all, billing.DeclinePaymentPageExpired)
	}
	return all
}

func TestDefaultCascadeReasonsReturnsFreshCopy(t *testing.T) {
	first := DefaultCascadeReasons()
	require.NotEmpty(t, first)
	require.NoError(t, ValidateFailoverReasons(first))

	orig := first[0]
	first[0] = billing.DeclineFraudulent

	second := DefaultCascadeReasons()
	require.Equal(t, orig, second[0], "mutating returned slice must not alter package defaults")
}

func TestEveryDeclineReasonClassifiedExhaustively(t *testing.T) {
	defaults := DefaultCascadeReasons()
	all := allBillingDeclineReasons()
	require.GreaterOrEqual(t, len(all), 40, "expected full set of billing.DeclineReason constants")

	for _, r := range all {
		inDefault := slices.Contains(defaults, r)
		hardBlocked := IsHardBlockedForFailover(r)
		nsfOrLimit := r == billing.DeclineInsufficientFunds || r == billing.DeclineOverLimit
		unknown := r == billing.DeclineUnknown

		buckets := 0
		if inDefault {
			buckets++
		}
		if hardBlocked {
			buckets++
		}
		if nsfOrLimit {
			buckets++
		}
		if unknown {
			buckets++
		}
		require.Equal(t, 1, buckets, "reason %q must belong to exactly one failover category (default=%v hardBlocked=%v nsfOrLimit=%v unknown=%v)", r, inDefault, hardBlocked, nsfOrLimit, unknown)

		verdict := Result{}.with(r)
		gotDefault := ShouldCascade(verdict, FailoverPolicy{})
		require.Equal(t, inDefault && !verdict.Action.StopsCharging(), gotDefault, "default ShouldCascade mismatch for reason %q", r)

		if hardBlocked {
			// Even if explicitly listed and NSF opted in, hard-blocked reasons never cascade.
			forced := FailoverPolicy{
				CascadeReasons:           []billing.DeclineReason{r},
				CascadeInsufficientFunds: true,
			}
			require.False(t, ShouldCascade(verdict, forced), "hard-blocked reason %q must never cascade", r)
			require.Error(t, ValidateFailoverReasons([]billing.DeclineReason{r}), "hard-blocked reason %q must fail validation", r)
		}
	}
}

func TestShouldCascadeKillSwitches(t *testing.T) {
	t.Run("NoReattempt blocks even default-eligible and NSF-opted-in reasons", func(t *testing.T) {
		for _, r := range append(DefaultCascadeReasons(), billing.DeclineInsufficientFunds, billing.DeclineOverLimit) {
			v := Result{}.with(r)
			v.NoReattempt = true
			require.False(t, ShouldCascade(v, FailoverPolicy{CascadeInsufficientFunds: true}), "NoReattempt must block %q", r)
		}
	})

	t.Run("NonRecoverable action blocks even otherwise eligible reasons", func(t *testing.T) {
		v := Result{
			Reason: billing.DeclineDoNotHonor,
			Action: NonRecoverable,
		}
		require.False(t, ShouldCascade(v, FailoverPolicy{}))
		require.False(t, ShouldCascade(v, FailoverPolicy{CascadeReasons: []billing.DeclineReason{billing.DeclineDoNotHonor}}))
	})

	t.Run("classified network advice sets NoReattempt and blocks cascading", func(t *testing.T) {
		// Stripe do_not_try_again on a generic decline must never cascade.
		v := ClassifyEvidence(Evidence{
			Rail:   "stripe",
			Code:   "generic_decline",
			Advice: "do_not_try_again",
		})
		require.True(t, v.NoReattempt)
		require.False(t, ShouldCascade(v, FailoverPolicy{}))

		// Mastercard MAC 03 on do_not_honor must never cascade.
		v2 := ClassifyEvidence(Evidence{
			Rail:          "stripe",
			Code:          "do_not_honor",
			NetworkAdvice: "03",
		})
		require.True(t, v2.NoReattempt)
		require.False(t, ShouldCascade(v2, FailoverPolicy{}))
	})

	t.Run("zero-value and unknown results fail closed", func(t *testing.T) {
		require.False(t, ShouldCascade(Result{}, FailoverPolicy{}))
		require.False(t, ShouldCascade(Result{Reason: billing.DeclineUnknown, Action: Retry}, FailoverPolicy{}))
		require.False(t, ShouldCascade(Result{Reason: billing.DeclineReason("unrecognized"), Action: Retry}, FailoverPolicy{}))
	})

	for _, tc := range []struct{ code, advice string }{
		{"generic_decline", "40"},
		{"generic_decline", "41"},
		{"insufficient_funds", "25"},
	} {
		t.Run("mastercard-"+tc.advice, func(t *testing.T) {
			verdict := ClassifyEvidence(Evidence{Rail: "stripe", Code: tc.code, NetworkAdvice: tc.advice})
			require.False(t, ShouldCascade(verdict, FailoverPolicy{CascadeInsufficientFunds: true}))
		})
	}
}

func TestShouldCascadeInsufficientFundsAndOverLimitOptIn(t *testing.T) {
	for _, r := range []billing.DeclineReason{billing.DeclineInsufficientFunds, billing.DeclineOverLimit} {
		v := Result{}.with(r)

		// Default policy refuses NSF / over_limit.
		require.False(t, ShouldCascade(v, FailoverPolicy{}), "%q must not cascade by default", r)

		// Even listing in CascadeReasons without CascadeInsufficientFunds refuses.
		require.False(t, ShouldCascade(v, FailoverPolicy{CascadeReasons: []billing.DeclineReason{r}}), "%q must require CascadeInsufficientFunds flag", r)

		// Opt-in enables cascading.
		require.True(t, ShouldCascade(v, FailoverPolicy{CascadeInsufficientFunds: true}), "%q must cascade when CascadeInsufficientFunds is true", r)

		// NoReattempt still overrides CascadeInsufficientFunds.
		v.NoReattempt = true
		require.False(t, ShouldCascade(v, FailoverPolicy{CascadeInsufficientFunds: true}), "NoReattempt must still block %q", r)
	}
}

func TestShouldCascadeCustomReasonList(t *testing.T) {
	policy := FailoverPolicy{
		CascadeReasons: []billing.DeclineReason{
			billing.DeclineProcessingError,
			billing.DeclineCommunicationError,
		},
	}
	require.True(t, ShouldCascade(Result{}.with(billing.DeclineProcessingError), policy))
	require.True(t, ShouldCascade(Result{}.with(billing.DeclineCommunicationError), policy))
	require.False(t, ShouldCascade(Result{}.with(billing.DeclineDoNotHonor), policy))
	require.False(t, ShouldCascade(Result{}.with(billing.DeclineGeneric), policy))
}

func TestValidateFailoverReasons(t *testing.T) {
	require.NoError(t, ValidateFailoverReasons(nil))
	require.NoError(t, ValidateFailoverReasons([]billing.DeclineReason{}))
	require.NoError(t, ValidateFailoverReasons(DefaultCascadeReasons()))

	for _, bad := range []billing.DeclineReason{
		"",
		billing.DeclineUnknown,
		billing.DeclineReason("made_up_reason"),
		billing.DeclineFraudulent,
		billing.DeclineSuspectedFraud,
		billing.DeclineStolenCard,
		billing.DeclineLostCard,
		billing.DeclinePickupCard,
		billing.DeclineRestrictedCard,
		billing.DeclineBlockedByPSP,
		billing.DeclineStopRecurring,
		billing.DeclineIncorrectCVC,
		billing.DeclineExpiredCard,
		billing.DeclineAuthenticationRequired,
		billing.DeclineDuplicateTransaction,
		billing.DeclineInvalidRequest,
		billing.DeclinePaymentPageExpired,
		billing.DeclineInsufficientFunds,
		billing.DeclineOverLimit,
	} {
		require.Error(t, ValidateFailoverReasons([]billing.DeclineReason{bad}), "expected validation error for %q", bad)
	}
}

func TestIsPSPHealthFailure(t *testing.T) {
	healthFaults := map[billing.DeclineReason]bool{
		billing.DeclineProcessingError:    true,
		billing.DeclineCommunicationError: true,
		billing.DeclineIssuerUnavailable:  true,
		billing.DeclineMerchantConfig:     true,
	}

	for _, r := range allBillingDeclineReasons() {
		v := Result{}.with(r)
		require.Equal(t, healthFaults[r], IsPSPHealthFailure(v), "IsPSPHealthFailure mismatch for %q", r)
	}
	require.False(t, IsPSPHealthFailure(Result{}))
}
