package subscriptions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// RenewalTerms is the accepted local effect of one recurring charge. It is
// internal persisted intent data, not a caller-supplied catalog override.
// Preparation reads the subscription, its price version and its pending
// change before admission; settlement consumes these facts without
// reinterpreting a subsequently edited catalog.
type RenewalTerms struct {
	Rail                  models.Rail                 `json:"rail,omitempty"`
	ProviderAccessDefault bool                        `json:"provider_access_default,omitempty"`
	AccessDurationHours   *int                        `json:"access_duration_hours"`
	CreditGrant           *models.CreditGrantSnapshot `json:"credit_grant,omitempty"`
	PSPID                 uuid.UUID                   `json:"psp_id"`
	SubscriptionID        uuid.UUID                   `json:"subscription_id"`
	CustomerID            uuid.UUID                   `json:"customer_id"`
	FromPriceID           uuid.UUID                   `json:"from_price_id"`
	FromProductID         uuid.UUID                   `json:"from_product_id"`
	PriceID               uuid.UUID                   `json:"price_id"`
	ProductID             uuid.UUID                   `json:"product_id"`
	ProductName           string                      `json:"product_name"`
	// Quantity is the seats of a per-seat price, nil otherwise; Amount is the
	// total to bill (Subtotal - DiscountAmount + TaxAmount).
	Quantity                *int                     `json:"quantity,omitempty"`
	Subtotal                int64                    `json:"subtotal,omitempty,string"`
	DiscountAmount          int64                    `json:"discount_amount,omitempty,string"`
	TaxAmount               int64                    `json:"tax_amount,omitempty,string"`
	TaxInclusiveAmount      int64                    `json:"tax_inclusive_amount,omitempty,string"`
	Amount                  int64                    `json:"amount,string"`
	SubscriptionDiscountID  *uuid.UUID               `json:"subscription_discount_id,omitempty"`
	DiscountID              *uuid.UUID               `json:"discount_id,omitempty"`
	DiscountCodeID          *uuid.UUID               `json:"discount_code_id,omitempty"`
	DiscountSnapshot        *models.DiscountSnapshot `json:"discount_snapshot,omitempty"`
	TaxProvider             billing.TaxProvider      `json:"tax_provider,omitempty"`
	TaxCalculationID        *string                  `json:"tax_calculation_id,omitempty"`
	TaxAddress              *billing.TaxAddress      `json:"tax_address,omitempty"`
	TaxExempt               billing.TaxExempt        `json:"tax_exempt,omitempty"`
	CustomerTaxID           *billing.TaxID           `json:"customer_tax_id,omitempty"`
	TaxLines                []tax.CalculatedTaxLine  `json:"tax_lines,omitempty"`
	Currency                string                   `json:"currency"`
	PeriodStart             time.Time                `json:"period_start"`
	PeriodEnd               time.Time                `json:"period_end"`
	RecurringIntervalMonths *int                     `json:"recurring_interval_months,omitempty"`
	CalendarAnchor          *time.Time               `json:"calendar_anchor,omitempty"`
	CalendarAccessDefault   bool                     `json:"calendar_access_default,omitempty"`
	// ScheduledChangeAt names the pending change this renewal applies: when
	// it was scheduled.
	ScheduledChangeAt *time.Time `json:"scheduled_change_at,omitempty"`
	// PriceMigrationID is the price migration whose move this renewal makes.
	PriceMigrationID *uuid.UUID `json:"price_migration_id,omitempty"`
}

// GrossAmount is the pre-discount renewal subtotal.
func (t RenewalTerms) GrossAmount() int64 {
	if t.Subtotal > 0 {
		return t.Subtotal
	}
	return t.Amount + t.DiscountAmount - t.TaxAmount
}

// UnitAmount is the pre-discount price of one seat.
func (t RenewalTerms) UnitAmount() int64 { return t.GrossAmount() / int64(SeatCount(t.Quantity)) }

