package routes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	auth "github.com/open-rails/authkit/auth"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/middleware"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/http/router"
	"github.com/open-rails/openrails/internal/http/wireform"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/paymentpage"
)

// Options is what an assembly supplies to mount catalog routes.
type Options struct {
	// Auth is the mount's Authenticator: who a request on a staff or
	// programmatic route is. With a group on it is a authkit/auth Root: its
	// RootScope is where root: permissions are held, and its authority the
	// one a bound credential's scope is a merchant's in.
	Auth billingauth.Authenticator

	// ProviderRoutes controls provider-specific public routes. Nil preserves the
	// broad standalone surface; embedded single-merchant mounts pass an explicit
	// value derived from configured PSPs.
	ProviderRoutes *ProviderRoutes

	// AdminLimiter is the per-human-admin operation limiter. It runs after
	// the staff gate, so counters key the authorized actor rather than an
	// untrusted token claim or source IP.
	AdminLimiter *middleware.AdminOperationLimiter

	// Groups are the staff and programmatic route groups the mount serves,
	// each route behind its own permission (Route.Needs).
	Groups billing.RouteGroups

	// RequireRecentSignInForStaffWrites enforces CheckRecentSignIn on mutating
	// staff routes (Route.StaffWrite) after permission authorization succeeds.
	RequireRecentSignInForStaffWrites bool

	// Capabilities is what the assembly mounts, as GET /v1/config reports
	// it; without it the public read is not mounted.
	Capabilities *billing.Capabilities

	// External are the handlers the assembly owns.
	External External

	// live replaces the directory read that says a merchant is live (test
	// seam).
	live func(context.Context, billing.MerchantID) (bool, error)
}

// External are the handlers an assembly owns, built from its configuration. A
// route bound to one is mounted where the assembly supplies it.
type External struct {
	// Meta: the process surface.
	Summary, Live, Ready http.Handler
}

// Env is one assembly mounting routes: its options and the gates built from
// them.
type Env struct {
	Options
	Runtime *app.Runtime
	// Customers gates ordinary customer routes.
	Customers billingauth.Authenticator
	// NetworkAuth gates opt-in /v1/network/* routes when Config.Network.Enabled is true.
	NetworkAuth billingauth.Authenticator
	// resolveCustomer is a host-authorized existing customer mapping. It never
	// changes the verified source identity or calls native-network admission.
	resolveCustomer         func(*http.Request, billingauth.Verified) (billing.CustomerBinding, error)
	customerAdmissionPolicy func(context.Context, auth.Verified, billing.CustomerBinding) error
	// providers is ProviderRoutes resolved.
	providers ProviderRoutes
	// admit pins a customer to the issuer of its subject and records its own
	// sign-in (db.AdmitCustomer); admitMemo avoids repeat writes on warm reads.
	admit     func(ctx context.Context, mid billing.MerchantID, id billing.CustomerID, issuer string, signedIn bool) error
	admitMemo *admitCache
	// live reports an active merchant of the directory.
	live func(context.Context, billing.MerchantID) (bool, error)
	// lookupCustomerSession reads a customer session row by SHA-256 hash
	// (test seam; defaults to Runtime.DB.GenDirectory()).
	lookupCustomerSession func(context.Context, []byte) (gen.GetCustomerSessionBySecretHashRow, error)
	// clock overrides current time reading (test seam; defaults to Runtime.Clock).
	clock func() time.Time
	// opsPaymentHealth overrides the cross-merchant payment health query (test seam).
	opsPaymentHealth handlers.OpsPaymentHealthReader
	// payURL scopes customer routes to the invoice a pay URL's secret
	// opened (the checkout origin).
	payURL bool
	// applicationPermissions are the mounted application routes' permission
	// pairs.
	applicationPermissions []Pair
	Log                    *slog.Logger
}

func newEnv(logger *slog.Logger, rt *app.Runtime, opts Options) *Env {
	env := &Env{
		Options:   opts,
		Runtime:   rt,
		providers: AllProviderRoutes(),
		admit:     admitCustomer(rt),
		admitMemo: newAdmitCache(admitCacheMaxEntries, admitCacheTTL),
		live:      opts.live,
		Log:       logger,
	}
	if rt != nil {
		rt.OnMerchantChange(func(mid billing.MerchantID) {
			env.admitMemo.InvalidateMerchant(mid)
			if rt.Merchants != nil {
				rt.Merchants.InvalidateCache(mid)
			}
			if cm := rt.CatalogManager(); cm != nil {
				cm.InvalidatePublicPricing(mid)
			}
		})
	}
	if env.live == nil {
		env.live = liveMerchant(rt)
	}
	if opts.ProviderRoutes != nil {
		env.providers = *opts.ProviderRoutes
	}
	seen := map[Pair]bool{}
	for _, route := range Catalog() {
		if route.Auth == AuthApplication && env.on(route) && env.enabled(route.When) && !seen[route.Needs()] {
			seen[route.Needs()] = true
			env.applicationPermissions = append(env.applicationPermissions, route.Needs())
		}
	}
	return env
}

