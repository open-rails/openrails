// Package presence is the customer acting in person in a request: the public
// address it acts from, which a provider's fraud screening reads on the
// transactions the customer starts. Only the customer route gate attaches it.
// It rides the request's context into the work that request runs inline and
// is never stored, so a worker resuming that work runs without it.
package presence

import (
	"context"
	"net/netip"
	"strings"
)

type key struct{}

// sharedSpace is RFC 6598's carrier-grade NAT range: never a customer's public
// address as the internet sees it.
var sharedSpace = netip.MustParsePrefix("100.64.0.0/10")

// With attaches addr, the resolved client IP of a customer acting in person.
// Only a public unicast address attaches: a private, loopback, link-local or
// shared one is the deployment's own network (a proxy not declared trusted),
// never where the customer is.
func With(ctx context.Context, addr string) context.Context {
	ip, err := netip.ParseAddr(strings.TrimSpace(addr))
	if err != nil {
		return ctx
	}
	ip = ip.Unmap()
	if ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.IsPrivate() || sharedSpace.Contains(ip) {
		return ctx
	}
	return context.WithValue(ctx, key{}, ip)
}

// Address is the public address of the customer acting in person in ctx's
// request; false when no customer is.
func Address(ctx context.Context) (netip.Addr, bool) {
	if ctx == nil {
		return netip.Addr{}, false
	}
	ip, ok := ctx.Value(key{}).(netip.Addr)
	return ip, ok
}
