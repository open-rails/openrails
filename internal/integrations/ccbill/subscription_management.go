package ccbill

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// DataLink Subscription Management System: per-subscription read
// (viewSubscriptionStatus), merchant-initiated cancel (cancelSubscription) and
// refund (refundTransaction) via POST {BaseURL}/utils/subscriptionManagement.cgi.
// Verified against a live account: responses are <?xml version='1.0'?><results>…</results>;
// cancel success is a bare <results>1</results>. A status read returns leaf
// fields (subscriptionStatus, recurringSubscription, nextBillingDate,
// expirationDate, cancelDate, signupDate, timesRebilled, refundsIssued, …).
// Dates are YYYYMMDD (nextBillingDate) or YYYYMMDDHHMMSS (the others).
//
// refundTransaction, per CCBill's API guide: subscriptionId and an optional
// amount, a decimal in major units ("5.95"); without one it refunds the
// subscription's initial transaction whole, and no refund exceeds it. It takes
// no transaction id, answers 1 on success, and cancels and expires the
// subscription whether the refund is partial or full.

const subscriptionManagementPath = "/utils/subscriptionManagement.cgi"

// SMS actions.
const (
	actionViewSubscriptionStatus = "viewSubscriptionStatus"
	actionCancelSubscription     = "cancelSubscription"
	actionRefundTransaction      = "refundTransaction"
)

// ErrProviderReadOnly is returned by every CCBill mutation in readonly mode,
// before any bytes hit the wire.
var ErrProviderReadOnly = rails.Sentinel("ccbill: provider writes are blocked (readonly write posture)", rails.ErrProviderReadOnly)

// ErrDataLinkAuth identifies explicit HTTP/authentication rejections, of an
// SMS action or a DataLink export. A numeric -7 response is deliberately
// excluded: it also covers internal/database errors.
var ErrDataLinkAuth = errors.New("ccbill datalink: authentication or access rejected")

// ErrDataLinkIndeterminate does not establish whether a mutation executed.
var ErrDataLinkIndeterminate = errors.New("ccbill datalink: indeterminate provider error")

// ErrStatusUnanswered is a status read CCBill answered with a code instead of
// the subscription's record: a definite answer naming nothing, never a state.
var ErrStatusUnanswered = errors.New("ccbill viewSubscriptionStatus: no status record")

// ErrSubscriptionNotFound is CCBill's results="-3" answer to
// viewSubscriptionStatus: the login authenticated and CCBill found no record
// for the given subscription id.
var ErrSubscriptionNotFound = fmt.Errorf("%w: subscription not found", ErrStatusUnanswered)

// ErrSubscriptionWrongAccount is CCBill's results="-4" answer to
// viewSubscriptionStatus: the subscription does not belong to the authenticated
// account or subaccount. Never trips auth lockout.
var ErrSubscriptionWrongAccount = fmt.Errorf("%w: subscription not on this account", ErrStatusUnanswered)

// ErrCancelRejected requires a provider-state read before any retry or completion.
var ErrCancelRejected = errors.New("ccbill datalink: cancelSubscription rejected")

// ErrRefundRejected is one of the refusal codes CCBill's API guide documents
// (refusedCodes); a status read confirms nothing was refunded.
var ErrRefundRejected = errors.New("ccbill datalink: refundTransaction rejected")

// ErrRefundUnsupported: DataLink refunds a subscription, never one of its
// charges, and cancels it, so OpenRails refunds through it only a
// subscription's one charge, whole (see the package doc).
var ErrRefundUnsupported = rails.Sentinel("CCBill refunds a subscription's one charge, whole, and cancels the subscription", rails.ErrRefundUnsupported)

// maxSubscriptionManagementResponseBytes bounds one SMS response (tiny XML).
const maxSubscriptionManagementResponseBytes = 1 << 20

// SubscriptionManagementTimeout bounds one subscriptionManagement.cgi round-trip
// so status reads, cancels, and refunds never inherit DataLinkClient.HTTPClient's
// 15-minute bulk CSV export timeout.
const SubscriptionManagementTimeout = 15 * time.Second

