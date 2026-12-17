// Package creditnotes implements pure calculation, validation, and wire
// conversion helpers for immutable GAAP / EU-VAT credit notes.
package creditnotes

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

const (
	// DocKindCreditNote is the document sequence kind in billing.merchant_document_sequences.
	DocKindCreditNote = "credit_note"
	// WalletGrantSource is the reserved wallet_grants.source for credit note wallet credits.
	WalletGrantSource = "credit_note"
	// MaxLines caps lines on a single credit note.
	MaxLines = 100
	// MaxMemoBytes caps credit note memo length.
	MaxMemoBytes = 2000
	// MaxDescriptionBytes caps credit note line description length.
	MaxDescriptionBytes = 500
)

var (
	ErrNotFound = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Credit note not found.")
)

// FormatNumber formats a per-merchant gapless sequence number as CN-000001.
func FormatNumber(seq int64) string {
	return fmt.Sprintf("CN-%06d", seq)
}

// WalletGrantSourceID returns the deterministic wallet_grants.source_id for a
// credit note's wallet credit grant.
func WalletGrantSourceID(creditNoteID uuid.UUID) string {
	return "cn:" + creditNoteID.String()
}

// RequestDigest returns the canonical 32-byte SHA-256 digest of a credit note
// creation request for idempotency replay and conflict detection.
func RequestDigest(params billing.CreateCreditNoteParams) []byte {
	type canonicalLine struct {
		Type          string `json:"type"`
		InvoiceLineID string `json:"invoice_line_id,omitempty"`
		Description   string `json:"description"`
		Quantity      *int   `json:"quantity,omitempty"`
		UnitAmount    string `json:"unit_amount,omitempty"`
		Amount        string `json:"amount,omitempty"`
		TaxAmount     string `json:"tax_amount,omitempty"`
	}
	lines := make([]canonicalLine, len(params.Lines))
	for i, l := range params.Lines {
		cl := canonicalLine{
			Type:        string(l.Type),
			Description: strings.TrimSpace(l.Description),
			Quantity:    l.Quantity,
		}
		if l.InvoiceLineID != nil && !l.InvoiceLineID.IsZero() {
			cl.InvoiceLineID = l.InvoiceLineID.String()
		}
		if l.UnitAmount != nil {
			cl.UnitAmount = strings.TrimSpace(string(*l.UnitAmount))
		}
		if l.Amount != nil {
			cl.Amount = strings.TrimSpace(string(*l.Amount))
		}
		if l.TaxAmount != nil {
			cl.TaxAmount = strings.TrimSpace(string(*l.TaxAmount))
		}
		lines[i] = cl
	}
	var memo string
	if params.Memo != nil {
		memo = strings.TrimSpace(*params.Memo)
	}
	var expiresAt string
	if params.CreditExpiresAt != nil {
		expiresAt = params.CreditExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	decStr := func(d *catalog.Decimal) string {
		if d == nil {
			return ""
		}
		return strings.TrimSpace(string(*d))
	}
	payload := struct {
		InvoiceID              string          `json:"invoice_id"`
		Reason                 string          `json:"reason"`
		Memo                   string          `json:"memo"`
		Lines                  []canonicalLine `json:"lines"`
		RefundAmount           string          `json:"refund_amount"`
		CreditAmount           string          `json:"credit_amount"`
		ReturnPrepaidCredit    bool            `json:"return_prepaid_credit,omitempty"`
		AppliedToInvoiceAmount string          `json:"applied_to_invoice_amount"`
		OutOfBandAmount        string          `json:"out_of_band_amount"`
		CreditExpiresAt        string          `json:"credit_expires_at"`
	}{
		InvoiceID:              params.InvoiceID.String(),
		Reason:                 string(params.Reason),
		Memo:                   memo,
		Lines:                  lines,
		RefundAmount:           decStr(params.RefundAmount),
		CreditAmount:           decStr(params.CreditAmount),
		ReturnPrepaidCredit:    params.ReturnPrepaidCredit,
		AppliedToInvoiceAmount: decStr(params.AppliedToInvoiceAmount),
		OutOfBandAmount:        decStr(params.OutOfBandAmount),
		CreditExpiresAt:        expiresAt,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return sum[:]
}

// ComputedLine is one validated, priced credit note line in native units.
type ComputedLine struct {
	Position           int32
	Type               billing.CreditNoteLineType
	InvoiceLineID      *uuid.UUID
	Description        string
	Quantity           *int32
	UnitAmount         int64
	Amount             int64
	TaxAmount          int64
	TaxInclusiveAmount int64
}

// ComputedCreditNote is the validated, priced plan for a credit note.
type ComputedCreditNote struct {
	InvoiceID              uuid.UUID
	InvoiceNumber          int64
	CustomerID             uuid.UUID
	Currency               string
	Subtotal               int64
	TaxAmount              int64
	TaxInclusiveAmount     int64
	Total                  int64
	RefundAmount           int64
	CreditAmount           int64
	AppliedToInvoiceAmount int64
	OutOfBandAmount        int64
	RemainingCreditable    int64
	InvoiceAmountDue       int64
	RefundableRemaining    int64
	TargetRefundPaymentID  *uuid.UUID
	Memo                   *string
	CreditExpiresAt        *time.Time
	Lines                  []ComputedLine
}

// InvoiceState holds the authoritative DB state of the invoice being credited.
type InvoiceState struct {
	Invoice                          gen.BillingInvoice
	Lines                            []gen.BillingInvoiceLine
	PriorCNTotal                     int64
	PriorNetCredited                 int64
	PriorInvoiceTaxExclusiveReversed int64
	PriorInvoiceTaxInclusiveReversed int64
	StandaloneRefunded               int64
	PrepaidCreditReturned            bool
	PrepaidCashRefundPending         bool
	PriorLineCredited                map[uuid.UUID]int64
	PriorLineTaxCredited             map[uuid.UUID]int64
	PriorLineTaxInclusiveCredited    map[uuid.UUID]int64
	RefundablePayments               []gen.ListInvoiceRefundablePaymentsRow
	InvoiceAmountDue                 int64
	Reg                              currency.Registry
	Now                              time.Time
}

// Compute validates params against the authoritative invoice state and computes
// exact native-unit totals, line items, and allocations without writing.
func Compute(params billing.CreateCreditNoteParams, st InvoiceState) (*ComputedCreditNote, error) {
	memo, err := validateCreditNoteHeader(params, st)
	if err != nil {
		return nil, err
	}
	lines, subtotal, taxTotal, taxInclusiveTotal, err := computeCreditNoteLines(params, st)
	if err != nil {
		return nil, err
	}
	if subtotal <= 0 {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "credit note subtotal must be positive").WithParam("lines")
	}
	if subtotal > math.MaxInt64-taxTotal {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "credit note total overflows").WithParam("lines")
	}
	total := subtotal + taxTotal
	remainingCreditable := max(st.Invoice.Total-st.PriorCNTotal-st.StandaloneRefunded, 0)
	if total > remainingCreditable {
		return nil, apperr.New(http.StatusConflict, billing.CodeCreditNoteExceedsInvoice, "credit note total exceeds remaining creditable balance on the invoice").WithParam("lines")
	}

	alloc, err := computeCreditNoteAllocations(params, st, total, remainingCreditable)
	if err != nil {
		return nil, err
	}

	inv := st.Invoice
	return &ComputedCreditNote{
		InvoiceID:              inv.ID,
		InvoiceNumber:          *inv.Number,
		CustomerID:             inv.CustomerID,
		Currency:               inv.Currency,
		Subtotal:               subtotal,
		TaxAmount:              taxTotal,
		TaxInclusiveAmount:     taxInclusiveTotal,
		Total:                  total,
		RefundAmount:           alloc.refund,
		CreditAmount:           alloc.credit,
		AppliedToInvoiceAmount: alloc.applied,
		OutOfBandAmount:        alloc.outOfBand,
		RemainingCreditable:    remainingCreditable,
		InvoiceAmountDue:       st.InvoiceAmountDue,
		RefundableRemaining:    alloc.refundableRemaining,
		TargetRefundPaymentID:  alloc.targetRefundPaymentID,
		Memo:                   memo,
		CreditExpiresAt:        alloc.creditExpiresAt,
		Lines:                  lines,
	}, nil
}

