package engine

import (
	"context"
	"errors"
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/http/embedhttp"
	"github.com/open-rails/openrails/internal/http/inprocess"
	"github.com/open-rails/openrails/internal/http/middleware"
	"github.com/open-rails/openrails/internal/http/router"
	httproutes "github.com/open-rails/openrails/internal/http/routes"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/sdktransport"
)

// InprocessBaseURL is the synthetic base of in-process HTTP. `.invalid`
// (RFC 2606) never resolves, so a request that bypassed the in-process
// transport fails instead of leaking onto the network.
const InprocessBaseURL = "http://openrails.invalid"

var errNoHandle = errors.New("openrails: a Client comes from embedded.Engine.Merchant or openrails.Remote.Merchant")

// inprocessHTTPTransport binds merchant and optional invoker as context values
// on an in-process HTTP round trip, stripping remote-only headers so the
// in-process handler recognizes host authority without leaking credentials.
type inprocessHTTPTransport struct {
	merchant billing.MerchantID
	invoker  *billingauth.Invoker
	next     http.RoundTripper
}

func (t inprocessHTTPTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	ctx := inprocess.WithMerchant(r.Context(), t.merchant)
	if t.invoker != nil {
		ctx = inprocess.WithInvoker(ctx, *t.invoker)
	}
	req := r.Clone(ctx)
	req.Header.Del("Authorization")
	req.Header.Del(merchant.ExpectedHeader)
	resp, err := t.next.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && len(resp.Header.Values(merchant.BoundHeader)) == 0 {
		if resp.Header == nil {
			resp.Header = make(http.Header)
		}
		resp.Header.Set(merchant.BoundHeader, t.merchant.String())
	}
	return resp, nil
}

// NewClient builds an *openrails.Client for merchant over an in-process
// transport (inprocess.NewTransport), for Send and Stream: operator tooling's
// database-only runtimes.
func NewClient(transport http.RoundTripper, mid billing.MerchantID) any {
	return sdktransport.NewInProcessHTTPClient(
		mid,
		InprocessBaseURL,
		inprocessHTTPTransport{merchant: mid, next: transport},
	)
}

// httpHandle returns handle as an HTTP client: a remote or in-process-HTTP
// handle itself, or an embedded direct-dispatch handle wrapped over the
// engine's in-memory HTTP mount.
func httpHandle(handle any) (any, error) {
	if handle == nil {
		return nil, errNoHandle
	}
	if t, ok := sdktransport.TransportOf(handle).(*SDKTransport); ok && t != nil {
		return sdktransport.NewInProcessHTTPClient(
			t.Merchant(),
			InprocessBaseURL,
			inprocessHTTPTransport{
				merchant: t.Merchant(),
				invoker:  t.Invoker(),
				next:     t.Engine().Transport(),
			},
		), nil
	}
	return handle, nil
}

// Transport is HTTP into the engine's staff and programmatic routes, each
// call acting as the host bound to its merchant: Send and Stream reach the
// routes the Go client has no operation for through it. Operations call
// their services directly (Do).
func (e *Engine) Transport() http.RoundTripper {
	rt := e.App.Runtime
	// Mounted at the first call, so what a host adds to the runtime after
	// New is served.
	served := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.handlerOnce.Do(func() { e.handler = newServiceHandler(rt) })
		e.handler.ServeHTTP(w, r)
	})
	return engineTransport{engine: e, next: inprocess.NewTransport(served)}
}

type engineTransport struct {
	engine *Engine
	next   http.RoundTripper
}

func (t engineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := t.engine.CheckOpen(); err != nil {
		return nil, err
	}
	return t.next.RoundTrip(r)
}

// LiveMerchant is id's directory row while it is a live merchant:
// billing.ErrMerchantUnresolved for an unknown, deleted or archived one.
func (e *Engine) LiveMerchant(ctx context.Context, id billing.MerchantID) (*merchants.Merchant, error) {
	if err := e.CheckOpen(); err != nil {
		return nil, err
	}
	directory := e.App.Runtime.Merchants
	if id.IsZero() || directory == nil {
		return nil, billing.ErrMerchantUnresolved
	}
	m, err := directory.Get(ctx, id)
	switch {
	case errors.Is(err, billing.ErrMerchantNotFound):
		return nil, billing.ErrMerchantUnresolved
	case err != nil:
		return nil, err
	case m == nil || m.Status != merchants.StatusActive:
		return nil, billing.ErrMerchantUnresolved
	}
	return m, nil
}

// newServiceHandler mounts the staff and programmatic routes, gated by the
// transport's own credential: the host's merchant-owner authority, a context
// value no network request carries. Ambient host context is stripped before
// it. It serves no customer routes.
func newServiceHandler(rt *app.Runtime) http.Handler {
	mux := &router.Table{Log: rt.Log}
	opts := httproutes.HostOptions()
	caps := embedhttp.CapabilitiesFor(rt, opts.Groups, embedhttp.ProviderRoutesForRuntime(rt, nil), nil)
	opts.Capabilities = &caps
	httproutes.RegisterMetaRoutes(rt.Log, router.NewMux(mux, "", rt), opts)
	httproutes.RegisterStaffRoutes(rt.Log, router.NewMux(mux, "/v1", rt), rt, opts)
	httproutes.RegisterAppRoutes(router.NewMux(mux, "/v1", rt), rt, opts)
	// The same body cap the HTTP mounts apply: an oversized request gets the
	// same 413 envelope in every deployment.
	return middleware.RequestLimitsHTTP(middleware.DefaultMaxBodyBytes)(mux.Handler())
}
