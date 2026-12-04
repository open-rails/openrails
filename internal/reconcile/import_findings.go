package reconcile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
)

// What an import raises: one import.review incident per cause on the PSP,
// each imported subscription it affects an item of it; an ended subscription
// raises nothing. A cause's subject is its problem and its key.
const (
	// ImportUnreadable: imported subscriptions that have not ended and that a
	// read of their provider cannot place, for one cause: the provider holds
	// no such subscription, a plan or terms map to no single price, or a
	// charge names no schedule. They wait, unchanged, until a read does.
	ImportUnreadableSubject = "unreadable:"
	// ImportConflictSubject: imported subscriptions a book ends while a read
	// of their provider holds them live.
	ImportConflictSubject = "conflict:"
)

const causeLiveRead = "live_at_provider"

// causeKey names a reason in an incident's subject: a digest of it.
func causeKey(reason string) string {
	sum := sha256.Sum256([]byte(reason))
	return "r:" + hex.EncodeToString(sum[:6])
}

// subscriptionRecord is the item an incident names a subscription by.
func subscriptionRecord(id uuid.UUID) string { return "subscription:" + id.String() }

func planOf(terms *RemoteSubscription) string {
	if terms == nil {
		return ""
	}
	return strings.TrimSpace(terms.PlanID)
}

// ImportUnreadable records that a read of its provider could not place an
// imported subscription, for why: its import record is unresolved and it is
// an item of its cause's incident. A subscription that has ended raises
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
	return raiseImportRecord(ctx, q, merchantID, *row.PspID, ImportUnreadableSubject+cause, subscription, why, action)
}

// raiseImportRecord records an imported subscription on its cause's incident.
func raiseImportRecord(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, subject string, subscription uuid.UUID, why, action string) error {
	evidence, err := json.Marshal(map[string]any{"subscription_id": billing.SubscriptionID(subscription).String(), "reason": why})
	if err != nil {
		return err
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: merchantID, Type: incidents.ImportReview, PSP: &psp, Subject: subject,
		Action: action, Evidence: evidence}, incidents.Item{Key: subscriptionRecord(subscription), Body: evidence})
	return err
}

// ImportConflict records an imported subscription on the PSP that a book
// ends while a read holds it live.
func ImportConflict(ctx context.Context, q *gen.Queries, merchantID, psp, subscription uuid.UUID, why string) error {
	action := "The host's book ends imported subscriptions that OpenRails holds live from their provider's read. Check them at the provider: end them there if the customers left (the book's reasons then apply), or correct the host's book."
	return raiseImportRecord(ctx, q, merchantID, psp, ImportConflictSubject+causeLiveRead, subscription, why, action)
}

// RefreshImportReads clears the import.review items a read or a later book
// settled: their import records no longer hold the state their incident
// names.
func RefreshImportReads(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, imports []uuid.UUID) error {
	if len(imports) == 0 {
		return nil
	}
	rows, err := q.ListSettledImportItems(ctx, merchantID)
	if err != nil {
		return err
	}
	_, err = incidents.ClearItems(ctx, q, merchantID, rows)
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
