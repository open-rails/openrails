package checkout

import (
	"context"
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
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/shipping"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// TotalChangedError is returned when a checkout session's total changed (for
// example after refreshing an expired shipping quote at pay time) and carries
// the refreshed session view for 409 total_changed responses.
type TotalChangedError struct {
	Session *billing.CheckoutSession
	Message string
}

func (e *TotalChangedError) Error() string {
	if e != nil && e.Message != "" {
		return e.Message
	}
	return invoices.ErrTotalChanged.Error()
}

func (e *TotalChangedError) Unwrap() error { return invoices.ErrTotalChanged }

func sessionCustomerUUID(row gen.BillingCheckoutSession) uuid.UUID {
	if row.CustomerID == nil {
		return uuid.Nil
	}
	return *row.CustomerID
}

// UpdateSessionInput updates an open checkout session's shipping/billing
// addresses, shipping option selection, and/or binds a customer onto a pre-login
// merchant checkout session.
type UpdateSessionInput struct {
	ID                 billing.CheckoutSessionID
	CustomerScope      uuid.UUID
	AllowUnbound       bool
	BindCustomerID     uuid.UUID
	ShippingAddress    *billing.ShippingAddress
	ShippingAddressID  uuid.UUID
	BillingAddress     *billing.ShippingAddress
	ShippingOptionID   string
	ShippingOptionCode string
}

// UpdateSession edits an open, unsubmitted checkout session in strict
// Discounts -> Shipping -> Tax order.
//
//   - Switching shipping option while now < shipping_quote_expires_at reuses
//     cached shipping_options with ZERO external carrier calls.
//   - Switching shipping_address re-quotes and preserves the previously
//     selected speed code if available, else falls back to merchant default.
//   - Binding a customer onto a pre-login merchant session verifies buyability
//     and auto-quotes from customers.default_address_id when no shipping
//     address was supplied yet.
func (s *Service) UpdateSession(ctx context.Context, in UpdateSessionInput) (*Session, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if in.ShippingAddress != nil && in.ShippingAddressID != uuid.Nil {
		return nil, apperr.Invalidf("send shipping_address or shipping_address_id, not both").WithParam("shipping_address_id")
	}
	if strings.TrimSpace(in.ShippingOptionID) != "" && strings.TrimSpace(in.ShippingOptionCode) != "" {
		return nil, apperr.Invalidf("send shipping_option_id or shipping_option_code, not both").WithParam("shipping_option_code")
	}
	var normShipIn *billing.ShippingAddress
	if in.ShippingAddress != nil {
		normShipIn, err = shipping.NormalizeAddress(in.ShippingAddress, "shipping_address")
		if err != nil {
			return nil, err
		}
	}
	var normBillIn *billing.ShippingAddress
	if in.BillingAddress != nil {
		normBillIn, err = shipping.NormalizeAddress(in.BillingAddress, "billing_address")
		if err != nil {
			return nil, err
		}
	}

	var committed *Session
	for attempt := range 2 {
		hasExtShip, hasExtTax, pricingCfg, err := invoices.HasExternalPricing(ctx, s.deps.db)
		if err != nil {
			return nil, err
		}
		var plan sessionUpdatePlan
		attemptCtx := ctx
		if hasExtShip || hasExtTax {
			plan, err = s.planSessionUpdate(ctx, mid.UUID(), in, normShipIn, normBillIn, false, pricingCfg)
			if err != nil {
				return nil, err
			}
			if plan.shipPre != nil {
				attemptCtx = shipping.WithPrecomputed(attemptCtx, plan.shipPre)
			}
			if plan.taxPre != nil {
				attemptCtx = tax.WithPrecomputed(attemptCtx, plan.taxPre)
			}
		}
		committed, err = s.commitSessionUpdate(attemptCtx, mid.UUID(), in, normShipIn, normBillIn, plan, pricingCfg, false)
		if errors.Is(err, shipping.ErrExternalRecalcNeeded) || errors.Is(err, tax.ErrExternalRecalcNeeded) || errors.Is(err, discounts.ErrCustomerDiscountRaced) {
			if attempt == 1 {
				return nil, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "Checkout pricing inputs changed concurrently; retry the request.")
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		break
	}
	return committed, nil
}

// RefreshExpiredShippingQuote re-quotes an open checkout session whose
// shipping_quote_expires_at has elapsed at pay time, outside Postgres TX.
// Returns (refreshedSession, totalChanged, nil). If total is unchanged, the
// caller proceeds silently; if total changed, the caller responds with
// 409 total_changed carrying the refreshed session.
func (s *Service) RefreshExpiredShippingQuote(ctx context.Context, session *Session) (*Session, bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	oldTotal := models.DerefInt64(session.Total)
	in := UpdateSessionInput{
		ID:            billing.CheckoutSessionID(session.ID),
		CustomerScope: sessionCustomerUUID(session.BillingCheckoutSession),
		AllowUnbound:  false,
	}
	for attempt := range 2 {
		hasExtShip, hasExtTax, pricingCfg, err := invoices.HasExternalPricing(ctx, s.deps.db)
		if err != nil {
			return nil, false, err
		}
		var plan sessionUpdatePlan
		attemptCtx := ctx
		if hasExtShip || hasExtTax {
			plan, err = s.planSessionUpdate(ctx, mid.UUID(), in, nil, nil, true, pricingCfg)
			if err != nil {
				return nil, false, err
			}
			if plan.shipPre != nil {
				attemptCtx = shipping.WithPrecomputed(attemptCtx, plan.shipPre)
			}
			if plan.taxPre != nil {
				attemptCtx = tax.WithPrecomputed(attemptCtx, plan.taxPre)
			}
		}
		refreshed, err := s.commitSessionUpdate(attemptCtx, mid.UUID(), in, nil, nil, plan, pricingCfg, true)
		if errors.Is(err, shipping.ErrExternalRecalcNeeded) || errors.Is(err, tax.ErrExternalRecalcNeeded) {
			if attempt == 1 {
				return nil, false, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "Checkout pricing inputs changed concurrently; retry the request.")
			}
			continue
		}
		if err != nil {
			return nil, false, err
		}
		return refreshed, models.DerefInt64(refreshed.Total) != oldTotal, nil
	}
	return nil, false, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "Checkout pricing inputs changed concurrently; retry the request.")
}

