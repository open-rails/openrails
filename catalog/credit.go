package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/open-rails/openrails/internal/currency"
)

// CreditGrantSpec describes the credit a successful payment delivers, in a
// registry currency (Currency) or one of the merchant's units. Exactly one of
// Amount (a pack) and FromPayment (a top-up of any amount) is required. A
// unit's top-up names UnitPrice, the price of one unit in a real currency,
// and grants what was paid divided by it; a currency's grants what was paid,
// in the same currency, and names none. Amount counts native units of
// Currency at its scale, except a unit's in a document's declaration
// (ApplyProduct), which counts millionths (UnitScale) until units count
// millionths everywhere. The accepted terms are frozen at purchase; later catalog edits
// do not alter a purchased grant. Expiry starts when the credits become
// available.
type CreditGrantSpec struct {
	Currency    Currency `json:"currency"`
	Amount      *int64   `json:"amount,omitempty,string"`
	FromPayment bool     `json:"from_payment,omitempty"`
	// UnitPrice is what one unit of a from_payment grant in a merchant's
	// unit costs, in a currency.
	UnitPrice        *UnitPrice `json:"unit_price,omitempty"`
	ExpiresAfterDays *int       `json:"expires_after_days,omitempty"`
}

// UnitPrice is one unit's price: Amount native units of Currency, a currency
// of OpenRails' registry, never a merchant's unit.
type UnitPrice struct {
	Amount   int64    `json:"amount,string"`
	Currency Currency `json:"currency"`
}

// UnitPriceAmount is UnitPrice's amount, in native units, and currency.
func (c CreditGrantSpec) UnitPriceAmount() (int64, Currency, error) {
	if c.UnitPrice == nil {
		return 0, "", fmt.Errorf("catalog: credit_grant has no unit_price")
	}
	return c.UnitPrice.Amount, c.UnitPrice.Currency, nil
}

// CustomerAmount is an immutable, inclusive range, in native units of the
// price's currency (as CreditGrantSpec.Amount counts them), that a customer
// may choose for a one-off credit deposit. The price's UnitAmount is zero;
// purchase requires an amount within it.
type CustomerAmount struct {
	MinAmount int64 `json:"min_amount,string"`
	MaxAmount int64 `json:"max_amount,string"`
}

// UnmarshalJSON accepts exact numeric YAML values as well as the decimal
// strings used on the JSON wire. Field[int64] never passes through float64.
func (c *CreditGrantSpec) UnmarshalJSON(raw []byte) error {
	var value struct {
		Currency         Currency     `json:"currency"`
		Amount           Field[int64] `json:"amount"`
		FromPayment      bool         `json:"from_payment"`
		UnitPrice        *UnitPrice   `json:"unit_price"`
		ExpiresAfterDays *int         `json:"expires_after_days"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&value); err != nil {
		return err
	}
	*c = CreditGrantSpec{Currency: value.Currency, FromPayment: value.FromPayment, UnitPrice: value.UnitPrice, ExpiresAfterDays: value.ExpiresAfterDays}
	if value.Amount.Set && !value.Amount.Null {
		c.Amount = &value.Amount.Value
	}
	return nil
}

func (c *CustomerAmount) UnmarshalJSON(raw []byte) error {
	var value struct {
		MinAmount Field[int64] `json:"min_amount"`
		MaxAmount Field[int64] `json:"max_amount"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&value); err != nil {
		return err
	}
	*c = CustomerAmount{MinAmount: value.MinAmount.Value, MaxAmount: value.MaxAmount.Value}
	return nil
}

// creditGrantDocument is a credit grant as a document writes it: a pack's
// amount names its currency ("100 USD", "500 CREDITS"); a top-up names its
// currency and from_payment, and in a unit the unit's price in a currency
// (unit_price: "1 USD").
type creditGrantDocument struct {
	Currency         Field[Currency] `json:"currency,omitzero"`
	Amount           json.RawMessage `json:"amount,omitempty"`
	FromPayment      bool            `json:"from_payment,omitempty"`
	UnitPrice        json.RawMessage `json:"unit_price,omitempty"`
	ExpiresAfterDays *int            `json:"expires_after_days,omitempty"`
}

// spec reads the grant as written.
func (d creditGrantDocument) spec() (CreditGrantSpec, error) {
	cur := d.Currency
	spec := CreditGrantSpec{FromPayment: d.FromPayment, ExpiresAfterDays: d.ExpiresAfterDays}
	if present(d.Amount) {
		amount, err := readWritten("credit_grant.amount", "credit grant", d.Amount, &cur)
		if err != nil {
			return spec, fmt.Errorf("%w, with no separate currency", err)
		}
		if d.Currency.Set {
			return spec, fmt.Errorf("credit_grant takes its currency from its amount: write amount: %q, with no separate currency", Amount{Value: amount, Currency: cur.Value}.String())
		}
		spec.Amount = &amount
	}
	spec.Currency = cur.Value
	if present(d.UnitPrice) {
		var text string
		if err := json.Unmarshal(d.UnitPrice, &text); err != nil {
			return spec, fmt.Errorf("credit_grant.unit_price must be written with its currency, as in \"1 USD\"")
		}
		price, err := ParseAmount(text)
		if err != nil {
			return spec, fmt.Errorf("credit_grant.unit_price: %w", err)
		}
		spec.UnitPrice = &UnitPrice{Amount: price.Value, Currency: price.Currency}
	}
	return spec, nil
}

