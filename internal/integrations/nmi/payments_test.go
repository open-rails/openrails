package nmi

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

func TestRunSaleDirectCard(t *testing.T) {
	newClient := func(handler func(r *http.Request, body string) *http.Response) *NMIClient {
		return &NMIClient{
			accountMerchantID: uuid.New(),
			SecurityKey:       "sec-key",
			DirectPostURL:     "http://127.0.0.1:9/api/transact.php",
			LoopbackFixture:   true,
			Log:               slog.Default(),
			httpClient: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				return handler(r, string(raw)), nil
			})},
		}
	}

	t.Run("purchase-scoped direct card sale sends card without vault and wipes buffers", func(t *testing.T) {
		var sent string
		var getBody func() (io.ReadCloser, error)
		client := newClient(func(r *http.Request, body string) *http.Response {
			sent = body
			getBody = r.GetBody
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("response=1&response_code=100&transactionid=txn_1&responsetext=APPROVED")),
			}
		})
		card, err := cardguard.NewCard("4111111111111111", 12, 2030, "789")
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.RunSale(t.Context(), SaleParams{
			Card:             card,
			Amount:           moneyutil.Cents(1500),
			Currency:         "USD",
			OrderID:          "ord_direct_1",
			OrderDescription: "One-time purchase",
		})
		if err != nil {
			t.Fatalf("RunSale: %v", err)
		}
		if resp.TransactionID != "txn_1" {
			t.Fatalf("TransactionID = %q, want txn_1", resp.TransactionID)
		}
		parsed, err := url.ParseQuery(sent)
		if err != nil {
			t.Fatal(err)
		}
		if parsed.Get("ccnumber") != "4111111111111111" || parsed.Get("ccexp") != "1230" || parsed.Get("cvv") != "789" {
			t.Fatalf("unexpected direct card fields: %v", parsed)
		}
		if parsed.Get("customer_vault") != "" {
			t.Fatalf("purchase-scoped sale must not send customer_vault: %q", parsed.Get("customer_vault"))
		}
		if cardguard.Unseal(card, func([]byte, []byte, int, int) {}) {
			t.Fatal("card must be wiped after RunSale returns")
		}
		r, err := getBody()
		if err != nil {
			t.Fatal(err)
		}
		after, _ := io.ReadAll(r)
		if strings.Trim(string(after), "\x00") != "" {
			t.Fatalf("request body buffer was not wiped: %q", after)
		}
	})

	t.Run("direct card sale with SaveCard sends add_customer and returns customer_vault_id", func(t *testing.T) {
		var sent string
		client := newClient(func(_ *http.Request, body string) *http.Response {
			sent = body
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("response=1&response_code=100&transactionid=txn_2&customer_vault_id=vault_99&responsetext=APPROVED")),
			}
		})
		card, err := cardguard.NewCard("4111111111111111", 11, 2031, "456")
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.RunSale(t.Context(), SaleParams{
			Card:     card,
			SaveCard: &CreateCustomerVaultData{FirstName: "Alice", LastName: "Buyer", Zip: "10001"},
			Amount:   moneyutil.Cents(2000),
			Currency: "USD",
			OrderID:  "ord_direct_2",
		})
		if err != nil {
			t.Fatalf("RunSale: %v", err)
		}
		if resp.CustomerVaultID != "vault_99" {
			t.Fatalf("CustomerVaultID = %q, want vault_99", resp.CustomerVaultID)
		}
		parsed, err := url.ParseQuery(sent)
		if err != nil {
			t.Fatal(err)
		}
		if parsed.Get("customer_vault") != "add_customer" || parsed.Get("first_name") != "Alice" || parsed.Get("zip") != "10001" {
			t.Fatalf("expected add_customer and billing fields, got %v", parsed)
		}
	})

	t.Run("validation enforces mutually exclusive payment sources", func(t *testing.T) {
		client := newClient(func(_ *http.Request, _ string) *http.Response {
			t.Fatal("gateway must not be called on invalid SaleParams")
			return nil
		})
		c1, _ := cardguard.NewCard("4111111111111111", 12, 2030, "123")
		if _, err := client.RunSale(t.Context(), SaleParams{Card: c1, PaymentToken: "tok_1", Amount: 100, Currency: "USD"}); err == nil {
			t.Fatal("expected error for Card + PaymentToken")
		}
		if cardguard.Unseal(c1, func([]byte, []byte, int, int) {}) {
			t.Fatal("card must still be wiped on validation error")
		}
		c2, _ := cardguard.NewCard("4111111111111111", 12, 2030, "123")
		if _, err := client.RunSale(t.Context(), SaleParams{Card: c2, CustomerVaultID: "v_1", Amount: 100, Currency: "USD"}); err == nil {
			t.Fatal("expected error for Card + CustomerVaultID")
		}
		if _, err := client.RunSale(t.Context(), SaleParams{Amount: 100, Currency: "USD"}); err == nil {
			t.Fatal("expected error when no source is set")
		}
		c3, _ := cardguard.NewCard("4111111111111111", 12, 2030, "123")
		if _, err := client.RunSale(t.Context(), SaleParams{Card: c3, SaveCard: &CreateCustomerVaultData{}, BillingID: "b_1", Amount: 100, Currency: "USD"}); err == nil {
			t.Fatal("expected error for SaveCard + BillingID")
		}
	})

	t.Run("scrubs echoed PAN from gateway response and clears RawResponse on direct card decline", func(t *testing.T) {
		client := newClient(func(_ *http.Request, _ string) *http.Response {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("response=2&response_code=200&transactionid=txn_dec&responsetext=Declined+card+4111111111111111")),
			}
		})
		card, _ := cardguard.NewCard("4111111111111111", 12, 2030, "789")
		_, err := client.RunSale(t.Context(), SaleParams{
			Card:     card,
			Amount:   moneyutil.Cents(1000),
			Currency: "USD",
			OrderID:  "ord_direct_dec",
		})
		var vaultErr *CustomerVaultError
		if !errors.As(err, &vaultErr) {
			t.Fatalf("expected CustomerVaultError, got %v", err)
		}
		if vaultErr.RawResponse != "" {
			t.Fatalf("RawResponse must be cleared on direct card errors, got %q", vaultErr.RawResponse)
		}
		if strings.Contains(vaultErr.ResponseText, "4111111111111111") || vaultErr.ResponseText != "refused" {
			t.Fatalf("ResponseText must be scrubbed when containing PAN, got %q", vaultErr.ResponseText)
		}
		if strings.Contains(err.Error(), "4111111111111111") {
			t.Fatalf("Error() must never contain PAN: %q", err.Error())
		}
	})
}
