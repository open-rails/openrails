// Package checkout owns purchases before their invoice is issued: the
// customer's draft, then its frozen terms.
package checkout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/shipping"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const lifetime = 24 * time.Hour

var (
	ErrNotFound     = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Checkout session not found.")
	ErrNotExpirable = apperr.New(http.StatusConflict, billing.CodeCheckoutSessionNotExpirable, "The checkout session cannot be expired.")
	ErrNotPayable   = apperr.New(http.StatusConflict, billing.CodeCheckoutSessionNotPayable, "The checkout session takes no payment.")
)

// Service edits, freezes and reads purchases before they have an invoice.
type Service struct {
	deps    *checkoutDeps
	abandon func(context.Context, uuid.UUID) error
}

// CreateInput is a prepared purchase: Lines, or the customer's Draft to
// freeze. Keys and digests are bound at the request's authority seam.
type CreateInput struct {
	CustomerID         uuid.UUID
	Origin             billing.CheckoutSessionOrigin
	Lines              []billing.LineParams
	Draft              uuid.UUID
	DraftRevision      int64
	DiscountCode       string
	TaxAddress         *billing.TaxAddress
	CollectShipping    bool
	ShippingAddress    *billing.ShippingAddress
	ShippingAddressID  uuid.UUID
	BillingAddress     *billing.ShippingAddress
	ShippingOptionID   string
	ShippingOptionCode string
	ExpectedTotal      *catalog.Decimal
	CheckPayment       func(context.Context, *invoices.Quote) error
	Key                string
	Digest             []byte
	LinesDigest        []byte
	Facts              invoices.RequestFacts
	Attach             func(context.Context, *gen.Queries, gen.BillingCheckoutSession, bool, time.Time) error
}

// Session holds frozen checkout lines with their stored parent, or a draft's
// lines (DraftLines), which are priced on every read.
type Session struct {
	gen.BillingCheckoutSession
	Lines            []gen.BillingCheckoutSessionLine
	TaxLines         []gen.BillingCheckoutSessionTaxLine
	DraftLines       []billing.LineParams
	DiscountSnapshot *models.DiscountSnapshot
	priceReferences  map[uuid.UUID]billing.PriceID
	Reg              currency.Registry
}

// IsDraft is a session its customer still edits.
func (s *Session) IsDraft() bool { return s.Status == string(billing.CheckoutSessionDraft) }

// sessionAmountDue returns what remains payable on a checkout session row after
// applied prepaid fiat credit (never negative).
func sessionAmountDue(row gen.BillingCheckoutSession) int64 {
	return max(models.DerefInt64(row.Total)-row.CreditedAmount, 0)
}

// AmountDue returns what remains payable on the session after applied prepaid
// fiat credit (never negative).
func (s *Session) AmountDue() int64 {
	return sessionAmountDue(s.BillingCheckoutSession)
}

// Preview prices the same lines as Create, applying an optional promo code
// (without reserving a redemption), shipping, and tax calculation
// (Discounts -> Shipping -> Tax).
func (s *Service) Preview(ctx context.Context, customer uuid.UUID, lines []billing.LineParams, discountCode string, taxAddress *billing.TaxAddress, shipOpts invoices.QuoteShippingOptions) (*invoices.Quote, error) {
	return s.previewWithOptions(ctx, customer, lines, discountCode, taxAddress, shipOpts, invoices.QuoteTaxOptions{})
}

// PreviewDraft prices a customer's draft cart while tolerating a missing tax
// or shipping address so cart CRUD succeeds before addresses are entered.
func (s *Service) PreviewDraft(ctx context.Context, customer uuid.UUID, lines []billing.LineParams, discountCode string, taxAddress *billing.TaxAddress, shipOpts invoices.QuoteShippingOptions) (*invoices.Quote, error) {
	shipOpts.AllowMissingAddress = true
	shipOpts.AllowMissingSelection = true
	return s.previewWithOptions(ctx, customer, lines, discountCode, taxAddress, shipOpts, invoices.QuoteTaxOptions{AllowMissingAddress: true})
}

func (s *Service) previewWithOptions(ctx context.Context, customer uuid.UUID, lines []billing.LineParams, discountCode string, taxAddress *billing.TaxAddress, shipOpts invoices.QuoteShippingOptions, taxOpts invoices.QuoteTaxOptions) (*invoices.Quote, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	q := s.deps.db.Gen(ctx)
	quote, err := s.deps.invoices.Quote(ctx, q, mid.UUID(), customer, lines, now)
	if err != nil {
		return nil, err
	}
	if quote.Refused() < 0 && quote.Currency != "" {
		var (
			applied *discounts.Applied
			derr    error
		)
		if discountCode != "" {
			applied, derr = discounts.ValidateAndPrice(ctx, q, mid.UUID(), customer, discountCode, quote.Currency, discountCandidates(quote), now, false)
		} else if customer != uuid.Nil {
			applied, derr = discounts.SelectCustomerDiscount(ctx, q, mid.UUID(), customer, quote.Currency, discountCandidates(quote), now, false)
		}
		if derr != nil {
			return nil, derr
		}
		quote.ApplyDiscount(applied)
	}
	if shipOpts.Now.IsZero() {
		shipOpts.Now = now
	}
	if err := invoices.CalculateQuoteShipping(ctx, s.deps.db, q, mid.UUID(), customer, quote, shipOpts); err != nil {
		return nil, err
	}
	if err := invoices.CalculateQuoteTaxWithOptions(ctx, s.deps.db, q, mid.UUID(), customer, quote, taxAddress, taxOpts); err != nil {
		return nil, err
	}
	if customer != uuid.Nil && quote.Refused() < 0 && quote.Total > 0 && !quote.BuysCredit() {
		credited, err := previewFiatCredit(ctx, q, mid.UUID(), customer, quote.Currency, quote.Total, now)
		if err != nil {
			return nil, err
		}
		quote.CreditedAmount = credited
	}
	return quote, nil
}

func discountCandidates(quote *invoices.Quote) []discounts.PriceCandidate {
	out := make([]discounts.PriceCandidate, len(quote.Lines))
	for i, l := range quote.Lines {
		if l.Price == nil || l.Product == nil {
			continue
		}
		out[i] = discounts.PriceCandidate{
			ProductID:     l.Product.ID,
			PriceID:       l.Price.ID,
			Amount:        l.Amount,
			Recurring:     l.Price.IsRecurring(),
			ProviderOwned: l.Price.ProviderOwned,
			Credit:        l.Credit != nil,
			Shippable:     l.Product.ShippingProfile != nil && strings.TrimSpace(*l.Product.ShippingProfile) != "",
		}
	}
	return out
}

// errRaced is a concurrent create of the same key or open lines: the create
// runs again and answers that one.
var errRaced = errors.New("checkout: a concurrent create committed first")

