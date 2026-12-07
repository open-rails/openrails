// Package numeral implements a standalone external tax adapter for Numeral's
// tax calculation, transaction commit, and refund API (https://api.numeralhq.com)
// over OpenRails' hardened taxhttp client.
package numeral

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/integrations/tax/taxhttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

const (
	// DefaultBaseURL is Numeral's API host. Live vs sandbox is selected by the
	// API key prefix (sk_prod_ vs sk_test_).
	DefaultBaseURL = "https://api.numeralhq.com"

	// APIVersion is the pinned Numeral API version sent on every request.
	APIVersion = "2026-03-01"

	// KeyPrefixLive is the required Numeral API key prefix for live mode.
	KeyPrefixLive = "sk_prod_"
	// KeyPrefixSandbox is the required Numeral API key prefix for sandbox/test mode.
	KeyPrefixSandbox = "sk_test_"

	providerName    = "numeral"
	ppmScale        = 1_000_000
	rateWeightScale = 1_000_000_000 // billionths for exact math/big weight allocation
)

// IPResolutionMode controls whether and how a customer's IP address is passed
// to Numeral for tax location resolution.
type IPResolutionMode string

const (
	// IPResolutionOff never sends customer IP addresses to Numeral (default).
	IPResolutionOff IPResolutionMode = "off"
	// IPResolutionLenient sends customer IP with lenient resolution so Numeral
	// can fall back to IP geolocation when address data is absent or partial.
	IPResolutionLenient IPResolutionMode = "lenient"
	// IPResolutionStrict sends customer IP with strict resolution when a full
	// street/postal address is absent or incomplete.
	IPResolutionStrict IPResolutionMode = "strict"
)

// ValidateIPResolution validates and normalizes an ip_resolution setting value.
// Empty string normalizes to IPResolutionOff.
func ValidateIPResolution(raw string) (IPResolutionMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(IPResolutionOff):
		return IPResolutionOff, nil
	case string(IPResolutionLenient):
		return IPResolutionLenient, nil
	case string(IPResolutionStrict):
		return IPResolutionStrict, nil
	default:
		return "", errors.New("ip_resolution must be one of off, lenient, strict")
	}
}

// ValidateAPIKey enforces Numeral's strict environment-to-key-prefix guard
// without ever echoing the secret key in error messages.
func ValidateAPIKey(environment, apiKey string) error {
	key := strings.TrimSpace(apiKey)
	if key == "" {
		return errors.New("numeral: api_key is required")
	}
	env := strings.ToLower(strings.TrimSpace(environment))
	switch env {
	case "", "live":
		if !strings.HasPrefix(key, KeyPrefixLive) || len(key) <= len(KeyPrefixLive) {
			return errors.New("numeral: live environment requires an api_key with sk_prod_ prefix")
		}
		return nil
	case "sandbox", "test":
		if !strings.HasPrefix(key, KeyPrefixSandbox) || len(key) <= len(KeyPrefixSandbox) {
			return errors.New("numeral: sandbox environment requires an api_key with sk_test_ prefix")
		}
		return nil
	default:
		return fmt.Errorf("numeral: unsupported environment %q (want live or sandbox)", environment)
	}
}

// Config configures a standalone Numeral billing.TaxCalculator client.
type Config struct {
	// APIKey is the Numeral Bearer secret key (sk_prod_... or sk_test_...).
	APIKey string
	// Environment is "live" or "sandbox" ("test" is also accepted as a sandbox
	// alias). Must match the APIKey prefix.
	Environment string
	// IPResolution controls optional customer IP forwarding (defaults to "off").
	IPResolution IPResolutionMode
	// BaseURL overrides DefaultBaseURL (for loopback fakes in tests/local dev).
	BaseURL string
	// Timeout bounds outbound requests; defaults to taxhttp.DefaultTimeout.
	Timeout time.Duration
	// Policy enforces outbound SSRF safety; zero value is strict public-unicast.
	Policy httpx.Policy
	// Transport optionally overrides the underlying http.RoundTripper.
	Transport http.RoundTripper
	// AllowInsecureLoopback permits http:// loopback BaseURL in tests/local dev.
	AllowInsecureLoopback bool
}

// Client implements billing.TaxCalculator against Numeral's tax API.
// It is safe for concurrent use.
type Client struct {
	http         *taxhttp.Client
	apiKey       string
	environment  string
	ipResolution IPResolutionMode
}

var _ billing.TaxCalculator = (*Client)(nil)

// NewClient constructs a hardened Numeral tax calculator client after
// validating API key prefix/environment alignment and IP resolution settings.
func NewClient(cfg Config) (*Client, error) {
	if err := ValidateAPIKey(cfg.Environment, cfg.APIKey); err != nil {
		return nil, err
	}
	ipMode, err := ValidateIPResolution(string(cfg.IPResolution))
	if err != nil {
		return nil, fmt.Errorf("numeral: %w", err)
	}
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	httpClient, err := taxhttp.NewClient(taxhttp.Config{
		Provider:              providerName,
		BaseURL:               baseURL,
		Timeout:               cfg.Timeout,
		Policy:                cfg.Policy,
		Transport:             cfg.Transport,
		AllowInsecureLoopback: cfg.AllowInsecureLoopback,
		UserAgent:             "openrails-numeral/1",
	})
	if err != nil {
		return nil, err
	}
	env := strings.ToLower(strings.TrimSpace(cfg.Environment))
	if env == "" {
		env = "live"
	}
	return &Client{
		http:         httpClient,
		apiKey:       strings.TrimSpace(cfg.APIKey),
		environment:  env,
		ipResolution: ipMode,
	}, nil
}

func (c *Client) headers() map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + c.apiKey,
		"X-API-Version": APIVersion,
	}
}

func (c *Client) doJSON(ctx context.Context, req taxhttp.Request, out any) error {
	req.Headers = c.headers()
	err := c.http.DoJSON(ctx, req, out)
	if err != nil {
		c.scrubError(err)
	}
	return err
}

func (c *Client) scrubError(err error) {
	var te *taxhttp.Error
	if !errors.As(err, &te) || te == nil || c.apiKey == "" {
		return
	}
	if strings.Contains(te.Message, c.apiKey) || containsKeyPrefix(te.Message) {
		te.Message = ""
	}
	if strings.Contains(te.Code, c.apiKey) || containsKeyPrefix(te.Code) {
		te.Code = ""
	}
}

func containsKeyPrefix(s string) bool {
	return strings.Contains(s, KeyPrefixLive) || strings.Contains(s, KeyPrefixSandbox)
}

// Wire types for Numeral API (X-API-Version: 2026-03-01).

type calculationRequest struct {
	Customer     customerPayload     `json:"customer"`
	OrderDetails orderDetailsPayload `json:"order_details"`
}

type customerPayload struct {
	ReferenceCustomerID string          `json:"reference_customer_id,omitempty"`
	Name                string          `json:"name,omitempty"`
	Email               string          `json:"email,omitempty"`
	Address             *addressPayload `json:"address,omitempty"`
	IP                  *ipPayload      `json:"ip,omitempty"`
	TaxID               *taxIDPayload   `json:"tax_id,omitempty"`
	TaxExemption        string          `json:"tax_exemption,omitempty"`
}

type addressPayload struct {
	AddressLine1      string `json:"address_line_1,omitempty"`
	AddressLine2      string `json:"address_line_2,omitempty"`
	AddressCity       string `json:"address_city,omitempty"`
	AddressProvince   string `json:"address_province,omitempty"`
	AddressPostalCode string `json:"address_postal_code,omitempty"`
	AddressCountry    string `json:"address_country"`
	AddressType       string `json:"address_type,omitempty"`
}

type ipPayload struct {
	Value      string `json:"value"`
	Resolution string `json:"resolution"`
}

type taxIDPayload struct {
	Type  string `json:"type,omitempty"`
	Value string `json:"value"`
}

