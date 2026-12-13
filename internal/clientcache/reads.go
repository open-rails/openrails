// Package clientcache implements the in-memory read cache for catalog and
// merchant configuration reads, independent of HTTP or embedded engine
// transports.
package clientcache

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/helpers/cache"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/wireform"
	"github.com/open-rails/openrails/internal/sdktransport"
)

// Transport is how a handle reaches OpenRails, which sets what a read costs.
type Transport string

const (
	InProcess Transport = "embedded"
	OverHTTP  Transport = "http"
)

// Refusal names one ReadCache override that could not be served and was
// ignored.
type Refusal struct {
	Field string
	Err   error
}

// FetchFunc reads a route live for merchant and returns its encoded JSON
// answer, or the refusal as the call answers it.
type FetchFunc func(ctx context.Context, merchant billing.MerchantID, route string, q url.Values) ([]byte, error)

// readPolicies is the default policy of every cached read, by transport: an
// in-process read costs a database query, a remote one an HTTP round trip.
// A read a transport does not list reads live there. Customer and money
// reads are never cached.
var readPolicies = map[Transport]billing.ReadCache{
	InProcess: {
		billing.ReadCatalog: {RefreshAfter: time.Minute, MaxStale: 10 * time.Minute},
		// The engine already serves merchant configuration from memory.
	},
	OverHTTP: {
		billing.ReadCatalog:               {RefreshAfter: 10 * time.Minute, MaxStale: time.Hour},
		billing.ReadMerchantConfiguration: {RefreshAfter: 30 * time.Second, MaxStale: 10 * time.Minute},
	},
}

// readChanges are the writes that change cached reads: a handle's own HTTP
// write at one of these paths drops what its transport holds for the
// merchant; in process the engine announces each change (OnMerchantChange).
var readChanges = []string{
	"/v1/catalog/",
	"/v1/products",
	"/v1/prices",
	"/v1/provider-prices",
	"/v1/meters",
	"/v1/allowances",
	"/v1/price-migrations",
	"/v1/discounts",
	"/v1/discount-codes",
	"/v1/configuration",
	"/v1/billing-archive",
}

// Reads serves one transport's cached reads for each merchant it reaches.
type Reads struct {
	fetch FetchFunc
	// gens advance on each change to a merchant, so its old answers are
	// never read again.
	gens    sync.Map // billing.MerchantID -> *atomic.Uint64
	answers map[billing.Read]*cache.Cache[readKey, answer]
	// products are ListProducts' items by key or id, cached one by one.
	products *cache.Cache[itemKey, answer]
}

type readKey struct {
	merchant     billing.MerchantID
	gen          uint64
	route, query string
}

// itemKey is one item of a list read: by is its batch parameter (keys or
// ids) and query the read's other parameters.
type itemKey struct {
	merchant billing.MerchantID
	gen      uint64
	query    string
	by       string
	value    string
}

// answer is a cached response: its body, or the refusal the server answered.
// An item answer with neither is an item that does not exist.
type answer struct {
	body    []byte
	refusal *billing.StatusError
}

// loadError carries a load's own error through the cache's wrapping.
type loadError struct{ err error }

func (e loadError) Error() string { return e.err.Error() }
func (e loadError) Unwrap() error { return e.err }

// New builds t's caches under overrides; timeout bounds each load (zero:
// the cache default). An override it cannot serve keeps its read's default
// and is named in refused.
func New(t Transport, overrides billing.ReadCache, timeout time.Duration, fetch FetchFunc) (_ *Reads, refused []Refusal, err error) {
	policies, refused := readPoliciesFor(t, overrides)
	r := &Reads{fetch: fetch, answers: map[billing.Read]*cache.Cache[readKey, answer]{}}
	for read, policy := range policies {
		options := cache.Options{Name: "openrails." + string(read) + "." + string(t), RefreshAfter: policy.RefreshAfter, MaxStale: policy.MaxStale, LoadTimeout: timeout}
		if r.answers[read], err = cache.New(options, r.loadAnswers); err != nil {
			return nil, nil, err
		}
		if read == billing.ReadCatalog {
			options.Name = "openrails.products." + string(t)
			if r.products, err = cache.New(options, r.loadProducts); err != nil {
				return nil, nil, err
			}
		}
	}
	return r, refused, nil
}

