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
)

// What an import raises: never one finding per subscription. A cause many
// subscriptions share is one finding keyed by (type, PSP, cause key), with
// how many it affects and the first of them; an ended subscription raises
// nothing.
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

const (
	causeSample   = 100
	causeLiveRead = "live_at_provider"
)

// causeKey names a reason in a finding's key: a plan's or terms' own words
// where they say it, else a digest of the reason.
func causeKey(reason string) string {
	sum := sha256.Sum256([]byte(reason))
	return "r:" + hex.EncodeToString(sum[:6])
}

func planOf(terms *RemoteSubscription) string {
	if terms == nil {
		return ""
	}
	return strings.TrimSpace(terms.PlanID)
}

// ImportUnreadable records that a read of its provider could not place an
// imported subscription, for why: its record is unresolved and it counts on
// its cause's one finding. A subscription that has ended raises nothing.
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
	return syncImportCause(ctx, q, merchantID, *row.PspID, FindingImportUnreadable, "unresolved", cause, why)
}

// syncImportCause states one cause of the merchant's imported subscriptions
// on the PSP: how many share it and the first of them, closing the finding
// when none does.
func syncImportCause(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, findingType, state, cause, why string) error {
	n, err := q.CountImportCause(ctx, gen.CountImportCauseParams{MerchantID: merchantID, PspID: psp, State: state, Reason: why})
	if err != nil {
		return err
	}
	if n.Affected == 0 {
		_, err := q.ResolveFindingCause(ctx, gen.ResolveFindingCauseParams{MerchantID: merchantID, FindingType: findingType, PspID: &psp, SubjectKey: cause})
		return err
	}
	sample := make([]string, 0, len(n.Sample))
	for _, id := range n.Sample {
		sample = append(sample, billing.SubscriptionID(id).String())
	}
	evidence, err := json.Marshal(map[string]any{"psp_id": billing.PSPID(psp).String(), "cause": cause, "state": state, "reason": why,
		"affected": n.Affected, "subscriptions": sample})
	if err != nil {
		return err
	}
	action := fmt.Sprintf("%d imported subscriptions: %s. A read places them once the cause is fixed and the book names them again; each is in its import's records.", n.Affected, why)
	if findingType == FindingImportConflict {
		action = fmt.Sprintf("The host's book ended %d imported subscriptions that OpenRails holds live from their provider's read. Check them at the provider: end them there if the customers left (the book's reasons and feedback then apply), or correct the host's book.", n.Affected)
	}
	_, err = q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: merchantID, FindingType: findingType,
		SubjectKey: cause, Severity: string(SeverityMedium), Status: string(FindingStatusRequiresReview), RecommendedAction: &action,
		Evidence: evidence, PspID: &psp})
	return err
}

// ImportConflict counts the merchant's imported subscriptions on the PSP a
// book ends while a read holds them live on their one finding.
func ImportConflict(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, why string) error {
	return syncImportCause(ctx, q, merchantID, psp, FindingImportConflict, "conflict", causeLiveRead, why)
}

// refreshImportCauses recounts the merchant's open import causes.
func refreshImportCauses(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) error {
	open, err := q.ListOpenImportCauses(ctx, merchantID)
	if err != nil {
		return err
	}
	for _, f := range open {
		if f.PspID == nil {
			continue
		}
		var e struct {
			State  string `json:"state"`
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(f.Evidence, &e); err != nil {
			return err
		}
		if err := syncImportCause(ctx, q, merchantID, *f.PspID, f.FindingType, e.State, f.SubjectKey, e.Reason); err != nil {
			return err
		}
	}
	return nil
}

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
			if _, err := q.ResolveFindingCause(ctx, gen.ResolveFindingCauseParams{MerchantID: merchantID, FindingType: FindingImportAwaitingReads, SubjectKey: subject}); err != nil {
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
	return refreshImportCauses(ctx, q, merchantID)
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

