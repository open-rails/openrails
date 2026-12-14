package subscriptionlog

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// StampProviderRead records that a provider read settled the subscription at
// read_at, filling missing evidence-based start/end bounds when needed.
func StampProviderRead(ctx context.Context, q *gen.Queries, by Attribution, p gen.StampProviderReadParams) ([]gen.BillingSubscription, error) {
	by.factKind = "provider_read_settled"
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.StampProviderRead(ctx, p)
	})
}

// RecoverStart records a provider-confirmed earlier start date on a subscription.
func RecoverStart(ctx context.Context, q *gen.Queries, by Attribution, p gen.RecoverSubscriptionStartParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.RecoverSubscriptionStart(ctx, p)
	})
}

// HydratePeriodStart fills a missing current_period_starts_at on a live
// subscription from observed invoice, payment, or cadence evidence.
func HydratePeriodStart(ctx context.Context, q *gen.Queries, by Attribution, p gen.HydrateSubscriptionPeriodStartParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.HydrateSubscriptionPeriodStart(ctx, p)
	})
}

// Materialize inserts a local subscription row for a discovered remote
// provider subscription, idempotently returning no rows if it already exists.
func Materialize(ctx context.Context, q *gen.Queries, by Attribution, p gen.ReconcileMaterializeSubscriptionParams) ([]gen.BillingSubscription, error) {
	by.factKind = "materialize"
	return writeLocked(ctx, q, p.MerchantID, nil, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.ReconcileMaterializeSubscription(ctx, p)
	})
}

// AcceptTerms records the accepted provider billing terms snapshot on a
// subscription.
//
// Non-lifecycle metadata write: AcceptTerms updates terms_* columns and inserts
// its own subscription_changes ('terms') row in SQL. It intentionally bypasses
// writeLocked/Changed because accepted billing terms do not alter status,
// active price, MRR, host events, or open renewals.
func AcceptTerms(ctx context.Context, q *gen.Queries, p gen.AcceptSubscriptionTermsParams) error {
	return db.Atomic(ctx, q, func(q *gen.Queries) error {
		if err := q.AcceptSubscriptionTerms(ctx, p); err != nil {
			return err
		}
		if shouldSkipFactDualEmit(ctx) {
			return nil
		}
		eff := p.DueAt.UTC()
		if eff.IsZero() {
			eff = p.Now.UTC()
		}
		priceID := p.PriceID
		if err := AppendFact(ctx, q, FactParams{
			MerchantID:     p.MerchantID,
			SubscriptionID: p.SubscriptionID,
			FactType:       FactProviderTermsObserved,
			EffectiveAt:    eff,
			ObservedAt:     p.Now.UTC(),
			DedupeKey:      fmt.Sprintf("terms:%s:%s", p.Source, eff.Format(time.RFC3339Nano)),
			Source:         "provider",
			PriceID:        &priceID,
			Payload: map[string]any{
				"source":    p.Source,
				"price_id":  p.PriceID,
				"amount":    p.Amount,
				"currency":  p.Currency,
				"hours":     p.CadenceHours,
				"months":    p.CadenceMonths,
				"anchor_at": p.AnchorAt.UTC(),
				"due_at":    p.DueAt.UTC(),
			},
		}); err != nil {
			return fmt.Errorf("append provider_terms_observed fact for %s: %w", p.SubscriptionID, err)
		}
		return nil
	})
}

// Respell updates a single subscription's rail_subscription_id to the
// provider's canonical spelling.
func Respell(ctx context.Context, q *gen.Queries, by Attribution, p gen.RespellSubscriptionParams) ([]gen.BillingSubscription, error) {
	by.factKind = "schedule_bound"
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.RespellSubscription(ctx, p)
	})
}

// RespellBatch updates a batch of subscriptions on a PSP to the provider's
// canonical rail_subscription_id spelling.
func RespellBatch(ctx context.Context, q *gen.Queries, by Attribution, p gen.RespellPSPSubscriptionsParams) ([]gen.BillingSubscription, error) {
	by.factKind = "schedule_bound"
	return writeLocked(ctx, q, p.MerchantID, p.Ids, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.RespellPSPSubscriptions(ctx, p)
	})
}

// MarkStopPending stamps deletion_scheduled_at while a provider stop action is
// pending.
func MarkStopPending(ctx context.Context, q *gen.Queries, by Attribution, p gen.MarkProviderStopPendingParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.MarkProviderStopPending(ctx, p)
	})
}

// ClearDeletionMarker clears deletion_scheduled_at once a provider stop is
// confirmed or released.
func ClearDeletionMarker(ctx context.Context, q *gen.Queries, by Attribution, p gen.ClearSubscriptionDeletionMarkerParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.ClearSubscriptionDeletionMarker(ctx, p)
	})
}

