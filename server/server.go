package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/authkit/userinfo"
	"github.com/open-rails/helpers/message"
	hnotify "github.com/open-rails/helpers/notify"
	"github.com/open-rails/user-intelligence/inbox"
	"github.com/open-rails/user-intelligence/outbox"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/http/embedhttp"
	"github.com/open-rails/openrails/internal/http/router"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/server/internal/adminconsole"
	"github.com/open-rails/openrails/server/internal/controlplane"
	httpserver "github.com/open-rails/openrails/server/internal/http"
	"github.com/open-rails/openrails/server/internal/lifecycle"
	"github.com/open-rails/openrails/server/internal/operator"
	"github.com/open-rails/openrails/web/console"
	paypage "github.com/open-rails/openrails/web/pay"
)

// MerchantCreationConfig is Config.MerchantCreation: the policy for the
// merchants and names users claim.
type MerchantCreationConfig struct {
	// ReservedSlugs are reserved in addition to billing.ReservedMerchantSlugs.
	ReservedSlugs []string
	// ReservedEscalationRole names the root-group role whose holders may claim
	// reserved names. Empty: reserved names are never user-claimable.
	ReservedEscalationRole string
	// SlugPattern further restricts claimed names (an unanchored regexp).
	SlugPattern string
	// FreeAllowance is how many merchants a user may own before creating
	// another requires a vaulted payment method (Deps.HasVaultedPaymentMethod).
	// Zero admits every creation that passes the name policy and the
	// verified-email check, which a declared policy always applies. A user's
	// claims are admitted one at a time, so claims sent at once never exceed
	// the allowance.
	FreeAllowance int
}

// AdminConsole is Config.AdminConsole: the console at /admin.
type AdminConsole struct {
	// Disabled omits the console's pages, assets and bootstrap endpoints.
	// The default keeps the console available; billing and auth APIs are
	// separate.
	Disabled bool `yaml:"disabled"`
}

// Config is a standalone deployment: plain data, as the openrails binary's
// configuration file spells it (the yaml keys). New fills a setting left zero
// from DefaultConfig.
type Config struct {
	// Engine is the engine's configuration, as any host passes to
	// embedded.New; its keys sit at the file's top level. The server's
	// merchants are provisioned at run time, each with its AuthKit group, and
	// manage their catalogs through the API or openrails catalog apply: a
	// declared merchant's Issuer is refused. Its CheckoutOrigin is served by
	// Host, and must also be apart from AuthKit's issuer and public URLs.
	Engine embedded.Config `yaml:",inline"`

	// AuthKit adjusts the AuthKit configuration the server derives, before
	// the product's invariants are applied: the merchant roles, the API key
	// prefix, the resource's billing scopes, the console's OAuth client and
	// the client-IP posture. The server's own accounts are staff: they join
	// by invitation and need a second factor. A hosted product sets its
	// account policy here (open registration with MerchantCreation,
	// agreements, usernames, group OAuth clients, SMS countries). Set in
	// code.
	AuthKit func(*authkit.Config) `yaml:"-"`
	// Naming is the rename policy for merchant names: renames allowed, a
	// renamed merchant answering only at its new name. AuthKit's username
	// policy governs usernames. Set in code.
	Naming billing.NamingConfig `yaml:"-"`
	// MerchantCreation is the policy for the merchants users create and
	// rename through a hosted product (ProvisionMerchant with an owner,
	// RenameUserMerchant); nil for operator-provisioned deployments. With it,
	// AuthKit may open native registration. Set in code.
	MerchantCreation *MerchantCreationConfig `yaml:"-"`

	// AdminConsole controls the console at /admin; the zero value keeps it
	// on. Staff sign in with the server's own accounts, at root's trusted
	// issuers, or at their merchant's, found by its name; only issuers whose
	// metadata names an authorization endpoint sign people in. Alert links
	// point at it.
	AdminConsole AdminConsole `yaml:"admin_console"`

	// Host is the address Run and Serve listen on, an IP literal: loopback
	// (127.0.0.1) by default. A container sets 0.0.0.0, every interface, and
	// leaves exposure to its platform.
	Host string `yaml:"host"`
	// Port is where Run and Serve listen.
	Port int `yaml:"port"`
	// MetricsPort is where Run and Serve also serve MetricsHandler on Host, the
	// operator's Prometheus /metrics, apart from the public surface. Zero
	// serves none.
	MetricsPort int `yaml:"metrics_port"`

	// DeploymentConfigPins records runtime deployment config keys pinned by
	// config files, secret files, or environment variables (populated by
	// hostconfig.Load). Set in code.
	DeploymentConfigPins map[string]string `yaml:"-"`
	// DevMode marks a loopback local development server; skips the readiness
	// drain delay on shutdown so reloads do not wait for a load balancer. Set
	// in code.
	DevMode bool `yaml:"-"`
}

