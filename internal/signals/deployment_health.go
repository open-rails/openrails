package signals

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// ErrInvalidDeploymentHealthWindow is returned when the requested `last`
// window for deployment payment health is not one of "1h", "24h", or "7d".
var ErrInvalidDeploymentHealthWindow = errors.New(`last must be one of "1h", "24h", or "7d"`)

// ParseDeploymentHealthWindow validates and resolves a trailing window label.
// Empty defaults to "24h".
func ParseDeploymentHealthWindow(last string) (string, time.Duration, error) {
	switch strings.TrimSpace(last) {
	case "", "24h":
		return "24h", 24 * time.Hour, nil
	case "1h":
		return "1h", time.Hour, nil
	case "7d":
		return "7d", 7 * 24 * time.Hour, nil
	default:
		return "", 0, ErrInvalidDeploymentHealthWindow
	}
}

const deploymentRailHealthSQL = `
SELECT a.rail::text AS rail,
       COUNT(*)::bigint AS attempts,
       COUNT(*) FILTER (WHERE a.outcome = 'approved')::bigint AS approved,
       COUNT(*) FILTER (WHERE a.outcome = 'declined')::bigint AS declined,
       COUNT(*) FILTER (WHERE a.outcome = 'refused')::bigint AS refused,
       COUNT(*) FILTER (WHERE a.outcome = 'error')::bigint AS errors,
       COUNT(DISTINCT a.merchant_id) FILTER (WHERE a.outcome = 'error')::bigint AS affected_merchants
FROM billing.payment_attempts a
WHERE a.attempted_at >= $1
  AND a.attempted_at < $2
GROUP BY a.rail
ORDER BY errors DESC, attempts DESC, a.rail ASC`

const deploymentPortalHealthSQL = `
SELECT split_part(c.subject, ':', 2)::text AS driver,
       split_part(c.subject, ':', 3)::text AS reason,
       COALESCE(SUM(c.count), 0)::bigint AS failures,
       COUNT(DISTINCT c.merchant_id)::bigint AS affected_merchants
FROM billing.signal_counts c
WHERE c.merchant_id IS NOT NULL
  AND c.signal = $1
  AND c.hour_at >= $2
  AND c.hour_at < $3
  AND c.count > 0
  AND split_part(c.subject, ':', 2) <> ''
  AND split_part(c.subject, ':', 3) <> ''
GROUP BY 1, 2
ORDER BY failures DESC, 1 ASC, 2 ASC`

const deploymentCheckoutFunnelSQL = `
SELECT CASE
           WHEN o.embedded THEN 'embedded'
           WHEN o.pay_url_secret_hash IS NOT NULL THEN 'pay_url'
           ELSE 'direct'
       END::text AS surface,
       COUNT(*)::bigint AS created,
       COUNT(*) FILTER (WHERE o.opened_at IS NOT NULL OR o.submitted_at IS NOT NULL OR o.completed_at IS NOT NULL)::bigint AS opened,
       COUNT(*) FILTER (WHERE o.submitted_at IS NOT NULL OR o.completed_at IS NOT NULL)::bigint AS submitted,
       COUNT(*) FILTER (WHERE o.status = 'complete')::bigint AS paid
FROM billing.checkout_sessions o
WHERE o.status <> 'draft'
  AND o.created_at >= $1
  AND o.created_at < $2
GROUP BY 1
ORDER BY 1 ASC`

const deploymentDegradedMerchantsSQL = `
WITH attempt_stats AS (
    SELECT a.merchant_id,
           COUNT(*)::bigint AS attempts,
           COUNT(*) FILTER (WHERE a.outcome = 'error')::bigint AS errors
    FROM billing.payment_attempts a
    WHERE a.attempted_at >= $1
      AND a.attempted_at < $2
    GROUP BY a.merchant_id
),
portal_stats AS (
    SELECT c.merchant_id,
           COALESCE(SUM(c.count), 0)::bigint AS portal_failures
    FROM billing.signal_counts c
    WHERE c.merchant_id IS NOT NULL
      AND c.signal = $3
      AND c.hour_at >= $4
      AND c.hour_at < $5
      AND c.count > 0
    GROUP BY c.merchant_id
)
SELECT m.id,
       m.slug::text AS merchant_slug,
       COALESCE(a.attempts, 0)::bigint AS attempts,
       COALESCE(a.errors, 0)::bigint AS errors,
       COALESCE(p.portal_failures, 0)::bigint AS portal_failures
FROM billing.merchants m
LEFT JOIN attempt_stats a ON a.merchant_id = m.id
LEFT JOIN portal_stats p ON p.merchant_id = m.id
WHERE m.deleted_at IS NULL
  AND (COALESCE(a.errors, 0) > 0 OR COALESCE(p.portal_failures, 0) > 0)
ORDER BY (COALESCE(a.errors, 0) + COALESCE(p.portal_failures, 0)) DESC,
         CASE WHEN COALESCE(a.attempts, 0) > 0
              THEN COALESCE(a.errors, 0)::double precision / a.attempts::double precision
              ELSE 0
         END DESC,
         m.slug ASC
LIMIT 20`

// DeploymentPaymentHealth reads the cross-merchant payment and portal health
// rollup over the requested trailing window ("1h", "24h" default, or "7d").
// It contains zero PII and runs directory-scoped read-only aggregate queries.
func DeploymentPaymentHealth(ctx context.Context, d *db.DB, now time.Time, last string) (billing.DeploymentPaymentHealth, error) {
	if d == nil {
		return billing.DeploymentPaymentHealth{}, fmt.Errorf("signals: deployment payment health requires a database")
	}
	return DeploymentPaymentHealthWithQueries(ctx, d.ReadGenDirectory(), now, last)
}

