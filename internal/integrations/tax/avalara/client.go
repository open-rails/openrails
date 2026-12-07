// Package avalara implements a standalone Avalara AvaTax REST v2 adapter for
// billing.TaxCalculator over the hardened taxhttp client. It supports US sales
// tax (including SST) and 190+ international jurisdictions, including fiat-valued
// Solana USDC/SOL transactions.
package avalara

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/integrations/tax/taxhttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

const (
	// LiveBaseURL is the production Avalara AvaTax REST v2 base URL.
	LiveBaseURL = "https://rest.avatax.com"
	// SandboxBaseURL is the sandbox Avalara AvaTax REST v2 base URL.
	SandboxBaseURL = "https://sandbox-rest.avatax.com"
	// DefaultClientHeader is sent on every AvaTax request in X-Avalara-Client.
	DefaultClientHeader = "OpenRails; 1.0; OpenRails; RESTv2"
	// DefaultShippingTaxCode is Avalara's standard freight/shipping tax code
	// used when a merchant has not configured a custom shipping tax code.
	DefaultShippingTaxCode = "FR020100"
	// ProviderName identifies this adapter in taxhttp diagnostics.
	ProviderName = "avalara"

	maxDisplayNameBytes   = 200
	maxTransactionCodeLen = 50
	ppmScale              = 1_000_000
)

// Config configures a standalone Avalara AvaTax REST v2 TaxCalculator.
type Config struct {
	// Environment selects LiveBaseURL ("live") or SandboxBaseURL ("sandbox").
	// Defaults to "live" when empty.
	Environment string
	// BaseURL optionally overrides the default AvaTax base URL (primarily for
	// loopback test seams against sandbox).
	BaseURL string
	// AccountID is the Avalara Account ID used for HTTP Basic Auth.
	AccountID string
	// LicenseKey is the Avalara License Key used for HTTP Basic Auth.
	LicenseKey string
	// CompanyCode is the Avalara Company Code registered in AvaTax (required).
	CompanyCode string
	// OriginAddress optionally provides the merchant's shipFrom address on
	// every AvaTax transaction.
	OriginAddress *billing.TaxAddress
	// ProviderKey optionally stamps TaxCalculationResult.ProviderKey.
	ProviderKey string
	// ClientHeader overrides X-Avalara-Client when non-empty.
	ClientHeader string
	// Timeout caps outbound AvaTax HTTP requests (defaults to taxhttp.DefaultTimeout).
	Timeout time.Duration
	// Policy enforces outbound SSRF rules (defaults to strict public unicast).
	Policy httpx.Policy
	// Transport optionally overrides the underlying HTTP RoundTripper.
	Transport http.RoundTripper
	// AllowInsecureLoopback permits http:// loopback BaseURL overrides in tests.
	AllowInsecureLoopback bool
}

// Client implements billing.TaxCalculator against Avalara AvaTax REST v2.
type Client struct {
	httpClient    *taxhttp.Client
	companyCode   string
	originAddress *billing.TaxAddress
	providerKey   string
	authHeader    string
	clientHeader  string
	secrets       []string
}

var _ billing.TaxCalculator = (*Client)(nil)

// New constructs a hardened Avalara AvaTax REST v2 TaxCalculator.
func New(cfg Config) (*Client, error) {
	if containsControlChar(cfg.AccountID) {
		return nil, errors.New("avalara: account_id contains invalid characters")
	}
	accountID := strings.TrimSpace(cfg.AccountID)
	if accountID == "" {
		return nil, errors.New("avalara: account_id is required")
	}
	if strings.ContainsRune(accountID, ':') {
		return nil, errors.New("avalara: account_id contains invalid characters")
	}
	if containsControlChar(cfg.LicenseKey) {
		return nil, errors.New("avalara: license_key contains invalid characters")
	}
	licenseKey := strings.TrimSpace(cfg.LicenseKey)
	if licenseKey == "" {
		return nil, errors.New("avalara: license_key is required")
	}
	if containsControlChar(cfg.CompanyCode) {
		return nil, errors.New("avalara: company_code is invalid")
	}
	companyCode := strings.TrimSpace(cfg.CompanyCode)
	if companyCode == "" {
		return nil, errors.New("avalara: company_code is required")
	}
	if companyCode == "." || companyCode == ".." || len(companyCode) > maxTransactionCodeLen {
		return nil, errors.New("avalara: company_code is invalid")
	}

	env := strings.ToLower(strings.TrimSpace(cfg.Environment))
	if env == "" {
		env = "live"
	}
	var defaultBaseURL string
	switch env {
	case "live":
		defaultBaseURL = LiveBaseURL
	case "sandbox":
		defaultBaseURL = SandboxBaseURL
	default:
		return nil, fmt.Errorf("avalara: unsupported environment %q (must be live or sandbox)", cfg.Environment)
	}

	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = defaultBaseURL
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

	clientHeader := strings.TrimSpace(cfg.ClientHeader)
	if clientHeader == "" {
		clientHeader = DefaultClientHeader
	}

	var originCopy *billing.TaxAddress
	if cfg.OriginAddress != nil && strings.TrimSpace(cfg.OriginAddress.Country) != "" {
		cp := *cfg.OriginAddress
		originCopy = &cp
	}

	basicToken := base64.StdEncoding.EncodeToString([]byte(accountID + ":" + licenseKey))
	return &Client{
		httpClient:    httpClient,
		companyCode:   companyCode,
		originAddress: originCopy,
		providerKey:   strings.TrimSpace(cfg.ProviderKey),
		authHeader:    "Basic " + basicToken,
		clientHeader:  clientHeader,
		secrets:       []string{basicToken, licenseKey, accountID},
	}, nil
}

func (c *Client) headers() map[string]string {
	return map[string]string{
		"Authorization":    c.authHeader,
		"X-Avalara-Client": c.clientHeader,
	}
}

// doJSON wraps taxhttp.Client.DoJSON and scrubs any exact occurrence of this
// client's accountID, licenseKey, or basic auth token from returned *taxhttp.Error
// fields so upstream error echoes can never leak credentials.
func (c *Client) doJSON(ctx context.Context, req taxhttp.Request, out any) error {
	err := c.httpClient.DoJSON(ctx, req, out)
	if err == nil {
		return nil
	}
	var te *taxhttp.Error
	if errors.As(err, &te) {
		for _, sec := range c.secrets {
			if sec == "" {
				continue
			}
			if strings.Contains(te.Code, sec) {
				te.Code = ""
			}
			if strings.Contains(te.Message, sec) {
				te.Message = ""
			}
		}
	}
	return err
}