func (t RenewalTerms) Validate() error {
	if err := t.CreditGrant.Validate(); err != nil {
		return err
	}
	if credit := t.CreditGrant; credit != nil && (credit.Currency != t.Currency && !currency.IsUnitCode(credit.Currency) || !credit.StartsAt.IsZero() || credit.ExpiresAt != nil) {
		return errors.New("renewal credit promise contradicts its currency or already has delivery dates")
	}
	if t.RecurringIntervalMonths != nil {
		if t.CalendarAnchor == nil {
			return errors.New("calendar renewal has no original anchor")
		}
		end, err := calendarutil.NextBoundary(*t.CalendarAnchor, t.PeriodStart, *t.RecurringIntervalMonths)
		if err != nil || !end.Equal(t.PeriodEnd) {
			return errors.New("calendar renewal contradicts its original anchor")
		}
		if t.CalendarAccessDefault && (t.AccessDurationHours == nil || *t.AccessDurationHours != int(t.PeriodEnd.Sub(t.PeriodStart)/time.Hour)) {
			return errors.New("calendar renewal access does not match its accepted period")
		}
	} else if t.CalendarAnchor != nil || t.CalendarAccessDefault {
		return errors.New("calendar anchor requires a calendar cadence")
	}
	if err := validateAccessChoice(t.AccessDurationHours, t.ProviderAccessDefault); err != nil {
		return err
	}
	gross := t.GrossAmount()
	if t.PSPID == uuid.Nil || t.SubscriptionID == uuid.Nil || t.CustomerID == uuid.Nil || t.FromPriceID == uuid.Nil || t.FromProductID == uuid.Nil || t.PriceID == uuid.Nil || t.ProductID == uuid.Nil || gross <= 0 || t.DiscountAmount < 0 || t.DiscountAmount > gross || t.TaxAmount < 0 || t.TaxInclusiveAmount < 0 || t.Amount != gross-t.DiscountAmount+t.TaxAmount || t.PeriodStart.IsZero() || !t.PeriodEnd.After(t.PeriodStart) {
		return errors.New("renewal terms are incomplete")
	}
	if t.Currency != strings.ToUpper(strings.TrimSpace(t.Currency)) {
		return errors.New("renewal currency must be canonical")
	}
	if t.Quantity != nil && *t.Quantity < 1 || gross%int64(SeatCount(t.Quantity)) != 0 {
		return errors.New("renewal seats contradict its amount")
	}
	if t.Rail == models.RailSolana {
		if err := moneyutil.ValidateCurrency(t.Currency); err != nil {
			return err
		}
	} else if _, err := moneyutil.NativeToRailMinorExact(t.Currency, t.Amount); err != nil {
		return fmt.Errorf("renewal amount: %w", err)
	}
	if t.PriceMigrationID != nil && *t.PriceMigrationID == uuid.Nil {
		return errors.New("renewal names an empty price migration")
	}
	if t.ScheduledChangeAt != nil && t.PriceMigrationID != nil {
		return errors.New("renewal applies a scheduled change and a price migration")
	}
	return nil
}

// PrepareRenewalTerms must run under the admission transaction's subscription
// lock. It does not mutate the subscription or mark a scheduled change applied:
// those effects belong to settlement of the accepted charge.
//
// A renewal bills the subscription's price version (immutable: a terms edit
// writes the next version) for its seats. An engine renewal on its own price
// also keeps the name and credit promise its customer accepted, which every
// paid period's invoice line carries forward, and a calendar cadence counts
// from its stored anchor; a due plan change or price migration takes the new
// price's as they stand, its new calendar cadence counting from this renewal.
func PrepareRenewalTerms(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) (RenewalTerms, error) {
	var terms RenewalTerms
	if d == nil || d.Pool() != nil || sub == nil || sub.CurrentPeriodEndsAt == nil {
		return terms, errors.New("renewal preparation requires a locked subscription and transaction")
	}
	terms, price, product, err := preparePreTaxRenewalTerms(ctx, d, sub, now)
	if err != nil {
		return terms, err
	}
	if sub.CollectionPolicy == models.CollectionPolicyEngine && sub.Rail != models.RailSolana {
		if err := applySubscriptionRenewalTax(ctx, d, sub, price, product, &terms); err != nil {
			return terms, fmt.Errorf("prepare renewal tax: %w", err)
		}
	}
	return terms, terms.Validate()
}

