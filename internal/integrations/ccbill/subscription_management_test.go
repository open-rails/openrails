package ccbill_test

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// refundDesk answers each refundTransaction with answer and keeps the form.
func refundDesk(t *testing.T, answer string) (*ccbill.DataLinkClient, *[]url.Values) {
	t.Helper()
	var forms []url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/utils/subscriptionManagement.cgi" || r.ParseForm() != nil {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		forms = append(forms, r.PostForm)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(server.Close)
	c := ccbill.NewDataLinkClient(slog.New(slog.DiscardHandler), &config.CCBillConfig{ClientAccNum: "945280", Subaccounts: []string{"0001"}, DataLinkUsername: "u", DataLinkPassword: "p"})
	c.BaseURL = server.URL
	return c, &forms
}

// The refund names the subscription and its amount in major units, and
// never a transaction: DataLink's refundTransaction takes none.
func TestRefundTransactionWire(t *testing.T) {
	for _, tc := range []struct {
		minor    moneyutil.Cents
		currency string
		amount   string
	}{{1000, "USD", "10.00"}, {5, "EUR", "0.05"}, {1000, "JPY", "1000.00"}} {
		c, forms := refundDesk(t, "<?xml version='1.0'?><results>1</results>")
		res, err := c.RefundTransaction(t.Context(), " 0778899001122334455 ", tc.minor, tc.currency)
		if err != nil || res.Results != "1" || res.Amount != tc.amount {
			t.Fatalf("%d %s: %+v, %v", tc.minor, tc.currency, res, err)
		}
		want := url.Values{"clientAccnum": {"945280"}, "usingSubacc": {"0001"}, "username": {"u"}, "password": {"p"},
			"action": {"refundTransaction"}, "subscriptionId": {"0778899001122334455"}, "amount": {tc.amount}, "returnXML": {"1"}}
		if len(*forms) != 1 || (*forms)[0].Encode() != want.Encode() {
			t.Fatalf("%d %s sent %v, want %v", tc.minor, tc.currency, *forms, want)
		}
	}
}

// Only 1 is a refund and only a documented refusal code a refusal; -7, an
// undocumented code or an answer naming none may have refunded.
func TestRefundTransactionAnswers(t *testing.T) {
	for answer, want := range map[string]error{
		"<results>-7</results>":  ccbill.ErrDataLinkIndeterminate,
		"<results>0</results>":   ccbill.ErrRefundRejected,
		"<results>-15</results>": ccbill.ErrRefundRejected,
		"-2":                     ccbill.ErrRefundRejected,
		"<results>-99</results>": ccbill.ErrDataLinkIndeterminate,
		"<results>2</results>":   ccbill.ErrDataLinkIndeterminate,
		"<results><refunded>1</refunded></results>": ccbill.ErrDataLinkIndeterminate,
	} {
		c, _ := refundDesk(t, answer)
		if _, err := c.RefundTransaction(t.Context(), "1", 1000, "USD"); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", answer, err, want)
		}
	}
	c, forms := refundDesk(t, "<results>1</results>")
	c.ReadOnly = true
	if _, err := c.RefundTransaction(t.Context(), "1", 1000, "USD"); !errors.Is(err, ccbill.ErrProviderReadOnly) || len(*forms) != 0 {
		t.Fatalf("readonly refund: %v, %d sent", err, len(*forms))
	}
	c.ReadOnly = false
	for _, bad := range []struct {
		minor    moneyutil.Cents
		currency string
	}{{0, "USD"}, {-1, "USD"}, {1000, "SOL"}, {1000, ""}} {
		if _, err := c.RefundTransaction(t.Context(), "1", bad.minor, bad.currency); err == nil {
			t.Errorf("refund of %d %q was sent", bad.minor, bad.currency)
		}
	}
	if len(*forms) != 0 {
		t.Fatalf("an invalid refund reached CCBill: %v", *forms)
	}
}

