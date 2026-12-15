package nmi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/booktag"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/retry"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// v5 JSON API transport. The classic endpoints remain where v5 lacks a route
// or field OpenRails needs (see DirectPostURL and QueryURL).
//
// Auth: the classic security key is the v5 credential, sent as the entire
// Authorization header value (no scheme).

const (
	DefaultV5BaseURL = "https://secure.nmi.com/api/v5"
	SandboxV5BaseURL = "https://sandbox.nmi.com/api/v5"

	// DefaultV5SubscriptionPageLimit is the default and maximum per_page for
	// GET /v5/subscriptions. Live NMI accounts (~58k subscriptions) hang
	// indefinitely (>65s, 0 bytes) at per_page=100 and hit a 32 KiB boundary
	// at per_page=75, while per_page=50 returns 200 OK (~22 KB) reliably.
	DefaultV5SubscriptionPageLimit = 50
	// MinV5SubscriptionPageLimit is the floor for adaptive page-size halving
	// when a GET /v5/subscriptions page hits its per-request timeout.
	MinV5SubscriptionPageLimit = 10
	// maxV5SubscriptionPages is a hard safety ceiling on GET /v5/subscriptions
	// cursor pagination so synthetic unique cursors cannot grow seen unboundedly.
	maxV5SubscriptionPages = 100_000

	// DefaultV5CustomerPageLimit is the default per_page for GET /v5/customers.
	DefaultV5CustomerPageLimit = 100
	// MinV5CustomerPageLimit is the floor for adaptive page-size halving when a
	// GET /v5/customers page hits its per-request timeout.
	MinV5CustomerPageLimit = 25
	// maxV5CustomerPages is a hard safety ceiling on GET /v5/customers cursor
	// pagination so synthetic unique cursors cannot grow seen unboundedly.
	maxV5CustomerPages = 100_000
)

// ErrV5NotFound marks any v5 HTTP 404.
var ErrV5NotFound = rails.Sentinel("nmi: resource not found", rails.ErrNotFound)

// ErrV5Missing marks a 404 whose body is NMI's own answer that the resource
// is missing (E_RESOURCE_NOT_FOUND or E_NOT_FOUND), not a route or proxy 404.
// NMI answers it for an id it never held under this key, so it is no evidence
// of deletion: a deleted schedule answers a tombstone.
var ErrV5Missing = rails.Sentinel("nmi: resource missing", rails.ErrVaultMissing)

// ErrV5Refused marks any other v5 4xx: NMI answered and refused the request.
var ErrV5Refused = errors.New("nmi v5 refused the request")

// V5Error is a v5 4xx refusal with NMI's error envelope. Its Message is NMI's
// own text, for server-side logs only; Error never carries it.
type V5Error struct {
	Status  int    `json:"-"`
	Code    string `json:"error_code"`
	Message string `json:"message"`
	cause   error
}

func (e *V5Error) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("%s: status %d", ErrV5Refused, e.Status)
	}
	return fmt.Sprintf("%s: status %d %s", ErrV5Refused, e.Status, e.Code)
}

// HTTPStatus returns the HTTP status code NMI answered with.
func (e *V5Error) HTTPStatus() int { return e.Status }

func (e *V5Error) Unwrap() []error {
	if e.cause == nil {
		return []error{ErrV5Refused}
	}
	return []error{ErrV5Refused, e.cause}
}

// Is aligns card-refusal v5 responses with Layer-0 rails.ErrCardRefused.
// Only HTTP 400 card/vault refusals match ErrCardRefused; 404, 405, 422,
// route errors, and unrecognized/empty codes are never card refusals.
func (e *V5Error) Is(target error) bool {
	return e != nil && target == rails.ErrCardRefused &&
		e.Status == http.StatusBadRequest &&
		(e.Code == "E_GENERIC_ERROR" || e.Code == "E_INVALID") &&
		!e.RequestRejected()
}

// As exposes V5Error as a rail-agnostic *rails.CardRefusal for core callers.
func (e *V5Error) As(target any) bool {
	if e == nil {
		return false
	}
	if out, ok := target.(**rails.CardRefusal); ok {
		*out = &rails.CardRefusal{
			Rail:        "nmi",
			StatusCode:  e.Status,
			Code:        e.Code,
			Message:     e.Message,
			VaultAPI:    true,
			CardRefused: e.CardRefused(),
		}
		return true
	}
	return false
}

// RequestRejected reports a refusal of the request itself, not of the card:
// any non-400 status (401/403/404/405/408/409/413/415/422/429, etc.), a
// submission NMI found invalid (observed as E_INVALID_SUBMISSION), a missing
// route, an empty error code, rejected credentials, or a rate limit.
func (e *V5Error) RequestRejected() bool {
	if e == nil {
		return false
	}
	if e.Status != http.StatusBadRequest {
		return true
	}
	if e.Code == "" || e.Code == "E_INVALID_SUBMISSION" || e.Code == "E_ROUTE_NOT_FOUND" {
		return true
	}
	return errors.Is(e.cause, ErrCredentialsRejected) || errors.Is(e.cause, ErrV5NotFound) || errors.Is(e.cause, retry.ErrUnavailable)
}

