// Package exthttp provides a hardened HTTP client shared by external tax and
// shipping provider drivers. It enforces SSRF-safe dialing via httpx.Policy,
// TLS 1.2+, no credential-forwarding redirects, bounded timeouts and optional
// bounded retries on 429/5xx, response size caps, retryable vs non-retryable
// error classification, and zero secret leakage in errors or logs.
package exthttp

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/open-rails/openrails/internal/shared/httpx"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

const (
	// DefaultTimeout caps outbound calls to external providers when the caller
	// context carries no tighter deadline.
	DefaultTimeout = 10 * time.Second
	// ShippingDefaultTimeout caps synchronous outbound shipping quote calls.
	ShippingDefaultTimeout = 5 * time.Second
	// ShippingMaxTimeout is the upper bound applied when clamping shipping client timeouts.
	ShippingMaxTimeout = 15 * time.Second
	// ShippingDefaultMaxRetries is the default number of bounded retries on
	// transient 429/5xx/transport shipping quote failures.
	ShippingDefaultMaxRetries = 2
	// MaxAllowedRetries bounds configured retry attempts so synchronous calls
	// cannot stall checkout.
	MaxAllowedRetries = 3
	// DefaultRetryBaseDelay is the initial backoff before retrying a transient failure.
	DefaultRetryBaseDelay = 100 * time.Millisecond
	// MaxRetryWait caps how long DoJSON will wait for Retry-After or backoff
	// before failing fast instead of stalling checkout.
	MaxRetryWait = 2 * time.Second
	// MaxResponseBytes bounds the response body read from an external provider API.
	MaxResponseBytes   int64 = 1 << 20 // 1 MiB
	maxErrorMessageLen       = 256
)

// secretTokenPattern matches known provider credential prefixes on token
// boundaries so innocent words containing substrings are never over-redacted.
var secretTokenPattern = regexp.MustCompile(`(?i)\b(?:ez[at]k[a-z0-9]{8,}|shippo_(?:live|test)_[a-z0-9]+|sk_(?:live|test)_[a-z0-9]+)\b`)

// Config configures a hardened external provider HTTP client.
type Config struct {
	// Provider names the provider driver for error diagnostics (never a secret).
	Provider string
	// BaseURL is the provider API base URL. Must be https unless AllowInsecureLoopback is true.
	BaseURL string
	// Timeout defaults to DefaultTimeout when <= 0 and is clamped to MaxTimeout when MaxTimeout > 0.
	Timeout time.Duration
	// MaxTimeout optionally clamps Timeout to an upper bound when > 0.
	MaxTimeout time.Duration
	// MaxRetries controls bounded retries on 429/5xx/transport failures.
	// Zero or negative disables retries; values above MaxAllowedRetries are clamped.
	MaxRetries int
	// RetryBaseDelay overrides DefaultRetryBaseDelay when > 0 (primarily for tests).
	RetryBaseDelay time.Duration
	// Policy defaults to strict public-unicast SSRF policy when zero.
	Policy httpx.Policy
	// Transport optionally overrides the underlying http.RoundTripper (primarily for tests).
	// When nil, a hardened transport using Policy and TLS 1.2+ is constructed.
	Transport http.RoundTripper
	// AllowInsecureLoopback permits http:// URLs strictly on loopback hosts (tests/local dev).
	AllowInsecureLoopback bool
	// UserAgent overrides the default User-Agent header.
	UserAgent string
}

// Client executes hardened JSON requests against an external provider.
type Client struct {
	provider              string
	baseURL               *url.URL
	httpClient            *http.Client
	timeout               time.Duration
	maxRetries            int
	retryBaseDelay        time.Duration
	policy                httpx.Policy
	allowInsecureLoopback bool
	userAgent             string
}

