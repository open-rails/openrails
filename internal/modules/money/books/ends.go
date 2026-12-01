package books

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// A service that ends early ends its revenue schedules there: they fall due
// then, and Recognize forfeits what remains. An end undone or moved later (a
// reactivation, a destructive run's undo) makes them due at the old end, and
// Recognize takes back what it forfeited and recognises on. Each write that
// moves a subscription's or an access window's end calls these, in its
// transaction; a sync of an end that did not move changes nothing.

// SyncSubscriptionEnds keeps a subscription's schedules at its end. A
// subscription replaced by an upgrade keeps its schedules running.
func SyncSubscriptionEnds(ctx context.Context, q *gen.Queries, s gen.BillingSubscription) error {
	ended := s.EndedAt
	if s.CancelType != nil && *s.CancelType == "upgrade" {
		ended = nil
	}
	if err := q.SyncSubscriptionScheduleEnds(ctx, gen.SyncSubscriptionScheduleEndsParams{MerchantID: s.MerchantID, SubscriptionID: s.ID, Ended: ended}); err != nil {
		return fmt.Errorf("books: end subscription %s's schedules: %w", s.ID, err)
	}
	return nil
}

// SyncAccessEnds keeps each access window's schedules at its end: the first
// of its revocation, deletion and end.
func SyncAccessEnds(ctx context.Context, q *gen.Queries, merchant uuid.UUID, access []uuid.UUID) error {
	if len(access) == 0 {
		return nil
	}
	rows, err := q.ListProductAccessEnds(ctx, gen.ListProductAccessEndsParams{MerchantID: merchant, Ids: access})
	if err != nil {
		return fmt.Errorf("books: read access ends: %w", err)
	}
	for _, a := range rows {
		var ended *time.Time
		for _, t := range []*time.Time{a.RevokedAt, a.DeletedAt, a.EndsAt} {
			if t != nil && (ended == nil || t.Before(*ended)) {
				ended = t
			}
		}
		if err := q.SyncAccessScheduleEnds(ctx, gen.SyncAccessScheduleEndsParams{MerchantID: merchant, ProductAccessID: a.ID, Ended: ended}); err != nil {
			return fmt.Errorf("books: end access %s's schedules: %w", a.ID, err)
		}
	}
	return nil
}
