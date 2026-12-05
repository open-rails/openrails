package openrails

import (
	"bytes"
	"context"
	"crypto"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/http/inprocess"
	"github.com/open-rails/openrails/internal/http/wireform"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
)

// RemoteCredential is how a remote handle proves itself: exactly one of
// APIKey and Token. A credential is bound to one merchant, the one its
// handle's calls act on.
type RemoteCredential struct {
	// APIKey is a static OpenRails API key.
	APIKey string
	// Token returns the Bearer for each call: a merchant-bound access token
	// the backend obtains from its issuer. It must be safe for concurrent
	// use; an error or an empty token fails the call.
	Token func(context.Context) (string, error)
	// Assertion signs customer tokens (Customers().CreateToken). Nil leaves
	// them unavailable.
	Assertion *AssertionKey
}

// AssertionKey is a merchant backend's signing key, registered with the
// server's AuthKit as the merchant's remote application.
type AssertionKey struct {
	// Issuer is the remote application's issuer: the assertions' iss.
	Issuer string
	// KeyID is the kid the key is registered under.
	KeyID string
	// Signer holds the private key: RSA (RS256), ECDSA P-256, P-384 or P-521
	// (ES256, ES384, ES512) or Ed25519 (EdDSA).
	Signer crypto.Signer
	// TokenURL is the token endpoint assertions are redeemed at, and their
	// aud: the server's AuthKit issuer followed by /oauth2/token. It is not
	// discovered.
	TokenURL string
}

// RemoteOptions configures NewRemote.
type RemoteOptions struct {
	// Credentials holds one credential per merchant the process acts on, by
	// merchant ID. Each call sends OpenRails-Expected-Merchant, so the server
	// refuses a misfiled credential before the operation runs, and each
	// success must name the merchant in OpenRails-Bound-Merchant.
	Credentials map[billing.MerchantID]RemoteCredential
	// HTTPClient is the transport (custom TLS or connection pooling). Nil
	// uses Go's default. The client never follows a redirect: a copy of it
	// is used.
	HTTPClient *http.Client
	// Timeout bounds each call without extending the caller's deadline, also
	// through HTTPClient. Zero leaves the caller's context and the transport
	// in charge.
	Timeout time.Duration
	// ReadCache overrides how long catalog and configuration reads are
	// served from memory; nil keeps the defaults.
	ReadCache billing.ReadCache
	// EntitlementCheckCache configures the entitlement check cache, on by
	// default for APIKey credentials.
	EntitlementCheckCache EntitlementCheckCacheOptions
	// Logger receives the client's warnings. Nil is slog.Default(), read once
	// by NewRemote.
	Logger *slog.Logger
}

// Remote is a standalone or hosted OpenRails server reached over HTTP, for
// the merchants the process holds credentials for. It has nothing that spans
// merchants: Merchant returns each one's handle.
type Remote struct {
	baseURL string
	client  *http.Client
	handles map[billing.MerchantID]*Client
	reads   *reads
}

// NewRemote builds the client of a standalone or hosted server, the one this
// module ships with. It validates static configuration without I/O; Ready
// checks reachability.
func NewRemote(baseURL string, opts RemoteOptions) (*Remote, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if err := validateBaseURL(baseURL); err != nil {
		return nil, err
	}
	if len(opts.Credentials) == 0 {
		return nil, fmt.Errorf("openrails: RemoteOptions.Credentials names no merchant")
	}
	r := &Remote{baseURL: baseURL, client: noRedirects(opts.HTTPClient), handles: make(map[billing.MerchantID]*Client, len(opts.Credentials))}
	entitlementChecks, err := newEntitlementCheckCache(opts.EntitlementCheckCache)
	if err != nil {
		return nil, err
	}
	var refused []config.Degradation
	if r.reads, refused, err = newReads(overHTTP, opts.ReadCache, opts.Timeout, func(id billing.MerchantID) *Client { return r.handles[id] }); err != nil {
		return nil, err
	}
	warnRefused(logx.New(opts.Logger), refused)
	for id, credential := range opts.Credentials {
		if id.IsZero() {
			return nil, fmt.Errorf("openrails: RemoteOptions.Credentials holds a credential under the zero merchant ID")
		}
		handle, err := newRemoteHandle(baseURL, r.client, opts.Timeout, id, credential, entitlementChecks)
		if err != nil {
			return nil, fmt.Errorf("openrails: credential of merchant %s: %w", id, err)
		}
		handle.reads = r.reads
		r.handles[id] = handle
	}
	return r, nil
}