// Calculate computes tax via AvaTax POST /api/v2/transactions/create using a
// non-committed SalesOrder transaction.
func (c *Client) Calculate(ctx context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
	inclusive := req.Behavior == billing.TaxBehaviorInclusive
	lines := make([]avaLineItem, 0, len(req.Lines)+1)
	linePosByNumber := make(map[string]*int, len(req.Lines)+1)

	for i, l := range req.Lines {
		amt, err := decimalToJSONNumber(l.Amount)
		if err != nil {
			return billing.TaxCalculationResult{}, fmt.Errorf("avalara: calculate line %d amount: %w", i, err)
		}
		qty := l.Quantity
		if qty <= 0 {
			qty = 1
		}
		num := strconv.Itoa(i)
		pos := l.Position
		if pos < 0 || pos >= len(req.Lines) {
			pos = i
		}
		posCopy := pos
		linePosByNumber[num] = &posCopy
		lines = append(lines, avaLineItem{
			Number:      num,
			Quantity:    qty,
			Amount:      amt,
			TaxCode:     strings.TrimSpace(l.TaxCode),
			ItemCode:    truncateUTF8Bytes(strings.TrimSpace(l.ProductKey), maxTransactionCodeLen),
			Description: strings.TrimSpace(l.Description),
			TaxIncluded: inclusive,
		})
	}

	if req.ShippingAmount.Sign() > 0 {
		shipAmt, err := decimalToJSONNumber(req.ShippingAmount)
		if err != nil {
			return billing.TaxCalculationResult{}, fmt.Errorf("avalara: calculate shipping amount: %w", err)
		}
		shipTaxCode := strings.TrimSpace(req.ShippingTaxCode)
		if shipTaxCode == "" {
			shipTaxCode = DefaultShippingTaxCode
		}
		linePosByNumber["shipping"] = nil
		lines = append(lines, avaLineItem{
			Number:      "shipping",
			Quantity:    1,
			Amount:      shipAmt,
			TaxCode:     shipTaxCode,
			ItemCode:    "shipping",
			Description: "Shipping",
			TaxIncluded: inclusive,
		})
	}

	if len(lines) == 0 {
		return billing.TaxCalculationResult{
			ProviderKey:        c.providerKey,
			TaxAmount:          "0",
			TaxInclusiveAmount: "0",
		}, nil
	}

	body := avaCreateTransaction{
		Type:         "SalesOrder",
		Commit:       false,
		CompanyCode:  c.companyCode,
		Date:         formatDate(req.CalculatedAt),
		CustomerCode: customerCode(req.CustomerID, req.CustomerEmail),
		CurrencyCode: normalizeCurrency(req.Currency),
		Email:        strings.TrimSpace(req.CustomerEmail),
		Addresses:    buildAddresses(c.originAddress, req.Address),
		Lines:        lines,
	}
	applyExemption(&body, req.CustomerTaxID, req.TaxExempt)

	var resp avaTransactionResponse
	if err := c.doJSON(ctx, taxhttp.Request{
		Operation: "calculate",
		Method:    http.MethodPost,
		Path:      "/api/v2/transactions/create",
		Body:      body,
		Headers:   c.headers(),
	}, &resp); err != nil {
		return billing.TaxCalculationResult{}, err
	}

	return c.parseCalculationResponse(req, linePosByNumber, resp)
}

// Commit records an invoice transaction in AvaTax via
// POST /api/v2/transactions/createoradjust with type SalesInvoice and commit: true.
// Using a deterministic transaction code ("inv_<invoice_id>") guarantees
// idempotency across River job retries.
func (c *Client) Commit(ctx context.Context, req billing.TaxCommitRequest) (billing.TaxCommitResult, error) {
	if req.InvoiceID.IsZero() {
		return billing.TaxCommitResult{}, errors.New("avalara: commit invoice_id is required")
	}
	txnCode := "inv_" + req.InvoiceID.String()
	inclusive := req.Behavior == billing.TaxBehaviorInclusive ||
		(req.Behavior == "" && req.TaxInclusiveAmount.Sign() > 0 && req.TaxAmount.Sign() == 0)

	lines := make([]avaLineItem, 0, len(req.Lines)+1)
	for i, l := range req.Lines {
		rawAmt := l.TaxableAmount
		if strings.TrimSpace(string(rawAmt)) == "" {
			rawAmt = l.Subtotal
		}
		amt, err := decimalToJSONNumber(rawAmt)
		if err != nil {
			return billing.TaxCommitResult{}, fmt.Errorf("avalara: commit line %d amount: %w", i, err)
		}
		qty := l.Quantity
		if qty <= 0 {
			qty = 1
		}
		lines = append(lines, avaLineItem{
			Number:      strconv.Itoa(i),
			Quantity:    qty,
			Amount:      amt,
			TaxCode:     strings.TrimSpace(l.TaxCode),
			ItemCode:    truncateUTF8Bytes(strings.TrimSpace(l.ProductKey), maxTransactionCodeLen),
			Description: strings.TrimSpace(l.Description),
			TaxIncluded: inclusive,
		})
	}

	if req.ShippingAmount.Sign() > 0 {
		shipAmt, err := decimalToJSONNumber(req.ShippingAmount)
		if err != nil {
			return billing.TaxCommitResult{}, fmt.Errorf("avalara: commit shipping amount: %w", err)
		}
		shipTaxCode := strings.TrimSpace(req.ShippingTaxCode)
		if shipTaxCode == "" {
			shipTaxCode = DefaultShippingTaxCode
		}
		lines = append(lines, avaLineItem{
			Number:      "shipping",
			Quantity:    1,
			Amount:      shipAmt,
			TaxCode:     shipTaxCode,
			ItemCode:    "shipping",
			Description: "Shipping",
			TaxIncluded: inclusive,
		})
	}

	if len(lines) == 0 {
		fallbackAmt := req.Subtotal
		if strings.TrimSpace(string(fallbackAmt)) == "" || fallbackAmt.IsZero() {
			fallbackAmt = req.Total
		}
		amt, err := decimalToJSONNumber(fallbackAmt)
		if err != nil {
			return billing.TaxCommitResult{}, fmt.Errorf("avalara: commit amount: %w", err)
		}
		lines = append(lines, avaLineItem{
			Number:      "0",
			Quantity:    1,
			Amount:      amt,
			Description: "Invoice total",
			TaxIncluded: inclusive,
		})
	}

	model := avaCreateTransaction{
		Type:         "SalesInvoice",
		Commit:       true,
		Code:         txnCode,
		CompanyCode:  c.companyCode,
		Date:         formatDate(req.CommittedAt),
		CustomerCode: customerCode(req.CustomerID, req.CustomerEmail),
		CurrencyCode: normalizeCurrency(req.Currency),
		Email:        strings.TrimSpace(req.CustomerEmail),
		Addresses:    buildAddresses(c.originAddress, req.Address),
		Lines:        lines,
	}
	if req.InvoiceNumber > 0 {
		model.ReferenceCode = truncateUTF8Bytes(strconv.FormatInt(req.InvoiceNumber, 10), maxTransactionCodeLen)
	}
	applyExemption(&model, req.CustomerTaxID, req.TaxExempt)

	payload := avaCreateOrAdjust{
		AdjustmentReason:       "Other",
		AdjustmentDescription:  "OpenRails invoice commit",
		CreateTransactionModel: model,
	}

	var resp avaTransactionResponse
	if err := c.doJSON(ctx, taxhttp.Request{
		Operation: "commit",
		Method:    http.MethodPost,
		Path:      "/api/v2/transactions/createoradjust",
		Body:      payload,
		Headers:   c.headers(),
	}, &resp); err != nil {
		return billing.TaxCommitResult{}, err
	}

	return billing.TaxCommitResult{
		TransactionID: firstNonEmpty(strings.TrimSpace(resp.Code), txnCode),
	}, nil
}

