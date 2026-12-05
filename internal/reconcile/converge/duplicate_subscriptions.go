package converge

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// DuplicateSubject is the record of a duplicate pair: both subscriptions,
// the lower id first, so a dismissal holds for that pair whichever of them a
// read later finds began first.
func DuplicateSubject(a, b uuid.UUID) string {
	if a.String() > b.String() {
		a, b = b, a
	}
	return "duplicate:" + a.String() + ":" + b.String()
}

// duplicateSubscriptionFindings raises a record for each subscription that
// began after another live one giving its account the same thing: the
// earliest such one begun before it is kept, and the record names it, how
// they match (one customer, or customers sharing an email) and what the later
// one charged once the kept one had begun.
func duplicateSubscriptionFindings(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, rows []gen.ConDuplicateSubscriptionsRow) ([]ConvergeFinding, error) {
	var out []ConvergeFinding
	for i, dup := range rows {
		for _, kept := range rows[:i] {
			match := duplicateMatch(dup, kept)
			if match == "" {
				continue
			}
			f, err := duplicateSubscriptionFinding(ctx, q, merchantID, dup, kept, match)
			if err != nil {
				return nil, err
			}
			out = append(out, f)
			break
		}
	}
	return out, nil
}

// duplicateMatch is how a and b bill one account for the same thing:
// "customer" (one customer) or "email" (customers sharing an email); "" when
// they do not.
func duplicateMatch(a, b gen.ConDuplicateSubscriptionsRow) string {
	same := a.ProductID == b.ProductID || (a.TierGroup != nil && b.TierGroup != nil && *a.TierGroup == *b.TierGroup) ||
		slices.ContainsFunc(a.Entitlements, func(e string) bool { return slices.Contains(b.Entitlements, e) })
	switch {
	case !same:
		return ""
	case a.CustomerID == b.CustomerID:
		return "customer"
	case a.Email != nil && *a.Email != "" && b.Email != nil && *a.Email == *b.Email:
		return "email"
	}
	return ""
}

func duplicateSubscriptionFinding(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, dup, kept gen.ConDuplicateSubscriptionsRow, match string) (ConvergeFinding, error) {
	charges, err := q.DuplicateSubscriptionCharges(ctx, gen.DuplicateSubscriptionChargesParams{MerchantID: merchantID, SubscriptionID: dup.ID, Since: kept.StartedAt})
	if err != nil {
		return ConvergeFinding{}, fmt.Errorf("con: duplicate subscription %s charges: %w", dup.ID, err)
	}
	// DataLink refunds a CCBill subscription's one charge, whole
	// (intents.CCBillRefundTarget): its charges are counted whenever made.
	ccbillOne := false
	if dup.Rail == string(models.RailCCBill) && strings.TrimSpace(models.DerefStr(dup.RailSubscriptionID)) != "" {
		n, err := q.CountSubscriptionCharges(ctx, gen.CountSubscriptionChargesParams{MerchantID: merchantID, SubscriptionID: dup.ID})
		if err != nil {
			return ConvergeFinding{}, fmt.Errorf("con: duplicate subscription %s charge count: %w", dup.ID, err)
		}
		ccbillOne = n == 1
	}
	listed := make([]map[string]any, 0, len(charges))
	totals, refundable := map[string]int64{}, map[string]int64{}
	refundableCount := 0
	for _, c := range charges {
		left := c.Amount - c.Returned
		canRefund := left > 0 && (models.DerefStr(c.Rail) != string(models.RailCCBill) || ccbillOne && c.Returned == 0)
		listed = append(listed, map[string]any{
			"payment_id": billing.PaymentID(c.ID).String(), "amount": string(moneyutil.FormatWire(c.Amount, c.Currency)), "returned": string(moneyutil.FormatWire(c.Returned, c.Currency)),
			"currency": c.Currency, "purchased_at": c.OccurredAt.UTC().Format(time.RFC3339), "transaction_id": c.TransactionID, "refundable": canRefund,
		})
		totals[c.Currency] += c.Amount
		if canRefund {
			refundable[c.Currency] += left
			refundableCount++
		}
	}
	dupID, keptID := billing.SubscriptionID(dup.ID), billing.SubscriptionID(kept.ID)
	ev := map[string]any{
		"customer_id": dup.CustomerID.String(), "product_key": dup.ProductKey, "match": match,
		"duplicate": duplicateLeg(dup), "kept": duplicateLeg(kept),
		"charges": listed, "charge_count": len(charges), "totals": amounts(totals),
		"refundable_count": refundableCount, "refundable_totals": amounts(refundable),
		recommend.EvidenceKey: recommend.CancelDuplicateRec(dupID, keptID).Map(),
	}
	psp := dup.PspID
	return ConvergeFinding{
		Kind: KindDuplicateSub, Shape: ShapeExcess, Class: ClassAdmin, Severity: SeverityHigh,
		SubjectKey: DuplicateSubject(dup.ID, kept.ID), Provider: "self", PSPID: &psp, Evidence: ev,
		RecommendedAction: fmt.Sprintf("One account (matched by %s) is billed for %s by %s, begun %s, and again by %s, begun %s: cancel %s and refund its %d charges since %s began, or dismiss this record.",
			match, dup.ProductKey, keptID, kept.StartedAt.UTC().Format(time.DateOnly), dupID, dup.StartedAt.UTC().Format(time.DateOnly), dupID, refundableCount, keptID),
	}, nil
}

// duplicateLeg is one subscription of a duplicate pair as its record shows it.
func duplicateLeg(s gen.ConDuplicateSubscriptionsRow) map[string]any {
	leg := map[string]any{
		"subscription_id": billing.SubscriptionID(s.ID).String(), "psp_id": billing.PSPID(s.PspID).String(), "rail": s.Rail,
		"customer_id": s.CustomerID.String(), "product_key": s.ProductKey,
		"status": s.Status, "started_at": s.StartedAt.UTC().Format(time.RFC3339), "last_charge_at": nil,
		"rail_subscription_id": s.RailSubscriptionID, "amount": nil, "currency": s.ProviderCurrency,
	}
	if s.LastChargeAt.Year() > 1 {
		leg["last_charge_at"] = s.LastChargeAt.UTC().Format(time.RFC3339)
	}
	if s.ProviderAmount != nil {
		leg["amount"] = string(moneyutil.FormatWire(*s.ProviderAmount, models.DerefStr(s.ProviderCurrency)))
	}
	return leg
}

// amounts spells per-currency totals as major-unit decimal strings.
func amounts(byCurrency map[string]int64) map[string]string {
	out := make(map[string]string, len(byCurrency))
	for c, n := range byCurrency {
		out[c] = string(moneyutil.FormatWire(n, c))
	}
	return out
}
