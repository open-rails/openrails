package ccbill_test

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/rails"
	railccbill "github.com/open-rails/openrails/internal/rails/ccbill"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func TestRailProbeCredentialsSurfacesUnexpectedCCBillCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte("<results>-2</results>"))
	}))
	t.Cleanup(server.Close)

	r := railccbill.New(railccbill.Deps{
		Log:         slog.Default(),
		DataLinkURL: server.URL,
	})
	probed, err := r.ProbeCredentials(t.Context(), rails.CredentialProbeRequest{
		Environment: "live",
		AccountID:   "945280-0000",
		Secrets: map[string]string{
			"datalink_username": "dluser",
			"datalink_password": "dlpassword",
		},
	})
	if probed {
		t.Fatalf("expected probed=false on error")
	}
	var appErr *apperr.Error
	if !errors.As(err, &appErr) {
		t.Fatalf("expected typed apperr.Error instead of raw internal error, got %T: %v", err, err)
	}
	if appErr.Status != http.StatusServiceUnavailable || appErr.Code != billing.CodeServiceUnavailable {
		t.Fatalf("got status=%d code=%s, want 503 service_unavailable", appErr.Status, appErr.Code)
	}
	if !strings.Contains(appErr.Message, `results="-2"`) || !strings.Contains(appErr.Message, "invalid subscription ID") {
		t.Fatalf("expected specific CCBill code and reason in message, got %q", appErr.Message)
	}
}
