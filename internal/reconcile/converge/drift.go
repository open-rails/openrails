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
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

type driftScheduleCandidate struct {
	ID                    uuid.UUID
	CustomerID            uuid.UUID
	ProductID             uuid.UUID
	ProductKey            string
	TierGroup             *string
	Entitlements          []string
	PspID                 uuid.UUID
	Rail                  string
	RailSubscriptionID    string
	Status                string
	EndReason             string
	IsCanceled            bool
	StartedAt             time.Time
	EndedAt               *time.Time
	ProviderReadAt        *time.Time
	HasActiveAccess       bool
	ReadQueued            bool
	HasOpenProviderCancel bool

	// Verbatim PSP truth mirror snapshot from billing.provider_schedules (when observed).
	Provider reconcile.ProviderScheduleSnapshot

	// Effective recurring pricing for winner comparison (provider mirror -> terms -> price -> latest charge).
	Amount       int64
	Currency     string
	CadenceHours int64

	HasRecentCharge   bool
	LatestPaymentID   uuid.UUID
	LatestAmount      int64
	LatestCurrency    string
	LatestChargedAt   time.Time
	RecentChargeCount int32
}

func driftRecurringRate(
	providerAmount *int64, providerCurrency *string, providerDays, providerMonths *int32,
	termsAmount *int64, termsCurrency *string, termsHours, termsMonths *int32,
	priceAmount *int64, priceCurrency *string, priceHours, priceMonths *int32,
	latestAmount int64, latestCurrency string,
) (amount int64, currency string, cadenceHours int64) {
	switch {
	case termsAmount != nil && *termsAmount > 0:
		amount = *termsAmount
		currency = strings.ToUpper(strings.TrimSpace(models.DerefStr(termsCurrency)))
	case providerAmount != nil && *providerAmount > 0:
		amount = *providerAmount
		currency = strings.ToUpper(strings.TrimSpace(models.DerefStr(providerCurrency)))
	case priceAmount != nil && *priceAmount > 0:
		amount = *priceAmount
		currency = strings.ToUpper(strings.TrimSpace(models.DerefStr(priceCurrency)))
	case latestAmount > 0:
		amount = latestAmount
		currency = strings.ToUpper(strings.TrimSpace(latestCurrency))
	}
	if currency == "" {
		currency = strings.ToUpper(strings.TrimSpace(models.DerefStr(providerCurrency)))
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
	case providerMonths != nil && *providerMonths > 0:
		cadenceHours = int64(*providerMonths) * 30 * 24
	case providerDays != nil && *providerDays > 0:
		cadenceHours = int64(*providerDays) * 24
	case priceMonths != nil && *priceMonths > 0:
		cadenceHours = int64(*priceMonths) * 30 * 24
	case priceHours != nil && *priceHours > 0:
		cadenceHours = int64(*priceHours)
	}
	return amount, currency, cadenceHours
}

func driftCandidateFromEndedRow(r gen.ListDriftEndedLocalProviderLiveRow) driftScheduleCandidate {
	amt, cur, cadence := driftRecurringRate(
		r.ProviderAmount, r.ProviderCurrency, r.ProviderIntervalDays, r.ProviderIntervalMonths,
		r.TermsAmount, r.TermsCurrency, r.TermsCadenceHours, r.TermsCadenceMonths,
		r.PriceAmount, r.PriceCurrency, r.PriceCadenceHours, r.PriceCadenceMonths,
		r.LatestAmount, r.LatestCurrency,
	)
	var ended *time.Time
	switch {
	case r.EndedAt != nil:
		t := r.EndedAt.UTC()
		ended = &t
	case r.BookEnd && r.CurrentPeriodEndsAt != nil:
		t := r.CurrentPeriodEndsAt.UTC()
		ended = &t
	case r.CanceledAt != nil:
		t := r.CanceledAt.UTC()
		ended = &t
	}
	railSubID := strings.TrimSpace(models.DerefStr(r.RailSubscriptionID))
	var latestPayID uuid.UUID
	if r.LatestPaymentID != nil {
		latestPayID = *r.LatestPaymentID
	}
	var latestChargedAt time.Time
	hasRecentCharge := false
	if r.LatestChargedAt != nil && r.LatestChargedAt.Year() > 1 {
		latestChargedAt = r.LatestChargedAt.UTC()
		hasRecentCharge = true
	}
	return driftScheduleCandidate{
		ID:                    r.ID,
		CustomerID:            r.CustomerID,
		ProductID:             r.ProductID,
		ProductKey:            r.ProductKey,
		TierGroup:             r.TierGroup,
		Entitlements:          r.Entitlements,
		PspID:                 r.PspID,
		Rail:                  r.Rail,
		RailSubscriptionID:    railSubID,
		Status:                r.Status,
		EndReason:             models.DerefStr(r.EndReason),
		IsCanceled:            true,
		StartedAt:             r.StartedAt.UTC(),
		EndedAt:               ended,
		ProviderReadAt:        r.ProviderReadAt,
		HasActiveAccess:       r.HasActiveAccess,
		ReadQueued:            r.ReadQueued,
		HasOpenProviderCancel: r.HasOpenProviderCancel,
		Provider: reconcile.ProviderScheduleSnapshot{
			PSPID:              r.PspID,
			Rail:               r.Rail,
			RailSubscriptionID: railSubID,
			Status:             models.DerefStr(r.ProviderStatus),
			RawStatus:          models.DerefStr(r.ProviderRawStatus),
			Amount:             r.ProviderAmount,
			RawAmount:          models.DerefStr(r.ProviderRawAmount),
			Currency:           models.DerefStr(r.ProviderCurrency),
			IntervalDays:       r.ProviderIntervalDays,
			IntervalMonths:     r.ProviderIntervalMonths,
			NextBillingAt:      r.ProviderNextBillingAt,
			ObservedAt:         r.ProviderObservedAt,
			ObservationSource:  models.DerefStr(r.ProviderObservationSource),
		},
		Amount:            amt,
		Currency:          cur,
		CadenceHours:      cadence,
		HasRecentCharge:   hasRecentCharge,
		LatestPaymentID:   latestPayID,
		LatestAmount:      r.LatestAmount,
		LatestCurrency:    r.LatestCurrency,
		LatestChargedAt:   latestChargedAt,
		RecentChargeCount: r.RecentChargeCount,
	}
}