// PrecomputeRenewalExternalTax evaluates external TaxCalculator.Calculate
// outside any Postgres transaction for an engine subscription renewal so write
// transactions never hold row locks or DB connections across network I/O.
// Returns (nil, nil) when the merchant's tax mode is not external.
func PrecomputeRenewalExternalTax(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) (*tax.Precomputed, error) {
	if d == nil || sub == nil || sub.CollectionPolicy != models.CollectionPolicyEngine || sub.Rail == models.RailSolana || sub.CurrentPeriodEndsAt == nil {
		return nil, nil
	}
	cfg, ok, err := merchantconfig.NewStore(d).Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("load merchant tax settings: %w", err)
	}
	if !ok || cfg.Tax.Mode != billing.TaxModeExternal {
		return nil, nil
	}
	terms, price, product, err := preparePreTaxRenewalTerms(ctx, d, sub, now)
	if err != nil {
		return nil, nil
	}
	taxInput, err := buildRenewalTaxInput(ctx, d.Gen(ctx), sub, price, product, &terms)
	if err != nil {
		return nil, err
	}
	calc, err := tax.Calculate(ctx, nil, d.Log, cfg.Tax, d.TaxCalculator(), taxInput)
	if err != nil {
		return nil, err
	}
	return &tax.Precomputed{
		Fingerprint: tax.InputFingerprint(taxInput),
		Calculation: calc,
	}, nil
}

func preparePreTaxRenewalTerms(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) (RenewalTerms, *models.Price, *models.Product, error) {
	var terms RenewalTerms
	engine := sub.CollectionPolicy == models.CollectionPolicyEngine
	terms = RenewalTerms{
		PSPID: sub.PspID, SubscriptionID: sub.ID, CustomerID: sub.CustomerID, FromPriceID: sub.PriceID, FromProductID: sub.ProductID,
		PriceID: sub.PriceID, ProductID: sub.ProductID, PeriodStart: sub.CurrentPeriodEndsAt.UTC(), Quantity: CloneQuantity(sub.Quantity),
	}
	if change := sub.Pending; change.IsDue(now) {
		if change.FromPriceID != sub.PriceID {
			return terms, nil, nil, errors.New("renewal scheduled change contradicts the current subscription")
		}
		terms.ScheduledChangeAt = new(change.CreatedAt)
		terms.PriceID = change.PriceID
		if change.Quantity != nil {
			terms.Quantity = CloneQuantity(change.Quantity)
		}
	} else if change == nil && engine {
		// No change of its own pending: a price migration moves it at its
		// first renewal from the move's instant.
		move, err := migrationMove(ctx, d, sub)
		if err != nil {
			return terms, nil, nil, fmt.Errorf("prepare renewal price migration: %w", err)
		}
		if move != nil && move.Blocked == "" && !move.EffectiveAt.After(terms.PeriodStart) {
			terms.PriceMigrationID = &move.Migration.ID
			terms.PriceID = move.Migration.ToPriceID
		}
	}
	prices := catalog.NewPriceService(d)
	price, err := prices.GetByID(ctx, terms.PriceID)
	if err != nil {
		return terms, nil, nil, fmt.Errorf("prepare renewal price: %w", err)
	}
	moved := terms.PriceID != sub.PriceID
	var current *models.Price
	if moved && engine && price.BillingIntervalMonths != nil {
		current, err = prices.GetByID(ctx, sub.PriceID)
		if err != nil {
			return terms, nil, nil, fmt.Errorf("prepare renewal current price: %w", err)
		}
	}
	terms.Quantity = renewalQuantity(sub, price, terms.Quantity)
	if terms.Amount, err = SeatAmount(price.Amount, terms.Quantity); err != nil {
		return terms, nil, nil, err
	}
	terms.Subtotal = terms.Amount
	terms.ProductID, terms.Currency = price.ProductID, price.Currency
	if engine && sub.Rail != models.RailSolana {
		if err := applySubscriptionRenewalDiscount(ctx, d.Gen(ctx), sub.MerchantID, sub.ID, &terms); err != nil {
			return terms, nil, nil, fmt.Errorf("prepare renewal discount: %w", err)
		}
	}
	terms.AccessDurationHours, terms.ProviderAccessDefault = price.AccessDurationHours, price.ProviderAccessDefault
	if months := price.BillingIntervalMonths; engine && months != nil {
		// Its cadence keeps its anchor; another starts its calendar here.
		anchor := terms.PeriodStart
		if !moved || current.BillingIntervalMonths != nil && *current.BillingIntervalMonths == *months {
			if anchor, err = calendarAnchor(sub, *months); err != nil {
				return terms, nil, nil, err
			}
		}
		if err := calendarRenewal(&terms, anchor, *months, price.AccessDurationHours == nil); err != nil {
			return terms, nil, nil, err
		}
	} else {
		cycle := price.RecurringCycleHours()
		if cycle == nil || *cycle <= 0 || int64(*cycle) > math.MaxInt64/int64(time.Hour) {
			return terms, nil, nil, errors.New("renewal price has no valid recurring cadence")
		}
		terms.PeriodEnd = terms.PeriodStart.Add(time.Duration(*cycle) * time.Hour)
	}
	if engine && !moved {
		if found, err := acceptedRenewalLine(ctx, d, sub, &terms); err != nil {
			return terms, nil, nil, err
		} else if found {
			return terms, price, nil, nil
		} else if sub.Rail != models.RailSolana {
			return terms, nil, nil, errors.New("engine renewal has no accepted invoice line")
		}
	}
	product, err := catalog.NewProductService(d).GetByID(ctx, terms.ProductID)
	if err != nil {
		return terms, nil, nil, fmt.Errorf("prepare renewal product: %w", err)
	}
	terms.ProductName = product.DisplayName
	if terms.CreditGrant, err = priceCredit(ctx, d, sub.MerchantID, product.CreditGrant, price); err != nil {
		return terms, nil, nil, fmt.Errorf("prepare renewal credit: %w", err)
	}
	return terms, price, product, nil
}

