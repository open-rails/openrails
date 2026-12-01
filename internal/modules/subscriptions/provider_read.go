package subscriptions

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// findingImportAwaitingReads is reconcile.FindingImportAwaitingReads, closed
// by the read of an import's last waiting subscription.
const findingImportAwaitingReads = "import.reads.awaiting"

// StampProviderRead records that a read of its provider settled the
// subscription at readAt (subscriptions.provider_read_at): an import no
// longer changes its end. Its import record is read, an unreadable finding
// resolved, an end a book recorded while the row was live fills what the
// read's end does not say, and its customer's creation never follows what
// the read recorded. Call it in the read's transaction, after its decision
// applied.
func StampProviderRead(ctx context.Context, q *gen.Queries, merchantID, subscriptionID uuid.UUID, readAt time.Time) error {
	return db.Atomic(ctx, q, func(q *gen.Queries) error { return stampProviderRead(ctx, q, merchantID, subscriptionID, readAt) })
}

func stampProviderRead(ctx context.Context, q *gen.Queries, merchantID, subscriptionID uuid.UUID, readAt time.Time) error {
	stamped, err := subscriptionlog.Write(ctx, q, merchantID, []uuid.UUID{subscriptionID}, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.StampProviderRead(ctx, gen.StampProviderReadParams{ReadAt: readAt.UTC(), MerchantID: merchantID, ID: subscriptionID})
	})
	if err != nil || len(stamped) == 0 {
		return err
	}
	prior, err := q.ReadSubscriptionImportRecords(ctx, gen.ReadSubscriptionImportRecordsParams{MerchantID: merchantID, ID: subscriptionID, Status: stamped[0].Status})
	if err != nil {
		return err
	}
	for _, r := range prior {
		switch r.PriorState {
		case "awaiting_read":
			awaits, err := q.ImportAwaitsReads(ctx, gen.ImportAwaitsReadsParams{MerchantID: merchantID, ImportID: r.ImportID})
			if err != nil {
				return err
			}
			if !awaits {
				if _, err := findings.Resolve(ctx, q, merchantID, findingImportAwaitingReads, nil, "import:"+r.ImportID.String()); err != nil {
					return err
				}
			}
		}
	}
	if err := applyPendingImportEnd(ctx, q, merchantID, subscriptionID); err != nil {
		return err
	}
	return dateCustomer(ctx, q, merchantID, subscriptionID)
}

// dateCustomer moves the subscription's customer's creation back to its
// first record, should what the read recorded precede it.
func dateCustomer(ctx context.Context, q *gen.Queries, merchantID, subscriptionID uuid.UUID) error {
	subs, err := q.ListSubscriptionsByIDs(ctx, gen.ListSubscriptionsByIDsParams{MerchantID: merchantID, Ids: []uuid.UUID{subscriptionID}})
	if err != nil || len(subs) == 0 {
		return err
	}
	rows, err := json.Marshal([]map[string]any{{"id": subs[0].CustomerID, "created_at": nil}})
	if err != nil {
		return err
	}
	return q.DateCustomers(ctx, gen.DateCustomersParams{MerchantID: merchantID, Rows: rows})
}

// applyPendingImportEnd applies what a book recorded of the subscription's
// end while it was live, now that its provider ended it: the reason where the
// end states none (models.CancelType.Reasoned), else only the feedback and
// decision date it lacks. A chargeback keeps its own. The end's own write
// applies it first (applyBookPendingEnd); this spends it, and settles an end written another way.
func applyPendingImportEnd(ctx context.Context, q *gen.Queries, merchantID, subscriptionID uuid.UUID) error {
	ended, err := subscriptionlog.Write(ctx, q, merchantID, []uuid.UUID{subscriptionID}, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.ApplyPendingImportEnd(ctx, gen.ApplyPendingImportEndParams{MerchantID: merchantID, ID: subscriptionID, Note: models.ProviderConfirmedNote})
	})
	if err != nil || len(ended) == 0 {
		return err
	}
	applied := ended[0].CancelType
	if err := q.SetCancellationTypes(ctx, gen.SetCancellationTypesParams{MerchantID: merchantID, SubscriptionIds: []uuid.UUID{subscriptionID}}); err != nil {
		return err
	}
	if applied == nil {
		return nil
	}
	cause := ""
	switch *applied {
	case "user":
		cause = "canceled"
	case "merchant":
		cause = "merchant_canceled"
	case "expired":
		cause = "expired"
	case "chargeback":
		cause = "chargeback"
	default:
		return nil
	}
	return mrrhistory.RecoverCause(ctx, q, merchantID, subscriptionID, cause)
}
