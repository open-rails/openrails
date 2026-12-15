package nmi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/booktag"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/retry"
)

const (
	DefaultDirectPostURL = "https://secure.networkmerchants.com/api/transact.php"
	DefaultQueryAPIURL   = "https://secure.nmi.com/api/query.php"
	// GatewayDirectPostURL is the regular gateway's secure.nmi.com alias.
	GatewayDirectPostURL = "https://secure.nmi.com/api/transact.php"
	SandboxDirectPostURL = "https://sandbox.nmi.com/api/transact.php"
	SandboxQueryAPIURL   = "https://sandbox.nmi.com/api/query.php"
)

type NMIClient struct {
	accountSecurityKey string
	accountMerchantID  uuid.UUID
	accountPSPID       uuid.UUID
	providerName       string
	SecurityKey        string
	WebhookSecret      string
	// DirectPostURL is the classic transact endpoint: sales, validates,
	// recurring ops and server card vaulting. Other mutations are v5 JSON.
	DirectPostURL string
	// QueryURL is the classic Query API: v5 has no payments search and v4's
	// report endpoint is partner-key-only.
	QueryURL  string
	V5BaseURL string
	// Environment is the PSP's declared environment: live and test use the
	// regular gateway, sandbox sandbox.nmi.com.
	Environment string
	// PostureProofs keeps a live key's proven verdict across restarts.
	PostureProofs PostureProofs
	// ReadOnly blocks every mutation, classic and v5 non-GET, with
	// ErrProviderReadOnly; reads stay available.
	ReadOnly bool
	// LoopbackFixture marks an explicitly declared loopback fake gateway:
	// mutations skip posture verification but only reach literal loopback IPs.
	LoopbackFixture bool
	proxyFixture    bool
	// httpClient is timeout-bounded; http.DefaultClient has no timeout.
	httpClient *http.Client
	Log        *slog.Logger
}

// Per-request deadlines, split by request kind. A mutation that times out is
// an unknown outcome the caller must verify, so its bound is generous: a card
// authorization can take double-digit seconds. A single-object v5 read that
// times out is retried quickly to free the worker slot. Paginated v5 bulk list
// reads and Query API XML reports can take tens of seconds on large live
// accounts, so both get 60s bounds. The http.Client backstop sits strictly
// above the longest per-request deadline so context.WithTimeout always wins
// with context.DeadlineExceeded. A shorter or canceled caller ctx always wins.
const (
	nmiMutationTimeout       = 25 * time.Second
	nmiReadTimeout           = 10 * time.Second
	nmiBulkListTimeout       = 60 * time.Second
	nmiQueryTimeout          = 60 * time.Second
	nmiClientBackstopTimeout = 75 * time.Second
)

// The most a response may hold: a Direct Post answer is a short form, a
// Query API page a thousand transactions, a v5 answer one object or page.
const (
	maxDirectResponse = 1 << 20
	maxQueryResponse  = 64 << 20
	maxV5Response     = 32 << 20
)

// ErrResponseTooLarge reports that an NMI HTTP response exceeded its safety
// byte bound.
var ErrResponseTooLarge = errors.New("response exceeds size limit")

// readBounded reads r whole, refusing more than limit bytes.
func readBounded(r io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err == nil && int64(len(raw)) > limit {
		err = fmt.Errorf("%w (%d bytes)", ErrResponseTooLarge, limit)
	}
	return raw, err
}

type CustomerVaultError struct {
	Message        string
	ResponseCode   int
	LocalizationID string
	Detail         string
	RawResponse    string
	// AVSResponse and CVVResponse are the gateway's address/security-code
	// verification results (classic avsresponse/cvvresponse).
	AVSResponse string
	CVVResponse string
	// TransactionID is the gateway's id for the refused request; NMI returns
	// one for declines and verifications too.
	TransactionID string
	// ResponseText is the gateway's responsetext.
	ResponseText string
	// CustomerVaultID is a vault the refused sale created anyway.
	CustomerVaultID string
}

// Is aligns uncertain gateway response codes with rails.ErrRequiresVerification.
func (e *CustomerVaultError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == rails.ErrRequiresVerification && UncertainResponseCode(e.ResponseCode)
}

