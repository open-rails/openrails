package intents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/subscriptionderive"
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
	// disputeID names the dispute (dsp_…) that staged held cancels while
	// payment protection waited on controls.
	disputeID string
	// reversibleCancel hints that a staged Stripe cancel will issue
	// cancel_at_period_end=true on a live active subscription.
	reversibleCancel bool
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

// ForDispute binds the triggering dispute onto staged provider_cancel payloads
// so they remain relevant while the dispute is active even before local
// subscription cancellation commits.
func (s *ProviderCancelScheduler) ForDispute(disputeID uuid.UUID) *ProviderCancelScheduler {
	c := *s
	if disputeID != uuid.Nil {
		c.disputeID = billing.DisputeID(disputeID).String()
	}
	return &c
}

// Reversible marks staged Stripe cancels as period-end (cancel_at_period_end)
// when the subscription is live/active.
func (s *ProviderCancelScheduler) Reversible(v bool) *ProviderCancelScheduler {
	c := *s
	c.reversibleCancel = v
	return &c
}

// WithTx rebinds the scheduler onto the caller's transaction: the intent
// enqueue and the caller's subscription update commit or roll back together.
func (s *ProviderCancelScheduler) WithTx(tx pgx.Tx) subscriptions.ProviderCancelScheduler {
	if s == nil {
		return s
	}
	txdb := s.db.NewWithPgxTx(tx)
	return &ProviderCancelScheduler{
		db:               txdb,
		store:            s.store.withTxDB(txdb),
		origin:           s.origin,
		reason:           s.reason,
		chargeback:       s.chargeback,
		disputeID:        s.disputeID,
		reversibleCancel: s.reversibleCancel,
	}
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
	var (
		row gen.BillingAction
		err error
	)
	switch {
	case rails.RemoteDeleteOnTerminalCancel(sub.Rail):
		row, err = s.scheduleNMIDeleteRow(ctx, sub.CustomerID.String(), sub.ID, at)
	case sub.Rail == models.RailCCBill:
		row, err = s.enqueue(ctx, sub, TypeProviderCancel, CCBillCancelIdempotencyKey(sub.ID),
			CCBillCancelPayload{UserID: sub.CustomerID.String(), RailSubscriptionID: sub.RailSubscriptionID, DisputeID: s.disputeID}, now)
	default:
		// A resume that never reached Stripe is undone before it is sent.
		if _, err := s.store.SupersedeBySubject(ctx, TypeStripeResumeSubscription, sub.ID, "a later cancel undoes it"); err != nil {
			return err
		}
		row, err = s.enqueue(ctx, sub, TypeProviderCancel, StripeCancelIdempotencyKey(sub.ID, sub.CanceledAt),
			StripeCancelPayload{RailSubscriptionID: sub.RailSubscriptionID, Reversible: isSubReversibleStripeCancel(sub), DisputeID: s.disputeID}, now)
	}
	if err != nil {
		return err
	}
	results, err := reprojectProviderStop(ctx, s.db, sub.MerchantID, sub.ID, now)
	if err != nil {
		return fmt.Errorf("hold slot for provider stop: %w", err)
	}
	if len(results) > 0 {
		sub.DeletionScheduledAt = results[0].Derived.DeletionScheduledAt
	} else if row.Status == StatusSucceeded {
		sub.DeletionScheduledAt = nil
	} else {
		sub.DeletionScheduledAt = &at
	}
	return nil
}

