// Package sphere implements a standalone billing.TaxCalculator adapter for
// Sphere's global indirect tax engine (US sales tax + 130+ VAT/GST
// jurisdictions, including crypto-settled invoices valued into fiat USD by
// OpenRails at sale time).
//
// Verified Sphere API v1 endpoints (https://docs.getsphere.com):
//   - Default Base URL: https://api.getsphere.com/v1
//   - Authentication:   X-API-KEY: <api_key>
//   - Calculate Tax:    POST /calculate_tax
//     Minor-unit integer amounts (e.g. 10000 = 100.00 USD); returns
//     data.sphere_tax_calculation_id and per-line tax breakdowns.
//   - Commit Invoice:   POST /transactions (type: "debit", status: "finalized")
//     Major-unit decimal string amounts (e.g. "100.00"); links to a prior
//     calculation via sphere_tax_calculation_id when present; external_id acts
//     as Sphere's natural idempotency key alongside the Idempotency-Key header.
//   - Retrieve Txn:     GET /transactions/{external_id}
//     Used to verify idempotent 409 Conflict recovery on retries.
//   - Void Invoice:     POST /transactions/{external_id}/cancel
//     Idempotent void removing the transaction from tax liability.
//   - Credit Note:      POST /transactions (type: "credit", status: "finalized")
//     References the original committed transaction via original_transaction_id
//     (and per-line original_transaction_line_item_id when present).
package sphere

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/shared/exthttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

const (
	// DefaultBaseURL is Sphere's production Tax Calculation and Transaction API v1 base URL.
	DefaultBaseURL = "https://api.getsphere.com/v1"

	providerName   = string(billing.TaxProviderSphere)
	maxRatePPM     = 1_000_000
	maxLineExtID   = 238
	maxTxnExtID    = 255
	keyPrefixBytes = 8
)

// Config configures a standalone Sphere billing.TaxCalculator client.
type Config struct {
	// BaseURL defaults to DefaultBaseURL when empty.
	BaseURL string
	// APIKey is the Sphere API key sent via the X-API-KEY request header.
	APIKey string
	// DefaultProductID is an optional fallback Sphere product_id used when a
	// line item has neither TaxCode nor ProductKey.
	DefaultProductID string
	// ProviderKey optionally identifies the configured Vault tax provider key
	// stamped on Calculate results.
	ProviderKey string
	// Timeout defaults to exthttp.DefaultTimeout when <= 0.
	Timeout time.Duration
	// Policy defaults to strict public-unicast SSRF policy when zero.
	Policy httpx.Policy
	// Transport optionally overrides the underlying http.RoundTripper.
	Transport http.RoundTripper
	// AllowInsecureLoopback permits http:// loopback BaseURL in tests/local dev.
	AllowInsecureLoopback bool
	// UserAgent overrides the default User-Agent header.
	UserAgent string
}

// Client executes Calculate, Commit, and Reverse calls against Sphere's v1 APIs
// over a hardened exthttp.Client. Client is safe for concurrent use.
type Client struct {
	httpClient       *exthttp.Client
	apiKey           string
	defaultProductID string
	providerKey      string
}

var _ billing.TaxCalculator = (*Client)(nil)

// NewClient constructs a hardened Sphere TaxCalculator client.
func NewClient(cfg Config) (*Client, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("sphere: api_key is required")
	}
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	httpClient, err := exthttp.NewClient(exthttp.Config{
		Provider:              providerName,
		BaseURL:               baseURL,
		Timeout:               cfg.Timeout,
		Policy:                cfg.Policy,
		Transport:             cfg.Transport,
		AllowInsecureLoopback: cfg.AllowInsecureLoopback,
		UserAgent:             cfg.UserAgent,
	})
	if err != nil {
		return nil, err
	}
	return &Client{
		httpClient:       httpClient,
		apiKey:           apiKey,
		defaultProductID: strings.TrimSpace(cfg.DefaultProductID),
		providerKey:      strings.TrimSpace(cfg.ProviderKey),
	}, nil
}

func (c *Client) authHeaders() map[string]string {
	return map[string]string{
		"X-API-KEY": c.apiKey,
	}
}

