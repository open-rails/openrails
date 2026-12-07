package vault

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"

	vaultapi "github.com/hashicorp/vault/api"
)

const (
	transitAvailCacheTTL = 30 * time.Second
	transitAvailTimeout  = 2 * time.Second
)

// TransitAdapter implements solana.TransitClient over a Vault Transit mount. The
// per-merchant Ed25519 key is created non-extractable (exportable=false) so it
// NEVER leaves Vault; OpenRails only ever requests signatures.
type TransitAdapter struct {
	client  *vaultapi.Client
	mount   string
	refused error
	login   *FirstLogin

	availMu      sync.Mutex
	availChecked time.Time
	availResult  bool
}

// NewTransitAdapter builds a Transit adapter for the given mount (e.g. "transit").
func NewTransitAdapter(client *vaultapi.Client, mount string) *TransitAdapter {
	return &TransitAdapter{client: client, mount: strings.Trim(strings.TrimSpace(mount), "/")}
}

// Refuse makes every operation fail with err (wrapped in ErrUnavailable):
// Vault is named but cannot be used.
func (t *TransitAdapter) Refuse(err error) *TransitAdapter {
	if err != nil {
		t.refused = fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return t
}

// AwaitLogin holds each operation for the host's first login.
func (t *TransitAdapter) AwaitLogin(l *FirstLogin) *TransitAdapter {
	t.login = l
	return t
}

func (t *TransitAdapter) failed(op string, err error) error {
	var response *vaultapi.ResponseError
	if errors.As(err, &response) && response.StatusCode < 500 {
		return fmt.Errorf("vault transit %s: %w", op, err)
	}
	return fmt.Errorf("vault transit %s: %w: %w", op, ErrUnavailable, err)
}

func validateTransitKeyName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || trimmed == "." || trimmed == ".." || strings.Contains(trimmed, "..") {
		return "", fmt.Errorf("invalid transit key name %q", name)
	}
	if strings.ContainsFunc(trimmed, func(r rune) bool {
		return r == '/' || r == '\\' || r == '?' || r == '#' || r == '%' || unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		return "", fmt.Errorf("invalid transit key name %q", name)
	}
	return trimmed, nil
}

// Sign returns the raw 64-byte Ed25519 signature for input over key `name`.
// Vault Ed25519 signs the raw message (prehashed=false; hash_algorithm ignored),
// which is what Solana verifies over.
func (t *TransitAdapter) Sign(ctx context.Context, name string, input []byte) ([]byte, error) {
	if t.refused != nil {
		return nil, fmt.Errorf("vault transit sign: %w", t.refused)
	}
	if err := t.login.Wait(ctx); err != nil {
		return nil, fmt.Errorf("vault transit sign: %w", err)
	}
	keyName, err := validateTransitKeyName(name)
	if err != nil {
		return nil, fmt.Errorf("vault transit sign: %w", err)
	}
	res, err := t.client.Logical().WriteWithContext(ctx, t.mount+"/sign/"+keyName, map[string]any{
		"input":     base64.StdEncoding.EncodeToString(input),
		"prehashed": false,
	})
	if err != nil {
		return nil, t.failed("sign", err)
	}
	if res == nil || res.Data == nil {
		return nil, fmt.Errorf("vault transit sign: empty response")
	}
	raw, _ := res.Data["signature"].(string) // "vault:v1:<base64>"
	i := strings.LastIndex(raw, ":")
	if i < 0 {
		return nil, fmt.Errorf("vault transit sign: malformed signature %q", raw)
	}
	sig, err := base64.StdEncoding.DecodeString(raw[i+1:])
	if err != nil {
		return nil, fmt.Errorf("vault transit sign: decode signature: %w", err)
	}
	if len(sig) != ed25519.SignatureSize {
		return nil, fmt.Errorf("vault transit sign: expected %d-byte Ed25519 signature, got %d bytes", ed25519.SignatureSize, len(sig))
	}
	return sig, nil
}

// ErrTransitUnavailable reports that the Vault Transit mount is not enabled or
// cannot create keys for this token.
var ErrTransitUnavailable = errors.New("vault: transit secrets engine unavailable")

// Available reports whether the configured Vault Transit mount is enabled and
// usable for key creation by the active Vault token. Results are cached briefly
// and probed with a short timeout; it is advisory only.
func (t *TransitAdapter) Available(ctx context.Context) bool {
	if t == nil || t.client == nil || t.refused != nil || t.mount == "" {
		return false
	}
	t.availMu.Lock()
	if !t.availChecked.IsZero() && time.Since(t.availChecked) < transitAvailCacheTTL {
		res := t.availResult
		t.availMu.Unlock()
		return res
	}
	t.availMu.Unlock()

	probeCtx, cancel := context.WithTimeout(ctx, transitAvailTimeout)
	defer cancel()

	if err := t.login.Wait(probeCtx); err != nil {
		return false
	}

	avail := false
	mountOK := true
	if mounts, err := t.client.Sys().ListMountsWithContext(probeCtx); err == nil {
		m, ok := mounts[t.mount+"/"]
		mountOK = ok && m != nil && m.Type == "transit"
	}
	if mountOK {
		keyPath := t.mount + "/keys/openrails-solana-cranker-probe"
		signPath := t.mount + "/sign/openrails-solana-cranker-probe"
		if caps, capErr := selfCapabilitiesOnPaths(probeCtx, t.client, []string{keyPath, signPath}); capErr == nil {
			keyCaps := caps[keyPath]
			signCaps := caps[signPath]
			canCreate := hasCap(keyCaps, "create") || hasCap(keyCaps, "update")
			canRead := hasCap(keyCaps, "read")
			canSign := hasCap(signCaps, "update") || hasCap(signCaps, "create")
			avail = canCreate && canRead && canSign
		}
	}

	t.availMu.Lock()
	t.availResult = avail
	t.availChecked = time.Now()
	t.availMu.Unlock()
	return avail
}

// CreateEd25519Key creates a non-extractable Ed25519 key in Vault Transit and
// returns its raw 32-byte public key.
func (t *TransitAdapter) CreateEd25519Key(ctx context.Context, name string) ([]byte, error) {
	if t == nil || t.client == nil || t.mount == "" {
		return nil, ErrTransitUnavailable
	}
	if t.refused != nil {
		return nil, fmt.Errorf("vault transit create key: %w", t.refused)
	}
	if err := t.login.Wait(ctx); err != nil {
		return nil, fmt.Errorf("vault transit create key: %w", err)
	}
	keyName, err := validateTransitKeyName(name)
	if err != nil {
		return nil, fmt.Errorf("vault transit create key: %w", err)
	}
	_, err = t.client.Logical().WriteWithContext(ctx, t.mount+"/keys/"+keyName, map[string]any{
		"type":       "ed25519",
		"exportable": false,
	})
	if err != nil {
		var response *vaultapi.ResponseError
		if errors.As(err, &response) && (response.StatusCode == 404 || response.StatusCode == 403) {
			return nil, fmt.Errorf("%w: %w", ErrTransitUnavailable, err)
		}
		return nil, t.failed("create key", err)
	}
	return t.PublicKey(ctx, keyName)
}

// PublicKey returns the raw 32-byte Ed25519 public key for the latest version of
// key `name` (which is the merchant's Solana address as base58).
func (t *TransitAdapter) PublicKey(ctx context.Context, name string) ([]byte, error) {
	if t.refused != nil {
		return nil, fmt.Errorf("vault transit read key: %w", t.refused)
	}
	if err := t.login.Wait(ctx); err != nil {
		return nil, fmt.Errorf("vault transit read key: %w", err)
	}
	keyName, err := validateTransitKeyName(name)
	if err != nil {
		return nil, fmt.Errorf("vault transit read key: %w", err)
	}
	res, err := t.client.Logical().ReadWithContext(ctx, t.mount+"/keys/"+keyName)
	if err != nil {
		var response *vaultapi.ResponseError
		if errors.As(err, &response) && response.StatusCode == 403 {
			return nil, fmt.Errorf("vault transit read key: %w: %w", ErrUnavailable, err)
		}
		return nil, t.failed("read key", err)
	}
	if res == nil || res.Data == nil {
		return nil, fmt.Errorf("vault transit key %q not found", keyName)
	}
	if keyType, _ := res.Data["type"].(string); keyType != "ed25519" {
		return nil, fmt.Errorf("vault transit key %q has type %q, expected ed25519", keyName, keyType)
	}
	keys, ok := res.Data["keys"].(map[string]any)
	if !ok || len(keys) == 0 {
		return nil, fmt.Errorf("vault transit key %q has no versions", keyName)
	}
	latest := fmt.Sprint(res.Data["latest_version"])
	entry, ok := keys[latest].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("vault transit key %q missing latest version %s", keyName, latest)
	}
	b64, _ := entry["public_key"].(string)
	pub, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("vault transit decode public key: %w", err)
	}
	if len(pub) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("vault transit key %q returned %d-byte public key, expected %d", keyName, len(pub), ed25519.PublicKeySize)
	}
	return pub, nil
}
