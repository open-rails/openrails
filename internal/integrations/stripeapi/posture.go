package stripeapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/rails"
)

// APIBase is the Stripe REST root every production call site targets.
const APIBase = "https://api.stripe.com"

// PostureKey binds a verdict to the merchant's PSP, the account it declares
// (acct_...) and its secret key: a change of any is a new key, checked anew.
// A live key arms on Live, a test key on Simulated.
func PostureKey(merchantID, pspID uuid.UUID, declared, secretKey string) providerposture.Key {
	key := providerposture.Key{Rail: "stripe", MerchantID: merchantID, PSPID: pspID, AccountID: declared, Endpoint: APIBase, Credential: providerposture.Fingerprint(secretKey)}
	if liveSecretKey(secretKey) {
		key.Expect = providerposture.Live
	}
	return key
}

// PostureCheck proves a key at the fixed Stripe API root: GET /v1/account
// must name the declared account (another is Mismatched). A live key's mode
// is its prefix; a test key also reads GET /v1/balance, whose livemode must be
// false. A key Stripe refuses (401), or one lacking the permission a read
// needs (403), is Refused with Stripe's answer, which names that permission.
func PostureCheck(transport http.RoundTripper, secretKey, declared string) providerposture.Check {
	return postureCheck(transport, secretKey, declared, false)
}

// RawCardPostureCheck is PostureCheck plus a non-charging raw-card API access
// probe (POST /v1/tokens with card[number]=0), required when a Stripe PSP
// declares a neutral card vault.
func RawCardPostureCheck(transport http.RoundTripper, secretKey, declared string) providerposture.Check {
	return postureCheck(transport, secretKey, declared, true)
}

func postureCheck(transport http.RoundTripper, secretKey, declared string, rawCard bool) providerposture.Check {
	return func(ctx context.Context) (providerposture.Verdict, error) {
		live := liveSecretKey(secretKey)
		switch {
		case !live && !strings.HasPrefix(secretKey, "sk_test_") && !strings.HasPrefix(secretKey, "rk_test_"):
			return providerposture.Refused, errors.New("stripe key has no live or test-mode prefix")
		case declared == "":
			return providerposture.Refused, errors.New("stripe PSP declares no account to prove its key against")
		}
		client := &http.Client{Transport: transport, Timeout: DefaultTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		read := func(path string, target any) (providerposture.Verdict, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, APIBase+path, nil)
			if err != nil {
				return providerposture.Unknown, err
			}
			req.Header.Set("Authorization", "Bearer "+secretKey)
			req.Header.Set(VersionHeader, APIVersion)
			resp, err := client.Do(req)
			if err != nil {
				return providerposture.Unknown, fmt.Errorf("stripe posture read %s: %w", path, err)
			}
			defer resp.Body.Close()
			switch {
			case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
				return providerposture.Refused, fmt.Errorf("stripe refused GET %s (%d): %s", path, resp.StatusCode, refusalReason(resp.Body))
			case resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusTooManyRequests:
				return providerposture.Refused, fmt.Errorf("stripe posture read %s refused (%d): %s", path, resp.StatusCode, refusalReason(resp.Body))
			case resp.StatusCode != http.StatusOK:
				return providerposture.Unknown, fmt.Errorf("stripe posture read %s: http %d", path, resp.StatusCode)
			}
			if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(target); err != nil {
				return providerposture.Unknown, fmt.Errorf("stripe posture read %s: %w", path, err)
			}
			return providerposture.Unknown, nil
		}
		var account struct {
			ID     string `json:"id"`
			Object string `json:"object"`
		}
		if verdict, err := read("/v1/account", &account); err != nil {
			return verdict, err
		}
		if account.Object != "account" || account.ID != declared {
			return providerposture.Mismatched, errors.New("stripe key belongs to a different account than declared")
		}
		if !live {
			var balance struct {
				Object   string `json:"object"`
				Livemode *bool  `json:"livemode"`
			}
			if verdict, err := read("/v1/balance", &balance); err != nil {
				return verdict, err
			}
			if balance.Object != "balance" || balance.Livemode == nil {
				return providerposture.Unknown, errors.New("stripe livemode read: unexpected response")
			}
			if *balance.Livemode {
				return providerposture.Live, errors.New("stripe account reports livemode=true for a test key")
			}
		}
		if rawCard {
			if err := ProbeRawCardAccess(ctx, transport, secretKey); err != nil {
				var probe *rails.ProbeError
				if errors.As(err, &probe) && probe.Rejected {
					return providerposture.Refused, probe.Err
				}
				return providerposture.Unknown, err
			}
		}
		if live {
			return providerposture.Live, nil
		}
		return providerposture.Simulated, nil
	}
}

