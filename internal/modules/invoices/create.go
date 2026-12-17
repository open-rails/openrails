package invoices

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/commits"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/invoices/invoiceevent"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// Preview prices lines for customer without writing.
func (s *Service) Preview(ctx context.Context, customerID uuid.UUID, lines []billing.LineParams) (*Quote, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	return s.Quote(ctx, s.DB.Gen(ctx), mid.UUID(), customerID, lines, s.now())
}

// CreateInput is a new invoice. IdempotencyKey is the request's scoped key,
// kept on the invoice with the request's digest.
type CreateInput struct {
	CustomerID     uuid.UUID
	Origin         billing.InvoiceOrigin
	Lines          []billing.LineParams
	ExpectedTotal  *int64
	IdempotencyKey string
	RequestDigest  []byte
	// Draft creates a pre-finalization editable merchant invoice with no
	// number, finalized_at, pay_url, or scheduled collection until FinalizeDraft.
	Draft bool
	Memo  *string
	DueAt *time.Time
	// Metadata holds optional merchant key-value pairs on the invoice.
	Metadata map[string]string
	// TaxAddress optionally overrides the customer's stored tax address when
	// calculating tax for this invoice.
	TaxAddress *billing.TaxAddress
	// CollectionMethod is a merchant invoice's: send_invoice (the default)
	// or charge_automatically, its customer's default card charged at once
	// and its declines retried on the dunning policy.
	CollectionMethod billing.InvoiceCollectionMethod
	// Attach runs in the invoice's transaction once the invoice exists, before a
	// zero total completes it: the payment page is written with it.
	Attach func(ctx context.Context, q *gen.Queries, invoice uuid.UUID) error
}

// UpdateDraftInput updates mutable fields on a pre-finalization draft merchant invoice.
type UpdateDraftInput struct {
	Lines    []billing.LineParams
	Memo     *string
	DueAt    *time.Time
	Metadata map[string]string
}

// FinalizeInput finalizes a draft merchant invoice.
type FinalizeInput struct {
	Attach func(ctx context.Context, q *gen.Queries, invoice uuid.UUID) error
}

// LineKey is one line as LinesDigest names it: its price (by storage id),
// quantity and customer-chosen amount.
type LineKey struct {
	Price    uuid.UUID
	Quantity *int
	Amount   *int64
}

// LinesDigest names a set of lines, in any order.
func LinesDigest(lines []LineKey) []byte {
	keys := make([]string, len(lines))
	for i, l := range lines {
		quantity, amount := "-", "-"
		if l.Quantity != nil {
			quantity = strconv.Itoa(*l.Quantity)
		}
		if l.Amount != nil {
			amount = strconv.FormatInt(*l.Amount, 10)
		}
		keys[i] = l.Price.String() + "|" + quantity + "|" + amount
	}
	slices.Sort(keys)
	sum := sha256.Sum256([]byte(strings.Join(keys, "\n")))
	return sum[:]
}

