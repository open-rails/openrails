package subscriptions

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/modules/delinquency"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// MRRView is a subscription's MRR and its risk.
type MRRView struct {
	MRR  *billing.SubscriptionMRR
	Risk *billing.MRRRisk
}

// mrrNamed is the named subscriptions' MRR facts at $3 ($1 the merchant, $2
// their ids).
var mrrNamed = mrrhistory.NowSQL("billing.mrr_log", "r.merchant_id = $1 AND r.subscription_id = ANY($2::uuid[])", "$3::timestamptz")

// mrrViewsSQL is each named subscription with a price: what it adds at $3
// and its end ahead from its facts (none before its first: its price's
// currency), a scheduled change of its MRR, and its open at-risk case.
// mrr_rows materializes the named subscriptions' mrr_log slice once so n, ni
// and c reuse it instead of scanning billing.mrr_log repeatedly.
var mrrViewsSQL = `WITH mrr_rows AS MATERIALIZED (
	SELECT r.merchant_id, r.subscription_id, r.subscription_item_id, r.customer_id, r.kind, r.occurred_at, r.id,
	       r.currency, r.product_id, r.price_id, r.mrr, r.action, r.cancel_type, r.decided_at, r.ends_at, r.risk_reason
	FROM billing.mrr_log r
	WHERE r.merchant_id = $1 AND r.subscription_id = ANY($2::uuid[]) AND r.occurred_at <= $3::timestamptz
),
n AS MATERIALIZED ` + mrrhistory.NowSQL("mrr_rows", "true", "$3::timestamptz") + `,
ni AS MATERIALIZED ` + mrrhistory.NowItemsSQL("mrr_rows", "true", "$3::timestamptz") + `
SELECT s.id, s.customer_id, COALESCE(n.currency, p.currency, '')::text, COALESCE(n.mrr, 0)::bigint, n.ends_at, x.amount::bigint, x.effective_at::timestamptz,
       c.entry_reason, c.since
FROM billing.subscriptions s
JOIN billing.prices p ON p.merchant_id = s.merchant_id AND p.id = s.price_id
LEFT JOIN n ON n.subscription_id = s.id
LEFT JOIN ` + mrrhistory.ScheduledChangesForSQL("ni", "$1", "$2::uuid[]") + ` x ON x.subscription_id = s.id
LEFT JOIN ` + mrrhistory.CaseSQL("mrr_rows", "true", "$3::timestamptz") + ` c ON c.subscription_id = s.id
WHERE s.merchant_id = $1 AND s.id = ANY($2::uuid[])`

// riskNamedSQL is the named subscriptions' reasons at risk at $3 and since
// when ($4-$6 the delinquent customers, currencies and onsets).
var riskNamedSQL = `SELECT r.subscription_id, r.reasons, r.since FROM ` + mrrhistory.RiskNowSQL(mrrNamed, "$4", "$5", "$6") + ` r`

// MRRViews reads the MRR of the merchant's subscriptions ids at at, each with
// its scheduled change and its risk: one with a price has a view, one
// without none. A cancellation at period end adds its MRR until its end,
// scheduled churn till then; risk's reasons are state's, its open case
// dates them, else state does (delinquency's from its customers' invoices).
func MRRViews(ctx context.Context, d *db.DB, merchantID uuid.UUID, ids []uuid.UUID, at time.Time) (map[uuid.UUID]MRRView, error) {
	out := make(map[uuid.UUID]MRRView, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	q := d.Gen(ctx).DBTX()
	rows, err := q.Query(ctx, mrrViewsSQL, merchantID, ids, at)
	if err != nil {
		return nil, err
	}
	type caseOf struct {
		reason string
		since  time.Time
	}
	cases := map[uuid.UUID]caseOf{}
	var owners []uuid.UUID
	for rows.Next() {
		var id, owner uuid.UUID
		var currency string
		var amount int64
		var ends, effective, since *time.Time
		var change *int64
		var reason *string
		if err := rows.Scan(&id, &owner, &currency, &amount, &ends, &change, &effective, &reason, &since); err != nil {
			rows.Close()
			return nil, err
		}
		money := moneyutil.Wire{}
		view := MRRView{MRR: &billing.SubscriptionMRR{Amount: money.Amount(amount, currency), Currency: catalog.Currency(currency)}}
		switch {
		case ends != nil && amount > 0:
			view.MRR.Scheduled = &billing.ScheduledMRR{Kind: billing.ScheduledMRRChurn, Amount: money.Amount(-amount, currency), EffectiveAt: ends.UTC()}
		case change != nil && effective != nil:
			kind := billing.ScheduledMRRExpansion
			if *change < 0 {
				kind = billing.ScheduledMRRContraction
			}
			view.MRR.Scheduled = &billing.ScheduledMRR{Kind: kind, Amount: money.Amount(*change, currency), EffectiveAt: effective.UTC()}
		}
		if money.Err != nil {
			rows.Close()
			return nil, money.Err
		}
		if reason != nil && since != nil {
			cases[id] = caseOf{reason: *reason, since: since.UTC()}
		}
		out[id] = view
		owners = append(owners, owner)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	statuses, err := delinquency.Read(ctx, d, owners, at)
	if err != nil {
		return nil, err
	}
	delinquent, currencies, onsets := delinquency.Delinquent(statuses)
	risks, err := q.Query(ctx, riskNamedSQL, merchantID, ids, at, delinquent, currencies, onsets)
	if err != nil {
		return nil, err
	}
	defer risks.Close()
	for risks.Next() {
		var id uuid.UUID
		var reasons []string
		var since *time.Time
		if err := risks.Scan(&id, &reasons, &since); err != nil {
			return nil, err
		}
		view, ok := out[id]
		if !ok || len(reasons) == 0 {
			continue
		}
		risk := &billing.MRRRisk{EntryReason: billing.MRRRiskReason(reasons[0]), Since: at.UTC()}
		if since != nil {
			risk.Since = since.UTC()
		}
		if c, ok := cases[id]; ok {
			risk.EntryReason, risk.Since = billing.MRRRiskReason(c.reason), c.since
		}
		for _, reason := range reasons {
			risk.Reasons = append(risk.Reasons, billing.MRRRiskReason(reason))
		}
		view.Risk = risk
		out[id] = view
	}
	return out, risks.Err()
}