// Error is a classified failure returned by an external provider call.
// Error messages never contain credentials, authorization headers, or request secrets.
type Error struct {
	Provider   string
	Operation  string
	StatusCode int
	Code       string
	Message    string
	Retryable  bool
	RetryAfter time.Duration
	cause      error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	prov := cmp.Or(e.Provider, "external_provider")
	op := cmp.Or(e.Operation, "request")
	if e.StatusCode > 0 {
		if e.Code != "" {
			return fmt.Sprintf("exthttp: %s %s failed with status %d (%s)", prov, op, e.StatusCode, e.Code)
		}
		return fmt.Sprintf("exthttp: %s %s failed with status %d", prov, op, e.StatusCode)
	}
	if e.Message != "" {
		return fmt.Sprintf("exthttp: %s %s failed: %s", prov, op, e.Message)
	}
	return fmt.Sprintf("exthttp: %s %s failed", prov, op)
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// IsRetryable reports whether err is a transient external provider error safe
// for bounded retry (429, 5xx, transport timeouts, or network errors).
func IsRetryable(err error) bool {
	var ee *Error
	if errors.As(err, &ee) {
		return ee.Retryable
	}
	return false
}

// IsNonRetryable reports whether err is a permanent external provider error
// (such as 400, 401, 403, 404, 422, redirect, or blocked SSRF destination).
func IsNonRetryable(err error) bool {
	var ee *Error
	if errors.As(err, &ee) {
		return !ee.Retryable
	}
	return false
}

// ClampTimeout defaults d <= 0 to defaultTimeout (falling back to DefaultTimeout)
// and clamps values above maxTimeout when maxTimeout > 0.
func ClampTimeout(d, defaultTimeout, maxTimeout time.Duration) time.Duration {
	if d <= 0 {
		d = defaultTimeout
		if d <= 0 {
			d = DefaultTimeout
		}
	}
	if maxTimeout > 0 && d > maxTimeout {
		return maxTimeout
	}
	return d
}

// ResolveRetries maps a caller's configured retry count using defaultRetries
// when configured is 0, disabling retries when negative, and clamping to
// MaxAllowedRetries.
func ResolveRetries(configured, defaultRetries int) int {
	if configured == 0 {
		configured = defaultRetries
	}
	if configured <= 0 {
		return 0
	}
	if configured > MaxAllowedRetries {
		return MaxAllowedRetries
	}
	return configured
}

// ValidateBaseURL checks that raw is a valid external provider base URL under
// policy. By default only https:// URLs are accepted; http:// is refused unless
// allowInsecureLoopback is true and the host is loopback.
func ValidateBaseURL(raw string, policy httpx.Policy, allowInsecureLoopback bool) (*url.URL, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return nil, errors.New("exthttp: base URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("exthttp: invalid base URL: %w", err)
	}
	if u.User != nil {
		return nil, errors.New("exthttp: base URL must not embed credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("exthttp: base URL must not include query parameters or fragments")
	}
	if err := policy.ValidateURL(trimmed); err != nil {
		return nil, err
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !allowInsecureLoopback || !isLoopbackHost(u.Hostname()) {
			return nil, errors.New("exthttp: base URL must use https")
		}
	default:
		return nil, httpx.ErrUnsupportedScheme
	}
	return u, nil
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// NewTransport constructs a hardened SSRF-safe TLS 1.2+ HTTP transport for
// sharing across external provider clients under policy.
func NewTransport(policy httpx.Policy, dialTimeout time.Duration) *http.Transport {
	if dialTimeout <= 0 {
		dialTimeout = DefaultTimeout
	}
	dialer := policy.Dialer(dialTimeout, 30*time.Second)
	return &http.Transport{
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}
}

// NewClient constructs a hardened external provider HTTP client.
func NewClient(cfg Config) (*Client, error) {
	u, err := ValidateBaseURL(cfg.BaseURL, cfg.Policy, cfg.AllowInsecureLoopback)
	if err != nil {
		return nil, err
	}
	timeout := ClampTimeout(cfg.Timeout, DefaultTimeout, cfg.MaxTimeout)
	maxRetries := max(0, min(cfg.MaxRetries, MaxAllowedRetries))
	retryBaseDelay := cfg.RetryBaseDelay
	if retryBaseDelay <= 0 {
		retryBaseDelay = DefaultRetryBaseDelay
	}
	transport := cfg.Transport
	if transport == nil {
		transport = NewTransport(cfg.Policy, timeout)
	}
	ua := cmp.Or(strings.TrimSpace(cfg.UserAgent), "openrails/1")
	return &Client{
		provider: strings.TrimSpace(cfg.Provider),
		baseURL:  u,
		httpClient: &http.Client{
			Timeout:   timeout,
			Transport: transport,
			// Never follow redirects automatically: prevents credential leakage
			// and SSRF redirection to internal addresses.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		timeout:               timeout,
		maxRetries:            maxRetries,
		retryBaseDelay:        retryBaseDelay,
		policy:                cfg.Policy,
		allowInsecureLoopback: cfg.AllowInsecureLoopback,
		userAgent:             ua,
	}, nil
}

// Timeout returns the effective per-attempt timeout configured on c.
func (c *Client) Timeout() time.Duration {
	if c == nil {
		return 0
	}
	return c.timeout
}

// Request describes one JSON HTTP call to an external provider.
type Request struct {
	Operation      string
	Method         string
	Path           string
	Body           any
	Headers        map[string]string
	IdempotencyKey string
}

// DoJSON sends req to the external provider (with bounded retries when
// configured) and decodes a 2xx JSON response into out (when out is non-nil).
func (c *Client) DoJSON(ctx context.Context, req Request, out any) error {
	if c == nil || c.httpClient == nil || c.baseURL == nil {
		return &Error{Provider: "external_provider", Operation: req.Operation, Message: "client not initialized", Retryable: false}
	}
	method := cmp.Or(strings.ToUpper(strings.TrimSpace(req.Method)), http.MethodPost)
	relPath := strings.TrimSpace(req.Path)
	if strings.Contains(relPath, "://") || strings.HasPrefix(relPath, "//") {
		return &Error{Provider: c.provider, Operation: req.Operation, Message: "request path must be relative", Retryable: false}
	}
	if relPath != "" && !strings.HasPrefix(relPath, "/") {
		relPath = "/" + relPath
	}
	target := c.baseURL.String() + relPath
	if err := c.policy.ValidateURL(target); err != nil {
		return &Error{Provider: c.provider, Operation: req.Operation, Message: httpx.FailureDetail(err), Retryable: false, cause: err}
	}

	var encoded []byte
	if req.Body != nil {
		var err error
		encoded, err = json.Marshal(req.Body)
		if err != nil {
			return &Error{Provider: c.provider, Operation: req.Operation, Message: "encode request body", Retryable: false, cause: err}
		}
	}

	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			delay := c.retryDelay(attempt, lastErr)
			if delay < 0 {
				return lastErr
			}
			if !sleepContext(ctx, delay) {
				return lastErr
			}
		}
		err := c.doOnce(ctx, method, target, encoded, req, out)
		if err == nil {
			return nil
		}
		lastErr = err
		if !IsRetryable(err) || ctx.Err() != nil {
			return err
		}
	}
	return lastErr
}

func (c *Client) retryDelay(attempt int, err error) time.Duration {
	delay := c.retryBaseDelay << (attempt - 1)
	var ee *Error
	if errors.As(err, &ee) && ee.RetryAfter > 0 {
		if ee.RetryAfter > MaxRetryWait {
			// Server asked us to wait longer than checkout can afford; fail fast
			// and return the classified error with RetryAfter intact.
			return -1
		}
		if ee.RetryAfter > delay {
			delay = ee.RetryAfter
		}
	}
	if delay > MaxRetryWait {
		delay = MaxRetryWait
	}
	return delay
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= d {
		return false
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (c *Client) doOnce(ctx context.Context, method, target string, encoded []byte, req Request, out any) error {
	var bodyReader io.Reader
	if encoded != nil {
		bodyReader = bytes.NewReader(encoded)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, target, bodyReader)
	if err != nil {
		return &Error{Provider: c.provider, Operation: req.Operation, Message: "build request", Retryable: false, cause: err}
	}
	if httpReq.URL == nil || httpReq.URL.Scheme != c.baseURL.Scheme || httpReq.URL.Host != c.baseURL.Host {
		return &Error{Provider: c.provider, Operation: req.Operation, Message: "request path changed target host", Retryable: false}
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("User-Agent", c.userAgent)
	if encoded != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	if key := strings.TrimSpace(req.IdempotencyKey); key != "" {
		httpReq.Header.Set("Idempotency-Key", key)
	}
	for k, v := range req.Headers {
		if strings.TrimSpace(k) != "" && v != "" {
			httpReq.Header.Set(k, v)
		}
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		if errors.Is(err, httpx.ErrBlockedAddress) || errors.Is(err, httpx.ErrUnsupportedScheme) {
			return &Error{Provider: c.provider, Operation: req.Operation, Message: httpx.FailureDetail(err), Retryable: false, cause: err}
		}
		// Never expose raw URL/credentials in error messages.
		return &Error{Provider: c.provider, Operation: req.Operation, Message: "transport error", Retryable: true, cause: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return &Error{
			Provider:   c.provider,
			Operation:  req.Operation,
			StatusCode: resp.StatusCode,
			Code:       "redirect_refused",
			Message:    "redirects are not followed",
			Retryable:  false,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		code, msg := readSanitizedError(resp.Body)
		retryable := resp.StatusCode == http.StatusTooManyRequests ||
			resp.StatusCode == http.StatusRequestTimeout ||
			resp.StatusCode >= 500
		return &Error{
			Provider:   c.provider,
			Operation:  req.Operation,
			StatusCode: resp.StatusCode,
			Code:       code,
			Message:    msg,
			Retryable:  retryable,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}

	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxResponseBytes))
		return nil
	}
	if err := httpx.DecodeJSONLimited(resp.Body, MaxResponseBytes, out); err != nil {
		return &Error{
			Provider:   c.provider,
			Operation:  req.Operation,
			StatusCode: resp.StatusCode,
			Code:       "invalid_response",
			Message:    "decode JSON response",
			Retryable:  false,
			cause:      err,
		}
	}
	return nil
}

func readSanitizedError(r io.Reader) (code, msg string) {
	limited, err := io.ReadAll(io.LimitReader(r, 8192))
	if err != nil || len(limited) == 0 {
		return "", ""
	}
	var env struct {
		Error   any    `json:"error"`
		Errors  []any  `json:"errors"`
		Code    string `json:"code"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if json.Unmarshal(limited, &env) != nil {
		return "", ""
	}
	code = sanitizeToken(env.Code, 64)
	msg = sanitizeToken(env.Message, maxErrorMessageLen)
	if msg == "" && env.Detail != "" {
		msg = sanitizeToken(env.Detail, maxErrorMessageLen)
	}
	switch e := env.Error.(type) {
	case string:
		if msg == "" {
			msg = sanitizeToken(e, maxErrorMessageLen)
		}
	case map[string]any:
		if c, ok := e["code"].(string); ok && code == "" {
			code = sanitizeToken(c, 64)
		}
		if s, ok := e["message"].(string); ok && msg == "" {
			msg = sanitizeToken(s, maxErrorMessageLen)
		}
		if d, ok := e["detail"].(string); ok && msg == "" {
			msg = sanitizeToken(d, maxErrorMessageLen)
		}
		if details, ok := e["details"].([]any); ok && len(details) > 0 {
			if d0, ok := details[0].(map[string]any); ok {
				var detailCode, detailMsg, detailDesc string
				if c, ok := d0["code"].(string); ok {
					detailCode = sanitizeToken(c, 64)
				}
				if s, ok := d0["message"].(string); ok {
					detailMsg = sanitizeToken(s, maxErrorMessageLen)
				}
				if s, ok := d0["description"].(string); ok {
					detailDesc = sanitizeToken(s, maxErrorMessageLen)
				}
				if code == "" && detailCode != "" {
					code = detailCode
				}
				msg = appendDistinctParts(msg, detailCode, code, detailMsg, detailDesc)
			}
		}
		if errs, ok := e["errors"].([]any); ok && len(errs) > 0 {
			detailCode, detailMsg := extractErrorItem(errs[0])
			if code == "" && detailCode != "" {
				code = detailCode
			}
			msg = appendDistinctParts(msg, detailCode, code, detailMsg)
		}
	}
	if len(env.Errors) > 0 {
		detailCode, detailMsg := extractErrorItem(env.Errors[0])
		if code == "" && detailCode != "" {
			code = detailCode
		}
		msg = appendDistinctParts(msg, detailCode, code, detailMsg)
	}
	return code, msg
}

func extractErrorItem(raw any) (code, msg string) {
	switch item := raw.(type) {
	case string:
		return "", sanitizeToken(item, maxErrorMessageLen)
	case map[string]any:
		for _, k := range []string{"error_code", "code"} {
			if c, ok := item[k].(string); ok && code == "" {
				code = sanitizeToken(c, 64)
			}
		}
		for _, k := range []string{"message", "detail", "description"} {
			if s, ok := item[k].(string); ok && msg == "" {
				msg = sanitizeToken(s, maxErrorMessageLen)
			}
		}
	}
	return code, msg
}

func appendDistinctParts(msg, detailCode, topCode string, extras ...string) string {
	var parts []string
	add := func(candidate string) {
		if candidate == "" {
			return
		}
		lowerCand := strings.ToLower(candidate)
		for _, p := range parts {
			if strings.Contains(strings.ToLower(p), lowerCand) {
				return
			}
		}
		parts = append(parts, candidate)
	}
	add(msg)
	if detailCode != "" && !strings.EqualFold(detailCode, topCode) {
		add(detailCode)
	}
	for _, extra := range extras {
		add(extra)
	}
	if len(parts) == 0 {
		return ""
	}
	return sanitizeToken(strings.Join(parts, ": "), maxErrorMessageLen)
}

func sanitizeToken(s string, maxLen int) string {
	// Strip ASCII/Unicode control characters before trimming, reject any
	// credential-bearing substrings BEFORE truncating, and truncate strictly on
	// UTF-8 rune boundaries.
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	lower := strings.ToLower(s)
	if strings.Contains(lower, "bearer ") ||
		strings.Contains(lower, "basic ") ||
		strings.Contains(lower, "shippotoken ") ||
		strings.Contains(lower, "authorization") ||
		strings.Contains(lower, "x-api-key") ||
		strings.Contains(lower, "api-key") ||
		strings.Contains(lower, "api_key") ||
		strings.Contains(lower, "account_id") ||
		strings.Contains(lower, "license_key") ||
		strings.Contains(lower, "secret") ||
		secretTokenPattern.MatchString(s) {
		return ""
	}
	return normalize.TruncateUTF8Bytes(s, maxLen)
}

func parseRetryAfter(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		if secs > 300 {
			secs = 300
		}
		return time.Duration(secs) * time.Second
	}
	if ts, err := http.ParseTime(raw); err == nil {
		d := time.Until(ts)
		if d > 0 {
			if d > 5*time.Minute {
				d = 5 * time.Minute
			}
			return d
		}
	}
	return 0
}
