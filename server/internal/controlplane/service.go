package controlplane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/open-rails/openrails/internal/merchants"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/iam"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/pgsession"
	"github.com/open-rails/openrails/internal/shared/iputil"
	"github.com/open-rails/openrails/server/internal/adminconsole"
)

// ControlPlane is the standalone server's multi-merchant control plane over
// its own AuthKit, which decides who every request is: merchant
// provisioning and names, the AuthKit group each merchant is, and fleet
// aggregates. Only package server builds one; the embedded engine has none.
type ControlPlane struct {
	client *authkit.Client
	// issuer is AuthKit's: the authority of its scopes.
	issuer string
	// registration is AuthKit's self-registration mode.
	registration iam.RegistrationMode
	// console is Options.Console.
	console bool
	// secondFactor: AuthKit's accounts need a second factor (TwoFactor is not
	// disabled).
	secondFactor bool
	// merchantCreation is the hosted policy for user-claimed merchant names;
	// nil otherwise.
	merchantCreation *MerchantCreationConfig
	// merchantCreationPattern is merchantCreation.SlugPattern compiled and
	// anchored at construction (nil when no extra pattern is declared).
	merchantCreationPattern *regexp.Regexp
	// naming is the rename policy for merchant names.
	naming config.NamingPolicy
	// pool is the schema-aware wrapper for OpenRails' own tables.
	pool *db.Pool
	// direct is the session-capable Postgres config dialed for session advisory
	// locks when the query pool sits behind a transaction pooler; nil otherwise.
	direct *pgxpool.Config
	// authPrefix is the path prefix AuthKit's JSON API is served beneath.
	authPrefix string
	// merchants is the runtime's merchants service (BindMerchants).
	merchants *merchants.Service
	Log       *slog.Logger
}

// Options is what the server decides about its control plane and its
// AuthKit beside the engine's configuration.
type Options struct {
	// Naming is the rename policy for merchant names.
	Naming billing.NamingConfig
	// MerchantCreation is the hosted policy for merchant names users claim;
	// nil for operator-provisioned deployments. With it, Configure
	// may open native registration.
	MerchantCreation *MerchantCreationConfig
	// Console declares the admin console's OAuth client, ConsoleClientID.
	Console bool
	// Configure adjusts the derived configuration before the product's
	// invariants are applied: a hosted product's account policy.
	Configure func(*authkit.Config)
	// SessionConfig is the direct Postgres configuration dialed for session
	// advisory locks when the control-plane pool is a transaction pooler.
	SessionConfig *pgxpool.Config
}

// ConsoleClientID is the admin console's public OAuth client at the server's
// AuthKit, and its client id at every trusted issuer staff sign in at.
const ConsoleClientID = adminconsole.ClientID

// merchantCeiling is what a token granted openrails:merchant may hold: every
// merchant permission in its merchant's group and, for a person, OpenRails'
// root: permissions in the root group.
var merchantCeiling = func() []string {
	out := []string{"merchant:*"}
	for _, p := range billing.Permissions() {
		if p.Persona() == "root" {
			out = append(out, string(p))
		}
	}
	return out
}()

// ResourceScopes are the scopes of the server's resource (RFC 6749 §3.3)
// and the permissions each grants: openrails:merchant the merchant
// permissions and OpenRails' root: ones, openrails:self none (a customer's
// own billing). Hosted applications declare their own additional consent scopes.
var ResourceScopes = map[string][]string{
	billing.ScopeMerchant: merchantCeiling,
	billing.ScopeSelf:     {},
}