// CardRefused reports a refusal of the card: NMI answers a card it will not
// accept with a 400 E_GENERIC_ERROR (observed for a card it refuses to vault).
func (e *V5Error) CardRefused() bool {
	return e.Status == http.StatusBadRequest && e.Code == "E_GENERIC_ERROR"
}

// centsJSONAmount renders integer cents as an exact two-decimal JSON number
// (1099 -> 10.99), never via float: a money wire boundary.
func centsJSONAmount(cents moneyutil.Cents) json.RawMessage {
	neg := ""
	if cents < 0 {
		neg, cents = "-", -cents
	}
	return json.RawMessage(fmt.Sprintf("%s%d.%02d", neg, cents/100, cents%100))
}

// sendV5Request performs one v5 JSON round-trip. Non-GET requests honor the
// read-only guard exactly like sendDirectRequest. out may be nil (delete
// endpoints). A non-2xx status decodes the modern error envelope; 404 wraps
// ErrV5NotFound so callers can treat "gone at NMI" as a state, not a failure.
// A 429 is ErrRateLimited: a read is sent again once the account's backoff
// ends; a mutation is also ErrNotDispatched.
func (c *NMIClient) sendV5Request(ctx context.Context, method, path string, body any, out any) error {
	bound := nmiReadTimeout
	if method != http.MethodGet {
		bound = nmiMutationTimeout
	}
	return c.sendV5RequestWithTimeout(ctx, method, path, body, out, bound)
}

func (c *NMIClient) v5ListTimeout(ctx context.Context) time.Duration {
	if isBulk(ctx) {
		return nmiBulkListTimeout
	}
	return nmiReadTimeout
}

func (c *NMIClient) sendV5RequestWithTimeout(ctx context.Context, method, path string, body any, out any, bound time.Duration) error {
	if method != http.MethodGet && c.ReadOnly {
		c.Log.WarnContext(ctx, "NMI v5 request blocked: provider is read-only (readonly write posture)", "provider", c.providerName, "method", method, "path", path)
		return ErrProviderReadOnly
	}

	var encoded []byte
	if body != nil {
		var merr error
		if encoded, merr = json.Marshal(body); merr != nil {
			return fmt.Errorf("encode v5 request: %w", merr)
		}
	}

	// Non-GET is a mutation: failures past the send may have executed and are
	// wrapped transport-ambiguous; parsed 4xx envelopes stay clean. The flag
	// also picks the deadline.
	mutating := method != http.MethodGet
	if mutating {
		if err := c.requireArmed(ctx, c.v5BaseURL()+path); err != nil {
			return err
		}
	}
	pace := c.pacer()
	for attempt := 1; ; attempt++ {
		header, err := c.v5Once(ctx, pace, method, path, encoded, out, bound)
		var refusal *V5Error
		if !errors.As(err, &refusal) || refusal.Status != http.StatusTooManyRequests {
			if err == nil {
				pace.answered()
			}
			return err
		}
		wait := pace.limited(ctx, header)
		c.noteBackoff(ctx, pace, "api", "v5", "method", method, "path", path, "backoff", wait, "attempt", attempt)
		if mutating {
			return errors.Join(ErrNotDispatched, err)
		}
		if attempt == readAttempts {
			return err
		}
	}
}

func (c *NMIClient) v5Once(ctx context.Context, pace *pacer, method, path string, encoded []byte, out any, bound time.Duration) (_ http.Header, err error) {
	mutating := method != http.MethodGet
	classify := func(err error) error {
		if mutating {
			return ambiguous(err)
		}
		return err
	}
	release, err := pace.admit(ctx, mutating)
	if err != nil {
		if mutating {
			return nil, errors.Join(ErrNotDispatched, err)
		}
		return nil, err
	}
	defer release()
	var reqBody io.Reader
	if encoded != nil {
		reqBody = bytes.NewReader(encoded)
	}
	req, cancel, err := c.newRequest(ctx, method, c.v5BaseURL()+path, reqBody, bound)
	if err != nil {
		return nil, fmt.Errorf("build v5 request: %w", err)
	}
	defer cancel()
	// The bare private key is the whole header value — no Bearer/ApiKey scheme.
	req.Header.Set("Authorization", c.SecurityKey)
	if encoded != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.client().Do(req)
	if err != nil {
		return nil, classify(fmt.Errorf("send v5 request: %w", err))
	}
	defer func() {
		cerr := resp.Body.Close()
		if err == nil {
			err = cerr
		}
	}()

	raw, err := readBounded(resp.Body, maxV5Response)
	if err != nil {
		return nil, classify(fmt.Errorf("read v5 response: %w", err))
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// Provider envelopes and raw bodies are internal data, never diagnostics.
		if resp.StatusCode == http.StatusNotFound {
			refusal := &V5Error{Status: resp.StatusCode, cause: ErrV5NotFound}
			if json.Unmarshal(raw, refusal) == nil {
				refusal.Code = strings.TrimSpace(refusal.Code)
				if refusal.Code == "E_RESOURCE_NOT_FOUND" || refusal.Code == "E_NOT_FOUND" {
					return nil, fmt.Errorf("%w: %w: status %d", ErrV5NotFound, ErrV5Missing, resp.StatusCode)
				}
			}
			return nil, refusal
		}
		if resp.StatusCode >= 500 {
			return nil, classify(fmt.Errorf("nmi v5 request failed: status %d: %w", resp.StatusCode, retry.ErrUnavailable))
		}
		refusal := &V5Error{Status: resp.StatusCode}
		_ = json.Unmarshal(raw, refusal) // a refusal without NMI's envelope keeps only its status
		refusal.Code = strings.TrimSpace(refusal.Code)
		switch resp.StatusCode {
		case http.StatusTooManyRequests:
			refusal.cause = ErrRateLimited
			return resp.Header, refusal
		case http.StatusUnauthorized, http.StatusForbidden:
			refusal.cause = ErrCredentialsRejected
		}
		return nil, refusal
	}

	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			// 2xx arrived: the mutation executed; only the result is unreadable.
			return nil, classify(fmt.Errorf("decode v5 response: %w", err))
		}
	}
	return nil, nil
}