// Calculate evaluates real-time indirect tax via Sphere's POST /calculate_tax.
//
// Sphere's /calculate_tax endpoint evaluates live jurisdiction rules in real
// time; req.CalculatedAt is accepted cleanly while finalized_on timestamps are
// recorded on Commit and Reverse.
func (c *Client) Calculate(ctx context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
	if c == nil || c.httpClient == nil {
		return billing.TaxCalculationResult{}, &exthttp.Error{
			Provider:  providerName,
			Operation: "calculate",
			Message:   "client not initialized",
			Retryable: false,
		}
	}
	cur, minorDecimals, err := normalizeISO4217(req.Currency)
	if err != nil {
		return billing.TaxCalculationResult{}, &exthttp.Error{
			Provider:  providerName,
			Operation: "calculate",
			Code:      "invalid_currency",
			Message:   err.Error(),
			Retryable: false,
		}
	}

	var shipMinor int64
	if strings.TrimSpace(string(req.ShippingAmount)) != "" {
		shipMinor, err = decimalToMinorUnits(req.ShippingAmount, minorDecimals)
		if err != nil || shipMinor < 0 {
			return billing.TaxCalculationResult{}, &exthttp.Error{
				Provider:  providerName,
				Operation: "calculate",
				Code:      "invalid_amount",
				Message:   "shipping amount is invalid",
				Retryable: false,
			}
		}
	}
	if len(req.Lines) == 0 && shipMinor == 0 {
		return billing.TaxCalculationResult{
			ProviderKey:        c.providerKey,
			TaxAmount:          "0",
			TaxInclusiveAmount: "0",
			Lines:              []billing.TaxCalculatedLine{},
		}, nil
	}

	inclusive := req.Behavior == billing.TaxBehaviorInclusive
	sentLines := make([]calculateLineItem, 0, len(req.Lines)+1)
	idToPos := make(map[string]*int, len(req.Lines)+1)
	sentOrder := make([]*int, 0, len(req.Lines)+1)
	usedIDs := make(map[string]struct{}, len(req.Lines)+1)

	for idx, line := range req.Lines {
		minorAmt, err := decimalToMinorUnits(line.Amount, minorDecimals)
		if err != nil || minorAmt < 0 {
			return billing.TaxCalculationResult{}, &exthttp.Error{
				Provider:  providerName,
				Operation: "calculate",
				Code:      "invalid_amount",
				Message:   fmt.Sprintf("line %d amount is invalid", line.Position),
				Retryable: false,
			}
		}
		var prodIDPtr *billing.ProductID
		if !line.ProductID.IsZero() {
			p := line.ProductID
			prodIDPtr = &p
		}
		productID := c.resolveProductID(line.TaxCode, line.ProductKey, prodIDPtr)
		if productID == "" {
			return billing.TaxCalculationResult{}, &exthttp.Error{
				Provider:  providerName,
				Operation: "calculate",
				Code:      "missing_product_id",
				Message:   fmt.Sprintf("line %d requires tax_code, product_key, or default_product_id", line.Position),
				Retryable: false,
			}
		}
		lineID := uniqueLineID(fmt.Sprintf("line_%d", line.Position), idx, usedIDs)
		pos := line.Position
		idToPos[lineID] = &pos
		sentOrder = append(sentOrder, &pos)
		sentLines = append(sentLines, calculateLineItem{
			ID:           lineID,
			Amount:       minorAmt,
			ProductID:    productID,
			TaxInclusive: inclusive,
		})
	}

	if shipMinor > 0 {
		shipID := uniqueLineID("shipping", len(sentLines), usedIDs)
		idToPos[shipID] = nil
		sentOrder = append(sentOrder, nil)
		sentLines = append(sentLines, calculateLineItem{
			ID:           shipID,
			Amount:       shipMinor,
			ProductID:    c.resolveShippingProductID(req.ShippingTaxCode),
			TaxInclusive: inclusive,
		})
	}

	payload := calculateTaxRequest{
		CustomerAddress:         mapAddress(req.Address),
		LineItems:               sentLines,
		Currency:                strings.ToLower(cur),
		IncludeTaxabilityReason: true,
	}
	if !req.CustomerID.IsZero() {
		payload.CustomerID = req.CustomerID.String()
	}
	hasTaxID := false
	if req.CustomerTaxID != nil {
		if val := strings.TrimSpace(req.CustomerTaxID.Value); val != "" {
			payload.TaxID = val
			hasTaxID = true
		}
	}
	switch req.TaxExempt {
	case billing.TaxExemptExempt:
		t := true
		payload.TaxExempt = &t
	case billing.TaxExemptReverse:
		// When a customer tax ID is present, let Sphere evaluate reverse-charge
		// rules directly; when absent, force tax_exempt so no tax is charged.
		if !hasTaxID {
			t := true
			payload.TaxExempt = &t
		}
	}

	var raw calculateTaxResponse
	if err := c.httpClient.DoJSON(ctx, exthttp.Request{
		Operation: "calculate",
		Method:    http.MethodPost,
		Path:      "/calculate_tax",
		Body:      payload,
		Headers:   c.authHeaders(),
	}, &raw); err != nil {
		return billing.TaxCalculationResult{}, c.scrubError(err)
	}

	if len(sentLines) > 0 {
		if (raw.Data == nil && raw.Lines == nil && strings.TrimSpace(raw.SphereTaxCalculationID) == "") ||
			(raw.Data != nil && raw.Data.Lines == nil) {
			return billing.TaxCalculationResult{}, &exthttp.Error{
				Provider:  providerName,
				Operation: "calculate",
				Code:      "invalid_response",
				Message:   "sphere returned unrecognized calculate_tax response",
				Retryable: false,
			}
		}
	}

	data := raw.effectiveData()
	res := billing.TaxCalculationResult{
		ProviderKey:   c.providerKey,
		CalculationID: strings.TrimSpace(data.SphereTaxCalculationID),
		Lines:         make([]billing.TaxCalculatedLine, 0, len(data.Lines)),
	}

	var sumExclMinor, sumInclMinor int64
	for i, spLine := range data.Lines {
		var linePos *int
		if lp, ok := idToPos[spLine.ID]; ok {
			linePos = copyIntPtr(lp)
		} else if len(data.Lines) == len(sentOrder) {
			linePos = copyIntPtr(sentOrder[i])
		} else {
			return billing.TaxCalculationResult{}, &exthttp.Error{
				Provider:  providerName,
				Operation: "calculate",
				Code:      "invalid_response",
				Message:   fmt.Sprintf("sphere returned unrecognized line id %q", spLine.ID),
				Retryable: false,
			}
		}

		providerRef := strings.TrimSpace(spLine.CalculationID)
		if providerRef == "" {
			providerRef = strings.TrimSpace(spLine.ID)
		}

		if len(spLine.TaxAmounts) == 0 {
			switch req.TaxExempt {
			case billing.TaxExemptExempt:
				res.Lines = append(res.Lines, billing.TaxCalculatedLine{
					LinePosition:     linePos,
					DisplayName:      "Tax Exempt",
					TaxType:          billing.TaxTypeOther,
					RatePPM:          0,
					Inclusive:        inclusive,
					TaxableAmount:    "0",
					TaxAmount:        "0",
					TaxabilityReason: billing.TaxabilityExempt,
					ProviderRef:      providerRef,
				})
			case billing.TaxExemptReverse:
				res.Lines = append(res.Lines, billing.TaxCalculatedLine{
					LinePosition:     linePos,
					DisplayName:      "Reverse Charge",
					TaxType:          billing.TaxTypeVAT,
					RatePPM:          0,
					Inclusive:        inclusive,
					TaxableAmount:    "0",
					TaxAmount:        "0",
					TaxabilityReason: billing.TaxabilityReverseCharge,
					ProviderRef:      providerRef,
				})
			}
			continue
		}

		for _, ta := range spLine.TaxAmounts {
			if ta.Amount < 0 || ta.TaxableAmount < 0 {
				return billing.TaxCalculationResult{}, &exthttp.Error{
					Provider:  providerName,
					Operation: "calculate",
					Code:      "invalid_response",
					Message:   "sphere returned negative tax or taxable amount",
					Retryable: false,
				}
			}
			ratePPM, err := percentageToPPM(ta.TaxRate.Percentage)
			if err != nil {
				return billing.TaxCalculationResult{}, &exthttp.Error{
					Provider:  providerName,
					Operation: "calculate",
					Code:      "invalid_response",
					Message:   err.Error(),
					Retryable: false,
				}
			}
			reason := mapTaxabilityReason(ta.TaxRate.TaxabilityReason, ta.Amount, req.TaxExempt)
			taxType := mapTaxType(ta.TaxRate.TaxType)
			displayName := buildDisplayName(ta.TaxRate, reason)
			jurisdiction := buildJurisdiction(ta.TaxRate)

			res.Lines = append(res.Lines, billing.TaxCalculatedLine{
				LinePosition:     copyIntPtr(linePos),
				DisplayName:      displayName,
				Jurisdiction:     jurisdiction,
				TaxType:          taxType,
				RatePPM:          ratePPM,
				Inclusive:        ta.TaxRate.Inclusive,
				TaxableAmount:    catalog.FormatDecimal(ta.TaxableAmount, minorDecimals),
				TaxAmount:        catalog.FormatDecimal(ta.Amount, minorDecimals),
				TaxabilityReason: reason,
				ProviderRef:      providerRef,
			})

			if ta.TaxRate.Inclusive {
				if sumInclMinor > math.MaxInt64-ta.Amount {
					return billing.TaxCalculationResult{}, &exthttp.Error{
						Provider:  providerName,
						Operation: "calculate",
						Code:      "invalid_response",
						Message:   "tax inclusive total overflows int64",
						Retryable: false,
					}
				}
				sumInclMinor += ta.Amount
			} else {
				if sumExclMinor > math.MaxInt64-ta.Amount {
					return billing.TaxCalculationResult{}, &exthttp.Error{
						Provider:  providerName,
						Operation: "calculate",
						Code:      "invalid_response",
						Message:   "tax total overflows int64",
						Retryable: false,
					}
				}
				sumExclMinor += ta.Amount
			}
		}
	}

	res.TaxAmount = catalog.FormatDecimal(sumExclMinor, minorDecimals)
	res.TaxInclusiveAmount = catalog.FormatDecimal(sumInclMinor, minorDecimals)
	return res, nil
}

