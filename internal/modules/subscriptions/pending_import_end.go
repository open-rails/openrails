package subscriptions

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// pendingImportEnd is what a book recorded of a subscription's end while its
// provider held it live (import_records.pending_end).
type pendingImportEnd struct {
	CancelType     string     `json:"cancel_type"`
	CancelFeedback string     `json:"cancel_feedback"`
	CanceledAt     *time.Time `json:"canceled_at"`
}

// applyBookPendingEnd applies to s the end a book left pending on it, which
// its provider is ending in the caller's write, which spends it once written
// (a write that fails keeps it). It reports whether one applied: the book's
// reason, feedback and decision date where the end states no reason, else
// only the feedback and date it lacks (the note a provider-confirmed end
// leaves is no feedback). A chargeback keeps all its own.
func applyBookPendingEnd(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, s *models.Subscription) (bool, error) {
	ends, err := q.ListPendingImportEnds(ctx, gen.ListPendingImportEndsParams{MerchantID: merchantID, SubscriptionID: s.ID})
	if err != nil {
		return false, fmt.Errorf("pending import end of %s: %w", s.ID, err)
	}
	if len(ends) == 0 || (s.CancelType != nil && *s.CancelType == models.CancelTypeChargeback) {
		return len(ends) > 0, nil
	}
	unstated := s.CancelType == nil || !s.CancelType.Reasoned()
	for _, raw := range ends {
		var e pendingImportEnd
		if err := json.Unmarshal(raw, &e); err != nil {
			return false, fmt.Errorf("pending import end of %s: %w", s.ID, err)
		}
		feedback := e.CancelFeedback
		switch {
		case unstated:
			if kind := models.CancelType(e.CancelType); kind != "" && kind != models.CancelTypeUnknown {
				s.CancelType = &kind
			}
			if feedback != "" {
				s.CancelFeedback = &feedback
			}
		case feedback != "" && (s.CancelFeedback == nil || strings.HasPrefix(*s.CancelFeedback, models.ProviderConfirmedNote)):
			s.CancelFeedback = &feedback
		}
		if at := e.CanceledAt; at != nil && (unstated || s.CanceledAt == nil) && (s.EndedAt == nil || !at.After(*s.EndedAt)) {
			decided := at.UTC()
			s.CanceledAt = &decided
		}
	}
	return true, nil
}
