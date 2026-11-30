package reconcile

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

// The two findings an import raises, one per subscription it landed.
const (
	// FindingImportUnreadable: a read of its provider cannot find an imported
	// subscription, or the schedule a charge naming it billed. It waits,
	// unchanged, until one does.
	FindingImportUnreadable = "import.subscription.unreadable"
	// FindingImportConflict: a book contradicts what OpenRails holds of an
	// imported subscription (it ended one a read holds live).
	FindingImportConflict = "import.subscription.conflict"
)

// RaiseImportFinding opens or refreshes an import finding on a subscription,
// naming the import that raised it.
func RaiseImportFinding(ctx context.Context, q *gen.Queries, merchantID, importID uuid.UUID, findingType string, subscription uuid.UUID, action string, evidence []byte) error {
	var run *uuid.UUID
	if importID != uuid.Nil {
		run = &importID
	}
	_, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: merchantID,
		FindingType: findingType, SubjectKey: "subscription:" + subscription.String(), Severity: string(SeverityHigh),
		Status: string(FindingStatusRequiresReview), RecommendedAction: &action, Evidence: evidence, ImportID: run})
	return err
}

// ImportUnreadable records that a read of its provider could not find an
// imported subscription: its import record is unresolved, and an operator
// finding names it. A later read that finds it resolves the record
// (subscriptions.StampProviderRead).
func ImportUnreadable(ctx context.Context, q *gen.Queries, merchantID, subscription uuid.UUID, why string) error {
	importID, err := q.MarkImportUnresolved(ctx, gen.MarkImportUnresolvedParams{MerchantID: merchantID, ObjectID: subscription, Reason: why})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // not an import's
	}
	if err != nil {
		return err
	}
	evidence, err := json.Marshal(map[string]any{"subscription_id": billing.SubscriptionID(subscription).String(), "reason": why})
	if err != nil {
		return err
	}
	action := "A read of its provider cannot settle this imported subscription: " + why + ". Check its provider id (or the charge it names) and the PSP's credentials, or correct the host's book. It waits, unchanged, until a read settles it."
	return RaiseImportFinding(ctx, q, merchantID, importID, FindingImportUnreadable, subscription, action, evidence)
}
