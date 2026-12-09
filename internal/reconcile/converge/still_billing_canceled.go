package converge

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

type stillBillingCandidate struct {
	ID                 uuid.UUID
	CustomerID         uuid.UUID
	ProductID          uuid.UUID
	ProductKey         string
	TierGroup          *string
	Entitlements       []string
	PspID              uuid.UUID
	Rail               string
	RailSubscriptionID string
	Status             string
	CancelType         string
	IsCanceled         bool
	StartedAt          time.Time
	EndedAt            *time.Time
	ProviderReadAt     *time.Time
	HasActiveAccess    bool
	ReadQueued         bool

	// Effective recurring pricing for winner comparison (terms -> price -> latest charge).
	Amount       int64
	Currency     string
	CadenceHours int64

	LatestPaymentID   uuid.UUID
	LatestAmount      int64
	LatestCurrency    string
	LatestChargedAt   time.Time
	RecentChargeCount int32
}

func recurringRate(
	termsAmount *int64, termsCurrency *string, termsHours, termsMonths *int32,
	priceAmount *int64, priceCurrency *string, priceHours, priceMonths *int32,
	latestAmount int64, latestCurrency string,
) (amount int64, currency string, cadenceHours int64) {
	switch {
	case termsAmount != nil && *termsAmount > 0:
		amount = *termsAmount
		currency = strings.ToUpper(strings.TrimSpace(models.DerefStr(termsCurrency)))
	case priceAmount != nil && *priceAmount > 0:
		amount = *priceAmount
		currency = strings.ToUpper(strings.TrimSpace(models.DerefStr(priceCurrency)))
	case latestAmount > 0:
		amount = latestAmount
		currency = strings.ToUpper(strings.TrimSpace(latestCurrency))
	}
	if currency == "" {
		currency = strings.ToUpper(strings.TrimSpace(models.DerefStr(priceCurrency)))
	}
	if currency == "" {
		currency = strings.ToUpper(strings.TrimSpace(latestCurrency))
	}
	switch {
	case termsMonths != nil && *termsMonths > 0:
		cadenceHours = int64(*termsMonths) * 30 * 24
	case termsHours != nil && *termsHours > 0:
		cadenceHours = int64(*termsHours)
	case priceMonths != nil && *priceMonths > 0:
		cadenceHours = int64(*priceMonths) * 30 * 24
	case priceHours != nil && *priceHours > 0:
		cadenceHours = int64(*priceHours)
	}
	return amount, currency, cadenceHours
}

func stillBillingCandidateFromCanceled(r gen.ConStillBillingCanceledSchedulesRow) stillBillingCandidate {
	amt, cur, cadence := recurringRate(
		r.TermsAmount, r.TermsCurrency, r.TermsCadenceHours, r.TermsCadenceMonths,
		r.PriceAmount, r.PriceCurrency, r.PriceCadenceHours, r.PriceCadenceMonths,
		r.LatestAmount, r.LatestCurrency,
	)
	ended := r.EndedAt.UTC()
	return stillBillingCandidate{
		ID:                 r.ID,
		CustomerID:         r.CustomerID,
		ProductID:          r.ProductID,
		ProductKey:         r.ProductKey,
		TierGroup:          r.TierGroup,
		Entitlements:       r.Entitlements,
		PspID:              r.PspID,
		Rail:               r.Rail,
		RailSubscriptionID: strings.TrimSpace(models.DerefStr(r.RailSubscriptionID)),
		Status:             string(models.StatusEnded),
		CancelType:         models.DerefStr(r.CancelType),
		IsCanceled:         true,
		StartedAt:          r.StartedAt.UTC(),
		EndedAt:            &ended,
		ProviderReadAt:     r.ProviderReadAt,
		HasActiveAccess:    r.HasActiveAccess,
		ReadQueued:         r.ReadQueued,
		Amount:             amt,
		Currency:           cur,
		CadenceHours:       cadence,
		LatestPaymentID:    r.LatestPaymentID,
		LatestAmount:       r.LatestAmount,
		LatestCurrency:     r.LatestCurrency,
		LatestChargedAt:    r.LatestChargedAt.UTC(),
		RecentChargeCount:  r.RecentChargeCount,
	}
}

