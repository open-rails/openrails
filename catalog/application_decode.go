package catalog

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/configdocument"
)

// ReadFile reads a catalog file: YAML (.yaml, .yml) or JSON (.json). Pass the
// result as a declared merchant's Catalog. A catalog held in memory (go:embed) uses
// ParseApplicationYAML or ParseApplicationJSON instead.
func ReadFile(path string) (*Application, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var app *Application
	switch strings.ToLower(filepath.Ext(path)) {
	case ".yaml", ".yml":
		app, err = ParseApplicationYAML(raw)
	case ".json":
		app, err = ParseApplicationJSON(raw)
	default:
		return nil, fmt.Errorf("catalog %s: use a .yaml, .yml or .json file", path)
	}
	if err != nil {
		return nil, fmt.Errorf("catalog %s: %w", path, err)
	}
	return app, nil
}

// ParseApplicationYAML rejects executable/reference-like YAML constructs and
// converts losslessly to the same bounded typed JSON contract used by HTTP.
func ParseApplicationYAML(raw []byte) (*Application, error) {
	// A downloaded document ends with a newline its own size leaves out.
	if len(bytes.TrimSuffix(raw, []byte("\n"))) > MaxApplicationBytes {
		return nil, tooLarge(fmt.Sprintf("%d bytes", MaxApplicationBytes))
	}
	body, err := configdocument.YAMLToJSON(raw, MaxApplicationBytes)
	if err != nil {
		return nil, err
	}
	return ParseApplicationJSON(body)
}

func ParseApplicationJSON(raw []byte) (*Application, error) {
	// A downloaded document ends with a newline its own size leaves out.
	if len(bytes.TrimSuffix(raw, []byte("\n"))) > MaxApplicationBytes {
		return nil, tooLarge(fmt.Sprintf("%d bytes", MaxApplicationBytes))
	}
	if err := configdocument.GuardJSON(raw, MaxApplicationBytes); err != nil {
		return nil, err
	}
	if err := applicationJSONNames(raw, reflect.TypeFor[Application]()); err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var out Application
	if err := decoder.Decode(&out); err != nil {
		return nil, fmt.Errorf("decode catalog application: %w", err)
	}
	if err := out.Validate(); err != nil {
		return nil, err
	}
	return &out, nil
}

// keyedCollections are the records a catalog declares in maps keyed by key.
var keyedCollections = map[reflect.Type]string{
	reflect.TypeFor[ApplyProduct]():       "product",
	reflect.TypeFor[ApplyPrice]():         "price",
	reflect.TypeFor[ApplyProviderPrice](): "provider price",
	reflect.TypeFor[ApplyMeter]():         "meter",
	reflect.TypeFor[ApplyAllowance]():     "allowance",
}

// retiredFields name what replaced a field a declaration no longer takes.
var retiredFields = map[reflect.Type]map[string]string{
	reflect.TypeFor[Application]():    {"tier_entitlements": trustTiersRemoved},
	reflect.TypeFor[ApplyAllowance](): retiredAllowanceFields,
	reflect.TypeFor[AllowanceLevel](): retiredLevelFields,
	reflect.TypeFor[UsagePeriod]():    retiredUsagePeriodFields,
}

// renamedFields are the fields a catalog record took a new name for: the old
// name is refused naming the new one.
var renamedFields = map[reflect.Type]map[string]string{
	reflect.TypeFor[ApplyMeter](): {"group_by": "dimensions"},
	reflect.TypeFor[Matrix]():     {"dimension": "dimensions"},
}

