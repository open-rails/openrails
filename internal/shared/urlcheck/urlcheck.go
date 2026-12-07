// Package urlcheck validates public HTTP/HTTPS URLs without configuration or
// runtime dependencies.
package urlcheck

import (
	"fmt"
	"net"
	"net/url"
)

// ValidatePublicURL permits HTTP only for explicitly authorized loopback hosts.
func ValidatePublicURL(raw string, allowLoopback, originOnly bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("must be an absolute HTTPS URL without credentials, query or fragment")
	}
	if originOnly && u.Path != "" && u.Path != "/" {
		return fmt.Errorf("must be an origin without a path")
	}
	ip := net.ParseIP(u.Hostname())
	loopback := u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Scheme != "https" && !(u.Scheme == "http" && allowLoopback && loopback) {
		return fmt.Errorf("must use HTTPS (HTTP requires an explicit loopback exception)")
	}
	return nil
}
