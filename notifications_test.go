package openrails

import (
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
)

// A host's channel takes its own merchant's notices only, and addresses the
// host's own users and the listed issuers' customers, issuers compared exactly.
func TestNotificationsVerifyIssuerBeforeMappingAccount(t *testing.T) {
	merchant := billing.MerchantID(uuid.New())
	channel := hostNotices{Notifications(stub{}, merchant, "https://accounts.example")}.Channel(merchant)
	if channel == nil {
		t.Fatal("the merchant's own channel is missing")
	}
	for _, tc := range []struct {
		name, issuer string
		deliver      bool
	}{
		{"native", "", true},
		{"explicit-issuer", "https://accounts.example", true},
		{"foreign-same-uuid", "https://untrusted.example", false},
		{"issuer-is-exact", "https://accounts.example/", false},
	} {
		if got := channel.Addresses(tc.issuer); got != tc.deliver {
			t.Errorf("%s: addresses %v, want %v", tc.name, got, tc.deliver)
		}
	}
	if other := (hostNotices{Notifications(stub{}, merchant)}).Channel(billing.MerchantID(uuid.New())); other != nil {
		t.Fatal("another merchant reached the merchant's publisher")
	}
	if unbound := (hostNotices{Notifications(stub{}, billing.MerchantID{})}).Channel(merchant); unbound != nil {
		t.Fatal("a channel bound to no merchant took one")
	}
}
