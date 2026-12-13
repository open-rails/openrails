// Package invariants runs fast, read-only SQL checks over billing tables to
// detect corrupted state and trip safety holds when critical invariants break.
package invariants

import "github.com/open-rails/openrails/internal/incidents"

// Invariant names. Each is stable: it is the subject of any
// invariant.violation incident raised by the tripwire.
const (
	CheckSubscriptionPerpetualAccess        = "subscription_perpetual_access"
	CheckEndedSubLiveAccess                 = "ended_sub_live_access"
	CheckPaidTargetOpenManualRebill         = "paid_target_open_manual_rebill"
	CheckDeclinedActiveSubscription         = "declined_active_subscription"
	CheckEndedMissingEndedAt                = "ended_missing_ended_at"
	CheckFutureEndedSplitBrain              = "future_ended_split_brain"
	CheckHistoricalInvoiceCompletedAfterPay = "historical_invoice_completed_after_payment"
	CheckProviderHistoryZeroPayments        = "provider_history_zero_payments"
)

// Check defines one read-only SQL invariant query authored against the billing
// schema. Queries return (violation_count bigint, sample_ids text[]).
//
// When NeedsNow is false, SQL takes ($1::uuid merchant_id, $2::int sample_limit).
// When NeedsNow is true, SQL takes ($1::uuid merchant_id, $2::timestamptz now, $3::int sample_limit).
type Check struct {
	Name        string
	Severity    incidents.Severity
	Description string
	TripHold    bool
	NeedsNow    bool
	SQL         string
}

