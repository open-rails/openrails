package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// CreditNoteReason explains why a credit note was issued against a finalized invoice.
type CreditNoteReason string

const (
	CreditNoteReasonDuplicate             CreditNoteReason = "duplicate"
	CreditNoteReasonFraudulent            CreditNoteReason = "fraudulent"
	CreditNoteReasonOrderChange           CreditNoteReason = "order_change"
	CreditNoteReasonProductUnsatisfactory CreditNoteReason = "product_unsatisfactory"
	CreditNoteReasonBillingError          CreditNoteReason = "billing_error"
	CreditNoteReasonGoodwill              CreditNoteReason = "goodwill"
	CreditNoteReasonOther                 CreditNoteReason = "other"
)

// Valid reports whether r is a recognized credit note reason.
func (r CreditNoteReason) Valid() bool {
	switch r {
	case CreditNoteReasonDuplicate,
		CreditNoteReasonFraudulent,
		CreditNoteReasonOrderChange,
		CreditNoteReasonProductUnsatisfactory,
		CreditNoteReasonBillingError,
		CreditNoteReasonGoodwill,
		CreditNoteReasonOther:
		return true
	}
	return false
}

// CreditNoteLineType classifies whether a credit note line references a
// specific invoice line or is a custom line item.
type CreditNoteLineType string

const (
	CreditNoteLineInvoiceLineItem CreditNoteLineType = "invoice_line_item"
	CreditNoteLineCustomLineItem  CreditNoteLineType = "custom_line_item"
)

// Valid reports whether t is a recognized credit note line type.
func (t CreditNoteLineType) Valid() bool {
	return t == CreditNoteLineInvoiceLineItem || t == CreditNoteLineCustomLineItem
}

// CreditNoteLineParams describes one line to credit on a credit note.
type CreditNoteLineParams struct {
	// Type is invoice_line_item or custom_line_item. When omitted, it is
	// inferred as invoice_line_item if InvoiceLineID is set, else custom_line_item.
	Type CreditNoteLineType `json:"type,omitempty"`
	// InvoiceLineID references the invoice line being credited (required for
	// invoice_line_item, forbidden for custom_line_item).
	InvoiceLineID *InvoiceLineID `json:"invoice_line_id,omitempty"`
	// Description describes the line item (required for custom_line_item;
	// defaults to the referenced invoice line's description otherwise).
	Description string `json:"description,omitempty"`
	// Quantity optionally specifies how many units are credited (must be > 0).
	Quantity *int `json:"quantity,omitempty"`
	// UnitAmount optionally specifies the per-unit credit amount in the
	// invoice's currency.
	UnitAmount *catalog.Decimal `json:"unit_amount,omitempty"`
	// Amount optionally specifies the total pre-tax amount of this line.
	Amount *catalog.Decimal `json:"amount,omitempty"`
	// TaxAmount optionally specifies tax credited on this line (defaults to 0).
	TaxAmount *catalog.Decimal `json:"tax_amount,omitempty"`
}

// CreateCreditNoteParams issues an immutable credit note against a finalized
// invoice (POST /v1/credit-notes) or previews its totals and ceilings without
// writing (POST /v1/credit-notes/preview).
type CreateCreditNoteParams struct {
	InvoiceID InvoiceID              `json:"invoice_id"`
	Reason    CreditNoteReason       `json:"reason"`
	Memo      *string                `json:"memo,omitempty"`
	Lines     []CreditNoteLineParams `json:"lines"`
	// RefundAmount returns cash to the customer via a durable payment refund.
	RefundAmount *catalog.Decimal `json:"refund_amount,omitempty"`
	// CreditAmount mints a customer wallet credit grant in the invoice's currency.
	CreditAmount *catalog.Decimal `json:"credit_amount,omitempty"`
	// ReturnPrepaidCredit returns the entire prepaid share of a single paid
	// membership period. CreditAmount must match that share. Each returned
	// lot inherits its original funding kind and expiry.
	ReturnPrepaidCredit bool `json:"return_prepaid_credit,omitempty"`
	// AppliedToInvoiceAmount reduces the remaining amount due on an open invoice.
	AppliedToInvoiceAmount *catalog.Decimal `json:"applied_to_invoice_amount,omitempty"`
	// OutOfBandAmount records credit settled outside OpenRails.
	OutOfBandAmount *catalog.Decimal `json:"out_of_band_amount,omitempty"`
	// CreditExpiresAt optionally sets when a wallet credit grant minted by
	// CreditAmount expires; null never expires.
	CreditExpiresAt *time.Time `json:"credit_expires_at,omitempty"`
}

