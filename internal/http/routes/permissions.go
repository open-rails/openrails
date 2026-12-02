package routes

import (
	"fmt"
	"slices"

	"github.com/open-rails/openrails/billing"
)

// Pair is the two names of the permission a route checks, either of which
// admits its caller: Merchant held in the scope of the merchant the request
// acts on, Root in the Authenticator's root scope. A route about no one
// merchant names Root alone.
type Pair struct{ Merchant, Root billing.Permission }

// reads reports a pair whose action only reads.
func (p Pair) reads() bool {
	if p.Merchant != "" {
		return p.Merchant.Action() == "read"
	}
	return p.Root.Action() == "read"
}

// Names are the pair's names, Merchant's first.
func (p Pair) Names() []billing.Permission {
	var out []billing.Permission
	for _, name := range []billing.Permission{p.Merchant, p.Root} {
		if name != "" {
			out = append(out, name)
		}
	}
	return out
}

// check refuses a pair that is not one exported permission's names: a
// root: name of billing.Permissions and, but for a route about no one
// merchant, its merchant: twin.
func (p Pair) check() error {
	if p == (Pair{}) {
		return nil
	}
	exported := billing.Permissions()
	if p.Root.Persona() != "root" || !slices.Contains(exported, p.Root) {
		return fmt.Errorf("its root permission %q is not a root: name of billing.Permissions", p.Root)
	}
	if p.Merchant == "" {
		return nil
	}
	if p.Merchant.Persona() != billing.MerchantGroupPersona || !slices.Contains(exported, p.Merchant) ||
		p.Merchant.Resource() != p.Root.Resource() || p.Merchant.Action() != p.Root.Action() {
		return fmt.Errorf("its permissions %q and %q are not one permission's merchant: and root: names", p.Merchant, p.Root)
	}
	return nil
}

// The staff groups' pairs, and the programmatic routes' own (Route.Permission).
var (
	needAdminRead          = Pair{billing.MerchantCustomerRead, billing.RootCustomerRead}
	needAdminUpdate        = Pair{billing.MerchantCustomerManage, billing.RootCustomerManage}
	needCatalog            = Pair{billing.MerchantCatalogManage, billing.RootCatalogManage}
	needMerchantConfigRead = Pair{billing.MerchantConfigRead, billing.RootConfigRead}
	needMerchantConfig     = Pair{billing.MerchantConfigManage, billing.RootConfigManage}
	needMetrics            = Pair{billing.MerchantMetricsRead, billing.RootMetricsRead}
	needPendingActionsRead = Pair{billing.MerchantPendingActionsRead, billing.RootPendingActionsRead}
	needPendingActions     = Pair{billing.MerchantPendingActionsManage, billing.RootPendingActionsManage}

	needEntitlements     = Pair{billing.MerchantEntitlementsRead, billing.RootEntitlementsRead}
	needCatalogRead      = Pair{billing.MerchantCatalogRead, billing.RootCatalogRead}
	needUsageRead        = Pair{billing.MerchantUsageRead, billing.RootUsageRead}
	needUsage            = Pair{billing.MerchantUsageManage, billing.RootUsageManage}
	needEvents           = Pair{billing.MerchantEventsRead, billing.RootEventsRead}
	needInvoices         = Pair{billing.MerchantInvoicesManage, billing.RootInvoicesManage}
	needCheckoutSessions = Pair{billing.MerchantCheckoutSessionsManage, billing.RootCheckoutSessionsManage}

	needProvisioningRead = Pair{billing.MerchantProvisioningRead, billing.RootProvisioningRead}
	needProvisioning     = Pair{billing.MerchantProvisioningManage, billing.RootProvisioningManage}
)

// Needs is the pair a route checks: a staff route's own, else its group's
// (and level's); a programmatic or provisioning route's own; none for any
// other route.
func (r Route) Needs() Pair {
	if r.Staff() && r.Permission != (Pair{}) {
		return r.Permission
	}
	switch r.Group {
	case CatalogAdmin:
		if r.Level == LevelRead {
			return needCatalogRead
		}
		return needCatalog
	case MerchantConfig:
		if r.Level == LevelRead {
			return needMerchantConfigRead
		}
		return needMerchantConfig
	case Metrics:
		return needMetrics
	case Admin:
		if r.Level == LevelUpdate {
			return needAdminUpdate
		}
		return needAdminRead
	case App:
		return r.Permission
	}
	return Pair{}
}
