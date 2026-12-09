package nmi_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/providerposture"
)

// A refund NMI reports signed is still the sale's whole amount returned; a
// signed sale or an unreadable amount returns nothing.
func TestSaleReversedReadsSignedRefunds(t *testing.T) {
	sale := nmi.TransactionAction{Type: "sale", Success: "1", Amount: "9.99"}
	for _, c := range []struct {
		name    string
		actions []nmi.TransactionAction
		want    bool
	}{
		{"refunded", []nmi.TransactionAction{sale, {Type: "refund", Success: "1", Amount: "9.99"}}, true},
		{"refunded signed", []nmi.TransactionAction{sale, {Type: "refund", Success: "1", Amount: "-9.99"}}, true},
		{"credited signed in parts", []nmi.TransactionAction{sale, {Type: "credit", Success: "1", Amount: "-9.49"}, {Type: "refund", Success: "1", Amount: "-0.50"}}, true},
		{"part refunded signed", []nmi.TransactionAction{sale, {Type: "refund", Success: "1", Amount: "-0.50"}}, false},
		{"unreadable refund", []nmi.TransactionAction{sale, {Type: "refund", Success: "1", Amount: "9,99"}}, false},
		{"signed sale", []nmi.TransactionAction{{Type: "sale", Success: "1", Amount: "-9.99"}, {Type: "refund", Success: "1", Amount: "-9.99"}}, false},
	} {
		if got := nmi.SaleReversed("complete", c.actions); got != c.want {
			t.Errorf("%s: reversed %t, want %t", c.name, got, c.want)
		}
	}
}

// A custodian proxy carries only the verified account's credential to its
// destination, a live account's as a test one's.
func TestProxyCarriesOnlyTheVerifiedCredential(t *testing.T) {
	const destination = "http://127.0.0.1:9/api/transact.php"
	for _, environment := range []string{config.EnvironmentLive, config.EnvironmentTest} {
		posture, err := nmi.ProxyPostureClient(slog.New(slog.DiscardHandler), uuid.New(), uuid.New(), "gateway", &config.NMIProviderSettings{SecurityKey: "key", Environment: environment}, destination)
		if err != nil {
			t.Fatal(err)
		}
		if err := posture.RequireArmedFor(t.Context(), destination, "key"); err != nil {
			t.Fatalf("%s: the verified credential: %v", environment, err)
		}
		for _, wrong := range [][2]string{{destination, "another-key"}, {"https://elsewhere.example/api/transact.php", "key"}} {
			if err := posture.RequireArmedFor(t.Context(), wrong[0], wrong[1]); !errors.Is(err, providerposture.ErrDisarmed) {
				t.Fatalf("%s: %v carried: %v", environment, wrong, err)
			}
		}
	}
}

// A refund of a sale that used no vault (a one-time token, a custodian's
// proxy) is confirmed by its receipt.
func TestConfirmRefundOfAVaultlessSale(t *testing.T) {
	gateway := nmimock.NewUnstarted(nmimock.Options{})
	vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	sale := gateway.AddSale(nmimock.Sale{Vault: vault, OrderID: "order-1", Amount: "10.00", At: time.Now().Add(-time.Hour)})
	gateway.EditSale(sale.TransactionID, func(s *nmimock.Sale) { s.Vault = "" })
	refund := gateway.Refund(sale.TransactionID, 1000)
	client, err := nmi.NewAccountClient(slog.New(slog.DiscardHandler), uuid.New(), uuid.New(), "gateway", &config.NMIProviderSettings{SecurityKey: "key", Environment: config.EnvironmentTest})
	if err != nil {
		t.Fatal(err)
	}
	client.UseTransport(gateway.Transport())
	if err := client.ConfirmRefund(t.Context(), sale.TransactionID, refund, 0, "USD"); err != nil {
		t.Fatal(err)
	}
}

// A refund issued after the original sale's vault was erased has no vault id on
// the refund transaction, yet ConfirmRefund still verifies it by its exact
// OriginalTransactionID link while rejecting a refund on a different vault.
func TestConfirmRefundAfterVaultErased(t *testing.T) {
	gateway := nmimock.NewUnstarted(nmimock.Options{})
	vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	otherVault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"})
	sale := gateway.AddSale(nmimock.Sale{Vault: vault, OrderID: "order-erased", Amount: "15.00", At: time.Now().Add(-time.Hour)})
	gateway.RemoveVault(vault)
	refund := gateway.Refund(sale.TransactionID, 1500)

	overrideRefundVault := func(vaultID string) {
		gateway.ClearIntercepts()
		gateway.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/v5/payments/"+refund)
		}, func(r *http.Request, next func() *http.Response) (*http.Response, error) {
			resp := next()
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				return resp, err
			}
			var payload map[string]any
			if err := json.Unmarshal(body, &payload); err == nil {
				payload["customer_vault_id"] = vaultID
				if encoded, err := json.Marshal(payload); err == nil {
					body = encoded
				}
			}
			resp.Body = io.NopCloser(bytes.NewReader(body))
			resp.ContentLength = int64(len(body))
			return resp, nil
		})
	}

	client, err := nmi.NewAccountClient(slog.New(slog.DiscardHandler), uuid.New(), uuid.New(), "gateway", &config.NMIProviderSettings{SecurityKey: "key", Environment: config.EnvironmentTest})
	if err != nil {
		t.Fatal(err)
	}
	client.UseTransport(gateway.Transport())

	overrideRefundVault("")
	if err := client.ConfirmRefund(t.Context(), sale.TransactionID, refund, 1500, "USD"); err != nil {
		t.Fatalf("refund after vault erasure failed: %v", err)
	}

	overrideRefundVault(otherVault)
	if err := client.ConfirmRefund(t.Context(), sale.TransactionID, refund, 1500, "USD"); err == nil {
		t.Fatal("refund naming a different vault must be rejected")
	}
}
