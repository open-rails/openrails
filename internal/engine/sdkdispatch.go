package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/sdktransport"
	"github.com/open-rails/openrails/internal/service"
)

// SDKTransport implements sdktransport.Transport over an in-process *Engine,
// dispatching every SDK route directly to *service.Service inside Engine.Do
// with zero JSON/HTTP overhead.
type SDKTransport struct {
	eng      *Engine
	merchant billing.MerchantID
	invoker  *billingauth.Invoker
	tx       pgx.Tx
}

var _ sdktransport.Transport = (*SDKTransport)(nil)

// NewSDKTransport builds an in-process SDK transport bound to merchant,
// optional invoker (ActingFor), and optional transaction (WithTx).
func (e *Engine) NewSDKTransport(merchant billing.MerchantID, invoker *billingauth.Invoker, tx pgx.Tx) *SDKTransport {
	return &SDKTransport{
		eng:      e,
		merchant: merchant,
		invoker:  invoker,
		tx:       tx,
	}
}

// CheckOpen reports whether the backing engine is still open.
func (t *SDKTransport) CheckOpen() error {
	return t.eng.CheckOpen()
}

// InTx reports whether this transport joins a caller-managed transaction.
func (t *SDKTransport) InTx() bool {
	return t != nil && t.tx != nil
}

// HasInvoker reports whether this transport acts for a host-verified person (ActingFor).
func (t *SDKTransport) HasInvoker() bool {
	return t != nil && t.invoker != nil
}

// Engine returns the backing engine.
func (t *SDKTransport) Engine() *Engine {
	if t == nil {
		return nil
	}
	return t.eng
}

// Merchant returns the bound merchant ID.
func (t *SDKTransport) Merchant() billing.MerchantID {
	if t == nil {
		return billing.MerchantID{}
	}
	return t.merchant
}

// Invoker returns the bound person invoker, or nil.
func (t *SDKTransport) Invoker() *billingauth.Invoker {
	if t == nil {
		return nil
	}
	return t.invoker
}

// WithTx returns a derived SDKTransport joining tx.
func (t *SDKTransport) WithTx(tx pgx.Tx) *SDKTransport {
	return t.eng.NewSDKTransport(t.merchant, t.invoker, tx)
}

// WithInvoker returns a derived SDKTransport acting for invoker.
func (t *SDKTransport) WithInvoker(invoker *billingauth.Invoker) *SDKTransport {
	return t.eng.NewSDKTransport(t.merchant, invoker, t.tx)
}

// Do validates path arguments and transaction bounds, enters the route's host
// gate via Engine.Do, dispatches directly to *service.Service, and writes the
// wire-normalized result into outPtr.
func (t *SDKTransport) Do(ctx context.Context, req sdktransport.Request, outPtr any) error {
	// An id no path carries is refused before any I/O, as over HTTP.
	_, path, _ := strings.Cut(req.Route, " ")
	if _, err := sdktransport.FillPath(path, req.Args); err != nil {
		return err
	}
	if t.tx != nil && !sdktransport.JoinsTx(req.Route) {
		return sdktransport.ErrOutsideTx
	}
	handler, ok := sdkDispatchTable[req.Route]
	if !ok {
		return fmt.Errorf("openrails: unknown in-process SDK route %q", req.Route)
	}
	var result any
	err := t.eng.Do(ctx, Call{
		Route:    req.Route,
		Merchant: t.merchant,
		Invoker:  t.invoker,
		Tx:       t.tx,
		Items:    sdktransport.Items(req.In),
	}, func(ctx context.Context, s *service.Service) error {
		var err error
		result, err = handler(ctx, t, s, req)
		return err
	})
	if err != nil {
		return err
	}
	return sdktransport.WriteResult(outPtr, result)
}

type sdkDispatchFunc func(ctx context.Context, t *SDKTransport, s *service.Service, req sdktransport.Request) (any, error)

// SDKDispatchRoutes returns the sorted list of routes registered in the
// in-process SDK dispatcher.
func SDKDispatchRoutes() []string {
	routes := make([]string, 0, len(sdkDispatchTable))
	for route := range sdkDispatchTable {
		routes = append(routes, route)
	}
	slices.Sort(routes)
	return routes
}