type sessionUpdatePlan struct {
	shipPre    *shipping.Precomputed
	taxPre     *tax.Precomputed
	reusedShip bool
}

func (s *Service) planSessionUpdate(
	ctx context.Context,
	merchantID uuid.UUID,
	in UpdateSessionInput,
	normShipIn, normBillIn *billing.ShippingAddress,
	forceRequote bool,
	cfg *models.MerchantConfiguration,
) (sessionUpdatePlan, error) {
	q := s.deps.db.Gen(ctx)
	now := s.now()
	row, err := q.GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: merchantID, ID: in.ID.UUID()})
	if db.IsNotFound(err) {
		return sessionUpdatePlan{}, ErrNotFound
	}
	if err != nil {
		return sessionUpdatePlan{}, err
	}
	if err := checkSessionEditable(row, in, now); err != nil {
		return sessionUpdatePlan{}, err
	}
	custID := effectiveUpdateCustomer(row, in)
	lines, err := q.ListCheckoutSessionLines(ctx, gen.ListCheckoutSessionLinesParams{MerchantID: merchantID, CheckoutSessionID: row.ID})
	if err != nil {
		return sessionUpdatePlan{}, err
	}
	prodMap, refs, err := loadSessionLineProducts(ctx, q, merchantID, lines)
	if err != nil {
		return sessionUpdatePlan{}, err
	}
	freeShippingCoupon, err := sessionHasFreeShippingDiscount(ctx, q, merchantID, row.DiscountID)
	if err != nil {
		return sessionUpdatePlan{}, err
	}
	autoDiscountChanged := false
	if in.BindCustomerID != uuid.Nil && row.CustomerID == nil && row.DiscountID == nil {
		candidates, cerr := sessionDiscountCandidates(ctx, q, merchantID, lines, prodMap)
		if cerr != nil {
			return sessionUpdatePlan{}, cerr
		}
		applied, derr := discounts.SelectCustomerDiscount(ctx, q, merchantID, custID, models.DerefStr(row.Currency), candidates, now, false)
		if derr != nil {
			return sessionUpdatePlan{}, derr
		}
		if applied != nil {
			autoDiscountChanged = true
			dID := applied.Discount.ID
			row.DiscountID = &dID
			if applied.Code != nil {
				cID := applied.Code.ID
				row.DiscountCodeID = &cID
			}
			amt := applied.Allocation.DiscountAmount
			row.DiscountAmount = &amt
			for i := range lines {
				if i < len(applied.Allocation.LineDiscounts) {
					lines[i].DiscountAmount = applied.Allocation.LineDiscounts[i]
				}
			}
			freeShippingCoupon = applied.Discount.Kind == string(billing.DiscountKindFreeShipping)
		}
	}
	shipLines, hasShippable := buildSessionShippingLines(lines, prodMap, refs)
	dest, addressChanged, err := resolveSessionUpdateDestination(ctx, q, merchantID, custID, row, normShipIn, in.ShippingAddressID, hasShippable)
	if err != nil {
		return sessionUpdatePlan{}, err
	}
	if cfg == nil {
		cfg, err = invoices.LoadMerchantPricingConfig(ctx, s.deps.db)
		if err != nil {
			return sessionUpdatePlan{}, err
		}
	}

	var plan sessionUpdatePlan
	var shipAmount int64
	if hasShippable {
		cachedOpts := shipping.ParseStoredOptions(row.ShippingOptions)
		prevSnap := shipping.ParseStoredSnapshot(row.ShippingOption)
		quoteFresh := invoices.ShippingQuoteFresh(cachedOpts, row.ShippingQuoteExpiresAt, now, freeShippingCoupon, forceRequote, autoDiscountChanged)
		selID, selCode := pickTargetSelection(in.ShippingOptionID, in.ShippingOptionCode, prevSnap, addressChanged, forceRequote || autoDiscountChanged)
		if !addressChanged && quoteFresh && dest != nil {
			selected, err := shipping.SelectFromCachedOptions(cfg.Shipping, cachedOpts, selID, selCode, true)
			if err != nil {
				return sessionUpdatePlan{}, err
			}
			plan.reusedShip = true
			if selected != nil {
				shipAmount = selected.Amount
			}
		} else {
			shipIn := buildSessionShippingInput(merchantID, custID, row, dest, shipLines, cfg.AccountingTimezone, selID, selCode, now, !forceRequote, freeShippingCoupon)
			if cfg.Shipping.Mode == billing.ShippingModeExternal {
				shipPre, err := shipping.PrecomputeExternalShipping(ctx, s.deps.db.Log, cfg.Shipping, s.deps.db.ShippingCalculator(), shipIn)
				if err != nil {
					return sessionUpdatePlan{}, err
				}
				plan.shipPre = shipPre
			}
			if cfg.Tax.Mode == billing.TaxModeExternal {
				evalCtx := shipping.WithPrecomputed(ctx, plan.shipPre)
				calc, err := shipping.CalculateInTx(evalCtx, q, s.deps.db.Log, cfg.Shipping, shipIn)
				if err != nil {
					return sessionUpdatePlan{}, err
				}
				shipAmount = calc.ShippingAmount
			}
		}
	}

	if cfg.Tax.Mode == billing.TaxModeExternal && !currency.IsUnitCode(models.DerefStr(row.Currency)) {
		taxIn, err := buildSessionTaxInput(ctx, s.deps.db, q, merchantID, custID, row, lines, prodMap, refs, dest, shipAmount, cfg.Shipping, !forceRequote && dest == nil)
		if err != nil {
			return sessionUpdatePlan{}, err
		}
		taxCalc, err := tax.Calculate(ctx, nil, s.deps.db.Log, cfg.Tax, s.deps.db.TaxCalculator(), taxIn)
		if err != nil {
			return sessionUpdatePlan{}, err
		}
		plan.taxPre = &tax.Precomputed{
			Fingerprint: tax.InputFingerprint(taxIn),
			Calculation: taxCalc,
		}
	}
	_ = normBillIn
	return plan, nil
}