// Create freezes lines into an invoice. A line the customer already owns is
// a LineError; a total other than ExpectedTotal is ErrTotalChanged. An invoice
// with nothing to pay, or in a merchant's unit, is paid at once.
func (s *Service) Create(ctx context.Context, in CreateInput) (*Invoice, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if in.CustomerID == uuid.Nil || (in.IdempotencyKey == "") != (len(in.RequestDigest) == 0) {
		return nil, errors.New("invoice needs a customer and a matching keyed digest")
	}
	if in.Draft && in.Origin != billing.InvoiceOriginMerchant {
		return nil, apperr.Invalidf("only merchant invoices can be created as drafts").WithParam("auto_finalize")
	}
	if in.Draft && in.Attach != nil {
		return nil, apperr.Invalidf("a draft invoice cannot have a pay_url before finalization; pass pay_url to finalize").WithParam("pay_url")
	}
	memo, err := sanitizeInvoiceMemo(in.Memo)
	if err != nil {
		return nil, err
	}
	metaJSON, err := sanitizeInvoiceMetadata(in.Metadata)
	if err != nil {
		return nil, err
	}
	var dueAt *time.Time
	if in.DueAt != nil {
		t := in.DueAt.UTC()
		dueAt = &t
	}
	id := uuidutil.NewV7()
	for attempt := range 2 {
		attemptCtx := ctx
		pre, perr := s.precomputeCreateExternalTax(ctx, mid.UUID(), in)
		if perr != nil {
			return nil, perr
		}
		if pre != nil {
			attemptCtx = tax.WithPrecomputed(ctx, pre)
		}
		err = s.DB.MerchantTx(attemptCtx, func(ctx context.Context, tx pgx.Tx) error {
			d := s.DB.NewWithPgxTx(tx)
			q := d.Gen(ctx)
			if err := db.EnsureCustomerRowQ(ctx, q, mid.UUID(), in.CustomerID); err != nil {
				return err
			}
			// One customer's purchases settle one at a time.
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: in.CustomerID}); err != nil {
				return err
			}
			now := s.now()
			quote, err := s.Quote(ctx, q, mid.UUID(), in.CustomerID, in.Lines, now)
			if err != nil {
				return err
			}
			if i := quote.Refused(); i >= 0 {
				return &LineError{Index: i, Refusal: *quote.Lines[i].Refusal}
			}
			if err := CalculateQuoteTax(ctx, d, q, mid.UUID(), in.CustomerID, quote, in.TaxAddress); err != nil {
				return err
			}
			if in.ExpectedTotal != nil && *in.ExpectedTotal != quote.Total {
				return ErrTotalChanged
			}
			unit := InMerchantUnit(quote.Currency)
			var key *string
			if in.IdempotencyKey != "" {
				key = &in.IdempotencyKey
			}
			// A merchant's bill waits for the customer to pay it unless the
			// merchant has it charged; a checkout's is paid in session.
			method, err := collectionMethod(in, quote)
			if err != nil {
				return err
			}
			taxProvider := string(quote.TaxProvider)
			if taxProvider == "" {
				taxProvider = string(billing.TaxProviderNone)
			}
			taxExempt := string(quote.TaxExempt)
			if taxExempt == "" {
				taxExempt = string(billing.TaxExemptNone)
			}
			taxAddrRaw, err := tax.MarshalOptionalJSON(quote.TaxAddress)
			if err != nil {
				return err
			}
			custTaxIDRaw, err := tax.MarshalOptionalJSON(quote.CustomerTaxID)
			if err != nil {
				return err
			}
			taxValRaw, err := tax.MarshalOptionalJSON(quote.TaxValuation)
			if err != nil {
				return err
			}
			taxBeh := tax.BehaviorStringPtr(quote.TaxBehavior)
			if in.Draft {
				if err := q.CreateDraftInvoice(ctx, gen.CreateDraftInvoiceParams{
					MerchantID: mid.UUID(), ID: id, CustomerID: in.CustomerID,
					Currency: quote.Currency, Subtotal: quote.Subtotal, DiscountAmount: quote.DiscountAmount,
					TaxAmount: quote.TaxAmount, TaxInclusiveAmount: quote.TaxInclusiveAmount,
					TaxProvider: taxProvider, TaxProviderKey: quote.TaxProviderKey, TaxBehavior: taxBeh, TaxValuation: taxValRaw,
					TaxCalculationID: quote.TaxCalculationID,
					TaxAddress:       taxAddrRaw, TaxExempt: taxExempt, CustomerTaxID: custTaxIDRaw,
					Total: quote.Total,
					Memo:  memo, DueAt: dueAt, Metadata: metaJSON,
					IdempotencyKey: key, RequestDigest: in.RequestDigest, Now: now, CollectionMethod: string(method),
				}); err != nil {
					return err
				}
				if _, err := insertQuotedLines(ctx, q, mid.UUID(), id, in.CustomerID, quote.Lines, now); err != nil {
					return err
				}
				created := gen.BillingInvoice{
					MerchantID:    mid.UUID(),
					ID:            id,
					CustomerID:    in.CustomerID,
					Status:        string(billing.InvoiceDraft),
					PaymentStatus: string(billing.PaymentIntentRequiresPaymentMethod),
					Total:         quote.Total,
					Currency:      quote.Currency,
				}
				return s.event(ctx, q, &created, string(billing.HostEventInvoiceCreated), now, hostevents.Invoice{})
			}
			if in.Attach != nil && unit {
				return apperr.Invalidf("an invoice in a merchant's unit is paid from the customer's balance as it is created: it has no pay URL").WithParam("pay_url")
			}
			number, err := q.NextInvoiceNumber(ctx, mid.UUID())
			if err != nil {
				return err
			}
			params := gen.CreateInvoiceParams{
				MerchantID: mid.UUID(), ID: id, CustomerID: in.CustomerID, Origin: string(in.Origin),
				Currency: quote.Currency, Subtotal: quote.Subtotal,
				TaxAmount: quote.TaxAmount, TaxInclusiveAmount: quote.TaxInclusiveAmount,
				TaxProvider: taxProvider, TaxProviderKey: quote.TaxProviderKey, TaxBehavior: taxBeh, TaxValuation: taxValRaw,
				TaxCalculationID: quote.TaxCalculationID,
				TaxAddress:       taxAddrRaw, TaxExempt: taxExempt, CustomerTaxID: custTaxIDRaw,
				Total: quote.Total, Number: number, Memo: memo, DueAt: dueAt, Metadata: metaJSON,
				IdempotencyKey: key, RequestDigest: in.RequestDigest, Now: now, CollectionMethod: string(method),
			}
			if err := q.CreateInvoice(ctx, params); err != nil {
				return err
			}
			lineIDs, err := insertQuotedLines(ctx, q, mid.UUID(), id, in.CustomerID, quote.Lines, now)
			if err != nil {
				return err
			}
			if err := insertInvoiceTaxLines(ctx, q, mid.UUID(), id, lineIDs, quote.TaxLines, now); err != nil {
				return err
			}
			if taxProvider == string(billing.TaxProviderExternal) {
				if err := jobargs.QueueTaxCommit(ctx, q, mid.UUID(), id); err != nil {
					return err
				}
			}
			if in.Attach != nil {
				if err := in.Attach(ctx, q, id); err != nil {
					return err
				}
			}
			created := gen.BillingInvoice{
				MerchantID:    mid.UUID(),
				ID:            id,
				CustomerID:    in.CustomerID,
				Status:        string(billing.InvoiceOpen),
				PaymentStatus: string(billing.PaymentIntentRequiresPaymentMethod),
				Total:         quote.Total,
				Currency:      quote.Currency,
				Number:        &number,
			}
			if err := s.event(ctx, q, &created, string(billing.HostEventInvoiceCreated), now, hostevents.Invoice{}); err != nil {
				return err
			}
			if err := s.event(ctx, q, &created, string(billing.HostEventInvoiceFinalized), now, hostevents.Invoice{}); err != nil {
				return err
			}
			if quote.Total > 0 && !unit {
				return nil
			}
			invoice, err := s.load(ctx, q, mid.UUID(), id, true)
			if err != nil {
				return err
			}
			if quote.Total > 0 {
				_, err = s.payFromBalance(ctx, d, invoice)
				return err
			}
			_, err = s.settle(ctx, d, invoice, nil)
			return err
		})
		if errors.Is(err, tax.ErrExternalRecalcNeeded) {
			if attempt == 1 {
				return nil, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "Invoice tax inputs changed concurrently; retry the request.")
			}
			continue
		}
		break
	}
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

func (s *Service) precomputeCreateExternalTax(ctx context.Context, merchantID uuid.UUID, in CreateInput) (*tax.Precomputed, error) {
	q := s.DB.Gen(ctx)
	if in.IdempotencyKey != "" {
		if _, err := q.GetInvoiceByIdempotencyKey(ctx, gen.GetInvoiceByIdempotencyKeyParams{
			MerchantID:     merchantID,
			IdempotencyKey: in.IdempotencyKey,
		}); err == nil {
			return nil, nil
		} else if !db.IsNotFound(err) {
			return nil, err
		}
	}
	quote, err := s.Quote(ctx, q, merchantID, in.CustomerID, in.Lines, s.now())
	if err != nil || quote.Refused() >= 0 || quote.Currency == "" {
		return nil, nil
	}
	return PrecomputeQuoteExternalTax(ctx, s.DB, merchantID, in.CustomerID, quote, in.TaxAddress)
}

