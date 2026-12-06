package config

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/open-rails/openrails/catalog"
)

// A merchant document, a file or its Vault document, writes every amount in
// major units with its currency ("5 USD", catalog.ParseAmount); the settings
// it decodes into, and the configuration API, hold major-unit decimals with
// their entry's currency beside them. A document names no such currency: an
// entry's amounts give it, and must agree. An entry whose currency matters
// without an amount writes a zero one ("0 USD"). A merchant's unit is read
// at the scale its document declares (currencies).

// merchantAmounts are where a merchant document's amounts are: entries at a
// path ("[]" walks a list), the settings' key holding their currency, their
// amounts, and whether the currency matters without one (written as zero).
var merchantAmounts = []struct {
	path     string
	currency string
	amounts  []string
	zero     bool
}{
	{"usage_billing.currencies[]", "currency", []string{"credit_limit", "minimum_invoice_amount", "collection_threshold", "delinquency_floor"}, false},
	{"balance_notices.low_amounts[]", "currency", []string{"amount"}, false},
	{"balance_notices.due_amounts[]", "currency", []string{"amount"}, false},
}

// ReadMerchantAmounts rewrites a merchant document's written amounts, in its
// decoded tree, as the major-unit decimals its settings decode, each entry's
// currency taken from them. The integer form is refused naming the written
// amount it means, and so is a separate currency; amounts of one entry in two
// currencies are refused.
func ReadMerchantAmounts(tree map[string]any) error {
	return readAmounts(tree)
}

func readAmounts(tree map[string]any) error {
	units, err := declaredUnits(tree)
	if err != nil {
		return err
	}
	return eachAmountEntry(tree, func(at string, entry map[string]any, currencyKey string, amounts []string, zero bool) error {
		separate := entryCurrency(entry, currencyKey)
		_, named := entry[currencyKey]
		delete(entry, currencyKey)
		hint := separate
		for _, key := range amounts {
			if text, ok := entry[key].(string); ok && hint == "" {
				if amount, err := catalog.ParseAmount(text); err == nil {
					hint = string(amount.Currency)
				}
			}
		}
		declared, from := "", ""
		for _, key := range amounts {
			value, ok := entry[key]
			if !ok || value == nil {
				continue
			}
			field := at + "." + key
			text, isText := value.(string)
			if !isText || digitsOnly(strings.TrimSpace(text)) {
				err := integerAmount(field, value, hint, units)
				if named {
					err = fmt.Errorf("%w, with no separate %s", err, currencyKey)
				}
				return err
			}
			amount, err := catalog.ParseAmount(text)
			if err != nil {
				return fmt.Errorf("%s: %w", field, err)
			}
			code := string(amount.Currency)
			switch {
			case named:
				return fmt.Errorf("%s takes its currency from its amounts: write %s: %q, with no separate %s", at, key, amount.String(), currencyKey)
			case declared == "":
				declared, from = code, key
				entry[currencyKey] = code
			case declared != code:
				return fmt.Errorf("%s %q is in %s, but its %s is in %s", field, amount.String(), code, from, declared)
			}
			native, err := toDeclaredScale(field, amount, units)
			if err != nil {
				return err
			}
			scale, isUnit := units[code]
			if !isUnit {
				scale, _ = catalog.AmountScale(amount.Currency)
			}
			entry[key] = string(catalog.FormatDecimal(native, scale))
		}
		if named && declared == "" {
			if !zero {
				return fmt.Errorf("%s names its currency through its amounts: write one, as in %s: \"0 %s\", with no separate %s", at, amounts[0], strings.ToUpper(separate), currencyKey)
			}
			return fmt.Errorf("%s takes its currency from its amounts: write %s: \"0 %s\", with no separate %s", at, amounts[0], strings.ToUpper(separate), currencyKey)
		}
		return nil
	})
}

// WriteMerchantAmounts rewrites a merchant document's amounts, in the tree
// its settings encode to (major-unit decimals), as a document writes them:
// each with its entry's currency, which the entry then does not name.
func WriteMerchantAmounts(tree map[string]any) error {
	return writeAmounts(tree, func(text string, scale int) (int64, error) { return catalog.Decimal(text).ParseInt64(scale) })
}