func validateCreditNoteHeader(params billing.CreateCreditNoteParams, st InvoiceState) (*string, error) {
	if params.InvoiceID.IsZero() {
		return nil, apperr.Invalidf("invoice_id is required").WithParam("invoice_id")
	}
	if !params.Reason.Valid() {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "reason must be a valid credit note reason").WithParam("reason")
	}
	if len(params.Lines) == 0 || len(params.Lines) > MaxLines {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, fmt.Sprintf("lines must contain 1 to %d items", MaxLines)).WithParam("lines")
	}
	memo, err := sanitizeText(params.Memo, "memo", MaxMemoBytes, true)
	if err != nil {
		return nil, err
	}
	inv := st.Invoice
	if (inv.Status != string(billing.InvoiceOpen) && inv.Status != string(billing.InvoicePaid) && inv.Status != string(billing.InvoiceUncollectible)) ||
		inv.Number == nil || inv.FinalizedAt == nil {
		return nil, apperr.New(http.StatusConflict, billing.CodeInvoiceNotFinalized, "only finalized invoices (open, paid, or uncollectible) can receive a credit note").WithParam("invoice_id")
	}
	return memo, nil
}

type lineComputeAccum struct {
	st                InvoiceState
	lineByID          map[uuid.UUID]gen.BillingInvoiceLine
	lineTotals        map[uuid.UUID]int64
	lineTaxTotals     map[uuid.UUID]int64
	lineTaxInclTotals map[uuid.UUID]int64
	taxStep           int64
	invNetSubtotal    int64
	subtotal          int64
	taxTotal          int64
	taxInclusiveTotal int64
}

