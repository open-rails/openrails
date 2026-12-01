package converge

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

// FindingDuplicateSubscription is a customer billed by two live subscriptions
// of one product or tier group: one record per duplicate, on its PSP's finding.
const FindingDuplicateSubscription = "consistency.subscription.duplicate"

// DuplicateSubject is the record a duplicate raises: it and the subscription
// it duplicates, so a dismissal holds for that pair only.
func DuplicateSubject(duplicate, kept uuid.UUID) string {
	return "duplicate:" + duplicate.String() + ":" + kept.String()
}

// duplicateSubscriptionFindings raises a record for each subscription that
// began after another live one of its customer's product or tier group: the
// earliest started is kept, each later one is its duplicate, with what it
// charged once the kept one had begun.
func duplicateSubscriptionFindings(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, rows []gen.ConDuplicateSubscriptionsRow) ([]ConvergeFinding, error) {
	var out []ConvergeFinding
	for i := 0; i < len(rows); {
		j := i + 1
		for j < len(rows) && rows[j].CustomerID == rows[i].CustomerID && rows[j].Slot == rows[i].Slot {
			j++
		}
		kept := rows[i]
		for _, dup := range rows[i+1 : j] {
			f, err := duplicateSubscriptionFinding(ctx, q, merchantID, dup, kept)
			if err != nil {
				return nil, err
			}
			out = append(out, f)
		}
		i = j
	}
	return out, nil
}

func duplicateSubscriptionFinding(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, dup, kept gen.ConDuplicateSubscriptionsRow) (ConvergeFinding, error) {
	charges, err := q.DuplicateSubscriptionCharges(ctx, gen.DuplicateSubscriptionChargesParams{MerchantID: merchantID, SubscriptionID: dup.ID, Since: kept.StartedAt})
	if err != nil {
		return ConvergeFinding{}, fmt.Errorf("con: duplicate subscription %s charges: %w", dup.ID, err)
	}
	listed := make([]map[string]any, 0, len(charges))
	totals, refundable := map[string]int64{}, map[string]int64{}
	refundableCount := 0
	for _, c := range charges {
		left := c.Amount - c.Returned
		canRefund := left > 0 && models.DerefStr(c.Rail) != string(models.RailCCBill)
		listed = append(listed, map[string]any{
			"payment_id": billing.PaymentID(c.ID).String(), "amount": strconv.FormatInt(c.Amount, 10), "returned": strconv.FormatInt(c.Returned, 10),
			"currency": c.Currency, "purchased_at": c.PurchasedAt.UTC().Format(time.RFC3339), "transaction_id": c.TransactionID, "refundable": canRefund,
		})
		totals[c.Currency] += c.Amount
		if canRefund {
			refundable[c.Currency] += left
			refundableCount++
		}
	}
	dupID, keptID := billing.SubscriptionID(dup.ID), billing.SubscriptionID(kept.ID)
	ev := map[string]any{
		"customer_id": dup.CustomerID.String(), "product_key": dup.ProductKey,
		"duplicate": duplicateLeg(dup), "kept": duplicateLeg(kept),
		"charges": listed, "charge_count": len(charges), "totals": amounts(totals),
		"refundable_count": refundableCount, "refundable_totals": amounts(refundable),
		recommend.EvidenceKey: recommend.CancelDuplicateRec(dupID, keptID).Map(),
	}
	psp := dup.PspID
	return ConvergeFinding{
		Type: FindingDuplicateSubscription, Shape: ShapeExcess, Class: ClassAdmin, Severity: SeverityHigh,
		SubjectKey: DuplicateSubject(dup.ID, kept.ID), Provider: "self", PSPID: &psp, Evidence: ev,
		RecommendedAction: fmt.Sprintf("Customer %s is billed for %s by %s, begun %s, and again by %s, begun %s: cancel %s and refund its %d charges since %s began, or dismiss this record.",
			dup.CustomerID, dup.ProductKey, keptID, kept.StartedAt.UTC().Format(time.DateOnly), dupID, dup.StartedAt.UTC().Format(time.DateOnly), dupID, refundableCount, keptID),
	}, nil
}

// duplicateLeg is one subscription of a duplicate pair as its record shows it.
func duplicateLeg(s gen.ConDuplicateSubscriptionsRow) map[string]any {
	leg := map[string]any{
		"subscription_id": billing.SubscriptionID(s.ID).String(), "psp_id": billing.PSPID(s.PspID).String(), "rail": s.Rail,
		"status": s.Status, "started_at": s.StartedAt.UTC().Format(time.RFC3339), "last_charge_at": nil,
		"rail_subscription_id": s.RailSubscriptionID, "amount": nil, "currency": s.ProviderCurrency,
	}
	if !s.LastChargeAt.IsZero() && s.LastChargeAt.Year() > 1 {
		leg["last_charge_at"] = s.LastChargeAt.UTC().Format(time.RFC3339)
	}
	if s.ProviderAmount != nil {
		leg["amount"] = strconv.FormatInt(*s.ProviderAmount, 10)
	}
	return leg
}

// amounts spells per-currency totals as decimal strings of micros.
func amounts(byCurrency map[string]int64) map[string]string {
	out := make(map[string]string, len(byCurrency))
	for c, n := range byCurrency {
		out[c] = strconv.FormatInt(n, 10)
	}
	return out
}
