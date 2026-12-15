package checkout

import (
	"strings"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	solanatokens "github.com/open-rails/openrails/internal/modules/solana/tokens"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

func purchaseModeForRail(price *models.Price, rail string) models.PurchaseKind {
	_ = rail
	if price != nil && price.IsRecurring() {
		return models.PurchaseSubscription
	}
	return models.PurchaseOneOff
}

// railSkipReason reports why this PSP cannot serve the price under
// mode, or "" when it can. It is the one readiness verdict behind both the
// option list and routing's fallback classes, so they never disagree. Which
// sale kinds a rail supports is the rail registry's capability.
func (s *Collector) railSkipReason(price *models.Price, product *models.Product, target railTarget, providerConfig *config.ResolvedPSP, mode models.PurchaseKind) string {
	price = priceForPurchaseTarget(price, target)
	if price == nil || providerConfig == nil {
		return models.PSPRoutingSkipNotArmed
	}
	rail := models.Rail(target.Rail)
	if _, known := rails.Lookup(rail); !known {
		return models.PSPRoutingSkipUnknownSelector
	}
	if (rail == models.RailNMI || rail == models.RailStripe) && !price.SellsVia(catalog.SellViaCard) && !price.ProviderOwned ||
		rail == models.RailSolana && !price.SellsVia(catalog.SellViaSolana) {
		return models.PSPRoutingSkipNotSoldVia
	}
	if rail == models.RailStripe || rail == models.RailNMI || rail == models.RailCCBill {
		if err := moneyutil.RequireFiatCurrency(price.Currency); err != nil {
			return models.PSPRoutingSkipCurrencyUnsupported
		}
	}
	// Customer-selected deposits execute through the existing card-sale
	// intent, whose frozen amount is honored by NMI and Stripe.
	if price.CustomerAmount != nil && rail != models.RailNMI && rail != models.RailStripe {
		return models.PSPRoutingSkipModeUnsupported
	}
	subscription := mode == models.PurchaseSubscription
	if subscription && (price.Amount <= 0 || !price.IsRecurring() || price.ProviderOwned && price.RecurringCycleHours() == nil) {
		return models.PSPRoutingSkipModeUnsupported
	}
	if !price.ProviderOwned && price.BillingIntervalMonths != nil && rail != models.RailStripe && rail != models.RailNMI {
		return models.PSPRoutingSkipModeUnsupported
	}
	if !rails.CanSellNew(rail, subscription) {
		return models.PSPRoutingSkipModeUnsupported
	}
	if subscription && product != nil && product.CreditGrant != nil && !rails.SupportsRecurringCreditGrant(rail) {
		return models.PSPRoutingSkipModeUnsupported
	}
	// A provider price sells only through its own provider, and only CCBill
	// still sells new ones; ours never sell through CCBill.
	if price.ProviderOwned {
		if _, link, ok := price.ProviderLink(); !ok || rail != models.RailCCBill || link[models.RailKeyRail] != string(rail) {
			return models.PSPRoutingSkipProviderPrice
		}
	} else if rail == models.RailCCBill {
		return models.PSPRoutingSkipLinkMissing
	}
	if s.deps.pspDisarmed != nil && target.Scope != nil && s.deps.pspDisarmed(target.Scope.ID) {
		return models.PSPRoutingSkipPostureDisarmed
	}
	link := pspLinkForTarget(price, target)
	switch rail {
	case models.RailStripe:
		if providerConfig.Stripe == nil || strings.TrimSpace(providerConfig.Stripe.SecretKey) == "" {
			return models.PSPRoutingSkipCredentialsMissing
		}
		return ""
	case models.RailNMI:
		// A one-time NMI sale is a direct gateway charge on the tokenized or
		// vaulted card: an armed PSP is enough, no provider plan.
		if providerConfig.NMI == nil || strings.TrimSpace(providerConfig.NMI.SecurityKey) == "" {
			return models.PSPRoutingSkipCredentialsMissing
		}
		return ""
	case models.RailCCBill:
		// A subscription sold on the price's own FlexForm, its link signed
		// with the target subaccount's salt.
		if _, err := moneyutil.NativeToRailMinorExact(price.Currency, price.Amount); err != nil {
			return models.PSPRoutingSkipModeUnsupported
		}
		if providerConfig.CCBill == nil {
			return models.PSPRoutingSkipCredentialsMissing
		}
		if strings.TrimSpace(link[models.RailKeyCCBillFlexID]) == "" {
			return models.PSPRoutingSkipLinkMissing
		}
		subacc := strings.TrimSpace(link[models.RailKeyCCBillClientSubacc])
		if subacc == "" {
			if providerConfig.CCBill.DefaultSalt() == "" {
				return models.PSPRoutingSkipCredentialsMissing
			}
		} else if providerConfig.CCBill.SaltFor(subacc) == "" {
			return models.PSPRoutingSkipCredentialsMissing
		}
		return ""
	case models.RailSolana:
		if providerConfig.Solana == nil {
			return models.PSPRoutingSkipCredentialsMissing
		}
		tokens := solanatokens.Accepted(string(providerConfig.Solana.Environment))
		if len(tokens) == 0 {
			return models.PSPRoutingSkipCredentialsMissing
		}
		if units, ok := moneyutil.LookupCurrency(price.Currency); ok && units.Kind == "crypto" {
			if subscription {
				return models.PSPRoutingSkipCurrencyUnsupported
			}
			if _, ok := tokens[units.Code]; !ok {
				return models.PSPRoutingSkipCurrencyUnsupported
			}
		}
		if subscription {
			if !strings.EqualFold(price.Currency, "USD") {
				return models.PSPRoutingSkipCurrencyUnsupported
			}
			if price.BillingIntervalHours == nil || *price.BillingIntervalHours <= 0 || *price.BillingIntervalHours > 8760 || price.Quantity != nil {
				return models.PSPRoutingSkipModeUnsupported
			}
			hasStablecoin := false
			for sym := range tokens {
				if recurring.IsRecurringStablecoinSymbol(sym) {
					hasStablecoin = true
					break
				}
			}
			if !hasStablecoin {
				return models.PSPRoutingSkipCurrencyUnsupported
			}
			if !s.deps.solanaRecurringArmed() {
				return models.PSPRoutingSkipServiceUnavailable
			}
			return ""
		}
		if s.deps.solanaTransactions == nil {
			return models.PSPRoutingSkipServiceUnavailable
		}
		return ""
	default:
		// A rail the registry lets sell but purchase cannot execute.
		return models.PSPRoutingSkipModeUnsupported
	}
}

// pspLinkForTarget resolves the price link for the same account chosen
// for credentials. It never substitutes another link from the same rail.
func pspLinkForTarget(price *models.Price, target railTarget) map[string]string {
	if price == nil {
		return nil
	}
	if target.Scope != nil && target.Scope.ID != uuid.Nil {
		for _, link := range price.PSPLinks {
			if link[models.RailKeyPSPID] == target.Scope.ID.String() && link[models.RailKeyRail] == target.Rail {
				return link
			}
		}
	}
	lookup := func(key string) map[string]string {
		link := price.PSPLinks[key]
		if link == nil || (link[models.RailKeyPSPID] != "" && (target.Scope == nil || link[models.RailKeyPSPID] != target.Scope.ID.String())) || !strings.EqualFold(strings.TrimSpace(link[models.RailKeyRail]), target.Rail) {
			return nil
		}
		return link
	}
	if link := lookup(target.PSP); link != nil {
		return link
	}
	return nil
}

// priceForPurchaseTarget freezes the provider plan selected alongside credentials.
func priceForPurchaseTarget(price *models.Price, target railTarget) *models.Price {
	if price == nil {
		return nil
	}
	copy := *price
	copy.PSPLinks = nil
	copy.ProviderSnapshot = nil
	if link := pspLinkForTarget(price, target); link != nil {
		copy.PSPLinks = map[string]map[string]string{target.PSP: link}
	}
	return &copy
}
