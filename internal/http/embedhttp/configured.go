package embedhttp

import (
	"context"
	"fmt"
	"log/slog"

	auth "github.com/open-rails/authkit/auth"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/router"
	httproutes "github.com/open-rails/openrails/internal/http/routes"
)

// ValidateRoutes refuses a selection without the Auth its routes need,
// before anything mounts: nothing is ever mounted open. A staff or
// programmatic group needs an Auth with a root scope (authkit/auth Root),
// where its routes' root: permissions are held. The mount itself refuses a
// route whose permissions the Auth knows none of.
func ValidateRoutes(authenticator billingauth.Authenticator, groups billing.RouteGroups) error {
	if httproutes.IsNilAuth(authenticator) {
		return fmt.Errorf("openrails: Routes.Auth is required: it says who each request is")
	}
	if !httproutes.StaffGroups(groups) && !groups.Programmatic {
		return nil
	}
	if _, ok := authenticator.(auth.Root); !ok {
		return fmt.Errorf("openrails: RouteGroups need a Routes.Auth that is a authkit/auth Root (its RootScope is where root: permissions are held); %T is not", authenticator)
	}
	return nil
}

// ConfiguredRoutes is the embedded HTTP surface authenticator and groups
// select, at the route catalog's paths; the engine mounts it under Prefix.
func ConfiguredRoutes(logger *slog.Logger, rt *app.Runtime, authenticator billingauth.Authenticator, groups billing.RouteGroups, requireRecentSignInForStaffWrites bool) (*router.Table, error) {
	if rt == nil || rt.Config == nil {
		return nil, fmt.Errorf("openrails HTTP: runtime is not initialized")
	}
	if err := ValidateRoutes(authenticator, groups); err != nil {
		return nil, err
	}
	asm := FromRuntime(logger, rt)
	asm.Auth = authenticator
	providers, err := mountedProviderRoutes(rt)
	if err != nil {
		return nil, err
	}
	table := asm.NewRoutes(Options{
		Groups:                            groups,
		ProviderRoutes:                    &providers,
		RequireRecentSignInForStaffWrites: requireRecentSignInForStaffWrites,
	})
	extra, err := BuildCustomerRoutes(rt, authenticator)
	if err != nil {
		return nil, err
	}
	table.Entries = append(table.Entries, extra.Entries...)
	return table, nil
}

// mountedProviderRoutes is the provider routes ConfiguredRoutes mounts.
func mountedProviderRoutes(rt *app.Runtime) (httproutes.ProviderRoutes, error) {
	providers, err := ConfiguredProviderRoutes(context.Background(), rt)
	if err != nil {
		return providers, err
	}
	// Generic callbacks remain registered as API-owned accounts are added after
	// startup. Request-time account/signature verification is authoritative.
	providers.Webhooks = true
	return providers, nil
}

// ConfiguredPublicConfig is the document GET /v1/config serves on the mount
// ConfiguredRoutes builds for groups, without a request.
func ConfiguredPublicConfig(rt *app.Runtime, groups billing.RouteGroups) (billing.PublicConfig, error) {
	if rt == nil || rt.Config == nil {
		return billing.PublicConfig{}, fmt.Errorf("openrails HTTP: runtime is not initialized")
	}
	providers, err := mountedProviderRoutes(rt)
	if err != nil {
		return billing.PublicConfig{}, err
	}
	return handlers.PublicConfigDocument(rt, CapabilitiesFor(rt, groups, providers, nil)), nil
}