// Create prices and freezes a purchase, a new one or the customer's draft
// under its row lock. It refuses only lines the customer already owns; paying
// checks again under the customer lock. A purchase with nothing to pay, or in
// a merchant's unit, is paid as it is created, under that lock. Retries
// return the original checkout.
func (s *Service) Create(ctx context.Context, in CreateInput) (*Session, bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	if (in.Key == "") != (len(in.Digest) == 0) {
		return nil, false, apperr.Invalidf("a checkout requires a digest for its idempotency key")
	}
	if in.CustomerID == uuid.Nil {
		if in.Origin != billing.CheckoutSessionOriginMerchant || in.Draft != uuid.Nil {
			return nil, false, apperr.Invalidf("a customer_id is required for this checkout").WithParam("customer_id")
		}
		if in.ShippingAddressID != uuid.Nil {
			return nil, false, apperr.Invalidf("shipping_address_id requires customer_id").WithParam("shipping_address_id")
		}
		if in.DiscountCode != "" {
			return nil, false, apperr.Invalidf("discount_code requires customer_id on checkout session creation").WithParam("discount_code")
		}
	}
	var id uuid.UUID
	var found bool
	var totalChanged bool
	var expiredAttempt *uuid.UUID
	for attempt := range 2 {
		attemptCtx := ctx
		shipPre, taxPre, perr := s.precomputeExternalPricing(ctx, mid.UUID(), in)
		if perr != nil {
			return nil, false, perr
		}
		if shipPre != nil {
			attemptCtx = shipping.WithPrecomputed(attemptCtx, shipPre)
		}
		if taxPre != nil {
			attemptCtx = tax.WithPrecomputed(attemptCtx, taxPre)
		}
		id, found, totalChanged, expiredAttempt, err = s.create(attemptCtx, mid.UUID(), in)
		if errors.Is(err, errRaced) || errors.Is(err, discounts.ErrCustomerDiscountRaced) || errors.Is(err, tax.ErrExternalRecalcNeeded) || errors.Is(err, shipping.ErrExternalRecalcNeeded) {
			if attempt == 1 && (errors.Is(err, tax.ErrExternalRecalcNeeded) || errors.Is(err, shipping.ErrExternalRecalcNeeded) || errors.Is(err, discounts.ErrCustomerDiscountRaced)) {
				return nil, false, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "Checkout pricing inputs changed concurrently; retry the request.")
			}
			continue
		}
		break
	}
	if err != nil {
		return nil, false, err
	}
	s.abandonAttempt(ctx, expiredAttempt)
	session, err := s.Get(ctx, billing.CheckoutSessionID(id), in.CustomerID)
	if err == nil && totalChanged {
		err = invoices.ErrTotalChanged
	}
	return session, found, err
}

// precomputeExternalPricing evaluates external ShippingCalculator.Quote and
// external TaxCalculator.Calculate outside any Postgres transaction so write
// transactions never hold row locks or DB connections across network I/O.
// Runs in strict Discounts -> Shipping -> Tax order.
func (s *Service) precomputeExternalPricing(ctx context.Context, merchantID uuid.UUID, in CreateInput) (*shipping.Precomputed, *tax.Precomputed, error) {
	q := s.deps.db.Gen(ctx)
	if in.Key != "" {
		if _, err := q.GetCheckoutSessionByKey(ctx, gen.GetCheckoutSessionByKeyParams{MerchantID: merchantID, IdempotencyKey: in.Key}); err == nil {
			return nil, nil, nil
		} else if !db.IsNotFound(err) {
			return nil, nil, err
		}
	}
	now := s.now()
	if len(in.LinesDigest) > 0 && in.CustomerID != uuid.Nil {
		if prior, err := q.GetOpenCheckoutSessionByLines(ctx, gen.GetOpenCheckoutSessionByLinesParams{
			MerchantID: merchantID, CustomerID: in.CustomerID, LinesDigest: in.LinesDigest,
		}); err == nil && (prior.ExpiresAt.After(now) || prior.PaymentStatus == string(billing.PaymentIntentProcessing)) {
			return nil, nil, nil
		} else if err != nil && !db.IsNotFound(err) {
			return nil, nil, err
		}
	}
	lines := in.Lines
	discountCode := in.DiscountCode
	taxAddr := in.TaxAddress
	shipAddr := in.ShippingAddress
	shipOptID := in.ShippingOptionID
	shipOptCode := in.ShippingOptionCode
	if in.Draft != uuid.Nil {
		draft, err := s.Get(ctx, billing.CheckoutSessionID(in.Draft), in.CustomerID)
		if err != nil {
			return nil, nil, nil
		}
		if !draft.IsDraft() {
			return nil, nil, nil
		}
		lines = draft.DraftLines
		if discountCode == "" {
			discountCode = models.DerefStr(draft.DraftDiscountCode)
		}
		if taxAddr == nil {
			taxAddr = tax.ParseStoredAddress(draft.TaxAddress)
		}
		if shipAddr == nil && in.ShippingAddressID == uuid.Nil {
			shipAddr = shipping.ParseStoredAddress(draft.ShippingAddress)
		}
		if shipOptID == "" && shipOptCode == "" {
			if snap := shipping.ParseStoredSnapshot(draft.ShippingOption); snap != nil {
				shipOptID = snap.OptionID
				shipOptCode = snap.Code
			}
		}
	}
	if len(lines) == 0 {
		return nil, nil, nil
	}
	quote, err := s.deps.invoices.Quote(ctx, q, merchantID, in.CustomerID, lines, now)
	if err != nil || quote.Refused() >= 0 || quote.Currency == "" {
		return nil, nil, nil
	}
	if discountCode != "" {
		applied, err := discounts.ValidateAndPrice(ctx, q, merchantID, in.CustomerID, discountCode, quote.Currency, discountCandidates(quote), now, false)
		if err != nil {
			return nil, nil, nil
		}
		quote.ApplyDiscount(applied)
	} else if in.CustomerID != uuid.Nil {
		applied, err := discounts.SelectCustomerDiscount(ctx, q, merchantID, in.CustomerID, quote.Currency, discountCandidates(quote), now, false)
		if err != nil {
			return nil, nil, err
		}
		quote.ApplyDiscount(applied)
	}
	allowMissing := in.CheckPayment == nil
	shipOpts := invoices.QuoteShippingOptions{
		CollectShipping:       in.CollectShipping,
		ShippingAddress:       shipAddr,
		ShippingAddressID:     in.ShippingAddressID,
		BillingAddress:        in.BillingAddress,
		SelectedOptionID:      shipOptID,
		SelectedCode:          shipOptCode,
		AllowMissingAddress:   allowMissing,
		AllowMissingSelection: allowMissing,
		Now:                   now,
	}
	shipPre, err := invoices.PrecomputeQuoteExternalShipping(ctx, s.deps.db, merchantID, in.CustomerID, quote, shipOpts)
	if err != nil {
		return nil, nil, err
	}
	if shipPre != nil {
		// Apply precomputed shipping onto quote (with selection) so external tax
		// sees exact shipping_amount and shipping_address.
		ctxWithShip := shipping.WithPrecomputed(ctx, shipPre)
		if err := invoices.CalculateQuoteShipping(ctxWithShip, s.deps.db, q, merchantID, in.CustomerID, quote, shipOpts); err != nil {
			return nil, nil, err
		}
	} else {
		// Still run manual/address-only shipping read so quote.ShippingAmount &
		// quote.ShippingAddress are populated before external tax precomputation.
		if err := invoices.CalculateQuoteShipping(ctx, s.deps.db, q, merchantID, in.CustomerID, quote, shipOpts); err != nil {
			return nil, nil, err
		}
	}
	taxPre, err := invoices.PrecomputeQuoteExternalTax(ctx, s.deps.db, merchantID, in.CustomerID, quote, taxAddr)
	if err != nil {
		return nil, nil, err
	}
	return shipPre, taxPre, nil
}

