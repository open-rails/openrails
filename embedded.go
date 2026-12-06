package openrails

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/clientcache"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/engine"
)

func init() {
	engine.Of = func(v any) *engine.Engine {
		switch v := v.(type) {
		case *Engine:
			if v != nil {
				return v.engine
			}
		case *Client:
			if v != nil {
				return v.engine
			}
		}
		return nil
	}
	engine.NewClient = func(transport http.RoundTripper, merchant billing.MerchantID) any {
		return &Client{inprocess: true, baseURL: engine.InprocessBaseURL, client: &http.Client{Transport: transport}, merchantID: merchant}
	}
	engine.Send = func(ctx context.Context, handle any, route string, args []string, key string, in, out any) error {
		c, err := httpHandle(handle)
		if err != nil {
			return err
		}
		return c.remote(ctx, route, args, key, in, out)
	}
	engine.Stream = func(ctx context.Context, handle any, method, path string, body io.Reader, header http.Header, consume func(*http.Response) error) error {
		c, err := httpHandle(handle)
		if err != nil {
			return err
		}
		return c.withHTTPResponse(ctx, method, path, body, header, func(resp *http.Response) error {
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return consume(resp)
			}
			raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			if err != nil {
				return fmt.Errorf("%w: read refusal: %w", billing.ErrUnreachable, err)
			}
			return statusErrorFromBody(resp.StatusCode, resp.Header, raw)
		})
	}
}

// httpHandle is handle as an HTTP client: a remote handle itself, an
// in-process one over the engine's in-memory mount.
func httpHandle(handle any) (*Client, error) {
	c, ok := handle.(*Client)
	switch {
	case !ok || c == nil:
		return nil, errNoHandle
	case c.engine == nil || c.inprocess:
		return c, nil
	}
	d := c.derive()
	d.inprocess, d.baseURL, d.client = true, engine.InprocessBaseURL, &http.Client{Transport: c.engine.Transport()}
	return d, nil
}

// Engine is OpenRails running in this process: the pool, the workers, the
// routes and every merchant in its directory. It carries what spans
// merchants; Merchant returns the handle each merchant's operations are on.
type Engine struct {
	engine *engine.Engine
	// reads are the handles' cached reads, dropped for a merchant as soon as
	// the engine commits a change to it.
	reads *clientcache.Reads
}

// New runs the OpenRails engine in this process: one replica of the billing
// database's replica set, which every process running OpenRails on it joins
// and which coordinates only through that database. Before anything else
// touches the database it creates or upgrades OpenRails' tables in
// Config.Database.Schema and its River queue's beside them (the schema plus
// "_river"); the pool's role owns them. That is idempotent, replicas booting
// together take turns on an advisory lock, and a schema a newer build already
// migrated is left as it is. With Config.Database.SkipMigrations it only
// checks them, and is refused with billing.ErrMigrationsRequired until
// Migrate (and MigrateClickHouse) has run for this build. It starts no
// workers: Start does, and jobs queued before it wait in the queue for
// whichever replica runs them. ctx bounds the
// wait for the database; nothing else does. It provisions each merchant
// Config.Merchants declares and never changes a catalog: a catalog document
// is an operator's ApplyCatalog. Vault, PSP posture checks and Redis
// recover in the background and fail only the features that need them (see
// Probes). It fails only on what the engine cannot serve without: the
// database (Deps.Postgres) and its migrations, an invalid River schema, a test seam beside a live PSP, a provider endpoint that is not loopback,
// declared issuers and tenants that do not pick one merchant each (MerchantDeclaration.Tenants),
// or Deps.Email and Deps.UserInfo without Deps.Contacts (ErrContactsRequired). Any other setting, merchant
// or document that cannot be served is refused alone and reported by Ready
// and the openrails_configuration probe.
func New(ctx context.Context, cfg Config, deps Deps) (*Engine, error) {
	if deps.Email != nil && deps.UserInfo != nil && deps.Contacts == nil {
		return nil, ErrContactsRequired
	}
	inner, err := engine.New(ctx, cfg.WithDefaults(), engineDeps(deps))
	if err != nil {
		return nil, err
	}
	e := &Engine{engine: inner}
	var refused []clientcache.Refusal
	if e.reads, refused, err = clientcache.New(clientcache.InProcess, cfg.ReadCache, 0, func(ctx context.Context, id billing.MerchantID, route string, q url.Values) ([]byte, error) {
		return e.handle(id).fetchRead(ctx, route, q)
	}); err != nil {
		return nil, errors.Join(err, inner.Close(ctx))
	}
	if len(refused) > 0 {
		degraded := make([]config.Degradation, len(refused))
		for i, r := range refused {
			degraded[i] = config.Degradation{Field: r.Field, Err: r.Err}
		}
		inner.App.Runtime.RefuseDegraded(degraded)
	}
	inner.App.Runtime.OnMerchantChange(e.reads.Forget)
	return e, nil
}

func (e *Engine) handle(id billing.MerchantID) *Client {
	return &Client{
		transport:  e.engine.NewSDKTransport(id, nil, nil),
		engine:     e.engine,
		merchantID: id,
		reads:      e.reads,
	}
}

// Merchant is the handle of merchant id, acting as the host itself, with no
// credential: each operation runs its route's checks, then calls OpenRails'
// service directly, with no JSON and no HTTP. Holding the Engine is the
// authority. It does no I/O and refuses only the zero ID: each call reads
// the merchant from the directory, so a merchant provisioned after New is
// served at once, and a call for an unknown, deleted or archived one fails
// with billing.ErrMerchantUnresolved. The caller's context bounds each call;
// nothing else of it reaches the engine.
func (e *Engine) Merchant(id billing.MerchantID) (*Client, error) {
	if id.IsZero() {
		return nil, invalidErr("merchant id is required")
	}
	return e.handle(id), nil
}