// DefaultConfig is every setting's default: the engine's (embedded.
// DefaultConfig) and the server's own.
func DefaultConfig() Config {
	return Config{
		Engine: embedded.DefaultConfig(),
		Naming: billing.NamingConfig{Enabled: new(true)},
		Host:   "127.0.0.1",
		Port:   3053,
	}
}

// WithDefaults is c with every setting left zero at DefaultConfig's, the
// engine's by embedded.Config's WithDefaults.
func (c Config) WithDefaults() Config {
	d := DefaultConfig()
	c.Engine = c.Engine.WithDefaults()
	c.Host = cmp.Or(strings.TrimSpace(c.Host), d.Host)
	c.Port = cmp.Or(c.Port, d.Port)
	c.Naming.Enabled = cmp.Or(c.Naming.Enabled, d.Naming.Enabled)
	return c
}

// registrationGuard runs controlplane.RegistrationGuard inside a host's own
// Wrap.
func registrationGuard(host func(iam.Route, http.Handler) http.Handler) func(iam.Route, http.Handler) http.Handler {
	return func(route iam.Route, next http.Handler) http.Handler {
		next = controlplane.RegistrationGuard(route, next)
		if host != nil {
			next = host(route, next)
		}
		return next
	}
}

// Addr is c's public listener, host:port.
func (c Config) Addr() string { return net.JoinHostPort(c.Host, strconv.Itoa(c.Port)) }

// drainDelay keeps the listener open after readiness fails so load balancers
// have time to stop routing here.
const drainDelay = 5 * time.Second

// Deps is everything a standalone server reaches outside its process.
type Deps struct {
	// Engine is what embedded.New takes. AuthKit's tables live in the same
	// database. Nil CheckoutAssets serves the payment page build embedded in
	// this module, when the binary was built with one.
	Engine embedded.Deps
	// Auth is what the server's AuthKit reaches: its email and SMS senders,
	// its signing key source and the rest of authkit.Deps. Nil Postgres is a
	// pool of its own on the engine's database, nil Redis the engine's, nil
	// Logger the engine's, and nil Email reuses Deps.Email. Nil KeySource
	// reads keys.json and totp.key in /vault/auth, or for a loopback
	// public_url development keys AuthKit generates.
	Auth authkit.Deps
	// Email is the deployment's outbound email sender (helpers/message/email
	// or another message.Sender). When set, the server wires User Intelligence
	// direct email delivery (inbox.NewDirectEmail) for merchants without a
	// custom notifications endpoint or host Notifications channel, and also
	// supplies it to AuthKit when Auth.Email is nil. Nil disables built-in
	// direct email delivery.
	Email message.Sender
	// CustomerAdmissionPolicy may refuse an otherwise verified ordinary customer
	// request before automatic customer admission. The original identity and
	// resolved merchant/customer are preserved. Nil keeps the normal behavior;
	// staff, AuthKit, host-mapped routes and immutable pay URLs do not call it.
	CustomerAdmissionPolicy func(context.Context, auth.Verified, embedded.CustomerBinding) error
	// HasVaultedPaymentMethod answers whether a user has a payment method on
	// file, unlocking merchant creation beyond MerchantCreation.FreeAllowance.
	HasVaultedPaymentMethod func(ctx context.Context, userID string) (bool, error)
	// ConsoleAssets is a built admin console rooted at index.html. Nil uses
	// the console build embedded in the binary. Ignored when the console is disabled.
	ConsoleAssets fs.FS
}

// Server is a standalone OpenRails server.
type Server struct {
	cfg                 Config
	engine              *embedded.Engine
	graph               *app.App
	pool                *pgxpool.Pool
	cp                  *controlplane.ControlPlane
	surface             *httpserver.Server
	directEmail         *inbox.DirectEmail
	directEmailOutbox   *outbox.Outbox
	directEmailPool     *pgxpool.Pool
	directEmailReadPool *pgxpool.Pool
	deploymentPub       hnotify.Publisher

	directEmailMu   sync.Mutex
	directEmailStop context.CancelFunc
	directEmailDone chan struct{}

	closeOnce sync.Once
	closeErr  error
	log       *slog.Logger
}

