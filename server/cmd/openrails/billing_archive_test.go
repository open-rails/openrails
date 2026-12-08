package main

import (
	"testing"

	"github.com/open-rails/openrails/billing"
)

func TestValidateBillingPrepareTarget(t *testing.T) {
	tests := []struct {
		name        string
		unbound     bool
		slug        string
		environment string
		ownerID     string
		wantEnv     billing.MerchantEnvironment
		wantErr     bool
	}{
		{
			name:        "unbound default live",
			unbound:     true,
			slug:        "acme",
			environment: "",
			wantEnv:     billing.MerchantEnvironmentLive,
		},
		{
			name:        "unbound explicit test",
			unbound:     true,
			slug:        "acme",
			environment: "test",
			wantEnv:     billing.MerchantEnvironmentTest,
		},
		{
			name:        "hosted explicit test",
			unbound:     false,
			slug:        "acme",
			environment: "test",
			ownerID:     "owner-1",
			wantEnv:     billing.MerchantEnvironmentTest,
		},
		{
			name:        "invalid environment refused",
			unbound:     true,
			slug:        "acme",
			environment: "sandbox",
			wantErr:     true,
		},
		{
			name:        "missing slug refused",
			unbound:     true,
			slug:        "",
			environment: "live",
			wantErr:     true,
		},
		{
			name:        "unbound with owner refused",
			unbound:     true,
			slug:        "acme",
			environment: "live",
			ownerID:     "owner-1",
			wantErr:     true,
		},
		{
			name:        "hosted without owner refused",
			unbound:     false,
			slug:        "acme",
			environment: "live",
			wantErr:     true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateBillingPrepareTarget(tc.unbound, tc.slug, tc.environment, tc.ownerID)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got env=%q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.wantEnv {
				t.Fatalf("got env=%q, want %q", got, tc.wantEnv)
			}
		})
	}
}
