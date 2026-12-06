package sdktransport

import (
	"context"
	"io"
	"net/http"

	"github.com/open-rails/openrails/billing"
)

// Hooks wired by package openrails in init() so package embedded and
// internal/engine can construct, derive, and inspect *openrails.Client
// without package openrails importing embedded or exporting internal types.
var (
	// NewInProcessClient builds an *openrails.Client backed by transport
	// and reads (*clientcache.Reads, or nil for uncached).
	NewInProcessClient func(merchant billing.MerchantID, transport Transport, reads any) any

	// TransportOf returns the Transport backing handle (*openrails.Client),
	// or nil when handle is not an in-process *openrails.Client.
	TransportOf func(handle any) Transport

	// WithTransport derives a copy of handle (*openrails.Client) with
	// transport replaced.
	WithTransport func(handle any, transport Transport) (any, error)

	// NewInProcessHTTPClient builds an *openrails.Client sending HTTP over
	// transport against baseURL (used by operator tooling and engine.Send/Stream).
	NewInProcessHTTPClient func(merchant billing.MerchantID, baseURL string, transport http.RoundTripper) any

	// SendHTTP runs a route over a remote or in-process-HTTP *openrails.Client.
	SendHTTP func(ctx context.Context, handle any, route string, args []string, key string, in, out any) error

	// StreamHTTP runs a streaming HTTP request over a remote or in-process-HTTP *openrails.Client.
	StreamHTTP func(ctx context.Context, handle any, method, path string, body io.Reader, header http.Header, consume func(*http.Response) error) error
)