// subscriptionStatusExpiryFields are consulted in order for the paid-through
// date: an active sub carries nextBillingDate (next charge), a dead one
// expirationDate (when access ended).
var subscriptionStatusExpiryFields = []string{"nextBillingDate", "expirationDate"}

// SubscriptionStatusResult is one parsed viewSubscriptionStatus answer.
// RawStatus is the verbatim <subscriptionStatus> value (required — a response
// without it is an error, never a defaulted struct); Fields preserves every
// response leaf verbatim.
type SubscriptionStatusResult struct {
	RawStatus string
	Fields    map[string]string
}

// Rebilling reports whether CCBill will attempt future rebills. "2" and "0"
// are observed in production; "1" comes from the DataLink docs.
//
//	"2" = active, recurring        -> will rebill
//	"1" = active, non-recurring    -> no rebill (canceled-with-runway / one-time)
//	"0" = inactive / expired       -> no rebill
//
// It keys off subscriptionStatus, not recurringSubscription: a dead sub still
// reports recurringSubscription=1. Unrecognized values are an error.
func (r SubscriptionStatusResult) Rebilling() (bool, error) {
	switch strings.TrimSpace(r.RawStatus) {
	case "2":
		return true, nil
	case "1", "0":
		return false, nil
	default:
		return false, fmt.Errorf("ccbill datalink: unrecognized subscriptionStatus %q", r.RawStatus)
	}
}

// Active reports whether the subscription still grants access (statuses "2"
// and "1"). Same provisional vocabulary + unrecognized-is-error as Rebilling.
func (r SubscriptionStatusResult) Active() (bool, error) {
	switch strings.TrimSpace(r.RawStatus) {
	case "2", "1":
		return true, nil
	case "0":
		return false, nil
	default:
		return false, fmt.Errorf("ccbill datalink: unrecognized subscriptionStatus %q", r.RawStatus)
	}
}

// ExpiresAt returns the parsed expiry/paid-through instant when the response
// carried one: YYYYMMDDHHMMSS (expirationDate, signupDate, cancelDate) or
// YYYYMMDD (nextBillingDate), the end of its day when it names only a day,
// as webhook dates read. ok=false when absent or unparseable — never a
// fabricated date.
func (r SubscriptionStatusResult) ExpiresAt() (time.Time, bool) {
	for _, field := range subscriptionStatusExpiryFields {
		parsed, err := ParseTime(r.Fields[field])
		if err != nil {
			continue
		}
		if parsed.Equal(dayStart(parsed)) {
			parsed = DayEnd(parsed)
		}
		return parsed, true
	}
	return time.Time{}, false
}

// The CCBill API guide's status fields: signupDate (YYYYMMDDHHMMSS) and
// cancelDate and expirationDate (YYYYMMDD); chargebacksIssued, refundsIssued,
// voidsIssued and timesRebilled are counts.
const (
	StatusChargebacks = "chargebacksIssued"
	StatusRefunds     = "refundsIssued"
	StatusVoids       = "voidsIssued"
)

// SignedUpAt is when the subscription began (signupDate).
func (r SubscriptionStatusResult) SignedUpAt() (time.Time, bool) {
	t, err := ParseTime(r.Fields["signupDate"])
	return t, err == nil
}

// CanceledOn is the day CCBill recorded the subscription's cancel
// (cancelDate): false when it records none.
func (r SubscriptionStatusResult) CanceledOn() (time.Time, bool) {
	t, err := ParseTime(r.Fields["cancelDate"])
	return dayStart(t), err == nil
}

// ExpiresOn is the day its paid time ends or ended (expirationDate).
func (r SubscriptionStatusResult) ExpiresOn() (time.Time, bool) {
	t, err := ParseTime(r.Fields["expirationDate"])
	return dayStart(t), err == nil
}

// Count is one of the status read's counts; false when absent or no number.
func (r SubscriptionStatusResult) Count(field string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(r.Fields[field]))
	return n, err == nil && n >= 0
}

// StatusRebills is the status read's count of rebills (timesRebilled).
const StatusRebills = "timesRebilled"

