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
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/http/embedhttp"
	"github.com/open-rails/openrails/internal/http/middleware"
	"github.com/open-rails/openrails/internal/http/router"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/paymentpage"
	"github.com/open-rails/openrails/server/internal/controlplane"
)

type Dependencies struct {
	CustomerAdmissionPolicy func(context.Context, auth.Verified, config.CustomerBinding) error
	Runtime                 *app.Runtime
	// ControlPlane is the standalone server's control plane over its own
	// AuthKit, whose Authenticator says who every request is. Required: the
	// server selectively mounts the intentional AuthKit route groups (never
	// DefaultAPI in locked-down mode).
	ControlPlane *controlplane.ControlPlane
	// Resource is AuthKit's resource identifier.
	Resource string
	// ConsoleAssets is the built admin console SPA (the engine ships no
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
	// Collect reads the engine's OpenTelemetry instruments for /metrics;
	// nil when the host reports them elsewhere.
	Collect func(context.Context, *metricdata.ResourceMetrics) error
}

type Server struct {
	customerAdmissionPolicy func(context.Context, auth.Verified, config.CustomerBinding) error
	runtime                 *app.Runtime
	// starting fails readiness while the process's background work starts
	// (Starting), and draining while the process stops (Drain).
	starting atomic.Bool
	draining atomic.Bool
	// noted is the readiness and job-health failures last logged: a probe
	// or scrape logs one only when it changes.
	noted logx.States
	// auth is AuthKit's Authenticator: who every request is.
	auth         billingauth.Authenticator
	controlPlane *controlplane.ControlPlane
	consoleDir   consoleDirectory
	// resource is Dependencies'.
	resource     string
	adminLimiter *middleware.AdminOperationLimiter
	// consoleAssets is the host/binary-supplied admin console build.
	consoleAssets fs.FS
	consoleOff    bool
	provision     func(context.Context, billing.ProvisionMerchantParams) (*billing.ProvisionMerchantResult, error)
	collect       func(context.Context, *metricdata.ResourceMetrics) error
	// groups are the route groups the server mounts.
	groups config.RouteGroups

	// merchants is the merchant provisioning + lifecycle + per-merchant secret service.
	// It reuses the control plane's pgx pool (the openrails.*
	// control-plane DB) and permission-group provisioner, and is always built
	// (the control plane is mandatory on this surface).
	merchants *merchants.Service

	// routes tracks every registered pattern and which ones belong to the
	// permissive-CORS browser tier.
	routes embedhttp.RouteRecorder

	// publicHandler is the single "full surface" HTTP handler: health + user +
	// self/customer + merchant + control-plane auth + webhook routes AND the
	// API-key-authenticated server-to-server service routes. It is
	// the framework-neutral net/http mux wrapped in the neutral middleware chain
	// (one HTTP stack everywhere).
	publicHandler http.Handler

	nativeRoutes *router.Table
	// checkoutOrigin, paymentHost and paymentHandler are the checkout origin,
	// its Host and its surface; the public handler sends its requests there.
	checkoutOrigin string
	paymentHost    paymentpage.Host
	paymentHandler http.Handler
	Log            *slog.Logger
}

// recordRoute appends a registered pattern to the server's route table.
func (s *Server) recordRoute(pattern string) { s.routes.Record(pattern) }

// recordBrowserRoute is recordRoute plus browser-tier CORS registration: the
// API routes browsers call with a bearer credential (configuration,
// purchase, self-service, staff and programmatic) get PermissiveCORSHTTP's
// static `*` policy; webhooks, AuthKit's own routes and the console are
// recorded without it.
func (s *Server) recordBrowserRoute(pattern string) { s.routes.RecordBrowser(pattern) }

// RouteTable returns the registered route surface (guard tests).
func (s *Server) RouteTable() []string { return s.routes.Patterns() }

// handle registers a plain net/http handler on the mux and records it.
func (s *Server) handle(mux router.Registrar, pattern string, h http.Handler) {
	s.recordRoute(pattern)
	mux.Handle(pattern, h)
}

