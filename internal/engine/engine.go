// Package engine is the in-process OpenRails engine behind embedded.New. It
// builds the application graph from Config and Deps and owns its lifecycle,
// HTTP routes and River composition.
//
// River is required: renewals, credit expiry, invoices, webhook
// reconciliation and provider intents all run as River jobs. With River
// absent every read keeps answering and the money silently stops. Start runs
// OpenRails' own River client in the billing schema plus "_river", the one
// queue every process on the billing database shares. OpenRails also watches
// the queue's progress from outside River and reports a stall through Probes.
package engine

import (
	"context"
	"io/fs"
	"log/slog"
	"maps"
	"slices"

	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/http/router"
	httproutes "github.com/open-rails/openrails/internal/http/routes"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/retry"
	"github.com/open-rails/openrails/internal/sdktransport"
	"github.com/open-rails/openrails/internal/service"
	"github.com/open-rails/openrails/internal/shared/iputil"
)

type declaredKey struct {
	slug string
	env  billing.MerchantEnvironment
}

// Engine is one embedded engine.
type Engine struct {
	App *app.App
	svc *service.Service

	// declMu guards declared, issuers and bySlug: a merchant whose
	// provisioning failed at New joins them once a background retry succeeds.
	declMu sync.RWMutex
	// declared are Config.Merchants' provisioned ids, by (slug, environment).
	declared map[declaredKey]billing.MerchantID
	issuers  map[app.IssuerTenant]billing.MerchantID
	bySlug   map[billing.MerchantID]billing.MerchantDeclaration

	mu          sync.Mutex
	closed      bool
	stopWorkers func()
	routes      map[string][]router.Route

	handlerOnce sync.Once
	handler     http.Handler

	// gate admits the host's in-process operations (Do).
	gateOnce sync.Once
	gate     *httproutes.HostGate

	// checkoutOrigin and checkout are the payment page Config and Deps
	// declare; "" and nil without one.
	checkoutOrigin string
	checkout       http.Handler

	closeOnce sync.Once
	closeErr  error
	Log       *slog.Logger
}

var unwrapEngine func(any) *Engine

// RegisterUnwrapper installs the extractor for *embedded.Engine handles.
// Package embedded registers it once so operator tooling inside the module can
// reach the engine graph without exposing internal types on embedded.Engine.
func RegisterUnwrapper(fn func(any) *Engine) { unwrapEngine = fn }

// Of returns the engine behind an *Engine, *embedded.Engine, or one of its
// in-process handles, nil for a remote handle.
func Of(client any) *Engine {
	if client == nil {
		return nil
	}
	if e, ok := client.(*Engine); ok {
		return e
	}
	if sdktransport.TransportOf != nil {
		if t, ok := sdktransport.TransportOf(client).(*SDKTransport); ok && t != nil {
			return t.Engine()
		}
	}
	if unwrapEngine != nil {
		return unwrapEngine(client)
	}
	return nil
}

// Graph returns the application graph behind an embedded.Engine or one of
// its handles.
func Graph(client any) *app.App {
	if e := Of(client); e != nil {
		return e.App
	}
	return nil
}