// isSubReversibleStripeCancel reports whether canceling sub at Stripe is
// expected to set cancel_at_period_end=true rather than an immediate DELETE.
func isSubReversibleStripeCancel(sub *models.Subscription) bool {
	if sub == nil || sub.Rail != models.RailStripe {
		return false
	}
	if sub.CancelAtPeriodEnd && sub.Status == models.StatusActive {
		return true
	}
	return sub.EndReason != nil && *sub.EndReason == models.EndReasonChargeback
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
		_, err := s.enqueue(ctx, sub, TypeProviderCancel, CCBillCancelIdempotencyKey(sub.ID),
			CCBillCancelPayload{UserID: sub.CustomerID.String(), RailSubscriptionID: sub.RailSubscriptionID, DisputeID: s.disputeID}, now)
		return err
	default:
		reversible := s.reversibleCancel && sub.Status == models.StatusActive
		_, err := s.enqueue(ctx, sub, TypeProviderCancel, StripeCancelIdempotencyKey(sub.ID, sub.CanceledAt),
			StripeCancelPayload{RailSubscriptionID: sub.RailSubscriptionID, Reversible: reversible, DisputeID: s.disputeID}, now)
		return err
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
	idempKey := UnlinkedProviderCancelKey(ctx, pspID, rail, railSubscriptionID)
	if existing, reused, err := s.dedupeProviderCancel(ctx, scope.UUID(), pspID, string(rail), railSubscriptionID, idempKey, nil); err != nil {
		return uuid.Nil, err
	} else if reused {
		return existing.ID, nil
	}
	row, err := s.store.Enqueue(ctx, EnqueueParams{
		MerchantID:     scope.UUID(),
		Provider:       strings.ToLower(string(rail)),
		IntentType:     TypeProviderCancel,
		PspID:          pspID,
		Payload:        payload,
		IdempotencyKey: idempKey,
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
func (s *ProviderCancelScheduler) enqueue(ctx context.Context, sub *models.Subscription, intentType, key string, payload any, due time.Time) (gen.BillingAction, error) {
	scope, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingAction{}, err
	}
	idempKey := cancelActionKey(ctx, key)
	if existing, reused, err := s.dedupeProviderCancel(ctx, scope.UUID(), sub.PspID, string(sub.Rail), sub.RailSubscriptionID, idempKey, &sub.ID); err != nil {
		return gen.BillingAction{}, err
	} else if reused {
		return existing, nil
	}
	var custID *uuid.UUID
	if sub.CustomerID != uuid.Nil {
		id := sub.CustomerID
		custID = &id
	}
	return s.store.Enqueue(ctx, EnqueueParams{
		MerchantID:      scope.UUID(),
		Provider:        strings.ToLower(string(sub.Rail)),
		IntentType:      intentType,
		SubscriptionID:  &sub.ID,
		CustomerID:      custID,
		PaymentMethodID: sub.PaymentMethodID,
		PspID:           sub.PspID,
		Payload:         payload,
		IdempotencyKey:  idempKey,
		NextAttemptAt:   due.UTC(),
		Origin:          s.origin,
		OriginReason:    s.reason,
	})
}

// ScheduleNMIDelete enqueues the deferred delete intent, due at runAt.
// Idempotent per subscription (intents idempotency_key): repeated cancels of
// the same subscription refresh the pending intent instead of stacking
// duplicates; a re-cancel after a resume revives the superseded intent.
func (s *ProviderCancelScheduler) ScheduleNMIDelete(ctx context.Context, userID string, subscriptionID uuid.UUID, runAt time.Time) error {
	_, err := s.scheduleNMIDeleteRow(ctx, userID, subscriptionID, runAt)
	return err
}

func (s *ProviderCancelScheduler) scheduleNMIDeleteRow(ctx context.Context, userID string, subscriptionID uuid.UUID, runAt time.Time) (gen.BillingAction, error) {
	if s == nil || s.db == nil {
		return gen.BillingAction{}, fmt.Errorf("intent ledger unavailable for deferred delete scheduling")
	}
	// The subscription row carries the merchant, provider and PSP the intent
	// must execute against: the gateway account that holds the schedule, never
	// a sibling account.
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return gen.BillingAction{}, scopeErr
	}
	sub, err := s.db.Gen(ctx).GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: scopeMerchantID.UUID(), ID: subscriptionID})
	if err != nil {
		return gen.BillingAction{}, fmt.Errorf("load subscription for deferred delete intent: %w", err)
	}
	psid := models.DerefStr(sub.RailSubscriptionID)
	idempKey := cancelActionKey(ctx, NMIDeleteIdempotencyKey(subscriptionID, sub.PspID, psid))
	if existing, reused, err := s.dedupeProviderCancel(ctx, sub.MerchantID, sub.PspID, sub.Rail, psid, idempKey, &subscriptionID); err != nil {
		return gen.BillingAction{}, err
	} else if reused {
		return existing, nil
	}
	custID := sub.CustomerID
	return s.store.Enqueue(ctx, EnqueueParams{
		MerchantID:      sub.MerchantID,
		Provider:        strings.ToLower(sub.Rail),
		IntentType:      TypeProviderCancel,
		SubscriptionID:  &subscriptionID,
		CustomerID:      &custID,
		PaymentMethodID: sub.PaymentMethodID,
		PspID:           sub.PspID,
		Payload: NMIDeletePayload{
			UserID:             userID,
			RailSubscriptionID: psid,
			Chargeback:         s.chargeback,
			DisputeID:          s.disputeID,
		},
		IdempotencyKey: idempKey,
		NextAttemptAt:  runAt.UTC(),
		Origin:         s.origin,
		OriginReason:   s.reason,
	})
}