// IsRawCardDataRefusal reports whether a Stripe HTTP error response indicates
// that the Stripe account does not have raw card data API access enabled.
func IsRawCardDataRefusal(statusCode int, code, message string) bool {
	if statusCode != http.StatusBadRequest && statusCode != http.StatusForbidden {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(code), "raw_card_data_not_enabled") {
		return true
	}
	lower := strings.ToLower(message)
	return strings.Contains(lower, "sending credit card numbers directly to the stripe api") ||
		strings.Contains(lower, "raw card data")
}

// ProbeRawCardAccess checks whether the Stripe account accepts raw card fields
// on API requests by posting an intentionally invalid, non-PAN value
// (card[number]=0) to POST /v1/tokens. It creates no object and moves no money:
//   - Accounts without raw card data access refuse immediately (400/403) before
//     validating the card number, returning rails.ErrRawCardDataNotEnabled.
//   - Accounts with raw card data access pass the gate and reject "0" as an
//     invalid card number (402 card_error), returning nil.
func ProbeRawCardAccess(ctx context.Context, transport http.RoundTripper, secretKey string) error {
	secretKey = strings.TrimSpace(secretKey)
	if secretKey == "" {
		return rails.CredentialsRejected(errors.New("stripe secret key is required"))
	}
	client := &http.Client{
		Transport:     transport,
		Timeout:       DefaultTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, APIBase+"/v1/tokens", strings.NewReader("card%5Bnumber%5D=0"))
	if err != nil {
		return rails.ProbeUnavailable(fmt.Errorf("build stripe raw-card probe: %w", err))
	}
	req.Header.Set("Authorization", "Bearer "+secretKey)
	req.Header.Set(VersionHeader, APIVersion)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return rails.ProbeUnavailable(fmt.Errorf("stripe raw-card probe unavailable: %w", err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return rails.ProbeUnavailable(fmt.Errorf("read stripe raw-card probe response: %w", err))
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPaymentRequired {
		return nil
	}
	var envelope struct {
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &envelope)
	reason := keyText.ReplaceAllString(strings.TrimSpace(envelope.Error.Message), "[key]")
	if len(reason) > 300 {
		reason = reason[:300]
	}
	if IsRawCardDataRefusal(resp.StatusCode, envelope.Error.Code, envelope.Error.Message) {
		if reason == "" {
			return rails.CredentialsRejected(rails.ErrRawCardDataNotEnabled)
		}
		return rails.CredentialsRejected(fmt.Errorf("%w: %s", rails.ErrRawCardDataNotEnabled, reason))
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return rails.CredentialsRejected(fmt.Errorf("stripe refused raw-card probe (%d): %s", resp.StatusCode, reason))
	}
	if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return rails.ProbeUnavailable(fmt.Errorf("stripe raw-card probe failed (%d)", resp.StatusCode))
	}
	if envelope.Error.Type == "card_error" {
		return nil
	}
	return rails.CredentialsRejected(fmt.Errorf("stripe raw-card probe refused (%d): %s", resp.StatusCode, reason))
}

// keyText is a Stripe key as a refusal may quote it.
var keyText = regexp.MustCompile(`\b[a-z]{2,4}_(live|test)_[0-9A-Za-z*]+`)

// refusalReason is Stripe's message for a refused read, which names the
// permission a restricted key lacks, with any key it quotes removed.
func refusalReason(body io.Reader) string {
	var answer struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.NewDecoder(io.LimitReader(body, 64<<10)).Decode(&answer) != nil || strings.TrimSpace(answer.Error.Message) == "" {
		return "no reason given"
	}
	reason := keyText.ReplaceAllString(strings.TrimSpace(answer.Error.Message), "[key]")
	if len(reason) > 300 {
		reason = reason[:300]
	}
	return reason
}

// RegisterPosture makes a PSP's key its declaration's registration when its
// merchant's configuration loads (merchants.RegisterStripePosture), and
// checks it unless its verdict stands: a write with the key waits for that
// first check (requirePosture).
func (f *Factory) RegisterPosture(declaration string, merchantID, pspID uuid.UUID, declared, secretKey string) {
	providerposture.Process().Register(declaration, PostureKey(merchantID, pspID, declared, secretKey), f.PostureCheckFor(secretKey, declared))
}

// RegisterRawCardPosture registers a Stripe PSP that declares a neutral card
// vault, requiring raw card data API access in addition to account and mode
// verification.
func (f *Factory) RegisterRawCardPosture(declaration string, merchantID, pspID uuid.UUID, declared, secretKey string) {
	providerposture.Process().Register(declaration, PostureKey(merchantID, pspID, declared, secretKey), f.RawCardPostureCheckFor(secretKey, declared))
}

// DropPosture drops a declaration's registration: its document is gone or
// holds no key.
func (f *Factory) DropPosture(declaration string) {
	providerposture.Process().Unregister(declaration)
}

// VerifyPosture verifies a PSP's key now and records the verdict for the
// transport gate: the key's mode, and that it belongs to the declared account.
func (f *Factory) VerifyPosture(ctx context.Context, merchantID, pspID uuid.UUID, declared, secretKey string) providerposture.Status {
	return providerposture.Process().Verify(ctx, PostureKey(merchantID, pspID, declared, secretKey), f.PostureCheckFor(secretKey, declared))
}

// VerifyRawCardPosture verifies a Stripe PSP declaring a neutral card vault
// now, including raw card data API access.
func (f *Factory) VerifyRawCardPosture(ctx context.Context, merchantID, pspID uuid.UUID, declared, secretKey string) providerposture.Status {
	return providerposture.Process().Verify(ctx, PostureKey(merchantID, pspID, declared, secretKey), f.RawCardPostureCheckFor(secretKey, declared))
}

// PostureCheckFor returns the check of a declared account's key.
func (f *Factory) PostureCheckFor(secretKey, declared string) providerposture.Check {
	return f.postureCheckFor(secretKey, declared, false)
}

// RawCardPostureCheckFor returns the posture check for a Stripe PSP declaring
// a neutral card vault (including the raw-card API probe).
func (f *Factory) RawCardPostureCheckFor(secretKey, declared string) providerposture.Check {
	return f.postureCheckFor(secretKey, declared, true)
}

func (f *Factory) postureCheckFor(secretKey, declared string, rawCard bool) providerposture.Check {
	switch {
	case f != nil && f.wired:
		return postureCheck(f.base, secretKey, declared, rawCard)
	case f != nil && f.base != nil:
		return func(ctx context.Context) (providerposture.Verdict, error) {
			if liveSecretKey(secretKey) {
				// An injected transport is a fake provider: it moves no money.
				return providerposture.Simulated, errors.New("stripe live key with an injected transport")
			}
			if rawCard {
				if err := ProbeRawCardAccess(ctx, f.base, secretKey); err != nil {
					var probe *rails.ProbeError
					if errors.As(err, &probe) && probe.Rejected {
						return providerposture.Refused, probe.Err
					}
					return providerposture.Unknown, err
				}
			}
			return providerposture.Simulated, nil
		}
	}
	return postureCheck(http.DefaultTransport, secretKey, declared, rawCard)
}

// ProbeRawCardAccess probes whether the Stripe account behind secretKey accepts
// raw card data requests, using this factory's configured transport.
func (f *Factory) ProbeRawCardAccess(ctx context.Context, secretKey string) error {
	var tr http.RoundTripper = http.DefaultTransport
	if f != nil && f.base != nil {
		tr = f.base
	}
	return ProbeRawCardAccess(ctx, tr, secretKey)
}

// RequireRawCardArmed enforces merchant readonly posture and provider posture
// before forwarding a raw-card request to Stripe through an external
// DetokenizingTransport (which bypasses guardTransport.RoundTrip).
func (f *Factory) RequireRawCardArmed(ctx context.Context, secretKey string) error {
	if f == nil || f.postures == nil {
		return ErrProviderReadOnly
	}
	mid, ok := merchant.FromContext(ctx)
	if !ok || mid.UUID() == uuid.Nil {
		return fmt.Errorf("%w: the request names no merchant", ErrProviderReadOnly)
	}
	if p := f.postures.Posture(ctx, mid.UUID()); p.ReadOnly() {
		return fmt.Errorf("%w: %s", ErrProviderReadOnly, p.Reason)
	}
	fixture := f.base != nil && !f.wired
	if fixture {
		if liveSecretKey(secretKey) {
			return fmt.Errorf("%w: stripe live key to a fake provider", providerposture.ErrDisarmed)
		}
		return nil
	}
	return providerposture.Process().RequireCredential(ctx, "stripe", APIBase, providerposture.Fingerprint(secretKey), mid.UUID())
}

// PaceForward enforces Stripe's per-account live write pacer for requests
// forwarded to Stripe through a neutral custodian proxy.
func (f *Factory) PaceForward(ctx context.Context, secretKey string) (func(statusCode int), error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, APIBase+"/v1/payment_intents", nil)
	if err != nil {
		return func(int) {}, err
	}
	req.Header.Set("Authorization", "Bearer "+secretKey)
	pace := pacerForRequest(req)
	release, err := pace.admit(ctx, true, false, DefaultTimeout)
	if err != nil {
		return func(int) {}, err
	}
	return func(statusCode int) {
		defer release()
		if statusCode == http.StatusTooManyRequests {
			pace.limited(ctx, nil)
		} else if statusCode > 0 {
			pace.answered()
		}
	}, nil
}