func init() {
	operator.Of = func(srv any) (*app.App, *controlplane.ControlPlane) {
		if s, ok := srv.(*Server); ok && s != nil {
			return s.graph, s.cp
		}
		return nil, nil
	}
}

// New builds a standalone server the way any host builds on OpenRails: the
// engine, then its own AuthKit (which creates or upgrades its tables), then
// the control plane over both and the HTTP surface. ctx bounds the wait for
// the database.
func New(ctx context.Context, cfg Config, deps Deps) (*Server, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg = cfg.WithDefaults()
	for _, raw := range cfg.Engine.TrustedProxies {
		if err := config.ValidateSourceCIDR(raw); err != nil {
			return nil, fmt.Errorf("trusted_proxies: %w", err)
		}
	}
	for _, m := range cfg.Engine.Merchants {
		if m.Issuer != "" {
			return nil, fmt.Errorf("server: Engine.Merchants %q's Issuer binds an embedded host's own issuer to its merchant; a standalone server's credentials are bound to a merchant by its AuthKit group", m.Slug)
		}
	}
	consoleEnabled := !cfg.AdminConsole.Disabled
	opts := controlplane.Options{Naming: cfg.Naming, Console: consoleEnabled, Configure: cfg.AuthKit}
	if c := cfg.MerchantCreation; c != nil {
		opts.MerchantCreation = &controlplane.MerchantCreationConfig{ReservedSlugs: c.ReservedSlugs, ReservedEscalationRole: c.ReservedEscalationRole, SlugPattern: c.SlugPattern}
	}
	akCfg, err := controlplane.AuthKit(&cfg.Engine, opts)
	if err != nil {
		return nil, err
	}
	if err := checkCheckoutOrigin(cfg, akCfg); err != nil {
		return nil, err
	}
	if cfg.Engine.CheckoutOrigin != "" && deps.Engine.CheckoutAssets == nil {
		deps.Engine.CheckoutAssets = paypage.FS()
	}
	if deps.Engine.UserInfo != nil {
		return nil, errors.New("server: Engine.UserInfo reads one embedded host's directory; a standalone server's merchants' customers are AuthKit's, pushed by their issuers over SCIM")
	}
	if len(deps.Engine.DeploymentConfigPins) == 0 && len(cfg.DeploymentConfigPins) > 0 {
		deps.Engine.DeploymentConfigPins = cfg.DeploymentConfigPins
	}
	// The engine's signals and open incidents are on /metrics, unless the
	// host reports them through its own meter.
	var collect func(context.Context, *metricdata.ResourceMetrics) error
	if deps.Engine.Meter == nil {
		reader := sdkmetric.NewManualReader()
		deps.Engine.Meter = sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		collect = reader.Collect
	}
	// Read once: the engine and the server log to the same logger.
	logger := logx.New(deps.Engine.Logger)
	deps.Engine.Logger = logger
	s := &Server{cfg: cfg, log: logger}
	deps.Engine.UserInfo = customerDirectory{s}
	if deps.Email != nil {
		deps.Engine.Notifications = &serverNotifications{s: s, host: deps.Engine.Notifications}
		if deps.Engine.DeploymentNotifications == nil {
			deps.Engine.DeploymentNotifications = &embedded.DeploymentNotifications{
				Publisher: serverDeploymentPublisher{s: s},
				Operators: s.deploymentOperators,
			}
		}
	}
	eng, err := embedded.New(ctx, cfg.Engine, deps.Engine)
	if err != nil {
		return nil, err
	}
	s.engine, s.graph = eng, engine.Graph(eng)
	fail := func(err error) (*Server, error) {
		_ = s.Close(context.WithoutCancel(ctx))
		return nil, err
	}

	if c := cfg.MerchantCreation; c != nil && c.FreeAllowance > 0 {
		admission, err := operator.MerchantCreationAdmission(logger, func() *controlplane.ControlPlane { return s.cp }, operator.MerchantCreationPolicy{
			FreeAllowance: c.FreeAllowance, HasVaultedPaymentMethod: deps.HasVaultedPaymentMethod,
		})
		if err != nil {
			return fail(err)
		}
		opts.MerchantCreation.Admission = admission
	}

	akDeps := deps.Auth
	if akDeps.Postgres == nil {
		// AuthKit's own pool, so a one-connection engine pool never also
		// serves it. AuthKit holds sessions (its LISTEN and advisory locks):
		// behind a transaction pooler it connects directly.
		cfg := s.graph.Runtime.DB.Pool().Config()
		if session := deps.Engine.PostgresSession; session != nil {
			cfg = session.Copy()
		}
		if s.pool, err = pgxpool.NewWithConfig(ctx, cfg); err != nil {
			return fail(fmt.Errorf("server: AuthKit pool: %w", err))
		}
		akDeps.Postgres = s.pool
	}
	if akDeps.Logger == nil {
		akDeps.Logger = logger
	}
	if akDeps.Redis == nil && s.graph.RedisClient != nil {
		akDeps.Redis = s.graph.RedisClient
	}
	if akDeps.Email == nil && deps.Email != nil {
		akDeps.Email = deps.Email
	}
	akDeps.Wrap = registrationGuard(akDeps.Wrap)
	if akDeps.GroupName == nil {
		akDeps.GroupName = s.merchantName
	}
	ak, err := authkit.New(ctx, akCfg, akDeps)
	if err != nil {
		return fail(fmt.Errorf("server: build AuthKit: %w", err))
	}
	opts.SessionConfig = s.graph.Runtime.DB.SessionConfig()
	if s.cp, err = controlplane.New(logger, ak, s.graph.Config, akCfg, akDeps.Postgres, opts); err != nil {
		_ = ak.Close(context.WithoutCancel(ctx))
		return fail(err)
	}
	if err := operator.Join(s.graph, s.cp); err != nil {
		return fail(err)
	}
	var consoleURL string
	if consoleEnabled {
		consoleURL = strings.TrimRight(cfg.Engine.PublicURL, "/") + adminconsole.Path
	}
	if err := s.initDirectEmail(ctx, akDeps.Postgres, deps.Engine.PostgresRead, deps.Email, consoleURL); err != nil {
		return fail(fmt.Errorf("server: direct email: %w", err))
	}
	s.graph.Runtime.AddCustomerErasedHook(s.eraseDirectEmailCustomer)
	s.graph.Runtime.SetHeldMailCounter(s.heldMailCount)
	consoleAssets := deps.ConsoleAssets
	if consoleEnabled && consoleAssets == nil {
		consoleAssets = console.FS()
	}
	checkout, page := eng.CheckoutPage()
	if s.surface, err = operator.StandaloneServer(s.graph, s.cp, operator.Surface{
		RouteGroups: billing.RouteGroups{Admin: true, Catalog: true, MerchantConfig: true, Metrics: true, Programmatic: true}, ConsoleDisabled: !consoleEnabled, Resource: akCfg.Resource.ID,
		CustomerAdmissionPolicy: deps.CustomerAdmissionPolicy,
		CheckoutOrigin:          checkout, CheckoutHandler: page, ConsoleAssets: consoleAssets, Collect: collect,
	}); err != nil {
		return fail(fmt.Errorf("server: HTTP surface: %w", err))
	}
	if consoleURL != "" {
		s.graph.Runtime.SetConsoleURL(consoleURL)
	}
	return s, nil
}