// dedupeProviderCancel ensures at most one live provider_cancel row exists for
// (merchantID, pspID, rail, railSubscriptionID). If a live row already exists
// with the same idempotencyKey, EnqueueAction handles conflict refresh. If one
// exists under a different key (for example from a prior :action: suffix, an
// unlinked cancel, or a dispute-staged cancel before local canceled_at was
// stamped), an unsubmitted lower-authority pending row is superseded when the
// new request upgrades authority/binding; otherwise the existing row is reused.
func (s *ProviderCancelScheduler) dedupeProviderCancel(
	ctx context.Context,
	merchantID, pspID uuid.UUID,
	rail, railSubscriptionID, idempotencyKey string,
	subID *uuid.UUID,
) (gen.BillingAction, bool, error) {
	rail = strings.ToLower(strings.TrimSpace(rail))
	railSubscriptionID = strings.TrimSpace(railSubscriptionID)
	if rail == "" || railSubscriptionID == "" || pspID == uuid.Nil {
		return gen.BillingAction{}, false, nil
	}
	q := s.db.Gen(ctx)
	after := uuid.Nil
	const pageSize = 200
	for {
		rows, err := q.ListPendingActions(ctx, gen.ListPendingActionsParams{
			MerchantID: merchantID,
			IntentType: ptr(TypeProviderCancel),
			Rail:       &rail,
			AfterID:    after,
			RowLimit:   pageSize,
		})
		if err != nil {
			return gen.BillingAction{}, false, fmt.Errorf("check existing provider cancel: %w", err)
		}
		for _, row := range rows {
			if row.PspID == nil || *row.PspID != pspID {
				continue
			}
			if providerCancelTargetID(row.Payload) != railSubscriptionID {
				continue
			}
			if row.IdempotencyKey == idempotencyKey {
				if s.origin == OriginSystem && row.Origin != string(OriginSystem) {
					return row, true, nil
				}
				// Same key: let EnqueueAction perform standard conflict handling.
				return gen.BillingAction{}, false, nil
			}
			if s.shouldReplacePendingCancel(row, subID) {
				replaced, rerr := s.supersedeDuplicateCancel(ctx, q, merchantID, row)
				if rerr != nil {
					return gen.BillingAction{}, false, rerr
				}
				if replaced {
					continue
				}
			}
			return row, true, nil
		}
		if len(rows) < pageSize {
			break
		}
		after = rows[len(rows)-1].ID
	}
	return gen.BillingAction{}, false, nil
}

func providerCancelTargetID(payload []byte) string {
	var p struct {
		RailSubscriptionID string `json:"rail_subscription_id"`
	}
	if len(payload) == 0 || json.Unmarshal(payload, &p) != nil {
		return ""
	}
	return strings.TrimSpace(p.RailSubscriptionID)
}