func computeCreditNoteLines(params billing.CreateCreditNoteParams, st InvoiceState) ([]ComputedLine, int64, int64, int64, error) {
	inv := st.Invoice
	acc := lineComputeAccum{
		st:                st,
		lineByID:          make(map[uuid.UUID]gen.BillingInvoiceLine, len(st.Lines)),
		lineTotals:        make(map[uuid.UUID]int64),
		lineTaxTotals:     make(map[uuid.UUID]int64),
		lineTaxInclTotals: make(map[uuid.UUID]int64),
		taxStep:           tax.MinorUnitStep(inv.Currency),
		invNetSubtotal:    max(inv.Subtotal-inv.DiscountAmount, 0),
	}
	for _, il := range st.Lines {
		acc.lineByID[il.ID] = il
	}

	computedLines := make([]ComputedLine, 0, len(params.Lines))
	for i, lp := range params.Lines {
		cl, err := acc.computeLine(i, lp)
		if err != nil {
			return nil, 0, 0, 0, err
		}
		computedLines = append(computedLines, cl)
	}
	return computedLines, acc.subtotal, acc.taxTotal, acc.taxInclusiveTotal, nil
}

func (a *lineComputeAccum) computeLine(i int, lp billing.CreditNoteLineParams) (ComputedLine, error) {
	prefix := fmt.Sprintf("lines[%d]", i)
	inv := a.st.Invoice
	lineType, il, ilID, err := a.resolveLineTarget(prefix, lp)
	if err != nil {
		return ComputedLine{}, err
	}

	descInput := lp.Description
	if strings.TrimSpace(descInput) == "" && lineType == billing.CreditNoteLineInvoiceLineItem {
		descInput = il.Description
	}
	descPtr, err := sanitizeText(&descInput, prefix+".description", MaxDescriptionBytes, false)
	if err != nil {
		return ComputedLine{}, err
	}

	qty, parsedUnit, parsedAmount, explicitTax, err := parseLineInputs(prefix, inv.Currency, a.st.Reg, lp)
	if err != nil {
		return ComputedLine{}, err
	}

	unitAmount, lineAmount, err := resolveLineAmounts(prefix, lineType, il, a.st.PriorLineCredited[il.ID]+a.lineTotals[il.ID], qty, parsedUnit, parsedAmount)
	if err != nil {
		return ComputedLine{}, err
	}

	lineTax, lineTaxIncl, err := a.computeLineTaxes(prefix, lineType, il, lineAmount, lp.TaxAmount != nil, explicitTax)
	if err != nil {
		return ComputedLine{}, err
	}

	if a.subtotal > math.MaxInt64-lineAmount {
		return ComputedLine{}, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "credit note subtotal overflows").WithParam("lines")
	}
	a.subtotal += lineAmount
	if a.taxTotal > math.MaxInt64-lineTax {
		return ComputedLine{}, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "credit note tax_amount overflows").WithParam("lines")
	}
	a.taxTotal += lineTax
	if a.taxInclusiveTotal > math.MaxInt64-lineTaxIncl {
		return ComputedLine{}, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "credit note tax_inclusive_amount overflows").WithParam("lines")
	}
	a.taxInclusiveTotal += lineTaxIncl

	return ComputedLine{
		Position:           int32(i), // #nosec G115 -- i < MaxLines; Compute refuses more lines
		Type:               lineType,
		InvoiceLineID:      ilID,
		Description:        *descPtr,
		Quantity:           qty,
		UnitAmount:         unitAmount,
		Amount:             lineAmount,
		TaxAmount:          lineTax,
		TaxInclusiveAmount: lineTaxIncl,
	}, nil
}

func (a *lineComputeAccum) resolveLineTarget(prefix string, lp billing.CreditNoteLineParams) (billing.CreditNoteLineType, gen.BillingInvoiceLine, *uuid.UUID, error) {
	lineType := lp.Type
	if lineType == "" {
		if lp.InvoiceLineID != nil && !lp.InvoiceLineID.IsZero() {
			lineType = billing.CreditNoteLineInvoiceLineItem
		} else {
			lineType = billing.CreditNoteLineCustomLineItem
		}
	}
	if !lineType.Valid() {
		return "", gen.BillingInvoiceLine{}, nil, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "line type must be invoice_line_item or custom_line_item").WithParam(prefix + ".type")
	}
	if lineType == billing.CreditNoteLineInvoiceLineItem {
		if lp.InvoiceLineID == nil || lp.InvoiceLineID.IsZero() {
			return "", gen.BillingInvoiceLine{}, nil, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "invoice_line_id is required for invoice_line_item").WithParam(prefix + ".invoice_line_id")
		}
		il, ok := a.lineByID[lp.InvoiceLineID.UUID()]
		if !ok {
			return "", gen.BillingInvoiceLine{}, nil, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "invoice_line_id does not belong to the invoice").WithParam(prefix + ".invoice_line_id")
		}
		idCopy := il.ID
		return lineType, il, &idCopy, nil
	}
	if lp.InvoiceLineID != nil && !lp.InvoiceLineID.IsZero() {
		return "", gen.BillingInvoiceLine{}, nil, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "invoice_line_id is not allowed for custom_line_item").WithParam(prefix + ".invoice_line_id")
	}
	return lineType, gen.BillingInvoiceLine{}, nil, nil
}

