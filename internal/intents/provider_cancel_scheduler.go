package intents

import (
	"github.com/open-rails/openrails/internal/merchant"

	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// ProviderCancelScheduler implements subscriptions.ProviderCancelScheduler on
// the intent log: every provider-owned schedule OpenRails ends locally is
// stopped by a durable intent enqueued in the same transaction (the NMI
// deferred delete, the CCBill DataLink cancel, the Stripe cancel), idempotent
// per subscription. The DeletionScheduledAt marker, set here and cleared only
// by the intent's verified stop, holds the customer's slot while the provider
// may still bill.
//
// origin distinguishes who asked: user-origin intents execute under a
// limited write posture; system-origin intents (dunning exhaustion,
// unknown-resolution) require full (see GateExecution). Queuing is
// unconditional; the posture gates execution only.
type ProviderCancelScheduler struct {
	db     *db.DB
	store  *Store
	origin Origin
	reason string
	// chargeback marks the NMI deletes it queues (NMIDeletePayload.Chargeback).
	chargeback string
}

// NewProviderCancelScheduler builds the scheduler.
func NewProviderCancelScheduler(d *db.DB, origin Origin, reason string) *ProviderCancelScheduler {
	return &ProviderCancelScheduler{db: d, store: NewStore(d), origin: origin, reason: reason}
}

// ForChargeback is s for the stops a provider's notice of chargeback dispute
// (dsp_…) requires: its NMI deletes run whatever the merchant's arming.
func (s *ProviderCancelScheduler) ForChargeback(dispute string) *ProviderCancelScheduler {
	c := *s
	c.chargeback = dispute
	return &c
}

// WithTx rebinds the scheduler onto the caller's transaction: the intent
// enqueue and the caller's subscription update commit or roll back together.
func (s *ProviderCancelScheduler) WithTx(tx pgx.Tx) subscriptions.ProviderCancelScheduler {
	if s == nil {
		return s
	}
	txdb := s.db.NewWithPgxTx(tx)
	return &ProviderCancelScheduler{db: txdb, store: s.store.withTxDB(txdb), origin: s.origin, reason: s.reason, chargeback: s.chargeback}
}

// ScheduleProviderCancel queues the cancel of sub's provider schedule, if a
// provider bills it, and stamps the marker on sub and on its stored row once
// canceled there. An NMI delete is due at sub.DeletionScheduledAt (the
// caller's undo or cooling-off window), else now; Stripe and CCBill cancels
// are due now.
func (s *ProviderCancelScheduler) ScheduleProviderCancel(ctx context.Context, sub *models.Subscription, now time.Time) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("intent ledger unavailable for provider cancel scheduling")
	}
	if _, ok := ProviderCancelType(sub); !ok {
		return nil
	}
	at := now
	if sub.DeletionScheduledAt != nil {
		at = *sub.DeletionScheduledAt
	}
	sub.DeletionScheduledAt = &at
	if _, err := subscriptionlog.Write(ctx, s.db.Gen(ctx), sub.MerchantID, []uuid.UUID{sub.ID}, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.MarkProviderStopPending(ctx, gen.MarkProviderStopPendingParams{ID: sub.ID, MerchantID: sub.MerchantID, At: at})
	}); err != nil {
		return fmt.Errorf("hold slot for provider stop: %w", err)
	}
	switch {
	case rails.RemoteDeleteOnTerminalCancel(sub.Rail):
		return s.ScheduleNMIDelete(ctx, sub.CustomerID.String(), sub.ID, at)
	case sub.Rail == models.RailCCBill:
		return s.enqueue(ctx, sub, TypeProviderCancel, CCBillCancelIdempotencyKey(sub.ID),
			CCBillCancelPayload{UserID: sub.CustomerID.String(), RailSubscriptionID: sub.RailSubscriptionID}, now)
	default:
		// A resume that never reached Stripe is undone before it is sent.
		if _, err := s.store.SupersedeBySubject(ctx, TypeStripeResumeSubscription, sub.ID, "a later cancel undoes it"); err != nil {
			return err
		}
		return s.enqueue(ctx, sub, TypeProviderCancel, StripeCancelIdempotencyKey(sub.ID, sub.CanceledAt),
			StripeCancelPayload{RailSubscriptionID: sub.RailSubscriptionID}, now)
	}
}

