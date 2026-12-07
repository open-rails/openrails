package signals

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
)

const (
	deploymentWindow = time.Hour

	// Rule 1 (deployment.portal_degraded) thresholds over trailing 1h.
	deploymentPortalMultiMerchantMinMerchants int64 = 2
	deploymentPortalMultiMerchantMinFailures  int64 = 5
	deploymentPortalSingleMerchantMinFailures int64 = 15
	deploymentPortalClearBelow                int64 = 2

	// Rule 2 (deployment.payments_failing) thresholds over trailing 1h.
	deploymentPaymentsMinVolume                 int64 = 20
	deploymentPaymentsMultiMerchantMinMerchants int64 = 2
	deploymentPaymentsMultiMerchantRaisePct     int64 = 5
	deploymentPaymentsSingleMerchantRaisePct    int64 = 15
	deploymentPaymentsClearRatePct              int64 = 2
	deploymentPaymentsClearMinErrors            int64 = 2
)

type deploymentPortalReading struct {
	Driver            string
	Reason            string
	TotalFailures     int64
	DistinctMerchants int64
}

type deploymentRailReading struct {
	Rail              string
	Total             int64
	ErrorCount        int64
	DistinctMerchants int64
}

func (r deploymentPortalReading) shouldRaise() bool {
	return (r.DistinctMerchants >= deploymentPortalMultiMerchantMinMerchants &&
		r.TotalFailures >= deploymentPortalMultiMerchantMinFailures) ||
		r.TotalFailures >= deploymentPortalSingleMerchantMinFailures
}

func (r deploymentPortalReading) shouldClear() bool {
	return r.TotalFailures < deploymentPortalClearBelow
}

func (r deploymentRailReading) shouldRaise() bool {
	if r.Total < deploymentPaymentsMinVolume {
		return false
	}
	if r.DistinctMerchants >= deploymentPaymentsMultiMerchantMinMerchants &&
		r.ErrorCount*100 > deploymentPaymentsMultiMerchantRaisePct*r.Total {
		return true
	}
	return r.ErrorCount*100 > deploymentPaymentsSingleMerchantRaisePct*r.Total
}

func (r deploymentRailReading) shouldClear() bool {
	if r.Total <= 0 || r.ErrorCount < deploymentPaymentsClearMinErrors {
		return true
	}
	return r.ErrorCount*100 < deploymentPaymentsClearRatePct*r.Total
}

const deploymentPortalFailuresRuleSQL = `
SELECT split_part(c.subject, ':', 2)::text AS driver,
       split_part(c.subject, ':', 3)::text AS reason,
       COALESCE(SUM(c.count), 0)::bigint AS total_failures,
       COUNT(DISTINCT c.merchant_id)::bigint AS distinct_merchants
FROM billing.signal_counts c
WHERE c.merchant_id IS NOT NULL
  AND c.signal = $1
  AND c.hour_at >= $2
  AND c.hour_at < $3
  AND c.count > 0
  AND split_part(c.subject, ':', 2) <> ''
  AND split_part(c.subject, ':', 3) <> ''
GROUP BY 1, 2
ORDER BY 1, 2`

const deploymentPaymentsRuleSQL = `
SELECT a.rail::text AS rail,
       COUNT(*)::bigint AS total,
       COUNT(*) FILTER (WHERE a.outcome = 'error')::bigint AS error_count,
       COUNT(DISTINCT a.merchant_id) FILTER (WHERE a.outcome = 'error')::bigint AS distinct_merchants
FROM billing.payment_attempts a
WHERE a.attempted_at >= $1
  AND a.attempted_at < $2
GROUP BY a.rail
ORDER BY a.rail`

const listOpenDeploymentIncidentSubjectsSQL = `
SELECT subject
FROM billing.incidents
WHERE merchant_id IS NULL
  AND type = $1
  AND state <> 'resolved'
ORDER BY subject`

// EvaluateDeployment evaluates cross-merchant deployment-level payment and
// portal outage rules over the trailing hour using directory-scoped aggregate
// queries (no per-merchant loop).
func EvaluateDeployment(ctx context.Context, d *db.DB, now time.Time) error {
	if d == nil {
		return fmt.Errorf("signals: deployment evaluation requires a database")
	}
	return evaluateDeployment(ctx, d.GenDirectory(), now)
}

func evaluateDeployment(ctx context.Context, q *gen.Queries, now time.Time) error {
	now = now.UTC()
	if err := evaluateDeploymentPortal(ctx, q, now); err != nil {
		return fmt.Errorf("deployment portal rule: %w", err)
	}
	if err := evaluateDeploymentPayments(ctx, q, now); err != nil {
		return fmt.Errorf("deployment payments rule: %w", err)
	}
	return nil
}

