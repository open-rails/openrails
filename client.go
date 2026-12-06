package openrails

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"
	auth "github.com/open-rails/authkit/auth"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/clientcache"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/sdktransport"
)

// Client is a handle on one merchant: its operations, grouped by task
// (Catalog, Access, Customers, Subscriptions, Checkouts, Invoices, Payments,
// Charges, Merchant, Events). Engine.Merchant makes one that calls
// OpenRails' services in this process; Remote.Merchant one that calls a
// server over HTTP. Each operation runs its route's checks in both. A handle
// is cheap, safe for concurrent use and owns no lifecycle.
type Client struct {
	// transport dispatches in-process SDK operations without HTTP/JSON; nil
	// for a remote or in-process-HTTP handle.
	transport sdktransport.Transport
	// engine is the in-process engine behind an Engine's handle; nil for a
	// remote one.
	engine *engine.Engine
	// invoker is the person an in-process handle's calls act for (ActingFor);
	// nil is the host's own work.
	invoker *auth.Invoker
	// tx is the host transaction a WithTx handle's writes join.
	tx pgx.Tx
	// inprocess marks HTTP over an in-process transport (the operator
	// tooling's and the critical suite's way to routes with no operation):
	// its merchant travels as a context value and it sends no credential.
	inprocess bool

	baseURL string
	client  *http.Client
	timeout time.Duration
	// merchantID is the handle's merchant.
	merchantID billing.MerchantID
	// token mints the per-call Bearer of a remote handle. It is the sole
	// credential; a mint failure fails the call.
	token     func(context.Context) (string, error)
	assertion *AssertionKey
	// reads answers cached reads; nil reads everything live.
	reads                 *clientcache.Reads
	entitlementChecks     *entitlementCheckCache
	entitlementCacheScope string
	// uncached reads everything live (Uncached).
	uncached bool
}

var errNoHandle = errors.New("openrails: a Client comes from Engine.Merchant or Remote.Merchant")

// CallOption configures a single SDK operation call.
type CallOption func(*callOptions)

type callOptions struct {
	idempotencyKey string
}

// WithIdempotencyKey attaches an Idempotency-Key to a mutating operation so a
// retry with the same key and parameters replays the original answer instead of
// running twice.
func WithIdempotencyKey(key string) CallOption {
	return func(o *callOptions) {
		o.idempotencyKey = key
	}
}

func resolveCallOptions(opts []CallOption) callOptions {
	var o callOptions
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}
	return o
}

// derive is a copy of the handle, sharing its transport and caches.
func (c *Client) derive() *Client {
	d := *c
	return &d
}

// MerchantID is the handle's merchant.
func (c *Client) MerchantID() billing.MerchantID { return c.merchantID }

// ActingFor is the in-process handle whose calls act for invoker, the person
// signed in at the host, by issuer and subject as the host's identity
// provider verified them. Each call is then theirs, as their own HTTP call
// would be: their destructive-action limits and holds apply. A handle naming
// no one is the host's own work: audited, never counted or held. An issuer
// beginning "openrails:" or an empty name is refused at the call
// (host_principal_invalid). A remote handle refuses: its credential names
// its caller.
func (c *Client) ActingFor(invoker auth.Invoker) (*Client, error) {
	switch {
	case c == nil:
		return nil, errNoHandle
	case c.engine == nil:
		return nil, fmt.Errorf("openrails: ActingFor is for an in-process handle; a remote handle's credential names its caller")
	}
	d := c.derive()
	d.invoker = &invoker
	d.transport = c.engine.NewSDKTransport(c.merchantID, d.invoker, d.tx)
	return d, nil
}

// Uncached is the handle reading everything from OpenRails: no catalog or
// configuration read and no entitlement check is answered from memory. Its
// entitlement checks still refresh the cache: an answer replaces allowed
// keys' entries and drops denied ones. Check through it when a revocation or
// credential change must be visible immediately.
func (c *Client) Uncached() *Client {
	if c == nil {
		return nil
	}
	d := c.derive()
	d.uncached = true
	return d
}