// Reverse voids a committed transaction (with automatic locked-period fallback
// to a full RefundTransaction), issues an idempotent full RefundTransaction, or
// records a partial ReturnInvoice credit note with a TaxDate override
// referencing the original invoice date.
func (c *Client) Reverse(ctx context.Context, req billing.TaxReversalRequest) (billing.TaxReversalResult, error) {
	if containsControlChar(req.ExternalTransactionID) {
		return billing.TaxReversalResult{}, errors.New("avalara: reverse transaction code is invalid")
	}
	txnCode := strings.TrimSpace(req.ExternalTransactionID)
	if txnCode == "" && !req.InvoiceID.IsZero() {
		txnCode = "inv_" + req.InvoiceID.String()
	}
	if txnCode == "" {
		return billing.TaxReversalResult{}, errors.New("avalara: reverse external_transaction_id or invoice_id is required")
	}
	if txnCode == "." || txnCode == ".." {
		return billing.TaxReversalResult{}, errors.New("avalara: reverse transaction code is invalid")
	}

	revCode := buildReversalCode(req.Reference, req.InvoiceID)
	basePath := fmt.Sprintf(
		"/api/v2/companies/%s/transactions/%s",
		url.PathEscape(c.companyCode),
		url.PathEscape(txnCode),
	)

	if req.IsVoid {
		var voidResp avaTransactionResponse
		err := c.doJSON(ctx, taxhttp.Request{
			Operation: "void",
			Method:    http.MethodPost,
			Path:      basePath + "/void",
			Body:      avaVoidRequest{Code: "DocVoided"},
			Headers:   c.headers(),
		}, &voidResp)
		if err == nil {
			return billing.TaxReversalResult{
				ReversalID: firstNonEmpty(strings.TrimSpace(voidResp.Code), txnCode),
			}, nil
		}
		if isAlreadyVoidedError(err) {
			return billing.TaxReversalResult{ReversalID: txnCode}, nil
		}
		if isLockedPeriodError(err) {
			return c.refundFull(ctx, basePath, revCode, req)
		}
		return billing.TaxReversalResult{}, err
	}

	if req.IsFull {
		return c.refundFull(ctx, basePath, revCode, req)
	}

	return c.reversePartial(ctx, revCode, req)
}

func (c *Client) refundFull(ctx context.Context, txnBasePath, revCode string, req billing.TaxReversalRequest) (billing.TaxReversalResult, error) {
	body := avaRefundRequest{
		RefundTransactionCode: revCode,
		RefundDate:            formatDate(req.ReversedAt),
		RefundType:            "Full",
		ReferenceCode:         truncateUTF8Bytes(strings.TrimSpace(req.Reference), maxTransactionCodeLen),
	}
	var resp avaTransactionResponse
	err := c.doJSON(ctx, taxhttp.Request{
		Operation: "refund",
		Method:    http.MethodPost,
		Path:      txnBasePath + "/refund",
		Body:      body,
		Headers:   c.headers(),
	}, &resp)
	if err == nil {
		return billing.TaxReversalResult{
			ReversalID: firstNonEmpty(strings.TrimSpace(resp.Code), revCode),
		}, nil
	}
	if !isTransactionAlreadyExistsError(err) {
		return billing.TaxReversalResult{}, err
	}
	return c.verifyExistingRefund(ctx, revCode, err)
}

func (c *Client) verifyExistingRefund(ctx context.Context, revCode string, conflictErr error) (billing.TaxReversalResult, error) {
	lookupPath := fmt.Sprintf(
		"/api/v2/companies/%s/transactions/%s?documentType=ReturnInvoice",
		url.PathEscape(c.companyCode),
		url.PathEscape(revCode),
	)
	var existing avaTransactionResponse
	if err := c.doJSON(ctx, taxhttp.Request{
		Operation: "refund_verify",
		Method:    http.MethodGet,
		Path:      lookupPath,
		Headers:   c.headers(),
	}, &existing); err != nil {
		return billing.TaxReversalResult{}, err
	}
	status := strings.ToLower(strings.TrimSpace(existing.Status))
	if status == "cancelled" || status == "canceled" || status == "voided" {
		return billing.TaxReversalResult{}, conflictErr
	}
	return billing.TaxReversalResult{
		ReversalID: firstNonEmpty(strings.TrimSpace(existing.Code), revCode),
	}, nil
}

