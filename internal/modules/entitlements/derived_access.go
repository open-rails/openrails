package entitlements

import (
	"bytes"
	"cmp"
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
func accessWindowRank(row gen.ListProductAccessPageRow, at time.Time) int32 {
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

// synthesizeDerivedAccessRows merges paid subscription invoice windows with the
// current-period and grace windows projected by billing.project_sub_item_windows.
func synthesizeDerivedAccessRows(
	merchantID uuid.UUID,
	sources []gen.ListDerivedSubscriptionAccessSourcesRow,
	paid []gen.ListDerivedSubscriptionPaidWindowsRow,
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

	// 1. Paid subscription invoice windows (historical and current).
	for _, pr := range paid {
		if pr.StartsAt.IsZero() || !pr.EndsAt.After(pr.StartsAt) {
			continue
		}
		start := pr.StartsAt.UTC()
		end := pr.EndsAt.UTC()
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
		endCopy := end
		appendRow(gen.ListProductAccessPageRow{
			ID:            derivedAccessID(start, subID, pr.ProductID, models.AccessSourceSubscription),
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

	// 2. Projected current subscription period and grace windows from
	// billing.project_sub_item_windows.
	for _, r := range sources {
		subID := r.SubscriptionID
		subIDStr := subID.String()
		if r.PeriodStart != nil && r.PeriodEnd != nil {
			pStart := r.PeriodStart.UTC()
			pEnd := r.PeriodEnd.UTC()
			if pEnd.After(pStart) {
				k := winKey{subID: subID, productID: r.ProductID, sourceType: string(models.AccessSourceSubscription), startsAt: pStart.UnixMicro()}
				if !seen[k] {
					seen[k] = true
					appendRow(gen.ListProductAccessPageRow{
						ID:            derivedAccessID(pStart, subID, r.ProductID, models.AccessSourceSubscription),
						MerchantID:    merchantID,
						CustomerID:    r.CustomerID,
						ProductID:     r.ProductID,
						SourceType:    string(models.AccessSourceSubscription),
						SourceID:      subIDStr,
						StartsAt:      pStart,
						EndsAt:        &pEnd,
						GrantedEndsAt: &pEnd,
						CreatedAt:     r.CreatedAt,
						UpdatedAt:     r.UpdatedAt,
						Quantity:      r.Quantity,
						ProductKey:    r.ProductKey,
						ProductName:   r.ProductName,
					})
				}
			}
		}
		if r.GraceStart != nil {
			gStart := r.GraceStart.UTC()
			gEnd := utcTimePtr(r.GraceEnd)
			if gEnd == nil || gEnd.After(gStart) {
				k := winKey{subID: subID, productID: r.ProductID, sourceType: string(models.AccessSourceGrace), startsAt: gStart.UnixMicro()}
				if !seen[k] {
					seen[k] = true
					appendRow(gen.ListProductAccessPageRow{
						ID:            derivedAccessID(gStart, subID, r.ProductID, models.AccessSourceGrace),
						MerchantID:    merchantID,
						CustomerID:    r.CustomerID,
						ProductID:     r.ProductID,
						SourceType:    string(models.AccessSourceGrace),
						SourceID:      subIDStr,
						StartsAt:      gStart,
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
	}

	return out
}

func sortProductAccessPageRows(rows []gen.ListProductAccessPageRow, at time.Time) {
	slices.SortFunc(rows, func(a, b gen.ListProductAccessPageRow) int {
		return compareAccessKeys(accessWindowRank(a, at), a.ID, accessWindowRank(b, at), b.ID)
	})
}

func compareAccessKeys(aRank int32, aID uuid.UUID, bRank int32, bID uuid.UUID) int {
	if order := cmp.Compare(aRank, bRank); order != 0 {
		return order
	}
	return bytes.Compare(bID[:], aID[:])
}

func (s *EntitlementService) listDerivedAccessRows(
	ctx context.Context,
	merchantID uuid.UUID,
	customers, products, subscriptions []uuid.UUID,
	at time.Time,
	liveOnly bool,
	paidLimit *int32,
) ([]gen.ListProductAccessPageRow, error) {
	policy, err := LoadDunningAccessPolicy(ctx, s.db)
	if err != nil {
		return nil, err
	}
	q := s.db.ReadGen(ctx)
	sources, err := q.ListDerivedSubscriptionAccessSources(ctx, gen.ListDerivedSubscriptionAccessSourcesParams{
		MerchantID:           merchantID,
		CustomerIds:          customers,
		ProductIds:           products,
		SubscriptionIds:      subscriptions,
		SuspendDuringDunning: policy.SuspendDuringDunning,
		SuspendWhenHeld:      policy.SuspendWhenHeld,
		AtTime:               at,
	})
	if err != nil {
		return nil, err
	}
	paid, err := q.ListDerivedSubscriptionPaidWindows(ctx, gen.ListDerivedSubscriptionPaidWindowsParams{
		MerchantID:      merchantID,
		CustomerIds:     customers,
		ProductIds:      products,
		SubscriptionIds: subscriptions,
		FetchLimit:      paidLimit,
	})
	if err != nil {
		return nil, err
	}
	return synthesizeDerivedAccessRows(merchantID, sources, paid, at, liveOnly), nil
}
