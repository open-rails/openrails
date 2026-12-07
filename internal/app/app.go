package app

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	vaultapi "github.com/hashicorp/vault/api"
	"go.opentelemetry.io/otel/metric"

	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/authkit/userinfo"
	"github.com/open-rails/helpers/message"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/network"
)

// NetworkOptions carries the vendor-neutral ports for the opt-in deployment-global
// customer profile layer when Config.Network.Enabled is true.
type NetworkOptions struct {
	Auth  auth.Authenticator
	Vault network.VaultProvider
	Terms network.TermsGate
}

// App encapsulates the long-lived dependencies shared across transports.
type App struct {
	Config      *billing.Config
	Runtime     *Runtime
	RedisClient redis.UniversalClient

	// Standalone marks the engine of a standalone server (package server),
	// which owns merchant identity and the HTTP surface: the embedded mount
	// refuses.
	Standalone bool
	Log        *slog.Logger
}

// BootstrapOptions is what the application graph reaches outside its
// process: Logger and PGXPool are required; the rest are the host's optional
// dependencies and test seams.
type BootstrapOptions struct {
	// Logger receives everything the graph logs.
	Logger          *slog.Logger
	StripeTransport http.RoundTripper
	// BasisTheoryTransport substitutes the Basis Theory wire; test custody only.
	BasisTheoryTransport http.RoundTripper
	// NMITransport replaces the NMI wire at the real endpoints (test seam);
	// posture is still verified through it.
	NMITransport http.RoundTripper
	// FXTransport replaces the FX sources' wire (test seam).
	FXTransport http.RoundTripper
	// ProviderEndpoints sends the provider clients to loopback fakes (test
	// seam).
	ProviderEndpoints config.ProviderEndpoints
	PGXPool           *pgxpool.Pool
	PostgresSession   *pgxpool.Config
	Redis             redis.UniversalClient
	Clock             clockwork.Clock
	// Email sends OpenRails' messages (Deps.Email); nil sends none.
	Email message.Sender
	// TaxCalculator is the host's external tax engine (Deps.TaxCalculator).
	TaxCalculator billing.TaxCalculator
	// ShippingCalculator is the host's external shipping engine (Deps.ShippingCalculator).
	ShippingCalculator billing.ShippingCalculator
	// Network supplies the opt-in deployment-global network ports when
	// Config.Network.Enabled is true.
	Network NetworkOptions
	// UserInfo is the host's directory (Deps.UserInfo); nil keeps a copy.
	UserInfo userinfo.Lookup
	// Contacts is where the built-in notifier reaches customers
	// (Deps.Contacts); nil reaches only its kept contacts.
	Contacts message.Contacts
	// Notifications are the host's notice channels (Deps.Notifications).
	Notifications config.NotificationChannels
	// DeploymentNotifications is the deployment's incident channel
	// (Deps.DeploymentNotifications).
	DeploymentNotifications *config.NotificationChannel
	// Migrations replaces this build's migration files (test seam: an older
	// build's chain).
	Migrations fs.FS
	// Vault is the host's authenticated client (Deps.Vault).
	Vault *vaultapi.Client
	// ClickHouse is the event store's connection (Deps.ClickHouse); nil
	// turns usage off.
	ClickHouse driver.Conn
	// Meter reports signals and open incidents (Deps.Meter); nil reports
	// nothing.
	Meter metric.MeterProvider
	// DeploymentConfigPins records runtime deployment config keys pinned by
	// config.yaml, mounted secret files, environment variables, or code.
	DeploymentConfigPins map[string]config.LockSource
}

// BootstrapWithOptions initialises core services with optional overrides.
// BootstrapWithOptions builds the application graph. ctx is the BOOT context:
// it bounds the wait for the database (xs-007 row 40 — a process asked to
// stop while its database is failing over stops; nothing else ends the wait).
func BootstrapWithOptions(ctx context.Context, cfg *billing.Config, opts *BootstrapOptions) (*App, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config is required")
	}
	if opts == nil || opts.PGXPool == nil {
		return nil, fmt.Errorf("Deps.Postgres is required")
	}
	if opts.Logger == nil {
		return nil, fmt.Errorf("a logger is required")
	}
	logger := opts.Logger
	// Omission never disables the protective defaults; an empty RateLimits
	// does.
	*cfg = cfg.WithDefaults()
	// An optional setting that cannot be served is turned off and reported;
	// only what the engine cannot serve without fails.
	degraded := config.Degrade(cfg)
	if err := config.Validate(cfg); err != nil {
		return nil, fmt.Errorf("config validation failed: %w", err)
	}
	if cfg.Network.Enabled && isNilInterface(opts.Network.Auth) {
		return nil, fmt.Errorf("openrails: Config.Network.Enabled requires Deps.Network.Auth")
	}

	database, err := db.NewWithPGXPoolAndSessions(logger, opts.PGXPool, config.SchemaName(cfg), opts.PostgresSession)
	if err != nil {
		return nil, fmt.Errorf("use pgx pool: %w", err)
	}

	runtime, err := buildRuntime(ctx, cfg, database, opts)
	if err != nil {
		return nil, fmt.Errorf("initialise runtime: %w", err)
	}
	runtime.RefuseDegraded(degraded)
	runtime.startRedisMonitor()
	runtime.startEventStoreMonitor()
	runtime.startBalanceChecks()

	app := &App{
		Config:      cfg,
		Runtime:     runtime,
		RedisClient: runtime.RedisClient,
		Log:         logger,
	}

	return app, nil
}

// Close releases all resources owned by the application.
func (a *App) Close(ctx context.Context) error {
	if a == nil {
		return nil
	}
	var errs []error
	if a.Runtime != nil {
		if err := a.Runtime.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("shutdown errors: %v", errs)
}