func insertQuotedLines(ctx context.Context, q *gen.Queries, merchantID, invoiceID, customerID uuid.UUID, lines []QuotedLine, now time.Time) ([]uuid.UUID, error) {
	lineIDs := make([]uuid.UUID, len(lines))
	for i, l := range lines {
		credit, err := json.Marshal(l.Credit)
		if err != nil {
			return nil, err
		}
		if l.Credit == nil {
			credit = nil
		}
		var claim *string
		if l.ClaimKey != "" {
			claim = &l.ClaimKey
		}
		quantity, err := LineInt32(l.Quantity)
		if err != nil {
			return nil, err
		}
		interval, err := LineInt32(l.Price.RecurringCycleHours())
		if err != nil {
			return nil, err
		}
		months, err := LineInt32(l.Price.BillingIntervalMonths)
		if err != nil {
			return nil, err
		}
		access, err := LineInt32(l.Price.AccessDurationHours)
		if err != nil {
			return nil, err
		}
		lineID := uuidutil.NewV7()
		lineIDs[i] = lineID
		if err := q.CreateInvoiceLine(ctx, gen.CreateInvoiceLineParams{MerchantID: merchantID, ID: lineID, InvoiceID: invoiceID, CustomerID: customerID,
			Position: int32(i), PriceID: l.Price.ID, ProductID: l.Product.ID, Description: l.Product.DisplayName, Quantity: quantity,
			UnitAmount: l.UnitAmount, Amount: l.Amount, DiscountAmount: l.DiscountAmount,
			TaxAmount: l.TaxAmount, TaxInclusiveAmount: l.TaxInclusiveAmount,
			Ownership: string(l.Ownership), ClaimKey: claim,
			BillingIntervalHours: interval, BillingIntervalMonths: months, AccessDurationHours: access, ProviderAccessDefault: l.Price.ProviderAccessDefault,
			CreditGrant: credit, Now: now}); err != nil {
			return nil, err
		}
	}
	return lineIDs, nil
}

func insertInvoiceTaxLines(ctx context.Context, q *gen.Queries, merchantID, invoiceID uuid.UUID, lineIDs []uuid.UUID, lines []tax.CalculatedTaxLine, now time.Time) error {
	for _, tl := range lines {
		var invLineID *uuid.UUID
		if tl.LinePosition != nil && *tl.LinePosition >= 0 && *tl.LinePosition < len(lineIDs) {
			id := lineIDs[*tl.LinePosition]
			invLineID = &id
		}
		position, err := safecast.Convert[int32](tl.Position)
		if err != nil {
			return err
		}
		ratePPM, err := safecast.Convert[int32](tl.RatePPM)
		if err != nil {
			return err
		}
		if err := q.CreateInvoiceTaxLine(ctx, gen.CreateInvoiceTaxLineParams{
			MerchantID:       merchantID,
			ID:               uuidutil.NewV7(),
			InvoiceID:        invoiceID,
			Position:         position,
			InvoiceLineID:    invLineID,
			DisplayName:      tl.DisplayName,
			Jurisdiction:     tl.Jurisdiction,
			TaxType:          string(tl.TaxType),
			RatePpm:          ratePPM,
			Inclusive:        tl.Inclusive,
			TaxableAmount:    tl.TaxableAmount,
			TaxAmount:        tl.TaxAmount,
			TaxabilityReason: string(tl.TaxabilityReason),
			ProviderRef:      tl.ProviderRef,
			Now:              now,
		}); err != nil {
			return err
		}
	}
	return nil
}

// UpdateDraft edits a pre-finalization draft merchant invoice (lines, memo,
// due_at, metadata). Returns ErrActionNotAllowed (409) once finalized.
func (s *Service) UpdateDraft(ctx context.Context, id uuid.UUID, in UpdateDraftInput) (*Invoice, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if in.Lines != nil {
		if err := CheckLines(in.Lines); err != nil {
			return nil, err
		}
	}
	var nextMemo *string
	if in.Memo != nil {
		nextMemo, err = sanitizeInvoiceMemo(in.Memo)
		if err != nil {
			return nil, err
		}
	}
	var nextMeta []byte
	if in.Metadata != nil {
		nextMeta, err = sanitizeInvoiceMetadata(in.Metadata)
		if err != nil {
			return nil, err
		}
	}
	for attempt := range 2 {
		attemptCtx := ctx
		if in.Lines != nil {
			pre, perr := s.precomputeUpdateDraftExternalTax(ctx, mid.UUID(), id, in.Lines)
			if perr != nil {
				return nil, perr
			}
			if pre != nil {
				attemptCtx = tax.WithPrecomputed(ctx, pre)
			}
		}
		err = s.DB.MerchantTx(attemptCtx, func(ctx context.Context, tx pgx.Tx) error {
			d := s.DB.NewWithPgxTx(tx)
			q := d.Gen(ctx)
			head, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: id})
			if db.IsNotFound(err) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: head.CustomerID}); err != nil {
				return err
			}
			invoice, err := s.load(ctx, q, mid.UUID(), id, true)
			if err != nil {
				return err
			}
			if invoice.Origin != string(billing.InvoiceOriginMerchant) || invoice.Status != string(billing.InvoiceDraft) {
				return ErrActionNotAllowed
			}
			now := s.now()
			currencyCode := invoice.Currency
			subtotal := invoice.Subtotal
			discountAmount := invoice.DiscountAmount
			taxAmount := invoice.TaxAmount
			taxInclusiveAmount := invoice.TaxInclusiveAmount
			taxProvider := invoice.TaxProvider
			taxProviderKey := invoice.TaxProviderKey
			taxBehavior := invoice.TaxBehavior
			taxValuation := invoice.TaxValuation
			taxCalculationID := invoice.TaxCalculationID
			taxAddress := invoice.TaxAddress
			taxExempt := invoice.TaxExempt
			customerTaxID := invoice.CustomerTaxID
			total := invoice.Total
			if in.Lines != nil {
				quote, err := s.Quote(ctx, q, mid.UUID(), invoice.CustomerID, in.Lines, now)
				if err != nil {
					return err
				}
				if !strings.EqualFold(quote.Currency, invoice.Currency) {
					return apperr.Invalidf("draft invoice currency cannot change from %s to %s", invoice.Currency, quote.Currency).WithParam("lines")
				}
				if i := quote.Refused(); i >= 0 {
					return &LineError{Index: i, Refusal: *quote.Lines[i].Refusal}
				}
				if err := CalculateQuoteTax(ctx, d, q, mid.UUID(), invoice.CustomerID, quote, tax.ParseStoredAddress(invoice.TaxAddress)); err != nil {
					return err
				}
				if _, err := collectionMethod(CreateInput{
					Origin:           billing.InvoiceOriginMerchant,
					CollectionMethod: billing.InvoiceCollectionMethod(invoice.CollectionMethod),
				}, quote); err != nil {
					return err
				}
				if err := q.DeleteDraftInvoiceLines(ctx, gen.DeleteDraftInvoiceLinesParams{MerchantID: mid.UUID(), InvoiceID: id}); err != nil {
					return err
				}
				if _, err := insertQuotedLines(ctx, q, mid.UUID(), id, invoice.CustomerID, quote.Lines, now); err != nil {
					return err
				}
				currencyCode = quote.Currency
				subtotal = quote.Subtotal
				discountAmount = quote.DiscountAmount
				taxAmount = quote.TaxAmount
				taxInclusiveAmount = quote.TaxInclusiveAmount
				taxProvider = string(quote.TaxProvider)
				if taxProvider == "" {
					taxProvider = string(billing.TaxProviderNone)
				}
				taxProviderKey = quote.TaxProviderKey
				taxBehavior = tax.BehaviorStringPtr(quote.TaxBehavior)
				taxValuation, err = tax.MarshalOptionalJSON(quote.TaxValuation)
				if err != nil {
					return err
				}
				taxCalculationID = quote.TaxCalculationID
				taxAddress, err = tax.MarshalOptionalJSON(quote.TaxAddress)
				if err != nil {
					return err
				}
				taxExempt = string(quote.TaxExempt)
				if taxExempt == "" {
					taxExempt = string(billing.TaxExemptNone)
				}
				customerTaxID, err = tax.MarshalOptionalJSON(quote.CustomerTaxID)
				if err != nil {
					return err
				}
				total = quote.Total
			}
			memo := invoice.Memo
			if in.Memo != nil {
				memo = nextMemo
			}
			dueAt := invoice.DueAt
			if in.DueAt != nil {
				t := in.DueAt.UTC()
				dueAt = &t
			}
			meta := invoice.Metadata
			if in.Metadata != nil {
				meta = nextMeta
			}
			n, err := q.UpdateDraftInvoice(ctx, gen.UpdateDraftInvoiceParams{
				MerchantID: mid.UUID(), ID: id,
				Currency: currencyCode, Subtotal: subtotal, DiscountAmount: discountAmount,
				TaxAmount: taxAmount, TaxInclusiveAmount: taxInclusiveAmount,
				TaxProvider: taxProvider, TaxProviderKey: taxProviderKey, TaxBehavior: taxBehavior, TaxValuation: taxValuation,
				TaxCalculationID: taxCalculationID,
				TaxAddress:       taxAddress, TaxExempt: taxExempt, CustomerTaxID: customerTaxID,
				Total: total,
				Memo:  memo, DueAt: dueAt, Metadata: meta, Now: now,
			})
			if err != nil {
				return err
			}
			if n != 1 {
				return ErrActionNotAllowed
			}
			return nil
		})
		if errors.Is(err, tax.ErrExternalRecalcNeeded) {
			if attempt == 1 {
				return nil, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "Draft invoice tax inputs changed concurrently; retry the request.")
			}
			continue
		}
		break
	}
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

