package iputil

import (
	"context"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultOutboundIPTraceURL is Cloudflare's IPv4-literal trace endpoint used
	// to infer the host's current public IPv4 egress when outbound_ips is unset.
	DefaultOutboundIPTraceURL = "https://1.1.1.1/cdn-cgi/trace"
	// DefaultOutboundIPTimeout bounds each outbound IP lookup.
	DefaultOutboundIPTimeout = 2 * time.Second
	// DefaultOutboundIPCacheTTL is how long a detected public IPv4 is cached.
	DefaultOutboundIPCacheTTL = 15 * time.Minute
	// DefaultOutboundIPNegativeTTL is how long a failed lookup is cached so
	// offline or firewalled environments do not retry on every config read.
	DefaultOutboundIPNegativeTTL = 2 * time.Minute

	maxOutboundTraceBodyBytes = 4 << 10
)

var nonPublicIPv4Prefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),     // RFC 1122 "this network"
	netip.MustParsePrefix("100.64.0.0/10"), // RFC 6598 carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),  // RFC 6890 IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"), // RFC 2544 benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),   // RFC 1112 reserved / limited broadcast
}

func rejectOutboundRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// OutboundIPDetector lazily infers this host's current public outbound IPv4
// address via a bounded, fail-open HTTP trace lookup and caches the result in
// memory. A nil receiver always returns "".
type OutboundIPDetector struct {
	// URL overrides DefaultOutboundIPTraceURL (for tests).
	URL string
	// HTTPClient overrides the HTTP client (for tests). Redirects are always
	// disabled regardless of HTTPClient.CheckRedirect.
	HTTPClient *http.Client
	// Timeout overrides DefaultOutboundIPTimeout.
	Timeout time.Duration
	// CacheTTL overrides DefaultOutboundIPCacheTTL.
	CacheTTL time.Duration
	// NegativeTTL overrides DefaultOutboundIPNegativeTTL.
	NegativeTTL time.Duration
	// Now overrides time.Now (for tests).
	Now func() time.Time

	mu        sync.RWMutex
	fetchMu   sync.Mutex
	cached    string
	expiresAt time.Time
}

// NewOutboundIPDetector returns a detector configured for Cloudflare's
// 1.1.1.1/cdn-cgi/trace IPv4 endpoint with default timeouts and cache TTLs.
func NewOutboundIPDetector() *OutboundIPDetector {
	return &OutboundIPDetector{
		URL: DefaultOutboundIPTraceURL,
		HTTPClient: &http.Client{
			Timeout:       DefaultOutboundIPTimeout,
			CheckRedirect: rejectOutboundRedirect,
		},
		Timeout:     DefaultOutboundIPTimeout,
		CacheTTL:    DefaultOutboundIPCacheTTL,
		NegativeTTL: DefaultOutboundIPNegativeTTL,
	}
}

// Detect returns the cached or freshly detected public IPv4 egress address, or
// "" if detection fails or yields a non-public address.
func (d *OutboundIPDetector) Detect(ctx context.Context) string {
	if d == nil {
		return ""
	}
	now := d.now()
	d.mu.RLock()
	if !d.expiresAt.IsZero() && now.Before(d.expiresAt) {
		ip := d.cached
		d.mu.RUnlock()
		return ip
	}
	d.mu.RUnlock()

	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return ""
	}

	d.fetchMu.Lock()
	defer d.fetchMu.Unlock()

	now = d.now()
	d.mu.RLock()
	if !d.expiresAt.IsZero() && now.Before(d.expiresAt) {
		ip := d.cached
		d.mu.RUnlock()
		return ip
	}
	d.mu.RUnlock()

	if ctx.Err() != nil {
		return ""
	}

	ip, ok := d.lookup(ctx)
	if ok {
		d.mu.Lock()
		d.cached = ip
		d.expiresAt = d.now().Add(d.cacheTTL())
		d.mu.Unlock()
		return ip
	}

	// Only cache failures when the caller's context was not canceled so an
	// aborted request does not poison subsequent readers.
	if ctx.Err() == nil {
		d.mu.Lock()
		d.cached = ""
		d.expiresAt = d.now().Add(d.negativeTTL())
		d.mu.Unlock()
	}
	return ""
}

func (d *OutboundIPDetector) lookup(ctx context.Context) (string, bool) {
	endpoint := strings.TrimSpace(d.URL)
	if endpoint == "" {
		endpoint = DefaultOutboundIPTraceURL
	}
	timeout := d.timeout()
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var client http.Client
	if d.HTTPClient != nil {
		client = *d.HTTPClient
	}
	if client.Timeout <= 0 || client.Timeout > timeout {
		client.Timeout = timeout
	}
	client.CheckRedirect = rejectOutboundRedirect

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", false
	}
	resp, err := client.Do(req) // #nosec G704 -- fixed Cloudflare trace endpoint or test-injected URL, never user input
	if err != nil {
		return "", false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOutboundTraceBodyBytes+1))
	if err != nil || len(body) > maxOutboundTraceBodyBytes {
		return "", false
	}
	return parseCloudflareTraceIPv4(body)
}

func (d *OutboundIPDetector) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *OutboundIPDetector) timeout() time.Duration {
	if d.Timeout > 0 {
		return d.Timeout
	}
	return DefaultOutboundIPTimeout
}

func (d *OutboundIPDetector) cacheTTL() time.Duration {
	if d.CacheTTL > 0 {
		return d.CacheTTL
	}
	return DefaultOutboundIPCacheTTL
}

func (d *OutboundIPDetector) negativeTTL() time.Duration {
	if d.NegativeTTL > 0 {
		return d.NegativeTTL
	}
	return DefaultOutboundIPNegativeTTL
}

// parseCloudflareTraceIPv4 extracts the ip=<addr> field from a Cloudflare
// /cdn-cgi/trace response and verifies it is a single public IPv4 address.
func parseCloudflareTraceIPv4(body []byte) (string, bool) {
	var raw string
	found := false
	for line := range strings.SplitSeq(string(body), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "ip=") {
			continue
		}
		if found {
			return "", false
		}
		raw = strings.TrimSpace(strings.TrimPrefix(line, "ip="))
		found = true
	}
	if !found || raw == "" {
		return "", false
	}
	return parsePublicIPv4(raw)
}

func parsePublicIPv4(raw string) (string, bool) {
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil || !addr.Is4() {
		return "", false
	}
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() {
		return "", false
	}
	for _, prefix := range nonPublicIPv4Prefixes {
		if prefix.Contains(addr) {
			return "", false
		}
	}
	return addr.String(), true
}