func buildRenewalTaxInput(ctx context.Context, q *gen.Queries, sub *models.Subscription, price *models.Price, product *models.Product, terms *RenewalTerms) (tax.Input, error) {
	var (
		custAddr  *billing.TaxAddress
		custTaxID *billing.TaxID
		exempt    = billing.TaxExemptNone
	)
	if cust, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: sub.MerchantID, ID: sub.CustomerID}); err == nil {
		custAddr = tax.ParseStoredAddress(cust.TaxAddress)
		custTaxID = tax.TaxIDFromCustomer(cust.TaxIDType, cust.TaxIDValue)
		if e := billing.TaxExempt(cust.TaxExempt); e.Valid() {
			exempt = e
		}
	} else if !db.IsNotFound(err) {
		return tax.Input{}, err
	}
	// If the customer record has no stored tax_address, fall back to the tax
	// address captured on this subscription's most recent non-draft invoice so
	// checkout-supplied addresses carry onto Cycle 2+ renewals.
	if custAddr == nil {
		if raw, err := q.GetSubscriptionLastInvoiceTaxAddress(ctx, gen.GetSubscriptionLastInvoiceTaxAddressParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
		}); err == nil && len(raw) > 0 {
			custAddr = tax.ParseStoredAddress(raw)
		} else if err != nil && !db.IsNotFound(err) {
			return tax.Input{}, err
		}
	}
	var taxCode string
	if product != nil {
		taxCode = models.DerefStr(product.TaxCode)
	} else if prod, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: sub.MerchantID, ID: terms.ProductID}); err == nil && prod.TaxCode != nil {
		taxCode = *prod.TaxCode
	} else if err != nil && !db.IsNotFound(err) {
		return tax.Input{}, err
	}
	taxable := terms.GrossAmount() - terms.DiscountAmount
	if taxable < 0 {
		taxable = 0
	}
	return tax.Input{
		MerchantID:    sub.MerchantID,
		CustomerID:    sub.CustomerID,
		Currency:      terms.Currency,
		Address:       custAddr,
		CustomerTaxID: custTaxID,
		TaxExempt:     exempt,
		Lines: []tax.LineInput{
			{
				Position:      0,
				ProductID:     terms.ProductID,
				PriceID:       price.PublicID,
				TaxCode:       taxCode,
				Description:   terms.ProductName,
				Quantity:      SeatCount(terms.Quantity),
				TaxableAmount: taxable,
			},
		},
	}, nil
}