type orderDetailsPayload struct {
	CustomerCurrencyCode string            `json:"customer_currency_code"`
	TaxIncludedInAmount  bool              `json:"tax_included_in_amount"`
	OrderDate            string            `json:"order_date,omitempty"`
	ShippingAmount       int64             `json:"shipping_amount,omitempty"`
	ShippingTaxCode      string            `json:"shipping_tax_code,omitempty"`
	LineItems            []lineItemPayload `json:"line_items"`
}

type lineItemPayload struct {
	ReferenceLineItemID  string `json:"reference_line_item_id"`
	ReferenceProductID   string `json:"reference_product_id,omitempty"`
	ReferenceProductName string `json:"reference_product_name,omitempty"`
	ProductTaxCode       string `json:"product_tax_code,omitempty"`
	Amount               int64  `json:"amount"`
	Quantity             int    `json:"quantity"`
}

type calculationResponse struct {
	ID                       string                `json:"id"`
	CalculationID            string                `json:"calculation_id"`
	CustomerCurrencyCode     string                `json:"customer_currency_code"`
	TotalAmountExcludingTax  int64                 `json:"total_amount_excluding_tax"`
	TotalAmountIncludingTax  int64                 `json:"total_amount_including_tax"`
	TotalTaxAmount           int64                 `json:"total_tax_amount"`
	ShippingTaxAmount        int64                 `json:"shipping_tax_amount"`
	TaxIncludedInAmount      *bool                 `json:"tax_included_in_amount"`
	TaxabilityReason         string                `json:"taxability_reason"`
	ExemptionReason          string                `json:"exemption_reason"`
	LineItems                []calculationLineResp `json:"line_items"`
	ShippingTaxJurisdictions []taxJurisdictionResp `json:"shipping_tax_jurisdictions"`
}

type calculationLineResp struct {
	LineItemID          string                 `json:"line_item_id"`
	ReferenceLineItemID string                 `json:"reference_line_item_id"`
	Quantity            int                    `json:"quantity"`
	Amount              *int64                 `json:"amount"`
	TaxableAmount       *int64                 `json:"taxable_amount"`
	TaxAmount           int64                  `json:"tax_amount"`
	TaxRate             float64                `json:"tax_rate"`
	TaxType             string                 `json:"tax_type"`
	TaxabilityReason    string                 `json:"taxability_reason"`
	ExemptionReason     string                 `json:"exemption_reason"`
	IsShipping          bool                   `json:"is_shipping"`
	Product             *calculationProductRef `json:"product"`
	TaxJurisdictions    []taxJurisdictionResp  `json:"tax_jurisdictions"`
}

type calculationProductRef struct {
	ReferenceLineItemID  string `json:"reference_line_item_id"`
	ReferenceProductID   string `json:"reference_product_id"`
	ReferenceProductName string `json:"reference_product_name"`
	ProductTaxCode       string `json:"product_tax_code"`
}

type taxJurisdictionResp struct {
	JurisdictionName string  `json:"jurisdiction_name"`
	RateType         string  `json:"rate_type"`
	TaxType          string  `json:"tax_type"`
	TaxRate          float64 `json:"tax_rate"`
	TaxAmount        *int64  `json:"tax_amount"`
	FeeAmount        int64   `json:"fee_amount"`
	TaxabilityReason string  `json:"taxability_reason"`
}

type transactionRequest struct {
	CalculationID    string               `json:"calculation_id,omitempty"`
	ReferenceOrderID string               `json:"reference_order_id"`
	TransactionDate  string               `json:"transaction_date,omitempty"`
	Customer         *customerPayload     `json:"customer,omitempty"`
	OrderDetails     *orderDetailsPayload `json:"order_details,omitempty"`
}

type transactionRecord struct {
	ID               string `json:"id"`
	TransactionID    string `json:"transaction_id"`
	ReferenceOrderID string `json:"reference_order_id"`
}

type transactionLookupResponse struct {
	ID               string              `json:"id"`
	TransactionID    string              `json:"transaction_id"`
	ReferenceOrderID string              `json:"reference_order_id"`
	Transaction      *transactionRecord  `json:"transaction"`
	Data             []transactionRecord `json:"data"`
	Transactions     []transactionRecord `json:"transactions"`
}

type refundRequest struct {
	TransactionID     string           `json:"transaction_id,omitempty"`
	ReferenceOrderID  string           `json:"reference_order_id,omitempty"`
	ReferenceRefundID string           `json:"reference_refund_id"`
	Type              string           `json:"type"`
	Reason            string           `json:"reason,omitempty"`
	RefundedAt        string           `json:"refunded_at,omitempty"`
	CurrencyCode      string           `json:"currency_code"`
	Amount            int64            `json:"amount,omitempty"`
	TaxAmount         int64            `json:"tax_amount,omitempty"`
	ShippingAmount    int64            `json:"shipping_amount,omitempty"`
	ShippingTaxAmount int64            `json:"shipping_tax_amount,omitempty"`
	LineItems         []refundLineItem `json:"line_items,omitempty"`
}

type refundLineItem struct {
	ReferenceLineItemID string `json:"reference_line_item_id"`
	ReferenceProductID  string `json:"reference_product_id,omitempty"`
	Quantity            int    `json:"quantity,omitempty"`
	Amount              int64  `json:"amount"`
	TaxAmount           int64  `json:"tax_amount,omitempty"`
}

type refundResponse struct {
	ID         string `json:"id"`
	RefundID   string `json:"refund_id"`
	ReversalID string `json:"reversal_id"`
}

// Calculate invokes POST /tax/calculations and converts Numeral's minor-unit
// response into a vendor-neutral billing.TaxCalculationResult.
func (c *Client) Calculate(ctx context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
	if c == nil || c.http == nil {
		return billing.TaxCalculationResult{}, &taxhttp.Error{
			Provider:  providerName,
			Operation: "calculate",
			Message:   "client not initialized",
			Retryable: false,
		}
	}
	units, err := resolveCurrencyUnits(req.Currency, "calculate")
	if err != nil {
		return billing.TaxCalculationResult{}, err
	}
	payload, lineInputMinor, refLinePos, linePosOrder, shipMinor, err := c.buildCalculationRequest(req, units)
	if err != nil {
		return billing.TaxCalculationResult{}, err
	}

	var resp calculationResponse
	if err := c.doJSON(ctx, taxhttp.Request{
		Operation: "calculate",
		Method:    http.MethodPost,
		Path:      "/tax/calculations",
		Body:      payload,
	}, &resp); err != nil {
		return billing.TaxCalculationResult{}, err
	}

	return parseCalculationResponse(req, resp, units, lineInputMinor, refLinePos, linePosOrder, shipMinor)
}