func parseLineInputs(prefix, curr string, reg currency.Registry, lp billing.CreditNoteLineParams) (qty *int32, unitAmount, amount *int64, taxAmount int64, err error) {
	if lp.Quantity != nil {
		if *lp.Quantity <= 0 || *lp.Quantity > math.MaxInt32 {
			return nil, nil, nil, 0, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "quantity must be a positive integer").WithParam(prefix + ".quantity")
		}
		q32 := int32(*lp.Quantity)
		qty = &q32
	}
	if lp.UnitAmount != nil {
		v, perr := moneyutil.ParseWire(reg, curr, *lp.UnitAmount)
		if perr != nil || v <= 0 {
			return nil, nil, nil, 0, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "unit_amount must be a positive decimal in the invoice currency").WithParam(prefix + ".unit_amount")
		}
		unitAmount = &v
	}
	if lp.Amount != nil {
		v, perr := moneyutil.ParseWire(reg, curr, *lp.Amount)
		if perr != nil || v <= 0 {
			return nil, nil, nil, 0, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "amount must be a positive decimal in the invoice currency").WithParam(prefix + ".amount")
		}
		amount = &v
	}
	if lp.TaxAmount != nil {
		v, perr := moneyutil.ParseWire(reg, curr, *lp.TaxAmount)
		if perr != nil || v < 0 {
			return nil, nil, nil, 0, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "tax_amount must be a non-negative decimal in the invoice currency").WithParam(prefix + ".tax_amount")
		}
		taxAmount = v
	}
	return qty, unitAmount, amount, taxAmount, nil
}

func (a *lineComputeAccum) computeLineTaxes(prefix string, lineType billing.CreditNoteLineType, il gen.BillingInvoiceLine, lineAmount int64, hasExplicitTax bool, lineTax int64) (int64, int64, error) {
	inv := a.st.Invoice
	invRemExclTax := max(inv.TaxAmount-a.st.PriorInvoiceTaxExclusiveReversed-a.taxTotal, 0)
	invRemInclTax := max(inv.TaxInclusiveAmount-a.st.PriorInvoiceTaxInclusiveReversed-a.taxInclusiveTotal, 0)

	if hasExplicitTax {
		if lineTax > 0 && inv.TaxAmount == 0 {
			return 0, 0, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "tax_amount cannot be positive on an invoice with no exclusive tax").WithParam(prefix + ".tax_amount")
		}
		if lineTax > invRemExclTax {
			return 0, 0, apperr.New(http.StatusConflict, billing.CodeCreditNoteExceedsInvoice, "line tax_amount exceeds remaining reversible tax on the invoice").WithParam(prefix + ".tax_amount")
		}
	}

	var lineTaxIncl int64
	if lineType == billing.CreditNoteLineInvoiceLineItem {
		lineNet := max(il.Amount-il.DiscountAmount, 0)
		prior := a.st.PriorLineCredited[il.ID] + a.lineTotals[il.ID]
		if lineAmount > lineNet-prior {
			return 0, 0, apperr.New(http.StatusConflict, billing.CodeCreditNoteExceedsInvoice, "line credit amount exceeds remaining creditable net amount on invoice line").WithParam(prefix)
		}
		lineRemTax := max(il.TaxAmount-a.st.PriorLineTaxCredited[il.ID]-a.lineTaxTotals[il.ID], 0)
		if hasExplicitTax && il.TaxAmount > 0 && lineTax > lineRemTax {
			return 0, 0, apperr.New(http.StatusConflict, billing.CodeCreditNoteExceedsInvoice, "line tax_amount exceeds remaining reversible tax on invoice line").WithParam(prefix + ".tax_amount")
		}
		if !hasExplicitTax && inv.TaxAmount > 0 {
			if il.TaxAmount > 0 {
				exhausting := lineAmount == lineNet-prior || (a.invNetSubtotal > 0 && a.st.PriorNetCredited+a.subtotal+lineAmount >= a.invNetSubtotal)
				lineTax = tax.ProRataLineTaxReversal(lineAmount, lineNet, il.TaxAmount, lineRemTax, invRemExclTax, exhausting, a.taxStep)
			} else if a.invNetSubtotal > 0 {
				// Invoice-level external tax with zero per-line breakdown: prorate at invoice level.
				lineTax = tax.ProRataCustomLineTaxReversal(lineAmount, a.invNetSubtotal, inv.TaxAmount, a.st.PriorNetCredited+a.subtotal, invRemExclTax, a.taxStep)
			}
		}
		if inv.TaxInclusiveAmount > 0 && invRemInclTax > 0 {
			if il.TaxInclusiveAmount > 0 {
				lineRemInclTax := max(il.TaxInclusiveAmount-a.st.PriorLineTaxInclusiveCredited[il.ID]-a.lineTaxInclTotals[il.ID], 0)
				exhaustingIncl := lineAmount == lineNet-prior || (inv.Total > 0 && a.st.PriorCNTotal+a.st.StandaloneRefunded+a.subtotal+lineAmount >= inv.Total)
				lineTaxIncl = tax.ProRataLineTaxReversal(lineAmount, lineNet, il.TaxInclusiveAmount, lineRemInclTax, invRemInclTax, exhaustingIncl, a.taxStep)
			} else if inv.Total > 0 {
				lineTaxIncl = tax.ProRataGrossTaxReversal(lineAmount, inv.Total, inv.TaxInclusiveAmount, a.st.PriorCNTotal+a.st.StandaloneRefunded+a.subtotal, invRemInclTax, a.taxStep)
			}
		}
		a.lineTotals[il.ID] += lineAmount
		a.lineTaxTotals[il.ID] += lineTax
		a.lineTaxInclTotals[il.ID] += lineTaxIncl
		return lineTax, lineTaxIncl, nil
	}

	if !hasExplicitTax && inv.TaxAmount > 0 && a.invNetSubtotal > 0 {
		lineTax = tax.ProRataCustomLineTaxReversal(lineAmount, a.invNetSubtotal, inv.TaxAmount, a.st.PriorNetCredited+a.subtotal, invRemExclTax, a.taxStep)
	}
	if inv.TaxInclusiveAmount > 0 && invRemInclTax > 0 && inv.Total > 0 {
		lineTaxIncl = tax.ProRataGrossTaxReversal(lineAmount, inv.Total, inv.TaxInclusiveAmount, a.st.PriorCNTotal+a.st.StandaloneRefunded+a.subtotal, invRemInclTax, a.taxStep)
	}
	return lineTax, lineTaxIncl, nil
}