// New builds the engine. It first creates or upgrades OpenRails' tables and
// River's tables (Migrate's work); the control plane's
// AuthKit migrates itself as it is built. ctx bounds the
// database; nothing else does. Only the database (Deps.Postgres is required),
// an unknown provider write mode, an invalid River schema, declared issuers
// that do not pick one merchant each (config.ValidateIssuers) and the
// money-safety refusals (a test seam beside a live PSP, a provider endpoint
// that is not loopback) fail construction.
// Anything else that cannot be served is refused alone and reported (Ready,
// Probes' openrails_configuration): an optional setting, a declared merchant,
// one of its documents, the checkout origin. PSP posture and Redis recover in
// the background. It never changes a catalog: a catalog document applies by
// an explicit ApplyCatalog.
func New(ctx context.Context, cfg billing.Config, bootstrap app.BootstrapOptions, checkoutAssets fs.FS) (*Engine, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if bootstrap.PGXPool == nil {
		return nil, fmt.Errorf("openrails: Deps.Postgres is required")
	}
	logger := logx.New(bootstrap.Logger)
	declarations, refused, err := validate(&cfg, bootstrap)
	if err != nil {
		return nil, err
	}
	bootstrap.Logger = logger
	if bootstrap.OutboundIPDetector == nil && len(seams(bootstrap)) == 0 {
		bootstrap.OutboundIPDetector = iputil.NewOutboundIPDetector()
	}
	application, err := app.BootstrapWithOptions(ctx, &cfg, &bootstrap)
	if err != nil {
		return nil, fmt.Errorf("bootstrap application: %w", err)
	}
	e := &Engine{App: application, declared: map[declaredKey]billing.MerchantID{}, issuers: map[app.IssuerTenant]billing.MerchantID{}, bySlug: map[billing.MerchantID]billing.MerchantDeclaration{}, Log: logger}
	fail := func(err error) (*Engine, error) {
		_ = e.Close(ctx)
		return nil, err
	}
	rt := application.Runtime
	rt.RefuseDegraded(refused)
	if rt.Vault.State() != nil {
		rt.Refuse("vault", rt.Vault.State())
	}
	// Client operations need the same provider and secret graph as the
	// standalone server; neither workers nor routes are prerequisites.
	if err := rt.ServeMerchantsService(ctx); err != nil {
		return fail(fmt.Errorf("initialize merchant services: %w", err))
	}
	rt.Merchants.WithFakeProviders(seams(bootstrap)...)
	// Each declared merchant is provisioned before a route or a worker can
	// see it; the issuer that binds its credentials is recorded with it. One
	// that cannot be is refused alone and retried in the background.
	prePairDeclared(ctx, rt, declarations)
	for _, m := range declarations {
		id, err := upsertMerchantConfig(ctx, rt, m)
		if err != nil {
			e.provisionLater(m, err)
			continue
		}
		e.admit(ctx, m, id, false)
	}
	e.pairDeclared(ctx)
	e.publishDeclared()
	if e.svc, err = service.New(logger, rt); err != nil {
		return fail(err)
	}
	e.serveCheckout(cfg, declarations, checkoutAssets)
	rt.CheckBookIdentity(ctx)
	rt.JoinReplicaSet(ctx, declarations)
	rt.ReportDormantUsage(ctx)
	ids := e.declaredIDs()
	rt.PreloadMerchantConfig(ids...)
	rt.StartProviderPosture(ids...)
	return e, nil
}

// admit records a provisioned declared merchant. late is a merchant a
// background retry provisioned after New: it is published and verified at
// once.
func (e *Engine) admit(ctx context.Context, m billing.MerchantDeclaration, id billing.MerchantID, late bool) {
	rt := e.App.Runtime
	env, _ := billing.NormalizeMerchantEnvironment(m.Environment)
	e.declMu.Lock()
	e.declared[declaredKey{slug: m.Slug, env: env}], e.bySlug[id] = id, m
	if m.Issuer != "" {
		if len(m.Tenants) == 0 {
			e.issuers[app.IssuerTenant{Issuer: m.Issuer}] = id
		}
		for _, tenant := range m.Tenants {
			e.issuers[app.IssuerTenant{Issuer: m.Issuer, Tenant: tenant}] = id
		}
	}
	e.declMu.Unlock()
	rt.NameMerchant(id, m.Slug)
	if late {
		e.pairDeclared(ctx)
		e.publishDeclared()
		rt.Unrefuse(merchantSubject(m.Slug))
		rt.PreloadMerchantConfig(id)
		rt.StartProviderPosture(e.declaredIDs()...)
	}
}

// pairDeclared links any live and test declarations sharing a slug so both
// books reference each other as paired twins.
func (e *Engine) pairDeclared(ctx context.Context) {
	if e.App == nil || e.App.Runtime == nil || e.App.Runtime.Merchants == nil {
		return
	}
	e.declMu.RLock()
	type pair struct{ live, test billing.MerchantID }
	bySlug := map[string]pair{}
	for k, id := range e.declared {
		p := bySlug[k.slug]
		if k.env == billing.MerchantEnvironmentTest {
			p.test = id
		} else {
			p.live = id
		}
		bySlug[k.slug] = p
	}
	e.declMu.RUnlock()
	for slug, p := range bySlug {
		if p.live.IsZero() || p.test.IsZero() {
			continue
		}
		if err := e.App.Runtime.Merchants.Pair(ctx, p.live, p.test); err != nil && e.Log != nil {
			e.Log.WarnContext(ctx, "openrails: failed to pair live/test merchant environments", "slug", slug, logx.Err(err))
		}
	}
}