// external binds a route to a handler the assembly owns.
func external(pick func(*External) http.Handler) func(*Env) router.Handler {
	return func(e *Env) router.Handler {
		handler := pick(&e.External)
		if handler == nil {
			return nil
		}
		return httprequest.FromHTTP(handler)
	}
}

// enabled reports whether the assembly's configuration mounts a feature.
func (e *Env) enabled(f Feature) bool {
	rt := e.Runtime
	switch f {
	case Always:
		return true
	case FeatureSolana:
		return e.providers.Solana
	case FeatureSolanaSigning:
		return e.providers.SolanaSigning
	case FeatureStripePortal:
		return e.providers.StripePortal
	case FeatureMerchantConfigManages:
		return rt.MerchantConfigManageable()
	case FeatureNetwork:
		return rt != nil && rt.NetworkEnabled()
	}
	panic("routes: unknown feature " + string(f))
}

// mounts reports whether the assembly mounts a selected route: its feature
// is configured, its handler is supplied, and for root-only routes its
// authenticator's permission catalog (when declared) knows the root permission.
func (e *Env) mounts(route Route) bool {
	if !e.enabled(route.When) || e.Guarded(route) == nil {
		return false
	}
	if route.Auth == AuthRoot && e.Auth != nil {
		if catalog, ok := e.Auth.(auth.PermissionCatalog); ok {
			if pair := route.Needs(); pair.Root != "" && !catalog.KnownPermission(string(pair.Root)) {
				return false
			}
		}
	}
	return true
}

// mount registers the selected catalog routes on rr, which is rooted at base.
func (e *Env) mount(rr *router.Router, base string, selected func(Route) bool) {
	for _, route := range Catalog() {
		if !selected(route) || !e.mounts(route) {
			continue
		}
		handler := e.Guarded(route)
		path, ok := strings.CutPrefix(route.Path, base)
		if !ok {
			panic("routes: " + route.Key() + " is not under " + base)
		}
		// A ServeMux pattern ending in a slash takes its whole subtree; a
		// route serves its path alone.
		if strings.HasSuffix(path, "/") {
			path += "{$}"
		}
		rr.HandleWithMeta(route.Method, path, route.routeMeta(), handler, e.gates(route)...)
	}
}

// gates builds the middleware a route's declaration asks for, outermost
// first.
func (e *Env) gates(route Route) []router.Middleware {
	var conn []router.Middleware
	if e.Runtime != nil && e.Runtime.DB != nil && !route.NoConn {
		// Pin a merchant-scoped DB connection for the request so
		// merchant-owned queries share one merchant session.
		conn = append(conn, middleware.MerchantDBConnMW(e.Runtime.DB))
	}
	var mw []router.Middleware
	switch route.Auth {
	case AuthPublic:
		// The request names its merchant before a connection is pinned to it.
		mw = append(append(e.publicMerchant(route), e.cardAttack(route)...), conn...)
	case AuthProvider:
		mw = conn
	case AuthApplication:
		mw = append(e.appGates(route), conn...)
	case AuthCustomer:
		mw = e.customerGates(route)
		if e.payURL {
			mw = append(mw, payURLScope(route))
		}
		mw = append(mw, e.checkoutSubmission(route)...)
		if e.payURL && route.Path != "/v1/me/portal-failures" {
			mw = append(mw, e.payURLLimit(route))
		}
		mw = append(append(mw, e.cardAttack(route)...), conn...)
	case AuthSignedIn:
		mw = append(e.signedInGates(route), conn...)
	case AuthMerchant:
		mw = append(mw, e.staffGates(route)...)
		// The staff gate stays outermost; the actor-keyed operation limiter
		// runs before any merchant DB connection is pinned.
		if e.AdminLimiter != nil && route.Limit != "" {
			mw = append(mw, e.AdminLimiter.AdminRateLimitMW(route.Limit))
		}
		mw = append(mw, conn...)
	case AuthRoot:
		mw = append(mw, e.rootGates(route)...)
		if e.AdminLimiter != nil && route.Limit != "" {
			mw = append(mw, e.AdminLimiter.AdminRateLimitMW(route.Limit))
		}
		mw = append(mw, conn...)
	case AuthNetwork:
		mw = append(e.networkGates(route), e.cardAttack(route)...)
	default:
		panic(MountError{Route: route.Key(), Reason: "declares no auth tier"})
	}
	if route.EventStore {
		mw = append(mw, e.eventStore(route))
	}
	if route.Query != nil {
		mw = append(mw, queryMW(route))
	}
	return mw
}