// validate refuses what a document may not declare: a currency neither
// registered nor a unit's, and a unit_price anywhere but a unit's top-up,
// which names one in a currency a price may be in.
func (c CreditGrantSpec) validate() error {
	_, registered := c.Currency.Units()
	if !registered && !currency.IsUnitCode(string(c.Currency)) {
		return fmt.Errorf("credit_grant.currency %q must be a registered currency or a declared merchant unit", c.Currency)
	}
	if p := c.UnitPrice; p != nil {
		if !c.FromPayment {
			return fmt.Errorf("credit_grant.unit_price: only a from_payment grant takes one: it prices the units a payment buys")
		}
		if registered {
			return fmt.Errorf("credit_grant.unit_price: a %s top-up grants what was paid and takes no unit_price", c.Currency)
		}
		written := Amount{Value: p.Amount, Currency: p.Currency}.String()
		if currency.IsUnitCode(string(p.Currency)) {
			return fmt.Errorf("credit_grant.unit_price %q is in a currency, never a merchant's unit, as in \"1 USD\"", written)
		}
		if _, err := currency.ForPrice(string(p.Currency)); err != nil {
			return fmt.Errorf("credit_grant.unit_price %q: %w", written, err)
		}
		if p.Amount <= 0 {
			return fmt.Errorf("credit_grant.unit_price must be positive")
		}
	}
	if c.FromPayment && !registered && c.UnitPrice == nil {
		return fmt.Errorf("credit_grant: a from_payment grant in a unit names what one unit costs, as in unit_price: \"1 USD\"")
	}
	return nil
}

// UnmarshalJSON reads a product as a document writes it: its credit grant
// written as creditGrantDocument, each price's amounts with their currency.
func (p *ApplyProduct) UnmarshalJSON(raw []byte) error {
	type product ApplyProduct
	var decoded struct {
		product
		CreditGrant    Field[creditGrantDocument] `json:"credit_grant,omitzero"`
		Prices         map[string]json.RawMessage `json:"prices,omitempty"`
		ProviderPrices map[string]json.RawMessage `json:"provider_prices,omitempty"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	switch grant := decoded.CreditGrant; {
	case !grant.Set:
	case grant.Null:
		decoded.product.CreditGrant = Null[CreditGrantSpec]()
	default:
		spec, err := grant.Value.spec()
		if err != nil {
			return err
		}
		decoded.product.CreditGrant = Value(spec)
	}
	var err error
	if decoded.product.Prices, err = decodeKeyed[ApplyPrice]("price", decoded.Prices); err != nil {
		return err
	}
	if decoded.product.ProviderPrices, err = decodeKeyed[ApplyProviderPrice]("provider price", decoded.ProviderPrices); err != nil {
		return err
	}
	*p = ApplyProduct(decoded.product)
	return nil
}

// decodeKeyed decodes each declaration of a map, an error naming its key.
func decodeKeyed[T any](noun string, raw map[string]json.RawMessage) (map[string]T, error) {
	if raw == nil {
		return nil, nil
	}
	out := make(map[string]T, len(raw))
	for _, key := range slices.Sorted(maps.Keys(raw)) {
		var v T
		decoder := json.NewDecoder(bytes.NewReader(raw[key]))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&v); err != nil {
			return nil, fmt.Errorf("%s %q: %w", noun, key, err)
		}
		out[key] = v
	}
	return out, nil
}

// MarshalJSON writes the product as a document does: its credit grant's
// amounts written with their currency.
func (p ApplyProduct) MarshalJSON() ([]byte, error) {
	type product ApplyProduct
	out := struct {
		product
		CreditGrant Field[creditGrantDocument] `json:"credit_grant,omitzero"`
	}{product: product(p)}
	switch grant := p.CreditGrant; {
	case !grant.Set:
	case grant.Null:
		out.CreditGrant = Null[creditGrantDocument]()
	default:
		doc := creditGrantDocument{FromPayment: grant.Value.FromPayment, ExpiresAfterDays: grant.Value.ExpiresAfterDays}
		if grant.Value.Amount != nil {
			amount, err := written(*grant.Value.Amount, grant.Value.Currency)
			if err != nil {
				return nil, fmt.Errorf("credit_grant: %w", err)
			}
			doc.Amount = json.RawMessage(fmt.Sprintf("%q", amount))
		} else {
			doc.Currency = Value(grant.Value.Currency)
		}
		if price := grant.Value.UnitPrice; price != nil {
			text, err := written(price.Amount, price.Currency)
			if err != nil {
				return nil, fmt.Errorf("credit_grant.unit_price: %w", err)
			}
			doc.UnitPrice = json.RawMessage(fmt.Sprintf("%q", text))
		}
		out.CreditGrant = Value(doc)
	}
	return json.Marshal(out)
}
