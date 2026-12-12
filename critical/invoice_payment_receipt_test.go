//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

func TestInvoicePaymentReceipts(t *testing.T) {
	t.Run("OR-J10-S05/exact-payment-key-cannot-claim-another-attempt", func(t *testing.T) {
		a, provider := newPaymentWorld(t)
		input := saleInput(t, a, provider)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: input.Lines}, openrails.WithIdempotencyKey("receipt-invoice"))
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, invoice.Status)
		require.Equal(t, billing.PaymentIntentRequiresPaymentMethod, invoice.Payment.Status, "an untouched cart has no admitted payment")
		path := "/v1/me/invoices/" + invoice.ID.String() + "/payment-intent"
		collectionPath := func(k string) string { return path + "?idempotency_key=" + k }
		key := map[string]string{"Idempotency-Key": "accepted-payment"}
		status, raw := a.request(t, http.MethodGet, collectionPath("accepted-payment"), a.aliceToken, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		var unknown struct {
			Error billing.ErrorDetails `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &unknown), string(raw))
		require.Equal(t, billing.CodeResourceNotFound, unknown.Error.Code)
		require.Equal(t, "No payment was made with this idempotency key.", unknown.Error.Message)
		declinedKey := map[string]string{"Idempotency-Key": "declined-payment"}
		declinedToken := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4002", Decline: "insufficient_funds"})
		declined := billing.PayParams{Payment: billing.PaymentParams{Token: declinedToken}, ExpectedTotal: decUSD(30_000_000), Reusable: ptr(true)}
		status, raw = a.request(t, http.MethodPost, "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken, declined, declinedKey)
		require.Equal(t, http.StatusPaymentRequired, status, string(raw))
		status, raw = a.request(t, http.MethodGet, collectionPath("declined-payment"), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var declinedReceipt billing.PaymentIntent
		require.NoError(t, json.Unmarshal(raw, &declinedReceipt))
		require.Equal(t, billing.PaymentIntentFailed, declinedReceipt.Status)
		require.Nil(t, declinedReceipt.PaymentID)
		require.Nil(t, declinedReceipt.PaymentMethodID, "an intended method UUID is not evidence of a retained card after decline")
		afterDecline, err := a.alphaRemote.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, afterDecline.Status)
		require.Equal(t, billing.PaymentIntentRequiresPaymentMethod, afterDecline.Payment.Status, "a definitive decline clears the admitted processing state")
		require.NotNil(t, afterDecline.Payment.LastPaymentError)
		require.Empty(t, provider.effects(t))
		token := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
		pay := billing.PayParams{Payment: billing.PaymentParams{Token: token}, ExpectedTotal: decUSD(30_000_000), Reusable: ptr(true)}
		gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
		provider.mu.Lock()
		provider.responseGate = gate
		provider.mu.Unlock()
		defer gate.unblock()
		type answer struct {
			status int
			raw    []byte
			err    error
		}
		finished := make(chan answer, 1)
		go func() {
			status, raw, err := a.do(t.Context(), http.MethodPost, "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken, pay, key)
			finished <- answer{status, raw, err}
		}()
		select {
		case <-gate.arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("payment did not reach the held provider response")
		}
		// Independent public requests must see the committed admission while
		// the provider outcome is still unavailable to the paying handler.
		// A process exit here cannot leave this payment looking like a cart.
		pending, err := a.alphaRemote.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, pending.Status)
		require.Equal(t, billing.PaymentIntentProcessing, pending.Payment.Status)
		require.Nil(t, pending.Payment.PaymentID)
		_, err = invoke[*billing.Invoice](t.Context(), a.alphaRemote, "VoidInvoice", invoice.ID)
		var refusing *billing.StatusError
		require.ErrorAs(t, err, &refusing)
		require.Equal(t, billing.CodeInvoiceNotVoidable, refusing.Code)
		status, raw = a.request(t, http.MethodGet, collectionPath("accepted-payment"), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var pendingReceipt billing.PaymentIntent
		require.NoError(t, json.Unmarshal(raw, &pendingReceipt))
		require.Equal(t, billing.PaymentIntentProcessing, pendingReceipt.Status, "the sale is in flight")
		require.Nil(t, pendingReceipt.PaymentID)
		require.Len(t, provider.effects(t), 1, "the external journal already has the debit whose reply is held")
		gate.unblock()
		paid := <-finished
		require.NoError(t, paid.err)
		status, raw = paid.status, paid.raw
		require.Equal(t, http.StatusOK, status, string(raw))
		var completed billing.Invoice
		require.NoError(t, json.Unmarshal(raw, &completed))
		require.Equal(t, billing.InvoicePaid, completed.Status)
		require.NotNil(t, completed.Payment.PaymentID)
		status, raw = a.request(t, http.MethodPost, "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken, pay, key)
		require.Equal(t, http.StatusOK, status, string(raw))
		var replay billing.Invoice
		require.NoError(t, json.Unmarshal(raw, &replay))
		require.Equal(t, completed.Payment.PaymentID, replay.Payment.PaymentID)
		require.Len(t, provider.effects(t), 1, "replaying the admitted key cannot add a debit")
		status, raw = a.request(t, http.MethodGet, collectionPath("accepted-payment"), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var receipt struct {
			InvoiceID       billing.InvoiceID        `json:"invoice_id"`
			CustomerID      billing.CustomerID       `json:"customer_id"`
			ID              billing.PaymentIntentID  `json:"id"`
			Status          string                   `json:"status"`
			PaymentID       *billing.PaymentID       `json:"payment_id"`
			PaymentMethodID *billing.PaymentMethodID `json:"payment_method_id"`
			PSPID           billing.PSPID            `json:"psp_id"`
			Amount          catalog.Decimal          `json:"amount"`
			Currency        string                   `json:"currency"`
		}
		require.NoError(t, json.Unmarshal(raw, &receipt))
		require.Equal(t, invoice.ID, receipt.InvoiceID)
		require.Equal(t, customer, receipt.CustomerID)
		require.False(t, receipt.ID.IsZero())
		require.Contains(t, string(raw), `"id":"pi_`, "a payment intent is an operation")
		require.Equal(t, "succeeded", receipt.Status)
		require.Equal(t, completed.Payment.PaymentID, receipt.PaymentID)
		require.NotNil(t, receipt.PaymentMethodID)
		require.False(t, receipt.PSPID.IsZero())
		require.Equal(t, decUSD(30_000_000), receipt.Amount)
		require.Equal(t, "USD", receipt.Currency)
		for _, private := range []string{token, "sk_test_", "request_fingerprint", "rail_state", "payload"} {
			require.NotContains(t, string(raw), private)
		}
		original := append([]byte(nil), raw...)
		embeddedReceipt, err := invoke[*billing.PaymentIntent](t.Context(), a.alpha, "GetInvoicePaymentIntent", invoice.ID, billing.GetPaymentIntentParams{IdempotencyKey: "accepted-payment"})
		require.NoError(t, err)
		remote, err := invoke[*billing.PaymentIntent](t.Context(), a.alphaRemote, "GetInvoicePaymentIntent", invoice.ID, billing.GetPaymentIntentParams{IdempotencyKey: "accepted-payment"})
		require.NoError(t, err)
		require.Equal(t, embeddedReceipt, remote, "embedded and remote merchant clients return the same receipt")
		require.Equal(t, receipt.ID, remote.ID)
		_, err = invoke[*billing.PaymentIntent](t.Context(), a.betaRemote, "GetInvoicePaymentIntent", invoice.ID, billing.GetPaymentIntentParams{IdempotencyKey: "accepted-payment"})
		require.Error(t, err, "another merchant cannot read this receipt")
		status, raw = a.request(t, http.MethodGet, collectionPath("declined-payment"), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var retainedDecline billing.PaymentIntent
		require.NoError(t, json.Unmarshal(raw, &retainedDecline))
		require.Equal(t, declinedReceipt, retainedDecline, "later payment must not replace the original decline receipt")
		for range 2 {
			status, raw = a.request(t, http.MethodGet, collectionPath("accepted-payment"), a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			require.JSONEq(t, string(original), string(raw))
		}
		status, raw = a.request(t, http.MethodGet, collectionPath("accepted-payment"), a.bobToken, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		status, raw = a.request(t, http.MethodGet, collectionPath("another-payment"), a.aliceToken, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw), "another successful route must not manufacture this collection's receipt")
		status, raw = a.request(t, http.MethodGet, collectionPath("accepted-payment"), "", nil)
		require.Equal(t, http.StatusUnauthorized, status, string(raw))
		status, raw = a.request(t, http.MethodGet, path, a.aliceToken, nil)
		require.Equal(t, http.StatusBadRequest, status, string(raw), "the original payment key is required")
		status, raw = a.request(t, http.MethodGet, path, a.aliceToken, nil, key)
		require.Equal(t, http.StatusBadRequest, status, string(raw), "GET collection reads ?idempotency_key=, never the Idempotency-Key header")
		routes, err := a.engine.CustomerRoutes(embedded.CustomerRoutes{Prefix: "/receipt-map", Auth: a.auth.Authenticator(), Resolve: func(r *http.Request, actor auth.Verified) (embedded.CustomerBinding, error) {
			who, err := a.auth.ResolveTenantActor(r.Context(), actor)
			if err != nil {
				return embedded.CustomerBinding{}, err
			}
			if who.AccountID != a.alice.ID || who.TenantID != a.tenant {
				return embedded.CustomerBinding{}, billing.ErrNotFound
			}
			return embedded.CustomerBinding{MerchantID: a.alpha.MerchantID(), CustomerID: customer}, nil
		}})
		require.NoError(t, err)
		mux := http.NewServeMux()
		for _, route := range routes {
			mux.Handle(route.Method+" "+route.Path, route.Handler)
		}
		mapped := httptest.NewServer(mux)
		defer mapped.Close()
		a.server = mapped
		mappedPath := "/receipt-map/invoices/" + invoice.ID.String() + "/payment-intent?idempotency_key=accepted-payment"
		status, raw = a.request(t, http.MethodGet, mappedPath, a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.JSONEq(t, string(original), string(raw))
		status, raw = a.request(t, http.MethodGet, mappedPath, a.bobToken, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		effects := provider.effects(t)
		require.Len(t, effects, 1, "receipt reads cannot trigger or repeat provider writes")
		require.EqualValues(t, 3000, effects[0].Amount)
	})
}