// provisionLater refuses a declared merchant whose provisioning failed and
// retries it in the background with capped backoff until it succeeds.
func (e *Engine) provisionLater(m billing.MerchantDeclaration, err error) {
	rt := e.App.Runtime
	rt.Refuse(merchantSubject(m.Slug), fmt.Errorf("%w; the merchant is not provisioned, retrying in the background", err))
	rt.Go("provision merchant "+m.Slug, func(ctx context.Context) {
		_ = retry.Forever(ctx, func(ctx context.Context) error {
			id, err := upsertMerchantConfig(ctx, rt, m)
			if err != nil {
				rt.Refuse(merchantSubject(m.Slug), fmt.Errorf("%w; the merchant is not provisioned, retrying in the background", err))
				return err
			}
			e.admit(ctx, m, id, true)
			return nil
		}, nil)
	})
}

func merchantSubject(slug string) string { return "merchants." + slug }

// publishDeclared hands the runtime the provisioned merchants and the
// issuers bound to them.
func (e *Engine) publishDeclared() {
	e.declMu.RLock()
	issuers := maps.Clone(e.issuers)
	e.declMu.RUnlock()
	e.App.Runtime.DeclareMerchants(e.declaredIDs(), issuers)
}

// declaredIDs are the provisioned declared merchants, in (slug, environment) order.
func (e *Engine) declaredIDs() []billing.MerchantID {
	e.declMu.RLock()
	defer e.declMu.RUnlock()
	keys := slices.SortedFunc(maps.Keys(e.declared), func(a, b declaredKey) int {
		if c := strings.Compare(a.slug, b.slug); c != 0 {
			return c
		}
		return strings.Compare(string(a.env), string(b.env))
	})
	ids := make([]billing.MerchantID, 0, len(keys))
	for _, k := range keys {
		ids = append(ids, e.declared[k])
	}
	return ids
}

// validate enforces what embedded construction must declare; it returns
// Config.Merchants in slug order, and the entries it refused alone. Every
// fatal refusal happens before any resource opens.
func validate(cfg *billing.Config, opts app.BootstrapOptions) ([]billing.MerchantDeclaration, []config.Degradation, error) {
	if err := config.ValidateIssuers(cfg.Merchants); err != nil {
		return nil, nil, err
	}
	declarations, refused := config.DeclaredMerchants(cfg)
	if err := validRiverSchema(config.RiverSchemaName(cfg)); err != nil {
		return nil, nil, err
	}
	if err := config.ValidateNetwork(cfg.Network, cfg.Database); err != nil {
		return nil, nil, fmt.Errorf("openrails: %w", err)
	}
	if cfg.Network.Enabled && httproutes.IsNilAuth(opts.Network.Auth) {
		return nil, nil, fmt.Errorf("openrails: Config.Network.Enabled requires Deps.Network.Auth")
	}
	if !cfg.Network.Enabled {
		for _, m := range declarations {
			if billing.CustomerAccountMode(strings.ToLower(strings.TrimSpace(string(m.CustomerAccountMode)))) == billing.CustomerAccountModeShared {
				return nil, nil, fmt.Errorf("openrails: merchant %q sets customer_account_mode %q, which requires Config.Network.Enabled: true", m.Slug, billing.CustomerAccountModeShared)
			}
		}
	}
	if err := config.ValidateProviderEndpoints(opts.ProviderEndpoints); err != nil {
		return nil, nil, fmt.Errorf("openrails: Deps.ProviderEndpoints: %w", err)
	}
	if live := declaredLive(declarations); live != "" {
		if fakes := fakeProviders(cfg, opts); len(fakes) > 0 {
			return nil, nil, fmt.Errorf("openrails: %s is a test seam and is refused beside a live PSP (%s)", strings.Join(fakes, ", "), live)
		}
	}
	// Vault holds a merchant's configuration: what its declaration names
	// beside its slug is ignored, and reported.
	for i, m := range declarations {
		if err := config.RefuseDeclarationBesideVault(cfg, m.Slug, m.MerchantDocument); err != nil {
			refused = append(refused, config.Degradation{Field: merchantSubject(m.Slug) + ".declaration", Err: fmt.Errorf("%w; Vault's configuration serves", err)})
			declarations[i] = billing.MerchantDeclaration{MerchantDocument: billing.MerchantDocument{Slug: m.Slug, Environment: m.Environment}, Issuer: m.Issuer, Tenants: m.Tenants}
		}
	}
	return declarations, refused, nil
}

// fakeProviders names the test seams and fake providers cfg and opts wire:
// no live PSP is declared beside them.
func fakeProviders(cfg *billing.Config, opts app.BootstrapOptions) []string {
	out := append(config.FakeProviders(cfg), seams(opts)...)
	slices.Sort(out)
	return out
}