type creditNoteAllocations struct {
	refund                int64
	credit                int64
	applied               int64
	outOfBand             int64
	refundableRemaining   int64
	targetRefundPaymentID *uuid.UUID
	creditExpiresAt       *time.Time
}

func computeCreditNoteAllocations(params billing.CreateCreditNoteParams, st InvoiceState, total, remainingCreditable int64) (creditNoteAllocations, error) {
	inv := st.Invoice
	parseAlloc := func(d *catalog.Decimal, param string) (int64, error) {
		if d == nil {
			return 0, nil
		}
		v, err := moneyutil.ParseWire(st.Reg, inv.Currency, *d)
		if err != nil || v < 0 {
			return 0, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, param+" must be a non-negative decimal in the invoice currency").WithParam(param)
		}
		return v, nil
	}

	var out creditNoteAllocations
	var err error
	if out.refund, err = parseAlloc(params.RefundAmount, "refund_amount"); err != nil {
		return out, err
	}
	if out.credit, err = parseAlloc(params.CreditAmount, "credit_amount"); err != nil {
		return out, err
	}
	if out.applied, err = parseAlloc(params.AppliedToInvoiceAmount, "applied_to_invoice_amount"); err != nil {
		return out, err
	}
	if out.outOfBand, err = parseAlloc(params.OutOfBandAmount, "out_of_band_amount"); err != nil {
		return out, err
	}

	allocSum, ok := addInt64(out.refund, out.credit, out.applied, out.outOfBand)
	if !ok || allocSum != total {
		return out, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "refund_amount + credit_amount + applied_to_invoice_amount + out_of_band_amount must equal total")
	}

	if params.CreditExpiresAt != nil {
		if out.credit == 0 {
			return out, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "credit_expires_at requires a positive credit_amount").WithParam("credit_expires_at")
		}
		t := params.CreditExpiresAt.UTC()
		if !t.After(st.Now) {
			return out, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "credit_expires_at must be in the future").WithParam("credit_expires_at")
		}
		out.creditExpiresAt = &t
	}

	if err := validateAppliedAllocation(st, out.applied); err != nil {
		return out, err
	}

	maxSingleRefundable, targetPaymentID := selectRefundablePayment(st.RefundablePayments, out.refund)
	out.refundableRemaining = min(maxSingleRefundable, remainingCreditable)
	out.targetRefundPaymentID = targetPaymentID

	if err := validateRefundAllocation(inv.Currency, out.refund, out.refundableRemaining, targetPaymentID); err != nil {
		return out, err
	}
	if params.ReturnPrepaidCredit {
		if err := validateReturnPrepaidCredit(params, st, out, maxSingleRefundable); err != nil {
			return out, err
		}
	}
	return out, nil
}

