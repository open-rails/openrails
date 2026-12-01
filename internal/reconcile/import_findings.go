package reconcile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/findings"
)

// What an import raises: one finding per cause, keyed by (type, PSP, cause
// key), each imported subscription it affects a record of it; an ended
// subscription raises nothing.
const (
	// FindingImportUnreadable: imported subscriptions that have not ended and
	// that a read of their provider cannot place, for one cause: the provider
	// holds no such subscription, a plan or terms map to no single price, or
	// a charge names no schedule. They wait, unchanged, until a read does.
	FindingImportUnreadable = "import.subscription.unreadable"
	// FindingImportConflict: imported subscriptions a book ends while a read
	// of their provider holds them live.
	FindingImportConflict = "import.subscription.conflict"
	// FindingImportAwaitingReads: how many of an import's subscriptions still
	// wait for a read of their provider; one per import, closed at zero.
	FindingImportAwaitingReads = "import.reads.awaiting"
)

const causeLiveRead = "live_at_provider"

// causeKey names a reason in a finding's key: a plan's or terms' own words
// where they say it, else a digest of the reason.
func causeKey(reason string) string {
	sum := sha256.Sum256([]byte(reason))
	return "r:" + hex.EncodeToString(sum[:6])
}

// subscriptionRecord is the record a finding names a subscription by.
func subscriptionRecord(id uuid.UUID) string { return "subscription:" + id.String() }

func planOf(terms *RemoteSubscription) string {
	if terms == nil {
		return ""
	}
	return strings.TrimSpace(terms.PlanID)
}

// ImportUnreadable records that a read of its provider could not place an
// imported subscription, for why: its import record is unresolved and it is
// a record of its cause's finding. A subscription that has ended raises
// nothing.
func ImportUnreadable(ctx context.Context, q *gen.Queries, merchantID, subscription uuid.UUID, why string) error {
	return importUnreadable(ctx, q, merchantID, subscription, causeKey(why), why)
}

func importUnreadable(ctx context.Context, q *gen.Queries, merchantID, subscription uuid.UUID, cause, why string) error {
	row, err := q.MarkImportUnresolved(ctx, gen.MarkImportUnresolvedParams{MerchantID: merchantID, ObjectID: subscription, Reason: why})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && row.PspID == nil {
		return nil // not an import's, or ended
	}
	if err != nil {
		return err
	}
	action := "Imported subscriptions a read of their provider cannot place: " + why + ". A read places each once the cause is fixed and the book names it again; each is in its import's records."
	return raiseImportRecord(ctx, q, merchantID, *row.PspID, FindingImportUnreadable, cause, subscription, why, action)
}

// raiseImportRecord records an imported subscription on its cause's finding.
func raiseImportRecord(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, findingType, cause string, subscription uuid.UUID, why, action string) error {
	evidence, err := json.Marshal(map[string]any{"subscription_id": billing.SubscriptionID(subscription).String(), "reason": why})
	if err != nil {
		return err
	}
	_, err = findings.Raise(ctx, q, findings.Observation{MerchantID: merchantID, FindingType: findingType, PspID: &psp, CauseKey: cause,
		SubjectKey: subscriptionRecord(subscription), Status: string(FindingStatusRequiresReview), RecommendedAction: &action, Evidence: evidence})
	return err
}

// ImportConflict records an imported subscription on the PSP that a book
// ends while a read holds it live.
func ImportConflict(ctx context.Context, q *gen.Queries, merchantID, psp, subscription uuid.UUID, why string) error {
	action := "The host's book ends imported subscriptions that OpenRails holds live from their provider's read. Check them at the provider: end them there if the customers left (the book's reasons and feedback then apply), or correct the host's book."
	return raiseImportRecord(ctx, q, merchantID, psp, FindingImportConflict, causeLiveRead, subscription, why, action)
}

// RefreshImportReads states on one finding per import how many of its
// subscriptions still wait for a read of their provider, and closes it when
// none does; and clears the import findings' records a read or a later book
// settled. Its counts are read from the records' indexed states.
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
			if _, err := findings.Resolve(ctx, q, merchantID, FindingImportAwaitingReads, nil, subject); err != nil {
				return err
			}
			continue
		}
		evidence, err := json.Marshal(map[string]any{"import_id": billing.PSPImportID(r.ImportID).String(),
			"awaiting_read": r.AwaitingRead, "awaiting_schedule": r.AwaitingSchedule})
		if err != nil {
			return err
		}
		action := fmt.Sprintf("%d imported subscriptions wait for a read of their provider, %d of them for the schedule a charge names. Nothing to do: the count falls as reads land and this closes at zero; a subscription a read cannot settle is a record of its cause's finding.",
			r.AwaitingRead+r.AwaitingSchedule, r.AwaitingSchedule)
		id := r.ImportID
		if _, err := findings.Raise(ctx, q, findings.Observation{MerchantID: merchantID, FindingType: FindingImportAwaitingReads, SubjectKey: subject,
			Status: string(FindingStatusReconcileRequired), RecommendedAction: &action, Evidence: evidence, ImportID: &id}); err != nil {
			return err
		}
	}
	_, err = findings.ClearWith(ctx, q, merchantID, func(q *gen.Queries) ([]gen.BillingOperatorFindingRecord, error) {
		return q.ListSettledImportRecords(ctx, merchantID)
	})
	return err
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