// warnRefused logs each RemoteOptions setting the client ignored.
func warnRefused(logger *slog.Logger, refused []config.Degradation) {
	for _, d := range refused {
		logger.Warn("openrails: RemoteOptions setting ignored", "subject", d.Field, logx.Err(d.Err))
	}
}

func newRemoteHandle(baseURL string, client *http.Client, timeout time.Duration, id billing.MerchantID, credential RemoteCredential, entitlementChecks *entitlementCheckCache) (*Client, error) {
	key := strings.TrimSpace(credential.APIKey)
	token := credential.Token
	switch {
	case key != "" && token != nil:
		return nil, fmt.Errorf("set APIKey or Token, not both")
	case key != "":
		token = func(context.Context) (string, error) { return key, nil }
	case token == nil:
		return nil, fmt.Errorf("an APIKey or a Token is required")
	}
	if err := credential.Assertion.validate(); err != nil {
		return nil, err
	}
	handle := &Client{baseURL: baseURL, client: client, timeout: timeout, merchantID: id, token: token, assertion: credential.Assertion}
	if entitlementChecks != nil && key != "" {
		handle.entitlementChecks = entitlementChecks
		handle.entitlementCacheScope = entitlementDigest([]byte(key))
	}
	return handle, nil
}

// Merchant is the handle of merchant id, acting with the credential filed
// under it. A merchant with no credential is billing.ErrMerchantUnresolved.
func (r *Remote) Merchant(id billing.MerchantID) (*Client, error) {
	handle, ok := r.handles[id]
	if !ok {
		return nil, fmt.Errorf("%w: no credential for merchant %s (RemoteOptions.Credentials)", billing.ErrMerchantUnresolved, id)
	}
	return handle, nil
}

// Ready reports whether the server can serve: its /health/ready.
func (r *Remote) Ready(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.baseURL+"/health/ready", nil)
	if err != nil {
		return err
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", billing.ErrUnreachable, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: %s/health/ready answered %d", billing.ErrUnreachable, r.baseURL, resp.StatusCode)
	}
	return nil
}

// Close releases the transport's idle connections and the read caches'
// background work; handles stay usable.
func (r *Remote) Close(context.Context) error {
	if r != nil {
		r.client.CloseIdleConnections()
		r.reads.close()
	}
	return nil
}

// BoundMerchantError reports a credential bound to another merchant than
// its handle's. The server refused the operation before it ran; the response
// is discarded.
type BoundMerchantError struct {
	// Merchant is the handle's: the ID the credential was filed under in
	// RemoteOptions.Credentials.
	Merchant billing.MerchantID
	// Bound is the merchant the credential is bound to.
	Bound billing.MerchantID
}

// Error names both merchants.
func (e *BoundMerchantError) Error() string {
	return fmt.Sprintf("openrails: the credential of merchant %s is bound to merchant %s; the response was discarded", e.Merchant, e.Bound)
}

// checkBound compares the merchant a response says it acted on with the
// handle's. A remote success must name it; a refusal may precede binding.
func (c *Client) checkBound(resp *http.Response) error {
	values := resp.Header.Values(merchant.BoundHeader)
	if len(values) == 0 {
		if c.inprocess || resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil
		}
		return fmt.Errorf("%w: the response names no merchant in %s", billing.ErrUnreachable, merchant.BoundHeader)
	}
	bound, err := billing.ParseMerchantID(strings.TrimSpace(values[0]))
	if len(values) != 1 || err != nil || bound.IsZero() {
		return fmt.Errorf("%w: malformed %s response header", billing.ErrUnreachable, merchant.BoundHeader)
	}
	if bound != c.merchantID {
		return &BoundMerchantError{Merchant: c.merchantID, Bound: bound}
	}
	return nil
}

// noRedirects is a copy of client, Go's default when nil, that follows no
// redirect: a credential is never replayed to another URL.
func noRedirects(client *http.Client) *http.Client {
	out := &http.Client{}
	if client != nil {
		*out = *client
	}
	out.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return out
}

// validateBaseURL is the I/O-free static check on the configured base URL:
// https, or http on a loopback host.
func validateBaseURL(baseURL string) error {
	if baseURL == "" {
		return fmt.Errorf("openrails: base URL is empty")
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return fmt.Errorf("openrails: invalid base URL %q: %w", baseURL, err)
	}
	if u.ForceQuery || strings.Contains(baseURL, "#") {
		return fmt.Errorf("openrails: base URL must not contain credentials, query or fragment")
	}
	if err := config.ValidatePublicURL(baseURL, true, false); err != nil {
		return fmt.Errorf("openrails: invalid base URL %q: %w", baseURL, err)
	}
	return nil
}

