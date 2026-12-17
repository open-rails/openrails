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
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/reconcile"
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

func sortDuplicateCandidates(rows []gen.ConDuplicateSubscriptionsRow) []gen.ConDuplicateSubscriptionsRow {
	ordered := slices.Clone(rows)
	slices.SortStableFunc(ordered, func(a, b gen.ConDuplicateSubscriptionsRow) int {
		aActive := a.Status == string(models.StatusActive)
		bActive := b.Status == string(models.StatusActive)
		if aActive != bActive {
			if aActive {
				return -1
			}
			return 1
		}
		if !a.StartedAt.Equal(b.StartedAt) {
			if a.StartedAt.Before(b.StartedAt) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID.String(), b.ID.String())
	})
	return ordered
}

// duplicateSubscriptionFindings raises a record for each duplicate live
// subscription giving its account the same thing: healthy active subscriptions
// are preferred as the kept winner ahead of past_due ones, breaking ties by
// earliest started_at and id.
func duplicateSubscriptionFindings(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, rows []gen.ConDuplicateSubscriptionsRow, now time.Time) ([]ConvergeFinding, error) {
	ordered := sortDuplicateCandidates(rows)
	var out []ConvergeFinding
	for i, dup := range ordered {
		for _, kept := range ordered[:i] {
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

// sameProductGroup reports whether two subscriptions cover the same product,
// non-empty tier group, or overlapping entitlements.
func sameProductGroup(prodA, prodB uuid.UUID, tierA, tierB *string, entA, entB []string) bool {
	if prodA == prodB {
		return true
	}
	if tierA != nil && tierB != nil && *tierA != "" && *tierA == *tierB {
		return true
	}
	return slices.ContainsFunc(entA, func(e string) bool { return slices.Contains(entB, e) })
}

func sameCoveredProductGroup(a, b gen.ConDuplicateSubscriptionsRow) bool {
	if sameProductGroup(a.ProductID, b.ProductID, a.TierGroup, b.TierGroup, a.Entitlements, b.Entitlements) {
		return true
	}
	if slices.ContainsFunc(a.CoveredProductIds, func(p uuid.UUID) bool { return slices.Contains(b.CoveredProductIds, p) }) {
		return true
	}
	return slices.ContainsFunc(a.CoveredTierGroups, func(tg string) bool { return tg != "" && slices.Contains(b.CoveredTierGroups, tg) })
}

// duplicateMatch is how a and b bill one account for the same thing:
// "customer" (one customer) or "email" (customers sharing an email); "" when
// they do not.
func duplicateMatch(a, b gen.ConDuplicateSubscriptionsRow) string {
	if !sameCoveredProductGroup(a, b) {
		return ""
	}
	switch {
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
	keptCurrency := duplicateRowCurrency(kept)
	dupCurrency := duplicateRowCurrency(dup)
	if dupCurrency == "" && len(charges) > 0 {
		dupCurrency = moneyutil.NormalizeCurrency(charges[0].Currency)
	}
	overlap := computeDuplicateOverlapBreakdown(charges, keptCurrency, ccbillOne, now)
	blastEv := blast.EvidenceMap()
	overlap.applyToBlastEvidence(blastEv)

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
		"blast_radius": blastEv,
		"charge_count": blast.ChargeCount, "totals": amounts(blast.Totals),
		"refund_scope": "latest", "refundable_count": blast.RefundableCount, "refundable_totals": amounts(blast.RefundableTotals),
	}
	offers := recommend.DuplicateSubscriptionOffers(
		dupID, keptID, billing.PSPID(dup.PspID), strings.TrimSpace(models.DerefStr(dup.RailSubscriptionID)),
		latestRefundableID, recommendedAction,
	)
	if canOfferCreditAndTakeover(
		kept.Status, kept.CollectionPolicy, kept.Rail, models.DerefStr(kept.RailSubscriptionID),
		keptCurrency, dupCurrency, overlap.netTotal,
	) {
		offers = offers.WithCreditAndTakeover(
			dupID, keptID, billing.PSPID(dup.PspID), strings.TrimSpace(models.DerefStr(dup.RailSubscriptionID)),
			keptCurrency, overlap.netTotal,
		)
	}
	offers.Apply(ev)
	if psEv := duplicateProviderSnapshot(dup).EvidenceMap(); psEv != nil {
		ev["provider_schedule"] = psEv
	}
	var action string
	if offers.RecommendedAction == recommend.ActionCreditAndTakeover {
		action = fmt.Sprintf("One account (matched by %s) is billed for %s by %s, begun %s, and again by %s, begun %s: stop duplicate billing, move %s to OpenRails billing if needed, issue %s in same-currency prepaid credit for the full overlap, and email the customer so they can request a card refund if preferred (credit_and_takeover). Alternatively, cancel %s and refund its most recent charge within the last month (cancel_and_refund), cancel only its schedule without refunding (cancel_provider_schedule), or dismiss this record.",
			match, dup.ProductKey, keptID, kept.StartedAt.UTC().Format(time.DateOnly), dupID, dup.StartedAt.UTC().Format(time.DateOnly), keptID, moneyutil.FormatAmount(overlap.netTotal, keptCurrency), dupID)
	} else if blast.RefundableCount > 0 {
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

type duplicateOverlapBreakdown struct {
	netTotal                int64
	refundable180dTotal     int64
	refundable180dCount     int
	nonRefundableOlderTotal int64
}

func computeDuplicateOverlapBreakdown(charges []gen.DuplicateSubscriptionChargesRow, keptCurrency string, ccbillOne bool, now time.Time) duplicateOverlapBreakdown {
	var out duplicateOverlapBreakdown
	for _, c := range charges {
		if keptCurrency != "" && !strings.EqualFold(c.Currency, keptCurrency) {
			continue
		}
		net := max(c.Amount-c.Returned, 0)
		if net <= 0 {
			continue
		}
		out.netTotal += net
		rail := models.DerefStr(c.Rail)
		railRefundable := rail != string(models.RailCCBill) || ccbillOne
		if railRefundable && incidents.WithinRefundWindow(c.OccurredAt, now) {
			out.refundable180dTotal += net
			out.refundable180dCount++
		}
	}
	out.nonRefundableOlderTotal = max(out.netTotal-out.refundable180dTotal, 0)
	return out
}

func (b duplicateOverlapBreakdown) applyToBlastEvidence(blastEv map[string]any) {
	if blastEv == nil {
		return
	}
	blastEv["overlap_net_total"] = strconv.FormatInt(b.netTotal, 10)
	blastEv["refundable_180d_total"] = strconv.FormatInt(b.refundable180dTotal, 10)
	blastEv["refundable_180d_count"] = b.refundable180dCount
	blastEv["non_refundable_older_total"] = strconv.FormatInt(b.nonRefundableOlderTotal, 10)
}

func canOfferCreditAndTakeover(
	keptStatus, keptCollectionPolicy, keptRail, keptRailSubID string,
	keptCurrency, dupCurrency string,
	overlapNetTotal int64,
) bool {
	if overlapNetTotal <= 0 || keptStatus != string(models.StatusActive) {
		return false
	}
	keptConvertible := (keptCollectionPolicy == string(models.CollectionPolicyEngine) && (keptRail == string(models.RailNMI) || keptRail == string(models.RailStripe))) ||
		(keptCollectionPolicy == string(models.CollectionPolicyNMISchedule) && keptRail == string(models.RailNMI) && strings.TrimSpace(keptRailSubID) != "")
	if !keptConvertible {
		return false
	}
	return keptCurrency != "" && strings.EqualFold(keptCurrency, dupCurrency) && moneyutil.RequireFiatCurrency(keptCurrency) == nil
}

func duplicateRowCurrency(s gen.ConDuplicateSubscriptionsRow) string {
	for _, c := range []*string{s.ProviderCurrency, s.PriceCurrency, s.ProviderScheduleCurrency} {
		if c != nil && strings.TrimSpace(*c) != "" {
			return moneyutil.NormalizeCurrency(*c)
		}
	}
	return ""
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

type duplicateLegInput struct {
	ID                 uuid.UUID
	PspID              uuid.UUID
	Rail               string
	RailSubscriptionID any
	CustomerID         uuid.UUID
	ProductKey         string
	Status             string
	EndReason          string
	StartedAt          time.Time
	EndedAt            *time.Time
	LastChargeAt       time.Time
	Amount             *int64
	Currency           *string
	Provider           reconcile.ProviderScheduleSnapshot
}

// buildDuplicateLeg renders one subscription leg for duplicate/drift findings.
func buildDuplicateLeg(in duplicateLegInput) map[string]any {
	leg := map[string]any{
		"subscription_id":      billing.SubscriptionID(in.ID).String(),
		"psp_id":               billing.PSPID(in.PspID).String(),
		"rail":                 in.Rail,
		"customer_id":          in.CustomerID.String(),
		"product_key":          in.ProductKey,
		"status":               in.Status,
		"started_at":           in.StartedAt.UTC().Format(time.RFC3339),
		"last_charge_at":       nil,
		"rail_subscription_id": in.RailSubscriptionID,
		"amount":               nil,
		"currency":             nil,
	}
	if in.EndReason != "" {
		leg["end_reason"] = in.EndReason
	}
	if in.EndedAt != nil {
		leg["ended_at"] = in.EndedAt.UTC().Format(time.RFC3339)
	}
	if in.LastChargeAt.Year() > 1 {
		leg["last_charge_at"] = in.LastChargeAt.UTC().Format(time.RFC3339)
	}
	if in.Amount != nil {
		leg["amount"] = strconv.FormatInt(*in.Amount, 10)
	}
	if in.Currency != nil && *in.Currency != "" {
		leg["currency"] = *in.Currency
	}
	if psEv := in.Provider.EvidenceMap(); psEv != nil {
		leg["provider_schedule"] = psEv
	}
	return leg
}

// duplicateLeg is one subscription of a duplicate pair as its record shows it.
func duplicateLeg(s gen.ConDuplicateSubscriptionsRow) map[string]any {
	return buildDuplicateLeg(duplicateLegInput{
		ID:                 s.ID,
		PspID:              s.PspID,
		Rail:               s.Rail,
		RailSubscriptionID: s.RailSubscriptionID,
		CustomerID:         s.CustomerID,
		ProductKey:         s.ProductKey,
		Status:             s.Status,
		StartedAt:          s.StartedAt,
		LastChargeAt:       s.LastChargeAt,
		Amount:             s.ProviderAmount,
		Currency:           s.ProviderCurrency,
		Provider:           duplicateProviderSnapshot(s),
	})
}

// amounts spells per-currency totals as decimal strings of micros.
func amounts(byCurrency map[string]int64) map[string]string {
	out := make(map[string]string, len(byCurrency))
	for c, n := range byCurrency {
		out[c] = strconv.FormatInt(n, 10)
	}
	return out
}