func (s *Service) create(ctx context.Context, merchantID uuid.UUID, in CreateInput) (id uuid.UUID, found, totalChanged bool, expiredAttempt *uuid.UUID, err error) {
	err = s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := s.deps.db.NewWithPgxTx(tx)
		q := txDB.Gen(ctx)
		if in.CustomerID != uuid.Nil {
			if err := db.EnsureCustomerRowQ(ctx, q, merchantID, in.CustomerID); err != nil {
				return err
			}
		}
		now := s.now()
		attach := func(row gen.BillingCheckoutSession, replay bool) error {
			if in.Attach != nil {
				return in.Attach(ctx, q, row, replay, now)
			}
			return nil
		}
		if in.Key != "" {
			row, err := q.GetCheckoutSessionByKey(ctx, gen.GetCheckoutSessionByKeyParams{MerchantID: merchantID, IdempotencyKey: in.Key})
			switch {
			case err == nil && (sessionCustomerUUID(row) != in.CustomerID || row.Origin != string(in.Origin) || !bytes.Equal(row.RequestDigest, in.Digest)):
				return billing.ErrIdempotencyKeyReused
			case err == nil:
				id, found = row.ID, true
				return attach(row, true)
			case !db.IsNotFound(err):
				return err
			}
		}
		var lapsed *gen.BillingCheckoutSession
		if len(in.LinesDigest) > 0 && in.CustomerID != uuid.Nil {
			prior, err := q.GetOpenCheckoutSessionByLines(ctx, gen.GetOpenCheckoutSessionByLinesParams{
				MerchantID: merchantID, CustomerID: in.CustomerID, LinesDigest: in.LinesDigest,
			})
			switch {
			case err == nil && (prior.ExpiresAt.After(now) || prior.PaymentStatus == string(billing.PaymentIntentProcessing)):
				if in.ExpectedTotal != nil {
					cur := models.DerefStr(prior.Currency)
					var reg currency.Registry
					if currency.IsUnitCode(cur) {
						if reg, err = merchantconfig.StoredRegistry(ctx, q, merchantID); err != nil {
							return err
						}
					}
					want, perr := moneyutil.ParseWire(reg, cur, *in.ExpectedTotal)
					if perr != nil {
						return apperr.Invalidf("expected_total: %v", perr).WithParam("expected_total")
					}
					if want != sessionAmountDue(prior) {
						return invoices.ErrTotalChanged
					}
				}
				id, found = prior.ID, true
				return attach(prior, true)
			case err == nil:
				lapsed = &prior
			case !db.IsNotFound(err):
				return err
			}
		}
		lines := in.Lines
		discountCode := in.DiscountCode
		taxAddr := in.TaxAddress
		shipAddr := in.ShippingAddress
		billingAddr := in.BillingAddress
		shipOptID := in.ShippingOptionID
		shipOptCode := in.ShippingOptionCode
		if in.Draft != uuid.Nil {
			if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.BeforeLock, Kind: FreezeFailpointKind, Operation: in.Draft}); err != nil {
				return err
			}
			ds, err := lockDraft(ctx, q, merchantID, in, now)
			if err != nil {
				return err
			}
			lines = ds.lines
			if discountCode == "" {
				discountCode = ds.discountCode
			}
			if taxAddr == nil {
				taxAddr = ds.taxAddress
			}
			if shipAddr == nil && in.ShippingAddressID == uuid.Nil {
				shipAddr = ds.shippingAddress
			}
			if billingAddr == nil {
				billingAddr = ds.billingAddress
			}
			if shipOptID == "" && shipOptCode == "" && ds.shippingOption != nil {
				shipOptID = ds.shippingOption.OptionID
				shipOptCode = ds.shippingOption.Code
			}
		}
		quote, err := s.deps.invoices.Quote(ctx, q, merchantID, in.CustomerID, lines, now)
		if err != nil {
			return err
		}
		if i := quote.Refused(); i >= 0 {
			return &invoices.LineError{Index: i, Refusal: *quote.Lines[i].Refusal}
		}
		customerLocked := false
		needCustomerDiscountCheck := in.CustomerID != uuid.Nil && discountCode == ""
		hasActiveCustomerDiscounts := false
		if needCustomerDiscountCheck {
			hasActiveCustomerDiscounts, err = q.CustomerHasActiveDiscounts(ctx, gen.CustomerHasActiveDiscountsParams{
				MerchantID: merchantID,
				CustomerID: in.CustomerID,
				Now:        now,
			})
			if err != nil {
				return err
			}
		}
		hasFiatCredit := false
		if in.CustomerID != uuid.Nil {
			hasFiatCredit, err = customerHasFiatCreditBalance(ctx, txDB, in.CustomerID, quote.Currency, s.deps.clock)
			if err != nil {
				return err
			}
		}
		if in.CustomerID != uuid.Nil && (lapsed != nil || discountCode != "" || hasActiveCustomerDiscounts || hasFiatCredit) {
			// Strict lock hierarchy: customer -> lapsed session -> customer_discounts -> discount -> discount_code.
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: in.CustomerID}); err != nil {
				return err
			}
			customerLocked = true
		}
		if lapsed != nil {
			current, err := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: merchantID, ID: lapsed.ID})
			if err != nil {
				return err
			}
			if current.Status == string(billing.CheckoutSessionOpen) {
				if expiredAttempt, err = expire(ctx, q, current, now); err != nil && !errors.Is(err, ErrNotExpirable) {
					return err
				}
			}
		}
		var applied *discounts.Applied
		if discountCode != "" {
			applied, err = discounts.ValidateAndPrice(ctx, q, merchantID, in.CustomerID, discountCode, quote.Currency, discountCandidates(quote), now, true)
			if err != nil {
				return err
			}
			quote.ApplyDiscount(applied)
		} else if needCustomerDiscountCheck && customerLocked {
			applied, err = discounts.SelectCustomerDiscount(ctx, q, merchantID, in.CustomerID, quote.Currency, discountCandidates(quote), now, true)
			if err != nil {
				return err
			}
			quote.ApplyDiscount(applied)
		}
		allowMissing := in.CheckPayment == nil
		shipOpts := invoices.QuoteShippingOptions{
			CollectShipping:       in.CollectShipping,
			ShippingAddress:       shipAddr,
			ShippingAddressID:     in.ShippingAddressID,
			BillingAddress:        billingAddr,
			SelectedOptionID:      shipOptID,
			SelectedCode:          shipOptCode,
			AllowMissingAddress:   allowMissing,
			AllowMissingSelection: allowMissing,
			Now:                   now,
		}
		if err := invoices.CalculateQuoteShipping(ctx, txDB, q, merchantID, in.CustomerID, quote, shipOpts); err != nil {
			return err
		}
		// Allow missing tax address on open pre-login / unaddressed shipping
		// sessions that will collect an address via PATCH before payment.
		taxOpts := invoices.QuoteTaxOptions{
			AllowMissingAddress: allowMissing && quote.RequiresShipping() && quote.ShippingAddress == nil && taxAddr == nil,
		}
		if err := invoices.CalculateQuoteTaxWithOptions(ctx, txDB, q, merchantID, in.CustomerID, quote, taxAddr, taxOpts); err != nil {
			return err
		}
		if in.CustomerID != uuid.Nil && quote.Total > 0 && !quote.BuysCredit() {
			credited, cerr := previewFiatCredit(ctx, q, merchantID, in.CustomerID, quote.Currency, quote.Total, now)
			if cerr != nil {
				return cerr
			}
			quote.CreditedAmount = credited
		}
		if in.ExpectedTotal != nil {
			want, perr := moneyutil.ParseWire(quote.Reg, quote.Currency, *in.ExpectedTotal)
			if perr != nil {
				return apperr.Invalidf("expected_total: %v", perr).WithParam("expected_total")
			}
			if want != quote.AmountDue() {
				if in.CheckPayment == nil || quote.Total == 0 || invoices.InMerchantUnit(quote.Currency) {
					return invoices.ErrTotalChanged
				}
				totalChanged = true
			}
		}
		unit := invoices.InMerchantUnit(quote.Currency)
		awaitingShipping := quote.RequiresShipping() && (quote.ShippingAddress == nil || (quote.HasShippableLines() && quote.ShippingOption == nil))
		// Keep card capture required on initial recurring checkouts even when
		// a finite 100%-off discount or prepaid fiat credit covers 100% of the
		// first period. A one-off using fiat credit is also paid after opening.
		paidNow := in.CustomerID != uuid.Nil && !awaitingShipping && !quote.HasRecurring() && (quote.Total == 0 || unit)
		if in.CheckPayment != nil && !totalChanged {
			if paidNow {
				return apperr.Invalidf("this checkout completes without a provider payment").WithParam("payment")
			}
			if err := in.CheckPayment(ctx, quote); err != nil {
				return err
			}
		}
		if paidNow {
			if quote.Total > 0 && unit && in.Key == "" {
				return apperr.New(http.StatusBadRequest, billing.CodeIdempotencyKeyRequired, "A checkout in a merchant's unit requires the Idempotency-Key header.")
			}
			// Paid as it is created: the payment's start, under the customer lock.
			if !customerLocked {
				if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: in.CustomerID}); err != nil {
					return err
				}
			}
			if err := s.deps.invoices.QuoteStillBuyable(ctx, q, merchantID, in.CustomerID, quote, now); err != nil {
				return err
			}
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
		shipProvider := string(quote.ShippingProvider)
		if shipProvider == "" {
			shipProvider = string(billing.ShippingProviderNone)
		}
		shipAddrRaw, err := shipping.MarshalOptionalJSON(quote.ShippingAddress)
		if err != nil {
			return err
		}
		billAddrRaw, err := shipping.MarshalOptionalJSON(quote.BillingAddress)
		if err != nil {
			return err
		}
		shipOptsRaw, err := shipping.MarshalOptionalJSON(quote.ShippingOptions)
		if err != nil {
			return err
		}
		var shipSnap *shipping.StoredSnapshot
		if quote.ShippingOption != nil {
			shipSnap = &shipping.StoredSnapshot{
				Provider:     billing.ShippingProvider(shipProvider),
				QuoteID:      quote.ShippingQuoteID,
				QuotedOption: *quote.ShippingOption,
			}
		}
		shipOptRaw, err := shipping.MarshalOptionalJSON(shipSnap)
		if err != nil {
			return err
		}
		var custIDPtr *uuid.UUID
		if in.CustomerID != uuid.Nil {
			cid := in.CustomerID
			custIDPtr = &cid
		}
		params := gen.CreateCheckoutSessionParams{
			MerchantID: merchantID, CustomerID: custIDPtr, Origin: string(in.Origin), Currency: quote.Currency,
			Subtotal: quote.Subtotal, DiscountAmount: quote.DiscountAmount,
			CollectShipping: quote.CollectShipping, ShippingAddress: shipAddrRaw, BillingAddress: billAddrRaw,
			ShippingOptions: shipOptsRaw, ShippingOption: shipOptRaw,
			ShippingAmount: quote.ShippingAmount, ShippingProvider: shipProvider,
			ShippingQuoteID: quote.ShippingQuoteID, ShippingQuoteExpiresAt: quote.ShippingQuoteExpiresAt,
			TaxAmount: quote.TaxAmount, TaxInclusiveAmount: quote.TaxInclusiveAmount,
			TaxProvider: taxProvider, TaxProviderKey: quote.TaxProviderKey,
			TaxBehavior: tax.BehaviorStringPtr(quote.TaxBehavior), TaxValuation: taxValRaw,
			TaxCalculationID: quote.TaxCalculationID,
			TaxAddress:       taxAddrRaw, TaxExempt: taxExempt, CustomerTaxID: custTaxIDRaw,
			Total:         quote.Total,
			RequestDigest: in.Digest, LinesDigest: in.LinesDigest, Now: now, ExpiresAt: now.Add(lifetime),
		}
		if applied != nil {
			dID := applied.Discount.ID
			params.DiscountID = &dID
			if applied.Code != nil {
				cID := applied.Code.ID
				params.DiscountCodeID = &cID
			}
		}
		if !unit {
			if in.CustomerID != uuid.Nil {
				kind, number, err := invoices.CheckoutCustomerHistory(ctx, q, merchantID, in.CustomerID, now)
				if err != nil {
					return err
				}
				params.CustomerType, params.PurchaseNumber = &kind, &number
			}
			params.IpCountry, params.Language = invoices.CheckoutRequestLocation(in.Facts)
			a := in.Facts.Attribution
			params.AttributionSource, params.AttributionMedium, params.AttributionCampaign = a.Source, a.Medium, a.Campaign
			params.AttributionTerm, params.AttributionContent, params.AttributionReferrer, params.AttributionAffiliate = a.Term, a.Content, a.Referrer, a.Affiliate
		}
		if in.Key != "" {
			params.IdempotencyKey = &in.Key
		}
		var row gen.BillingCheckoutSession
		if in.Draft != uuid.Nil {
			// Another request took the key meanwhile: read it by the key.
			if row, err = q.FreezeCheckoutDraft(ctx, freezeParams(in.Draft, params)); keyTaken(err) {
				return errRaced
			}
		} else if row, err = q.CreateCheckoutSession(ctx, params); db.IsNotFound(err) {
			return errRaced
		}
		if err != nil {
			return err
		}
		id = row.ID
		if err := storeLines(ctx, q, row, quote); err != nil {
			return err
		}
		if quote.CreditedAmount > 0 {
			row, err = q.SetCheckoutSessionCreditedAmount(ctx, gen.SetCheckoutSessionCreditedAmountParams{
				MerchantID:     merchantID,
				ID:             row.ID,
				CreditedAmount: quote.CreditedAmount,
				Now:            now,
			})
			if err != nil {
				return err
			}
		}
		if applied != nil {
			if err := discounts.Reserve(ctx, q, merchantID, row.ID, in.CustomerID, applied, now); err != nil {
				return err
			}
		}
		if in.Draft != uuid.Nil {
			if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.BeforeComplete, Kind: FreezeFailpointKind, Operation: in.Draft}); err != nil {
				return err
			}
		}
		if err := sessionEvent(ctx, q, row, billing.HostEventCheckoutSessionCreated, nil, nil, now); err != nil {
			return err
		}
		if paidNow {
			_, err := s.complete(ctx, s.deps.db.NewWithPgxTx(tx), row, nil, now)
			return err
		}
		return attach(row, false)
	})
	return id, found, totalChanged, expiredAttempt, err
}

