package subscriptions

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/stripemock"
)

func enginePayment(merchant, psp uuid.UUID) StripeEnginePaymentParams {
	return StripeEnginePaymentParams{OneTime: true, MerchantID: merchant, PSPID: psp, CustomerID: uuid.New(), OperationID: uuid.New(),
		Instrument: payments.FrozenInstrument{PSPID: psp, Custodian: models.CustodianStripe, CustodianID: uuid.New(), RailCustomerRef: "cus_engine", RailMethodRef: "pm_engine"}, AmountMinor: 1000, Currency: "USD"}
}

// A payment the posture gate refuses sent nothing, so it is not dispatched:
// receipt recovery has no PaymentIntent to look for.
func TestADisarmedEnginePaymentIsNotDispatched(t *testing.T) {
	stripe := stripemock.NewUnstarted(stripemock.Options{})
	merchant, psp := uuid.New(), uuid.New()
	key := "sk_test_acct_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	service := NewAccountStripeService(merchant, psp, "acct_engine", key)
	service.StripeClients = stripeapi.NewWiredFactory(stripe, controls.Fixed(controls.Full))
	_, err := service.CreateEnginePayment(t.Context(), enginePayment(merchant, psp))
	require.ErrorIs(t, err, charge.ErrNotDispatched)
	require.Empty(t, stripe.Submitted("/v1/payment_intents"))
}

// A payment Stripe refuses with 401, its key revoked, did nothing: it is not
// dispatched, and parks until the key is fixed rather than going to receipt
// recovery.
func TestAnEnginePaymentWithARevokedKeyIsNotDispatched(t *testing.T) {
	stripe := stripemock.NewUnstarted(stripemock.Options{})
	mid, psp := uuid.New(), uuid.New()
	ctx := merchant.WithID(t.Context(), billing.MerchantID(mid))
	name := strings.ReplaceAll(uuid.NewString(), "-", "")
	key := "sk_test_acct_" + name
	service := NewAccountStripeService(mid, psp, "acct_"+name, key)
	service.StripeClients = stripeapi.NewWiredFactory(stripe, controls.Fixed(controls.Full))
	service.StripeClients.RegisterPosture("engine/"+name, mid, psp, "acct_"+name, key)
	stripe.Intercept(func(r *http.Request) bool { return r.URL.Path == "/v1/payment_intents" }, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{}, Request: r, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"Invalid API Key provided"}}`))}, nil
	})
	_, err := service.CreateEnginePayment(ctx, enginePayment(mid, psp))
	require.ErrorIs(t, err, charge.ErrNotDispatched)
	_, err = service.CreateEnginePayment(ctx, enginePayment(mid, psp))
	require.ErrorIs(t, err, charge.ErrNotDispatched)
	require.Len(t, stripe.Submitted("/v1/payment_intents"), 1, "the revoked key's next payment is not sent")
}
