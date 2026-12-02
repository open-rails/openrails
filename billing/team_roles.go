package billing

// TeamRole is a preset role a merchant gives a person or an API key: what it
// may read and do at the merchant. The standalone server declares each in its
// AuthKit; an embedded host may declare the same in its own. The owner,
// holding every permission, is AuthKit's own and not listed.
type TeamRole struct {
	// Name is the role's name in AuthKit.
	Name string
	// Title is how a person reads it.
	Title string
	// Permissions are the merchant: permissions it holds.
	Permissions []Permission
	// Team is what it holds of AuthKit's own group permissions, as
	// resource:action: members (the merchant's people), credentials (its API
	// keys and signing keys) and roles (the custom roles a restricted API key
	// holds).
	Team []string
}

// TeamRoles are the preset roles, most access first: Admin (everything but
// ownership), Billing manager (catalog, customers, invoices and the
// decisions), Support (customers), Analyst (every read) and Developer (the
// integration: API keys, events, usage and provisioning).
func TeamRoles() []TeamRole {
	var every []Permission
	for _, p := range Permissions() {
		if p.Persona() == MerchantGroupPersona {
			every = append(every, p)
		}
	}
	return []TeamRole{
		{Name: "admin", Title: "Admin", Permissions: every,
			Team: []string{"members:read", "members:manage", "credentials:read", "credentials:manage", "roles:read", "roles:manage"}},
		{Name: "billing-manager", Title: "Billing manager", Permissions: []Permission{
			MerchantCustomerRead, MerchantCustomerManage, MerchantCatalogRead, MerchantCatalogManage, MerchantInvoicesManage, MerchantCheckoutSessionsManage,
			MerchantPendingActionsRead, MerchantPendingActionsManage, MerchantMetricsRead, MerchantUsageRead}},
		{Name: "support", Title: "Support", Permissions: []Permission{
			MerchantCustomerRead, MerchantCustomerManage, MerchantCatalogRead, MerchantPendingActionsRead}},
		{Name: "analyst", Title: "Analyst", Permissions: []Permission{
			MerchantCustomerRead, MerchantCatalogRead, MerchantConfigRead, MerchantMetricsRead, MerchantPendingActionsRead, MerchantUsageRead}},
		{Name: "developer", Title: "Developer", Permissions: []Permission{
			MerchantConfigRead, MerchantCatalogRead, MerchantCustomerRead, MerchantMetricsRead, MerchantPendingActionsRead,
			MerchantEntitlementsRead, MerchantUsageRead, MerchantUsageManage, MerchantEventsRead, MerchantProvisioningRead, MerchantProvisioningManage},
			Team: []string{"credentials:read", "credentials:manage", "roles:read", "roles:manage"}},
	}
}