// As converts CustomerVaultError into a Layer-0 *rails.CardRefusal so core
// packages can inspect structured decline facts without importing nmi.
func (e *CustomerVaultError) As(target any) bool {
	if e == nil {
		return false
	}
	dst, ok := target.(**rails.CardRefusal)
	if !ok {
		return false
	}
	*dst = &rails.CardRefusal{
		Rail:            "nmi",
		ResponseCode:    e.ResponseCode,
		Code:            FailureCode(e),
		Message:         e.Error(),
		RawResponse:     e.RawResponse,
		TransactionID:   e.TransactionID,
		CustomerVaultID: e.CustomerVaultID,
		AVS:             e.AVSResponse,
		CVV:             e.CVVResponse,
		ResponseText:    e.ResponseText,
		HardDecline:     IsHardDecline(e.ResponseCode),
		SaleRefusal:     IsSaleRefusalCode(e.ResponseCode),
	}
	return true
}

func (e *CustomerVaultError) Error() string {
	extras := []string{}
	if e.Detail != "" {
		extras = append(extras, e.Detail)
	}
	if e.ResponseCode != 0 {
		extras = append(extras, fmt.Sprintf("code: %d", e.ResponseCode))
	}
	if e.LocalizationID != "" {
		extras = append(extras, fmt.Sprintf("localization_id: %s", e.LocalizationID))
	}
	if len(extras) == 0 {
		return e.Message
	}
	return fmt.Sprintf("%s (%s)", e.Message, strings.Join(extras, ", "))
}

// NewTransport returns an HTTP transport tuned for NMI's endpoints. Callers
// that construct short-lived NMIClients (such as NMIFactory) should allocate
// one transport and share it via UseTransport so TCP/TLS/HTTP2 connections
// pool cleanly instead of leaking idle transports per call.
func NewTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          20,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

var defaultTransport = NewTransport()

// DefaultTransport returns the package-level shared NMI HTTP transport.
func DefaultTransport() *http.Transport { return defaultTransport }

// newClient builds an unbound client. Callers outside this package use
// NewAccountClient: an NMI client never exists without the merchant, PSP,
// account and environment its credential belongs to.
func newClient(logger *slog.Logger, provider string, cfg *billing.NMIPSP) (*NMIClient, error) {
	if cfg == nil {
		return nil, errors.New("nmi provider configuration is required")
	}

	// No warning for a missing webhook secret: clients also serve catalog ops
	// and credential probes. Webhook verification fails loudly without one.
	webhookSecret := strings.TrimSpace(cfg.WebhookSigningSecret)
	securityKey := strings.TrimSpace(cfg.SecurityKey)
	if securityKey == "" {
		return nil, fmt.Errorf("nmi provider '%s' security key is required", provider)
	}

	directPostURL := DefaultDirectPostURL
	queryURL := DefaultQueryAPIURL
	v5BaseURL := DefaultV5BaseURL
	switch cfg.Environment {
	case billing.EnvironmentLive, billing.EnvironmentTest:
	case billing.EnvironmentSandbox:
		directPostURL = SandboxDirectPostURL
		queryURL = SandboxQueryAPIURL
		v5BaseURL = SandboxV5BaseURL
	default:
		return nil, fmt.Errorf("nmi provider '%s' environment %q must be live, test or sandbox", provider, cfg.Environment)
	}

	logger.Debug("NMI endpoint selection", "provider", provider, "environment", cfg.Environment, "v5", v5BaseURL, "direct_post", directPostURL, "query", queryURL)

	return &NMIClient{
		providerName:  provider,
		SecurityKey:   securityKey,
		WebhookSecret: webhookSecret,
		DirectPostURL: directPostURL,
		QueryURL:      queryURL,
		V5BaseURL:     v5BaseURL,
		Environment:   string(cfg.Environment),
		httpClient: &http.Client{
			// Backstop strictly above the longest per-request context deadline
			// (nmiMutationTimeout / nmiReadTimeout / nmiBulkListTimeout / nmiQueryTimeout)
			// so context.WithTimeout always fires cleanly with context.DeadlineExceeded.
			Timeout:       nmiClientBackstopTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport:     defaultTransport,
		},
		Log: logger,
	}, nil
}