func TestSubscriptionManagementAlwaysUsesUsingSubacc(t *testing.T) {
	var got url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		got = r.PostForm
		_, _ = io.WriteString(w, "<?xml version='1.0'?><results><subscriptionStatus>2</subscriptionStatus></results>")
	}))
	t.Cleanup(server.Close)

	c := ccbill.NewDataLinkClient(slog.New(slog.DiscardHandler), &config.CCBillConfig{
		ClientAccNum:     "945280",
		Subaccounts:      []string{"0001"},
		DataLinkUsername: "u",
		DataLinkPassword: "p",
	})
	c.BaseURL = server.URL
	if _, err := c.ViewSubscriptionStatus(t.Context(), "0778899001122334455"); err != nil {
		t.Fatalf("ViewSubscriptionStatus: %v", err)
	}
	if got.Get("usingSubacc") != "0001" {
		t.Fatalf("usingSubacc = %q, want 0001 (form=%v)", got.Get("usingSubacc"), got)
	}
	if got.Has("clientSubacc") {
		t.Fatalf("unexpected clientSubacc=%q in form %v", got.Get("clientSubacc"), got)
	}
}

func TestViewSubscriptionStatusWithSubaccountFallsBackOnMinus4(t *testing.T) {
	t.Run("advances only on -4 and never trips auth lockout", func(t *testing.T) {
		var tried []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			sub := r.PostForm.Get("usingSubacc")
			tried = append(tried, sub)
			if sub == "0002" {
				_, _ = io.WriteString(w, "<?xml version='1.0'?><results><subscriptionStatus>2</subscriptionStatus></results>")
				return
			}
			_, _ = io.WriteString(w, "<results>-4</results>")
		}))
		t.Cleanup(server.Close)

		c := ccbill.NewDataLinkClient(slog.New(slog.DiscardHandler), &config.CCBillConfig{
			ClientAccNum:     "945280",
			Subaccounts:      []string{"0000", "0001", "0002"},
			DataLinkUsername: "fallback-user",
			DataLinkPassword: "p",
		})
		c.BaseURL = server.URL

		res, resolved, err := c.ViewSubscriptionStatusWithSubaccount(t.Context(), "0778899001122334455", "0001")
		if err != nil {
			t.Fatalf("ViewSubscriptionStatusWithSubaccount: %v", err)
		}
		if resolved != "0002" || res.RawStatus != "2" {
			t.Fatalf("got (%+v, %q), want status=2 subaccount=0002", res, resolved)
		}
		want := []string{"0001", "0000", "0002"}
		if len(tried) != len(want) || tried[0] != want[0] || tried[1] != want[1] || tried[2] != want[2] {
			t.Fatalf("tried order = %v, want %v", tried, want)
		}
	})

	t.Run("returns ErrSubscriptionWrongAccount when all subaccounts answer -4", func(t *testing.T) {
		var tried []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			tried = append(tried, r.PostForm.Get("usingSubacc"))
			_, _ = io.WriteString(w, "<results>-4</results>")
		}))
		t.Cleanup(server.Close)

		c := ccbill.NewDataLinkClient(slog.New(slog.DiscardHandler), &config.CCBillConfig{
			ClientAccNum:     "945280",
			Subaccounts:      []string{"0000", "0001"},
			DataLinkUsername: "all-minus4-user",
			DataLinkPassword: "p",
		})
		c.BaseURL = server.URL

		_, resolved, err := c.ViewSubscriptionStatusWithSubaccount(t.Context(), "0778899001122334455", "")
		if !errors.Is(err, ccbill.ErrSubscriptionWrongAccount) || resolved != "" {
			t.Fatalf("got err=%v resolved=%q, want ErrSubscriptionWrongAccount", err, resolved)
		}
		if len(tried) != 2 {
			t.Fatalf("tried %v, want 2 attempts", tried)
		}
	})

	t.Run("stops immediately on non -4 errors", func(t *testing.T) {
		for _, tc := range []struct {
			code   string
			wantIs error
		}{
			{"-1", ccbill.ErrDataLinkAuth},
			{"-3", ccbill.ErrStatusUnanswered},
			{"-7", ccbill.ErrDataLinkIndeterminate},
		} {
			t.Run(tc.code, func(t *testing.T) {
				var calls int
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls++
					_, _ = io.WriteString(w, "<results>"+tc.code+"</results>")
				}))
				t.Cleanup(server.Close)

				c := ccbill.NewDataLinkClient(slog.New(slog.DiscardHandler), &config.CCBillConfig{
					ClientAccNum:     "945280",
					Subaccounts:      []string{"0000", "0001", "0002"},
					DataLinkUsername: "stop-user-" + tc.code,
					DataLinkPassword: "p",
				})
				c.BaseURL = server.URL

				_, _, err := c.ViewSubscriptionStatusWithSubaccount(t.Context(), "0778899001122334455", "")
				if !errors.Is(err, tc.wantIs) {
					t.Fatalf("code %s: err = %v, want %v", tc.code, err, tc.wantIs)
				}
				if calls != 1 {
					t.Fatalf("code %s: made %d calls, want 1 (must stop immediately)", tc.code, calls)
				}
			})
		}
	})
}