func validateAppliedAllocation(st InvoiceState, appliedAmt int64) error {
	if appliedAmt == 0 {
		return nil
	}
	inv := st.Invoice
	if inv.Status != string(billing.InvoiceOpen) {
		return apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "applied_to_invoice_amount is only allowed on open invoices").WithParam("applied_to_invoice_amount")
	}
	if inv.Origin == string(billing.InvoiceOriginSubscription) {
		return apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "applied_to_invoice_amount is not allowed on subscription invoices").WithParam("applied_to_invoice_amount")
	}
	if inv.CollectionOwner != string(billing.InvoiceCollectionEngine) {
		return apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "applied_to_invoice_amount is only allowed on engine-collected open invoices").WithParam("applied_to_invoice_amount")
	}
	if inv.PaymentStatus != string(billing.PaymentIntentRequiresPaymentMethod) {
		return apperr.New(http.StatusConflict, billing.CodePaymentInProgress, "cannot apply credit to an invoice while a payment is processing or awaiting customer action").WithParam("applied_to_invoice_amount")
	}
	if appliedAmt > st.InvoiceAmountDue {
		return apperr.New(http.StatusConflict, billing.CodeCreditNoteExceedsInvoice, "applied_to_invoice_amount exceeds the remaining amount due on the invoice").WithParam("applied_to_invoice_amount")
	}
	if appliedAmt == st.InvoiceAmountDue && inv.Origin != string(billing.InvoiceOriginUsage) {
		for _, il := range st.Lines {
			if il.BillingIntervalHours != nil || il.BillingIntervalMonths != nil {
				return apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "cannot settle an invoice with recurring lines in full via applied_to_invoice_amount").WithParam("applied_to_invoice_amount")
			}
			if len(il.CreditGrant) > 0 && string(il.CreditGrant) != "null" {
				return apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "cannot settle an invoice with credit-grant lines in full via applied_to_invoice_amount").WithParam("applied_to_invoice_amount")
			}
		}
	}
	return nil
}

func selectRefundablePayment(payments []gen.ListInvoiceRefundablePaymentsRow, refundAmt int64) (int64, *uuid.UUID) {
	var maxSingleRefundable int64
	var targetPaymentID *uuid.UUID
	for _, p := range payments {
		rem := max(p.Amount-p.RefundedAmount, 0)
		if rem > maxSingleRefundable {
			maxSingleRefundable = rem
		}
		if targetPaymentID == nil && refundAmt > 0 && rem >= refundAmt {
			id := p.ID
			targetPaymentID = &id
		}
	}
	return maxSingleRefundable, targetPaymentID
}

func validateRefundAllocation(curr string, refundAmt, refundableRemaining int64, targetPaymentID *uuid.UUID) error {
	if refundAmt == 0 {
		return nil
	}
	if currency.IsUnitCode(curr) {
		return apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "cash refund_amount is not allowed for merchant unit invoices").WithParam("refund_amount")
	}
	if _, err := moneyutil.NativeToRailMinorExact(curr, refundAmt); err != nil {
		return apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "refund_amount must be a whole number of minor units").WithParam("refund_amount")
	}
	if targetPaymentID == nil || refundAmt > refundableRemaining {
		return apperr.New(http.StatusConflict, billing.CodeCreditNoteExceedsInvoice, "refund_amount exceeds the remaining refundable payment balance on the invoice").WithParam("refund_amount")
	}
	return nil
}

func validateReturnPrepaidCredit(params billing.CreateCreditNoteParams, st InvoiceState, alloc creditNoteAllocations, maxSingleRefundable int64) error {
	if !models.IsMixedMembershipPeriod(st.Invoice, st.Lines, st.RefundablePayments) {
		return apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "return_prepaid_credit requires a single paid membership period funded by card and prepaid credit").WithParam("return_prepaid_credit")
	}
	if alloc.credit != st.Invoice.CreditedAmount || params.CreditExpiresAt != nil || alloc.outOfBand != 0 {
		return apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "credit_amount must match the prepaid share and use its original expiry").WithParam("credit_amount")
	}
	if alloc.refund > 0 && alloc.refund != maxSingleRefundable {
		return apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "a combined unwind must include the remaining card share").WithParam("refund_amount")
	}
	if alloc.refund > 0 && st.PrepaidCashRefundPending {
		return apperr.New(http.StatusConflict, billing.CodePaymentInProgress, "wait for the pending refund before unwinding the card share").WithParam("refund_amount")
	}
	if st.PrepaidCreditReturned {
		return apperr.New(http.StatusConflict, billing.CodeCreditNoteExceedsInvoice, "the prepaid share of the invoice has already been returned").WithParam("credit_amount")
	}
	return nil
}

