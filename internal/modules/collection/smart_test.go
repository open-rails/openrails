package collection

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/decline"
)

func TestPolicyOfSmartStrategyAndValidation(t *testing.T) {
	t.Parallel()

	// Default / fixed preserves existing transient ladder (5m, 30m).
	fixed, err := PolicyOf(&billing.DunningPolicy{})
	require.NoError(t, err)
	require.False(t, fixed.IsSmart())
	require.Equal(t, billing.DunningRetryStrategyFixed, fixed.EffectiveStrategy())
	require.Equal(t, TransientLadder, fixed.Transient)

	// Smart defaults to SmartTransientLadder (1h, 4h, 12h) when TransientRetryMinutes is nil.
	smart, err := PolicyOf(&billing.DunningPolicy{RetryStrategy: billing.DunningRetryStrategySmart})
	require.NoError(t, err)
	require.True(t, smart.IsSmart())
	require.Equal(t, SmartTransientLadder, smart.Transient)

	// Explicit transient overrides work up to 12h (720m), and > 720m is refused.
	custom := []int{60, 240, 720}
	smartCustom, err := PolicyOf(&billing.DunningPolicy{
		RetryStrategy:         billing.DunningRetryStrategySmart,
		TransientRetryMinutes: &custom,
	})
	require.NoError(t, err)
	require.Equal(t, []time.Duration{time.Hour, 4 * time.Hour, 12 * time.Hour}, smartCustom.Transient)

	tooLong := []int{721}
	_, err = PolicyOf(&billing.DunningPolicy{
		RetryStrategy:         billing.DunningRetryStrategySmart,
		TransientRetryMinutes: &tooLong,
	})
	require.Error(t, err)

	// Invalid strategy is refused.
	_, err = PolicyOf(&billing.DunningPolicy{RetryStrategy: "adaptive"})
	require.Error(t, err)

	// Visa 30d cap (> 15 total reattempts) and Mastercard 24h cap (> 10) still enforced.
	custMax := 9
	_, err = PolicyOf(&billing.DunningPolicy{
		RetryStrategy:   billing.DunningRetryStrategySmart,
		CustomerRetries: &custMax, // 3 transient + 9 customer + 4 monthly = 16 > 15
	})
	require.Error(t, err)
}

func TestJitterMinutesDeterminismAndSpread(t *testing.T) {
	t.Parallel()

	seed := uuid.MustParse("01960000-0000-7000-8000-000000000001")
	first := jitterMinutes(seed, 1, 180)
	for range 10 {
		require.Equal(t, first, jitterMinutes(seed, 1, 180))
	}
	require.GreaterOrEqual(t, first, time.Duration(0))
	require.Less(t, first, 180*time.Minute)

	// Distinct seeds/attempts should not all collapse to the same minute.
	seen := make(map[time.Duration]bool)
	for i := range 20 {
		seen[jitterMinutes(seed, i+1, 180)] = true
	}
	require.Greater(t, len(seen), 10)
}

