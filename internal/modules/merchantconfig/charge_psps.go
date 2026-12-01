package merchantconfig

import (
	"fmt"
	"strings"

	"github.com/open-rails/openrails/billing"
)

// MaxChargePSPs bounds settings.charge_psps.
const MaxChargePSPs = 20

// ChargePSPs are the card PSPs new card charges go to, in order; none means
// every armed card PSP.
func ChargePSPs(settings billing.MerchantSettings) []string {
	return settings.ChargePSPs
}

func validateChargePSPs(settings billing.MerchantSettings) error {
	if len(settings.ChargePSPs) > MaxChargePSPs {
		return fmt.Errorf("charge_psps lists at most %d PSPs", MaxChargePSPs)
	}
	seen := map[string]bool{}
	for _, key := range settings.ChargePSPs {
		if key == "" || strings.TrimSpace(key) != key {
			return fmt.Errorf("charge_psps must list PSP keys")
		}
		if seen[key] {
			return fmt.Errorf("charge_psps lists %q twice", key)
		}
		seen[key] = true
	}
	return nil
}
