package models

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/ratecard"
)

// A product's and a price's terms as Postgres stores them: money in native
// units of its currency, quantities in micro-units. The catalog's types carry
// the same terms as the wire's major-unit decimals; these convert at the
// boundary with the currency's scale in the merchant's registry, so a stored
// term never holds a decimal.

// MeteredPrice is a metered price's meter and its stored terms
// (prices.metered_terms).
type MeteredPrice struct {
	Meter string `json:"meter"`
	ratecard.MeteredTerms
}

// CustomerAmount is the inclusive range a customer may choose a one-off
// credit deposit in, in native units of the price's currency
// (prices.customer_amount).
type CustomerAmount struct {
	MinAmount int64 `json:"min_amount,string"`
	MaxAmount int64 `json:"max_amount,string"`
}

// CreditGrant is a product's credit_grant (products.credit_grant): Amount in
// native units of Currency, a registry currency's scale or the merchant's
// unit's.
type CreditGrant struct {
	Currency         catalog.Currency `json:"currency"`
	Amount           *int64           `json:"amount,omitempty,string"`
	FromPayment      bool             `json:"from_payment,omitempty"`
	UnitPrice        *UnitPrice       `json:"unit_price,omitempty"`
	ExpiresAfterDays *int             `json:"expires_after_days,omitempty"`
}

// UnitPrice is one unit's price, in native units of a registry currency.
type UnitPrice struct {
	Amount   int64            `json:"amount,string"`
	Currency catalog.Currency `json:"currency"`
}

func scaleOf(reg currency.Registry, code catalog.Currency) (int, error) {
	u, ok := reg.Lookup(string(code))
	if !ok {
		return 0, fmt.Errorf("unknown currency %q", code)
	}
	return u.Decimals, nil
}

// meteredScale is a metered price's currency's scale. One without a
// currency (a dynamic price) holds no amounts, so needs none.
func meteredScale(reg currency.Registry, code catalog.Currency) (int, error) {
	if code == "" {
		return 0, nil
	}
	return scaleOf(reg, code)
}

// StoredMetered is a wire metered price in native units of code.
func StoredMetered(reg currency.Registry, code catalog.Currency, w *catalog.MeteredPrice) (*MeteredPrice, error) {
	if w == nil {
		return nil, nil
	}
	scale, err := meteredScale(reg, code)
	if err != nil {
		return nil, err
	}
	terms, err := ratecard.FromWire(w.MeteredTerms, scale)
	if err != nil {
		return nil, err
	}
	return &MeteredPrice{Meter: w.Meter, MeteredTerms: terms}, nil
}

// Wire is the stored metered price as the wire shows it, in code.
func (m *MeteredPrice) Wire(reg currency.Registry, code catalog.Currency) (*catalog.MeteredPrice, error) {
	if m == nil {
		return nil, nil
	}
	scale, err := meteredScale(reg, code)
	if err != nil {
		return nil, err
	}
	return &catalog.MeteredPrice{Meter: m.Meter, MeteredTerms: ratecard.ToWire(m.MeteredTerms, scale)}, nil
}

// StoredCustomerAmount is a wire customer amount in native units of code.
func StoredCustomerAmount(reg currency.Registry, code catalog.Currency, w *catalog.CustomerAmount) (*CustomerAmount, error) {
	if w == nil {
		return nil, nil
	}
	scale, err := scaleOf(reg, code)
	if err != nil {
		return nil, err
	}
	lo, err := w.MinAmount.ParseInt64(scale)
	if err != nil {
		return nil, fmt.Errorf("customer_amount.min_amount: %w", err)
	}
	hi, err := w.MaxAmount.ParseInt64(scale)
	if err != nil {
		return nil, fmt.Errorf("customer_amount.max_amount: %w", err)
	}
	return &CustomerAmount{MinAmount: lo, MaxAmount: hi}, nil
}

// Wire is the stored customer amount as the wire shows it, in code.
func (c *CustomerAmount) Wire(reg currency.Registry, code catalog.Currency) (*catalog.CustomerAmount, error) {
	if c == nil {
		return nil, nil
	}
	scale, err := scaleOf(reg, code)
	if err != nil {
		return nil, err
	}
	return &catalog.CustomerAmount{MinAmount: catalog.FormatDecimal(c.MinAmount, scale), MaxAmount: catalog.FormatDecimal(c.MaxAmount, scale)}, nil
}

