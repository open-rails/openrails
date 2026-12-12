package entitlements

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/servicelog"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

const (
	renewalGraceCap      = 24 * time.Hour
	renewalGraceFloor    = 2 * time.Hour
	renewalGraceFraction = 10
)

// RenewalGraceDuration returns the bounded renewal grace allowance for a
// billing period: min(24h, max(2h, period/10)). An unknown or non-positive
// period defaults to the 24h cap (fail-open).
func RenewalGraceDuration(period time.Duration) time.Duration {
	if period <= 0 {
		return renewalGraceCap
	}
	return min(renewalGraceCap, max(renewalGraceFloor, period/renewalGraceFraction))
}

// DunningAccessPolicy holds the merchant's access rules during dunning and
// held engine renewals.
type DunningAccessPolicy struct {
	SuspendDuringDunning bool
	SuspendWhenHeld      bool
}

// SubscriptionItemFact is one live (non-removed) item on a subscription.
type SubscriptionItemFact struct {
	ProductID                     uuid.UUID
	Quantity                      *int
	IsPrimary                     bool
	AccessDurationHoursSnapshot   *int
	ProviderAccessDefaultSnapshot bool
}

// SubscriptionFact is the current state of one non-deleted subscription.
type SubscriptionFact struct {
	ID                            uuid.UUID
	ProductID                     uuid.UUID
	Quantity                      *int
	Status                        models.SubscriptionStatus
	SubStatus                     *models.SubscriptionSubStatus
	CollectionPolicy              models.CollectionPolicy
	CancelAtPeriodEnd             bool
	CancelType                    *models.CancelType
	StartedAt                     *time.Time
	CurrentPeriodStartsAt         *time.Time
	CurrentPeriodEndsAt           *time.Time
	CanceledAt                    *time.Time
	EndedAt                       *time.Time
	ProviderReadAt                *time.Time
	AccessDurationHoursSnapshot   *int
	ProviderAccessDefaultSnapshot bool
	CalendarAnchorAt              *time.Time
	BillingIntervalHours          *int
	BillingIntervalMonths         *int
	BookAsOf                      *time.Time
	HasInFlightCollection         bool
	Items                         []SubscriptionItemFact
}

// PaidPeriodFact is one paid subscription invoice line period.
type PaidPeriodFact struct {
	SubscriptionID      uuid.UUID
	ProductID           uuid.UUID
	PaymentID           *uuid.UUID
	BillKind            string
	StartsAt            *time.Time
	EndsAt              *time.Time
	Quantity            *int
	RefundAccessRevoked bool
}

// ExistingAccessRow is one non-deleted billing.product_access row currently
// persisted for the customer.
type ExistingAccessRow struct {
	ID                      uuid.UUID
	ProductID               uuid.UUID
	SourceType              models.AccessSourceType
	SourceID                string
	PaymentID               *uuid.UUID
	StartsAt                time.Time
	EndsAt                  *time.Time
	GrantedEndsAt           *time.Time
	RevokedAt               *time.Time
	RevokeReason            *models.AccessRevokeReason
	Quantity                *int
	ReferencedByInvoiceLine bool
	PaymentRefundRevoked    bool
}

// RecomputeInput holds all customer facts needed to compute the customer's
// billing.product_access projection deterministically with zero side effects.
type RecomputeInput struct {
	Subscriptions []SubscriptionFact
	PaidPeriods   []PaidPeriodFact
	Existing      []ExistingAccessRow
	Policy        DunningAccessPolicy
	Now           time.Time
}

// ProjectedWindow is one desired non-deleted billing.product_access row.
type ProjectedWindow struct {
	ExistingID    *uuid.UUID
	ProductID     uuid.UUID
	SourceType    models.AccessSourceType
	SourceID      string
	PaymentID     *uuid.UUID
	StartsAt      time.Time
	EndsAt        *time.Time
	GrantedEndsAt *time.Time
	RevokedAt     *time.Time
	RevokeReason  *models.AccessRevokeReason
	Quantity      *int
}

// AccessDiff is the minimal-churn set of mutations needed to align persisted
// billing.product_access rows with ComputeCustomerAccess output.
type AccessDiff struct {
	Inserts         []ProjectedWindow
	Updates         []ProjectedWindow
	HardDeleteGrace []uuid.UUID
	SoftDeletes     []uuid.UUID
	EndedIDs        []uuid.UUID // rows newly ended/revoked/deleted for servicelog.EndAccess
}

// Empty reports whether applying this diff requires no database writes.
func (d AccessDiff) Empty() bool {
	return len(d.Inserts) == 0 && len(d.Updates) == 0 && len(d.HardDeleteGrace) == 0 && len(d.SoftDeletes) == 0
}

type subProdKey struct {
	sourceID  string
	productID uuid.UUID
}

