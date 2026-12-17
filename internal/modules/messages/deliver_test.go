package messages

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
)

func TestResolveBrandPrefersOriginatingBrandAndFallsBackToMerchantSlug(t *testing.T) {
	cases := []struct {
		name         string
		originBrand  string
		merchantSlug string
		want         string
	}{
		{name: "originating brand overrides merchant slug", originBrand: "host-two", merchantSlug: "host-one", want: "host-two"},
		{name: "originating brand normalized lowercase and trimmed", originBrand: "  Host-Three  ", merchantSlug: "host-one", want: "host-three"},
		{name: "empty originating brand falls back to merchant slug", originBrand: "", merchantSlug: "host-one", want: "host-one"},
		{name: "whitespace originating brand falls back to merchant slug", originBrand: "   ", merchantSlug: "host-one", want: "host-one"},
		{name: "invalid originating brand falls back to merchant slug", originBrand: "bad brand!", merchantSlug: "host-one", want: "host-one"},
		{name: "leading hyphen originating brand falls back to merchant slug", originBrand: "-bad", merchantSlug: "host-one", want: "host-one"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveBrand(tc.originBrand, tc.merchantSlug); got != tc.want {
				t.Fatalf("resolveBrand(%q, %q) = %q, want %q", tc.originBrand, tc.merchantSlug, got, tc.want)
			}
		})
	}
}

func TestPublishedNoticeContentUsesResolvedBrand(t *testing.T) {
	msg := alpha(models.NotificationSubscriptionStarted, models.NotificationData{
		Currency:    "USD",
		Amount:      amount(9_990_000),
		ProductName: "Pro",
	})

	assertBrand := func(originBrand, merchantSlug, want string) {
		t.Helper()
		raw, err := json.Marshal(contentOf(msg, resolveBrand(originBrand, merchantSlug), true))
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got["brand"] != want {
			t.Fatalf("brand = %v, want %q (raw=%s)", got["brand"], want, raw)
		}
	}

	assertBrand("host-two", "host-one", "host-two")
	assertBrand("", "host-one", "host-one")
}

func TestFailedEndpointCarriesEndpointNameInWaiting(t *testing.T) {
	svc := &Service{
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	err := svc.failed(
		context.Background(),
		notice.Args{MerchantID: uuid.New(), EventID: "ntf_1"},
		notice.Change{Kind: "one_off_purchase_completed"},
		uuid.New(),
		&notificationinbox.EndpointError{
			Endpoint: "issuer:https://one.example",
			Digest:   "abc123",
			Wait:     2 * time.Minute,
			Err:      errors.New("not due"),
		},
	)
	var waiting *Waiting
	if !errors.As(err, &waiting) {
		t.Fatalf("expected *Waiting, got %v", err)
	}
	if waiting.Endpoint != "issuer:https://one.example" {
		t.Fatalf("Waiting.Endpoint = %q, want %q", waiting.Endpoint, "issuer:https://one.example")
	}
	if waiting.For != 2*time.Minute {
		t.Fatalf("Waiting.For = %v, want 2m", waiting.For)
	}
}