// checkoutSubmission records the customer's request to pay a checkout
// before the pay URL limit or the attack captcha may refuse it. A request the
// deployment's rate limiter refuses ahead of authentication is not recorded:
// nothing yet says whose it is.
func (e *Env) checkoutSubmission(route Route) []router.Middleware {
	if !route.SubmitsCheckout || e.Runtime == nil || e.Runtime.DB == nil {
		return nil
	}
	return []router.Middleware{func(next router.Handler) router.Handler {
		return func(r *httprequest.Request) {
			ctx := r.Request.Context()
			scope, scoped := r.CustomerScope()
			_, bound := merchant.FromContext(ctx)
			if id, err := billing.ParseCheckoutSessionID(r.Param("id")); err == nil && scoped && bound && scope.Present() {
				now := time.Now()
				if e.Runtime.Clock != nil {
					now = e.Runtime.Clock.Now()
				}
				facts := invoices.RequestFacts{IPCountry: r.ClientCountry(), Language: r.ClientLanguage(), Brand: r.ClientBrand()}
				if err := e.Runtime.Checkouts.MarkSubmitted(ctx, scope.Customer(), id, facts, "", uuid.Nil, now); err != nil {
					r.Log.WarnContext(ctx, "checkout: cannot record its submission", logx.Err(err), "checkout_session_id", id.String())
				}
			}
			next(r)
		}
	}}
}

// eventStore refuses usage routes when their store is missing or unavailable.
func (e *Env) eventStore(route Route) router.Middleware {
	return func(next router.Handler) router.Handler {
		return func(r *httprequest.Request) {
			if err := e.Runtime.RequireEventStore(route.Key()); err != nil {
				code := billing.CodeEventStoreRequired
				if errors.Is(err, eventstore.ErrUnavailable) {
					code = billing.CodeServiceUnavailable
				}
				r.AbortAPIError(api.Coded(code, err.Error()))
				return
			}
			next(r)
		}
	}
}

// cardAttack is the captcha of a merchant under a card-testing attack, on
// its card routes, behind the gate that binds the merchant: nothing
// merchant-scoped runs ahead of it.
func (e *Env) cardAttack(route Route) []router.Middleware {
	if route.Merchant == "" && route.Auth == AuthPublic {
		return nil
	}
	if route.Bucket == "" || !slices.Contains(config.CaptchaChallengeBuckets(), route.Bucket) {
		return nil
	}
	if mw := middleware.CardAttackCaptcha(e.Runtime, route.Bucket); mw != nil {
		return []router.Middleware{mw}
	}
	return nil
}

// queryMW refuses a query whose declared parameter does not parse as its
// field (400 invalid_query), so a handler never reads a malformed one as
// its default. The decoded struct is pinned on the request so BindQuery
// reuses it without decoding twice. A list's ids are bounded, and take no
// other parameter: every list reads named records the same way.
func queryMW(route Route) router.Middleware {
	t := reflect.TypeOf(route.Query)
	declared, _ := route.QueryParams()
	ids := slices.ContainsFunc(declared, func(p wireform.Param) bool { return p.Name == "ids" })
	return func(next router.Handler) router.Handler {
		return func(r *httprequest.Request) {
			query := r.URLQuery()
			dst := reflect.New(t).Interface()
			if err := wireform.Decode(query, dst); err != nil {
				r.AbortAPIError(httprequest.QueryError(err))
				return
			}
			r.SetDecodedQuery(dst)
			if raw, named := query["ids"]; ids && named {
				refuse := func(message string) {
					r.AbortAPIError(api.Coded(billing.CodeInvalidQuery, message).WithParam("ids"))
				}
				if len(raw) != 1 {
					refuse("ids is one comma-separated list")
					return
				}
				if n := len(strings.Split(raw[0], ",")); n > billing.MaxBatchItems || strings.TrimSpace(raw[0]) == "" {
					refuse(fmt.Sprintf("ids must hold 1 to %d ids", billing.MaxBatchItems))
					return
				}
				for name := range query {
					if name != "ids" {
						refuse("ids takes no other parameter: " + name)
						return
					}
				}
			}
			next(r)
		}
	}
}

