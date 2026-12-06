package invoices

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/invoices/invoiceevent"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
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
	// CollectionMethod is a merchant invoice's: send_invoice (the default)
	// or charge_automatically, its customer's default card charged at once
	// and its declines retried on the dunning policy.
	CollectionMethod billing.InvoiceCollectionMethod
	// Attach runs in the invoice's transaction once the invoice exists, before a
	// zero total completes it: the payment page is written with it.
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
	id := uuidutil.NewV7()
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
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
		number, err := q.NextInvoiceNumber(ctx, mid.UUID())
		if err != nil {
			return err
		}
		params := gen.CreateInvoiceParams{MerchantID: mid.UUID(), ID: id, CustomerID: in.CustomerID, Origin: string(in.Origin),
			Currency: quote.Currency, Total: quote.Total, Number: number, IdempotencyKey: key, RequestDigest: in.RequestDigest, Now: now, CollectionMethod: string(method)}
		if err := q.CreateInvoice(ctx, params); err != nil {
			return err
		}
		for i, l := range quote.Lines {
			credit, err := json.Marshal(l.Credit)
			if err != nil {
				return err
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
				return err
			}
			interval, err := LineInt32(l.Price.RecurringCycleHours())
			if err != nil {
				return err
			}
			months, err := LineInt32(l.Price.BillingIntervalMonths)
			if err != nil {
				return err
			}
			access, err := LineInt32(l.Price.AccessDurationHours)
			if err != nil {
				return err
			}
			if err := q.CreateInvoiceLine(ctx, gen.CreateInvoiceLineParams{MerchantID: mid.UUID(), ID: uuidutil.NewV7(), InvoiceID: id, CustomerID: in.CustomerID,
				Position: int32(i), PriceID: l.Price.ID, ProductID: l.Product.ID, Description: l.Product.DisplayName, Quantity: quantity,
				UnitAmount: l.UnitAmount, Amount: l.Amount, DiscountAmount: l.DiscountAmount, Ownership: string(l.Ownership), ClaimKey: claim,
				BillingIntervalHours: interval, BillingIntervalMonths: months, AccessDurationHours: access, ProviderAccessDefault: l.Price.ProviderAccessDefault,
				CreditGrant: credit, Now: now}); err != nil {
				return err
			}
		}
		if in.Attach != nil {
			if unit {
				return apperr.Invalidf("an invoice in a merchant's unit is paid from the customer's balance as it is created: it has no pay URL").WithParam("pay_url")
			}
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
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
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

// GetForCustomer reads customer's own invoice; another's does not exist.
func (s *Service) GetForCustomer(ctx context.Context, customerID, id uuid.UUID) (*Invoice, error) {
	invoice, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if invoice.CustomerID != customerID {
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
	q := s.DB.Gen(ctx)
	rows, err := q.ListInvoicesPage(ctx, gen.ListInvoicesPageParams{MerchantID: mid.UUID(), CustomerID: filter.CustomerID, PriceID: filter.PriceID, Status: filter.Status,
		Origin: filter.Origin, SubscriptionID: filter.SubscriptionID, OverdueAt: filter.OverdueAt,
		AfterCreatedAt: at, AfterID: after, RowLimit: pagination.Fetch(limit)})
	if err != nil {
		return billing.ListPage[*Invoice]{}, err
	}
	cut := pagination.Cut(rows, limit, func(r gen.BillingInvoice) any { return pagination.TimeID{At: r.CreatedAt, ID: r.ID} })
	items, err := s.attachLines(ctx, q, mid.UUID(), cut.Items)
	if err != nil {
		return billing.ListPage[*Invoice]{}, err
	}
	return billing.ListPage[*Invoice]{Items: items, HasMore: cut.HasMore, Next: cut.Next}, nil
}

// ListByIDs reads the merchant's named invoices, newest first; unknown ones
// are absent.
func (s *Service) ListByIDs(ctx context.Context, ids []uuid.UUID) ([]*Invoice, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	q := s.DB.Gen(ctx)
	rows, err := q.ListInvoicesByIDs(ctx, gen.ListInvoicesByIDsParams{MerchantID: mid.UUID(), Ids: ids})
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
		out[i] = &Invoice{BillingInvoice: r, Lines: byInvoice[r.ID], PriceReferences: refs, Reg: reg}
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
		invoice, err := s.load(ctx, q, mid.UUID(), id, true)
		if err != nil {
			return err
		}
		if invoice.Origin != string(billing.InvoiceOriginMerchant) || invoice.CollectionOwner != string(billing.InvoiceCollectionEngine) ||
			invoice.Status != string(billing.InvoiceOpen) || invoice.PaymentStatus == string(billing.PaymentIntentProcessing) {
			return ErrNotVoidable
		}
		now := s.now()
		if n, err := q.VoidInvoice(ctx, gen.VoidInvoiceParams{MerchantID: invoice.MerchantID, ID: invoice.ID, Now: now}); err != nil || n != 1 {
			return errors.Join(err, ErrNotVoidable)
		}
		if err := discounts.ReleaseForInvoice(ctx, q, invoice.MerchantID, invoice.ID, discounts.ReleaseInvoiceVoided, now); err != nil {
			return err
		}
		if invoice.AwaitsCustomer() {
			awaiting = invoice.CollectionID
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