// SoleSale is why the subscription is not one untouched sale: rebilled,
// refunded, voided or charged back, or a count missing. Empty when it is: its
// refund returns that sale and nothing else.
func (r SubscriptionStatusResult) SoleSale() string {
	if _, err := r.Active(); err != nil {
		return err.Error()
	}
	for _, field := range []string{StatusRebills, StatusRefunds, StatusVoids, StatusChargebacks} {
		n, ok := r.Count(field)
		switch {
		case !ok:
			return "CCBill's status read carries no " + field
		case n > 0:
			return fmt.Sprintf("CCBill reports %s=%d", field, n)
		}
	}
	return ""
}

// Refunded reports a subscription CCBill refunded and no longer bills: a
// refund issued and its status inactive or canceled. An unrecognized status
// is an error.
func (r SubscriptionStatusResult) Refunded() (bool, error) {
	rebilling, err := r.Rebilling()
	if err != nil {
		return false, err
	}
	n, ok := r.Count(StatusRefunds)
	return ok && n > 0 && !rebilling, nil
}

// CancelResult carries the verbatim provider answer to cancelSubscription.
type CancelResult struct {
	Results string // verbatim results token ("1" on success)
}

// RefundResult carries the verbatim provider answer to refundTransaction.
type RefundResult struct {
	Results string // verbatim results token ("1" on success)
	Amount  string // the amount sent, in major units
}

// ViewSubscriptionStatus reads one subscription's provider state (allowed
// under readonly), trying configured subaccounts on -4. Non-record answers
// classify into ErrDataLinkAuth (-1/-8/-9/-10/-12), ErrDataLinkIndeterminate
// (-7), ErrSubscriptionNotFound (-3, no record found),
// ErrSubscriptionWrongAccount (-4, wrong account or subaccount), or
// ErrStatusUnanswered for other codes.
func (c *DataLinkClient) ViewSubscriptionStatus(ctx context.Context, subscriptionID string) (SubscriptionStatusResult, error) {
	res, _, err := c.ViewSubscriptionStatusWithSubaccount(ctx, subscriptionID, "")
	return res, err
}

// ViewSubscriptionStatusWithSubaccount reads one subscription's provider state
// trying preferredSubacc first (when non-empty), then each remaining configured
// subaccount in order. It advances ONLY on -4 (ErrSubscriptionWrongAccount) and
// stops immediately on any other error (auth refusal, -3, -7, transport). On
// success it returns the status and the winning subaccount so callers can cache
// it.
func (c *DataLinkClient) ViewSubscriptionStatusWithSubaccount(ctx context.Context, subscriptionID, preferredSubacc string) (SubscriptionStatusResult, string, error) {
	subscriptionID = strings.TrimSpace(subscriptionID)
	if subscriptionID == "" {
		return SubscriptionStatusResult{}, "", fmt.Errorf("ccbill datalink: subscription id is required")
	}
	candidates := c.candidateSubaccounts(preferredSubacc)
	var lastWrongSubErr error
	for _, subacc := range candidates {
		res, err := c.viewSubscriptionStatusForSubaccount(ctx, subscriptionID, subacc)
		if err == nil {
			return res, subacc, nil
		}
		if errors.Is(err, ErrSubscriptionWrongAccount) {
			lastWrongSubErr = err
			continue
		}
		return SubscriptionStatusResult{}, "", err
	}
	return SubscriptionStatusResult{}, "", lastWrongSubErr
}

func (c *DataLinkClient) viewSubscriptionStatusForSubaccount(ctx context.Context, subscriptionID, subacc string) (SubscriptionStatusResult, error) {
	body, err := c.postSubscriptionManagementForSubaccount(ctx, actionViewSubscriptionStatus, subscriptionID, subacc)
	if err != nil {
		return SubscriptionStatusResult{}, err
	}
	fields, bare, err := parseSubscriptionManagementBody(body)
	if err != nil {
		return SubscriptionStatusResult{}, fmt.Errorf("ccbill viewSubscriptionStatus: %w", err)
	}
	if bare != "" {
		if err := c.classifyResultsCode(ctx, actionViewSubscriptionStatus, bare); err != nil {
			return SubscriptionStatusResult{}, fmt.Errorf("ccbill viewSubscriptionStatus: %w", err)
		}
		return SubscriptionStatusResult{}, classifyStatusUnanswered(bare, true)
	}
	raw, ok := fields["subscriptionStatus"]
	if !ok || strings.TrimSpace(raw) == "" {
		if code, hasCode := fields["results"]; hasCode {
			if err := c.classifyResultsCode(ctx, actionViewSubscriptionStatus, code); err != nil {
				return SubscriptionStatusResult{}, fmt.Errorf("ccbill viewSubscriptionStatus: %w", err)
			}
			return SubscriptionStatusResult{}, classifyStatusUnanswered(code, false)
		}
		return SubscriptionStatusResult{}, fmt.Errorf("ccbill viewSubscriptionStatus: response is missing subscriptionStatus")
	}
	return SubscriptionStatusResult{RawStatus: strings.TrimSpace(raw), Fields: fields}, nil
}