// WriteDisarmed is the refusal a write with secretKey for ctx's merchant would
// meet at the transport, from what is known without asking Stripe: a live key
// to a fake provider, a key no loaded PSP of the merchant declares, or one
// whose every declaration's recorded verdict refuses writes. A key still
// being checked is not refused here; its write's gate waits for it.
func (f *Factory) WriteDisarmed(ctx context.Context, secretKey string) error {
	fixture := f != nil && f.base != nil && !f.wired
	switch {
	case fixture && liveSecretKey(secretKey):
		return fmt.Errorf("%w: stripe live key to a fake provider", providerposture.ErrDisarmed)
	case fixture:
		return nil
	}
	mid, _ := merchant.FromContext(ctx)
	return providerposture.Process().CredentialRefusal("stripe", APIBase, providerposture.Fingerprint(secretKey), mid.UUID())
}

// requirePosture gates a mutation on its key's verdict, from the check a PSP
// of the request's merchant registered when its configuration loaded
// (RegisterPosture): a live key's account, a test key's account and test
// mode. A key no loaded PSP of the merchant declares is refused at once
// (ErrPending, an ErrDisarmed that parks an intent); one whose first check is
// running waits for it. A write for a connected account (Stripe-Account) is
// never proven. A live key never reaches a fake provider (an injected
// transport or a literal loopback IP); a test key's mutation there is a
// fixture's.
func (t *guardTransport) requirePosture(req *http.Request) error {
	secretKey := requestSecret(req)
	switch {
	case t.fixture || loopbackDestination(req):
		if liveSecretKey(secretKey) {
			return fmt.Errorf("%w: stripe live key to a fake provider", providerposture.ErrDisarmed)
		}
		return nil
	case req.Header.Get("Stripe-Account") != "":
		return fmt.Errorf("%w: stripe writes for a connected account are not proven", providerposture.ErrDisarmed)
	}
	return providerposture.Process().RequireCredential(req.Context(), "stripe", req.URL.Scheme+"://"+req.URL.Host, providerposture.Fingerprint(secretKey), requestMerchant(req))
}

