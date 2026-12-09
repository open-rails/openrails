package billing

// RouteGroups are embedded.Routes.RouteGroups: the route groups beyond the
// public, customer and webhook routes, each off until turned on.
type RouteGroups struct {
	// Admin is customer support: customers, their
	// subscriptions, payments, refunds, invoices, credits, access and usage.
	// Its reads need MerchantCustomerRead or RootCustomerRead, its
	// changes MerchantCustomerManage or RootCustomerManage.
	Admin bool `yaml:"admin"`
	// Catalog is the catalog: products, prices, meters and their rates,
	// archiving a product, applying a catalog document, moving subscribers
	// between prices. It needs MerchantCatalogManage or RootCatalogManage.
	Catalog bool `yaml:"catalog"`
	// MerchantConfig is the merchant's own configuration: PSPs, settings,
	// billing import and export, the dashboard layout. It needs
	// MerchantConfigManage or RootConfigManage.
	MerchantConfig bool `yaml:"merchant_config"`
	// Metrics is the merchant's business metrics, read-only: revenue, sales,
	// the metrics queries and the dashboard. It needs
	// MerchantMetricsRead or RootMetricsRead.
	Metrics bool `yaml:"metrics"`
	// Programmatic is the routes the host's backend calls over HTTP:
	// entitlement checks, usage and admissions, provider
	// operations and host events. They take an application Auth says a
	// request is (its Identity's SubjectKind) and refuse a person. Each route
	// needs its own permission (entitlements, usage, costs, events, invoices,
	// customers), so a program's role grants only what its task needs.
	// Embedded, the Client calls the same operations in process without it.
	Programmatic bool `yaml:"programmatic"`
}

// CustomerBinding is the existing merchant/customer pair a host authorizes for
// one request. It is supplied by trusted host code, never decoded from a client.
type CustomerBinding struct {
	MerchantID MerchantID
	CustomerID CustomerID
}

// CustomerProof is request-scoped evidence of an existing billing customer,
// as embedded.Engine.ResolveCustomer reads it. It grants no durable
// relationship or permission.
type CustomerProof struct {
	MerchantID MerchantID
	CustomerID CustomerID
	// Issuer is copied from the validated stored customer. Nil means exactly
	// SQL NULL: the host's or merchant's native customer namespace. It does
	// not prove that a platform account exists or owns this customer.
	Issuer *string
}

// ProviderEndpoints are loopback fakes the provider clients reach instead
// of the providers (embedded.Deps.ProviderEndpoints). Each URL is absolute
// http(s) with a loopback IP literal for its host; New refuses anything else.
type ProviderEndpoints struct {
	// NMIGatewayURL replaces NMI's endpoints.
	NMIGatewayURL string
	// StripeAPIURL replaces the Stripe API root; the readonly guard and the
	// pinned API version still apply.
	StripeAPIURL string
	// SolanaRPCURL replaces every merchant's Solana RPC endpoint.
	SolanaRPCURL string
	// CCBillDataLinkURL replaces CCBill's DataLink endpoint.
	CCBillDataLinkURL string
	// SphereAPIURL replaces Sphere's Tax API base URL for non-live tax providers.
	SphereAPIURL string
	// AnrokAPIURL replaces Anrok's Seller Transactions API endpoint for non-live tax providers.
	AnrokAPIURL string
	// NumeralAPIURL replaces Numeral's tax API endpoint for non-live tax providers.
	NumeralAPIURL string
	// AvalaraAPIURL replaces Avalara AvaTax's non-live (sandbox) API root.
	AvalaraAPIURL string
	// EasyPostAPIURL replaces EasyPost's API root for non-live (test) shipping providers.
	EasyPostAPIURL string
	// CCBillWebhookSources are extra CCBill webhook source CIDRs, accepted
	// only for a webhook naming a CCBill account that moves no money.
	CCBillWebhookSources []string
}
