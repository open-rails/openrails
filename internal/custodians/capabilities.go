package custodians

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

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
	// ErrTokenNotFound reports that a stored card token does not exist in the vault.
	ErrTokenNotFound = errors.New("custodians: token not found")
	// ErrTokenIntentNotFound reports that a single-use token intent does not exist or expired.
	ErrTokenIntentNotFound = errors.New("custodians: token intent not found")
	// ErrTokenOwnershipMismatch reports that a vault token or intent belongs to
	// another tenant, container, or collection application.
	ErrTokenOwnershipMismatch = errors.New("custodians: token ownership mismatch")
	// ErrProxyContractUnavailable reports that a custodian's proxy or capture
	// contract check failed.
	ErrProxyContractUnavailable = errors.New("custodians: proxy contract unavailable")
	// ErrCaptureSessionInvalid reports that a capture session or token reference
	// does not match the custodian's session state.
	ErrCaptureSessionInvalid = errors.New("custodians: capture session invalid")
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
	// CollectionApplicationID identifies the merchant-specific browser
	// collection application for hosted vaults whose intents share a tenant.
	CollectionApplicationID string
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

// CanonicalDeploymentURL validates and normalizes an operator-configured
// custodian deployment base URL.
func CanonicalDeploymentURL(raw string) (string, error) {
	canonical := strings.TrimRight(raw, "/")
	u, err := url.Parse(canonical)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") || strings.TrimSpace(raw) != raw {
		return "", fmt.Errorf("%w: custodian deployment binding is invalid", ErrInvalidBinding)
	}
	return canonical, nil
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

// GatewayTarget identifies the destination payment gateway a custodian proxy
// forwards a detokenized card to. Gateway carries the rail-specific gateway
// client (for example, *nmi.NMIClient) whose posture and rate-pacing guard the
// forward.
type GatewayTarget struct {
	Rail        models.Rail
	Destination string
	Secret      string
	Gateway     any
}

// ProxyChargeSource selects the card credential presented through a proxy.
type ProxyChargeSource struct {
	CustomerRef    string
	MethodRef      string
	TokenIntentID  string
	ChargeVia      string
	NetworkTokenID string
}

// ProxyChargeMandate carries a stored-credential mandate's lineage references
// for a proxied charge without depending on internal/modules/payments/charge.
type ProxyChargeMandate struct {
	ID                   uuid.UUID
	Kind                 string
	InitialTransactionID string
	NetworkTransactionID string
	TransactionLinkID    string
}

// ProxyChargeRequest describes one proxied charge against a custodian-held card.
type ProxyChargeRequest struct {
	PaymentMethodID      uuid.UUID
	Rail                 string
	CustomerRef          string
	MethodRef            string
	AmountMinor          int64
	Currency             string
	Description          string
	OrderRef             string
	IdempotencyKey       string
	Initiator            string
	Agreement            string
	NetworkTransactionID string
	Metadata             map[string]string
	Mandate              *ProxyChargeMandate
	CustodianBinding     FrozenBinding
}

// ProxyChargeResult is the normalized outcome of a proxied charge.
type ProxyChargeResult struct {
	TransactionID        string
	PaymentIntentID      string
	ChargeID             string
	ClientSecret         string
	RequiresAction       bool
	TokenType            string
	CapturedRef          string
	NetworkTransactionID string
	Declined             bool
	FailureCode          *string
	FailureMessage       *string
	AdviceCode           string
	NetworkAdviceCode    string
	NetworkDeclineCode   string
	// Refusal carries the rail-specific parsed hard-decline error when the
	// gateway refused the charge (for example, *nmi.CustomerVaultError or
	// *rails.CardRefusal).
	Refusal error
}

// CardPlaceholders holds a custodian's opaque detokenization expressions for
// one card credential. A rail adapter's RawCardCharger inserts these into the
// gateway request's card fields; DetokenizingTransport substitutes the real
// card material while forwarding the request to the gateway.
type CardPlaceholders struct {
	Number     string
	ExpMMYY    string
	ExpMonth   string
	ExpYear    string
	CVC        string
	TokenType  string
	Cryptogram string
	ECI        string
}

// DetokenizedRequest is one outbound gateway HTTP form request carrying card
// placeholders to be detokenized and forwarded by DetokenizingTransport.
type DetokenizedRequest struct {
	DestinationURL string
	Headers        http.Header
	Form           url.Values
	Source         ProxyChargeSource
}

// DetokenizedResponse is the destination gateway's verbatim HTTP answer
// returned through a DetokenizingTransport.
type DetokenizedResponse struct {
	StatusCode int
	Body       []byte
}

// DetokenizingTransport forwards a gateway request containing card placeholders
// through a proxy-style neutral custodian (Basis Theory, platform vault).
type DetokenizingTransport interface {
	// Placeholders returns the vault's card detokenization expressions for src.
	// When customerInitiated is true and src uses a network token, the transport
	// mints a single-use cryptogram for this attempt.
	Placeholders(ctx context.Context, src ProxyChargeSource, customerInitiated bool) (CardPlaceholders, error)
	// FallbackPAN reports whether err is a provably pre-forward custodian error
	// on a network-token attempt where falling back to PAN proxy in the same
	// attempt is safe.
	FallbackPAN(err error) bool
	// IsPreForwardError reports whether err proves the custodian failed before
	// forwarding to the destination gateway (so the charge was not dispatched).
	IsPreForwardError(err error) bool
	// ForwardForm detokenizes placeholders in req.Form and forwards the POST
	// form request with req.Headers to req.DestinationURL.
	ForwardForm(ctx context.Context, req DetokenizedRequest) (DetokenizedResponse, error)
}