// client returns the configured timeout-bounded HTTP client, falling back to a
// sane default if a client was constructed without newClient.
func (c *NMIClient) client() *http.Client {
	if c.httpClient != nil {
		return c.httpClient
	}
	return &http.Client{Timeout: nmiClientBackstopTimeout, Transport: defaultTransport}
}

// newRequest builds every outbound NMI request (direct, query and v5): it
// carries the caller's ctx under bound. The noctx linter forbids any other
// constructor.
//
// The caller must defer cancel until the body is fully read; canceling
// earlier aborts the read.
func (c *NMIClient) newRequest(ctx context.Context, method, url string, body io.Reader, bound time.Duration) (*http.Request, context.CancelFunc, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rctx, cancel := context.WithTimeout(ctx, bound)
	req, err := http.NewRequestWithContext(rctx, method, url, body)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return req, cancel, nil
}

func (c *NMIClient) isConfigured() bool {
	return c.SecurityKey != ""
}

func (c *NMIClient) checkConfiguration() error {
	if !c.isConfigured() {
		return fmt.Errorf("nmi provider '%s' payment processing is not configured - this feature is disabled in development mode", c.providerName)
	}
	return nil
}

func newSaleError(rawResponse string, output url.Values, sale bool) error {
	message := "sale failed"

	responseCode := parseNMIResponseCode(output)

	rejection := &CustomerVaultError{
		Message:         message,
		ResponseCode:    responseCode,
		LocalizationID:  decline.NMILocalizationID(responseCode),
		Detail:          decline.NMIMessage(responseCode),
		RawResponse:     rawResponse,
		AVSResponse:     strings.TrimSpace(output.Get("avsresponse")),
		CVVResponse:     strings.TrimSpace(output.Get("cvvresponse")),
		TransactionID:   strings.TrimSpace(output.Get("transactionid")),
		ResponseText:    strings.TrimSpace(output.Get("responsetext")),
		CustomerVaultID: strings.TrimSpace(output.Get("customer_vault_id")),
	}
	if rateLimitedAnswer(output) {
		return errors.Join(ErrNotDispatched, ErrRateLimited)
	}
	if strings.TrimSpace(output.Get("response")) != "2" {
		unknown := ambiguous(fmt.Errorf("NMI outcome requires verification (response code %d)", responseCode))
		if strings.TrimSpace(output.Get("response")) == "3" && duplicateRefusal(responseCode, output.Get("responsetext")) {
			return errors.Join(ErrDuplicateTransaction, unknown)
		}
		if sale && strings.TrimSpace(output.Get("response")) == "3" && IsSaleRefusalCode(responseCode) {
			return errors.Join(ErrSaleRefused, ambiguous(rejection))
		}
		if sale && unverifiedProcessorResponse(responseCode) {
			return ambiguous(&rails.UnverifiedNMISaleResponse{Code: responseCode})
		}
		return unknown
	}
	return rejection
}

func unverifiedProcessorResponse(code int) bool {
	return code == 400 || code == 420
}

// ErrDuplicateTransaction marks NMI's duplicate-check refusal (response=3,
// code 300, "Duplicate transaction"): this request was rejected unprocessed.
// Only a caller holding a unique durable order may treat it as not executed;
// it is also ambiguous, so others verify.
var ErrDuplicateTransaction = rails.Sentinel("nmi: gateway refused a duplicate transaction without processing it", rails.ErrDuplicateTransaction)

// ErrSaleRefused marks a gateway refusal that did not process the sale.
// Checkout may release its unique order; other callers still verify.
var ErrSaleRefused = rails.Sentinel("nmi: gateway refused the sale without processing it", rails.ErrSaleRefused)

// IsSaleRefusalCode reports a gateway refusal that did not process the sale.
func IsSaleRefusalCode(code int) bool {
	switch code {
	case 300, 410, 411, 440, 441, 460, 461:
		return true
	default:
		return false
	}
}