func storeLines(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, quote *invoices.Quote) error {
	for i, line := range quote.Lines {
		p := gen.CreateCheckoutSessionLineParams{
			MerchantID: row.MerchantID, CheckoutSessionID: row.ID, Position: int32(i),
			PriceID: line.Price.ID, ProductID: line.Product.ID, Description: line.Product.DisplayName,
			UnitAmount: line.UnitAmount, Amount: line.Amount, DiscountAmount: line.DiscountAmount,
			TaxAmount: line.TaxAmount, TaxInclusiveAmount: line.TaxInclusiveAmount, Ownership: string(line.Ownership),
			ProviderAccessDefault: line.Price.ProviderAccessDefault,
		}
		if line.ClaimKey != "" {
			p.ClaimKey = &line.ClaimKey
		}
		for _, value := range []struct {
			from *int
			to   **int32
		}{
			{line.Quantity, &p.Quantity},
			{line.Price.RecurringCycleHours(), &p.BillingIntervalHours},
			{line.Price.BillingIntervalMonths, &p.BillingIntervalMonths},
			{line.Price.AccessDurationHours, &p.AccessDurationHours},
		} {
			var err error
			*value.to, err = invoices.LineInt32(value.from)
			if err != nil {
				return err
			}
		}
		if line.Credit != nil {
			var err error
			p.CreditGrant, err = json.Marshal(line.Credit)
			if err != nil {
				return err
			}
		}
		if err := q.CreateCheckoutSessionLine(ctx, p); err != nil {
			return err
		}
	}
	for _, tl := range quote.TaxLines {
		lp, err := invoices.LineInt32(tl.LinePosition)
		if err != nil {
			return err
		}
		position, err := safecast.Convert[int32](tl.Position)
		if err != nil {
			return err
		}
		ratePPM, err := safecast.Convert[int32](tl.RatePPM)
		if err != nil {
			return err
		}
		if err := q.CreateCheckoutSessionTaxLine(ctx, gen.CreateCheckoutSessionTaxLineParams{
			MerchantID:        row.MerchantID,
			CheckoutSessionID: row.ID,
			Position:          position,
			LinePosition:      lp,
			DisplayName:       tl.DisplayName,
			Jurisdiction:      tl.Jurisdiction,
			TaxType:           string(tl.TaxType),
			RatePpm:           ratePPM,
			Inclusive:         tl.Inclusive,
			TaxableAmount:     tl.TaxableAmount,
			TaxAmount:         tl.TaxAmount,
			TaxabilityReason:  string(tl.TaxabilityReason),
			ProviderRef:       tl.ProviderRef,
		}); err != nil {
			return err
		}
	}
	return nil
}