func (c *Client) reversePartial(ctx context.Context, revCode string, req billing.TaxReversalRequest) (billing.TaxReversalResult, error) {
	inclusive := req.Behavior == billing.TaxBehaviorInclusive ||
		(req.Behavior == "" && req.TaxInclusiveAmount.Sign() > 0 && req.TaxAmount.Sign() == 0)

	lines := make([]avaLineItem, 0, max(len(req.Lines), 1))
	for i, l := range req.Lines {
		amt, err := negateJSONNumber(l.Subtotal)
		if err != nil {
			return billing.TaxReversalResult{}, fmt.Errorf("avalara: reverse line %d subtotal: %w", i, err)
		}
		qty := l.Quantity
		if qty <= 0 {
			qty = 1
		}
		lines = append(lines, avaLineItem{
			Number:      strconv.Itoa(i),
			Quantity:    qty,
			Amount:      amt,
			TaxCode:     strings.TrimSpace(l.TaxCode),
			ItemCode:    truncateUTF8Bytes(strings.TrimSpace(l.ProductKey), maxTransactionCodeLen),
			Description: strings.TrimSpace(l.Description),
			TaxIncluded: inclusive,
		})
	}
	if len(lines) == 0 {
		rawAmt := req.Subtotal
		if strings.TrimSpace(string(rawAmt)) == "" || rawAmt.IsZero() {
			rawAmt = req.Amount
		}
		amt, err := negateJSONNumber(rawAmt)
		if err != nil {
			return billing.TaxReversalResult{}, fmt.Errorf("avalara: reverse amount: %w", err)
		}
		lines = append(lines, avaLineItem{
			Number:      "0",
			Quantity:    1,
			Amount:      amt,
			Description: firstNonEmpty(strings.TrimSpace(req.Reason), "Credit note / partial refund"),
			TaxIncluded: inclusive,
		})
	}

	origDate := req.OriginalInvoiceDate
	if origDate.IsZero() {
		origDate = req.ReversedAt
	}
	reason := firstNonEmpty(strings.TrimSpace(req.Reason), "Credit note / partial refund")

	model := avaCreateTransaction{
		Type:          "ReturnInvoice",
		Commit:        true,
		Code:          revCode,
		CompanyCode:   c.companyCode,
		Date:          formatDate(req.ReversedAt),
		CustomerCode:  customerCode(req.CustomerID, ""),
		CurrencyCode:  normalizeCurrency(req.Currency),
		ReferenceCode: truncateUTF8Bytes(strings.TrimSpace(req.Reference), maxTransactionCodeLen),
		Addresses:     buildAddresses(c.originAddress, req.Address),
		TaxOverride: &avaTaxOverride{
			Type:    "TaxDate",
			TaxDate: formatDate(origDate),
			Reason:  reason,
		},
		Lines: lines,
	}
	applyExemption(&model, req.CustomerTaxID, req.TaxExempt)

	payload := avaCreateOrAdjust{
		AdjustmentReason:       "Other",
		AdjustmentDescription:  "OpenRails partial tax reversal",
		CreateTransactionModel: model,
	}

	var resp avaTransactionResponse
	if err := c.doJSON(ctx, taxhttp.Request{
		Operation: "reverse",
		Method:    http.MethodPost,
		Path:      "/api/v2/transactions/createoradjust",
		Body:      payload,
		Headers:   c.headers(),
	}, &resp); err != nil {
		return billing.TaxReversalResult{}, err
	}

	return billing.TaxReversalResult{
		ReversalID: firstNonEmpty(strings.TrimSpace(resp.Code), revCode),
	}, nil
}

type parsedDetailAmount struct {
	minor     int64
	remainder *big.Rat
}