func (s *Service) precomputeUpdateDraftExternalTax(ctx context.Context, merchantID, id uuid.UUID, lines []billing.LineParams) (*tax.Precomputed, error) {
	q := s.DB.Gen(ctx)
	invoice, err := s.load(ctx, q, merchantID, id, false)
	if err != nil {
		return nil, nil
	}
	if invoice.Origin != string(billing.InvoiceOriginMerchant) || invoice.Status != string(billing.InvoiceDraft) {
		return nil, nil
	}
	quote, err := s.Quote(ctx, q, merchantID, invoice.CustomerID, lines, s.now())
	if err != nil || quote.Refused() >= 0 || quote.Currency == "" || !strings.EqualFold(quote.Currency, invoice.Currency) {
		return nil, nil
	}
	return PrecomputeQuoteExternalTax(ctx, s.DB, merchantID, invoice.CustomerID, quote, tax.ParseStoredAddress(invoice.TaxAddress))
}

// DeleteDraft deletes a pre-finalization draft merchant invoice and its lines,
// releasing any reserved discount redemption. Returns ErrActionNotAllowed (409)
// once finalized.
func (s *Service) DeleteDraft(ctx context.Context, id uuid.UUID) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.DB.NewWithPgxTx(tx).Gen(ctx)
		head, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: id})
		if db.IsNotFound(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: head.CustomerID}); err != nil {
			return err
		}
		row, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: mid.UUID(), ID: id})
		if db.IsNotFound(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if row.Origin != string(billing.InvoiceOriginMerchant) || row.Status != string(billing.InvoiceDraft) {
			return ErrActionNotAllowed
		}
		if err := discounts.ReleaseForInvoice(ctx, q, mid.UUID(), id); err != nil {
			return err
		}
		n, err := q.DeleteDraftInvoice(ctx, gen.DeleteDraftInvoiceParams{MerchantID: mid.UUID(), ID: id})
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrActionNotAllowed
		}
		return nil
	})
}