// Commit finalizes and records a taxable invoice in Sphere via POST /transactions
// with type="debit" and status="finalized". When req.CalculationID is set,
// sphere_tax_calculation_id links the transaction to the prior Calculate quote.
func (c *Client) Commit(ctx context.Context, req billing.TaxCommitRequest) (billing.TaxCommitResult, error) {
	if c == nil || c.httpClient == nil {
		return billing.TaxCommitResult{}, &exthttp.Error{
			Provider:  providerName,
			Operation: "commit",
			Message:   "client not initialized",
			Retryable: false,
		}
	}
	if req.InvoiceID.IsZero() {
		return billing.TaxCommitResult{}, &exthttp.Error{
			Provider:  providerName,
			Operation: "commit",
			Code:      "invalid_invoice_id",
			Message:   "invoice_id is required",
			Retryable: false,
		}
	}
	cur, minorDecimals, err := normalizeISO4217(req.Currency)
	if err != nil {
		return billing.TaxCommitResult{}, &exthttp.Error{
			Provider:  providerName,
			Operation: "commit",
			Code:      "invalid_currency",
			Message:   err.Error(),
			Retryable: false,
		}
	}

	invoiceExtID := req.InvoiceID.String()
	customerID := req.CustomerID.String()
	if req.CustomerID.IsZero() {
		customerID = "customer:" + invoiceExtID
	}

	behaviorInclusive := req.Behavior == billing.TaxBehaviorInclusive
	usedLineIDs := make(map[string]struct{}, len(req.Lines)+1)
	lineItems := make([]transactionLineItemRequest, 0, len(req.Lines)+1)
	for idx, line := range req.Lines {
		amtDec := line.Subtotal
		discDec := line.DiscountAmount
		if strings.TrimSpace(string(amtDec)) == "" {
			amtDec = line.TaxableAmount
			discDec = ""
		}
		amountStr, err := formatMajorDecimal(amtDec, minorDecimals)
		if err != nil {
			return billing.TaxCommitResult{}, &exthttp.Error{
				Provider:  providerName,
				Operation: "commit",
				Code:      "invalid_amount",
				Message:   fmt.Sprintf("line %d amount is invalid", line.Position),
				Retryable: false,
			}
		}
		var discountStr string
		if strings.TrimSpace(string(discDec)) != "" {
			discMinor, err := decimalToMinorUnits(discDec, minorDecimals)
			if err != nil || discMinor < 0 {
				return billing.TaxCommitResult{}, &exthttp.Error{
					Provider:  providerName,
					Operation: "commit",
					Code:      "invalid_amount",
					Message:   fmt.Sprintf("line %d discount_amount is invalid", line.Position),
					Retryable: false,
				}
			}
			if discMinor > 0 {
				discountStr = formatMinorAsMajor(discMinor, minorDecimals)
			}
		}
		baseLineExtID := fmt.Sprintf("line_%d", line.Position)
		if !line.InvoiceLineID.IsZero() {
			baseLineExtID = line.InvoiceLineID.String()
		}
		lineExtID := uniqueLineID(truncateString(baseLineExtID, maxLineExtID), idx, usedLineIDs)
		productID := c.resolveProductID(line.TaxCode, line.ProductKey, line.ProductID)
		if productID == "" {
			productID = "default"
		}
		item := transactionLineItemRequest{
			ExternalID:     truncateString(lineExtID, maxLineExtID),
			ProductID:      truncateString(productID, maxTxnExtID),
			Amount:         amountStr,
			DiscountAmount: discountStr,
			Description:    truncateString(strings.TrimSpace(line.Description), 1024),
			TaxInclusive:   behaviorInclusive || line.TaxInclusiveAmount.Sign() > 0,
			ProductTaxCode: productTaxCodeForTransaction(line.TaxCode),
		}
		if line.Quantity > 0 {
			item.Quantity = strconv.Itoa(line.Quantity)
		}
		lineItems = append(lineItems, item)
	}

	if strings.TrimSpace(string(req.ShippingAmount)) != "" {
		shipMinor, err := decimalToMinorUnits(req.ShippingAmount, minorDecimals)
		if err != nil || shipMinor < 0 {
			return billing.TaxCommitResult{}, &exthttp.Error{
				Provider:  providerName,
				Operation: "commit",
				Code:      "invalid_amount",
				Message:   "shipping amount is invalid",
				Retryable: false,
			}
		}
		if shipMinor > 0 {
			lineItems = append(lineItems, transactionLineItemRequest{
				ExternalID:   uniqueLineID("shipping", len(lineItems), usedLineIDs),
				ProductID:    truncateString(c.resolveShippingProductID(""), maxTxnExtID),
				Amount:       formatMinorAsMajor(shipMinor, minorDecimals),
				Description:  "Shipping",
				TaxInclusive: behaviorInclusive || req.TaxInclusiveAmount.Sign() > 0,
			})
		}
	}

	if len(lineItems) == 0 {
		fallbackAmt := req.Subtotal
		usedTotalFallback := false
		if strings.TrimSpace(string(fallbackAmt)) == "" {
			if strings.TrimSpace(string(req.Total)) != "" {
				fallbackAmt = req.Total
				usedTotalFallback = true
			} else {
				fallbackAmt = "0"
			}
		}
		amountStr, err := formatMajorDecimal(fallbackAmt, minorDecimals)
		if err != nil {
			return billing.TaxCommitResult{}, &exthttp.Error{
				Provider:  providerName,
				Operation: "commit",
				Code:      "invalid_amount",
				Message:   "subtotal amount is invalid",
				Retryable: false,
			}
		}
		var discountStr string
		if strings.TrimSpace(string(req.DiscountAmount)) != "" {
			discMinor, err := decimalToMinorUnits(req.DiscountAmount, minorDecimals)
			if err != nil || discMinor < 0 {
				return billing.TaxCommitResult{}, &exthttp.Error{
					Provider:  providerName,
					Operation: "commit",
					Code:      "invalid_amount",
					Message:   "discount_amount is invalid",
					Retryable: false,
				}
			}
			// Omit discount_amount when falling back to req.Total (already net of discounts).
			if !usedTotalFallback && discMinor > 0 {
				discountStr = formatMinorAsMajor(discMinor, minorDecimals)
			}
		}
		productID := c.defaultProductID
		if productID == "" {
			productID = "default"
		}
		lineItems = append(lineItems, transactionLineItemRequest{
			ExternalID:     "line_0",
			ProductID:      truncateString(productID, maxTxnExtID),
			Amount:         amountStr,
			DiscountAmount: discountStr,
			TaxInclusive:   behaviorInclusive || req.TaxInclusiveAmount.Sign() > 0,
		})
	}

	addr := mapAddress(req.Address)
	taxIDs := mapTransactionTaxIDs(req.CustomerTaxID, req.Address)
	payload := createTransactionRequest{
		ExternalID:             invoiceExtID,
		Type:                   "debit",
		Status:                 "finalized",
		Currency:               strings.ToLower(cur),
		CustomerID:             customerID,
		BillingAddress:         addr,
		ShippingAddress:        addr,
		LineItems:              lineItems,
		CustomerName:           truncateString(strings.TrimSpace(req.CustomerName), 1024),
		CustomerEmail:          truncateString(strings.TrimSpace(req.CustomerEmail), 255),
		CustomerTaxIDs:         taxIDs,
		SphereTaxCalculationID: strings.TrimSpace(req.CalculationID),
		Metadata:               buildSettlementMetadata(req.Currency, req.SettlementCurrency, req.Valuation, nil),
	}
	if !req.CommittedAt.IsZero() {
		payload.FinalizedOn = req.CommittedAt.UTC().Format(time.RFC3339)
	}
	if req.InvoiceNumber > 0 {
		payload.ExternalReferenceNumber = strconv.FormatInt(req.InvoiceNumber, 10)
	}
	if req.TaxExempt == billing.TaxExemptExempt ||
		(req.TaxExempt == billing.TaxExemptReverse && len(taxIDs) == 0) {
		t := true
		payload.CustomerTaxExempt = &t
	}

	var resp transactionResponse
	err = c.httpClient.DoJSON(ctx, exthttp.Request{
		Operation:      "commit",
		Method:         http.MethodPost,
		Path:           "/transactions",
		Body:           payload,
		Headers:        c.authHeaders(),
		IdempotencyKey: "openrails:tax_commit:" + invoiceExtID,
	}, &resp)
	if err != nil {
		if isHTTPConflict(err) {
			if existing, fetchErr := c.fetchTransaction(ctx, "commit", invoiceExtID); fetchErr == nil &&
				strings.EqualFold(existing.Type, "debit") &&
				(strings.TrimSpace(existing.ExternalID) == "" || strings.TrimSpace(existing.ExternalID) == invoiceExtID) {
				txnID := strings.TrimSpace(existing.ExternalID)
				if txnID == "" {
					txnID = invoiceExtID
				}
				return billing.TaxCommitResult{TransactionID: txnID}, nil
			}
		}
		return billing.TaxCommitResult{}, c.scrubError(err)
	}

	txnID := strings.TrimSpace(resp.ExternalID)
	if txnID == "" {
		txnID = invoiceExtID
	}
	return billing.TaxCommitResult{TransactionID: txnID}, nil
}

