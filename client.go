package openrails

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/clientcache"
	"github.com/open-rails/openrails/internal/sdktransport"
)

func init() {
	sdktransport.NewInProcessClient = func(merchant billing.MerchantID, transport sdktransport.Transport, reads any) any {
		var rc *clientcache.Reads
		if reads != nil {
			rc = reads.(*clientcache.Reads)
		}
		return &Client{
			transport:  transport,
			merchantID: merchant,
			reads:      rc,
		}
	}
	sdktransport.TransportOf = func(handle any) sdktransport.Transport {
		c, ok := handle.(*Client)
		if !ok || c == nil {
			return nil
		}
		return c.transport
	}
	sdktransport.WithTransport = func(handle any, transport sdktransport.Transport) (any, error) {
		c, ok := handle.(*Client)
		if !ok || c == nil {
			return nil, errNoHandle
		}
		d := c.derive()
		d.transport = transport
		return d, nil
	}
	sdktransport.NewInProcessHTTPClient = func(merchant billing.MerchantID, baseURL string, transport http.RoundTripper) any {
		return &Client{
			baseURL:    baseURL,
			client:     &http.Client{Transport: transport},
			merchantID: merchant,
			token:      inprocessToken,
		}
	}
	sdktransport.SendHTTP = func(ctx context.Context, handle any, route string, args []string, key string, in, out any) error {
		c, ok := handle.(*Client)
		if !ok || c == nil {
			return errNoHandle
		}
		return c.remote(ctx, route, args, key, in, out)
	}
	sdktransport.StreamHTTP = func(ctx context.Context, handle any, method, path string, body io.Reader, header http.Header, consume func(*http.Response) error) error {
		c, ok := handle.(*Client)
		if !ok || c == nil {
			return errNoHandle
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

func inprocessToken(context.Context) (string, error) { return "inprocess", nil }

// Client is a handle on one merchant: its operations, grouped by task
// (Catalog, Entitlements, Customers, Subscriptions, Checkouts, Invoices,
// Payments, UsageSessions, Usage, Merchant, WebhookEndpoints, Events).
// embedded.Engine.Merchant makes one that calls OpenRails' services in this
// process; Remote.Merchant one that calls a server over HTTP. Each operation
// runs its route's checks in both. A handle is cheap, safe for concurrent use
// and owns no lifecycle.
type Client struct {
	// transport dispatches in-process SDK operations without HTTP/JSON; nil
	// for a remote or in-process-HTTP handle.
	transport sdktransport.Transport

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

var errNoHandle = errors.New("openrails: a Client comes from embedded.Engine.Merchant or openrails.Remote.Merchant")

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

// paged pages a list route for *params.
func paged[P, T any](ctx context.Context, c *Client, route string, params *P, cursor *string) iter.Seq2[T, error] {
	return pages(cursor, func() (billing.ListPage[T], error) {
		return call[billing.ListPage[T]](ctx, c, route, nil, "", *params)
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
