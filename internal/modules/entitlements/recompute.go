package entitlements

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
	DunningState                  *models.DunningState
	CollectionPolicy              models.CollectionPolicy
	CancelAtPeriodEnd             bool
	EndReason                     *models.EndReason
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
	AccessDurationHours *int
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
	IsDurationPurchase      bool
	OccurredAt              *time.Time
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

	// 2. Derive subscription windows purely from canonical facts (settled
	// PaidPeriods + live/canceling Subscriptions schedule periods), matching
	// existing rows in place to preserve UUIDs and backfill payment_id while
	// dropping stale unbacked intermediate rows.
	subWindowsByKey := make(map[subProdKey][]ProjectedWindow)
	paidSubWindowsByKey := make(map[subProdKey][]ProjectedWindow)
	existingSubsByKey := make(map[subProdKey][]ExistingAccessRow)
	for _, e := range existingSubs {
		k := subProdKey{sourceID: e.SourceID, productID: e.ProductID}
		existingSubsByKey[k] = append(existingSubsByKey[k], e)
	}
	matchedExistingSub := make(map[uuid.UUID]bool)

	// 2a. Materialize settled paid subscription invoice periods.
	for i := range in.Subscriptions {
		sub := &in.Subscriptions[i]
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
			matched, hasMatch := matchExistingSubForPaidPeriod(existingSubsByKey[k], matchedExistingSub, start, ppEnd, pp.Quantity, pp.PaymentID)
			if hasMatch {
				matchedExistingSub[matched.ID] = true
				paymentID := matched.PaymentID
				if paymentID == nil {
					paymentID = cloneUUIDPtr(pp.PaymentID)
				}
				winStart := matched.StartsAt
				if pp.StartsAt != nil && !pp.StartsAt.IsZero() && matched.PaymentID == nil && matched.StartsAt.After(start) {
					winStart = start
				}

				// Preserve already-revoked rows (e.g. superseded, admin, refund)
				// untouched except backfilling a missing payment_id.
				if matched.RevokedAt != nil {
					w := projectedFromExisting(matched)
					w.PaymentID = paymentID
					out = append(out, w)
					subWindowsByKey[k] = append(subWindowsByKey[k], w)
					continue
				}
				if pp.RefundAccessRevoked || matched.PaymentRefundRevoked {
					if winStart.After(now) {
						continue // retract future unstarted window
					}
					w := projectedFromExisting(matched)
					w.PaymentID = paymentID
					w.StartsAt = winStart
					if w.EndsAt == nil || w.EndsAt.After(now) {
						at := now
						reason := models.AccessRevokeRefund
						w.RevokedAt = &at
						w.RevokeReason = &reason
					}
					out = append(out, w)
					subWindowsByKey[k] = append(subWindowsByKey[k], w)
					continue
				}
				end := ppEnd
				if end == nil {
					end = matched.EndsAt
				}
				if end == nil {
					continue // fail closed: never project perpetual subscription access
				}
				grantedEnd := *end
				eEnd := *end
				if isChargebackEnded(sub) {
					cbAt := chargebackBound(sub, now)
					if !winStart.Before(cbAt) {
						continue // retract window starting at or after chargeback
					}
					if eEnd.After(cbAt) {
						eEnd = cbAt
					}
				} else if sub.Status == models.StatusEnded && sub.EndedAt != nil {
					endedAt := sub.EndedAt.UTC()
					if !winStart.Before(endedAt) {
						continue // retract window starting at or after terminal ended_at
					}
					if !preservesAccessPastEnd(sub, &pp) && eEnd.After(endedAt) {
						eEnd = endedAt
					}
				}
				if !eEnd.After(winStart) {
					continue
				}
				id := matched.ID
				qty := cloneIntPtr(pp.Quantity)
				if qty == nil {
					qty = cloneIntPtr(matched.Quantity)
				}
				w := ProjectedWindow{
					ExistingID:    &id,
					ProductID:     pp.ProductID,
					SourceType:    models.AccessSourceSubscription,
					SourceID:      subIDStr,
					PaymentID:     paymentID,
					StartsAt:      winStart,
					EndsAt:        &eEnd,
					GrantedEndsAt: &grantedEnd,
					Quantity:      qty,
				}
				out = append(out, w)
				subWindowsByKey[k] = append(subWindowsByKey[k], w)
				paidSubWindowsByKey[k] = append(paidSubWindowsByKey[k], w)
				continue
			}

			if pp.RefundAccessRevoked {
				continue
			}
			if ppEnd == nil {
				// Fail closed: a recurring subscription window must never
				// silently default to perpetual (ends_at = NULL) access.
				continue
			}
			grantedEnd := *ppEnd
			eEnd := *ppEnd
			if isChargebackEnded(sub) {
				cbAt := chargebackBound(sub, now)
				if !start.Before(cbAt) {
					continue
				}
				if eEnd.After(cbAt) {
					eEnd = cbAt
				}
			} else if sub.Status == models.StatusEnded && sub.EndedAt != nil {
				// A charge whose service period starts at or after an ended
				// subscription's ended_at is a post-cancel / still-billing-canceled
				// charge; never grant access until the subscription is revived or
				// staff explicitly grants access.
				endedAt := sub.EndedAt.UTC()
				if !start.Before(endedAt) {
					continue
				}
				if !preservesAccessPastEnd(sub, &pp) && eEnd.After(endedAt) {
					eEnd = endedAt
				}
			}
			if !eEnd.After(start) {
				continue
			}
			if backfillOrMatchProjectedSubWindow(out, subWindowsByKey[k], start, ppEnd, pp.Quantity, pp.PaymentID) {
				continue
			}
			w := ProjectedWindow{
				ProductID:     pp.ProductID,
				SourceType:    models.AccessSourceSubscription,
				SourceID:      subIDStr,
				PaymentID:     cloneUUIDPtr(pp.PaymentID),
				StartsAt:      start,
				EndsAt:        &eEnd,
				GrantedEndsAt: &grantedEnd,
				Quantity:      cloneIntPtr(pp.Quantity),
			}
			out = append(out, w)
			subWindowsByKey[k] = append(subWindowsByKey[k], w)
			paidSubWindowsByKey[k] = append(paidSubWindowsByKey[k], w)
		}
	}

	// 2b. Preserve remaining existing subscription rows ONLY when backed by a
	// payment/invoice line, already revoked as historical audit state, or
	// matching the subscription's current live/canceling valid period. Stale
	// unbacked rows from earlier intermediate reads are omitted.
	for _, e := range existingSubs {
		if matchedExistingSub[e.ID] {
			continue
		}
		k := subProdKey{sourceID: e.SourceID, productID: e.ProductID}
		sub := subsByID[e.SourceID]

		if e.RevokedAt != nil {
			matchedExistingSub[e.ID] = true
			w := projectedFromExisting(e)
			out = append(out, w)
			subWindowsByKey[k] = append(subWindowsByKey[k], w)
			continue
		}

		isBacked := e.PaymentID != nil || e.ReferencedByInvoiceLine
		isProviderRead := sub != nil && sub.CollectionPolicy != models.CollectionPolicyEngine
		if !isBacked && isProviderRead && !matchesCurrentSubPeriod(sub, e, now) {
			continue
		}
		matchedExistingSub[e.ID] = true
		w := projectedFromExisting(e)

		if matchesRevokedPaidPeriod(e, paidBySub[e.SourceID]) {
			if w.StartsAt.After(now) {
				continue
			}
			if w.EndsAt == nil || w.EndsAt.After(now) {
				at := now
				reason := models.AccessRevokeRefund
				w.RevokedAt = &at
				w.RevokeReason = &reason
			}
		}

		if sub != nil && isChargebackEnded(sub) && w.RevokedAt == nil {
			cbAt := chargebackBound(sub, now)
			if !w.StartsAt.Before(cbAt) {
				continue
			}
			if w.EndsAt == nil || w.EndsAt.After(cbAt) {
				at := cbAt
				w.EndsAt = &at
			}
		} else if sub != nil && sub.Status == models.StatusEnded && sub.EndedAt != nil && w.RevokedAt == nil && (isBacked || isProviderRead) {
			endedAt := sub.EndedAt.UTC()
			if !w.StartsAt.Before(endedAt) {
				continue
			}
			if !preservesAccessPastEnd(sub, nil) && (w.EndsAt == nil || w.EndsAt.After(endedAt)) {
				at := endedAt
				w.EndsAt = &at
			}
		}

		out = append(out, w)
		subWindowsByKey[k] = append(subWindowsByKey[k], w)
		if isBacked && w.RevokedAt == nil {
			paidSubWindowsByKey[k] = append(paidSubWindowsByKey[k], w)
		}
	}

	// 2c. For provider-billed active subscriptions with a confirmed paid period
	// (from a provider read or webhook) whose current period has no paid
	// invoice window yet, project the current period's subscription window.
	// Reuse any unmatched unbacked row at the same natural key starts_at so a
	// corrected schedule read updates in place without colliding with
	// product_access_once_key.
	for i := range in.Subscriptions {
		sub := &in.Subscriptions[i]
		if isChargebackEnded(sub) {
			continue
		}
		if sub.CollectionPolicy == models.CollectionPolicyEngine || sub.Status != models.StatusActive ||
			sub.CurrentPeriodEndsAt == nil ||
			(sub.CancelAtPeriodEnd && sub.BookAsOf != nil && sub.CurrentPeriodStartsAt == nil) {
			continue
		}
		subIDStr := sub.ID.String()
		for _, it := range targetItems(sub) {
			startPtr, endPtr, ok := itemSubscriptionWindow(sub, it)
			if !ok || endPtr == nil {
				continue
			}
			var start time.Time
			if startPtr != nil {
				start = startPtr.UTC()
			} else {
				start, _ = derivedPeriodStart(sub, it, *endPtr, now)
			}
			if !endPtr.After(now) || !endPtr.After(start) {
				continue
			}
			k := subProdKey{sourceID: subIDStr, productID: it.ProductID}
			if hasCoveringProjectedSubWindow(subWindowsByKey[k], start, endPtr, it.Quantity) {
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
			for _, e := range existingSubsByKey[k] {
				if !matchedExistingSub[e.ID] && e.StartsAt.Equal(start) {
					id := e.ID
					w.ExistingID = &id
					matchedExistingSub[e.ID] = true
					break
				}
			}
			out = append(out, w)
			subWindowsByKey[k] = append(subWindowsByKey[k], w)
		}
	}

	// 3. Project book_history non-destructively: never soft-delete book_history
	// when a transient subscription window overlaps it. Restore the base end
	// from granted_ends_at before clamping; when wholly subsumed by a live or
	// started subscription window starting at or before bh.StartsAt, mark
	// revoked_at = starts_at (revoke_reason = 'superseded') so live access and
	// membership queries see zero span while preserving the underlying row if
	// the subscription window is later retracted.
	minSubStart := make(map[subProdKey]time.Time)
	for k, ws := range subWindowsByKey {
		for _, w := range ws {
			if w.RevokedAt != nil && !w.RevokedAt.After(w.StartsAt) {
				continue
			}
			if cur, ok := minSubStart[k]; !ok || w.StartsAt.Before(cur) {
				minSubStart[k] = w.StartsAt
			}
		}
	}
	bookHistoryBySub := make(map[string][]ProjectedWindow)
	for _, bh := range bookHistory {
		w := projectedFromExisting(bh)
		// Keep explicit non-superseded revocations untouched.
		if bh.RevokedAt != nil && (bh.RevokeReason == nil || *bh.RevokeReason != models.AccessRevokeSuperseded) {
			out = append(out, w)
			continue
		}
		if bh.GrantedEndsAt != nil {
			w.EndsAt = cloneTimePtr(bh.GrantedEndsAt)
		}
		w.RevokedAt = nil
		w.RevokeReason = nil

		k := subProdKey{sourceID: bh.SourceID, productID: bh.ProductID}
		if minStart, ok := minSubStart[k]; ok {
			if !w.StartsAt.Before(minStart) {
				at := w.StartsAt
				reason := models.AccessRevokeSuperseded
				w.RevokedAt = &at
				w.RevokeReason = &reason
			} else if w.EndsAt == nil || w.EndsAt.After(minStart) {
				at := minStart
				w.EndsAt = &at
			}
		}
		out = append(out, w)
		if w.RevokedAt == nil {
			bookHistoryBySub[bh.SourceID] = append(bookHistoryBySub[bh.SourceID], w)
		}
	}

	// 4. Preserve already-closed historical grace rows unless their effective
	// span is fully covered by non-revoked paid subscription windows (e.g. a
	// delayed renewal succeeded for that cycle). Covered closed graces are
	// omitted so PlanAccessDiff hard-deletes them and they never clamp future
	// genuine dunning cycles.
	var activeClosedGraces []ExistingAccessRow
	for _, cg := range closedGraces {
		k := subProdKey{sourceID: cg.SourceID, productID: cg.ProductID}
		if closedGraceCoveredByPaid(cg, paidSubWindowsByKey[k]) {
			continue
		}
		activeClosedGraces = append(activeClosedGraces, cg)
		out = append(out, projectedFromExisting(cg))
	}

	// 5. Compute desired live grace windows per (subscription, item) and match
	// against existing live grace rows in place.
	matchedLiveGrace := make(map[uuid.UUID]bool)
	for i := range in.Subscriptions {
		sub := &in.Subscriptions[i]
		subIDStr := sub.ID.String()
		for _, it := range targetItems(sub) {
			k := subProdKey{sourceID: subIDStr, productID: it.ProductID}
			desiredStart, desiredEnd, want := computeItemGrace(sub, it, subWindowsByKey[k], paidBySub[subIDStr], bookHistoryBySub[subIDStr], activeClosedGraces, in.Policy, now)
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

	// 6. Project one-off purchases, enforcing refund_access_revoked and
	// deterministically stacking live finite duration purchases by purchase
	// OccurredAt (tie-broken by SourceID) rather than discovery order.
	out = appendProjectedPurchases(out, purchases, now)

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
	return applyCustomerAccessDiff(ctx, tx, q, merchantID, customerID, in.Existing, diff, now.UTC())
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
		var dunningState *models.DunningState
		if r.DunningState != nil {
			ds := models.DunningState(*r.DunningState)
			dunningState = &ds
		}
		var endReason *models.EndReason
		if r.EndReason != nil {
			er := models.EndReason(*r.EndReason)
			endReason = &er
		}
		subs = append(subs, SubscriptionFact{
			ID:                            r.ID,
			ProductID:                     r.ProductID,
			Quantity:                      models.DerefIntPtr(r.Quantity),
			Status:                        models.SubscriptionStatus(r.Status),
			DunningState:                  dunningState,
			CollectionPolicy:              models.CollectionPolicy(r.CollectionPolicy),
			CancelAtPeriodEnd:             r.CancelAtPeriodEnd,
			EndReason:                     endReason,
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
			IsDurationPurchase:      r.IsDurationPurchase,
			OccurredAt:              utcTimePtr(r.PaymentOccurredAt),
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

func applyCustomerAccessDiff(ctx context.Context, tx pgx.Tx, q *gen.Queries, merchantID, customerID uuid.UUID, existing []ExistingAccessRow, diff AccessDiff, now time.Time) error {
	existingByID := make(map[uuid.UUID]ExistingAccessRow, len(existing))
	for _, e := range existing {
		existingByID[e.ID] = e
	}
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
		if prev, ok := existingByID[*u.ExistingID]; ok && u.SourceType != models.AccessSourceGrace && !prev.StartsAt.Equal(u.StartsAt.UTC()) {
			// product_access_once_key includes soft-deleted rows. If moving
			// starts_at back to a real paid-period start collides with an
			// already soft-deleted row at that natural key, soft-delete the
			// unbacked row and revive the collided row in place.
			existingAt, lerr := q.ListProductAccessAt(ctx, gen.ListProductAccessAtParams{
				MerchantID: merchantID,
				CustomerID: customerID,
				ProductID:  u.ProductID,
				SourceType: string(u.SourceType),
				SourceID:   u.SourceID,
				StartsAt:   u.StartsAt.UTC(),
			})
			if lerr != nil {
				return fmt.Errorf("recompute access: lookup collided update %s: %w", *u.ExistingID, lerr)
			}
			var collided *gen.BillingProductAccess
			for i := range existingAt {
				if existingAt[i].ID != *u.ExistingID && existingAt[i].DeletedAt != nil {
					collided = &existingAt[i]
					break
				}
			}
			if collided != nil {
				ids, serr := q.SoftDeleteProjectedProductAccess(ctx, gen.SoftDeleteProjectedProductAccessParams{
					MerchantID: merchantID, ID: *u.ExistingID, Now: now,
				})
				if serr != nil {
					return fmt.Errorf("recompute access: soft-delete moved row %s: %w", *u.ExistingID, serr)
				}
				ended = append(ended, ids...)
				grantedEnd := utcTimePtr(u.GrantedEndsAt)
				if grantedEnd == nil {
					grantedEnd = utcTimePtr(u.EndsAt)
				}
				if _, rerr := tx.Exec(ctx, `
					UPDATE billing.product_access
					SET deleted_at = NULL,
					    payment_id = COALESCE(payment_id, $3),
					    ends_at = $4,
					    granted_ends_at = $5,
					    revoked_at = $6,
					    revoke_reason = $7,
					    quantity = $8,
					    updated_at = $9
					WHERE merchant_id = $1 AND id = $2 AND deleted_at IS NOT NULL
				`, merchantID, collided.ID, u.PaymentID, utcTimePtr(u.EndsAt), grantedEnd, utcTimePtr(u.RevokedAt), reason, qty, now); rerr != nil {
					return fmt.Errorf("recompute access: revive collided update %s: %w", collided.ID, rerr)
				}
				continue
			}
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
		if errors.Is(err, pgx.ErrNoRows) && ins.SourceType != models.AccessSourceGrace {
			// product_access_once_key includes soft-deleted rows. When a
			// previously soft-deleted projection window collides with a newly
			// projected window at the same natural key, revive it in place so
			// recompute never silently drops live access.
			existingAt, lerr := q.ListProductAccessAt(ctx, gen.ListProductAccessAtParams{
				MerchantID: merchantID,
				CustomerID: customerID,
				ProductID:  ins.ProductID,
				SourceType: string(ins.SourceType),
				SourceID:   ins.SourceID,
				StartsAt:   ins.StartsAt.UTC(),
			})
			if lerr != nil {
				return fmt.Errorf("recompute access: lookup collided %s/%s: %w", ins.SourceType, ins.SourceID, lerr)
			}
			for _, row := range existingAt {
				if row.DeletedAt == nil {
					continue
				}
				var reason *string
				if ins.RevokeReason != nil {
					r := string(*ins.RevokeReason)
					reason = &r
				}
				grantedEnd := utcTimePtr(ins.GrantedEndsAt)
				if grantedEnd == nil {
					grantedEnd = utcTimePtr(ins.EndsAt)
				}
				if _, rerr := tx.Exec(ctx, `
					UPDATE billing.product_access
					SET deleted_at = NULL,
					    payment_id = COALESCE(payment_id, $3),
					    ends_at = $4,
					    granted_ends_at = $5,
					    revoked_at = $6,
					    revoke_reason = $7,
					    quantity = $8,
					    updated_at = $9
					WHERE merchant_id = $1 AND id = $2 AND deleted_at IS NOT NULL
				`, merchantID, row.ID, ins.PaymentID, utcTimePtr(ins.EndsAt), grantedEnd, utcTimePtr(ins.RevokedAt), reason, qty, now); rerr != nil {
					return fmt.Errorf("recompute access: revive soft-deleted %s/%s: %w", ins.SourceType, ins.SourceID, rerr)
				}
				break
			}
			continue
		}
		if err != nil {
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
	// A prorated mid-cycle adjustment (period strictly shorter than a full
	// billing cycle) pays only through its prorated period end, never a full
	// AccessDurationHours cycle. Fresh-period upgrades spanning a full cycle
	// (e.g. a 28-day Feb calendar month with 720h explicit access) keep their
	// explicit duration.
	if r.BillKind == "adjustment" && start != nil && end != nil {
		pe := afterStart(r.PeriodEndsAt)
		if pe == nil {
			pe = afterStart(r.ServiceEndsAt)
		}
		if pe != nil && end.After(*pe) {
			prorated := true
			switch {
			case r.BillingIntervalHours != nil && *r.BillingIntervalHours > 0:
				prorated = pe.Before(start.Add(time.Duration(*r.BillingIntervalHours) * time.Hour))
			case r.BillingIntervalMonths != nil && *r.BillingIntervalMonths > 0:
				prorated = pe.Before(calendarutil.AddMonths(*start, int(*r.BillingIntervalMonths)))
			}
			if prorated {
				end = pe
			}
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
		AccessDurationHours: models.DerefIntPtr(r.AccessDurationHours),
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
	return sub.Status == models.StatusEnded && sub.EndReason != nil && *sub.EndReason == models.EndReasonChargeback
}

func isUpgradeEnded(sub *SubscriptionFact) bool {
	return sub.Status == models.StatusEnded && sub.EndReason != nil && *sub.EndReason == models.EndReasonUpgrade
}

// preservesAccessPastEnd reports whether an ended subscription's paid access
// window may legitimately run past ended_at: either an upgrade ended the old
// subscription row, or a non-immediate period-end cancel kept a paid period
// whose explicit access duration extends beyond the billing period boundary.
func preservesAccessPastEnd(sub *SubscriptionFact, pp *PaidPeriodFact) bool {
	if isUpgradeEnded(sub) {
		return true
	}
	if sub == nil || sub.EndedAt == nil || sub.CurrentPeriodEndsAt == nil {
		return false
	}
	if sub.EndedAt.UTC().Before(sub.CurrentPeriodEndsAt.UTC()) {
		return false
	}
	if pp != nil {
		return pp.AccessDurationHours != nil && *pp.AccessDurationHours > 0
	}
	return sub.AccessDurationHoursSnapshot != nil && *sub.AccessDurationHoursSnapshot > 0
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

func matchExistingSubForPaidPeriod(existing []ExistingAccessRow, matched map[uuid.UUID]bool, start time.Time, end *time.Time, qty *int, paymentID *uuid.UUID) (ExistingAccessRow, bool) {
	for _, e := range existing {
		if !matched[e.ID] && e.StartsAt.Equal(start) {
			return e, true
		}
	}
	if paymentID != nil {
		for _, e := range existing {
			if !matched[e.ID] && e.PaymentID != nil && *e.PaymentID == *paymentID {
				return e, true
			}
		}
	}
	for _, e := range existing {
		if matched[e.ID] || e.PaymentID != nil {
			continue
		}
		if e.RevokedAt != nil && e.RevokeReason != nil && *e.RevokeReason == models.AccessRevokeSuperseded {
			continue
		}
		if sameTimePtr(e.GrantedEndsAt, end) && sameQty(e.Quantity, qty) && !e.StartsAt.Before(start) {
			return e, true
		}
	}
	return ExistingAccessRow{}, false
}

// derivedPeriodStart infers a current-period start when the provider stated a
// period end (e.g. next_billing_at) without a period start. It backs off one
// billing cycle from end, bounded below by started_at so access never predates
// the subscription and above by now, avoiding an import-day or sync-day cliff
// spike. known reports whether the start is deterministic (independent of now).
func derivedPeriodStart(sub *SubscriptionFact, it SubscriptionItemFact, end, now time.Time) (time.Time, bool) {
	now = now.UTC()
	if sub == nil {
		return now, false
	}
	end = end.UTC()
	if span := itemPeriodSpan(sub, it); span > 0 {
		candidate := end.Add(-span)
		if sub.StartedAt != nil && !sub.StartedAt.IsZero() {
			s := sub.StartedAt.UTC()
			if s.After(candidate) && s.Before(end) {
				candidate = s
			}
		}
		if candidate.After(now) {
			return now, false
		}
		return candidate, true
	}
	if sub.StartedAt != nil && !sub.StartedAt.IsZero() {
		s := sub.StartedAt.UTC()
		if s.Before(end) {
			if s.After(now) {
				return now, false
			}
			return s, true
		}
	}
	return now, false
}

func matchesCurrentSubPeriod(sub *SubscriptionFact, e ExistingAccessRow, now time.Time) bool {
	if sub == nil || (sub.Status != models.StatusActive && sub.Status != models.StatusPastDue) {
		return false
	}
	for _, it := range targetItems(sub) {
		if it.ProductID != e.ProductID {
			continue
		}
		startPtr, endPtr, ok := itemSubscriptionWindow(sub, it)
		if !ok || endPtr == nil {
			continue
		}
		if !sameTimePtr(e.GrantedEndsAt, endPtr) || !sameQty(e.Quantity, it.Quantity) {
			continue
		}
		if !e.StartsAt.Before(*endPtr) {
			continue
		}
		if startPtr != nil {
			if e.StartsAt.Before(startPtr.UTC()) {
				continue
			}
			return true
		}
		if derived, known := derivedPeriodStart(sub, it, *endPtr, now); known && !e.StartsAt.Equal(derived) {
			continue
		}
		return true
	}
	return false
}

func backfillOrMatchProjectedSubWindow(out []ProjectedWindow, projected []ProjectedWindow, start time.Time, end *time.Time, qty *int, paymentID *uuid.UUID) bool {
	for i := range projected {
		w := projected[i]
		match := w.StartsAt.Equal(start) ||
			(sameTimePtr(w.GrantedEndsAt, end) && sameQty(w.Quantity, qty) && !w.StartsAt.Before(start))
		if !match {
			continue
		}
		if w.PaymentID == nil && paymentID != nil {
			for j := range out {
				if out[j].SourceType == models.AccessSourceSubscription &&
					out[j].SourceID == w.SourceID &&
					out[j].ProductID == w.ProductID &&
					out[j].StartsAt.Equal(w.StartsAt) &&
					out[j].PaymentID == nil {
					out[j].PaymentID = cloneUUIDPtr(paymentID)
					break
				}
			}
		}
		return true
	}
	return false
}

func hasCoveringProjectedSubWindow(projected []ProjectedWindow, start time.Time, end *time.Time, qty *int) bool {
	for _, w := range projected {
		if w.StartsAt.Equal(start) {
			return true
		}
		if w.RevokedAt != nil && w.RevokeReason != nil && *w.RevokeReason == models.AccessRevokeSuperseded {
			continue
		}
		if sameTimePtr(w.GrantedEndsAt, end) && sameQty(w.Quantity, qty) && !w.StartsAt.Before(start) {
			return true
		}
		reachesEnd := w.EndsAt == nil || (end != nil && !w.EndsAt.Before(*end))
		if !reachesEnd && w.RevokedAt != nil {
			reachesEnd = w.GrantedEndsAt == nil || (end != nil && !w.GrantedEndsAt.Before(*end))
		}
		if reachesEnd && (end == nil || w.StartsAt.Before(*end)) && (w.EndsAt == nil || w.EndsAt.After(start)) {
			return true
		}
	}
	return false
}

func closedGraceEffectiveEnd(cg ExistingAccessRow) (time.Time, bool) {
	var end *time.Time
	if cg.EndsAt != nil {
		t := cg.EndsAt.UTC()
		end = &t
	}
	if cg.RevokedAt != nil {
		t := cg.RevokedAt.UTC()
		if end == nil || t.Before(*end) {
			end = &t
		}
	}
	if end == nil {
		return time.Time{}, false
	}
	return *end, true
}

func closedGraceCoveredByPaid(cg ExistingAccessRow, paidWindows []ProjectedWindow) bool {
	effEnd, ok := closedGraceEffectiveEnd(cg)
	if !ok {
		return false
	}
	return intervalsCoverSpan(paidWindows, cg.StartsAt.UTC(), effEnd)
}

func intervalsCoverSpan(windows []ProjectedWindow, start, end time.Time) bool {
	if !end.After(start) {
		return coveredByLiveSub(windows, start)
	}
	var spans []paidSpan
	for _, w := range windows {
		if w.RevokedAt != nil || w.EndsAt == nil {
			continue
		}
		if w.EndsAt.After(start) && w.StartsAt.Before(end) {
			spans = append(spans, paidSpan{start: w.StartsAt, end: *w.EndsAt})
		}
	}
	if len(spans) == 0 {
		return false
	}
	slices.SortFunc(spans, func(a, b paidSpan) int {
		if a.start.Before(b.start) {
			return -1
		}
		if a.start.After(b.start) {
			return 1
		}
		return 0
	})
	cursor := start
	for _, sp := range spans {
		if sp.start.After(cursor) {
			return false
		}
		if sp.end.After(cursor) {
			cursor = sp.end
			if !cursor.Before(end) {
				return true
			}
		}
	}
	return !cursor.Before(end)
}

type paidSpan struct {
	start time.Time
	end   time.Time
}

type purchaseStackItem struct {
	idx      int
	anchor   time.Time
	sourceID string
	duration time.Duration
}

type stackedSlot struct {
	start time.Time
	end   time.Time
}

// stackDurationPurchases deterministically orders finite duration purchases by
// (anchor ASC, sourceID ASC) and stacks each sequentially after earlier
// purchases and any overlapping live finite paid non-purchase window.
func stackDurationPurchases(items []purchaseStackItem, paidSpans []paidSpan) []stackedSlot {
	if len(items) == 0 {
		return nil
	}
	ordered := make([]purchaseStackItem, len(items))
	copy(ordered, items)
	slices.SortFunc(ordered, func(a, b purchaseStackItem) int {
		if a.anchor.Before(b.anchor) {
			return -1
		}
		if a.anchor.After(b.anchor) {
			return 1
		}
		if a.sourceID < b.sourceID {
			return -1
		}
		if a.sourceID > b.sourceID {
			return 1
		}
		return a.idx - b.idx
	})
	slots := make([]stackedSlot, len(items))
	var cursor time.Time
	for _, it := range ordered {
		start := it.anchor.UTC()
		if !cursor.IsZero() && cursor.After(start) {
			start = cursor
		}
		for {
			advanced := false
			for _, sp := range paidSpans {
				if !sp.start.After(start) && sp.end.After(start) {
					start = sp.end
					advanced = true
				}
			}
			if !advanced {
				break
			}
		}
		end := start.Add(it.duration)
		slots[it.idx] = stackedSlot{start: start, end: end}
		cursor = end
	}
	return slots
}

func appendProjectedPurchases(out []ProjectedWindow, purchases []ExistingAccessRow, now time.Time) []ProjectedWindow {
	if len(purchases) == 0 {
		return out
	}
	type candidate struct {
		row ExistingAccessRow
		win ProjectedWindow
	}
	byProduct := make(map[uuid.UUID][]candidate)
	var productOrder []uuid.UUID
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
		if _, seen := byProduct[p.ProductID]; !seen {
			productOrder = append(productOrder, p.ProductID)
		}
		byProduct[p.ProductID] = append(byProduct[p.ProductID], candidate{row: p, win: w})
	}

	paidSpansByProduct := make(map[uuid.UUID][]paidSpan)
	for _, w := range out {
		if w.SourceType == models.AccessSourceGrant || w.SourceType == models.AccessSourcePurchase {
			continue
		}
		if w.RevokedAt != nil || w.EndsAt == nil {
			continue
		}
		paidSpansByProduct[w.ProductID] = append(paidSpansByProduct[w.ProductID], paidSpan{
			start: w.StartsAt.UTC(),
			end:   w.EndsAt.UTC(),
		})
	}

	for _, prodID := range productOrder {
		cands := byProduct[prodID]
		var stackIdxs []int
		hasDurationFlag := false
		withOccurred := 0
		for i, c := range cands {
			if c.win.RevokedAt != nil || c.win.EndsAt == nil {
				continue
			}
			grantedEnd := *c.win.EndsAt
			if c.win.GrantedEndsAt != nil {
				grantedEnd = *c.win.GrantedEndsAt
			}
			if !c.win.EndsAt.Equal(grantedEnd) || !grantedEnd.After(c.win.StartsAt) {
				continue
			}
			if c.row.IsDurationPurchase {
				hasDurationFlag = true
				stackIdxs = append(stackIdxs, i)
			} else if c.row.OccurredAt != nil {
				withOccurred++
				stackIdxs = append(stackIdxs, i)
			}
		}
		if len(stackIdxs) > 0 && (hasDurationFlag || withOccurred >= 2) {
			items := make([]purchaseStackItem, 0, len(stackIdxs))
			for j, ci := range stackIdxs {
				c := cands[ci]
				grantedEnd := *c.win.EndsAt
				if c.win.GrantedEndsAt != nil {
					grantedEnd = *c.win.GrantedEndsAt
				}
				anchor := c.win.StartsAt.UTC()
				if c.row.OccurredAt != nil && !c.row.OccurredAt.IsZero() {
					anchor = c.row.OccurredAt.UTC()
				}
				items = append(items, purchaseStackItem{
					idx:      j,
					anchor:   anchor,
					sourceID: c.win.SourceID,
					duration: grantedEnd.Sub(c.win.StartsAt),
				})
			}
			slots := stackDurationPurchases(items, paidSpansByProduct[prodID])
			for j, ci := range stackIdxs {
				slot := slots[j]
				end := slot.end
				granted := slot.end
				cands[ci].win.StartsAt = slot.start
				cands[ci].win.EndsAt = &end
				cands[ci].win.GrantedEndsAt = &granted
			}
		}
		for _, c := range cands {
			out = append(out, c.win)
		}
	}
	return out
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
	if sub.Status == models.StatusPastDue || (sub.Status == models.StatusEnded && sub.EndReason != nil && sub.EndReason.IsPaymentLapse()) {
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
