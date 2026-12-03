package nmi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/providerposture"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func xmlResponse(r *http.Request, body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/xml; charset=UTF-8"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}
}

func jsonResponse(r *http.Request, status int, body any) *http.Response {
	raw, _ := json.Marshal(body)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(raw)),
		Request:    r,
	}
}

func TestQueryCustomerIDOnly(t *testing.T) {
	t.Run("ReadRecurringOrderAttempts", func(t *testing.T) {
		queryXML := `<?xml version="1.0" encoding="UTF-8"?>
<nm_response>
  <transaction>
    <transaction_id>9000000001</transaction_id>
    <order_id>ord-period-1</order_id>
    <order_description>attempt-1</order_description>
    <customerid>vault-live-1</customerid>
    <condition>failed</condition>
    <currency>USD</currency>
    <cc_type>visa</cc_type>
    <cc_number>411111xxxxxx4242</cc_number>
    <action>
      <amount>15.00</amount>
      <action_type>sale</action_type>
      <date>20261201120000</date>
      <success>0</success>
      <response_code>202</response_code>
      <response_text>Insufficient funds</response_text>
    </action>
  </transaction>
</nm_response>`

		client := &NMIClient{Log: slog.New(slog.DiscardHandler), SecurityKey: "key", QueryURL: "https://example.test/query.php", V5BaseURL: "https://example.test/api/v5"}
		client.UseTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/query.php") {
				return xmlResponse(r, queryXML), nil
			}
			if strings.HasSuffix(r.URL.Path, "/customers/vault-live-1") {
				return jsonResponse(r, http.StatusOK, map[string]any{
					"object":  "customer",
					"id":      "vault-live-1",
					"billing": []map[string]any{{"id": "bill-1", "priority": 1}},
				}), nil
			}
			return jsonResponse(r, http.StatusNotFound, map[string]any{"error_code": "E_NOT_FOUND"}), nil
		}))

		got, err := client.ReadRecurringOrderAttempts(t.Context(), SaleParams{
			OrderID:          "ord-period-1",
			OrderDescription: "attempt-1",
			CustomerVaultID:  "vault-live-1",
			BillingID:        "bill-1",
			Amount:           1500,
			Currency:         "USD",
		})
		if err != nil {
			t.Fatalf("ReadRecurringOrderAttempts with <customerid> failed: %v", err)
		}
		if !got.Declined || got.DeclineCode != 202 || got.DeclineTransactionID != "9000000001" {
			t.Fatalf("unexpected attempts: %+v", got)
		}

		_, err = client.ReadRecurringOrderAttempts(t.Context(), SaleParams{
			OrderID:          "ord-period-1",
			OrderDescription: "attempt-1",
			CustomerVaultID:  "vault-other",
			BillingID:        "bill-1",
			Amount:           1500,
			Currency:         "USD",
		})
		if !errors.Is(err, ErrReceiptMismatch) {
			t.Fatalf("mismatched <customerid>: got %v, want ErrReceiptMismatch", err)
		}
	})

	t.Run("ReadVaultTransactions", func(t *testing.T) {
		queryXML := `<?xml version="1.0" encoding="UTF-8"?>
<nm_response>
  <transaction>
    <transaction_id>9000000010</transaction_id>
    <order_id>ord-mine</order_id>
    <customerid>vault-live-1</customerid>
    <currency>USD</currency>
    <action>
      <amount>9.99</amount>
      <action_type>sale</action_type>
      <date>20261201120000</date>
      <success>1</success>
      <response_code>100</response_code>
    </action>
  </transaction>
  <transaction>
    <transaction_id>9000000011</transaction_id>
    <order_id>ord-foreign</order_id>
    <customerid>vault-foreign</customerid>
    <currency>USD</currency>
    <action>
      <amount>9.99</amount>
      <action_type>sale</action_type>
      <date>20261201120001</date>
      <success>1</success>
      <response_code>100</response_code>
    </action>
  </transaction>
</nm_response>`

		client := &NMIClient{Log: slog.New(slog.DiscardHandler), SecurityKey: "key", QueryURL: "https://example.test/query.php"}
		client.UseTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return xmlResponse(r, queryXML), nil
		}))

		since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		txns, err := client.ReadVaultTransactions(t.Context(), "vault-live-1", since)
		if err != nil {
			t.Fatalf("ReadVaultTransactions failed: %v", err)
		}
		if len(txns) != 1 || txns[0].TransactionID != "9000000010" || txns[0].ApprovedMinor != 999 {
			t.Fatalf("unexpected vault transactions: %+v", txns)
		}
	})

	t.Run("ReadInvoiceSaleEvidence", func(t *testing.T) {
		invoiceID := uuid.MustParse("0193a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b")
		orderID := uuid.MustParse("0193a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2c")
		makeClient := func(queryCustomerID string) *NMIClient {
			queryXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<nm_response>
  <transaction>
    <transaction_id>9000000020</transaction_id>
    <order_id>%s</order_id>
    <order_description>invoice %s</order_description>
    <customerid>%s</customerid>
    <condition>complete</condition>
    <currency>USD</currency>
    <cc_type>visa</cc_type>
    <cc_number>411111xxxxxx4242</cc_number>
    <action>
      <amount>12.50</amount>
      <action_type>sale</action_type>
      <date>20261201120000</date>
      <success>1</success>
      <response_code>100</response_code>
    </action>
  </transaction>
</nm_response>`, orderID, invoiceID, queryCustomerID)
			c := &NMIClient{Log: slog.New(slog.DiscardHandler), SecurityKey: "key", QueryURL: "https://example.test/query.php", V5BaseURL: "https://example.test/api/v5"}
			c.UseTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/query.php") {
					return xmlResponse(r, queryXML), nil
				}
				if strings.HasSuffix(r.URL.Path, "/payments/9000000020") {
					return jsonResponse(r, http.StatusOK, map[string]any{
						"object":            "transaction",
						"id":                "9000000020",
						"amount":            "12.50",
						"currency":          "USD",
						"customer_vault_id": "vault-live-1",
						"response":          "1",
						"response_code":     "100",
						"actions":           []map[string]any{{"id": "9000000020", "type": "sale", "amount": "12.50", "success": true, "response": "1", "response_code": "100"}},
					}), nil
				}
				return jsonResponse(r, http.StatusNotFound, map[string]any{"error_code": "E_NOT_FOUND"}), nil
			}))
			return c
		}

		facts, err := makeClient("vault-live-1").ReadInvoiceSaleEvidence(t.Context(), "9000000020")
		if err != nil {
			t.Fatalf("ReadInvoiceSaleEvidence with matching <customerid> failed: %v", err)
		}
		if facts.InvoiceID != invoiceID || facts.Sale.CustomerVaultID != "vault-live-1" || facts.Sale.Amount != 1250 {
			t.Fatalf("unexpected invoice evidence: %+v", facts)
		}

		if _, err := makeClient("vault-other").ReadInvoiceSaleEvidence(t.Context(), "9000000020"); err == nil {
			t.Fatal("ReadInvoiceSaleEvidence accepted mismatched <customerid>")
		}
	})
}

func TestRequireArmedForLiveAccountMismatch(t *testing.T) {
	merchantID, pspID := uuid.New(), uuid.New()
	cfg := &config.NMIProviderSettings{SecurityKey: "live-secret-key", Environment: config.EnvironmentLive}

	liveClient, err := ProxyPostureClient(slog.New(slog.DiscardHandler), merchantID, pspID, "gw-live", cfg, "")
	if err != nil {
		t.Fatalf("ProxyPostureClient: %v", err)
	}
	if !liveClient.Live() {
		t.Fatal("expected live client")
	}

	if err := liveClient.RequireArmedFor(t.Context(), GatewayDirectPostURL, "live-secret-key"); !errors.Is(err, providerposture.ErrDisarmed) {
		t.Fatalf("live destination mismatch: got %v, want ErrDisarmed", err)
	}
	if err := liveClient.RequireArmedFor(t.Context(), DefaultDirectPostURL, "wrong-secret-key"); !errors.Is(err, providerposture.ErrDisarmed) {
		t.Fatalf("live security key mismatch: got %v, want ErrDisarmed", err)
	}

	fixtureDest := "http://127.0.0.1:18080/transact.php"
	fixtureClient, err := ProxyPostureClient(slog.New(slog.DiscardHandler), merchantID, pspID, "gw-live", cfg, fixtureDest)
	if err != nil {
		t.Fatalf("ProxyPostureClient fixture: %v", err)
	}
	if err := fixtureClient.RequireArmedFor(t.Context(), DefaultDirectPostURL, "live-secret-key"); !errors.Is(err, providerposture.ErrDisarmed) {
		t.Fatalf("live fixture destination mismatch: got %v, want ErrDisarmed", err)
	}
	if err := fixtureClient.RequireArmedFor(t.Context(), fixtureDest, "other-key"); !errors.Is(err, providerposture.ErrDisarmed) {
		t.Fatalf("live fixture key mismatch: got %v, want ErrDisarmed", err)
	}
	if err := fixtureClient.RequireArmedFor(t.Context(), fixtureDest, "live-secret-key"); err != nil {
		t.Fatalf("live fixture exact match: got %v, want nil", err)
	}
}

func TestConfirmRefundVaultedAndVaultless(t *testing.T) {
	cases := []struct {
		name          string
		originalVault string
		refundVault   string
		wantErr       bool
	}{
		{name: "vaulted-match", originalVault: "vault-1", refundVault: "vault-1", wantErr: false},
		{name: "vaulted-mismatch", originalVault: "vault-1", refundVault: "vault-2", wantErr: true},
		{name: "vaulted-missing-refund-vault", originalVault: "vault-1", refundVault: "", wantErr: true},
		{name: "vaultless-match", originalVault: "", refundVault: "", wantErr: false},
		{name: "vaultless-rejects-refund-vault", originalVault: "", refundVault: "vault-1", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &NMIClient{Log: slog.New(slog.DiscardHandler), SecurityKey: "key", QueryURL: "https://example.test/query.php", V5BaseURL: "https://example.test/api/v5"}
			client.UseTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/payments/sale-1"):
					return jsonResponse(r, http.StatusOK, map[string]any{
						"object":            "transaction",
						"id":                "sale-1",
						"amount":            "19.99",
						"currency":          "USD",
						"customer_vault_id": tc.originalVault,
						"response":          "1",
						"response_code":     "100",
						"actions":           []map[string]any{{"id": "sale-1", "type": "sale", "amount": "19.99", "success": true, "response": "1", "response_code": "100"}},
					}), nil
				case strings.HasSuffix(r.URL.Path, "/payments/ref-1"):
					return jsonResponse(r, http.StatusOK, map[string]any{
						"object":            "transaction",
						"id":                "ref-1",
						"amount":            "19.99",
						"currency":          "USD",
						"customer_vault_id": tc.refundVault,
						"response":          "1",
						"response_code":     "100",
						"actions":           []map[string]any{{"id": "ref-1", "type": "refund", "amount": "-19.99", "success": true, "response": "1", "response_code": "100"}},
					}), nil
				case strings.HasSuffix(r.URL.Path, "/query.php"):
					return xmlResponse(r, `<?xml version="1.0" encoding="UTF-8"?>
<nm_response>
  <transaction>
    <transaction_id>ref-1</transaction_id>
    <original_transaction_id>sale-1</original_transaction_id>
  </transaction>
</nm_response>`), nil
				default:
					return jsonResponse(r, http.StatusNotFound, map[string]any{"error_code": "E_NOT_FOUND"}), nil
				}
			}))

			err := client.ConfirmRefund(t.Context(), "sale-1", "ref-1", 0, "USD")
			if tc.wantErr {
				if !errors.Is(err, ErrReceiptMismatch) {
					t.Fatalf("got %v, want ErrReceiptMismatch", err)
				}
			} else if err != nil {
				t.Fatalf("ConfirmRefund failed: %v", err)
			}
		})
	}
}

func TestSaleReversedNegativeAmounts(t *testing.T) {
	amountCases := []struct {
		in   string
		want int64
	}{
		{"9.99", 999},
		{"-9.99", -999},
		{"-0.50", -50},
		{"0.50", 50},
		{"10", 1000},
		{"-10", -1000},
		{"0.00", 0},
		{"-0.00", 0},
		{"+9.99", 0},
		{"--9.99", 0},
		{"9.-99", 0},
		{"9.999", 0},
		{"abc", 0},
		{"", 0},
	}
	for _, tc := range amountCases {
		if got := amountCents(tc.in); got != tc.want {
			t.Errorf("amountCents(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}

	reversedCases := []struct {
		name    string
		actions []TransactionAction
		want    bool
	}{
		{
			name:    "full-negative-refund",
			actions: []TransactionAction{{Type: "sale", Success: "1", Amount: "9.99"}, {Type: "refund", Success: "1", Amount: "-9.99"}},
			want:    true,
		},
		{
			name:    "sub-dollar-negative-refund",
			actions: []TransactionAction{{Type: "sale", Success: "1", Amount: "0.50"}, {Type: "refund", Success: "1", Amount: "-0.50"}},
			want:    true,
		},
		{
			name:    "negative-credit",
			actions: []TransactionAction{{Type: "sale", Success: "1", Amount: "9.99"}, {Type: "credit", Success: "1", Amount: "-9.99"}},
			want:    true,
		},
		{
			name: "split-negative-refunds",
			actions: []TransactionAction{
				{Type: "sale", Success: "1", Amount: "9.99"},
				{Type: "refund", Success: "1", Amount: "-4.99"},
				{Type: "refund", Success: "1", Amount: "-5.00"},
			},
			want: true,
		},
		{
			name:    "partial-negative-refund",
			actions: []TransactionAction{{Type: "sale", Success: "1", Amount: "9.99"}, {Type: "refund", Success: "1", Amount: "-5.00"}},
			want:    false,
		},
		{
			name:    "positive-refund",
			actions: []TransactionAction{{Type: "sale", Success: "1", Amount: "9.99"}, {Type: "refund", Success: "1", Amount: "9.99"}},
			want:    true,
		},
		{
			name:    "malformed-refund-not-reversed",
			actions: []TransactionAction{{Type: "sale", Success: "1", Amount: "9.99"}, {Type: "refund", Success: "1", Amount: "+9.99"}},
			want:    false,
		},
		{
			name:    "negative-sale-ignored",
			actions: []TransactionAction{{Type: "sale", Success: "1", Amount: "-9.99"}, {Type: "refund", Success: "1", Amount: "-9.99"}},
			want:    false,
		},
	}
	for _, tc := range reversedCases {
		if got := SaleReversed("complete", tc.actions); got != tc.want {
			t.Errorf("SaleReversed(%s) = %t, want %t", tc.name, got, tc.want)
		}
	}
}

func makeQueryPageXML(ids []string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><nm_response>`)
	for _, id := range ids {
		b.WriteString("<transaction><transaction_id>")
		b.WriteString(id)
		b.WriteString("</transaction_id></transaction>")
	}
	b.WriteString("</nm_response>")
	return b.String()
}

func TestPageTransactionsBounded(t *testing.T) {
	makeIDs := func(n int) []string {
		ids := make([]string, n)
		for i := range ids {
			ids[i] = fmt.Sprintf("t%04d", i)
		}
		return ids
	}

	t.Run("no-double-delivery-or-double-last-fetch", func(t *testing.T) {
		rows := makeIDs(2500)
		pageFetches := map[int]int{}
		client := &NMIClient{Log: slog.New(slog.DiscardHandler), SecurityKey: "key", QueryURL: "https://example.test/query.php"}
		client.UseTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(raw))
			pageNum, _ := strconv.Atoi(form.Get("page_number"))
			limit, _ := strconv.Atoi(form.Get("result_limit"))
			pageFetches[pageNum]++
			from := min(pageNum*limit, len(rows))
			slice := rows[from:min(from+limit, len(rows))]
			return xmlResponse(r, makeQueryPageXML(slice)), nil
		}))

		seen := map[string]int{}
		err := client.PageTransactions(t.Context(), QueryFilter{StartDate: "20261201000000", EndDate: "20261202000000"}, time.Time{}, func(page []QueryTransaction) error {
			for _, txn := range page {
				seen[txn.TransactionID]++
			}
			return nil
		})
		if err != nil {
			t.Fatalf("PageTransactions failed: %v", err)
		}
		if len(seen) != len(rows) {
			t.Fatalf("delivered %d distinct rows, want %d", len(seen), len(rows))
		}
		for id, count := range seen {
			if count != 1 {
				t.Fatalf("transaction %s delivered %d times, want 1", id, count)
			}
		}
		if pageFetches[2] != 1 {
			t.Fatalf("last page fetched %d times, want 1", pageFetches[2])
		}
	})

	t.Run("shifting-rows-during-reverse-scan", func(t *testing.T) {
		var mu sync.Mutex
		rows := makeIDs(2500)
		probedLast := false
		shifted := false
		client := &NMIClient{Log: slog.New(slog.DiscardHandler), SecurityKey: "key", QueryURL: "https://example.test/query.php"}
		client.UseTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(raw))
			pageNum, _ := strconv.Atoi(form.Get("page_number"))
			limit, _ := strconv.Atoi(form.Get("result_limit"))

			mu.Lock()
			defer mu.Unlock()
			if probedLast && !shifted && pageNum == 1 {
				// 1000 earlier rows leave the bounded window so page 1 now starts
				// with t2000, the same transaction_id that started page 2 during probe.
				rows = rows[1000:]
				shifted = true
			}
			from := min(pageNum*limit, len(rows))
			slice := rows[from:min(from+limit, len(rows))]
			if pageNum == 2 {
				probedLast = true
			}
			return xmlResponse(r, makeQueryPageXML(slice)), nil
		}))

		seen := map[string]bool{}
		err := client.PageTransactions(t.Context(), QueryFilter{StartDate: "20261201000000", EndDate: "20261202000000"}, time.Time{}, func(page []QueryTransaction) error {
			for _, txn := range page {
				seen[txn.TransactionID] = true
			}
			return nil
		})
		if err != nil {
			t.Fatalf("PageTransactions failed on shifting reverse scan: %v", err)
		}
		if !shifted {
			t.Fatal("expected shift to trigger during reverse scan")
		}
		for i := 1000; i < 2500; i++ {
			id := fmt.Sprintf("t%04d", i)
			if !seen[id] {
				t.Fatalf("staying transaction %s was skipped", id)
			}
		}
	})

	t.Run("exact-boundary-shift-does-not-skip", func(t *testing.T) {
		rows := makeIDs(1001)
		fetches := 0
		client := &NMIClient{Log: slog.New(slog.DiscardHandler), SecurityKey: "key", QueryURL: "https://example.test/query.php"}
		client.UseTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(raw))
			pageNum, _ := strconv.Atoi(form.Get("page_number"))
			limit, _ := strconv.Atoi(form.Get("result_limit"))
			fetches++
			if fetches == 2 {
				// t0000 leaves after page 0 was read; t1000 shifts from page 1 onto page 0.
				rows = rows[1:]
			}
			from := min(pageNum*limit, len(rows))
			slice := rows[from:min(from+limit, len(rows))]
			return xmlResponse(r, makeQueryPageXML(slice)), nil
		}))

		seen := map[string]int{}
		err := client.PageTransactions(t.Context(), QueryFilter{StartDate: "20261201000000", EndDate: "20261202000000"}, time.Time{}, func(page []QueryTransaction) error {
			for _, txn := range page {
				seen[txn.TransactionID]++
			}
			return nil
		})
		if err != nil {
			t.Fatalf("PageTransactions failed: %v", err)
		}
		if seen["t1000"] != 1 {
			t.Fatalf("shifted transaction t1000 seen %d times, want 1", seen["t1000"])
		}
		if seen["t0001"] != 1 {
			t.Fatalf("staying transaction t0001 seen %d times, want 1", seen["t0001"])
		}
	})

	t.Run("repeating-server-fails", func(t *testing.T) {
		page0 := makeQueryPageXML(makeIDs(QueryPageLimit))
		client := &NMIClient{Log: slog.New(slog.DiscardHandler), SecurityKey: "key", QueryURL: "https://example.test/query.php"}
		client.UseTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return xmlResponse(r, page0), nil
		}))
		for _, filter := range []QueryFilter{
			{StartDate: "20261201000000"},
			{StartDate: "20261201000000", EndDate: "20261202000000"},
		} {
			err := client.PageTransactions(t.Context(), filter, time.Time{}, func([]QueryTransaction) error { return nil })
			if err == nil || !strings.Contains(err.Error(), "repeated page") {
				t.Fatalf("filter %+v: got %v, want repeated page error", filter, err)
			}
		}
	})
}