// seams names the Deps test seams wired.
func seams(opts app.BootstrapOptions) []string {
	var out []string
	for name, set := range map[string]bool{
		"Deps.BasisTheoryTransport": opts.BasisTheoryTransport != nil, "Deps.StripeTransport": opts.StripeTransport != nil, "Deps.NMITransport": opts.NMITransport != nil, "Deps.FXTransport": opts.FXTransport != nil,
		"Deps.Clock": opts.Clock != nil,
	} {
		if set {
			out = append(out, name)
		}
	}
	out = append(out, config.ProviderEndpointFakes(opts.ProviderEndpoints)...)
	slices.Sort(out)
	return out
}

// declaredLive names a live PSP the declarations declare, or "".
func declaredLive(declarations []billing.MerchantDeclaration) string {
	for _, m := range declarations {
		for _, key := range slices.Sorted(maps.Keys(m.PSPs)) {
			if p := m.PSPs[key]; config.LiveEnvironment(string(p.Rail), string(p.Environment)) {
				return m.Slug + "/" + strings.ToLower(strings.TrimSpace(key))
			}
		}
	}
	return ""
}

func validIdentifier(s string) bool {
	if s == "" || len(s) > 63 {
		return false
	}
	for i, c := range s {
		if !(c == '_' || c >= 'a' && c <= 'z' || i > 0 && c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// validRiverSchema accepts what River and riverhelpers accept: an identifier
// short enough for the notification channels River names after it,
// <schema>.river_leadership the longest, within PostgreSQL's 63 bytes.
func validRiverSchema(schema string) error {
	if !validIdentifier(schema) || len(schema) > config.MaxRiverSchema {
		return fmt.Errorf("openrails: Config.Database.Schema %q is too long: OpenRails' River queue is %q, and River names its notification channels after it (%q), which PostgreSQL limits to 63 bytes; use a schema of at most %d characters",
			strings.TrimSuffix(schema, "_river"), schema, schema+".river_leadership", config.MaxRiverSchema-len("_river"))
	}
	return nil
}

// DeclaredMerchant is the merchant Config declares under selector ("<slug>",
// "<slug>:live", or "<slug>:test"), once provisioned. Bare "<slug>" prefers
// live, falling back to test when only a test book is declared for that slug.
func (e *Engine) DeclaredMerchant(selector string) (billing.MerchantID, bool) {
	slug, env, explicit, err := billing.ParseMerchantSelector(selector)
	if err != nil {
		return billing.MerchantID{}, false
	}
	e.declMu.RLock()
	defer e.declMu.RUnlock()
	if id, ok := e.declared[declaredKey{slug: slug, env: env}]; ok && !id.IsZero() {
		return id, true
	}
	if !explicit {
		if id, ok := e.declared[declaredKey{slug: slug, env: billing.MerchantEnvironmentTest}]; ok && !id.IsZero() {
			return id, true
		}
	}
	return billing.MerchantID{}, false
}

// Start starts OpenRails' workers on goroutines Close stops: its own River
// client, the loops that run outside it and the progress monitor. It runs no
// DDL, and ctx ending stops nothing: only Close does.
func (e *Engine) Start(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return fmt.Errorf("openrails: engine is closed")
	}
	if e.stopWorkers != nil {
		return fmt.Errorf("openrails: already started")
	}
	wctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop, err := e.App.Runtime.StartWorkers(wctx)
	if err != nil {
		cancel()
		return fmt.Errorf("openrails: %w", err)
	}
	e.stopWorkers = func() { cancel(); stop() }
	return nil
}

// Close stops the workers Start started, then closes the engine. The host's
// pool, Redis client and Vault client stay open.
func (e *Engine) Close(ctx context.Context) error {
	e.closeOnce.Do(func() {
		e.mu.Lock()
		e.closed = true
		stop := e.stopWorkers
		e.stopWorkers = nil
		e.mu.Unlock()
		if stop != nil {
			stop()
		}
		e.closeErr = e.App.Close(ctx)
	})
	return e.closeErr
}

// CheckOpen refuses new handle operations after Close. Borrowed dependencies
// stay usable by their host, so their availability cannot stand in for this
// engine's lifetime.
func (e *Engine) CheckOpen() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return fmt.Errorf("%w: engine is closed", billing.ErrUnreachable)
	}
	return nil
}