// WriteStoredMerchantAmounts is WriteMerchantAmounts of a document an earlier
// build stored, its amounts native units of their currencies.
func WriteStoredMerchantAmounts(tree map[string]any) error {
	return writeAmounts(tree, func(text string, _ int) (int64, error) { return strconv.ParseInt(text, 10, 64) })
}

func writeAmounts(tree map[string]any, native func(text string, scale int) (int64, error)) error {
	units, err := declaredUnits(tree)
	if err != nil {
		return err
	}
	return eachAmountEntry(tree, func(at string, entry map[string]any, currencyKey string, amounts []string, zero bool) error {
		code := strings.ToUpper(entryCurrency(entry, currencyKey))
		delete(entry, currencyKey)
		if code == "" {
			for _, key := range amounts {
				if value, ok := entry[key]; ok && value != nil && value != "" {
					return fmt.Errorf("%s.%s: an amount names its currency (%s)", at, key, currencyKey)
				}
			}
			return nil
		}
		wrote := false
		for _, key := range amounts {
			value, ok := entry[key]
			if !ok || value == nil {
				continue
			}
			value = zeroIfEmpty(value)
			wrote = true
			field := at + "." + key
			scale, isUnit := units[code]
			if !isUnit {
				var err error
				scale, err = catalog.AmountScale(catalog.Currency(code))
				if err != nil {
					return fmt.Errorf("%s: %w", field, err)
				}
			}
			n, err := native(strings.TrimSpace(fmt.Sprint(value)), scale)
			if err != nil {
				return fmt.Errorf("%s: %w", field, err)
			}
			entry[key] = catalog.FormatDecimal(n, scale).String() + " " + code
		}
		if !wrote && zero {
			entry[amounts[0]] = catalog.Amount{Currency: catalog.Currency(code)}.String()
		}
		return nil
	})
}

// eachAmountEntry calls f with each entry holding amounts, named by its path.
func eachAmountEntry(tree map[string]any, f func(at string, entry map[string]any, currencyKey string, amounts []string, zero bool) error) error {
	for _, spec := range merchantAmounts {
		if err := walkEntries(tree, strings.Split(spec.path, "."), "", func(at string, entry map[string]any) error {
			return f(at, entry, spec.currency, spec.amounts, spec.zero)
		}); err != nil {
			return err
		}
	}
	return nil
}

func walkEntries(node any, steps []string, at string, f func(string, map[string]any) error) error {
	object, ok := node.(map[string]any)
	if !ok {
		return nil
	}
	if len(steps) == 0 {
		return f(at, object)
	}
	key, list := strings.CutSuffix(steps[0], "[]")
	child, ok := object[key]
	if !ok || child == nil {
		return nil
	}
	path := key
	if at != "" {
		path = at + "." + key
	}
	if !list {
		return walkEntries(child, steps[1:], path, f)
	}
	items, ok := child.([]any)
	if !ok {
		return nil
	}
	for i, item := range items {
		if err := walkEntries(item, steps[1:], fmt.Sprintf("%s[%d]", path, i), f); err != nil {
			return err
		}
	}
	return nil
}

// declaredUnits are the merchant's own units its document declares, by code,
// with their scale.
// A scale outside 0 to catalog.UnitScale is refused: it divides amounts.
func declaredUnits(tree map[string]any) (map[string]int, error) {
	out := map[string]int{}
	list, _ := tree["pricing_units"].([]any)
	for i, item := range list {
		unit, _ := item.(map[string]any)
		code, _ := unit["code"].(string)
		if code == "" {
			continue
		}
		scale := 0
		if raw, ok := unit["scale"]; ok && raw != nil {
			n, err := strconv.Atoi(strings.TrimSpace(fmt.Sprint(raw)))
			if err != nil || n < 0 || n > catalog.UnitScale {
				return nil, fmt.Errorf("pricing_units[%d].scale must be a whole number from 0 to %d", i, catalog.UnitScale)
			}
			scale = n
		}
		out[strings.ToUpper(strings.TrimSpace(code))] = scale
	}
	return out, nil
}