// Commit invokes POST /tax/transactions to record a finalized invoice with
// Numeral.
//
// If req.CalculationID is empty and the invoice carries frozen line items or
// shipping, Commit computes a fresh calculation up front before committing.
// If Numeral reports that a stored calculation_id has expired or is no longer
// found (for example after a delayed retry), Commit automatically recalculates
// once using the invoice's frozen details and retries POST /tax/transactions
// with an idempotency key scoped to the fresh calculation_id.
// If Numeral responds with HTTP 409 Conflict for an already-committed order,
// Commit recovers idempotently by looking up the matching transaction for
// reference_order_id.
func (c *Client) Commit(ctx context.Context, req billing.TaxCommitRequest) (billing.TaxCommitResult, error) {
	if c == nil || c.http == nil {
		return billing.TaxCommitResult{}, &taxhttp.Error{
			Provider:  providerName,
			Operation: "commit",
			Message:   "client not initialized",
			Retryable: false,
		}
	}
	if req.InvoiceID.IsZero() {
		return billing.TaxCommitResult{}, &taxhttp.Error{
			Provider:  providerName,
			Operation: "commit",
			Code:      "missing_invoice_id",
			Message:   "invoice_id is required",
			Retryable: false,
		}
	}
	units, err := resolveCurrencyUnits(req.Currency, "commit")
	if err != nil {
		return billing.TaxCommitResult{}, err
	}

	baseIdemKey := "openrails:tax_commit:" + req.InvoiceID.String()
	refOrderID := "inv_" + req.InvoiceID.String()
	calcID := strings.TrimSpace(req.CalculationID)
	idemKey := baseIdemKey
	wasFreshCalc := false

	if calcID == "" {
		hasFrozenInputs := len(req.Lines) > 0 || strings.TrimSpace(string(req.ShippingAmount)) != ""
		if !hasFrozenInputs {
			return billing.TaxCommitResult{}, &taxhttp.Error{
				Provider:  providerName,
				Operation: "commit",
				Code:      "missing_calculation_id",
				Message:   "calculation_id is required when commit has no lines or shipping",
				Retryable: false,
			}
		}
		freshID, recalcErr := c.recalculateForCommit(ctx, req)
		if recalcErr != nil {
			return billing.TaxCommitResult{}, recalcErr
		}
		calcID = freshID
		idemKey = baseIdemKey + ":recalc:" + freshID
		wasFreshCalc = true
	}

	txReq, err := c.buildTransactionRequest(req, units, calcID)
	if err != nil {
		return billing.TaxCommitResult{}, err
	}

	var resp transactionRecord
	err = c.doJSON(ctx, taxhttp.Request{
		Operation:      "commit",
		Method:         http.MethodPost,
		Path:           "/tax/transactions",
		Body:           txReq,
		IdempotencyKey: idemKey,
	}, &resp)
	if err != nil && !wasFreshCalc && isExpiredCalculationError(err) {
		freshID, recalcErr := c.recalculateForCommit(ctx, req)
		if recalcErr != nil {
			return billing.TaxCommitResult{}, recalcErr
		}
		txReq.CalculationID = freshID
		resp = transactionRecord{}
		err = c.doJSON(ctx, taxhttp.Request{
			Operation:      "commit",
			Method:         http.MethodPost,
			Path:           "/tax/transactions",
			Body:           txReq,
			IdempotencyKey: baseIdemKey + ":recalc:" + freshID,
		}, &resp)
	}
	if err != nil {
		if isConflictError(err) {
			if existingID, ok := c.recoverExistingTransaction(ctx, refOrderID); ok {
				return billing.TaxCommitResult{TransactionID: existingID}, nil
			}
		}
		return billing.TaxCommitResult{}, err
	}
	txnID := cleanText(firstNonEmpty(resp.ID, resp.TransactionID), 256)
	if txnID == "" {
		return billing.TaxCommitResult{}, &taxhttp.Error{
			Provider:  providerName,
			Operation: "commit",
			Code:      "invalid_response",
			Message:   "empty transaction id in commit response",
			Retryable: false,
		}
	}
	return billing.TaxCommitResult{TransactionID: txnID}, nil
}

func (c *Client) recalculateForCommit(ctx context.Context, req billing.TaxCommitRequest) (string, error) {
	recalcRes, err := c.Calculate(ctx, buildRecalcRequestFromCommit(req))
	if err != nil {
		return "", err
	}
	freshID := cleanText(recalcRes.CalculationID, 256)
	if freshID == "" {
		return "", &taxhttp.Error{
			Provider:  providerName,
			Operation: "commit",
			Code:      "missing_calculation_id",
			Message:   "recalculation returned empty calculation_id",
			Retryable: false,
		}
	}
	return freshID, nil
}

func (c *Client) recoverExistingTransaction(ctx context.Context, refOrderID string) (string, bool) {
	var lookup transactionLookupResponse
	err := c.doJSON(ctx, taxhttp.Request{
		Operation: "commit",
		Method:    http.MethodGet,
		Path:      "/tax/transactions?reference_order_id=" + url.QueryEscape(refOrderID),
	}, &lookup)
	if err != nil {
		return "", false
	}
	matchRecord := func(rec transactionRecord, requireExplicitOrderMatch bool) (string, bool) {
		id := cleanText(firstNonEmpty(rec.ID, rec.TransactionID), 256)
		if id == "" {
			return "", false
		}
		gotRef := strings.TrimSpace(rec.ReferenceOrderID)
		if gotRef != "" {
			if gotRef != refOrderID {
				return "", false
			}
			return id, true
		}
		if requireExplicitOrderMatch {
			return "", false
		}
		return id, true
	}
	if lookup.Transaction != nil {
		if id, ok := matchRecord(*lookup.Transaction, false); ok {
			return id, true
		}
	}
	if id, ok := matchRecord(transactionRecord{
		ID:               lookup.ID,
		TransactionID:    lookup.TransactionID,
		ReferenceOrderID: lookup.ReferenceOrderID,
	}, false); ok {
		return id, true
	}
	for _, rec := range lookup.Data {
		if id, ok := matchRecord(rec, true); ok {
			return id, true
		}
	}
	for _, rec := range lookup.Transactions {
		if id, ok := matchRecord(rec, true); ok {
			return id, true
		}
	}
	return "", false
}

func isConflictError(err error) bool {
	var te *taxhttp.Error
	return errors.As(err, &te) && te != nil && te.StatusCode == http.StatusConflict
}

// Reverse invokes POST /tax/refunds to record an invoice void, full refund, or
// partial credit note adjustment against a previously committed transaction.
func (c *Client) Reverse(ctx context.Context, req billing.TaxReversalRequest) (billing.TaxReversalResult, error) {
	if c == nil || c.http == nil {
		return billing.TaxReversalResult{}, &taxhttp.Error{
			Provider:  providerName,
			Operation: "reverse",
			Message:   "client not initialized",
			Retryable: false,
		}
	}
	ref := strings.TrimSpace(req.Reference)
	if ref == "" {
		return billing.TaxReversalResult{}, &taxhttp.Error{
			Provider:  providerName,
			Operation: "reverse",
			Code:      "missing_reference",
			Message:   "reversal reference is required",
			Retryable: false,
		}
	}
	if strings.TrimSpace(req.ExternalTransactionID) == "" && req.InvoiceID.IsZero() {
		return billing.TaxReversalResult{}, &taxhttp.Error{
			Provider:  providerName,
			Operation: "reverse",
			Code:      "missing_transaction_ref",
			Message:   "external_transaction_id or invoice_id is required",
			Retryable: false,
		}
	}
	units, err := resolveCurrencyUnits(req.Currency, "reverse")
	if err != nil {
		return billing.TaxReversalResult{}, err
	}

	payload, err := buildRefundRequest(req, ref, units)
	if err != nil {
		return billing.TaxReversalResult{}, err
	}

	var resp refundResponse
	if err := c.doJSON(ctx, taxhttp.Request{
		Operation:      "reverse",
		Method:         http.MethodPost,
		Path:           "/tax/refunds",
		Body:           payload,
		IdempotencyKey: reverseIdempotencyKey(req, ref),
	}, &resp); err != nil {
		return billing.TaxReversalResult{}, err
	}
	revID := cleanText(firstNonEmpty(resp.ID, resp.RefundID, resp.ReversalID), 256)
	if revID == "" {
		return billing.TaxReversalResult{}, &taxhttp.Error{
			Provider:  providerName,
			Operation: "reverse",
			Code:      "invalid_response",
			Message:   "empty refund id in reversal response",
			Retryable: false,
		}
	}
	return billing.TaxReversalResult{ReversalID: revID}, nil
}

func reverseIdempotencyKey(req billing.TaxReversalRequest, ref string) string {
	parts := []string{"openrails", "tax_reverse"}
	if !req.MerchantID.IsZero() {
		parts = append(parts, req.MerchantID.String())
	}
	if !req.InvoiceID.IsZero() {
		parts = append(parts, req.InvoiceID.String())
	}
	parts = append(parts, ref)
	return strings.Join(parts, ":")
}

