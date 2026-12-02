package billing

import "strings"

// The OAuth scopes of a trusted issuer's access tokens: ScopeMerchant reaches
// the admin API, ScopeSelf a customer's own billing (/v1/me).
const (
	ScopeMerchant = "openrails:merchant"
	ScopeSelf     = "openrails:self"
)

// Permission is a permission OpenRails checks, named persona:resource:action.
// The persona is where it is held: merchant: in one merchant's own scope
// (its staff group), root: in the Authenticator's root scope, for every
// merchant. A host declares them in its own auth from these constants
// (Permissions), so a renamed one fails its build.
type Permission string

// Persona is where the permission is held: "merchant" or "root".
func (p Permission) Persona() string { return p.part(0) }

// Resource is what the permission is over, such as "customer".
func (p Permission) Resource() string { return p.part(1) }

// Action is what the permission allows, such as "read" or "manage".
func (p Permission) Action() string { return p.part(2) }

func (p Permission) part(i int) string {
	parts := strings.Split(string(p), ":")
	if len(parts) != 3 {
		return ""
	}
	return parts[i]
}

// The permissions of the staff and programmatic routes. A route acting on a
// merchant admits a caller holding its merchant: name in that merchant's
// scope, or its root: name in the root scope.
const (
	// The admin group's reads: customers, their subscriptions and payments.
	MerchantCustomerRead Permission = "merchant:customer:read"
	RootCustomerRead     Permission = "root:customer:read"
	// The admin group's changes: refunds, cancellations, credits, limits.
	MerchantCustomerManage Permission = "merchant:customer:manage"
	RootCustomerManage     Permission = "root:customer:manage"
	// The catalog group.
	MerchantCatalogManage Permission = "merchant:catalog:manage"
	RootCatalogManage     Permission = "root:catalog:manage"
	// The merchant-config group: PSPs, settings.
	MerchantConfigRead   Permission = "merchant:config:read"
	RootConfigRead       Permission = "root:config:read"
	MerchantConfigManage Permission = "merchant:config:manage"
	RootConfigManage     Permission = "root:config:manage"
	// The metrics group: revenue, sales, the dashboard.
	MerchantMetricsRead Permission = "merchant:metrics:read"
	RootMetricsRead     Permission = "root:metrics:read"
	// Pending actions: the forecast of what OpenRails would do with the
	// merchant's controls open, and the provider operations waiting for
	// them, read, then approved or denied.
	MerchantPendingActionsRead   Permission = "merchant:pending-actions:read"
	RootPendingActionsRead       Permission = "root:pending-actions:read"
	MerchantPendingActionsManage Permission = "merchant:pending-actions:manage"
	RootPendingActionsManage     Permission = "root:pending-actions:manage"

	// The programmatic routes' (/v1/app). The content gate.
	MerchantEntitlementsRead Permission = "merchant:entitlements:read"
	RootEntitlementsRead     Permission = "root:entitlements:read"
	// Catalog reads: products, prices, meters, limits and price migrations.
	MerchantCatalogRead Permission = "merchant:catalog:read"
	RootCatalogRead     Permission = "root:catalog:read"
	// Read usage and running charges without recording or collecting them.
	MerchantUsageRead Permission = "merchant:usage:read"
	RootUsageRead     Permission = "root:usage:read"
	// Admissions and lease syncs, which charge customers.
	MerchantUsageManage Permission = "merchant:usage:manage"
	RootUsageManage     Permission = "root:usage:manage"
	// Host events: reading and acknowledging them.
	MerchantEventsRead Permission = "merchant:events:read"
	RootEventsRead     Permission = "root:events:read"
	// Merchant invoices: previewed, created and withdrawn.
	MerchantCheckoutSessionsManage Permission = "merchant:checkout_sessions:manage"
	RootCheckoutSessionsManage     Permission = "root:checkout_sessions:manage"
	MerchantInvoicesManage         Permission = "merchant:invoices:manage"
	RootInvoicesManage             Permission = "root:invoices:manage"
	// SCIM provisioning (/v1/app/scim/v2): a merchant's directory reading
	// and pushing its users, its customers' contacts.
	MerchantProvisioningRead   Permission = "merchant:provisioning:read"
	RootProvisioningRead       Permission = "root:provisioning:read"
	MerchantProvisioningManage Permission = "merchant:provisioning:manage"
	RootProvisioningManage     Permission = "root:provisioning:manage"
)

// Permissions is every permission a route checks, in both personas but for
// RootAdminRateLimitsUnlock, which is root's alone: what a host declares in
// its auth and grants in its roles.
func Permissions() []Permission {
	return []Permission{
		MerchantCustomerRead, RootCustomerRead, MerchantCustomerManage, RootCustomerManage,
		MerchantCatalogManage, RootCatalogManage, MerchantConfigRead, RootConfigRead, MerchantConfigManage, RootConfigManage,
		MerchantMetricsRead, RootMetricsRead,
		MerchantPendingActionsRead, RootPendingActionsRead, MerchantPendingActionsManage, RootPendingActionsManage,
		MerchantEntitlementsRead, RootEntitlementsRead, MerchantCatalogRead, RootCatalogRead,
		MerchantUsageRead, RootUsageRead, MerchantUsageManage, RootUsageManage,
		MerchantEventsRead, RootEventsRead, MerchantInvoicesManage, RootInvoicesManage, MerchantCheckoutSessionsManage, RootCheckoutSessionsManage,
		MerchantProvisioningRead, RootProvisioningRead, MerchantProvisioningManage, RootProvisioningManage,
		RootAdminRateLimitsUnlock,
	}
}

// Platform-operator (root) permissions of the standalone server's accounts.
// No catalog route checks them, so Permissions leaves them out; a hosted
// product gates its own operator pages with them, as the standalone console
// gates New merchant with RootMerchantsCreate. RootAdminRateLimitsUnlock is
// the exception: clearing a destructive hold checks it, so Permissions lists
// it.
const (
	RootMerchantsRead    Permission = "root:merchants:read"
	RootMerchantsCreate  Permission = "root:merchants:create"
	RootMerchantsDelete  Permission = "root:merchants:delete"
	RootMerchantsRestore Permission = "root:merchants:restore"
	// RootWorkerHealthRead is for a worker-health view, whose last_error
	// text can name any merchant's records.
	RootWorkerHealthRead      Permission = "root:worker-health:read"
	RootAdminRateLimitsUnlock Permission = "root:admin-rate-limits:unlock"
)
