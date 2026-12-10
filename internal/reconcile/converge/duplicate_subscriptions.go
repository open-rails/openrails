package converge

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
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
func duplicateSubscriptionFindings(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, rows []gen.ConDuplicateSubscriptionsRow, now time.Time) ([]ConvergeFinding, error) {
	var out []ConvergeFinding
	for i, dup := range rows {
		for _, kept := range rows[:i] {
			match := duplicateMatch(dup, kept)
			if match == "" {
				continue
			}
			f, err := duplicateSubscriptionFinding(ctx, q, merchantID, dup, kept, match, now)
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

func duplicateSubscriptionFinding(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, dup, kept gen.ConDuplicateSubscriptionsRow, match string, now time.Time) (ConvergeFinding, error) {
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
	inputs := make([]reconcile.BlastRadiusInput, len(charges))
	for i, c := range charges {
		inputs[i] = reconcile.BlastRadiusInput{
			ID:            c.ID,
			Amount:        c.Amount,
			Returned:      c.Returned,
			Currency:      c.Currency,
			OccurredAt:    c.OccurredAt.UTC(),
			Rail:          models.DerefStr(c.Rail),
			TransactionID: c.TransactionID,
		}
	}
	refundCutoff := now.UTC().Add(-reconcile.IncidentRefundWindow)
	blast := reconcile.BuildBlastRadius(inputs, ccbillOne, true, refundCutoff)
	var latestRefundableID billing.PaymentID
	if blast.LatestTargeted != nil {
		latestRefundableID = blast.LatestTargeted.PaymentID
	}
	dupID, keptID := billing.SubscriptionID(dup.ID), billing.SubscriptionID(kept.ID)
	recommendedAction := duplicateRecommendedAction(blast.RefundableCount)
	ev := map[string]any{
		"drift_class": string(reconcile.DriftClassDuplicateBilling),
		"customer_id": dup.CustomerID.String(), "product_key": dup.ProductKey, "match": match,
		"duplicate": duplicateLeg(dup), "kept": duplicateLeg(kept),
		"local_subscription": reconcile.LocalSubscriptionSnapshot{
			SubscriptionID: dupID,
			Status:         dup.Status,
			Amount:         dup.ProviderAmount,
			Currency:       models.DerefStr(dup.ProviderCurrency),
		}.EvidenceMap(),
		"blast_radius": blast.EvidenceMap(),
		"charges":      blast.LegacyChargeList(), "charge_count": blast.ChargeCount, "totals": amounts(blast.Totals),
		"refund_scope": "latest", "refundable_count": blast.RefundableCount, "refundable_totals": amounts(blast.RefundableTotals),
	}
	recommend.DuplicateSubscriptionOffers(
		dupID, keptID, billing.PSPID(dup.PspID), strings.TrimSpace(models.DerefStr(dup.RailSubscriptionID)),
		latestRefundableID, recommendedAction,
	).Apply(ev)
	if psEv := duplicateProviderSnapshot(dup).EvidenceMap(); psEv != nil {
		ev["provider_schedule"] = psEv
	}
	var action string
	if blast.RefundableCount > 0 {
		action = fmt.Sprintf("One account (matched by %s) is billed for %s by %s, begun %s, and again by %s, begun %s: cancel %s and refund its most recent charge within the last month (cancel_and_refund), cancel only its schedule without refunding (cancel_provider_schedule), or dismiss this record.",
			match, dup.ProductKey, keptID, kept.StartedAt.UTC().Format(time.DateOnly), dupID, dup.StartedAt.UTC().Format(time.DateOnly), dupID)
	} else {
		action = fmt.Sprintf("One account (matched by %s) is billed for %s by %s, begun %s, and again by %s, begun %s: cancel %s without refunding (cancel_provider_schedule or cancel_and_refund), or dismiss this record.",
			match, dup.ProductKey, keptID, kept.StartedAt.UTC().Format(time.DateOnly), dupID, dup.StartedAt.UTC().Format(time.DateOnly), dupID)
	}
	psp := dup.PspID
	return ConvergeFinding{
		Kind: KindDuplicateSub, Shape: ShapeExcess, Class: ClassAdmin, Severity: SeverityHigh,
		SubjectKey: DuplicateSubject(dup.ID, kept.ID), Provider: "self", PSPID: &psp, Evidence: ev,
		RecommendedAction: action,
	}, nil
}

func duplicateProviderSnapshot(s gen.ConDuplicateSubscriptionsRow) reconcile.ProviderScheduleSnapshot {
	return reconcile.ProviderScheduleSnapshot{
		PSPID:              s.PspID,
		Rail:               s.Rail,
		RailSubscriptionID: strings.TrimSpace(models.DerefStr(s.RailSubscriptionID)),
		Status:             models.DerefStr(s.ProviderStatus),
		RawStatus:          models.DerefStr(s.ProviderRawStatus),
		Amount:             s.ProviderScheduleAmount,
		RawAmount:          models.DerefStr(s.ProviderScheduleRawAmount),
		Currency:           models.DerefStr(s.ProviderScheduleCurrency),
		IntervalDays:       s.ProviderIntervalDays,
		IntervalMonths:     s.ProviderIntervalMonths,
		NextBillingAt:      s.ProviderNextBillingAt,
		ObservedAt:         s.ProviderObservedAt,
	}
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
		leg["amount"] = strconv.FormatInt(*s.ProviderAmount, 10)
	}
	if psEv := duplicateProviderSnapshot(s).EvidenceMap(); psEv != nil {
		leg["provider_schedule"] = psEv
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
