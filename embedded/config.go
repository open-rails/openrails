package embedded

import (
	"net/http"

	"github.com/open-rails/authkit/auth"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
)

// Config is the engine's settings, billing.Config: plain data. Everything
// that reaches outside the process is in Deps. New fills a setting left zero
// from DefaultConfig.
type Config = billing.Config

// DefaultConfig is every engine setting's default, the value New gives a
// setting left zero.
func DefaultConfig() Config { return billing.DefaultConfig() }

// ParseMerchantDocument reads a merchant's document from YAML: a required
// slug and the configuration beside it. A stale unknown field is dropped and
// named in ignored ("path: why") for the host to log; a removed key
// (card_vault, charge_psps, ...) or a field that nearly spells a key ("did you
// mean") refuses the document. A MerchantDeclaration's Issuer and Tenants are
// set in code.
func ParseMerchantDocument(raw []byte) (merchant billing.MerchantDocument, ignored []string, err error) {
	return config.ParseMerchantDocument(raw)
}

// Route is one HTTP registration. Path is relative to the mount and uses
// net/http whole-segment wildcards; Handler reads Request.PathValue.
type Route struct {
	Method  string
	Path    string
	Handler http.Handler
}

// Routes is the HTTP surface the adapters mount on the root router, and the
// host's auth that says who its requests are. The public, customer (/v1/me)
// and webhook routes are always mounted; every other route group is off
// until RouteGroups turns it on.
type Routes struct {
	// Auth says who a request is; OpenRails decides what each route admits
	// and answers refusals itself. It asks Authenticate once per request,
	// then the Verified's Can for a staff or programmatic route's permission
	// and, for a person on a route that moves money or removes access,
	// CheckRecentSignIn. Required.
	//
	// A request acts on the one merchant its credential is bound to, and
	// nothing in the request names it: the merchant whose scope the
	// Verified's BoundScope is (authkit/auth Bound: {Authority: RootScope's,
	// ID: the merchant's id}), else the merchant that declares the
	// Identity's Issuer (billing.MerchantDeclaration.Issuer). A credential
	// bound to neither is refused 403 merchant_unresolved.
	//
	// With a route group on, Auth is a authkit/auth Root, as AuthKit's
	// ak.Authenticator() is. A route acting on merchant M admits its
	// merchant: permission held in M's scope ({Authority: RootScope's, ID:
	// M's id}) or its root: twin held in RootScope. The names are
	// billing.Permissions: declare them in your auth and grant them in its
	// roles. Mount fails for a route neither of whose names Auth knows
	// (authkit/auth PermissionCatalog); a name it does not know is never
	// asked.
	Auth auth.Authenticator
	// Prefix is where the API is mounted: "/billing" serves /billing/v1/*.
	// Empty is the root.
	Prefix string
	// RouteGroups turns route groups on; each is off by default.
	RouteGroups RouteGroups
	// RequireRecentSignInForStaffWrites enforces AuthKit's CheckRecentSignIn
	// on mutating staff routes (non-GET staff operations other than read-only
	// query/preview routes). When false (default), staff routes rely on
	// permission checks alone.
	RequireRecentSignInForStaffWrites bool
	// Brand optionally resolves the originating site brand key for customer
	// checkouts on this mount (for example, from the request Host when several
	// branded sites share one merchant). When nil or returning "", checkouts
	// fall back to any explicit request brand, then the merchant slug on
	// customer notices.
	Brand func(*http.Request) string
}

// RouteGroups are Routes.RouteGroups: the route groups beyond the public,
// customer and webhook routes, each off until turned on.
type RouteGroups = billing.RouteGroups

// CustomerRoutes mounts customer operations with a host-authorized binding.
// The host owns the live relationship policy; OpenRails keeps the original
// verified identity, customer views and sensitive-operation checks.
type CustomerRoutes struct {
	// Prefix replaces /v1/me, defaulting to /v1/me. Trusted native whole-segment
	// parameters, such as /account/links/{link_id}, are allowed.
	Prefix string
	// Auth verifies the original request once. Only self-acting users may act
	// through this mount; sensitive operations require their original recent sign-in.
	Auth auth.Authenticator
	// Resolve proves the live relationship and returns one existing customer.
	// It runs before a core database connection is pinned. The request carries
	// its original path values; identity and recent-login proof must not be reminted.
	Resolve func(*http.Request, auth.Verified) (CustomerBinding, error)
}

// CustomerBinding is the existing merchant/customer pair a host authorizes for
// one request. It is supplied by trusted host code, never decoded from a client.
type CustomerBinding = billing.CustomerBinding

// CustomerProof is request-scoped evidence of an existing billing customer,
// as Engine.ResolveCustomer reads it. It grants no durable relationship or
// permission.
type CustomerProof = billing.CustomerProof