func resolveCurrencyUnits(cur catalog.Currency, op string) (catalog.CurrencyUnits, error) {
	units, ok := cur.Units()
	if !ok {
		return catalog.CurrencyUnits{}, &taxhttp.Error{
			Provider:  providerName,
			Operation: op,
			Code:      "unsupported_currency",
			Message:   fmt.Sprintf("unsupported currency %q", strings.TrimSpace(string(cur))),
			Retryable: false,
		}
	}
	return units, nil
}

// normalizeLinePositions assigns each line a unique non-negative position.
// When clampToLen is true (Calculate), positions are strictly bounded to
// [0, len(positions)) so LinePosition always satisfies tax.Engine invariants.
func normalizeLinePositions(rawPositions []int, clampToLen bool) []int {
	n := len(rawPositions)
	out := make([]int, n)
	used := make(map[int]bool, n)
	for i, raw := range rawPositions {
		pos := raw
		if pos < 0 || (clampToLen && pos >= n) || used[pos] {
			pos = i
			if used[pos] {
				for cand := 0; ; cand++ {
					if !used[cand] {
						pos = cand
						break
					}
				}
			}
		}
		used[pos] = true
		out[i] = pos
	}
	return out
}

func (c *Client) buildCalculationRequest(
	req billing.TaxCalculationRequest,
	units catalog.CurrencyUnits,
) (calculationRequest, map[int]int64, map[string]int, []int, int64, error) {
	customer := c.buildCustomerPayload(
		req.CustomerID,
		req.CustomerName,
		req.CustomerEmail,
		req.Address,
		req.CustomerIP,
		req.CustomerTaxID,
		req.TaxExempt,
	)

	rawPositions := make([]int, len(req.Lines))
	for i, line := range req.Lines {
		rawPositions[i] = line.Position
	}
	positions := normalizeLinePositions(rawPositions, true)

	lineInputMinor := make(map[int]int64, len(req.Lines))
	refLinePos := make(map[string]int, len(req.Lines))
	items := make([]lineItemPayload, 0, len(req.Lines))
	for i, line := range req.Lines {
		amtMinor, err := parseNonNegativeMinor(line.Amount, units.MinorDecimals, "calculate", "line amount")
		if err != nil {
			return calculationRequest{}, nil, nil, nil, 0, err
		}
		pos := positions[i]
		refID := fmt.Sprintf("line_%d", pos)
		lineInputMinor[pos] = amtMinor
		refLinePos[refID] = pos

		qty := line.Quantity
		if qty <= 0 {
			qty = 1
		}
		prodID := strings.TrimSpace(line.ProductKey)
		if prodID == "" && !line.ProductID.IsZero() {
			prodID = line.ProductID.String()
		}
		items = append(items, lineItemPayload{
			ReferenceLineItemID:  refID,
			ReferenceProductID:   prodID,
			ReferenceProductName: strings.TrimSpace(line.Description),
			ProductTaxCode:       strings.TrimSpace(line.TaxCode),
			Amount:               amtMinor,
			Quantity:             qty,
		})
	}

	var shipMinor int64
	if strings.TrimSpace(string(req.ShippingAmount)) != "" {
		v, err := parseNonNegativeMinor(req.ShippingAmount, units.MinorDecimals, "calculate", "shipping amount")
		if err != nil {
			return calculationRequest{}, nil, nil, nil, 0, err
		}
		shipMinor = v
	}

	order := orderDetailsPayload{
		CustomerCurrencyCode: string(units.Code),
		TaxIncludedInAmount:  req.Behavior == billing.TaxBehaviorInclusive,
		ShippingAmount:       shipMinor,
		LineItems:            items,
	}
	if shipMinor > 0 {
		order.ShippingTaxCode = strings.TrimSpace(req.ShippingTaxCode)
	}
	if !req.CalculatedAt.IsZero() {
		order.OrderDate = req.CalculatedAt.UTC().Format(time.RFC3339)
	}

	return calculationRequest{
		Customer:     customer,
		OrderDetails: order,
	}, lineInputMinor, refLinePos, positions, shipMinor, nil
}

func (c *Client) buildCustomerPayload(
	customerID billing.CustomerID,
	name, email string,
	addr *billing.TaxAddress,
	customerIP string,
	taxID *billing.TaxID,
	exempt billing.TaxExempt,
) customerPayload {
	cp := customerPayload{
		Name:  strings.TrimSpace(name),
		Email: strings.TrimSpace(email),
	}
	if !customerID.IsZero() {
		cp.ReferenceCustomerID = customerID.String()
	}
	if addr != nil && strings.TrimSpace(addr.Country) != "" {
		cp.Address = &addressPayload{
			AddressLine1:      strings.TrimSpace(addr.Line1),
			AddressLine2:      strings.TrimSpace(addr.Line2),
			AddressCity:       strings.TrimSpace(addr.City),
			AddressProvince:   strings.TrimSpace(addr.State),
			AddressPostalCode: strings.TrimSpace(addr.PostalCode),
			AddressCountry:    strings.ToUpper(strings.TrimSpace(addr.Country)),
			AddressType:       "shipping",
		}
	}
	if ip := strings.TrimSpace(customerIP); ip != "" && c.shouldSendIP(cp.Address) {
		cp.IP = &ipPayload{
			Value:      ip,
			Resolution: string(c.ipResolution),
		}
	}
	if taxID != nil && strings.TrimSpace(taxID.Value) != "" {
		cp.TaxID = &taxIDPayload{
			Type:  strings.TrimSpace(taxID.Type),
			Value: strings.TrimSpace(taxID.Value),
		}
	}
	switch exempt {
	case billing.TaxExemptExempt:
		cp.TaxExemption = "exempt"
	case billing.TaxExemptReverse:
		cp.TaxExemption = "reverse_charge"
	}
	return cp
}

func (c *Client) shouldSendIP(addr *addressPayload) bool {
	switch c.ipResolution {
	case IPResolutionLenient:
		return true
	case IPResolutionStrict:
		return addr == nil || isIncompleteAddress(addr)
	default:
		return false
	}
}

func isIncompleteAddress(addr *addressPayload) bool {
	if addr == nil || strings.TrimSpace(addr.AddressCountry) == "" {
		return true
	}
	switch addr.AddressCountry {
	case "US", "CA":
		return strings.TrimSpace(addr.AddressPostalCode) == ""
	default:
		return false
	}
}

func (c *Client) buildTransactionRequest(
	req billing.TaxCommitRequest,
	units catalog.CurrencyUnits,
	calcID string,
) (transactionRequest, error) {
	customer := c.buildCustomerPayload(
		req.CustomerID,
		req.CustomerName,
		req.CustomerEmail,
		req.Address,
		"",
		req.CustomerTaxID,
		req.TaxExempt,
	)

	rawPositions := make([]int, len(req.Lines))
	for i, line := range req.Lines {
		rawPositions[i] = line.Position
	}
	positions := normalizeLinePositions(rawPositions, true)

	items := make([]lineItemPayload, 0, len(req.Lines))
	for i, line := range req.Lines {
		amtDec := line.TaxableAmount
		if strings.TrimSpace(string(amtDec)) == "" {
			amtDec = line.Subtotal
		}
		amtMinor, err := parseNonNegativeMinor(amtDec, units.MinorDecimals, "commit", "line amount")
		if err != nil {
			return transactionRequest{}, err
		}
		qty := line.Quantity
		if qty <= 0 {
			qty = 1
		}
		prodID := strings.TrimSpace(line.ProductKey)
		if prodID == "" && line.ProductID != nil && !line.ProductID.IsZero() {
			prodID = line.ProductID.String()
		}
		items = append(items, lineItemPayload{
			ReferenceLineItemID:  fmt.Sprintf("line_%d", positions[i]),
			ReferenceProductID:   prodID,
			ReferenceProductName: strings.TrimSpace(line.Description),
			ProductTaxCode:       strings.TrimSpace(line.TaxCode),
			Amount:               amtMinor,
			Quantity:             qty,
		})
	}

	var shipMinor int64
	if strings.TrimSpace(string(req.ShippingAmount)) != "" {
		v, err := parseNonNegativeMinor(req.ShippingAmount, units.MinorDecimals, "commit", "shipping amount")
		if err != nil {
			return transactionRequest{}, err
		}
		shipMinor = v
	}

	txDate := ""
	if !req.CommittedAt.IsZero() {
		txDate = req.CommittedAt.UTC().Format(time.RFC3339)
	}
	order := &orderDetailsPayload{
		CustomerCurrencyCode: string(units.Code),
		TaxIncludedInAmount:  req.Behavior == billing.TaxBehaviorInclusive,
		OrderDate:            txDate,
		ShippingAmount:       shipMinor,
		LineItems:            items,
	}
	if shipMinor > 0 {
		order.ShippingTaxCode = strings.TrimSpace(req.ShippingTaxCode)
	}

	return transactionRequest{
		CalculationID:    calcID,
		ReferenceOrderID: "inv_" + req.InvoiceID.String(),
		TransactionDate:  txDate,
		Customer:         &customer,
		OrderDetails:     order,
	}, nil
}