// DeploymentPaymentHealthWithQueries runs the deployment payment health rollup
// against q. Exported for database-free route tests.
func DeploymentPaymentHealthWithQueries(ctx context.Context, q *gen.Queries, now time.Time, last string) (billing.DeploymentPaymentHealth, error) {
	label, dur, err := ParseDeploymentHealthWindow(last)
	if err != nil {
		return billing.DeploymentPaymentHealth{}, err
	}
	to := now.UTC()
	from := to.Add(-dur)
	sigFrom := from.Truncate(time.Hour)
	sigUntil := to.Truncate(time.Hour).Add(time.Hour)

	out := billing.DeploymentPaymentHealth{
		Window: billing.DeploymentPaymentHealthWindow{
			From: from,
			To:   to,
			Last: label,
		},
		Rails:             make([]billing.DeploymentRailHealth, 0),
		PortalFailures:    make([]billing.DeploymentPortalFailureSummary, 0),
		CheckoutFunnel:    make([]billing.DeploymentSurfaceFunnel, 0),
		DegradedMerchants: make([]billing.DeploymentDegradedMerchant, 0),
	}

	if out.Rails, err = queryDeploymentRails(ctx, q, from, to); err != nil {
		return billing.DeploymentPaymentHealth{}, fmt.Errorf("rail health: %w", err)
	}
	if out.PortalFailures, err = queryDeploymentPortalFailures(ctx, q, sigFrom, sigUntil); err != nil {
		return billing.DeploymentPaymentHealth{}, fmt.Errorf("portal failures: %w", err)
	}
	if out.CheckoutFunnel, err = queryDeploymentCheckoutFunnel(ctx, q, from, to); err != nil {
		return billing.DeploymentPaymentHealth{}, fmt.Errorf("checkout funnel: %w", err)
	}
	if out.DegradedMerchants, err = queryDeploymentDegradedMerchants(ctx, q, from, to, sigFrom, sigUntil); err != nil {
		return billing.DeploymentPaymentHealth{}, fmt.Errorf("degraded merchants: %w", err)
	}
	return out, nil
}

func queryDeploymentRails(ctx context.Context, q *gen.Queries, from, to time.Time) ([]billing.DeploymentRailHealth, error) {
	rows, err := q.DBTX().Query(ctx, deploymentRailHealthSQL, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]billing.DeploymentRailHealth, 0)
	for rows.Next() {
		var rail string
		var item billing.DeploymentRailHealth
		if err := rows.Scan(&rail, &item.Attempts, &item.Approved, &item.Declined, &item.Refused, &item.Errors, &item.AffectedMerchants); err != nil {
			return nil, err
		}
		item.Rail = billing.Rail(rail)
		if item.Attempts > 0 {
			item.ErrorRate = float64(item.Errors) / float64(item.Attempts)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func queryDeploymentPortalFailures(ctx context.Context, q *gen.Queries, sigFrom, sigUntil time.Time) ([]billing.DeploymentPortalFailureSummary, error) {
	rows, err := q.DBTX().Query(ctx, deploymentPortalHealthSQL, SignalPortalClientFailure, sigFrom, sigUntil)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]billing.DeploymentPortalFailureSummary, 0)
	for rows.Next() {
		var driver, reason string
		var item billing.DeploymentPortalFailureSummary
		if err := rows.Scan(&driver, &reason, &item.Failures, &item.AffectedMerchants); err != nil {
			return nil, err
		}
		item.Driver = billing.PortalFailureDriver(driver)
		item.Reason = billing.PortalFailureReason(reason)
		out = append(out, item)
	}
	return out, rows.Err()
}

func queryDeploymentCheckoutFunnel(ctx context.Context, q *gen.Queries, from, to time.Time) ([]billing.DeploymentSurfaceFunnel, error) {
	rows, err := q.DBTX().Query(ctx, deploymentCheckoutFunnelSQL, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]billing.DeploymentSurfaceFunnel, 0)
	for rows.Next() {
		var surface string
		var item billing.DeploymentSurfaceFunnel
		if err := rows.Scan(&surface, &item.Created, &item.Opened, &item.Submitted, &item.Paid); err != nil {
			return nil, err
		}
		item.Surface = billing.PortalFailureSurface(surface)
		if item.Opened > 0 {
			item.SubmissionRate = float64(item.Submitted) / float64(item.Opened)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func queryDeploymentDegradedMerchants(ctx context.Context, q *gen.Queries, from, to, sigFrom, sigUntil time.Time) ([]billing.DeploymentDegradedMerchant, error) {
	rows, err := q.DBTX().Query(ctx, deploymentDegradedMerchantsSQL, from, to, SignalPortalClientFailure, sigFrom, sigUntil)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]billing.DeploymentDegradedMerchant, 0)
	for rows.Next() {
		var id uuid.UUID
		var item billing.DeploymentDegradedMerchant
		if err := rows.Scan(&id, &item.MerchantSlug, &item.Attempts, &item.Errors, &item.PortalFailures); err != nil {
			return nil, err
		}
		item.MerchantID = billing.MerchantID(id)
		if item.Attempts > 0 {
			item.ErrorRate = float64(item.Errors) / float64(item.Attempts)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
