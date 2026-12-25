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
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// RenewalItemTerms is the accepted renewal terms for one recurring item billed
// on a subscription renewal invoice.
type RenewalItemTerms struct {
	SubscriptionItemID    uuid.UUID                   `json:"subscription_item_id"`
	Position              int                         `json:"position"`
	IsPrimary             bool                        `json:"is_primary,omitempty"`
	FromPriceID           uuid.UUID                   `json:"from_price_id"`
	FromProductID         uuid.UUID                   `json:"from_product_id"`
	FromQuantity          *int                        `json:"from_quantity,omitempty"`
	PriceID               uuid.UUID                   `json:"price_id"`
	PublicPriceID         billing.PriceID             `json:"public_price_id,omitempty"`
	ProductID             uuid.UUID                   `json:"product_id"`
	ProductName           string                      `json:"product_name"`
	Description           string                      `json:"description,omitempty"`
	Quantity              *int                        `json:"quantity,omitempty"`
	UnitAmount            int64                       `json:"unit_amount,string"`
	Amount                int64                       `json:"amount,string"`
	DiscountAmount        int64                       `json:"discount_amount,omitempty,string"`
	TaxAmount             int64                       `json:"tax_amount,omitempty,string"`
	TaxInclusiveAmount    int64                       `json:"tax_inclusive_amount,omitempty,string"`
	AccessDurationHours   *int                        `json:"access_duration_hours,omitempty"`
	ProviderAccessDefault bool                        `json:"provider_access_default,omitempty"`
	CreditGrant           *models.CreditGrantSnapshot `json:"credit_grant,omitempty"`
	PendingAction         string                      `json:"pending_action,omitempty"`
	ScheduledChangeAt     *time.Time                  `json:"scheduled_change_at,omitempty"`
	PriceMigrationID      *uuid.UUID                  `json:"price_migration_id,omitempty"`
	ProductKey            string                      `json:"product_key,omitempty"`
	TaxCode               string                      `json:"tax_code,omitempty"`
}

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
	TaxProviderKey          *string                  `json:"tax_provider_key,omitempty"`
	TaxBehavior             *billing.TaxBehavior     `json:"tax_behavior,omitempty"`
	TaxValuation            *billing.TaxValuation    `json:"tax_valuation,omitempty"`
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
	// Items are the individual live items billed on this renewal invoice,
	// ordered with the primary item at index 0. Empty on legacy single-item
	// payloads recorded before multi-item renewals.
	Items []RenewalItemTerms `json:"items,omitempty"`
	// RemovedItemIDs are non-primary items whose pending_remove takes effect at
	// this renewal (not billed on this invoice, marked removed_at on settlement).
	RemovedItemIDs []uuid.UUID `json:"removed_item_ids,omitempty"`
}

