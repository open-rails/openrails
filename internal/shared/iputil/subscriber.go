package iputil

import (
	"net/netip"
	"strings"
)

// Subscriber is the address one client is counted as: an IPv6 address is its
// /64, the block a single subscriber is given; anything else is unchanged.
func Subscriber(ip string) string {
	if addr, err := netip.ParseAddr(strings.TrimSpace(ip)); err == nil && addr.Is6() && !addr.Is4In6() {
		return netip.PrefixFrom(addr.WithZone(""), 64).Masked().String()
	}
	return ip
}

// Network is the client network an address belongs to: an IPv6 address's /64,
// an IPv4 address's /24; empty for anything else.
func Network(ip string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return ""
	}
	addr = addr.Unmap().WithZone("")
	bits := 64
	if addr.Is4() {
		bits = 24
	}
	return netip.PrefixFrom(addr, bits).Masked().String()
}