func TestCancelAndRefundForExplicitSubaccount(t *testing.T) {
	var seen []url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		seen = append(seen, r.PostForm)
		_, _ = io.WriteString(w, "<results>1</results>")
	}))
	t.Cleanup(server.Close)

	c := ccbill.NewDataLinkClient(slog.New(slog.DiscardHandler), &config.CCBillConfig{
		ClientAccNum:     "945280",
		Subaccounts:      []string{"0000", "0002"},
		DataLinkUsername: "u",
		DataLinkPassword: "p",
	})
	c.BaseURL = server.URL

	if _, err := c.CancelSubscriptionForSubaccount(t.Context(), "0778899001122334455", "0002"); err != nil {
		t.Fatalf("CancelSubscriptionForSubaccount: %v", err)
	}
	if _, err := c.RefundTransactionForSubaccount(t.Context(), "0778899001122334455", "0002", 1000, "USD"); err != nil {
		t.Fatalf("RefundTransactionForSubaccount: %v", err)
	}
	if len(seen) != 2 || seen[0].Get("usingSubacc") != "0002" || seen[1].Get("usingSubacc") != "0002" {
		t.Fatalf("forms = %v, want usingSubacc=0002 on both calls", seen)
	}
}

func TestValidateWebhookAuthAndClientForSubaccount(t *testing.T) {
	cfg := &config.CCBillConfig{
		ClientAccNum:      "945280",
		Subaccounts:       []string{"0000", "0001"},
		DefaultSubaccount: "0000",
		Salts:             map[string]string{"0000": "salt-zero", "0001": "salt-one"},
	}
	rest := ccbill.NewRESTClient(cfg)
	if err := rest.ValidateWebhookAuth("945280", "0000"); err != nil {
		t.Fatalf("0000 must pass ValidateWebhookAuth: %v", err)
	}
	if err := rest.ValidateWebhookAuth("945280", "0001"); err != nil {
		t.Fatalf("0001 must pass ValidateWebhookAuth: %v", err)
	}
	if rest.ValidateWebhookAuth("945280", "0002") == nil || rest.ValidateWebhookAuth("945280", "") == nil || rest.ValidateWebhookAuth("999999", "0000") == nil {
		t.Fatal("unconfigured subaccount or wrong accnum must fail ValidateWebhookAuth")
	}
	c0, err := ccbill.NewClientForSubaccount(cfg, "")
	if err != nil || c0.Subaccount() != "0000" {
		t.Fatalf("default client = %+v, %v", c0, err)
	}
	c1, err := ccbill.NewClientForSubaccount(cfg, "0001")
	if err != nil || c1.Subaccount() != "0001" {
		t.Fatalf("0001 client = %+v, %v", c1, err)
	}
	delete(cfg.Salts, "0001")
	if _, err := ccbill.NewClientForSubaccount(cfg, "0001"); err == nil {
		t.Fatal("subaccount without salt must fail NewClientForSubaccount")
	}
}