// Reverse voids a committed transaction (when req.IsVoid is true, via
// POST /transactions/{external_id}/cancel) or records a full/partial credit
// note (via POST /transactions with type="credit" and original_transaction_id).
func (c *Client) Reverse(ctx context.Context, req billing.TaxReversalRequest) (billing.TaxReversalResult, error) {
	if c == nil || c.httpClient == nil {
		return billing.TaxReversalResult{}, &exthttp.Error{
			Provider:  providerName,
			Operation: "reverse",
			Message:   "client not initialized",
			Retryable: false,
		}
	}
	origID := strings.TrimSpace(req.ExternalTransactionID)
	if origID == "" {
		return billing.TaxReversalResult{}, &exthttp.Error{
			Provider:  providerName,
			Operation: "reverse",
			Code:      "missing_external_transaction_id",
			Message:   "external_transaction_id is required",
			Retryable: false,
		}
	}
	if err := validatePathExternalID(origID); err != nil {
		return billing.TaxReversalResult{}, &exthttp.Error{
			Provider:  providerName,
			Operation: "reverse",
			Code:      "invalid_external_transaction_id",
			Message:   err.Error(),
			Retryable: false,
		}
	}

	ref := strings.TrimSpace(req.Reference)
	merchantScope := ""
	if !req.MerchantID.IsZero() {
		merchantScope = req.MerchantID.String() + ":"
	}

	if req.IsVoid {
		voidIdempotencyKey := "openrails:tax_reverse_void:" + merchantScope + origID
		var cancelResp cancelResponse
		err := c.httpClient.DoJSON(ctx, exthttp.Request{
			Operation:      "reverse",
			Method:         http.MethodPost,
			Path:           "/transactions/" + url.PathEscape(origID) + "/cancel",
			Headers:        c.authHeaders(),
			IdempotencyKey: voidIdempotencyKey,
		}, &cancelResp)
		if err != nil {
			if isHTTPConflict(err) {
				if existing, fetchErr := c.fetchTransaction(ctx, "reverse", origID); fetchErr == nil &&
					strings.EqualFold(existing.Status, "cancelled") &&
					(strings.TrimSpace(existing.ExternalID) == "" || strings.TrimSpace(existing.ExternalID) == origID) {
					revID := strings.TrimSpace(existing.ExternalID)
					if revID == "" {
						revID = origID
					}
					return billing.TaxReversalResult{ReversalID: revID}, nil
				}
			}
			return billing.TaxReversalResult{}, c.scrubError(err)
		}
		revID := strings.TrimSpace(cancelResp.ExternalID)
		if revID == "" {
			revID = origID
		}
		return billing.TaxReversalResult{ReversalID: revID}, nil
	}

	cur, minorDecimals, err := normalizeISO4217(req.Currency)
	if err != nil {
		return billing.TaxReversalResult{}, &exthttp.Error{
			Provider:  providerName,
			Operation: "reverse",
			Code:      "invalid_currency",
			Message:   err.Error(),
			Retryable: false,
		}
	}

	// Prefer globally unique UUID identifiers for Sphere's external_id so
	// per-merchant credit note numbers never collide across merchants.
	var creditExtID string
	switch {
	case req.CreditNoteID != nil && !req.CreditNoteID.IsZero():
		creditExtID = req.CreditNoteID.String()
	case req.PaymentID != nil && !req.PaymentID.IsZero():
		creditExtID = req.PaymentID.String()
	case ref != "":
		creditExtID = truncateString(ref, maxTxnExtID)
	default:
		creditExtID = truncateString("credit:"+origID, maxTxnExtID)
	}
	creditIdempotencyKey := "openrails:tax_reverse:" + merchantScope + origID + ":" + creditExtID

	customerID := req.CustomerID.String()
	if req.CustomerID.IsZero() {
		if !req.InvoiceID.IsZero() {
			customerID = "customer:" + req.InvoiceID.String()
		} else {
			customerID = "customer:" + origID
		}
	}

	behaviorInclusive := req.Behavior == billing.TaxBehaviorInclusive
	usedLineIDs := make(map[string]struct{}, max(len(req.Lines), 1))
	lineItems := make([]transactionLineItemRequest, 0, max(len(req.Lines), 1))
	for idx, line := range req.Lines {
		amtDec := line.Subtotal
		if strings.TrimSpace(string(amtDec)) == "" {
			amtDec = "0"
		}
		amountStr, err := formatMajorDecimal(amtDec, minorDecimals)
		if err != nil {
			return billing.TaxReversalResult{}, &exthttp.Error{
				Provider:  providerName,
				Operation: "reverse",
				Code:      "invalid_amount",
				Message:   fmt.Sprintf("reversal line %d amount is invalid", line.Position),
				Retryable: false,
			}
		}
		productID := c.resolveProductID(line.TaxCode, line.ProductKey, line.ProductID)
		if productID == "" {
			productID = "refund"
		}
		suffix := fmt.Sprintf(":line_%d", line.Position)
		lineExtID := buildLineExternalID(creditExtID, suffix, maxLineExtID)
		if _, dup := usedLineIDs[lineExtID]; dup {
			lineExtID = buildLineExternalID(creditExtID, fmt.Sprintf(":line_%d_%d", line.Position, idx), maxLineExtID)
		}
		usedLineIDs[lineExtID] = struct{}{}

		item := transactionLineItemRequest{
			ExternalID:     lineExtID,
			ProductID:      truncateString(productID, maxTxnExtID),
			Amount:         amountStr,
			Description:    truncateString(strings.TrimSpace(line.Description), 1024),
			TaxInclusive:   behaviorInclusive || line.TaxInclusiveAmount.Sign() > 0,
			ProductTaxCode: productTaxCodeForTransaction(line.TaxCode),
		}
		if line.InvoiceLineID != nil && !line.InvoiceLineID.IsZero() {
			item.OriginalTransactionLineItemID = truncateString(line.InvoiceLineID.String(), maxLineExtID)
		}
		if line.Quantity > 0 {
			item.Quantity = strconv.Itoa(line.Quantity)
		}
		lineItems = append(lineItems, item)
	}

	if len(lineItems) == 0 {
		creditAmt := req.Subtotal
		if strings.TrimSpace(string(creditAmt)) != "" {
			subMinor, err := decimalToMinorUnits(creditAmt, minorDecimals)
			if err != nil || subMinor < 0 {
				return billing.TaxReversalResult{}, &exthttp.Error{
					Provider:  providerName,
					Operation: "reverse",
					Code:      "invalid_amount",
					Message:   "reversal subtotal is invalid",
					Retryable: false,
				}
			}
			if subMinor == 0 && strings.TrimSpace(string(req.Amount)) != "" {
				creditAmt = req.Amount
			}
		} else if strings.TrimSpace(string(req.Amount)) != "" {
			creditAmt = req.Amount
		} else {
			creditAmt = "0"
		}
		amountStr, err := formatMajorDecimal(creditAmt, minorDecimals)
		if err != nil {
			return billing.TaxReversalResult{}, &exthttp.Error{
				Provider:  providerName,
				Operation: "reverse",
				Code:      "invalid_amount",
				Message:   "reversal amount is invalid",
				Retryable: false,
			}
		}
		productID := c.defaultProductID
		if productID == "" {
			productID = "refund"
		}
		desc := strings.TrimSpace(req.Reason)
		if desc == "" {
			desc = "Refund"
		}
		lineItems = append(lineItems, transactionLineItemRequest{
			ExternalID:   buildLineExternalID(creditExtID, ":line_0", maxLineExtID),
			ProductID:    truncateString(productID, maxTxnExtID),
			Amount:       amountStr,
			Description:  truncateString(desc, 1024),
			TaxInclusive: behaviorInclusive || req.TaxInclusiveAmount.Sign() > 0,
		})
	}

	addr := mapAddress(req.Address)
	taxIDs := mapTransactionTaxIDs(req.CustomerTaxID, req.Address)
	extraMeta := map[string]any{"is_full": req.IsFull}
	payload := createTransactionRequest{
		ExternalID:              creditExtID,
		Type:                    "credit",
		Status:                  "finalized",
		Currency:                strings.ToLower(cur),
		CustomerID:              customerID,
		ExternalReferenceNumber: truncateString(ref, maxTxnExtID),
		BillingAddress:          addr,
		ShippingAddress:         addr,
		LineItems:               lineItems,
		OriginalTransactionID:   origID,
		Description:             truncateString(strings.TrimSpace(req.Reason), 1024),
		CustomerTaxIDs:          taxIDs,
		Metadata:                buildSettlementMetadata(req.Currency, req.SettlementCurrency, req.Valuation, extraMeta),
	}
	if !req.ReversedAt.IsZero() {
		payload.FinalizedOn = req.ReversedAt.UTC().Format(time.RFC3339)
	}
	if req.TaxExempt == billing.TaxExemptExempt ||
		(req.TaxExempt == billing.TaxExemptReverse && len(taxIDs) == 0) {
		t := true
		payload.CustomerTaxExempt = &t
	}

	var resp transactionResponse
	err = c.httpClient.DoJSON(ctx, exthttp.Request{
		Operation:      "reverse",
		Method:         http.MethodPost,
		Path:           "/transactions",
		Body:           payload,
		Headers:        c.authHeaders(),
		IdempotencyKey: creditIdempotencyKey,
	}, &resp)
	if err != nil {
		if isHTTPConflict(err) {
			if existing, fetchErr := c.fetchTransaction(ctx, "reverse", creditExtID); fetchErr == nil &&
				strings.EqualFold(existing.Type, "credit") &&
				strings.TrimSpace(existing.OriginalTransactionID) == origID &&
				(strings.TrimSpace(existing.ExternalID) == "" || strings.TrimSpace(existing.ExternalID) == creditExtID) {
				revID := strings.TrimSpace(existing.ExternalID)
				if revID == "" {
					revID = creditExtID
				}
				return billing.TaxReversalResult{ReversalID: revID}, nil
			}
		}
		return billing.TaxReversalResult{}, c.scrubError(err)
	}

	revID := strings.TrimSpace(resp.ExternalID)
	if revID == "" {
		revID = creditExtID
	}
	return billing.TaxReversalResult{ReversalID: revID}, nil
}