// ComputeCustomerAccess deterministically computes the complete set of desired
// non-deleted billing.product_access rows for one customer from immutable and
// current billing facts. It performs zero DB, clock, or network I/O.
func ComputeCustomerAccess(in RecomputeInput) []ProjectedWindow {
	now := in.Now.UTC()
	subsByID := make(map[string]*SubscriptionFact, len(in.Subscriptions))
	for i := range in.Subscriptions {
		s := &in.Subscriptions[i]
		subsByID[s.ID.String()] = s
	}

	paidBySub := make(map[string][]PaidPeriodFact)
	for _, pp := range in.PaidPeriods {
		key := pp.SubscriptionID.String()
		paidBySub[key] = append(paidBySub[key], pp)
	}

	var (
		grants       []ExistingAccessRow
		purchases    []ExistingAccessRow
		bookHistory  []ExistingAccessRow
		existingSubs []ExistingAccessRow
		liveGraces   = make(map[subProdKey][]ExistingAccessRow)
		closedGraces []ExistingAccessRow
	)
	for _, row := range in.Existing {
		switch row.SourceType {
		case models.AccessSourceGrant:
			grants = append(grants, row)
		case models.AccessSourcePurchase:
			purchases = append(purchases, row)
		case models.AccessSourceBookHistory:
			bookHistory = append(bookHistory, row)
		case models.AccessSourceSubscription:
			existingSubs = append(existingSubs, row)
		case models.AccessSourceGrace:
			if row.RevokedAt != nil || (row.EndsAt != nil && !row.EndsAt.After(now)) {
				closedGraces = append(closedGraces, row)
			} else {
				k := subProdKey{sourceID: row.SourceID, productID: row.ProductID}
				liveGraces[k] = append(liveGraces[k], row)
			}
		}
	}

	var out []ProjectedWindow

	// 1. Preserve manual/comp/import grants verbatim.
	for _, g := range grants {
		out = append(out, projectedFromExisting(g))
	}

	// 2. Preserve one-off purchases, enforcing refund_access_revoked if set.
	for _, p := range purchases {
		w := projectedFromExisting(p)
		if p.PaymentRefundRevoked && w.RevokedAt == nil {
			if w.StartsAt.After(now) {
				continue // retract future unstarted purchase window
			}
			if w.EndsAt == nil || w.EndsAt.After(now) {
				at := now
				reason := models.AccessRevokeRefund
				w.RevokedAt = &at
				w.RevokeReason = &reason
			}
		}
		out = append(out, w)
	}

	// 3. Project subscription windows (preserving prior paid periods, adding any
	// missing paid invoice or verified provider periods, enforcing refund,
	// chargeback, and terminal ended_at bounding, and backfilling payment_id).
	subWindowsByKey := make(map[subProdKey][]ProjectedWindow)
	subWindowOutIdx := make(map[subProdKey][]int)
	allExistingSubByKey := make(map[subProdKey][]ExistingAccessRow)

	for _, e := range existingSubs {
		k := subProdKey{sourceID: e.SourceID, productID: e.ProductID}
		allExistingSubByKey[k] = append(allExistingSubByKey[k], e)

		w := projectedFromExisting(e)
		sub := subsByID[e.SourceID]

		// Enforce refund_access_revoked on matching paid periods.
		if w.RevokedAt == nil && matchesRevokedPaidPeriod(e, paidBySub[e.SourceID]) {
			if w.StartsAt.After(now) {
				continue // retract future window
			}
			if w.EndsAt == nil || w.EndsAt.After(now) {
				at := now
				reason := models.AccessRevokeRefund
				w.RevokedAt = &at
				w.RevokeReason = &reason
			}
		}

		// Enforce chargeback cancellation and terminal ended_at bounding so
		// end -> payment and payment -> end converge to identical access.
		if sub != nil && isChargebackEnded(sub) && w.RevokedAt == nil {
			cbAt := chargebackBound(sub, now)
			if !w.StartsAt.Before(cbAt) {
				continue // retract window starting at or after chargeback
			}
			if w.EndsAt == nil || w.EndsAt.After(cbAt) {
				at := cbAt
				w.EndsAt = &at
			}
		} else if sub != nil && sub.Status == models.StatusEnded && sub.EndedAt != nil && w.RevokedAt == nil {
			endedAt := sub.EndedAt.UTC()
			if !w.StartsAt.Before(endedAt) {
				continue // retract window starting at or after terminal ended_at
			}
			if !isUpgradeEnded(sub) && (w.EndsAt == nil || w.EndsAt.After(endedAt)) {
				at := endedAt
				w.EndsAt = &at
			}
		}

		out = append(out, w)
		subWindowsByKey[k] = append(subWindowsByKey[k], w)
		subWindowOutIdx[k] = append(subWindowOutIdx[k], len(out)-1)
	}

	// Materialize missing paid subscription invoice windows and backfill
	// payment_id onto matching schedule-read windows that landed without one.
	for i := range in.Subscriptions {
		sub := &in.Subscriptions[i]
		if isChargebackEnded(sub) {
			continue
		}
		subIDStr := sub.ID.String()
		for _, pp := range paidBySub[subIDStr] {
			start := now
			if pp.StartsAt != nil && !pp.StartsAt.IsZero() {
				start = pp.StartsAt.UTC()
			}
			var ppEnd *time.Time
			if pp.EndsAt != nil {
				e := pp.EndsAt.UTC()
				ppEnd = &e
			}
			k := subProdKey{sourceID: subIDStr, productID: pp.ProductID}
			if pp.PaymentID != nil {
				backfillSubWindowPayment(out, subWindowOutIdx[k], subWindowsByKey[k], start, ppEnd, pp.Quantity, pp.PaymentID)
			}
			if pp.RefundAccessRevoked {
				continue
			}
			// A charge whose service period starts at or after an ended
			// subscription's ended_at is a post-cancel / still-billing-canceled
			// charge; never grant access until the subscription is revived or
			// staff explicitly grants access.
			if sub.Status == models.StatusEnded && sub.EndedAt != nil && !start.Before(sub.EndedAt.UTC()) {
				continue
			}
			if ppEnd == nil {
				// Fail closed: a recurring subscription window must never
				// silently default to perpetual (ends_at = NULL) access.
				continue
			}
			e := *ppEnd
			if sub.Status == models.StatusEnded && sub.EndedAt != nil && !isUpgradeEnded(sub) && e.After(sub.EndedAt.UTC()) {
				e = sub.EndedAt.UTC()
			}
			if !e.After(start) {
				continue
			}
			end := &e
			if hasMatchingSubWindow(subWindowsByKey[k], allExistingSubByKey[k], start, ppEnd, pp.Quantity) {
				continue
			}
			w := ProjectedWindow{
				ProductID:     pp.ProductID,
				SourceType:    models.AccessSourceSubscription,
				SourceID:      subIDStr,
				PaymentID:     cloneUUIDPtr(pp.PaymentID),
				StartsAt:      start,
				EndsAt:        end,
				GrantedEndsAt: cloneTimePtr(end),
				Quantity:      cloneIntPtr(pp.Quantity),
			}
			out = append(out, w)
			subWindowsByKey[k] = append(subWindowsByKey[k], w)
			subWindowOutIdx[k] = append(subWindowOutIdx[k], len(out)-1)
		}

		// For provider-billed active subscriptions with a confirmed paid period
		// (from a provider read or webhook) whose current period has no paid
		// invoice window yet, ensure the current period's subscription window
		// is projected. Imported scheduled-cancel rows without a verified
		// period start carry only their book-declared end date and bridge
		// access via bookBridgeGrace instead so [book.AsOf, now) has no gap.
		if sub.CollectionPolicy != models.CollectionPolicyEngine && sub.Status == models.StatusActive &&
			sub.CurrentPeriodEndsAt != nil &&
			!(sub.CancelAtPeriodEnd && sub.BookAsOf != nil && sub.CurrentPeriodStartsAt == nil) {
			for _, it := range targetItems(sub) {
				startPtr, endPtr, ok := itemSubscriptionWindow(sub, it)
				if !ok || endPtr == nil {
					continue
				}
				start := now
				if startPtr != nil {
					start = startPtr.UTC()
				}
				if !endPtr.After(now) {
					continue
				}
				if !endPtr.After(start) {
					continue
				}
				k := subProdKey{sourceID: subIDStr, productID: it.ProductID}
				if hasCoveringSubWindow(subWindowsByKey[k], allExistingSubByKey[k], start, endPtr, it.Quantity) {
					continue
				}
				if periodRefundRevoked(paidBySub[subIDStr], it.ProductID, start, endPtr) {
					continue
				}
				w := ProjectedWindow{
					ProductID:     it.ProductID,
					SourceType:    models.AccessSourceSubscription,
					SourceID:      subIDStr,
					StartsAt:      start,
					EndsAt:        cloneTimePtr(endPtr),
					GrantedEndsAt: cloneTimePtr(endPtr),
					Quantity:      cloneIntPtr(it.Quantity),
				}
				out = append(out, w)
				subWindowsByKey[k] = append(subWindowsByKey[k], w)
				subWindowOutIdx[k] = append(subWindowOutIdx[k], len(out)-1)
			}
		}
	}

	// 4. Preserve book_history windows, strictly clamping before the earliest
	// verified subscription window for the same (subscription, product).
	minSubStart := make(map[subProdKey]time.Time)
	for k, ws := range subWindowsByKey {
		for _, w := range ws {
			if cur, ok := minSubStart[k]; !ok || w.StartsAt.Before(cur) {
				minSubStart[k] = w.StartsAt
			}
		}
	}
	bookHistoryBySub := make(map[string][]ProjectedWindow)
	for _, bh := range bookHistory {
		w := projectedFromExisting(bh)
		k := subProdKey{sourceID: bh.SourceID, productID: bh.ProductID}
		if minStart, ok := minSubStart[k]; ok {
			if !w.StartsAt.Before(minStart) {
				continue // wholly subsumed by verified subscription window
			}
			if w.EndsAt == nil || w.EndsAt.After(minStart) {
				at := minStart
				w.EndsAt = &at
			}
		}
		out = append(out, w)
		bookHistoryBySub[bh.SourceID] = append(bookHistoryBySub[bh.SourceID], w)
	}

	// 5. Preserve already-closed historical grace rows untouched.
	for _, cg := range closedGraces {
		out = append(out, projectedFromExisting(cg))
	}

	// 6. Compute desired live grace windows per (subscription, item) and match
	// against existing live grace rows in place.
	matchedLiveGrace := make(map[uuid.UUID]bool)
	for i := range in.Subscriptions {
		sub := &in.Subscriptions[i]
		subIDStr := sub.ID.String()
		for _, it := range targetItems(sub) {
			k := subProdKey{sourceID: subIDStr, productID: it.ProductID}
			desiredStart, desiredEnd, want := computeItemGrace(sub, it, subWindowsByKey[k], paidBySub[subIDStr], bookHistoryBySub[subIDStr], closedGraces, in.Policy, now)
			if !want {
				continue
			}
			existingList := liveGraces[k]
			if len(existingList) > 0 {
				e := existingList[0]
				matchedLiveGrace[e.ID] = true
				// If an already-started grace row began before desiredStart and
				// no subscription window covers [e.StartsAt, min(now, desiredStart)),
				// preserve that prior grace stretch closed and insert the new one.
				if e.StartsAt.Before(desiredStart) && e.StartsAt.Before(now) && !coveredByLiveSub(subWindowsByKey[k], e.StartsAt) {
					closeAt := desiredStart
					if now.Before(closeAt) {
						closeAt = now
					}
					if e.StartsAt.Before(closeAt) {
						closed := projectedFromExisting(e)
						closed.EndsAt = &closeAt
						if closed.GrantedEndsAt != nil && closeAt.After(*closed.GrantedEndsAt) {
							closed.GrantedEndsAt = &closeAt
						}
						out = append(out, closed)
						out = append(out, ProjectedWindow{
							ProductID:     it.ProductID,
							SourceType:    models.AccessSourceGrace,
							SourceID:      subIDStr,
							StartsAt:      desiredStart,
							EndsAt:        cloneTimePtr(desiredEnd),
							GrantedEndsAt: cloneTimePtr(desiredEnd),
							Quantity:      cloneIntPtr(it.Quantity),
						})
						continue
					}
				}
				id := e.ID
				grantedEnd := desiredGraceGrantedEnd(e, desiredStart, desiredEnd)
				out = append(out, ProjectedWindow{
					ExistingID:    &id,
					ProductID:     it.ProductID,
					SourceType:    models.AccessSourceGrace,
					SourceID:      subIDStr,
					StartsAt:      desiredStart,
					EndsAt:        cloneTimePtr(desiredEnd),
					GrantedEndsAt: grantedEnd,
					Quantity:      cloneIntPtr(it.Quantity),
				})
				continue
			}
			out = append(out, ProjectedWindow{
				ProductID:     it.ProductID,
				SourceType:    models.AccessSourceGrace,
				SourceID:      subIDStr,
				StartsAt:      desiredStart,
				EndsAt:        cloneTimePtr(desiredEnd),
				GrantedEndsAt: cloneTimePtr(desiredEnd),
				Quantity:      cloneIntPtr(it.Quantity),
			})
		}
	}

	// Handle unmatched live grace rows:
	// - Future unstarted grace (StartsAt >= now) or grace already covered by a
	//   live subscription window is omitted so PlanAccessDiff hard-deletes it.
	// - Already-started grace (StartsAt < now) that genuinely granted past
	//   access is revoked at now so MEMBERS history and access_ended notices
	//   stay accurate.
	for k, rows := range liveGraces {
		for _, e := range rows {
			if matchedLiveGrace[e.ID] {
				continue
			}
			if !e.StartsAt.Before(now) {
				continue // unstarted: hard-delete cleanly
			}
			if coveredByLiveSub(subWindowsByKey[k], e.StartsAt) && coveredByLiveSub(subWindowsByKey[k], now.Add(-time.Microsecond)) {
				continue // paid subscription windows cover the whole span
			}
			w := projectedFromExisting(e)
			at := now
			reason := obsoleteGraceRevokeReason(subsByID[e.SourceID], e, paidBySub[e.SourceID])
			w.RevokedAt = &at
			w.RevokeReason = &reason
			out = append(out, w)
		}
	}

	return out
}

