package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/deploymentdocs"
	"github.com/open-rails/openrails/internal/shared/iputil"
)

func TestEffectiveOutboundIPsOnMerchantConfigurationState(t *testing.T) {
	ctx := context.Background()

	t.Run("nil runtime and empty config without detector omit outbound_ips and source", func(t *testing.T) {
		if ips, src := resolveOutboundIPs(ctx, nil); ips != nil || src != "" {
			t.Fatalf("resolveOutboundIPs(nil) = (%v, %q), want (nil, \"\")", ips, src)
		}
		if ips, src := resolveOutboundIPs(ctx, &app.Runtime{Config: &billing.Config{}}); ips != nil || src != "" {
			t.Fatalf("resolveOutboundIPs(empty) = (%v, %q), want (nil, \"\")", ips, src)
		}
	})

	t.Run("configured outbound_ips returns source configured and never calls detector", func(t *testing.T) {
		var detectorCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			detectorCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintln(w, "ip=198.51.100.77")
		}))
		defer srv.Close()

		cache := deploymentdocs.NewCache(slog.New(slog.DiscardHandler), billing.Config{
			OutboundIPs: []string{" 203.0.113.10 ", "::ffff:198.51.100.9/120", "203.0.113.10", "0.0.0.0/0"},
		}, nil, nil)
		defer cache.Close()

		got, src := resolveOutboundIPs(ctx, &app.Runtime{
			DeploymentConfig: cache,
			OutboundIPDetector: &iputil.OutboundIPDetector{
				URL:        srv.URL,
				HTTPClient: srv.Client(),
			},
		})
		want := []string{"203.0.113.10", "198.51.100.0/24"}
		if !slices.Equal(got, want) || src != billing.OutboundIPsSourceConfigured {
			t.Fatalf("resolveOutboundIPs = (%v, %q), want (%v, %q)", got, src, want, billing.OutboundIPsSourceConfigured)
		}
		if detectorCalls.Load() != 0 {
			t.Fatalf("detector must not be called when outbound_ips is configured; got %d calls", detectorCalls.Load())
		}
	})

	t.Run("unset outbound_ips falls back to detected public IPv4 with source detected", func(t *testing.T) {
		var detectorCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			detectorCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "fl=21f\nh=1.1.1.1\nip=198.51.100.42\n")
		}))
		defer srv.Close()

		rt := &app.Runtime{
			Config: &billing.Config{},
			OutboundIPDetector: &iputil.OutboundIPDetector{
				URL:        srv.URL,
				HTTPClient: srv.Client(),
			},
		}
		got, src := resolveOutboundIPs(ctx, rt)
		want := []string{"198.51.100.42"}
		if !slices.Equal(got, want) || src != billing.OutboundIPsSourceDetected {
			t.Fatalf("resolveOutboundIPs = (%v, %q), want (%v, %q)", got, src, want, billing.OutboundIPsSourceDetected)
		}
		if detectorCalls.Load() != 1 {
			t.Fatalf("expected 1 detector call, got %d", detectorCalls.Load())
		}
	})

	t.Run("unset outbound_ips fails open when detector errors", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer srv.Close()

		rt := &app.Runtime{
			Config: &billing.Config{},
			OutboundIPDetector: &iputil.OutboundIPDetector{
				URL:        srv.URL,
				HTTPClient: srv.Client(),
			},
		}
		if got, src := resolveOutboundIPs(ctx, rt); got != nil || src != "" {
			t.Fatalf("resolveOutboundIPs(failing detector) = (%v, %q), want (nil, \"\")", got, src)
		}
	})

	t.Run("wire serialization omits fields when empty and preserves outbound_ips_source when set", func(t *testing.T) {
		emptyJSON, err := json.Marshal(billing.MerchantConfigurationState{DisplayName: "Acme"})
		if err != nil {
			t.Fatal(err)
		}
		var raw map[string]any
		if err := json.Unmarshal(emptyJSON, &raw); err != nil {
			t.Fatal(err)
		}
		if _, exists := raw["outbound_ips"]; exists {
			t.Fatalf("expected outbound_ips omitted when empty, got %v", raw["outbound_ips"])
		}
		if _, exists := raw["outbound_ips_source"]; exists {
			t.Fatalf("expected outbound_ips_source omitted when empty, got %v", raw["outbound_ips_source"])
		}

		for _, tc := range []struct {
			ips []string
			src billing.OutboundIPsSource
		}{
			{[]string{"203.0.113.10", "198.51.100.0/24"}, billing.OutboundIPsSourceConfigured},
			{[]string{"198.51.100.42"}, billing.OutboundIPsSourceDetected},
		} {
			popJSON, err := json.Marshal(billing.MerchantConfigurationState{
				DisplayName:       "Acme",
				OutboundIPs:       tc.ips,
				OutboundIPsSource: tc.src,
			})
			if err != nil {
				t.Fatal(err)
			}
			var decoded billing.MerchantConfigurationState
			if err := json.Unmarshal(popJSON, &decoded); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(decoded.OutboundIPs, tc.ips) || decoded.OutboundIPsSource != tc.src {
				t.Fatalf("decoded = (%v, %q), want (%v, %q)", decoded.OutboundIPs, decoded.OutboundIPsSource, tc.ips, tc.src)
			}
		}
	})
}