// readPoliciesFor is t's default policies with overrides applied; a zero
// override turns its read off. An override naming no read, or whose bounds
// are out of order, is ignored and named in refused.
func readPoliciesFor(t Transport, overrides billing.ReadCache) (billing.ReadCache, []Refusal) {
	out := billing.ReadCache{}
	for read, policy := range readPolicies[t] {
		out[read] = policy
	}
	var refused []Refusal
	for _, read := range slices.Sorted(maps.Keys(overrides)) {
		policy := overrides[read]
		field := "read_cache." + string(read)
		if _, ok := readPolicies[OverHTTP][read]; !ok {
			refused = append(refused, Refusal{Field: field, Err: fmt.Errorf("names an unknown read; ignored")})
			continue
		}
		switch {
		case policy == billing.ReadPolicy{}:
			delete(out, read)
		case policy.RefreshAfter <= 0 || policy.MaxStale <= policy.RefreshAfter:
			refused = append(refused, Refusal{Field: field, Err: fmt.Errorf("needs 0 < RefreshAfter < MaxStale; the default applies")})
		default:
			out[read] = policy
		}
	}
	return out, refused
}

// Close releases the caches' background work; they keep answering.
func (r *Reads) Close() {
	if r == nil {
		return
	}
	for _, c := range r.answers {
		c.Close()
	}
	if r.products != nil {
		r.products.Close()
	}
}

func (r *Reads) counter(id billing.MerchantID) *atomic.Uint64 {
	g, ok := r.gens.Load(id)
	if !ok {
		g, _ = r.gens.LoadOrStore(id, new(atomic.Uint64))
	}
	return g.(*atomic.Uint64)
}

func (r *Reads) gen(id billing.MerchantID) uint64 { return r.counter(id).Load() }

// Forget drops every answer held for merchant id.
func (r *Reads) Forget(id billing.MerchantID) {
	if r != nil {
		r.counter(id).Add(1)
	}
}

func (r *Reads) cacheOf(read billing.Read) *cache.Cache[readKey, answer] {
	if r == nil {
		return nil
	}
	return r.answers[read]
}

// CachedRead reads route with params from memory when its policy allows, or
// calls live when uncached or bypassed.
func CachedRead[T any](ctx context.Context, r *Reads, merchant billing.MerchantID, read billing.Read, route string, params any, uncached bool, checkOpen func() error, live func(context.Context, url.Values) (T, error)) (T, error) {
	var out T
	q := url.Values{}
	if params != nil {
		var err error
		if q, err = wireform.Encode(params); err != nil {
			return out, fmt.Errorf("openrails: encode query: %w", err)
		}
	}
	answers := r.cacheOf(read)
	if answers == nil || uncached || ctx.Err() != nil {
		return live(ctx, q)
	}
	if checkOpen != nil {
		if err := checkOpen(); err != nil {
			return out, err
		}
	}
	key := readKey{merchant: merchant, gen: r.gen(merchant), route: route, query: q.Encode()}
	got, err := answers.Get(ctx, []readKey{key})
	a, ok := got[key]
	switch {
	case !ok:
		return out, readFailure(ctx, err)
	case a.refusal != nil:
		refusal := *a.refusal
		return out, &refusal
	}
	return out, DecodeJSON(a.body, &out)
}

// Products is one page of ListProducts. A read of named products that fits
// on one page is answered from memory product by product.
func Products(ctx context.Context, r *Reads, merchant billing.MerchantID, params billing.ProductListParams, uncached bool, checkOpen func() error, live func(context.Context, url.Values) (billing.ListPage[billing.Product], error)) (billing.ListPage[billing.Product], error) {
	by, values, ok := productBatch(params)
	if !ok || r == nil || r.products == nil || uncached || ctx.Err() != nil {
		return CachedRead(ctx, r, merchant, billing.ReadCatalog, sdktransport.RouteProducts, params, uncached, checkOpen, live)
	}
	filter := params
	filter.PageRequest, filter.IDs, filter.Keys = billing.PageRequest{}, nil, nil
	q, err := wireform.Encode(filter)
	if err != nil {
		return billing.ListPage[billing.Product]{}, fmt.Errorf("openrails: encode query: %w", err)
	}
	out, err := r.namedProducts(ctx, merchant, q.Encode(), by, values, checkOpen)
	if err != nil {
		return billing.ListPage[billing.Product]{}, err
	}
	return *out, nil
}

