package entitlements

import (
	"bytes"
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// derivedAccessID returns the deterministic UUIDv7 for a derived subscription
// or grace entitlement grant window.
func derivedAccessID(startsAt time.Time, subID, productID uuid.UUID, sourceType models.AccessSourceType) uuid.UUID {
	return uuidutil.DerivedV7(startsAt.UTC(), subID, string(sourceType)+":"+productID.String())
}

// accessWindowRank orders active (0), scheduled (1), and expired/revoked (2)
// windows, matching ListProductAccessPage's ordering contract.
func accessWindowRank(row gen.ListProductAccessPageRow, at time.Time) int {
	if row.RevokedAt == nil && !row.StartsAt.After(at) && (row.EndsAt == nil || row.EndsAt.After(at)) {
		return 0
	}
	if row.RevokedAt == nil && row.StartsAt.After(at) {
		return 1
	}
	return 2
}

func isWindowLiveAt(row gen.ListProductAccessPageRow, at time.Time) bool {
	return (row.RevokedAt == nil || row.RevokedAt.After(at)) && !row.StartsAt.After(at) && (row.EndsAt == nil || row.EndsAt.After(at))
}

func derivePeriodStartGo(r gen.ListDerivedSubscriptionAccessSourcesRow, spec AccessPeriodSpec, at time.Time) time.Time {
	at = at.UTC()
	if r.CurrentPeriodStartsAt != nil && !r.CurrentPeriodStartsAt.IsZero() {
		start := r.CurrentPeriodStartsAt.UTC()
		if r.UpgradedToAt.Unix() > 0 && r.UpgradedToAt.UTC().After(start) &&
			(r.CurrentPeriodEndsAt == nil || r.UpgradedToAt.UTC().Before(r.CurrentPeriodEndsAt.UTC())) {
			return r.UpgradedToAt.UTC()
		}
		return start
	}
	if r.BookAsOf != nil {
		start := r.BookAsOf.UTC()
		if r.StartedAt != nil && r.StartedAt.After(start) {
			start = r.StartedAt.UTC()
		}
		return start
	}
	if r.CurrentPeriodEndsAt != nil {
		end := r.CurrentPeriodEndsAt.UTC()
		if span := PeriodSpan(spec, r.CurrentPeriodStartsAt, r.CurrentPeriodEndsAt); span > 0 {
			cand := end.Add(-span)
			if r.StartedAt != nil && !r.StartedAt.IsZero() {
				st := r.StartedAt.UTC()
				if st.After(cand) && st.Before(end) {
					cand = st
				}
			}
			if cand.After(at) {
				return at
			}
			return cand
		}
		if r.StartedAt != nil && !r.StartedAt.IsZero() && r.StartedAt.UTC().Before(end) {
			st := r.StartedAt.UTC()
			if st.After(at) {
				return at
			}
			return st
		}
	}
	if r.StartedAt != nil && !r.StartedAt.IsZero() {
		return r.StartedAt.UTC()
	}
	if !r.CreatedAt.IsZero() {
		return r.CreatedAt.UTC()
	}
	return at
}

// synthesizeDerivedAccessRows derives subscription and grace access rows from
// canonical subscription items and paid subscription invoice lines.
func synthesizeDerivedAccessRows(
	merchantID uuid.UUID,
	sources []gen.ListDerivedSubscriptionAccessSourcesRow,
	paid []gen.ListDerivedSubscriptionPaidWindowsRow,
	policy DunningAccessPolicy,
	at time.Time,
	liveOnly bool,
) []gen.ListProductAccessPageRow {
	at = at.UTC()
	type winKey struct {
		subID      uuid.UUID
		productID  uuid.UUID
		sourceType string
		startsAt   int64
	}
	seen := make(map[winKey]bool)
	liveSubItem := make(map[[2]uuid.UUID]gen.ListDerivedSubscriptionAccessSourcesRow, len(sources))
	for _, src := range sources {
		if src.Status == string(models.StatusActive) || src.Status == string(models.StatusPastDue) {
			liveSubItem[[2]uuid.UUID{src.SubscriptionID, src.ProductID}] = src
		}
	}

	var out []gen.ListProductAccessPageRow
	appendRow := func(row gen.ListProductAccessPageRow) {
		if liveOnly && !isWindowLiveAt(row, at) {
			return
		}
		out = append(out, row)
	}

	latestPaidEnd := make(map[[2]uuid.UUID]time.Time, len(paid))
	// 1. Paid subscription invoice windows (historical and current).
	for _, pr := range paid {
		if pr.StartsAt.IsZero() || !pr.EndsAt.After(pr.StartsAt) {
			continue
		}
		start := pr.StartsAt.UTC()
		end := pr.EndsAt.UTC()
		if pr.AccessRevokedAt == nil || pr.AccessRevokedAt.After(at) {
			pk := [2]uuid.UUID{pr.SubscriptionID, pr.ProductID}
			if cur, ok := latestPaidEnd[pk]; !ok || end.After(cur) {
				latestPaidEnd[pk] = end
			}
		}
		var revokeReason *string
		if pr.AccessRevokedAt != nil {
			if liveOnly && !pr.AccessRevokedAt.After(at) {
				continue
			}
			r := string(models.AccessRevokeRefund)
			revokeReason = &r
		}
		qty := pr.Quantity
		if src, ok := liveSubItem[[2]uuid.UUID{pr.SubscriptionID, pr.ProductID}]; ok {
			// Live subscription items own current seat quantity on active periods.
			curStart := src.CurrentPeriodStartsAt
			if curStart == nil {
				curStart = src.StartedAt
			}
			if curStart == nil || !start.Before(curStart.UTC()) {
				qty = src.Quantity
			}
		}
		subID := pr.SubscriptionID
		k := winKey{subID: subID, productID: pr.ProductID, sourceType: string(models.AccessSourceSubscription), startsAt: start.UnixMicro()}
		if seen[k] {
			continue
		}
		seen[k] = true
		id := derivedAccessID(start, subID, pr.ProductID, models.AccessSourceSubscription)
		endCopy := end
		appendRow(gen.ListProductAccessPageRow{
			ID:            id,
			MerchantID:    merchantID,
			CustomerID:    pr.CustomerID,
			ProductID:     pr.ProductID,
			SourceType:    string(models.AccessSourceSubscription),
			SourceID:      subID.String(),
			PaymentID:     pr.PaymentID,
			StartsAt:      start,
			EndsAt:        &endCopy,
			GrantedEndsAt: &endCopy,
			RevokedAt:     pr.AccessRevokedAt,
			RevokeReason:  revokeReason,
			CreatedAt:     pr.CreatedAt,
			UpdatedAt:     pr.UpdatedAt,
			Quantity:      qty,
			ProductKey:    pr.ProductKey,
			ProductName:   pr.ProductName,
		})
	}

	// 2. Live/canceling subscription current periods (when unbacked by a paid
	// invoice line yet) and renewal/dunning/book-bridge grace windows.
	for _, r := range sources {
		spec := AccessPeriodSpec{
			ProviderAccessDefault: r.ProviderAccessDefaultSnapshot,
			AccessDurationHours:   models.DerefIntPtr(r.AccessDurationHoursSnapshot),
			CalendarAnchored:      r.CalendarAnchorAt != nil,
			IsPrimary:             r.IsPrimary,
			CollectionPolicy:      models.CollectionPolicy(r.CollectionPolicy),
			BillingIntervalMonths: models.DerefIntPtr(r.BillingIntervalMonths),
			BillingIntervalHours:  models.DerefIntPtr(r.BillingIntervalHours),
		}
		pEnd := AccessEnd(spec, r.CurrentPeriodStartsAt, r.CurrentPeriodEndsAt)
		if pEnd == nil && r.CurrentPeriodEndsAt != nil {
			pEnd = utcTimePtr(r.CurrentPeriodEndsAt)
		}
		pStart := derivePeriodStartGo(r, spec, at)
		pSpan := PeriodSpan(spec, r.CurrentPeriodStartsAt, r.CurrentPeriodEndsAt)
		subID := r.SubscriptionID
		subIDStr := subID.String()

		// 2a. Current subscription period window when not already covered by a
		// paid invoice row (and not a book-imported cancel holding provisional
		// book grace not covered through current_period_ends_at by paid invoices).
		paidEnd, hasPaid := latestPaidEnd[[2]uuid.UUID{subID, r.ProductID}]
		coveredByPaid := hasPaid && r.CurrentPeriodEndsAt != nil && !paidEnd.Before(r.CurrentPeriodEndsAt.UTC())
		isBookCancelGrace := r.Status == string(models.StatusActive) && r.CancelAtPeriodEnd &&
			r.BookAsOf != nil && r.CurrentPeriodEndsAt != nil && !coveredByPaid
		periodEnd := pEnd
		if periodEnd != nil && r.GraceCutoffAt != nil && r.GraceCutoffAt.Before(*periodEnd) {
			periodEnd = r.GraceCutoffAt
		}
		if (r.Status == string(models.StatusActive) || r.Status == string(models.StatusPastDue)) &&
			!isBookCancelGrace && !r.PeriodRefundRevoked && periodEnd != nil && periodEnd.After(pStart) {
			k := winKey{subID: subID, productID: r.ProductID, sourceType: string(models.AccessSourceSubscription), startsAt: pStart.UnixMicro()}
			if !seen[k] {
				seen[k] = true
				endCopy := periodEnd.UTC()
				appendRow(gen.ListProductAccessPageRow{
					ID:            derivedAccessID(pStart, subID, r.ProductID, models.AccessSourceSubscription),
					MerchantID:    merchantID,
					CustomerID:    r.CustomerID,
					ProductID:     r.ProductID,
					SourceType:    string(models.AccessSourceSubscription),
					SourceID:      subIDStr,
					StartsAt:      pStart,
					EndsAt:        &endCopy,
					GrantedEndsAt: &endCopy,
					CreatedAt:     r.CreatedAt,
					UpdatedAt:     r.UpdatedAt,
					Quantity:      r.Quantity,
					ProductKey:    r.ProductKey,
					ProductName:   r.ProductName,
				})
			}
		}

		// 2b. Grace window (book-bridge, dunning grace, or renewal grace).
		var gStart *time.Time
		var gEnd *time.Time
		switch {
		case r.Status == string(models.StatusEnded):
			if r.EndReason != nil && *r.EndReason == string(models.EndReasonChargeback) {
				break
			}
			if r.BookAsOf != nil && r.EndedAt != nil {
				bookAt := r.BookAsOf.UTC()
				sAt := bookAt
				if r.StartedAt != nil && r.StartedAt.After(sAt) {
					sAt = r.StartedAt.UTC()
				}
				if hasPaid && paidEnd.After(sAt) {
					sAt = paidEnd
				}
				eAt := r.EndedAt.UTC()
				if eAt.After(bookAt) && eAt.After(sAt) && (eAt.After(at) || r.ProviderReadAt == nil) {
					gStart, gEnd = &sAt, &eAt
				}
			}
		case r.PeriodRefundRevoked:
			// Refund revocation suppresses renewal/dunning grace.
		case r.Status == string(models.StatusActive) && !r.CancelAtPeriodEnd && r.CanceledAt == nil &&
			r.CollectionPolicy != string(models.CollectionPolicyEngine) && r.CurrentPeriodEndsAt == nil &&
			r.BookAsOf != nil && r.KeepsBookAccess:
			sAt := r.BookAsOf.UTC()
			if r.StartedAt != nil && r.StartedAt.After(sAt) {
				sAt = r.StartedAt.UTC()
			}
			gStart = &sAt
		case isBookCancelGrace:
			sAt := r.BookAsOf.UTC()
			if r.StartedAt != nil && r.StartedAt.After(sAt) {
				sAt = r.StartedAt.UTC()
			}
			if hasPaid && paidEnd.After(sAt) {
				sAt = paidEnd
			}
			eAt := r.CurrentPeriodEndsAt.UTC()
			if eAt.After(sAt) {
				gStart, gEnd = &sAt, &eAt
			}
		case r.Status == string(models.StatusPastDue) && !r.CancelAtPeriodEnd && r.CanceledAt == nil &&
			!policy.SuspendDuringDunning && pEnd != nil && r.CurrentPeriodEndsAt != nil &&
			MatchesBillingPeriod(spec, r.CurrentPeriodStartsAt, r.CurrentPeriodEndsAt, r.CurrentPeriodEndsAt.UTC()):
			sAt := pEnd.UTC()
			gStart = &sAt
		case r.Status == string(models.StatusActive) && !r.CancelAtPeriodEnd && r.CanceledAt == nil &&
			pEnd != nil && r.CurrentPeriodEndsAt != nil &&
			MatchesBillingPeriod(spec, r.CurrentPeriodStartsAt, r.CurrentPeriodEndsAt, r.CurrentPeriodEndsAt.UTC()):
			sAt := pEnd.UTC()
			if r.StartedAt != nil && !r.StartedAt.UTC().After(at) && pStart.After(at) {
				sAt = r.StartedAt.UTC()
			}
			gStart = &sAt
			if r.CollectionPolicy == string(models.CollectionPolicyEngine) && policy.SuspendWhenHeld && !r.HasInFlightCollection {
				eAt := pEnd.UTC().Add(RenewalGraceDuration(pSpan))
				gEnd = &eAt
			}
		}
		if r.GraceCutoffAt != nil && (gEnd == nil || r.GraceCutoffAt.Before(*gEnd)) {
			gEnd = r.GraceCutoffAt
		}
		if gStart != nil && (gEnd == nil || gEnd.After(*gStart)) {
			k := winKey{subID: subID, productID: r.ProductID, sourceType: string(models.AccessSourceGrace), startsAt: gStart.UnixMicro()}
			if !seen[k] {
				seen[k] = true
				appendRow(gen.ListProductAccessPageRow{
					ID:            derivedAccessID(*gStart, subID, r.ProductID, models.AccessSourceGrace),
					MerchantID:    merchantID,
					CustomerID:    r.CustomerID,
					ProductID:     r.ProductID,
					SourceType:    string(models.AccessSourceGrace),
					SourceID:      subIDStr,
					StartsAt:      *gStart,
					EndsAt:        gEnd,
					GrantedEndsAt: gEnd,
					CreatedAt:     r.CreatedAt,
					UpdatedAt:     r.UpdatedAt,
					Quantity:      r.Quantity,
					ProductKey:    r.ProductKey,
					ProductName:   r.ProductName,
				})
			}
		}
	}

	return out
}

func sortProductAccessPageRows(rows []gen.ListProductAccessPageRow, at time.Time) {
	slices.SortFunc(rows, func(a, b gen.ListProductAccessPageRow) int {
		ra, rb := accessWindowRank(a, at), accessWindowRank(b, at)
		if ra != rb {
			return ra - rb
		}
		return bytes.Compare(b.ID[:], a.ID[:])
	})
}

func (s *EntitlementService) listDerivedAccessRows(
	ctx context.Context,
	merchantID uuid.UUID,
	customers, products, subscriptions []uuid.UUID,
	at time.Time,
	liveOnly bool,
	paidLimit int32,
) ([]gen.ListProductAccessPageRow, error) {
	policy, err := LoadDunningAccessPolicy(ctx, s.db)
	if err != nil {
		return nil, err
	}
	q := s.db.ReadGen(ctx)
	sources, err := q.ListDerivedSubscriptionAccessSources(ctx, gen.ListDerivedSubscriptionAccessSourcesParams{
		MerchantID:      merchantID,
		CustomerIds:     customers,
		ProductIds:      products,
		SubscriptionIds: subscriptions,
		AtTime:          at,
	})
	if err != nil {
		return nil, err
	}
	paid, err := q.ListDerivedSubscriptionPaidWindows(ctx, gen.ListDerivedSubscriptionPaidWindowsParams{
		MerchantID:      merchantID,
		CustomerIds:     customers,
		ProductIds:      products,
		SubscriptionIds: subscriptions,
		FetchLimit:      &paidLimit,
	})
	if err != nil {
		return nil, err
	}
	return synthesizeDerivedAccessRows(merchantID, sources, paid, policy, at, liveOnly), nil
}