// PlanAccessDiff computes the minimal set of DB writes required to transform
// existing rows into desired rows, preserving UUIDs for matched rows and never
// hard-deleting any row referenced by billing.invoice_lines.
func PlanAccessDiff(existing []ExistingAccessRow, desired []ProjectedWindow, now time.Time) AccessDiff {
	var diff AccessDiff
	existingByID := make(map[uuid.UUID]ExistingAccessRow, len(existing))
	for _, e := range existing {
		existingByID[e.ID] = e
	}
	seen := make(map[uuid.UUID]bool, len(desired))
	for _, d := range desired {
		if d.ExistingID == nil {
			diff.Inserts = append(diff.Inserts, d)
			continue
		}
		id := *d.ExistingID
		seen[id] = true
		e, ok := existingByID[id]
		if !ok {
			diff.Inserts = append(diff.Inserts, d)
			continue
		}
		if sameProjectedRow(e, d) {
			continue
		}
		diff.Updates = append(diff.Updates, d)
		if rowShortenedOrRevoked(e, d) {
			diff.EndedIDs = append(diff.EndedIDs, id)
		}
	}
	for _, e := range existing {
		if seen[e.ID] {
			continue
		}
		if e.SourceType == models.AccessSourceGrace && !e.ReferencedByInvoiceLine {
			diff.HardDeleteGrace = append(diff.HardDeleteGrace, e.ID)
		} else {
			diff.SoftDeletes = append(diff.SoftDeletes, e.ID)
			diff.EndedIDs = append(diff.EndedIDs, e.ID)
		}
	}
	return diff
}

// RecomputeCustomerAccess recomputes and atomically projects one customer's
// billing.product_access rows using the merchant's current dunning policy.
func (s *EntitlementService) RecomputeCustomerAccess(ctx context.Context, customerID uuid.UUID) error {
	return s.RecomputeCustomerAccessAt(ctx, customerID, s.now())
}