// namedProducts answers ListProducts from its items, loading the ones not
// cached in one request, in the server's order: newest first, then by id.
func (r *Reads) namedProducts(ctx context.Context, merchant billing.MerchantID, query, by string, values []string, checkOpen func() error) (*billing.ListPage[billing.Product], error) {
	if checkOpen != nil {
		if err := checkOpen(); err != nil {
			return nil, err
		}
	}
	gen := r.gen(merchant)
	keys := make([]itemKey, len(values))
	for i, value := range values {
		keys[i] = itemKey{merchant: merchant, gen: gen, query: query, by: by, value: value}
	}
	got, err := r.products.Get(ctx, keys)
	out := &billing.ListPage[billing.Product]{Items: make([]billing.Product, 0, len(keys))}
	for _, key := range keys {
		a, ok := got[key]
		switch {
		case !ok:
			failErr := readFailure(ctx, err)
			// Request-wide 4xx errors belong to the batch call, not to individual
			// items; clear any per-key failure backoff recorded by the cache so
			// subsequent valid reads of those keys succeed immediately.
			if refusal(failErr) != nil {
				missing := make([]itemKey, 0, len(keys))
				for _, k := range keys {
					if _, present := got[k]; !present {
						missing = append(missing, k)
					}
				}
				r.products.Invalidate(missing...)
			}
			return nil, failErr
		case a.refusal != nil:
			refusal := *a.refusal
			return nil, &refusal
		case a.body == nil:
			continue
		}
		var product billing.Product
		if err := DecodeJSON(a.body, &product); err != nil {
			return nil, err
		}
		out.Items = append(out.Items, product)
	}
	slices.SortFunc(out.Items, func(a, b billing.Product) int {
		if order := b.CreatedAt.Compare(a.CreatedAt); order != 0 {
			return order
		}
		x, y := uuid.UUID(a.ID), uuid.UUID(b.ID)
		return bytes.Compare(y[:], x[:])
	})
	return out, nil
}

// readFailure is the error a load returned, as the uncached call returns it.
func readFailure(ctx context.Context, err error) error {
	var failed loadError
	switch {
	case errors.As(err, &failed):
		return failed.err
	case ctx.Err() != nil:
		return fmt.Errorf("%w: %w", billing.ErrUnreachable, ctx.Err())
	case err == nil:
		return fmt.Errorf("%w: the read returned nothing", billing.ErrUnreachable)
	}
	return err
}

// refusal is err when it is the server's settled answer, a 4xx that the same
// request would get again; a transient failure is nil.
func refusal(err error) *billing.StatusError {
	var status *billing.StatusError
	if !errors.As(err, &status) || status.Status < 400 || status.Status >= 500 {
		return nil
	}
	switch status.Status {
	case http.StatusUnauthorized, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return nil
	}
	return status
}