func (s *Service) commitSessionUpdate(
	ctx context.Context,
	merchantID uuid.UUID,
	in UpdateSessionInput,
	normShipIn, normBillIn *billing.ShippingAddress,
	plan sessionUpdatePlan,
	cfg *models.MerchantConfiguration,
	forceRequote bool,
) (*Session, error) {
	var committed *Session
	err := s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := s.deps.db.NewWithPgxTx(tx)
		q := txDB.Gen(ctx)
		now := s.now()

		// Read first to determine lock order (customer -> checkout_session).
		initial, err := q.GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: merchantID, ID: in.ID.UUID()})
		if db.IsNotFound(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := checkSessionEditable(initial, in, now); err != nil {
			return err
		}
		custID := effectiveUpdateCustomer(initial, in)
		if custID != uuid.Nil {
			if in.BindCustomerID != uuid.Nil && initial.CustomerID == nil {
				if err := db.EnsureCustomerRowQ(ctx, q, merchantID, custID); err != nil {
					return err
				}
			}
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: custID}); err != nil {
				return err
			}
		}
		row, err := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: merchantID, ID: in.ID.UUID()})
		if db.IsNotFound(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := checkSessionEditable(row, in, now); err != nil {
			return err
		}
		lines, err := q.ListCheckoutSessionLines(ctx, gen.ListCheckoutSessionLinesParams{MerchantID: merchantID, CheckoutSessionID: row.ID})
		if err != nil {
			return err
		}

		// Bind customer onto pre-login merchant checkout session if requested.
		boundCustomerNow := false
		if in.BindCustomerID != uuid.Nil && row.CustomerID == nil {
			var kind *string
			var number *int32
			if !invoices.InMerchantUnit(models.DerefStr(row.Currency)) {
				k, n, err := invoices.CheckoutCustomerHistory(ctx, q, merchantID, custID, now)
				if err != nil {
					return err
				}
				kind, number = &k, &n
			}
			bound, err := q.BindCheckoutSessionCustomer(ctx, gen.BindCheckoutSessionCustomerParams{
				MerchantID:     merchantID,
				ID:             row.ID,
				CustomerID:     custID,
				CustomerType:   kind,
				PurchaseNumber: number,
				Now:            now,
			})
			if err != nil {
				return err
			}
			row = bound
			boundCustomerNow = true
			if err := s.deps.invoices.CheckoutStillBuyable(ctx, q, row, lines, now); err != nil {
				return err
			}
		}

		prodMap, refs, err := loadSessionLineProducts(ctx, q, merchantID, lines)
		if err != nil {
			return err
		}
		freeShippingCoupon, err := sessionHasFreeShippingDiscount(ctx, q, merchantID, row.DiscountID)
		if err != nil {
			return err
		}
		var autoApplied *discounts.Applied
		if boundCustomerNow && row.DiscountID == nil {
			candidates, cerr := sessionDiscountCandidates(ctx, q, merchantID, lines, prodMap)
			if cerr != nil {
				return cerr
			}
			applied, derr := discounts.SelectCustomerDiscount(ctx, q, merchantID, custID, models.DerefStr(row.Currency), candidates, now, true)
			if derr != nil {
				return derr
			}
			if applied != nil {
				autoApplied = applied
				dID := applied.Discount.ID
				row.DiscountID = &dID
				if applied.Code != nil {
					cID := applied.Code.ID
					row.DiscountCodeID = &cID
				}
				amt := applied.Allocation.DiscountAmount
				row.DiscountAmount = &amt
				for i := range lines {
					if i < len(applied.Allocation.LineDiscounts) {
						lines[i].DiscountAmount = applied.Allocation.LineDiscounts[i]
					}
				}
				freeShippingCoupon = applied.Discount.Kind == string(billing.DiscountKindFreeShipping)
			}
		}
		shipLines, hasShippable := buildSessionShippingLines(lines, prodMap, refs)
		dest, addressChanged, err := resolveSessionUpdateDestination(ctx, q, merchantID, custID, row, normShipIn, in.ShippingAddressID, hasShippable)
		if err != nil {
			return err
		}
		billAddr := shipping.ParseStoredAddress(row.BillingAddress)
		if normBillIn != nil {
			billAddr = normBillIn
		}
		if cfg == nil {
			cfg, err = invoices.LoadMerchantPricingConfig(ctx, txDB)
			if err != nil {
				return err
			}
		}

		var shipCalc *shipping.Calculation
		if hasShippable {
			cachedOpts := shipping.ParseStoredOptions(row.ShippingOptions)
			prevSnap := shipping.ParseStoredSnapshot(row.ShippingOption)
			quoteFresh := invoices.ShippingQuoteFresh(cachedOpts, row.ShippingQuoteExpiresAt, now, freeShippingCoupon, forceRequote, autoApplied != nil)
			selID, selCode := pickTargetSelection(in.ShippingOptionID, in.ShippingOptionCode, prevSnap, addressChanged, forceRequote || autoApplied != nil)
			if !addressChanged && quoteFresh && dest != nil {
				selected, err := shipping.SelectFromCachedOptions(cfg.Shipping, cachedOpts, selID, selCode, true)
				if err != nil {
					return err
				}
				var shipAmt int64
				if selected != nil {
					shipAmt = selected.Amount
				}
				shipCalc = &shipping.Calculation{
					RequiresShipping: true,
					Provider:         billing.ShippingProvider(row.ShippingProvider),
					QuoteID:          row.ShippingQuoteID,
					ExpiresAt:        row.ShippingQuoteExpiresAt,
					Destination:      dest,
					Options:          cachedOpts,
					Selected:         selected,
					ShippingAmount:   shipAmt,
				}
			} else {
				shipIn := buildSessionShippingInput(merchantID, custID, row, dest, shipLines, cfg.AccountingTimezone, selID, selCode, now, !forceRequote, freeShippingCoupon)
				shipCalc, err = shipping.CalculateInTx(ctx, q, txDB.Log, cfg.Shipping, shipIn)
				if err != nil {
					return err
				}
			}
		} else {
			shipCalc = &shipping.Calculation{
				RequiresShipping: row.CollectShipping,
				Provider:         billing.ShippingProviderNone,
				Destination:      dest,
			}
		}

		taxIn, err := buildSessionTaxInput(ctx, txDB, q, merchantID, custID, row, lines, prodMap, refs, dest, shipCalc.ShippingAmount, cfg.Shipping, !forceRequote && dest == nil)
		if err != nil {
			return err
		}
		taxCalc, err := tax.CalculateInTx(ctx, q, txDB.Log, cfg.Tax, taxIn)
		if err != nil {
			return err
		}

		subtotal := models.DerefInt64(row.Subtotal)
		discountAmt := models.DerefInt64(row.DiscountAmount)
		newTotal := subtotal - discountAmt + shipCalc.ShippingAmount + taxCalc.TaxAmount
		if newTotal < 0 {
			newTotal = 0
		}

		cols, err := invoices.PersistedPricingColsFromCalculations(shipCalc, taxCalc, dest, billAddr)
		if err != nil {
			return err
		}

		for i := range lines {
			pos := int(lines[i].Position)
			lines[i].TaxAmount = taxCalc.LineTaxAmounts[pos]
			lines[i].TaxInclusiveAmount = taxCalc.LineInclusiveTax[pos]
		}
		newCredited := row.CreditedAmount
		if row.CustomerID != nil {
			newCredited, err = previewFiatCredit(ctx, q, merchantID, *row.CustomerID, models.DerefStr(row.Currency), checkoutSessionAllocations(newTotal, lines), now)
			if err != nil {
				return err
			}
		}

		updated, err := q.UpdateOpenCheckoutSessionShipping(ctx, gen.UpdateOpenCheckoutSessionShippingParams{
			MerchantID:             merchantID,
			ID:                     row.ID,
			DiscountID:             row.DiscountID,
			DiscountCodeID:         row.DiscountCodeID,
			DiscountAmount:         discountAmt,
			ShippingAddress:        cols.ShippingAddress,
			BillingAddress:         cols.BillingAddress,
			ShippingOptions:        cols.ShippingOptions,
			ShippingOption:         cols.ShippingOption,
			ShippingAmount:         cols.ShippingAmount,
			ShippingProvider:       cols.ShippingProvider,
			ShippingQuoteID:        cols.ShippingQuoteID,
			ShippingQuoteExpiresAt: cols.ShippingQuoteExpiresAt,
			TaxAmount:              taxCalc.TaxAmount,
			TaxInclusiveAmount:     taxCalc.TaxInclusiveAmount,
			TaxProvider:            cols.TaxProvider,
			TaxProviderKey:         cols.TaxProviderKey,
			TaxBehavior:            cols.TaxBehavior,
			TaxValuation:           cols.TaxValuation,
			TaxCalculationID:       cols.TaxCalculationID,
			TaxAddress:             cols.TaxAddress,
			TaxExempt:              cols.TaxExempt,
			CustomerTaxID:          cols.CustomerTaxID,
			Total:                  newTotal,
			CreditedAmount:         newCredited,
			Now:                    now,
		})
		if err != nil {
			return err
		}

		if autoApplied != nil {
			for _, line := range lines {
				if err := q.UpdateCheckoutSessionLineDiscount(ctx, gen.UpdateCheckoutSessionLineDiscountParams{
					MerchantID:        merchantID,
					CheckoutSessionID: row.ID,
					Position:          line.Position,
					DiscountAmount:    line.DiscountAmount,
				}); err != nil {
					return err
				}
			}
			if err := discounts.Reserve(ctx, q, merchantID, row.ID, custID, autoApplied, now); err != nil {
				return err
			}
		}

		for _, line := range lines {
			pos := int(line.Position)
			if err := q.UpdateCheckoutSessionLineTax(ctx, gen.UpdateCheckoutSessionLineTaxParams{
				MerchantID:         merchantID,
				CheckoutSessionID:  row.ID,
				Position:           line.Position,
				TaxAmount:          taxCalc.LineTaxAmounts[pos],
				TaxInclusiveAmount: taxCalc.LineInclusiveTax[pos],
			}); err != nil {
				return err
			}
		}
		if err := q.DeleteCheckoutSessionTaxLines(ctx, gen.DeleteCheckoutSessionTaxLinesParams{
			MerchantID:        merchantID,
			CheckoutSessionID: row.ID,
		}); err != nil {
			return err
		}
		var storedTaxLines []gen.BillingCheckoutSessionTaxLine
		if len(taxCalc.Lines) > 0 {
			storedTaxLines = make([]gen.BillingCheckoutSessionTaxLine, 0, len(taxCalc.Lines))
		}
		for _, tl := range taxCalc.Lines {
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
			tp := gen.CreateCheckoutSessionTaxLineParams{
				MerchantID:        merchantID,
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
			}
			if err := q.CreateCheckoutSessionTaxLine(ctx, tp); err != nil {
				return err
			}
			storedTaxLines = append(storedTaxLines, gen.BillingCheckoutSessionTaxLine{
				MerchantID:        tp.MerchantID,
				CheckoutSessionID: tp.CheckoutSessionID,
				Position:          tp.Position,
				LinePosition:      tp.LinePosition,
				DisplayName:       tp.DisplayName,
				Jurisdiction:      tp.Jurisdiction,
				TaxType:           tp.TaxType,
				RatePpm:           tp.RatePpm,
				Inclusive:         tp.Inclusive,
				TaxableAmount:     tp.TaxableAmount,
				TaxAmount:         tp.TaxAmount,
				TaxabilityReason:  tp.TaxabilityReason,
				ProviderRef:       tp.ProviderRef,
			})
		}

		hasRecurring := slices.ContainsFunc(lines, func(l gen.BillingCheckoutSessionLine) bool {
			return l.BillingIntervalHours != nil || l.BillingIntervalMonths != nil
		})
		awaitingShipping := updated.CollectShipping && (dest == nil || (hasShippable && shipCalc.Selected == nil))
		paidNow := updated.CustomerID != nil && !awaitingShipping && !hasRecurring && (newTotal == 0 || invoices.InMerchantUnit(models.DerefStr(updated.Currency)))
		if paidNow {
			if !boundCustomerNow {
				if err := s.deps.invoices.CheckoutStillBuyable(ctx, q, updated, lines, now); err != nil {
					return err
				}
			}
			if _, err := s.complete(ctx, txDB, updated, nil, now); err != nil {
				return err
			}
			updated, err = q.GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: merchantID, ID: updated.ID})
			if err != nil {
				return err
			}
		}

		var reg currency.Registry
		if updated.Currency != nil && currency.IsUnitCode(*updated.Currency) {
			reg, err = merchantconfig.StoredRegistry(ctx, q, updated.MerchantID)
			if err != nil {
				return err
			}
		}
		var snap *models.DiscountSnapshot
		if autoApplied != nil {
			sCopy := autoApplied.Snapshot
			snap = &sCopy
		} else if updated.DiscountID != nil {
			snap, err = discounts.SnapshotForIDs(ctx, q, updated.MerchantID, updated.DiscountID, updated.DiscountCodeID)
			if err != nil {
				return err
			}
		}
		committed = &Session{
			BillingCheckoutSession: asOf(updated, now),
			Lines:                  lines,
			TaxLines:               storedTaxLines,
			DiscountSnapshot:       snap,
			priceReferences:        refs,
			Reg:                    reg,
		}
		return nil
	})
	_ = plan
	return committed, err
}