func under(prefix string) func(Route) bool {
	return func(r Route) bool { return r.Path == prefix || strings.HasPrefix(r.Path, prefix+"/") }
}

func in(group Group, also ...func(Route) bool) func(Route) bool {
	return func(r Route) bool {
		if r.Group != group {
			return false
		}
		for _, cond := range also {
			if !cond(r) {
				return false
			}
		}
		return true
	}
}

// The registrations below mount one group of the catalog on a router rooted
// at that group's path. They decide which routes a deployment publishes; what
// each route is comes from the catalog.

// RegisterMetaRoutes mounts the process surface the assembly supplies
// handlers for, on a router rooted at the mount's root.
func RegisterMetaRoutes(logger *slog.Logger, rr *router.Router, opts Options) {
	newEnv(logger, nil, opts).mount(rr, "", in(Meta))
}

// RegisterUserRoutes mounts the buyer-facing surface, on a router rooted at
// /v1.
func RegisterUserRoutes(rr *router.Router, rt *app.Runtime, opts Options) {
	newEnv(rt.Log, rt, opts).mount(rr, "/v1", in(Payment))
}

// RegisterStaffRoutes mounts the staff groups opts.Groups turns on, each
// route behind its permission. Any staff or programmatic group also mounts
// the access read, on a router rooted at /v1.
func RegisterStaffRoutes(logger *slog.Logger, rr *router.Router, rt *app.Runtime, opts Options) {
	if opts.AdminLimiter == nil && rt != nil {
		opts.AdminLimiter = middleware.NewAdminOperationLimiter(logger, rt.AbuseState)
	}
	env := newEnv(logger, rt, opts)
	any := StaffGroups(opts.Groups) || opts.Groups.Programmatic
	env.mount(rr, "/v1", func(r Route) bool { return r.Staff() && env.on(r) || any && r.Group == Access })
}

// RegisterStaffRoutesUnder mounts the staff routes under prefix, on a router
// rooted at /v1: the CLI's database-only runtimes serve one resource.
func RegisterStaffRoutesUnder(rr *router.Router, rt *app.Runtime, opts Options, prefix string) {
	env := newEnv(rt.Log, rt, opts)
	env.mount(rr, "/v1", func(r Route) bool { return r.Staff() && env.on(r) && under(prefix)(r) })
}

// StaffGroups reports whether any staff group is on.
func StaffGroups(g billing.RouteGroups) bool {
	return g.Admin || g.Catalog || g.MerchantConfig || g.Metrics
}

// on reports a staff or programmatic route whose group the mount serves.
func (e *Env) on(r Route) bool { return Serves(e.Groups, r) }

// Serves reports a staff or programmatic route whose group g turns on.
func Serves(g billing.RouteGroups, r Route) bool {
	switch r.Group {
	case Admin:
		return g.Admin
	case CatalogAdmin:
		return g.Catalog
	case MerchantConfig:
		return g.MerchantConfig
	case Metrics:
		return g.Metrics
	case App:
		return g.Programmatic
	}
	return false
}

// RegisterWebhookRoutes mounts the canonical callback surface under /webhooks.
// The configured provider identity resolves its merchant in the runtime
// environment; runtime bindings and signatures remain mandatory.
func RegisterWebhookRoutes(rr *router.Router, rt *app.Runtime) {
	newEnv(rt.Log, rt, Options{}).mount(rr, "/v1/webhooks", in(Webhooks))
}

// RegisterAppRoutes mounts the programmatic routes, with
// opts.Groups.Programmatic, each behind its permission, on a router rooted
// at /v1.
func RegisterAppRoutes(rr *router.Router, rt *app.Runtime, opts Options) {
	env := newEnv(rt.Log, rt, opts)
	env.mount(rr, "/v1", in(App, func(r Route) bool {
		return env.on(r) && r.Auth == AuthApplication
	}))
}

// SelfRoutePrefix is the customer surface's path: one stable /me, whatever
// credential the mount's Auth accepts.
const SelfRoutePrefix = "/me"

