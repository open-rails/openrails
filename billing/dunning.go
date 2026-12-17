package billing

// DunningPolicy controls merchant-level dunning behavior around OpenRails's
// automatic smart retry schedule. Retry timing and attempt counts are managed
// automatically by OpenRails using deterministic, decline-aware heuristics:
// cycles under 4 days do not retry; 4 to 27 days take 2 retries; 28 days and
// longer take 4 retries (5 failures total), with transient issuer/processor
// try-again answers taking an automatic exponential backoff ladder (1h, 4h,
// 12h plus jitter) that does not spend dunning failures. Soft declines snap
// automatically to weekday payday mornings (1st, 15th, 25th, last business day
// of the month, Fridays, or Monday clearing after a weekend payday,
// 07:00-09:59 local), daily-limit resets, or weekday business-hours mornings
// (08:00-10:59 local), capped at 15 days after the failed renewal and within
// the cycle window and card-network retry caps.
//
// It governs renewals OpenRails collects: engine memberships on Stripe and
// NMI, Solana pulls and NMI schedules; provider-owned Stripe and CCBill
// subscriptions use the provider's dunning. Usage invoices retry under the
// same built-in smart schedule. A failure older than its cycle window is never
// charged: it parks unverified with access kept. An unknown cycle gets no
// schedule (life.cadence.unknown).
//
// Soft declines and processor errors retry automatically. Bad card data and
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
	// CustomerRetries is how many declined attempts of the customer's own
	// (retry-now, or paying the renewal invoice) one renewal takes on one card
	// before only another card is charged. Nil is 3; 0 refuses any retry of a
	// card the renewal declined; at most 5 so automatic, transient, and
	// customer retries stay inside card-network reattempt limits.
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

// DunningRetryReason explains why the current dunning retry was scheduled at
// its planned timestamp.
type DunningRetryReason string

const (
	DunningRetryReasonPaydayWindow        DunningRetryReason = "payday_window"
	DunningRetryReasonIssuerOutageBackoff DunningRetryReason = "issuer_outage_backoff"
	DunningRetryReasonDailyLimitReset     DunningRetryReason = "daily_limit_reset"
	DunningRetryReasonBusinessHoursShift  DunningRetryReason = "business_hours_shift"
	DunningRetryReasonNetworkAdvice       DunningRetryReason = "network_advice"
)

// DunningRetryReasons is every DunningRetryReason.
func DunningRetryReasons() []DunningRetryReason {
	return []DunningRetryReason{
		DunningRetryReasonPaydayWindow,
		DunningRetryReasonIssuerOutageBackoff,
		DunningRetryReasonDailyLimitReset,
		DunningRetryReasonBusinessHoursShift,
		DunningRetryReasonNetworkAdvice,
	}
}

// DunningAccess is whether access holds while a renewal is unpaid.
type DunningAccess string

const (
	DunningAccessKeep    DunningAccess = "keep"
	DunningAccessSuspend DunningAccess = "suspend"
)