func TestSmartDeclinePaydayAndFullCycleSequence(t *testing.T) {
	t.Parallel()

	policy, err := PolicyOf(&billing.DunningPolicy{RetryStrategy: billing.DunningRetryStrategySmart})
	require.NoError(t, err)

	loc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	// Tuesday 2026-09-01 14:00 EDT (18:00 UTC) monthly renewal.
	due := time.Date(2026, 9, 1, 14, 0, 0, 0, loc).UTC()
	periodEnd := due.Add(30 * 24 * time.Hour)
	invID := uuid.MustParse("01960000-0000-7000-8000-000000000042")

	c := Case{
		InvoiceID:   invID,
		Due:         due,
		PeriodStart: due,
		PeriodEnd:   periodEnd,
		Renewal:     true,
		Method:      MethodChargeAutomatically,
	}
	nsf := decline.ClassifyEvidence(decline.Evidence{Rail: "stripe", Code: "insufficient_funds"})

	at := due
	var scheduled []time.Time
	for i := 1; i <= 4; i++ {
		d, err := Decline(policy, c, Answer{
			Decline:    nsf,
			At:         at,
			Timezone:   "America/New_York",
			JitterSeed: invID,
		})
		require.NoError(t, err)
		require.Equal(t, Retry, d.Outcome)
		require.Equal(t, i, d.Case.Declines)
		require.NotNil(t, d.Case.NextAttemptAt)
		require.Equal(t, billing.DunningRetryReasonPaydayWindow, d.Case.RetryReason)
		require.Contains(t, d.Case.ScheduledWindow, "(payday)")
		require.LessOrEqual(t, len(d.Case.ScheduledWindow), maxScheduledWindowBytes)

		next := *d.Case.NextAttemptAt
		// Strictly > 24h after prior attempt (preserves Mastercard 24h cap) and well before periodEnd.
		require.True(t, next.Sub(at) > 24*time.Hour, "retry %d gap %v must exceed 24h", i, next.Sub(at))
		require.True(t, next.Before(periodEnd), "retry %d must precede period end", i)

		local := next.In(loc)
		isPayday := local.Day() == 1 || local.Day() == 15 || local.Weekday() == time.Friday
		require.True(t, isPayday, "retry %d landed on %s (want 1st, 15th, or Friday)", i, local.Format(time.RFC1123))
		require.GreaterOrEqual(t, local.Hour(), 7, "retry %d hour %d < 7", i, local.Hour())
		require.Less(t, local.Hour(), 10, "retry %d hour %d >= 10", i, local.Hour())

		scheduled = append(scheduled, next)
		c = d.Case
		at = next
	}

	// 5th decline exhausts the monthly tier and clears retry metadata.
	d, err := Decline(policy, c, Answer{
		Decline:    nsf,
		At:         at,
		Timezone:   "America/New_York",
		JitterSeed: invID,
	})
	require.NoError(t, err)
	require.Equal(t, Exhausted, d.Outcome)
	require.Nil(t, d.Case.NextAttemptAt)
	require.Empty(t, d.Case.RetryReason)
	require.Empty(t, d.Case.ScheduledWindow)
	require.Len(t, scheduled, 4)
}

func TestSmartDeclineOverLimitDailyResetThenPayday(t *testing.T) {
	t.Parallel()

	policy, err := PolicyOf(&billing.DunningPolicy{RetryStrategy: billing.DunningRetryStrategySmart})
	require.NoError(t, err)

	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	// Monday 2026-09-07 23:15 PDT.
	declined1 := time.Date(2026, 9, 7, 23, 15, 0, 0, loc).UTC()
	invID := uuid.MustParse("01960000-0000-7000-8000-000000000099")
	c := Case{
		InvoiceID:   invID,
		Due:         declined1,
		PeriodStart: declined1,
		PeriodEnd:   declined1.Add(30 * 24 * time.Hour),
		Renewal:     true,
		Method:      MethodChargeAutomatically,
	}
	overLimit := decline.ClassifyEvidence(decline.Evidence{Rail: "nmi", Code: "202"})
	overLimit.Reason = billing.DeclineOverLimit

	// Decline 1 -> daily_limit_reset (>= 24h past next local midnight, 07:00-09:59 local).
	d1, err := Decline(policy, c, Answer{
		Decline:    overLimit,
		At:         declined1,
		Timezone:   "America/Los_Angeles",
		JitterSeed: invID,
	})
	require.NoError(t, err)
	require.Equal(t, Retry, d1.Outcome)
	require.Equal(t, billing.DunningRetryReasonDailyLimitReset, d1.Case.RetryReason)
	require.Contains(t, d1.Case.ScheduledWindow, "(daily_limit_reset)")

	nextMidnight := time.Date(2026, 9, 8, 0, 0, 0, 0, loc)
	require.False(t, d1.Case.NextAttemptAt.Before(nextMidnight.Add(24*time.Hour)), "must be >= 24h past next local midnight")
	local1 := d1.Case.NextAttemptAt.In(loc)
	require.GreaterOrEqual(t, local1.Hour(), 7)
	require.Less(t, local1.Hour(), 10)

	// Decline 2 -> payday_window.
	d2, err := Decline(policy, d1.Case, Answer{
		Decline:    overLimit,
		At:         *d1.Case.NextAttemptAt,
		Timezone:   "America/Los_Angeles",
		JitterSeed: invID,
	})
	require.NoError(t, err)
	require.Equal(t, Retry, d2.Outcome)
	require.Equal(t, billing.DunningRetryReasonPaydayWindow, d2.Case.RetryReason)
	local2 := d2.Case.NextAttemptAt.In(loc)
	require.True(t, local2.Day() == 1 || local2.Day() == 15 || local2.Weekday() == time.Friday)
}