func stillBillingCandidateFromLive(r gen.ListCustomerPeerLiveSubscriptionsRow) stillBillingCandidate {
	amt, cur, cadence := recurringRate(
		r.TermsAmount, r.TermsCurrency, r.TermsCadenceHours, r.TermsCadenceMonths,
		r.PriceAmount, r.PriceCurrency, r.PriceCadenceHours, r.PriceCadenceMonths,
		r.LatestAmount, r.LatestCurrency,
	)
	return stillBillingCandidate{
		ID:                 r.ID,
		CustomerID:         r.CustomerID,
		ProductID:          r.ProductID,
		ProductKey:         r.ProductKey,
		TierGroup:          r.TierGroup,
		Entitlements:       r.Entitlements,
		PspID:              r.PspID,
		Rail:               r.Rail,
		RailSubscriptionID: strings.TrimSpace(models.DerefStr(r.RailSubscriptionID)),
		Status:             r.Status,
		IsCanceled:         false,
		StartedAt:          r.StartedAt.UTC(),
		Amount:             amt,
		Currency:           cur,
		CadenceHours:       cadence,
		LatestPaymentID:    r.LatestPaymentID,
		LatestAmount:       r.LatestAmount,
		LatestCurrency:     r.LatestCurrency,
		LatestChargedAt:    r.LatestChargedAt.UTC(),
		RecentChargeCount:  r.RecentChargeCount,
	}
}

func stillBillingSameGroup(a, b stillBillingCandidate) bool {
	if a.ProductID == b.ProductID {
		return true
	}
	if a.TierGroup != nil && b.TierGroup != nil && *a.TierGroup != "" && *a.TierGroup == *b.TierGroup {
		return true
	}
	return slices.ContainsFunc(a.Entitlements, func(e string) bool { return slices.Contains(b.Entitlements, e) })
}

// stillBillingWinnerLess orders candidates best-to-keep first:
//  1. Lowest recurring unit rate when currency is comparable and amounts > 0
//     (exact cross-multiplication over cadence hours when both cadences are
//     known, else raw recurring amount).
//  2. Oldest started_at (fallback created_at) breaks ties so grandfathered /
//     older schedules win even on equal prices.
//  3. Lowest UUID for deterministic ordering.
func stillBillingWinnerLess(a, b stillBillingCandidate) bool {
	if a.Amount > 0 && b.Amount > 0 && a.Currency != "" && a.Currency == b.Currency {
		var cmp int
		if a.CadenceHours > 0 && b.CadenceHours > 0 {
			lhs := new(big.Int).Mul(big.NewInt(a.Amount), big.NewInt(b.CadenceHours))
			rhs := new(big.Int).Mul(big.NewInt(b.Amount), big.NewInt(a.CadenceHours))
			cmp = lhs.Cmp(rhs)
		} else {
			switch {
			case a.Amount < b.Amount:
				cmp = -1
			case a.Amount > b.Amount:
				cmp = 1
			}
		}
		if cmp != 0 {
			return cmp < 0
		}
	}
	if !a.StartedAt.Equal(b.StartedAt) {
		return a.StartedAt.Before(b.StartedAt)
	}
	return a.ID.String() < b.ID.String()
}

// stillBillingComponents partitions one customer's candidates into connected
// components by same product, tier group, or overlapping entitlements.
func stillBillingComponents(items []stillBillingCandidate) [][]stillBillingCandidate {
	visited := make([]bool, len(items))
	var groups [][]stillBillingCandidate
	for i := range items {
		if visited[i] {
			continue
		}
		visited[i] = true
		queue := []int{i}
		var comp []stillBillingCandidate
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			comp = append(comp, items[cur])
			for j := range items {
				if !visited[j] && stillBillingSameGroup(items[cur], items[j]) {
					visited[j] = true
					queue = append(queue, j)
				}
			}
		}
		groups = append(groups, comp)
	}
	return groups
}

