//go:build integration

package critical_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/integrations/hyperswitch"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	hscharge "github.com/open-rails/openrails/internal/modules/payments/rails/hyperswitch"
)

// hyperSwitchProxy is a HyperSwitch deployment holding one card, pm_critical
// of cus_critical, whose patched proxy fills its number into an NMI form and
// answers NMI's reply in the nmi_classic profile.
func hyperSwitchProxy(t *testing.T, gateway http.RoundTripper, destination string) *httptest.Server {
	t.Helper()
	answer := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/payment-methods/pm_critical":
			answer(w, map[string]any{"id": "pm_critical", "merchant_id": "merchant_critical", "customer_id": "cus_critical", "storage_type": "persistent",
				"payment_method_data": map[string]any{"card": map[string]string{"last4_digits": "4242", "expiry_month": "12", "expiry_year": "2035", "card_network": "Visa"}}})
		case r.Method == http.MethodGet && r.URL.Path == "/v2/proxy":
			answer(w, map[string]any{"contract": "openrails-nmi-form-v2", "strict": true, "max_response_bytes": 65536,
				"routes": []map[string]string{{"destination_url": destination, "method": http.MethodPost, "response_profile": "nmi_classic"}}})
		case r.Method == http.MethodPost && r.URL.Path == "/v2/proxy":
			var proxied struct {
				Body        map[string]string `json:"request_body"`
				Destination string            `json:"destination_url"`
				Token       string            `json:"token"`
			}
			if json.NewDecoder(r.Body).Decode(&proxied) != nil || proxied.Token != "pm_critical" || proxied.Destination != destination ||
				proxied.Body["ccnumber"] != "{{$card_number}}" || proxied.Body["ccexp"] != "{{$card_expiry_mmyy}}" {
				http.Error(w, "unexpected proxy request", http.StatusBadRequest)
				return
			}
			form := url.Values{}
			for key, value := range proxied.Body {
				form.Set(key, value)
			}
			form.Set("ccnumber", "4242424242424242")
			form.Set("ccexp", "1235")
			forward, err := http.NewRequestWithContext(r.Context(), http.MethodPost, destination, strings.NewReader(form.Encode()))
			if err != nil {
				http.Error(w, "bad destination", http.StatusInternalServerError)
				return
			}
			forward.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			response, err := gateway.RoundTrip(forward)
			if err != nil {
				http.Error(w, "gateway reply lost", http.StatusBadGateway)
				return
			}
			defer response.Body.Close()
			raw, err := io.ReadAll(response.Body)
			reply, perr := url.ParseQuery(string(raw))
			if err != nil || perr != nil {
				http.Error(w, "gateway reply unreadable", http.StatusBadGateway)
				return
			}
			body := map[string]string{"response": reply.Get("response"), "response_code": reply.Get("response_code"),
				"responsetext": map[string]string{"1": "Approved", "2": "Declined", "3": "Gateway error"}[reply.Get("response")]}
			for _, key := range []string{"transactionid", "authcode"} {
				if value := reply.Get(key); value != "" {
					body[key] = value
				}
			}
			answer(w, map[string]any{"response": body, "status_code": response.StatusCode, "response_headers": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestHyperSwitchProxy(t *testing.T) {
	t.Run("OR-J12-S212/a-hyperswitch-proxied-nmi-sale-carries-the-book-as-a-direct-one-does", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		gateway, err := nmi.NewAccountClient(slog.Default(), a.alpha.MerchantID().UUID(), psps.Items[0].ID.UUID(), psps.Items[0].GatewayID,
			&config.NMIProviderSettings{SecurityKey: "critical-nmi-key", Environment: config.EnvironmentTest})
		require.NoError(t, err)
		gateway.UseTransport(a.deps.NMITransport)
		require.NoError(t, nmi.CheckEnvironmentArm(t.Context(), gateway))
		custody, err := hyperswitch.New(hyperswitch.Config{BaseURL: hyperSwitchProxy(t, a.deps.NMITransport, gateway.DirectPostURL).URL,
			MerchantID: "merchant_critical", ProfileID: "pro_critical", APIKey: "snd_critical_private"})
		require.NoError(t, err)
		charger := &hscharge.Charger{Client: custody, Destination: gateway.DirectPostURL, SecurityKey: hyperswitch.Secret(gateway.SecurityKey), Posture: gateway}

		result, err := charger.Charge(t.Context(), charge.Request{Instrument: charge.Instrument{Rail: "nmi", CustomerRef: "cus_critical", MethodRef: "pm_critical"},
			AmountMinor: 1000, Currency: "USD", OrderRef: "critical-hyperswitch-sale", Context: charge.Context{Initiator: charge.InitiatorCustomer, Agreement: charge.AgreementUnscheduled}})
		require.NoError(t, err)
		require.False(t, result.Declined)
		require.NotEmpty(t, result.TransactionID)
		sales := journal.core.CallsTo(http.MethodPost, "transact.php", func(v url.Values) bool { return v.Get("type") == "sale" })
		require.Len(t, sales, 1)
		var book uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT book_id FROM "+pgx.Identifier{a.schema, "book_identity"}.Sanitize()+" WHERE singleton").Scan(&book))
		require.Equal(t, book.String(), sales[0].Form.Get("merchant_defined_field_20"), "a lost proxied sale reads as this book's, not a foreign one")
	})
}