// StageProviderCancel enqueues the concrete TypeProviderCancel action into
// billing.actions WITHOUT mutating billing.subscriptions.deletion_scheduled_at
// or superseding other actions — safe under ReadOnly and BookArmed=false.
func (s *ProviderCancelScheduler) StageProviderCancel(ctx context.Context, sub *models.Subscription, now time.Time) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("intent ledger unavailable for staging provider cancel")
	}
	if _, ok := ProviderCancelType(sub); !ok {
		return nil
	}
	switch {
	case rails.RemoteDeleteOnTerminalCancel(sub.Rail):
		return s.ScheduleNMIDelete(ctx, sub.CustomerID.String(), sub.ID, now)
	case sub.Rail == models.RailCCBill:
		return s.enqueue(ctx, sub, TypeProviderCancel, CCBillCancelIdempotencyKey(sub.ID),
			CCBillCancelPayload{UserID: sub.CustomerID.String(), RailSubscriptionID: sub.RailSubscriptionID}, now)
	default:
		return s.enqueue(ctx, sub, TypeProviderCancel, StripeCancelIdempotencyKey(sub.ID, sub.CanceledAt),
			StripeCancelPayload{RailSubscriptionID: sub.RailSubscriptionID}, now)
	}
}

// ProviderCancelType is the intent ScheduleProviderCancel queues to stop
// sub's provider schedule (TypeProviderCancel); ok is false when no provider
// schedule bills it.
func ProviderCancelType(sub *models.Subscription) (string, bool) {
	if sub == nil || strings.TrimSpace(sub.RailSubscriptionID) == "" {
		return "", false
	}
	if rails.RemoteDeleteOnTerminalCancel(sub.Rail) || sub.Rail == models.RailCCBill || StripeOwned(sub) {
		return TypeProviderCancel, true
	}
	return "", false
}

// ProviderCancelKey is the idempotency key ScheduleProviderCancel queues
// sub's provider cancel under in ctx; false when no provider schedule bills
// it.
func ProviderCancelKey(ctx context.Context, sub *models.Subscription) (string, bool) {
	if _, ok := ProviderCancelType(sub); !ok {
		return "", false
	}
	switch {
	case rails.RemoteDeleteOnTerminalCancel(sub.Rail):
		return cancelActionKey(ctx, NMIDeleteIdempotencyKey(sub.ID, sub.PspID, sub.RailSubscriptionID)), true
	case sub.Rail == models.RailCCBill:
		return cancelActionKey(ctx, CCBillCancelIdempotencyKey(sub.ID)), true
	default:
		return cancelActionKey(ctx, StripeCancelIdempotencyKey(sub.ID, sub.CanceledAt)), true
	}
}

// UnlinkedProviderCancelKey is the idempotency key for stopping an unlinked
// provider schedule (no local billing.subscriptions row).
func UnlinkedProviderCancelKey(ctx context.Context, pspID uuid.UUID, rail models.Rail, railSubscriptionID string) string {
	base := fmt.Sprintf("unlinked_provider_cancel:%s:%s:%s", rail, pspID, strings.TrimSpace(railSubscriptionID))
	return cancelActionKey(ctx, base)
}