// Engine is the engine, as on any host: Engine().Merchant(id) is the handle
// of any live merchant, with every merchant-scoped operation.
func (s *Server) Engine() *embedded.Engine { return s.engine }

// AuthKit is the server's own AuthKit client.
func (s *Server) AuthKit() *authkit.Client { return s.cp.Core() }

// DirectEmail is the server's User Intelligence direct-email inbox and outbox,
// or nil when Deps.Email is unset.
func (s *Server) DirectEmail() *inbox.DirectEmail { return s.directEmail }

// Handler is the whole public surface: the summary at /, health, the
// engine's routes gated by the server's Auth, AuthKit's and the admin
// console. The operator's /metrics is MetricsHandler.
func (s *Server) Handler() http.Handler { return s.surface.Handler() }

// Routes is the standalone surface without the summary and health routes,
// for a host's own root router (the adapters' MountRoutes).
func (s *Server) Routes() ([]embedded.Route, error) {
	table := s.surface.HTTPRoutes()
	if err := embedhttp.ValidateRouteTable(table); err != nil {
		return nil, err
	}
	bundle := router.FromTable(table)
	out := make([]embedded.Route, len(bundle))
	for i, r := range bundle {
		out[i] = embedded.Route{Method: r.Method, Path: r.Path, Handler: r.Handler}
	}
	return out, nil
}

