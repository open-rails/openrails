package entitlementrules

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
)

func TestValidateCheck(t *testing.T) {
	cid := billing.CustomerID(uuid.New())

	if err := ValidateCheck(billing.CheckEntitlementsParams{CustomerID: cid, Entitlements: []string{"pro"}}); err != nil {
		t.Fatalf("valid key check failed: %v", err)
	}
	if err := ValidateCheck(billing.CheckEntitlementsParams{CustomerID: cid, Prefixes: []string{"doc:"}, PrefixLimit: 10}); err != nil {
		t.Fatalf("valid prefix check failed: %v", err)
	}
	if err := ValidateCheck(billing.CheckEntitlementsParams{Entitlements: []string{"pro"}}); err == nil {
		t.Fatal("expected error for zero customer_id")
	}
	if err := ValidateCheck(billing.CheckEntitlementsParams{CustomerID: cid}); err == nil {
		t.Fatal("expected error when neither entitlements nor prefixes given")
	}
	if err := ValidateCheck(billing.CheckEntitlementsParams{CustomerID: cid, Entitlements: []string{"   "}}); err == nil {
		t.Fatal("expected error for blank entitlement key")
	}
	if err := ValidateCheck(billing.CheckEntitlementsParams{CustomerID: cid, Entitlements: []string{"a\x00b"}}); err == nil {
		t.Fatal("expected error for NUL byte in entitlement key")
	}
	if err := ValidateCheck(billing.CheckEntitlementsParams{CustomerID: cid, Entitlements: []string{strings.Repeat("a", syntax.MaxEntitlementKeyBytes+1)}}); err == nil {
		t.Fatal("expected error for oversized entitlement key")
	}
	if err := ValidateCheck(billing.CheckEntitlementsParams{CustomerID: cid, Prefixes: []string{"doc: "}}); err == nil {
		t.Fatal("expected error for prefix ending in space")
	}
	if err := ValidateCheck(billing.CheckEntitlementsParams{CustomerID: cid, Prefixes: []string{"doc:", "doc:"}}); err == nil {
		t.Fatal("expected error for duplicate prefix")
	}
	if err := ValidateCheck(billing.CheckEntitlementsParams{CustomerID: cid, Prefixes: []string{"doc:"}, PrefixLimit: -1}); err == nil {
		t.Fatal("expected error for negative prefix_limit")
	}
	if err := ValidateCheck(billing.CheckEntitlementsParams{CustomerID: cid, Prefixes: []string{"doc:"}, PrefixLimit: billing.MaxHeldEntitlements + 1}); err == nil {
		t.Fatal("expected error for oversized prefix_limit")
	}
}
