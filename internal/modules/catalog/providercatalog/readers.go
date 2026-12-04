package providercatalog

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// currencyCode is a currency code a price may state.
var currencyCode = regexp.MustCompile(`^[A-Z][A-Z0-9]{2,9}$`)

type stripeJSON struct {
	Object     string          `json:"object"`
	ID         string          `json:"id"`
	Nickname   string          `json:"nickname"`
	Active     bool            `json:"active"`
	Deleted    bool            `json:"deleted"`
	Product    json.RawMessage `json:"product"`
	Currency   string          `json:"currency"`
	Created    int64           `json:"created"`
	UnitAmount *int64          `json:"unit_amount"`
	Recurring  *struct {
		Interval      string `json:"interval"`
		IntervalCount int    `json:"interval_count"`
	} `json:"recurring"`
}

// StripeProduct reads a product's id and whether it is live (active, not
// deleted); ok is false for anything else.
func StripeProduct(raw json.RawMessage) (id string, live, ok bool) {
	var s stripeJSON
	if json.Unmarshal(raw, &s) != nil || s.ID == "" || s.Object != "product" {
		return "", false, false
	}
	return s.ID, s.Active && !s.Deleted, true
}

// StripePrice parses a Stripe price object, as a list, a by-id read or a
// subscription item states it. Its product's state is not in it.
func StripePrice(raw json.RawMessage) (Price, error) {
	var s stripeJSON
	if err := json.Unmarshal(raw, &s); err != nil || s.ID == "" || s.Object != "price" {
		return Price{}, fmt.Errorf("stripe price is unreadable")
	}
	p := Price{Ref: s.ID, Name: strings.TrimSpace(s.Nickname), ProductRef: stripeRef(s.Product), Retired: !s.Active || s.Deleted}
	if s.Created > 0 {
		p.CreatedAt = time.Unix(s.Created, 0).UTC()
	}
	if code := moneyutil.NormalizeCurrency(s.Currency); currencyCode.MatchString(code) {
		p.Currency = code
	}
	// A currency OpenRails does not hold leaves no amount: mapping the price
	// is refused, the rest of the catalog is not.
	if s.UnitAmount != nil {
		if amount, err := majorUnits(*s.UnitAmount, p.Currency); err == nil {
			p.Amount = amount
		}
	}
	if s.Recurring != nil && s.Recurring.IntervalCount > 0 {
		switch n := s.Recurring.IntervalCount; s.Recurring.Interval {
		case "day":
			p.IntervalHours = n * 24
		case "week":
			p.IntervalHours = n * 7 * 24
		case "month":
			p.IntervalMonths = n
		case "year":
			p.IntervalMonths = n * 12
		}
	}
	return p, nil
}

// stripeRef reads an expandable field: an id, or an object with one.
func stripeRef(raw json.RawMessage) string {
	var id string
	if json.Unmarshal(raw, &id) == nil {
		return id
	}
	var obj struct{ ID string }
	_ = json.Unmarshal(raw, &obj)
	return obj.ID
}

// majorUnits writes a minor-unit amount (cents) as its decimal major units.
func majorUnits(minor int64, currency string) (string, error) {
	cur, ok := moneyutil.LookupCurrency(currency)
	if !ok {
		return "", fmt.Errorf("unknown currency %q", currency)
	}
	if minor < 0 {
		return "", fmt.Errorf("negative amount %d", minor)
	}
	digits := strconv.FormatInt(minor, 10)
	if cur.MinorDecimals == 0 {
		return digits, nil
	}
	if pad := cur.MinorDecimals + 1 - len(digits); pad > 0 {
		digits = strings.Repeat("0", pad) + digits
	}
	cut := len(digits) - cur.MinorDecimals
	return digits[:cut] + "." + digits[cut:], nil
}