func classifyStatusUnanswered(code string, bare bool) error {
	clean := strings.TrimSpace(strings.Trim(code, `"`))
	sentinel := ErrStatusUnanswered
	switch clean {
	case "-3":
		sentinel = ErrSubscriptionNotFound
	case "-4":
		sentinel = ErrSubscriptionWrongAccount
	}
	if bare {
		return fmt.Errorf("%w: provider answered bare code %q", sentinel, code)
	}
	return fmt.Errorf("%w: provider answered results=%q", sentinel, code)
}

// CancelSubscription stops future rebills for one subscription using the
// client's first configured subaccount.
func (c *DataLinkClient) CancelSubscription(ctx context.Context, subscriptionID string) (CancelResult, error) {
	return c.CancelSubscriptionForSubaccount(ctx, subscriptionID, "")
}

// CancelSubscriptionForSubaccount stops future rebills for one subscription
// under subacc (access runs through the paid period). Error classes:
//
//	ErrProviderReadOnly         — not attempted (readonly mode)
//	providerposture.ErrDisarmed — not attempted (sandbox posture unproven)
//	ErrDataLinkAuth             — explicit authentication/access rejection
//	ErrCancelRejected           — provider answered a definite non-success (verify)
//	anything else               — the request MAY have executed (verify, never assume)
func (c *DataLinkClient) CancelSubscriptionForSubaccount(ctx context.Context, subscriptionID, subacc string) (CancelResult, error) {
	subscriptionID = strings.TrimSpace(subscriptionID)
	if subscriptionID == "" {
		return CancelResult{}, fmt.Errorf("ccbill datalink: subscription id is required")
	}
	if c.ReadOnly {
		return CancelResult{}, ErrProviderReadOnly
	}
	if err := c.requireArmed(); err != nil {
		return CancelResult{}, err
	}
	subacc = strings.TrimSpace(subacc)
	if subacc == "" {
		subacc = c.probeSubaccount()
	}
	body, err := c.postSubscriptionManagementForSubaccount(ctx, actionCancelSubscription, subscriptionID, subacc)
	if err != nil {
		return CancelResult{}, err
	}
	fields, bare, err := parseSubscriptionManagementBody(body)
	if err != nil {
		// Received bytes we cannot interpret — the cancel may have executed.
		return CancelResult{}, fmt.Errorf("ccbill cancelSubscription: unparseable response: %w", err)
	}
	results := bare
	if results == "" {
		results = strings.TrimSpace(fields["results"])
	}
	if results == "1" {
		return CancelResult{Results: results}, nil
	}
	// Internal/provider and auth errors retain their exact classification and
	// trip the shared auth-lockout circuit breaker on login refusals.
	if err := c.classifyResultsCode(ctx, actionCancelSubscription, results); err != nil {
		return CancelResult{Results: results}, err
	}
	if strings.TrimSpace(strings.Trim(results, `"`)) == "-4" {
		return CancelResult{Results: results}, fmt.Errorf("%w: %w: results=%q", ErrCancelRejected, ErrSubscriptionWrongAccount, results)
	}
	return CancelResult{Results: results}, fmt.Errorf("%w: results=%q", ErrCancelRejected, results)
}

// Writable reports whether a mutation may be sent: ErrProviderReadOnly in
// readonly mode, providerposture.ErrDisarmed for an unproven sandbox.
func (c *DataLinkClient) Writable() error {
	if c.ReadOnly {
		return ErrProviderReadOnly
	}
	return c.requireArmed()
}