func (c *Client) fetchTransaction(ctx context.Context, op, externalID string) (transactionResponse, error) {
	id := strings.TrimSpace(externalID)
	if err := validatePathExternalID(id); err != nil {
		return transactionResponse{}, err
	}
	var resp transactionResponse
	if err := c.httpClient.DoJSON(ctx, exthttp.Request{
		Operation: op,
		Method:    http.MethodGet,
		Path:      "/transactions/" + url.PathEscape(id),
		Headers:   c.authHeaders(),
	}, &resp); err != nil {
		return transactionResponse{}, c.scrubError(err)
	}
	return resp, nil
}

func (c *Client) resolveProductID(taxCode, productKey string, productID *billing.ProductID) string {
	if tc := strings.TrimSpace(taxCode); tc != "" {
		return tc
	}
	if pk := strings.TrimSpace(productKey); pk != "" {
		return pk
	}
	if c.defaultProductID != "" {
		return c.defaultProductID
	}
	if productID != nil && !productID.IsZero() {
		return productID.String()
	}
	return ""
}

func (c *Client) resolveShippingProductID(shippingTaxCode string) string {
	if tc := strings.TrimSpace(shippingTaxCode); tc != "" {
		return tc
	}
	if c.defaultProductID != "" {
		return c.defaultProductID
	}
	return "shipping"
}

