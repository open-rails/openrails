package manage

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// pricedTerms is a validated price request's terms as its row stores them,
// money in native units of its currency. A price's id hashes these, and
// FindByTerms matches them, so neither depends on how the wire spelled a
// decimal.
type pricedTerms struct {
	req            billing.CreatePriceParams
	unitAmount     int64
	metered        *models.MeteredPrice
	customerAmount *models.CustomerAmount
}

// storedTerms reads req's money at its currency's scale in reg.
func storedTerms(reg currency.Registry, req billing.CreatePriceParams) (pricedTerms, error) {
	out := pricedTerms{req: req}
	var err error
	if req.Metered != nil {
		out.metered, err = meteredTerms(reg, req)
		return out, err
	}
	if req.FixedPriceTerms == nil {
		return out, apperr.Invalidf("a fixed price requires fixed terms")
	}
	if req.UnitAmount != "" {
		if out.unitAmount, err = moneyutil.ParseWire(reg, string(req.Currency), req.UnitAmount); err != nil {
			return out, apperr.Invalidf("unit_amount: %v", err).WithParam("unit_amount")
		}
	}
	if out.customerAmount, err = models.StoredCustomerAmount(reg, req.Currency, req.CustomerAmount); err != nil {
		return out, apperr.Invalidf("%v", err).WithParam("customer_amount")
	}
	return out, nil
}

// row is the price these terms make under key, unsaved.
func (t pricedTerms) row(key string) *models.Price {
	p := &models.Price{
		ProductID:      t.req.ProductID.UUID(),
		Key:            key,
		Currency:       string(t.req.Currency),
		Archived:       t.req.Archived,
		Metered:        t.metered,
		EffectiveFrom:  t.req.EffectiveFrom,
		EffectiveUntil: t.req.EffectiveUntil,
	}
	if fixed := t.req.FixedPriceTerms; fixed != nil && t.metered == nil {
		p.Amount, p.CustomerAmount, p.Quantity = t.unitAmount, t.customerAmount, fixed.Quantity
		p.AccessDurationHours, p.BillingIntervalHours, p.BillingIntervalMonths = fixed.AccessDurationHours, fixed.BillingIntervalHours, fixed.BillingIntervalMonths
		p.SellVia = fixed.SellVia
	}
	return p
}

// id is the id a price with these terms at key takes when no stored price
// already holds them.
func (t pricedTerms) id(productID uuid.UUID, key string) uuid.UUID {
	currency := string(t.req.Currency)
	if t.metered != nil {
		raw, _ := json.Marshal(t.metered)
		id := uuidutil.DeterministicID(productID, "metered_price", key, currency, string(raw))
		if t.req.EffectiveFrom != nil {
			id = uuidutil.DeterministicID(id, "effective_from", strconv.FormatInt(t.req.EffectiveFrom.UTC().UnixMicro(), 10))
		}
		return id
	}
	fixed := t.req.FixedPriceTerms
	id := priceDeterministicID(productID, key, t.unitAmount, currency, fixed.AccessDurationHours, fixed.BillingIntervalHours)
	if fixed.BillingIntervalMonths != nil {
		id = uuidutil.DeterministicID(id, "calendar_months", strconv.Itoa(*fixed.BillingIntervalMonths))
	}
	if t.customerAmount != nil {
		id = uuidutil.DeterministicID(id, "customer_amount", strconv.FormatInt(t.customerAmount.MinAmount, 10), strconv.FormatInt(t.customerAmount.MaxAmount, 10))
	}
	if fixed.Quantity != nil {
		id = uuidutil.DeterministicID(id, "quantity", strconv.Itoa(fixed.Quantity.Min), strconv.Itoa(fixed.Quantity.Max))
	}
	return id
}

// knownCurrency refuses (currency_unsupported, naming param) a price in a
// code the registry holds no scale for: neither OpenRails' nor a unit the
// merchant declares. A metered price without a currency is a dynamic one.
func knownCurrency(reg currency.Registry, code catalogwire.Currency, param string) error {
	if code == "" {
		return nil
	}
	if _, ok := reg.Lookup(string(code)); !ok {
		return fmt.Errorf("%w: %q", errCurrencyUnsupported.WithParam(param), moneyutil.NormalizeCurrency(string(code)))
	}
	return nil
}
