package server

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/open-rails/authkit/auth"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/router"

	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/captcha"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/http/middleware"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/paymentpage"
	"github.com/open-rails/openrails/internal/shared/iputil"
	"github.com/open-rails/openrails/server/internal/controlplane"
)

type Dependencies struct {
	CustomerAdmissionPolicy func(context.Context, auth.Verified, config.CustomerBinding) error
	Config                  *billing.Config
	Runtime                 *app.Runtime
	// ControlPlane is the standalone server's control plane over its own
	// AuthKit, whose Authenticator says who every request is. Required: the
	// server selectively mounts the intentional AuthKit route groups (never
	// DefaultAPI in locked-down mode).
	ControlPlane *controlplane.ControlPlane
	// Resource is AuthKit's resource identifier.
	Resource string
	// ConsoleAssets is the built admin console SPA (#754: the engine ships no
	// frontend bytes; whoever builds the binary owns the embed). nil = absent.
	// Without assets the console answers 503 with its build instruction.
	ConsoleAssets fs.FS
	// RouteGroups turns the merchant route groups on.
	RouteGroups config.RouteGroups
	// ConsoleDisabled omits the console.
	ConsoleDisabled bool
	// ProvisionMerchant is the operator's provisioning (server.ProvisionMerchant):
	// the console's New merchant.
	ProvisionMerchant func(context.Context, billing.ProvisionMerchantParams) (*billing.ProvisionMerchantResult, error)
	// CheckoutOrigin serves CheckoutHandler, the engine's payment page,
	// there (by Host); empty serves none.
	CheckoutOrigin  string
	CheckoutHandler http.Handler
}

type Server struct {
	customerAdmissionPolicy func(context.Context, auth.Verified, config.CustomerBinding) error
	cfg                     *billing.Config
	runtime                 *app.Runtime
	// draining fails readiness while the process stops (Drain).
	draining atomic.Bool
	// noted is the readiness and job-health failures last logged: a probe
	// or scrape logs one only when it changes.
	noted logx.States
	// auth is AuthKit's Authenticator: who every request is.
	auth         billingauth.Authenticator
	controlPlane *controlplane.ControlPlane
	// resource is Dependencies'.
	resource     string
	captchaStore *captcha.ChallengeStore
	adminLimiter *middleware.AdminOperationLimiter
	// consoleAssets is the host/binary-supplied admin console build (#754).
	consoleAssets fs.FS
	consoleOff    bool
	provision     func(context.Context, billing.ProvisionMerchantParams) (*billing.ProvisionMerchantResult, error)
	// groups are the route groups the server mounts.
	groups config.RouteGroups

	// merchants is the merchant provisioning + lifecycle + per-merchant secret service
	// (issue #225). It reuses the control plane's pgx pool (the openrails.*
	// control-plane DB) and permission-group provisioner, and is always built
	// (#469: the control plane is mandatory on this surface).
	merchants *merchants.Service

	// browserTierRoutes tracks which registered patterns get the static
	// permissive CORS policy (#765): every API route a browser calls with a
	// bearer credential, the admin API's included. Never nil once New() has
	// run.
	browserTierRoutes *middleware.BrowserTierRoutes

	// publicHandler is the single "full surface" HTTP handler: health + user +
	// self/customer + merchant + control-plane auth + webhook routes AND the
	// API-key-authenticated server-to-server service routes (issue #222). It is
	// the framework-neutral net/http mux wrapped in the neutral middleware chain
	// (#670 — the standalone gin stack is gone; one HTTP stack everywhere).
	publicHandler http.Handler

	// routeTable records every registered route pattern (ServeMux syntax), the
	// standalone surface's introspectable route table for the #670 parity test.
	routeTable      []string
	nativeRoutes    *router.Table
	nativeBrowser   map[string]bool
	sharedRateLimit middleware.HTTPMiddleware
	// checkoutOrigin, paymentHost and paymentHandler are the checkout origin,
	// its Host and its surface; the public handler sends its requests there.
	checkoutOrigin string
	paymentHost    paymentpage.Host
	paymentHandler http.Handler
	Log            *slog.Logger
}

