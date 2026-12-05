package stripe

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/stripemock"
)

type stubRailConfigSource struct {
	psp *config.ResolvedPSP
}

func (s stubRailConfigSource) Armed(context.Context, string) (bool, error) { return true, nil }
func (s stubRailConfigSource) RailConfig(context.Context, string, string) (*config.ResolvedPSP, error) {
	return s.psp, nil
}
func (s stubRailConfigSource) CustodianConfig(context.Context, string, string) (*config.ResolvedCustodian, error) {
	return nil, nil
}

func newTestStripeRail(t *testing.T) (*Rail, *stripemock.Mock, rails.PSPTarget) {
	t.Helper()
	mock := stripemock.NewUnstarted(stripemock.Options{})
	mid, pspID := uuid.New(), uuid.New()
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
	acct := "acct_" + suffix
	key := "sk_test_acct_" + suffix
	clients := stripeapi.NewWiredFactory(mock, controls.Fixed(controls.Full))
	clients.RegisterPosture("hosted/"+suffix, mid, pspID, acct, key)
	r := New(Deps{
		RailConfigsFn: func() railresolve.Source {
			return stubRailConfigSource{psp: &config.ResolvedPSP{
				ID:        pspID,
				Rail:      models.RailStripe,
				AccountID: acct,
				Stripe:    &config.StripeRailConfig{SecretKey: key},
			}}
		},
		StripeClients: clients,
	})
	return r, mock, rails.PSPTarget{MerchantID: billing.MerchantID(mid), ID: pspID, Rail: models.RailStripe}
}

func TestCreateHostedCheckoutSendsAllLinesAndQuantities(t *testing.T) {
	r, mock, target := newTestStripeRail(t)
	ctx := merchant.WithID(t.Context(), target.MerchantID)

	res, err := r.CreateHostedCheckout(ctx, target, rails.HostedCheckoutRequest{
		OperationID:   uuid.New(),
		MerchantID:    target.MerchantID.UUID(),
		UserID:        uuid.NewString(),
		OrderID:       "in_multi_line",
		CustomerRef:   "cus_123",
		CustomerEmail: "fallback@example.com",
		Currency:      "USD",
		SuccessURL:    "https://shop.example/return",
		CancelURL:     "https://shop.example/return",
		Lines: []rails.HostedCheckoutLine{
			{Name: "Seat Pack", UnitAmount: 500, Quantity: 3},
			{Name: "Setup Fee", UnitAmount: 1000, Quantity: 0},
			{Name: "Discounted Addon", UnitAmount: 250, Quantity: -2},
		},
		IdempotencyKey: "order:multi-line",
	})
	require.NoError(t, err)
	require.NotEmpty(t, res.SessionID)
	require.NotEmpty(t, res.URL)

	sent := mock.Submitted("/v1/checkout/sessions")
	require.Len(t, sent, 1)
	form := sent[0].Form
	require.Equal(t, "cus_123", form.Get("customer"))
	require.Empty(t, form.Get("customer_email"), "resolved customer takes precedence over customer_email")

	require.Equal(t, "usd", form.Get("line_items[0][price_data][currency]"))
	require.Equal(t, "500", form.Get("line_items[0][price_data][unit_amount]"))
	require.Equal(t, "Seat Pack", form.Get("line_items[0][price_data][product_data][name]"))
	require.Equal(t, "3", form.Get("line_items[0][quantity]"))

	require.Equal(t, "usd", form.Get("line_items[1][price_data][currency]"))
	require.Equal(t, "1000", form.Get("line_items[1][price_data][unit_amount]"))
	require.Equal(t, "Setup Fee", form.Get("line_items[1][price_data][product_data][name]"))
	require.Equal(t, "1", form.Get("line_items[1][quantity]"))

	require.Equal(t, "usd", form.Get("line_items[2][price_data][currency]"))
	require.Equal(t, "250", form.Get("line_items[2][price_data][unit_amount]"))
	require.Equal(t, "Discounted Addon", form.Get("line_items[2][price_data][product_data][name]"))
	require.Equal(t, "1", form.Get("line_items[2][quantity]"))

	// Invalid subsequent line must be rejected before calling Stripe.
	_, err = r.CreateHostedCheckout(ctx, target, rails.HostedCheckoutRequest{
		OrderID:    "in_bad_second_line",
		Currency:   "USD",
		SuccessURL: "https://shop.example/return",
		Lines: []rails.HostedCheckoutLine{
			{Name: "Valid Line", UnitAmount: 500, Quantity: 1},
			{Name: "   ", UnitAmount: 100, Quantity: 1},
		},
	})
	require.Error(t, err)
	require.Len(t, mock.Submitted("/v1/checkout/sessions"), 1)
}

func TestStripeCheckoutSessionOpEscapesPathID(t *testing.T) {
	r, mock, target := newTestStripeRail(t)

	var seenEscapedPath string
	mock.Intercept(func(req *http.Request) bool {
		seenEscapedPath = req.URL.EscapedPath()
		return true
	}, func(req *http.Request, _ func() *http.Response) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    req,
			Body:       http.NoBody,
		}, nil
	})

	_, _ = r.ReadHostedCheckout(t.Context(), target, "cs_test/../../customers")
	require.Equal(t, "/v1/checkout/sessions/cs_test%2F..%2F..%2Fcustomers", seenEscapedPath)
}

func TestPushPriceMigrationGuardsNilOrZeroPeriodEnd(t *testing.T) {
	r := New(Deps{})
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	zero := time.Time{}

	for _, tc := range []struct {
		name string
		end  *time.Time
	}{
		{"nil current period end", nil},
		{"zero current period end", &zero},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := r.PushPriceMigration(t.Context(), rails.PSPTarget{}, rails.PriceMigrationPushRequest{
				Subscription: &models.Subscription{
					CurrentPeriodStartsAt: &start,
					CurrentPeriodEndsAt:   tc.end,
				},
			})
			var blocked *rails.PriceMigrationBlockedError
			require.True(t, errors.As(err, &blocked), "expected PriceMigrationBlockedError, got %v", err)
			require.Equal(t, "rail_push_failed", blocked.Reason)
			require.Contains(t, blocked.Detail, "current period end")
		})
	}
}