// RefundTransaction refunds amount of the subscription's initial transaction
// using the client's first configured subaccount.
func (c *DataLinkClient) RefundTransaction(ctx context.Context, subscriptionID string, amount moneyutil.Cents, currency string) (RefundResult, error) {
	return c.RefundTransactionForSubaccount(ctx, subscriptionID, "", amount, currency)
}

// RefundTransactionForSubaccount refunds amount (rail minor units of currency,
// sent as a decimal in major units) of the subscription's initial transaction
// under subacc, which also cancels and expires it. Error classes:
//
//	ErrProviderReadOnly         — not attempted (readonly mode)
//	providerposture.ErrDisarmed — not attempted (sandbox posture unproven)
//	ErrDataLinkAuth             — explicit authentication/access rejection
//	ErrRefundRejected           — a documented refusal code (verify)
//	anything else               — the refund MAY have executed (verify, never resend)
func (c *DataLinkClient) RefundTransactionForSubaccount(ctx context.Context, subscriptionID, subacc string, amount moneyutil.Cents, currency string) (RefundResult, error) {
	subscriptionID = strings.TrimSpace(subscriptionID)
	if subscriptionID == "" {
		return RefundResult{}, fmt.Errorf("ccbill datalink: subscription id is required")
	}
	wire, err := WireAmount(amount, currency)
	if err != nil {
		return RefundResult{}, err
	}
	if err := c.Writable(); err != nil {
		return RefundResult{}, err
	}
	subacc = strings.TrimSpace(subacc)
	if subacc == "" {
		subacc = c.probeSubaccount()
	}
	form := c.subscriptionManagementForm(actionRefundTransaction, subscriptionID, subacc)
	form.Set("amount", wire)
	body, err := c.postSubscriptionManagementForm(ctx, actionRefundTransaction, form)
	if err != nil {
		return RefundResult{Amount: wire}, err
	}
	fields, bare, err := parseSubscriptionManagementBody(body)
	if err != nil {
		return RefundResult{Amount: wire}, fmt.Errorf("ccbill refundTransaction: unparseable response: %w", err)
	}
	results := bare
	if results == "" {
		results = strings.TrimSpace(fields["results"])
	}
	if results == "1" {
		return RefundResult{Results: results, Amount: wire}, nil
	}
	if err := c.classifyResultsCode(ctx, actionRefundTransaction, results); err != nil {
		return RefundResult{Results: results, Amount: wire}, err
	}
	if strings.TrimSpace(strings.Trim(results, `"`)) == "-4" {
		return RefundResult{Results: results, Amount: wire}, fmt.Errorf("%w: %w: results=%q", ErrRefundRejected, ErrSubscriptionWrongAccount, results)
	}
	if refusedCodes[results] {
		return RefundResult{Results: results, Amount: wire}, fmt.Errorf("%w: results=%q", ErrRefundRejected, results)
	}
	// No code, or one the guide does not document: it may have refunded.
	return RefundResult{Results: results, Amount: wire}, fmt.Errorf("%w: results=%q", ErrDataLinkIndeterminate, results)
}

// refusedCodes are the answers CCBill's API guide documents as a refusal: the
// action failed (0), its login, subscription, account, arguments or action
// were refused (-1 to -6, -8 to -12) or a limit refused it (-15, -16, -23,
// -24). -7 includes internal errors and is not among them.
var refusedCodes = map[string]bool{"0": true, "-1": true, "-2": true, "-3": true, "-4": true, "-5": true, "-6": true,
	"-8": true, "-9": true, "-10": true, "-11": true, "-12": true, "-15": true, "-16": true, "-23": true, "-24": true}

// WireAmount is a refund amount as DataLink takes it: rail minor units of a
// fiat currency as a decimal in major units, two places at least ("10.00",
// "1000.00" yen).
func WireAmount(amount moneyutil.Cents, currency string) (string, error) {
	if amount <= 0 {
		return "", fmt.Errorf("ccbill datalink: refund amount must be positive")
	}
	if err := moneyutil.RequireFiatCurrency(currency); err != nil {
		return "", err
	}
	units, _ := moneyutil.LookupCurrency(currency)
	digits := strconv.FormatInt(int64(amount), 10)
	decimals := units.MinorDecimals
	if len(digits) <= decimals {
		digits = strings.Repeat("0", decimals-len(digits)+1) + digits
	}
	whole, fraction := digits[:len(digits)-decimals], digits[len(digits)-decimals:]
	if len(fraction) < 2 {
		fraction += strings.Repeat("0", 2-len(fraction))
	}
	return whole + "." + fraction, nil
}

