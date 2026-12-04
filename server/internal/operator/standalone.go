package operator

import (
	"context"
	"io/fs"
	"net/http"

	"github.com/open-rails/authkit/auth"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/server/internal/controlplane"
	server "github.com/open-rails/openrails/server/internal/http"
)

// Surface is what a standalone server's HTTP surface serves beside the
// engine's routes and the control plane's.
type Surface struct {
	CustomerAdmissionPolicy func(context.Context, auth.Verified, config.CustomerBinding) error
	RouteGroups             config.RouteGroups
	ConsoleDisabled         bool
	ConsoleAssets           fs.FS
	// Resource is AuthKit's resource identifier, the console's audience at a
	// trusted issuer.
	Resource string
	// CheckoutOrigin serves CheckoutHandler, the engine's payment page,
	// there; empty serves none.
	CheckoutOrigin  string
	CheckoutHandler http.Handler
	// Collect reads the engine's OpenTelemetry instruments for /metrics.
	Collect func(context.Context, *metricdata.ResourceMetrics) error
}

// StandaloneServer builds the standalone surface over the engine graph a and
// its control plane cp: the engine's routes gated by AuthKit's
// Authenticator, AuthKit's own and the admin console.
func StandaloneServer(a *app.App, cp *controlplane.ControlPlane, s Surface) (*server.Server, error) {
	return server.New(a.Log, server.Dependencies{
		CustomerAdmissionPolicy: s.CustomerAdmissionPolicy,
		Config:                  a.Config,
		Runtime:                 a.Runtime,
		ControlPlane:            cp,
		Resource:                s.Resource,
		ConsoleAssets:           s.ConsoleAssets,
		RouteGroups:             s.RouteGroups,
		ConsoleDisabled:         s.ConsoleDisabled,
		CheckoutOrigin:          s.CheckoutOrigin,
		CheckoutHandler:         s.CheckoutHandler,
		Collect:                 s.Collect,
		// The console's New merchant provisions as the CLI does.
		ProvisionMerchant: func(ctx context.Context, req billing.ProvisionMerchantParams) (*billing.ProvisionMerchantResult, error) {
			return ProvisionMerchant(ctx, cp, req)
		},
	})
}
