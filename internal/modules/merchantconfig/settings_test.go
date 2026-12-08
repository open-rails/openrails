package merchantconfig

import (
	"strings"
	"testing"

	"github.com/open-rails/openrails/billing"
)

func TestAddressesAreOneMailbox(t *testing.T) {
	for _, bad := range []string{"ops@alpha.example, other@else.example", "Ops <ops@alpha.example>, x@y.example", "ops", "ops@alpha.example\r\nBcc: x@y.example", strings.Repeat("a", 310) + "@alpha.example"} {
		if _, err := Normalize("Alpha", billing.MerchantSettings{Profile: &billing.MerchantProfile{FromEmail: bad}}); err == nil || err.Error() != "profile.from_email must be one email address" {
			t.Errorf("from_email %q: %v", bad, err)
		}
	}
	got, err := Normalize("Alpha", billing.MerchantSettings{Profile: &billing.MerchantProfile{FromEmail: `"Alpha Billing" <billing@alpha.example>`}})
	if err != nil || got.Config.Profile.FromEmail != "billing@alpha.example" {
		t.Fatalf("a mailbox, named or bare, is its address: %+v %v", got.Config, err)
	}
}

func TestSettingsDayBounds(t *testing.T) {
	okDays := maxSettingDays
	if _, err := Normalize("Alpha", billing.MerchantSettings{
		RepriceNoticeWindowDays: &okDays,
		UsageBilling: &billing.UsageBillingSettings{
			Currencies: []billing.UsageBillingCurrency{{Currency: "USD", DelinquencyGraceDays: &okDays}},
		},
	}); err != nil {
		t.Fatalf("maxSettingDays (%d) should be accepted: %v", okDays, err)
	}
	for _, bad := range []int{-1, maxSettingDays + 1, 106752} {
		days := bad
		if _, err := Normalize("Alpha", billing.MerchantSettings{RepriceNoticeWindowDays: &days}); err == nil {
			t.Errorf("reprice_notice_window_days=%d: expected error", bad)
		}
		if _, err := Normalize("Alpha", billing.MerchantSettings{
			UsageBilling: &billing.UsageBillingSettings{
				Currencies: []billing.UsageBillingCurrency{{Currency: "USD", DelinquencyGraceDays: &days}},
			},
		}); err == nil {
			t.Errorf("delinquency_grace_days=%d: expected error", bad)
		}
	}
}
