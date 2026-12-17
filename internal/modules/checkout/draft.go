package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/shipping"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// A draft is the customer's cart: one per customer of a merchant, lines the
// quote engine prices on every read. Every change goes through changeDraft
// under the draft's row lock; starting to pay freezes it (Create).

var ErrNotDraft = apperr.New(http.StatusConflict, billing.CodeCheckoutSessionNotDraft, "The checkout session is no longer a draft.")

// FreezeFailpointKind marks a draft's freeze: BeforeLock fires after its key
// lookup, BeforeComplete once it is written, before it commits.
const FreezeFailpointKind = "checkout_freeze"

// draftLine is one stored line of a draft: Amount, a chosen amount, in
// native units of its price's currency.
type draftLine struct {
	PriceID  uuid.UUID `json:"price_id"`
	Quantity *int      `json:"quantity,omitempty"`
	Amount   *int64    `json:"amount,omitempty,string"`
}

// draftParams are a draft's stored lines as a request names them, a chosen
// amount in its price's currency's major units.
func draftParams(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, raw []byte) ([]billing.LineParams, error) {
	var lines []draftLine
	if err := json.Unmarshal(raw, &lines); err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(lines))
	for _, l := range lines {
		ids = append(ids, l.PriceID)
	}
	refs, err := db.PriceReferences(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	currencies := map[uuid.UUID]string{}
	if slices.ContainsFunc(lines, func(l draftLine) bool { return l.Amount != nil }) {
		rows, err := q.ListPricesWithProductByIDs(ctx, gen.ListPricesWithProductByIDsParams{MerchantID: merchantID, Ids: ids})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			currencies[row.BillingPrice.ID] = models.DerefStr(row.BillingPrice.Currency)
		}
	}
	out := make([]billing.LineParams, 0, len(lines))
	for _, l := range lines {
		amount, err := moneyutil.FormatMoneyPtr(l.Amount, currencies[l.PriceID])
		if err != nil {
			return nil, fmt.Errorf("draft line %s: %w", refs[l.PriceID], err)
		}
		out = append(out, billing.LineParams{PriceID: refs[l.PriceID], Quantity: l.Quantity, Amount: amount})
	}
	return out, nil
}

// draftLapsed is a draft past its retention that the cleanup has not deleted yet:
// it reads as gone.
func draftLapsed(row gen.BillingCheckoutSession, now time.Time) bool {
	return row.Status == string(billing.CheckoutSessionDraft) && !row.ExpiresAt.After(now)
}

// Draft reads the customer's draft.
func (s *Service) Draft(ctx context.Context, customer uuid.UUID) (*Session, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	q := s.deps.db.Gen(ctx)
	row, err := q.GetCheckoutDraft(ctx, gen.GetCheckoutDraftParams{MerchantID: mid.UUID(), CustomerID: customer})
	if db.IsNotFound(err) || err == nil && draftLapsed(row, s.now()) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.session(ctx, q, row)
}

// SetDraftLine puts price in the customer's draft, starting one when they
// have none: quantity 0 removes its line, and a price of a product already in
// the draft takes that line's place. It returns the draft's id.
func (s *Service) SetDraftLine(ctx context.Context, customer, price uuid.UUID, quantity *int, amount *catalog.Decimal) (uuid.UUID, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	remove := quantity != nil && *quantity == 0
	switch {
	case quantity != nil && *quantity < 0:
		return uuid.Nil, apperr.Invalidf("quantity is 0 (remove the line) or more").WithParam("quantity")
	case remove && amount != nil:
		return uuid.Nil, apperr.Invalidf("quantity 0 removes the line; send no amount").WithParam("amount")
	}
	var id uuid.UUID
	err = s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.deps.db.NewWithPgxTx(tx).Gen(ctx)
		var err error
		id, err = s.changeDraft(ctx, q, mid.UUID(), customer, !remove, func(lines []draftLine) ([]draftLine, error) {
			if remove {
				return slices.DeleteFunc(lines, func(l draftLine) bool { return l.PriceID == price }), nil
			}
			ids := []uuid.UUID{price}
			for _, l := range lines {
				ids = append(ids, l.PriceID)
			}
			rows, err := q.ListPricesWithProductByIDs(ctx, gen.ListPricesWithProductByIDsParams{MerchantID: mid.UUID(), Ids: ids})
			if err != nil {
				return nil, err
			}
			productOf := map[uuid.UUID]uuid.UUID{}
			var priceCurrency string
			for _, row := range rows {
				productOf[row.BillingPrice.ID] = row.BillingProduct.ID
				if row.BillingPrice.ID == price {
					priceCurrency = models.DerefStr(row.BillingPrice.Currency)
				}
			}
			product, ok := productOf[price]
			if !ok {
				return nil, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "price not found")
			}
			line := draftLine{PriceID: price, Quantity: quantity}
			if amount != nil {
				native, err := moneyutil.ParseMoney(priceCurrency, *amount)
				if err != nil {
					return nil, apperr.Invalidf("amount: %v", err).WithParam("amount")
				}
				line.Amount = &native
			}
			at := slices.IndexFunc(lines, func(l draftLine) bool { return l.PriceID == price || productOf[l.PriceID] == product })
			if at < 0 {
				if len(lines) >= billing.MaxLines {
					return nil, apperr.Invalidf("a draft has at most %d lines", billing.MaxLines).WithParam("price_id")
				}
				return append(lines, line), nil
			}
			lines[at] = line
			kept := lines[:0]
			for i, l := range lines {
				if i == at || l.PriceID != price && productOf[l.PriceID] != product {
					kept = append(kept, l)
				}
			}
			return kept, nil
		})
		return err
	})
	return id, err
}