func (c *NMIClient) v5BaseURL() string {
	if strings.TrimSpace(c.V5BaseURL) != "" {
		return strings.TrimRight(c.V5BaseURL, "/")
	}
	return DefaultV5BaseURL
}

// v5PaymentDetails is the request-side payment_details object. Exactly one
// variant: raw card (test-mode probe only) or Collect.js / Payment Component
// token. Vault charges use the top-level customer_vault:{id} object instead
// (the documented payment_details.customer_vault_id is rejected live).
type v5PaymentDetails struct {
	CardNumber   string `json:"card_number,omitempty"`
	CardExp      string `json:"card_exp,omitempty"`
	PaymentToken string `json:"payment_token,omitempty"`
}

type v5OrderDetails struct {
	ID               string `json:"id,omitempty"`
	OrderDescription string `json:"order_description,omitempty"`
}

// v5CustomerVaultRef charges a stored vault customer. The docs show
// payment_details.customer_vault_id, but the live gateway rejects it as an
// extra parameter and wants a top-level customer_vault:{id} object.
type v5CustomerVaultRef struct {
	ID string `json:"id"`
}

type v5PaymentRequest struct {
	Amount         json.RawMessage     `json:"amount,omitempty"`
	Currency       string              `json:"currency,omitempty"`
	PaymentDetails *v5PaymentDetails   `json:"payment_details,omitempty"`
	CustomerVault  *v5CustomerVaultRef `json:"customer_vault,omitempty"`
	OrderDetails   *v5OrderDetails     `json:"order_details,omitempty"`
}

// v5Transaction is the slice of TransactionResponse openrails consumes.
// response keeps the classic 1/2/3 semantics; response_code the classic
// gateway/processor result-code space (100 approved, 2xx declined, ...).
type v5Transaction struct {
	Object          string        `json:"object"`
	ID              string        `json:"id"`
	Amount          string        `json:"amount"`
	Currency        string        `json:"currency"`
	AuthCode        string        `json:"auth_code"`
	CustomerVaultID string        `json:"customer_vault_id"`
	Status          string        `json:"status"`
	Response        string        `json:"response"`
	ResponseText    string        `json:"response_text"`
	ResponseCode    string        `json:"response_code"`
	Actions         []v5TxnAction `json:"actions"`
}

type v5TxnAction struct {
	ID           string `json:"id"`
	Type         string `json:"type"`
	Amount       string `json:"amount"`
	Success      bool   `json:"success"`
	Response     string `json:"response"`
	ResponseCode string `json:"response_code"`
}

func (t *v5Transaction) approved() bool { return strings.TrimSpace(t.Response) == "1" }

// newV5TransactionError maps declines and unprocessed gateway refusals onto
// CustomerVaultError; refusals remain ambiguous for callers that must verify.
func newV5TransactionError(prefix string, txn *v5Transaction) error {
	code, _ := strconv.Atoi(strings.TrimSpace(txn.ResponseCode))
	refused := strings.TrimSpace(txn.Response) == "3" && IsSaleRefusalCode(code) && !duplicateRefusal(code, txn.ResponseText)
	if !refused && (strings.TrimSpace(txn.Response) != "2" || code < 200 || code >= 300) {
		return ambiguous(fmt.Errorf("NMI outcome requires verification (response code %d)", code))
	}
	rawResponse, _ := json.Marshal(txn)
	rejection := &CustomerVaultError{
		Message:        prefix,
		ResponseCode:   code,
		LocalizationID: decline.NMILocalizationID(code),
		Detail:         decline.NMIMessage(code),
		RawResponse:    string(rawResponse),
	}
	if refused {
		return errors.Join(ErrSaleRefused, ambiguous(rejection))
	}
	return rejection
}

type v5CustomerBillingRequest struct {
	// ID targets an existing billing entry on update; the live gateway
	// REQUIRES it (the documented omit-for-priority-1 behavior 400s).
	ID             string            `json:"id,omitempty"`
	Currency       string            `json:"currency,omitempty"`
	PaymentDetails *v5PaymentDetails `json:"payment_details,omitempty"`
	FirstName      string            `json:"first_name,omitempty"`
	LastName       string            `json:"last_name,omitempty"`
	Company        string            `json:"company,omitempty"`
	Address1       string            `json:"address1,omitempty"`
	Address2       string            `json:"address2,omitempty"`
	City           string            `json:"city,omitempty"`
	State          string            `json:"state,omitempty"`
	Zip            string            `json:"zip,omitempty"`
	Country        string            `json:"country,omitempty"`
	Phone          string            `json:"phone,omitempty"`
	Email          string            `json:"email,omitempty"`
}