func (c *Client) scrubError(err error) error {
	if err == nil {
		return nil
	}
	var te *exthttp.Error
	if errors.As(err, &te) {
		if c.containsSensitive(te.Code) {
			te.Code = ""
		}
		if c.containsSensitive(te.Message) {
			te.Message = ""
		}
	}
	return err
}

func (c *Client) containsSensitive(s string) bool {
	if s == "" {
		return false
	}
	if c.apiKey != "" {
		if strings.Contains(s, c.apiKey) {
			return true
		}
		if len(c.apiKey) >= keyPrefixBytes && strings.Contains(s, c.apiKey[:keyPrefixBytes]) {
			return true
		}
	}
	lower := strings.ToLower(s)
	return strings.Contains(lower, "x-api-key") ||
		strings.Contains(lower, "api-key") ||
		strings.Contains(lower, "api_key") ||
		strings.Contains(lower, "authorization") ||
		strings.Contains(lower, "bearer ")
}

func isHTTPConflict(err error) bool {
	var te *exthttp.Error
	return errors.As(err, &te) && te.StatusCode == http.StatusConflict
}

func validatePathExternalID(id string) error {
	if id == "" {
		return errors.New("external_transaction_id is required")
	}
	if id == "." || id == ".." {
		return errors.New("external_transaction_id must not be a dot path segment")
	}
	if normalize.ContainsControlChar(id) {
		return errors.New("external_transaction_id must not contain control characters")
	}
	return nil
}

func productTaxCodeForTransaction(taxCode string) string {
	tc := strings.TrimSpace(taxCode)
	if tc == "" || strings.HasPrefix(strings.ToLower(tc), "prod_") {
		return ""
	}
	return tc
}

func uniqueLineID(base string, idx int, used map[string]struct{}) string {
	id := base
	if _, dup := used[id]; dup {
		id = fmt.Sprintf("%s_%d", base, idx)
	}
	used[id] = struct{}{}
	return id
}

func buildLineExternalID(prefix, suffix string, maxBytes int) string {
	if len(suffix) >= maxBytes {
		return truncateString(suffix, maxBytes)
	}
	return truncateString(prefix, maxBytes-len(suffix)) + suffix
}

// --- Sphere API v1 wire types ---

type customerAddress struct {
	Address1   string `json:"address1,omitempty"`
	Address2   string `json:"address2,omitempty"`
	City       string `json:"city,omitempty"`
	State      string `json:"state,omitempty"`
	PostalCode string `json:"postal_code,omitempty"`
	Country    string `json:"country,omitempty"`
}