// invalidErr builds the canonical client-side "bad request" error so errors.Is
// matches ErrInvalid identically to the embedded transport.
func invalidErr(msg string) error {
	return &billing.StatusError{Status: http.StatusBadRequest, ErrorDetails: billing.ErrorDetails{Type: billing.ErrorTypeInvalidRequest, Code: billing.CodeInvalidParam, Message: msg}}
}

// bearer mints the credential for the next call. There is no fallback; a mint
// failure or empty token errors the call so the issue surfaces.
func (c *Client) bearer(ctx context.Context) (string, error) {
	if c.token == nil {
		return "", fmt.Errorf("openrails: the handle has no credential")
	}
	tok, err := c.token(ctx)
	if err != nil {
		return "", fmt.Errorf("openrails: mint token: %w", err)
	}
	if tok = strings.TrimSpace(tok); tok == "" {
		return "", fmt.Errorf("openrails: the credential's Token returned an empty token")
	}
	return tok, nil
}

// statusErrorFromBody decodes the one canonical error envelope, with the
// request id and Retry-After header names. Foreign proxy responses retain a
// bounded diagnostic excerpt but never gain a machine code.
func statusErrorFromBody(status int, header http.Header, raw []byte) *billing.StatusError {
	var envelope struct {
		Error *billing.ErrorDetails `json:"error"`
	}
	out := &billing.StatusError{Status: status, ErrorDetails: billing.ErrorDetails{Message: excerptErrorBody(raw)}, RetryAfter: header.Get("Retry-After")}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&envelope); err == nil && envelope.Error != nil {
		var extra any
		if decoder.Decode(&extra) == io.EOF {
			out.ErrorDetails = *envelope.Error
		}
	}
	if out.Code == "" {
		// A host's own router answers a path or method it routes nowhere in
		// its own words (an embedded mount): the miss is still the registry's.
		switch status {
		case http.StatusNotFound:
			out.Code = billing.CodeRouteNotFound
		case http.StatusMethodNotAllowed:
			out.Code = billing.CodeMethodNotAllowed
		}
		if info, ok := billing.LookupErrorCode(out.Code); ok {
			out.Type = info.Type
		}
	}
	if out.RequestID == "" {
		out.RequestID = header.Get("X-Request-ID")
	}
	return out
}

// maxErrorMessageBytes bounds the excerpt taken from an unrecognized (non-
// envelope) error body before it becomes a StatusError message.
const maxErrorMessageBytes = 512

// excerptErrorBody turns an opaque error body into a safe, single-line excerpt:
// it strips control characters (collapsing runs of whitespace), trims, and
// truncates to maxErrorMessageBytes with an ellipsis. This keeps a foreign
// upstream payload (HTML page, stack trace) from polluting the caller's error
// strings/logs while preserving a useful hint.
func excerptErrorBody(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	prevSpace := false
	for _, r := range string(raw) {
		if r == '\uFFFD' {
			continue
		}
		if r == '\n' || r == '\r' || r == '\t' || unicode.IsControl(r) || unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	msg := strings.TrimSpace(b.String())
	if len(msg) > maxErrorMessageBytes {
		// Truncate on a rune boundary.
		cut := maxErrorMessageBytes
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut--
		}
		msg = strings.TrimSpace(msg[:cut]) + "…"
	}
	return msg
}

type clientResponse struct {
	status int
	header http.Header
	body   []byte
}

// maxResponseBytes is the longest answer the client reads of any route but
// a stream's sync, which may answer billing.MaxSyncResponseBytes.
const maxResponseBytes = 1 << 20

// responseLimit is the longest answer the client reads of method and path.
func responseLimit(method, path string) int64 {
	if method == http.MethodPost && path == "/v1/usage/sync" {
		return billing.MaxSyncResponseBytes
	}
	return maxResponseBytes
}

// doRaw issues a single authed request and returns (response, body) for 2xx and
// the verdict statuses the caller wants to interpret; the caller decides what
// is an error. Transport failures wrap ErrUnreachable; an answer longer than
// its route's limit is ErrResponseTooLarge.
func (c *Client) doRaw(ctx context.Context, method, path string, body any, headers http.Header) (*clientResponse, error) {
	var rdr io.Reader
	var raw []byte
	headers = headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			return nil, fmt.Errorf("openrails: marshal request: %w", err)
		}
		rdr = bytes.NewReader(raw)
		headers.Set("Content-Type", "application/json")
	}
	var response *clientResponse
	err := c.withHTTPResponse(ctx, method, path, rdr, headers, func(resp *http.Response) error {
		limit := responseLimit(method, path)
		out, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil {
			return fmt.Errorf("%w: read response: %w", billing.ErrUnreachable, err)
		}
		if int64(len(out)) > limit {
			return fmt.Errorf("%w: %s %s answered more than %d bytes", billing.ErrResponseTooLarge, method, path, limit)
		}
		response = &clientResponse{status: resp.StatusCode, header: resp.Header, body: out}
		return nil
	})
	return response, err
}