func applySubscriptionRenewalTax(ctx context.Context, d *db.DB, sub *models.Subscription, price *models.Price, product *models.Product, terms *RenewalTerms) error {
	cfg, ok, err := merchantconfig.NewStore(d).Get(ctx)
	if err != nil {
		return fmt.Errorf("load merchant tax settings: %w", err)
	}
	var taxSettings billing.TaxSettings
	if ok {
		taxSettings = cfg.Tax
	}
	if taxSettings.Mode == "" || taxSettings.Mode == billing.TaxModeNone {
		return nil
	}
	q := d.Gen(ctx)
	taxInput, err := buildRenewalTaxInput(ctx, q, sub, price, product, terms)
	if err != nil {
		return err
	}
	calc, err := tax.CalculateInTx(ctx, q, d.Log, taxSettings, taxInput)
	if err != nil {
		return err
	}
	terms.TaxAmount = calc.TaxAmount
	terms.TaxInclusiveAmount = calc.TaxInclusiveAmount
	terms.TaxProvider = calc.Provider
	terms.TaxCalculationID = calc.CalculationID
	terms.TaxAddress = calc.Address
	terms.TaxExempt = calc.TaxExempt
	terms.CustomerTaxID = calc.CustomerTaxID
	terms.TaxLines = calc.Lines
	terms.Amount = terms.GrossAmount() - terms.DiscountAmount + calc.TaxAmount
	return nil
}

// priceCredit is what a renewal at price promises under a product's credit
// policy; nil for none.
func priceCredit(ctx context.Context, d *db.DB, merchantID uuid.UUID, policy *models.CreditGrant, price *models.Price) (*models.CreditGrantSnapshot, error) {
	if policy == nil {
		return nil, nil
	}
	if policy.FromPayment {
		return nil, errors.New("from_payment only applies to one-off deposit prices")
	}
	scale, err := ledger.UnitScaleOf(ctx, d.Gen(ctx), merchantID, string(policy.Currency))
	if err != nil {
		return nil, fmt.Errorf("scale: %w", err)
	}
	return models.AcceptCreditGrant(policy, price.Currency, price.Amount, scale)
}

// calendarAnchor is what sub's calendar cadence of months counts from: its
// stored anchor, on whose calendar its current period must lie. A row an
// earlier build wrote (no anchor, or its previous cadence's) counts from its
// current period's start when that period is one cadence long; the renewal
// stores it.
func calendarAnchor(sub *models.Subscription, months int) (time.Time, error) {
	start, end := sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt
	if start == nil || end == nil {
		return time.Time{}, errors.New("calendar renewal has no current period")
	}
	on := func(anchor time.Time) bool {
		next, err := calendarutil.NextBoundary(anchor, start.UTC(), months)
		return err == nil && next.Equal(end.UTC())
	}
	if a := sub.CalendarAnchorAt; a != nil && on(a.UTC()) {
		return a.UTC(), nil
	}
	if on(start.UTC()) {
		return start.UTC(), nil
	}
	return time.Time{}, errors.New("calendar renewal contradicts its anchor")
}

// calendarRenewal dates a calendar renewal period starting at
// terms.PeriodStart against anchor.
func calendarRenewal(terms *RenewalTerms, anchor time.Time, months int, accessFollowsPeriod bool) error {
	anchor = anchor.UTC()
	end, err := calendarutil.NextBoundary(anchor, terms.PeriodStart, months)
	if err != nil {
		return err
	}
	terms.PeriodEnd, terms.RecurringIntervalMonths, terms.CalendarAnchor, terms.CalendarAccessDefault = end, &months, &anchor, accessFollowsPeriod
	if accessFollowsPeriod {
		terms.AccessDurationHours = new(int(end.Sub(terms.PeriodStart) / time.Hour))
	}
	return nil
}

