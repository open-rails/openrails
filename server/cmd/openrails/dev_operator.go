package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/open-rails/authkit/iam"

	"github.com/open-rails/openrails/server/internal/controlplane"
)

// devOperatorEmail is the operator `task dev` seeds, whose password is
// published in Taskfile.yaml.
const devOperatorEmail = "operator@localhost.test"

// validateDevMode refuses dev_mode unless both host and publicURL are loopback.
// Dev mode disables mandatory staff 2FA for local development and must never
// run on a non-loopback listener or public URL (including tunnels).
func validateDevMode(host, publicURL string) error {
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("refusing dev_mode on host %q: dev_mode requires a loopback listen host (127.0.0.1 or ::1)", host)
	}
	if !isLoopbackURL(publicURL) {
		return fmt.Errorf("refusing dev_mode with public_url %q: dev_mode requires a loopback public_url (localhost, 127.0.0.1, or ::1)", publicURL)
	}
	return nil
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return false
	}
	h := u.Hostname()
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// refuseExposedDevOperator refuses to serve beyond loopback while the
// development operator exists: its database is a development one, wherever
// it was copied.
func refuseExposedDevOperator(ctx context.Context, cp *controlplane.ControlPlane, host string) error {
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	_, err := cp.Core().Users().Get(ctx, iam.UserByEmail(devOperatorEmail))
	switch {
	case errors.Is(err, iam.ErrUserNotFound):
		return nil
	case err != nil:
		return fmt.Errorf("look up the development operator: %w", err)
	}
	return fmt.Errorf("refusing to listen on %s: this database holds the development operator %s, whose password is published, so it is a development database. Listen on loopback (host 127.0.0.1, the default) or use a database without that account", host, devOperatorEmail)
}