func evaluateDeploymentPortal(ctx context.Context, q *gen.Queries, now time.Time) error {
	from := now.Add(-deploymentWindow).Truncate(time.Hour)
	until := now.Truncate(time.Hour).Add(time.Hour)
	rows, err := q.DBTX().Query(ctx, deploymentPortalFailuresRuleSQL, SignalPortalClientFailure, from, until)
	if err != nil {
		return fmt.Errorf("query portal failures: %w", err)
	}
	defer rows.Close()

	readings := map[string]deploymentPortalReading{}
	for rows.Next() {
		var r deploymentPortalReading
		if err := rows.Scan(&r.Driver, &r.Reason, &r.TotalFailures, &r.DistinctMerchants); err != nil {
			return fmt.Errorf("scan portal failures: %w", err)
		}
		readings[r.Driver+":"+r.Reason] = r
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate portal failures: %w", err)
	}

	open, err := listOpenDeploymentIncidentSubjects(ctx, q, incidents.DeploymentPortalDegraded)
	if err != nil {
		return fmt.Errorf("list open incidents: %w", err)
	}

	subjects := unionSubjects(readings, open)
	for _, subject := range subjects {
		r := readings[subject]
		switch {
		case r.shouldRaise():
			raw, err := json.Marshal(map[string]any{
				"rule":               "deployment_portal_degraded",
				"signal":             SignalPortalClientFailure,
				"driver":             r.Driver,
				"reason":             r.Reason,
				"window_minutes":     int64(deploymentWindow / time.Minute),
				"total_failures":     r.TotalFailures,
				"distinct_merchants": r.DistinctMerchants,
			})
			if err != nil {
				return err
			}
			action := fmt.Sprintf("%d client-side payment portal failures for %s across %d merchant(s) in the last hour: check the hosted payment page, billing-ui assets, CSP headers, and provider scripts. It resolves once fewer than %d occur in an hour.",
				r.TotalFailures, subject, r.DistinctMerchants, deploymentPortalClearBelow)
			if _, err := incidents.Raise(ctx, q, incidents.Incident{
				Type:     incidents.DeploymentPortalDegraded,
				Subject:  subject,
				Severity: incidents.Critical,
				Action:   action,
				Evidence: raw,
			}); err != nil {
				return fmt.Errorf("raise %s: %w", subject, err)
			}
		case !open[subject] || !r.shouldClear():
			// Not raised, or still held above clear threshold.
		default:
			if _, err := incidents.Resolve(ctx, q, uuid.Nil, incidents.DeploymentPortalDegraded, nil, subject); err != nil {
				return fmt.Errorf("resolve %s: %w", subject, err)
			}
		}
	}
	return nil
}

func evaluateDeploymentPayments(ctx context.Context, q *gen.Queries, now time.Time) error {
	from := now.Add(-deploymentWindow)
	rows, err := q.DBTX().Query(ctx, deploymentPaymentsRuleSQL, from, now)
	if err != nil {
		return fmt.Errorf("query payment attempts: %w", err)
	}
	defer rows.Close()

	readings := map[string]deploymentRailReading{}
	for rows.Next() {
		var r deploymentRailReading
		if err := rows.Scan(&r.Rail, &r.Total, &r.ErrorCount, &r.DistinctMerchants); err != nil {
			return fmt.Errorf("scan payment attempts: %w", err)
		}
		readings[r.Rail] = r
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate payment attempts: %w", err)
	}

	open, err := listOpenDeploymentIncidentSubjects(ctx, q, incidents.DeploymentPaymentsFailing)
	if err != nil {
		return fmt.Errorf("list open incidents: %w", err)
	}

	subjects := unionSubjects(readings, open)
	for _, rail := range subjects {
		r := readings[rail]
		switch {
		case r.shouldRaise():
			errRate := float64(r.ErrorCount) / float64(r.Total)
			raw, err := json.Marshal(map[string]any{
				"rule":               "deployment_payments_failing",
				"rail":               r.Rail,
				"window_minutes":     int64(deploymentWindow / time.Minute),
				"total":              r.Total,
				"error_count":        r.ErrorCount,
				"error_rate":         errRate,
				"rate":               rate(Value{N: r.ErrorCount, Of: r.Total}),
				"distinct_merchants": r.DistinctMerchants,
			})
			if err != nil {
				return err
			}
			action := fmt.Sprintf("%d of %d attempts (%s) on %s errored across %d merchant(s) in the last hour: check the rail's status, shared gateway configuration, and network connectivity. It resolves once the error rate falls below %d%% or fewer than %d errors occur.",
				r.ErrorCount, r.Total, rate(Value{N: r.ErrorCount, Of: r.Total}), rail, r.DistinctMerchants, deploymentPaymentsClearRatePct, deploymentPaymentsClearMinErrors)
			if _, err := incidents.Raise(ctx, q, incidents.Incident{
				Type:     incidents.DeploymentPaymentsFailing,
				Subject:  rail,
				Severity: incidents.Critical,
				Action:   action,
				Evidence: raw,
			}); err != nil {
				return fmt.Errorf("raise %s: %w", rail, err)
			}
		case !open[rail] || !r.shouldClear():
			// Not raised, or still held above clear threshold.
		default:
			if _, err := incidents.Resolve(ctx, q, uuid.Nil, incidents.DeploymentPaymentsFailing, nil, rail); err != nil {
				return fmt.Errorf("resolve %s: %w", rail, err)
			}
		}
	}
	return nil
}

func listOpenDeploymentIncidentSubjects(ctx context.Context, q *gen.Queries, incidentType string) (map[string]bool, error) {
	rows, err := q.DBTX().Query(ctx, listOpenDeploymentIncidentSubjectsSQL, incidentType)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var subject string
		if err := rows.Scan(&subject); err != nil {
			return nil, err
		}
		out[subject] = true
	}
	return out, rows.Err()
}

func unionSubjects[V any](readings map[string]V, open map[string]bool) []string {
	subjects := make([]string, 0, len(readings)+len(open))
	for s := range readings {
		subjects = append(subjects, s)
	}
	for s := range open {
		if _, ok := readings[s]; !ok {
			subjects = append(subjects, s)
		}
	}
	slices.Sort(subjects)
	return subjects
}
