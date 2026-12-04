package catalog

import (
	"bytes"
	"encoding/json"
)

// CreditGrantSpec describes the credit a successful payment delivers: an
// amount of one of the merchant's units (Currency), never a real currency.
// Exactly one of Amount (a pack) and FromPayment (a top-up of any amount) is
// required; a top-up names UnitPrice, the price of one unit in a real
// currency ("1 USD"), and grants what was paid divided by it. The accepted
// terms are frozen at purchase; later catalog edits do not alter a purchased
// grant. Expiry starts when the credits become available.
type CreditGrantSpec struct {
	Currency         Currency `json:"currency"`
	Amount           *int64   `json:"amount,omitempty,string"`
	FromPayment      bool     `json:"from_payment,omitempty"`
	UnitPrice        string   `json:"unit_price,omitempty"`
	ExpiresAfterDays *int     `json:"expires_after_days,omitempty"`
}

// UnitPriceAmount is UnitPrice parsed: its real currency and the price of
// one unit in that currency's native scale.
func (c CreditGrantSpec) UnitPriceAmount() (int64, Currency, error) {
	return parseAmount(c.UnitPrice)
}

// CustomerAmount is an immutable, inclusive range, in native units of the
// price's currency, that a customer may choose for a one-off credit deposit.
// The price's UnitAmount is zero; purchase requires an amount within it.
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
		UnitPrice        string       `json:"unit_price"`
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