// DetokenizingTransportOptions configures a DetokenizingTransport armed by
// DetokenizingTransportProvider.
type DetokenizingTransportOptions struct {
	Credentials  Credentials
	Source       ProxyChargeSource
	VerifyStored bool
}

// DetokenizingTransportProvider arms a DetokenizingTransport for a card held
// by a proxy-style neutral custodian.
type DetokenizingTransportProvider interface {
	NewDetokenizingTransport(ctx context.Context, opts DetokenizingTransportOptions) (DetokenizingTransport, error)
}

// ProxyChargerOptions configures a proxy charger armed by ProxyChargerProvider.
type ProxyChargerOptions struct {
	Credentials     Credentials
	Target          GatewayTarget
	Source          ProxyChargeSource
	AcceptedBinding FrozenBinding
	// VerifyStored checks that the stored card exists in the vault and belongs
	// to this merchant/custodian before returning the charger.
	VerifyStored bool
	// CheckContract runs the custodian's pre-fence proxy contract check before
	// returning the charger.
	CheckContract bool
}

// ProxyCharger executes charges and recurring verifications through a neutral
// custodian's detokenizing proxy.
type ProxyCharger interface {
	Binding() FrozenBinding
	WithSource(src ProxyChargeSource) ProxyCharger
	CheckContract(ctx context.Context) error
	Charge(ctx context.Context, req ProxyChargeRequest) (ProxyChargeResult, error)
	ChargeInitialRecurring(ctx context.Context, req ProxyChargeRequest) (ProxyChargeResult, error)
	ChargeRecurringMIT(ctx context.Context, req ProxyChargeRequest) (ProxyChargeResult, error)
	Sale(ctx context.Context, req ProxyChargeRequest) (ProxyChargeResult, error)
	VerifyRecurring(ctx context.Context, orderRef string) (string, error)
}

// ProxyChargerProvider arms a ProxyCharger for a card held by this custodian.
type ProxyChargerProvider interface {
	NewProxyCharger(ctx context.Context, opts ProxyChargerOptions) (ProxyCharger, error)
}

// InspectedTokenIntent is the vendor-verified metadata of a collected token intent.
type InspectedTokenIntent struct {
	ID          string
	Fingerprint string
	Card        *models.Card
}

// StoredToken is the vendor-verified metadata of a persistent vault card token.
type StoredToken struct {
	ID          string
	Fingerprint string
	Card        *models.Card
	Metadata    map[string]string
}

// ConvertTokenIntentRequest configures converting a single-use token intent
// into a durable vault card token.
type ConvertTokenIntentRequest struct {
	TokenIntentID  string
	ID             string
	IdempotencyKey string
	Metadata       map[string]string
}

// TokenCaptureAdapter implements token-intent card capture (CaptureTokenIntent)
// for vaults like Basis Theory and the hosted platform vault. Card verification
// composes DetokenizingTransport with the target rail's RawCardCharger.
type TokenCaptureAdapter interface {
	InspectTokenIntent(ctx context.Context, creds Credentials, tokenIntentID string) (InspectedTokenIntent, error)
	InspectStoredToken(ctx context.Context, creds Credentials, tokenID string) (StoredToken, error)
	ConvertTokenIntent(ctx context.Context, creds Credentials, req ConvertTokenIntentRequest) (StoredToken, error)
}

// CaptureSessionStart is the vendor session opened by BeginCaptureSession.
type CaptureSessionStart struct {
	VendorCustomerID string
	VendorSessionID  string
	SDKAuthorization string
	ExpiresAt        time.Time
}

// ConfirmedCaptureMethod is the verified stored card returned by ConfirmCaptureSession.
type ConfirmedCaptureMethod struct {
	VendorMethodID string
	Card           models.Card
}

// CaptureRenderInput carries the verified capture state needed to render a
// browser NextAction payload for an open session capture.
type CaptureRenderInput struct {
	Kind             string
	CustodianID      string
	SessionID        string
	CustomerID       string
	APIBaseURL       string
	SDKURL           string
	PublicAPIKey     string
	SDKAuthorization string
	ExpiresAt        time.Time
}

// SessionCaptureAdapter implements stateful session-based card capture
// (CaptureSession) for vaults like HyperSwitch.
type SessionCaptureAdapter interface {
	DeploymentConfig(environment string) (apiBaseURL, sdkURL string, ok bool)
	CheckCaptureContract(ctx context.Context, creds Credentials) error
	BeginCaptureSession(ctx context.Context, creds Credentials, customerRef, name, email string) (CaptureSessionStart, error)
	ConfirmCaptureSession(ctx context.Context, creds Credentials, sessionID, customerID, token string, now time.Time) (ConfirmedCaptureMethod, error)
	RenderCaptureState(in CaptureRenderInput) map[string]string
}
