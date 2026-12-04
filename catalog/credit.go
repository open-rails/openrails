package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// CreditGrantSpec describes the prepaid currency balance delivered by a
// successful payment. Exactly one of Amount and FromPayment is required.
// The accepted terms are frozen at purchase; later catalog edits do not
// alter a purchased lot. Expiry starts when the credits become available.
type CreditGrantSpec struct {
	Currency         Currency `json:"currency"`
	Amount           *int64   `json:"amount,omitempty,string"`
	FromPayment      bool     `json:"from_payment,omitempty"`
	ExpiresAfterDays *int     `json:"expires_after_days,omitempty"`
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
		ExpiresAfterDays *int         `json:"expires_after_days"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&value); err != nil {
		return err
	}
	*c = CreditGrantSpec{Currency: value.Currency, FromPayment: value.FromPayment, ExpiresAfterDays: value.ExpiresAfterDays}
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

// creditGrantDocument is a credit grant as a document writes it: its amount
// written with its currency ("25 USD", "500 CREDITS"), which it takes from
// it, or, granting what was paid, its currency and from_payment.
type creditGrantDocument struct {
	Currency         Field[Currency] `json:"currency,omitzero"`
	Amount           json.RawMessage `json:"amount,omitempty"`
	FromPayment      bool            `json:"from_payment,omitempty"`
	ExpiresAfterDays *int            `json:"expires_after_days,omitempty"`
}

// UnmarshalJSON reads a product as a document writes it: its credit grant's
// amount written with its currency.
func (p *ApplyProduct) UnmarshalJSON(raw []byte) error {
	type product ApplyProduct
	var decoded struct {
		product
		CreditGrant Field[creditGrantDocument] `json:"credit_grant,omitzero"`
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
		cur := grant.Value.Currency
		spec := CreditGrantSpec{FromPayment: grant.Value.FromPayment, ExpiresAfterDays: grant.Value.ExpiresAfterDays}
		if present(grant.Value.Amount) {
			amount, err := readWritten("credit_grant.amount", "credit grant", grant.Value.Amount, &cur)
			if err != nil {
				return fmt.Errorf("%w, with no separate currency", err)
			}
			if grant.Value.Currency.Set {
				return fmt.Errorf("credit_grant takes its currency from its amount: write amount: %q, with no separate currency", Amount{Value: amount, Currency: cur.Value}.String())
			}
			spec.Amount = &amount
		}
		spec.Currency = cur.Value
		decoded.product.CreditGrant = Value(spec)
	}
	*p = ApplyProduct(decoded.product)
	return nil
}

// MarshalJSON writes the product as a document does: its credit grant's
// amount written with its currency.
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
		out.CreditGrant = Value(doc)
	}
	return json.Marshal(out)
}