// PlanCustomerAccessAt computes the access diff for one customer as of now
// without acquiring customer write locks or mutating the database. Callers that
// only want to repair drifted customers can skip RecomputeCustomerAccessAt when
// diff.Empty() is true.
func (s *EntitlementService) PlanCustomerAccessAt(ctx context.Context, customerID uuid.UUID, now time.Time) (AccessDiff, error) {
	if s == nil || s.db == nil {
		return AccessDiff{}, fmt.Errorf("entitlement service not initialized")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return AccessDiff{}, err
	}
	policy, err := loadDunningAccessPolicy(ctx, s.db)
	if err != nil {
		return AccessDiff{}, err
	}
	in, err := loadCustomerAccessFacts(ctx, s.db.Gen(ctx), mid.UUID(), customerID, policy, now.UTC())
	if err != nil {
		return AccessDiff{}, err
	}
	desired := ComputeCustomerAccess(in)
	return PlanAccessDiff(in.Existing, desired, now.UTC()), nil
}

// RecomputeCustomerAccessAt recomputes one customer's access as of now.
func (s *EntitlementService) RecomputeCustomerAccessAt(ctx context.Context, customerID uuid.UUID, now time.Time) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("entitlement service not initialized")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	policy, err := loadDunningAccessPolicy(ctx, s.db)
	if err != nil {
		return err
	}
	return s.withTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return RecomputeCustomerAccessWithPolicy(ctx, tx, mid.UUID(), customerID, policy, now)
	})
}

// RecomputeCustomerAccessWithPolicy locks the customer row inside tx, reads all
// customer billing facts, computes desired access via ComputeCustomerAccess,
// and applies the minimal-churn diff to billing.product_access.
func RecomputeCustomerAccessWithPolicy(ctx context.Context, tx pgx.Tx, merchantID, customerID uuid.UUID, policy DunningAccessPolicy, now time.Time) error {
	q := gen.New(tx)
	if err := lockOwner(ctx, q, merchantID, customerID); err != nil {
		return err
	}
	in, err := loadCustomerAccessFacts(ctx, q, merchantID, customerID, policy, now.UTC())
	if err != nil {
		return err
	}
	desired := ComputeCustomerAccess(in)
	diff := PlanAccessDiff(in.Existing, desired, now.UTC())
	return applyCustomerAccessDiff(ctx, q, merchantID, customerID, diff, now.UTC())
}

func loadDunningAccessPolicy(ctx context.Context, d *db.DB) (DunningAccessPolicy, error) {
	if d == nil || d.MerchantConfig() == nil {
		return DunningAccessPolicy{}, nil
	}
	cfg, _, err := merchantconfig.NewStore(d).Get(ctx)
	if err != nil {
		if errors.Is(err, merchantconfig.ErrNoSettings) {
			return DunningAccessPolicy{}, nil
		}
		return DunningAccessPolicy{}, fmt.Errorf("load dunning policy for access recompute: %w", err)
	}
	pol, err := collection.PolicyOf(cfg.DunningPolicy)
	if err != nil {
		return DunningAccessPolicy{}, fmt.Errorf("parse dunning policy for access recompute: %w", err)
	}
	return DunningAccessPolicy{
		SuspendDuringDunning: pol.SuspendAccess,
		SuspendWhenHeld:      pol.SuspendWhenHeld,
	}, nil
}

func loadCustomerAccessFacts(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, policy DunningAccessPolicy, now time.Time) (RecomputeInput, error) {
	subRows, err := q.ListCustomerSubscriptionsForAccess(ctx, gen.ListCustomerSubscriptionsForAccessParams{
		MerchantID: merchantID, CustomerID: customerID,
	})
	if err != nil {
		return RecomputeInput{}, fmt.Errorf("recompute access: load subscriptions: %w", err)
	}
	itemRows, err := q.ListCustomerSubscriptionItemsForAccess(ctx, gen.ListCustomerSubscriptionItemsForAccessParams{
		MerchantID: merchantID, CustomerID: customerID,
	})
	if err != nil {
		return RecomputeInput{}, fmt.Errorf("recompute access: load subscription items: %w", err)
	}
	paidRows, err := q.ListCustomerPaidSubscriptionPeriods(ctx, gen.ListCustomerPaidSubscriptionPeriodsParams{
		MerchantID: merchantID, CustomerID: customerID,
	})
	if err != nil {
		return RecomputeInput{}, fmt.Errorf("recompute access: load paid periods: %w", err)
	}
	existingRows, err := q.ListCustomerProductAccessForRecompute(ctx, gen.ListCustomerProductAccessForRecomputeParams{
		MerchantID: merchantID, CustomerID: customerID,
	})
	if err != nil {
		return RecomputeInput{}, fmt.Errorf("recompute access: load existing product access: %w", err)
	}

	itemsBySub := make(map[uuid.UUID][]SubscriptionItemFact)
	for _, r := range itemRows {
		itemsBySub[r.SubscriptionID] = append(itemsBySub[r.SubscriptionID], SubscriptionItemFact{
			ProductID:                     r.ProductID,
			Quantity:                      models.DerefIntPtr(r.Quantity),
			IsPrimary:                     r.IsPrimary,
			AccessDurationHoursSnapshot:   models.DerefIntPtr(r.AccessDurationHoursSnapshot),
			ProviderAccessDefaultSnapshot: r.ProviderAccessDefaultSnapshot,
		})
	}

	subs := make([]SubscriptionFact, 0, len(subRows))
	for _, r := range subRows {
		var subStatus *models.SubscriptionSubStatus
		if r.SubStatus != nil {
			ss := models.SubscriptionSubStatus(*r.SubStatus)
			subStatus = &ss
		}
		var cancelType *models.CancelType
		if r.CancelType != nil {
			ct := models.CancelType(*r.CancelType)
			cancelType = &ct
		}
		subs = append(subs, SubscriptionFact{
			ID:                            r.ID,
			ProductID:                     r.ProductID,
			Quantity:                      models.DerefIntPtr(r.Quantity),
			Status:                        models.SubscriptionStatus(r.Status),
			SubStatus:                     subStatus,
			CollectionPolicy:              models.CollectionPolicy(r.CollectionPolicy),
			CancelAtPeriodEnd:             r.CancelAtPeriodEnd,
			CancelType:                    cancelType,
			StartedAt:                     r.StartedAt,
			CurrentPeriodStartsAt:         r.CurrentPeriodStartsAt,
			CurrentPeriodEndsAt:           r.CurrentPeriodEndsAt,
			CanceledAt:                    r.CanceledAt,
			EndedAt:                       r.EndedAt,
			ProviderReadAt:                r.ProviderReadAt,
			AccessDurationHoursSnapshot:   models.DerefIntPtr(r.AccessDurationHoursSnapshot),
			ProviderAccessDefaultSnapshot: r.ProviderAccessDefaultSnapshot,
			CalendarAnchorAt:              r.CalendarAnchorAt,
			BillingIntervalHours:          models.DerefIntPtr(r.BillingIntervalHours),
			BillingIntervalMonths:         models.DerefIntPtr(r.BillingIntervalMonths),
			BookAsOf:                      r.BookAsOf,
			HasInFlightCollection:         r.HasInFlightCollection,
			Items:                         itemsBySub[r.ID],
		})
	}

	paid := make([]PaidPeriodFact, 0, len(paidRows))
	for _, r := range paidRows {
		paid = append(paid, resolvePaidPeriod(r))
	}

	existing := make([]ExistingAccessRow, 0, len(existingRows))
	for _, r := range existingRows {
		var reason *models.AccessRevokeReason
		if r.RevokeReason != nil {
			rr := models.AccessRevokeReason(*r.RevokeReason)
			reason = &rr
		}
		existing = append(existing, ExistingAccessRow{
			ID:                      r.ID,
			ProductID:               r.ProductID,
			SourceType:              models.AccessSourceType(r.SourceType),
			SourceID:                r.SourceID,
			PaymentID:               r.PaymentID,
			StartsAt:                r.StartsAt.UTC(),
			EndsAt:                  utcTimePtr(r.EndsAt),
			GrantedEndsAt:           utcTimePtr(r.GrantedEndsAt),
			RevokedAt:               utcTimePtr(r.RevokedAt),
			RevokeReason:            reason,
			Quantity:                models.DerefIntPtr(r.Quantity),
			ReferencedByInvoiceLine: r.ReferencedByInvoiceLine,
			PaymentRefundRevoked:    r.PaymentRefundRevoked,
		})
	}

	return RecomputeInput{
		Subscriptions: subs,
		PaidPeriods:   paid,
		Existing:      existing,
		Policy:        policy,
		Now:           now,
	}, nil
}

