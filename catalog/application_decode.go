package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/open-rails/openrails/internal/configdocument"
)

// ReadFile reads a catalog file: YAML (.yaml, .yml) or JSON (.json); fields
// the schema does not name are dropped and named in Ignored. Pass the result
// as a declared merchant's Catalog. A catalog held in memory (go:embed) uses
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
	body, err := configdocument.YAMLToJSON(raw, MaxApplicationBytes)
	if err != nil {
		return nil, err
	}
	return ParseApplicationJSON(body)
}

// ParseApplicationJSON reads a catalog document. A field the schema does not
// name (names are case-sensitive) is dropped and named in Ignored.
func ParseApplicationJSON(raw []byte) (*Application, error) {
	if err := configdocument.GuardJSON(raw, MaxApplicationBytes); err != nil {
		return nil, err
	}
	raw, ignored, err := stripApplication(raw)
	if err != nil {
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
	out.Ignored = ignored
	return &out, nil
}

// keyedCollections are the records a catalog declares in maps keyed by key.
var keyedCollections = map[reflect.Type]string{
	reflect.TypeFor[ApplyProduct]():       "product",
	reflect.TypeFor[ApplyPrice]():         "price",
	reflect.TypeFor[ApplyProviderPrice](): "provider price",
	reflect.TypeFor[ApplyMeter]():         "meter",
	reflect.TypeFor[ApplyLimit]():         "limit",
}

// stripApplication is raw without the fields the schema does not name, and
// each of them; raw itself when there are none. encoding/json accepts
// case-insensitive aliases for struct fields. Catalog declarations require
// exact schema names, while opaque map keys (entitlement names, provider
// names, dimensions) retain their original case.
func stripApplication(raw []byte) ([]byte, []string, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var tree any
	if err := decoder.Decode(&tree); err != nil {
		return nil, nil, fmt.Errorf("decode catalog application: %w", err)
	}
	var ignored []string
	if err := applicationNames(tree, reflect.TypeFor[Application](), "", &ignored); err != nil {
		return nil, nil, err
	}
	if len(ignored) == 0 {
		return raw, nil, nil
	}
	clean, err := json.Marshal(tree)
	return clean, ignored, err
}

func applicationNames(value any, shape reflect.Type, at string, ignored *[]string) error {
	if value == nil {
		return nil
	}
	for shape.Kind() == reflect.Pointer {
		shape = shape.Elem()
	}
	if _, ok := reflect.Zero(shape).Interface().(interface{ validateField() error }); ok {
		inner, _ := shape.FieldByName("Value")
		return applicationNames(value, inner.Type, at, ignored)
	}
	switch shape.Kind() {
	case reflect.Struct:
		object, ok := value.(map[string]any)
		if !ok {
			return nil // the decoder names the type mismatch
		}
		fields := map[string]reflect.Type{}
		if shape == reflect.TypeFor[ApplyFixedPrice]() || shape == reflect.TypeFor[ApplyProviderPrice]() {
			for _, name := range []string{"amount", "access_duration", "billing_interval", "trial_duration"} {
				fields[name] = reflect.TypeFor[Field[string]]()
			}
		}
		applicationStructFields(shape, fields)
		for _, name := range slices.Sorted(maps.Keys(object)) {
			field, ok := fields[name]
			if !ok {
				why := fmt.Sprintf("unknown field %q in catalog (schema names are case-sensitive)", name)
				if noun, keyed := keyedCollections[shape]; keyed && name == "key" {
					why = fmt.Sprintf("field \"key\" is not allowed: a %s's map key is its key", noun)
				}
				delete(object, name)
				*ignored = append(*ignored, at+why)
				continue
			}
			if err := applicationNames(object[name], field, at+name+": ", ignored); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
	case reflect.Map:
		if _, list := value.([]any); list {
			if noun, keyed := keyedCollections[shape.Elem()]; keyed {
				return fmt.Errorf("must be a map keyed by %s key, not a list: catalog products, prices, meters and limits are maps keyed by their key (write `<key>:`, not `- key: <key>`)", noun)
			}
		}
		object, _ := value.(map[string]any)
		for _, key := range slices.Sorted(maps.Keys(object)) {
			if err := applicationNames(object[key], shape.Elem(), at+key+": ", ignored); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
		}
	case reflect.Slice, reflect.Array:
		list, _ := value.([]any)
		for _, item := range list {
			if err := applicationNames(item, shape.Elem(), at, ignored); err != nil {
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
