package entitlements

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/servicelog"
)

// RenewalGraceResult reports the grant window state produced (or previewed) by
// an access renewal transition for one customer and product.
type RenewalGraceResult struct {
	GrantID         *uuid.UUID
	ShortenedGrants int
	Mutated         bool
}

// ScheduleRenewalGraceTx bounds every live free grant of (customerID,
// productID) extending past graceEndsAt (soft-deleting future-starting grants
// with starts_at >= graceEndsAt and setting requested_ends_at so bounded grants
// never comp-roll or block checkout) and ensures a live grant covers
// [now, graceEndsAt) ending at graceEndsAt. The caller holds
// LockAccessTimeline for (customerID, productID).
func ScheduleRenewalGraceTx(ctx context.Context, q *gen.Queries, merchantID, customerID, productID uuid.UUID, graceEndsAt time.Time, sourceID, actor string, note *string, now time.Time) (RenewalGraceResult, error) {
	graceEndsAt = graceEndsAt.UTC().Truncate(time.Microsecond)
	now = now.UTC().Truncate(time.Microsecond)

	recorded, recErr := q.GetProductAccessByMigrationSource(ctx, gen.GetProductAccessByMigrationSourceParams{
		MerchantID: merchantID,
		CustomerID: customerID,
		ProductID:  productID,
		SourceID:   sourceID,
	})
	if recErr != nil && !errors.Is(recErr, pgx.ErrNoRows) {
		return RenewalGraceResult{}, recErr
	}
	if recErr == nil {
		if recorded.RequestedEndsAt == nil || !recorded.RequestedEndsAt.Equal(graceEndsAt) {
			return RenewalGraceResult{}, ErrIdempotencyKeyReused
		}
		if recorded.DeletedAt != nil {
			return RenewalGraceResult{}, ErrGrantedWindowRemoved
		}
		// Return before bounding so replaying an older wave's key can never
		// shorten a newer wave's grace grant.
		id := recorded.ID
		return RenewalGraceResult{
			GrantID: &id,
		}, nil
	}

	bounded, err := q.BoundGrantsForRenewal(ctx, gen.BoundGrantsForRenewalParams{
		MerchantID:  merchantID,
		CustomerID:  customerID,
		ProductID:   productID,
		GraceEndsAt: graceEndsAt,
		Now:         now,
	})
	if err != nil {
		return RenewalGraceResult{}, err
	}
	shortened := len(bounded)
	mutated := shortened > 0
	if shortened > 0 {
		ids := make([]uuid.UUID, len(bounded))
		for i, b := range bounded {
			ids[i] = b.ID
		}
		if err := servicelog.EndAccess(ctx, q, merchantID, ids); err != nil {
			return RenewalGraceResult{}, err
		}
	}

	live, err := q.ListLiveGrantsForProduct(ctx, gen.ListLiveGrantsForProductParams{
		MerchantID: merchantID,
		CustomerID: customerID,
		ProductID:  productID,
	})
	if err != nil {
		return RenewalGraceResult{}, err
	}
	if id, ok := coveringGrantID(live, now, graceEndsAt); ok {
		return RenewalGraceResult{
			GrantID:         &id,
			ShortenedGrants: shortened,
			Mutated:         mutated,
		}, nil
	}

	access := NewAccess(q, merchantID, func() time.Time { return now })
	window, created, err := access.Grant(ctx, GrantInput{
		Customer:        customerID,
		Product:         productID,
		Source:          models.AccessSourceGrant,
		SourceID:        sourceID,
		StartsAt:        now,
		EndsAt:          &graceEndsAt,
		RequestedEndsAt: &graceEndsAt,
		Actor:           actor,
		GrantReason:     models.GrantReasonMigration,
		Note:            note,
	})
	if err != nil {
		return RenewalGraceResult{}, err
	}
	id := window.ID
	return RenewalGraceResult{
		GrantID:         &id,
		ShortenedGrants: shortened,
		Mutated:         mutated || created,
	}, nil
}

// PreviewRenewalGrace computes what ScheduleRenewalGraceTx would do without
// mutating state. GrantID is nil when a new finite grace grant would be
// created.
func PreviewRenewalGrace(ctx context.Context, q *gen.Queries, merchantID, customerID, productID uuid.UUID, graceEndsAt time.Time, sourceID string, now time.Time) (RenewalGraceResult, error) {
	graceEndsAt = graceEndsAt.UTC().Truncate(time.Microsecond)
	now = now.UTC().Truncate(time.Microsecond)

	var recorded *gen.BillingProductAccess
	if sourceID != "" {
		row, err := q.GetProductAccessByMigrationSource(ctx, gen.GetProductAccessByMigrationSourceParams{
			MerchantID: merchantID,
			CustomerID: customerID,
			ProductID:  productID,
			SourceID:   sourceID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return RenewalGraceResult{}, err
		}
		if err == nil {
			if row.RequestedEndsAt == nil || !row.RequestedEndsAt.Equal(graceEndsAt) {
				return RenewalGraceResult{}, ErrIdempotencyKeyReused
			}
			if row.DeletedAt != nil {
				return RenewalGraceResult{}, ErrGrantedWindowRemoved
			}
			recorded = &row
		}
	}

	if recorded != nil {
		id := recorded.ID
		return RenewalGraceResult{
			GrantID: &id,
		}, nil
	}

	live, err := q.ListLiveGrantsForProduct(ctx, gen.ListLiveGrantsForProductParams{
		MerchantID: merchantID,
		CustomerID: customerID,
		ProductID:  productID,
	})
	if err != nil {
		return RenewalGraceResult{}, err
	}
	shortened := countGrantsExtendingPast(live, graceEndsAt)
	var grantID *uuid.UUID
	if id, ok := coveringGrantIDAfterBounding(live, now, graceEndsAt); ok {
		grantID = &id
	}
	return RenewalGraceResult{
		GrantID:         grantID,
		ShortenedGrants: shortened,
	}, nil
}

func countGrantsExtendingPast(live []gen.BillingProductAccess, graceEndsAt time.Time) int {
	n := 0
	for _, g := range live {
		if g.GrantReason != nil && *g.GrantReason == string(models.GrantReasonStaff) {
			continue
		}
		if g.EndsAt == nil || g.EndsAt.After(graceEndsAt) {
			n++
		}
	}
	return n
}

func coveringGrantID(live []gen.BillingProductAccess, now, graceEndsAt time.Time) (uuid.UUID, bool) {
	for _, g := range live {
		if !g.StartsAt.After(now) && g.EndsAt != nil && g.EndsAt.Equal(graceEndsAt) {
			return g.ID, true
		}
	}
	return uuid.Nil, false
}

func coveringGrantIDAfterBounding(live []gen.BillingProductAccess, now, graceEndsAt time.Time) (uuid.UUID, bool) {
	for _, g := range live {
		if !g.StartsAt.After(now) && (g.EndsAt == nil || g.EndsAt.After(graceEndsAt) || g.EndsAt.Equal(graceEndsAt)) {
			return g.ID, true
		}
	}
	return uuid.Nil, false
}