// CCBill documents -7 for both input/authentication failures and internal
// database errors. An observed denial cannot make every -7 safe to resend.
// Explicit login/access refusal codes (-1, -8, -9, -10, -12) are classified as
// ErrDataLinkAuth and recorded against the login's shared auth-lockout breaker.
// Action-permission refusals (-9) on mutation actions (cancel/refund) still
// return ErrDataLinkAuth without tripping the login-wide 1-hour lockout, so a
// read-only DataLink login failing a mutation does not block reads/exports.
func (c *DataLinkClient) classifyResultsCode(ctx context.Context, action, code string) error {
	clean := strings.TrimSpace(strings.Trim(code, `"`))
	if clean == "-7" {
		return fmt.Errorf("%w: results=%q", ErrDataLinkIndeterminate, "-7")
	}
	if reason := probeRefusals[clean]; reason != "" {
		authErr := fmt.Errorf("%w: results=%s: %s", ErrDataLinkAuth, clean, reason)
		if clean == "-9" && action != actionViewSubscriptionStatus {
			return authErr
		}
		return c.recordAndWrapAuthFailure(ctx, authErr, clean == "-12")
	}
	return nil
}

func (c *DataLinkClient) smsRequestTimeout() time.Duration {
	if c.smsTimeout > 0 {
		return c.smsTimeout
	}
	return SubscriptionManagementTimeout
}

func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func (c *DataLinkClient) noRedirectHTTPClient() *http.Client {
	var client http.Client
	if c.HTTPClient != nil {
		client = *c.HTTPClient
	}
	client.CheckRedirect = noRedirect
	return &client
}

func (c *DataLinkClient) probeSubaccount() string {
	for _, s := range c.Subaccounts {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return ""
}

func (c *DataLinkClient) candidateSubaccounts(preferred string) []string {
	preferred = strings.TrimSpace(preferred)
	out := make([]string, 0, len(c.Subaccounts)+1)
	if preferred != "" {
		out = append(out, preferred)
	}
	for _, s := range c.Subaccounts {
		s = strings.TrimSpace(s)
		if s == "" || s == preferred {
			continue
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return []string{""}
	}
	return out
}

// subscriptionManagementForm builds the Subscription Management POST body.
// Account-level (All subaccounts) DataLink users omit clientSubacc and pass
// usingSubacc for the target subaccount.
func (c *DataLinkClient) subscriptionManagementForm(action, subscriptionID, subacc string) url.Values {
	form := url.Values{}
	form.Set("clientAccnum", c.ClientAccNum)
	if subacc = strings.TrimSpace(subacc); subacc != "" {
		form.Set("usingSubacc", subacc)
	}
	form.Set("username", c.Username)
	form.Set("password", c.Password)
	form.Set("action", action)
	form.Set("subscriptionId", subscriptionID)
	form.Set("returnXML", "1")
	return form
}

// postSubscriptionManagementForSubaccount performs one view/cancel round-trip.
// The intent runner owns retries: blind HTTP retries on this mutation endpoint
// are unsafe.
func (c *DataLinkClient) postSubscriptionManagementForSubaccount(ctx context.Context, action, subscriptionID, subacc string) (string, error) {
	return c.postSubscriptionManagementForm(ctx, action, c.subscriptionManagementForm(action, subscriptionID, subacc))
}

func (c *DataLinkClient) postSubscriptionManagementForm(ctx context.Context, action string, form url.Values) (string, error) {
	if until, wait, locked := c.authLockout(ctx); locked {
		return "", &AuthLockoutError{Until: until, Wait: wait}
	}
	release, err := c.acquireSMS(ctx)
	if err != nil {
		return "", fmt.Errorf("ccbill %s: %w", action, err)
	}
	defer release()

	// Re-check lockout in case another in-flight call tripped it while we waited.
	if until, wait, locked := c.authLockout(ctx); locked {
		return "", &AuthLockoutError{Until: until, Wait: wait}
	}

	reqCtx, cancel := context.WithTimeout(ctx, c.smsRequestTimeout())
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.BaseURL+subscriptionManagementPath, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("ccbill %s: build request: %w", action, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "OpenRails/1.0")

	resp, err := c.noRedirectHTTPClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("ccbill %s: %w", action, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxSubscriptionManagementResponseBytes+1))
	if err != nil {
		return "", fmt.Errorf("ccbill %s: read response: %w", action, err)
	}
	if len(raw) > maxSubscriptionManagementResponseBytes {
		return "", fmt.Errorf("ccbill %s: response exceeded %d bytes", action, maxSubscriptionManagementResponseBytes)
	}
	body := strings.TrimSpace(string(raw))

	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		authErr := fmt.Errorf("%w (http %d)", ErrDataLinkAuth, resp.StatusCode)
		return "", c.recordAndWrapAuthFailure(ctx, authErr, false)
	case http.StatusOK:
		// fall through to body classification
	default:
		return "", fmt.Errorf("ccbill %s: unexpected http status %d", action, resp.StatusCode)
	}
	if isDataLinkAuthErrorBody(body) {
		authErr := fmt.Errorf("%w: %s", ErrDataLinkAuth, truncateForError(body))
		return "", c.recordAndWrapAuthFailure(ctx, authErr, false)
	}
	if body == "" {
		return "", fmt.Errorf("ccbill %s: empty response body", action)
	}
	return body, nil
}

