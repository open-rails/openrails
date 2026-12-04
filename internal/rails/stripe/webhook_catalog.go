package stripe

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/webhooks"
)

// markCatalogObjectDirty parses only the object's id and queues its read.
// Nothing is written to Stripe; an unavailable enqueuer is retryable.
func (s *StripeWebhookService) markCatalogObjectDirty(ctx context.Context, eventType, kind string, obj json.RawMessage) error {
	var data struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(obj, &data); err != nil {
		return fmt.Errorf("parse %s event: %w", kind, err)
	}
	ref := strings.TrimSpace(data.ID)
	if ref == "" {
		s.Log.InfoContext(ctx, "stripe catalog event without an object id; nothing to observe", "event_type", eventType)
		return nil
	}
	if s.ObserveEnqueuer == nil {
		return fmt.Errorf("observe %s %s: enqueuer unavailable", kind, ref)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	pspID, err := db.RequirePSPID(ctx)
	if err != nil {
		return err
	}
	return s.ObserveEnqueuer.EnqueueProviderObjectObserve(ctx, webhooks.ObserveRequest{MerchantID: mid.UUID(), PSPID: pspID, Kind: kind, Ref: ref, EventType: eventType})
}
