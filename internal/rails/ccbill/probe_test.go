package ccbill_test

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/open-rails/openrails/billing"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/rails"
	railccbill "github.com/open-rails/openrails/internal/rails/ccbill"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func probeCCBillRail(t *testing.T, handler http.HandlerFunc) (bool, error) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	r := railccbill.New(railccbill.Deps{
		Log:         slog.New(slog.DiscardHandler),
		DataLinkURL: server.URL,
	})
	return r.ProbeCredentials(t.Context(), rails.CredentialProbeRequest{
		Environment: "live",
		AccountID:   "945280",
		Settings:    map[string]any{"subaccounts": []string{"0000"}, "default_subaccount": "0000"},
		Secrets: map[string]string{
			"datalink_username": "dluser",
			"datalink_password": "dlpassword",
		},
	})
}

func TestRailProbeCredentialsAcceptsMinus2(t *testing.T) {
	probed, err := probeCCBillRail(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte("<results>-2</results>"))
	})
	if err != nil {
		t.Fatalf("expected results=-2 to succeed, got %v", err)
	}
	if !probed {
		t.Fatalf("expected probed=true on results=-2")
	}
}

func TestRailProbeCredentialsHidesRawErrorsForUnexpectedCodes(t *testing.T) {
	for _, code := range []string{"-5", "-99"} {
		t.Run("results="+code, func(t *testing.T) {
			probed, err := probeCCBillRail(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/xml")
				_, _ = w.Write([]byte("<results>" + code + "</results>"))
			})
			if probed {
				t.Fatalf("expected probed=false on error")
			}
			var appErr *apperr.Error
			if !errors.As(err, &appErr) {
				t.Fatalf("expected typed apperr.Error, got %T: %v", err, err)
			}
			if appErr.Status != http.StatusServiceUnavailable || appErr.Code != billing.CodeServiceUnavailable {
				t.Fatalf("got status=%d code=%s, want 503 service_unavailable", appErr.Status, appErr.Code)
			}
			want := "CCBill could not verify your DataLink credentials right now. Try again shortly."
			if appErr.Message != want {
				t.Fatalf("got message %q, want %q", appErr.Message, want)
			}
			if strings.Contains(appErr.Message, "ccbill credential probe") || strings.Contains(appErr.Message, "subscription management answered") {
				t.Fatalf("user-facing error leaked internal probe details: %q", appErr.Message)
			}
		})
	}
}

func TestRailProbeCredentialsExplainsMinus7(t *testing.T) {
	probed, err := probeCCBillRail(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte("<results>-7</results>"))
	})
	if probed {
		t.Fatalf("expected probed=false on -7")
	}
	var appErr *apperr.Error
	if !errors.As(err, &appErr) {
		t.Fatalf("expected typed apperr.Error, got %T: %v", err, err)
	}
	if appErr.Status != http.StatusServiceUnavailable || appErr.Code != billing.CodeServiceUnavailable {
		t.Fatalf("got status=%d code=%s, want 503 service_unavailable", appErr.Status, appErr.Code)
	}
	want := "CCBill could not verify your DataLink credentials (results=-7). Check the username, password, subaccount, and IP allowlist, or try again shortly."
	if appErr.Message != want {
		t.Fatalf("got message %q, want %q", appErr.Message, want)
	}
}

func TestRailProbeCredentialsReturnsCleanAuthRejection(t *testing.T) {
	t.Run("results=-8", func(t *testing.T) {
		probed, err := probeCCBillRail(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/xml")
			_, _ = w.Write([]byte("<results>-8</results>"))
		})
		if probed {
			t.Fatalf("expected probed=false on auth refusal")
		}
		var probeErr *rails.ProbeError
		if !errors.As(err, &probeErr) || !probeErr.Rejected {
			t.Fatalf("expected rejected ProbeError, got %T: %v", err, err)
		}
		if !errors.Is(err, ccbillint.ErrDataLinkAuth) {
			t.Fatalf("expected ErrDataLinkAuth in error chain, got %v", err)
		}
		if strings.Contains(probeErr.Error(), "ccbill credential probe") || strings.Contains(probeErr.Error(), "merchants: validate") {
			t.Fatalf("auth refusal leaked internal prefix: %q", probeErr.Error())
		}
		if !strings.Contains(probeErr.Error(), "Valid IPs in CCBill DataLink Services Suite") {
			t.Fatalf("expected actionable IP message, got %q", probeErr.Error())
		}
	})

	t.Run("http 401", func(t *testing.T) {
		probed, err := probeCCBillRail(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		})
		if probed {
			t.Fatalf("expected probed=false on 401")
		}
		var probeErr *rails.ProbeError
		if !errors.As(err, &probeErr) || !probeErr.Rejected {
			t.Fatalf("expected rejected ProbeError, got %T: %v", err, err)
		}
		if !errors.Is(err, ccbillint.ErrDataLinkAuth) {
			t.Fatalf("expected ErrDataLinkAuth in error chain, got %v", err)
		}
		if probeErr.Error() != "CCBill rejected the DataLink credentials" {
			t.Fatalf("got message %q, want clean refusal", probeErr.Error())
		}
	})
}

func TestRailProbeCredentialsAccountLevelForwardsUsingSubacc(t *testing.T) {
	var gotClientSubacc, gotUsingSubacc string
	var hasClientSubacc bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		_, hasClientSubacc = r.PostForm["clientSubacc"]
		gotClientSubacc = r.PostForm.Get("clientSubacc")
		gotUsingSubacc = r.PostForm.Get("usingSubacc")
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte("<results>-3</results>"))
	}))
	t.Cleanup(server.Close)

	r := railccbill.New(railccbill.Deps{
		Log:         slog.New(slog.DiscardHandler),
		DataLinkURL: server.URL,
	})
	probed, err := r.ProbeCredentials(t.Context(), rails.CredentialProbeRequest{
		Environment: "live",
		AccountID:   "945280",
		Settings:    map[string]any{"subaccounts": []string{"0003"}, "default_subaccount": "0003"},
		Secrets: map[string]string{
			"datalink_username": "dluser",
			"datalink_password": "dlpassword",
		},
	})
	if err != nil || !probed {
		t.Fatalf("expected probed=true, err=nil; got probed=%v err=%v", probed, err)
	}
	if hasClientSubacc || gotClientSubacc != "" {
		t.Fatalf("expected clientSubacc omitted for account-level probe, got %q", gotClientSubacc)
	}
	if gotUsingSubacc != "0003" {
		t.Fatalf("expected usingSubacc=0003, got %q", gotUsingSubacc)
	}
}