func (r *Reads) loadAnswers(ctx context.Context, keys []readKey) (map[readKey]answer, error) {
	out := make(map[readKey]answer, len(keys))
	var errs []error
	for _, key := range keys {
		q, err := url.ParseQuery(key.query)
		var body []byte
		if err == nil {
			body, err = r.fetch(ctx, key.merchant, key.route, q)
		}
		switch status := refusal(err); {
		case err == nil:
			out[key] = answer{body: body}
		case status != nil:
			out[key] = answer{refusal: status}
		default:
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return out, loadError{errs[0]}
	}
	return out, nil
}

// productBatch is the batch parameter ListProducts answers item by item:
// ids alone, or keys that fit on one page. ok is false for any other list.
func productBatch(params billing.ProductListParams) (by string, values []string, ok bool) {
	switch {
	case params.IDs != nil:
		if params.PageRequest != (billing.PageRequest{}) || len(params.Keys) > 0 || params.Archived != nil || params.TierGroup != "" || len(params.Entitlements) > 0 || params.ForSale != nil {
			return "", nil, false
		}
		if len(params.IDs) == 0 {
			return "", nil, false
		}
		for _, id := range params.IDs {
			if id.IsZero() {
				return "", nil, false
			}
			values = append(values, id.String())
		}
		by = "ids"
	case len(params.Keys) > 0 && params.Cursor == "" && params.Limit >= 0 && params.Limit <= billing.MaxPageLimit:
		for _, k := range params.Keys {
			if strings.TrimSpace(k) == "" {
				return "", nil, false
			}
		}
		values, by = slices.Clone(params.Keys), "keys"
	default:
		return "", nil, false
	}
	slices.Sort(values)
	values = slices.Compact(values)
	// A read the server would refuse goes to it.
	if len(params.IDs) > billing.MaxBatchItems || len(params.Keys) > billing.MaxBatchItems || len(params.Entitlements) > billing.MaxBatchItems ||
		by == "keys" && len(values) > cmp.Or(params.Limit, billing.DefaultPageLimit) {
		return "", nil, false
	}
	return by, values, true
}

// loadProducts reads the products keys name, one request per list.
func (r *Reads) loadProducts(ctx context.Context, keys []itemKey) (map[itemKey]answer, error) {
	type list struct {
		merchant  billing.MerchantID
		gen       uint64
		query, by string
	}
	lists := map[list][]itemKey{}
	for _, key := range keys {
		l := list{key.merchant, key.gen, key.query, key.by}
		lists[l] = append(lists[l], key)
	}
	out := make(map[itemKey]answer, len(keys))
	var errs []error
	for l, items := range lists {
		q, err := url.ParseQuery(l.query)
		if err != nil {
			return out, loadError{err}
		}
		values := make([]string, len(items))
		for i, item := range items {
			values[i] = item.value
		}
		if l.by == "ids" {
			q.Set("ids", strings.Join(values, ","))
		} else {
			q["keys"] = values
			q.Set("limit", strconv.Itoa(len(values)))
		}
		var page struct {
			Data []json.RawMessage `json:"data"`
		}
		body, err := r.fetch(ctx, l.merchant, sdktransport.RouteProducts, q)
		if err == nil {
			err = DecodeJSON(body, &page)
		}
		// Never cache request-wide 4xx errors onto individual product keys:
		// per-item absence arrives as 200 with omitted items, whereas a 4xx
		// refusal belongs to the caller's batch request alone.
		if err != nil {
			errs = append(errs, err)
			continue
		}
		found := make(map[string]json.RawMessage, len(page.Data))
		for _, raw := range page.Data {
			var head struct {
				ID  string `json:"id"`
				Key string `json:"key"`
			}
			if err := json.Unmarshal(raw, &head); err != nil {
				return out, loadError{fmt.Errorf("%w: decode response: %w", billing.ErrUnreachable, err)}
			}
			if l.by == "ids" {
				found[head.ID] = raw
			} else {
				found[head.Key] = raw
			}
		}
		for _, item := range items {
			out[item] = answer{body: found[item.value]}
		}
	}
	if len(errs) > 0 {
		return out, loadError{errs[0]}
	}
	return out, nil
}

// ChangesReads reports whether a request of method at path can change what
// the handle's transport caches.
func ChangesReads(method, path string) bool {
	return method != http.MethodGet && slices.ContainsFunc(readChanges, func(prefix string) bool { return strings.HasPrefix(path, prefix) })
}

// DecodeJSON decodes the one JSON value of a response body into out.
func DecodeJSON(body []byte, out any) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(out); err != nil {
		return fmt.Errorf("%w: decode response: %w", billing.ErrUnreachable, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("%w: response must contain one JSON value", billing.ErrUnreachable)
	}
	return nil
}