func duplicateRefusal(responseCode int, responseText string) bool {
	return responseCode == 300 && strings.HasPrefix(strings.ToLower(strings.TrimSpace(responseText)), "duplicate transaction")
}

func parseNMIResponseCode(output url.Values) int {
	codeStr := strings.TrimSpace(output.Get("response_code"))
	if codeStr == "2" {
		codeStr = "200"
	}

	code, _ := strconv.Atoi(codeStr)
	if code == 0 && strings.TrimSpace(output.Get("response")) == "2" {
		return 200
	}
	return code
}

// parseDirectResponse validates the single, coherent facts in a classic NMI
// mutation reply. Repeated facts (even equal values) cannot qualify an outcome.
// Callers retaining raw refusal proof must use this same guard when reparsing it.
func parseDirectResponse(response string) (url.Values, error) {
	output, err := url.ParseQuery(response)
	if err != nil {
		return nil, ambiguous(fmt.Errorf("invalid direct response encoding"))
	}
	for _, values := range output {
		if len(values) != 1 {
			return nil, ambiguous(fmt.Errorf("direct response contains repeated fields"))
		}
	}
	result := strings.TrimSpace(output.Get("response"))
	// Some classic plan-management replies omit the processor code. An absent
	// code does not contradict approval; financial callers still require a receipt.
	if result == "1" && len(output["response_code"]) == 0 {
		return output, nil
	}
	code, err := strconv.Atoi(strings.TrimSpace(output.Get("response_code")))
	if err != nil {
		return nil, ambiguous(fmt.Errorf("direct response contains no valid processor code"))
	}
	switch result {
	case "1":
		if code == 100 {
			return output, nil
		}
	case "2":
		if code >= 200 && code < 300 {
			return output, nil
		}
	case "3":
		if code >= 300 && code < 500 {
			return output, nil
		}
	}
	return nil, ambiguous(fmt.Errorf("direct response contains contradictory outcome facts"))
}

func isDirectResponseApproved(output url.Values) bool {
	return strings.TrimSpace(output.Get("response")) == "1"
}

func responseText(output url.Values, fallback string) string {
	if text := strings.TrimSpace(output.Get("responsetext")); text != "" {
		return text
	}
	if text := strings.TrimSpace(output.Get("response_message")); text != "" {
		return text
	}
	return fallback
}

func (c *NMIClient) sendDirectRequest(ctx context.Context, data url.Values) (string, error) {
	return c.sendDirectBody(ctx, strings.TrimSpace(data.Get("type")), []byte(data.Encode()))
}

// sendDirectBody posts an already-encoded form. requestType only labels logs.
// A rate-limit answer (code 301 or HTTP 429) is ErrNotDispatched with
// ErrRateLimited: NMI processed nothing.
func (c *NMIClient) sendDirectBody(ctx context.Context, requestType string, body []byte) (_ string, err error) {
	if c.ReadOnly {
		c.Log.DebugContext(ctx, "NMI direct request blocked: provider is read-only (readonly write posture)", "provider", c.providerName, "request_type", requestType)
		return "", errors.Join(ErrNotDispatched, ErrProviderReadOnly)
	}

	tagged := c.tagged(ctx, requestType, body)
	if cap(tagged) != cap(body) {
		// The tag moved the body to a new array; the caller wipes only its own.
		defer clear(tagged[:cap(tagged)])
	}
	body = tagged
	// Local validation and arming precede pacing; pacing precedes the
	// request's own deadline.
	if err := c.requireArmed(ctx, c.DirectPostURL); err != nil {
		return "", errors.Join(ErrNotDispatched, err)
	}
	pace := c.pacer()
	release, err := pace.admit(ctx, true)
	if err != nil {
		return "", errors.Join(ErrNotDispatched, err)
	}
	defer release()
	req, cancel, err := c.newRequest(ctx, http.MethodPost, c.DirectPostURL, bytes.NewReader(body), nmiMutationTimeout)
	if err != nil {
		return "", errors.Join(ErrNotDispatched, fmt.Errorf("build direct request: %w", err))
	}
	defer cancel()
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := req.Context().Err(); err != nil {
		return "", errors.Join(ErrNotDispatched, err)
	}
	var connected atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	resp, err := c.client().Do(req)
	if err != nil {
		if !connected.Load() {
			return "", errors.Join(ErrNotDispatched, fmt.Errorf("failed to connect: %w", err))
		}
		c.Log.WarnContext(ctx, "NMI direct request failed", logx.Err(err), "provider", c.providerName, "request_type", requestType)
		return "", ambiguous(fmt.Errorf("failed to send request: %w", err))
	}
	defer func() {
		cerr := resp.Body.Close()
		if err == nil {
			err = cerr
		}
	}()

	if resp.StatusCode == http.StatusTooManyRequests {
		return "", c.rateLimited(ctx, pace, resp.Header, "direct", requestType)
	}
	if resp.StatusCode != http.StatusOK {
		c.Log.WarnContext(ctx, "NMI direct request returned non-200 status", "provider", c.providerName, "request_type", requestType, "status_code", resp.StatusCode)
		return "", ambiguous(fmt.Errorf("unexpected status code: %d", resp.StatusCode))
	}

	answer, err := readBounded(resp.Body, maxDirectResponse)
	if err != nil {
		return "", ambiguous(fmt.Errorf("failed to read response: %w", err))
	}
	if output, perr := url.ParseQuery(string(answer)); perr == nil && rateLimitedAnswer(output) {
		return "", c.rateLimited(ctx, pace, resp.Header, "direct", requestType)
	}
	pace.answered()
	return string(answer), nil
}