// UpdateDraftShipping updates shipping_address (or shipping_address_id),
// billing_address, and/or shipping option selection on the customer's draft
// cart, caching shipping options to avoid unnecessary external carrier calls.
func (s *Service) UpdateDraftShipping(ctx context.Context, customer uuid.UUID, p billing.UpdateCheckoutSessionParams) (uuid.UUID, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	if p.ShippingAddress != nil && !p.ShippingAddressID.IsZero() {
		return uuid.Nil, apperr.Invalidf("send shipping_address or shipping_address_id, not both").WithParam("shipping_address_id")
	}
	if strings.TrimSpace(p.ShippingOptionID) != "" && strings.TrimSpace(p.ShippingOptionCode) != "" {
		return uuid.Nil, apperr.Invalidf("send shipping_option_id or shipping_option_code, not both").WithParam("shipping_option_code")
	}
	var normShipIn *billing.ShippingAddress
	if p.ShippingAddress != nil {
		normShipIn, err = shipping.NormalizeAddress(p.ShippingAddress, "shipping_address")
		if err != nil {
			return uuid.Nil, err
		}
	}
	var normBillIn *billing.ShippingAddress
	if p.BillingAddress != nil {
		normBillIn, err = shipping.NormalizeAddress(p.BillingAddress, "billing_address")
		if err != nil {
			return uuid.Nil, err
		}
	}

	// Pre-read draft outside TX only when an external shipping provider is configured.
	now := s.now()
	hasExtShip, _, cfg, err := invoices.HasExternalPricing(ctx, s.deps.db)
	if err != nil {
		return uuid.Nil, err
	}
	var shipPre *shipping.Precomputed
	if hasExtShip {
		qRead := s.deps.db.Gen(ctx)
		draftRow, err := qRead.GetCheckoutDraft(ctx, gen.GetCheckoutDraftParams{MerchantID: mid.UUID(), CustomerID: customer})
		if db.IsNotFound(err) || (err == nil && draftLapsed(draftRow, now)) {
			return uuid.Nil, ErrNotFound
		}
		if err != nil {
			return uuid.Nil, err
		}
		prevAddr := shipping.ParseStoredAddress(draftRow.ShippingAddress)
		dest, addressChanged, err := resolveDraftDestination(ctx, qRead, mid.UUID(), customer, prevAddr, normShipIn, p.ShippingAddressID.UUID())
		if err != nil {
			return uuid.Nil, err
		}
		draftLines, err := draftParams(ctx, qRead, mid.UUID(), draftRow.DraftLines)
		if err != nil {
			return uuid.Nil, err
		}
		if len(draftLines) > 0 && dest != nil {
			quote, qerr := s.deps.invoices.Quote(ctx, qRead, mid.UUID(), customer, draftLines, now)
			if qerr == nil && quote.Refused() < 0 && quote.Currency != "" && quote.HasShippableLines() {
				if code := models.DerefStr(draftRow.DraftDiscountCode); code != "" {
					if applied, derr := discounts.ValidateAndPrice(ctx, qRead, mid.UUID(), customer, code, quote.Currency, invoices.DiscountCandidates(quote), now, false); derr == nil {
						quote.ApplyDiscount(applied)
					}
				} else if customer != uuid.Nil {
					if applied, derr := discounts.SelectCustomerDiscount(ctx, qRead, mid.UUID(), customer, quote.Currency, invoices.DiscountCandidates(quote), now, false); derr == nil {
						quote.ApplyDiscount(applied)
					}
				}
				cachedOpts := shipping.ParseStoredOptions(draftRow.ShippingOptions)
				wantFreeShipping := quote.Discount != nil && quote.Discount.Kind == string(billing.DiscountKindFreeShipping)
				quoteFresh := invoices.ShippingQuoteFresh(cachedOpts, draftRow.ShippingQuoteExpiresAt, now, wantFreeShipping, false, false)
				if addressChanged || !quoteFresh {
					prevSnap := shipping.ParseStoredSnapshot(draftRow.ShippingOption)
					selID, selCode := pickTargetSelection(p.ShippingOptionID, p.ShippingOptionCode, prevSnap, addressChanged, false)
					shipOpts := invoices.QuoteShippingOptions{
						CollectShipping:       true,
						ShippingAddress:       dest,
						SelectedOptionID:      selID,
						SelectedCode:          selCode,
						AllowMissingAddress:   true,
						AllowMissingSelection: true,
						Now:                   now,
						Config:                cfg,
					}
					shipPre, err = invoices.PrecomputeQuoteExternalShipping(ctx, s.deps.db, mid.UUID(), customer, quote, shipOpts)
					if err != nil {
						return uuid.Nil, err
					}
				}
			}
		}
	}

	var id uuid.UUID
	txCtx := shipping.WithPrecomputed(ctx, shipPre)
	err = s.deps.db.MerchantTx(txCtx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := s.deps.db.NewWithPgxTx(tx)
		q := txDB.Gen(ctx)
		now := s.now()
		row, err := q.LockCheckoutDraft(ctx, gen.LockCheckoutDraftParams{MerchantID: mid.UUID(), CustomerID: customer})
		if db.IsNotFound(err) || (err == nil && draftLapsed(row, now)) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		prevShipAddr := shipping.ParseStoredAddress(row.ShippingAddress)
		dest, addressChanged, err := resolveDraftDestination(ctx, q, mid.UUID(), customer, prevShipAddr, normShipIn, p.ShippingAddressID.UUID())
		if err != nil {
			return err
		}
		billAddr := shipping.ParseStoredAddress(row.BillingAddress)
		if normBillIn != nil {
			billAddr = normBillIn
		}
		cachedOpts := shipping.ParseStoredOptions(row.ShippingOptions)
		prevSnap := shipping.ParseStoredSnapshot(row.ShippingOption)
		quoteID := row.ShippingQuoteID
		quoteExpiresAt := row.ShippingQuoteExpiresAt
		var nextOpts []shipping.QuotedOption
		var nextSnap *shipping.StoredSnapshot

		lines, err := draftParams(ctx, q, mid.UUID(), row.DraftLines)
		if err != nil {
			return err
		}
		if len(lines) > 0 && dest != nil {
			quote, qerr := s.deps.invoices.Quote(ctx, q, mid.UUID(), customer, lines, now)
			if qerr != nil {
				return qerr
			}
			if quote.Refused() < 0 && quote.Currency != "" && quote.HasShippableLines() {
				if code := models.DerefStr(row.DraftDiscountCode); code != "" {
					if applied, derr := discounts.ValidateAndPrice(ctx, q, mid.UUID(), customer, code, quote.Currency, invoices.DiscountCandidates(quote), now, false); derr == nil {
						quote.ApplyDiscount(applied)
					}
				} else if customer != uuid.Nil {
					if applied, derr := discounts.SelectCustomerDiscount(ctx, q, mid.UUID(), customer, quote.Currency, invoices.DiscountCandidates(quote), now, false); derr == nil {
						quote.ApplyDiscount(applied)
					}
				}
				selID, selCode := pickTargetSelection(p.ShippingOptionID, p.ShippingOptionCode, prevSnap, addressChanged, false)
				wantFreeShipping := quote.Discount != nil && quote.Discount.Kind == string(billing.DiscountKindFreeShipping)
				quoteFresh := invoices.ShippingQuoteFresh(cachedOpts, row.ShippingQuoteExpiresAt, now, wantFreeShipping, false, false)
				if !addressChanged && quoteFresh {
					selected, err := shipping.SelectFromCachedOptions(cfg.Shipping, cachedOpts, selID, selCode, true)
					if err != nil {
						return err
					}
					nextOpts = cachedOpts
					if selected != nil {
						provider := billing.ShippingProviderManual
						if prevSnap != nil && prevSnap.Provider != "" {
							provider = prevSnap.Provider
						} else if cfg.Shipping.Mode == billing.ShippingModeExternal {
							provider = billing.ShippingProviderExternal
						}
						nextSnap = &shipping.StoredSnapshot{
							Provider:     provider,
							QuoteID:      quoteID,
							QuotedOption: *selected,
						}
					}
				} else {
					shipOpts := invoices.QuoteShippingOptions{
						CollectShipping:       true,
						ShippingAddress:       dest,
						SelectedOptionID:      selID,
						SelectedCode:          selCode,
						AllowMissingAddress:   true,
						AllowMissingSelection: true,
						Now:                   now,
					}
					if err := invoices.CalculateQuoteShipping(ctx, txDB, q, mid.UUID(), customer, quote, shipOpts); err != nil {
						return err
					}
					nextOpts = quote.ShippingOptions
					quoteID = quote.ShippingQuoteID
					quoteExpiresAt = quote.ShippingQuoteExpiresAt
					if quote.ShippingOption != nil {
						nextSnap = &shipping.StoredSnapshot{
							Provider:     quote.ShippingProvider,
							QuoteID:      quote.ShippingQuoteID,
							QuotedOption: *quote.ShippingOption,
						}
					}
				}
			}
		} else if !addressChanged {
			nextOpts = cachedOpts
			nextSnap = prevSnap
		}

		shipAddrRaw, err := shipping.MarshalOptionalJSON(dest)
		if err != nil {
			return err
		}
		billAddrRaw, err := shipping.MarshalOptionalJSON(billAddr)
		if err != nil {
			return err
		}
		shipOptsRaw, err := shipping.MarshalOptionalJSON(nextOpts)
		if err != nil {
			return err
		}
		shipOptRaw, err := shipping.MarshalOptionalJSON(nextSnap)
		if err != nil {
			return err
		}
		id = row.ID
		return q.SetCheckoutDraftShipping(ctx, gen.SetCheckoutDraftShippingParams{
			MerchantID:             mid.UUID(),
			ID:                     row.ID,
			ShippingAddress:        shipAddrRaw,
			BillingAddress:         billAddrRaw,
			ShippingOptions:        shipOptsRaw,
			ShippingOption:         shipOptRaw,
			ShippingQuoteID:        quoteID,
			ShippingQuoteExpiresAt: quoteExpiresAt,
			ExpiresAt:              now.Add(retention.CheckoutDrafts),
			Now:                    now,
		})
	})
	return id, err
}

