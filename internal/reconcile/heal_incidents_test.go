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
	expiredCancel := "expired"

	t.Run("genuine terminal cancel within 180d qualifies", func(t *testing.T) {
		sub := gen.BillingSubscription{
			Status: "canceled", CancelType: &userCancel,
			StartedAt: &started, CanceledAt: &validCanceled, EndedAt: &ended,
		}
		at, ok := qualifiesChargeAfterCancel(sub, now.Add(-5*24*time.Hour), now)
		require.True(t, ok)
		require.NotNil(t, at)
		require.True(t, at.Equal(validCanceled))
	})

	t.Run("dirty canceled_at before started_at rejects charge before ended_at", func(t *testing.T) {
		sub := gen.BillingSubscription{
			Status: "canceled", CancelType: &userCancel,
			StartedAt: &started, CanceledAt: &dirtyCanceled, EndedAt: &ended,
		}
		_, ok := qualifiesChargeAfterCancel(sub, now.Add(-15*24*time.Hour), now)
		require.False(t, ok)
	})

	t.Run("dirty canceled_at before started_at accepts charge after ended_at using ended_at", func(t *testing.T) {
		sub := gen.BillingSubscription{
			Status: "canceled", CancelType: &userCancel,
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
			Status: "canceled", CancelType: &userCancel,
			StartedAt: &oldStart, CanceledAt: &oldCancel, EndedAt: &oldCancel,
		}
		_, ok := qualifiesChargeAfterCancel(sub, now.Add(-200*24*time.Hour), now)
		require.False(t, ok)
	})

	t.Run("non-terminal cancel types do not qualify", func(t *testing.T) {
		for _, ct := range []*string{nil, &unknownCancel, &expiredCancel} {
			sub := gen.BillingSubscription{
				Status: "canceled", CancelType: ct,
				StartedAt: &started, CanceledAt: &validCanceled, EndedAt: &ended,
			}
			_, ok := qualifiesChargeAfterCancel(sub, now.Add(-2*24*time.Hour), now)
			require.False(t, ok)
		}
	})

	t.Run("active subscription without cancel_at_period_end does not qualify", func(t *testing.T) {
		sub := gen.BillingSubscription{
			Status: "active", CancelType: &userCancel,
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
		ID: subID, CustomerID: custID, Status: "canceled", CancelType: &userCancel,
		StartedAt: &started, CanceledAt: &dirtyCanceled, EndedAt: &ended,
		RailSubscriptionID: &railSub,
	}
	pay := gen.BillingPayment{
		ID: payID, CustomerID: custID, SubscriptionID: &subID, InvoiceID: &invID,
		Amount: 23_000_000, Currency: "USD", OccurredAt: chargedAt, TransactionID: "txn-99",
	}

	// Sparse legacy evidence with dirty canceled_at and no amount/charged_at/customer_id.
	sparse := map[string]any{
		"subscription_id":     billing.SubscriptionID(subID).String(),
		"payment_id":          billing.PaymentID(payID).String(),
		"canceled_at":         dirtyCanceled.Format(time.RFC3339),
		"schedule_active":     true,
		recommend.EvidenceKey: recommend.RefundChargeRec(billing.PaymentID(payID), 0, billing.RefundChargedAfterCancel).Map(),
	}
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

	rec, ok := recommend.FromEvidence(enriched)
	require.True(t, ok)
	require.Equal(t, recommend.ActionRefundCharge, rec.Action)
	require.Equal(t, billing.PaymentID(payID).String(), rec.Params["refund_payment_id"])

	// Second pass must see no missing fields and do nothing.
	require.False(t, chargeAfterCancelNeedsEnrich(enriched, &action, sub))
}