// Start starts the background work: the engine's own River, the queue every
// replica on the billing database shares, then AuthKit's, on its own River in
// its own schema: while no account holds a root role it logs the first
// owner's setup link. /health/ready fails until it succeeds. Close stops it.
func (s *Server) Start(ctx context.Context) error {
	s.surface.Starting()
	if _, err := s.cp.ReconcilePairedTestBooks(ctx); err != nil {
		return fmt.Errorf("server: backfill paired test books: %w", err)
	}
	if err := s.engine.Start(ctx); err != nil {
		return err
	}
	if err := s.cp.Core().Start(ctx); err != nil {
		return fmt.Errorf("server: start AuthKit: %w", err)
	}
	s.startDirectEmail()
	s.log.InfoContext(ctx, "OpenRails background work running")
	s.surface.Started()
	return nil
}

// Run serves Handler at Config's Host and Port and runs the background work until ctx
// ends or serving fails. Shutdown withdraws readiness, stops billing job
// intake and allows in-flight requests to finish within one 45s budget.
func (s *Server) Run(ctx context.Context) error { return s.run(ctx, true) }

// Serve is Run without the background work, which another process runs.
func (s *Server) Serve(ctx context.Context) error { return s.run(ctx, false) }

// RunWorkers runs the background work without serving HTTP until ctx ends,
// then drains and closes the server.
func (s *Server) RunWorkers(ctx context.Context) (err error) {
	defer func() { err = errors.Join(err, s.shutdown(ctx, nil, 0)) }()
	if err := s.Start(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}

func (s *Server) run(ctx context.Context, workers bool) (err error) {
	served := make(chan error, 2)
	var servers []*http.Server
	var delay time.Duration
	defer func() {
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		err = errors.Join(err, s.shutdown(ctx, served, delay, servers...))
	}()
	if !workers {
		if _, err := s.cp.ReconcilePairedTestBooks(ctx); err != nil {
			return fmt.Errorf("server: backfill paired test books: %w", err)
		}
	}
	// New bound the job producer, so a process that only serves queues
	// through it; Start binds and runs the workers.
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.cfg.Addr())
	if err != nil {
		return err
	}
	// No request-wide WriteTimeout: a route with a budget owns its deadline
	// (xs-007 row 37). The timeouts bound a peer that is not sending.
	hs := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	if workers {
		// Ready once Start returns.
		s.surface.Starting()
	}
	servers = append(servers, hs)
	go func() { served <- hs.Serve(ln) }()
	s.log.InfoContext(ctx, "OpenRails serving", "addr", ln.Addr().String())
	if s.cfg.MetricsPort != 0 {
		mln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.MetricsPort)))
		if err != nil {
			return err
		}
		metrics := &http.Server{Handler: s.MetricsHandler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second}
		servers = append(servers, metrics)
		go func() { served <- metrics.Serve(mln) }()
		s.log.InfoContext(ctx, "OpenRails metrics listener", "addr", mln.Addr().String())
	}
	if workers {
		err = s.Start(ctx)
	}
	if err == nil {
		select {
		case <-ctx.Done():
			delay = effectiveDrainDelay(s.cfg.DevMode)
		case err = <-served:
		}
	}
	return err
}

// effectiveDrainDelay returns zero in DevMode so local reloads shut down
// immediately, and drainDelay otherwise so load balancers observe unreadiness.
func effectiveDrainDelay(devMode bool) time.Duration {
	if devMode {
		return 0
	}
	return drainDelay
}