func checkSessionEditable(row gen.BillingCheckoutSession, in UpdateSessionInput, now time.Time) error {
	if in.CustomerScope != uuid.Nil {
		if row.CustomerID == nil || *row.CustomerID != in.CustomerScope {
			return ErrNotFound
		}
	} else if !in.AllowUnbound {
		return ErrNotFound
	}
	if row.Status != string(billing.CheckoutSessionOpen) || row.PaymentStatus != string(billing.PaymentIntentRequiresPaymentMethod) || !row.ExpiresAt.After(now) {
		return ErrNotPayable
	}
	if in.BindCustomerID != uuid.Nil {
		if row.Origin != string(billing.CheckoutSessionOriginMerchant) {
			return apperr.New(http.StatusConflict, billing.CodeResourceConflict, "Only merchant checkout sessions can bind a customer.")
		}
		if row.CustomerID != nil && *row.CustomerID != in.BindCustomerID {
			return apperr.New(http.StatusConflict, billing.CodeResourceConflict, "Checkout session is already bound to another customer.")
		}
	}
	return nil
}

func effectiveUpdateCustomer(row gen.BillingCheckoutSession, in UpdateSessionInput) uuid.UUID {
	if row.CustomerID != nil && *row.CustomerID != uuid.Nil {
		return *row.CustomerID
	}
	return in.BindCustomerID
}