// ScheduleUnlinkedProviderCancel enqueues a provider_cancel intent for a live
// provider schedule that has no local billing.subscriptions row.
func (s *ProviderCancelScheduler) ScheduleUnlinkedProviderCancel(ctx context.Context, pspID uuid.UUID, rail models.Rail, railSubscriptionID string, now time.Time) (uuid.UUID, error) {
	if s == nil || s.db == nil {
		return uuid.Nil, fmt.Errorf("intent ledger unavailable for unlinked provider cancel")
	}
	railSubscriptionID = strings.TrimSpace(railSubscriptionID)
	if pspID == uuid.Nil || railSubscriptionID == "" {
		return uuid.Nil, fmt.Errorf("unlinked provider cancel requires psp_id and rail_subscription_id")
	}
	scope, err := merchant.Require(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	var payload any
	switch rail {
	case models.RailNMI:
		payload = NMIDeletePayload{RailSubscriptionID: railSubscriptionID}
	case models.RailStripe:
		payload = StripeCancelPayload{RailSubscriptionID: railSubscriptionID}
	case models.RailCCBill:
		payload = CCBillCancelPayload{RailSubscriptionID: railSubscriptionID}
	default:
		return uuid.Nil, fmt.Errorf("rail %q does not support provider schedule cancellation", rail)
	}
	row, err := s.store.Enqueue(ctx, EnqueueParams{
		MerchantID:     scope.UUID(),
		Provider:       strings.ToLower(string(rail)),
		IntentType:     TypeProviderCancel,
		PspID:          pspID,
		Payload:        payload,
		IdempotencyKey: UnlinkedProviderCancelKey(ctx, pspID, rail, railSubscriptionID),
		NextAttemptAt:  now.UTC(),
		Origin:         s.origin,
		OriginReason:   s.reason,
	})
	if err != nil {
		return uuid.Nil, err
	}
	return row.ID, nil
}

// enqueue writes one remote-cancel intent, addressed to the PSP account that
// holds the subscription.
func (s *ProviderCancelScheduler) enqueue(ctx context.Context, sub *models.Subscription, intentType, key string, payload any, due time.Time) error {
	scope, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	var custID *uuid.UUID
	if sub.CustomerID != uuid.Nil {
		id := sub.CustomerID
		custID = &id
	}
	_, err = s.store.Enqueue(ctx, EnqueueParams{
		MerchantID:      scope.UUID(),
		Provider:        strings.ToLower(string(sub.Rail)),
		IntentType:      intentType,
		SubscriptionID:  &sub.ID,
		CustomerID:      custID,
		PaymentMethodID: sub.PaymentMethodID,
		PspID:           sub.PspID,
		Payload:         payload,
		IdempotencyKey:  cancelActionKey(ctx, key),
		NextAttemptAt:   due.UTC(),
		Origin:          s.origin,
		OriginReason:    s.reason,
	})
	return err
}

// ScheduleNMIDelete enqueues the deferred delete intent, due at runAt.
// Idempotent per subscription (intents idempotency_key): repeated cancels of
// the same subscription refresh the pending intent instead of stacking
// duplicates; a re-cancel after a resume revives the superseded intent.
func (s *ProviderCancelScheduler) ScheduleNMIDelete(ctx context.Context, userID string, subscriptionID uuid.UUID, runAt time.Time) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("intent ledger unavailable for deferred delete scheduling")
	}
	// The subscription row carries the merchant, provider and PSP the intent
	// must execute against: the gateway account that holds the schedule, never
	// a sibling account.
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return scopeErr
	}
	sub, err := s.db.Gen(ctx).GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: scopeMerchantID.UUID(), ID: subscriptionID})
	if err != nil {
		return fmt.Errorf("load subscription for deferred delete intent: %w", err)
	}
	custID := sub.CustomerID
	_, err = s.store.Enqueue(ctx, EnqueueParams{
		MerchantID:      sub.MerchantID,
		Provider:        strings.ToLower(sub.Rail),
		IntentType:      TypeProviderCancel,
		SubscriptionID:  &subscriptionID,
		CustomerID:      &custID,
		PaymentMethodID: sub.PaymentMethodID,
		PspID:           sub.PspID,
		Payload: NMIDeletePayload{
			UserID:             userID,
			RailSubscriptionID: models.DerefStr(sub.RailSubscriptionID),
			Chargeback:         s.chargeback,
		},
		IdempotencyKey: cancelActionKey(ctx, NMIDeleteIdempotencyKey(subscriptionID, sub.PspID, models.DerefStr(sub.RailSubscriptionID))),
		NextAttemptAt:  runAt.UTC(),
		Origin:         s.origin,
		OriginReason:   s.reason,
	})
	return err
}

