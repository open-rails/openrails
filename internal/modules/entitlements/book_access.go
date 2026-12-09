package entitlements

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/servicelog"
)

// ShortenedAccess is a window a book supplied that a read ended earlier.
type ShortenedAccess struct {
	ID, Customer, Product uuid.UUID
	// BookEnd is the end the book gave; nil is open-ended.
	BookEnd *time.Time
	// EndsAt is where it ends now: the read's cut, or its start when the
	// cut removed it before it began.
	EndsAt time.Time
}

// SettleBookAccess settles the subscription's windows a book supplied that no
// read has settled (PushAccessParams.Provisional): when cut is non-nil, each
// running past *cut ends there, one starting at or after *cut is removed, and
// the rest keep their end; when cut is nil, each keeps its end and is marked
// non-provisional. It answers the windows it shortened.
func (s *EntitlementService) SettleBookAccess(ctx context.Context, subscriptionID, customer uuid.UUID, cut *time.Time, now time.Time) ([]ShortenedAccess, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	now = now.UTC()
	var bound time.Time
	if cut != nil {
		bound = cut.UTC()
	}
	var out []ShortenedAccess
	err = s.withTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if err := lockOwner(ctx, q, mid.UUID(), customer); err != nil {
			return err
		}
		windows, err := q.ListBookAccess(ctx, gen.ListBookAccessParams{MerchantID: mid.UUID(), SourceID: subscriptionID.String()})
		if err != nil {
			return err
		}
		var changed []uuid.UUID
		for _, w := range windows {
			p := gen.SettleBookAccessParams{EndsAt: w.EndsAt, Now: now, MerchantID: mid.UUID(), ID: w.ID}
			shortened := cut != nil && (w.EndsAt == nil || w.EndsAt.After(bound))
			end := bound
			switch {
			case shortened && w.StartsAt.Before(bound):
				p.EndsAt = &bound
			case shortened:
				p.DeletedAt, end = &now, w.StartsAt
			}
			if _, err := q.SettleBookAccess(ctx, p); err != nil {
				return fmt.Errorf("settle book access %s: %w", w.ID, err)
			}
			if shortened {
				changed = append(changed, w.ID)
				out = append(out, ShortenedAccess{ID: w.ID, Customer: w.CustomerID, Product: w.ProductID, BookEnd: w.EndsAt, EndsAt: end})
			}
		}
		return servicelog.EndAccess(ctx, q, mid.UUID(), changed)
	})
	return out, err
}