// DeleteDraft deletes the customer's draft, if they have one.
func (s *Service) DeleteDraft(ctx context.Context, customer uuid.UUID) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return s.deps.db.Gen(ctx).DeleteCheckoutDraft(ctx, gen.DeleteCheckoutDraftParams{MerchantID: mid.UUID(), CustomerID: customer})
}

// SetDraftDiscount applies or clears a promo code on the customer's draft.
// Applying validates the code against the draft's current lines without
// reserving a redemption.
func (s *Service) SetDraftDiscount(ctx context.Context, customer uuid.UUID, rawCode string) (uuid.UUID, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	normalized, err := discounts.ValidateDraftCode(rawCode)
	if err != nil {
		return uuid.Nil, err
	}
	var id uuid.UUID
	err = s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.deps.db.NewWithPgxTx(tx).Gen(ctx)
		now := s.now()
		row, err := q.LockCheckoutDraft(ctx, gen.LockCheckoutDraftParams{MerchantID: mid.UUID(), CustomerID: customer})
		if db.IsNotFound(err) || err == nil && draftLapsed(row, now) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		var codePtr *string
		if normalized != "" {
			lines, err := draftParams(ctx, q, mid.UUID(), row.DraftLines)
			if err != nil {
				return err
			}
			if len(lines) == 0 {
				return apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Add at least one item to your draft before applying a discount code.").WithParam("discount_code")
			}
			quote, err := s.deps.invoices.Quote(ctx, q, mid.UUID(), customer, lines, now)
			if err != nil {
				return err
			}
			if i := quote.Refused(); i >= 0 || quote.Currency == "" {
				return apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Discount cannot be applied while a draft line is unavailable.").WithParam("discount_code")
			}
			applied, err := discounts.ValidateAndPrice(ctx, q, mid.UUID(), customer, normalized, quote.Currency, invoices.DiscountCandidates(quote), now, false)
			if err != nil {
				return err
			}
			c := applied.Code.Code
			codePtr = &c
		}
		id = row.ID
		return q.SetCheckoutDraftDiscountCode(ctx, gen.SetCheckoutDraftDiscountCodeParams{
			MerchantID:        mid.UUID(),
			ID:                row.ID,
			DraftDiscountCode: codePtr,
			ExpiresAt:         now.Add(retention.CheckoutDrafts),
			Now:               now,
		})
	})
	return id, err
}

// SetDraftTaxAddress sets or clears (when addr == nil) the tax address on the
// customer's checkout draft.
func (s *Service) SetDraftTaxAddress(ctx context.Context, customer uuid.UUID, addr *billing.TaxAddress) (uuid.UUID, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	var raw []byte
	if addr != nil {
		norm, err := tax.NormalizeAddress(addr, "tax_address")
		if err != nil {
			return uuid.Nil, err
		}
		raw, err = tax.MarshalOptionalJSON(norm)
		if err != nil {
			return uuid.Nil, err
		}
	}
	var id uuid.UUID
	err = s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.deps.db.NewWithPgxTx(tx).Gen(ctx)
		now := s.now()
		row, err := q.LockCheckoutDraft(ctx, gen.LockCheckoutDraftParams{MerchantID: mid.UUID(), CustomerID: customer})
		if db.IsNotFound(err) || err == nil && draftLapsed(row, now) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		id = row.ID
		return q.SetCheckoutDraftTaxAddress(ctx, gen.SetCheckoutDraftTaxAddressParams{
			MerchantID: mid.UUID(),
			ID:         row.ID,
			TaxAddress: raw,
			ExpiresAt:  now.Add(retention.CheckoutDrafts),
			Now:        now,
		})
	})
	return id, err
}