func (c *Client) parseCalculationResponse(
	req billing.TaxCalculationRequest,
	linePosByNumber map[string]*int,
	resp avaTransactionResponse,
) (billing.TaxCalculationResult, error) {
	minorDecimals := minorDecimalsForCurrency(req.Currency)
	defaultInclusive := req.Behavior == billing.TaxBehaviorInclusive

	var outLines []billing.TaxCalculatedLine
	var sumExclMinor, sumInclMinor int64

	appendLine := func(line billing.TaxCalculatedLine, taxMinor int64) error {
		if line.Inclusive {
			if taxMinor > math.MaxInt64-sumInclMinor {
				return errors.New("avalara: tax_inclusive_amount overflows int64")
			}
			sumInclMinor += taxMinor
		} else {
			if taxMinor > math.MaxInt64-sumExclMinor {
				return errors.New("avalara: tax_amount overflows int64")
			}
			sumExclMinor += taxMinor
		}
		outLines = append(outLines, line)
		return nil
	}

	for _, respLine := range resp.Lines {
		pos := linePosByNumber[respLine.LineNumber]
		inclusive := defaultInclusive
		if respLine.TaxIncluded != nil {
			inclusive = *respLine.TaxIncluded
		}

		if len(respLine.Details) == 0 {
			lineTaxNum := respLine.Tax
			if strings.TrimSpace(string(lineTaxNum)) == "" {
				lineTaxNum = respLine.TaxCalculated
			}
			lineTaxMinor, err := parseNonNegativeMinor(lineTaxNum, minorDecimals)
			if err != nil {
				return billing.TaxCalculationResult{}, fmt.Errorf("avalara: parse line tax: %w", err)
			}
			if lineTaxMinor > 0 {
				taxableMinor, err := parseNonNegativeMinor(respLine.TaxableAmount, minorDecimals)
				if err != nil {
					return billing.TaxCalculationResult{}, fmt.Errorf("avalara: parse line taxable amount: %w", err)
				}
				var posCopy *int
				if pos != nil {
					v := *pos
					posCopy = &v
				}
				if err := appendLine(billing.TaxCalculatedLine{
					LinePosition:     posCopy,
					DisplayName:      "Tax",
					TaxType:          billing.TaxTypeOther,
					Inclusive:        inclusive,
					TaxableAmount:    catalog.FormatDecimal(taxableMinor, minorDecimals),
					TaxAmount:        catalog.FormatDecimal(lineTaxMinor, minorDecimals),
					TaxabilityReason: billing.TaxabilityStandard,
				}, lineTaxMinor); err != nil {
					return billing.TaxCalculationResult{}, err
				}
			}
			continue
		}

		detailAmounts := make([]parsedDetailAmount, len(respLine.Details))
		for i, d := range respLine.Details {
			taxNum := d.Tax
			if strings.TrimSpace(string(taxNum)) == "" {
				taxNum = d.TaxCalculated
			}
			minor, rem, err := parseNonNegativeMinorWithRemainder(taxNum, minorDecimals)
			if err != nil {
				return billing.TaxCalculationResult{}, fmt.Errorf("avalara: parse detail tax: %w", err)
			}
			detailAmounts[i] = parsedDetailAmount{minor: minor, remainder: rem}
		}

		// Reconcile sub-cent multi-jurisdiction rounding drift against AvaTax's
		// authoritative line tax using largest-remainder adjustment.
		if strings.TrimSpace(string(respLine.Tax)) != "" {
			targetLineMinor, err := parseNonNegativeMinor(respLine.Tax, minorDecimals)
			if err != nil {
				return billing.TaxCalculationResult{}, fmt.Errorf("avalara: parse line tax: %w", err)
			}
			reconcileDetailRounding(detailAmounts, targetLineMinor)
		}

		for i, d := range respLine.Details {
			taxMinor := detailAmounts[i].minor
			taxableNum := d.TaxableAmount
			if strings.TrimSpace(string(taxableNum)) == "" {
				taxableNum = respLine.TaxableAmount
			}
			taxableMinor, err := parseNonNegativeMinor(taxableNum, minorDecimals)
			if err != nil {
				return billing.TaxCalculationResult{}, fmt.Errorf("avalara: parse detail taxable amount: %w", err)
			}
			exemptNum := d.ExemptAmount
			if strings.TrimSpace(string(exemptNum)) == "" {
				exemptNum = respLine.ExemptAmount
			}
			ratePPM := rateToPPM(d.Rate)
			displayName := truncateUTF8Bytes(firstNonEmpty(
				strings.TrimSpace(d.TaxName),
				strings.TrimSpace(d.JurisName),
				"Tax",
			), maxDisplayNameBytes)
			jurisdiction := firstNonEmpty(
				strings.TrimSpace(d.JurisName),
				strings.TrimSpace(d.Region),
				strings.TrimSpace(d.Country),
			)
			var provRef string
			if d.ID != 0 {
				provRef = strconv.FormatInt(d.ID, 10)
			}
			var posCopy *int
			if pos != nil {
				v := *pos
				posCopy = &v
			}
			if err := appendLine(billing.TaxCalculatedLine{
				LinePosition:     posCopy,
				DisplayName:      displayName,
				Jurisdiction:     jurisdiction,
				TaxType:          mapTaxType(d.TaxType, d.TaxSubTypeID, d.TaxName),
				RatePPM:          ratePPM,
				Inclusive:        inclusive,
				TaxableAmount:    catalog.FormatDecimal(taxableMinor, minorDecimals),
				TaxAmount:        catalog.FormatDecimal(taxMinor, minorDecimals),
				TaxabilityReason: mapTaxabilityReason(req.TaxExempt, taxMinor, ratePPM, exemptNum, d.NonTaxableAmount, d.NonTaxableType),
				ProviderRef:      provRef,
			}, taxMinor); err != nil {
				return billing.TaxCalculationResult{}, err
			}
		}
	}

	if len(outLines) == 0 && len(resp.Summary) > 0 {
		for _, s := range resp.Summary {
			taxNum := s.Tax
			if strings.TrimSpace(string(taxNum)) == "" {
				taxNum = s.TaxCalculated
			}
			taxMinor, err := parseNonNegativeMinor(taxNum, minorDecimals)
			if err != nil {
				return billing.TaxCalculationResult{}, fmt.Errorf("avalara: parse summary tax: %w", err)
			}
			taxableMinor, err := parseNonNegativeMinor(s.Taxable, minorDecimals)
			if err != nil {
				return billing.TaxCalculationResult{}, fmt.Errorf("avalara: parse summary taxable: %w", err)
			}
			ratePPM := rateToPPM(s.Rate)
			displayName := truncateUTF8Bytes(firstNonEmpty(
				strings.TrimSpace(s.TaxName),
				strings.TrimSpace(s.JurisName),
				"Tax",
			), maxDisplayNameBytes)
			jurisdiction := firstNonEmpty(
				strings.TrimSpace(s.JurisName),
				strings.TrimSpace(s.Region),
				strings.TrimSpace(s.Country),
			)
			if err := appendLine(billing.TaxCalculatedLine{
				DisplayName:      displayName,
				Jurisdiction:     jurisdiction,
				TaxType:          mapTaxType(s.TaxType, "", s.TaxName),
				RatePPM:          ratePPM,
				Inclusive:        defaultInclusive,
				TaxableAmount:    catalog.FormatDecimal(taxableMinor, minorDecimals),
				TaxAmount:        catalog.FormatDecimal(taxMinor, minorDecimals),
				TaxabilityReason: mapTaxabilityReason(req.TaxExempt, taxMinor, ratePPM, s.Exemption, s.NonTaxable, ""),
			}, taxMinor); err != nil {
				return billing.TaxCalculationResult{}, err
			}
		}
	}

	if len(outLines) == 0 {
		totalTaxNum := resp.TotalTax
		if strings.TrimSpace(string(totalTaxNum)) == "" {
			totalTaxNum = resp.TotalTaxCalculated
		}
		totalTaxMinor, err := parseNonNegativeMinor(totalTaxNum, minorDecimals)
		if err != nil {
			return billing.TaxCalculationResult{}, fmt.Errorf("avalara: parse totalTax: %w", err)
		}
		if totalTaxMinor > 0 {
			totalTaxableMinor, err := parseNonNegativeMinor(resp.TotalTaxable, minorDecimals)
			if err != nil {
				return billing.TaxCalculationResult{}, fmt.Errorf("avalara: parse totalTaxable: %w", err)
			}
			if err := appendLine(billing.TaxCalculatedLine{
				DisplayName:      "Tax",
				TaxType:          billing.TaxTypeOther,
				Inclusive:        defaultInclusive,
				TaxableAmount:    catalog.FormatDecimal(totalTaxableMinor, minorDecimals),
				TaxAmount:        catalog.FormatDecimal(totalTaxMinor, minorDecimals),
				TaxabilityReason: billing.TaxabilityStandard,
			}, totalTaxMinor); err != nil {
				return billing.TaxCalculationResult{}, err
			}
		}
	}

	calcID := strings.TrimSpace(resp.Code)
	if calcID == "" && resp.ID != 0 {
		calcID = strconv.FormatInt(resp.ID, 10)
	}

	return billing.TaxCalculationResult{
		ProviderKey:        c.providerKey,
		CalculationID:      calcID,
		TaxAmount:          catalog.FormatDecimal(sumExclMinor, minorDecimals),
		TaxInclusiveAmount: catalog.FormatDecimal(sumInclMinor, minorDecimals),
		Lines:              outLines,
	}, nil
}