var coreChecks = []Check{
	{
		Name:        CheckSubscriptionPerpetualAccess,
		Severity:    incidents.Critical,
		Description: "Active engine subscriptions missing current_period_ends_at (would derive unbounded access)",
		TripHold:    true,
		NeedsNow:    false,
		SQL: `
WITH violations AS (
	SELECT s.id::text AS sample_id
	FROM billing.subscriptions s
	WHERE s.merchant_id = $1::uuid
	  AND s.status = 'active'
	  AND s.collection_policy = 'engine'
	  AND s.current_period_ends_at IS NULL
	  AND s.deleted_at IS NULL
)
SELECT count(*)::bigint,
       coalesce((SELECT array_agg(v.sample_id) FROM (SELECT sample_id FROM violations ORDER BY sample_id LIMIT $2::int) v), ARRAY[]::text[])
FROM violations`,
	},
	{
		Name:        CheckEndedSubLiveAccess,
		Severity:    incidents.Critical,
		Description: "Ended non-upgrade subscriptions holding un-ended paid invoice service lines past now",
		TripHold:    true,
		NeedsNow:    true,
		SQL: `
WITH violations AS (
	SELECT DISTINCT s.id::text AS sample_id
	FROM billing.subscriptions s
	JOIN billing.invoices o
	  ON o.merchant_id = s.merchant_id
	 AND o.status = 'paid'
	 AND o.subscription_id = s.id
	JOIN billing.invoice_lines l
	  ON l.merchant_id = o.merchant_id
	 AND l.invoice_id = o.id
	 AND l.source IS NULL
	WHERE s.merchant_id = $1::uuid
	  AND s.status = 'ended'
	  AND s.deleted_at IS NULL
	  AND COALESCE(s.end_reason, '') <> 'upgrade'
	  AND s.ended_at IS NOT NULL
	  AND s.ended_at <= $2::timestamptz
	  AND l.service_starts_at IS NOT NULL
	  AND l.service_starts_at <= s.ended_at
	  AND l.service_ends_at > $2::timestamptz
	  AND (l.service_ended_at IS NULL OR l.service_ended_at > $2::timestamptz)
)
SELECT count(*)::bigint,
       coalesce((SELECT array_agg(v.sample_id) FROM (SELECT sample_id FROM violations ORDER BY sample_id LIMIT $3::int) v), ARRAY[]::text[])
FROM violations`,
	},
	{
		Name:        CheckPaidTargetOpenManualRebill,
		Severity:    incidents.Critical,
		Description: "Open manual_rebill actions targeting a paid invoice or active subscription",
		TripHold:    true,
		NeedsNow:    true,
		SQL: `
WITH violations AS (
	SELECT a.id::text AS sample_id
	FROM billing.actions a
	WHERE a.merchant_id = $1::uuid
	  AND a.intent_type = 'manual_rebill'
	  AND a.status IN ('pending', 'in_flight', 'failed_retryable')
	  AND (
		  EXISTS (
			  SELECT 1
			  FROM billing.invoices inv
			  WHERE inv.merchant_id = a.merchant_id
				AND inv.status = 'paid'
				AND (
					inv.id = a.invoice_id
					OR inv.id::text = a.payload->>'invoice_id'
				)
		  )
		  OR EXISTS (
			  SELECT 1
			  FROM billing.subscriptions s
			  WHERE s.merchant_id = a.merchant_id
				AND s.id = a.subscription_id
				AND s.deleted_at IS NULL
				AND s.status = 'active'
				AND s.current_period_ends_at > $2::timestamptz
		  )
	  )
)
SELECT count(*)::bigint,
       coalesce((SELECT array_agg(v.sample_id) FROM (SELECT sample_id FROM violations ORDER BY sample_id LIMIT $3::int) v), ARRAY[]::text[])
FROM violations`,
	},
	{
		Name:        CheckDeclinedActiveSubscription,
		Severity:    incidents.High,
		Description: "Active non-canceling subscriptions whose latest non-verify attempt failed in-cycle without an active dunning renewal invoice",
		TripHold:    false,
		NeedsNow:    false,
		SQL: `
WITH violations AS (
	SELECT s.id::text AS sample_id
	FROM billing.subscriptions s
	LEFT JOIN billing.provider_schedules ps
	  ON ps.merchant_id = s.merchant_id
	 AND ps.psp_id = s.psp_id
	 AND ps.rail_subscription_key = s.rail_subscription_key
	JOIN LATERAL (
		SELECT pa.outcome, pa.attempted_at, pa.invoice_id, pa.renewal_due_at
		FROM billing.payment_attempts pa
		WHERE pa.merchant_id = s.merchant_id
		  AND pa.subscription_id = s.id
		  AND pa.kind <> 'verify'
		ORDER BY pa.attempted_at DESC, pa.id DESC
		LIMIT 1
	) la ON true
	LEFT JOIN LATERAL (
		SELECT max(p.occurred_at) AS occurred_at
		FROM billing.payments p
		WHERE p.merchant_id = s.merchant_id
		  AND p.subscription_id = s.id
		  AND p.reversal_kind IS NULL
		  AND p.amount > 0
		  AND p.deleted_at IS NULL
	) lp ON true
	WHERE s.merchant_id = $1::uuid
	  AND s.status = 'active'
	  AND NOT s.cancel_at_period_end
	  AND s.deleted_at IS NULL
	  AND COALESCE(ps.status, '') <> 'paused'
	  AND la.outcome IN ('declined', 'error', 'refused')
	  AND (lp.occurred_at IS NULL OR la.attempted_at > lp.occurred_at)
	  AND (s.current_period_starts_at IS NULL OR la.attempted_at >= s.current_period_starts_at)
	  AND NOT EXISTS (
		  SELECT 1
		  FROM billing.invoices inv
		  WHERE inv.merchant_id = s.merchant_id
			AND inv.subscription_id = s.id
			AND inv.origin = 'subscription'
			AND inv.subscription_bill_kind = 'renewal'
			AND (
				(
					inv.status = 'open'
					AND (
						inv.dunning_declines IS NULL
						OR inv.dunning_declines > 0
						OR COALESCE(inv.dunning_transient_declines, 0) > 0
						OR inv.next_collection_attempt_at IS NOT NULL
						OR inv.dunning_wait IS NOT NULL
						OR inv.payment_status = 'processing'
					)
				)
				OR (
					inv.status = 'void'
					AND s.collection_policy = 'nmi_schedule'
					AND s.current_period_ends_at IS NOT NULL
					AND inv.period_starts_at < s.current_period_ends_at
					AND (
						inv.id = la.invoice_id
						OR (la.renewal_due_at IS NOT NULL AND inv.period_starts_at = la.renewal_due_at)
					)
				)
			)
	  )
)
SELECT count(*)::bigint,
       coalesce((SELECT array_agg(v.sample_id) FROM (SELECT sample_id FROM violations ORDER BY sample_id LIMIT $2::int) v), ARRAY[]::text[])
FROM violations`,
	},
	{
		Name:        CheckEndedMissingEndedAt,
		Severity:    incidents.High,
		Description: "Ended subscriptions missing ended_at after provider read or under engine collection policy",
		TripHold:    false,
		NeedsNow:    false,
		SQL: `
WITH violations AS (
	SELECT s.id::text AS sample_id
	FROM billing.subscriptions s
	WHERE s.merchant_id = $1::uuid
	  AND s.deleted_at IS NULL
	  AND s.status = 'ended'
	  AND s.ended_at IS NULL
	  AND (s.provider_read_at IS NOT NULL OR s.collection_policy = 'engine')
)
SELECT count(*)::bigint,
       coalesce((SELECT array_agg(v.sample_id) FROM (SELECT sample_id FROM violations ORDER BY sample_id LIMIT $2::int) v), ARRAY[]::text[])
FROM violations`,
	},
	{
		Name:        CheckFutureEndedSplitBrain,
		Severity:    incidents.High,
		Description: "Ended subscriptions with ended_at strictly in the future",
		TripHold:    false,
		NeedsNow:    true,
		SQL: `
WITH violations AS (
	SELECT s.id::text AS sample_id
	FROM billing.subscriptions s
	WHERE s.merchant_id = $1::uuid
	  AND s.deleted_at IS NULL
	  AND s.status = 'ended'
	  AND s.ended_at > $2::timestamptz
)
SELECT count(*)::bigint,
       coalesce((SELECT array_agg(v.sample_id) FROM (SELECT sample_id FROM violations ORDER BY sample_id LIMIT $3::int) v), ARRAY[]::text[])
FROM violations`,
	},
	{
		Name:        CheckHistoricalInvoiceCompletedAfterPay,
		Severity:    incidents.Medium,
		Description: "Paid invoices completed more than one day after their linked settled payment",
		TripHold:    false,
		NeedsNow:    false,
		SQL: `
WITH violations AS (
	SELECT i.id::text AS sample_id
	FROM billing.invoices i
	JOIN billing.payments p
	  ON p.merchant_id = i.merchant_id
	 AND p.id = i.payment_id
	WHERE i.merchant_id = $1::uuid
	  AND i.status = 'paid'
	  AND i.completed_at IS NOT NULL
	  AND p.reversal_kind IS NULL
	  AND p.amount > 0
	  AND p.deleted_at IS NULL
	  AND i.completed_at > p.occurred_at + interval '1 day'
)
SELECT count(*)::bigint,
       coalesce((SELECT array_agg(v.sample_id) FROM (SELECT sample_id FROM violations ORDER BY sample_id LIMIT $2::int) v), ARRAY[]::text[])
FROM violations`,
	},
	{
		Name:        CheckProviderHistoryZeroPayments,
		Severity:    incidents.Medium,
		Description: "Live PSPs whose history_rows watermark moved past 24h ago with zero payments while holding priced active subscriptions",
		TripHold:    false,
		NeedsNow:    true,
		SQL: `
WITH violations AS (
	SELECT p.id::text AS sample_id
	FROM billing.psps p
	JOIN billing.psp_sync_state w
	  ON w.merchant_id = p.merchant_id
	 AND w.psp_id = p.id
	WHERE p.merchant_id = $1::uuid
	  AND p.live
	  AND p.superseded_at IS NULL
	  AND w.history_rows_watermark_at < $2::timestamptz - interval '24 hours'
	  AND NOT EXISTS (
		  SELECT 1
		  FROM billing.payments pay
		  WHERE pay.merchant_id = p.merchant_id
			AND pay.psp_id = p.id
			AND pay.deleted_at IS NULL
	  )
	  AND EXISTS (
		  SELECT 1
		  FROM billing.subscriptions s
		  LEFT JOIN billing.prices pr
			ON pr.merchant_id = s.merchant_id
		   AND pr.id = s.price_id
		  WHERE s.merchant_id = p.merchant_id
			AND s.psp_id = p.id
			AND s.status = 'active'
			AND s.deleted_at IS NULL
			AND coalesce(s.terms_amount, pr.amount, 0) > 0
	  )
)
SELECT count(*)::bigint,
       coalesce((SELECT array_agg(v.sample_id) FROM (SELECT sample_id FROM violations ORDER BY sample_id LIMIT $3::int) v), ARRAY[]::text[])
FROM violations`,
	},
}

// AllChecks returns a copy of the registered production invariant checks.
func AllChecks() []Check {
	out := make([]Check, len(coreChecks))
	copy(out, coreChecks)
	return out
}
