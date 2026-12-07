// Package anrok implements a standalone billing.TaxCalculator client for
// Anrok's Seller Transactions API over a hardened taxhttp.Client.
//
// It maps OpenRails tax calculations, invoice commits, and voids/credit-notes/
// refunds onto Anrok's createEphemeral, createOrUpdate, and createNegation
// endpoints with exact base-10 minor-unit arithmetic and zero secret leakage.
package anrok

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/integrations/tax/taxhttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

const (
	// DefaultBaseURL is Anrok's production Seller API base URL.
	DefaultBaseURL = "https://api.anrok.com"
	// ProviderName identifies this adapter in classified taxhttp errors.
	ProviderName = "anrok"

	pathCreateEphemeral = "/v1/seller/transactions/createEphemeral"
	pathCreateOrUpdate  = "/v1/seller/transactions/createOrUpdate"
	pathCreateNegation  = "/v1/seller/transactions/createNegation"

	defaultFallbackProductID  = "default"
	defaultShippingProductID  = "shipping"
	maxTransactionIDTokenSize = 64
)

// Config configures a standalone Anrok billing.TaxCalculator client.
type Config struct {
	// APIKey is the Anrok Seller API Bearer key (required, never logged or echoed).
	APIKey string
	// BaseURL overrides DefaultBaseURL (e.g., for loopback test servers).
	BaseURL string
	// DefaultProductID is used as Anrok productExternalId when a line supplies
	// neither TaxCode nor ProductKey. Falls back to "default" when empty.
	DefaultProductID string
	// ProviderKey is optionally stamped on TaxCalculationResult.ProviderKey.
	ProviderKey string
	// Timeout caps outbound requests (defaults to taxhttp.DefaultTimeout).
	Timeout time.Duration
	// Policy enforces SSRF-safe outbound dialing.
	Policy httpx.Policy
	// Transport optionally overrides the HTTP RoundTripper.
	Transport http.RoundTripper
	// AllowInsecureLoopback permits http:// loopback BaseURLs in tests/local dev.
	AllowInsecureLoopback bool
	// Clock optionally supplies current UTC time when a request omits its
	// timestamp (defaults to time.Now).
	Clock func() time.Time
}

// Client implements billing.TaxCalculator against Anrok's Seller Transactions API.
type Client struct {
	client           *taxhttp.Client
	apiKey           string
	defaultProductID string
	providerKey      string
	clock            func() time.Time
}

var _ billing.TaxCalculator = (*Client)(nil)

// New constructs a standalone Anrok TaxCalculator client.
func New(cfg Config) (*Client, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("anrok: api_key is required")
	}
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	httpClient, err := taxhttp.NewClient(taxhttp.Config{
		Provider:              ProviderName,
		BaseURL:               baseURL,
		Timeout:               cfg.Timeout,
		Policy:                cfg.Policy,
		Transport:             cfg.Transport,
		AllowInsecureLoopback: cfg.AllowInsecureLoopback,
	})
	if err != nil {
		return nil, err
	}
	clockFn := cfg.Clock
	if clockFn == nil {
		clockFn = time.Now
	}
	return &Client{
		client:           httpClient,
		apiKey:           apiKey,
		defaultProductID: strings.TrimSpace(cfg.DefaultProductID),
		providerKey:      strings.TrimSpace(cfg.ProviderKey),
		clock:            clockFn,
	}, nil
}

type anrokAddress struct {
	Country    string `json:"country,omitempty"`
	Region     string `json:"region,omitempty"`
	PostalCode string `json:"postalCode,omitempty"`
	City       string `json:"city,omitempty"`
	Line1      string `json:"line1,omitempty"`
	IPAddress  string `json:"ipAddress,omitempty"`
}

type anrokLineItem struct {
	ID                    string `json:"id"`
	ProductExternalID     string `json:"productExternalId"`
	Amount                int64  `json:"amount"`
	IsTaxIncludedInAmount bool   `json:"isTaxIncludedInAmount"`
	Quantity              string `json:"quantity,omitempty"`
}