// A subscription is one untouched sale only while every count is read and
// zero; it is refunded once a refund is issued and it bills no more.
func TestStatusSoleSaleAndRefunded(t *testing.T) {
	status := func(fields map[string]string) ccbill.SubscriptionStatusResult {
		all := map[string]string{"subscriptionStatus": "2", "timesRebilled": "0", "refundsIssued": "0", "voidsIssued": "0", "chargebacksIssued": "0"}
		for k, v := range fields {
			if v == "" {
				delete(all, k)
			} else {
				all[k] = v
			}
		}
		return ccbill.SubscriptionStatusResult{RawStatus: all["subscriptionStatus"], Fields: all}
	}
	if why := status(nil).SoleSale(); why != "" {
		t.Fatalf("an untouched sale: %s", why)
	}
	for _, fields := range []map[string]string{{"timesRebilled": "1"}, {"refundsIssued": "1"}, {"voidsIssued": "1"}, {"chargebacksIssued": "1"}, {"timesRebilled": ""}, {"subscriptionStatus": "9"}} {
		if status(fields).SoleSale() == "" {
			t.Errorf("%v passed as one untouched sale", fields)
		}
	}
	for _, tc := range []struct {
		fields map[string]string
		want   bool
	}{
		{map[string]string{"subscriptionStatus": "0", "refundsIssued": "1"}, true},
		{map[string]string{"subscriptionStatus": "1", "refundsIssued": "1"}, true},
		{map[string]string{"subscriptionStatus": "2", "refundsIssued": "1"}, false},
		{map[string]string{"subscriptionStatus": "0"}, false},
	} {
		if got, err := status(tc.fields).Refunded(); err != nil || got != tc.want {
			t.Errorf("%v refunded = %v, %v", tc.fields, got, err)
		}
	}
}

func TestViewSubscriptionStatusResultCodes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		body      string
		wantIs    []error
		wantNotIs []error
	}{
		{
			name:      "xml -3 no record found",
			body:      "<?xml version='1.0'?><results>-3</results>",
			wantIs:    []error{ccbill.ErrSubscriptionNotFound, ccbill.ErrStatusUnanswered},
			wantNotIs: []error{ccbill.ErrSubscriptionWrongAccount, ccbill.ErrDataLinkAuth, ccbill.ErrDataLinkIndeterminate},
		},
		{
			name:      "bare -3 no record found",
			body:      "-3",
			wantIs:    []error{ccbill.ErrSubscriptionNotFound, ccbill.ErrStatusUnanswered},
			wantNotIs: []error{ccbill.ErrSubscriptionWrongAccount, ccbill.ErrDataLinkAuth},
		},
		{
			name:      "xml -4 wrong account",
			body:      "<?xml version='1.0'?><results>-4</results>",
			wantIs:    []error{ccbill.ErrSubscriptionWrongAccount, ccbill.ErrStatusUnanswered},
			wantNotIs: []error{ccbill.ErrSubscriptionNotFound, ccbill.ErrDataLinkAuth, ccbill.ErrDataLinkIndeterminate},
		},
		{
			name:      "bare -4 wrong account",
			body:      "-4",
			wantIs:    []error{ccbill.ErrSubscriptionWrongAccount, ccbill.ErrStatusUnanswered},
			wantNotIs: []error{ccbill.ErrSubscriptionNotFound, ccbill.ErrDataLinkAuth},
		},
		{
			name:      "xml -2 invalid subscription id",
			body:      "<?xml version='1.0'?><results>-2</results>",
			wantIs:    []error{ccbill.ErrStatusUnanswered},
			wantNotIs: []error{ccbill.ErrSubscriptionNotFound, ccbill.ErrSubscriptionWrongAccount, ccbill.ErrDataLinkAuth},
		},
		{
			name:      "xml -7 indeterminate",
			body:      "<?xml version='1.0'?><results>-7</results>",
			wantIs:    []error{ccbill.ErrDataLinkIndeterminate},
			wantNotIs: []error{ccbill.ErrStatusUnanswered, ccbill.ErrSubscriptionNotFound, ccbill.ErrSubscriptionWrongAccount},
		},
		{
			name:      "xml -1 auth rejected",
			body:      "<?xml version='1.0'?><results>-1</results>",
			wantIs:    []error{ccbill.ErrDataLinkAuth},
			wantNotIs: []error{ccbill.ErrStatusUnanswered, ccbill.ErrSubscriptionNotFound, ccbill.ErrSubscriptionWrongAccount},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := refundDesk(t, tc.body)
			c.Username = "u-" + tc.name
			_, err := c.ViewSubscriptionStatus(t.Context(), "0778899001122334455")
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.body)
			}
			for _, want := range tc.wantIs {
				if !errors.Is(err, want) {
					t.Errorf("%s: errors.Is(%v, %v) = false, want true", tc.name, err, want)
				}
			}
			for _, unwanted := range tc.wantNotIs {
				if errors.Is(err, unwanted) {
					t.Errorf("%s: errors.Is(%v, %v) = true, want false", tc.name, err, unwanted)
				}
			}
		})
	}
}