type V5CustomerBilling struct {
	ID             string            `json:"id"`
	FirstName      string            `json:"first_name"`
	LastName       string            `json:"last_name"`
	Email          string            `json:"email"`
	Phone          string            `json:"phone"`
	Address1       string            `json:"address1"`
	Address2       string            `json:"address2"`
	City           string            `json:"city"`
	State          string            `json:"state"`
	Zip            string            `json:"zip"`
	Country        string            `json:"country"`
	Priority       *int              `json:"priority"`
	PaymentDetails V5BillingCardData `json:"payment_details"`
}

// V5CustomerShipping is a vault's shipping entry; merchants often set its id.
type V5CustomerShipping struct {
	ID        string `json:"id"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Email     string `json:"email"`
}

// V5BillingCardData is the response-side stored payment method (masked).
type V5BillingCardData struct {
	CardNumber string `json:"card_number"`
	CardExp    string `json:"card_exp"`
	CardType   string `json:"card_type"`
}

type V5Customer struct {
	Object   string               `json:"object"`
	ID       string               `json:"id"`
	Created  string               `json:"created"`
	Billing  []V5CustomerBilling  `json:"billing"`
	Shipping []V5CustomerShipping `json:"shipping"`
	// MerchantDefinedFields are the vault's merchant-defined fields by id.
	MerchantDefinedFields map[string]string `json:"merchant_defined_fields"`
}

// BookID is the billing book the vault carries, "" for none.
func (c *V5Customer) BookID() string {
	return strings.TrimSpace(c.MerchantDefinedFields[booktag.NMIV5Key])
}

// PrimaryBilling returns the priority-1 (or first) billing record.
func (c *V5Customer) PrimaryBilling() *V5CustomerBilling {
	for i := range c.Billing {
		if c.Billing[i].Priority != nil && *c.Billing[i].Priority == 1 {
			return &c.Billing[i]
		}
	}
	if len(c.Billing) > 0 {
		return &c.Billing[0]
	}
	return nil
}

// V5Cursor is a v5 pagination cursor. The docs declare next_cursor a nullable
// integer but the live gateway returns a string; both decode ("" = no more
// pages).
type V5Cursor string

func (c *V5Cursor) UnmarshalJSON(raw []byte) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "null" || trimmed == `""` {
		*c = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		*c = V5Cursor(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return fmt.Errorf("unrecognized cursor %s", trimmed)
	}
	*c = V5Cursor(n.String())
	return nil
}

// CustomerPage is one cursor page of the v5 customer roster.
type CustomerPage struct {
	Customers  []V5Customer `json:"customers"`
	NextCursor V5Cursor     `json:"next_cursor"`
	HasMore    bool         `json:"has_more"`
}

// ListCustomersPage pulls one page of the customer vault roster
// (GET /v5/customers). id optionally filters to a single vault id.
func (c *NMIClient) ListCustomersPage(ctx context.Context, cursor string, perPage int, id string) (CustomerPage, error) {
	var page CustomerPage
	if err := c.checkConfiguration(); err != nil {
		return page, err
	}
	q := url.Values{}
	if strings.TrimSpace(cursor) != "" {
		q.Set("cursor", strings.TrimSpace(cursor))
	}
	if perPage > 0 {
		q.Set("per_page", strconv.Itoa(perPage))
	}
	if strings.TrimSpace(id) != "" {
		q.Set("id", strings.TrimSpace(id))
	}
	path := "/customers"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	// A successful list response must actually identify its list and terminal
	// pagination state. Unknown fields remain harmless additions.
	var wire struct {
		Customers  *[]V5Customer `json:"customers"`
		NextCursor V5Cursor      `json:"next_cursor"`
		HasMore    *bool         `json:"has_more"`
	}
	if err := c.sendV5RequestWithTimeout(ctx, http.MethodGet, path, nil, &wire, c.v5ListTimeout(ctx)); err != nil {
		return page, err
	}
	nextCursor := V5Cursor(strings.TrimSpace(string(wire.NextCursor)))
	if wire.Customers == nil || wire.HasMore == nil || (*wire.HasMore && nextCursor == "") {
		return page, fmt.Errorf("%w: nmi customer list is incomplete", ErrCustomerPaginationIncomplete)
	}
	return CustomerPage{Customers: *wire.Customers, NextCursor: nextCursor, HasMore: *wire.HasMore}, nil
}

// ErrCustomerPaginationIncomplete reports that GET /v5/customers returned HTTP
// 200 with a structurally incomplete pagination sequence (missing next_cursor
// when has_more=true, repeated cursor, or exceeded page bound).
var ErrCustomerPaginationIncomplete = errors.New("nmi customer pagination incomplete")

func clampCustomerPageLimit(perPage int) int {
	if perPage <= 0 || perPage > DefaultV5CustomerPageLimit {
		return DefaultV5CustomerPageLimit
	}
	return perPage
}

// nextCustomerPageLimit steps a customer page size down on a per-request
// timeout: 100 -> 50 -> 25 (floor MinV5CustomerPageLimit).
func nextCustomerPageLimit(cur int) (int, bool) {
	if cur <= MinV5CustomerPageLimit {
		return 0, false
	}
	next := (cur / 2 / 5) * 5
	if next < MinV5CustomerPageLimit {
		next = MinV5CustomerPageLimit
	}
	if next >= cur {
		return 0, false
	}
	return next, true
}

// ListCustomersPageAdaptive fetches one page of GET /v5/customers starting at
// perPage (defaulted and capped at DefaultV5CustomerPageLimit). On a
// per-request context.DeadlineExceeded while ctx itself is still active, it
// halves perPage (100 -> 50 -> 25) and retries the same cursor.
func (c *NMIClient) ListCustomersPageAdaptive(ctx context.Context, cursor string, perPage int) (CustomerPage, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	limit := clampCustomerPageLimit(perPage)
	if err := ctx.Err(); err != nil {
		return CustomerPage{}, limit, err
	}
	for {
		page, err := c.ListCustomersPage(ctx, cursor, limit, "")
		if err == nil {
			return page, limit, nil
		}
		if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return CustomerPage{}, limit, err
		}
		next, ok := nextCustomerPageLimit(limit)
		if !ok {
			return CustomerPage{}, limit, err
		}
		if c.Log != nil {
			c.Log.WarnContext(ctx, "NMI v5 customers page timed out; reducing page size",
				"provider", c.providerName, "per_page", limit, "next_per_page", next, "has_cursor", strings.TrimSpace(cursor) != "")
		}
		limit = next
	}
}

// PageCustomersFrom streams up to maxPages pages of GET /v5/customers starting
// at startCursor via ListCustomersPageAdaptive, invoking fn for each page
// without buffering across pages. When maxPages <= 0 it streams until
// has_more=false (bounded by maxV5CustomerPages). It returns the next cursor
// and hasMore=true when maxPages was reached with more pages remaining, or
// when an error occurs after at least one page was already processed so
// callers can resume from the first uncommitted page without re-streaming.
func (c *NMIClient) PageCustomersFrom(ctx context.Context, startCursor string, maxPages int, fn func([]V5Customer) error) (string, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.checkConfiguration(); err != nil {
		return "", false, err
	}
	limit := maxV5CustomerPages
	bounded := false
	if maxPages > 0 && maxPages < limit {
		limit = maxPages
		bounded = true
	}
	cursor := strings.TrimSpace(startCursor)
	seen := map[string]bool{}
	if cursor != "" {
		seen[cursor] = true
	}
	partialErr := func(pages int, err error) (string, bool, error) {
		if pages > 0 && cursor != "" {
			return cursor, true, err
		}
		return "", false, err
	}
	perPage := DefaultV5CustomerPageLimit
	for pages := 0; pages < limit; pages++ {
		if err := ctx.Err(); err != nil {
			return partialErr(pages, err)
		}
		page, nextPerPage, err := c.ListCustomersPageAdaptive(ctx, cursor, perPage)
		if err != nil {
			return partialErr(pages, err)
		}
		perPage = nextPerPage
		if fn != nil {
			if err := fn(page.Customers); err != nil {
				return partialErr(pages, err)
			}
		}
		if !page.HasMore {
			return "", false, nil
		}
		next := strings.TrimSpace(string(page.NextCursor))
		if next == "" {
			return "", false, fmt.Errorf("%w: omitted the next cursor", ErrCustomerPaginationIncomplete)
		}
		if seen[next] {
			return "", false, fmt.Errorf("%w: repeated cursor %s; refusing incomplete snapshot", ErrCustomerPaginationIncomplete, next)
		}
		seen[next], cursor = true, next
	}
	if bounded {
		return cursor, true, nil
	}
	return "", false, fmt.Errorf("%w: exceeded %d pages; refusing incomplete snapshot", ErrCustomerPaginationIncomplete, maxV5CustomerPages)
}

// PageCustomers streams every page of GET /v5/customers via PageCustomersFrom
// until has_more=false, invoking fn for each page with bounded O(page_size)
// memory.
func (c *NMIClient) PageCustomers(ctx context.Context, fn func([]V5Customer) error) error {
	_, _, err := c.PageCustomersFrom(ctx, "", 0, fn)
	return err
}

// GetCustomer reads one vault customer by id (GET /v5/customers/{id}). The
// list endpoint's id parameter is not an exact filter at NMI, so every
// per-vault lookup uses this read; found=false means NMI has no such vault.
func (c *NMIClient) GetCustomer(ctx context.Context, id string) (V5Customer, bool, error) {
	return c.getCustomer(ctx, id, ErrV5NotFound)
}

// GetCustomerForErasure reports absence only when NMI confirms it explicitly.
func (c *NMIClient) GetCustomerForErasure(ctx context.Context, id string) (V5Customer, bool, error) {
	return c.getCustomer(ctx, id, ErrV5Missing)
}

// VaultGone reports whether a sale refusal on a saved card means NMI no
// longer holds its vault: a 300 "Invalid Customer Vault Id" confirmed by
// NMI's own answer that the vault is missing. A failed or unclear lookup is
// not proof. The lookup uses the same credentials as the sale, so a key for a
// different gateway account still reads as a missing vault.
func (c *NMIClient) VaultGone(ctx context.Context, refusal *CustomerVaultError, vaultID string) bool {
	if refusal == nil || refusal.ResponseCode != 300 || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(refusal.ResponseText)), "invalid customer vault id") {
		return false
	}
	_, found, err := c.GetCustomerForErasure(ctx, vaultID)
	return err == nil && !found
}

func (c *NMIClient) getCustomer(ctx context.Context, id string, absent error) (V5Customer, bool, error) {
	var customer V5Customer
	if err := c.checkConfiguration(); err != nil {
		return customer, false, err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return customer, false, errors.New("customer vault ID is required")
	}
	err := c.sendV5Request(ctx, http.MethodGet, "/customers/"+url.PathEscape(id), nil, &customer)
	if errors.Is(err, absent) {
		return customer, false, nil
	}
	if err != nil {
		return customer, false, err
	}
	if strings.TrimSpace(customer.ID) != id {
		return customer, false, fmt.Errorf("nmi customer read returned %q for %q", customer.ID, id)
	}
	return customer, true, nil
}

// V5Subscription is the slice of the v5 subscription resource openrails reads.
type V5Subscription struct {
	Object          string `json:"object"`
	ID              string `json:"id"`
	StartDate       string `json:"start_date"`
	NextBillingDate string `json:"next_billing_date"`
	Amount          string `json:"amount"`
	CustomerVaultID string `json:"customer_vault_id"`
	// DelayedCondition is NMI's de-facto lifecycle flag (live-verified):
	// "active" on live subscriptions, "inactive" after a delete. The v5 GET
	// answers 200 for deleted ones (a tombstone); only never-existed ids 404.
	// The list excludes deleted ones.
	DelayedCondition string `json:"delayed_condition"`
	// MerchantDefinedFields are the schedule's merchant-defined fields by id.
	MerchantDefinedFields map[string]string `json:"merchant_defined_fields"`
	PausedSubscription    any               `json:"paused_subscription"` // "0"/"1" string on the wire despite docs
	Plan                  *V5Plan           `json:"plan"`
}

// BookID is the billing book the schedule carries, "" for none.
func (s *V5Subscription) BookID() string {
	return strings.TrimSpace(s.MerchantDefinedFields[booktag.NMIV5Key])
}

// canceledAtNMI reports whether the record is a deletion tombstone.
func (s *V5Subscription) canceledAtNMI() bool {
	return strings.EqualFold(strings.TrimSpace(s.DelayedCondition), "inactive")
}

// V5Plan mirrors the v5 plan resource (all-string serializer).
type V5Plan struct {
	Object         string `json:"object"`
	ID             string `json:"id"`
	PlanName       string `json:"plan_name"`
	PlanAmount     string `json:"plan_amount"`
	PlanPayments   string `json:"plan_payments"`
	DayFrequency   string `json:"day_frequency"`
	MonthFrequency string `json:"month_frequency"`
	DayOfMonth     string `json:"day_of_month"`
}

// SubscriptionPage is one cursor page of the v5 subscription roster.
type SubscriptionPage struct {
	Subscriptions []V5Subscription `json:"subscriptions"`
	NextCursor    V5Cursor         `json:"next_cursor"`
	HasMore       bool             `json:"has_more"`
}

func clampSubscriptionPageLimit(perPage int) int {
	if perPage <= 0 || perPage > DefaultV5SubscriptionPageLimit {
		return DefaultV5SubscriptionPageLimit
	}
	return perPage
}

// nextSubscriptionPageLimit steps a subscription page size down on a
// per-request timeout: 50 -> 25 -> 10 (floor MinV5SubscriptionPageLimit).
func nextSubscriptionPageLimit(cur int) (int, bool) {
	if cur <= MinV5SubscriptionPageLimit {
		return 0, false
	}
	next := (cur / 2 / 5) * 5
	if next < MinV5SubscriptionPageLimit {
		next = MinV5SubscriptionPageLimit
	}
	if next >= cur {
		return 0, false
	}
	return next, true
}

// ListSubscriptionsPage pulls one page of the recurring roster
// (GET /v5/subscriptions). perPage defaults to and is capped at
// DefaultV5SubscriptionPageLimit (50) because larger pages hang on large live
// NMI accounts.
func (c *NMIClient) ListSubscriptionsPage(ctx context.Context, cursor string, perPage int) (SubscriptionPage, error) {
	var page SubscriptionPage
	if err := c.checkConfiguration(); err != nil {
		return page, err
	}
	q := url.Values{}
	if strings.TrimSpace(cursor) != "" {
		q.Set("cursor", strings.TrimSpace(cursor))
	}
	q.Set("per_page", strconv.Itoa(clampSubscriptionPageLimit(perPage)))
	path := "/subscriptions?" + q.Encode()
	// A successful list response must actually identify its list and terminal
	// pagination state. Unknown fields remain harmless additions.
	var wire struct {
		Subscriptions *[]V5Subscription `json:"subscriptions"`
		NextCursor    V5Cursor          `json:"next_cursor"`
		HasMore       *bool             `json:"has_more"`
	}
	if err := c.sendV5RequestWithTimeout(ctx, http.MethodGet, path, nil, &wire, c.v5ListTimeout(ctx)); err != nil {
		return page, err
	}
	nextCursor := V5Cursor(strings.TrimSpace(string(wire.NextCursor)))
	if wire.Subscriptions == nil || wire.HasMore == nil || (*wire.HasMore && nextCursor == "") {
		return page, fmt.Errorf("%w: nmi subscription list is incomplete", ErrSubscriptionPaginationIncomplete)
	}
	return SubscriptionPage{Subscriptions: *wire.Subscriptions, NextCursor: nextCursor, HasMore: *wire.HasMore}, nil
}

// ListSubscriptionsPageAdaptive fetches one page of GET /v5/subscriptions
// starting at perPage (defaulted and capped at DefaultV5SubscriptionPageLimit).
// On a per-request context.DeadlineExceeded while ctx itself is still active,
// it halves perPage (50 -> 25 -> 10) and retries the same cursor. It returns
// the effective perPage that succeeded so callers paging a roster keep the
// lowered page size for subsequent pages.
func (c *NMIClient) ListSubscriptionsPageAdaptive(ctx context.Context, cursor string, perPage int) (SubscriptionPage, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	limit := clampSubscriptionPageLimit(perPage)
	for {
		page, err := c.ListSubscriptionsPage(ctx, cursor, limit)
		if err == nil {
			return page, limit, nil
		}
		if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return SubscriptionPage{}, limit, err
		}
		next, ok := nextSubscriptionPageLimit(limit)
		if !ok {
			return SubscriptionPage{}, limit, err
		}
		if c.Log != nil {
			c.Log.WarnContext(ctx, "NMI v5 subscriptions page timed out; reducing page size",
				"provider", c.providerName, "per_page", limit, "next_per_page", next, "has_cursor", strings.TrimSpace(cursor) != "")
		}
		limit = next
	}
}

// ErrSubscriptionPaginationIncomplete reports that GET /v5/subscriptions
// returned HTTP 200 with a structurally incomplete pagination sequence
// (missing next_cursor when has_more=true, repeated cursor, or exceeded page
// bound). Callers that require an exhaustive roster treat it as a failure;
// bootstrap per-ID readers can fall back to GetSubscription without treating
// the gateway as unreachable.
var ErrSubscriptionPaginationIncomplete = errors.New("nmi subscription pagination incomplete")

// PageSubscriptions streams every page of GET /v5/subscriptions via
// ListSubscriptionsPageAdaptive. Live-verified pagination contract: next_cursor
// is a string and empty pages mid-stream are legal; the read stops only on
// has_more=false. A page claiming more rows without a cursor, repeating a
// cursor, or encountering any error (including ctx cancellation) fails loudly
// so an incomplete roster never passes for an exhaustive one.
func (c *NMIClient) PageSubscriptions(ctx context.Context, fn func([]V5Subscription) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.checkConfiguration(); err != nil {
		return err
	}
	cursor, seen := "", map[string]bool{}
	perPage := DefaultV5SubscriptionPageLimit
	for pages := 0; pages < maxV5SubscriptionPages; pages++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, nextPerPage, err := c.ListSubscriptionsPageAdaptive(ctx, cursor, perPage)
		if err != nil {
			return err
		}
		perPage = nextPerPage
		if fn != nil {
			if err := fn(page.Subscriptions); err != nil {
				return err
			}
		}
		if !page.HasMore {
			return nil
		}
		next := strings.TrimSpace(string(page.NextCursor))
		if next == "" {
			return fmt.Errorf("%w: omitted the next cursor", ErrSubscriptionPaginationIncomplete)
		}
		if seen[next] {
			return fmt.Errorf("%w: repeated cursor %s; refusing incomplete snapshot", ErrSubscriptionPaginationIncomplete, next)
		}
		seen[next], cursor = true, next
	}
	return fmt.Errorf("%w: exceeded %d pages; refusing incomplete snapshot", ErrSubscriptionPaginationIncomplete, maxV5SubscriptionPages)
}

// ListAllSubscriptions pulls the complete live subscription roster from
// GET /v5/subscriptions with adaptive page-size halving on per-request timeout.
// On any error or cancellation it returns nil, err rather than a partial roster.
func (c *NMIClient) ListAllSubscriptions(ctx context.Context) ([]V5Subscription, error) {
	var out []V5Subscription
	if err := c.PageSubscriptions(ctx, func(page []V5Subscription) error {
		out = append(out, page...)
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// SubscriptionProbeState is the explicit tri-state classification returned by
// ProbeSubscriptionState so callers never conflate a malformed HTTP 200 body
// with a definitive NMI 404 absence.
type SubscriptionProbeState uint8

const (
	SubscriptionStateUnknown SubscriptionProbeState = iota
	SubscriptionStateLive
	SubscriptionStateTombstone
	SubscriptionStateNotFound
)

// ProbeSubscriptionState fetches one subscription by id and classifies it as
// Live (200 active), Tombstone (200 delayed_condition=inactive), or NotFound
// (HTTP 404 with NMI error_code E_RESOURCE_NOT_FOUND / E_NOT_FOUND). Any HTTP
// 200 with a missing/empty or mismatched id, non-missing 404, 401/403, 429, or
// 5xx returns a non-nil error and SubscriptionStateUnknown.
func (c *NMIClient) ProbeSubscriptionState(ctx context.Context, subscriptionID string) (V5Subscription, SubscriptionProbeState, error) {
	var sub V5Subscription
	if err := c.checkConfiguration(); err != nil {
		return sub, SubscriptionStateUnknown, err
	}
	subscriptionID = strings.TrimSpace(subscriptionID)
	if subscriptionID == "" {
		return sub, SubscriptionStateUnknown, errors.New("subscriptionID is required")
	}
	err := c.sendV5Request(ctx, http.MethodGet, "/subscriptions/"+url.PathEscape(subscriptionID), nil, &sub)
	if errors.Is(err, ErrV5Missing) {
		return V5Subscription{}, SubscriptionStateNotFound, nil
	}
	if err != nil {
		return sub, SubscriptionStateUnknown, err
	}
	gotID := strings.TrimSpace(sub.ID)
	if gotID == "" {
		return V5Subscription{}, SubscriptionStateUnknown, fmt.Errorf("nmi subscription probe returned empty id for %q", subscriptionID)
	}
	if gotID != subscriptionID {
		return V5Subscription{}, SubscriptionStateUnknown, fmt.Errorf("nmi subscription probe returned %q for %q", gotID, subscriptionID)
	}
	if sub.canceledAtNMI() {
		return sub, SubscriptionStateTombstone, nil
	}
	return sub, SubscriptionStateLive, nil
}

// GetSubscription fetches one subscription by id. found=false only when NMI
// holds no live one: E_NOT_FOUND (ErrV5Missing, sub left empty: NMI never
// held it under this key) or a deletion tombstone (200 with
// delayed_condition=inactive, live-verified; sub is the tombstone). Only the
// tombstone is evidence it ended. Any HTTP 200 with an empty id or any other
// 404, such as E_ROUTE_NOT_FOUND, is an error.
func (c *NMIClient) GetSubscription(ctx context.Context, subscriptionID string) (V5Subscription, bool, error) {
	var sub V5Subscription
	if err := c.checkConfiguration(); err != nil {
		return sub, false, err
	}
	subscriptionID = strings.TrimSpace(subscriptionID)
	if subscriptionID == "" {
		return sub, false, errors.New("subscriptionID is required")
	}
	err := c.sendV5Request(ctx, http.MethodGet, "/subscriptions/"+url.PathEscape(subscriptionID), nil, &sub)
	if errors.Is(err, ErrV5Missing) {
		return sub, false, nil
	}
	if err != nil {
		return sub, false, err
	}
	if strings.TrimSpace(sub.ID) == "" {
		return V5Subscription{}, false, fmt.Errorf("nmi subscription read returned empty id for %q", subscriptionID)
	}
	return sub, !sub.canceledAtNMI(), nil
}

// GetPayment fetches one transaction by id (GET /v5/payments/{id}).
// found=false on 404.
func (c *NMIClient) GetPayment(ctx context.Context, transactionID string) (v5Transaction, bool, error) {
	var txn v5Transaction
	if err := c.checkConfiguration(); err != nil {
		return txn, false, err
	}
	if strings.TrimSpace(transactionID) == "" {
		return txn, false, errors.New("transactionID is required")
	}
	err := c.sendV5Request(ctx, http.MethodGet, "/payments/"+url.PathEscape(strings.TrimSpace(transactionID)), nil, &txn)
	if errors.Is(err, ErrV5NotFound) {
		return txn, false, nil
	}
	if err != nil {
		return txn, false, err
	}
	return txn, true, nil
}

// PlanPage is one cursor page of the v5 plan list.
type PlanPage struct {
	Plans      []V5Plan `json:"plans"`
	NextCursor V5Cursor `json:"next_cursor"`
	HasMore    bool     `json:"has_more"`
}

// ListRecurringPlans pulls the complete plan catalog (GET /v5/plans, all
// cursor pages). Empty pages mid-stream are legal (observed live) — the loop
// ends only when the gateway stops handing out a cursor.
func (c *NMIClient) ListRecurringPlans(ctx context.Context) ([]V5Plan, error) {
	if err := c.checkConfiguration(); err != nil {
		return nil, err
	}
	var out []V5Plan
	cursor := ""
	seen := map[string]bool{}
	for {
		q := url.Values{}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		path := "/plans"
		if len(q) > 0 {
			path += "?" + q.Encode()
		}
		var page PlanPage
		if err := c.sendV5RequestWithTimeout(ctx, http.MethodGet, path, nil, &page, c.v5ListTimeout(ctx)); err != nil {
			return nil, err
		}
		out = append(out, page.Plans...)
		next := string(page.NextCursor)
		if !page.HasMore || next == "" {
			return out, nil
		}
		if seen[next] {
			return nil, fmt.Errorf("nmi plan pagination repeated cursor %s", next)
		}
		seen[next] = true
		cursor = next
	}
}