// stillBillingCanceledFindings detects canceled non-terminal subscriptions that
// continue receiving confirmed provider rail charges after ended_at:
//
//   - Case A (duplicate schedules): when the customer holds at least one other
//     live or still-billing schedule on the same product/tier group/entitlement,
//     selects the lowest-priced / oldest schedule as kept and raises one
//     critical billing.duplicate incident per duplicate schedule recommending
//     cancel_and_refund for ONLY the single most recent refundable charge.
//     Detection never auto-cancels or auto-refunds.
//   - Case B (solo schedule): when no other live schedule exists for the
//     customer on that product/tier group, queues a provider verification read
//     in billing.psp_reads (once per charge) so the read can verify and revive
//     it, and raises a critical access.missing incident when the customer holds
//     no active product_access despite the recent confirmed payment.
func (p *conPass) stillBillingCanceledFindings(ctx context.Context, scope Scope, now time.Time) ([]ConvergeFinding, error) {
	q := p.e.DB.Gen(ctx)
	mid := scope.Merchant.UUID()
	now = now.UTC()
	activeSince := now.Add(-reconcile.StillBillingActiveWindow)
	refundSince := now.Add(-reconcile.StillBillingRefundWindow)

	canceledRows, err := q.ConStillBillingCanceledSchedules(ctx, gen.ConStillBillingCanceledSchedulesParams{
		MerchantID:  mid,
		CustomerID:  scope.Customer,
		ActiveSince: activeSince,
		RefundSince: refundSince,
		Now:         now,
		RowLimit:    convergeScanCap,
	})
	if err != nil {
		return nil, fmt.Errorf("con: scan still-billing canceled schedules: %w", err)
	}
	markTruncated(ctx, len(canceledRows), KindStillBillingDuplicate, KindStillBillingAccessMissing, KindAccessMissing)
	if len(canceledRows) == 0 {
		return nil, nil
	}

	byCustomer := make(map[uuid.UUID][]stillBillingCandidate)
	customerOrder := make([]uuid.UUID, 0)
	seenCust := make(map[uuid.UUID]bool)
	for _, r := range canceledRows {
		if !seenCust[r.CustomerID] {
			seenCust[r.CustomerID] = true
			customerOrder = append(customerOrder, r.CustomerID)
		}
		byCustomer[r.CustomerID] = append(byCustomer[r.CustomerID], stillBillingCandidateFromCanceled(r))
	}

	peerRows, err := q.ListCustomerPeerLiveSubscriptions(ctx, gen.ListCustomerPeerLiveSubscriptionsParams{
		MerchantID:  mid,
		CustomerIds: customerOrder,
		RefundSince: refundSince,
	})
	if err != nil {
		return nil, fmt.Errorf("con: load live peer subscriptions for still-billing canceled schedules: %w", err)
	}
	for _, r := range peerRows {
		byCustomer[r.CustomerID] = append(byCustomer[r.CustomerID], stillBillingCandidateFromLive(r))
	}

	readOnly := (controls.View{DB: p.e.DB}).Posture(ctx, mid).ReadOnly()

	var out []ConvergeFinding
	for _, custID := range customerOrder {
		components := stillBillingComponents(byCustomer[custID])
		for _, comp := range components {
			hasCanceled := slices.ContainsFunc(comp, func(c stillBillingCandidate) bool { return c.IsCanceled })
			if !hasCanceled {
				continue
			}
			if len(comp) == 1 {
				f, err := p.handleSoloStillBilling(ctx, scope, comp[0], now, readOnly)
				if err != nil {
					return nil, err
				}
				if f != nil {
					out = append(out, *f)
				}
				continue
			}
			slices.SortFunc(comp, func(a, b stillBillingCandidate) int {
				switch {
				case stillBillingWinnerLess(a, b):
					return -1
				case stillBillingWinnerLess(b, a):
					return 1
				default:
					return 0
				}
			})
			kept := comp[0]
			var activeSubID uuid.UUID
			for _, c := range comp {
				if !c.IsCanceled {
					activeSubID = c.ID
					break
				}
			}
			for _, dup := range comp[1:] {
				f, err := stillBillingDuplicateFinding(ctx, q, mid, dup, kept, activeSubID, refundSince)
				if err != nil {
					return nil, err
				}
				out = append(out, f)
			}
		}
	}
	return out, nil
}