// Get reads a checkout, applying the time limit before the expiry worker runs.
func (s *Service) Get(ctx context.Context, id billing.CheckoutSessionID, customer uuid.UUID) (*Session, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	q := s.deps.db.Gen(ctx)
	row, err := q.GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: mid.UUID(), ID: id.UUID()})
	if db.IsNotFound(err) || err == nil && (customer != uuid.Nil && sessionCustomerUUID(row) != customer || draftLapsed(row, s.now())) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.session(ctx, q, row)
}

// RequoteCredit quotes again the credit of an open session with no live
// attempt, and reports whether the quote changed.
func (s *Service) RequoteCredit(ctx context.Context, session *Session) (*Session, bool, error) {
	cur := models.DerefStr(session.Currency)
	if session.CustomerID == nil || invoices.InMerchantUnit(cur) {
		return session, false, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	merchantID, customer := mid.UUID(), *session.CustomerID
	changed := false
	err = s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.deps.db.NewWithPgxTx(tx).Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: customer}); err != nil {
			return err
		}
		row, err := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: merchantID, ID: session.ID})
		if err != nil {
			return err
		}
		now := s.now()
		if row.Status != string(billing.CheckoutSessionOpen) || row.PaymentStatus != string(billing.PaymentIntentRequiresPaymentMethod) || !row.ExpiresAt.After(now) {
			return nil
		}
		if err := releaseCheckoutCredit(ctx, q, row, uuid.Nil, now); err != nil {
			return err
		}
		limit := checkoutCreditLimit(models.DerefInt64(row.Total), session.Lines)
		var credit int64
		if limit > 0 && moneyutil.RequireFiatCurrency(cur) == nil {
			book := ledger.NewBook(q, merchantID, func() time.Time { return now })
			book.ExcludeRecurring()
			live, err := settleBeforeFiatDraw(ctx, book, customer, cur, now)
			if err != nil {
				return err
			}
			if live {
				credit, err = previewFiatCredit(ctx, q, merchantID, customer, cur, limit, now)
				if err != nil {
					return err
				}
			}
		}
		if credit == row.CreditedAmount {
			return nil
		}
		if _, err := q.SetCheckoutSessionCreditedAmount(ctx, gen.SetCheckoutSessionCreditedAmountParams{
			MerchantID: merchantID, ID: row.ID, CreditedAmount: credit, Now: now,
		}); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	refreshed, err := s.Get(ctx, billing.CheckoutSessionID(session.ID), customer)
	return refreshed, changed, err
}

// session reads row's lines: a draft's as a request names them, a frozen
// session's as stored.
func (s *Service) session(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession) (*Session, error) {
	if row.Status == string(billing.CheckoutSessionDraft) {
		lines, err := draftParams(ctx, q, row.MerchantID, row.DraftLines)
		if err != nil {
			return nil, err
		}
		return &Session{BillingCheckoutSession: row, DraftLines: lines}, nil
	}
	lines, err := q.ListCheckoutSessionLines(ctx, gen.ListCheckoutSessionLinesParams{MerchantID: row.MerchantID, CheckoutSessionID: row.ID})
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(lines))
	for _, line := range lines {
		ids = append(ids, line.PriceID)
	}
	refs, err := db.PriceReferences(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	var reg currency.Registry
	if row.Currency != nil && currency.IsUnitCode(*row.Currency) {
		reg, err = merchantconfig.StoredRegistry(ctx, q, row.MerchantID)
		if err != nil {
			return nil, err
		}
	}
	snap, err := discounts.SnapshotForIDs(ctx, q, row.MerchantID, row.DiscountID, row.DiscountCodeID)
	if err != nil {
		return nil, err
	}
	var taxLines []gen.BillingCheckoutSessionTaxLine
	if row.TaxProvider != nil && *row.TaxProvider != string(billing.TaxProviderNone) {
		taxLines, err = q.ListCheckoutSessionTaxLines(ctx, gen.ListCheckoutSessionTaxLinesParams{MerchantID: row.MerchantID, Ids: []uuid.UUID{row.ID}})
		if err != nil {
			return nil, err
		}
	}
	return &Session{BillingCheckoutSession: asOf(row, s.now()), Lines: lines, TaxLines: taxLines, DiscountSnapshot: snap, priceReferences: refs, Reg: reg}, nil
}

func asOf(row gen.BillingCheckoutSession, now time.Time) gen.BillingCheckoutSession {
	if row.Status == string(billing.CheckoutSessionOpen) && row.PaymentStatus != string(billing.PaymentIntentProcessing) && !row.ExpiresAt.After(now) {
		row.Status, row.PaymentStatus, row.ExpiredAt = string(billing.CheckoutSessionExpired), string(billing.PaymentIntentRequiresPaymentMethod), &row.ExpiresAt
	}
	return row
}