// RegisterPaymentPageRoutes mounts, on a router rooted at the payment page
// host's root, the routes a pay URL's secret opens. The host's own
// middleware (paymentpage.ResolveHTTP) admits the secret; customer routes
// act as the invoice's customer at the invoice's merchant
// (paymentpage.Authenticator), for that invoice alone.
func RegisterPaymentPageRoutes(rr *router.Router, rt *app.Runtime, opts Options) {
	opts.Auth = paymentpage.Authenticator{}
	env := newEnv(rt.Log, rt, opts)
	env.Customers, env.payURL = opts.Auth, true
	env.mount(rr, "", func(r Route) bool { return r.PayURL != "" })
}

// payURLLimit bounds the reads and the pays under one pay URL: its
// merchant's invoice or checkout session, which no other pay URL counts on.
func (e *Env) payURLLimit(route Route) router.Middleware {
	bucket, perMinute := "pay-url-read", middleware.PayURLReadsPerMinute
	if route.Method != GET {
		bucket, perMinute = "pay-url-pay", middleware.PayURLPaysPerMinute
	}
	return middleware.PayURLRateLimit(e.Runtime, bucket, perMinute, func(r *httprequest.Request) string {
		c, ok := paymentpage.FromContext(r.Request.Context())
		if !ok {
			return ""
		}
		return c.MerchantID.String() + ":" + c.DocumentID()
	})
}

// payURLScope binds the request to the secret's document and saved-card policy.
func payURLScope(route Route) router.Middleware {
	return func(next router.Handler) router.Handler {
		return func(r *httprequest.Request) {
			c, ok := paymentpage.FromContext(r.Request.Context())
			switch {
			case !ok:
				r.AbortCode("pay_url_not_found", "")
			case route.PayURL == PayURLInvoice && (c.InvoiceID.IsZero() || r.Param("id") != c.InvoiceID.String()),
				route.PayURL == PayURLCheckoutSession && (c.CheckoutSessionID.IsZero() || r.Param("id") != c.CheckoutSessionID.String()),
				route.PayURL == PayURLSavedCards && !c.SavedPaymentMethods:
				r.AbortCode(billing.CodeResourceNotFound, "")
			default:
				next(r)
			}
		}
	}
}

// CustomerMount is one customer surface: the Authenticator that says who
// its customers are. Each buys from the merchant its credential is bound to.
type CustomerMount struct {
	AdmissionPolicy func(context.Context, auth.Verified, billing.CustomerBinding) error
	Auth            billingauth.Authenticator
	Providers       ProviderRoutes

	// live is Options.live.
	live func(context.Context, billing.MerchantID) (bool, error)
}

func customerEnv(rt *app.Runtime, m CustomerMount) *Env {
	env := newEnv(rt.Log, rt, Options{ProviderRoutes: &m.Providers, live: m.live})
	env.Customers = m.Auth
	env.customerAdmissionPolicy = m.AdmissionPolicy
	return env
}

// RegisterCustomerRoutes mounts the customer surface. Every operation is
// scoped to the verified customer and their merchant: no path names a
// customer.
func RegisterCustomerRoutes(rr *router.Router, rt *app.Runtime, m CustomerMount) {
	customerEnv(rt, m).mount(rr, "/v1/me", in(Customer))
}

// RegisterNetworkRoutes mounts the opt-in deployment-global customer profile
// surface under /v1/network ONLY when rt.NetworkEnabled() is true. When
// network profiles are disabled (the default), nothing is mounted.
func RegisterNetworkRoutes(rr *router.Router, rt *app.Runtime) {
	if rt == nil || !rt.NetworkEnabled() {
		return
	}
	env := newEnv(rt.Log, rt, Options{})
	env.NetworkAuth = rt.NetworkAuth
	env.mount(rr, "/v1/network", in(Network))
}

// admitCustomer pins the customer to its verified issuer without hosted account enrollment.
func admitCustomer(rt *app.Runtime) func(context.Context, billing.MerchantID, billing.CustomerID, string, bool) error {
	return func(ctx context.Context, mid billing.MerchantID, id billing.CustomerID, issuer string, signedIn bool) error {
		if rt == nil || rt.DB == nil {
			return errors.Join(auth.ErrUnavailable, errors.New("no database admits customers"))
		}
		return db.AdmitCustomer(ctx, rt.DB.Gen(ctx), mid.UUID(), id.UUID(), issuer, signedIn)
	}
}
