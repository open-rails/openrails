package incidents

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// Acted records that actor approved action on the merchant's open item key
// of incident id. Work that completed clears the item, an incident whose
// last item it was resolving as the actor's; work queued as a provider
// operation (intent) clears it when that operation succeeds (WorkDone).
// pgx.ErrNoRows when the item is no longer open.
func Acted(ctx context.Context, q *gen.Queries, merchant, id uuid.UUID, key string, action Action, actor, reason string, intent *uuid.UUID) error {
	return db.Atomic(ctx, q, func(q *gen.Queries) error {
		if err := q.LockIncidents(ctx, gen.LockIncidentsParams{Ids: []uuid.UUID{id}, MerchantID: &merchant}); err != nil {
			return err
		}
		item, err := q.ActOnIncidentItem(ctx, gen.ActOnIncidentItemParams{IncidentID: id, Key: key, MerchantID: merchant,
			Action: string(action), Actor: actor, IntentID: intent})
		if err != nil {
			return err
		}
		if intent != nil {
			return nil
		}
		return clearActed(ctx, q, merchant, []gen.BillingIncidentItem{item}, actor, reason)
	})
}

// WorkDone clears the open items whose approved action queued intent, in
// the transaction that records it succeeded.
func WorkDone(ctx context.Context, q *gen.Queries, merchant, intent uuid.UUID) error {
	rows, err := q.ListItemsOfIntent(ctx, gen.ListItemsOfIntentParams{MerchantID: merchant, IntentID: intent})
	if err != nil || len(rows) == 0 {
		return err
	}
	for _, r := range rows {
		if err := clearActed(ctx, q, merchant, []gen.BillingIncidentItem{r}, *r.ActedBy, "approved "+*r.Action); err != nil {
			return err
		}
	}
	return nil
}

// clearActed clears acted items, an incident whose last item one was
// resolving as actor's.
func clearActed(ctx context.Context, q *gen.Queries, merchant uuid.UUID, rows []gen.BillingIncidentItem, actor, reason string) error {
	cleared, err := clearItems(ctx, q, &merchant, rows)
	if err != nil || len(cleared) == 0 {
		return err
	}
	ids := make([]uuid.UUID, 0, len(cleared))
	for _, r := range cleared {
		ids = append(ids, r.IncidentID)
	}
	return q.AttributeIncidentClose(ctx, gen.AttributeIncidentCloseParams{Ids: sortedUnique(ids), ResolvedBy: text(actor), Reason: text(reason)})
}

// Failed notes on the open incident id that actor's action failed, with
// what completed: it stays open.
func Failed(ctx context.Context, q *gen.Queries, merchant, id uuid.UUID, action Action, actor string, cause error) error {
	note := fmt.Sprintf("%s by %s failed: %s", action, actor, cause)
	_, err := q.AppendIncidentReason(ctx, gen.AppendIncidentReasonParams{ID: id, MerchantID: merchant, Note: note})
	return err
}
