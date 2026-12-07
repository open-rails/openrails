package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// A document writes every amount as an Amount ("0.001 USD"); its Go
// declaration holds major-unit Decimal values. The integer form is refused
// with the written amount it means.

// readWritten reads a document's amount field in the currency its
// declaration is in (owner names that declaration), which an unset currency
// takes from it.
func readWritten(field, owner string, raw json.RawMessage, in *Field[Currency]) (Decimal, error) {
	text := strings.TrimSpace(string(raw))
	if len(text) > 0 && text[0] == '"' {
		if err := json.Unmarshal(raw, &text); err != nil {
			return "", fmt.Errorf("%s: %w", field, err)
		}
		text = strings.TrimSpace(text)
	}
	if text != "" && digits(text) {
		return "", integerForm(field, text, in)
	}
	a, err := ParseAmount(text)
	if err != nil {
		return "", fmt.Errorf("%s: %w", field, err)
	}
	scale, err := AmountScale(a.Currency)
	if err != nil {
		return "", fmt.Errorf("%s: %w", field, err)
	}
	d := FormatDecimal(a.Value, scale)
	if !in.Set || in.Null || in.Value == "" {
		*in = Value(a.Currency)
		return d, nil
	}
	if !strings.EqualFold(string(in.Value), string(a.Currency)) {
		return "", fmt.Errorf("%s %q is in %s, but its %s is in %s", field, a.String(), a.Currency, owner, strings.ToUpper(string(in.Value)))
	}
	return d, nil
}

// integerForm refuses an amount in native units, naming the written amount
// it means in a registry currency. A merchant's unit counts its own scale, so
// none is computed for it.
func integerForm(field, text string, in *Field[Currency]) error {
	if in.Set && !in.Null && in.Value != "" {
		code := Currency(strings.ToUpper(string(in.Value)))
		if _, registered := code.Units(); registered {
			if n, err := json.Number(text).Int64(); err == nil {
				return fmt.Errorf("%s %q needs a currency: write %q", field, text, Amount{Value: n, Currency: code}.String())
			}
		}
		if _, err := AmountScale(code); err == nil {
			return fmt.Errorf("%s %q needs a currency: write the amount in %s, as in \"100 %s\"", field, text, code, code)
		}
	}
	return fmt.Errorf("%s %q needs a currency: write it in major units, as in \"0.001 USD\"", field, text)
}

// written is a major-unit Decimal of cur as a document writes it ("9.99 USD").
func written(value Decimal, cur Currency) (string, error) {
	scale, err := AmountScale(cur)
	if err != nil {
		return "", err
	}
	n, err := value.ParseInt64(scale)
	if err != nil {
		return "", err
	}
	return FormatDecimal(n, scale).String() + " " + strings.ToUpper(string(cur)), nil
}

// A rate card's amounts are its fields whose names end in "amount": every
// one a Decimal (TestRateCardAmountsAreNamedAmount).
func rateCardAmount(key string) bool { return strings.HasSuffix(key, "amount") }

// A metered price's quantities are written as decimals in the meter's unit
// ("1.5"): its rate card's tier bounds and package sizes.
func rateCardQuantity(key string) bool {
	return key == "up_to" || key == "package_size" || key == "free_units"
}

// readQuantity is a document's quantity, a number or a numeric string in the
// meter's unit, canonicalized as a Decimal string.
func readQuantity(path string, value any) (any, error) {
	text := fmt.Sprint(value)
	n, err := ParseQuantity(text)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return string(FormatQuantity(n)), nil
}

// writeQuantity canonicalizes a Decimal quantity string for document output.
func writeQuantity(path string, value any) (any, error) {
	text, _ := value.(string)
	n, err := Decimal(text).ParseQuantity()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return string(FormatQuantity(n)), nil
}

// meteredQuantities converts a metered price tree's quantities with convert.
func meteredQuantities(top map[string]any, convert func(path string, value any) (any, error)) error {
	if top["pricing"] == nil {
		return nil
	}
	return walkRateCard(top["pricing"], "pricing", rateCardQuantity, convert)
}

// refuseUnitAmount rejects a document's unit_amount field, naming the written
// amount it means without failing raw JSON decoding on unquoted numbers or
// formatting a nil error when a currency was already written.
func refuseUnitAmount(prefix, noun string, raw json.RawMessage, hint Field[Currency]) error {
	if !present(raw) {
		return fmt.Errorf("%sa document writes a %s's amount, not its unit_amount", prefix, noun)
	}
	d, err := readWritten("unit_amount", "price", raw, &hint)
	if err != nil {
		return fmt.Errorf("%sa document writes a %s's amount, not its unit_amount: %w", prefix, noun, err)
	}
	return fmt.Errorf("%sa document writes a %s's amount, not its unit_amount: write amount: %q", prefix, noun, d.String()+" "+strings.ToUpper(string(hint.Value)))
}