func driftCandidateFromLiveRow(r gen.ListDriftPeerLiveSubscriptionsRow) driftScheduleCandidate {
	amt, cur, cadence := driftRecurringRate(
		r.ProviderAmount, r.ProviderCurrency, r.ProviderIntervalDays, r.ProviderIntervalMonths,
		r.TermsAmount, r.TermsCurrency, r.TermsCadenceHours, r.TermsCadenceMonths,
		r.PriceAmount, r.PriceCurrency, r.PriceCadenceHours, r.PriceCadenceMonths,
		r.LatestAmount, r.LatestCurrency,
	)
	railSubID := strings.TrimSpace(models.DerefStr(r.RailSubscriptionID))
	return driftScheduleCandidate{
		ID:                 r.ID,
		CustomerID:         r.CustomerID,
		ProductID:          r.ProductID,
		ProductKey:         r.ProductKey,
		TierGroup:          r.TierGroup,
		Entitlements:       r.Entitlements,
		PspID:              r.PspID,
		Rail:               r.Rail,
		RailSubscriptionID: railSubID,
		Status:             r.Status,
		IsCanceled:         false,
		StartedAt:          r.StartedAt.UTC(),
		Provider: reconcile.ProviderScheduleSnapshot{
			PSPID:              r.PspID,
			Rail:               r.Rail,
			RailSubscriptionID: railSubID,
			Status:             models.DerefStr(r.ProviderStatus),
			RawStatus:          models.DerefStr(r.ProviderRawStatus),
			Amount:             r.ProviderAmount,
			RawAmount:          models.DerefStr(r.ProviderRawAmount),
			Currency:           models.DerefStr(r.ProviderCurrency),
			IntervalDays:       r.ProviderIntervalDays,
			IntervalMonths:     r.ProviderIntervalMonths,
			NextBillingAt:      r.ProviderNextBillingAt,
			ObservedAt:         r.ProviderObservedAt,
		},
		Amount:            amt,
		Currency:          cur,
		CadenceHours:      cadence,
		HasRecentCharge:   r.LatestChargedAt.Year() > 1,
		LatestPaymentID:   r.LatestPaymentID,
		LatestAmount:      r.LatestAmount,
		LatestCurrency:    r.LatestCurrency,
		LatestChargedAt:   r.LatestChargedAt.UTC(),
		RecentChargeCount: r.RecentChargeCount,
	}
}

// driftWinnerLess orders candidates best-to-keep first:
//  1. Actively settling charges (HasRecentCharge == true) win over dead or
//     declining schedules (HasRecentCharge == false) so operators keep the
//     working subscription and delete the dead redundant schedule
//     (owner decision, 2026-12-09).
//  2. Lowest recurring unit rate when currency is comparable and amounts > 0
//     (exact cross-multiplication over cadence hours when both cadences are
//     known, else raw recurring amount).
//  3. When neither leg has a recent charge, prefer an already-live local
//     subscription (active/past_due) over an ended subscription before falling
//     back to started_at.
//  4. Oldest started_at (fallback created_at) breaks ties so grandfathered /
//     older schedules win even on equal prices.
//  5. Lowest UUID for deterministic ordering.
func driftWinnerLess(a, b driftScheduleCandidate) bool {
	if a.HasRecentCharge != b.HasRecentCharge {
		return a.HasRecentCharge
	}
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
	if !a.HasRecentCharge && !b.HasRecentCharge {
		aLive := driftIsLiveCandidate(a)
		bLive := driftIsLiveCandidate(b)
		if aLive != bLive {
			return aLive
		}
	}
	if !a.StartedAt.Equal(b.StartedAt) {
		return a.StartedAt.Before(b.StartedAt)
	}
	return a.ID.String() < b.ID.String()
}

func driftIsLiveCandidate(c driftScheduleCandidate) bool {
	if c.IsCanceled {
		return false
	}
	return c.Status == "" || c.Status == string(models.StatusActive) || c.Status == string(models.StatusPastDue)
}

// driftComponents partitions one customer's candidates into connected
// components by same product, tier group, or overlapping entitlements.
func driftComponents(items []driftScheduleCandidate) [][]driftScheduleCandidate {
	visited := make([]bool, len(items))
	var groups [][]driftScheduleCandidate
	for i := range items {
		if visited[i] {
			continue
		}
		visited[i] = true
		queue := []int{i}
		var comp []driftScheduleCandidate
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			comp = append(comp, items[cur])
			for j := range items {
				if !visited[j] && sameProductGroup(items[cur].ProductID, items[j].ProductID, items[cur].TierGroup, items[j].TierGroup, items[cur].Entitlements, items[j].Entitlements) {
					visited[j] = true
					queue = append(queue, j)
				}
			}
		}
		groups = append(groups, comp)
	}
	return groups
}