// withHTTPResponse gives JSON and streamed archive operations the same
// merchant binding, credential, cancellation and timeout. consume owns
// response decoding, but cannot outlive the request or leak its body.
func (c *Client) withHTTPResponse(ctx context.Context, method, path string, rdr io.Reader, headers http.Header, consume func(*http.Response) error) error {
	if c == nil || c.client == nil {
		return errNoHandle
	}
	if changesReads(method, path) {
		// Even a failed write may have landed, or found the cache stale.
		defer c.reads.forget(c.merchantID)
	}
	// Enforce the per-call timeout via a context deadline so it holds even when
	// the host injected its own http.Client (which may have no Timeout). Only
	// shorten, never extend, an existing caller deadline.
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", billing.ErrUnreachable, err)
	}
	var bearer string
	if c.inprocess {
		// Holding the engine is the authority: the handle's merchant and
		// invoker reach the in-process transport as context values, never as
		// headers.
		ctx = inprocess.WithMerchant(ctx, c.merchantID)
		if c.invoker != nil {
			ctx = inprocess.WithInvoker(ctx, *c.invoker)
		}
	} else {
		var err error
		if bearer, err = c.bearer(ctx); err != nil {
			return err
		}
	}
	req, rerr := http.NewRequestWithContext(ctx, method, c.baseURL+path, rdr)
	if rerr != nil {
		return fmt.Errorf("openrails: build request: %w", rerr)
	}
	for name, values := range headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	// Extra headers never carry a credential: the handle's is the only one.
	req.Header.Del("Authorization")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	// Expectations come from the handle, never caller-supplied headers.
	req.Header.Del(merchant.ExpectedHeader)
	if !c.inprocess {
		req.Header.Set(merchant.ExpectedHeader, c.merchantID.String())
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", billing.ErrUnreachable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := c.checkBound(resp); err != nil {
		return err
	}
	if err := consume(resp); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", billing.ErrUnreachable, err)
	}
	return nil
}

// idempotent is the header carrying key; none for an empty key, which a
// route that requires one refuses.
func idempotent(key string) http.Header {
	if key = strings.TrimSpace(key); key == "" {
		return nil
	}
	return http.Header{"Idempotency-Key": {key}}
}

// doResponse preserves the complete typed error contract for operations whose
// successful status distinguishes durable acceptance from final completion.
func (c *Client) doResponse(ctx context.Context, method, path string, body any, headers http.Header) (*clientResponse, error) {
	response, err := c.doRaw(ctx, method, path, body, headers)
	if err != nil {
		return nil, err
	}
	if response.status < 200 || response.status >= 300 {
		return nil, statusErrorFromBody(response.status, response.header, response.body)
	}
	return response, nil
}

// remote calls route over HTTP: args fill its wildcards, in is its query
// (GET) or JSON body, key its Idempotency-Key; out takes the answer, nil for
// none.
func (c *Client) remote(ctx context.Context, route string, args []string, key string, in, out any) error {
	method, path, _ := strings.Cut(route, " ")
	path, err := fillPath(path, args)
	if err != nil {
		return err
	}
	var body any
	if method != http.MethodGet && method != http.MethodDelete {
		body = in
	} else if in != nil {
		q, ok := in.(url.Values)
		if !ok {
			if q, err = wireform.Encode(in); err != nil {
				return fmt.Errorf("openrails: encode query: %w", err)
			}
		}
		if len(q) > 0 {
			path += "?" + q.Encode()
		}
	}
	response, err := c.doResponse(ctx, method, path, body, idempotent(key))
	if err != nil || out == nil || response.status == http.StatusNoContent {
		return err
	}
	return decodeJSON(response.body, out)
}

// fillPath sets each {wildcard} of route to the next of args, escaped as one
// segment. A segment no path can carry, empty (a zero id) or a dot segment
// that path cleaning would remove, is refused before any I/O.
func fillPath(route string, args []string) (string, error) {
	segments := strings.Split(route, "/")
	next := 0
	for i, segment := range segments {
		name, ok := strings.CutPrefix(segment, "{")
		if !ok {
			continue
		}
		name = strings.TrimSuffix(name, "}")
		value := args[next]
		next++
		if value == "" || value == "." || value == ".." {
			return "", invalidErr(name + " is required")
		}
		segments[i] = url.PathEscape(value)
	}
	return strings.Join(segments, "/"), nil
}