func (s *Server) shutdown(parent context.Context, served <-chan error, delay time.Duration, servers ...*http.Server) error {
	ctx, cancel := lifecycle.ShutdownContext(parent)
	defer cancel()
	s.surface.Drain()
	if fleet := s.graph.Runtime.Fleet(); fleet != nil {
		// Stop signals the billing fleet before checking the wait context.
		noWait, cancelWait := context.WithCancel(ctx)
		cancelWait()
		_ = fleet.Stop(noWait)
	}

	for _, hs := range servers {
		hs.SetKeepAlivesEnabled(false)
	}
	var errs []error
	if delay > 0 {
		s.log.Info("server: draining", "delay", delay.String())
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case err := <-served:
			if !errors.Is(err, http.ErrServerClosed) {
				errs = append(errs, err)
			}
		case <-ctx.Done():
		}
	}

	errs = append(errs, shutdownHTTP(ctx, servers...))

	// Pool Close waits for borrowed connections, even after ctx is done.
	closed := make(chan error, 1)
	go func() { closed <- s.Close(ctx) }()
	select {
	case err := <-closed:
		return errors.Join(append(errs, err)...)
	case <-ctx.Done():
		return errors.Join(append(errs, fmt.Errorf("server: shutdown: %w", ctx.Err()))...)
	}
}

func shutdownHTTP(ctx context.Context, servers ...*http.Server) error {
	done := make(chan error, len(servers))
	for _, hs := range servers {
		go func() {
			var err error
			if shutdownErr := hs.Shutdown(ctx); shutdownErr != nil {
				err = fmt.Errorf("server: HTTP shutdown: %w", errors.Join(shutdownErr, hs.Close()))
			}
			done <- err
		}()
	}
	var errs []error
	for range servers {
		errs = append(errs, <-done)
	}
	return errors.Join(errs...)
}

// Close stops the background work and closes the engine, AuthKit and the
// server's pool. The host's own pool, Redis and Vault stay open.
func (s *Server) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.stopDirectEmail(ctx)
		// Billing jobs may still use AuthKit. Let them finish before closing it.
		if fleet := s.graph.Runtime.Fleet(); fleet != nil {
			if err := fleet.Stop(ctx); err != nil {
				_ = fleet.StopAndCancel(ctx)
				s.closeErr = fmt.Errorf("server: stop billing River: %w", err)
			}
		}
		if s.cp != nil {
			if err := s.cp.Core().Close(ctx); err != nil {
				s.closeErr = errors.Join(s.closeErr, fmt.Errorf("server: close AuthKit: %w", err))
			}
		}
		s.closeErr = errors.Join(s.closeErr, s.engine.Close(ctx))
		if s.pool != nil {
			s.pool.Close()
		}
	})
	return s.closeErr
}

// customerDirectory is the engine's directory of customers: each
// merchant's, per issuer, in AuthKit, and AuthKit's own accounts
// (identity.IssuerLookup).
type customerDirectory struct{ s *Server }

func (d customerDirectory) ForIssuer(mid billing.MerchantID, issuer string) userinfo.Lookup {
	return d.s.cp.Customers(mid, issuer)
}

func (d customerDirectory) Accounts() userinfo.Lookup { return d.s.cp.Accounts() }

func (d customerDirectory) Issuers(ctx context.Context, mid billing.MerchantID) ([]string, error) {
	return d.s.cp.TrustedIssuers(ctx, mid)
}

// customerContacts resolves each merchant's customers for User Intelligence's
// direct email delivery: AuthKit's directory per issuer layered over kept
// contacts (s.graph.Runtime.Contacts). Scope.Tenant is the merchant.
type customerContacts struct{ s *Server }

func (c customerContacts) Recipients(ctx context.Context, scope message.Scope, ids []string) (map[string]message.Recipient, error) {
	out := map[string]message.Recipient{}
	mid, err := billing.ParseMerchantID(scope.Tenant)
	if err != nil {
		return out, nil
	}
	if c.s.graph == nil {
		return nil, errors.New("server: customers are read once the engine is built")
	}
	customers := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if u, err := uuid.Parse(id); err == nil {
			customers = append(customers, u)
		}
	}
	found, err := c.s.graph.Runtime.Contacts.Contacts(ctx, mid, customers)
	if err != nil {
		return nil, err
	}
	for id, contact := range found {
		name := contact.Name
		if name == "" {
			name = contact.Username
		}
		out[id.String()] = message.Recipient{UserID: id.String(), Name: name, Email: contact.Email}
	}
	return out, nil
}

func (customerDirectory) Get(context.Context, []string) (map[string]userinfo.User, error) {
	return nil, errors.New("server: customers are looked up per merchant and issuer")
}

func (customerDirectory) Search(context.Context, string, int) ([]userinfo.User, error) {
	return nil, errors.New("server: customers are searched per merchant and issuer")
}
