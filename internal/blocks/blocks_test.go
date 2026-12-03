package blocks

import (
	"testing"

	"github.com/google/uuid"
)

func TestCauseKeys(t *testing.T) {
	psp := uuid.MustParse("0190a5d8-0000-7000-8000-000000000001")
	for _, c := range []struct {
		cause      Cause
		key        string
		kind       Kind
		owner      Owner
		everywhere bool
		finding    string
	}{
		{MerchantReadonly, "merchant.readonly", KindReadonly, OwnerOperator, false, "hold.controls"},
		{MerchantLimited, "merchant.limited", KindLimited, OwnerOperator, false, "hold.controls"},
		{MerchantRebills, "merchant.rebills", KindRebills, OwnerOperator, false, "hold.controls"},
		{MerchantDestructive, "merchant.destructive", KindDestructive, OwnerOperator, false, "hold.controls"},
		{Breaker("merchant:" + psp.String()), "breaker:merchant:" + psp.String(), KindBreaker, OwnerOperator, false, "hold.breaker"},
		{Breaker("deployment"), "breaker:deployment", KindBreaker, OwnerOperator, true, "hold.breaker"},
		{Breaker("cleanup:deployment"), "breaker:cleanup:deployment", KindBreaker, OwnerOperator, true, "hold.breaker"},
		{PSPCredentials(psp), "psp.credentials:" + psp.String(), KindPSPCredentials, OwnerOperator, false, "hold.psp_credentials"},
		{PSPUnavailable(psp), "psp.unavailable:" + psp.String(), KindPSPUnavailable, OwnerTime, false, ""},
		{PriceUnmapped(psp, "plan:gold"), "price.unmapped:" + psp.String() + ":plan:gold", KindPriceUnmapped, OwnerOperator, false, "orphan.unplaced"},
		{CustomerUnlinked(psp, "cus_1"), "customer.unlinked:" + psp.String() + ":cus_1", KindCustomerUnlinked, OwnerOperator, false, "orphan.unplaced"},
		{ChargeUnknown(psp, "ch_1"), "charge.unknown:" + psp.String() + ":ch_1", KindChargeUnknown, OwnerOperator, false, "orphan.unplaced"},
		{SubscriptionUnknown(psp, "sub_1"), "subscription.unknown:" + psp.String() + ":sub_1", KindSubscriptionUnknown, OwnerOperator, false, "orphan.unplaced"},
		{SolanaPlanOwner("Crank1"), "solana.plan_owner:Crank1", KindSolanaPlanOwner, OwnerOperator, false, "solana.cranker"},
	} {
		if string(c.cause) != c.key {
			t.Errorf("%s: key %s", c.key, c.cause)
		}
		parsed, err := Parse(c.key)
		if err != nil || parsed != c.cause {
			t.Errorf("%s: parsed %q, %v", c.key, parsed, err)
		}
		if parsed.Kind() != c.kind || parsed.Owner() != c.owner || parsed.Everywhere() != c.everywhere || parsed.IncidentType() != c.finding {
			t.Errorf("%s: kind %s owner %s everywhere %t incident %q", c.key, parsed.Kind(), parsed.Owner(), parsed.Everywhere(), parsed.IncidentType())
		}
		if got, ok := parsed.PSP(); ok != (c.kind != KindReadonly && c.kind != KindLimited && c.kind != KindRebills && c.kind != KindDestructive && c.kind != KindBreaker && c.kind != KindSolanaPlanOwner) || ok && got != psp {
			t.Errorf("%s: psp %s %t", c.key, got, ok)
		}
	}
	for _, bad := range []string{"", "merchant", "merchant.writes", "merchant.readonly:x", "breaker", "breaker:", "psp.credentials:not-a-uuid", "price.unmapped:" + psp.String(), "charge.unknown:" + psp.String() + ":", "solana.plan_owner", "solana.plan_owner:", "unknown:x"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}
