package checkout

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/rails"
)

type stubHostedAdapter struct {
	rails.StaticRail
	expireSession rails.HostedCheckoutSession
	createCalls   int
	lastCreateReq rails.HostedCheckoutRequest
}

func (s *stubHostedAdapter) CreateHostedCheckout(_ context.Context, _ rails.PSPTarget, req rails.HostedCheckoutRequest) (rails.HostedCheckoutResult, error) {
	s.createCalls++
	s.lastCreateReq = req
	return rails.HostedCheckoutResult{SessionID: "cs_test_recovered", URL: "https://checkout.stripe.test/c/pay/cs_test_recovered"}, nil
}

func (s *stubHostedAdapter) ReadHostedCheckout(context.Context, rails.PSPTarget, string) (rails.HostedCheckoutSession, error) {
	return s.expireSession, nil
}

func (s *stubHostedAdapter) ExpireHostedCheckout(context.Context, rails.PSPTarget, string) (rails.HostedCheckoutSession, error) {
	return s.expireSession, nil
}

func (s *stubHostedAdapter) CreateHostedUpgrade(context.Context, rails.PSPTarget, rails.HostedUpgradeRequest) (string, error) {
	return "", nil
}

func (s *stubHostedAdapter) SaleSubscriptionMetadataKey() string { return "" }

func TestStripeHostedIncompleteDetectsPartialWrite(t *testing.T) {
	missingSession, _ := json.Marshal(map[string]any{"return_url": "https://shop.example/return"})
	missingURL, _ := json.Marshal(map[string]any{"return_url": "https://shop.example/return", "checkout_session_id": "cs_123"})
	complete, _ := json.Marshal(map[string]any{"return_url": "https://shop.example/return", "checkout_session_id": "cs_123", "checkout_url": "https://checkout.stripe.test/c/pay/cs_123"})

	require.True(t, stripeHostedIncomplete(gen.BillingPaymentCollection{
		Rail: string(models.RailStripe), CollectionType: models.CollectionStripeCheckout,
		Status: string(billing.PaymentIntentRequiresAction), RailState: missingSession,
	}))
	require.True(t, stripeHostedIncomplete(gen.BillingPaymentCollection{
		Rail: string(models.RailStripe), CollectionType: models.CollectionStripeCheckout,
		Status: string(billing.PaymentIntentRequiresAction), RailState: missingURL,
	}))
	require.False(t, stripeHostedIncomplete(gen.BillingPaymentCollection{
		Rail: string(models.RailStripe), CollectionType: models.CollectionStripeCheckout,
		Status: string(billing.PaymentIntentRequiresAction), RailState: complete,
	}))
	require.False(t, stripeHostedIncomplete(gen.BillingPaymentCollection{
		Rail: string(models.RailStripe), CollectionType: models.CollectionStripeCheckout,
		Status: "failed_terminal", RailState: missingSession,
	}), "declined attempt must not be treated as incomplete")
	require.False(t, stripeHostedIncomplete(gen.BillingPaymentCollection{
		Rail: string(models.RailCCBill), CollectionType: models.CollectionCCBillFlexForm,
		Status: string(billing.PaymentIntentRequiresAction), RailState: missingSession,
	}))
}

func TestAbandonInvoiceHostedSettlesNoPaymentRequiredSession(t *testing.T) {
	adapter := &stubHostedAdapter{
		StaticRail: rails.StaticRailFor(models.RailStripe),
		expireSession: rails.HostedCheckoutSession{
			ID:            "cs_zero_total",
			Status:        "complete",
			PaymentStatus: "no_payment_required",
			Currency:      "usd",
			AmountTotal:   0,
		},
	}
	reg := rails.NewRegistry(adapter)
	svc := NewCollector(Deps{
		RailsRegistry: reg,
		// Invoices is nil so SettleInvoiceHosted returns "invoice settlement is unavailable",
		// proving abandonInvoiceHosted routed no_payment_required into settlement rather than
		// silently returning nil.
	})
	state, err := json.Marshal(map[string]any{"checkout_session_id": "cs_zero_total"})
	require.NoError(t, err)
	pspID := uuid.New()
	ctx := merchant.WithID(t.Context(), billing.MerchantID(uuid.New()))
	err = svc.abandonInvoiceHosted(ctx, gen.BillingPaymentCollection{
		ID:             uuid.New(),
		Rail:           string(models.RailStripe),
		CollectionType: models.CollectionStripeCheckout,
		PspID:          pspID,
		RailState:      state,
	})
	require.EqualError(t, err, "invoice settlement is unavailable")
}