// driftStillBillingFindings diffs billing.provider_schedules and recent rail
// payments against locally ended non-terminal subscriptions:
//
//   - Duplicate billing (with live peer on same product/tier/entitlement):
//     selects the actively charging / lowest-priced / oldest schedule as kept
//     and raises one critical drift.duplicate_billing incident per duplicate
//     schedule carrying both PSP mirror evidence, local_subscription snapshot,
//     and upfront blast-radius facts, offering cancel_and_refund (scoped to the
//     single most recent refundable charge) and cancel_provider_schedule.
//     Detection never auto-cancels or auto-refunds.
//   - Solo schedule (no live peer):
//   - If the provider schedule is live (active/past_due) or unverified with a
//     recent charge, raises critical drift.still_billing_canceled carrying
//     provider_schedule, local_subscription, upfront blast_radius, and
//     symmetric Match-PSP (adopt_or_revive) vs Match-Local
//     (cancel_provider_schedule, cancel_and_refund) actions. Also queues a
//     provider verification read once when writable to refresh the PSP mirror.
//   - If the provider schedule is already confirmed canceled/absent and the
//     customer paid recently with zero active access, raises critical
//     access.missing offering grant_access.
func (p *conPass) driftStillBillingFindings(ctx context.Context, scope Scope, now time.Time) ([]ConvergeFinding, error) {
	q := p.e.DB.Gen(ctx)
	mid := scope.Merchant.UUID()
	now = now.UTC()
	activeSince := now.Add(-reconcile.StillBillingActiveWindow)
	refundSince := now.Add(-reconcile.StillBillingRefundWindow)

	policy, err := entitlements.LoadDunningAccessPolicy(merchant.WithID(ctx, scope.Merchant), p.e.DB)
	if err != nil {
		return nil, fmt.Errorf("con: load dunning policy: %w", err)
	}
	endedRows, err := q.ListDriftEndedLocalProviderLive(ctx, gen.ListDriftEndedLocalProviderLiveParams{
		MerchantID:           mid,
		CustomerID:           scope.Customer,
		ActiveSince:          activeSince,
		RefundSince:          refundSince,
		Now:                  now,
		NonTerminalOnly:      true,
		SuspendDuringDunning: policy.SuspendDuringDunning,
		SuspendWhenHeld:      policy.SuspendWhenHeld,
		RowLimit:             convergeScanCap,
	})
	if err != nil {
		return nil, fmt.Errorf("con: scan provider-vs-local still-billing drift: %w", err)
	}
	markTruncated(ctx, len(endedRows), KindStillBillingDuplicate, KindStillBillingCanceled, KindStillBillingAccessMissing, KindAccessMissing)
	if len(endedRows) == 0 {
		return nil, nil
	}

	byCustomer := make(map[uuid.UUID][]driftScheduleCandidate)
	customerOrder := make([]uuid.UUID, 0)
	seenCust := make(map[uuid.UUID]bool)
	readOnly := (controls.View{DB: p.e.DB}).Posture(ctx, mid).ReadOnly()
	var out []ConvergeFinding
	for _, r := range endedRows {
		cand := driftCandidateFromEndedRow(r)
		if r.BookEnd && r.Status != string(models.StatusEnded) {
			f, err := p.handleSoloStillBillingDrift(ctx, q, scope, cand, now, refundSince, readOnly)
			if err != nil {
				return nil, err
			}
			if f != nil {
				out = append(out, *f)
			}
			continue
		}
		if !r.BookEnd && !cand.HasRecentCharge && cand.HasOpenProviderCancel {
			continue
		}
		if !seenCust[r.CustomerID] {
			seenCust[r.CustomerID] = true
			customerOrder = append(customerOrder, r.CustomerID)
		}
		byCustomer[r.CustomerID] = append(byCustomer[r.CustomerID], cand)
	}
	if len(customerOrder) == 0 {
		return out, nil
	}

	peerRows, err := q.ListDriftPeerLiveSubscriptions(ctx, gen.ListDriftPeerLiveSubscriptionsParams{
		MerchantID:  mid,
		CustomerIds: customerOrder,
		RefundSince: refundSince,
	})
	if err != nil {
		return nil, fmt.Errorf("con: load live peer subscriptions for still-billing drift: %w", err)
	}
	for _, r := range peerRows {
		byCustomer[r.CustomerID] = append(byCustomer[r.CustomerID], driftCandidateFromLiveRow(r))
	}

	for _, custID := range customerOrder {
		components := driftComponents(byCustomer[custID])
		for _, comp := range components {
			hasCanceled := slices.ContainsFunc(comp, func(c driftScheduleCandidate) bool { return c.IsCanceled })
			if !hasCanceled {
				continue
			}
			if len(comp) == 1 {
				solo := comp[0]
				mirrorLive := solo.Provider.Status == string(reconcile.ProviderScheduleActive) ||
					solo.Provider.Status == string(reconcile.ProviderSchedulePastDue)
				if !solo.HasRecentCharge && !mirrorLive {
					continue
				}
				f, err := p.handleSoloStillBillingDrift(ctx, q, scope, solo, now, refundSince, readOnly)
				if err != nil {
					return nil, err
				}
				if f != nil {
					out = append(out, *f)
				}
				continue
			}
			slices.SortFunc(comp, func(a, b driftScheduleCandidate) int {
				switch {
				case driftWinnerLess(a, b):
					return -1
				case driftWinnerLess(b, a):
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
				f, err := driftDuplicateFinding(ctx, q, mid, dup, kept, activeSubID, now, refundSince)
				if err != nil {
					return nil, err
				}
				out = append(out, f)
			}
		}
	}
	return out, nil
}

func (p *conPass) handleSoloStillBillingDrift(
	ctx context.Context,
	q *gen.Queries,
	scope Scope,
	solo driftScheduleCandidate,
	now, refundSince time.Time,
	readOnly bool,
) (*ConvergeFinding, error) {
	verificationQueued := solo.ReadQueued
	needsRead := !readOnly &&
		solo.RailSubscriptionID != "" &&
		!solo.ReadQueued &&
		(solo.ProviderReadAt == nil || (solo.HasRecentCharge && solo.ProviderReadAt.Before(solo.LatestChargedAt)))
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

	subID := billing.SubscriptionID(solo.ID)
	prodID := billing.ProductID(solo.ProductID)
	pspID := billing.PSPID(solo.PspID)
	psp := solo.PspID
	var localAmount *int64
	if solo.Amount > 0 {
		amt := solo.Amount
		localAmount = &amt
	}
	localSnap := reconcile.LocalSubscriptionSnapshot{
		SubscriptionID: subID,
		Status:         solo.Status,
		EndReason:      solo.EndReason,
		EndedAt:        solo.EndedAt,
		Amount:         localAmount,
		Currency:       solo.Currency,
	}

	// If the PSP schedule is already confirmed canceled, absent, or paused, it
	// is no longer actively billing — never open drift.still_billing_canceled,
	// and surface access.missing only when the customer's paid cycle from the
	// recent post-cancel charge still covers now with zero active access.
	providerStopped := solo.Provider.Status == string(reconcile.ProviderScheduleCanceled) ||
		solo.Provider.Status == string(reconcile.ProviderScheduleAbsent) ||
		solo.Provider.Status == string(reconcile.ProviderSchedulePaused)
	if providerStopped {
		if !solo.HasRecentCharge || solo.HasActiveAccess || !soloPaidPeriodStillLive(solo, now) {
			return nil, nil
		}
		payID := billing.PaymentID(solo.LatestPaymentID)
		ev := map[string]any{
			"drift_class":          string(reconcile.DriftClassStillBillingCanceledSolo),
			"customer_id":          solo.CustomerID.String(),
			"subscription_id":      subID.String(),
			"product_id":           prodID.String(),
			"product_key":          solo.ProductKey,
			"rail":                 solo.Rail,
			"rail_subscription_id": solo.RailSubscriptionID,
			"end_reason":           solo.EndReason,
			"latest_payment_id":    payID.String(),
			"amount":               strconv.FormatInt(solo.LatestAmount, 10),
			"currency":             solo.LatestCurrency,
			"charged_at":           solo.LatestChargedAt.UTC().Format(time.RFC3339),
			"recent_charge_count":  solo.RecentChargeCount,
			"verification_queued":  verificationQueued,
			"cause":                "still_billing_canceled_without_access",
			"local_subscription":   localSnap.EvidenceMap(),
		}
		recommend.GrantAccessOffer(
			billing.CustomerID(solo.CustomerID),
			prodID,
			fmt.Sprintf("confirmed %s charge on canceled/%s schedule %s", moneyutil.FormatAmount(solo.LatestAmount, solo.LatestCurrency), solo.EndReason, solo.RailSubscriptionID),
		).Apply(ev)
		if psEv := solo.Provider.EvidenceMap(); psEv != nil {
			ev["provider_schedule"] = psEv
		}
		if solo.EndedAt != nil {
			ev["ended_at"] = solo.EndedAt.UTC().Format(time.RFC3339)
		}
		action := fmt.Sprintf("Canceled (%s) %s schedule %s (%s) charged %s on %s with no active access for %q; approve grant_access to restore access now.",
			nonEmptyOr(solo.EndReason, "unknown"), solo.Rail, nonEmptyOr(solo.RailSubscriptionID, subID.String()), subID,
			moneyutil.FormatAmount(solo.LatestAmount, solo.LatestCurrency), solo.LatestChargedAt.UTC().Format(time.DateOnly), solo.ProductKey)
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

	// Schedule is live (or unverified with recent post-cancel charge): surface
	// unified drift.still_billing_canceled with upfront blast radius and
	// symmetric Match-PSP (adopt_or_revive) vs Match-Local (cancel_provider_schedule,
	// cancel_and_refund) operator actions.
	refundCutoff := now.Add(-reconcile.IncidentRefundWindow)
	blast, err := reconcile.LoadBlastRadius(
		ctx, q, scope.Merchant.UUID(), solo.ID, solo.Rail, solo.RailSubscriptionID,
		refundSince, solo.EndedAt, true, refundCutoff,
	)
	if err != nil {
		return nil, fmt.Errorf("con: solo still-billing %s blast radius: %w", solo.ID, err)
	}
	targetedPayments := blast.TargetedPaymentIDs()
	offersMap := map[string]recommend.ActionOffer{
		recommend.ActionAdoptOrRevive:          recommend.AdoptOrReviveParams(subID, pspID, solo.RailSubscriptionID),
		recommend.ActionCancelProviderSchedule: recommend.CancelProviderScheduleParams(pspID, solo.RailSubscriptionID, subID),
	}
	recommendedAction := soloStillBillingRecommendedAction(solo.EndReason, solo.HasRecentCharge, len(targetedPayments))
	if len(targetedPayments) > 0 {
		offersMap[recommend.ActionCancelAndRefund] = recommend.CancelAndRefundScheduleParams(pspID, solo.RailSubscriptionID, subID, targetedPayments)
	}

	ev := map[string]any{
		"drift_class":             string(reconcile.DriftClassStillBillingCanceledSolo),
		"customer_id":             solo.CustomerID.String(),
		"subscription_id":         subID.String(),
		"product_id":              prodID.String(),
		"product_key":             solo.ProductKey,
		"rail":                    solo.Rail,
		"rail_subscription_id":    solo.RailSubscriptionID,
		"end_reason":              solo.EndReason,
		"recent_charge_count":     solo.RecentChargeCount,
		"verification_queued":     verificationQueued,
		"has_active_access":       solo.HasActiveAccess,
		"provider_cancel_pending": solo.HasOpenProviderCancel,
		"local_subscription":      localSnap.EvidenceMap(),
		"blast_radius":            blast.EvidenceMap(),
	}
	if solo.Status == string(models.StatusEnded) {
		recommend.NewOffers(recommendedAction, offersMap).Apply(ev)
	}
	if psEv := solo.Provider.EvidenceMap(); psEv != nil {
		ev["provider_schedule"] = psEv
	}
	if solo.EndedAt != nil {
		ev["ended_at"] = solo.EndedAt.UTC().Format(time.RFC3339)
	}
	if solo.HasRecentCharge && solo.LatestPaymentID != uuid.Nil {
		ev["latest_payment_id"] = billing.PaymentID(solo.LatestPaymentID).String()
		ev["amount"] = strconv.FormatInt(solo.LatestAmount, 10)
		ev["currency"] = solo.LatestCurrency
		ev["charged_at"] = solo.LatestChargedAt.UTC().Format(time.RFC3339)
	}
	var action string
	switch {
	case solo.Status != string(models.StatusEnded) && solo.HasOpenProviderCancel:
		action = fmt.Sprintf("NMI schedule %s is still live with a stop queued. Verify the stop before the next rebill.", solo.RailSubscriptionID)
	case solo.Status != string(models.StatusEnded):
		action = fmt.Sprintf("The import schedules %s to end on %s while its NMI schedule is live. If the source cancellation is confirmed, cancel the subscription before NMI's next rebill and keep its paid access.",
			subID, solo.EndedAt.UTC().Format(time.RFC3339))
	case solo.HasRecentCharge && len(targetedPayments) > 0:
		action = fmt.Sprintf("Canceled (%s) %s schedule %s (%s) is still billing for %q (charged %s on %s): approve adopt_or_revive to revive locally and restore access, cancel_and_refund to stop the schedule and refund its most recent post-cancel charge within the last month, cancel_provider_schedule to stop without refunding, or dismiss.",
			nonEmptyOr(solo.EndReason, "unknown"), solo.Rail, nonEmptyOr(solo.RailSubscriptionID, subID.String()), subID,
			solo.ProductKey, moneyutil.FormatAmount(solo.LatestAmount, solo.LatestCurrency), solo.LatestChargedAt.UTC().Format(time.DateOnly))
	case solo.HasRecentCharge:
		action = fmt.Sprintf("Canceled (%s) %s schedule %s (%s) is still billing for %q (charged %s on %s): approve adopt_or_revive to revive locally and restore access, cancel_provider_schedule to stop without refunding, or dismiss.",
			nonEmptyOr(solo.EndReason, "unknown"), solo.Rail, nonEmptyOr(solo.RailSubscriptionID, subID.String()), subID,
			solo.ProductKey, moneyutil.FormatAmount(solo.LatestAmount, solo.LatestCurrency), solo.LatestChargedAt.UTC().Format(time.DateOnly))
	default:
		action = fmt.Sprintf("Canceled (%s) %s schedule %s (%s) is still live at the provider for %q: approve adopt_or_revive to revive locally and restore access, cancel_provider_schedule to stop it at the provider, or dismiss.",
			nonEmptyOr(solo.EndReason, "unknown"), solo.Rail, nonEmptyOr(solo.RailSubscriptionID, subID.String()), subID, solo.ProductKey)
	}
	return &ConvergeFinding{
		Kind:              KindStillBillingCanceled,
		Detail:            ":" + solo.ID.String(),
		Shape:             ShapeMismatch,
		Class:             ClassAdmin,
		Severity:          SeverityCritical,
		SubjectKey:        "subscription:" + solo.ID.String(),
		Provider:          "self",
		PSPID:             &psp,
		Evidence:          ev,
		RecommendedAction: action,
	}, nil
}

// soloPaidPeriodStillLive reports whether a stopped schedule's most recent
// post-cancel charge still entitles the customer to active access at now.
func soloPaidPeriodStillLive(solo driftScheduleCandidate, now time.Time) bool {
	if !solo.HasRecentCharge || solo.LatestChargedAt.IsZero() {
		return false
	}
	dur := time.Duration(solo.CadenceHours) * time.Hour
	if dur <= 0 {
		dur = 30 * 24 * time.Hour
	}
	return solo.LatestChargedAt.Add(dur).After(now)
}

// soloStillBillingRecommendedAction picks the default operator action for a
// solo drift.still_billing_canceled incident:
//   - unknown cancel with a confirmed recent settled charge -> adopt_or_revive
//     (mistaken legacy downgrade still paying; restore access without creating
//     a duplicate since duplicates are separated into drift.duplicate_billing);
//   - explicit cancel (user/merchant) with post-cancel refundable charges ->
//     cancel_and_refund;
//   - otherwise (dead/declining schedule with no settled charge in 180d, or
//     explicit cancel with $0 post-cancel charges) -> cancel_provider_schedule.
func soloStillBillingRecommendedAction(endReason string, hasRecentCharge bool, targetedPayments int) string {
	er := strings.TrimSpace(endReason)
	if (er == "" || er == string(models.EndReasonUnknown)) && hasRecentCharge {
		return recommend.ActionAdoptOrRevive
	}
	if targetedPayments > 0 {
		return recommend.ActionCancelAndRefund
	}
	return recommend.ActionCancelProviderSchedule
}

// duplicateRecommendedAction picks the default operator action for a duplicate
// subscription finding:
//   - refundableCount > 0 -> cancel_and_refund (stop the duplicate schedule and
//     refund its most recent refundable charge within 31d);
//   - refundableCount == 0 -> cancel_provider_schedule (stop a dead/declining
//     or $0-refundable duplicate schedule without refunding, while still
//     offering both actions).
func duplicateRecommendedAction(refundableCount int) string {
	if refundableCount > 0 {
		return recommend.ActionCancelAndRefund
	}
	return recommend.ActionCancelProviderSchedule
}

func driftDuplicateFinding(
	ctx context.Context,
	q *gen.Queries,
	merchantID uuid.UUID,
	dup, kept driftScheduleCandidate,
	activeSubID uuid.UUID,
	now, refundSince time.Time,
) (ConvergeFinding, error) {
	refundCutoff := now.Add(-reconcile.IncidentRefundWindow)
	blast, err := reconcile.LoadBlastRadius(
		ctx, q, merchantID, dup.ID, dup.Rail, dup.RailSubscriptionID,
		refundSince, dup.EndedAt, true, refundCutoff,
	)
	if err != nil {
		return ConvergeFinding{}, fmt.Errorf("con: drift duplicate %s blast radius: %w", dup.ID, err)
	}

	overlapCharges, err := q.DuplicateSubscriptionCharges(ctx, gen.DuplicateSubscriptionChargesParams{
		MerchantID:     merchantID,
		SubscriptionID: dup.ID,
		Since:          kept.StartedAt.UTC(),
	})
	if err != nil {
		return ConvergeFinding{}, fmt.Errorf("con: drift duplicate %s overlap charges: %w", dup.ID, err)
	}
	ccbillOne := false
	if dup.Rail == string(models.RailCCBill) && strings.TrimSpace(dup.RailSubscriptionID) != "" {
		n, err := q.CountSubscriptionCharges(ctx, gen.CountSubscriptionChargesParams{
			MerchantID:     merchantID,
			SubscriptionID: dup.ID,
		})
		if err != nil {
			return ConvergeFinding{}, fmt.Errorf("con: drift duplicate %s charge count: %w", dup.ID, err)
		}
		ccbillOne = n == 1
	}

	dupID, keptID := billing.SubscriptionID(dup.ID), billing.SubscriptionID(kept.ID)
	var latestRefundableID billing.PaymentID
	if blast.LatestTargeted != nil {
		latestRefundableID = blast.LatestTargeted.PaymentID
	}

	latestPayID := dup.LatestPaymentID
	latestAmount := dup.LatestAmount
	latestCurrency := dup.LatestCurrency
	latestChargedAt := dup.LatestChargedAt
	if blast.LatestTargeted != nil {
		latestPayID = blast.LatestTargeted.PaymentID.UUID()
		latestAmount = blast.LatestTargeted.Amount
		latestCurrency = blast.LatestTargeted.Currency
		latestChargedAt = blast.LatestTargeted.OccurredAt
	} else if len(blast.Charges) > 0 {
		latestPayID = blast.Charges[0].PaymentID.UUID()
		latestAmount = blast.Charges[0].Amount
		latestCurrency = blast.Charges[0].Currency
		latestChargedAt = blast.Charges[0].OccurredAt
	}

	keptCurrency := moneyutil.NormalizeCurrency(kept.Currency)
	if keptCurrency == "" {
		keptCurrency = moneyutil.NormalizeCurrency(kept.LatestCurrency)
	}
	dupCurrency := moneyutil.NormalizeCurrency(dup.Currency)
	if dupCurrency == "" {
		dupCurrency = moneyutil.NormalizeCurrency(latestCurrency)
	}
	if dupCurrency == "" && len(overlapCharges) > 0 {
		dupCurrency = moneyutil.NormalizeCurrency(overlapCharges[0].Currency)
	}
	overlap := computeDuplicateOverlapBreakdown(overlapCharges, keptCurrency, ccbillOne, now)
	blastEv := blast.EvidenceMap()
	overlap.applyToBlastEvidence(blastEv)

	var dupLocalAmount *int64
	if dup.Amount > 0 {
		amt := dup.Amount
		dupLocalAmount = &amt
	}
	recommendedAction := duplicateRecommendedAction(blast.RefundableCount)
	ev := map[string]any{
		"drift_class":               string(reconcile.DriftClassDuplicateBilling),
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
		"recent_charge_count":       blast.ChargeCount,
		"duplicate":                 driftLeg(dup),
		"kept":                      driftLeg(kept),
		"local_subscription": reconcile.LocalSubscriptionSnapshot{
			SubscriptionID: dupID,
			Status:         dup.Status,
			EndReason:      dup.EndReason,
			EndedAt:        dup.EndedAt,
			Amount:         dupLocalAmount,
			Currency:       dup.Currency,
		}.EvidenceMap(),
		"blast_radius":      blastEv,
		"charge_count":      blast.ChargeCount,
		"totals":            amounts(blast.Totals),
		"refund_scope":      "latest",
		"refundable_count":  blast.RefundableCount,
		"refundable_totals": amounts(blast.RefundableTotals),
	}
	offers := recommend.DuplicateSubscriptionOffers(
		dupID, keptID, billing.PSPID(dup.PspID), dup.RailSubscriptionID,
		latestRefundableID, recommendedAction,
	)
	if !kept.IsCanceled && overlap.netTotal > 0 {
		keptSub, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{
			MerchantID: merchantID,
			ID:         kept.ID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return ConvergeFinding{}, fmt.Errorf("con: drift duplicate kept subscription %s: %w", kept.ID, err)
		}
		if err == nil && !keptSub.CancelAtPeriodEnd && canOfferCreditAndTakeover(
			keptSub.Status, keptSub.CollectionPolicy, keptSub.Rail, models.DerefStr(keptSub.RailSubscriptionID),
			keptCurrency, dupCurrency, overlap.netTotal,
		) {
			offers = offers.WithCreditAndTakeover(
				dupID, keptID, billing.PSPID(dup.PspID), dup.RailSubscriptionID,
				keptCurrency, overlap.netTotal,
			)
		}
	}
	offers.Apply(ev)
	if psEv := dup.Provider.EvidenceMap(); psEv != nil {
		ev["provider_schedule"] = psEv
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

	action := driftDuplicateAction(
		dup, kept, dupID, keptID, latestAmount, latestCurrency, latestChargedAt,
		blast.RefundableCount, offers.RecommendedAction == recommend.ActionCreditAndTakeover, overlap.netTotal, keptCurrency,
	)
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

func driftDuplicateAction(
	dup, kept driftScheduleCandidate,
	dupID, keptID billing.SubscriptionID,
	latestAmount int64, latestCurrency string, latestChargedAt time.Time,
	refundableCount int, creditAndTakeover bool, creditAmount int64, creditCurrency string,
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
		keptAction = fmt.Sprintf("reviving and keeping older/lower-priced %s%s (canceled/%s, started %s)", keptID, keptPrice, nonEmptyOr(kept.EndReason, "unknown"), kept.StartedAt.UTC().Format(time.DateOnly))
	}
	if creditAndTakeover && creditAmount > 0 && creditCurrency != "" {
		return fmt.Sprintf("Customer is actively double-billed for %q: duplicate %s schedule %s (%s%s)%s overlaps with %s. Approve credit_and_takeover to stop duplicate billing, move %s to OpenRails billing if needed, issue %s in same-currency prepaid credit for the full overlap, and email the customer so they can request a card refund if preferred. Alternatively, approve cancel_and_refund, cancel_provider_schedule, or dismiss this record.",
			dup.ProductKey, dup.Rail, nonEmptyOr(dup.RailSubscriptionID, dupID.String()), dupID, dupPrice, chargeClause, keptAction, keptID, moneyutil.FormatAmount(creditAmount, creditCurrency))
	}
	if refundableCount > 0 {
		refundClause := fmt.Sprintf("cancel duplicate schedule %s at the provider and refund its most recent charge (%s)", nonEmptyOr(dup.RailSubscriptionID, dupID.String()), moneyutil.FormatAmount(latestAmount, latestCurrency))
		return fmt.Sprintf("Customer is actively double-billed for %q: duplicate %s schedule %s (%s%s)%s overlaps with %s. Approve cancel_and_refund to %s, cancel_provider_schedule to stop the duplicate schedule without refunding, or dismiss this record.",
			dup.ProductKey, dup.Rail, nonEmptyOr(dup.RailSubscriptionID, dupID.String()), dupID, dupPrice, chargeClause, keptAction, refundClause)
	}
	return fmt.Sprintf("Customer is actively double-billed for %q: duplicate %s schedule %s (%s%s)%s overlaps with %s. Approve cancel_provider_schedule or cancel_and_refund to stop the duplicate schedule at the provider, or dismiss this record.",
		dup.ProductKey, dup.Rail, nonEmptyOr(dup.RailSubscriptionID, dupID.String()), dupID, dupPrice, chargeClause, keptAction)
}

func driftLeg(c driftScheduleCandidate) map[string]any {
	var amt *int64
	if c.Amount > 0 {
		v := c.Amount
		amt = &v
	}
	var cur *string
	if c.Currency != "" {
		v := c.Currency
		cur = &v
	}
	return buildDuplicateLeg(duplicateLegInput{
		ID:                 c.ID,
		PspID:              c.PspID,
		Rail:               c.Rail,
		RailSubscriptionID: c.RailSubscriptionID,
		CustomerID:         c.CustomerID,
		ProductKey:         c.ProductKey,
		Status:             c.Status,
		EndReason:          c.EndReason,
		StartedAt:          c.StartedAt,
		EndedAt:            c.EndedAt,
		LastChargeAt:       c.LatestChargedAt,
		Amount:             amt,
		Currency:           cur,
		Provider:           c.Provider,
	})
}

func nonEmptyOr(s, fallback string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}

// driftFindings runs all provider-vs-local schedule drift detectors for scope:
//   - still-billing canceled (duplicate and solo)
//   - provider-ended / paused / absent (auto-converging confirmed post-floor
//     cancellations when writable, strictly surfacing when writes = readonly)
//   - unlinked live provider schedules (merchant-wide only)
//   - active/past_due recurring terms mismatches
//   - active subscriptions backed by an active provider schedule with zero live
//     product access
func (p *conPass) driftFindings(ctx context.Context, scope Scope, now time.Time) ([]ConvergeFinding, error) {
	readOnly := (controls.View{DB: p.e.DB}).Posture(ctx, scope.Merchant.UUID()).ReadOnly()

	var out []ConvergeFinding
	stillBilling, err := p.driftStillBillingFindings(ctx, scope, now)
	if err != nil {
		return nil, err
	}
	out = append(out, stillBilling...)

	providerEnded, err := p.driftProviderEndedFindings(ctx, scope, now, readOnly)
	if err != nil {
		return nil, err
	}
	out = append(out, providerEnded...)

	unlinked, err := p.driftUnlinkedScheduleFindings(ctx, scope)
	if err != nil {
		return nil, err
	}
	out = append(out, unlinked...)

	termsMismatch, err := p.driftTermsMismatchFindings(ctx, scope)
	if err != nil {
		return nil, err
	}
	out = append(out, termsMismatch...)

	return out, nil
}

func (p *conPass) driftProviderEndedFindings(ctx context.Context, scope Scope, now time.Time, readOnly bool) ([]ConvergeFinding, error) {
	mid := scope.Merchant.UUID()
	var rows []reconcile.ProviderEndedDrift
	if readOnly {
		policy, perr := entitlements.LoadDunningAccessPolicy(merchant.WithID(ctx, scope.Merchant), p.e.DB)
		if perr != nil {
			return nil, fmt.Errorf("con: load dunning policy: %w", perr)
		}
		var err error
		rows, err = reconcile.DiffProviderEnded(ctx, p.e.DB.Gen(ctx), mid, nil, scope.Customer, now, policy, convergeScanCap)
		if err != nil {
			return nil, fmt.Errorf("con: scan provider-ended drift: %w", err)
		}
		markTruncated(ctx, len(rows), KindDriftProviderEnded)
	} else {
		lc := subscriptions.NewSubscriptionLifecycleService(p.e.DB, nil, nil, nil, nil, clockwork.NewFakeClockAt(now))
		converged, remaining, err := reconcile.ConvergeProviderEnded(ctx, p.e.DB, lc, mid, nil, scope.Customer, now, convergeScanCap)
		if err != nil {
			return nil, fmt.Errorf("con: converge provider-ended drift: %w", err)
		}
		markTruncated(ctx, converged+len(remaining), KindDriftProviderEnded)
		rows = remaining
	}
	return filterProviderEndedFindings(rows), nil
}

// filterProviderEndedFindings maps non-converged provider-ended drift rows to
// drift.provider_ended findings, excluding paused schedules: a paused schedule
// (e.g. NMI dunning/updater pause or manual pause) is not ended and must not
// falsely trigger ACCESS, NOT PAYING (drift.provider_ended).
func filterProviderEndedFindings(rows []reconcile.ProviderEndedDrift) []ConvergeFinding {
	out := make([]ConvergeFinding, 0, len(rows))
	for _, d := range rows {
		if d.ProviderStatus == reconcile.ProviderSchedulePaused {
			continue
		}
		out = append(out, providerEndedFinding(d))
	}
	return out
}

func providerEndedFinding(d reconcile.ProviderEndedDrift) ConvergeFinding {
	subID := billing.SubscriptionID(d.SubscriptionID)
	prodID := billing.ProductID(d.ProductID)
	pspID := billing.PSPID(d.PSPID)
	psp := d.PSPID
	obs := d.ProviderObservedAt.UTC()
	psSnap := reconcile.ProviderScheduleSnapshot{
		PSPID:              d.PSPID,
		Rail:               d.Rail,
		RailSubscriptionID: d.RailSubscriptionID,
		Status:             string(d.ProviderStatus),
		RawStatus:          d.ProviderRawStatus,
		NextBillingAt:      d.ProviderNextBillAt,
		ObservedAt:         &obs,
		ObservationSource:  d.ObservationSource,
	}
	localSnap := reconcile.LocalSubscriptionSnapshot{
		SubscriptionID: subID,
		Status:         d.LocalStatus,
		DunningState:   d.DunningState,
	}
	ev := map[string]any{
		"drift_class":          string(reconcile.DriftClassProviderEnded),
		"customer_id":          d.CustomerID.String(),
		"subscription_id":      subID.String(),
		"product_id":           prodID.String(),
		"product_key":          d.ProductKey,
		"psp_id":               pspID.String(),
		"rail":                 d.Rail,
		"rail_subscription_id": d.RailSubscriptionID,
		"provider_status":      string(d.ProviderStatus),
		"has_active_access":    d.HasActiveAccess,
		"local_subscription":   localSnap.EvidenceMap(),
	}
	if psEv := psSnap.EvidenceMap(); psEv != nil {
		ev["provider_schedule"] = psEv
	}
	if d.ProviderCanceledAt != nil {
		ev["provider_canceled_at"] = d.ProviderCanceledAt.UTC().Format(time.RFC3339)
	}
	if d.ProviderEndReason != "" {
		ev["provider_end_reason"] = d.ProviderEndReason
	}
	recommend.Single(
		recommend.ActionAdoptOrRevive,
		recommend.AdoptOrReviveParams(subID, pspID, d.RailSubscriptionID),
	).Apply(ev)
	action := fmt.Sprintf("Subscription %s (%s) for %q is %s locally while %s schedule %s is %s at the provider: approve adopt_or_revive to end it locally and recompute access, or dismiss.",
		subID, d.CustomerID, d.ProductKey, d.LocalStatus, d.Rail, nonEmptyOr(d.RailSubscriptionID, subID.String()), d.ProviderStatus)
	return ConvergeFinding{
		Kind:              KindDriftProviderEnded,
		Detail:            ":" + d.SubscriptionID.String(),
		Shape:             ShapeExcess,
		Class:             ClassAdmin,
		Severity:          SeverityHigh,
		SubjectKey:        "subscription:" + d.SubscriptionID.String(),
		Provider:          "self",
		PSPID:             &psp,
		Evidence:          ev,
		RecommendedAction: action,
	}
}

func (p *conPass) driftUnlinkedScheduleFindings(ctx context.Context, scope Scope) ([]ConvergeFinding, error) {
	if scope.Customer != nil {
		skipStanding(ctx, KindDriftUnlinkedSchedule)
		return nil, nil
	}
	rows, err := reconcile.DiffUnlinkedProviderSchedules(ctx, p.e.DB.Gen(ctx), scope.Merchant.UUID(), nil, convergeScanCap)
	if err != nil {
		return nil, fmt.Errorf("con: scan unlinked provider schedules: %w", err)
	}
	markTruncated(ctx, len(rows), KindDriftUnlinkedSchedule)
	out := make([]ConvergeFinding, 0, len(rows))
	for _, d := range rows {
		out = append(out, unlinkedScheduleFinding(d))
	}
	return out, nil
}

func unlinkedScheduleFinding(d reconcile.UnlinkedScheduleDrift) ConvergeFinding {
	pspID := billing.PSPID(d.PSPID)
	psp := d.PSPID
	obs := d.ObservedAt.UTC()
	psSnap := reconcile.ProviderScheduleSnapshot{
		PSPID:              d.PSPID,
		Rail:               d.Rail,
		RailSubscriptionID: d.RailSubscriptionID,
		Status:             string(d.Status),
		RawStatus:          d.RawStatus,
		Amount:             d.Amount,
		RawAmount:          d.RawAmount,
		Currency:           d.Currency,
		IntervalDays:       d.IntervalDays,
		IntervalMonths:     d.IntervalMonths,
		NextBillingAt:      d.NextBillingAt,
		ObservedAt:         &obs,
		ObservationSource:  d.ObservationSource,
	}
	ev := map[string]any{
		"drift_class":          string(reconcile.DriftClassUnlinkedProviderSchedule),
		"psp_id":               pspID.String(),
		"rail":                 d.Rail,
		"rail_subscription_id": d.RailSubscriptionID,
	}
	if d.RemoteCustomerRef != "" {
		ev["remote_customer_ref"] = d.RemoteCustomerRef
	}
	if d.RemotePlanID != "" {
		ev["remote_plan_id"] = d.RemotePlanID
	}
	if psEv := psSnap.EvidenceMap(); psEv != nil {
		ev["provider_schedule"] = psEv
	}
	recommend.NewOffers(recommend.ActionAdoptOrRevive, map[string]recommend.ActionOffer{
		recommend.ActionAdoptOrRevive:          recommend.AdoptOrReviveParams(billing.SubscriptionID{}, pspID, d.RailSubscriptionID),
		recommend.ActionCancelProviderSchedule: recommend.CancelProviderScheduleParams(pspID, d.RailSubscriptionID, billing.SubscriptionID{}),
	}).Apply(ev)
	action := fmt.Sprintf("Live %s schedule %s is billing at the provider with no matching local subscription: approve adopt_or_revive to adopt it locally, cancel_provider_schedule to stop it at the provider, or dismiss.",
		d.Rail, d.RailSubscriptionID)
	return ConvergeFinding{
		Kind:              KindDriftUnlinkedSchedule,
		Detail:            d.RailSubscriptionID,
		Shape:             ShapeMissing,
		Class:             ClassAdmin,
		Severity:          SeverityCritical,
		SubjectKey:        d.RailSubscriptionID,
		Provider:          "self",
		PSPID:             &psp,
		Evidence:          ev,
		RecommendedAction: action,
	}
}

func (p *conPass) driftTermsMismatchFindings(ctx context.Context, scope Scope) ([]ConvergeFinding, error) {
	rows, err := reconcile.DiffTermsMismatch(ctx, p.e.DB.Gen(ctx), scope.Merchant.UUID(), nil, scope.Customer, convergeScanCap)
	if err != nil {
		return nil, fmt.Errorf("con: scan terms mismatch drift: %w", err)
	}
	markTruncated(ctx, len(rows), KindDriftTermsMismatch)
	out := make([]ConvergeFinding, 0, len(rows))
	for _, d := range rows {
		// Paused schedules are not recurring price/cadence disagreements.
		if d.Paused {
			continue
		}
		out = append(out, termsMismatchFinding(d))
	}
	return out, nil
}

func termsMismatchFinding(d reconcile.TermsMismatchDrift) ConvergeFinding {
	subID := billing.SubscriptionID(d.SubscriptionID)
	prodID := billing.ProductID(d.ProductID)
	pspID := billing.PSPID(d.PSPID)
	psp := d.PSPID
	localSnap := reconcile.LocalSubscriptionSnapshot{
		SubscriptionID: subID,
		Status:         d.LocalStatus,
		Amount:         d.LocalAmount,
		Currency:       d.LocalCurrency,
	}
	var mismatches []string
	if d.AmountMismatch {
		mismatches = append(mismatches, "amount")
	}
	if d.CurrencyMismatch {
		mismatches = append(mismatches, "currency")
	}
	if d.CadenceMismatch {
		mismatches = append(mismatches, "cadence")
	}
	ev := map[string]any{
		"drift_class":          string(reconcile.DriftClassTermsMismatch),
		"customer_id":          d.CustomerID.String(),
		"subscription_id":      subID.String(),
		"product_id":           prodID.String(),
		"product_key":          d.ProductKey,
		"psp_id":               pspID.String(),
		"rail":                 d.Rail,
		"rail_subscription_id": d.RailSubscriptionID,
		"mismatches":           mismatches,
		"local_subscription":   localSnap.EvidenceMap(),
	}
	if psEv := d.Provider.EvidenceMap(); psEv != nil {
		ev["provider_schedule"] = psEv
	}
	recommend.NewOffers(recommend.ActionAdoptOrRevive, map[string]recommend.ActionOffer{
		recommend.ActionAdoptOrRevive:          recommend.AdoptOrReviveParams(subID, pspID, d.RailSubscriptionID),
		recommend.ActionCancelProviderSchedule: recommend.CancelProviderScheduleParams(pspID, d.RailSubscriptionID, subID),
	}).Apply(ev)
	action := fmt.Sprintf("Live %s schedule %s (%s) for %q disagrees with local recurring terms (%s): approve adopt_or_revive to adopt the provider's terms locally, cancel_provider_schedule to stop the schedule, or dismiss.",
		d.Rail, nonEmptyOr(d.RailSubscriptionID, subID.String()), subID, d.ProductKey, strings.Join(mismatches, ", "))
	return ConvergeFinding{
		Kind:              KindDriftTermsMismatch,
		Detail:            ":" + d.SubscriptionID.String(),
		Shape:             ShapeMismatch,
		Class:             ClassAdmin,
		Severity:          SeverityHigh,
		SubjectKey:        "subscription:" + d.SubscriptionID.String(),
		Provider:          "self",
		PSPID:             &psp,
		Evidence:          ev,
		RecommendedAction: action,
	}
}