// acceptedRenewalLine takes the name and credit promise of an engine
// renewal from the subscription's latest invoice line of its product: the
// purchase's, then each renewal's, which carry what its customer accepted
// forward (a credit subscription changes neither plan nor seats). A Solana
// downgrade's successor, which nothing has charged yet, has none (false): it
// takes its product's as they stand, as a plan change does.
func acceptedRenewalLine(ctx context.Context, d *db.DB, sub *models.Subscription, terms *RenewalTerms) (bool, error) {
	line, err := d.Gen(ctx).GetSubscriptionLastLine(ctx, gen.GetSubscriptionLastLineParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, ProductID: sub.ProductID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	terms.ProductName = line.Description
	if len(line.CreditGrant) > 0 && string(line.CreditGrant) != "null" {
		if err := json.Unmarshal(line.CreditGrant, &terms.CreditGrant); err != nil {
			return false, fmt.Errorf("engine renewal credit promise is unreadable: %w", err)
		}
	}
	return true, nil
}

// renewalQuantity is the seats a renewal at price bills sub, which holds
// held: the price decides whether it has seats. A price newly per seat starts
// at its minimum; one without seats, or a subscription whose seats cannot
// change, drops them.
func renewalQuantity(sub *models.Subscription, price *models.Price, held *int) *int {
	switch {
	case price.Quantity == nil || !SeatsChangeable(sub):
		return nil
	case held == nil:
		return CloneQuantity(&price.Quantity.Min)
	}
	return held
}

// applyRenewalTerms moves sub to the accepted terms, applying its pending
// change when they do, and answers whether sub already had them.
func applyRenewalTerms(ctx context.Context, d *db.DB, sub *models.Subscription, terms RenewalTerms, previousPeriodEnd *time.Time) (bool, error) {
	if err := terms.Validate(); err != nil {
		return false, err
	}
	if sub.ID != terms.SubscriptionID || sub.CustomerID != terms.CustomerID || sub.PspID != terms.PSPID || sub.CurrentPeriodEndsAt == nil {
		return false, errors.New("subscription no longer matches the accepted renewal")
	}
	previous := terms.PeriodStart
	if previousPeriodEnd != nil {
		if sub.CollectionPolicy != models.CollectionPolicyEngine || previousPeriodEnd.IsZero() || previousPeriodEnd.After(terms.PeriodStart) {
			return false, errors.New("accepted previous boundary is not an engine renewal")
		}
		previous = previousPeriodEnd.UTC()
	} else if sub.CollectionPolicy == models.CollectionPolicyEngine {
		return false, errors.New("engine renewal requires its accepted previous boundary")
	}
	alreadyAdvanced := sub.CurrentPeriodEndsAt.Equal(terms.PeriodEnd) && sub.PriceID == terms.PriceID && sub.ProductID == terms.ProductID && SameQuantity(sub.Quantity, terms.Quantity)
	if !alreadyAdvanced && (!sub.CurrentPeriodEndsAt.Equal(previous) || sub.PriceID != terms.FromPriceID || sub.ProductID != terms.FromProductID) {
		return false, errors.New("subscription period no longer matches the accepted renewal")
	}
	// A replay finds the change it applied gone.
	if change := sub.Pending; terms.ScheduledChangeAt != nil && (change != nil || !alreadyAdvanced) {
		if change == nil || !change.CreatedAt.Equal(*terms.ScheduledChangeAt) || change.FromPriceID != terms.FromPriceID || change.PriceID != terms.PriceID {
			return false, errors.New("scheduled change no longer matches the accepted renewal")
		}
		if err := ApplyChange(ctx, d, sub, terms.PeriodStart); err != nil {
			return false, fmt.Errorf("apply accepted renewal change: %w", err)
		}
	}
	if err := blockedRenewalMove(ctx, d, sub, terms); err != nil {
		return false, err
	}
	sub.PriceID, sub.ProductID, sub.Quantity = terms.PriceID, terms.ProductID, CloneQuantity(terms.Quantity)
	sub.CalendarAnchorAt = terms.CalendarAnchor
	sub.AccessDurationHoursSnapshot = terms.AccessDurationHours
	sub.ProviderAccessDefaultSnapshot = terms.ProviderAccessDefault
	return alreadyAdvanced, nil
}

// blockedRenewalMove records the move a price migration could not make at
// this engine renewal: the renewal keeps the subscription's price, though it
// is at or after the move's instant, with no change of its own pending.
func blockedRenewalMove(ctx context.Context, d *db.DB, sub *models.Subscription, terms RenewalTerms) error {
	if sub.CollectionPolicy != models.CollectionPolicyEngine || terms.PriceMigrationID != nil || terms.ScheduledChangeAt != nil || terms.PriceID != sub.PriceID || sub.Pending != nil {
		return nil
	}
	move, err := migrationMove(ctx, d, sub)
	if err != nil || move == nil || move.Blocked == "" || move.EffectiveAt.After(terms.PeriodStart) {
		return err
	}
	return recordBlocked(ctx, d.Gen(ctx), sub.MerchantID, move.Migration.ID, sub.ID, sub.PriceID, move.Blocked, terms.PeriodStart)
}

// Prepared renewals name the local obligation. Native calls must still match
// their immutable remote binding; an engine call must carry its prior boundary.
func lockedRenewalSubscription(ctx context.Context, d *db.DB, params *RenewMembershipParams) (*models.Subscription, error) {
	if desc, ok := custodians.DescriptorOf(params.PaymentCustodian); params.PaymentPSPID != uuid.Nil && (params.Prepared == nil || params.PreviousPeriodEnd == nil || !ok || !desc.PortableAcrossPSPs || params.ProviderBill != nil) {
		return nil, errors.New("payment account requires an accepted platform renewal")
	}
	repo := NewSubscriptionRepo(d)
	if params.Prepared == nil {
		if params.PreviousPeriodEnd != nil {
			return nil, errors.New("previous boundary requires accepted renewal terms")
		}
		return repo.GetByPSPSubscriptionIDForUpdate(ctx, string(params.Rail), params.RailSubscriptionID)
	}
	sub, err := repo.GetByIDForUpdate(ctx, params.Prepared.SubscriptionID)
	if err != nil {
		return nil, err
	}
	if sub.Rail != params.Rail || sub.PspID != params.Prepared.PSPID || sub.RailSubscriptionID != params.RailSubscriptionID {
		return nil, errors.New("accepted renewal provider binding changed")
	}
	if sub.CollectionPolicy == models.CollectionPolicyEngine {
		zeroRenewal := params.Prepared != nil && params.Prepared.Amount == 0 && params.AmountProvided && params.Amount == 0 && params.TransactionID == ""
		if _, known := custodians.Of(params.PaymentCustodian); params.PreviousPeriodEnd == nil || (!known && !zeroRenewal) || sub.RailSubscriptionID != "" {
			return nil, errors.New("engine renewal lacks accepted boundary or custody")
		}
	} else if params.PreviousPeriodEnd != nil || params.PaymentCustodian != "" {
		return nil, errors.New("native renewal cannot change its accepted boundary or custody")
	}
	return sub, nil
}

// renewalPaymentCustodian is the vault a renewal charged: the one it names,
// else, for a provider's own renewal, its PSP's own.
func renewalPaymentCustodian(params *RenewMembershipParams) string {
	if params.PaymentCustodian != "" {
		return params.PaymentCustodian
	}
	return string(params.Rail)
}

// renewalPaymentPSPID preserves native account binding while an accepted
// platform renewal records the account that actually took the payment.
func renewalPaymentPSPID(params *RenewMembershipParams, sub *models.Subscription) uuid.UUID {
	if params.PaymentPSPID != uuid.Nil {
		return params.PaymentPSPID
	}
	return sub.PspID
}

// applySubscriptionRenewalDiscount loads any active repeating/forever discount
// attached to sub and applies its frozen terms to terms.
func applySubscriptionRenewalDiscount(ctx context.Context, q *gen.Queries, merchantID, subscriptionID uuid.UUID, terms *RenewalTerms) error {
	sd, err := q.GetActiveSubscriptionDiscount(ctx, gen.GetActiveSubscriptionDiscountParams{
		MerchantID:     merchantID,
		SubscriptionID: subscriptionID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	discountAmt, applied, err := discounts.ComputeRenewalDiscount(terms.Subtotal, terms.Currency, sd)
	if err != nil || !applied {
		return err
	}
	var code *string
	if sd.DiscountCodeID != nil {
		if codeRow, err := q.GetDiscountCode(ctx, gen.GetDiscountCodeParams{MerchantID: merchantID, ID: *sd.DiscountCodeID}); err == nil {
			c := codeRow.Code
			code = &c
		}
	}
	snap := discounts.SnapshotFromSubscriptionDiscount(sd, code)
	id := sd.ID
	discountID := sd.DiscountID
	terms.DiscountAmount = discountAmt
	terms.Amount = terms.Subtotal - discountAmt
	terms.SubscriptionDiscountID = &id
	terms.DiscountID = &discountID
	terms.DiscountCodeID = sd.DiscountCodeID
	terms.DiscountSnapshot = &snap
	return nil
}