// reconcileDetailRounding adjusts per-detail rounded minor units by at most ±1
// per detail (largest-remainder order) so their sum matches AvaTax's line-level
// rounded tax when sub-cent jurisdiction rates cause penny drift.
func reconcileDetailRounding(details []parsedDetailAmount, targetMinor int64) {
	if len(details) == 0 {
		return
	}
	var sum int64
	for _, d := range details {
		if d.minor > math.MaxInt64-sum {
			return
		}
		sum += d.minor
	}
	diff := targetMinor - sum
	if diff == 0 {
		return
	}
	absDiff := diff
	if absDiff < 0 {
		absDiff = -absDiff
	}
	// Only reconcile genuine sub-cent rounding drift (at most 1 minor unit per detail).
	if absDiff > int64(len(details)) {
		return
	}
	indices := make([]int, 0, len(details))
	for i, d := range details {
		if diff < 0 && d.minor <= 0 {
			continue
		}
		indices = append(indices, i)
	}
	if int64(len(indices)) < absDiff {
		return
	}
	slices.SortFunc(indices, func(a, b int) int {
		cmp := details[a].remainder.Cmp(details[b].remainder)
		if diff > 0 {
			if cmp != 0 {
				return -cmp // largest positive remainder first
			}
		} else {
			if cmp != 0 {
				return cmp // most negative remainder first
			}
		}
		return a - b
	})
	step := int64(1)
	if diff < 0 {
		step = -1
	}
	for i := int64(0); i < absDiff; i++ {
		details[indices[i]].minor += step
	}
}

// --- AvaTax REST v2 wire types ---

type avaCreateTransaction struct {
	Type                     string          `json:"type"`
	Commit                   bool            `json:"commit"`
	Code                     string          `json:"code,omitempty"`
	CompanyCode              string          `json:"companyCode"`
	Date                     string          `json:"date"`
	CustomerCode             string          `json:"customerCode"`
	CurrencyCode             string          `json:"currencyCode"`
	Email                    string          `json:"email,omitempty"`
	ReferenceCode            string          `json:"referenceCode,omitempty"`
	BusinessIdentificationNo string          `json:"businessIdentificationNo,omitempty"`
	EntityUseCode            string          `json:"entityUseCode,omitempty"`
	ExemptionNo              string          `json:"exemptionNo,omitempty"`
	Addresses                *avaAddresses   `json:"addresses,omitempty"`
	TaxOverride              *avaTaxOverride `json:"taxOverride,omitempty"`
	Lines                    []avaLineItem   `json:"lines"`
}

type avaCreateOrAdjust struct {
	AdjustmentReason       string               `json:"adjustmentReason"`
	AdjustmentDescription  string               `json:"adjustmentDescription,omitempty"`
	CreateTransactionModel avaCreateTransaction `json:"createTransactionModel"`
}

type avaAddresses struct {
	ShipFrom *avaAddress `json:"shipFrom,omitempty"`
	ShipTo   *avaAddress `json:"shipTo,omitempty"`
}

type avaAddress struct {
	Line1      string `json:"line1,omitempty"`
	Line2      string `json:"line2,omitempty"`
	City       string `json:"city,omitempty"`
	Region     string `json:"region,omitempty"`
	Country    string `json:"country,omitempty"`
	PostalCode string `json:"postalCode,omitempty"`
}

type avaLineItem struct {
	Number      string      `json:"number"`
	Quantity    int         `json:"quantity"`
	Amount      json.Number `json:"amount"`
	TaxCode     string      `json:"taxCode,omitempty"`
	ItemCode    string      `json:"itemCode,omitempty"`
	Description string      `json:"description,omitempty"`
	TaxIncluded bool        `json:"taxIncluded"`
}

type avaTaxOverride struct {
	Type    string `json:"type"`
	TaxDate string `json:"taxDate"`
	Reason  string `json:"reason"`
}

type avaVoidRequest struct {
	Code string `json:"code"`
}

type avaRefundRequest struct {
	RefundTransactionCode string `json:"refundTransactionCode,omitempty"`
	RefundDate            string `json:"refundDate"`
	RefundType            string `json:"refundType"`
	ReferenceCode         string `json:"referenceCode,omitempty"`
}

type avaTransactionResponse struct {
	ID                 int64                   `json:"id"`
	Code               string                  `json:"code"`
	Status             string                  `json:"status"`
	TotalAmount        json.Number             `json:"totalAmount"`
	TotalExempt        json.Number             `json:"totalExempt"`
	TotalTax           json.Number             `json:"totalTax"`
	TotalTaxable       json.Number             `json:"totalTaxable"`
	TotalTaxCalculated json.Number             `json:"totalTaxCalculated"`
	Lines              []avaTransactionLine    `json:"lines"`
	Summary            []avaTransactionSummary `json:"summary"`
}

type avaTransactionLine struct {
	ID            int64                  `json:"id"`
	LineNumber    string                 `json:"lineNumber"`
	TaxIncluded   *bool                  `json:"taxIncluded"`
	Tax           json.Number            `json:"tax"`
	TaxCalculated json.Number            `json:"taxCalculated"`
	TaxableAmount json.Number            `json:"taxableAmount"`
	ExemptAmount  json.Number            `json:"exemptAmount"`
	Details       []avaTransactionDetail `json:"details"`
}

type avaTransactionDetail struct {
	ID               int64       `json:"id"`
	Country          string      `json:"country"`
	Region           string      `json:"region"`
	JurisType        string      `json:"jurisType"`
	JurisName        string      `json:"jurisName"`
	TaxName          string      `json:"taxName"`
	TaxType          string      `json:"taxType"`
	TaxSubTypeID     string      `json:"taxSubTypeId"`
	Rate             json.Number `json:"rate"`
	Tax              json.Number `json:"tax"`
	TaxCalculated    json.Number `json:"taxCalculated"`
	TaxableAmount    json.Number `json:"taxableAmount"`
	ExemptAmount     json.Number `json:"exemptAmount"`
	NonTaxableAmount json.Number `json:"nonTaxableAmount"`
	NonTaxableType   string      `json:"nonTaxableType"`
}

type avaTransactionSummary struct {
	Country       string      `json:"country"`
	Region        string      `json:"region"`
	JurisType     string      `json:"jurisType"`
	JurisName     string      `json:"jurisName"`
	TaxName       string      `json:"taxName"`
	TaxType       string      `json:"taxType"`
	Rate          json.Number `json:"rate"`
	Tax           json.Number `json:"tax"`
	TaxCalculated json.Number `json:"taxCalculated"`
	Taxable       json.Number `json:"taxable"`
	Exemption     json.Number `json:"exemption"`
	NonTaxable    json.Number `json:"nonTaxable"`
}