func entryCurrency(entry map[string]any, key string) string {
	code, _ := entry[key].(string)
	return strings.TrimSpace(code)
}

// toDeclaredScale is a written amount's native units: a merchant's unit's in
// the scale its document declares.
func toDeclaredScale(field string, a catalog.Amount, units map[string]int) (int64, error) {
	scale, unit := units[string(a.Currency)]
	if !unit {
		return a.Value, nil
	}
	factor := int64(math.Pow10(catalog.UnitScale - scale))
	if a.Value%factor != 0 {
		return 0, fmt.Errorf("%s %q: %s counts %d decimal places", field, a.String(), a.Currency, scale)
	}
	return a.Value / factor, nil
}

// integerAmount refuses the integer form, naming the written amount it means
// when the entry's currency says.
func integerAmount(field string, value any, code string, units map[string]int) error {
	text := strings.TrimSpace(fmt.Sprint(value))
	if n, ok := value.(json.Number); ok {
		text = n.String()
	}
	if native, err := strconv.ParseInt(text, 10, 64); err == nil && code != "" {
		code = strings.ToUpper(code)
		if _, err := catalog.AmountScale(catalog.Currency(code)); err == nil {
			if scale, unit := units[code]; unit {
				native *= int64(math.Pow10(catalog.UnitScale - scale))
			}
			return fmt.Errorf("%s %q needs a currency: write %q", field, text, catalog.Amount{Value: native, Currency: catalog.Currency(code)}.String())
		}
	}
	return fmt.Errorf("%s %q needs a currency: write it in major units, as in \"5 USD\"", field, text)
}

func digitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for _, d := range strings.TrimPrefix(s, "-") {
		if d < '0' || d > '9' {
			return false
		}
	}
	return true
}

// StoredMerchantAmounts rewrites the amounts of a merchant document's tree,
// as its settings encode (major-unit decimals), as native units of their
// entry's currency: the form its history records.
func StoredMerchantAmounts(tree map[string]any) error {
	return convertAmounts(tree, func(text string, scale int) (string, error) {
		n, err := catalog.Decimal(text).ParseInt64(scale)
		return strconv.FormatInt(n, 10), err
	})
}

// WireMerchantAmounts is StoredMerchantAmounts' inverse: a recorded tree's
// native units as the decimals its settings decode.
func WireMerchantAmounts(tree map[string]any) error {
	return convertAmounts(tree, func(text string, scale int) (string, error) {
		n, err := strconv.ParseInt(text, 10, 64)
		return string(catalog.FormatDecimal(n, scale)), err
	})
}

func convertAmounts(tree map[string]any, convert func(text string, scale int) (string, error)) error {
	units, err := declaredUnits(tree)
	if err != nil {
		return err
	}
	return eachAmountEntry(tree, func(at string, entry map[string]any, currencyKey string, amounts []string, _ bool) error {
		code := strings.ToUpper(entryCurrency(entry, currencyKey))
		for _, key := range amounts {
			value, ok := entry[key]
			if !ok || value == nil {
				continue
			}
			value = zeroIfEmpty(value)
			scale, isUnit := units[code]
			if !isUnit {
				var err error
				if scale, err = catalog.AmountScale(catalog.Currency(code)); err != nil {
					return fmt.Errorf("%s.%s: %w", at, key, err)
				}
			}
			out, err := convert(strings.TrimSpace(fmt.Sprint(value)), scale)
			if err != nil {
				return fmt.Errorf("%s.%s: %w", at, key, err)
			}
			entry[key] = out
		}
		return nil
	})
}

// zeroIfEmpty is an amount the settings hold as an empty decimal (an amount
// field that is not optional, left unset) as zero, as an int64 held it.
func zeroIfEmpty(value any) any {
	if value == "" {
		return "0"
	}
	return value
}