type calculateTaxRequest struct {
	CustomerID              string              `json:"customer_id,omitempty"`
	CustomerAddress         *customerAddress    `json:"customer_address,omitempty"`
	TaxID                   string              `json:"tax_id,omitempty"`
	LineItems               []calculateLineItem `json:"line_items"`
	Currency                string              `json:"currency"`
	IncludeTaxabilityReason bool                `json:"include_taxability_reason,omitempty"`
	TaxExempt               *bool               `json:"tax_exempt,omitempty"`
}

type calculateLineItem struct {
	ID             string `json:"id,omitempty"`
	Amount         int64  `json:"amount"`
	ProductID      string `json:"product_id"`
	DiscountAmount int64  `json:"discount_amount,omitempty"`
	TaxInclusive   bool   `json:"tax_inclusive,omitempty"`
}

type calculateTaxResponse struct {
	Message                string             `json:"message"`
	Data                   *calculateTaxData  `json:"data"`
	Lines                  []calculateTaxLine `json:"lines"`
	SphereTaxCalculationID string             `json:"sphere_tax_calculation_id"`
}

func (r calculateTaxResponse) effectiveData() calculateTaxData {
	if r.Data != nil {
		return *r.Data
	}
	return calculateTaxData{
		Lines:                  r.Lines,
		SphereTaxCalculationID: r.SphereTaxCalculationID,
	}
}

type calculateTaxData struct {
	Lines                  []calculateTaxLine `json:"lines"`
	SphereTaxCalculationID string             `json:"sphere_tax_calculation_id"`
}

type calculateTaxLine struct {
	ID            string               `json:"id"`
	TaxAmounts    []calculateTaxAmount `json:"tax_amounts"`
	CalculationID string               `json:"calculation_id"`
	TaxSource     string               `json:"tax_source"`
}

type calculateTaxAmount struct {
	Amount        int64            `json:"amount"`
	TaxableAmount int64            `json:"taxable_amount"`
	TaxRate       calculateTaxRate `json:"tax_rate"`
}

type calculateTaxRate struct {
	Percentage       float64 `json:"percentage"`
	Inclusive        bool    `json:"inclusive"`
	DisplayName      string  `json:"display_name"`
	Jurisdiction     string  `json:"jurisdiction"`
	Country          string  `json:"country"`
	State            string  `json:"state"`
	TaxType          string  `json:"tax_type"`
	TaxabilityReason string  `json:"taxability_reason"`
}

type createTransactionRequest struct {
	ExternalID              string                       `json:"external_id"`
	Type                    string                       `json:"type"`
	Status                  string                       `json:"status"`
	Currency                string                       `json:"currency"`
	CustomerID              string                       `json:"customer_id"`
	FinalizedOn             string                       `json:"finalized_on,omitempty"`
	ExternalReferenceNumber string                       `json:"external_reference_number,omitempty"`
	BillingAddress          *customerAddress             `json:"billing_address,omitempty"`
	ShippingAddress         *customerAddress             `json:"shipping_address,omitempty"`
	LineItems               []transactionLineItemRequest `json:"line_items"`
	OriginalTransactionID   string                       `json:"original_transaction_id,omitempty"`
	Description             string                       `json:"description,omitempty"`
	CustomerName            string                       `json:"customer_name,omitempty"`
	CustomerEmail           string                       `json:"customer_email,omitempty"`
	CustomerTaxIDs          []customerTaxIDRequest       `json:"customer_tax_ids,omitempty"`
	CustomerTaxExempt       *bool                        `json:"customer_tax_exempt,omitempty"`
	SphereTaxCalculationID  string                       `json:"sphere_tax_calculation_id,omitempty"`
	Metadata                map[string]any               `json:"metadata,omitempty"`
}

type transactionLineItemRequest struct {
	ExternalID                    string `json:"external_id"`
	OriginalTransactionLineItemID string `json:"original_transaction_line_item_id,omitempty"`
	ProductID                     string `json:"product_id"`
	Amount                        string `json:"amount"`
	DiscountAmount                string `json:"discount_amount,omitempty"`
	Quantity                      string `json:"quantity,omitempty"`
	Description                   string `json:"description,omitempty"`
	TaxInclusive                  bool   `json:"tax_inclusive,omitempty"`
	ProductTaxCode                string `json:"product_tax_code,omitempty"`
}

type customerTaxIDRequest struct {
	TaxID   string `json:"tax_id"`
	Country string `json:"country,omitempty"`
}

type transactionResponse struct {
	ExternalID            string `json:"external_id"`
	Type                  string `json:"type"`
	Status                string `json:"status"`
	Currency              string `json:"currency"`
	OriginalTransactionID string `json:"original_transaction_id"`
	Subtotal              string `json:"subtotal"`
	Tax                   string `json:"tax"`
	Total                 string `json:"total"`
}

type cancelResponse struct {
	ExternalID  string `json:"external_id"`
	Status      string `json:"status"`
	CancelledAt string `json:"cancelled_at"`
}

// --- Mapping and exact numeric helpers ---

func mapAddress(addr *billing.TaxAddress) *customerAddress {
	if addr == nil {
		return nil
	}
	out := &customerAddress{
		Address1:   strings.TrimSpace(addr.Line1),
		Address2:   strings.TrimSpace(addr.Line2),
		City:       strings.TrimSpace(addr.City),
		State:      strings.TrimSpace(addr.State),
		PostalCode: strings.TrimSpace(addr.PostalCode),
		Country:    strings.ToUpper(strings.TrimSpace(addr.Country)),
	}
	if out.Address1 == "" && out.Address2 == "" && out.City == "" && out.State == "" && out.PostalCode == "" && out.Country == "" {
		return nil
	}
	return out
}

func mapTransactionTaxIDs(taxID *billing.TaxID, addr *billing.TaxAddress) []customerTaxIDRequest {
	if taxID == nil {
		return nil
	}
	val := strings.TrimSpace(taxID.Value)
	if val == "" {
		return nil
	}
	var country string
	if addr != nil {
		country = strings.ToUpper(strings.TrimSpace(addr.Country))
	}
	return []customerTaxIDRequest{{
		TaxID:   val,
		Country: country,
	}}
}

