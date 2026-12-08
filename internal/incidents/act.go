package incidents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// Acted records that actor approved action on the merchant's open item key
// of incident id. Work that completed clears the item, an incident whose
// last item it was resolving as the actor's; work queued as provider
// operations (intents) clears it once every one succeeded (WorkDone).
// pgx.ErrNoRows when the item is no longer open.
func Acted(ctx context.Context, q *gen.Queries, merchant, id uuid.UUID, key string, action Action, actor, reason string, intents []uuid.UUID) error {
	return db.Atomic(ctx, q, func(q *gen.Queries) error {
		// Its operations are read locked, before the incident as their
		// outcomes take them: one that succeeded already is seen here, one
		// that succeeds after finds the item linked.
		pending := false
		if len(intents) > 0 {
			rows, err := q.ShareIntentStatuses(ctx, gen.ShareIntentStatusesParams{MerchantID: merchant, Ids: intents})
			if err != nil {
				return err
			}
			for _, r := range rows {
				pending = pending || r.Status != succeeded
			}
		} else {
			intents = nil
		}
		if err := q.LockIncidents(ctx, gen.LockIncidentsParams{Ids: []uuid.UUID{id}, MerchantID: &merchant}); err != nil {
			return err
		}
		item, err := q.ActOnIncidentItem(ctx, gen.ActOnIncidentItemParams{IncidentID: id, Key: key, MerchantID: merchant,
			Action: string(action), Actor: actor, IntentIds: intents})
		if err != nil || pending {
			return err
		}
		return clearActed(ctx, q, merchant, []gen.BillingIncidentItem{item}, actor, reason)
	})
}

// approval is a person's approval of an action on one open item, carried by
// the context its work runs in, with the operations that work queued.
type approval struct {
	incident  uuid.UUID
	key       string
	action    Action
	actor     string
	reason    string
	immediate bool
	mu        sync.Mutex
	queued    []uuid.UUID
}

type approvalKey struct{}

// Approving binds actor's approval of action on the open item key of
// incident id to the context its work runs in. What the work commits can
// end the item's condition before Acted runs: each operation it queues
// records the approval first (Queued), and a local effect that queues no
// operation records it in its own transaction (Applied). With immediate,
// Applied also clears the item as actor's in that transaction.
func Approving(ctx context.Context, id uuid.UUID, key string, action Action, actor, reason string, immediate bool) context.Context {
	return context.WithValue(ctx, approvalKey{}, &approval{incident: id, key: key, action: action, actor: actor, reason: reason, immediate: immediate})
}

// Queued records, in the transaction that queues intent, the approval ctx
// carries on its open item, waiting for every operation its work queued so
// far: a system clear leaves the item open until they succeed. One whose
// transaction then rolled back is gone, which counts as done. Without an
// approval, or once the item is no longer open, it does nothing.
func Queued(ctx context.Context, q *gen.Queries, merchant, intent uuid.UUID) error {
	return recordApproval(ctx, q, merchant, intent, false)
}

// Applied records, in the transaction of a local effect that queues no
// provider operation, the approval ctx carries on its open item. When the
// approval completes with that effect (immediate), the item clears as the
// approver's in the same transaction; otherwise it stays open until Acted
// finishes or the operations later steps queue succeed. Without an approval,
// or once the item is no longer open, it does nothing.
func Applied(ctx context.Context, q *gen.Queries, merchant uuid.UUID) error {
	return recordApproval(ctx, q, merchant, uuid.Nil, true)
}

func recordApproval(ctx context.Context, q *gen.Queries, merchant, intent uuid.UUID, allowClear bool) error {
	a, ok := ctx.Value(approvalKey{}).(*approval)
	if !ok {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if intent != uuid.Nil && !slices.Contains(a.queued, intent) {
		a.queued = append(a.queued, intent)
	}
	if err := q.LockIncidents(ctx, gen.LockIncidentsParams{Ids: []uuid.UUID{a.incident}, MerchantID: &merchant}); err != nil {
		return err
	}
	var ids []uuid.UUID
	if len(a.queued) > 0 {
		ids = slices.Clone(a.queued)
	}
	item, err := q.ActOnIncidentItem(ctx, gen.ActOnIncidentItemParams{IncidentID: a.incident, Key: a.key, MerchantID: merchant,
		Action: string(a.action), Actor: a.actor, IntentIds: ids})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if allowClear && a.immediate && len(ids) == 0 {
		return clearActed(ctx, q, merchant, []gen.BillingIncidentItem{item}, a.actor, a.reason)
	}
	return nil
}

// WorkDone clears the open items whose approved action queued intent and
// every other operation of which succeeded, in the transaction that records
// it succeeded.
func WorkDone(ctx context.Context, q *gen.Queries, merchant, intent uuid.UUID) error {
	rows, err := q.ListItemsOfIntent(ctx, gen.ListItemsOfIntentParams{MerchantID: merchant, IntentID: intent})
	if err != nil || len(rows) == 0 {
		return err
	}
	for _, r := range rows {
		// Under its incident's lock the item's other outcomes are read as
		// committed: the last of them to succeed clears it.
		if err := q.LockIncidents(ctx, gen.LockIncidentsParams{Ids: []uuid.UUID{r.IncidentID}, MerchantID: &merchant}); err != nil {
			return err
		}
		item, err := q.GetIncidentItem(ctx, gen.GetIncidentItemParams{IncidentID: r.IncidentID, Key: r.Key})
		if err != nil {
			return err
		}
		if item.ClearedAt != nil || item.ActedBy == nil || item.Action == nil {
			continue
		}
		statuses, err := q.IntentStatuses(ctx, gen.IntentStatusesParams{MerchantID: merchant, Ids: item.IntentIds})
		if err != nil {
			return err
		}
		if slices.ContainsFunc(statuses, func(r gen.IntentStatusesRow) bool { return r.Status != succeeded }) {
			continue
		}
		if err := clearActed(ctx, q, merchant, []gen.BillingIncidentItem{item}, *item.ActedBy, "approved "+*item.Action); err != nil {
			return err
		}
	}
	return nil
}

// succeeded is an operation's status once it succeeded; one gone
// (retention) counts as done.
const succeeded = "succeeded"

// clearActed clears acted items, an incident whose last item one was
// resolving as actor's.
func clearActed(ctx context.Context, q *gen.Queries, merchant uuid.UUID, rows []gen.BillingIncidentItem, actor, reason string) error {
	cleared, err := clearItems(ctx, q, &merchant, rows, false)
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
