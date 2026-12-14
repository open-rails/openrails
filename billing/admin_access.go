package billing

// AccessLevel is what a caller may do in a staff area.
type AccessLevel string

const (
	AccessNone   AccessLevel = "none"
	AccessRead   AccessLevel = "read"
	AccessUpdate AccessLevel = "update"
)

// AdminAccess is what the caller may use of each staff area at the merchant,
// counting an area only where its group is on and the caller holds its
// permission, at the merchant or in the root scope: what the admin console
// shows them. Catalog and MerchantConfig distinguish read from manage, as
// Admin does for customer support. Admin is read-only without
// MerchantCustomerManage or RootCustomerManage. PendingActions is the staged
// pending-actions queue, served with MerchantConfig: update approves or
// discards pending actions.
// DeploymentIncidents is what the caller may do with the deployment's own
// incidents: MerchantConfig's root: twins in the root scope, read and
// manage. ScopeID is the merchant's own scope's id.
type AdminAccess struct {
	Admin               AccessLevel `json:"admin"`
	Catalog             AccessLevel `json:"catalog"`
	MerchantConfig      AccessLevel `json:"merchant_config"`
	PendingActions      AccessLevel `json:"pending_actions"`
	Metrics             bool        `json:"metrics"`
	DeploymentIncidents AccessLevel `json:"deployment_incidents"`
	// HoldResets says which holds the caller may resolve (ResolveIncident).
	// A signed-in person holding the scope's authority resets a breaker trip
	// or an erasure hold. The person whose action opened one still cannot.
	HoldResets HoldResets `json:"hold_resets"`
	ScopeID    string     `json:"scope_id"`
	// CatalogSource is where the merchant's catalog comes from: from a file,
	// the catalog area is read-only.
	CatalogSource CatalogSource `json:"catalog_source"`
	// ApplicationPermissions lists effective permissions for mounted programmatic routes.
	// It is empty for human callers, even when their role holds these permissions.
	// Root grants are expressed as their merchant-scoped equivalents.
	ApplicationPermissions []Permission `json:"application_permissions"`
}

// HoldResets is the caller's authority to reset holds by scope and type.
type HoldResets struct {
	// MerchantBreaker is whether the caller may reset the merchant's breaker trip.
	MerchantBreaker bool `json:"merchant_breaker"`
	// MerchantErasures is whether the caller may reset the merchant's erasure hold.
	MerchantErasures bool `json:"merchant_erasures"`
	// DeploymentBreaker is whether the caller may reset the deployment's breaker trip.
	DeploymentBreaker bool `json:"deployment_breaker"`
}
