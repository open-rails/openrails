package reconcile

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

func TestQualifiesChargeAfterCancel(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	started := now.Add(-60 * 24 * time.Hour)
	dirtyCanceled := now.Add(-400 * 24 * time.Hour)
	validCanceled := now.Add(-20 * 24 * time.Hour)
	ended := now.Add(-10 * 24 * time.Hour)
	userCancel := "user"
	unknownCancel := "unknown"
	dunningExhausted := "dunning_exhausted"
	unpaidCutoff := "unpaid_cutoff"

	t.Run("genuine terminal cancel within 180d qualifies", func(t *testing.T) {
		sub := gen.BillingSubscription{
			Status: "ended", EndReason: &userCancel,
			StartedAt: &started, CanceledAt: &validCanceled, EndedAt: &ended,
		}
		at, ok := qualifiesChargeAfterCancel(sub, now.Add(-5*24*time.Hour), now)
		require.True(t, ok)
		require.NotNil(t, at)
		require.True(t, at.Equal(validCanceled))
	})

	t.Run("dirty canceled_at before started_at rejects charge before ended_at", func(t *testing.T) {
		sub := gen.BillingSubscription{
			Status: "ended", EndReason: &userCancel,
			StartedAt: &started, CanceledAt: &dirtyCanceled, EndedAt: &ended,
		}
		_, ok := qualifiesChargeAfterCancel(sub, now.Add(-15*24*time.Hour), now)
		require.False(t, ok)
	})

	t.Run("dirty canceled_at before started_at accepts charge after ended_at using ended_at", func(t *testing.T) {
		sub := gen.BillingSubscription{
			Status: "ended", EndReason: &userCancel,
			StartedAt: &started, CanceledAt: &dirtyCanceled, EndedAt: &ended,
		}
		at, ok := qualifiesChargeAfterCancel(sub, now.Add(-2*24*time.Hour), now)
		require.True(t, ok)
		require.NotNil(t, at)
		require.True(t, at.Equal(ended))
	})

	t.Run("charge older than 180d does not qualify", func(t *testing.T) {
		oldStart := now.Add(-260 * 24 * time.Hour)
		oldCancel := now.Add(-220 * 24 * time.Hour)
		sub := gen.BillingSubscription{
			Status: "ended", EndReason: &userCancel,
			StartedAt: &oldStart, CanceledAt: &oldCancel, EndedAt: &oldCancel,
		}
		_, ok := qualifiesChargeAfterCancel(sub, now.Add(-200*24*time.Hour), now)
		require.False(t, ok)
	})

	t.Run("non-terminal end reasons do not qualify", func(t *testing.T) {
		for _, er := range []*string{nil, &unknownCancel, &dunningExhausted, &unpaidCutoff} {
			sub := gen.BillingSubscription{
				Status: "ended", EndReason: er,
				StartedAt: &started, CanceledAt: &validCanceled, EndedAt: &ended,
			}
			_, ok := qualifiesChargeAfterCancel(sub, now.Add(-2*24*time.Hour), now)
			require.False(t, ok)
		}
	})

	t.Run("active subscription without cancel_at_period_end does not qualify", func(t *testing.T) {
		sub := gen.BillingSubscription{
			Status: "active", EndReason: &userCancel,
			StartedAt: &started, CanceledAt: &validCanceled,
		}
		_, ok := qualifiesChargeAfterCancel(sub, now.Add(-2*24*time.Hour), now)
		require.False(t, ok)
	})
}

func TestChargeAfterCancelEnrichmentIdempotent(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	started := now.Add(-60 * 24 * time.Hour)
	dirtyCanceled := now.Add(-400 * 24 * time.Hour)
	ended := now.Add(-10 * 24 * time.Hour)
	chargedAt := now.Add(-2 * 24 * time.Hour)
	userCancel := "user"
	railSub := "nmi-sched-42"

	subID := uuid.New()
	payID := uuid.New()
	invID := uuid.New()
	custID := uuid.New()

	sub := gen.BillingSubscription{
		ID: subID, CustomerID: custID, Status: "ended", EndReason: &userCancel,
		StartedAt: &started, CanceledAt: &dirtyCanceled, EndedAt: &ended,
		RailSubscriptionID: &railSub,
	}
	pay := gen.BillingPayment{
		ID: payID, CustomerID: custID, SubscriptionID: &subID, InvoiceID: &invID,
		Amount: 23_000_000, Currency: "USD", OccurredAt: chargedAt, TransactionID: "txn-99",
	}

	// Sparse legacy evidence with dirty canceled_at and no amount/charged_at/customer_id.
	sparse := map[string]any{
		"subscription_id": billing.SubscriptionID(subID).String(),
		"payment_id":      billing.PaymentID(payID).String(),
		"canceled_at":     dirtyCanceled.Format(time.RFC3339),
		"schedule_active": true,
	}
	recommend.RefundChargeOffer(billing.PaymentID(payID), 0, billing.RefundChargedAfterCancel).Apply(sparse)
	oldAction := "provider charged canceled subscription"
	require.True(t, chargeAfterCancelNeedsEnrich(sparse, &oldAction, sub))

	canceled, ok := qualifiesChargeAfterCancel(sub, chargedAt, now)
	require.True(t, ok)

	raw, action, err := buildChargeAfterCancelEnrichment(sparse, sub, pay, canceled)
	require.NoError(t, err)
	require.Contains(t, action, "23.00 USD")
	require.Contains(t, action, "Provider schedule is still active")

	var enriched map[string]any
	require.NoError(t, json.Unmarshal(raw, &enriched))
	require.Equal(t, billing.CustomerID(custID).String(), enriched["customer_id"])
	require.Equal(t, "23000000", enriched["amount"])
	require.Equal(t, "USD", enriched["currency"])
	require.Equal(t, chargedAt.Format(time.RFC3339), enriched["charged_at"])
	require.Equal(t, ended.Format(time.RFC3339), enriched["ended_at"])
	require.Equal(t, railSub, enriched["rail_subscription_id"])
	require.Equal(t, "txn-99", enriched["transaction_id"])
	require.Equal(t, true, enriched["schedule_active"])
	require.NotContains(t, enriched, "canceled_at", "dirty pre-start canceled_at must be stripped")

	offers, ok := recommend.FromEvidence(enriched)
	require.True(t, ok)
	require.Equal(t, recommend.ActionRefundCharge, offers.RecommendedAction)
	params, ok := offers.Params(recommend.ActionRefundCharge)
	require.True(t, ok)
	require.Equal(t, billing.PaymentID(payID).String(), params["refund_payment_id"])
	require.Contains(t, enriched, "blast_radius")

	// Second pass must see no missing fields and do nothing.
	require.False(t, chargeAfterCancelNeedsEnrich(enriched, &action, sub))
}
