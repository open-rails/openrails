package subscriptions

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionderive"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// pendingImportEnd is what a book recorded of a subscription's end while its
// provider held it live (import_records.pending_end).
type pendingImportEnd struct {
	EndReason  string     `json:"end_reason"`
	CanceledAt *time.Time `json:"canceled_at"`
}

// claimAndAppendPendingImportEnd spends any pending_end recorded on
// billing.import_records for an ended subscription and appends a reason-only
// import cancel fact when the pending end supplies a missing end reason or
// cancel date, or the end shows the ones it took from the pending end. A
// chargeback keeps all its own while still spending pending_end.
// Returns (true, fact, nil) when a fact was appended and the caller should
// re-derive the subscription.
func claimAndAppendPendingImportEnd(
	ctx context.Context,
	q *gen.Queries,
	merchantID, subscriptionID uuid.UUID,
	status models.SubscriptionStatus,
	curEndReason *models.EndReason,
	curCanceledAt, curEndedAt *time.Time,
	now time.Time,
) (bool, subscriptionderive.Fact, error) {
	if status != models.StatusEnded {
		return false, subscriptionderive.Fact{}, nil
	}
	ends, err := q.ListPendingImportEnds(ctx, gen.ListPendingImportEndsParams{
		MerchantID:     merchantID,
		SubscriptionID: subscriptionID,
	})
	if err != nil {
		return false, subscriptionderive.Fact{}, fmt.Errorf("pending import end of %s: %w", subscriptionID, err)
	}
	if len(ends) == 0 {
		return false, subscriptionderive.Fact{}, nil
	}
	if err := q.DropPendingImportEnd(ctx, gen.DropPendingImportEndParams{
		MerchantID:     merchantID,
		SubscriptionID: subscriptionID,
	}); err != nil {
		return false, subscriptionderive.Fact{}, fmt.Errorf("spend pending import end of %s: %w", subscriptionID, err)
	}
	if curEndReason != nil && *curEndReason == models.EndReasonChargeback {
		return false, subscriptionderive.Fact{}, nil
	}
	unstated := curEndReason == nil || !curEndReason.Reasoned()
	var (
		resolvedReason   models.EndReason
		resolvedCanceled *time.Time
	)
	for _, raw := range ends {
		var e pendingImportEnd
		if err := json.Unmarshal(raw, &e); err != nil {
			return false, subscriptionderive.Fact{}, fmt.Errorf("pending import end of %s: %w", subscriptionID, err)
		}
		// Derivation can take the book's reason and the provider's date.
		reasonFromBook := !unstated && models.EndReason(e.EndReason) == *curEndReason
		dateFromBook := e.CanceledAt != nil && curCanceledAt != nil && e.CanceledAt.Truncate(time.Microsecond).Equal(curCanceledAt.Truncate(time.Microsecond))
		if r := models.EndReason(e.EndReason); (unstated || reasonFromBook) && r != "" && r != models.EndReasonUnknown {
			resolvedReason = r
		}
		if at := e.CanceledAt; at != nil && !at.IsZero() && (curCanceledAt == nil || dateFromBook) && (curEndedAt == nil || !at.UTC().After(curEndedAt.UTC())) {
			decided := at.UTC()
			resolvedCanceled = &decided
		}
	}
	if resolvedReason == "" && resolvedCanceled == nil {
		return false, subscriptionderive.Fact{}, nil
	}
	er := string(resolvedReason)
	if er == "" {
		if curEndReason != nil && *curEndReason != "" {
			er = string(*curEndReason)
		} else {
			er = string(models.EndReasonUnknown)
		}
	}
	factAt, err := monotonicFactTime(ctx, q, merchantID, subscriptionID, now, subscriptionlog.FactCancelRequested)
	if err != nil {
		return false, subscriptionderive.Fact{}, err
	}
	imm := false
	payload := map[string]any{
		"reason":      er,
		"immediate":   imm,
		"reason_only": true,
	}
	if resolvedCanceled != nil {
		payload["canceled_at"] = *resolvedCanceled
	}
	if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
		MerchantID:     merchantID,
		SubscriptionID: subscriptionID,
		FactType:       subscriptionlog.FactCancelRequested,
		EffectiveAt:    factAt,
		ObservedAt:     now.UTC(),
		DedupeKey:      "pending_import_end:" + subscriptionID.String() + ":" + uuidutil.NewV7().String(),
		Source:         "import",
		EndReason:      &er,
		Immediate:      &imm,
		Payload:        payload,
	}); err != nil {
		return false, subscriptionderive.Fact{}, fmt.Errorf("append pending import end fact for %s: %w", subscriptionID, err)
	}
	return true, subscriptionderive.Fact{
		ID:          uuidutil.NewV7(),
		Type:        subscriptionderive.FactCancelRequested,
		EffectiveAt: factAt,
		ObservedAt:  now.UTC(),
		Source:      "import",
		Cancel: &subscriptionderive.CancelRequestPayload{
			Reason:     models.EndReason(er),
			Immediate:  imm,
			CanceledAt: resolvedCanceled,
			ReasonOnly: true,
		},
	}, nil
}