// isDataLinkAuthErrorBody sniffs DataLink's 200-with-error-text auth shapes
// (same family fetchDataLink guards against on main.cgi).
func isDataLinkAuthErrorBody(body string) bool {
	lower := strings.ToLower(body)
	if strings.HasPrefix(lower, "<") {
		return false // XML answers are classified structurally
	}
	return strings.Contains(lower, "authentication failed") ||
		strings.Contains(lower, "access denied") ||
		strings.Contains(lower, "invalid username")
}

// parseSubscriptionManagementBody interprets one SMS response body:
//   - XML (any root, incl. <results>…</results> wrappers): every leaf element
//     is collected verbatim into fields; a document whose ONLY content is a
//     single bare code (e.g. <results>-3</results>) also surfaces it as
//     fields["results"].
//   - a bare token (returnXML ignored / legacy plain answers): returned as
//     bare, fields nil.
//
// Tolerant by design: unknown elements are preserved, never rejected; only
// genuinely undecodable bytes error.
func parseSubscriptionManagementBody(body string) (fields map[string]string, bare string, err error) {
	if !strings.HasPrefix(body, "<") {
		token := strings.TrimSpace(strings.Trim(body, `"`))
		if token == "" || strings.ContainsAny(token, "\n\r") {
			return nil, "", fmt.Errorf("unrecognized response shape")
		}
		return nil, token, nil
	}
	fields, err = parseSubscriptionManagementXML(body)
	if err != nil {
		return nil, "", err
	}
	return fields, "", nil
}

// parseSubscriptionManagementXML collects every leaf element (name -> trimmed
// char data) from an SMS XML document, ignoring nesting and unknown elements.
// Character data directly inside the ROOT element (e.g. <results>1</results>)
// is recorded under the root's own name.
func parseSubscriptionManagementXML(body string) (map[string]string, error) {
	dec := xml.NewDecoder(strings.NewReader(body))
	fields := map[string]string{}
	var stack []string
	depthText := map[int]*strings.Builder{}

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode xml: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			stack = append(stack, t.Name.Local)
			depthText[len(stack)] = &strings.Builder{}
		case xml.CharData:
			if len(stack) > 0 {
				depthText[len(stack)].Write(t)
			}
		case xml.EndElement:
			b := depthText[len(stack)]
			delete(depthText, len(stack))
			name := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if b != nil {
				if v := strings.TrimSpace(b.String()); v != "" {
					fields[name] = v
				}
			}
		}
	}
	if len(fields) == 0 {
		return nil, fmt.Errorf("xml document carried no element values")
	}
	return fields, nil
}

// truncateForError bounds a provider body embedded in an error message.
func truncateForError(s string) string {
	const max = 200
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