func buildRecalcRequestFromCommit(req billing.TaxCommitRequest) billing.TaxCalculationRequest {
	behavior := req.Behavior
	if behavior == "" {
		behavior = billing.TaxBehaviorExclusive
	}
	rawPositions := make([]int, len(req.Lines))
	for i, l := range req.Lines {
		rawPositions[i] = l.Position
	}
	positions := normalizeLinePositions(rawPositions, true)

	lines := make([]billing.TaxCalculationLine, 0, len(req.Lines))
	for i, l := range req.Lines {
		qty := l.Quantity
		if qty <= 0 {
			qty = 1
		}
		amt := l.TaxableAmount
		if strings.TrimSpace(string(amt)) == "" {
			amt = l.Subtotal
		}
		cl := billing.TaxCalculationLine{
			Position:    positions[i],
			ProductKey:  strings.TrimSpace(l.ProductKey),
			TaxCode:     strings.TrimSpace(l.TaxCode),
			Description: l.Description,
			Quantity:    qty,
			Amount:      amt,
		}
		if l.ProductID != nil {
			cl.ProductID = *l.ProductID
		}
		if l.PriceID != nil {
			cl.PriceID = *l.PriceID
		}
		lines = append(lines, cl)
	}
	return billing.TaxCalculationRequest{
		MerchantID:         req.MerchantID,
		CustomerID:         req.CustomerID,
		Currency:           req.Currency,
		SettlementCurrency: req.SettlementCurrency,
		Valuation:          req.Valuation,
		CalculatedAt:       req.CommittedAt,
		CustomerName:       req.CustomerName,
		CustomerEmail:      req.CustomerEmail,
		Address:            req.Address,
		CustomerTaxID:      req.CustomerTaxID,
		TaxExempt:          req.TaxExempt,
		Behavior:           behavior,
		ShippingAmount:     req.ShippingAmount,
		ShippingTaxCode:    strings.TrimSpace(req.ShippingTaxCode),
		Lines:              lines,
	}
}

func isSyntheticShippingReversalLine(l billing.TaxReversalLine) bool {
	return l.InvoiceLineID == nil && l.ProductID == nil && strings.EqualFold(strings.TrimSpace(l.Description), "shipping")
}

func buildRefundRequest(req billing.TaxReversalRequest, ref string, units catalog.CurrencyUnits) (refundRequest, error) {
	isFull := req.IsVoid || req.IsFull
	refundType := "partial"
	if isFull {
		refundType = "full"
	}

	var grossAmountMinor int64
	hasGrossAmount := strings.TrimSpace(string(req.Amount)) != ""
	if hasGrossAmount {
		v, err := parseNonNegativeMinor(req.Amount, units.MinorDecimals, "reverse", "amount")
		if err != nil {
			return refundRequest{}, err
		}
		grossAmountMinor = v
	}
	var subtotalMinor int64
	hasSubtotal := strings.TrimSpace(string(req.Subtotal)) != ""
	if hasSubtotal {
		v, err := parseNonNegativeMinor(req.Subtotal, units.MinorDecimals, "reverse", "subtotal")
		if err != nil {
			return refundRequest{}, err
		}
		subtotalMinor = v
	}
	var exclTaxMinor int64
	if strings.TrimSpace(string(req.TaxAmount)) != "" {
		v, err := parseNonNegativeMinor(req.TaxAmount, units.MinorDecimals, "reverse", "tax_amount")
		if err != nil {
			return refundRequest{}, err
		}
		exclTaxMinor = v
	}
	var inclTaxMinor int64
	if strings.TrimSpace(string(req.TaxInclusiveAmount)) != "" {
		v, err := parseNonNegativeMinor(req.TaxInclusiveAmount, units.MinorDecimals, "reverse", "tax_inclusive_amount")
		if err != nil {
			return refundRequest{}, err
		}
		inclTaxMinor = v
	}

	inclusive := req.Behavior == billing.TaxBehaviorInclusive || (exclTaxMinor == 0 && inclTaxMinor > 0)
	taxMinor := exclTaxMinor
	if inclusive && inclTaxMinor > 0 {
		taxMinor = inclTaxMinor
	}

	var lines []refundLineItem
	var lineAmountSum int64
	var shipAmountMinor int64
	var shipTaxMinor int64
	// For full reversals/voids, omit line_items so Numeral reverses the entire
	// original transaction without emitting synthetic shipping line_N items.
	if !isFull && len(req.Lines) > 0 {
		nonShipLines := make([]billing.TaxReversalLine, 0, len(req.Lines))
		for _, l := range req.Lines {
			if isSyntheticShippingReversalLine(l) {
				subMinor, err := parseNonNegativeMinor(l.Subtotal, units.MinorDecimals, "reverse", "shipping subtotal")
				if err != nil {
					return refundRequest{}, err
				}
				ltMinor, err := parseNonNegativeMinor(l.TaxAmount, units.MinorDecimals, "reverse", "shipping tax_amount")
				if err != nil {
					return refundRequest{}, err
				}
				if ltMinor == 0 && strings.TrimSpace(string(l.TaxInclusiveAmount)) != "" {
					ltMinor, err = parseNonNegativeMinor(l.TaxInclusiveAmount, units.MinorDecimals, "reverse", "shipping tax_inclusive_amount")
					if err != nil {
						return refundRequest{}, err
					}
				}
				if err := addInt64Checked(&shipAmountMinor, subMinor, "reverse"); err != nil {
					return refundRequest{}, err
				}
				if err := addInt64Checked(&shipTaxMinor, ltMinor, "reverse"); err != nil {
					return refundRequest{}, err
				}
				continue
			}
			nonShipLines = append(nonShipLines, l)
		}
		rawPositions := make([]int, len(nonShipLines))
		for i, l := range nonShipLines {
			rawPositions[i] = l.Position
		}
		positions := normalizeLinePositions(rawPositions, false)

		if len(nonShipLines) > 0 {
			lines = make([]refundLineItem, 0, len(nonShipLines))
			for i, l := range nonShipLines {
				subMinor, err := parseNonNegativeMinor(l.Subtotal, units.MinorDecimals, "reverse", "line subtotal")
				if err != nil {
					return refundRequest{}, err
				}
				lineTaxMinor, err := parseNonNegativeMinor(l.TaxAmount, units.MinorDecimals, "reverse", "line tax_amount")
				if err != nil {
					return refundRequest{}, err
				}
				if lineTaxMinor == 0 && strings.TrimSpace(string(l.TaxInclusiveAmount)) != "" {
					lineTaxMinor, err = parseNonNegativeMinor(l.TaxInclusiveAmount, units.MinorDecimals, "reverse", "line tax_inclusive_amount")
					if err != nil {
						return refundRequest{}, err
					}
				}
				qty := l.Quantity
				if qty <= 0 {
					qty = 1
				}
				prodID := strings.TrimSpace(l.ProductKey)
				if prodID == "" && l.ProductID != nil && !l.ProductID.IsZero() {
					prodID = l.ProductID.String()
				}
				lines = append(lines, refundLineItem{
					ReferenceLineItemID: fmt.Sprintf("line_%d", positions[i]),
					ReferenceProductID:  prodID,
					Quantity:            qty,
					Amount:              subMinor,
					TaxAmount:           lineTaxMinor,
				})
				if err := addInt64Checked(&lineAmountSum, subMinor, "reverse"); err != nil {
					return refundRequest{}, err
				}
			}
		}
	}

	// Keep top-level refund amount aligned with line_items[].amount semantics:
	// pre-tax subtotal for exclusive transactions, tax-inclusive gross for
	// inclusive transactions.
	var amountMinor int64
	if inclusive {
		switch {
		case hasGrossAmount:
			amountMinor = grossAmountMinor
		case hasSubtotal:
			amountMinor = subtotalMinor
		default:
			amountMinor = lineAmountSum + shipAmountMinor
		}
	} else {
		switch {
		case hasSubtotal:
			amountMinor = subtotalMinor
		case lineAmountSum > 0 || shipAmountMinor > 0:
			amountMinor = lineAmountSum + shipAmountMinor
		case hasGrossAmount && grossAmountMinor >= taxMinor:
			amountMinor = grossAmountMinor - taxMinor
		default:
			amountMinor = grossAmountMinor
		}
	}

	out := refundRequest{
		TransactionID:     strings.TrimSpace(req.ExternalTransactionID),
		ReferenceRefundID: ref,
		Type:              refundType,
		Reason:            strings.TrimSpace(req.Reason),
		CurrencyCode:      string(units.Code),
		Amount:            amountMinor,
		TaxAmount:         taxMinor,
		ShippingAmount:    shipAmountMinor,
		ShippingTaxAmount: shipTaxMinor,
		LineItems:         lines,
	}
	if !req.InvoiceID.IsZero() {
		out.ReferenceOrderID = "inv_" + req.InvoiceID.String()
	}
	if !req.ReversedAt.IsZero() {
		out.RefundedAt = req.ReversedAt.UTC().Format(time.RFC3339)
	}
	return out, nil
}