// rateLimited backs the account off after NMI's rate-limit answer: nothing
// was processed.
func (c *NMIClient) rateLimited(ctx context.Context, pace *pacer, header http.Header, api, request string) error {
	wait := pace.limited(ctx, header)
	c.noteBackoff(ctx, pace, "api", api, "request", request, "backoff", wait)
	return errors.Join(ErrNotDispatched, fmt.Errorf("%w: backing off %s", ErrRateLimited, wait))
}

// createsObject: the request types that make a transaction or vault.
var createsObject = map[string]bool{"sale": true, "auth": true, "credit": true, "validate": true, "offline": true,
	"refund": true, "add_customer": true}

// tagged appends the book id to a request that creates an object. The result
// may share body's array, which a caller holding a card wipes whole; one that
// had to grow is sendDirectBody's to wipe.
func (c *NMIClient) tagged(ctx context.Context, requestType string, body []byte) []byte {
	if !createsObject[requestType] || bytes.Contains(body, []byte(booktag.NMIField+"=")) {
		return body
	}
	id := booktag.For(c.accountMerchantID).ID(ctx)
	if id == "" {
		return body
	}
	return append(body, "&"+booktag.NMIField+"="+url.QueryEscape(id)...)
}

// TagBook sets the book id on a sale or validate form a card custodian's
// proxy sends to NMI as this account, as tagged does on a direct one.
func (c *NMIClient) TagBook(ctx context.Context, form url.Values) {
	if c == nil {
		return
	}
	if id := booktag.For(c.accountMerchantID).ID(ctx); id != "" {
		form.Set(booktag.NMIField, id)
	}
}

// sendQueryRequest posts to the Query API: a POST on the wire but a read, so
// it takes the query bound and its failures are never ambiguous. A read NMI
// rate-limits is sent again once the account's backoff ends.
func (c *NMIClient) sendQueryRequest(ctx context.Context, data url.Values) (string, error) {
	body, pace := data.Encode(), c.pacer()
	for attempt := 1; ; attempt++ {
		raw, header, err := c.queryOnce(ctx, pace, body)
		if !errors.Is(err, errQueryRateLimited) {
			if err == nil {
				pace.answered()
			}
			return raw, err
		}
		wait := pace.limited(ctx, header)
		c.noteBackoff(ctx, pace, "api", "query", "request", data.Get("report_type"), "backoff", wait, "attempt", attempt)
		if attempt == readAttempts {
			return "", fmt.Errorf("unexpected status code: %d: %w", http.StatusTooManyRequests, ErrRateLimited)
		}
	}
}

