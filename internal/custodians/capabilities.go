package custodians

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/internal/db/models"
)

var (
	// ErrCredentialRefused indicates the custodian rejected candidate
	// credentials as unauthorized or forbidden.
	ErrCredentialRefused = errors.New("custodians: credential refused")
	// ErrAccountMismatch indicates candidate credentials proved control of a
	// different custodian account than declared.
	ErrAccountMismatch = errors.New("custodians: credential belongs to another account")
	// ErrCredentialUnavailable indicates the custodian could not be reached
	// to verify candidate credentials.
	ErrCredentialUnavailable = errors.New("custodians: account verification unavailable")
	// ErrTestWireLiveRefused indicates a custom test transport was supplied
	// for a live custodian credential.
	ErrTestWireLiveRefused = errors.New("custodians: live custodian cannot use a test wire")
	// ErrInvalidBinding indicates a frozen custodian policy binding is
	// malformed, incomplete, or non-canonical.
	ErrInvalidBinding = errors.New("custodians: invalid frozen binding")
	// ErrProviderReadOnly indicates the custodian refused a write because the
	// merchant's provider write posture is read-only.
	ErrProviderReadOnly = errors.New("custodians: provider writes are read-only")
	// ErrAccountUpdateRefused is a holder's definitive refusal of one card's
	// account-updater request; repeating it changes nothing.
	ErrAccountUpdateRefused = errors.New("custodians: account update refused")
	// ErrAccountUpdaterUnauthorized is a holder refusing the merchant's
	// credentials for account-updater requests.
	ErrAccountUpdaterUnauthorized = errors.New("custodians: account updater credentials refused")
)

// CSPSources declares the Content-Security-Policy origins a custodian's
// browser tokenization fields load from.
type CSPSources struct {
	ScriptSrc  []string
	FrameSrc   []string
	ConnectSrc []string
	StyleSrc   []string
	FontSrc    []string
}

// Empty reports whether no CSP directives are declared.
func (s CSPSources) Empty() bool {
	return len(s.ScriptSrc) == 0 && len(s.FrameSrc) == 0 && len(s.ConnectSrc) == 0 && len(s.StyleSrc) == 0 && len(s.FontSrc) == 0
}

// Credentials carries a custodian account's identity, non-secret settings,
// secret slots, and optional HTTP transport for adapter capabilities without
// depending on internal/merchants or internal/config.
type Credentials struct {
	Kind        string
	Environment string
	AccountID   string
	Settings    map[string]any
	Secrets     map[string]string
	// DeploymentURL is the operator-configured API base URL for custodians
	// whose endpoint is deployment-scoped (for example, HyperSwitch).
	DeploymentURL string
	// Container is the vault container boundary for hosted vaults that isolate
	// merchants inside one shared tenant (for example, platform custody).
	Container string
	// Transport optionally substitutes the outbound HTTP wire for test
	// environments. Live credentials must refuse a custom transport.
	Transport http.RoundTripper
	ReadOnly  bool
}

// Secret returns the trimmed value of credential slot name, or "".
func (c Credentials) Secret(name string) string {
	if len(c.Secrets) == 0 {
		return ""
	}
	want := Normalize(name)
	if v, ok := c.Secrets[want]; ok {
		return strings.TrimSpace(v)
	}
	for k, v := range c.Secrets {
		if Normalize(k) == want {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// FrozenBinding is an opaque, immutable custody policy binding frozen into
// accepted operation payloads (for example, HyperSwitch's account, profile,
// and canonical deployment URL). Custodians that require no policy binding
// beyond FrozenInstrument leave it empty.
type FrozenBinding = json.RawMessage

// BindingEmpty reports whether raw carries no frozen binding.
func BindingEmpty(raw FrozenBinding) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// BindingEqual reports whether a and b represent the same canonical JSON value.
func BindingEqual(a, b FrozenBinding) bool {
	if BindingEmpty(a) && BindingEmpty(b) {
		return true
	}
	if BindingEmpty(a) || BindingEmpty(b) {
		return false
	}
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		return false
	}
	ac, err := json.Marshal(av)
	if err != nil {
		return false
	}
	bc, err := json.Marshal(bv)
	if err != nil {
		return false
	}
	return bytes.Equal(ac, bc)
}

// ProxyTransportProvider supplies an optional test HTTP transport for outbound
// calls to a custodian kind.
type ProxyTransportProvider interface {
	TransportFor(kind string) http.RoundTripper
}

// Transports maps normalized custodian kinds to optional test HTTP transports.
type Transports map[string]http.RoundTripper

// TransportFor returns the configured test transport for kind, or nil.
func (t Transports) TransportFor(kind string) http.RoundTripper {
	return TransportFor(t, kind)
}

// With returns a copy of t with kind bound to transport.
func (t Transports) With(kind string, transport http.RoundTripper) Transports {
	out := maps.Clone(t)
	if out == nil {
		out = Transports{}
	}
	key := Normalize(kind)
	if transport == nil {
		delete(out, key)
	} else {
		out[key] = transport
	}
	return out
}

// TransportFor looks up an optional test HTTP transport for custodian kind.
func TransportFor(transports map[string]http.RoundTripper, kind string) http.RoundTripper {
	if len(transports) == 0 {
		return nil
	}
	return transports[Normalize(kind)]
}

var _ ProxyTransportProvider = Transports(nil)

// CredentialVerifier proves that candidate credentials control the declared
// custodian account using a read-only vendor call.
type CredentialVerifier interface {
	VerifyCredentials(ctx context.Context, creds Credentials) error
}

// BindingFreezer freezes and validates an immutable custody policy binding
// carried inside accepted operation payloads.
type BindingFreezer interface {
	FreezeBinding(creds Credentials) (FrozenBinding, error)
	ValidateBinding(raw FrozenBinding) error
}

// AccountUpdateAdvice is a vault's non-reissue advice for a stored card.
type AccountUpdateAdvice string

const (
	AdviceClosed            AccountUpdateAdvice = "closed"
	AdviceContactCardholder AccountUpdateAdvice = "contact_cardholder"
)

// AccountUpdateResult is the outcome of one real-time account-updater lookup.
type AccountUpdateResult struct {
	ResultCode string
	// NoUpdate reports that the vault confirmed no change to the card.
	NoUpdate    bool
	Card        models.Card
	Fingerprint string
	MethodRef   string
	Advice      AccountUpdateAdvice
}

// CardAccountUpdater performs one idempotent real-time account-updater lookup
// for a stored card.
type CardAccountUpdater interface {
	Update(ctx context.Context, idempotencyKey string) (AccountUpdateResult, error)
}

// AccountUpdaterProvider arms a CardAccountUpdater for a stored card held by
// this custodian.
type AccountUpdaterProvider interface {
	NewAccountUpdater(ctx context.Context, creds Credentials, methodRef string) (CardAccountUpdater, error)
}

// NetworkTokenResult is the network token provisioned for a stored card.
type NetworkTokenResult struct {
	ID     string
	Status string
	PAR    string
}

// NetworkTokenProvider provisions a network token for a stored card held by
// this custodian.
type NetworkTokenProvider interface {
	ProvisionNetworkToken(ctx context.Context, creds Credentials, methodRef, idempotencyKey string) (NetworkTokenResult, error)
}