type transactionRequest struct {
	ID              string          `json:"id,omitempty"`
	AccountingDate  string          `json:"accountingDate"`
	CurrencyCode    string          `json:"currencyCode"`
	CustomerID      string          `json:"customerId,omitempty"`
	CustomerName    string          `json:"customerName,omitempty"`
	CustomerAddress *anrokAddress   `json:"customerAddress,omitempty"`
	VatID           string          `json:"vatId,omitempty"`
	LineItems       []anrokLineItem `json:"lineItems"`
}

type negationRequest struct {
	OriginalTransactionID string `json:"originalTransactionId"`
	NewTransactionID      string `json:"newTransactionId"`
}

type negationResponse struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
}

type sentLineMeta struct {
	id          string
	linePos     *int
	amountMinor int64
	isShipping  bool
}

func (c *Client) authHeaders() map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + c.apiKey,
	}
}

func (c *Client) accountingDate(ts time.Time) string {
	if ts.IsZero() {
		ts = c.clock()
	}
	return ts.UTC().Format("2006-01-02")
}

func (c *Client) productID(taxCode, productKey string) string {
	if v := strings.TrimSpace(taxCode); v != "" {
		return v
	}
	if v := strings.TrimSpace(productKey); v != "" {
		return v
	}
	if c.defaultProductID != "" {
		return c.defaultProductID
	}
	return defaultFallbackProductID
}

func (c *Client) shippingProductID(shippingTaxCode string) string {
	if v := strings.TrimSpace(shippingTaxCode); v != "" {
		return v
	}
	return defaultShippingProductID
}

func uniqueLineID(prefix string, pos, idx int, seen map[string]bool) string {
	id := fmt.Sprintf("%s-%d", prefix, pos)
	if seen[id] {
		id = fmt.Sprintf("%s-%d-%d", prefix, pos, idx)
	}
	for seen[id] {
		idx++
		id = fmt.Sprintf("%s-%d-%d", prefix, pos, idx)
	}
	seen[id] = true
	return id
}