func TestCreateStripeHostedSessionUsesAttemptIdempotencyKey(t *testing.T) {
	adapter := &stubHostedAdapter{StaticRail: rails.StaticRailFor(models.RailStripe)}
	reg := rails.NewRegistry(adapter)
	svc := NewCollector(Deps{RailsRegistry: reg})

	mid := billing.MerchantID(uuid.New())
	attemptID := uuid.New()
	pspID := uuid.New()
	customerID := uuid.New()
	email := "buyer@example.com"
	ctx := merchant.WithID(t.Context(), mid)

	sess, err := svc.createStripeHostedSession(ctx, mid,
		InvoicePayInput{User: &CustomerIdentity{ID: customerID.String(), Email: &email}},
		payable{id: uuid.New(), customer: customerID, currency: "USD", publicID: "in_test", items: "Pro Plan", total: 9_990_000},
		attemptID, pspID, "https://shop.example/return", "USD", 999)
	require.NoError(t, err)
	require.Equal(t, "cs_test_recovered", sess.ID)
	require.Equal(t, 1, adapter.createCalls)
	require.Equal(t, "order:"+attemptID.String(), adapter.lastCreateReq.IdempotencyKey)
	require.Equal(t, "buyer@example.com", adapter.lastCreateReq.CustomerEmail)
	require.Equal(t, "in_test", adapter.lastCreateReq.OrderID)
}

func TestConfirmInvoiceHostedRoutesDelayedPaymentIntentStatus(t *testing.T) {
	state, err := json.Marshal(map[string]any{"checkout_session_id": "cs_delayed"})
	require.NoError(t, err)
	attempt := gen.BillingPaymentCollection{
		ID:             uuid.New(),
		Rail:           string(models.RailStripe),
		CollectionType: models.CollectionStripeCheckout,
		PspID:          uuid.New(),
		RailState:      state,
	}
	ctx := merchant.WithID(t.Context(), billing.MerchantID(uuid.New()))

	for _, tc := range []struct {
		name        string
		piStatus    string
		wantFailed  bool
		wantErrText string
	}{
		{
			name:        "succeeded routes to settlement",
			piStatus:    "succeeded",
			wantFailed:  false,
			wantErrText: "invoice settlement is unavailable",
		},
		{
			name:        "requires_payment_method closes failed collection",
			piStatus:    "requires_payment_method",
			wantFailed:  true,
			wantErrText: "invoice settlement is unavailable",
		},
		{
			name:        "canceled closes failed collection",
			piStatus:    "canceled",
			wantFailed:  true,
			wantErrText: "invoice settlement is unavailable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := &stubHostedAdapter{
				StaticRail: rails.StaticRailFor(models.RailStripe),
				expireSession: rails.HostedCheckoutSession{
					ID:                  "cs_delayed",
					Status:              "complete",
					PaymentStatus:       "unpaid",
					PaymentIntent:       "pi_delayed",
					PaymentIntentStatus: tc.piStatus,
					Currency:            "usd",
					AmountTotal:         2500,
				},
			}
			svc := NewCollector(Deps{RailsRegistry: rails.NewRegistry(adapter)})
			res, err := svc.confirmInvoiceHosted(ctx, attempt)
			require.Equal(t, tc.wantFailed, res.Failed)
			require.EqualError(t, err, tc.wantErrText)
		})
	}
}