// FinalizeDraft atomically numbers and finalizes a draft merchant invoice,
// transitioning it to open (or paid if zero-total or paid from a merchant unit
// balance), optionally attaching a pay URL, and emitting invoice.finalized.
func (s *Service) FinalizeDraft(ctx context.Context, id uuid.UUID, in FinalizeInput) (*Invoice, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	for attempt := range 2 {
		attemptCtx := ctx
		pre, perr := s.precomputeDraftFinalizeExternalTax(ctx, mid.UUID(), id)
		if perr != nil {
			return nil, perr
		}
		if pre != nil {
			attemptCtx = tax.WithPrecomputed(ctx, pre)
		}
		err = s.DB.MerchantTx(attemptCtx, func(ctx context.Context, tx pgx.Tx) error {
			d := s.DB.NewWithPgxTx(tx)
			q := d.Gen(ctx)
			head, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: id})
			if db.IsNotFound(err) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: head.CustomerID}); err != nil {
				return err
			}
			invoice, err := s.load(ctx, q, mid.UUID(), id, true)
			if err != nil {
				return err
			}
			if invoice.Origin != string(billing.InvoiceOriginMerchant) {
				return ErrActionNotAllowed
			}
			if invoice.Status == string(billing.InvoiceOpen) ||
				(invoice.Status == string(billing.InvoicePaid) && (invoice.Total == 0 || InMerchantUnit(invoice.Currency))) {
				if in.Attach != nil {
					return ErrActionNotAllowed
				}
				return nil
			}
			if invoice.Status != string(billing.InvoiceDraft) {
				return ErrActionNotAllowed
			}
			if len(invoice.Lines) == 0 {
				return apperr.Invalidf("draft invoice must have at least one line to finalize").WithParam("lines")
			}
			unit := InMerchantUnit(invoice.Currency)
			if in.Attach != nil && unit {
				return apperr.Invalidf("an invoice in a merchant's unit is paid from the customer's balance as it is finalized: it has no pay URL").WithParam("pay_url")
			}
			now := s.now()
			if err := s.StillBuyable(ctx, q, invoice, now); err != nil {
				return err
			}
			taxCalc, err := s.finalizeDraftTax(ctx, d, q, mid.UUID(), invoice, now)
			if err != nil {
				return err
			}
			number, err := q.NextInvoiceNumber(ctx, mid.UUID())
			if err != nil {
				return err
			}
			finalized, err := q.FinalizeDraftInvoice(ctx, gen.FinalizeDraftInvoiceParams{
				MerchantID: mid.UUID(), ID: id, Number: number, IsUnit: unit, Now: now,
			})
			if err != nil {
				return err
			}
			if taxCalc != nil && len(taxCalc.Lines) > 0 {
				lineIDs := make([]uuid.UUID, len(invoice.Lines))
				for i, l := range invoice.Lines {
					lineIDs[i] = l.ID
				}
				if err := insertInvoiceTaxLines(ctx, q, mid.UUID(), id, lineIDs, taxCalc.Lines, now); err != nil {
					return err
				}
			}
			if finalized.TaxProvider == string(billing.TaxProviderExternal) {
				if err := jobargs.QueueTaxCommit(ctx, q, mid.UUID(), id); err != nil {
					return err
				}
			}
			if in.Attach != nil {
				if err := in.Attach(ctx, q, id); err != nil {
					return err
				}
			}
			if err := s.event(ctx, q, &finalized, string(billing.HostEventInvoiceFinalized), now, hostevents.Invoice{}); err != nil {
				return err
			}
			if finalized.Total > 0 && !unit {
				return nil
			}
			loaded, err := s.load(ctx, q, mid.UUID(), id, true)
			if err != nil {
				return err
			}
			if finalized.Total > 0 {
				_, err = s.payFromBalance(ctx, d, loaded)
				return err
			}
			_, err = s.settle(ctx, d, loaded, nil)
			return err
		})
		if errors.Is(err, tax.ErrExternalRecalcNeeded) {
			if attempt == 1 {
				return nil, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "Draft invoice tax inputs changed concurrently; retry the request.")
			}
			continue
		}
		break
	}
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

func (s *Service) precomputeDraftFinalizeExternalTax(ctx context.Context, merchantID, id uuid.UUID) (*tax.Precomputed, error) {
	taxSettings, err := loadMerchantTaxSettings(ctx, s.DB)
	if err != nil {
		return nil, err
	}
	if taxSettings.Mode != billing.TaxModeExternal {
		return nil, nil
	}
	q := s.DB.Gen(ctx)
	invoice, err := s.load(ctx, q, merchantID, id, false)
	if err != nil {
		return nil, nil
	}
	if invoice.Origin != string(billing.InvoiceOriginMerchant) || invoice.Status != string(billing.InvoiceDraft) || len(invoice.Lines) == 0 || InMerchantUnit(invoice.Currency) {
		return nil, nil
	}
	taxInput, err := buildDraftTaxInput(ctx, s.DB, q, merchantID, invoice)
	if err != nil {
		return nil, err
	}
	calc, err := tax.Calculate(ctx, nil, s.DB.Log, taxSettings, s.DB.TaxCalculator(), taxInput)
	if err != nil {
		return nil, err
	}
	return &tax.Precomputed{
		Fingerprint: tax.InputFingerprint(taxInput),
		Calculation: calc,
	}, nil
}

func buildDraftTaxInput(ctx context.Context, d *db.DB, q *gen.Queries, merchantID uuid.UUID, invoice *Invoice) (tax.Input, error) {
	var (
		custAddr  *billing.TaxAddress
		custTaxID *billing.TaxID
		exempt    = billing.TaxExemptNone
	)
	if cust, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: merchantID, ID: invoice.CustomerID}); err == nil {
		custAddr = tax.ParseStoredAddress(cust.TaxAddress)
		custTaxID = tax.TaxIDFromCustomer(cust.TaxIDType, cust.TaxIDValue)
		if e := billing.TaxExempt(cust.TaxExempt); e.Valid() {
			exempt = e
		}
	} else if !db.IsNotFound(err) {
		return tax.Input{}, err
	}
	custName, custEmail := tax.LoadCustomerContact(ctx, q, merchantID, invoice.CustomerID)
	effectiveAddr := tax.ParseStoredAddress(invoice.TaxAddress)
	if effectiveAddr == nil {
		effectiveAddr = custAddr
	}
	lineInputs := make([]tax.LineInput, 0, len(invoice.Lines))
	for i, l := range invoice.Lines {
		var taxCode, productKey string
		if l.ProductID != nil {
			if prod, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: merchantID, ID: *l.ProductID}); err == nil {
				productKey = prod.Key
				if prod.TaxCode != nil {
					taxCode = *prod.TaxCode
				}
			} else if !db.IsNotFound(err) {
				return tax.Input{}, err
			}
		}
		taxable := l.Amount - l.DiscountAmount
		if taxable < 0 {
			taxable = 0
		}
		qty := 1
		if l.Quantity != nil && *l.Quantity > 0 {
			qty = int(*l.Quantity)
		}
		var priceRef billing.PriceID
		if l.PriceID != nil {
			priceRef = invoice.PriceReferences[*l.PriceID]
		}
		var prodID uuid.UUID
		if l.ProductID != nil {
			prodID = *l.ProductID
		}
		lineInputs = append(lineInputs, tax.LineInput{
			Position:      i,
			ProductID:     prodID,
			ProductKey:    productKey,
			PriceID:       priceRef,
			TaxCode:       taxCode,
			Description:   l.Description,
			Quantity:      qty,
			TaxableAmount: taxable,
		})
	}
	var valuator tax.AssetValuator
	if d != nil {
		valuator = tax.ValuatorFrom(d.TaxValuator())
	}
	return tax.Input{
		MerchantID:    merchantID,
		CustomerID:    invoice.CustomerID,
		Currency:      invoice.Currency,
		CustomerIP:    tax.CustomerIPFromContext(ctx),
		CustomerName:  custName,
		CustomerEmail: custEmail,
		Valuator:      valuator,
		Address:       effectiveAddr,
		CustomerTaxID: custTaxID,
		TaxExempt:     exempt,
		Lines:         lineInputs,
	}, nil
}

