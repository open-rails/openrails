// Package taxhttp provides a hardened HTTP client shared by external tax
// provider drivers. It enforces SSRF-safe dialing via httpx.Policy, TLS 1.2+,
// no credential-forwarding redirects, bounded timeouts and response sizes,
// retryable vs non-retryable error classification, and zero secret leakage in
// errors or logs.
package taxhttp

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/open-rails/openrails/internal/shared/httpx"
)

const (
	// DefaultTimeout caps outbound calls to external tax providers when the
	// caller context carries no tighter deadline.
	DefaultTimeout = 10 * time.Second
	// MaxResponseBytes bounds the response body read from an external tax API.
	MaxResponseBytes   int64 = 1 << 20 // 1 MiB
	maxErrorMessageLen       = 256
)

// Config configures a hardened tax provider HTTP client.
type Config struct {
	// Provider names the tax provider driver for error diagnostics (never a secret).
	Provider string
	// BaseURL is the provider API base URL. Must be https unless AllowInsecureLoopback is true.
	BaseURL string
	// Timeout defaults to DefaultTimeout when <= 0.
	Timeout time.Duration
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

// Client executes hardened JSON requests against an external tax provider.
type Client struct {
	provider              string
	baseURL               *url.URL
	httpClient            *http.Client
	policy                httpx.Policy
	allowInsecureLoopback bool
	userAgent             string
}

// Error is a classified failure returned by an external tax provider call.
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
	prov := e.Provider
	if prov == "" {
		prov = "tax_provider"
	}
	op := e.Operation
	if op == "" {
		op = "request"
	}
	if e.StatusCode > 0 {
		if e.Code != "" {
			return fmt.Sprintf("taxhttp: %s %s failed with status %d (%s)", prov, op, e.StatusCode, e.Code)
		}
		return fmt.Sprintf("taxhttp: %s %s failed with status %d", prov, op, e.StatusCode)
	}
	if e.Message != "" {
		return fmt.Sprintf("taxhttp: %s %s failed: %s", prov, op, e.Message)
	}
	return fmt.Sprintf("taxhttp: %s %s failed", prov, op)
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// IsRetryable reports whether err is a transient external tax provider error
// safe for bounded retry (429, 5xx, transport timeouts, or network errors).
func IsRetryable(err error) bool {
	var te *Error
	if errors.As(err, &te) {
		return te.Retryable
	}
	return false
}

// IsNonRetryable reports whether err is a permanent external tax provider error
// (such as 400, 401, 403, 404, 422, or blocked SSRF destination).
func IsNonRetryable(err error) bool {
	var te *Error
	if errors.As(err, &te) {
		return !te.Retryable
	}
	return false
}

// ValidateBaseURL checks that raw is a valid external tax provider base URL
// under policy. By default only https:// URLs are accepted; http:// is refused
// unless allowInsecureLoopback is true and the host is loopback.
func ValidateBaseURL(raw string, policy httpx.Policy, allowInsecureLoopback bool) (*url.URL, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return nil, errors.New("taxhttp: base URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("taxhttp: invalid base URL: %w", err)
	}
	if u.User != nil {
		return nil, errors.New("taxhttp: base URL must not embed credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("taxhttp: base URL must not include query parameters or fragments")
	}
	if err := policy.ValidateURL(trimmed); err != nil {
		return nil, err
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !allowInsecureLoopback || !isLoopbackHost(u.Hostname()) {
			return nil, errors.New("taxhttp: base URL must use https")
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
// sharing across external tax clients under policy.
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

// NewClient constructs a hardened external tax HTTP client.
func NewClient(cfg Config) (*Client, error) {
	u, err := ValidateBaseURL(cfg.BaseURL, cfg.Policy, cfg.AllowInsecureLoopback)
	if err != nil {
		return nil, err
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	transport := cfg.Transport
	if transport == nil {
		transport = NewTransport(cfg.Policy, timeout)
	}
	ua := strings.TrimSpace(cfg.UserAgent)
	if ua == "" {
		ua = "openrails-tax/1"
	}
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
		policy:                cfg.Policy,
		allowInsecureLoopback: cfg.AllowInsecureLoopback,
		userAgent:             ua,
	}, nil
}

// Request describes one JSON HTTP call to an external tax provider.
type Request struct {
	Operation      string
	Method         string
	Path           string
	Body           any
	Headers        map[string]string
	IdempotencyKey string
}

// DoJSON sends req to the external tax provider and decodes a 2xx JSON response
// into out (when out is non-nil).
func (c *Client) DoJSON(ctx context.Context, req Request, out any) error {
	if c == nil || c.httpClient == nil || c.baseURL == nil {
		return &Error{Provider: "tax_provider", Operation: req.Operation, Message: "client not initialized", Retryable: false}
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodPost
	}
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

	var bodyReader io.Reader
	if req.Body != nil {
		encoded, err := json.Marshal(req.Body)
		if err != nil {
			return &Error{Provider: c.provider, Operation: req.Operation, Message: "encode request body", Retryable: false, cause: err}
		}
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
	if req.Body != nil {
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
	}
	return code, msg
}

func appendDistinctParts(msg, detailCode, topCode, detailMsg, detailDesc string) string {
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
	add(detailMsg)
	add(detailDesc)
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
		strings.Contains(lower, "authorization") ||
		strings.Contains(lower, "x-api-key") ||
		strings.Contains(lower, "api-key") ||
		strings.Contains(lower, "api_key") ||
		strings.Contains(lower, "account_id") ||
		strings.Contains(lower, "license_key") ||
		strings.Contains(lower, "secret") {
		return ""
	}
	return truncateUTF8Bytes(s, maxLen)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	for n > 0 && !utf8.ValidString(s[:n]) {
		n--
	}
	return s[:n]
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