// StoredCreditGrant is a wire credit grant in native units: its amount at
// its currency's scale, its unit price at the price currency's.
func StoredCreditGrant(reg currency.Registry, w *catalog.CreditGrantSpec) (*CreditGrant, error) {
	if w == nil {
		return nil, nil
	}
	out := &CreditGrant{Currency: w.Currency, FromPayment: w.FromPayment, ExpiresAfterDays: w.ExpiresAfterDays}
	if w.Amount != nil {
		scale, err := scaleOf(reg, w.Currency)
		if err != nil {
			return nil, err
		}
		n, err := w.Amount.ParseInt64(scale)
		if err != nil {
			return nil, fmt.Errorf("credit_grant.amount: %w", err)
		}
		out.Amount = &n
	}
	if p := w.UnitPrice; p != nil {
		scale, err := scaleOf(currency.Registry{}, p.Currency)
		if err != nil {
			return nil, fmt.Errorf("credit_grant.unit_price: %w", err)
		}
		n, err := p.Amount.ParseInt64(scale)
		if err != nil {
			return nil, fmt.Errorf("credit_grant.unit_price: %w", err)
		}
		out.UnitPrice = &UnitPrice{Amount: n, Currency: p.Currency}
	}
	return out, nil
}

// Wire is the stored credit grant as the wire shows it.
func (c *CreditGrant) Wire(reg currency.Registry) (*catalog.CreditGrantSpec, error) {
	if c == nil {
		return nil, nil
	}
	out := &catalog.CreditGrantSpec{Currency: c.Currency, FromPayment: c.FromPayment, ExpiresAfterDays: c.ExpiresAfterDays}
	if c.Amount != nil {
		scale, err := scaleOf(reg, c.Currency)
		if err != nil {
			return nil, err
		}
		d := catalog.FormatDecimal(*c.Amount, scale)
		out.Amount = &d
	}
	if p := c.UnitPrice; p != nil {
		scale, err := scaleOf(currency.Registry{}, p.Currency)
		if err != nil {
			return nil, err
		}
		out.UnitPrice = &catalog.UnitPrice{Amount: catalog.FormatDecimal(p.Amount, scale), Currency: p.Currency}
	}
	return out, nil
}

// UnitPriceAmount is the top-up's unit price, native, and its currency.
func (c CreditGrant) UnitPriceAmount() (int64, catalog.Currency, error) {
	if c.UnitPrice == nil {
		return 0, "", fmt.Errorf("catalog: credit_grant has no unit_price")
	}
	return c.UnitPrice.Amount, c.UnitPrice.Currency, nil
}

// storedInt64 reads a stored amount written as a JSON string or number.
func storedInt64(n json.Number) (int64, error) { return strconv.ParseInt(string(n), 10, 64) }

// UnmarshalJSON reads a customer amount stored as strings or numbers.
func (c *CustomerAmount) UnmarshalJSON(raw []byte) error {
	var v struct {
		MinAmount json.Number `json:"min_amount"`
		MaxAmount json.Number `json:"max_amount"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	lo, err := storedInt64(v.MinAmount)
	if err != nil {
		return fmt.Errorf("customer_amount.min_amount: %w", err)
	}
	hi, err := storedInt64(v.MaxAmount)
	if err != nil {
		return fmt.Errorf("customer_amount.max_amount: %w", err)
	}
	*c = CustomerAmount{MinAmount: lo, MaxAmount: hi}
	return nil
}

// UnmarshalJSON reads a credit grant stored with string or numeric amounts.
func (c *CreditGrant) UnmarshalJSON(raw []byte) error {
	var v struct {
		Currency         catalog.Currency `json:"currency"`
		Amount           *json.Number     `json:"amount"`
		FromPayment      bool             `json:"from_payment"`
		UnitPrice        *UnitPrice       `json:"unit_price"`
		ExpiresAfterDays *int             `json:"expires_after_days"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	*c = CreditGrant{Currency: v.Currency, FromPayment: v.FromPayment, UnitPrice: v.UnitPrice, ExpiresAfterDays: v.ExpiresAfterDays}
	if v.Amount != nil {
		n, err := storedInt64(*v.Amount)
		if err != nil {
			return fmt.Errorf("credit_grant.amount: %w", err)
		}
		c.Amount = &n
	}
	return nil
}

// UnmarshalJSON reads a unit price stored with a string or numeric amount.
func (p *UnitPrice) UnmarshalJSON(raw []byte) error {
	var v struct {
		Amount   json.Number      `json:"amount"`
		Currency catalog.Currency `json:"currency"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	n, err := storedInt64(v.Amount)
	if err != nil {
		return fmt.Errorf("unit_price.amount: %w", err)
	}
	*p = UnitPrice{Amount: n, Currency: v.Currency}
	return nil
}