func isExpiredCalculationError(err error) bool {
	var te *taxhttp.Error
	if !errors.As(err, &te) || te == nil {
		return false
	}
	switch te.StatusCode {
	case http.StatusGone:
		return true
	case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
	default:
		return false
	}
	code := strings.ToLower(strings.TrimSpace(te.Code))
	msg := strings.ToLower(strings.TrimSpace(te.Message))
	combined := code + " " + msg
	if strings.Contains(code, "calculation_expired") ||
		strings.Contains(code, "expired_calculation") ||
		strings.Contains(code, "calculation_not_found") {
		return true
	}
	if te.StatusCode == http.StatusNotFound && code == "not_found" && (msg == "" || strings.Contains(combined, "calculation")) {
		return true
	}
	if strings.Contains(combined, "calculation") &&
		(strings.Contains(combined, "expired") ||
			strings.Contains(combined, "not found") ||
			strings.Contains(combined, "no longer") ||
			strings.Contains(combined, "gone")) {
		return true
	}
	return false
}

func parseCalculationResponse(
	req billing.TaxCalculationRequest,
	resp calculationResponse,
	units catalog.CurrencyUnits,
	lineInputMinor map[int]int64,
	refLinePos map[string]int,
	linePosOrder []int,
	shipMinor int64,
) (billing.TaxCalculationResult, error) {
	if resp.TotalTaxAmount < 0 || resp.ShippingTaxAmount < 0 {
		return billing.TaxCalculationResult{}, &taxhttp.Error{
			Provider:  providerName,
			Operation: "calculate",
			Code:      "invalid_response",
			Message:   "negative tax amount returned",
			Retryable: false,
		}
	}
	inclusive := req.Behavior == billing.TaxBehaviorInclusive
	if resp.TaxIncludedInAmount != nil {
		inclusive = *resp.TaxIncludedInAmount
	}

	country := ""
	if req.Address != nil {
		country = strings.ToUpper(strings.TrimSpace(req.Address.Country))
	}
	scale := units.MinorDecimals
	var lines []billing.TaxCalculatedLine
	var sumTax int64
	hasShippingLine := false
	nonShippingIdx := 0

	for _, item := range resp.LineItems {
		if item.TaxAmount < 0 {
			return billing.TaxCalculationResult{}, &taxhttp.Error{
				Provider:  providerName,
				Operation: "calculate",
				Code:      "invalid_response",
				Message:   "negative line tax amount returned",
				Retryable: false,
			}
		}
		refID := strings.TrimSpace(item.ReferenceLineItemID)
		if refID == "" && item.Product != nil {
			refID = strings.TrimSpace(item.Product.ReferenceLineItemID)
		}

		var linePos *int
		isShipping := item.IsShipping || strings.EqualFold(refID, "shipping")
		if isShipping {
			hasShippingLine = true
		} else {
			if refID != "" {
				if pos, ok := refLinePos[refID]; ok {
					p := pos
					linePos = &p
				}
			} else if nonShippingIdx < len(linePosOrder) {
				p := linePosOrder[nonShippingIdx]
				linePos = &p
			}
			nonShippingIdx++
		}

		taxableMinor := resolveTaxableMinor(item, linePos, lineInputMinor, shipMinor, isShipping, inclusive)
		reason := mapTaxabilityReason(
			firstNonEmpty(item.TaxabilityReason, item.ExemptionReason, resp.TaxabilityReason, resp.ExemptionReason),
			req.TaxExempt,
			item.TaxAmount,
		)
		providerRef := cleanText(item.LineItemID, 256)

		if len(item.TaxJurisdictions) > 0 {
			alloc, err := allocateJurisdictionTax(item.TaxAmount, item.TaxJurisdictions)
			if err != nil {
				return billing.TaxCalculationResult{}, err
			}
			for jIdx, jur := range item.TaxJurisdictions {
				jTax := alloc[jIdx]
				jReason := reason
				if strings.TrimSpace(jur.TaxabilityReason) != "" {
					jReason = mapTaxabilityReason(jur.TaxabilityReason, req.TaxExempt, jTax)
				}
				jType := mapTaxType(firstNonEmpty(jur.TaxType, jur.RateType, item.TaxType), country)
				disp := buildDisplayName(jur.RateType, jur.JurisdictionName, jType, isShipping)
				lines = append(lines, billing.TaxCalculatedLine{
					LinePosition:     linePos,
					DisplayName:      disp,
					Jurisdiction:     cleanText(jur.JurisdictionName, 128),
					TaxType:          jType,
					RatePPM:          rateToPPM(jur.TaxRate),
					Inclusive:        inclusive,
					TaxableAmount:    catalog.FormatDecimal(taxableMinor, scale),
					TaxAmount:        catalog.FormatDecimal(jTax, scale),
					TaxabilityReason: jReason,
					ProviderRef:      providerRef,
				})
				if err := addInt64Checked(&sumTax, jTax, "calculate"); err != nil {
					return billing.TaxCalculationResult{}, err
				}
			}
			continue
		}

		taxType := mapTaxType(item.TaxType, country)
		ratePPM := rateToPPM(item.TaxRate)
		if ratePPM == 0 && item.TaxAmount > 0 && taxableMinor > 0 {
			ratePPM = rateToPPM(float64(item.TaxAmount) / float64(taxableMinor))
		}
		prodName := ""
		if item.Product != nil {
			prodName = item.Product.ReferenceProductName
		}
		disp := buildDisplayName(prodName, "", taxType, isShipping)
		lines = append(lines, billing.TaxCalculatedLine{
			LinePosition:     linePos,
			DisplayName:      disp,
			TaxType:          taxType,
			RatePPM:          ratePPM,
			Inclusive:        inclusive,
			TaxableAmount:    catalog.FormatDecimal(taxableMinor, scale),
			TaxAmount:        catalog.FormatDecimal(item.TaxAmount, scale),
			TaxabilityReason: reason,
			ProviderRef:      providerRef,
		})
		if err := addInt64Checked(&sumTax, item.TaxAmount, "calculate"); err != nil {
			return billing.TaxCalculationResult{}, err
		}
	}

	// Emit explicit shipping tax lines when returned at order level (never
	// double-counting when a shipping line was already present in line_items).
	if resp.ShippingTaxAmount > 0 && !hasShippingLine {
		shipTaxable := shipMinor
		if inclusive && shipTaxable >= resp.ShippingTaxAmount {
			shipTaxable -= resp.ShippingTaxAmount
		}
		if len(resp.ShippingTaxJurisdictions) > 0 {
			alloc, err := allocateJurisdictionTax(resp.ShippingTaxAmount, resp.ShippingTaxJurisdictions)
			if err != nil {
				return billing.TaxCalculationResult{}, err
			}
			for jIdx, jur := range resp.ShippingTaxJurisdictions {
				jTax := alloc[jIdx]
				jType := mapTaxType(firstNonEmpty(jur.TaxType, jur.RateType), country)
				lines = append(lines, billing.TaxCalculatedLine{
					LinePosition:     nil,
					DisplayName:      buildDisplayName(jur.RateType, jur.JurisdictionName, jType, true),
					Jurisdiction:     cleanText(jur.JurisdictionName, 128),
					TaxType:          jType,
					RatePPM:          rateToPPM(jur.TaxRate),
					Inclusive:        inclusive,
					TaxableAmount:    catalog.FormatDecimal(shipTaxable, scale),
					TaxAmount:        catalog.FormatDecimal(jTax, scale),
					TaxabilityReason: mapTaxabilityReason(jur.TaxabilityReason, req.TaxExempt, jTax),
				})
				if err := addInt64Checked(&sumTax, jTax, "calculate"); err != nil {
					return billing.TaxCalculationResult{}, err
				}
			}
		} else {
			taxType := mapTaxType("", country)
			ratePPM := 0
			if shipTaxable > 0 {
				ratePPM = rateToPPM(float64(resp.ShippingTaxAmount) / float64(shipTaxable))
			}
			lines = append(lines, billing.TaxCalculatedLine{
				LinePosition:     nil,
				DisplayName:      "Shipping Tax",
				TaxType:          taxType,
				RatePPM:          ratePPM,
				Inclusive:        inclusive,
				TaxableAmount:    catalog.FormatDecimal(shipTaxable, scale),
				TaxAmount:        catalog.FormatDecimal(resp.ShippingTaxAmount, scale),
				TaxabilityReason: billing.TaxabilityStandard,
			})
			if err := addInt64Checked(&sumTax, resp.ShippingTaxAmount, "calculate"); err != nil {
				return billing.TaxCalculationResult{}, err
			}
		}
		hasShippingLine = true
	}

	// Reconcile against resp.TotalTaxAmount when Numeral returns an order-level
	// total without itemized breakdown or with an unitemized residual.
	if resp.TotalTaxAmount > 0 && sumTax != resp.TotalTaxAmount {
		if sumTax > resp.TotalTaxAmount {
			return billing.TaxCalculationResult{}, &taxhttp.Error{
				Provider:  providerName,
				Operation: "calculate",
				Code:      "invalid_response",
				Message:   "line tax breakdown exceeds total_tax_amount",
				Retryable: false,
			}
		}
		residual := resp.TotalTaxAmount - sumTax
		taxable := resp.TotalAmountExcludingTax
		if taxable <= 0 {
			for _, v := range lineInputMinor {
				if err := addInt64Checked(&taxable, v, "calculate"); err != nil {
					return billing.TaxCalculationResult{}, err
				}
			}
			if err := addInt64Checked(&taxable, shipMinor, "calculate"); err != nil {
				return billing.TaxCalculationResult{}, err
			}
			if inclusive && taxable >= resp.TotalTaxAmount {
				taxable -= resp.TotalTaxAmount
			}
		}
		disp := "Tax"
		if !hasShippingLine && shipMinor > 0 && len(lines) > 0 {
			disp = "Shipping Tax"
			taxable = shipMinor
			if inclusive && taxable >= residual {
				taxable -= residual
			}
		}
		taxType := mapTaxType("", country)
		ratePPM := 0
		if taxable > 0 {
			ratePPM = rateToPPM(float64(residual) / float64(taxable))
		}
		lines = append(lines, billing.TaxCalculatedLine{
			LinePosition:     nil,
			DisplayName:      disp,
			TaxType:          taxType,
			RatePPM:          ratePPM,
			Inclusive:        inclusive,
			TaxableAmount:    catalog.FormatDecimal(taxable, scale),
			TaxAmount:        catalog.FormatDecimal(residual, scale),
			TaxabilityReason: mapTaxabilityReason(firstNonEmpty(resp.TaxabilityReason, resp.ExemptionReason), req.TaxExempt, residual),
		})
		if err := addInt64Checked(&sumTax, residual, "calculate"); err != nil {
			return billing.TaxCalculationResult{}, err
		}
	}

	calcID := cleanText(firstNonEmpty(resp.ID, resp.CalculationID), 256)
	res := billing.TaxCalculationResult{
		CalculationID:      calcID,
		TaxAmount:          "0",
		TaxInclusiveAmount: "0",
		Lines:              lines,
	}
	if inclusive {
		res.TaxInclusiveAmount = catalog.FormatDecimal(sumTax, scale)
	} else {
		res.TaxAmount = catalog.FormatDecimal(sumTax, scale)
	}
	return res, nil
}

