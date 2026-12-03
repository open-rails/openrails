package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"unicode"

	"github.com/open-rails/authkit/iam"

	"github.com/open-rails/openrails/internal/shared/httpx"
)

// RemoteAppIssuer returns the stored issuer of remote application appID in
// groupID, or iam.ErrRemoteApplicationNotFound when absent.
type RemoteAppIssuer func(ctx context.Context, groupID, appID string) (string, error)

// RegistrationGuard builds AuthKit's Deps.Wrap for the routes that register a
// trusted application or an OAuth client at run time: every URL the server
// would fetch or post to (a jwks_uri, a backchannel_logout_uri, or the issuer
// whose metadata names the keys) must be https on a public host. Only an
// operator declares one on a private network: the merchant manifest, the
// bootstrap manifest, or the system identity in code (SSRF).
func RegistrationGuard(issuer RemoteAppIssuer) func(iam.Route, http.Handler) http.Handler {
	return func(route iam.Route, next http.Handler) http.Handler {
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
			in, err := decodeRegistrationObject(body)
			if err != nil {
				iam.WriteError(w, fmt.Errorf("%w: %v", g.refusal, err))
				return
			}
			if err := g.check(r, in, issuer); err != nil {
				iam.WriteError(w, fmt.Errorf("%w: %v", g.refusal, err))
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			next.ServeHTTP(w, r)
		})
	}
}

// guard is what one registration route's body may name.
type guard struct {
	refusal iam.Error
	// fields are the URLs the server fetches or posts to.
	fields []string
	// issuer: a new application with neither a jwks_uri nor static keys reads
	// its keys from its issuer's metadata, so the issuer is fetched too.
	issuer bool
	// patchIssuer: clearing jwks_uri or public_keys on PATCH falls back to
	// metadata discovery on the stored issuer.
	patchIssuer bool
}

// guarded is the guard of a run-time registration route.
func guarded(route iam.Route) (guard, bool) {
	path := strings.TrimSuffix(route.Path, "/")
	switch {
	case route.Method == http.MethodPost && strings.HasSuffix(path, "/remote-applications"):
		return guard{refusal: iam.ErrInvalidRemoteApplication, fields: []string{"jwks_uri"}, issuer: true}, true
	case route.Method == http.MethodPatch && strings.HasSuffix(path, "/remote-applications/{id}"):
		return guard{refusal: iam.ErrInvalidRemoteApplication, fields: []string{"jwks_uri"}, patchIssuer: true}, true
	case route.Method == http.MethodPost && strings.HasSuffix(path, "/oauth-clients"),
		route.Method == http.MethodPatch && strings.HasSuffix(path, "/oauth-clients/{client_id}"):
		return guard{refusal: iam.ErrInvalidOAuthClient, fields: []string{"jwks_uri", "backchannel_logout_uri"}}, true
	}
	return guard{}, false
}

// decodeRegistrationObject decodes a single top-level JSON object with
// case-folded keys, failing closed on malformed JSON or duplicate folded keys.
func decodeRegistrationObject(body []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return nil, errors.New("body must be a JSON object")
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, errors.New("body must be a JSON object")
	}
	out := make(map[string]json.RawMessage)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, errors.New("invalid JSON object key")
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("invalid JSON object key")
		}
		folded := foldJSONKey(key)
		if _, dup := out[folded]; dup {
			return nil, fmt.Errorf("duplicate key %q", key)
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, errors.New("invalid JSON value")
		}
		out[folded] = raw
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, errors.New("invalid JSON object")
	}
	if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
		return nil, errors.New("invalid JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("unexpected trailing JSON data")
	}
	return out, nil
}

// foldJSONKey matches encoding/json's case-insensitive struct-tag matching.
func foldJSONKey(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '\u017f':
			return 's'
		case '\u212a':
			return 'k'
		default:
			return unicode.ToLower(r)
		}
	}, s)
}

func (g guard) check(r *http.Request, in map[string]json.RawMessage, lookup RemoteAppIssuer) error {
	for _, field := range g.fields {
		val, present, err := decodeOptionalString(in[field])
		if err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
		if present && strings.TrimSpace(val) != "" {
			if err := PublicHTTPS(val); err != nil {
				return fmt.Errorf("%s: %w", field, err)
			}
		}
	}
	if g.issuer {
		jwksVal, jwksPresent, err := decodeOptionalString(in["jwks_uri"])
		if err != nil {
			return fmt.Errorf("jwks_uri: %w", err)
		}
		keysCount, _, err := decodeOptionalArrayLen(in["public_keys"])
		if err != nil {
			return fmt.Errorf("public_keys: %w", err)
		}
		if (!jwksPresent || strings.TrimSpace(jwksVal) == "") && keysCount == 0 {
			issuer, _, err := decodeOptionalString(in["issuer"])
			if err != nil {
				return fmt.Errorf("issuer: %w", err)
			}
			if err := PublicHTTPS(issuer); err != nil {
				return fmt.Errorf("issuer, whose metadata names its keys: %w", err)
			}
		}
	}
	if g.patchIssuer {
		jwksVal, jwksPresent, err := decodeOptionalString(in["jwks_uri"])
		if err != nil {
			return fmt.Errorf("jwks_uri: %w", err)
		}
		keysCount, keysPresent, err := decodeOptionalArrayLen(in["public_keys"])
		if err != nil {
			return fmt.Errorf("public_keys: %w", err)
		}
		if (jwksPresent && strings.TrimSpace(jwksVal) == "") || (keysPresent && keysCount == 0) {
			if lookup == nil {
				return errors.New("issuer, whose metadata names its keys: cannot verify issuer when clearing key source")
			}
			storedIssuer, err := lookup(r.Context(), r.PathValue("group_id"), r.PathValue("id"))
			if errors.Is(err, iam.ErrRemoteApplicationNotFound) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("issuer, whose metadata names its keys: %w", err)
			}
			if err := PublicHTTPS(storedIssuer); err != nil {
				return fmt.Errorf("issuer, whose metadata names its keys: %w", err)
			}
		}
	}
	return nil
}

func decodeOptionalString(raw json.RawMessage) (string, bool, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", false, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false, errors.New("must be a string")
	}
	return s, true, nil
}

func decodeOptionalArrayLen(raw json.RawMessage) (int, bool, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return 0, false, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return 0, false, errors.New("must be an array")
	}
	return len(items), true, nil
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