// BuysCredit reports whether the renewal or any of its items buys credit.
func (t RenewalTerms) BuysCredit() bool {
	if t.CreditGrant != nil {
		return true
	}
	for i := range t.Items {
		if t.Items[i].CreditGrant != nil {
			return true
		}
	}
	return false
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
	if len(t.Items) > 0 {
		if !t.Items[0].IsPrimary || t.Items[0].PriceID != t.PriceID || t.Items[0].ProductID != t.ProductID || !SameQuantity(t.Items[0].Quantity, t.Quantity) {
			return errors.New("renewal primary item contradicts top-level renewal terms")
		}
		var itemGross, itemDiscount int64
		for i, item := range t.Items {
			if item.SubscriptionItemID == uuid.Nil || item.PriceID == uuid.Nil || item.ProductID == uuid.Nil || item.Amount <= 0 || item.UnitAmount <= 0 || item.DiscountAmount < 0 || item.DiscountAmount > item.Amount || item.TaxAmount < 0 || item.TaxInclusiveAmount < 0 {
				return errors.New("renewal item terms are incomplete")
			}
			if (i == 0) != item.IsPrimary {
				return errors.New("renewal items must place the primary item first")
			}
			if item.Quantity != nil && *item.Quantity < 1 {
				return errors.New("renewal item seats must be positive")
			}
			expected, err := Seats(item.UnitAmount, SeatCount(item.Quantity))
			if err != nil || expected != item.Amount {
				return errors.New("renewal item seats contradict its amount")
			}
			if err := validateAccessChoice(item.AccessDurationHours, item.ProviderAccessDefault); err != nil {
				return err
			}
			itemGross += item.Amount
			itemDiscount += item.DiscountAmount
		}
		if itemGross != gross {
			return errors.New("renewal items subtotal contradicts renewal gross amount")
		}
		if itemDiscount != t.DiscountAmount {
			return errors.New("renewal items discount contradicts renewal discount amount")
		}
	} else if t.Quantity != nil && *t.Quantity < 1 || gross%int64(SeatCount(t.Quantity)) != 0 {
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
	terms, price, product, err := preparePreTaxRenewalTerms(ctx, d, sub, now, true)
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

// EngineRenewalElapsed reports whether sub's renewal is past what a due pass
// may collect, from its untaxed terms: ending it prices nothing.
func EngineRenewalElapsed(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) (bool, error) {
	terms, _, _, err := preparePreTaxRenewalTerms(ctx, d, sub, now, false)
	if err != nil {
		return false, err
	}
	_, err = SelectEngineRenewalPeriod(terms, sub.Status, now)
	if errors.Is(err, ErrRenewalElapsed) {
		return true, nil
	}
	return false, err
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
	terms, price, product, err := preparePreTaxRenewalTerms(ctx, d, sub, now, false)
	if err != nil {
		return nil, nil
	}
	taxInput, err := buildRenewalTaxInput(ctx, d, d.Gen(ctx), sub, price, product, &terms)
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

func preparePreTaxRenewalTerms(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time, admitting bool) (RenewalTerms, *models.Price, *models.Product, error) {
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
			if move.readyAt(terms.PeriodStart) {
				terms.PriceMigrationID = &move.Migration.ID
				terms.PriceID = move.Migration.ToPriceID
			} else if admitting && move.NoticeRecordedAt == nil {
				if err := queueMigrationNotice(ctx, d.Gen(ctx), move.Migration.ID, sub.MerchantID, sub.ID); err != nil {
					return terms, nil, nil, fmt.Errorf("queue renewal price migration notice: %w", err)
				}
			}
		}
	}
	prices := catalog.NewPriceService(d)
	products := catalog.NewProductService(d)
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
	primaryAmount, err := SeatAmount(price.Amount, terms.Quantity)
	if err != nil {
		return terms, nil, nil, err
	}
	terms.ProductID, terms.Currency = price.ProductID, price.Currency
	terms.AccessDurationHours, terms.ProviderAccessDefault = price.AccessDurationHours, price.ProviderAccessDefault
	if months := price.BillingIntervalMonths; months != nil && *months > 0 {
		// Its cadence keeps its anchor; another starts its calendar here.
		anchor := terms.PeriodStart
		if engine {
			if !moved || current.BillingIntervalMonths != nil && *current.BillingIntervalMonths == *months {
				if anchor, err = calendarAnchor(sub, *months); err != nil {
					return terms, nil, nil, err
				}
			}
		} else if sub.CalendarAnchorAt != nil && !sub.CalendarAnchorAt.IsZero() {
			anchor = sub.CalendarAnchorAt.UTC()
		}
		if err := calendarRenewal(&terms, anchor, *months, price.AccessDurationHours == nil && !price.ProviderAccessDefault); err != nil {
			return terms, nil, nil, err
		}
	} else {
		cycle := price.RecurringCycleHours()
		if cycle == nil || *cycle <= 0 || int64(*cycle) > math.MaxInt64/int64(time.Hour) {
			return terms, nil, nil, errors.New("renewal price has no valid recurring cadence")
		}
		terms.PeriodEnd = terms.PeriodStart.Add(time.Duration(*cycle) * time.Hour)
	}

	var product *models.Product
	acceptedFound := false
	if engine && !moved {
		acceptedFound, err = acceptedRenewalLine(ctx, d, sub, &terms)
		if err != nil {
			return terms, nil, nil, err
		}
		if !acceptedFound && sub.Rail != models.RailSolana {
			return terms, nil, nil, errors.New("engine renewal has no accepted invoice line")
		}
	}
	if !acceptedFound {
		product, err = products.GetByID(ctx, terms.ProductID)
		if err != nil {
			return terms, nil, nil, fmt.Errorf("prepare renewal product: %w", err)
		}
		terms.ProductName = product.DisplayName
		if terms.CreditGrant, err = priceCredit(ctx, d, sub.MerchantID, product.CreditGrant, price); err != nil {
			return terms, nil, nil, fmt.Errorf("prepare renewal credit: %w", err)
		}
	}

	// Build per-item renewal terms from all live billing.subscription_items.
	q := d.Gen(ctx)
	liveItems, err := q.ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
	})
	if err != nil {
		return terms, nil, nil, fmt.Errorf("prepare renewal items: %w", err)
	}
	if len(liveItems) > 0 {
		primaryTaxCode := ""
		primaryProductKey := ""
		if product != nil {
			primaryTaxCode = models.DerefStr(product.TaxCode)
			primaryProductKey = product.Key
		} else if prodRow, perr := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: sub.MerchantID, ID: terms.ProductID}); perr == nil {
			primaryProductKey = prodRow.Key
			if prodRow.TaxCode != nil {
				primaryTaxCode = *prodRow.TaxCode
			}
		} else if !db.IsNotFound(perr) {
			return terms, nil, nil, fmt.Errorf("prepare renewal primary product tax code: %w", perr)
		}
		var primaryID uuid.UUID
		for i := range liveItems {
			if liveItems[i].IsPrimary {
				primaryID = liveItems[i].ID
				break
			}
		}
		if primaryID != uuid.Nil {
			primaryPendingAction := ""
			if terms.ScheduledChangeAt != nil {
				primaryPendingAction = "change"
			}
			terms.Items = append(terms.Items, RenewalItemTerms{
				SubscriptionItemID:    primaryID,
				Position:              0,
				IsPrimary:             true,
				FromPriceID:           sub.PriceID,
				FromProductID:         sub.ProductID,
				FromQuantity:          CloneQuantity(sub.Quantity),
				PriceID:               terms.PriceID,
				PublicPriceID:         price.PublicID,
				ProductID:             terms.ProductID,
				ProductName:           terms.ProductName,
				Description:           terms.ProductName,
				Quantity:              CloneQuantity(terms.Quantity),
				UnitAmount:            price.Amount,
				Amount:                primaryAmount,
				AccessDurationHours:   terms.AccessDurationHours,
				ProviderAccessDefault: terms.ProviderAccessDefault,
				CreditGrant:           terms.CreditGrant,
				PendingAction:         primaryPendingAction,
				ScheduledChangeAt:     terms.ScheduledChangeAt,
				PriceMigrationID:      terms.PriceMigrationID,
				ProductKey:            primaryProductKey,
				TaxCode:               primaryTaxCode,
			})
			for i := range liveItems {
				it := &liveItems[i]
				if it.IsPrimary {
					continue
				}
				pendingDue := it.PendingEffectiveAt != nil && (!it.PendingEffectiveAt.After(terms.PeriodStart) || !it.PendingEffectiveAt.After(now))
				if it.PendingRemove && pendingDue {
					terms.RemovedItemIDs = append(terms.RemovedItemIDs, it.ID)
					continue
				}
				if it.PriceID == nil {
					return terms, nil, nil, fmt.Errorf("renewal add-on item %s has no price", it.ID)
				}
				fromPriceID := *it.PriceID
				fromQty := models.DerefIntPtr(it.Quantity)
				targetPriceID := fromPriceID
				targetQty := CloneQuantity(fromQty)
				pendingAction := ""
				var scheduledAt *time.Time
				if !it.PendingRemove && pendingDue {
					pendingAction = "change"
					scheduledAt = it.PendingAt
					if it.PendingPriceID != nil {
						targetPriceID = *it.PendingPriceID
					}
					if it.PendingQuantity != nil {
						qval := int(*it.PendingQuantity)
						targetQty = &qval
					}
				}
				itemPrice, err := prices.GetByID(ctx, targetPriceID)
				if err != nil {
					return terms, nil, nil, fmt.Errorf("prepare renewal item %s price: %w", it.ID, err)
				}
				if itemPrice.Currency != terms.Currency {
					return terms, nil, nil, fmt.Errorf("renewal item %s currency %s mismatches subscription currency %s", it.ID, itemPrice.Currency, terms.Currency)
				}
				if !SamePriceCadence(price, itemPrice) {
					return terms, nil, nil, fmt.Errorf("%w: renewal item %s cadence %q mismatches renewal price %s cadence %q",
						ErrSubscriptionItemCadenceMismatch, it.ID, PriceCadence(itemPrice), price.PublicID, PriceCadence(price))
				}
				itemProd, err := products.GetByID(ctx, itemPrice.ProductID)
				if err != nil {
					return terms, nil, nil, fmt.Errorf("prepare renewal item %s product: %w", it.ID, err)
				}
				targetQty = renewalQuantity(sub, itemPrice, targetQty)
				itemAmount, err := SeatAmount(itemPrice.Amount, targetQty)
				if err != nil {
					return terms, nil, nil, fmt.Errorf("prepare renewal item %s amount: %w", it.ID, err)
				}
				accessHours := itemPrice.AccessDurationHours
				providerDefault := itemPrice.ProviderAccessDefault
				if terms.RecurringIntervalMonths != nil && accessHours == nil && !providerDefault {
					h := int(terms.PeriodEnd.Sub(terms.PeriodStart) / time.Hour)
					accessHours = &h
				}
				terms.Items = append(terms.Items, RenewalItemTerms{
					SubscriptionItemID:    it.ID,
					Position:              len(terms.Items),
					IsPrimary:             false,
					FromPriceID:           fromPriceID,
					FromProductID:         it.ProductID,
					FromQuantity:          CloneQuantity(fromQty),
					PriceID:               itemPrice.ID,
					PublicPriceID:         itemPrice.PublicID,
					ProductID:             itemPrice.ProductID,
					ProductName:           itemProd.DisplayName,
					Description:           itemProd.DisplayName,
					Quantity:              CloneQuantity(targetQty),
					UnitAmount:            itemPrice.Amount,
					Amount:                itemAmount,
					AccessDurationHours:   accessHours,
					ProviderAccessDefault: providerDefault,
					PendingAction:         pendingAction,
					ScheduledChangeAt:     scheduledAt,
					ProductKey:            itemProd.Key,
					TaxCode:               models.DerefStr(itemProd.TaxCode),
				})
			}
		}
	}

	var subtotal int64
	if len(terms.Items) > 0 {
		for _, item := range terms.Items {
			subtotal += item.Amount
		}
	} else {
		subtotal = primaryAmount
	}
	terms.Subtotal = subtotal
	terms.Amount = subtotal

	if engine && sub.Rail != models.RailSolana {
		if err := applySubscriptionRenewalDiscount(ctx, q, sub.MerchantID, sub.ID, &terms); err != nil {
			return terms, nil, nil, fmt.Errorf("prepare renewal discount: %w", err)
		}
	}
	return terms, price, product, nil
}