// DeclaredMerchant is the ID of the merchant Config.Merchants declares under
// slug; any other slug is billing.ErrMerchantUnresolved. It does no I/O.
func (e *Engine) DeclaredMerchant(slug string) (billing.MerchantID, error) {
	id, ok := e.engine.DeclaredMerchant(slug)
	if !ok {
		return billing.MerchantID{}, fmt.Errorf("%w: Config declares no merchant %q", billing.ErrMerchantUnresolved, slug)
	}
	return id, nil
}

// Start starts OpenRails' background work: its own River client
// (renewals, dunning, invoices, provider intents) in the billing schema plus
// "_river", the one queue, leader and set of unique jobs every replica on the
// billing database shares, and the Solana Pay poller. The host's own jobs
// stay in its own River. Jobs queued before Start wait for it. It runs no
// DDL, and ctx ending stops nothing: Close stops what Start started. Call it
// once, before serving; a process that only serves requests need not.
func (e *Engine) Start(ctx context.Context) error {
	return e.engine.Start(ctx)
}

// Close stops what Start started and closes the engine, leaving the host's
// pool, Redis and Vault clients open, and leaves the replica set. It adds the
// signals counted so far and unregisters its instruments from Deps.Meter;
// drain your HTTP server first, as what a request counts after Close is not
// kept. Its handles answer nothing afterwards.
func (e *Engine) Close(ctx context.Context) error {
	if e == nil {
		return nil
	}
	e.reads.Close()
	return e.engine.Close(ctx)
}

// Ready reports whether the engine can serve: Postgres, the merchant
// directory and, once Start ran, OpenRails' own River. A process that only
// serves needs no Start. Optional providers never fail it (see Probes).
func (e *Engine) Ready(ctx context.Context) error { return e.engine.Ready(ctx) }

// Probe checks one optional dependency.
type Probe struct {
	// Name is stable for dashboards: openrails_psp_posture,
	// openrails_configuration, openrails_solana_crankers,
	// openrails_job_progress, openrails_replicas.
	Name string
	// Check returns nil while the dependency is usable; it honors ctx.
	Check func(context.Context) error
}

// Probes lists the optional dependencies the engine reconnects to in the
// background, for the host's dependency supervisor; the host probes its own
// connections (helpers/vault's Session.Probe for Vault). openrails_psp_posture fails while a PSP is unverified or disarmed.
// openrails_configuration fails while something configured is not served,
// naming each with why: an optional setting turned off, a declared merchant
// not provisioned yet, a merchant document refused (a PSP whose secret or
// declaration does not check). openrails_solana_crankers fails while a listed
// cranker cannot sign, or a plan with subscribers is owned by no listed
// cranker: its renewals are not pulled. openrails_job_progress, a read of
// River's tables, fails while OpenRails' queue has no leader, an OpenRails
// job runs past its timeout, no hourly billing pass was queued within a day
// and its timeout, a pass queued has not run to its end in that time, or the
// last one found renewals, retries, credit expiry or usage billing a day
// overdue. openrails_replicas fails while the processes running OpenRails on
// the database disagree on its OpenRails version, Redis, event store or a
// declared merchant's configuration: the provider writes that depend on it
// wait until they agree.
func (e *Engine) Probes() []Probe {
	var out []Probe
	for _, p := range e.engine.Probes() {
		out = append(out, Probe{Name: p.Name, Check: p.Check})
	}
	return out
}

// Route is one HTTP registration. Path is relative to the mount and uses
// net/http whole-segment wildcards; Handler reads Request.PathValue.
type Route struct {
	Method  string
	Path    string
	Handler http.Handler
}

// Routes returns the HTTP surface selection selects, with paths for the
// host's root router (adapters/http and adapters/gin mount them): the API
// under selection.Prefix and the admin console at its own path. It fails
// when the engine lacks what a selected group needs, before anything mounts.
// A standalone server's engine refuses: mount server.Routes.
func (e *Engine) Routes(selection Routes) ([]Route, error) {
	routes, err := e.engine.Routes(engineRoutes(selection))
	if err != nil {
		return nil, err
	}
	out := make([]Route, len(routes))
	for i, r := range routes {
		out[i] = Route{Method: r.Method, Path: r.Path, Handler: r.Handler}
	}
	return out, nil
}

// PublicConfig is the document GET /v1/config serves on the mount of
// selection (the Routes the host mounts), read in process without a request.
// A host puts it in its own page response and passes it to billing-ui's
// BillingProvider as config, so the page makes no /v1/config request of its
// own. A standalone server's engine refuses: read the server's GET
// /v1/config.
func (e *Engine) PublicConfig(selection Routes) (*billing.PublicConfig, error) {
	doc, err := e.engine.PublicConfig(engineRoutes(selection))
	if err != nil {
		return nil, err
	}
	return &doc, nil
}

// CustomerConfig is the document GET /v1/me/config serves on the mount of
// selection to the customer r is signed in as: r is the host's own request,
// whose credential selection.Auth verifies as that mount does. A host puts it
// in its own page response and passes it to billing-ui's BillingProvider as
// customerConfig. A refusal is the mount's, a *billing.StatusError.
func (e *Engine) CustomerConfig(selection Routes, r *http.Request) (*billing.CustomerConfig, error) {
	if r == nil {
		return nil, invalidErr("the host's request is required")
	}
	status, body, err := e.engine.CustomerConfig(engineRoutes(selection), r)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, statusErrorFromBody(status, http.Header{}, body)
	}
	var doc billing.CustomerConfig
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}
