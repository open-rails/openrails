package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestValidateRemoteServerURLTLSGuard(t *testing.T) {
	allowed := []string{
		"https://billing.example.com",
		"https://billing.example.com:8443/api",
		"http://localhost:3053",
		"http://LOCALHOST:3053",
		"http://127.0.0.1:3053",
		"http://[::1]:3053",
	}
	for _, raw := range allowed {
		if _, err := validateRemoteServerURL(raw); err != nil {
			t.Errorf("validateRemoteServerURL(%q) unexpected error: %v", raw, err)
		}
	}

	rejected := []string{
		"http://billing.example.com",
		"http://10.0.0.5:3053",
		"http://192.168.1.10:3053",
		"ftp://billing.example.com",
		"billing.example.com",
		"https://user:pass@billing.example.com",
		"https://billing.example.com?foo=bar",
		"https://billing.example.com?",
		"https://billing.example.com#frag",
		"",
	}
	for _, raw := range rejected {
		if _, err := validateRemoteServerURL(raw); err == nil {
			t.Errorf("validateRemoteServerURL(%q) = nil, want error", raw)
		}
	}

	// remoteDeploymentConfigGET must refuse non-loopback HTTP before reading tokenFile.
	_, err := remoteDeploymentConfigGET(context.Background(), "http://billing.example.com", "/nonexistent/token/file", "/v1/deployment/configuration", nil)
	if err == nil || !strings.Contains(err.Error(), "plaintext HTTP") {
		t.Fatalf("expected plaintext HTTP refusal before reading token file, got %v", err)
	}
}

func TestRemoteDeploymentConfigGETRefusesRedirects(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal", http.StatusFound)
	}))
	defer redirector.Close()

	tokFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokFile, []byte("secret-root-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := remoteDeploymentConfigGET(context.Background(), redirector.URL, tokFile, "/v1/deployment/configuration", nil)
	if err == nil || !strings.Contains(err.Error(), "returned 302") {
		t.Fatalf("expected 302 refusal without following redirect, got %v", err)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target received %d hits; bearer token must never follow redirects", targetHits.Load())
	}
}