func buildRenewalTaxInput(ctx context.Context, d *db.DB, q *gen.Queries, sub *models.Subscription, price *models.Price, product *models.Product, terms *RenewalTerms) (tax.Input, error) {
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
	var lines []tax.LineInput
	if len(terms.Items) > 0 {
		lines = make([]tax.LineInput, 0, len(terms.Items))
		for i, item := range terms.Items {
			taxable := max(item.Amount-item.DiscountAmount, 0)
			desc := item.Description
			if desc == "" {
				desc = item.ProductName
			}
			lines = append(lines, tax.LineInput{
				Position:      i,
				ProductID:     item.ProductID,
				ProductKey:    item.ProductKey,
				PriceID:       item.PublicPriceID,
				TaxCode:       item.TaxCode,
				Description:   desc,
				Quantity:      SeatCount(item.Quantity),
				TaxableAmount: taxable,
			})
		}
	} else {
		var taxCode, productKey string
		if product != nil {
			taxCode = models.DerefStr(product.TaxCode)
			productKey = product.Key
		} else if prod, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: sub.MerchantID, ID: terms.ProductID}); err == nil {
			productKey = prod.Key
			if prod.TaxCode != nil {
				taxCode = *prod.TaxCode
			}
		} else if !db.IsNotFound(err) {
			return tax.Input{}, err
		}
		taxable := max(terms.GrossAmount()-terms.DiscountAmount, 0)
		lines = []tax.LineInput{
			{
				Position:      0,
				ProductID:     terms.ProductID,
				ProductKey:    productKey,
				PriceID:       price.PublicID,
				TaxCode:       taxCode,
				Description:   terms.ProductName,
				Quantity:      SeatCount(terms.Quantity),
				TaxableAmount: taxable,
			},
		}
	}
	custName, custEmail := tax.LoadCustomerContact(ctx, q, sub.MerchantID, sub.CustomerID)
	var valuator tax.AssetValuator
	if d != nil {
		valuator = tax.ValuatorFrom(d.TaxValuator())
	}
	return tax.Input{
		MerchantID:    sub.MerchantID,
		CustomerID:    sub.CustomerID,
		Currency:      terms.Currency,
		CustomerName:  custName,
		CustomerEmail: custEmail,
		Valuator:      valuator,
		Address:       custAddr,
		CustomerTaxID: custTaxID,
		TaxExempt:     exempt,
		Lines:         lines,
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
	taxInput, err := buildRenewalTaxInput(ctx, d, q, sub, price, product, terms)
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
	terms.TaxProviderKey = calc.ProviderKey
	terms.TaxBehavior = calc.Behavior
	terms.TaxValuation = calc.Valuation
	terms.TaxCalculationID = calc.CalculationID
	terms.TaxAddress = calc.Address
	terms.TaxExempt = calc.TaxExempt
	terms.CustomerTaxID = calc.CustomerTaxID
	terms.TaxLines = calc.Lines
	for i := range terms.Items {
		terms.Items[i].TaxAmount = calc.LineTaxAmounts[i]
		terms.Items[i].TaxInclusiveAmount = calc.LineInclusiveTax[i]
	}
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
	// An operator re-anchor starts the calendar at the next renewal boundary.
	if a := sub.CalendarAnchorAt; a != nil && (a.Equal(*end) || on(a.UTC())) {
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
	}
	if err := blockedRenewalMove(ctx, d, sub, terms); err != nil {
		return false, err
	}
	if !alreadyAdvanced {
		if err := applyNonPrimaryRenewalItemChanges(ctx, d, sub, terms); err != nil {
			return false, err
		}
	}
	return alreadyAdvanced, nil
}