// List returns a filtered, stable page of frozen checkout documents; drafts
// are read one at a time.
func (s *Service) List(ctx context.Context, filter billing.CheckoutSessionListParams, staff bool) (billing.ListPage[billing.CheckoutSession], error) {
	var page billing.ListPage[billing.CheckoutSession]
	mid, err := merchant.Require(ctx)
	if err != nil {
		return page, err
	}
	limit, err := pagination.Limit(filter.PageRequest)
	if err != nil {
		return page, err
	}
	at, after, err := pagination.After(filter.Cursor)
	if err != nil {
		return page, err
	}
	now, q := s.now(), s.deps.db.Gen(ctx)
	params := gen.ListCheckoutSessionsParams{
		MerchantID: mid.UUID(), AfterCreatedAt: at, AfterID: after, Now: now, RowLimit: pagination.Fetch(limit),
	}
	if !filter.CustomerID.IsZero() {
		customer := filter.CustomerID.UUID()
		params.CustomerID = &customer
	}
	if filter.Status != "" {
		status := string(filter.Status)
		params.Status = &status
	}
	if filter.Origin != "" {
		origin := string(filter.Origin)
		params.Origin = &origin
	}
	rows, err := q.ListCheckoutSessions(ctx, params)
	if err != nil {
		return page, err
	}
	cut := pagination.Cut(rows, limit, func(row gen.BillingCheckoutSession) any {
		return pagination.TimeID{At: row.CreatedAt, ID: row.ID}
	})
	if len(cut.Items) == 0 {
		return page, nil
	}
	ids := make([]uuid.UUID, 0, len(cut.Items))
	for _, row := range cut.Items {
		ids = append(ids, row.ID)
	}
	lines, err := q.ListCheckoutSessionLinesByIDs(ctx, gen.ListCheckoutSessionLinesByIDsParams{MerchantID: mid.UUID(), Ids: ids})
	if err != nil {
		return page, err
	}
	bySession := make(map[uuid.UUID][]gen.BillingCheckoutSessionLine, len(ids))
	priceIDs := make([]uuid.UUID, 0, len(lines))
	for _, line := range lines {
		priceIDs = append(priceIDs, line.PriceID)
		bySession[line.CheckoutSessionID] = append(bySession[line.CheckoutSessionID], line)
	}
	refs, err := db.PriceReferences(ctx, q, priceIDs)
	if err != nil {
		return page, err
	}
	var reg currency.Registry
	for _, row := range cut.Items {
		if row.Currency != nil && currency.IsUnitCode(*row.Currency) {
			reg, err = merchantconfig.StoredRegistry(ctx, q, mid.UUID())
			if err != nil {
				return page, err
			}
			break
		}
	}
	snapshots, err := discounts.SnapshotsForCheckouts(ctx, q, mid.UUID(), cut.Items)
	if err != nil {
		return page, err
	}
	taxBySession := make(map[uuid.UUID][]gen.BillingCheckoutSessionTaxLine, len(ids))
	if slices.ContainsFunc(cut.Items, func(r gen.BillingCheckoutSession) bool {
		return r.TaxProvider != nil && *r.TaxProvider != string(billing.TaxProviderNone)
	}) {
		taxRows, err := q.ListCheckoutSessionTaxLines(ctx, gen.ListCheckoutSessionTaxLinesParams{MerchantID: mid.UUID(), Ids: ids})
		if err != nil {
			return page, err
		}
		for _, tl := range taxRows {
			taxBySession[tl.CheckoutSessionID] = append(taxBySession[tl.CheckoutSessionID], tl)
		}
	}
	page.HasMore = cut.HasMore
	page.Next = cut.Next
	for _, row := range cut.Items {
		s := Session{BillingCheckoutSession: asOf(row, now), Lines: bySession[row.ID], TaxLines: taxBySession[row.ID], DiscountSnapshot: snapshots[row.ID], priceReferences: refs, Reg: reg}
		view, err := s.View()
		if err != nil {
			return page, err
		}
		if staff {
			view.Facts = s.Facts()
		}
		page.Items = append(page.Items, view)
	}
	return page, nil
}

func (s *Service) now() time.Time {
	if s == nil || s.deps == nil {
		return timeutil.FirstClock(nil).Now()
	}
	return s.deps.clock.Now()
}

func (s *Service) abandonAttempt(ctx context.Context, id *uuid.UUID) {
	if id == nil || s.abandon == nil {
		return
	}
	if err := s.abandon(ctx, *id); err != nil {
		s.deps.db.Log.WarnContext(ctx, "collection verifier will close the expired checkout attempt", "attempt", *id, "error", err)
	}
}

// Expire closes an open purchase.
func (s *Service) Expire(ctx context.Context, id billing.CheckoutSessionID, customer uuid.UUID) (*Session, error) {
	if err := s.close(ctx, id.UUID(), customer, nil); err != nil {
		return nil, err
	}
	return s.Get(ctx, id, customer)
}

// ExpireIfDue persists the expiration projected by a read and abandons the
// provider attempt, then returns the latest state.
func (s *Service) ExpireIfDue(ctx context.Context, session *Session) (*Session, error) {
	if session.Status != string(billing.CheckoutSessionExpired) {
		return session, nil
	}
	now := s.now()
	custID := sessionCustomerUUID(session.BillingCheckoutSession)
	if err := s.close(ctx, session.ID, custID, &now); err != nil {
		return nil, err
	}
	return s.Get(ctx, billing.CheckoutSessionID(session.ID), custID)
}

// ExpireDue closes due nonprocessing purchases with the same attempt handling
// as customer and merchant expiry.
func (s *Service) ExpireDue(ctx context.Context, now time.Time, batch int32) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	for {
		ids, err := s.deps.db.Gen(ctx).ListDueCheckoutSessions(ctx, gen.ListDueCheckoutSessionsParams{MerchantID: mid.UUID(), Now: now, RowLimit: batch})
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := s.close(ctx, id, uuid.Nil, &now); err != nil {
				return err
			}
		}
		if len(ids) < int(batch) {
			return nil
		}
	}
}

// ReconcileOpenCredit returns the draws that predate payment admission on
// open sessions which are waiting for a payment method.
func (s *Service) ReconcileOpenCredit(ctx context.Context, now time.Time, batch int32) error {
	database := s.deps.db
	rows, err := database.GenDirectory().ListCheckoutCreditToReconcile(ctx, batch)
	if err != nil {
		return err
	}
	for _, candidate := range rows {
		err := database.RunInMerchantScope(ctx, billing.MerchantID(candidate.MerchantID), "checkout credit reconciliation", func(ctx context.Context) error {
			return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				q := database.NewWithPgxTx(tx).Gen(ctx)
				if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: candidate.MerchantID, ID: *candidate.CustomerID}); err != nil {
					return err
				}
				row, err := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: candidate.MerchantID, ID: candidate.ID})
				if db.IsNotFound(err) {
					return nil
				}
				if err != nil {
					return err
				}
				if row.Status != string(billing.CheckoutSessionOpen) || row.PaymentStatus != string(billing.PaymentIntentRequiresPaymentMethod) {
					return nil
				}
				return releaseCheckoutCredit(ctx, q, row, uuid.Nil, now)
			})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) close(ctx context.Context, id, customer uuid.UUID, due *time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	var abandoning *uuid.UUID
	err = s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.deps.db.NewWithPgxTx(tx).Gen(ctx)
		row, err := q.GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: mid.UUID(), ID: id})
		if db.IsNotFound(err) || err == nil && customer != uuid.Nil && sessionCustomerUUID(row) != customer {
			if due != nil {
				return nil
			}
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if row.Status == string(billing.CheckoutSessionDraft) {
			// A freeze locks the draft before the customer: a draft is not
			// expired, it is deleted or frozen.
			switch {
			case due != nil:
				return nil
			case draftLapsed(row, s.now()):
				return ErrNotFound
			}
			return ErrNotExpirable
		}
		if row.CustomerID != nil {
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: *row.CustomerID}); err != nil {
				return err
			}
		}
		row, err = q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: mid.UUID(), ID: id})
		if err != nil {
			return err
		}
		if row.Status == string(billing.CheckoutSessionExpired) {
			return nil
		}
		if due != nil && (row.Status != string(billing.CheckoutSessionOpen) ||
			row.PaymentStatus == string(billing.PaymentIntentProcessing) || row.ExpiresAt.After(*due)) {
			return nil
		}
		abandoning, err = expire(ctx, q, row, s.now())
		return err
	})
	if err == nil {
		s.abandonAttempt(ctx, abandoning)
	}
	return err
}