// Calculate previews tax with Anrok's createEphemeral endpoint without
// persisting a transaction. Customers explicitly marked billing.TaxExemptExempt
// short-circuit to zero tax with TaxabilityExempt breakdown lines.
func (c *Client) Calculate(ctx context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
	cur, scale, err := normalizeCurrency(req.Currency, "calculate")
	if err != nil {
		return billing.TaxCalculationResult{}, err
	}
	inclusive := req.Behavior == billing.TaxBehaviorInclusive

	var (
		lineItems []anrokLineItem
		sentLines []sentLineMeta
		seenIDs   = make(map[string]bool, len(req.Lines)+1)
	)
	for i, line := range req.Lines {
		minor, err := parseNonNegativeMinor(line.Amount, scale, "calculate", fmt.Sprintf("line %d amount", i))
		if err != nil {
			return billing.TaxCalculationResult{}, err
		}
		id := uniqueLineID("line", line.Position, i, seenIDs)
		pos := line.Position
		qty := line.Quantity
		if qty <= 0 {
			qty = 1
		}
		lineItems = append(lineItems, anrokLineItem{
			ID:                    id,
			ProductExternalID:     c.productID(line.TaxCode, line.ProductKey),
			Amount:                minor,
			IsTaxIncludedInAmount: inclusive,
			Quantity:              strconv.Itoa(qty),
		})
		sentLines = append(sentLines, sentLineMeta{
			id:          id,
			linePos:     &pos,
			amountMinor: minor,
		})
	}
	if strings.TrimSpace(string(req.ShippingAmount)) != "" {
		shipMinor, err := parseNonNegativeMinor(req.ShippingAmount, scale, "calculate", "shipping_amount")
		if err != nil {
			return billing.TaxCalculationResult{}, err
		}
		if shipMinor > 0 {
			lineItems = append(lineItems, anrokLineItem{
				ID:                    "shipping",
				ProductExternalID:     c.shippingProductID(req.ShippingTaxCode),
				Amount:                shipMinor,
				IsTaxIncludedInAmount: inclusive,
				Quantity:              "1",
			})
			sentLines = append(sentLines, sentLineMeta{
				id:          "shipping",
				linePos:     nil,
				amountMinor: shipMinor,
				isShipping:  true,
			})
		}
	}

	if len(lineItems) == 0 {
		return billing.TaxCalculationResult{
			ProviderKey:        c.providerKey,
			TaxAmount:          "0",
			TaxInclusiveAmount: "0",
		}, nil
	}

	country := ""
	if req.Address != nil {
		country = strings.ToUpper(strings.TrimSpace(req.Address.Country))
	}

	// Explicit merchant-level tax_exempt = "exempt" short-circuits Calculate to
	// guarantee zero tax even when no certificate has been uploaded in Anrok.
	if req.TaxExempt == billing.TaxExemptExempt {
		lines := make([]billing.TaxCalculatedLine, 0, len(sentLines))
		taxType := inferTaxType("", country)
		for _, sl := range sentLines {
			name := "Tax Exempt"
			if sl.isShipping {
				name = "Shipping Tax Exempt"
			}
			lines = append(lines, billing.TaxCalculatedLine{
				LinePosition:     sl.linePos,
				DisplayName:      name,
				Jurisdiction:     country,
				TaxType:          taxType,
				RatePPM:          0,
				Inclusive:        inclusive,
				TaxableAmount:    catalog.FormatDecimal(sl.amountMinor, scale),
				TaxAmount:        "0",
				TaxabilityReason: billing.TaxabilityExempt,
			})
		}
		return billing.TaxCalculationResult{
			ProviderKey:        c.providerKey,
			TaxAmount:          "0",
			TaxInclusiveAmount: "0",
			Lines:              lines,
		}, nil
	}

	payload := transactionRequest{
		AccountingDate:  c.accountingDate(req.CalculatedAt),
		CurrencyCode:    cur,
		CustomerName:    strings.TrimSpace(req.CustomerName),
		CustomerAddress: buildAddress(req.Address, req.CustomerIP),
		VatID:           extractVatID(req.CustomerTaxID),
		LineItems:       lineItems,
	}
	if !req.CustomerID.IsZero() {
		payload.CustomerID = req.CustomerID.String()
	}

	var resp transactionResponse
	if err := c.client.DoJSON(ctx, taxhttp.Request{
		Operation: "calculate",
		Method:    http.MethodPost,
		Path:      pathCreateEphemeral,
		Body:      payload,
		Headers:   c.authHeaders(),
	}, &resp); err != nil {
		return billing.TaxCalculationResult{}, err
	}

	return parseCalculateResponse(resp, sentLines, scale, inclusive, country, req.TaxExempt, c.providerKey)
}