func TestV5DispatchBoundary(t *testing.T) {
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("closed server received request") }))
	closed.Close()
	lost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer lost.Close()
	failure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer failure.Close()
	tlsFailure := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("untrusted TLS server received request") }))
	defer tlsFailure.Close()

	for _, tc := range []struct {
		name, url string
		unsent    bool
	}{
		{"connection-refused", closed.URL, true},
		{"TLS-dial-failure", tlsFailure.URL, true},
		{"lost-answer", lost.URL, false},
		{"empty-5xx", failure.URL, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &NMIClient{Log: slog.New(slog.DiscardHandler), SecurityKey: "key", V5BaseURL: tc.url, LoopbackFixture: true}
			err := client.sendV5Request(context.Background(), http.MethodPost, "/customers", map[string]any{"billing": map[string]any{}}, nil)
			if err == nil || errors.Is(err, ErrNotDispatched) != tc.unsent || RequiresVerification(err) == tc.unsent {
				t.Fatalf("v5 dispatch classification: %v", err)
			}
		})
	}

	t.Run("read-only", func(t *testing.T) {
		client := &NMIClient{Log: slog.New(slog.DiscardHandler), SecurityKey: "key", V5BaseURL: failure.URL, ReadOnly: true, LoopbackFixture: true}
		err := client.sendV5Request(context.Background(), http.MethodPost, "/customers", map[string]any{}, nil)
		if !errors.Is(err, ErrNotDispatched) || !errors.Is(err, ErrProviderReadOnly) {
			t.Fatalf("readonly v5 mutation: got %v, want ErrNotDispatched + ErrProviderReadOnly", err)
		}
	})

	t.Run("disarmed-loopback-target", func(t *testing.T) {
		client := &NMIClient{Log: slog.New(slog.DiscardHandler), SecurityKey: "key", V5BaseURL: "https://example.test/api/v5", LoopbackFixture: true}
		err := client.sendV5Request(context.Background(), http.MethodPost, "/customers", map[string]any{}, nil)
		if !errors.Is(err, ErrNotDispatched) || !errors.Is(err, providerposture.ErrDisarmed) {
			t.Fatalf("disarmed v5 mutation: got %v, want ErrNotDispatched + ErrDisarmed", err)
		}
	})

	t.Run("canceled-context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		client := &NMIClient{Log: slog.New(slog.DiscardHandler), SecurityKey: "key", V5BaseURL: failure.URL, LoopbackFixture: true}
		err := client.sendV5Request(ctx, http.MethodPost, "/customers", map[string]any{}, nil)
		if !errors.Is(err, ErrNotDispatched) || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled v5 mutation: got %v, want ErrNotDispatched + Canceled", err)
		}
	})
}

func TestBoundedResponseReads(t *testing.T) {
	exact := bytes.Repeat([]byte("a"), 16)
	got, err := readBoundedBody(bytes.NewReader(exact), 16)
	if err != nil || len(got) != 16 {
		t.Fatalf("exact limit: got len=%d err=%v", len(got), err)
	}
	over := bytes.Repeat([]byte("a"), 17)
	if _, err := readBoundedBody(bytes.NewReader(over), 16); err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("over limit: got %v, want exceeded error", err)
	}

	oversized := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), maxDirectResponseBytes+1))
	}))
	defer oversized.Close()

	client := &NMIClient{Log: slog.New(slog.DiscardHandler), SecurityKey: "key", DirectPostURL: oversized.URL, LoopbackFixture: true}
	_, err = client.sendDirectBody(context.Background(), "sale", []byte("type=sale"))
	if err == nil || !RequiresVerification(err) || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("oversized direct response: got %v", err)
	}
}
