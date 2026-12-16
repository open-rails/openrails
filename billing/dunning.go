package billing

// DunningPolicy is a merchant's retry schedule for declined renewals. A
// dunning case runs under the policy in force at its first decline; an edit
// applies to the next case. Tiers (default: the built-in schedule) are
// ordered by billing cycle: the first tier whose MaxCycleHours exceeds a
// subscription's cycle applies, and the last tier (MaxCycleHours 0) takes
// every longer cycle. RetryAfterHours are measured from the first decline.
// TransientRetryMinutes (default: the built-in ladder, 5 and 30 minutes; an
// empty list is none) is the quick ladder for processor try-again answers,
// which does not count as dunning failures.
//
// It governs renewals OpenRails collects: engine memberships on Stripe and
// NMI, Solana pulls and NMI schedules; provider-owned Stripe and CCBill
// subscriptions use the provider's dunning. Usage invoices retry on its tiers
// too, under the policy in force at each decline. The built-in tiers end inside one
// cycle: under 4 days no retry; 4 to 27 days +1 and +2 days; 28 days and
// longer +2, +4, +6 and +9 days, the fifth failure terminal. A failure older
// than its last offset plus min(24h, cycle/2) is never charged: it parks
// unverified with access kept. An unknown cycle gets no schedule
// (life.cadence.unknown). Per tier, scheduled, transient and customer retries
// total at most 15 (Visa's 30-day limit), and the attempts inside any 24
// hours at most 10 (Mastercard's); a policy past either is invalid_param.
//
// Soft declines and processor errors retry on schedule. Bad card data and
// codes the networks forbid retrying wait for a new card (awaiting_method,
// one payment_method_update_required notice), as do Stripe advice
// do_not_try_again or confirm_card_data, Mastercard advice 01, 03 or 21, and
// issuer codes 04, 07, 12, 14, 15, 41, 43, 46, 54, 57, R0, R1, R3. Stolen,
// fraud and stop-recurring codes are terminal at once. Terminal failure
// cancels, revokes access and queues the provider delete; with the kill
// switch off it leaves the membership past_due. On an NMI schedule NMI's
// decline is the first failure, and under a 96-hour cycle NMI's next charge
// is the retry.
//
// A renewal is an invoice (origin subscription) per period. After each paid
// period the member keeps access for min(24h, max(2h, period/10)) while the
// hourly due pass admits it; a renewal held because collection is stopped
// raises life.renewal.held. An NMI schedule with no attempt 24 hours after its
// period is read from NMI (life.rebill.missed); OpenRails charges the period
// itself only when NMI holds no transaction and moved on (provider_skipped).
type DunningPolicy struct {
	// RetryStrategy selects how declined charges are timed within the tier
	// retry budget: DunningRetryStrategyFixed (default when unset: exact
	// offsets from Tiers) or DunningRetryStrategySmart (deterministic
	// decline-aware windows for payday, daily-limit reset, issuer-outage
	// backoff, and local morning banking hours).
	RetryStrategy DunningRetryStrategy `json:"retry_strategy,omitempty"`
	// Tiers are the retry schedules by billing cycle length.
	Tiers []DunningTier `json:"tiers"`
	// TransientRetryMinutes are the quick retries after a transient decline, in minutes.
	TransientRetryMinutes *[]int `json:"transient_retry_minutes,omitempty"`
	// CustomerRetries is how many declined attempts of the customer's own
	// (retry-now, or paying the renewal invoice) one renewal takes on one card
	// before only another card is charged. Nil is 3; 0 refuses any retry of a
	// card the renewal declined; at most 9. A policy whose scheduled,
	// transient and customer retries together could pass the card networks'
	// reattempt limits is refused.
	CustomerRetries *int `json:"customer_retries,omitempty"`
	// AccessDuringDunning is DunningAccessKeep (default: members keep access
	// until a confirmed outcome ends it) or DunningAccessSuspend (access ends
	// with the paid period while a declined renewal is retried).
	AccessDuringDunning DunningAccess `json:"access_during_dunning,omitempty"`
	// AccessWhileRenewalHeld is DunningAccessKeep (default: a renewal with no
	// outcome because collection is stopped keeps access until it is
	// attempted) or DunningAccessSuspend (access ends at the renewal
	// allowance, min(24h, max(2h, period/10)) past the paid period, while
	// nothing is sent). Suspend applies only to a subscription OpenRails
	// charges; one its provider bills keeps access until the provider's
	// answer is read. An NMI charge sent but unresolved keeps access
	// under either policy; proven nonexecution restores this held-renewal rule.
	AccessWhileRenewalHeld DunningAccess `json:"access_while_renewal_held,omitempty"`
}

// DunningRetryStrategy selects how declined charges are timed within the
// dunning policy's retry budget.
type DunningRetryStrategy string

const (
	// DunningRetryStrategyFixed schedules retries at the exact offsets declared
	// in Tiers (and TransientRetryMinutes for transient answers). This is the
	// default when unset.
	DunningRetryStrategyFixed DunningRetryStrategy = "fixed"
	// DunningRetryStrategySmart schedules retries deterministically using
	// decline-specific timing windows (payday mornings, daily-limit resets,
	// issuer-outage exponential backoff, and customer local morning banking
	// windows) within the declared tier budget and card-network retry caps.
	DunningRetryStrategySmart DunningRetryStrategy = "smart"
)

// DunningRetryStrategies is every DunningRetryStrategy.
func DunningRetryStrategies() []DunningRetryStrategy {
	return []DunningRetryStrategy{DunningRetryStrategyFixed, DunningRetryStrategySmart}
}

// DunningRetryReason explains why the current dunning retry was scheduled at
// its planned timestamp.
type DunningRetryReason string

const (
	DunningRetryReasonFixedSchedule       DunningRetryReason = "fixed_schedule"
	DunningRetryReasonPaydayWindow        DunningRetryReason = "payday_window"
	DunningRetryReasonIssuerOutageBackoff DunningRetryReason = "issuer_outage_backoff"
	DunningRetryReasonDailyLimitReset     DunningRetryReason = "daily_limit_reset"
	DunningRetryReasonBusinessHoursShift  DunningRetryReason = "business_hours_shift"
	DunningRetryReasonNetworkAdvice       DunningRetryReason = "network_advice"
	DunningRetryReasonTransientLadder     DunningRetryReason = "transient_ladder"
)

// DunningRetryReasons is every DunningRetryReason.
func DunningRetryReasons() []DunningRetryReason {
	return []DunningRetryReason{
		DunningRetryReasonFixedSchedule,
		DunningRetryReasonPaydayWindow,
		DunningRetryReasonIssuerOutageBackoff,
		DunningRetryReasonDailyLimitReset,
		DunningRetryReasonBusinessHoursShift,
		DunningRetryReasonNetworkAdvice,
		DunningRetryReasonTransientLadder,
	}
}

// DunningAccess is whether access holds while a renewal is unpaid.
type DunningAccess string

const (
	DunningAccessKeep    DunningAccess = "keep"
	DunningAccessSuspend DunningAccess = "suspend"
)

// DunningTier is the retry schedule for cycles shorter than MaxCycleHours.
type DunningTier struct {
	// MaxCycleHours bounds the cycles this tier schedules; 0 is every longer one.
	MaxCycleHours int `json:"max_cycle_hours,omitempty"`
	// RetryAfterHours are the retries after a declined renewal, in hours from the first attempt.
	RetryAfterHours []int `json:"retry_after_hours,omitempty"`
}
