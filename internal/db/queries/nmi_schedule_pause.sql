-- Whether the subscription's latest NMI schedule pause, sent or queued, was a
-- pause (false: a resume, or none).
-- name: NMISchedulePaused :one
SELECT COALESCE((
    SELECT (i.payload ->> 'paused')::boolean FROM billing.provider_intents i
    WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.subscription_id = sqlc.arg(subscription_id)::uuid
      AND i.intent_type = 'nmi_schedule_pause' AND i.status NOT IN ('failed_terminal', 'superseded', 'expired')
    ORDER BY i.created_at DESC, i.id DESC LIMIT 1), false)::boolean AS paused;
