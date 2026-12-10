package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/service"
)

var (
	creditNoteCreateErrors = codes(
		billing.CodeCreditNoteExceedsInvoice,
		billing.CodeCreditNoteInvalid,
		billing.CodeIdempotencyKeyRequired,
		billing.CodeIdempotencyKeyReused,
		billing.CodeInvalidParam,
		billing.CodeInvoiceNotFinalized,
		billing.CodePaymentInProgress,
		billing.CodePaymentNotRefundable,
		billing.CodeRefundFailed,
		billing.CodeRefundRailUnavailable,
		billing.CodeRefundUnsupported,
		billing.CodeResourceConflict,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
	)
	creditNotePreviewErrors = codes(
		billing.CodeCreditNoteExceedsInvoice,
		billing.CodeCreditNoteInvalid,
		billing.CodeInvalidParam,
		billing.CodeInvoiceNotFinalized,
		billing.CodePaymentInProgress,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
	)
	creditNoteReadErrors = codes(
		billing.CodeInvalidCursor,
		billing.CodeInvalidParam,
		billing.CodeInvalidQuery,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
	)
)

// creditNotesRoutes manages immutable GAAP / EU-VAT credit notes adjusting
// finalized invoices.
var creditNotesRoutes = []Route{
	{Method: POST, Path: "/v1/credit-notes", Group: Admin, Auth: AuthMerchant, Level: LevelUpdate, IdempotencyKey: true, Name: "CreateCreditNote",
		Doc: "CreateCreditNote issues an immutable credit note with a per-merchant gapless CN-000001 number against a finalized invoice, " +
			"allocating its total across cash refund, wallet credit balance, open-invoice reduction, or out-of-band settlement. " +
			"Idempotency-Key is required: a retry with the same key and request replays the created credit note.",
		Request: billing.CreateCreditNoteParams{}, Responses: []Reply{{200, billing.CreditNote{}}, {201, billing.CreditNote{}}},
		Errors: creditNoteCreateErrors, Handler: h(handlers.CreateCreditNote), Service: (*service.Service).CreateCreditNote},
	{Method: POST, Path: "/v1/credit-notes/preview", Group: Admin, Auth: AuthMerchant, Level: LevelRead, Name: "PreviewCreditNote",
		Doc:     "PreviewCreditNote computes a credit note's line totals, allocations, and remaining creditable/refundable ceilings without writing or consuming a sequence number.",
		Request: billing.CreateCreditNoteParams{}, Responses: []Reply{{200, billing.CreditNotePreview{}}},
		Errors: creditNotePreviewErrors, Handler: h(handlers.PreviewCreditNote), Service: (*service.Service).PreviewCreditNote},
	{Method: GET, Path: "/v1/credit-notes", Group: Admin, Auth: AuthMerchant, Level: LevelRead, Name: "ListCreditNotes",
		Doc:   "ListCreditNotes lists the merchant's credit notes, newest first, optionally filtered by invoice_id or customer_id.",
		Query: billing.CreditNoteListParams{}, Responses: []Reply{{200, billing.ListPage[billing.CreditNote]{}}},
		Errors: creditNoteReadErrors, Handler: h(handlers.ListCreditNotes), Service: (*service.Service).ListCreditNotes},
	{Method: GET, Path: "/v1/credit-notes/{id}", Group: Admin, Auth: AuthMerchant, Level: LevelRead, Name: "GetCreditNote",
		Doc:       "GetCreditNote reads one immutable credit note with its lines.",
		Responses: []Reply{{200, billing.CreditNote{}}},
		Errors:    creditNoteReadErrors, Handler: h(handlers.GetCreditNote), Service: (*service.Service).GetCreditNote},
}
