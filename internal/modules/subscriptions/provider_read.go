package subscriptions

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
)

// findingImportUnreadable is reconcile.FindingImportUnreadable, which a read
// that finds the subscription resolves; findingImportAwaitingReads is
// reconcile.FindingImportAwaitingReads, closed by the read of an import's
// last waiting subscription.
const (
	findingImportUnreadable    = "import.subscription.unreadable"
	findingImportAwaitingReads = "import.reads.awaiting"
)

// StampProviderRead records that a read of its provider settled the
// subscription at readAt (subscriptions.provider_read_at): an import no
// longer changes its end. Its import record is read, an unreadable finding
// resolved, an end a book recorded while the row was live applies once the
// read has ended it, and its customer's creation never follows what the read
// recorded. Call it in the read's transaction, after its decision applied.
func StampProviderRead(ctx context.Context, q *gen.Queries, merchantID, subscriptionID uuid.UUID, readAt time.Time) error {
	prior, err := q.StampProviderRead(ctx, gen.StampProviderReadParams{ReadAt: readAt.UTC(), MerchantID: merchantID, ID: subscriptionID})
	if err != nil {
		return err
	}
	for _, r := range prior {
		switch r.PriorState {
		case "unresolved":
			if _, err := q.ResolveStandingFinding(ctx, gen.ResolveStandingFindingParams{MerchantID: merchantID, FindingType: findingImportUnreadable,
				SubjectKey: "subscription:" + subscriptionID.String()}); err != nil {
				return err
			}
		case "awaiting_read":
			awaits, err := q.ImportAwaitsReads(ctx, gen.ImportAwaitsReadsParams{MerchantID: merchantID, ImportID: r.ImportID})
			if err != nil {
				return err
			}
			if !awaits {
				if _, err := q.ResolveStandingFinding(ctx, gen.ResolveStandingFindingParams{MerchantID: merchantID, FindingType: findingImportAwaitingReads,
					SubjectKey: "import:" + r.ImportID.String()}); err != nil {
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

// applyPendingImportEnd applies the reason, feedback and decision date a book
// recorded while the subscription was live, now that it has ended.
func applyPendingImportEnd(ctx context.Context, q *gen.Queries, merchantID, subscriptionID uuid.UUID) error {
	applied, err := q.ApplyPendingImportEnd(ctx, gen.ApplyPendingImportEndParams{MerchantID: merchantID, ID: subscriptionID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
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
	return q.RecoverMRRCause(ctx, gen.RecoverMRRCauseParams{Cause: cause, MerchantID: merchantID, SubscriptionID: subscriptionID})
}