// NMIDeleteQueued reports whether sub's NMI delete is queued for its current
// schedule and not withdrawn, whether or not it has run.
func NMIDeleteQueued(ctx context.Context, d *db.DB, sub *models.Subscription) (bool, error) {
	in, err := d.Gen(ctx).GetActionByIdempotencyKey(ctx, gen.GetActionByIdempotencyKeyParams{MerchantID: sub.MerchantID,
		IdempotencyKey: NMIDeleteIdempotencyKey(sub.ID, sub.PspID, sub.RailSubscriptionID)})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read NMI delete of %s: %w", sub.ID, err)
	}
	return in.Status != StatusSuperseded && in.Status != StatusDiscarded && in.Status != StatusExpired, nil
}

// CancelNMIDelete supersedes any live deferred-delete intent for the
// subscription. Advisory only: the intent handler's relevance check re-reads
// the subscription state and supersedes on its own if the cancellation was
// resumed, so a missed supersede here cannot cause an erroneous delete.
func (s *ProviderCancelScheduler) CancelNMIDelete(ctx context.Context, userID string, subscriptionID uuid.UUID) error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, subscriptionID)
		if err != nil {
			return err
		}
		reason := "cancellation undone (resume) for user " + userID
		_, err = d.Gen(ctx).SupersedePendingNMIDelete(ctx, gen.SupersedePendingNMIDeleteParams{MerchantID: sub.MerchantID, IdempotencyKey: NMIDeleteIdempotencyKey(subscriptionID, sub.PspID, sub.RailSubscriptionID), Reason: &reason})
		return err
	})
}

// ReleaseProviderStop clears the slot hold once the provider stop of the
// intent's subscription is verified. It owns only the marker of that exact
// provider target.
func ReleaseProviderStop(ctx context.Context, d *db.DB, intent gen.BillingAction, railSubscriptionID string, now time.Time) error {
	return releaseProviderStop(ctx, d, intent, railSubscriptionID, now)
}

func releaseProviderStop(ctx context.Context, d *db.DB, intent gen.BillingAction, railSubscriptionID string, now time.Time) error {
	if intent.SubscriptionID == nil || intent.PspID == nil || railSubscriptionID == "" {
		return nil
	}
	return clearDeletionMarker(ctx, d.Gen(ctx), gen.ClearSubscriptionDeletionMarkerParams{MerchantID: intent.MerchantID, ID: *intent.SubscriptionID, PspID: *intent.PspID, RailSubscriptionID: railSubscriptionID, Now: now})
}

// clearDeletionMarker clears a verified provider stop's marker.
// ClearDeletionMarker clears a subscription's deletion_scheduled_at marker.
func ClearDeletionMarker(ctx context.Context, q *gen.Queries, p gen.ClearSubscriptionDeletionMarkerParams) error {
	return clearDeletionMarker(ctx, q, p)
}

func clearDeletionMarker(ctx context.Context, q *gen.Queries, p gen.ClearSubscriptionDeletionMarkerParams) error {
	_, err := subscriptionlog.Write(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.ClearSubscriptionDeletionMarker(ctx, p)
	})
	return err
}

// A later cancel after resume is a distinct admitted command. Its provider
// operation must not revive a row owned by the old command.
func cancelActionKey(ctx context.Context, key string) string {
	if action, ok := destructive.ActionFromContext(ctx); ok {
		return key + ":action:" + action.ID.String()
	}
	return key
}