// recordRoute appends a registered pattern to the server's route table.
func (s *Server) recordRoute(pattern string) {
	s.routeTable = append(s.routeTable, pattern)
}

// recordBrowserRoute is recordRoute plus browser-tier CORS registration: the
// API routes browsers call with a bearer credential (configuration,
// purchase, self-service, staff and programmatic) get PermissiveCORSHTTP's
// static `*` policy; webhooks, AuthKit's own routes and the console are
// recorded without it. Lazily initializes browserTierRoutes so hand-built
// *Server{} unit tests that skip New() still behave correctly.
func (s *Server) recordBrowserRoute(pattern string) {
	if s.nativeBrowser == nil {
		s.nativeBrowser = map[string]bool{}
	}
	s.nativeBrowser[pattern] = true
	s.recordRoute(pattern)
	if s.browserTierRoutes == nil {
		s.browserTierRoutes = middleware.NewBrowserTierRoutes()
	}
	s.browserTierRoutes.Add(pattern)
}

// RouteTable returns the registered route surface (guard tests).
func (s *Server) RouteTable() []string {
	out := make([]string, len(s.routeTable))
	copy(out, s.routeTable)
	return out
}

// handle registers a plain net/http handler on the mux and records it.
func (s *Server) handle(mux router.Registrar, pattern string, h http.Handler) {
	s.recordRoute(pattern)
	mux.Handle(pattern, h)
}