// encoding/json accepts case-insensitive aliases for struct fields. Catalog
// declarations deliberately require exact schema names, while opaque map keys
// (entitlement names, provider names, dimensions) retain their original case.
func applicationJSONNames(raw []byte, shape reflect.Type) error {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	for shape.Kind() == reflect.Pointer {
		shape = shape.Elem()
	}
	if _, ok := reflect.Zero(shape).Interface().(interface{ validateField() error }); ok {
		value, _ := shape.FieldByName("Value")
		return applicationJSONNames(raw, value.Type)
	}
	if shape == reflect.TypeFor[time.Time]() {
		return nil
	}
	switch shape.Kind() {
	case reflect.Struct:
		var object map[string]json.RawMessage
		if err := json.Unmarshal(raw, &object); err != nil {
			return err
		}
		fields := map[string]reflect.Type{}
		if shape == reflect.TypeFor[ApplyFixedPrice]() || shape == reflect.TypeFor[ApplyProviderPrice]() {
			for _, name := range []string{"amount", "access_duration", "billing_interval"} {
				fields[name] = reflect.TypeFor[Field[string]]()
			}
		}
		if shape == reflect.TypeFor[ApplyProviderPrice]() {
			fields["nmi"] = reflect.TypeFor[providerPriceNMI]()
			fields["stripe"] = reflect.TypeFor[providerPriceStripe]()
			fields["ccbill"] = reflect.TypeFor[providerPriceCCBill]()
		}
		if shape == reflect.TypeFor[ApplyPrice]() {
			fields["meter"] = reflect.TypeFor[string]()
			fields["filter"] = reflect.TypeFor[map[string][]string]()
			fields["pricing"] = reflect.TypeFor[RatePrice]()
			fields["model"] = reflect.TypeFor[Model]()
			fields["per_unit"] = reflect.TypeFor[PerUnitPrice]()
			fields["tiered"] = reflect.TypeFor[TieredPrice]()
			fields["package"] = reflect.TypeFor[PackagePrice]()
		}
		if shape == reflect.TypeFor[MeteredPrice]() {
			fields["model"] = reflect.TypeFor[Model]()
			fields["per_unit"] = reflect.TypeFor[PerUnitPrice]()
			fields["tiered"] = reflect.TypeFor[TieredPrice]()
			fields["package"] = reflect.TypeFor[PackagePrice]()
		}
		applicationStructFields(shape, fields)
		if shape == reflect.TypeFor[CreditGrantSpec]() {
			// A document writes a unit's price with its currency ("1 USD").
			fields["unit_price"] = reflect.TypeFor[string]()
		}
		for name, value := range object {
			field, ok := fields[name]
			if noun, keyed := keyedCollections[shape]; !ok && keyed && name == "key" {
				return fmt.Errorf("field \"key\" is not allowed: a %s's map key is its key", noun)
			}
			if hint, retired := retiredFields[shape][name]; !ok && retired {
				return fmt.Errorf("%s", hint)
			}
			if (shape == reflect.TypeFor[MeteredPrice]() || shape == reflect.TypeFor[ApplyPrice]()) && name == "included" && !ok {
				return fmt.Errorf("%s", retiredIncluded(object))
			}
			if to, renamed := renamedFields[shape][name]; !ok && renamed {
				return fmt.Errorf("field %q was renamed %q", name, to)
			}
			if !ok {
				if meant := configdocument.NearMiss(name, slices.Collect(maps.Keys(fields))); meant != "" {
					return fmt.Errorf("unknown field %q in catalog; did you mean %q? (schema names are case-sensitive)", name, meant)
				}
				return fmt.Errorf("unknown field %q in catalog (schema names are case-sensitive)", name)
			}
			if err := applicationJSONNames(value, field); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
	case reflect.Map:
		if noun, keyed := keyedCollections[shape.Elem()]; keyed && bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) {
			return fmt.Errorf("must be a map keyed by %s key, not a list: catalog products, prices, meters and allowances are maps keyed by their key (write `<key>:`, not `- key: <key>`)", noun)
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal(raw, &object); err != nil {
			return err
		}
		for key, value := range object {
			if err := applicationJSONNames(value, shape.Elem()); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
		}
	case reflect.Slice, reflect.Array:
		var values []json.RawMessage
		if err := json.Unmarshal(raw, &values); err != nil {
			return err
		}
		for _, value := range values {
			if err := applicationJSONNames(value, shape.Elem()); err != nil {
				return err
			}
		}
	}
	return nil
}

func applicationStructFields(shape reflect.Type, fields map[string]reflect.Type) {
	for i := 0; i < shape.NumField(); i++ {
		field := shape.Field(i)
		if !field.IsExported() {
			continue
		}
		name := strings.Split(field.Tag.Get("json"), ",")[0]
		if name == "-" {
			continue
		}
		if name == "" && field.Anonymous {
			embedded := field.Type
			if embedded.Kind() == reflect.Pointer {
				embedded = embedded.Elem()
			}
			if embedded.Kind() == reflect.Struct {
				applicationStructFields(embedded, fields)
				continue
			}
		}
		if name == "" {
			name = field.Name
		}
		fields[name] = field.Type
	}
}

// UnmarshalJSON reads a document, a declaration's error naming its product,
// price and the field it refuses.
func (a *Application) UnmarshalJSON(raw []byte) error {
	type application Application
	var decoded struct {
		application
		Products map[string]json.RawMessage `json:"products,omitempty"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	products, err := decodeKeyed[ApplyProduct]("product", decoded.Products)
	if err != nil {
		return err
	}
	decoded.application.Products = products
	*a = Application(decoded.application)
	return nil
}

// retiredIncluded refuses a metered price's included, naming the allowance
// that replaces it: included counted the price's units, divide_by of the
// meter's for a per-unit price, so included 5 at divide_by 1000 is an
// allowance of 5000.
func retiredIncluded(object map[string]json.RawMessage) string {
	const hint = "included is gone: declare an allowance on the meter with overage: charge and usage_period: {interval: billing_period}"
	number := func(raw json.RawMessage) (*big.Rat, bool) {
		var text string
		if json.Unmarshal(raw, &text) != nil {
			text = string(bytes.TrimSpace(raw))
		}
		return new(big.Rat).SetString(strings.TrimSpace(text))
	}
	included, ok := number(object["included"])
	if !ok {
		return hint
	}
	var perUnit *struct {
		DivideBy json.RawMessage `json:"divide_by"`
	}
	if raw, ok := object["pricing"]; ok {
		var pricing struct {
			PerUnit *struct {
				DivideBy json.RawMessage `json:"divide_by"`
			} `json:"per_unit"`
		}
		_ = json.Unmarshal(raw, &pricing)
		perUnit = pricing.PerUnit
	} else if raw, ok := object["per_unit"]; ok {
		var direct struct {
			DivideBy json.RawMessage `json:"divide_by"`
		}
		if json.Unmarshal(raw, &direct) == nil {
			perUnit = &direct
		}
	}
	if perUnit != nil && len(perUnit.DivideBy) > 0 {
		if divide, ok := number(perUnit.DivideBy); ok && divide.Sign() > 0 {
			included.Mul(included, divide)
		}
	}
	amount := strings.TrimRight(strings.TrimRight(included.FloatString(6), "0"), ".")
	return fmt.Sprintf("%s, amount: %q (included counted the price's units, divide_by of the meter's for a per-unit price)", hint, cmp.Or(amount, "0"))
}