func resolveLineAmounts(prefix string, lineType billing.CreditNoteLineType, il gen.BillingInvoiceLine, priorLineCredited int64, qty *int32, unitAmount, amount *int64) (int64, int64, error) {
	if unitAmount == nil && amount == nil {
		return resolveImplicitLineAmounts(prefix, lineType, il, priorLineCredited, qty)
	}
	q := int64(1)
	if qty != nil {
		q = int64(*qty)
	}
	if unitAmount != nil {
		if *unitAmount > math.MaxInt64/q {
			return 0, 0, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "line amount overflows").WithParam(prefix + ".amount")
		}
		prod := *unitAmount * q
		if amount != nil && *amount != prod {
			msg := "amount must equal unit_amount * quantity"
			if qty == nil {
				msg = "when quantity is omitted, amount must equal unit_amount"
			}
			return 0, 0, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, msg).WithParam(prefix + ".amount")
		}
		return *unitAmount, prod, nil
	}
	if *amount%q != 0 {
		return 0, 0, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "amount must be evenly divisible by quantity when unit_amount is omitted").WithParam(prefix + ".amount")
	}
	return *amount / q, *amount, nil
}

func resolveImplicitLineAmounts(prefix string, lineType billing.CreditNoteLineType, il gen.BillingInvoiceLine, priorLineCredited int64, qty *int32) (int64, int64, error) {
	if qty == nil {
		if lineType != billing.CreditNoteLineInvoiceLineItem {
			return 0, 0, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "custom_line_item requires amount or quantity and unit_amount").WithParam(prefix + ".amount")
		}
		rem := (il.Amount - il.DiscountAmount) - priorLineCredited
		if rem <= 0 {
			return 0, 0, apperr.New(http.StatusConflict, billing.CodeCreditNoteExceedsInvoice, "invoice line has no remaining creditable amount").WithParam(prefix)
		}
		return rem, rem, nil
	}
	if lineType != billing.CreditNoteLineInvoiceLineItem {
		return 0, 0, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "custom_line_item requires unit_amount or amount").WithParam(prefix + ".unit_amount")
	}
	q := int64(*qty)
	if il.DiscountAmount == 0 && il.UnitAmount > 0 {
		if il.UnitAmount > math.MaxInt64/q {
			return 0, 0, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "line amount overflows").WithParam(prefix + ".quantity")
		}
		return il.UnitAmount, il.UnitAmount * q, nil
	}
	if il.Quantity != nil && *il.Quantity > 0 {
		net := il.Amount - il.DiscountAmount
		if net > 0 && net%int64(*il.Quantity) == 0 {
			netUnit := net / int64(*il.Quantity)
			if netUnit > math.MaxInt64/q {
				return 0, 0, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "line amount overflows").WithParam(prefix + ".quantity")
			}
			return netUnit, netUnit * q, nil
		}
	}
	return 0, 0, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, "discounted invoice line requires explicit amount or unit_amount").WithParam(prefix + ".amount")
}

func sanitizeText(in *string, param string, maxBytes int, allowEmpty bool) (*string, error) {
	if in == nil {
		if allowEmpty {
			return nil, nil
		}
		return nil, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, param+" is required").WithParam(param)
	}
	raw := *in
	if !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, param+" must be valid UTF-8 without NUL bytes").WithParam(param)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		if allowEmpty {
			return nil, nil
		}
		return nil, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, param+" must not be blank").WithParam(param)
	}
	if len(trimmed) > maxBytes {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeCreditNoteInvalid, fmt.Sprintf("%s must be at most %d bytes", param, maxBytes)).WithParam(param)
	}
	return &trimmed, nil
}

func addInt64(vals ...int64) (int64, bool) {
	var sum int64
	for _, v := range vals {
		if v < 0 || sum > math.MaxInt64-v {
			return 0, false
		}
		sum += v
	}
	return sum, true
}

// MapRefundReason maps a CreditNoteReason to the closest billing.RefundReason
// for the durable refund machinery.
func MapRefundReason(r billing.CreditNoteReason) billing.RefundReason {
	switch r {
	case billing.CreditNoteReasonDuplicate:
		return billing.RefundDuplicate
	case billing.CreditNoteReasonFraudulent:
		return billing.RefundFraudulent
	case billing.CreditNoteReasonOther:
		return billing.RefundOther
	default:
		return billing.RefundRequestedByCustomer
	}
}