func buildSettlementMetadata(currency, settlement catalog.Currency, val *billing.TaxValuation, extra map[string]any) map[string]any {
	cur := strings.ToUpper(strings.TrimSpace(string(currency)))
	settle := strings.ToUpper(strings.TrimSpace(string(settlement)))
	meta := map[string]any{}
	if settle != "" && settle != cur {
		meta["settlement_currency"] = settle
	}
	if val != nil {
		if src := strings.TrimSpace(string(val.SourceCurrency)); src != "" {
			meta["valuation_source_currency"] = src
		}
		if rate := strings.TrimSpace(string(val.Rate)); rate != "" {
			meta["valuation_rate"] = rate
		}
		if s := strings.TrimSpace(val.Source); s != "" {
			meta["valuation_source"] = s
		}
		if !val.ValuedAt.IsZero() {
			meta["valued_at"] = val.ValuedAt.UTC().Format(time.RFC3339)
		}
	}
	for k, v := range extra {
		meta[k] = v
	}
	if len(meta) == 0 {
		return nil
	}
	return meta
}

func normalizeISO4217(cur catalog.Currency) (string, int, error) {
	code := strings.ToUpper(strings.TrimSpace(string(cur)))
	if len(code) != 3 {
		return "", 0, fmt.Errorf("currency %q must be a 3-letter ISO 4217 code", cur)
	}
	for i := 0; i < 3; i++ {
		if code[i] < 'A' || code[i] > 'Z' {
			return "", 0, fmt.Errorf("currency %q must be a 3-letter ISO 4217 code", cur)
		}
	}
	switch code {
	case "SOL", "BTC", "ETH", "XBT", "XRP", "ADA", "DOT", "LTC", "BNB", "TRX", "TON", "XLM", "DAI", "XMR", "BCH", "UNI", "SUI":
		return "", 0, fmt.Errorf("currency %q is a non-fiat crypto asset; value to an ISO 4217 fiat currency first", cur)
	}
	return code, currencyMinorDecimals(code), nil
}

func currencyMinorDecimals(code string) int {
	switch code {
	case "BIF", "CLP", "DJF", "GNF", "ISK", "JPY", "KMF", "KRW", "PYG", "RWF", "UGX", "VND", "VUV", "XAF", "XOF", "XPF":
		return 0
	case "BHD", "IQD", "JOD", "KWD", "LYD", "OMR", "TND":
		return 3
	default:
		return 2
	}
}

func decimalToMinorUnits(d catalog.Decimal, minorDecimals int) (int64, error) {
	trimmed := catalog.Decimal(strings.TrimSpace(string(d)))
	if trimmed == "" {
		return 0, errors.New("decimal is empty")
	}
	return trimmed.ParseInt64(minorDecimals)
}

func formatMajorDecimal(d catalog.Decimal, minorDecimals int) (string, error) {
	minor, err := decimalToMinorUnits(d, minorDecimals)
	if err != nil {
		return "", err
	}
	if minor < 0 {
		return "", fmt.Errorf("amount %q must be non-negative", d)
	}
	return formatMinorAsMajor(minor, minorDecimals), nil
}

func formatMinorAsMajor(minor int64, minorDecimals int) string {
	if minorDecimals <= 0 {
		return strconv.FormatInt(minor, 10)
	}
	text := strconv.FormatInt(minor, 10)
	if len(text) <= minorDecimals {
		text = strings.Repeat("0", minorDecimals-len(text)+1) + text
	}
	return text[:len(text)-minorDecimals] + "." + text[len(text)-minorDecimals:]
}

func percentageToPPM(pct float64) (int, error) {
	if math.IsNaN(pct) || math.IsInf(pct, 0) || pct < 0 || pct > 100 {
		return 0, fmt.Errorf("invalid tax percentage %v", pct)
	}
	ppm := int(math.Round(pct * 10_000))
	if ppm < 0 || ppm > maxRatePPM {
		return 0, fmt.Errorf("tax rate_ppm %d out of range", ppm)
	}
	return ppm, nil
}

func mapTaxType(raw string) billing.TaxType {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "sales_tax":
		return billing.TaxTypeSalesTax
	case "vat":
		return billing.TaxTypeVAT
	case "gst":
		return billing.TaxTypeGST
	case "hst":
		return billing.TaxTypeHST
	case "pst":
		return billing.TaxTypePST
	case "qst":
		return billing.TaxTypeQST
	default:
		return billing.TaxTypeOther
	}
}

func mapTaxabilityReason(raw string, amount int64, reqExempt billing.TaxExempt) billing.TaxabilityReason {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "standard_rated", "standard", "taxable":
		return billing.TaxabilityStandard
	case "zero_rated":
		return billing.TaxabilityZeroRated
	case "reverse_charge":
		return billing.TaxabilityReverseCharge
	case "exempt", "customer_exempt", "product_exempt", "exempt_customer", "exempt_product":
		return billing.TaxabilityExempt
	case "not_subject_to_tax", "not_registered", "not_collecting", "outside_scope", "no_nexus":
		return billing.TaxabilityNotSubjectToTax
	}
	if amount > 0 {
		return billing.TaxabilityStandard
	}
	switch reqExempt {
	case billing.TaxExemptReverse:
		return billing.TaxabilityReverseCharge
	case billing.TaxExemptExempt:
		return billing.TaxabilityExempt
	default:
		return billing.TaxabilityNotSubjectToTax
	}
}

func buildDisplayName(rate calculateTaxRate, reason billing.TaxabilityReason) string {
	if name := strings.TrimSpace(rate.DisplayName); name != "" {
		return truncateString(name, 200)
	}
	if jur := strings.TrimSpace(rate.Jurisdiction); jur != "" {
		return truncateString(jur, 200)
	}
	switch reason {
	case billing.TaxabilityReverseCharge:
		return "Reverse Charge"
	case billing.TaxabilityExempt:
		return "Tax Exempt"
	case billing.TaxabilityZeroRated:
		return "Zero Rated"
	case billing.TaxabilityNotSubjectToTax:
		return "Not Subject to Tax"
	}
	switch mapTaxType(rate.TaxType) {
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

func buildJurisdiction(rate calculateTaxRate) string {
	if jur := strings.TrimSpace(rate.Jurisdiction); jur != "" {
		return truncateString(jur, 128)
	}
	country := strings.ToUpper(strings.TrimSpace(rate.Country))
	state := strings.ToUpper(strings.TrimSpace(rate.State))
	if country != "" && state != "" {
		return truncateString(country+"-"+state, 128)
	}
	return truncateString(country, 128)
}

func copyIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func truncateString(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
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
	return s[:n]
}
