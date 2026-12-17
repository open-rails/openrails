package subscriptionlog

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// RecoverStart records a provider-confirmed earlier start date on a subscription.
func RecoverStart(ctx context.Context, q *gen.Queries, by Attribution, p gen.RecoverSubscriptionStartParams) ([]gen.BillingSubscription, error) {
	return writeLockedWithFacts(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.RecoverSubscriptionStart(ctx, p)
	}, emitStartedAtFact)
}

// Materialize inserts a local subscription row for a discovered remote
// provider subscription, idempotently returning no rows if it already exists.
func Materialize(ctx context.Context, q *gen.Queries, by Attribution, p gen.ReconcileMaterializeSubscriptionParams) ([]gen.BillingSubscription, error) {
	return writeLockedWithFacts(ctx, q, p.MerchantID, nil, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.ReconcileMaterializeSubscription(ctx, p)
	}, emitMaterializedOpeningFacts)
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
	return writeLockedWithFacts(ctx, q, p.MerchantID, []uuid.UUID{p.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.RespellSubscription(ctx, p)
	}, emitScheduleBoundFact)
}

// RespellBatch updates a batch of subscriptions on a PSP to the provider's
// canonical rail_subscription_id spelling.
func RespellBatch(ctx context.Context, q *gen.Queries, by Attribution, p gen.RespellPSPSubscriptionsParams) ([]gen.BillingSubscription, error) {
	return writeLockedWithFacts(ctx, q, p.MerchantID, p.Ids, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.RespellPSPSubscriptions(ctx, p)
	}, emitScheduleBoundFact)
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
		if shouldSkipFactDualEmit(ctx) {
			return nil
		}
		readAt := p.Now.UTC()
		payload := map[string]any{
			"read_at": readAt,
		}
		cur, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{
			ID:         p.ID,
			MerchantID: p.MerchantID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("load subscription %s for ccbill signup read fact: %w", p.ID, err)
		}
		if err == nil && cur.StartedAt != nil {
			payload["started_at"] = cur.StartedAt.UTC()
		}
		if err := AppendFact(ctx, q, FactParams{
			MerchantID:     p.MerchantID,
			SubscriptionID: p.ID,
			FactType:       FactProviderReadSettled,
			EffectiveAt:    readAt,
			ObservedAt:     readAt,
			DedupeKey:      "ccbill_signup_read:" + p.ID.String(),
			Source:         "provider",
			Payload:        payload,
		}); err != nil {
			return fmt.Errorf("append ccbill signup provider_read_settled fact for %s: %w", p.ID, err)
		}
		return nil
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