func TestSmartDeclineBusinessHoursShift(t *testing.T) {
	t.Parallel()

	policy, err := PolicyOf(&billing.DunningPolicy{RetryStrategy: billing.DunningRetryStrategySmart})
	require.NoError(t, err)

	loc, err := time.LoadLocation("Europe/London")
	require.NoError(t, err)

	// Friday 2026-09-04 20:00 BST -> should skip weekend and land Monday 08:00-10:59 BST.
	declined := time.Date(2026, 9, 4, 20, 0, 0, 0, loc).UTC()
	invID := uuid.MustParse("01960000-0000-7000-8000-000000000123")
	c := Case{
		InvoiceID:   invID,
		Due:         declined,
		PeriodStart: declined,
		PeriodEnd:   declined.Add(30 * 24 * time.Hour),
		Renewal:     true,
		Method:      MethodChargeAutomatically,
	}
	dnh := decline.ClassifyEvidence(decline.Evidence{Rail: "stripe", Code: "do_not_honor"})

	d, err := Decline(policy, c, Answer{
		Decline:    dnh,
		At:         declined,
		Timezone:   "Europe/London",
		JitterSeed: invID,
	})
	require.NoError(t, err)
	require.Equal(t, Retry, d.Outcome)
	require.Equal(t, billing.DunningRetryReasonBusinessHoursShift, d.Case.RetryReason)
	require.Contains(t, d.Case.ScheduledWindow, "(business_hours)")

	local := d.Case.NextAttemptAt.In(loc)
	require.Equal(t, time.Monday, local.Weekday())
	require.GreaterOrEqual(t, local.Hour(), 8)
	require.Less(t, local.Hour(), 11)
}

func TestSmartDeclineTransientIssuerOutageBackoff(t *testing.T) {
	t.Parallel()

	policy, err := PolicyOf(&billing.DunningPolicy{RetryStrategy: billing.DunningRetryStrategySmart})
	require.NoError(t, err)

	due := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	invID := uuid.MustParse("01960000-0000-7000-8000-000000000456")
	c := Case{
		InvoiceID:   invID,
		Due:         due,
		PeriodStart: due,
		PeriodEnd:   due.Add(30 * 24 * time.Hour),
		Renewal:     true,
		Method:      MethodChargeAutomatically,
	}
	transient := decline.ClassifyEvidence(decline.Evidence{Rail: "stripe", Code: "try_again_later"})
	require.True(t, transient.Transient)

	wantSteps := []time.Duration{1 * time.Hour, 4 * time.Hour, 12 * time.Hour}
	at := due
	for i, step := range wantSteps {
		d, err := Decline(policy, c, Answer{
			Decline:    transient,
			At:         at,
			Timezone:   "America/New_York",
			JitterSeed: invID,
		})
		require.NoError(t, err)
		require.Equal(t, Transient, d.Outcome)
		require.Equal(t, 0, d.Case.Declines, "transient retries must not consume dunning budget")
		require.Equal(t, i+1, d.Case.TransientDeclines)
		require.Equal(t, billing.DunningRetryReasonIssuerOutageBackoff, d.Case.RetryReason)
		require.Contains(t, d.Case.ScheduledWindow, "(issuer_outage)")

		gap := d.Case.NextAttemptAt.Sub(at)
		require.GreaterOrEqual(t, gap, step)
		require.Less(t, gap, step+15*time.Minute)
		c = d.Case
		at = *d.Case.NextAttemptAt
	}

	// 4th transient exhausts ladder and charges Declines = 1.
	d4, err := Decline(policy, c, Answer{
		Decline:    transient,
		At:         at,
		Timezone:   "America/New_York",
		JitterSeed: invID,
	})
	require.NoError(t, err)
	require.Equal(t, Retry, d4.Outcome)
	require.Equal(t, 1, d4.Case.Declines)
	require.Equal(t, billing.DunningRetryReasonBusinessHoursShift, d4.Case.RetryReason)
}