// View converts a stored credit note and its lines to the wire billing.CreditNote.
func View(reg currency.Registry, row gen.BillingCreditNote, lines []gen.BillingCreditNoteLine, refundStatus *billing.PaymentStatus) (billing.CreditNote, error) {
	money := moneyutil.Wire{Reg: reg}
	out := billing.CreditNote{
		ID:                     billing.CreditNoteID(row.ID),
		InvoiceID:              billing.InvoiceID(row.InvoiceID),
		InvoiceNumber:          row.InvoiceNumber,
		CustomerID:             billing.CustomerID(row.CustomerID),
		SequenceNumber:         row.SequenceNumber,
		Number:                 row.Number,
		Currency:               catalog.Currency(row.Currency),
		Subtotal:               money.Amount(row.Subtotal, row.Currency),
		TaxAmount:              money.Amount(row.TaxAmount, row.Currency),
		TaxInclusiveAmount:     money.Amount(row.TaxInclusiveAmount, row.Currency),
		Total:                  money.Amount(row.Total, row.Currency),
		RefundAmount:           money.Amount(row.RefundAmount, row.Currency),
		CreditAmount:           money.Amount(row.CreditAmount, row.Currency),
		AppliedToInvoiceAmount: money.Amount(row.AppliedToInvoiceAmount, row.Currency),
		OutOfBandAmount:        money.Amount(row.OutOfBandAmount, row.Currency),
		RefundStatus:           refundStatus,
		Reason:                 billing.CreditNoteReason(row.Reason),
		Memo:                   row.Memo,
		Lines:                  make([]billing.CreditNoteLine, 0, len(lines)),
		IssuedAt:               row.IssuedAt.UTC(),
		CreatedAt:              row.CreatedAt.UTC(),
	}
	if row.RefundPaymentID != nil {
		id := billing.PaymentID(*row.RefundPaymentID)
		out.RefundPaymentID = &id
	}
	if row.RefundActionID != nil {
		id := billing.ProviderOperationID(*row.RefundActionID)
		out.RefundActionID = &id
	}
	if row.CreditGrantID != nil {
		id := billing.CreditGrantID(*row.CreditGrantID)
		out.CreditGrantID = &id
	}
	for _, l := range lines {
		wl := billing.CreditNoteLine{
			ID:                 billing.CreditNoteLineID(l.ID),
			Position:           int(l.Position),
			Type:               billing.CreditNoteLineType(l.Type),
			Description:        l.Description,
			UnitAmount:         money.Amount(l.UnitAmount, row.Currency),
			Amount:             money.Amount(l.Amount, row.Currency),
			TaxAmount:          money.Amount(l.TaxAmount, row.Currency),
			TaxInclusiveAmount: money.Amount(l.TaxInclusiveAmount, row.Currency),
		}
		if l.InvoiceLineID != nil {
			id := billing.InvoiceLineID(*l.InvoiceLineID)
			wl.InvoiceLineID = &id
		}
		if l.Quantity != nil {
			q := int(*l.Quantity)
			wl.Quantity = &q
		}
		out.Lines = append(out.Lines, wl)
	}
	return out, money.Err
}

// PreviewView converts a ComputedCreditNote to the wire billing.CreditNotePreview.
func PreviewView(reg currency.Registry, c *ComputedCreditNote) (billing.CreditNotePreview, error) {
	money := moneyutil.Wire{Reg: reg}
	out := billing.CreditNotePreview{
		InvoiceID:              billing.InvoiceID(c.InvoiceID),
		InvoiceNumber:          c.InvoiceNumber,
		CustomerID:             billing.CustomerID(c.CustomerID),
		Currency:               catalog.Currency(c.Currency),
		Subtotal:               money.Amount(c.Subtotal, c.Currency),
		TaxAmount:              money.Amount(c.TaxAmount, c.Currency),
		TaxInclusiveAmount:     money.Amount(c.TaxInclusiveAmount, c.Currency),
		Total:                  money.Amount(c.Total, c.Currency),
		RefundAmount:           money.Amount(c.RefundAmount, c.Currency),
		CreditAmount:           money.Amount(c.CreditAmount, c.Currency),
		AppliedToInvoiceAmount: money.Amount(c.AppliedToInvoiceAmount, c.Currency),
		OutOfBandAmount:        money.Amount(c.OutOfBandAmount, c.Currency),
		RemainingCreditable:    money.Amount(c.RemainingCreditable, c.Currency),
		InvoiceAmountDue:       money.Amount(c.InvoiceAmountDue, c.Currency),
		RefundableRemaining:    money.Amount(c.RefundableRemaining, c.Currency),
		Lines:                  make([]billing.CreditNoteLine, 0, len(c.Lines)),
	}
	for _, l := range c.Lines {
		wl := billing.CreditNoteLine{
			Position:           int(l.Position),
			Type:               l.Type,
			Description:        l.Description,
			UnitAmount:         money.Amount(l.UnitAmount, c.Currency),
			Amount:             money.Amount(l.Amount, c.Currency),
			TaxAmount:          money.Amount(l.TaxAmount, c.Currency),
			TaxInclusiveAmount: money.Amount(l.TaxInclusiveAmount, c.Currency),
		}
		if l.InvoiceLineID != nil {
			id := billing.InvoiceLineID(*l.InvoiceLineID)
			wl.InvoiceLineID = &id
		}
		if l.Quantity != nil {
			q := int(*l.Quantity)
			wl.Quantity = &q
		}
		out.Lines = append(out.Lines, wl)
	}
	return out, money.Err
}
