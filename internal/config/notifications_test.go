package config

import (
	"net"
	"strings"
	"testing"

	"github.com/open-rails/helpers/notify/webhook"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

// A merchant's notice endpoints: a default and one per issuer, each reaching
// a public address only under the strict production EndpointPolicy.
func TestNoticeEndpointsAreCheckedPerIssuer(t *testing.T) {
	secret := billing.NotificationsSecrets{SigningSecret: webhook.NewSecret()}
	issuer := func(iss, url string) billing.NotificationsIssuer {
		return billing.NotificationsIssuer{Issuer: iss, URL: url, Secrets: secret}
	}
	for _, c := range []struct {
		name string
		n    billing.NotificationsConfig
		want string
	}{
		{"default and issuers", billing.NotificationsConfig{URL: "https://one.example/inbox", Secrets: secret,
			Issuers: []billing.NotificationsIssuer{issuer("https://two.example", "https://two.example/inbox")}}, ""},
		{"issuers only", billing.NotificationsConfig{Issuers: []billing.NotificationsIssuer{issuer("https://two.example", "https://two.example/inbox")}}, ""},
		{"loopback http refused by production policy", billing.NotificationsConfig{URL: "http://127.0.0.1:8080/inbox", Secrets: secret}, "not publicly routable"},
		{"loopback https refused by production policy", billing.NotificationsConfig{URL: "https://127.0.0.1/inbox", Secrets: secret}, "not publicly routable"},
		{"localhost refused by production policy", billing.NotificationsConfig{URL: "http://localhost:8080/inbox", Secrets: secret}, "not publicly routable"},
		{"ipv6 loopback refused by production policy", billing.NotificationsConfig{URL: "https://[::1]/inbox", Secrets: secret}, "not publicly routable"},
		{"a secret without a url", billing.NotificationsConfig{Secrets: secret}, "names no url"},
		{"an issuer named twice", billing.NotificationsConfig{Issuers: []billing.NotificationsIssuer{
			issuer("https://two.example", "https://two.example/inbox"), issuer("https://two.example", "https://three.example/inbox")}}, "named twice"},
		{"an entry without an issuer", billing.NotificationsConfig{Issuers: []billing.NotificationsIssuer{issuer("", "https://two.example/inbox")}}, "issuer"},
		{"a private address", billing.NotificationsConfig{URL: "https://10.0.0.7/inbox", Secrets: secret}, "not publicly routable"},
		{"the metadata service", billing.NotificationsConfig{URL: "https://169.254.169.254/inbox", Secrets: secret}, "not publicly routable"},
		{"a shared address", billing.NotificationsConfig{Issuers: []billing.NotificationsIssuer{issuer("https://two.example", "https://100.64.0.1/inbox")}}, "not publicly routable"},
		{"http off loopback", billing.NotificationsConfig{URL: "http://one.example/inbox", Secrets: secret}, "must be https"},
		{"no secret", billing.NotificationsConfig{URL: "https://one.example/inbox"}, "signing_secret"},
	} {
		err := ValidateNotifications(&c.n)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

func TestValidateEventNoticesEnforcesEndpointPolicy(t *testing.T) {
	secret := billing.NotificationsSecrets{SigningSecret: webhook.NewSecret()}
	for _, c := range []struct {
		name string
		n    *billing.EventNoticesConfig
		want string
	}{
		{"nil is none", nil, ""},
		{"public https", &billing.EventNoticesConfig{URL: "https://shop.example/openrails/events", Secrets: secret}, ""},
		{"private address", &billing.EventNoticesConfig{URL: "https://10.0.0.7/events", Secrets: secret}, "not publicly routable"},
		{"metadata service", &billing.EventNoticesConfig{URL: "https://169.254.169.254/latest/meta-data", Secrets: secret}, "not publicly routable"},
		{"shared address", &billing.EventNoticesConfig{URL: "https://100.64.0.1/events", Secrets: secret}, "not publicly routable"},
		{"loopback refused by production policy", &billing.EventNoticesConfig{URL: "http://127.0.0.1:8080/events", Secrets: secret}, "not publicly routable"},
		{"localhost refused by production policy", &billing.EventNoticesConfig{URL: "https://localhost/events", Secrets: secret}, "not publicly routable"},
		{"http off loopback", &billing.EventNoticesConfig{URL: "http://shop.example/events", Secrets: secret}, "must be https"},
		{"missing secret", &billing.EventNoticesConfig{URL: "https://shop.example/events"}, "signing_secret"},
	} {
		err := ValidateEventNotices(c.n)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}

	// Test harnesses opting into loopback still block private and metadata IPs.
	prev := EndpointPolicy
	EndpointPolicy = httpx.Policy{Allow: func(ip net.IP) bool { return ip.IsLoopback() }}
	t.Cleanup(func() { EndpointPolicy = prev })
	if err := ValidateNotifications(&billing.NotificationsConfig{URL: "http://127.0.0.1:8080/inbox", Secrets: secret}); err != nil {
		t.Errorf("loopback notification with opt-in: %v", err)
	}
	if err := ValidateEventNotices(&billing.EventNoticesConfig{URL: "http://127.0.0.1:8080/events", Secrets: secret}); err != nil {
		t.Errorf("loopback event notice with opt-in: %v", err)
	}
	if err := ValidateEventNotices(&billing.EventNoticesConfig{URL: "https://169.254.169.254/events", Secrets: secret}); err == nil || !strings.Contains(err.Error(), "not publicly routable") {
		t.Errorf("metadata service with loopback opt-in: %v", err)
	}
}