// Commit records or updates a finalized invoice in Anrok via createOrUpdate
// using the deterministic transaction ID inv_<invoice_uuid>. Invoices explicitly
// marked billing.TaxExemptExempt short-circuit consistently with Calculate.
func (c *Client) Commit(ctx context.Context, req billing.TaxCommitRequest) (billing.TaxCommitResult, error) {
	if req.InvoiceID.IsZero() {
		return billing.TaxCommitResult{}, nonRetryableError("commit", "invoice_id is required")
	}
	txnID := invoiceTransactionID(req.InvoiceID)
	if req.TaxExempt == billing.TaxExemptExempt {
		return billing.TaxCommitResult{TransactionID: "exempt_" + txnID}, nil
	}
	cur, scale, err := normalizeCurrency(req.Currency, "commit")
	if err != nil {
		return billing.TaxCommitResult{}, err
	}
	inclusive := req.Behavior == billing.TaxBehaviorInclusive

	lineItems := make([]anrokLineItem, 0, len(req.Lines)+1)
	seenIDs := make(map[string]bool, len(req.Lines)+1)
	for i, line := range req.Lines {
		rawAmt := line.TaxableAmount
		if strings.TrimSpace(string(rawAmt)) == "" {
			rawAmt = line.Subtotal
		}
		minor, err := parseNonNegativeMinor(rawAmt, scale, "commit", fmt.Sprintf("line %d amount", i))
		if err != nil {
			return billing.TaxCommitResult{}, err
		}
		qty := line.Quantity
		if qty <= 0 {
			qty = 1
		}
		lineItems = append(lineItems, anrokLineItem{
			ID:                    uniqueLineID("line", line.Position, i, seenIDs),
			ProductExternalID:     c.productID(line.TaxCode, line.ProductKey),
			Amount:                minor,
			IsTaxIncludedInAmount: inclusive,
			Quantity:              strconv.Itoa(qty),
		})
	}
	if strings.TrimSpace(string(req.ShippingAmount)) != "" {
		shipMinor, err := parseNonNegativeMinor(req.ShippingAmount, scale, "commit", "shipping_amount")
		if err != nil {
			return billing.TaxCommitResult{}, err
		}
		if shipMinor > 0 {
			lineItems = append(lineItems, anrokLineItem{
				ID:                    "shipping",
				ProductExternalID:     c.shippingProductID(req.ShippingTaxCode),
				Amount:                shipMinor,
				IsTaxIncludedInAmount: inclusive,
				Quantity:              "1",
			})
		}
	}
	if len(lineItems) == 0 {
		subMinor, err := parseOptionalNonNegativeMinor(req.Subtotal, scale, "commit", "subtotal")
		if err != nil {
			return billing.TaxCommitResult{}, err
		}
		discMinor, err := parseOptionalNonNegativeMinor(req.DiscountAmount, scale, "commit", "discount_amount")
		if err != nil {
			return billing.TaxCommitResult{}, err
		}
		netMinor := max(subMinor-discMinor, 0)
		lineItems = append(lineItems, anrokLineItem{
			ID:                    "line-0",
			ProductExternalID:     c.productID("", ""),
			Amount:                netMinor,
			IsTaxIncludedInAmount: inclusive,
			Quantity:              "1",
		})
	}

	payload := transactionRequest{
		ID:              txnID,
		AccountingDate:  c.accountingDate(req.CommittedAt),
		CurrencyCode:    cur,
		CustomerName:    strings.TrimSpace(req.CustomerName),
		CustomerAddress: buildAddress(req.Address, ""),
		VatID:           extractVatID(req.CustomerTaxID),
		LineItems:       lineItems,
	}
	if !req.CustomerID.IsZero() {
		payload.CustomerID = req.CustomerID.String()
	}

	var resp transactionResponse
	if err := c.client.DoJSON(ctx, taxhttp.Request{
		Operation:      "commit",
		Method:         http.MethodPost,
		Path:           pathCreateOrUpdate,
		Body:           payload,
		Headers:        c.authHeaders(),
		IdempotencyKey: txnID,
	}, &resp); err != nil {
		return billing.TaxCommitResult{}, err
	}

	outID := strings.TrimSpace(resp.ID)
	if outID == "" {
		outID = txnID
	}
	return billing.TaxCommitResult{TransactionID: outID}, nil
}