// changeDraft is the one way a draft changes: under its row lock, in q's
// transaction, edit turns its lines into the new ones, and the draft keeps
// retention.CheckoutDrafts from now. start makes a draft when the customer
// has none (else ErrNotFound); a lapsed draft is replaced by a new one.
func (s *Service) changeDraft(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, start bool, edit func([]draftLine) ([]draftLine, error)) (uuid.UUID, error) {
	now := s.now()
	expires := now.Add(retention.CheckoutDrafts)
	lock := func() (gen.BillingCheckoutSession, error) {
		if !start {
			row, err := q.LockCheckoutDraft(ctx, gen.LockCheckoutDraftParams{MerchantID: merchantID, CustomerID: customer})
			if db.IsNotFound(err) {
				return row, ErrNotFound
			}
			return row, err
		}
		if err := db.EnsureCustomerRowQ(ctx, q, merchantID, customer); err != nil {
			return gen.BillingCheckoutSession{}, err
		}
		return q.LockOrCreateCheckoutDraft(ctx, gen.LockOrCreateCheckoutDraftParams{MerchantID: merchantID, CustomerID: customer, ExpiresAt: expires, Now: now})
	}
	row, err := lock()
	if err != nil {
		return uuid.Nil, err
	}
	if draftLapsed(row, now) {
		if err := q.DeleteCheckoutDraft(ctx, gen.DeleteCheckoutDraftParams{MerchantID: merchantID, CustomerID: customer}); err != nil {
			return uuid.Nil, err
		}
		if !start {
			return uuid.Nil, ErrNotFound
		}
		if row, err = lock(); err != nil {
			return uuid.Nil, err
		}
	}
	var lines []draftLine
	if err := json.Unmarshal(row.DraftLines, &lines); err != nil {
		return uuid.Nil, err
	}
	next, err := edit(lines)
	if err != nil {
		return uuid.Nil, err
	}
	if next == nil {
		next = []draftLine{}
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return uuid.Nil, err
	}
	if err := q.SetCheckoutDraftLines(ctx, gen.SetCheckoutDraftLinesParams{MerchantID: merchantID, ID: row.ID, DraftLines: raw, ExpiresAt: expires, Now: now}); err != nil {
		return uuid.Nil, err
	}
	if row.DraftDiscountCode != nil && *row.DraftDiscountCode != "" {
		clearDiscount := len(next) == 0
		if !clearDiscount {
			params, perr := draftParams(ctx, q, merchantID, raw)
			if perr != nil {
				return uuid.Nil, perr
			}
			quote, qerr := s.deps.invoices.Quote(ctx, q, merchantID, customer, params, now)
			var ae *apperr.Error
			switch {
			case errors.As(qerr, &ae):
				clearDiscount = true
			case qerr != nil:
				return uuid.Nil, qerr
			case quote.Refused() >= 0 || quote.Currency == "":
				clearDiscount = true
			default:
				if _, derr := discounts.ValidateAndPrice(ctx, q, merchantID, customer, *row.DraftDiscountCode, quote.Currency, invoices.DiscountCandidates(quote), now, false); errors.As(derr, &ae) {
					clearDiscount = true
				} else if derr != nil {
					return uuid.Nil, derr
				}
			}
		}
		if clearDiscount {
			if err := q.SetCheckoutDraftDiscountCode(ctx, gen.SetCheckoutDraftDiscountCodeParams{
				MerchantID: merchantID, ID: row.ID, DraftDiscountCode: nil, ExpiresAt: expires, Now: now,
			}); err != nil {
				return uuid.Nil, err
			}
		}
	}
	return row.ID, nil
}

type draftSnapshot struct {
	lines           []billing.LineParams
	discountCode    string
	taxAddress      *billing.TaxAddress
	shippingAddress *billing.ShippingAddress
	billingAddress  *billing.ShippingAddress
	shippingOption  *shipping.StoredSnapshot
}