// gated reports a mutation the posture gate holds: not to a fake provider.
func (t *guardTransport) gated(req *http.Request) bool {
	return req.Method != http.MethodGet && req.Method != http.MethodHead && !t.fixture && !loopbackDestination(req)
}

// refused turns Stripe's 401 to a gated write into the refusal of its key:
// Stripe did nothing, and the key's writes stop until a re-check or a new key
// arms it. Any other answer is the caller's.
func refused(req *http.Request, resp *http.Response) error {
	if resp.StatusCode != http.StatusUnauthorized {
		return nil
	}
	why := fmt.Errorf("stripe refused the key (401): %s", refusalReason(resp.Body))
	_ = resp.Body.Close()
	providerposture.Process().RefuseCredential("stripe", req.URL.Scheme+"://"+req.URL.Host, providerposture.Fingerprint(requestSecret(req)), requestMerchant(req), why)
	return fmt.Errorf("%w: %w", providerposture.ErrDisarmed, why)
}

// requestMerchant is the merchant a request acts for, uuid.Nil when unnamed.
func requestMerchant(req *http.Request) uuid.UUID {
	mid, _ := merchant.FromContext(req.Context())
	return mid.UUID()
}

// loopbackDestination reports a request to a literal loopback IP: a fixture.
func loopbackDestination(req *http.Request) bool {
	ip := net.ParseIP(req.URL.Hostname())
	return ip != nil && ip.IsLoopback()
}

func requestSecret(req *http.Request) string {
	if user, _, ok := req.BasicAuth(); ok {
		return user
	}
	return strings.TrimSpace(strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "))
}

// liveSecretKey reports a live-mode Stripe secret or restricted key.
func liveSecretKey(secretKey string) bool {
	return strings.HasPrefix(secretKey, "sk_live_") || strings.HasPrefix(secretKey, "rk_live_")
}