func (p *conPass) handleSoloStillBilling(ctx context.Context, scope Scope, solo stillBillingCandidate, now time.Time, readOnly bool) (*ConvergeFinding, error) {
	verificationQueued := solo.ReadQueued
	needsRead := !readOnly &&
		solo.RailSubscriptionID != "" &&
		!solo.ReadQueued &&
		(solo.ProviderReadAt == nil || solo.ProviderReadAt.Before(solo.LatestChargedAt))
	if needsRead {
		err := p.e.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := p.e.DB.NewWithPgxTx(tx)
			if qerr := reconcile.QueuePSPReads(ctx, txdb, scope.Merchant.UUID(), reconcile.PSPReadRequested, []uuid.UUID{solo.ID}, now); qerr != nil && !errors.Is(qerr, db.ErrNoRiverProducer) {
				return qerr
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("con: queue verification read for still-billing canceled %s: %w", solo.ID, err)
		}
		verificationQueued = true
	}
	if solo.HasActiveAccess {
		return nil, nil
	}
	subID := billing.SubscriptionID(solo.ID)
	prodID := billing.ProductID(solo.ProductID)
	payID := billing.PaymentID(solo.LatestPaymentID)
	psp := solo.PspID
	ev := map[string]any{
		"customer_id":          solo.CustomerID.String(),
		"subscription_id":      subID.String(),
		"product_id":           prodID.String(),
		"product_key":          solo.ProductKey,
		"rail":                 solo.Rail,
		"rail_subscription_id": solo.RailSubscriptionID,
		"cancel_type":          solo.CancelType,
		"latest_payment_id":    payID.String(),
		"amount":               strconv.FormatInt(solo.LatestAmount, 10),
		"currency":             solo.LatestCurrency,
		"charged_at":           solo.LatestChargedAt.UTC().Format(time.RFC3339),
		"recent_charge_count":  solo.RecentChargeCount,
		"verification_queued":  verificationQueued,
		"cause":                "still_billing_canceled_without_access",
		recommend.EvidenceKey: recommend.GrantAccessRec(
			billing.CustomerID(solo.CustomerID),
			prodID,
			fmt.Sprintf("confirmed %s charge on canceled/%s schedule %s", moneyutil.FormatAmount(solo.LatestAmount, solo.LatestCurrency), solo.CancelType, solo.RailSubscriptionID),
		).Map(),
	}
	if solo.EndedAt != nil {
		ev["ended_at"] = solo.EndedAt.UTC().Format(time.RFC3339)
	}
	tail := "approve grant_access to restore access now."
	switch {
	case verificationQueued:
		tail = "provider verification was queued to revive it, or approve grant_access to restore access now."
	case readOnly:
		tail = "writes are read-only so automatic revival is paused; approve grant_access to restore access now, or enable writes to verify and revive it."
	}
	action := fmt.Sprintf("Canceled (%s) %s schedule %s (%s) charged %s on %s with no active access for %q; %s",
		nonEmptyOr(solo.CancelType, "unknown"), solo.Rail, nonEmptyOr(solo.RailSubscriptionID, subID.String()), subID,
		moneyutil.FormatAmount(solo.LatestAmount, solo.LatestCurrency), solo.LatestChargedAt.UTC().Format(time.DateOnly), solo.ProductKey, tail)
	return &ConvergeFinding{
		Kind:              KindStillBillingAccessMissing,
		Detail:            ":" + solo.ID.String(),
		Shape:             ShapeMissing,
		Class:             ClassAdmin,
		Severity:          SeverityCritical,
		SubjectKey:        "subscription:" + solo.ID.String(),
		Provider:          "self",
		PSPID:             &psp,
		Evidence:          ev,
		RecommendedAction: action,
	}, nil
}

