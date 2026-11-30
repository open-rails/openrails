package subscriptions

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
)

// findingImportUnreadable is reconcile.FindingImportUnreadable, which a read
// that finds the subscription resolves.
const findingImportUnreadable = "import.subscription.unreadable"

// StampProviderRead records that a read of its provider settled the
// subscription at readAt (subscriptions.provider_read_at): an import no
// longer changes its end. Its import record is read, an unreadable finding
// resolved, and an end a book recorded while the row was live applies once
// the read has ended it. Call it in the read's transaction, after its
// decision applied.
func StampProviderRead(ctx context.Context, q *gen.Queries, merchantID, subscriptionID uuid.UUID, readAt time.Time) error {
	prior, err := q.StampProviderRead(ctx, gen.StampProviderReadParams{ReadAt: readAt.UTC(), MerchantID: merchantID, ID: subscriptionID})
	if err != nil {
		return err
	}
	for _, state := range prior {
		if state == "unresolved" {
			if _, err := q.ResolveStandingFinding(ctx, gen.ResolveStandingFindingParams{MerchantID: merchantID, FindingType: findingImportUnreadable,
				SubjectKey: "subscription:" + subscriptionID.String()}); err != nil {
				return err
			}
		}
	}
	return applyPendingImportEnd(ctx, q, merchantID, subscriptionID)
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