func resolveSessionUpdateDestination(
	ctx context.Context,
	q *gen.Queries,
	merchantID, customerID uuid.UUID,
	row gen.BillingCheckoutSession,
	normShipIn *billing.ShippingAddress,
	addressID uuid.UUID,
	hasShippable bool,
) (*billing.ShippingAddress, bool, error) {
	prev := shipping.ParseStoredAddress(row.ShippingAddress)
	if normShipIn != nil {
		return normShipIn, !shippingAddressesEqual(prev, normShipIn), nil
	}
	if addressID != uuid.Nil {
		if customerID == uuid.Nil {
			return nil, false, apperr.Invalidf("shipping_address_id requires a bound customer").WithParam("shipping_address_id")
		}
		resolved, err := shipping.ResolveCustomerAddress(ctx, q, merchantID, customerID, addressID)
		if err != nil {
			return nil, false, err
		}
		return resolved, !shippingAddressesEqual(prev, resolved), nil
	}
	if prev == nil && customerID != uuid.Nil && (row.CollectShipping || hasShippable) {
		def, err := shipping.LoadDefaultCustomerAddress(ctx, q, merchantID, customerID)
		if err != nil {
			return nil, false, err
		}
		if def != nil {
			return def, true, nil
		}
	}
	return prev, false, nil
}