func stillBillingDuplicateFinding(
	ctx context.Context,
	q *gen.Queries,
	merchantID uuid.UUID,
	dup, kept stillBillingCandidate,
	activeSubID uuid.UUID,
	refundSince time.Time,
) (ConvergeFinding, error) {
	charges, err := q.ListSubscriptionRecentRefundableCharges(ctx, gen.ListSubscriptionRecentRefundableChargesParams{
		MerchantID:     merchantID,
		SubscriptionID: dup.ID,
		Since:          refundSince,
		AfterAt:        dup.EndedAt,
	})
	if err != nil {
		return ConvergeFinding{}, fmt.Errorf("con: still-billing duplicate %s charges: %w", dup.ID, err)
	}
	ccbillOne := false
	if dup.Rail == string(models.RailCCBill) && dup.RailSubscriptionID != "" {
		n, err := q.CountSubscriptionCharges(ctx, gen.CountSubscriptionChargesParams{MerchantID: merchantID, SubscriptionID: dup.ID})
		if err != nil {
			return ConvergeFinding{}, fmt.Errorf("con: still-billing duplicate %s charge count: %w", dup.ID, err)
		}
		ccbillOne = n == 1
	}

	var latestRefundable *gen.ListSubscriptionRecentRefundableChargesRow
	listed := make([]map[string]any, 0, len(charges))
	totals := map[string]int64{}
	refundable := map[string]int64{}
	for i := range charges {
		c := &charges[i]
		left := c.Amount - c.Returned
		canRefund := left > 0 && (models.DerefStr(c.Rail) != string(models.RailCCBill) || ccbillOne && c.Returned == 0)
		// Only the single most recent refundable charge is targeted for refund.
		targeted := false
		if canRefund && latestRefundable == nil {
			latestRefundable = c
			targeted = true
			refundable[c.Currency] += left
		}
		listed = append(listed, map[string]any{
			"payment_id":     billing.PaymentID(c.ID).String(),
			"amount":         strconv.FormatInt(c.Amount, 10),
			"returned":       strconv.FormatInt(c.Returned, 10),
			"currency":       c.Currency,
			"purchased_at":   c.OccurredAt.UTC().Format(time.RFC3339),
			"transaction_id": c.TransactionID,
			"refundable":     targeted,
		})
		totals[c.Currency] += c.Amount
	}

	dupID, keptID := billing.SubscriptionID(dup.ID), billing.SubscriptionID(kept.ID)
	var latestRefundableID billing.PaymentID
	refundableCount := 0
	if latestRefundable != nil {
		latestRefundableID = billing.PaymentID(latestRefundable.ID)
		refundableCount = 1
	}

	// Representative charge details for top-level evidence and operator prose.
	latestPayID := dup.LatestPaymentID
	latestAmount := dup.LatestAmount
	latestCurrency := dup.LatestCurrency
	latestChargedAt := dup.LatestChargedAt
	if latestRefundable != nil {
		latestPayID = latestRefundable.ID
		latestAmount = latestRefundable.Amount
		latestCurrency = latestRefundable.Currency
		latestChargedAt = latestRefundable.OccurredAt.UTC()
	} else if len(charges) > 0 {
		latestPayID = charges[0].ID
		latestAmount = charges[0].Amount
		latestCurrency = charges[0].Currency
		latestChargedAt = charges[0].OccurredAt.UTC()
	}

	ev := map[string]any{
		"customer_id":               dup.CustomerID.String(),
		"subscription_id":           dupID.String(),
		"kept_subscription_id":      keptID.String(),
		"product_id":                billing.ProductID(dup.ProductID).String(),
		"product_key":               dup.ProductKey,
		"rail":                      dup.Rail,
		"rail_subscription_id":      dup.RailSubscriptionID,
		"kept_rail_subscription_id": kept.RailSubscriptionID,
		"kept_status":               kept.Status,
		"kept_needs_revival":        kept.IsCanceled,
		"recent_charge_count":       len(charges),
		"duplicate":                 stillBillingLeg(dup),
		"kept":                      stillBillingLeg(kept),
		"charges":                   listed,
		"charge_count":              len(charges),
		"totals":                    amounts(totals),
		"refund_scope":              "latest",
		"refundable_count":          refundableCount,
		"refundable_totals":         amounts(refundable),
		recommend.EvidenceKey:       recommend.CancelDuplicateLatestRec(dupID, keptID, latestRefundableID).Map(),
	}
	if activeSubID != uuid.Nil {
		ev["active_subscription_id"] = billing.SubscriptionID(activeSubID).String()
	}
	if latestPayID != uuid.Nil {
		ev["latest_payment_id"] = billing.PaymentID(latestPayID).String()
		ev["amount"] = strconv.FormatInt(latestAmount, 10)
		ev["currency"] = latestCurrency
		if latestChargedAt.Year() > 1 {
			ev["charged_at"] = latestChargedAt.UTC().Format(time.RFC3339)
		}
	}
	if dup.EndedAt != nil {
		ev["ended_at"] = dup.EndedAt.UTC().Format(time.RFC3339)
	} else if kept.EndedAt != nil {
		ev["ended_at"] = kept.EndedAt.UTC().Format(time.RFC3339)
	}

	action := stillBillingDuplicateAction(dup, kept, dupID, keptID, latestAmount, latestCurrency, latestChargedAt, refundableCount)
	psp := dup.PspID
	return ConvergeFinding{
		Kind:              KindStillBillingDuplicate,
		Detail:            ":" + dup.ID.String(),
		Shape:             ShapeExcess,
		Class:             ClassAdmin,
		Severity:          SeverityCritical,
		SubjectKey:        DuplicateSubject(dup.ID, kept.ID),
		Provider:          "self",
		PSPID:             &psp,
		Evidence:          ev,
		RecommendedAction: action,
	}, nil
}

