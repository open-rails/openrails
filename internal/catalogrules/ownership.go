package catalogrules

import "github.com/open-rails/openrails/catalog"

// OwnershipPrice is what derivation reads of one live price.
type OwnershipPrice struct {
	Recurring      bool
	AccessDuration bool
}

// DeriveOwnership is a product's rule: unique whenever any live price is
// recurring; otherwise the declared one, else consumable for a one-time credit
// product, extend when every live price is one-time with an access duration,
// unique otherwise.
func DeriveOwnership(declared catalog.Ownership, walletGrant bool, prices []OwnershipPrice) catalog.Ownership {
	for _, p := range prices {
		if p.Recurring {
			return catalog.OwnershipUnique
		}
	}
	if declared != "" {
		return declared
	}
	if walletGrant {
		return catalog.OwnershipConsumable
	}
	extend := len(prices) > 0
	for _, p := range prices {
		if !p.AccessDuration {
			extend = false
		}
	}
	if extend {
		return catalog.OwnershipExtend
	}
	return catalog.OwnershipUnique
}