// normalizeMeteredTree lifts flattened pricing fields (model, per_unit,
// tiered, package) into pricing and infers pricing.model from a sole charge
// model block when omitted. Conflicting declarations are refused.
func normalizeMeteredTree(top map[string]any) error {
	pricingKeys := []string{"model", "per_unit", "tiered", "package"}
	hasFlatPricing := false
	for _, k := range pricingKeys {
		if _, ok := top[k]; ok {
			hasFlatPricing = true
			break
		}
	}
	if _, hasPricing := top["pricing"]; hasPricing && hasFlatPricing {
		return fmt.Errorf("pricing cannot be combined with top-level pricing fields (model, per_unit, tiered, package)")
	}
	if hasFlatPricing {
		pricing := map[string]any{}
		for _, k := range pricingKeys {
			if v, ok := top[k]; ok {
				pricing[k] = v
				delete(top, k)
			}
		}
		top["pricing"] = pricing
	}
	pricing, ok := top["pricing"].(map[string]any)
	if !ok || pricing == nil {
		return nil
	}
	var setBlocks []string
	for _, block := range []string{"per_unit", "tiered", "package"} {
		if v, exists := pricing[block]; exists && v != nil {
			setBlocks = append(setBlocks, block)
		}
	}
	if len(setBlocks) > 1 {
		return fmt.Errorf("pricing can declare at most one charge model block (per_unit, tiered, or package)")
	}
	if len(setBlocks) == 1 {
		block := setBlocks[0]
		modelVal, hasModel := pricing["model"]
		if !hasModel || modelVal == nil || modelVal == "" {
			pricing["model"] = block
		} else if modelStr, ok := modelVal.(string); ok && modelStr != block {
			return fmt.Errorf("pricing: model %q conflicts with %s block", modelStr, block)
		}
	}
	return nil
}

// decodeMetered reads a document's metered price, its rate card's amounts
// written with currencies, into Decimal fields.
func decodeMetered(raw json.RawMessage, in *Field[Currency]) (*MeteredPrice, error) {
	tree, err := decodeTree(raw)
	if err != nil {
		return nil, err
	}
	top, ok := tree.(map[string]any)
	if ok {
		if err := normalizeMeteredTree(top); err != nil {
			return nil, err
		}
		if err := meteredQuantities(top, readQuantity); err != nil {
			return nil, err
		}
	}
	if ok && top["pricing"] != nil {
		if err := walkRateCard(top["pricing"], "pricing", rateCardAmount, func(path string, value any) (any, error) {
			raw, err := json.Marshal(value)
			if err != nil {
				return nil, err
			}
			// Amounts of a price naming no currency, as an earlier build
			// stored and writes them: read so the catalog decodes, refused by
			// Application.Validate.
			if text := strings.Trim(string(raw), `"`); Decimal(text).Valid() && (!in.Set || in.Null || in.Value == "") {
				return text, nil
			}
			d, err := readWritten(path, "price", raw, in)
			return string(d), err
		}); err != nil {
			return nil, err
		}
	}
	native, err := json.Marshal(tree)
	if err != nil {
		return nil, err
	}
	var out MeteredPrice
	decoder := json.NewDecoder(bytes.NewReader(native))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// encodeMetered writes a metered price as a document does. One with amounts
// and no currency keeps its bare decimals, which decode and which
// Application.Validate refuses naming the fix.
func encodeMetered(m MeteredPrice, cur Currency) (json.RawMessage, error) {
	native, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	tree, err := decodeTree(native)
	if err != nil {
		return nil, err
	}
	top, ok := tree.(map[string]any)
	if ok {
		if err := meteredQuantities(top, writeQuantity); err != nil {
			return nil, err
		}
	}
	if ok && top["pricing"] != nil {
		if err := walkRateCard(top["pricing"], "pricing", rateCardAmount, func(path string, value any) (any, error) {
			text, _ := value.(string)
			if cur == "" {
				return text, nil
			}
			return written(Decimal(text), cur)
		}); err != nil {
			return nil, err
		}
	}
	return json.Marshal(tree)
}

func decodeTree(raw json.RawMessage) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var tree any
	if err := decoder.Decode(&tree); err != nil {
		return nil, err
	}
	return tree, nil
}

// walkRateCard replaces every field of a rate card's JSON tree that match
// names, in key order, with what convert makes of it.
func walkRateCard(node any, path string, match func(key string) bool, convert func(path string, value any) (any, error)) error {
	switch v := node.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(func(yield func(string) bool) {
			for k := range v {
				if !yield(k) {
					return
				}
			}
		}) {
			child, at := v[key], path+"."+key
			switch child.(type) {
			case map[string]any, []any:
				if err := walkRateCard(child, at, match, convert); err != nil {
					return err
				}
			default:
				if !match(key) || child == nil {
					continue
				}
				converted, err := convert(at, child)
				if err != nil {
					return err
				}
				v[key] = converted
			}
		}
	case []any:
		for i, child := range v {
			if err := walkRateCard(child, fmt.Sprintf("%s[%d]", path, i), match, convert); err != nil {
				return err
			}
		}
	}
	return nil
}

// customerAmountDocument is a customer_amount range as a document writes it.
type customerAmountDocument struct {
	MinAmount json.RawMessage `json:"min_amount"`
	MaxAmount json.RawMessage `json:"max_amount"`
}

func (d customerAmountDocument) native(in *Field[Currency]) (CustomerAmount, error) {
	var out CustomerAmount
	var err error
	if out.MinAmount, err = readWritten("customer_amount.min_amount", "price", d.MinAmount, in); err != nil {
		return out, err
	}
	out.MaxAmount, err = readWritten("customer_amount.max_amount", "price", d.MaxAmount, in)
	return out, err
}

func writtenCustomerAmount(c CustomerAmount, cur Currency) (map[string]string, error) {
	lo, err := written(c.MinAmount, cur)
	if err != nil {
		return nil, err
	}
	hi, err := written(c.MaxAmount, cur)
	if err != nil {
		return nil, err
	}
	return map[string]string{"min_amount": lo, "max_amount": hi}, nil
}