func resolveDraftDestination(
	ctx context.Context,
	q *gen.Queries,
	merchantID, customerID uuid.UUID,
	prev, normShipIn *billing.ShippingAddress,
	addressID uuid.UUID,
) (*billing.ShippingAddress, bool, error) {
	if normShipIn != nil {
		return normShipIn, !shippingAddressesEqual(prev, normShipIn), nil
	}
	if addressID != uuid.Nil {
		resolved, err := shipping.ResolveCustomerAddress(ctx, q, merchantID, customerID, addressID)
		if err != nil {
			return nil, false, err
		}
		return resolved, !shippingAddressesEqual(prev, resolved), nil
	}
	if prev == nil && customerID != uuid.Nil {
		def, err := shipping.LoadDefaultCustomerAddress(ctx, q, merchantID, customerID)
		if err != nil {
			return nil, false, err
		}
		if def != nil {
			return def, true, nil
		}
	}
	return prev, false, nil
}

func pickTargetSelection(reqID, reqCode string, prev *shipping.StoredSnapshot, addressChanged, forceRequote bool) (optionID, code string) {
	if id := strings.TrimSpace(reqID); id != "" {
		return id, ""
	}
	if c := strings.TrimSpace(reqCode); c != "" {
		return "", c
	}
	if prev == nil {
		return "", ""
	}
	if addressChanged || forceRequote {
		// Preserve previously selected speed code across address switch or quote
		// expiry refresh; if unavailable in the new quote, selectOption falls
		// back to merchant default selection.
		return "", prev.Code
	}
	return prev.OptionID, prev.Code
}

func shippingAddressesEqual(a, b *billing.ShippingAddress) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func loadSessionLineProducts(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, lines []gen.BillingCheckoutSessionLine) (map[uuid.UUID]*models.Product, map[uuid.UUID]billing.PriceID, error) {
	prodIDs := make([]uuid.UUID, 0, len(lines))
	priceIDs := make([]uuid.UUID, 0, len(lines))
	for _, l := range lines {
		prodIDs = append(prodIDs, l.ProductID)
		priceIDs = append(priceIDs, l.PriceID)
	}
	prodRows, err := q.ListProductsByIDs(ctx, gen.ListProductsByIDsParams{MerchantID: merchantID, Ids: prodIDs})
	if err != nil {
		return nil, nil, err
	}
	prodMap := make(map[uuid.UUID]*models.Product, len(prodRows))
	for _, r := range prodRows {
		p, err := models.ProductFromGen(r)
		if err != nil {
			return nil, nil, err
		}
		prodMap[p.ID] = p
	}
	refs, err := db.PriceReferences(ctx, q, priceIDs)
	if err != nil {
		return nil, nil, err
	}
	return prodMap, refs, nil
}

func buildSessionShippingLines(lines []gen.BillingCheckoutSessionLine, prodMap map[uuid.UUID]*models.Product, refs map[uuid.UUID]billing.PriceID) ([]shipping.LineInput, bool) {
	out := make([]shipping.LineInput, 0, len(lines))
	hasShippable := false
	for _, l := range lines {
		prod := prodMap[l.ProductID]
		var profile string
		var spec *catalog.ShippingSpec
		if prod != nil {
			profile = strings.TrimSpace(models.DerefStr(prod.ShippingProfile))
			spec = prod.ShippingSpec
		}
		if profile != "" {
			hasShippable = true
		}
		qty := 1
		if l.Quantity != nil && *l.Quantity > 0 {
			qty = int(*l.Quantity)
		}
		out = append(out, shipping.LineInput{
			Position:        int(l.Position),
			ProductID:       l.ProductID,
			PriceID:         refs[l.PriceID],
			ShippingProfile: profile,
			ShippingSpec:    spec,
			Description:     l.Description,
			Quantity:        qty,
			Amount:          l.Amount,
			DiscountAmount:  l.DiscountAmount,
		})
	}
	return out, hasShippable
}