func stillBillingDuplicateAction(
	dup, kept stillBillingCandidate,
	dupID, keptID billing.SubscriptionID,
	latestAmount int64, latestCurrency string, latestChargedAt time.Time,
	refundableCount int,
) string {
	dupPrice := ""
	if dup.Amount > 0 && dup.Currency != "" {
		dupPrice = " (" + moneyutil.FormatAmount(dup.Amount, dup.Currency) + ")"
	}
	keptPrice := ""
	if kept.Amount > 0 && kept.Currency != "" {
		keptPrice = " (" + moneyutil.FormatAmount(kept.Amount, kept.Currency) + ")"
	}
	chargeClause := ""
	if latestAmount > 0 && latestCurrency != "" && latestChargedAt.Year() > 1 {
		chargeClause = fmt.Sprintf(" — last charged %s on %s", moneyutil.FormatAmount(latestAmount, latestCurrency), latestChargedAt.UTC().Format(time.DateOnly))
	}
	keptAction := fmt.Sprintf("keeping %s%s (started %s)", keptID, keptPrice, kept.StartedAt.UTC().Format(time.DateOnly))
	if kept.IsCanceled {
		keptAction = fmt.Sprintf("reviving and keeping older/lower-priced %s%s (canceled/%s, started %s)", keptID, keptPrice, nonEmptyOr(kept.CancelType, "unknown"), kept.StartedAt.UTC().Format(time.DateOnly))
	}
	if refundableCount > 0 {
		refundClause := fmt.Sprintf("cancel duplicate schedule %s at the provider and refund its most recent charge (%s)", nonEmptyOr(dup.RailSubscriptionID, dupID.String()), moneyutil.FormatAmount(latestAmount, latestCurrency))
		return fmt.Sprintf("Customer is actively double-billed for %q: duplicate %s schedule %s (%s%s)%s overlaps with %s. Approve cancel_and_refund to %s, cancel_provider_schedule to stop the duplicate schedule without refunding, or dismiss this record.",
			dup.ProductKey, dup.Rail, nonEmptyOr(dup.RailSubscriptionID, dupID.String()), dupID, dupPrice, chargeClause, keptAction, refundClause)
	}
	return fmt.Sprintf("Customer is actively double-billed for %q: duplicate %s schedule %s (%s%s)%s overlaps with %s. Approve cancel_provider_schedule or cancel_and_refund to stop the duplicate schedule at the provider, or dismiss this record.",
		dup.ProductKey, dup.Rail, nonEmptyOr(dup.RailSubscriptionID, dupID.String()), dupID, dupPrice, chargeClause, keptAction)
}

func stillBillingLeg(c stillBillingCandidate) map[string]any {
	leg := map[string]any{
		"subscription_id":      billing.SubscriptionID(c.ID).String(),
		"psp_id":               billing.PSPID(c.PspID).String(),
		"rail":                 c.Rail,
		"customer_id":          c.CustomerID.String(),
		"product_key":          c.ProductKey,
		"status":               c.Status,
		"started_at":           c.StartedAt.UTC().Format(time.RFC3339),
		"last_charge_at":       nil,
		"rail_subscription_id": c.RailSubscriptionID,
		"amount":               nil,
		"currency":             nil,
	}
	if c.CancelType != "" {
		leg["cancel_type"] = c.CancelType
	}
	if c.EndedAt != nil {
		leg["ended_at"] = c.EndedAt.UTC().Format(time.RFC3339)
	}
	if c.LatestChargedAt.Year() > 1 {
		leg["last_charge_at"] = c.LatestChargedAt.UTC().Format(time.RFC3339)
	}
	if c.Amount > 0 {
		leg["amount"] = strconv.FormatInt(c.Amount, 10)
	}
	if c.Currency != "" {
		leg["currency"] = c.Currency
	}
	return leg
}

func nonEmptyOr(s, fallback string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}