// SetRailState replaces a subscription's rail_state JSONB metadata.
//
// Non-lifecycle metadata write: rail_state holds rail-private bookkeeping
// (such as deferred CCBill DataLink chargebacks) without advancing row_version
// or triggering change-log, MRR, host-event, or renewal side effects.
func SetRailState(ctx context.Context, q *gen.Queries, p gen.SetSubscriptionRailStateParams) error {
	return q.SetSubscriptionRailState(ctx, p)
}

// SetCCBillSubacc records a CCBill subscription's resolved subaccount inside
// rail_state when absent or changed.
//
// Non-lifecycle metadata write: rail_state.client_subacc is rail-routing
// metadata that does not advance row_version or trigger change-log, MRR,
// host-event, or renewal side effects.
func SetCCBillSubacc(ctx context.Context, q *gen.Queries, p gen.SetSubscriptionCCBillSubaccParams) (int64, error) {
	return q.SetSubscriptionCCBillSubacc(ctx, p)
}

// MarkCCBillSignupRead stamps provider_read_at on an already-ended CCBill
// subscription after its authoritative DataLink NEW signup is processed.
//
// Non-lifecycle metadata write: bounds DataLink history backfill on an already
// terminal row without advancing row_version or triggering change-log, MRR,
// host-event, or renewal side effects.
func MarkCCBillSignupRead(ctx context.Context, q *gen.Queries, p gen.MarkCCBillSignupReadParams) error {
	return db.Atomic(ctx, q, func(q *gen.Queries) error {
		if err := q.MarkCCBillSignupRead(ctx, p); err != nil {
			return err
		}
		readAt := p.Now.UTC()
		if err := AppendFact(ctx, q, FactParams{
			MerchantID:     p.MerchantID,
			SubscriptionID: p.ID,
			FactType:       FactProviderReadSettled,
			EffectiveAt:    readAt,
			ObservedAt:     readAt,
			DedupeKey:      "ccbill_signup_read:" + p.ID.String(),
			Source:         "provider",
			Payload: map[string]any{
				"read_at": readAt,
			},
		}); err != nil {
			return fmt.Errorf("append ccbill signup provider_read_settled fact for %s: %w", p.ID, err)
		}
		return nil
	})
}

// RecoverCCBillEndReason assigns a provider-confirmed end_reason (and optional
// canceled_at) to an ended subscription whose end_reason was unknown.
func RecoverCCBillEndReason(ctx context.Context, q *gen.Queries, by Attribution, p gen.RecoverCCBillEndReasonParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.RecoverCCBillEndReason(ctx, p)
	})
}

// TakeoverToEngine transitions an active NMI provider-scheduled subscription
// to engine-owned billing (clearing rail_subscription_id) after its NMI
// recurring schedule has been verified deleted at the provider.
func TakeoverToEngine(ctx context.Context, q *gen.Queries, by Attribution, p gen.TakeoverSubscriptionToEngineParams) ([]gen.BillingSubscription, error) {
	by.factKind = "takeover_completed"
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.TakeoverSubscriptionToEngine(ctx, p)
	})
}

// RecoverCCBillChargebackEndReason upgrades an ended subscription with unknown
// or user end_reason to chargeback when CCBill confirms a chargeback.
func RecoverCCBillChargebackEndReason(ctx context.Context, q *gen.Queries, by Attribution, p gen.RecoverCCBillChargebackEndReasonParams) ([]gen.BillingSubscription, error) {
	by.factKind = "recover_chargeback_end_reason"
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.RecoverCCBillChargebackEndReason(ctx, p)
	})
}

// BackdateCanceledAt updates canceled_at to the provider-dated cancel instant
// on an ended or period-end-canceled subscription, incrementing row_version
// and recording any MRR cancel-decision amendment through Changed.
func BackdateCanceledAt(ctx context.Context, q *gen.Queries, by Attribution, p gen.BackdateSubscriptionCanceledAtParams) ([]gen.BillingSubscription, error) {
	return writeLocked(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.BackdateSubscriptionCanceledAt(ctx, p)
	})
}

// SetSolanaState records the verified Solana subscriber wallet and bound plan
// PDA in rail_state on enrollment.
//
// Non-lifecycle metadata write: rail_state holds Solana on-chain pull metadata
// without advancing row_version or triggering change-log, MRR, host-event, or
// renewal side effects.
func SetSolanaState(ctx context.Context, q *gen.Queries, p gen.SetSolanaSubscriptionStateParams) (int64, error) {
	return q.SetSolanaSubscriptionState(ctx, p)
}
