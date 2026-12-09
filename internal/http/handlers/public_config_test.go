package handlers

import (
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
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/shared/iputil"
)

func TestPublicConfigDocumentExposesPublicURLAndFiltersPreviousSlots(t *testing.T) {
	t.Run("configured public_url trimmed of whitespace and trailing slash", func(t *testing.T) {
		rt := &app.Runtime{Config: &billing.Config{PublicURL: "  https://billing.example.com/api/  "}}
		doc := PublicConfigDocument(rt, billing.Capabilities{})
		if doc.PublicURL != "https://billing.example.com/api" {
			t.Fatalf("PublicURL = %q, want %q", doc.PublicURL, "https://billing.example.com/api")
		}
		for _, r := range doc.Rails {
			for _, key := range []string{"webhook_signing_secret_previous", "webhook_token_previous"} {
				if slices.Contains(r.CredentialKeys, key) {
					t.Errorf("rail %s advertised non-API credential key %q", r.Rail, key)
				}
			}
		}
	})

	t.Run("unset public_url omitted on wire", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/config", nil)
		r := httprequest.New(slog.Default(), rec, req, &app.Runtime{Config: &billing.Config{}})
		GetPublicConfig(billing.Capabilities{})(r)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var raw map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if _, exists := raw["public_url"]; exists {
			t.Fatalf("expected public_url to be omitted when unset, got %v", raw["public_url"])
		}
	})

	t.Run("localhost public_url exposed verbatim on wire so UI can warn", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/config", nil)
		r := httprequest.New(slog.Default(), rec, req, &app.Runtime{Config: &billing.Config{PublicURL: "http://localhost:8080/"}})
		GetPublicConfig(billing.Capabilities{})(r)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var doc billing.PublicConfig
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if doc.PublicURL != "http://localhost:8080" {
			t.Fatalf("PublicURL = %q, want %q", doc.PublicURL, "http://localhost:8080")
		}
	})

	t.Run("unsafe or malformed public_url values are omitted", func(t *testing.T) {
		for name, rawURL := range map[string]string{
			"userinfo":        "https://user:pass@billing.example.com",
			"query string":    "https://billing.example.com?api_key=secret",
			"empty query":     "https://billing.example.com?",
			"fragment":        "https://billing.example.com#secret",
			"postgres scheme": "postgres://app:pass@db.example.com:5432/openrails",
			"js scheme":       "javascript:alert(1)",
			"relative path":   "/billing",
			"unparseable":     "://not a valid url",
		} {
			t.Run(name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/v1/config", nil)
				r := httprequest.New(slog.Default(), rec, req, &app.Runtime{Config: &billing.Config{PublicURL: rawURL}})
				GetPublicConfig(billing.Capabilities{})(r)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200", rec.Code)
				}
				var raw map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
					t.Fatalf("unmarshal response: %v", err)
				}
				if _, exists := raw["public_url"]; exists {
					t.Fatalf("expected unsafe public_url %q to be omitted, got %v", rawURL, raw["public_url"])
				}
			})
		}
	})

	t.Run("outbound_ips and outbound_ips_source never exposed on public /v1/config and detector is never called", func(t *testing.T) {
		var detectorCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			detectorCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintln(w, "ip=198.51.100.42")
		}))
		defer srv.Close()

		cache := deploymentdocs.NewCache(slog.New(slog.DiscardHandler), billing.Config{
			OutboundIPs: []string{"203.0.113.10", "198.51.100.0/24"},
		}, nil, nil)
		defer cache.Close()

		for _, rt := range []*app.Runtime{
			{
				Config:           &billing.Config{OutboundIPs: []string{"203.0.113.10"}},
				DeploymentConfig: cache,
			},
			{
				Config: &billing.Config{},
				OutboundIPDetector: &iputil.OutboundIPDetector{
					URL:        srv.URL,
					HTTPClient: srv.Client(),
				},
			},
		} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/v1/config", nil)
			r := httprequest.New(slog.Default(), rec, req, rt)
			GetPublicConfig(billing.Capabilities{})(r)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			var raw map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}
			if _, exists := raw["outbound_ips"]; exists {
				t.Fatalf("expected outbound_ips to stay off public /v1/config, got %v", raw["outbound_ips"])
			}
			if _, exists := raw["outbound_ips_source"]; exists {
				t.Fatalf("expected outbound_ips_source to stay off public /v1/config, got %v", raw["outbound_ips_source"])
			}
		}
		if detectorCalls.Load() != 0 {
			t.Fatalf("public /v1/config must never invoke OutboundIPDetector; got %d calls", detectorCalls.Load())
		}
	})
}