// CreditNoteLine is one immutable line item of a credit note.
type CreditNoteLine struct {
	ID                 CreditNoteLineID   `json:"id"`
	Position           int                `json:"position"`
	Type               CreditNoteLineType `json:"type"`
	InvoiceLineID      *InvoiceLineID     `json:"invoice_line_id"`
	Description        string             `json:"description"`
	Quantity           *int               `json:"quantity"`
	UnitAmount         catalog.Decimal    `json:"unit_amount"`
	Amount             catalog.Decimal    `json:"amount"`
	TaxAmount          catalog.Decimal    `json:"tax_amount"`
	TaxInclusiveAmount catalog.Decimal    `json:"tax_inclusive_amount"`
}

// CreditNote is an immutable GAAP / EU-VAT credit note adjusting a finalized invoice.
type CreditNote struct {
	ID                     CreditNoteID         `json:"id"`
	InvoiceID              InvoiceID            `json:"invoice_id"`
	InvoiceNumber          int64                `json:"invoice_number"`
	CustomerID             CustomerID           `json:"customer_id"`
	SequenceNumber         int64                `json:"sequence_number"`
	Number                 string               `json:"number"`
	Currency               catalog.Currency     `json:"currency"`
	Subtotal               catalog.Decimal      `json:"subtotal"`
	TaxAmount              catalog.Decimal      `json:"tax_amount"`
	TaxInclusiveAmount     catalog.Decimal      `json:"tax_inclusive_amount"`
	Total                  catalog.Decimal      `json:"total"`
	RefundAmount           catalog.Decimal      `json:"refund_amount"`
	CreditAmount           catalog.Decimal      `json:"credit_amount"`
	AppliedToInvoiceAmount catalog.Decimal      `json:"applied_to_invoice_amount"`
	OutOfBandAmount        catalog.Decimal      `json:"out_of_band_amount"`
	RefundPaymentID        *PaymentID           `json:"refund_payment_id"`
	RefundActionID         *ProviderOperationID `json:"refund_action_id"`
	// RefundStatus reports the linked refund payment's current status (pending,
	// succeeded, or failed) when RefundPaymentID is set; nil otherwise.
	RefundStatus *PaymentStatus `json:"refund_status"`
	// CreditGrantID identifies the first grant when several prepaid lots are returned.
	CreditGrantID *CreditGrantID   `json:"credit_grant_id"`
	Reason        CreditNoteReason `json:"reason"`
	Memo          *string          `json:"memo"`
	Lines         []CreditNoteLine `json:"lines"`
	IssuedAt      time.Time        `json:"issued_at"`
	CreatedAt     time.Time        `json:"created_at"`
}

// CreditNotePreview is a dry-run credit note calculation showing computed
// totals, allocations, and remaining ceilings without consuming a sequence
// number or mutating state.
type CreditNotePreview struct {
	InvoiceID              InvoiceID        `json:"invoice_id"`
	InvoiceNumber          int64            `json:"invoice_number"`
	CustomerID             CustomerID       `json:"customer_id"`
	Currency               catalog.Currency `json:"currency"`
	Subtotal               catalog.Decimal  `json:"subtotal"`
	TaxAmount              catalog.Decimal  `json:"tax_amount"`
	TaxInclusiveAmount     catalog.Decimal  `json:"tax_inclusive_amount"`
	Total                  catalog.Decimal  `json:"total"`
	RefundAmount           catalog.Decimal  `json:"refund_amount"`
	CreditAmount           catalog.Decimal  `json:"credit_amount"`
	AppliedToInvoiceAmount catalog.Decimal  `json:"applied_to_invoice_amount"`
	OutOfBandAmount        catalog.Decimal  `json:"out_of_band_amount"`
	RemainingCreditable    catalog.Decimal  `json:"remaining_creditable"`
	InvoiceAmountDue       catalog.Decimal  `json:"invoice_amount_due"`
	RefundableRemaining    catalog.Decimal  `json:"refundable_remaining"`
	Lines                  []CreditNoteLine `json:"lines"`
}

// CreditNoteListParams selects credit notes, newest first; every filter is optional.
type CreditNoteListParams struct {
	InvoiceID  InvoiceID  `form:"invoice_id"`
	CustomerID CustomerID `form:"customer_id"`
	PageRequest
}