// Reverse voids or reverses a committed Anrok transaction. Full reversals and
// voids call createNegation (treating Anrok's explicit already-negated 409 as
// idempotent success); partial credit notes and partial refunds post an
// idempotent negative transaction via createOrUpdate. Transactions short-
// circuited as billing.TaxExemptExempt short-circuit cleanly without network I/O.
func (c *Client) Reverse(ctx context.Context, req billing.TaxReversalRequest) (billing.TaxReversalResult, error) {
	revID := reversalTransactionID(req)
	origID := strings.TrimSpace(req.ExternalTransactionID)
	if req.TaxExempt == billing.TaxExemptExempt || strings.HasPrefix(origID, "exempt_") {
		return billing.TaxReversalResult{ReversalID: "exempt_" + revID}, nil
	}

	if req.IsVoid || req.IsFull {
		if origID == "" {
			if req.InvoiceID.IsZero() {
				return billing.TaxReversalResult{}, nonRetryableError("reverse", "external_transaction_id or invoice_id is required")
			}
			origID = invoiceTransactionID(req.InvoiceID)
		}
		payload := negationRequest{
			OriginalTransactionID: origID,
			NewTransactionID:      revID,
		}
		var resp negationResponse
		err := c.client.DoJSON(ctx, taxhttp.Request{
			Operation:      "reverse",
			Method:         http.MethodPost,
			Path:           pathCreateNegation,
			Body:           payload,
			Headers:        c.authHeaders(),
			IdempotencyKey: revID,
		}, &resp)
		if err != nil {
			var te *taxhttp.Error
			if errors.As(err, &te) && isAlreadyNegatedConflict(te) {
				return billing.TaxReversalResult{ReversalID: revID}, nil
			}
			return billing.TaxReversalResult{}, err
		}
		outID := strings.TrimSpace(resp.ID)
		if outID == "" {
			outID = revID
		}
		return billing.TaxReversalResult{ReversalID: outID}, nil
	}

	cur, scale, err := normalizeCurrency(req.Currency, "reverse")
	if err != nil {
		return billing.TaxReversalResult{}, err
	}
	inclusive := req.Behavior == billing.TaxBehaviorInclusive

	var lineItems []anrokLineItem
	if len(req.Lines) > 0 {
		seenIDs := make(map[string]bool, len(req.Lines))
		for i, line := range req.Lines {
			minor, err := parseNonNegativeMinor(line.Subtotal, scale, "reverse", fmt.Sprintf("line %d subtotal", i))
			if err != nil {
				return billing.TaxReversalResult{}, err
			}
			if minor == 0 {
				continue
			}
			qty := line.Quantity
			if qty <= 0 {
				qty = 1
			}
			lineItems = append(lineItems, anrokLineItem{
				ID:                    uniqueLineID("rev-line", line.Position, i, seenIDs),
				ProductExternalID:     c.productID(line.TaxCode, line.ProductKey),
				Amount:                -minor,
				IsTaxIncludedInAmount: inclusive,
				Quantity:              strconv.Itoa(qty),
			})
		}
	}
	if len(lineItems) == 0 {
		negMinor, err := resolvePartialReversalMinor(req, scale, inclusive)
		if err != nil {
			return billing.TaxReversalResult{}, err
		}
		if negMinor <= 0 {
			return billing.TaxReversalResult{}, nonRetryableError("reverse", "partial reversal amount must be positive")
		}
		lineItems = append(lineItems, anrokLineItem{
			ID:                    "rev-line-0",
			ProductExternalID:     c.productID("", ""),
			Amount:                -negMinor,
			IsTaxIncludedInAmount: inclusive,
			Quantity:              "1",
		})
	}

	payload := transactionRequest{
		ID:              revID,
		AccountingDate:  c.accountingDate(req.ReversedAt),
		CurrencyCode:    cur,
		CustomerAddress: buildAddress(req.Address, ""),
		VatID:           extractVatID(req.CustomerTaxID),
		LineItems:       lineItems,
	}
	if !req.CustomerID.IsZero() {
		payload.CustomerID = req.CustomerID.String()
	}

	var resp transactionResponse
	if err := c.client.DoJSON(ctx, taxhttp.Request{
		Operation:      "reverse",
		Method:         http.MethodPost,
		Path:           pathCreateOrUpdate,
		Body:           payload,
		Headers:        c.authHeaders(),
		IdempotencyKey: revID,
	}, &resp); err != nil {
		return billing.TaxReversalResult{}, err
	}

	outID := strings.TrimSpace(resp.ID)
	if outID == "" {
		outID = revID
	}
	return billing.TaxReversalResult{ReversalID: outID}, nil
}

