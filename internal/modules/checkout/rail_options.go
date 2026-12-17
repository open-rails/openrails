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

type railCapability struct {
	sellVia                catalog.SellVia
	allowProviderOwned     bool
	requireProviderOwned   bool
	requireFiat            bool
	supportsCustomerAmount bool
	supportsMonthlyBilling bool
	checkReady             func(s *Collector, price *models.Price, target railTarget, cfg *config.ResolvedPSP, subscription bool) string
}

var checkoutRailCapabilities = map[models.Rail]railCapability{
	models.RailStripe: {
		sellVia:                catalog.SellViaCard,
		allowProviderOwned:     true,
		requireFiat:            true,
		supportsCustomerAmount: true,
		supportsMonthlyBilling: true,
		checkReady:             checkStripeReady,
	},
	models.RailNMI: {
		sellVia:                catalog.SellViaCard,
		allowProviderOwned:     true,
		requireFiat:            true,
		supportsCustomerAmount: true,
		supportsMonthlyBilling: true,
		checkReady:             checkNMIReady,
	},
	models.RailCCBill: {
		requireProviderOwned: true,
		requireFiat:          true,
		checkReady:           checkCCBillReady,
	},
	models.RailSolana: {
		sellVia:    catalog.SellViaSolana,
		checkReady: checkSolanaReady,
	},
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
	cap, hasCap := checkoutRailCapabilities[rail]
	if cap.sellVia != "" && !price.SellsVia(cap.sellVia) && !(cap.allowProviderOwned && price.ProviderOwned) {
		return models.PSPRoutingSkipNotSoldVia
	}
	if cap.requireFiat {
		if err := moneyutil.RequireFiatCurrency(price.Currency); err != nil {
			return models.PSPRoutingSkipCurrencyUnsupported
		}
	}
	// Customer-selected deposits execute through the existing card-sale
	// intent, whose frozen amount is honored by NMI and Stripe.
	if price.CustomerAmount != nil && !cap.supportsCustomerAmount {
		return models.PSPRoutingSkipModeUnsupported
	}
	subscription := mode == models.PurchaseSubscription
	if subscription && (price.Amount <= 0 || !price.IsRecurring() || price.ProviderOwned && price.RecurringCycleHours() == nil) {
		return models.PSPRoutingSkipModeUnsupported
	}
	if !price.ProviderOwned && price.BillingIntervalMonths != nil && !cap.supportsMonthlyBilling {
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
		if _, link, ok := price.ProviderLink(); !ok || !cap.requireProviderOwned || link[models.RailKeyRail] != string(rail) {
			return models.PSPRoutingSkipProviderPrice
		}
	} else if cap.requireProviderOwned {
		return models.PSPRoutingSkipLinkMissing
	}
	if s.deps.pspDisarmed != nil && target.Scope != nil && s.deps.pspDisarmed(target.Scope.ID) {
		return models.PSPRoutingSkipPostureDisarmed
	}
	if !hasCap || cap.checkReady == nil {
		// A rail the registry lets sell but purchase cannot execute.
		return models.PSPRoutingSkipModeUnsupported
	}
	return cap.checkReady(s, price, target, providerConfig, subscription)
}

func checkStripeReady(_ *Collector, _ *models.Price, _ railTarget, cfg *config.ResolvedPSP, _ bool) string {
	if cfg.Stripe == nil || strings.TrimSpace(cfg.Stripe.SecretKey) == "" {
		return models.PSPRoutingSkipCredentialsMissing
	}
	return ""
}

func checkNMIReady(_ *Collector, _ *models.Price, _ railTarget, cfg *config.ResolvedPSP, _ bool) string {
	// A one-time NMI sale is a direct gateway charge on the tokenized or
	// vaulted card: an armed PSP is enough, no provider plan.
	if cfg.NMI == nil || strings.TrimSpace(cfg.NMI.SecurityKey) == "" {
		return models.PSPRoutingSkipCredentialsMissing
	}
	return ""
}

func checkCCBillReady(_ *Collector, price *models.Price, target railTarget, cfg *config.ResolvedPSP, _ bool) string {
	// A subscription sold on the price's own FlexForm, its link signed
	// with the target subaccount's salt.
	if _, err := moneyutil.NativeToRailMinorExact(price.Currency, price.Amount); err != nil {
		return models.PSPRoutingSkipModeUnsupported
	}
	if cfg.CCBill == nil {
		return models.PSPRoutingSkipCredentialsMissing
	}
	link := pspLinkForTarget(price, target)
	if strings.TrimSpace(link[models.RailKeyCCBillFlexID]) == "" {
		return models.PSPRoutingSkipLinkMissing
	}
	subacc := strings.TrimSpace(link[models.RailKeyCCBillClientSubacc])
	if subacc == "" {
		if cfg.CCBill.DefaultSalt() == "" {
			return models.PSPRoutingSkipCredentialsMissing
		}
	} else if cfg.CCBill.SaltFor(subacc) == "" {
		return models.PSPRoutingSkipCredentialsMissing
	}
	return ""
}

func checkSolanaReady(s *Collector, price *models.Price, _ railTarget, cfg *config.ResolvedPSP, subscription bool) string {
	if cfg.Solana == nil {
		return models.PSPRoutingSkipCredentialsMissing
	}
	tokens := solanatokens.Accepted(string(cfg.Solana.Environment))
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