func resolveTaxableMinor(
	item calculationLineResp,
	linePos *int,
	lineInputMinor map[int]int64,
	shipMinor int64,
	isShipping bool,
	inclusive bool,
) int64 {
	if item.TaxableAmount != nil && *item.TaxableAmount >= 0 {
		return *item.TaxableAmount
	}
	var base int64
	switch {
	case item.Amount != nil && *item.Amount >= 0:
		base = *item.Amount
	case isShipping:
		base = shipMinor
	case linePos != nil:
		base = lineInputMinor[*linePos]
	}
	if inclusive && base >= item.TaxAmount {
		return base - item.TaxAmount
	}
	return base
}

// allocateJurisdictionTax distributes lineTaxMinor exactly across jurisdictions
// using exact math/big integer arithmetic so sum(out) == lineTaxMinor holds for
// every non-negative int64 with zero floating-point drift.
func allocateJurisdictionTax(lineTaxMinor int64, jurisdictions []taxJurisdictionResp) ([]int64, error) {
	if lineTaxMinor < 0 {
		return nil, &taxhttp.Error{
			Provider:  providerName,
			Operation: "calculate",
			Code:      "invalid_response",
			Message:   "negative line tax_amount returned",
			Retryable: false,
		}
	}
	n := len(jurisdictions)
	out := make([]int64, n)
	if n == 0 {
		return out, nil
	}

	// Validate every jurisdiction entry up front before allocating.
	allExplicit := true
	var explicitSum int64
	explicitOverflow := false
	for i, j := range jurisdictions {
		if j.FeeAmount < 0 {
			return nil, &taxhttp.Error{
				Provider:  providerName,
				Operation: "calculate",
				Code:      "invalid_response",
				Message:   "negative jurisdiction fee_amount returned",
				Retryable: false,
			}
		}
		if j.TaxAmount == nil {
			allExplicit = false
			continue
		}
		if *j.TaxAmount < 0 {
			return nil, &taxhttp.Error{
				Provider:  providerName,
				Operation: "calculate",
				Code:      "invalid_response",
				Message:   "negative jurisdiction tax_amount returned",
				Retryable: false,
			}
		}
		out[i] = *j.TaxAmount
		if !explicitOverflow {
			if *j.TaxAmount > math.MaxInt64-explicitSum {
				explicitOverflow = true
			} else {
				explicitSum += *j.TaxAmount
			}
		}
	}
	if lineTaxMinor == 0 {
		for i := range out {
			out[i] = 0
		}
		return out, nil
	}
	if allExplicit && !explicitOverflow && explicitSum == lineTaxMinor {
		return out, nil
	}

	// Reset and allocate proportionally using exact integer weights in math/big.
	var feeSum int64
	feeExceeds := false
	weights := make([]int64, n)
	weightSum := new(big.Int)
	for i, j := range jurisdictions {
		out[i] = 0
		if j.FeeAmount > 0 && !feeExceeds {
			if j.FeeAmount > lineTaxMinor-feeSum {
				feeExceeds = true
			} else {
				out[i] = j.FeeAmount
				feeSum += j.FeeAmount
			}
		}
		w := rateToWeight(j.TaxRate)
		weights[i] = w
		if w > 0 {
			weightSum.Add(weightSum, big.NewInt(w))
		}
	}
	if feeExceeds {
		for i := range out {
			out[i] = 0
		}
		feeSum = 0
	}
	remTotal := lineTaxMinor - feeSum
	if remTotal == 0 {
		return out, nil
	}
	if weightSum.Sign() <= 0 {
		out[0] += remTotal
		return out, nil
	}

	type remBucket struct {
		idx int
		rem *big.Int
	}
	buckets := make([]remBucket, n)
	remTotalBig := big.NewInt(remTotal)
	var assigned int64
	for i, w := range weights {
		if w <= 0 {
			buckets[i] = remBucket{idx: i, rem: new(big.Int)}
			continue
		}
		num := new(big.Int).Mul(remTotalBig, big.NewInt(w))
		q, rem := new(big.Int).QuoRem(num, weightSum, new(big.Int))
		whole := q.Int64()
		out[i] += whole
		assigned += whole
		buckets[i] = remBucket{idx: i, rem: rem}
	}
	leftover := remTotal - assigned
	sort.SliceStable(buckets, func(a, b int) bool {
		return buckets[a].rem.Cmp(buckets[b].rem) > 0
	})
	for i := int64(0); i < leftover && int(i) < n; i++ {
		out[buckets[i].idx]++
	}
	return out, nil
}

