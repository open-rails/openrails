package controlplane

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/open-rails/authkit/iam"

	"github.com/open-rails/openrails/internal/shared/httpx"
)

// RegistrationGuard is AuthKit's Deps.Wrap for the routes that register a
// trusted application or an OAuth client at run time: every URL the server
// would fetch or post to (a jwks_uri, a backchannel_logout_uri, or a new
// application's issuer, whose metadata names its keys whenever it has no
// jwks_uri or static keys) must be https on a public host. Only an
// operator declares one on a private network: the merchant manifest, the
// bootstrap manifest, or the system identity in code (SSRF).
func RegistrationGuard(route iam.Route, next http.Handler) http.Handler {
	g, ok := guarded(route)
	if !ok {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			iam.WriteError(w, fmt.Errorf("%w: %v", g.refusal, err))
			return
		}
		if err := g.check(body); err != nil {
			iam.WriteError(w, fmt.Errorf("%w: %v", g.refusal, err))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}

// guard is what one registration route's body may name.
type guard struct {
	refusal iam.Error
	// targets reads a body into the route's AuthKit request and names each
	// URL the server would fetch or post to.
	targets func(body []byte) ([]target, error)
}

// target is one URL a registration names, by its field.
type target struct{ field, url string }

// guarded is the guard of a run-time registration route. A new remote
// application's issuer is fetched for its keys now, or after an update drops
// its jwks_uri or static keys.
func guarded(route iam.Route) (guard, bool) {
	path := strings.TrimSuffix(route.Path, "/")
	switch {
	case route.Method == http.MethodPost && strings.HasSuffix(path, "/remote-applications"):
		return guard{iam.ErrInvalidRemoteApplication, read(func(in *remoteApplicationCreate) []target {
			return []target{{"jwks_uri", in.JWKSURI}, {"issuer, whose metadata names its keys", in.Issuer}}
		})}, true
	case route.Method == http.MethodPatch && strings.HasSuffix(path, "/remote-applications/{id}"):
		return guard{iam.ErrInvalidRemoteApplication, read(func(in *remoteApplicationUpdate) []target {
			return []target{{"jwks_uri", value(in.JWKSURI)}}
		})}, true
	case route.Method == http.MethodPost && strings.HasSuffix(path, "/oauth-clients"):
		return guard{iam.ErrInvalidOAuthClient, read(func(in *iam.NewOAuthClient) []target {
			return []target{{"jwks_uri", in.JWKSURI}, {"backchannel_logout_uri", in.BackchannelLogoutURI}}
		})}, true
	case route.Method == http.MethodPatch && strings.HasSuffix(path, "/oauth-clients/{client_id}"):
		return guard{iam.ErrInvalidOAuthClient, read(func(in *iam.OAuthClientUpdate) []target {
			return []target{{"jwks_uri", value(in.JWKSURI)}, {"backchannel_logout_uri", value(in.BackchannelLogoutURI)}}
		})}, true
	}
	return guard{}, false
}

// remoteApplicationCreate and remoteApplicationUpdate are AuthKit's remote
// application requests' URL fields, with its types: a string keeps its value
// past a repeated key's null, a pointer is reset by it.
type remoteApplicationCreate struct {
	Issuer  string `json:"issuer"`
	JWKSURI string `json:"jwks_uri"`
}

type remoteApplicationUpdate struct {
	JWKSURI *string `json:"jwks_uri"`
}

// read decodes a body as AuthKit does, with encoding/json into its request
// type (keys in any case, the last of a repeated key winning), so the guard
// reads what AuthKit stores.
func read[T any](targets func(*T) []target) func([]byte) ([]target, error) {
	return func(body []byte) ([]target, error) {
		var in T
		if err := json.Unmarshal(body, &in); err != nil {
			return nil, err
		}
		return targets(&in), nil
	}
}

func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (g guard) check(body []byte) error {
	targets, err := g.targets(body)
	if err != nil {
		return fmt.Errorf("body: %v", err)
	}
	for _, t := range targets {
		if strings.TrimSpace(t.url) != "" {
			if err := PublicHTTPS(t.url); err != nil {
				return fmt.Errorf("%s: %w", t.field, err)
			}
		}
	}
	return nil
}

// PublicHTTPS refuses a URL that is not https on a public host: a loopback,
// private or reserved address, or a name only a private network resolves.
func PublicHTTPS(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return fmt.Errorf("%q is not an https URL", raw)
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ip := net.ParseIP(host); ip != nil {
		if httpx.IsBlockedIP(ip) {
			return fmt.Errorf("%q names a private or reserved address; only the operator declares those", raw)
		}
		return nil
	}
	if !strings.Contains(host, ".") || host == "localhost" {
		return fmt.Errorf("%q names a host only a private network resolves; only the operator declares those", raw)
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".localdomain", ".lan", ".home.arpa", ".svc", ".cluster.local"} {
		if strings.HasSuffix(host, suffix) {
			return fmt.Errorf("%q names a host only a private network resolves; only the operator declares those", raw)
		}
	}
	return nil
}