// finalizeDraftTax recalculates tax for a draft merchant invoice right before
// finalization so immutable invoice_tax_lines are written with exact figures.
// When tax mode is "none" and the draft has no prior tax, this is a no-op.
func (s *Service) finalizeDraftTax(ctx context.Context, d *db.DB, q *gen.Queries, merchantID uuid.UUID, invoice *Invoice, now time.Time) (*tax.Calculation, error) {
	taxSettings, err := loadMerchantTaxSettings(ctx, d)
	if err != nil {
		return nil, err
	}
	mode := taxSettings.Mode
	if mode == "" {
		mode = billing.TaxModeNone
	}
	if mode == billing.TaxModeNone && invoice.TaxAmount == 0 && invoice.TaxInclusiveAmount == 0 && invoice.TaxProvider == string(billing.TaxProviderNone) {
		return nil, nil
	}
	taxInput, err := buildDraftTaxInput(ctx, d, q, merchantID, invoice)
	if err != nil {
		return nil, err
	}
	calc, err := tax.CalculateInTx(ctx, q, d.Log, taxSettings, taxInput)
	if err != nil {
		return nil, err
	}
	taxProvider := string(calc.Provider)
	if taxProvider == "" {
		taxProvider = string(billing.TaxProviderNone)
	}
	taxExempt := string(calc.TaxExempt)
	if taxExempt == "" {
		taxExempt = string(billing.TaxExemptNone)
	}
	taxAddrRaw, err := tax.MarshalOptionalJSON(calc.Address)
	if err != nil {
		return nil, err
	}
	custTaxIDRaw, err := tax.MarshalOptionalJSON(calc.CustomerTaxID)
	if err != nil {
		return nil, err
	}
	taxValRaw, err := tax.MarshalOptionalJSON(calc.Valuation)
	if err != nil {
		return nil, err
	}
	newTotal := invoice.Subtotal - invoice.DiscountAmount + calc.TaxAmount
	lineChanged := false
	for i, l := range invoice.Lines {
		if l.TaxAmount != calc.LineTaxAmounts[i] || l.TaxInclusiveAmount != calc.LineInclusiveTax[i] {
			lineChanged = true
			break
		}
	}
	// Always sync all tax columns on the draft row before finalization so
	// changes to tax_address, tax_exempt, customer_tax_id, or calculation_id
	// are persisted even when numeric totals happen to match.
	if _, err := q.UpdateDraftInvoice(ctx, gen.UpdateDraftInvoiceParams{
		MerchantID: merchantID, ID: invoice.ID,
		Currency: invoice.Currency, Subtotal: invoice.Subtotal, DiscountAmount: invoice.DiscountAmount,
		TaxAmount: calc.TaxAmount, TaxInclusiveAmount: calc.TaxInclusiveAmount,
		TaxProvider: taxProvider, TaxProviderKey: calc.ProviderKey, TaxBehavior: tax.BehaviorStringPtr(calc.Behavior), TaxValuation: taxValRaw,
		TaxCalculationID: calc.CalculationID,
		TaxAddress:       taxAddrRaw, TaxExempt: taxExempt, CustomerTaxID: custTaxIDRaw,
		Total: newTotal, Memo: invoice.Memo, DueAt: invoice.DueAt, Metadata: invoice.Metadata, Now: now,
	}); err != nil {
		return nil, err
	}
	if lineChanged {
		if err := q.DeleteDraftInvoiceLines(ctx, gen.DeleteDraftInvoiceLinesParams{MerchantID: merchantID, InvoiceID: invoice.ID}); err != nil {
			return nil, err
		}
		for i, l := range invoice.Lines {
			var priceID, prodID uuid.UUID
			if l.PriceID != nil {
				priceID = *l.PriceID
			}
			if l.ProductID != nil {
				prodID = *l.ProductID
			}
			ownershipStr := string(catalog.OwnershipConsumable)
			if l.Ownership != nil {
				ownershipStr = *l.Ownership
			}
			if err := q.CreateInvoiceLine(ctx, gen.CreateInvoiceLineParams{
				MerchantID: merchantID, ID: l.ID, InvoiceID: invoice.ID, CustomerID: invoice.CustomerID,
				Position: l.Position, PriceID: priceID, ProductID: prodID, Description: l.Description,
				Quantity: l.Quantity, UnitAmount: l.UnitAmount, Amount: l.Amount, DiscountAmount: l.DiscountAmount,
				TaxAmount: calc.LineTaxAmounts[i], TaxInclusiveAmount: calc.LineInclusiveTax[i],
				Ownership: ownershipStr, ClaimKey: l.ClaimKey,
				BillingIntervalHours: l.BillingIntervalHours, BillingIntervalMonths: l.BillingIntervalMonths,
				AccessDurationHours: l.AccessDurationHours, ProviderAccessDefault: l.ProviderAccessDefault,
				CreditGrant: l.CreditGrant, Now: l.CreatedAt,
			}); err != nil {
				return nil, err
			}
		}
	}
	return calc, nil
}

func sanitizeInvoiceMemo(in *string) (*string, error) {
	if in == nil {
		return nil, nil
	}
	raw := *in
	if !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return nil, apperr.Invalidf("memo must be valid UTF-8 without NUL bytes").WithParam("memo")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if len(trimmed) > 2000 {
		return nil, apperr.Invalidf("memo must be at most 2000 bytes").WithParam("memo")
	}
	return &trimmed, nil
}

