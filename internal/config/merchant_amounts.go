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
// it decodes into, and the configuration API, hold native units with their
// entry's currency beside them. A document names no such currency: an
// entry's amounts give it, and must agree. An entry whose currency matters
// without an amount (a trust tier requirement of days alone) writes a zero
// one ("0 USD"). A merchant's unit is written to catalog.UnitScale places and
// held in the scale its document declares (currencies).

// merchantAmounts are where a merchant document's amounts are: entries at a
// path ("[]" walks a list), the settings' key holding their currency, their
// amounts, whether the currency matters without one (written as zero), and
// the entry whose currency they share (a policy level's is its policy's).
var merchantAmounts = []struct {
	path     string
	currency string
	amounts  []string
	zero     bool
	shares   string
}{
	{"usage_billing.currencies[]", "currency", []string{"credit_limit", "minimum_invoice_amount", "collection_threshold", "delinquency_floor"}, false, ""},
	{"balance_notices.low_amounts[]", "currency", []string{"amount"}, false, ""},
	{"balance_notices.due_amounts[]", "currency", []string{"amount"}, false, ""},
	{"billing_policy", "policy_currency", policyAmounts, false, ""},
	{"billing_policy.levels[]", "policy_currency", policyAmounts, false, "billing_policy"},
	{"billing_policy.bad_spend_windows[]", "currency", []string{"limit"}, false, ""},
	{"billing_policy.levels[].bad_spend_windows[]", "currency", []string{"limit"}, false, ""},
	{"trust_tiers[].requirements[]", "currency", []string{"net_paid_amount"}, true, ""},
	{"delegated_invoker_wasted_spend_limits[]", "currency", []string{"limit"}, false, ""},
}

var policyAmounts = []string{"outstanding_cap_amount", "collection_threshold_amount", "delinquency_amount_floor"}

// eachShared calls f with each entry that shares its parent's currency, and
// the parent.
func eachShared(tree map[string]any, f func(at string, entry, parent map[string]any, currencyKey string) error) error {
	for _, spec := range merchantAmounts {
		if spec.shares == "" {
			continue
		}
		rest := strings.Split(strings.TrimPrefix(spec.path, spec.shares+"."), ".")
		if err := walkEntries(tree, strings.Split(spec.shares, "."), "", func(parentAt string, parent map[string]any) error {
			return walkEntries(parent, rest, parentAt, func(at string, entry map[string]any) error {
				return f(at, entry, parent, spec.currency)
			})
		}); err != nil {
			return err
		}
	}
	return nil
}

// ReadMerchantAmounts rewrites a merchant document's written amounts, in its
// decoded tree, as the native units its settings decode, each entry's
// currency taken from them. The integer form is refused naming the written
// amount it means, and so is a separate currency; amounts of one entry in two
// currencies are refused.
func ReadMerchantAmounts(tree map[string]any) error {
	if err := readAmounts(tree); err != nil {
		return err
	}
	// A level's amounts are in its policy's currency, which the policy holds.
	return eachShared(tree, func(at string, entry, parent map[string]any, currencyKey string) error {
		code := entryCurrency(entry, currencyKey)
		delete(entry, currencyKey)
		switch held := entryCurrency(parent, currencyKey); {
		case code == "":
		case held == "":
			parent[currencyKey] = code
		case held != code:
			return fmt.Errorf("%s's amounts are in %s, but its policy's are in %s", at, code, held)
		}
		return nil
	})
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
			entry[key] = strconv.FormatInt(native, 10)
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

// WriteMerchantAmounts rewrites a merchant document's native amounts, in the
// tree its settings encode to, as a document writes them: each with its
// entry's currency, which the entry then does not name.
func WriteMerchantAmounts(tree map[string]any) error {
	units, err := declaredUnits(tree)
	if err != nil {
		return err
	}
	if err := eachShared(tree, func(_ string, entry, parent map[string]any, currencyKey string) error {
		if code := entryCurrency(parent, currencyKey); code != "" {
			entry[currencyKey] = code
		}
		return nil
	}); err != nil {
		return err
	}
	return eachAmountEntry(tree, func(at string, entry map[string]any, currencyKey string, amounts []string, zero bool) error {
		code := strings.ToUpper(entryCurrency(entry, currencyKey))
		delete(entry, currencyKey)
		if code == "" {
			for _, key := range amounts {
				if value, ok := entry[key]; ok && value != nil {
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
			wrote = true
			field := at + "." + key
			native, err := strconv.ParseInt(strings.TrimSpace(fmt.Sprint(value)), 10, 64)
			if err != nil {
				return fmt.Errorf("%s: %w", field, err)
			}
			if scale, unit := units[code]; unit {
				factor := int64(math.Pow10(catalog.UnitScale - scale))
				if native > math.MaxInt64/factor || native < math.MinInt64/factor {
					return fmt.Errorf("%s: %d %s is past what a document writes", field, native, code)
				}
				native *= factor
			}
			entry[key] = catalog.Amount{Value: native, Currency: catalog.Currency(code)}.String()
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
	list, _ := tree["currencies"].([]any)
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
				return nil, fmt.Errorf("currencies[%d].scale must be a whole number from 0 to %d", i, catalog.UnitScale)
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
