package vault

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	vaultapi "github.com/hashicorp/vault/api"
)

func TestTransitAdapterAvailableChecksCapabilitiesAndCaches(t *testing.T) {
	newClient := func(t *testing.T, handler http.Handler) *vaultapi.Client {
		t.Helper()
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		cfg := vaultapi.DefaultConfig()
		cfg.Address = srv.URL
		c, err := vaultapi.NewClient(cfg)
		if err != nil {
			t.Fatal(err)
		}
		c.SetToken("test-token")
		return c
	}

	t.Run("mount_present_but_missing_write_capability_returns_false", func(t *testing.T) {
		c := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1/sys/mounts":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"transit/": map[string]any{"type": "transit"},
					},
				})
			case "/v1/sys/capabilities-self":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"transit/keys/openrails-solana-cranker-probe": []string{"read"},
						"transit/sign/openrails-solana-cranker-probe": []string{"update"},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		adapter := NewTransitAdapter(c, "transit")
		if adapter.Available(context.Background()) {
			t.Fatal("expected Available()=false when token only has read capability on transit keys")
		}
	})

	t.Run("missing_read_or_sign_capability_returns_false", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			caps map[string]any
		}{
			{
				name: "missing_key_read",
				caps: map[string]any{
					"transit/keys/openrails-solana-cranker-probe": []string{"create"},
					"transit/sign/openrails-solana-cranker-probe": []string{"update"},
				},
			},
			{
				name: "missing_sign_update",
				caps: map[string]any{
					"transit/keys/openrails-solana-cranker-probe": []string{"create", "read"},
					"transit/sign/openrails-solana-cranker-probe": []string{"deny"},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/v1/sys/mounts":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"data": map[string]any{
								"transit/": map[string]any{"type": "transit"},
							},
						})
					case "/v1/sys/capabilities-self":
						_ = json.NewEncoder(w).Encode(map[string]any{"data": tc.caps})
					default:
						http.NotFound(w, r)
					}
				}))
				adapter := NewTransitAdapter(c, "transit")
				if adapter.Available(context.Background()) {
					t.Fatalf("%s: expected Available()=false", tc.name)
				}
			})
		}
	})

	t.Run("mount_and_full_capabilities_returns_true_and_caches", func(t *testing.T) {
		var calls atomic.Int32
		c := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1/sys/mounts":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"transit/": map[string]any{"type": "transit"},
					},
				})
			case "/v1/sys/capabilities-self":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"transit/keys/openrails-solana-cranker-probe": []string{"create", "read"},
						"transit/sign/openrails-solana-cranker-probe": []string{"update"},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		adapter := NewTransitAdapter(c, "transit")
		if !adapter.Available(context.Background()) {
			t.Fatal("expected Available()=true")
		}
		firstCalls := calls.Load()
		if firstCalls == 0 {
			t.Fatal("expected initial probe HTTP calls")
		}
		if !adapter.Available(context.Background()) {
			t.Fatal("expected cached Available()=true")
		}
		if calls.Load() != firstCalls {
			t.Fatalf("expected cached Available() to make 0 extra HTTP calls (got %d vs %d)", calls.Load(), firstCalls)
		}
	})
}

func TestTransitAdapterKeyValidationAndEd25519Assertions(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/transit/keys/rsa-key":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"type":           "rsa-2048",
					"latest_version": 1,
					"keys": map[string]any{
						"1": map[string]any{"public_key": base64.StdEncoding.EncodeToString(make([]byte, 32))},
					},
				},
			})
		case "/v1/transit/keys/short-pub":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"type":           "ed25519",
					"latest_version": 1,
					"keys": map[string]any{
						"1": map[string]any{"public_key": base64.StdEncoding.EncodeToString(make([]byte, 16))},
					},
				},
			})
		case "/v1/transit/keys/denied-read":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"errors": []string{"permission denied"}})
		case "/v1/transit/keys/good-ed25519":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"type":           "ed25519",
					"latest_version": 1,
					"keys": map[string]any{
						"1": map[string]any{"public_key": base64.StdEncoding.EncodeToString(make([]byte, ed25519.PublicKeySize))},
					},
				},
			})
		case "/v1/transit/sign/bad-sig":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"signature": "vault:v1:" + base64.StdEncoding.EncodeToString(make([]byte, 12)),
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	cfg := vaultapi.DefaultConfig()
	cfg.Address = srv.URL
	c, err := vaultapi.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.SetToken("test-token")
	adapter := NewTransitAdapter(c, "transit")

	// Path traversal / unsafe key names must be rejected before making any HTTP call.
	for _, bad := range []string{"", ".", "..", "a/b", `a\b`, "a..b", "k?x=1", "k#frag", "k%2f1", "k space"} {
		if _, err := adapter.CreateEd25519Key(context.Background(), bad); err == nil {
			t.Errorf("CreateEd25519Key(%q) = nil, want error", bad)
		}
		if _, err := adapter.PublicKey(context.Background(), bad); err == nil {
			t.Errorf("PublicKey(%q) = nil, want error", bad)
		}
		if _, err := adapter.Sign(context.Background(), bad, []byte("msg")); err == nil {
			t.Errorf("Sign(%q) = nil, want error", bad)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 Vault HTTP requests for invalid key names, got %d", hits.Load())
	}

	if _, err := adapter.PublicKey(context.Background(), "rsa-key"); err == nil {
		t.Fatal("expected PublicKey to reject non-ed25519 key type")
	}
	if _, err := adapter.PublicKey(context.Background(), "short-pub"); err == nil {
		t.Fatal("expected PublicKey to reject non-32-byte public key")
	}
	if _, err := adapter.PublicKey(context.Background(), "denied-read"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected PublicKey 403 to wrap ErrUnavailable, got %v", err)
	}
	if pub, err := adapter.PublicKey(context.Background(), "good-ed25519"); err != nil || len(pub) != ed25519.PublicKeySize {
		t.Fatalf("expected valid 32-byte ed25519 public key, got len=%d err=%v", len(pub), err)
	}
	if _, err := adapter.Sign(context.Background(), "bad-sig", []byte("msg")); err == nil {
		t.Fatal("expected Sign to reject non-64-byte signature")
	}
}
