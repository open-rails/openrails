package stripe

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/stripemock"
)

func TestStripeBatchVerifyPaymentIntentsAndRefunds(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	name := strings.ReplaceAll(uuid.NewString(), "-", "")
	key := "sk_test_acct_" + name
	acct := "acct_" + name
	mock := stripemock.NewUnstarted(stripemock.Options{Clock: func() time.Time { return now }})
	cus1 := mock.AddCustomer("cus1@example.com", "cus1", nil)
	pm1 := mock.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	cus2 := mock.AddCustomer("cus2@example.com", "cus2", nil)
	pm2 := mock.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})

	mid := uuid.New()
	psp := uuid.New()
	op1, op2, op3 := uuid.New(), uuid.New(), uuid.New()
	custID1, custID2, custID3 := uuid.New(), uuid.New(), uuid.New()

	factory := stripeapi.NewWiredFactory(mock, controls.Fixed(controls.Full))
	factory.RegisterPosture("batch/"+name, mid, psp, acct, key)
	t.Cleanup(func() { factory.DropPosture("batch/" + name) })
	svc := NewAccountStripeService(mid, psp, acct, key)
	svc.StripeClients = factory

	mkParams := func(opID, custID uuid.UUID, cusRef, pmRef string) StripeEnginePaymentParams {
		return StripeEnginePaymentParams{
			OperationID: opID,
			MerchantID:  mid,
			PSPID:       psp,
			CustomerID:  custID,
			AmountMinor: 1000,
			Currency:    "USD",
			OneTime:     true,
			Instrument: rails.EngineInstrument{
				PSPID:           psp,
				Custodian:       models.CustodianStripe,
				CustodianID:     uuid.New(),
				RailCustomerRef: cusRef,
				RailMethodRef:   pmRef,
			},
		}
	}

	p1 := mkParams(op1, custID1, cus1, pm1)
	p2 := mkParams(op2, custID2, cus2, pm2)
	p3 := mkParams(op3, custID3, cus1, pm1)

	mctx := merchant.WithID(t.Context(), billing.MerchantID(mid))
	res1, err := svc.CreateEnginePayment(mctx, p1)
	require.NoError(t, err)
	require.Equal(t, StripeEngineSucceeded, res1.State)
	res2, err := svc.CreateEnginePayment(mctx, p2)
	require.NoError(t, err)
	require.Equal(t, StripeEngineSucceeded, res2.State)

	// Count GET /v1/payment_intents and GET /v1/charges calls during batch prefetch + 3 reads.
	piListCalls, piGetCalls, chargeGetCalls := 0, 0, 0
	mock.Intercept(func(r *http.Request) bool {
		return r.Method == http.MethodGet && (r.URL.Path == "/v1/payment_intents" ||
			strings.HasPrefix(r.URL.Path, "/v1/payment_intents/") ||
			strings.HasPrefix(r.URL.Path, "/v1/charges/"))
	}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
		switch {
		case r.URL.Path == "/v1/payment_intents":
			piListCalls++
		case strings.HasPrefix(r.URL.Path, "/v1/charges/"):
			chargeGetCalls++
		default:
			piGetCalls++
		}
		return serve(), nil
	})

	batch := &verifyBatch{MerchantID: mid, PSPID: psp}
	items := []rails.UnknownBatchItem{
		{ID: op1, IntentType: "card_sale", Submitted: true, AllowEmptyFromBatch: true, Since: now.Add(-time.Minute)},
		{ID: op2, IntentType: "card_sale", Submitted: true, AllowEmptyFromBatch: true, Since: now.Add(-time.Minute)},
		{ID: op3, IntentType: "card_sale", Submitted: true, AllowEmptyFromBatch: true, Since: now.Add(-time.Minute)},
	}
	prefetchStripePaymentIntents(mctx, svc, items, batch)
	require.NoError(t, batch.PIErr)
	require.Equal(t, 1, piListCalls, "all 3 unknown PIs must prefetch in one list call")

	bctx := withVerifyBatch(mctx, batch)
	got1, found1, err := svc.ReadEnginePayment(bctx, p1, "")
	require.NoError(t, err)
	require.True(t, found1)
	require.Equal(t, StripeEngineSucceeded, got1.State)
	require.Equal(t, res1.PaymentIntentID, got1.PaymentIntentID)

	got2, found2, err := svc.ReadEnginePayment(bctx, p2, res2.PaymentIntentID)
	require.NoError(t, err)
	require.True(t, found2)
	require.Equal(t, StripeEngineSucceeded, got2.State)
	require.Equal(t, res2.PaymentIntentID, got2.PaymentIntentID)

	_, found3, err := svc.ReadEnginePayment(bctx, p3, "")
	require.NoError(t, err)
	require.False(t, found3)

	require.Equal(t, 1, piListCalls, "no per-operation PI list calls")
	require.Equal(t, 0, piGetCalls, "no per-operation PI GET calls")
	require.Equal(t, 0, chargeGetCalls, "expanded latest_charge avoids per-operation Charge GET calls")

	// Now verify refund batching: 2 refunds resolved in 1 GET /v1/refunds call.
	mock.ClearIntercepts()
	_, err = svc.stripePostForm(mctx, "/v1/refunds", url.Values{
		"charge": {res1.Receipt.ChargeID},
		"amount": {"500"},
		"metadata[" + StripeRefundMetadataKey + "]": {"ref-key-1"},
	}, "ref-key-1")
	require.NoError(t, err)
	_, err = svc.stripePostForm(mctx, "/v1/refunds", url.Values{
		"charge": {res2.Receipt.ChargeID},
		"amount": {"500"},
		"metadata[" + StripeRefundMetadataKey + "]": {"ref-key-2"},
	}, "ref-key-2")
	require.NoError(t, err)

	refundListCalls := 0
	mock.Intercept(func(r *http.Request) bool {
		return r.Method == http.MethodGet && r.URL.Path == "/v1/refunds"
	}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
		refundListCalls++
		return serve(), nil
	})

	refBatch := &verifyBatch{MerchantID: mid, PSPID: psp}
	refItems := []rails.UnknownBatchItem{
		{ID: uuid.New(), IntentType: "refund", IdempotencyKey: "ref-key-1", Submitted: true, AllowEmptyFromBatch: true, Since: now.Add(-time.Minute)},
		{ID: uuid.New(), IntentType: "refund", IdempotencyKey: "ref-key-2", Submitted: true, AllowEmptyFromBatch: true, Since: now.Add(-time.Minute)},
		{ID: uuid.New(), IntentType: "refund", IdempotencyKey: "ref-key-missing", Submitted: true, AllowEmptyFromBatch: true, Since: now.Add(-time.Minute)},
	}
	prefetchStripeRefunds(mctx, svc, refItems, refBatch)
	require.NoError(t, refBatch.RefundErr)
	require.Equal(t, 1, refundListCalls, "all 3 unknown refunds must prefetch in one list call")

	rctx := withVerifyBatch(db.WithPSPID(mctx, psp), refBatch)
	refundSvc := &StripeRefundService{StripeClients: factory}

	re1, ok1, err := refundSvc.FindRefundByIdempotencyKey(rctx, res1.Receipt.ChargeID, "ref-key-1")
	require.NoError(t, err)
	require.True(t, ok1)
	require.Equal(t, int64(500), re1.Amount)

	re2, ok2, err := refundSvc.FindRefundByIdempotencyKey(rctx, res2.Receipt.ChargeID, "ref-key-2")
	require.NoError(t, err)
	require.True(t, ok2)
	require.Equal(t, int64(500), re2.Amount)

	_, okMissing, err := refundSvc.FindRefundByIdempotencyKey(rctx, res1.Receipt.ChargeID, "ref-key-missing")
	require.NoError(t, err)
	require.False(t, okMissing)

	require.Equal(t, 1, refundListCalls, "zero per-operation refund list calls")
}
