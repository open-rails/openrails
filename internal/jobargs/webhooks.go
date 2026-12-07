package jobargs

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

const (
	// KindWebhookDispatch fans out committed host events to a merchant's
	// enabled outbound webhook endpoints.
	KindWebhookDispatch = "openrails.webhook_dispatch"
	// KindWebhookDeliver sends one outbound webhook delivery over HTTP signed
	// with Standard Webhooks headers.
	KindWebhookDeliver = "openrails.webhook_deliver"

	// WebhookDeliverMaxAttempts is the maximum number of delivery attempts for
	// a non-test outbound webhook delivery before it transitions to failed.
	WebhookDeliverMaxAttempts = 8
)

// WebhookDispatchArgs identifies the merchant whose event log has new host
// facts to fan out to enabled webhook endpoints.
type WebhookDispatchArgs struct {
	MerchantID uuid.UUID `json:"merchant_id"`
}

func (WebhookDispatchArgs) Kind() string { return KindWebhookDispatch }

// InsertOpts coalesces concurrent commits into one dispatch job per merchant.
func (WebhookDispatchArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue: Queue,
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: UniqueStates,
		},
	}
}

// QueueWebhookDispatch enqueues one coalesced outbound webhook dispatch job for
// merchantID in the transaction q runs in (which holds the merchant's event log
// stream locked). A process with no River producer queues none.
func QueueWebhookDispatch(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) error {
	_, err := db.InsertRiverJobWith(ctx, q, WebhookDispatchArgs{MerchantID: merchantID}, nil)
	if errors.Is(err, db.ErrNoRiverProducer) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("queue webhook dispatch for %s: %w", merchantID, err)
	}
	return nil
}

// WebhookDeliverArgs identifies one durable webhook delivery row to send.
type WebhookDeliverArgs struct {
	MerchantID uuid.UUID `json:"merchant_id"`
	DeliveryID uuid.UUID `json:"delivery_id"`
}

func (WebhookDeliverArgs) Kind() string { return KindWebhookDeliver }

// InsertOpts ensures at most one active delivery job per delivery row and
// bounds retries at WebhookDeliverMaxAttempts.
func (WebhookDeliverArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       Queue,
		MaxAttempts: WebhookDeliverMaxAttempts,
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: UniqueStates,
		},
	}
}
