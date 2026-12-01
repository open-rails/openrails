package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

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
	// FindingImportAwaitingReads: how many of an import's subscriptions still
	// wait for a read of their provider; one per import, closed at zero.
	FindingImportAwaitingReads = "import.reads.awaiting"
)

// RefreshImportReads states on one finding per import how many of its
// subscriptions still wait for a read of their provider, and closes it when
// none does. Its count is read from the records' indexed states.
func RefreshImportReads(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, imports []uuid.UUID) error {
	if len(imports) == 0 {
		return nil
	}
	rows, err := q.CountImportReads(ctx, gen.CountImportReadsParams{MerchantID: merchantID, Ids: imports})
	if err != nil {
		return err
	}
	for _, r := range rows {
		subject := "import:" + r.ImportID.String()
		if r.AwaitingRead+r.AwaitingSchedule == 0 {
			if _, err := q.ResolveStandingFinding(ctx, gen.ResolveStandingFindingParams{MerchantID: merchantID, FindingType: FindingImportAwaitingReads, SubjectKey: subject}); err != nil {
				return err
			}
			continue
		}
		evidence, err := json.Marshal(map[string]any{"import_id": billing.PSPImportID(r.ImportID).String(),
			"awaiting_read": r.AwaitingRead, "awaiting_schedule": r.AwaitingSchedule})
		if err != nil {
			return err
		}
		action := fmt.Sprintf("%d imported subscriptions wait for a read of their provider, %d of them for the schedule a charge names. Nothing to do: the count falls as reads land and this closes at zero; a subscription a read cannot settle raises its own finding.",
			r.AwaitingRead+r.AwaitingSchedule, r.AwaitingSchedule)
		id := r.ImportID
		if _, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: merchantID,
			FindingType: FindingImportAwaitingReads, SubjectKey: subject, Severity: string(SeverityLow),
			Status: string(FindingStatusReconcileRequired), RecommendedAction: &action, Evidence: evidence, ImportID: &id}); err != nil {
			return err
		}
	}
	return nil
}

// RefreshSubscriptionImports refreshes the imports the subscriptions landed
// from (RefreshImportReads).
func RefreshSubscriptionImports(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, subscriptions []uuid.UUID) error {
	if len(subscriptions) == 0 {
		return nil
	}
	imports, err := q.ListImportsOfSubscriptions(ctx, gen.ListImportsOfSubscriptionsParams{MerchantID: merchantID, Ids: subscriptions})
	if err != nil {
		return err
	}
	return RefreshImportReads(ctx, q, merchantID, imports)
}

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