func (s *ProviderCancelScheduler) shouldReplacePendingCancel(existing gen.BillingAction, subID *uuid.UUID) bool {
	if existing.Status != StatusPending || existing.Attempts > 0 || existing.SentAttempt != nil {
		return false
	}
	if existing.Origin == string(OriginSystem) && s.origin != OriginSystem {
		return true
	}
	if existing.SubscriptionID == nil && subID != nil {
		return true
	}
	var p struct {
		Chargeback string `json:"chargeback"`
		DisputeID  string `json:"dispute_id"`
	}
	_ = json.Unmarshal(existing.Payload, &p)
	if s.chargeback != "" && p.Chargeback == "" {
		return true
	}
	if p.DisputeID != "" && s.disputeID == "" && subID != nil {
		return true
	}
	return false
}

func (s *ProviderCancelScheduler) supersedeDuplicateCancel(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, existing gen.BillingAction) (bool, error) {
	const reason = "superseded by canonical provider_cancel for the same provider schedule"
	if existing.Origin == string(OriginSystem) {
		n, err := q.SupersedeUnsubmittedSystemAction(ctx, gen.SupersedeUnsubmittedSystemActionParams{
			MerchantID: merchantID,
			ID:         existing.ID,
			Reason:     reason,
		})
		return n > 0, err
	}
	if existing.SubscriptionID != nil {
		n, err := s.store.SupersedeBySubject(ctx, TypeProviderCancel, *existing.SubscriptionID, reason)
		return n > 0, err
	}
	return false, nil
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
	if d == nil || intent.SubscriptionID == nil || intent.PspID == nil || railSubscriptionID == "" {
		return nil
	}
	subID := *intent.SubscriptionID
	pspID := *intent.PspID
	run := func(ctx context.Context, txdb *db.DB) error {
		q := txdb.Gen(ctx)
		cur, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{
			MerchantID: intent.MerchantID,
			ID:         subID,
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if cur.PspID != pspID || !rails.SameSubscription(cur.Rail, models.DerefStr(cur.RailSubscriptionID), railSubscriptionID) || cur.DeletionScheduledAt == nil {
			return nil
		}
		_, err = subscriptionlog.ReprojectInTx(
			ctx,
			txdb,
			intent.MerchantID,
			[]uuid.UUID{subID},
			now.UTC(),
			subscriptionlog.WithSkipActions(),
			subscriptionlog.WithSkipVerification(),
			subscriptionlog.WithInputMutator(func(in *subscriptionderive.Input) {
				in.Controls.PSPStale = false
			}),
		)
		return err
	}
	if d.Pool() == nil {
		return run(ctx, d)
	}
	mctx := merchant.WithID(ctx, billing.MerchantID(intent.MerchantID))
	return d.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		return run(ctx, d.NewWithPgxTx(tx))
	})
}

func reprojectProviderStop(ctx context.Context, d *db.DB, merchantID, subID uuid.UUID, now time.Time) ([]subscriptionlog.ReprojectResult, error) {
	opts := []subscriptionlog.ReprojectOption{
		subscriptionlog.WithSkipActions(),
		subscriptionlog.WithSkipVerification(),
		subscriptionlog.WithInputMutator(func(in *subscriptionderive.Input) {
			in.Controls.PSPStale = false
		}),
	}
	if d.Pool() == nil {
		return subscriptionlog.ReprojectInTx(ctx, d, merchantID, []uuid.UUID{subID}, now.UTC(), opts...)
	}
	return subscriptionlog.Reproject(ctx, d, merchantID, []uuid.UUID{subID}, now.UTC(), opts...)
}

// A later cancel after resume is a distinct admitted command. Its provider
// operation must not revive a row owned by the old command.
func cancelActionKey(ctx context.Context, key string) string {
	if action, ok := destructive.ActionFromContext(ctx); ok {
		return key + ":action:" + action.ID.String()
	}
	return key
}
