package catalogrules

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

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

// ValidateProperty refuses a property that is neither a key nor a JSONPath
// of keys.
func ValidateProperty(property string) error {
	if _, ok := propertyPath(property); !ok {
		return fmt.Errorf("%q is neither a property key nor a JSONPath such as $.usage.tokens", property)
	}
	return nil
}

// Event is what a meter reads of one usage event: its integer dimensions
// and its metadata, whose objects may nest.
type Event struct {
	Dimensions map[string]int64
	Metadata   map[string]any
}

// lookup is the value at property and the event field that holds it: a key
// in the dimensions, then in the metadata; a longer path in the metadata's
// nested objects. A null is absent.
func (e Event) lookup(property string) (any, string, bool) {
	keys, _ := propertyPath(property)
	if len(keys) == 1 {
		if v, ok := e.Dimensions[keys[0]]; ok {
			return v, "dimensions." + keys[0], true
		}
	}
	field := "metadata." + strings.Join(keys, ".")
	var at any = e.Metadata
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

// Quantity is what one event adds to meter m: one for a count meter,
// whatever the event carries; otherwise the integer its value property
// holds, none when the event holds none. A value that is not an integer
// from 0 to most is refused, naming its field.
func (m Meter) Quantity(e Event, most int64) (int64, error) {
	if m.Aggregation == catalog.AggregationCount {
		return 1, nil
	}
	property := strings.TrimSpace(m.ValueProperty)
	if property == "" {
		property = DefaultValueProperty
	}
	v, field, ok := e.lookup(property)
	if !ok {
		return 0, nil
	}
	if n, ok := integerOf(v); ok && n >= 0 && n <= most {
		return n, nil
	}
	if most == math.MaxInt64 {
		return 0, apperr.Invalidf("%s must be a nonnegative integer", field).WithParam(field)
	}
	return 0, apperr.Invalidf("%s must be an integer from 0 to %d", field, most).WithParam(field)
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

func integerOf(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n, err == nil
	}
	// A decoded JSON number: its text, as the request spelled it.
	text, err := json.Marshal(v)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(string(text), 10, 64)
	return n, err == nil
}
