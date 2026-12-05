package openrails

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	auth "github.com/open-rails/authkit/auth"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/http/wireform"
	"github.com/open-rails/openrails/internal/service"
)

// Client is a handle on one merchant: its operations, grouped by task
// (Catalog, Access, Customers, Subscriptions, Checkouts, Invoices, Payments,
// Charges, Merchant, Events). Engine.Merchant makes one that calls
// OpenRails' services in this process; Remote.Merchant one that calls a
// server over HTTP. Each operation runs its route's checks in both. A handle
// is cheap, safe for concurrent use and owns no lifecycle.
type Client struct {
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
	reads                 *reads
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
	return d, nil
}

// joinsTx are the operations a WithTx handle runs in its transaction.
var joinsTx = map[string]bool{routeStartCharge: true, routeStopCharge: true}

var errOutsideTx = errors.New("openrails: a WithTx handle runs only Charges().Start and Stop")

// call runs one operation: in process, the route's gate and then direct,
// its service call; remote, the route over HTTP, args filling its
// wildcards, in as its query (GET) or body, key as its Idempotency-Key.
func call[T any](ctx context.Context, c *Client, route string, args []string, key string, in any, direct func(context.Context, *service.Service) (T, error)) (T, error) {
	var out T
	switch {
	case c == nil:
		return out, errNoHandle
	case c.engine == nil:
		return out, c.remote(ctx, route, args, key, in, &out)
	}
	// An id no path carries is refused before any I/O, as over HTTP.
	_, path, _ := strings.Cut(route, " ")
	if _, err := fillPath(path, args); err != nil {
		return out, err
	}
	switch {
	case c.tx != nil && !joinsTx[route]:
		return out, errOutsideTx
	}
	err := c.engine.Do(ctx, engine.Call{Route: route, Merchant: c.merchantID, Invoker: c.invoker, Tx: c.tx, Items: items(in)}, func(ctx context.Context, s *service.Service) error {
		var err error
		out, err = direct(ctx, s)
		return err
	})
	if err == nil {
		// The answer as its route writes it: times in UTC, empty lists [].
		if wire, ok := wireform.Of(out).(T); ok {
			out = wire
		}
	}
	return out, err
}

// items is what a batch spends of its route's operation limit: its Items.
func items(in any) int64 {
	v := reflect.Indirect(reflect.ValueOf(in))
	if v.Kind() == reflect.Struct {
		if f := v.FieldByName("Items"); f.IsValid() && f.Kind() == reflect.Slice {
			return int64(min(f.Len(), billing.MaxBatchItems))
		}
	}
	return 1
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