func rateToWeight(rate float64) int64 {
	if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return 0
	}
	if rate >= 1 {
		return rateWeightScale
	}
	w := int64(math.Round(rate * rateWeightScale))
	if w < 0 {
		return 0
	}
	if w > rateWeightScale {
		return rateWeightScale
	}
	return w
}

func addInt64Checked(acc *int64, delta int64, op string) error {
	if delta < 0 || *acc > math.MaxInt64-delta {
		return &taxhttp.Error{
			Provider:  providerName,
			Operation: op,
			Code:      "invalid_response",
			Message:   "tax amount overflows int64",
			Retryable: false,
		}
	}
	*acc += delta
	return nil
}

func parseNonNegativeMinor(d catalog.Decimal, scale int, op, field string) (int64, error) {
	raw := strings.TrimSpace(string(d))
	if raw == "" {
		return 0, nil
	}
	v, err := catalog.Decimal(raw).ParseInt64(scale)
	if err != nil || v < 0 {
		return 0, &taxhttp.Error{
			Provider:  providerName,
			Operation: op,
			Code:      "invalid_amount",
			Message:   fmt.Sprintf("invalid %s", field),
			Retryable: false,
		}
	}
	return v, nil
}

func rateToPPM(rate float64) int {
	if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return 0
	}
	if rate >= 1 {
		return ppmScale
	}
	ppm := int(math.Round(rate * ppmScale))
	if ppm < 0 {
		return 0
	}
	if ppm > ppmScale {
		return ppmScale
	}
	return ppm
}

func mapTaxType(raw, country string) billing.TaxType {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	switch {
	case strings.Contains(upper, "VAT"):
		return billing.TaxTypeVAT
	case strings.Contains(upper, "HST"):
		return billing.TaxTypeHST
	case strings.Contains(upper, "QST"):
		return billing.TaxTypeQST
	case strings.Contains(upper, "PST"):
		return billing.TaxTypePST
	case strings.Contains(upper, "GST"):
		return billing.TaxTypeGST
	case strings.Contains(upper, "SALES"),
		strings.Contains(upper, "STATE"),
		strings.Contains(upper, "COUNTY"),
		strings.Contains(upper, "CITY"),
		strings.Contains(upper, "LOCAL"),
		strings.Contains(upper, "DISTRICT"),
		strings.Contains(upper, "SPECIAL"):
		return billing.TaxTypeSalesTax
	}
	switch strings.ToUpper(strings.TrimSpace(country)) {
	case "US":
		return billing.TaxTypeSalesTax
	case "AU", "NZ", "SG", "IN":
		return billing.TaxTypeGST
	case "GB", "DE", "FR", "ES", "IT", "NL", "IE", "SE", "PL", "BE", "AT", "DK", "FI", "PT", "CZ", "NO", "CH":
		return billing.TaxTypeVAT
	default:
		return billing.TaxTypeOther
	}
}

func mapTaxabilityReason(raw string, exempt billing.TaxExempt, taxMinor int64) billing.TaxabilityReason {
	lower := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.Contains(lower, "reverse"):
		return billing.TaxabilityReverseCharge
	case strings.Contains(lower, "exempt"):
		return billing.TaxabilityExempt
	case strings.Contains(lower, "zero"):
		return billing.TaxabilityZeroRated
	case strings.Contains(lower, "not_subject"),
		strings.Contains(lower, "no_nexus"),
		strings.Contains(lower, "non_taxable"),
		strings.Contains(lower, "nontaxable"),
		strings.Contains(lower, "no_collection"):
		return billing.TaxabilityNotSubjectToTax
	case strings.Contains(lower, "standard"), strings.Contains(lower, "taxable"):
		return billing.TaxabilityStandard
	}
	if taxMinor == 0 {
		switch exempt {
		case billing.TaxExemptReverse:
			return billing.TaxabilityReverseCharge
		case billing.TaxExemptExempt:
			return billing.TaxabilityExempt
		default:
			return billing.TaxabilityNotSubjectToTax
		}
	}
	return billing.TaxabilityStandard
}

func buildDisplayName(rateType, jurisdiction string, taxType billing.TaxType, isShipping bool) string {
	rt := cleanText(rateType, 120)
	jur := cleanText(jurisdiction, 64)
	var name string
	switch {
	case jur != "" && rt != "":
		name = jur + " " + rt
	case rt != "":
		name = rt
	case jur != "":
		name = jur + " " + defaultTaxLabel(taxType)
	default:
		name = defaultTaxLabel(taxType)
	}
	if isShipping && !strings.Contains(strings.ToLower(name), "shipping") {
		name = "Shipping " + name
	}
	name = cleanText(name, 200)
	if name == "" {
		return "Tax"
	}
	return name
}

func defaultTaxLabel(t billing.TaxType) string {
	switch t {
	case billing.TaxTypeSalesTax:
		return "Sales Tax"
	case billing.TaxTypeVAT:
		return "VAT"
	case billing.TaxTypeGST:
		return "GST"
	case billing.TaxTypeHST:
		return "HST"
	case billing.TaxTypePST:
		return "PST"
	case billing.TaxTypeQST:
		return "QST"
	default:
		return "Tax"
	}
}

func cleanText(s string, maxBytes int) string {
	s = strings.Map(func(r rune) rune {
		if r == 0 || r == '\r' || r == '\n' || r == '\t' {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	s = strings.TrimSpace(s)
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	return strings.TrimSpace(s[:n])
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