func applyCustomerAccessDiff(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, diff AccessDiff, now time.Time) error {
	for _, id := range diff.HardDeleteGrace {
		if err := q.HardDeleteUnreferencedGraceAccess(ctx, gen.HardDeleteUnreferencedGraceAccessParams{
			MerchantID: merchantID, ID: id,
		}); err != nil {
			return fmt.Errorf("recompute access: delete obsolete grace %s: %w", id, err)
		}
	}
	var ended []uuid.UUID
	for _, id := range diff.SoftDeletes {
		ids, err := q.SoftDeleteProjectedProductAccess(ctx, gen.SoftDeleteProjectedProductAccessParams{
			MerchantID: merchantID, ID: id, Now: now,
		})
		if err != nil {
			return fmt.Errorf("recompute access: soft-delete obsolete access %s: %w", id, err)
		}
		ended = append(ended, ids...)
	}
	for _, u := range diff.Updates {
		if u.SourceType == models.AccessSourceSubscription && u.EndsAt == nil {
			return fmt.Errorf("recompute access: subscription window %s missing finite ends_at", *u.ExistingID)
		}
		var reason *string
		if u.RevokeReason != nil {
			r := string(*u.RevokeReason)
			reason = &r
		}
		qty, err := seats(u.Quantity)
		if err != nil {
			return err
		}
		if err := q.UpdateProjectedProductAccess(ctx, gen.UpdateProjectedProductAccessParams{
			MerchantID:    merchantID,
			ID:            *u.ExistingID,
			PaymentID:     u.PaymentID,
			StartsAt:      u.StartsAt.UTC(),
			EndsAt:        utcTimePtr(u.EndsAt),
			GrantedEndsAt: utcTimePtr(u.GrantedEndsAt),
			RevokedAt:     utcTimePtr(u.RevokedAt),
			RevokeReason:  reason,
			Quantity:      qty,
			Now:           now,
		}); err != nil {
			return fmt.Errorf("recompute access: update %s: %w", *u.ExistingID, err)
		}
	}
	for _, ins := range diff.Inserts {
		if ins.SourceType == models.AccessSourceSubscription && ins.EndsAt == nil {
			return fmt.Errorf("recompute access: subscription window %s missing finite ends_at", ins.SourceID)
		}
		qty, err := seats(ins.Quantity)
		if err != nil {
			return err
		}
		_, err = q.InsertProductAccess(ctx, gen.InsertProductAccessParams{
			MerchantID: merchantID,
			CustomerID: customerID,
			ProductID:  ins.ProductID,
			SourceType: string(ins.SourceType),
			SourceID:   ins.SourceID,
			PaymentID:  ins.PaymentID,
			StartsAt:   ins.StartsAt.UTC(),
			EndsAt:     utcTimePtr(ins.EndsAt),
			Quantity:   qty,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("recompute access: insert %s/%s: %w", ins.SourceType, ins.SourceID, err)
		}
	}
	ended = append(ended, diff.EndedIDs...)
	if len(ended) > 0 {
		if err := servicelog.EndAccess(ctx, q, merchantID, ended); err != nil {
			return fmt.Errorf("recompute access: update service log: %w", err)
		}
	}
	return nil
}

func resolvePaidPeriod(r gen.ListCustomerPaidSubscriptionPeriodsRow) PaidPeriodFact {
	var start *time.Time
	switch {
	case r.PeriodStartsAt != nil:
		t := r.PeriodStartsAt.UTC()
		start = &t
	case r.ServiceStartsAt != nil:
		t := r.ServiceStartsAt.UTC()
		start = &t
	case r.SubscriptionStartedAt != nil:
		t := r.SubscriptionStartedAt.UTC()
		start = &t
	}
	afterStart := func(ts *time.Time) *time.Time {
		if ts == nil {
			return nil
		}
		t := ts.UTC()
		if start != nil && !t.After(*start) {
			return nil
		}
		return &t
	}
	var end *time.Time
	switch {
	case r.BillingIntervalMonths != nil && *r.BillingIntervalMonths > 0 && r.AccessDurationHours == nil:
		if t := afterStart(r.PeriodEndsAt); t != nil {
			end = t
		} else if t := afterStart(r.ServiceEndsAt); t != nil {
			end = t
		} else if start != nil {
			t := calendarutil.AddMonths(*start, int(*r.BillingIntervalMonths))
			end = &t
		}
	case r.ProviderAccessDefault:
		switch {
		case afterStart(r.PeriodEndsAt) != nil:
			end = afterStart(r.PeriodEndsAt)
		case afterStart(r.ServiceEndsAt) != nil:
			end = afterStart(r.ServiceEndsAt)
		case afterStart(r.TermsFromDueAt) != nil:
			end = afterStart(r.TermsFromDueAt)
		case afterStart(r.TermsDueAt) != nil:
			end = afterStart(r.TermsDueAt)
		case start != nil && r.BillingIntervalHours != nil && *r.BillingIntervalHours > 0:
			t := start.Add(time.Duration(*r.BillingIntervalHours) * time.Hour)
			end = &t
		}
	case r.AccessDurationHours != nil && *r.AccessDurationHours > 0:
		if start != nil {
			t := start.Add(time.Duration(*r.AccessDurationHours) * time.Hour)
			end = &t
		} else if t := afterStart(r.PeriodEndsAt); t != nil {
			end = t
		} else if t := afterStart(r.ServiceEndsAt); t != nil {
			end = t
		}
	case r.CalendarAnchorAt != nil && afterStart(r.PeriodEndsAt) != nil:
		end = afterStart(r.PeriodEndsAt)
	default:
		switch {
		case afterStart(r.PeriodEndsAt) != nil:
			end = afterStart(r.PeriodEndsAt)
		case afterStart(r.ServiceEndsAt) != nil:
			end = afterStart(r.ServiceEndsAt)
		case start != nil && r.BillingIntervalHours != nil && *r.BillingIntervalHours > 0:
			t := start.Add(time.Duration(*r.BillingIntervalHours) * time.Hour)
			end = &t
		case afterStart(r.TermsFromDueAt) != nil:
			end = afterStart(r.TermsFromDueAt)
		case afterStart(r.TermsDueAt) != nil:
			end = afterStart(r.TermsDueAt)
		}
	}
	return PaidPeriodFact{
		SubscriptionID:      r.SubscriptionID,
		ProductID:           r.ProductID,
		PaymentID:           r.PaymentID,
		BillKind:            r.BillKind,
		StartsAt:            start,
		EndsAt:              end,
		Quantity:            models.DerefIntPtr(r.Quantity),
		RefundAccessRevoked: r.RefundAccessRevoked,
	}
}

func computeItemGrace(
	sub *SubscriptionFact,
	it SubscriptionItemFact,
	subWindows []ProjectedWindow,
	paidPeriods []PaidPeriodFact,
	bookHistory []ProjectedWindow,
	closedGraces []ExistingAccessRow,
	policy DunningAccessPolicy,
	now time.Time,
) (start time.Time, end *time.Time, want bool) {
	if isChargebackEnded(sub) {
		return time.Time{}, nil, false
	}

	// If any live subscription window for this item is indefinite, no grace is needed.
	var latestPaidEnd *time.Time
	for _, w := range subWindows {
		if w.RevokedAt != nil {
			continue
		}
		if w.EndsAt == nil {
			return time.Time{}, nil, false
		}
		if latestPaidEnd == nil || w.EndsAt.After(*latestPaidEnd) {
			t := w.EndsAt.UTC()
			latestPaidEnd = &t
		}
	}

	// Case 1: Ended subscription.
	if sub.Status == models.StatusEnded {
		// Imported ended subscription with a book/settled end running past
		// accessStart and past paid windows. Unread mid-gap cancels
		// (accessStart < ended_at <= now) still bridge [accessStart, ended_at)
		// once so MEMBERS charts show zero valley between book.AsOf and now.
		if sub.BookAsOf != nil && sub.EndedAt != nil {
			return bookBridgeGrace(sub, it, latestPaidEnd, closedGraces, sub.EndedAt.UTC(), now)
		}
		return time.Time{}, nil, false
	}

	// Case 2: Scheduled period-end cancellation or already canceled.
	if sub.CancelAtPeriodEnd || sub.CanceledAt != nil {
		// Imported future-dated cancel normalized to active + cancel_at_period_end
		// keeps its book-bridge grace window through current_period_ends_at when no
		// paid subscription window already covers it.
		if sub.Status == models.StatusActive && sub.CancelAtPeriodEnd && sub.BookAsOf != nil && sub.CurrentPeriodEndsAt != nil {
			return bookBridgeGrace(sub, it, latestPaidEnd, closedGraces, sub.CurrentPeriodEndsAt.UTC(), now)
		}
		return time.Time{}, nil, false
	}

	// Case 3: Active imported subscription with no verified paid period end yet
	// (either unread, or read but unconfirmed because the provider stated no
	// paid period): fail-open and keep the book-bridge grace window until a
	// provider read establishes a paid period or ends the subscription.
	if sub.Status == models.StatusActive &&
		sub.CollectionPolicy != models.CollectionPolicyEngine && sub.CurrentPeriodEndsAt == nil &&
		sub.BookAsOf != nil {
		accessStart := bookAccessStart(*sub.BookAsOf, now)
		if !keepsBookAccess(bookHistory, accessStart) {
			return time.Time{}, nil, false
		}
		return accessStart, nil, true
	}

	// Case 4: Active or past_due subscription with a period end.
	if sub.CurrentPeriodEndsAt == nil {
		return time.Time{}, nil, false
	}
	if !itemMatchesBillingPeriod(sub, it) {
		return time.Time{}, nil, false
	}
	baseEnd := itemAccessEnd(sub, it)
	if baseEnd == nil {
		return time.Time{}, nil, false
	}
	periodEnd := baseEnd.UTC()
	baseStart := periodEnd

	// Never emit grace after the last paid boundary at or before baseStart (a
	// re-anchor moves baseStart past it) when a refund, chargeback or admin
	// revocation took that boundary's access.
	if graceSuppressedByRevocation(subWindows, paidPeriods, it.ProductID, baseStart) {
		return time.Time{}, nil, false
	}

	// If an active, already-started subscription has a future period end but no
	// live subscription window covers now (e.g. a delayed-start or shortened
	// window that left [now, periodEnd) uncovered), anchor grace at
	// latestPaidEnd (when already past) or now so the customer is never
	// stranded with only a future-dated grace row and zero live access today.
	if sub.Status == models.StatusActive && baseStart.After(now) &&
		(sub.StartedAt == nil || !sub.StartedAt.After(now)) &&
		!coveredByLiveSub(subWindows, now) {
		if latestPaidEnd != nil && !latestPaidEnd.After(now) {
			baseStart = *latestPaidEnd
		} else {
			baseStart = now
		}
	}

	// If a prior grace row for this subscription/product was revoked for
	// dunning/admin after baseStart, anchor new grace at the later instant so
	// we never retroactively grant access across a suspended gap.
	for _, cg := range closedGraces {
		if cg.SourceID == sub.ID.String() && cg.ProductID == it.ProductID && cg.RevokedAt != nil && cg.RevokedAt.After(baseStart) {
			if cg.RevokeReason != nil && (*cg.RevokeReason == models.AccessRevokeDunning || *cg.RevokeReason == models.AccessRevokeAdmin) {
				baseStart = cg.RevokedAt.UTC()
			}
		}
	}

	if sub.Status == models.StatusPastDue {
		if policy.SuspendDuringDunning {
			return time.Time{}, nil, false
		}
		return baseStart, nil, true
	}

	if sub.Status == models.StatusActive {
		if sub.CollectionPolicy == models.CollectionPolicyEngine && policy.SuspendWhenHeld && !sub.HasInFlightCollection {
			dur := RenewalGraceDuration(itemPeriodSpan(sub, it))
			graceEnd := periodEnd.Add(dur)
			if !graceEnd.After(now) {
				return time.Time{}, nil, false
			}
			return baseStart, &graceEnd, true
		}
		return baseStart, nil, true
	}

	return time.Time{}, nil, false
}

func bookBridgeGrace(
	sub *SubscriptionFact,
	it SubscriptionItemFact,
	latestPaidEnd *time.Time,
	closedGraces []ExistingAccessRow,
	endAt time.Time,
	now time.Time,
) (start time.Time, end *time.Time, want bool) {
	accessStart := bookAccessStart(*sub.BookAsOf, now)
	if !endAt.After(accessStart) {
		return time.Time{}, nil, false
	}
	graceStart := accessStart
	if latestPaidEnd != nil && latestPaidEnd.After(graceStart) {
		graceStart = *latestPaidEnd
	}
	if !endAt.After(graceStart) {
		return time.Time{}, nil, false
	}
	if !endAt.After(now) {
		// Already in the past: only materialize once for an unread import
		// if no closed grace row already covers [graceStart, endAt).
		if sub.ProviderReadAt != nil {
			return time.Time{}, nil, false
		}
		for _, cg := range closedGraces {
			if cg.SourceID == sub.ID.String() && cg.ProductID == it.ProductID && cg.StartsAt.Equal(graceStart) && sameTimePtr(cg.EndsAt, &endAt) {
				return time.Time{}, nil, false
			}
		}
	}
	return graceStart, &endAt, true
}

func targetItems(sub *SubscriptionFact) []SubscriptionItemFact {
	if len(sub.Items) > 0 {
		return sub.Items
	}
	return []SubscriptionItemFact{{
		ProductID:                     sub.ProductID,
		Quantity:                      sub.Quantity,
		IsPrimary:                     true,
		AccessDurationHoursSnapshot:   sub.AccessDurationHoursSnapshot,
		ProviderAccessDefaultSnapshot: sub.ProviderAccessDefaultSnapshot,
	}}
}

func bookAccessStart(bookAsOf, now time.Time) time.Time {
	if !bookAsOf.IsZero() && bookAsOf.Before(now) {
		return bookAsOf.UTC()
	}
	return now.UTC()
}

// keepsBookAccess reports whether an unread active imported subscription should
// open book-bridge grace from accessStart. Omitted history fails open; declared
// history bridges only when at least one window reaches accessStart.
func keepsBookAccess(bookHistory []ProjectedWindow, accessStart time.Time) bool {
	if len(bookHistory) == 0 {
		return true
	}
	for _, w := range bookHistory {
		if w.EndsAt == nil || !w.EndsAt.Before(accessStart) {
			return true
		}
	}
	return false
}

func itemSubscriptionWindow(sub *SubscriptionFact, it SubscriptionItemFact) (*time.Time, *time.Time, bool) {
	hours := models.IntPtrTo32(it.AccessDurationHoursSnapshot)
	if !it.ProviderAccessDefaultSnapshot && hours == nil && sub.CalendarAnchorAt != nil && sub.CurrentPeriodEndsAt != nil {
		end := sub.CurrentPeriodEndsAt.UTC()
		return utcTimePtr(sub.CurrentPeriodStartsAt), &end, true
	}
	return SubscriptionWindow(sub.StartedAt, sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt, hours, it.ProviderAccessDefaultSnapshot)
}

func itemAccessSpec(sub *SubscriptionFact, it SubscriptionItemFact) AccessPeriodSpec {
	return AccessPeriodSpec{
		ProviderAccessDefault: it.ProviderAccessDefaultSnapshot,
		AccessDurationHours:   it.AccessDurationHoursSnapshot,
		CalendarAnchored:      sub.CalendarAnchorAt != nil,
		IsPrimary:             it.IsPrimary,
		CollectionPolicy:      sub.CollectionPolicy,
		BillingIntervalMonths: sub.BillingIntervalMonths,
		BillingIntervalHours:  sub.BillingIntervalHours,
	}
}

func itemAccessEnd(sub *SubscriptionFact, it SubscriptionItemFact) *time.Time {
	return AccessEnd(itemAccessSpec(sub, it), sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt)
}

func itemMatchesBillingPeriod(sub *SubscriptionFact, it SubscriptionItemFact) bool {
	if sub.CurrentPeriodEndsAt == nil {
		return false
	}
	return MatchesBillingPeriod(itemAccessSpec(sub, it), sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt, sub.CurrentPeriodEndsAt.UTC())
}

func itemPeriodSpan(sub *SubscriptionFact, it SubscriptionItemFact) time.Duration {
	return PeriodSpan(itemAccessSpec(sub, it), sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt)
}

func isChargebackEnded(sub *SubscriptionFact) bool {
	return sub.Status == models.StatusEnded && sub.CancelType != nil && *sub.CancelType == models.CancelTypeChargeback
}

func isUpgradeEnded(sub *SubscriptionFact) bool {
	return sub.Status == models.StatusEnded && sub.CancelType != nil && *sub.CancelType == models.CancelTypeUpgrade
}

func chargebackBound(sub *SubscriptionFact, now time.Time) time.Time {
	if sub.CanceledAt != nil {
		return sub.CanceledAt.UTC()
	}
	if sub.EndedAt != nil {
		return sub.EndedAt.UTC()
	}
	return now.UTC()
}

func matchesRevokedPaidPeriod(e ExistingAccessRow, periods []PaidPeriodFact) bool {
	if e.PaymentRefundRevoked {
		return true
	}
	for _, pp := range periods {
		if !pp.RefundAccessRevoked || pp.ProductID != e.ProductID {
			continue
		}
		if e.PaymentID != nil && pp.PaymentID != nil && *e.PaymentID == *pp.PaymentID {
			return true
		}
		if sameTimePtr(e.GrantedEndsAt, pp.EndsAt) && (pp.StartsAt == nil || !e.StartsAt.Before(pp.StartsAt.UTC())) {
			return true
		}
	}
	return false
}

func periodRefundRevoked(periods []PaidPeriodFact, productID uuid.UUID, start time.Time, end *time.Time) bool {
	for _, pp := range periods {
		if !pp.RefundAccessRevoked || pp.ProductID != productID {
			continue
		}
		if sameTimePtr(pp.EndsAt, end) && (pp.StartsAt == nil || !start.Before(pp.StartsAt.UTC())) {
			return true
		}
	}
	return false
}

func graceSuppressedByRevocation(subWindows []ProjectedWindow, periods []PaidPeriodFact, productID uuid.UUID, baseStart time.Time) bool {
	var boundary *time.Time
	var refundRevoked bool
	for _, pp := range periods {
		end := pp.EndsAt
		if pp.ProductID != productID || end == nil || end.After(baseStart) || (boundary != nil && end.Before(*boundary)) {
			continue
		}
		if boundary == nil || end.After(*boundary) {
			boundary = end
			refundRevoked = false
		}
		refundRevoked = refundRevoked || pp.RefundAccessRevoked
	}
	var hadEnding, hadLiveEnding bool
	for _, w := range subWindows {
		end := w.GrantedEndsAt
		if end == nil || end.After(baseStart) || (boundary != nil && end.Before(*boundary)) {
			continue
		}
		if boundary == nil || end.After(*boundary) {
			boundary = end
			refundRevoked = false
			hadLiveEnding = false
		}
		hadEnding = true
		if w.RevokedAt != nil && w.RevokeReason != nil && (*w.RevokeReason == models.AccessRevokeRefund || *w.RevokeReason == models.AccessRevokeChargeback || *w.RevokeReason == models.AccessRevokeAdmin) {
			continue
		}
		hadLiveEnding = true
	}
	return refundRevoked || (hadEnding && !hadLiveEnding)
}

func backfillSubWindowPayment(out []ProjectedWindow, outIndices []int, projected []ProjectedWindow, start time.Time, end *time.Time, qty *int, paymentID *uuid.UUID) {
	if paymentID == nil || len(projected) == 0 {
		return
	}
	// Prefer exact start match (natural key), then fall back to matching
	// granted end and quantity for schedule-read windows that lacked a start.
	for j, w := range projected {
		if w.PaymentID == nil && w.StartsAt.Equal(start) {
			pid := cloneUUIDPtr(paymentID)
			projected[j].PaymentID = pid
			out[outIndices[j]].PaymentID = pid
			return
		}
	}
	for j, w := range projected {
		if w.PaymentID != nil {
			continue
		}
		if w.RevokedAt != nil && w.RevokeReason != nil && *w.RevokeReason == models.AccessRevokeSuperseded {
			continue
		}
		if sameTimePtr(w.GrantedEndsAt, end) && sameQty(w.Quantity, qty) && !w.StartsAt.Before(start) {
			pid := cloneUUIDPtr(paymentID)
			projected[j].PaymentID = pid
			out[outIndices[j]].PaymentID = pid
			return
		}
	}
}

func hasMatchingSubWindow(projected []ProjectedWindow, existing []ExistingAccessRow, start time.Time, end *time.Time, qty *int) bool {
	for _, e := range existing {
		if e.StartsAt.Equal(start) {
			return true // natural key already recorded (live or revoked)
		}
		if sameTimePtr(e.GrantedEndsAt, end) && sameQty(e.Quantity, qty) && !e.StartsAt.Before(start) {
			if e.RevokedAt == nil || e.RevokeReason == nil || *e.RevokeReason != models.AccessRevokeSuperseded {
				return true
			}
		}
	}
	for _, w := range projected {
		if w.StartsAt.Equal(start) {
			return true
		}
		if sameTimePtr(w.GrantedEndsAt, end) && sameQty(w.Quantity, qty) && !w.StartsAt.Before(start) {
			return true
		}
	}
	return false
}

func hasCoveringSubWindow(projected []ProjectedWindow, existing []ExistingAccessRow, start time.Time, end *time.Time, qty *int) bool {
	if hasMatchingSubWindow(projected, existing, start, end, qty) {
		return true
	}
	for _, e := range existing {
		// Any non-superseded window reaching end covers [start, end); an earlier
		// period overlapping start by renewal alignment slack does not.
		if e.RevokedAt != nil && e.RevokeReason != nil && *e.RevokeReason == models.AccessRevokeSuperseded {
			continue
		}
		reachesEnd := e.EndsAt == nil || (end != nil && !e.EndsAt.Before(*end))
		if !reachesEnd && e.RevokedAt != nil {
			reachesEnd = e.GrantedEndsAt == nil || (end != nil && !e.GrantedEndsAt.Before(*end))
		}
		if reachesEnd && (end == nil || e.StartsAt.Before(*end)) && (e.EndsAt == nil || e.EndsAt.After(start)) {
			return true
		}
	}
	return false
}

func coveredByLiveSub(subWindows []ProjectedWindow, at time.Time) bool {
	for _, w := range subWindows {
		if w.RevokedAt != nil {
			continue
		}
		if !w.StartsAt.After(at) && (w.EndsAt == nil || w.EndsAt.After(at)) {
			return true
		}
	}
	return false
}

func desiredGraceGrantedEnd(e ExistingAccessRow, desiredStart time.Time, desiredEnd *time.Time) *time.Time {
	if desiredEnd == nil {
		return nil
	}
	// Preserve an earlier larger granted_ends_at (e.g. book end) when shortening
	// at the same start so the CHECK constraint (ends_at <= granted_ends_at) and
	// audit trail hold.
	if e.StartsAt.Equal(desiredStart) && e.GrantedEndsAt != nil && !desiredEnd.After(*e.GrantedEndsAt) && desiredStart.Before(*e.GrantedEndsAt) {
		t := e.GrantedEndsAt.UTC()
		return &t
	}
	t := desiredEnd.UTC()
	return &t
}

func obsoleteGraceRevokeReason(sub *SubscriptionFact, e ExistingAccessRow, periods []PaidPeriodFact) models.AccessRevokeReason {
	if sub == nil {
		return models.AccessRevokeAdmin
	}
	if isChargebackEnded(sub) {
		return models.AccessRevokeChargeback
	}
	for _, pp := range periods {
		if pp.RefundAccessRevoked && pp.ProductID == e.ProductID && pp.EndsAt != nil && pp.EndsAt.UTC().Equal(e.StartsAt) {
			return models.AccessRevokeRefund
		}
	}
	if sub.Status == models.StatusPastDue || (sub.Status == models.StatusEnded && sub.CancelType != nil && *sub.CancelType == models.CancelTypeExpired) {
		return models.AccessRevokeDunning
	}
	if sub.Status == models.StatusEnded || sub.CancelAtPeriodEnd {
		return models.AccessRevokeAdmin
	}
	return models.AccessRevokeSuperseded
}

func projectedFromExisting(e ExistingAccessRow) ProjectedWindow {
	id := e.ID
	return ProjectedWindow{
		ExistingID:    &id,
		ProductID:     e.ProductID,
		SourceType:    e.SourceType,
		SourceID:      e.SourceID,
		PaymentID:     e.PaymentID,
		StartsAt:      e.StartsAt.UTC(),
		EndsAt:        cloneTimePtr(e.EndsAt),
		GrantedEndsAt: cloneTimePtr(e.GrantedEndsAt),
		RevokedAt:     cloneTimePtr(e.RevokedAt),
		RevokeReason:  cloneReasonPtr(e.RevokeReason),
		Quantity:      cloneIntPtr(e.Quantity),
	}
}

func sameProjectedRow(e ExistingAccessRow, d ProjectedWindow) bool {
	return sameUUIDPtr(e.PaymentID, d.PaymentID) &&
		e.StartsAt.Equal(d.StartsAt) &&
		sameTimePtr(e.EndsAt, d.EndsAt) &&
		sameTimePtr(e.GrantedEndsAt, d.GrantedEndsAt) &&
		sameTimePtr(e.RevokedAt, d.RevokedAt) &&
		sameReasonPtr(e.RevokeReason, d.RevokeReason) &&
		sameQty(e.Quantity, d.Quantity)
}

func rowShortenedOrRevoked(e ExistingAccessRow, d ProjectedWindow) bool {
	if e.RevokedAt == nil && d.RevokedAt != nil {
		return true
	}
	if d.EndsAt != nil && (e.EndsAt == nil || d.EndsAt.Before(*e.EndsAt)) {
		return true
	}
	return false
}

func sameTimePtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.UTC().Equal(b.UTC())
}

func sameReasonPtr(a, b *models.AccessRevokeReason) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameQty(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameUUIDPtr(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func cloneUUIDPtr(id *uuid.UUID) *uuid.UUID {
	if id == nil {
		return nil
	}
	c := *id
	return &c
}

func utcTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func cloneTimePtr(t *time.Time) *time.Time { return utcTimePtr(t) }

func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func cloneReasonPtr(r *models.AccessRevokeReason) *models.AccessRevokeReason {
	if r == nil {
		return nil
	}
	c := *r
	return &c
}
