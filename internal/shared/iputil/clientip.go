package iputil

import (
	"net"
	"net/http"
	"strings"
)

// TrustedProxies is the one proxy-aware client-IP resolver, built from the
// configured trusted proxies and CloudflareRanges, so rate limits, abuse
// tracking, request logs, webhook IP recording and the CCBill allowlist all
// trust proxies identically.
//
// A request Cloudflare relayed is its CF-Connecting-IP, which Cloudflare
// writes itself. Otherwise, when the peer is trusted, ClientIP walks
// X-Forwarded-For right-to-left past trusted hops to the first untrusted
// address; otherwise it is the peer.
type TrustedProxies struct {
	nets []*net.IPNet
}

// ParseTrustedProxies builds a resolver from CIDR strings. Malformed entries
// are skipped: config.Validate rejects them at boot.
func ParseTrustedProxies(cidrs []string) *TrustedProxies {
	tp := &TrustedProxies{}
	for _, raw := range cidrs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if _, ipNet, err := net.ParseCIDR(raw); err == nil {
			tp.nets = append(tp.nets, ipNet)
		}
	}
	return tp
}

func (t *TrustedProxies) trusts(ip net.IP) bool {
	return t != nil && (inNets(ip, t.nets) || inNets(ip, cloudflareNets))
}

func inNets(ip net.IP, nets []*net.IPNet) bool {
	if ip == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// ClientIP returns r's real client IP. From Cloudflare it is
// CF-Connecting-IP, never X-Forwarded-For: a sender relaying through
// Cloudflare (a Worker) writes the latter, and Cloudflare overwrites the
// former. Without one it is the Cloudflare address itself. Every
// X-Forwarded-For line counts, joined in order as repeated fields combine
// (RFC 9110 §5.3): a proxy that appends its own line (HAProxy's option
// forwardfor) must not leave a client-written first line in charge.
// Nil-safe: a nil *TrustedProxies always returns the socket peer, matching
// "empty = trust nothing".
func (t *TrustedProxies) ClientIP(r *http.Request) string {
	if edge := t.cloudflareHop(r); edge != nil {
		if ip := net.ParseIP(strings.TrimSpace(r.Header.Get("CF-Connecting-IP"))); ip != nil {
			return ip.String()
		}
		return edge.String()
	}
	return t.resolve(r.RemoteAddr, strings.Join(r.Header.Values("X-Forwarded-For"), ","))
}

// Country is the client's ISO country code from CF-IPCountry, or "" when
// Cloudflare did not send the request or the country is unknown.
func (t *TrustedProxies) Country(r *http.Request) string {
	if t.cloudflareHop(r) == nil {
		return ""
	}
	country := strings.ToUpper(strings.TrimSpace(r.Header.Get("CF-IPCountry")))
	if len(country) != 2 || country == "XX" || country == "T1" {
		return ""
	}
	return country
}

// ForwardedHTTPS reports whether a trusted proxy says the client connection
// was HTTPS: the socket peer is trusted and every X-Forwarded-Proto value it
// relayed is https. An untrusted peer's header counts for nothing.
func (t *TrustedProxies) ForwardedHTTPS(r *http.Request) bool {
	if !t.trusts(net.ParseIP(hostOnly(r.RemoteAddr))) {
		return false
	}
	protos := strings.Split(strings.Join(r.Header.Values("X-Forwarded-Proto"), ","), ",")
	for _, proto := range protos {
		if !strings.EqualFold(strings.TrimSpace(proto), "https") {
			return false
		}
	}
	return true
}

// cloudflareHop is the Cloudflare address that relayed r: the peer, or the
// nearest hop past the configured proxies; nil when that is not Cloudflare's.
// A generic proxy relays CF-* headers verbatim, so only Cloudflare's own are
// believed.
func (t *TrustedProxies) cloudflareHop(r *http.Request) net.IP {
	if t == nil {
		return nil
	}
	hops := splitForwardedFor(strings.Join(r.Header.Values("X-Forwarded-For"), ","))
	ip := net.ParseIP(hostOnly(r.RemoteAddr))
	for i := len(hops); ; i-- {
		switch {
		case inNets(ip, cloudflareNets):
			return ip
		case !inNets(ip, t.nets) || i == 0:
			return nil
		}
		ip = net.ParseIP(hops[i-1])
	}
}

// resolve walks forwardedFor, the joined X-Forwarded-For hops, back from
// remoteAddr, the transport-level peer ("host:port" or a bare host).
func (t *TrustedProxies) resolve(remoteAddr, forwardedFor string) string {
	peer := hostOnly(remoteAddr)
	if !t.trusts(net.ParseIP(peer)) {
		return peer
	}
	hops := splitForwardedFor(forwardedFor)
	for i := len(hops) - 1; i >= 0; i-- {
		if !t.trusts(net.ParseIP(hops[i])) {
			return hops[i]
		}
	}
	// Every hop is trusted: the direct peer is the best answer.
	return peer
}

// IPInAnyCIDR reports whether clientIP falls inside any of cidrs. For
// operator-declared source allowlists, NOT proxy trust. Malformed entries are
// skipped — config.Validate rejects them at boot.
func IPInAnyCIDR(clientIP string, cidrs []string) bool {
	ip := net.ParseIP(strings.TrimSpace(clientIP))
	if ip == nil {
		return false
	}
	for _, raw := range cidrs {
		if _, ipNet, err := net.ParseCIDR(strings.TrimSpace(raw)); err == nil && ipNet.Contains(ip) {
			return true
		}
	}
	return false
}

func hostOnly(remoteAddr string) string {
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return host
	}
	return remoteAddr
}

func splitForwardedFor(header string) []string {
	if strings.TrimSpace(header) == "" {
		return nil
	}
	parts := strings.Split(header, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