func sanitizeInvoiceMetadata(in map[string]string) ([]byte, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > 50 {
		return nil, apperr.Invalidf("metadata supports at most 50 keys").WithParam("metadata")
	}
	clean := make(map[string]string, len(in))
	for k, v := range in {
		if !utf8.ValidString(k) || strings.ContainsRune(k, 0) {
			return nil, apperr.Invalidf("metadata keys must be valid UTF-8 without NUL bytes").WithParam("metadata")
		}
		if !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
			return nil, apperr.Invalidf("metadata values must be valid UTF-8 without NUL bytes").WithParam("metadata")
		}
		tk := strings.TrimSpace(k)
		if tk == "" || len(tk) > 64 {
			return nil, apperr.Invalidf("metadata keys must be 1 to 64 bytes").WithParam("metadata")
		}
		if len(v) > 500 {
			return nil, apperr.Invalidf("metadata values must be at most 500 bytes").WithParam("metadata")
		}
		clean[tk] = v
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// collectionMethod is how the new invoice is collected. A merchant invoice
// charged automatically is charged to a saved card without the customer
// present: in a card currency, in whole minor units, and with no recurring
// line, whose subscription starts with the customer present.
func collectionMethod(in CreateInput, quote *Quote) (billing.InvoiceCollectionMethod, error) {
	switch {
	case in.Origin == billing.InvoiceOriginCheckout:
		return billing.CollectChargeAutomatically, nil
	case in.CollectionMethod == "" || in.CollectionMethod == billing.CollectSendInvoice:
		return billing.CollectSendInvoice, nil
	case in.CollectionMethod != billing.CollectChargeAutomatically || in.Origin != billing.InvoiceOriginMerchant:
		return "", apperr.Invalidf("collection_method must be send_invoice or charge_automatically").WithParam("collection_method")
	}
	if InMerchantUnit(quote.Currency) || moneyutil.RequireFiatCurrency(quote.Currency) != nil {
		return "", apperr.Invalidf("an invoice charged automatically is in a card currency").WithParam("collection_method")
	}
	if _, err := moneyutil.NativeToRailMinorExact(quote.Currency, quote.Total); err != nil {
		return "", apperr.Invalidf("an invoice charged automatically totals whole minor units").WithParam("collection_method")
	}
	for _, l := range quote.Lines {
		if l.Price != nil && l.Price.IsRecurring() {
			return "", apperr.Invalidf("an invoice charged automatically sells no recurring price: a subscription starts with the customer present").WithParam("collection_method")
		}
	}
	return billing.CollectChargeAutomatically, nil
}

// Get reads an invoice of the context's merchant.
func (s *Service) Get(ctx context.Context, id uuid.UUID) (*Invoice, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	return s.load(ctx, s.DB.Gen(ctx), mid.UUID(), id, false)
}

// GetForCustomer reads customer's own invoice; another's or a merchant's
// private pre-finalization draft does not exist to the customer.
func (s *Service) GetForCustomer(ctx context.Context, customerID, id uuid.UUID) (*Invoice, error) {
	invoice, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if invoice.CustomerID != customerID {
		return nil, ErrNotFound
	}
	if invoice.Origin == string(billing.InvoiceOriginMerchant) && invoice.Status == string(billing.InvoiceDraft) {
		return nil, ErrNotFound
	}
	return invoice, nil
}

// ByIdempotencyKey is the invoice a scoped create key made, for any customer;
// nil when none.
func (s *Service) ByIdempotencyKey(ctx context.Context, key string) (*Invoice, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	row, err := s.DB.Gen(ctx).GetInvoiceByIdempotencyKey(ctx, gen.GetInvoiceByIdempotencyKeyParams{MerchantID: mid.UUID(), IdempotencyKey: key})
	if db.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.withLines(ctx, s.DB.Gen(ctx), mid.UUID(), row)
}

// ListFilter narrows a page of invoices; a nil field does not filter.
type ListFilter struct {
	CustomerID     *uuid.UUID
	PriceID        *uuid.UUID
	SubscriptionID *uuid.UUID
	Status         *string
	Origin         *string
	Imported       bool
	// ExcludeMerchantDrafts hides pre-finalization merchant drafts (customer views).
	ExcludeMerchantDrafts bool
	// OverdueAt lists the open invoices due before it.
	OverdueAt *time.Time
}

// List pages the merchant's invoices, newest first.
func (s *Service) List(ctx context.Context, filter ListFilter, page billing.PageRequest) (billing.ListPage[*Invoice], error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.ListPage[*Invoice]{}, err
	}
	limit, err := pagination.Limit(page)
	if err != nil {
		return billing.ListPage[*Invoice]{}, err
	}
	at, after, err := pagination.After(page.Cursor)
	if err != nil {
		return billing.ListPage[*Invoice]{}, err
	}
	q := s.DB.ReadGen(ctx)
	rows, err := q.ListInvoicesPage(ctx, gen.ListInvoicesPageParams{MerchantID: mid.UUID(), CustomerID: filter.CustomerID, PriceID: filter.PriceID, Status: filter.Status,
		Origin: filter.Origin, Imported: filter.Imported, ExcludeMerchantDrafts: filter.ExcludeMerchantDrafts, SubscriptionID: filter.SubscriptionID, OverdueAt: filter.OverdueAt,
		AfterCreatedAt: at, AfterID: after, RowLimit: pagination.Fetch(limit)})
	if err != nil {
		return billing.ListPage[*Invoice]{}, err
	}
	cut := pagination.Cut(rows, limit, func(r gen.BillingInvoice) any {
		sortAt := r.CreatedAt
		if r.DueAt != nil {
			sortAt = *r.DueAt
		}
		return pagination.TimeID{At: sortAt, ID: r.ID}
	})
	items, err := s.attachLines(ctx, q, mid.UUID(), cut.Items)
	if err != nil {
		return billing.ListPage[*Invoice]{}, err
	}
	return billing.ListPage[*Invoice]{Items: items, HasMore: cut.HasMore, Next: cut.Next}, nil
}

// ListByIDs reads the merchant's named invoices, newest first; unknown ones
// are absent. When excludeMerchantDrafts is true, private pre-finalization
// merchant drafts are omitted.
func (s *Service) ListByIDs(ctx context.Context, ids []uuid.UUID, excludeMerchantDrafts bool) ([]*Invoice, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	q := s.DB.Gen(ctx)
	rows, err := q.ListInvoicesByIDs(ctx, gen.ListInvoicesByIDsParams{MerchantID: mid.UUID(), Ids: ids, ExcludeMerchantDrafts: excludeMerchantDrafts})
	if err != nil {
		return nil, err
	}
	return s.attachLines(ctx, q, mid.UUID(), rows)
}

