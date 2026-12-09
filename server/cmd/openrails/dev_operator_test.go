package main

import (
	"os"
	"regexp"
	"testing"

	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/iam"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/server/internal/controlplane"
)

// The account run-server guards is the one `task dev` seeds.
func TestTheGuardedOperatorIsTheOneTaskDevSeeds(t *testing.T) {
	raw, err := os.ReadFile("../../../Taskfile.yaml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s+DEV_OPERATOR_EMAIL:\s*(\S+)\s*$`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("Taskfile.yaml names no DEV_OPERATOR_EMAIL")
	}
	if string(m[1]) != devOperatorEmail {
		t.Fatalf("Taskfile.yaml's DEV_OPERATOR_EMAIL is %s, want %s", m[1], devOperatorEmail)
	}
}

func TestValidateDevMode(t *testing.T) {
	cases := []struct {
		name      string
		host      string
		publicURL string
		wantErr   bool
	}{
		{name: "ipv4 loopback and localhost", host: "127.0.0.1", publicURL: "http://localhost:3054"},
		{name: "ipv4 loopback and 127.0.0.1", host: "127.0.0.1", publicURL: "http://127.0.0.1:3053"},
		{name: "ipv6 loopback and ipv6 url", host: "::1", publicURL: "http://[::1]:3054"},
		{name: "https localhost", host: "127.0.0.1", publicURL: "https://localhost:3054"},
		{name: "wildcard host refused", host: "0.0.0.0", publicURL: "http://localhost:3054", wantErr: true},
		{name: "non-loopback host refused", host: "10.0.0.5", publicURL: "http://localhost:3054", wantErr: true},
		{name: "hostname host refused", host: "localhost", publicURL: "http://localhost:3054", wantErr: true},
		{name: "tunnel public url refused", host: "127.0.0.1", publicURL: "https://openrails-dev.ngrok.app", wantErr: true},
		{name: "prod public url refused", host: "127.0.0.1", publicURL: "https://billing.example.com", wantErr: true},
		{name: "empty public url refused", host: "127.0.0.1", publicURL: "", wantErr: true},
		{name: "userinfo public url refused", host: "127.0.0.1", publicURL: "http://user@localhost:3054", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateDevMode(tc.host, tc.publicURL)
			if tc.wantErr && err == nil {
				t.Fatalf("validateDevMode(%q, %q) = nil, want error", tc.host, tc.publicURL)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("validateDevMode(%q, %q) = %v, want nil", tc.host, tc.publicURL, err)
			}
		})
	}
}

func TestDevModeDisablesTwoFactor(t *testing.T) {
	cfg := billing.DefaultConfig()
	cfg.PublicURL = "http://localhost:3054"

	prod, err := controlplane.AuthKit(&cfg, controlplane.Options{Console: true})
	if err != nil {
		t.Fatalf("controlplane.AuthKit prod: %v", err)
	}
	if prod.TwoFactor != iam.TwoFactorRequired {
		t.Fatalf("default TwoFactor = %q, want %q", prod.TwoFactor, iam.TwoFactorRequired)
	}

	dev, err := controlplane.AuthKit(&cfg, controlplane.Options{
		Console: true,
		Configure: func(a *authkit.Config) {
			a.TwoFactor = iam.TwoFactorDisabled
		},
	})
	if err != nil {
		t.Fatalf("controlplane.AuthKit dev: %v", err)
	}
	if dev.TwoFactor != iam.TwoFactorDisabled {
		t.Fatalf("dev TwoFactor = %q, want %q", dev.TwoFactor, iam.TwoFactorDisabled)
	}
}
