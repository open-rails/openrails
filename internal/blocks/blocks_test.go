package blocks

import (
	"testing"

	"github.com/google/uuid"
)

func TestCauseKeys(t *testing.T) {
	psp := uuid.MustParse("0190a5d8-0000-7000-8000-000000000001")
	for _, c := range []struct {
		cause Cause
		key   string
		kind  Kind
	}{
		{PriceUnmapped(psp, "plan:gold"), "price.unmapped:" + psp.String() + ":plan:gold", KindPriceUnmapped},
		{CustomerUnlinked(psp, "cus_1"), "customer.unlinked:" + psp.String() + ":cus_1", KindCustomerUnlinked},
		{ChargeUnknown(psp, "ch_1"), "charge.unknown:" + psp.String() + ":ch_1", KindChargeUnknown},
		{SubscriptionUnknown(psp, "sub_1"), "subscription.unknown:" + psp.String() + ":sub_1", KindSubscriptionUnknown},
	} {
		if string(c.cause) != c.key {
			t.Errorf("%s: key %s", c.key, c.cause)
		}
		parsed, err := Parse(c.key)
		if err != nil || parsed != c.cause || parsed.Kind() != c.kind || parsed.IncidentType() != "orphan.unplaced" {
			t.Errorf("%s: parsed %q kind %s, %v", c.key, parsed, parsed.Kind(), err)
		}
		if got, ok := parsed.PSP(); !ok || got != psp {
			t.Errorf("%s: psp %s %t", c.key, got, ok)
		}
	}
	for _, bad := range []string{"", "merchant.readonly", "breaker:deployment", "psp.credentials:" + psp.String(), "price.unmapped:not-a-uuid:x", "price.unmapped:" + psp.String(), "charge.unknown:" + psp.String() + ":", "unknown:x"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}