func TestSmartDeclineHardDeclinesAndNetworkAdviceFloor(t *testing.T) {
	t.Parallel()

	policy, err := PolicyOf(&billing.DunningPolicy{RetryStrategy: billing.DunningRetryStrategySmart})
	require.NoError(t, err)

	due := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	invID := uuid.MustParse("01960000-0000-7000-8000-000000000789")
	open := Case{
		InvoiceID:   invID,
		Due:         due,
		PeriodStart: due,
		PeriodEnd:   due.Add(30 * 24 * time.Hour),
		Renewal:     true,
		Method:      MethodChargeAutomatically,
	}

	// NonRecoverable: zero retries, empty metadata.
	stolen := decline.ClassifyEvidence(decline.Evidence{Rail: "stripe", Code: "stolen_card"})
	dStolen, err := Decline(policy, open, Answer{Decline: stolen, At: due, Timezone: "America/New_York"})
	require.NoError(t, err)
	require.Equal(t, NonRecoverable, dStolen.Outcome)
	require.Nil(t, dStolen.Case.NextAttemptAt)
	require.Empty(t, dStolen.Case.RetryReason)
	require.Empty(t, dStolen.Case.ScheduledWindow)

	// FixPaymentMethod: zero retries, empty metadata.
	expired := decline.ClassifyEvidence(decline.Evidence{Rail: "stripe", Code: "expired_card"})
	dExpired, err := Decline(policy, open, Answer{Decline: expired, At: due, Timezone: "America/New_York"})
	require.NoError(t, err)
	require.Equal(t, AwaitMethod, dExpired.Outcome)
	require.Nil(t, dExpired.Case.NextAttemptAt)
	require.Empty(t, dExpired.Case.RetryReason)
	require.Empty(t, dExpired.Case.ScheduledWindow)

	// Mastercard MAC RetryAfter (10 days) overrides payday candidate (+3d) as hard floor.
	nsf := decline.ClassifyEvidence(decline.Evidence{Rail: "stripe", Code: "insufficient_funds"})
	dAdvice, err := Decline(policy, open, Answer{
		Decline:    nsf,
		At:         due,
		RetryAfter: 10 * 24 * time.Hour,
		Timezone:   "America/New_York",
	})
	require.NoError(t, err)
	require.Equal(t, Retry, dAdvice.Outcome)
	require.True(t, dAdvice.Case.NextAttemptAt.Equal(due.Add(10*24*time.Hour)))
	require.Equal(t, billing.DunningRetryReasonNetworkAdvice, dAdvice.Case.RetryReason)
	require.Contains(t, dAdvice.Case.ScheduledWindow, "(network_advice)")

	// RetryAfter >= PeriodEnd defers renewal (WaitAdvice) with cleared metadata.
	dDefer, err := Decline(policy, open, Answer{
		Decline:    nsf,
		At:         due,
		RetryAfter: 35 * 24 * time.Hour,
		Timezone:   "America/New_York",
	})
	require.NoError(t, err)
	require.Equal(t, Deferred, dDefer.Outcome)
	require.Equal(t, WaitAdvice, dDefer.Case.Wait)
	require.Nil(t, dDefer.Case.NextAttemptAt)
	require.Empty(t, dDefer.Case.RetryReason)
	require.Empty(t, dDefer.Case.ScheduledWindow)
}