func sessionHasFreeShippingDiscount(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, discountID *uuid.UUID) (bool, error) {
	if discountID == nil {
		return false, nil
	}
	d, err := q.GetDiscount(ctx, gen.GetDiscountParams{MerchantID: merchantID, ID: *discountID})
	if db.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return d.Kind == string(billing.DiscountKindFreeShipping), nil
}

func sessionDiscountCandidates(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, lines []gen.BillingCheckoutSessionLine, prodMap map[uuid.UUID]*models.Product) ([]discounts.PriceCandidate, error) {
	priceIDs := make([]uuid.UUID, 0, len(lines))
	for _, l := range lines {
		priceIDs = append(priceIDs, l.PriceID)
	}
	priceRows, err := q.ListPricesWithProductByIDs(ctx, gen.ListPricesWithProductByIDsParams{MerchantID: merchantID, Ids: priceIDs})
	if err != nil {
		return nil, err
	}
	priceByID := make(map[uuid.UUID]*models.Price, len(priceRows))
	for _, r := range priceRows {
		p, perr := models.PriceFromGen(r.BillingPrice)
		if perr != nil {
			return nil, perr
		}
		priceByID[p.ID] = p
	}
	out := make([]discounts.PriceCandidate, len(lines))
	for i, l := range lines {
		prod := prodMap[l.ProductID]
		price := priceByID[l.PriceID]
		cand := discounts.PriceCandidate{
			ProductID: l.ProductID,
			PriceID:   l.PriceID,
			Amount:    l.Amount,
			Credit:    len(l.CreditGrant) > 0,
		}
		if price != nil {
			cand.Recurring = price.IsRecurring()
			cand.ProviderOwned = price.ProviderOwned
		}
		if prod != nil {
			cand.Shippable = prod.ShippingProfile != nil && strings.TrimSpace(*prod.ShippingProfile) != ""
		}
		out[i] = cand
	}
	return out, nil
}

func buildSessionShippingInput(
	merchantID, customerID uuid.UUID,
	row gen.BillingCheckoutSession,
	dest *billing.ShippingAddress,
	lines []shipping.LineInput,
	timezone, selectedOptionID, selectedCode string,
	now time.Time,
	allowMissing bool,
	freeShippingCoupon bool,
) shipping.Input {
	var custPtr *uuid.UUID
	if customerID != uuid.Nil {
		c := customerID
		custPtr = &c
	}
	return shipping.Input{
		MerchantID:            merchantID,
		CustomerID:            custPtr,
		Currency:              models.DerefStr(row.Currency),
		Destination:           dest,
		Subtotal:              models.DerefInt64(row.Subtotal),
		DiscountAmount:        models.DerefInt64(row.DiscountAmount),
		FreeShippingCoupon:    freeShippingCoupon,
		SelectedOptionID:      selectedOptionID,
		SelectedCode:          selectedCode,
		Lines:                 lines,
		Timezone:              timezone,
		Now:                   now,
		AllowMissingAddress:   allowMissing,
		AllowMissingSelection: allowMissing,
	}
}

func buildSessionTaxInput(
	ctx context.Context,
	d *db.DB,
	q *gen.Queries,
	merchantID, customerID uuid.UUID,
	row gen.BillingCheckoutSession,
	lines []gen.BillingCheckoutSessionLine,
	prodMap map[uuid.UUID]*models.Product,
	refs map[uuid.UUID]billing.PriceID,
	shipAddr *billing.ShippingAddress,
	shippingAmount int64,
	shipSettings billing.ShippingSettings,
	allowMissingAddress bool,
) (tax.Input, error) {
	var (
		custAddr  *billing.TaxAddress
		custTaxID *billing.TaxID
		exempt    = billing.TaxExemptNone
		custName  string
		custEmail string
	)
	if customerID != uuid.Nil {
		if cust, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: merchantID, ID: customerID}); err == nil {
			custAddr = tax.ParseStoredAddress(cust.TaxAddress)
			custTaxID = tax.TaxIDFromCustomer(cust.TaxIDType, cust.TaxIDValue)
			if e := billing.TaxExempt(cust.TaxExempt); e.Valid() {
				exempt = e
			}
		} else if !db.IsNotFound(err) {
			return tax.Input{}, err
		}
		custName, custEmail = tax.LoadCustomerContact(ctx, q, merchantID, customerID)
	}
	effectiveAddr := tax.AddressFromShipping(shipAddr)
	if effectiveAddr == nil {
		effectiveAddr = tax.ParseStoredAddress(row.TaxAddress)
	}
	if effectiveAddr == nil {
		effectiveAddr = custAddr
	}
	taxLines := make([]tax.LineInput, 0, len(lines))
	for _, l := range lines {
		taxable := l.Amount - l.DiscountAmount
		if taxable < 0 {
			taxable = 0
		}
		qty := 1
		if l.Quantity != nil && *l.Quantity > 0 {
			qty = int(*l.Quantity)
		}
		var taxCode, productKey string
		if prod := prodMap[l.ProductID]; prod != nil {
			taxCode = models.DerefStr(prod.TaxCode)
			productKey = prod.Key
		}
		taxLines = append(taxLines, tax.LineInput{
			Position:      int(l.Position),
			ProductID:     l.ProductID,
			ProductKey:    productKey,
			PriceID:       refs[l.PriceID],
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
		MerchantID:          merchantID,
		CustomerID:          customerID,
		Currency:            models.DerefStr(row.Currency),
		CustomerIP:          tax.CustomerIPFromContext(ctx),
		CustomerName:        custName,
		CustomerEmail:       custEmail,
		Valuator:            valuator,
		Address:             effectiveAddr,
		CustomerTaxID:       custTaxID,
		TaxExempt:           exempt,
		Lines:               taxLines,
		ShippingAmount:      shippingAmount,
		ShippingTaxable:     shipSettings.Taxable,
		ShippingTaxCode:     shipSettings.TaxCode,
		AllowMissingAddress: allowMissingAddress,
	}, nil
}