func expire(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, now time.Time) (*uuid.UUID, error) {
	n, err := q.ExpireCheckoutSession(ctx, gen.ExpireCheckoutSessionParams{MerchantID: row.MerchantID, ID: row.ID, Now: now})
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, ErrNotExpirable
	}
	if row.PaymentStatus == string(billing.PaymentIntentRequiresPaymentMethod) {
		if err := releaseCheckoutCredit(ctx, q, row, uuid.Nil, now); err != nil {
			return nil, err
		}
	}
	if err := discounts.ReleaseForCheckout(ctx, q, row.MerchantID, row.ID, now); err != nil {
		return nil, err
	}
	if err := sessionEvent(ctx, q, row, billing.HostEventCheckoutSessionExpired, nil, nil, now); err != nil {
		return nil, err
	}
	if row.CollectionID != nil && row.PaymentStatus == string(billing.PaymentIntentRequiresAction) {
		attempt, err := q.LockCheckoutCollection(ctx, gen.LockCheckoutCollectionParams{MerchantID: row.MerchantID, ID: *row.CollectionID})
		if err != nil {
			return nil, err
		}
		switch {
		case stripeCheckoutCollection(attempt):
			// Stripe must confirm that its page cannot take payment.
			return row.CollectionID, nil
		case row.CreditedAmount > 0 && attempt.Rail == string(models.RailSolana) && railStateText(attempt.RailState, "built_transaction") != "":
			// The chain watcher still owns the offered transaction.
			return nil, nil
		}
		reason := "the checkout session expired"
		if _, err := q.CloseCollection(ctx, gen.CloseCollectionParams{
			MerchantID: row.MerchantID, ID: *row.CollectionID, Status: models.OperationExpired, Reason: &reason, Now: now,
		}); err != nil {
			return nil, err
		}
		if err := releaseCheckoutCredit(ctx, q, row, attempt.ID, now); err != nil {
			return nil, err
		}
	} else if row.CollectionActionID != nil && row.PaymentStatus == string(billing.PaymentIntentRequiresAction) {
		// A challenged card payment is closed by its verifier (AbandonCollection).
		return row.CollectionActionID, nil
	}
	return nil, nil
}

// View builds the customer-facing checkout. A completion names its paid bill.
func (s *Session) View() (billing.CheckoutSession, error) {
	cur := models.DerefStr(s.Currency)
	money := moneyutil.Wire{Reg: s.Reg}
	// A draft names no currency until it is frozen: its amounts are zero.
	subtotal, discountAmt, taxAmt, taxInclAmt, total, creditedAmt, amountDue := catalog.Decimal("0"), catalog.Decimal("0"), catalog.Decimal("0"), catalog.Decimal("0"), catalog.Decimal("0"), catalog.Decimal("0"), catalog.Decimal("0")
	if cur != "" {
		subtotal = money.Amount(models.DerefInt64(s.Subtotal), cur)
		discountAmt = money.Amount(models.DerefInt64(s.DiscountAmount), cur)
		taxAmt = money.Amount(models.DerefInt64(s.TaxAmount), cur)
		taxInclAmt = money.Amount(models.DerefInt64(s.TaxInclusiveAmount), cur)
		total = money.Amount(models.DerefInt64(s.Total), cur)
		creditedAmt = money.Amount(s.CreditedAmount, cur)
		amountDue = money.Amount(s.AmountDue(), cur)
	}
	taxLines := tax.WireCheckoutTaxLines(&money, cur, s.TaxLines)
	var taxBehavior *billing.TaxBehavior
	if s.TaxBehavior != nil && *s.TaxBehavior != "" {
		b := billing.TaxBehavior(*s.TaxBehavior)
		taxBehavior = &b
	}
	out := billing.CheckoutSession{
		ID: billing.CheckoutSessionID(s.ID), CustomerID: billing.CustomerID(sessionCustomerUUID(s.BillingCheckoutSession)),
		Origin: billing.CheckoutSessionOrigin(s.Origin), Status: billing.CheckoutSessionStatus(s.Status), Revision: s.Revision,
		Currency: catalog.Currency(cur), Subtotal: subtotal, DiscountAmount: discountAmt,
		TaxAmount: taxAmt, TaxInclusiveAmount: taxInclAmt,
		TaxProviderKey: s.TaxProviderKey, TaxBehavior: taxBehavior, TaxValuation: tax.ParseStoredValuation(s.TaxValuation),
		Total:          total,
		CreditedAmount: creditedAmt,
		AmountDue:      amountDue,
		TaxAddress:     tax.ParseStoredAddress(s.TaxAddress),
		TaxLines:       taxLines,
		Discount:       s.DiscountSnapshot.Wire(&money),
		CreatedAt:      s.CreatedAt, ExpiresAt: s.ExpiresAt, CompletedAt: s.CompletedAt, ExpiredAt: s.ExpiredAt,
		Payment:        billing.PaymentState{Status: billing.PaymentIntentStatus(s.PaymentStatus)},
		PaymentOptions: []billing.PaymentOption{}, Lines: make([]billing.CheckoutSessionLine, 0, len(s.Lines)),
	}
	hasShipping := s.CollectShipping || s.ShippingAmount > 0 || (s.ShippingProvider != "" && s.ShippingProvider != string(billing.ShippingProviderNone)) ||
		len(s.ShippingAddress) > 0 || len(s.BillingAddress) > 0 || len(s.ShippingOption) > 0 || len(s.ShippingOptions) > 0
	if hasShipping {
		out.CollectShipping = s.CollectShipping
		out.ShippingAddress = shipping.ParseStoredAddress(s.ShippingAddress)
		out.BillingAddress = shipping.ParseStoredAddress(s.BillingAddress)
		if cur != "" {
			if opts := shipping.ParseStoredOptions(s.ShippingOptions); len(opts) > 0 {
				out.ShippingOptions = shipping.WireQuotedOptions(&money, cur, opts)
			}
			if snap := shipping.ParseStoredSnapshot(s.ShippingOption); snap != nil {
				out.ShippingOption = shipping.WireStoredSnapshot(&money, cur, snap)
			}
			if s.CollectShipping || s.ShippingAmount > 0 || (s.ShippingProvider != "" && s.ShippingProvider != string(billing.ShippingProviderNone)) || len(s.ShippingOption) > 0 {
				out.ShippingAmount = money.Amount(s.ShippingAmount, cur)
			}
		}
		if s.ShippingProvider != "" && s.ShippingProvider != string(billing.ShippingProviderNone) {
			out.ShippingProvider = billing.ShippingProvider(s.ShippingProvider)
		}
		out.ShippingQuoteID = s.ShippingQuoteID
		out.ShippingQuoteExpiresAt = s.ShippingQuoteExpiresAt
	}
	if len(s.PayUrlSecretHash) > 0 {
		out.SuccessURL, out.CancelURL = s.SuccessUrl, s.CancelUrl
		out.SavedPaymentMethods = s.SavedPaymentMethods != nil && *s.SavedPaymentMethods
		out.Embedded = s.Embedded != nil && *s.Embedded
	}
	if len(s.LastPaymentError) > 0 {
		var failure billing.PaymentFailure
		if json.Unmarshal(s.LastPaymentError, &failure) == nil {
			out.Payment.LastPaymentError = &failure
		}
	}
	if s.PaymentMethodID != nil {
		id := billing.PaymentMethodID(*s.PaymentMethodID)
		out.Payment.PaymentMethodID = &id
	}
	if s.PaymentID != nil {
		id := billing.PaymentID(*s.PaymentID)
		out.Payment.PaymentID = &id
	}
	if s.InvoiceID != nil {
		id := billing.InvoiceID(*s.InvoiceID)
		out.InvoiceID = &id
	}
	for _, line := range s.Lines {
		out.Lines = append(out.Lines, billing.CheckoutSessionLine{
			PriceID: s.priceReferences[line.PriceID], ProductID: billing.ProductID(line.ProductID),
			Description: line.Description, Quantity: asInt(line.Quantity), UnitAmount: money.Amount(line.UnitAmount, cur), Amount: money.Amount(line.Amount, cur),
			DiscountAmount:       money.Amount(line.DiscountAmount, cur),
			TaxAmount:            money.Amount(line.TaxAmount, cur),
			TaxInclusiveAmount:   money.Amount(line.TaxInclusiveAmount, cur),
			BillingIntervalHours: asInt(line.BillingIntervalHours), BillingIntervalMonths: asInt(line.BillingIntervalMonths),
			AccessDurationHours: asInt(line.AccessDurationHours),
		})
	}
	return out, money.Err
}

