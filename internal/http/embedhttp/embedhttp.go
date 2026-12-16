// Package embedhttp assembles the embedded billing HTTP surface as a net/http
// handler: route groups are registered via router.NewMux, all wrapped with the
// net/http base middleware stack (security headers, CORS, body limit).
package embedhttp

import (
	"log/slog"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/http/middleware"
	"github.com/open-rails/openrails/internal/http/router"
	httproutes "github.com/open-rails/openrails/internal/http/routes"
)

// Options is what the handler mounts beside the public and webhook routes.
type Options struct {
	// Groups are the staff groups that are on and, with Programmatic, the
	// programmatic routes.
	Groups         billing.RouteGroups
	ProviderRoutes *httproutes.ProviderRoutes
	// Capabilities is what GET /v1/config reports; nil derives it.
	Capabilities *Capabilities
	// RequireRecentSignInForStaffWrites enforces CheckRecentSignIn on mutating
	// staff routes.
	RequireRecentSignInForStaffWrites bool
}

// Assembler builds the embedded billing surface from the application runtime.
type Assembler struct {
	Runtime      *app.Runtime
	AdminLimiter *middleware.AdminOperationLimiter
	// Auth is the mount's Routes.Auth: who a staff, programmatic or
	// purchase-session request is.
	Auth billingauth.Authenticator
	Log  *slog.Logger
}

// FromRuntime builds an Assembler from the application runtime.
func FromRuntime(logger *slog.Logger, rt *app.Runtime) *Assembler {
	if rt == nil {
		return nil
	}
	return &Assembler{
		Runtime:      rt,
		AdminLimiter: middleware.NewAdminOperationLimiter(logger, rt.AbuseState),
		Log:          logger,
	}
}

// NewRoutes records actual registrations, retaining each route's security chain.
func (s *Assembler) NewRoutes(opts Options) *router.Table {
	if err := s.validateAuthBoundary(opts); err != nil {
		panic(err)
	}
	providerRoutes := s.providerRoutes(opts.ProviderRoutes)
	mux := &router.Table{Log: s.Log}

	// The public configuration (GET /v1/config) is always on, so even a
	// minimal deployment is discoverable.
	capabilities := CapabilitiesFor(s.Runtime, opts.Groups, providerRoutes, nil)
	if opts.Capabilities != nil {
		capabilities = *opts.Capabilities
	}
	// routes tracks the configuration and purchase patterns mounted below:
	// the ONLY routes on this combined handler that belong to the
	// permissive-CORS browser tier.
	var routes RouteRecorder
	httproutes.RegisterMetaRoutes(s.Log, router.NewMuxRecorded(mux, "", s.Runtime, routes.RecordBrowser), httproutes.Options{Capabilities: &capabilities})

	httproutes.RegisterUserRoutes(router.NewMuxRecorded(mux, "/v1", s.Runtime, routes.RecordBrowser), s.Runtime, httproutes.Options{
		Auth:           s.Auth,
		ProviderRoutes: &providerRoutes,
	})
	if s.Runtime != nil && s.Runtime.NetworkEnabled() {
		httproutes.RegisterNetworkRoutes(router.NewMuxRecorded(mux, "/v1/network", s.Runtime, routes.RecordBrowser), s.Runtime)
	}
	if httproutes.StaffGroups(opts.Groups) || opts.Groups.Programmatic {
		httproutes.RegisterStaffRoutes(s.Log, router.NewMux(mux, "/v1", s.Runtime), s.Runtime, httproutes.Options{
			Auth:                              s.Auth,
			AdminLimiter:                      s.AdminLimiter,
			Groups:                            opts.Groups,
			Capabilities:                      &capabilities,
			RequireRecentSignInForStaffWrites: opts.RequireRecentSignInForStaffWrites,
		})
	}
	if providerRoutes.Webhooks {
		httproutes.RegisterWebhookRoutes(router.NewMux(mux, "/v1/webhooks", s.Runtime), s.Runtime)
	}
	if opts.Groups.Programmatic {
		httproutes.RegisterAppRoutes(router.NewMux(mux, "/v1", s.Runtime), s.Runtime, httproutes.Options{
			Auth:         s.Auth,
			Groups:       opts.Groups,
			Capabilities: &capabilities,
		})
	}

	routes.MarkBrowser(mux)
	// Nothing here knows a request's merchant: each route's gate binds it
	// from the credential, and limits ahead of the gate key on the address.
	SurfaceStack{Log: s.Log, Runtime: s.Runtime, Auth: s.Auth}.WrapTable(mux)
	return mux
}

func (s *Assembler) providerRoutes(override *httproutes.ProviderRoutes) httproutes.ProviderRoutes {
	if s == nil {
		return ProviderRoutesForRuntime(nil, override)
	}
	return ProviderRoutesForRuntime(s.Runtime, override)
}

func (s *Assembler) validateAuthBoundary(opts Options) error {
	if (httproutes.StaffGroups(opts.Groups) || opts.Groups.Programmatic) && (s == nil || httproutes.IsNilAuth(s.Auth)) {
		return httproutes.MountError{Route: "admin API", Reason: "needs Routes.Auth"}
	}
	return nil
}
