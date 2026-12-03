package nmiproxy

import (
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/booktag"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
)

func TestPaymentFormBookTag(t *testing.T) {
	merchantID := uuid.New()
	pspID := uuid.New()
	bookID := uuid.New().String()
	booktag.Register(merchantID, booktag.Fixed(booktag.Tag{ID: bookID, StartedAt: time.Now().UTC()}))

	posture, err := nmi.ProxyPostureClient(slog.New(slog.DiscardHandler), merchantID, pspID, "gw-1", &config.NMIProviderSettings{
		SecurityKey: "test-key",
		Environment: config.EnvironmentTest,
	}, "")
	if err != nil {
		t.Fatalf("ProxyPostureClient: %v", err)
	}

	req := charge.Request{
		AmountMinor: 1999,
		Currency:    "USD",
		OrderRef:    "ord-proxy-1",
		Context:     charge.Customer(charge.AgreementNone, nil),
	}
	src := Source{TokenIntentID: "intent-123"}

	t.Run("sale-attaches-booktag-when-posture-set", func(t *testing.T) {
		form, err := SaleForm(t.Context(), req, src, GatewayConfig{SecurityKey: "test-key", Posture: posture}, nil)
		if err != nil {
			t.Fatalf("SaleForm: %v", err)
		}
		if got := form.Get(booktag.NMIField); got != bookID {
			t.Fatalf("%s = %q, want %q", booktag.NMIField, got, bookID)
		}
	})

	t.Run("validate-attaches-booktag-when-posture-set", func(t *testing.T) {
		validateReq := charge.Request{
			Currency: "USD",
			OrderRef: "pms-1",
			Context:  charge.Customer(charge.AgreementCardOnFile, nil),
		}
		form, err := paymentForm(t.Context(), validateReq, src, GatewayConfig{SecurityKey: "test-key", Posture: posture}, nil, "validate")
		if err != nil {
			t.Fatalf("paymentForm validate: %v", err)
		}
		if got := form.Get(booktag.NMIField); got != bookID {
			t.Fatalf("%s = %q, want %q", booktag.NMIField, got, bookID)
		}
	})

	t.Run("omits-booktag-without-posture-or-registered-book", func(t *testing.T) {
		form, err := SaleForm(t.Context(), req, src, GatewayConfig{SecurityKey: "test-key"}, nil)
		if err != nil {
			t.Fatalf("SaleForm without posture: %v", err)
		}
		if form.Has(booktag.NMIField) {
			t.Fatalf("unexpected %s=%q without posture", booktag.NMIField, form.Get(booktag.NMIField))
		}

		unregisteredPosture, err := nmi.ProxyPostureClient(slog.New(slog.DiscardHandler), uuid.New(), uuid.New(), "gw-2", &config.NMIProviderSettings{
			SecurityKey: "test-key",
			Environment: config.EnvironmentTest,
		}, "")
		if err != nil {
			t.Fatalf("ProxyPostureClient unregistered: %v", err)
		}
		form, err = SaleForm(t.Context(), req, src, GatewayConfig{SecurityKey: "test-key", Posture: unregisteredPosture}, nil)
		if err != nil {
			t.Fatalf("SaleForm unregistered: %v", err)
		}
		if form.Has(booktag.NMIField) {
			t.Fatalf("unexpected %s=%q for unregistered merchant", booktag.NMIField, form.Get(booktag.NMIField))
		}
	})
}