func asInt(n *int32) *int {
	if n == nil {
		return nil
	}
	v := int(*n)
	return &v
}

// StillBuyable refuses starting a payment of the session, under the customer
// lock, by the same rules as an invoice's.
func (s *Service) StillBuyable(ctx context.Context, q *gen.Queries, session *Session, at time.Time) error {
	return s.deps.invoices.CheckoutStillBuyable(ctx, q, session.BillingCheckoutSession, session.Lines, at)
}

// PayFromCredit completes a confirmed, fully credited one-off in one transaction.
func (s *Service) PayFromCredit(ctx context.Context, session *Session) error {
	return s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.deps.db.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		customer := sessionCustomerUUID(session.BillingCheckoutSession)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: session.MerchantID, ID: customer}); err != nil {
			return err
		}
		row, err := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: session.MerchantID, ID: session.ID})
		if err != nil {
			return err
		}
		now := s.now()
		if row.Status == string(billing.CheckoutSessionComplete) && row.PaymentID == nil && row.CreditedAmount > 0 && sessionAmountDue(row) == 0 {
			return nil
		}
		if row.Status != string(billing.CheckoutSessionOpen) || !row.ExpiresAt.After(now) {
			return ErrNotPayable
		}
		if row.PaymentStatus != string(billing.PaymentIntentRequiresPaymentMethod) {
			return invoices.ErrInProgress
		}
		if row.Revision != session.Revision || sessionAmountDue(row) != 0 {
			return invoices.ErrTotalChanged
		}
		if row.CreditedAmount == 0 || checkoutPayable(session).recurring {
			return invoices.ErrOptionMissing
		}
		if err := s.StillBuyable(ctx, q, session, now); err != nil {
			return err
		}
		if err := freezeCheckoutCredit(ctx, d, row, session.Lines, ledger.CheckoutAttemptDraw(row.ID), now); err != nil {
			return err
		}
		_, err = s.complete(ctx, d, row, nil, now)
		return err
	})
}

// Declined closes the attempt and returns an open checkout to its pay form.
func (s *Service) Declined(ctx context.Context, d *db.DB, session, attempt uuid.UUID, failure *billing.PaymentFailure) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	now := s.now()
	q := d.Gen(ctx)
	row, err := q.GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: mid.UUID(), ID: session})
	if err != nil {
		return err
	}
	if row.CustomerID != nil {
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: *row.CustomerID}); err != nil {
			return err
		}
	}
	row, err = q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: mid.UUID(), ID: session})
	if err != nil {
		return err
	}
	var reason *string
	status := models.OperationFailed
	if failure != nil && failure.Reason != "" {
		text := string(failure.Reason)
		reason = &text
		if failure.Reason == billing.DeclinePaymentPageExpired {
			status = models.OperationExpired
		}
	}
	if _, err := q.CloseCollection(ctx, gen.CloseCollectionParams{
		MerchantID: mid.UUID(), ID: attempt, Status: status, Reason: reason, Now: now,
	}); err != nil {
		return err
	}
	if !checkoutHasAttempt(row, attempt) || row.Status == string(billing.CheckoutSessionComplete) || row.PaymentID != nil {
		return nil
	}
	if row.Status == string(billing.CheckoutSessionOpen) && row.PaymentStatus == string(billing.PaymentIntentRequiresPaymentMethod) {
		return nil
	}
	if err := releaseCheckoutCredit(ctx, q, row, attempt, now); err != nil {
		return err
	}
	raw, err := json.Marshal(failure)
	if err != nil {
		return err
	}
	n, err := q.SetCheckoutPaymentFailed(ctx, gen.SetCheckoutPaymentFailedParams{
		MerchantID: mid.UUID(), ID: session, OperationID: attempt, LastPaymentError: raw, Now: now,
	})
	if err != nil || n == 0 || row.ExpiresAt.After(now) {
		return err
	}
	row.PaymentStatus = string(billing.PaymentIntentRequiresPaymentMethod)
	_, err = expire(ctx, q, row, now)
	return err
}

func checkoutHasAttempt(row gen.BillingCheckoutSession, attempt uuid.UUID) bool {
	return attempt != uuid.Nil && (uuidOrNil(row.CollectionID) == attempt || uuidOrNil(row.CollectionActionID) == attempt)
}

// MarkSubmitted records when the customer tried to pay and fills missing
// request facts from that first submission.

func (s *Service) MarkSubmitted(ctx context.Context, customer billing.CustomerID, id billing.CheckoutSessionID, facts invoices.RequestFacts, country string, method uuid.UUID, now time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	params := gen.MarkCheckoutSessionSubmittedParams{MerchantID: mid.UUID(), CustomerID: customer.UUID(), ID: id.UUID(), Now: now}
	params.IpCountry, params.Language = invoices.CheckoutRequestLocation(facts)
	if country = invoices.Country(country); country != "" {
		params.BillingCountry = &country
	}
	if method != uuid.Nil {
		params.PaymentMethodID = &method
	}
	return s.deps.db.Gen(ctx).MarkCheckoutSessionSubmitted(ctx, params)
}

// MarkOpened records the buyer's first authenticated view of an open checkout.
func (s *Service) MarkOpened(ctx context.Context, session *Session, facts invoices.RequestFacts) error {
	if session.CustomerID == nil {
		return nil
	}
	country, language := invoices.CheckoutRequestLocation(facts)
	return s.deps.db.Gen(ctx).MarkCheckoutSessionOpened(ctx, gen.MarkCheckoutSessionOpenedParams{
		MerchantID: session.MerchantID, ID: session.ID, CustomerID: *session.CustomerID,
		Now: s.now(), IpCountry: country, Language: language,
	})
}

// Facts reads the location and progress recorded for staff's checkout reports.
func (s *Session) Facts() *billing.CheckoutFacts {
	if s.PurchaseNumber == nil || s.CustomerType == nil {
		return nil
	}
	out := &billing.CheckoutFacts{CustomerType: billing.CustomerType(*s.CustomerType), PurchaseNumber: int(*s.PurchaseNumber),
		OpenedAt: s.OpenedAt, SubmittedAt: s.SubmittedAt, BillingCountry: s.BillingCountry,
		IPCountry: s.IpCountry, Language: s.Language,
		Attribution: billing.Attribution{Source: s.AttributionSource, Medium: s.AttributionMedium, Campaign: s.AttributionCampaign,
			Term: s.AttributionTerm, Content: s.AttributionContent, Referrer: s.AttributionReferrer, Affiliate: s.AttributionAffiliate}}
	for _, evidence := range []struct {
		country *string
		source  billing.CountrySource
	}{{s.BillingCountry, billing.CountrySourceBillingAddress}, {s.IpCountry, billing.CountrySourceIP}} {
		if evidence.country != nil {
			country, source := *evidence.country, evidence.source
			out.Country, out.CountrySource = &country, &source
			break
		}
	}
	return out
}
