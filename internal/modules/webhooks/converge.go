package webhooks

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/railresolve"
)

// For the fetchable rails (Stripe, NMI) a verified webhook is a wake-up signal,
// not a state source: the handler verifies, dedups, identifies the dirty object
// and enqueues a coalesced fetch-and-converge job. All state writes flow
// through fetch → reconcile.Decide → ApplyDecision. CCBill has no read API and
// applies its payload.

// ConvergeRequest identifies one dirty subscription for fetch-and-converge.
type ConvergeRequest struct {
	MerchantID uuid.UUID
	PSPID      uuid.UUID
	// Rail is the canonical rail the event arrived on.
	Rail string
	// SubscriptionReference is the provider subscription id, or (NMI) an
	// order/PO reference that resolves to one — identity only, never state.
	SubscriptionReference string
	// EventType/EventCreated are carried for logging/forensics only; the fetch
	// decides from provider truth, so ordering is structurally irrelevant.
	EventType    string
	EventCreated int64
}

// SubscriptionConvergeEnqueuer schedules the coalesced (debounced, unique per
// subscription) fetch-and-converge job. Implemented by the River producer.
type SubscriptionConvergeEnqueuer interface {
	EnqueueSubscriptionConverge(ctx context.Context, req ConvergeRequest) error
}

// ConvergeEnv supplies the domain services shared by rail
// SubscriptionConverger implementations.
type ConvergeEnv struct {
	DB                           *db.DB
	Clock                        clockwork.Clock
	RailConfigs                  railresolve.Source
	NMIResolver                  railresolve.NMIClientResolver
	PriceService                 *catalog.PriceService
	ProductService               *catalog.ProductService
	SubscriptionRepo             *subscriptions.SubscriptionRepo
	SubscriptionLifecycleService *subscriptions.SubscriptionLifecycleService
	PaymentService               *payments.PaymentService
	MoneyService                 *checkout.MoneyService
	CollectionService            *checkout.CollectionService
	// Adopter optionally adopts a live provider subscription OpenRails does not
	// yet hold (e.g. *pspimport.Importer).
	Adopter any
	Log     *slog.Logger
}

// ObserveRequest names one provider catalog object an event announced.
type ObserveRequest struct {
	MerchantID uuid.UUID
	PSPID      uuid.UUID
	// Kind is product or price.
	Kind      string
	Ref       string
	EventType string
}

// ProviderObjectObserveEnqueuer schedules the coalesced read of one catalog
// object. Implemented by the River producer.
type ProviderObjectObserveEnqueuer interface {
	EnqueueProviderObjectObserve(ctx context.Context, req ObserveRequest) error
}

// MarkSubscriptionDirty is the whole job of a slimmed webhook handler: attach
// the merchant, enqueue the coalesced fetch. An unavailable enqueuer is a
// RETRYABLE failure — the provider redelivers, nothing is lost.
func MarkSubscriptionDirty(ctx context.Context, logger *slog.Logger, enq SubscriptionConvergeEnqueuer, rail, reference, eventType string, eventCreated int64) error {
	reference = strings.TrimSpace(reference)
	if reference == "" {
		return fmt.Errorf("mark subscription dirty: empty subscription reference")
	}
	if enq == nil {
		return fmt.Errorf("mark subscription dirty: converge enqueuer unavailable (rail %s, event %s)", rail, eventType)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return fmt.Errorf("mark subscription dirty: no merchant on context: %w", err)
	}
	pspID, err := db.RequirePSPID(ctx)
	if err != nil {
		return err
	}
	if err := enq.EnqueueSubscriptionConverge(ctx, ConvergeRequest{
		PSPID:                 pspID,
		MerchantID:            mid.UUID(),
		Rail:                  rail,
		SubscriptionReference: reference,
		EventType:             eventType,
		EventCreated:          eventCreated,
	}); err != nil {
		return fmt.Errorf("mark subscription dirty: enqueue converge: %w", err)
	}
	logger.DebugContext(ctx, "webhook marked subscription dirty; fetch-and-converge enqueued", "rail", rail, "subscription_reference", reference, "event_type", eventType)
	return nil
}