func resolvePartialReversalMinor(req billing.TaxReversalRequest, scale int, inclusive bool) (int64, error) {
	if strings.TrimSpace(string(req.Subtotal)) != "" {
		subMinor, err := parseNonNegativeMinor(req.Subtotal, scale, "reverse", "subtotal")
		if err != nil {
			return 0, err
		}
		if subMinor > 0 {
			return subMinor, nil
		}
	}
	amtMinor, err := parseOptionalNonNegativeMinor(req.Amount, scale, "reverse", "amount")
	if err != nil {
		return 0, err
	}
	if inclusive || amtMinor == 0 {
		return amtMinor, nil
	}
	taxMinor, err := parseOptionalNonNegativeMinor(req.TaxAmount, scale, "reverse", "tax_amount")
	if err != nil {
		return 0, err
	}
	if taxMinor > amtMinor {
		return 0, nonRetryableError("reverse", "tax_amount exceeds amount")
	}
	return amtMinor - taxMinor, nil
}

func buildAddress(addr *billing.TaxAddress, customerIP string) *anrokAddress {
	ip := strings.TrimSpace(customerIP)
	if addr == nil && ip == "" {
		return nil
	}
	out := &anrokAddress{IPAddress: ip}
	if addr != nil {
		out.Country = strings.ToUpper(strings.TrimSpace(addr.Country))
		out.Region = strings.TrimSpace(addr.State)
		out.PostalCode = strings.TrimSpace(addr.PostalCode)
		out.City = strings.TrimSpace(addr.City)
		out.Line1 = strings.TrimSpace(addr.Line1)
	}
	if out.Country == "" && out.Region == "" && out.PostalCode == "" && out.City == "" && out.Line1 == "" && out.IPAddress == "" {
		return nil
	}
	return out
}

func extractVatID(id *billing.TaxID) string {
	if id == nil {
		return ""
	}
	return strings.TrimSpace(id.Value)
}

func invoiceTransactionID(id billing.InvoiceID) string {
	return "inv_" + id.String()
}

func reversalTransactionID(req billing.TaxReversalRequest) string {
	ref := sanitizeIDToken(req.Reference)
	if ref == "" {
		if req.IsVoid {
			ref = "void"
		} else {
			ref = "reversal"
		}
	}
	if !req.InvoiceID.IsZero() {
		return "rev_" + req.InvoiceID.String() + "_" + ref
	}
	return "rev_" + ref
}

func sanitizeIDToken(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(trimmed), maxTransactionIDTokenSize))
	prevUnderscore := false
	for _, r := range trimmed {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '.' {
			b.WriteRune(r)
			prevUnderscore = false
		} else if !prevUnderscore {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	cleaned := strings.Trim(b.String(), "_")
	if cleaned == "" {
		sum := sha256.Sum256([]byte(trimmed))
		return hex.EncodeToString(sum[:8])
	}
	if len(cleaned) <= maxTransactionIDTokenSize {
		return cleaned
	}
	sum := sha256.Sum256([]byte(trimmed))
	suffix := "_" + hex.EncodeToString(sum[:6])
	return cleaned[:maxTransactionIDTokenSize-len(suffix)] + suffix
}

func isAlreadyNegatedConflict(te *taxhttp.Error) bool {
	if te == nil || te.StatusCode != http.StatusConflict {
		return false
	}
	code := strings.ToLower(strings.TrimSpace(te.Code))
	combined := strings.ToLower(strings.TrimSpace(te.Code + " " + te.Message))
	if combined == "" {
		return false
	}
	if code == "transactionalreadynegated" || code == "already_negated" {
		return true
	}
	for _, marker := range []string{"already negated", "already been negated", "already_negated", "transactionalreadynegated"} {
		if strings.Contains(combined, marker) {
			return true
		}
	}
	return false
}

func nonRetryableError(op, msg string) error {
	return &taxhttp.Error{
		Provider:  ProviderName,
		Operation: op,
		Message:   msg,
		Retryable: false,
	}
}