// New assembles the standalone surface over the engine's initialized runtime
// and the server's control plane.
func New(logger *slog.Logger, deps Dependencies) (*Server, error) {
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
		runtime:                 deps.Runtime,
		auth:                    deps.ControlPlane.Core().Authenticator(),
		controlPlane:            deps.ControlPlane,
		resource:                deps.Resource,
		adminLimiter:            middleware.NewAdminOperationLimiter(logger, deps.Runtime.AbuseState),
		consoleAssets:           deps.ConsoleAssets,
		consoleOff:              deps.ConsoleDisabled,
		provision:               deps.ProvisionMerchant,
		collect:                 deps.Collect,
		groups:                  deps.RouteGroups,
		Log:                     logger,
	}

	// Build the merchant provisioning/lifecycle/secret service. It
	// uses the runtime data pool for request-time secret custody, matching the
	// merchant pin, and the control plane for provisioning. MODE 1
	// (merchant_config_source=manifest) serves read-only provider credentials from the
	// manifest and operator webhook URLs from managed encrypted storage. Provider
	// write routes retain their manifest_driven 405. MODE 2 uses managed storage.
	// The Runtime owns credential construction and lifetime; HTTP assembly
	// reuses its service instead of opening another store.
	if err := deps.Runtime.ServeMerchantsService(context.Background()); err != nil {
		return nil, err
	}
	s.merchants = deps.Runtime.Merchants

	// Single (standalone-friendly) HTTP surface on the framework-neutral
	// net/http mux: the same stack the embedded surface serves.
	mux := &router.Table{Log: logger}
	// Standalone mode owns service-level health/meta routes.
	s.registerStandaloneMetaRoutes(mux)
	// Canonical: /v1/*
	s.registerUserRoutes(mux)
	// Staff, programmatic, and merchant-config routes live directly under `/v1/*`.
	s.registerMerchantActionRoutes(mux)

	// Selective AuthKit route mounting (authhttp.MountHandler). In
	// locked-down mode this mounts ONLY the intentional
	// AuthKit route groups (login/session/user) under /auth — never AuthKit
	// DefaultAPI.
	if err := s.registerControlPlaneAuthRoutes(mux); err != nil {
		return nil, err
	}

	// Browser-direct self-service API: delegated-access-token-authenticated, on
	// the SAME public surface (browser tier). Always mounted;
	// a host-supplied DelegatedAuthenticator overrides the control plane's
	// delegated-token verifier.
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

	stack := embedhttp.SurfaceStack{
		Log:          logger,
		Runtime:      s.runtime,
		Auth:         s.auth,
		RequestLog:   true,
		SkipLogPaths: []string{"/health/live", "/health/ready"},
		Credentials:  s.billingCredentialsHTTP,
	}
	stack.RateLimit = stack.RateLimiter()
	if err := s.buildPaymentPage(deps.CheckoutOrigin, deps.CheckoutHandler); err != nil {
		return nil, err
	}
	s.publicHandler = s.dispatchPaymentPage(stack.WrapHandler(mux.Handler(), s.routes.MatchBrowser))
	s.nativeRoutes = s.routes.NativeTable(mux, "/{$}", "/health/live", "/health/ready")
	stack.WrapTable(s.nativeRoutes)

	return s, nil
}

// Handler returns the full public HTTP surface: health + user + self/customer
// + merchant + webhooks + API-key-authenticated server-to-server service routes.
// Service routes have no separate handler — embedded hosts use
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

// Starting fails /health/ready until Started: the process serves while its
// background work starts.
func (s *Server) Starting() { s.starting.Store(true) }

// Started ends Starting.
func (s *Server) Started() { s.starting.Store(false) }

// Drain fails /health/ready from now on, so load balancers stop routing here
// while the process finishes what it serves.
func (s *Server) Drain() { s.draining.Store(true) }
