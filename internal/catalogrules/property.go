package catalogrules

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// DefaultValueProperty is where a meter that names no value property reads
// its value: Stripe's default payload key.
const DefaultValueProperty = "value"

// A meter names an event property as a key (tokens) or, as OpenMeter does,
// a JSONPath of keys into nested objects ($.tokens, $.usage.tokens).

// propertyPath is a property's keys, outermost first; ok is false for one
// that is neither a key nor a JSONPath of keys.
func propertyPath(property string) ([]string, bool) {
	keys := []string{property}
	if rest, ok := strings.CutPrefix(property, "$."); ok {
		keys = strings.Split(rest, ".")
	}
	for _, k := range keys {
		if k == "" || strings.ContainsAny(k, ".$[]*'\" \t\r\n") {
			return keys, false
		}
	}
	return keys, true
}

// PropertyPath splits a validated property into its nested JSON object keys,
// outermost first.
func PropertyPath(property string) ([]string, error) {
	keys, ok := propertyPath(property)
	if !ok {
		return nil, fmt.Errorf("%q is neither a property key nor a JSONPath such as $.usage.tokens", property)
	}
	return keys, nil
}

// ValidateProperty refuses a property that is neither a key nor a JSONPath
// of keys.
func ValidateProperty(property string) error {
	_, err := PropertyPath(property)
	return err
}

// Event is what a meter reads of one usage event: its properties, whose
// objects may nest. An Estimate is an admission's guess at an event: a value
// it leaves out counts as none, where an event's is refused.
type Event struct {
	Properties map[string]any
	Estimate   bool
}

// lookup is the value at property and the event field that holds it: a key
// of the properties, or a path into their nested objects. A null is absent,
// and so is anything at a property that is neither a key nor a path.
func (e Event) lookup(property string) (any, string, bool) {
	keys, valid := propertyPath(property)
	field := "properties." + strings.Join(keys, ".")
	if !valid {
		return nil, field, false
	}
	var at any = e.Properties
	for _, k := range keys {
		object, ok := asObject(at)
		if !ok {
			return nil, field, false
		}
		if at, ok = object[k]; !ok || at == nil {
			return nil, field, false
		}
	}
	return at, field, true
}

// Text is the property's value as a dimension compares it, and the event
// field that holds it: a string, number or boolean as text; "" when the
// event holds none, or an object or array.
func (e Event) Text(property string) (string, string) {
	v, field, ok := e.lookup(property)
	if !ok {
		return "", field
	}
	switch x := v.(type) {
	case string:
		return x, field
	case json.Number:
		return x.String(), field
	case int64:
		return strconv.FormatInt(x, 10), field
	}
	raw, err := json.Marshal(v)
	if err != nil || len(raw) == 0 || raw[0] == '{' || raw[0] == '[' {
		return "", field
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s, field
	}
	return string(raw), field
}

// Quantity is what one event adds to meter m, in micro-units: a count
// meter's catalog.Unit, whatever the event carries; otherwise the decimal
// its value property holds, a JSON number or a numeric string in the
// meter's unit, read exactly. An event that holds none is refused
// usage_value_missing, as OpenMeter and Stripe refuse it (an estimate's
// counts as none); a value that is not a decimal of at most six places from
// 0 to billing.MaxUsageValue micro-units is refused invalid_param. Each
// names its field.
func (m Meter) Quantity(e Event) (int64, error) {
	if m.Aggregation == catalog.AggregationCount {
		return catalog.Unit, nil
	}
	property := strings.TrimSpace(m.ValueProperty)
	if property == "" {
		property = DefaultValueProperty
	}
	v, field, ok := e.lookup(property)
	if !ok && e.Estimate {
		return 0, nil
	}
	if !ok {
		return 0, apperr.New(http.StatusUnprocessableEntity, billing.CodeUsageValueMissing,
			fmt.Sprintf("meter %q reads the event's value at %s, which it does not hold", m.Key, field)).WithParam(field)
	}
	text, isNumber := numberText(v)
	if !isNumber {
		return 0, apperr.Invalidf("%s must be a number or a numeric string", field).WithParam(field)
	}
	n, err := catalog.ParseQuantity(text)
	switch {
	case err == nil && n > billing.MaxUsageValue:
		err = fmt.Errorf("%q is more than one event counts", text)
		fallthrough
	case err != nil:
		return 0, apperr.Invalidf("%s: %s (a value is from 0 to %s, to %d decimal places)", field, err, catalog.FormatQuantity(billing.MaxUsageValue), catalog.UnitScale).WithParam(field)
	}
	return n, nil
}

// Property is the event property dimension reads: the one m declares for
// it, else the dimension's own name.
func (m Meter) Property(dimension string) string {
	if p := strings.TrimSpace(m.Dimensions[dimension]); p != "" {
		return p
	}
	return dimension
}

// Admits reports whether filter admits e: each dimension it names reads one
// of its values.
func (m Meter) Admits(filter map[string][]string, e Event) bool {
	for dimension, allowed := range filter {
		if value, _ := e.Text(m.Property(dimension)); !slices.Contains(allowed, value) {
			return false
		}
	}
	return true
}

// asObject is v as a JSON object: a host's own map or struct reads as its
// JSON does.
func asObject(v any) (map[string]any, bool) {
	if m, ok := v.(map[string]any); ok {
		return m, true
	}
	raw, err := json.Marshal(v)
	if err != nil || len(raw) == 0 || raw[0] != '{' {
		return nil, false
	}
	var m map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&m) != nil {
		return nil, false
	}
	return m, true
}

// numberText is a value's number as the sender wrote it: a string's text,
// a decoded JSON number's, or a host's own Go number as JSON writes it.
func numberText(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case json.Number:
		return x.String(), true
	case bool, map[string]any, []any:
		return "", false
	}
	text, err := json.Marshal(v)
	if err != nil || len(text) == 0 || (text[0] != '-' && (text[0] < '0' || text[0] > '9')) {
		return "", false
	}
	return string(text), true
}