func TestSmartDeclineNMICutoffAndDSTSafety(t *testing.T) {
	t.Parallel()

	policy, err := PolicyOf(&billing.DunningPolicy{RetryStrategy: billing.DunningRetryStrategySmart})
	require.NoError(t, err)

	// NMI 72h cutoff: 6-day remaining window on a 7-day weekly cycle -> must stay before PeriodEnd - 72h.
	due := time.Date(2026, 9, 7, 10, 0, 0, 0, time.UTC) // Monday
	periodEnd := due.Add(7 * 24 * time.Hour)            // Next Monday
	invID := uuid.MustParse("01960000-0000-7000-8000-000000000aaa")
	c := Case{
		InvoiceID:   invID,
		Due:         due,
		PeriodStart: due,
		PeriodEnd:   periodEnd,
		Renewal:     true,
		Method:      MethodChargeAutomatically,
	}
	nsf := decline.ClassifyEvidence(decline.Evidence{Rail: "nmi", Code: "202"})
	d, err := Decline(policy, c, Answer{
		Decline:         nsf,
		At:              due,
		ProviderRetries: true,
		Timezone:        "America/New_York",
		JitterSeed:      invID,
	})
	require.NoError(t, err)
	require.Equal(t, Retry, d.Outcome)
	require.True(t, d.Case.NextAttemptAt.Before(periodEnd.Add(-NMIDunningCutoffBeforeNextBill)),
		"smart retry %v must respect NMI 72h cutoff %v", d.Case.NextAttemptAt, periodEnd.Add(-NMIDunningCutoffBeforeNextBill))

	// DST spring-forward weekend in America/New_York (2026-03-08 clocks jump 02:00 -> 03:00).
	loc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	dstDecline := time.Date(2026, 3, 6, 15, 0, 0, 0, loc).UTC() // Friday before DST
	dstCase := Case{
		InvoiceID:   invID,
		Due:         dstDecline,
		PeriodStart: dstDecline,
		PeriodEnd:   dstDecline.Add(30 * 24 * time.Hour),
		Renewal:     true,
		Method:      MethodChargeAutomatically,
	}
	dnh := decline.ClassifyEvidence(decline.Evidence{Rail: "stripe", Code: "do_not_honor"})
	dDST, err := Decline(policy, dstCase, Answer{
		Decline:    dnh,
		At:         dstDecline,
		Timezone:   "America/New_York",
		JitterSeed: invID,
	})
	require.NoError(t, err)
	localDST := dDST.Case.NextAttemptAt.In(loc)
	require.Equal(t, time.Monday, localDST.Weekday())
	require.GreaterOrEqual(t, localDST.Hour(), 8)
	require.Less(t, localDST.Hour(), 11)
}

func TestReplanNextAttemptStrategySwitch(t *testing.T) {
	t.Parallel()

	due := time.Date(2026, 9, 1, 14, 0, 0, 0, time.UTC)
	invID := uuid.MustParse("01960000-0000-7000-8000-000000000bbb")
	fixedNext := due.Add(48 * time.Hour)
	c := Case{
		InvoiceID:     invID,
		Due:           due,
		PeriodStart:   due,
		PeriodEnd:     due.Add(30 * 24 * time.Hour),
		Renewal:       true,
		Method:        MethodChargeAutomatically,
		Declines:      1,
		DeclinedAt:    &due,
		NextAttemptAt: &fixedNext,
		RetryReason:   billing.DunningRetryReasonFixedSchedule,
	}

	smart, err := PolicyOf(&billing.DunningPolicy{RetryStrategy: billing.DunningRetryStrategySmart})
	require.NoError(t, err)

	replanned, ok := ReplanNextAttempt(smart, c, "America/New_York", billing.DeclineInsufficientFunds, false)
	require.True(t, ok)
	require.Equal(t, billing.DunningRetryReasonPaydayWindow, replanned.RetryReason)
	require.Contains(t, replanned.ScheduledWindow, "(payday)")
	require.False(t, replanned.NextAttemptAt.Equal(fixedNext))

	backToFixed, ok := ReplanNextAttempt(DefaultPolicy, replanned, "", billing.DeclineInsufficientFunds, false)
	require.True(t, ok)
	require.Equal(t, billing.DunningRetryReasonFixedSchedule, backToFixed.RetryReason)
	require.True(t, backToFixed.NextAttemptAt.Equal(fixedNext))
}