// lockDraft takes the row lock of the draft in names, to freeze it at the
// revision its customer saw, and reads its lines, optional draft discount
// code, optional draft tax address, and optional shipping/billing details.
// A draft frozen meanwhile by this request's key is a retry racing it:
// errRaced reads it by the key.
func lockDraft(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, in CreateInput, now time.Time) (draftSnapshot, error) {
	row, err := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: merchantID, ID: in.Draft})
	switch {
	case db.IsNotFound(err) || err == nil && (sessionCustomerUUID(row) != in.CustomerID || draftLapsed(row, now)):
		return draftSnapshot{}, ErrNotFound
	case err != nil:
		return draftSnapshot{}, err
	case row.Status != string(billing.CheckoutSessionDraft) && in.Key != "" && row.IdempotencyKey != nil && *row.IdempotencyKey == in.Key:
		return draftSnapshot{}, errRaced
	case row.Status != string(billing.CheckoutSessionDraft):
		return draftSnapshot{}, ErrNotDraft
	case row.Revision != in.DraftRevision:
		return draftSnapshot{}, apperr.New(http.StatusConflict, billing.CodeRevisionMismatch,
			fmt.Sprintf("the draft is at revision %d, not %d: it changed since it was read", row.Revision, in.DraftRevision)).
			WithMetadata(map[string]any{"revision": row.Revision})
	}
	lines, err := draftParams(ctx, q, merchantID, row.DraftLines)
	if err == nil && len(lines) == 0 {
		err = apperr.Invalidf("the draft has no lines").WithParam("draft_id")
	}
	return draftSnapshot{
		lines:           lines,
		discountCode:    models.DerefStr(row.DraftDiscountCode),
		taxAddress:      tax.ParseStoredAddress(row.TaxAddress),
		shippingAddress: shipping.ParseStoredAddress(row.ShippingAddress),
		billingAddress:  shipping.ParseStoredAddress(row.BillingAddress),
		shippingOption:  shipping.ParseStoredSnapshot(row.ShippingOption),
	}, err
}

// keyTaken is a unique violation of the session's idempotency key.
func keyTaken(err error) bool {
	constraint, ok := db.UniqueViolation(err)
	return ok && constraint == "checkout_sessions_idempotency_key"
}

// freezeParams are a new session's terms written onto the draft id.
func freezeParams(id uuid.UUID, p gen.CreateCheckoutSessionParams) gen.FreezeCheckoutDraftParams {
	return gen.FreezeCheckoutDraftParams{
		MerchantID: p.MerchantID, ID: id, Currency: p.Currency,
		Subtotal: p.Subtotal, DiscountAmount: p.DiscountAmount,
		CollectShipping: p.CollectShipping, ShippingAddress: p.ShippingAddress, BillingAddress: p.BillingAddress,
		ShippingOptions: p.ShippingOptions, ShippingOption: p.ShippingOption,
		ShippingAmount: p.ShippingAmount, ShippingProvider: p.ShippingProvider,
		ShippingQuoteID: p.ShippingQuoteID, ShippingQuoteExpiresAt: p.ShippingQuoteExpiresAt,
		TaxAmount: p.TaxAmount, TaxInclusiveAmount: p.TaxInclusiveAmount,
		TaxProvider: p.TaxProvider, TaxProviderKey: p.TaxProviderKey, TaxBehavior: p.TaxBehavior, TaxValuation: p.TaxValuation,
		TaxCalculationID: p.TaxCalculationID,
		TaxAddress:       p.TaxAddress, TaxExempt: p.TaxExempt, CustomerTaxID: p.CustomerTaxID,
		Total:      p.Total,
		DiscountID: p.DiscountID, DiscountCodeID: p.DiscountCodeID,
		IdempotencyKey: p.IdempotencyKey, RequestDigest: p.RequestDigest, ExpiresAt: p.ExpiresAt, Now: p.Now,
		CustomerType: p.CustomerType, PurchaseNumber: p.PurchaseNumber, IpCountry: p.IpCountry, Language: p.Language, Brand: p.Brand,
		AttributionSource: p.AttributionSource, AttributionMedium: p.AttributionMedium, AttributionCampaign: p.AttributionCampaign,
		AttributionTerm: p.AttributionTerm, AttributionContent: p.AttributionContent, AttributionReferrer: p.AttributionReferrer,
		AttributionAffiliate: p.AttributionAffiliate,
	}
}