// New assembles the standalone surface over the engine's initialized runtime
// and the server's control plane.
func New(logger *slog.Logger, deps Dependencies) (*Server, error) {
	if deps.Config == nil {
		return nil, fmt.Errorf("server config is required")
	}
	if deps.Runtime == nil {
		return nil, fmt.Errorf("server runtime is required")
	}
	if deps.Runtime.DB == nil {
		return nil, fmt.Errorf("server runtime DB is required")
	}
	if deps.Runtime.Clock == nil {
		return nil, fmt.Errorf("server runtime clock is required")
	}
	if deps.Runtime.PaymentService == nil {
		return nil, fmt.Errorf("server runtime payment service is required")
	}
	if deps.Runtime.PurchaseService == nil {
		return nil, fmt.Errorf("server runtime purchase service is required")
	}
	if deps.Runtime.CollectionAttemptService == nil {
		return nil, fmt.Errorf("server runtime collection attempt service is required")
	}
	if deps.Runtime.SubscriptionService == nil {
		return nil, fmt.Errorf("server runtime subscription service is required")
	}
	if deps.Runtime.CustomerSubscriptionService == nil {
		return nil, fmt.Errorf("server runtime user subscription service is required")
	}
	if deps.Runtime.AdminSubscriptionService == nil {
		return nil, fmt.Errorf("server runtime admin subscription service is required")
	}
	if deps.Runtime.PaymentMethodService == nil {
		return nil, fmt.Errorf("server runtime payment method service is required")
	}
	if deps.Runtime.RailPaymentMethodService == nil {
		return nil, fmt.Errorf("server runtime payment method service is required")
	}
	if deps.Runtime.RailCustomerService == nil {
		return nil, fmt.Errorf("server runtime rail customer service is required")
	}
	if deps.Runtime.RiverProducer == nil {
		return nil, fmt.Errorf("server runtime river producer is required")
	}
	if deps.ControlPlane == nil || deps.ControlPlane.Core() == nil {
		return nil, fmt.Errorf("control plane is required")
	}
	if deps.ControlPlane.Pool() == nil {
		return nil, fmt.Errorf("control plane pool is required")
	}
	if !deps.ConsoleDisabled && deps.ProvisionMerchant == nil {
		return nil, fmt.Errorf("the console's merchant provisioning is required")
	}

	s := &Server{
		customerAdmissionPolicy: deps.CustomerAdmissionPolicy,
		cfg:                     deps.Config,
		runtime:                 deps.Runtime,
		auth:                    deps.ControlPlane.Core().Authenticator(),
		controlPlane:            deps.ControlPlane,
		resource:                deps.Resource,
		captchaStore:            deps.Runtime.CaptchaStore,
		adminLimiter:            middleware.NewAdminOperationLimiter(logger, deps.Runtime.AbuseState),
		consoleAssets:           deps.ConsoleAssets,
		consoleOff:              deps.ConsoleDisabled,
		provision:               deps.ProvisionMerchant,
		groups:                  deps.RouteGroups,
		browserTierRoutes:       middleware.NewBrowserTierRoutes(),
		Log:                     logger,
	}

	// Build the merchant provisioning/lifecycle/secret service (issue #225). It
	// uses the runtime data pool for request-time secret custody, matching the
	// merchant pin, and the control plane for provisioning. MODE 1 (#723,
	// merchant_config_source=manifest) serves read-only provider credentials from the
	// manifest and operator webhook URLs from managed encrypted storage. Provider
	// write routes retain their manifest_driven 405. MODE 2 uses managed storage.
	// The Runtime owns credential construction and lifetime; HTTP assembly
	// reuses its service instead of opening another store.
	if err := deps.Runtime.ServeMerchantsService(context.Background()); err != nil {
		return nil, err
	}
	s.merchants = deps.Runtime.Merchants

	// Single (standalone-friendly) HTTP surface on the framework-neutral
	// net/http mux (#670): the same stack the embedded surface serves.
	mux := &router.Table{Log: logger}
	// Standalone mode owns service-level health/meta routes.
	s.registerStandaloneMetaRoutes(mux)
	// Canonical: /v1/*
	s.registerUserRoutes(mux)
	// #555/#561: merchant/support routes live only under `/v1/admin/*`.
	s.registerMerchantActionRoutes(mux)

	// Selective AuthKit route mounting (#224, authhttp.MountHandler since
	// authkit #250). In locked-down mode this mounts ONLY the intentional
	// AuthKit route groups (login/session/user) under /auth — never AuthKit
	// DefaultAPI.
	if err := s.registerControlPlaneAuthRoutes(mux); err != nil {
		return nil, err
	}

	// Browser-direct self-service API: delegated-access-token-authenticated, on
	// the SAME public surface (issue #222 browser tier). Always mounted (#469);
	// a host-supplied DelegatedAuthenticator overrides the control plane's
	// delegated-token verifier (#339).
	s.registerSelfServiceRoutes(mux)

	// Canonical account-specific webhook surface: /v1/webhooks/:provider/:account_id for
	// direct Stripe. The handler resolves the PSP from the payload/route, derives
	// the owning merchant from that globally-unique account row, and verifies the signature
	// with THAT account's secret. This is the canonical multi-merchant shape.
	s.registerWebhookRoutes(mux)

	// Unless disabled, the standalone console mounts at /admin; a source build
	// without assets serves build instructions with status 503.
	if err := s.registerAdminConsoleRoutes(mux); err != nil {
		return nil, err
	}

	s.sharedRateLimit = middleware.RateLimitHTTP(logger, s.cfg.RateLimits, s.cfg.Captcha, s.abuseState(), s.captchaStore, s.trustedProxies())
	if err := s.buildPaymentPage(deps.CheckoutOrigin, deps.CheckoutHandler); err != nil {
		return nil, err
	}
	s.publicHandler = s.dispatchPaymentPage(s.wrapPublicHandler(mux.Handler()))
	s.nativeRoutes = &router.Table{Log: logger}
	for _, entry := range mux.Entries {
		switch entry.Path {
		case "/{$}", "/health/live", "/health/ready":
			continue
		}
		entry.Browser = s.nativeBrowser[entry.Method+" "+entry.Path]
		s.nativeRoutes.Entries = append(s.nativeRoutes.Entries, entry)
	}
	s.nativeRoutes.Wrap(func(entry router.Entry) http.Handler {
		return middleware.WithRoutePath(entry.Path)(s.wrapHandler(entry.Handler, func(*http.Request) bool { return entry.Browser }))
	})

	logger.Info("Billing service initialized successfully")
	return s, nil
}