// applyNonPrimaryRenewalItemChanges applies due pending_remove and pending
// price/quantity changes on non-primary subscription_items when a renewal
// settles. Idempotent on replay.
func applyNonPrimaryRenewalItemChanges(ctx context.Context, d *db.DB, sub *models.Subscription, terms RenewalTerms) error {
	q := d.Gen(ctx)
	by := history.FromContext(ctx)
	applied := "applied"
	for _, removedID := range terms.RemovedItemIDs {
		_, err := q.RemoveSubscriptionItem(ctx, gen.RemoveSubscriptionItemParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			ID:             removedID,
			Now:            terms.PeriodStart.UTC(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("apply renewal item removal %s: %w", removedID, err)
		}
		if err := q.InsertSubscriptionItemChange(ctx, gen.InsertSubscriptionItemChangeParams{
			MerchantID:         sub.MerchantID,
			SubscriptionID:     sub.ID,
			SubscriptionItemID: removedID,
			Kind:               "item_removed",
			OccurredAt:         terms.PeriodStart.UTC(),
			Decision:           &applied,
			Origin:             optional(by.Origin),
			Actor:              optional(by.Actor),
			Executor:           optional(by.Executor),
			OperationID:        by.OperationID,
		}); err != nil {
			return fmt.Errorf("record renewal item removal %s: %w", removedID, err)
		}
	}
	for _, item := range terms.Items {
		if item.IsPrimary {
			continue
		}
		existing, err := q.GetSubscriptionItem(ctx, gen.GetSubscriptionItemParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			ID:             item.SubscriptionItemID,
		})
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && existing.RemovedAt != nil) {
			continue
		}
		if err != nil {
			return fmt.Errorf("load renewal item %s: %w", item.SubscriptionItemID, err)
		}
		desiredHours := models.IntPtrTo32(item.AccessDurationHours)
		hoursChanged := (desiredHours == nil) != (existing.AccessDurationHoursSnapshot == nil) ||
			(desiredHours != nil && existing.AccessDurationHoursSnapshot != nil && *desiredHours != *existing.AccessDurationHoursSnapshot)
		if item.PendingAction != "change" {
			if !hoursChanged {
				continue
			}
			// Calendar-month renewal changed period length (e.g. 28-day Feb -> 31-day Mar);
			// sync access_duration_hours_snapshot without logging a plan/seat change.
			if _, err := q.UpdateSubscriptionItem(ctx, gen.UpdateSubscriptionItemParams{
				MerchantID:                    sub.MerchantID,
				SubscriptionID:                sub.ID,
				ID:                            item.SubscriptionItemID,
				ProductID:                     existing.ProductID,
				PriceID:                       existing.PriceID,
				TierGroup:                     existing.TierGroup,
				Quantity:                      existing.Quantity,
				AccessDurationHoursSnapshot:   desiredHours,
				ProviderAccessDefaultSnapshot: existing.ProviderAccessDefaultSnapshot,
				RailItemID:                    existing.RailItemID,
				UpdatedAt:                     terms.PeriodStart.UTC(),
			}); err != nil {
				return fmt.Errorf("sync renewal item access duration %s: %w", item.SubscriptionItemID, err)
			}
			continue
		}
		prod, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: sub.MerchantID, ID: item.ProductID})
		if err != nil {
			return fmt.Errorf("load renewal item product %s: %w", item.ProductID, err)
		}
		priceID := item.PriceID
		if _, err := q.UpdateSubscriptionItem(ctx, gen.UpdateSubscriptionItemParams{
			MerchantID:                    sub.MerchantID,
			SubscriptionID:                sub.ID,
			ID:                            item.SubscriptionItemID,
			ProductID:                     item.ProductID,
			PriceID:                       &priceID,
			TierGroup:                     prod.TierGroup,
			Quantity:                      models.IntPtrTo32(item.Quantity),
			AccessDurationHoursSnapshot:   desiredHours,
			ProviderAccessDefaultSnapshot: item.ProviderAccessDefault,
			RailItemID:                    existing.RailItemID,
			UpdatedAt:                     terms.PeriodStart.UTC(),
		}); err != nil {
			return fmt.Errorf("apply renewal item update %s: %w", item.SubscriptionItemID, err)
		}
		if _, err := q.SetSubscriptionItemPending(ctx, gen.SetSubscriptionItemPendingParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			ID:             item.SubscriptionItemID,
			PendingRemove:  false,
			UpdatedAt:      terms.PeriodStart.UTC(),
		}); err != nil {
			return fmt.Errorf("clear renewal item pending %s: %w", item.SubscriptionItemID, err)
		}
		fromPriceID := item.FromPriceID
		if err := q.InsertSubscriptionItemChange(ctx, gen.InsertSubscriptionItemChangeParams{
			MerchantID:         sub.MerchantID,
			SubscriptionID:     sub.ID,
			SubscriptionItemID: item.SubscriptionItemID,
			Kind:               "item_updated",
			OccurredAt:         terms.PeriodStart.UTC(),
			Decision:           &applied,
			Origin:             optional(by.Origin),
			Actor:              optional(by.Actor),
			Executor:           optional(by.Executor),
			OperationID:        by.OperationID,
			FromPriceID:        &fromPriceID,
			ToPriceID:          &priceID,
			FromQuantity:       existing.Quantity,
			ToQuantity:         models.IntPtrTo32(item.Quantity),
		}); err != nil {
			return fmt.Errorf("record renewal item update %s: %w", item.SubscriptionItemID, err)
		}
	}
	return nil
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
	if desc, ok := custodians.DescriptorOf(params.PaymentCustodian); (params.PaymentPSPID != uuid.Nil || params.PaymentRail != "") && (params.Prepared == nil || params.PreviousPeriodEnd == nil || !ok || desc.Bound || params.ProviderBill != nil) {
		return nil, errors.New("payment account requires an accepted neutral-vault renewal")
	}
	repo := NewSubscriptionRepo(d)
	if params.Prepared == nil {
		if params.PreviousPeriodEnd != nil {
			return nil, errors.New("previous boundary requires accepted renewal terms")
		}
		observed, err := repo.GetByPSPSubscriptionID(ctx, string(params.Rail), params.RailSubscriptionID)
		if err != nil {
			return nil, err
		}
		if observed.CustomerID != uuid.Nil {
			if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: observed.MerchantID, ID: observed.CustomerID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
		}
		return repo.GetByPSPSubscriptionIDForUpdate(ctx, string(params.Rail), params.RailSubscriptionID)
	}
	if params.Prepared.CustomerID != uuid.Nil {
		mid, merr := merchant.Require(ctx)
		if merr == nil {
			if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: params.Prepared.CustomerID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
		}
	}
	sub, err := repo.GetByIDForUpdate(ctx, params.Prepared.SubscriptionID)
	if err != nil {
		return nil, err
	}
	railMismatch := sub.Rail != params.Rail
	if params.PaymentRail != "" && params.PaymentPSPID != uuid.Nil {
		railMismatch = false
	}
	if railMismatch || sub.PspID != params.Prepared.PSPID || sub.RailSubscriptionID != params.RailSubscriptionID {
		return nil, errors.New("accepted renewal provider binding changed")
	}
	if sub.CollectionPolicy == models.CollectionPolicyEngine {
		zeroRenewal := params.Prepared != nil && params.Prepared.Amount <= params.CreditedAmount && params.AmountProvided && params.Amount == 0 && params.TransactionID == ""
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
// platform/neutral-vault renewal records the account that actually took the payment.
func renewalPaymentPSPID(params *RenewMembershipParams, sub *models.Subscription) uuid.UUID {
	if params.PaymentPSPID != uuid.Nil {
		return params.PaymentPSPID
	}
	return sub.PspID
}

// renewalPaymentRail returns the rail that settled the payment, defaulting to
// params.Rail when no cross-rail neutral-vault override is set.
func renewalPaymentRail(params *RenewMembershipParams) models.Rail {
	if params.PaymentRail != "" {
		return params.PaymentRail
	}
	return params.Rail
}

// applySubscriptionRenewalDiscount loads any active repeating/forever discount
// attached to sub and applies its frozen terms across all renewal items.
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
	var appliesToProducts, appliesToPrices []uuid.UUID
	if discRow, err := q.GetDiscount(ctx, gen.GetDiscountParams{MerchantID: merchantID, ID: sd.DiscountID}); err == nil {
		appliesToProducts = discRow.AppliesToProductIds
		appliesToPrices = discRow.AppliesToPriceIds
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var discountAmt int64
	if len(terms.Items) > 0 {
		targets := make([]discounts.LineTarget, len(terms.Items))
		for i, item := range terms.Items {
			targets[i] = discounts.LineTarget{
				ProductID: item.ProductID,
				PriceID:   item.PriceID,
				Amount:    item.Amount,
			}
		}
		alloc, applied, err := discounts.ComputeRenewalDiscountLines(terms.Currency, targets, sd, appliesToProducts, appliesToPrices)
		if err != nil || !applied {
			return err
		}
		discountAmt = alloc.DiscountAmount
		for i := range terms.Items {
			terms.Items[i].DiscountAmount = alloc.LineDiscounts[i]
		}
	} else {
		alloc, applied, err := discounts.ComputeRenewalDiscountLines(terms.Currency, []discounts.LineTarget{{
			ProductID: terms.ProductID,
			PriceID:   terms.PriceID,
			Amount:    terms.Subtotal,
		}}, sd, appliesToProducts, appliesToPrices)
		if err != nil || !applied {
			return err
		}
		discountAmt = alloc.DiscountAmount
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