// WithTx is the in-process handle whose running-charge writes
// (Charges().Start and Stop) join tx, a transaction from the host's pool on
// the engine's database, so a charge starts or stops in the commit that
// records the host's work. OpenRails binds the handle's merchant to tx and
// never commits or rolls it back; after an error the host rolls back. Every
// other call on it is refused. A remote handle refuses.
func (c *Client) WithTx(tx pgx.Tx) (*Client, error) {
	switch {
	case c == nil:
		return nil, errNoHandle
	case c.engine == nil:
		return nil, fmt.Errorf("openrails: WithTx is for an in-process handle")
	case tx == nil:
		return nil, invalidErr("a transaction is required")
	}
	d := c.derive()
	d.tx = tx
	d.transport = c.engine.NewSDKTransport(c.merchantID, d.invoker, d.tx)
	return d, nil
}

// call runs one operation: in process, through c.transport; remote, the route
// over HTTP, args filling its wildcards, in as its query (GET) or body, key as
// its Idempotency-Key.
func call[T any](ctx context.Context, c *Client, route string, args []string, key string, in any) (T, error) {
	var out T
	switch {
	case c == nil:
		return out, errNoHandle
	case c.transport != nil:
		return out, c.transport.Do(ctx, sdktransport.Request{Route: route, Args: args, IdempotencyKey: key, In: in}, &out)
	default:
		return out, c.remote(ctx, route, args, key, in, &out)
	}
}

// fetchRead reads a cacheable route live and returns its JSON encoding.
func (c *Client) fetchRead(ctx context.Context, route string, q url.Values) ([]byte, error) {
	var out json.RawMessage
	if c.transport != nil {
		err := c.transport.Do(ctx, sdktransport.Request{Route: route, In: q}, &out)
		return out, err
	}
	err := c.remote(ctx, route, nil, "", q, &out)
	return out, err
}

func cachedRead[T any](ctx context.Context, c *Client, read billing.Read, route string, params any) (T, error) {
	var out T
	if c == nil {
		return out, errNoHandle
	}
	if c.transport != nil && c.transport.InTx() {
		return out, sdktransport.ErrOutsideTx
	}
	var checkOpen func() error
	if c.transport != nil {
		checkOpen = c.transport.CheckOpen
	}
	return clientcache.CachedRead(ctx, c.reads, c.merchantID, read, route, params, c.uncached, checkOpen, func(ctx context.Context, q url.Values) (T, error) {
		return call[T](ctx, c, route, nil, "", q)
	})
}

func (c *Client) products(ctx context.Context, params billing.ProductListParams) (billing.ListPage[billing.Product], error) {
	if c == nil {
		return billing.ListPage[billing.Product]{}, errNoHandle
	}
	if c.transport != nil && c.transport.InTx() {
		return billing.ListPage[billing.Product]{}, sdktransport.ErrOutsideTx
	}
	var checkOpen func() error
	if c.transport != nil {
		checkOpen = c.transport.CheckOpen
	}
	return clientcache.Products(ctx, c.reads, c.merchantID, params, c.uncached, checkOpen, func(ctx context.Context, q url.Values) (billing.ListPage[billing.Product], error) {
		return call[billing.ListPage[billing.Product]](ctx, c, sdktransport.RouteProducts, nil, "", q)
	})
}

// pages iterates a list from the page *cursor names, one call of next per
// page, ending after the last page or at the first error. Each iteration
// starts over from the first cursor.
func pages[T any](cursor *string, next func() (billing.ListPage[T], error)) iter.Seq2[T, error] {
	first := *cursor
	return func(yield func(T, error) bool) {
		*cursor = first
		for {
			page, err := next()
			if err != nil {
				var zero T
				yield(zero, err)
				return
			}
			for _, item := range page.Items {
				if !yield(item, nil) {
					return
				}
			}
			if page.Next == "" {
				return
			}
			*cursor = page.Next
		}
	}
}