// abuseState is the runtime's abuse state, nil-safe like trustedProxies.
func (s *Server) abuseState() *abusestate.Store {
	if s == nil || s.runtime == nil {
		return nil
	}
	return s.runtime.AbuseState
}

// trustedProxies returns the #746 client-IP resolver, nil-safe against a
// Server built without New() (some unit tests construct &Server{} directly).
func (s *Server) trustedProxies() *iputil.TrustedProxies {
	if s == nil || s.runtime == nil {
		return nil
	}
	return s.runtime.TrustedProxies
}

// wrapPublicHandler applies the global middleware chain — the neutral analogue
// (and successor, #670) of the old gin engine's global middleware, same order.
func (s *Server) wrapPublicHandler(mux http.Handler) http.Handler {
	return s.wrapHandler(mux, s.browserTierRoutes.Match)
}

func (s *Server) wrapHandler(next http.Handler, browser func(*http.Request) bool) http.Handler {
	limiter := s.sharedRateLimit
	if limiter == nil {
		limiter = middleware.RateLimitHTTP(s.Log, s.cfg.RateLimits, s.cfg.Captcha, s.abuseState(), s.captchaStore, s.trustedProxies())
	}
	return middleware.ChainHTTP(next,
		middleware.RecoverHTTP(s.Log),
		middleware.RequestLogHTTP(s.Log, s.trustedProxies(), "/health/live", "/health/ready"),
		middleware.SecurityHeadersHTTP(),
		// CORS is browser transport policy, not API authorization (#765):
		// every accepted request carries a bearer credential, never an
		// ambient cookie, so an origin allow-list protects nothing. The API
		// routes get a static `*` grant without credentials, with the
		// headers AuthKit's credentials travel in; webhooks, AuthKit's own
		// routes and the console get none.
		middleware.PermissiveCORSHTTP(browser, s.auth),
		middleware.RequestLimitsHTTP(middleware.DefaultMaxBodyBytes),
		s.billingCredentialsHTTP,
		// Nothing names a request's merchant here: each route's gate binds
		// it from the credential.
		limiter,
	)
}

// Handler returns the full public HTTP surface: health + user + self/customer
// + merchant + webhooks + API-key-authenticated server-to-server service routes
// (issue #222). Service routes have no separate handler — embedded hosts use
// the in-process internal/service facade (Embedded.Service()) or this same public
// surface. It is designed to be mounted at a path prefix via http.StripPrefix.
func (s *Server) Handler() http.Handler { return s.publicHandler }

// AuthKit owns its refresh/CSRF cookie protocol. Apply the billing credential
// policy only to the billing surface, never to the mounted AuthKit transport.
func (s *Server) billingCredentialsHTTP(next http.Handler) http.Handler {
	billing := billingauth.ExplicitCredentials(next)
	prefix := s.controlPlane.AuthPrefix()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == prefix || strings.HasPrefix(r.URL.Path, prefix+"/") {
			next.ServeHTTP(w, r)
			return
		}
		billing.ServeHTTP(w, r)
	})
}

// HTTPRoutes returns the native hosted surface without the process routes:
// the summary and health.
func (s *Server) HTTPRoutes() *router.Table {
	return &router.Table{Entries: append([]router.Entry(nil), s.nativeRoutes.Entries...), Log: s.Log}
}

// Drain fails /health/ready from now on, so load balancers stop routing here
// while the process finishes what it serves.
func (s *Server) Drain() { s.draining.Store(true) }