// AuthKit is the server's AuthKit configuration, built from the engine's in
// three steps: the facts its settings already state, the rules of the
// server's own accounts (staff, by invitation, with a second factor), then,
// after opts.Configure, the product's invariants. Its jobs run on the
// engine's River fleet. Keys are AuthKit's own (Deps.KeySource; nil reads
// /vault/auth, or generates development keys for a loopback issuer).
func AuthKit(cfg *billing.Config, opts Options) (authkit.Config, error) {
	if cfg == nil {
		return authkit.Config{}, errors.New("controlplane: the engine's configuration is required")
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")
	if defaultResource(base) == "" {
		return authkit.Config{}, fmt.Errorf("controlplane: public_url %q must be an https URL, or http on a loopback host: it is the server's issuer and resource", cfg.PublicURL)
	}
	var a authkit.Config
	a.Issuer = base
	a.Resource.ID = base
	a.Database.Schema = config.SchemaName(cfg) + "_auth"
	a.Database.SkipMigrations = cfg.Database.SkipMigrations
	a.Registration = iam.RegistrationModeInviteOnly
	a.TwoFactor = iam.TwoFactorRequired
	if opts.Console {
		// AuthKit's emailed links land on the console's pages.
		a.FrontendURL = origin(base) + adminconsole.Path
	}

	if opts.Configure != nil {
		opts.Configure(&a)
	}
	if err := validate(a, opts); err != nil {
		return authkit.Config{}, err
	}
	a.Roles = Roles
	a.APIKeyPrefix = APIKeyPrefix
	// The billing scopes keep their fixed permission ceilings beside a
	// hosted product's own; copies, so the globals never change.
	scopes := make(map[string][]string, len(a.Resource.Scopes)+len(ResourceScopes))
	for name, permissions := range a.Resource.Scopes {
		scopes[name] = slices.Clone(permissions)
	}
	for name, permissions := range ResourceScopes {
		scopes[name] = slices.Clone(permissions)
	}
	a.Resource.Scopes = scopes
	if opts.Console {
		if err := declareConsoleClient(&a); err != nil {
			return authkit.Config{}, err
		}
	}
	var http authkit.HTTPConfig
	if a.HTTP != nil {
		http = *a.HTTP
	}
	// The engine's client-IP posture: trusted_proxies, and Cloudflare's
	// ranges, whose CF-Connecting-IP AuthKit takes.
	http.TrustedProxies, http.CloudflareProxies, http.DirectPeerIP = slices.Clone(cfg.TrustedProxies), slices.Clone(iputil.CloudflareRanges), false
	if http.Groups == nil {
		http.Groups = routeGroups(a.Registration, a.Resource.Enabled(), opts.Console)
	}
	a.HTTP = &http
	return a, nil
}

// defaultResource is base when it can be the server's issuer and resource
// identifier (RFC 8707): https, or http on a loopback host; else "".
func defaultResource(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	if u.Scheme == "https" || u.Scheme == "http" && loopback(base) {
		return base
	}
	return ""
}

// loopback reports a URL on a loopback host: a local deployment.
func loopback(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := u.Hostname()
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}

// origin is raw's scheme and host.
func origin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// declareConsoleClient registers the console's client for the server's
// resource, whose openrails:merchant tokens it exchanges for.
func declareConsoleClient(auth *authkit.Config) error {
	as := &auth.AuthorizationServer
	if slices.ContainsFunc(as.Clients, func(c authkit.OAuthClientConfig) bool { return c.ID == ConsoleClientID }) {
		return fmt.Errorf("controlplane: AuthorizationServer.Clients declares %s, the admin console's client, which the server declares itself", ConsoleClientID)
	}
	resource := auth.Resource.ID
	as.Clients = append(as.Clients, authkit.OAuthClientConfig{ID: ConsoleClientID, Name: "Admin console",
		GrantTypes: []authkit.OAuthGrantType{authkit.GrantTokenExchange}, Resources: []string{resource}})
	i := slices.IndexFunc(as.Resources, func(r authkit.ResourceServerConfig) bool { return r.ID == resource })
	if i < 0 {
		as.Resources = append(as.Resources, authkit.ResourceServerConfig{ID: resource})
		i = len(as.Resources) - 1
	}
	r := &as.Resources[i]
	if !slices.Contains(r.Scopes, billing.ScopeMerchant) {
		r.Scopes = append(r.Scopes, billing.ScopeMerchant)
	}
	for _, p := range merchantCeiling {
		if !slices.Contains(r.Permissions, p) {
			r.Permissions = append(r.Permissions, p)
		}
	}
	return nil
}

// ConsoleClientID is the console's OAuth client the control plane declares;
// empty when the console is disabled.
func (c *ControlPlane) ConsoleClientID() string {
	if c == nil || !c.console {
		return ""
	}
	return ConsoleClientID
}

// TokenEndpoint is the token endpoint of the server's AuthKit (RFC 8414).
func (c *ControlPlane) TokenEndpoint() string {
	return strings.TrimRight(c.Issuer(), "/") + iam.OAuthTokenPath
}

// validate refuses registration the server cannot serve.
func validate(auth authkit.Config, opts Options) error {
	switch mode := auth.Registration; mode {
	case iam.RegistrationModeInviteOnly, iam.RegistrationModeClosed:
	case iam.RegistrationModeOpen:
		if opts.MerchantCreation == nil {
			return errors.New("controlplane: open self-registration needs a hosted product's MerchantCreation; the server's own accounts join by invitation")
		}
	default:
		return fmt.Errorf("controlplane: native registration mode %q is not one of open, invite_only, closed", mode)
	}
	return nil
}

// New is the control plane over client, the AuthKit client built from
// AuthKit's configuration, and pool, OpenRails' database. Closing it closes
// client.
func New(logger *slog.Logger, client *authkit.Client, cfg *billing.Config, auth authkit.Config, pool *pgxpool.Pool, opts Options) (*ControlPlane, error) {
	switch {
	case client == nil:
		return nil, errors.New("controlplane: an AuthKit client is required")
	case cfg == nil:
		return nil, errors.New("controlplane: the engine's configuration is required")
	case pool == nil:
		return nil, errors.New("controlplane: pgx pool is required")
	}
	var pattern *regexp.Regexp
	if opts.MerchantCreation != nil {
		if pat := strings.TrimSpace(opts.MerchantCreation.SlugPattern); pat != "" {
			re, err := regexp.Compile("^(?:" + pat + ")$")
			if err != nil {
				return nil, fmt.Errorf("controlplane: merchant creation slug pattern: %w", err)
			}
			pattern = re
		}
	}
	naming := config.NormalizeNaming(opts.Naming)
	var direct *pgxpool.Config
	if opts.SessionConfig != nil {
		direct = pgsession.InUTC(opts.SessionConfig.Copy())
	}
	return &ControlPlane{
		client: client, issuer: strings.TrimSpace(auth.Issuer), registration: auth.Registration,
		console: opts.Console, secondFactor: auth.TwoFactor != iam.TwoFactorDisabled,
		merchantCreation: opts.MerchantCreation, merchantCreationPattern: pattern, naming: naming,
		pool: db.WrapPool(pool, config.SchemaName(cfg)), direct: direct, authPrefix: authPrefix(auth.Issuer),
		Log: logger,
	}, nil
}

// Close closes the AuthKit client. The pool supplied to New remains owned by
// the caller.
func (c *ControlPlane) Close() {
	if c != nil && c.client != nil {
		_ = c.client.Close(context.Background())
	}
}

// Core is the control plane's AuthKit Client.
func (c *ControlPlane) Core() *authkit.Client {
	if c == nil {
		return nil
	}
	return c.client
}

// Pool returns the control plane's schema-aware pgx pool over the openrails.*
// tables; Pool().Raw() is the underlying pool.
func (c *ControlPlane) Pool() *db.Pool {
	if c == nil {
		return nil
	}
	return c.pool
}

// SessionDialConfig is the direct configuration ConnectSession dials: the
// explicit session configuration when behind a transaction pooler, else the
// control-plane pool's.
func (c *ControlPlane) SessionDialConfig() *pgxpool.Config {
	if c == nil {
		return nil
	}
	if c.direct != nil {
		return pgsession.InUTC(c.direct.Copy())
	}
	if c.pool == nil {
		return nil
	}
	return pgsession.InUTC(c.pool.Raw().Config())
}

// ConnectSession dials a dedicated connection for a session-scoped operation
// (such as a session advisory lock) from SessionDialConfig. The caller closes
// it when the operation ends.
func (c *ControlPlane) ConnectSession(ctx context.Context) (*pgx.Conn, error) {
	cfg := c.SessionDialConfig()
	if cfg == nil {
		return nil, errors.New("controlplane: opening a session requires a pool")
	}
	return pgsession.Dial(ctx, cfg)
}

// Issuer is AuthKit's issuer: the authority of the server's own accounts.
func (c *ControlPlane) Issuer() string {
	if c == nil {
		return ""
	}
	return c.issuer
}

// Registration is AuthKit's self-registration mode.
func (c *ControlPlane) Registration() iam.RegistrationMode {
	if c == nil || c.registration == "" {
		return iam.RegistrationModeClosed
	}
	return c.registration
}