// --- Helpers ---

func buildAddresses(origin, dest *billing.TaxAddress) *avaAddresses {
	from := toAvaAddress(origin)
	to := toAvaAddress(dest)
	if from == nil && to == nil {
		return nil
	}
	return &avaAddresses{
		ShipFrom: from,
		ShipTo:   to,
	}
}

func toAvaAddress(a *billing.TaxAddress) *avaAddress {
	if a == nil {
		return nil
	}
	country := strings.ToUpper(strings.TrimSpace(a.Country))
	if country == "" && strings.TrimSpace(a.Line1) == "" && strings.TrimSpace(a.City) == "" && strings.TrimSpace(a.State) == "" && strings.TrimSpace(a.PostalCode) == "" {
		return nil
	}
	return &avaAddress{
		Line1:      strings.TrimSpace(a.Line1),
		Line2:      strings.TrimSpace(a.Line2),
		City:       strings.TrimSpace(a.City),
		Region:     strings.TrimSpace(a.State),
		Country:    country,
		PostalCode: strings.TrimSpace(a.PostalCode),
	}
}

func applyExemption(tx *avaCreateTransaction, taxID *billing.TaxID, exempt billing.TaxExempt) {
	if taxID != nil {
		if val := strings.TrimSpace(taxID.Value); val != "" {
			tx.BusinessIdentificationNo = val
		}
	}
	switch exempt {
	case billing.TaxExemptExempt:
		tx.EntityUseCode = "L"
		tx.ExemptionNo = "EXEMPT"
	case billing.TaxExemptReverse:
		// For B2B VAT reverse charge, AvaTax uses businessIdentificationNo
		// natively; only apply North American entityUseCode/exemptionNo fallback
		// when no tax registration ID is present.
		if tx.BusinessIdentificationNo == "" {
			tx.EntityUseCode = "L"
			tx.ExemptionNo = "REVERSE_CHARGE"
		}
	}
}

func customerCode(id billing.CustomerID, email string) string {
	if !id.IsZero() {
		return boundCodeWithHash(id.String(), maxTransactionCodeLen)
	}
	if e := strings.TrimSpace(email); e != "" {
		return boundCodeWithHash(e, maxTransactionCodeLen)
	}
	return "anonymous"
}

func boundCodeWithHash(raw string, maxBytes int) string {
	if len(raw) <= maxBytes {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	hashHex := hex.EncodeToString(sum[:8]) // 16 hex chars
	prefixBudget := maxBytes - len(hashHex) - 1
	if prefixBudget <= 0 {
		return hashHex[:min(len(hashHex), maxBytes)]
	}
	return truncateUTF8Bytes(raw, prefixBudget) + "_" + hashHex
}

func normalizeCurrency(cur catalog.Currency) string {
	c := strings.ToUpper(strings.TrimSpace(string(cur)))
	if c == "" {
		return "USD"
	}
	return c
}

func formatDate(t time.Time) string {
	if t.IsZero() {
		t = time.Now().UTC()
	}
	return t.UTC().Format("2006-01-02")
}

func buildReversalCode(reference string, invoiceID billing.InvoiceID) string {
	raw := strings.TrimSpace(reference)
	if raw == "" && !invoiceID.IsZero() {
		raw = invoiceID.String()
	}
	if raw == "" {
		raw = "reversal"
	}
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' || ch == '.' || ch == ':' {
			b.WriteByte(ch)
		} else {
			b.WriteByte('_')
		}
	}
	clean := b.String()
	const prefix = "rev_"
	maxSuffix := maxTransactionCodeLen - len(prefix)
	if len(clean) <= maxSuffix {
		return prefix + clean
	}
	sum := sha256.Sum256([]byte(raw))
	hashHex := hex.EncodeToString(sum[:8]) // 16 hex chars
	return prefix + clean[:maxSuffix-len(hashHex)-1] + "_" + hashHex
}

func isAlreadyVoidedError(err error) bool {
	var te *taxhttp.Error
	if !errors.As(err, &te) {
		return false
	}
	if te.StatusCode != http.StatusBadRequest && te.StatusCode != http.StatusConflict {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(te.Code), "TransactionAlreadyCancelled") {
		return true
	}
	msg := strings.ToLower(te.Message)
	return strings.Contains(msg, "transactionalreadycancelled") ||
		strings.Contains(msg, "already cancelled") ||
		strings.Contains(msg, "already canceled") ||
		strings.Contains(msg, "already voided") ||
		strings.Contains(msg, "has been cancelled") ||
		strings.Contains(msg, "has been voided")
}

func isLockedPeriodError(err error) bool {
	var te *taxhttp.Error
	if !errors.As(err, &te) {
		return false
	}
	if te.StatusCode != http.StatusBadRequest && te.StatusCode != http.StatusConflict {
		return false
	}
	code := strings.ToLower(strings.TrimSpace(te.Code))
	msg := strings.ToLower(te.Message)
	switch code {
	case "cannotmodifylockedtransaction", "lockedtransactionerror":
		return true
	}
	return strings.Contains(msg, "cannotmodifylockedtransaction") ||
		strings.Contains(msg, "lockedtransactionerror") ||
		strings.Contains(msg, "locked") ||
		strings.Contains(msg, "closed period") ||
		strings.Contains(msg, "already been filed")
}

func isTransactionAlreadyExistsError(err error) bool {
	var te *taxhttp.Error
	if !errors.As(err, &te) {
		return false
	}
	if te.StatusCode != http.StatusBadRequest && te.StatusCode != http.StatusConflict {
		return false
	}
	code := strings.ToLower(strings.TrimSpace(te.Code))
	if code == "transactionalreadyexists" || code == "documentcodeconflict" {
		return true
	}
	msg := strings.ToLower(te.Message)
	return strings.Contains(msg, "transactionalreadyexists") ||
		strings.Contains(msg, "documentcodeconflict")
}

func containsControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func mapTaxType(taxType, subType, taxName string) billing.TaxType {
	switch strings.ToLower(strings.TrimSpace(taxType)) {
	case "sales", "use", "sellersuse", "sales_tax", "s", "u":
		return billing.TaxTypeSalesTax
	case "vat", "output", "input", "o", "i", "eu_vat":
		return billing.TaxTypeVAT
	case "gst":
		return billing.TaxTypeGST
	case "hst":
		return billing.TaxTypeHST
	case "pst":
		return billing.TaxTypePST
	case "qst":
		return billing.TaxTypeQST
	}
	switch strings.ToLower(strings.TrimSpace(subType)) {
	case "s", "u":
		return billing.TaxTypeSalesTax
	case "o", "i":
		return billing.TaxTypeVAT
	}
	nameUpper := strings.ToUpper(strings.TrimSpace(taxName))
	switch {
	case strings.Contains(nameUpper, "VAT"):
		return billing.TaxTypeVAT
	case strings.Contains(nameUpper, "HST"):
		return billing.TaxTypeHST
	case strings.Contains(nameUpper, "QST"):
		return billing.TaxTypeQST
	case strings.Contains(nameUpper, "PST"):
		return billing.TaxTypePST
	case strings.Contains(nameUpper, "GST"):
		return billing.TaxTypeGST
	case strings.Contains(nameUpper, "SALES"), strings.Contains(nameUpper, "USE TAX"):
		return billing.TaxTypeSalesTax
	default:
		return billing.TaxTypeOther
	}
}

func mapTaxabilityReason(
	exempt billing.TaxExempt,
	taxMinor int64,
	ratePPM int,
	exemptNum, nonTaxableNum json.Number,
	nonTaxableType string,
) billing.TaxabilityReason {
	if taxMinor > 0 {
		return billing.TaxabilityStandard
	}
	switch exempt {
	case billing.TaxExemptReverse:
		return billing.TaxabilityReverseCharge
	case billing.TaxExemptExempt:
		return billing.TaxabilityExempt
	}
	if isPositiveNumber(exemptNum) {
		return billing.TaxabilityExempt
	}
	if isPositiveNumber(nonTaxableNum) {
		nt := strings.ToLower(strings.TrimSpace(nonTaxableType))
		switch {
		case strings.Contains(nt, "reverse"):
			return billing.TaxabilityReverseCharge
		case strings.Contains(nt, "exempt"), strings.Contains(nt, "entity"):
			return billing.TaxabilityExempt
		default:
			return billing.TaxabilityNotSubjectToTax
		}
	}
	if ratePPM == 0 {
		return billing.TaxabilityZeroRated
	}
	return billing.TaxabilityStandard
}

func decimalToJSONNumber(d catalog.Decimal) (json.Number, error) {
	raw := strings.TrimSpace(string(d))
	if raw == "" {
		return json.Number("0"), nil
	}
	clean := catalog.Decimal(raw)
	if !clean.Valid() {
		return "", fmt.Errorf("invalid decimal %q", raw)
	}
	return json.Number(raw), nil
}

func negateJSONNumber(d catalog.Decimal) (json.Number, error) {
	raw := strings.TrimSpace(string(d))
	if raw == "" {
		return json.Number("0"), nil
	}
	clean := catalog.Decimal(raw)
	if !clean.Valid() {
		return "", fmt.Errorf("invalid decimal %q", raw)
	}
	if clean.IsZero() {
		return json.Number("0"), nil
	}
	if strings.HasPrefix(raw, "-") {
		return json.Number(raw), nil
	}
	return json.Number("-" + raw), nil
}

func minorDecimalsForCurrency(cur catalog.Currency) int {
	if u, ok := cur.Units(); ok {
		return u.MinorDecimals
	}
	switch strings.ToUpper(strings.TrimSpace(string(cur))) {
	case "BIF", "CLP", "DJF", "GNF", "HUF", "ISK", "JPY", "KMF", "KRW", "PYG", "RWF", "UGX", "VND", "VUV", "XAF", "XOF", "XPF":
		return 0
	case "BHD", "IQD", "JOD", "KWD", "LYD", "OMR", "TND":
		return 3
	default:
		return 2
	}
}

func parseNonNegativeMinor(n json.Number, minorDecimals int) (int64, error) {
	v, _, err := parseNonNegativeMinorWithRemainder(n, minorDecimals)
	return v, err
}

func parseNonNegativeMinorWithRemainder(n json.Number, minorDecimals int) (int64, *big.Rat, error) {
	raw := strings.TrimSpace(string(n))
	if raw == "" {
		return 0, new(big.Rat), nil
	}
	r, ok := new(big.Rat).SetString(raw)
	if !ok {
		return 0, nil, fmt.Errorf("invalid number %q", raw)
	}
	if r.Sign() <= 0 {
		return 0, new(big.Rat), nil
	}
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(minorDecimals)), nil)
	scaled := new(big.Rat).Mul(r, new(big.Rat).SetInt(scale))
	rounded, err := roundRatHalfEvenInt64(scaled)
	if err != nil {
		return 0, nil, err
	}
	rem := new(big.Rat).Sub(scaled, new(big.Rat).SetInt64(rounded))
	return rounded, rem, nil
}

func rateToPPM(n json.Number) int {
	raw := strings.TrimSpace(string(n))
	if raw == "" {
		return 0
	}
	r, ok := new(big.Rat).SetString(raw)
	if !ok || r.Sign() <= 0 {
		return 0
	}
	scaled := new(big.Rat).Mul(r, big.NewRat(ppmScale, 1))
	v, err := roundRatHalfEvenInt64(scaled)
	if err != nil || v < 0 {
		return 0
	}
	if v > ppmScale {
		return ppmScale
	}
	return int(v)
}

func isPositiveNumber(n json.Number) bool {
	raw := strings.TrimSpace(string(n))
	if raw == "" {
		return false
	}
	r, ok := new(big.Rat).SetString(raw)
	return ok && r.Sign() > 0
}

func roundRatHalfEvenInt64(r *big.Rat) (int64, error) {
	if r == nil || r.Sign() == 0 {
		return 0, nil
	}
	neg := r.Sign() < 0
	abs := new(big.Rat).Abs(r)
	q, rem := new(big.Int).QuoRem(abs.Num(), abs.Denom(), new(big.Int))
	twiceRem := new(big.Int).Lsh(rem, 1)
	cmp := twiceRem.Cmp(abs.Denom())
	if cmp > 0 || (cmp == 0 && q.Bit(0) == 1) {
		q.Add(q, big.NewInt(1))
	}
	if neg {
		q.Neg(q)
	}
	if !q.IsInt64() {
		return 0, errors.New("avalara: rounded monetary value overflows int64")
	}
	v := q.Int64()
	if v == math.MinInt64 {
		return 0, errors.New("avalara: rounded monetary value out of range")
	}
	return v, nil
}

func truncateUTF8Bytes(s string, maxBytes int) string {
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
	for n > 0 && !utf8.ValidString(s[:n]) {
		n--
	}
	return s[:n]
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