// attachLines reads the lines of a page of invoices.
func (s *Service) attachLines(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, rows []gen.BillingInvoice) ([]*Invoice, error) {
	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	lines, err := q.ListInvoiceLines(ctx, gen.ListInvoiceLinesParams{MerchantID: merchantID, InvoiceIds: ids})
	if err != nil {
		return nil, err
	}
	taxByInvoice := map[uuid.UUID][]gen.BillingInvoiceTaxLine{}
	if slices.ContainsFunc(rows, func(r gen.BillingInvoice) bool { return r.TaxProvider != string(billing.TaxProviderNone) }) {
		taxLines, err := q.ListInvoiceTaxLines(ctx, gen.ListInvoiceTaxLinesParams{MerchantID: merchantID, InvoiceIds: ids})
		if err != nil {
			return nil, err
		}
		for _, tl := range taxLines {
			taxByInvoice[tl.InvoiceID] = append(taxByInvoice[tl.InvoiceID], tl)
		}
	}
	refs, err := invoicePriceReferences(ctx, q, lines)
	if err != nil {
		return nil, err
	}
	byInvoice := map[uuid.UUID][]gen.BillingInvoiceLine{}
	for _, l := range lines {
		byInvoice[l.InvoiceID] = append(byInvoice[l.InvoiceID], l)
	}
	var reg currency.Registry
	if slices.ContainsFunc(rows, func(r gen.BillingInvoice) bool { return currency.IsUnitCode(r.Currency) }) {
		if reg, err = merchantconfig.StoredRegistry(ctx, q, merchantID); err != nil {
			return nil, err
		}
	}
	out := make([]*Invoice, len(rows))
	for i, r := range rows {
		out[i] = &Invoice{BillingInvoice: r, Lines: byInvoice[r.ID], TaxLines: taxByInvoice[r.ID], PriceReferences: refs, Reg: reg}
	}
	return out, nil
}

func (s *Service) load(ctx context.Context, q *gen.Queries, merchantID, id uuid.UUID, lock bool) (*Invoice, error) {
	var row gen.BillingInvoice
	var err error
	if lock {
		row, err = q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: merchantID, ID: id})
	} else {
		row, err = q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: merchantID, ID: id})
	}
	if db.IsNotFound(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.withLines(ctx, q, merchantID, row)
}

func (s *Service) withLines(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, row gen.BillingInvoice) (*Invoice, error) {
	invoices, err := s.attachLines(ctx, q, merchantID, []gen.BillingInvoice{row})
	if err != nil {
		return nil, err
	}
	return invoices[0], nil
}

// VoidMerchantInvoice voids an open invoice the merchant created. One whose
// payment is processing is refused.
func (s *Service) VoidMerchantInvoice(ctx context.Context, id uuid.UUID) (*Invoice, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var awaiting *uuid.UUID
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		head, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: id})
		if db.IsNotFound(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: head.CustomerID}); err != nil {
			return err
		}
		invoice, err := s.load(ctx, q, mid.UUID(), id, true)
		if err != nil {
			return err
		}
		if invoice.Origin != string(billing.InvoiceOriginMerchant) || invoice.CollectionOwner != string(billing.InvoiceCollectionEngine) ||
			invoice.Status != string(billing.InvoiceOpen) || invoice.PaymentStatus == string(billing.PaymentIntentProcessing) || invoice.CreditedAmount > 0 {
			return ErrNotVoidable
		}
		now := s.now()
		if n, err := q.VoidInvoice(ctx, gen.VoidInvoiceParams{MerchantID: invoice.MerchantID, ID: invoice.ID, Now: now}); err != nil || n != 1 {
			return errors.Join(err, ErrNotVoidable)
		}
		if err := commits.HandleVoidedInvoice(ctx, d, invoice.BillingInvoice, now, s.Clock); err != nil {
			return err
		}
		if invoice.TaxProvider == string(billing.TaxProviderExternal) && invoice.ExternalTaxTransactionID != nil {
			if err := jobargs.QueueTaxReverse(ctx, q, jobargs.TaxReverseArgs{
				MerchantID:  invoice.MerchantID,
				InvoiceID:   invoice.ID,
				InvoiceVoid: true,
			}); err != nil {
				return err
			}
		}
		if err := discounts.ReleaseForInvoice(ctx, q, invoice.MerchantID, invoice.ID); err != nil {
			return err
		}
		if invoice.AwaitsCustomer() {
			if invoice.CollectionID != nil {
				awaiting = invoice.CollectionID
			} else if invoice.CollectionActionID != nil {
				awaiting = invoice.CollectionActionID
			}
		}
		// A page or wallet waiting on the customer closes with the bill; a
		// challenged card payment is closed by its verifier (Abandon).
		if invoice.CollectionID != nil {
			reason := "the invoice was voided"
			if _, err := q.CloseCollection(ctx, gen.CloseCollectionParams{MerchantID: invoice.MerchantID, ID: *invoice.CollectionID, Status: models.OperationExpired, Reason: &reason, Now: now}); err != nil {
				return err
			}
		}
		before := invoice.BillingInvoice
		invoice.Status, invoice.PaymentStatus = string(billing.InvoiceVoid), string(billing.PaymentIntentRequiresPaymentMethod)
		if err := s.event(ctx, q, &invoice.BillingInvoice, "invoice.voided", now, hostevents.Invoice{}); err != nil {
			return err
		}
		return notificationinbox.ResolveInvoice(ctx, d, before)
	})
	if err != nil {
		return nil, err
	}
	if awaiting != nil && s.Abandon != nil {
		if err := s.Abandon(ctx, *awaiting); err != nil {
			s.Log.WarnContext(ctx, "voided invoice's challenged payment is closed by its verifier later", logx.Err(err), "invoice_id", id)
		}
	}
	return s.Get(ctx, id)
}

// event enqueues one host event of an invoice transition; invoice is the row as
// the transition leaves it.
func (s *Service) event(ctx context.Context, q *gen.Queries, invoice *gen.BillingInvoice, kind string, at time.Time, data hostevents.Invoice) error {
	return invoiceEvent(ctx, q, invoice, kind, at, data)
}

// invoiceEvent records one invoice transition as a host event.
func invoiceEvent(ctx context.Context, q *gen.Queries, invoice *gen.BillingInvoice, kind string, at time.Time, data hostevents.Invoice) error {
	return invoiceevent.Enqueue(ctx, q, invoice, kind, at, data)
}

// ExpiryMerchants lists merchants after the cursor with an open checkout
// session, or an invoice's collection waiting on its customer, past
// its expiry.
func ExpiryMerchants(ctx context.Context, database *db.DB, now time.Time, after uuid.UUID, limit int32) ([]uuid.UUID, error) {
	return database.GenDirectory().ListCheckoutExpiryMerchants(ctx, gen.ListCheckoutExpiryMerchantsParams{Now: now, AfterMerchantID: after, MerchantLimit: limit})
}

func invoicePriceReferences(ctx context.Context, q *gen.Queries, lines []gen.BillingInvoiceLine) (map[uuid.UUID]billing.PriceID, error) {
	ids := make([]uuid.UUID, 0, len(lines))
	for _, line := range lines {
		if line.PriceID != nil {
			ids = append(ids, *line.PriceID)
		}
	}
	return db.PriceReferences(ctx, q, ids)
}