var errQueryRateLimited = errors.New("query rate limited")

type queryHTTPStatusError struct {
	Status int
}

func (e *queryHTTPStatusError) Error() string {
	return fmt.Sprintf("unexpected status code: %d", e.Status)
}

func isPermanentPostureRefusal(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrCredentialsRejected) {
		return true
	}
	var qErr *queryHTTPStatusError
	if errors.As(err, &qErr) {
		return qErr.Status >= 400 && qErr.Status < 500 && qErr.Status != http.StatusRequestTimeout && qErr.Status != http.StatusTooManyRequests
	}
	var v5Err *V5Error
	if errors.As(err, &v5Err) {
		return v5Err.Status >= 400 && v5Err.Status < 500 && v5Err.Status != http.StatusRequestTimeout && v5Err.Status != http.StatusTooManyRequests
	}
	return false
}

func (c *NMIClient) queryOnce(ctx context.Context, pace *pacer, body string) (_ string, _ http.Header, err error) {
	release, err := pace.admit(ctx, false)
	if err != nil {
		return "", nil, err
	}
	defer release()
	req, cancel, err := c.newRequest(ctx, http.MethodPost, c.QueryURL, strings.NewReader(body), nmiQueryTimeout)
	if err != nil {
		return "", nil, fmt.Errorf("build query request: %w", err)
	}
	defer cancel()
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.client().Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("failed to send query request: %w", err)
	}
	defer func() {
		cerr := resp.Body.Close()
		if err == nil {
			err = cerr
		}
	}()

	if resp.StatusCode == http.StatusTooManyRequests {
		return "", resp.Header, errQueryRateLimited
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", nil, fmt.Errorf("unexpected status code: %d: %w", resp.StatusCode, ErrCredentialsRejected)
	}
	if retry.IsTransientStatus(resp.StatusCode) {
		return "", nil, fmt.Errorf("unexpected status code: %d: %w", resp.StatusCode, retry.ErrUnavailable)
	}
	if resp.StatusCode != http.StatusOK {
		return "", nil, &queryHTTPStatusError{Status: resp.StatusCode}
	}

	raw, err := readBounded(resp.Body, maxQueryResponse)
	if err != nil {
		return "", nil, fmt.Errorf("failed to read query response: %w", err)
	}
	return string(raw), nil, nil
}

// Live reports whether the client's PSP moves real money.
func (c *NMIClient) Live() bool { return config.LiveEnvironment("nmi", c.Environment) }

// NewAccountClient is the only exported NMI client constructor. It binds the
// credential to its merchant, PSP, account and environment, which is also the
// identity its posture verdict is keyed by.
func NewAccountClient(logger *slog.Logger, merchantID, pspID uuid.UUID, provider string, cfg *billing.NMIPSP) (*NMIClient, error) {
	if merchantID == uuid.Nil || pspID == uuid.Nil {
		return nil, errors.New("provider account identity is required")
	}
	if strings.TrimSpace(provider) == "" || cfg == nil || strings.TrimSpace(cfg.SecurityKey) == "" {
		return nil, errors.New("provider account and security key are required")
	}
	client, err := newClient(logger, provider, cfg)
	if err != nil {
		return nil, err
	}
	client.accountMerchantID = merchantID
	client.accountPSPID = pspID
	client.accountSecurityKey = client.SecurityKey
	return client, nil
}

// UseTransport replaces the wire (test seam or shared factory transport).
// Unlike LoopbackFixture it exempts nothing: posture is still verified through
// the same transport.
func (c *NMIClient) UseTransport(transport http.RoundTripper) {
	if c.httpClient == nil {
		c.httpClient = &http.Client{Timeout: nmiClientBackstopTimeout}
	}
	c.httpClient.Transport = transport
}

// Transport reports the RoundTripper wired onto the client's HTTP client.
func (c *NMIClient) Transport() http.RoundTripper {
	if c == nil || c.httpClient == nil {
		return nil
	}
	return c.httpClient.Transport
}

func (c *NMIClient) AccountIdentity() (uuid.UUID, uuid.UUID) {
	return c.accountMerchantID, c.accountPSPID
}
