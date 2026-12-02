package configdocument

import (
	"bytes"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// Ignored is a field a configuration document names that OpenRails does not
// read: the document loads without it. Hint names what replaced a retired key.
type Ignored struct {
	Path string
	Hint string
}

// Reason is why the field is ignored, for a log line or a finding.
func (i Ignored) Reason() string {
	if i.Hint != "" {
		return i.Hint + "; ignored"
	}
	return "unknown field, ignored"
}

// Walker finds the fields a document's shape does not name.
type Walker struct {
	// Tag names fields: "json", or "yaml" (a field without one takes its json
	// name). JSON names match case-insensitively, as encoding/json does.
	Tag string
	// Retired are keys the document's root object no longer takes, with
	// what replaced them.
	Retired map[string]string
	// Flat answers the keys an object of a type with its own decoder takes
	// (a flat PSP document); ok false leaves the object to that decoder.
	Flat func(t reflect.Type, object map[string]any) (keys []string, ok bool)
}

// Strip removes from tree (a decoded document: maps, lists, scalars) each key
// shape does not name, and answers them in path order. Types that decode
// themselves are left whole, unless Flat names their keys.
func (w Walker) Strip(tree any, shape reflect.Type) []Ignored {
	var out []Ignored
	w.walk(tree, shape, "", true, &out)
	return out
}

var (
	jsonUnmarshaler = reflect.TypeFor[json.Unmarshaler]()
	textUnmarshaler = reflect.TypeFor[interface{ UnmarshalText([]byte) error }]()
)

func (w Walker) walk(value any, t reflect.Type, path string, root bool, out *[]Ignored) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	object, isObject := value.(map[string]any)
	if w.Flat != nil && isObject {
		if keys, ok := w.Flat(t, object); ok {
			for _, key := range slices.Sorted(maps.Keys(object)) {
				if !slices.Contains(keys, key) {
					delete(object, key)
					*out = append(*out, Ignored{Path: join(path, key)})
				}
			}
			return
		}
	}
	if reflect.PointerTo(t).Implements(jsonUnmarshaler) || reflect.PointerTo(t).Implements(textUnmarshaler) {
		return
	}
	switch t.Kind() {
	case reflect.Struct:
		if !isObject {
			return
		}
		fields := w.fields(t, map[string]reflect.Type{})
		for _, key := range slices.Sorted(maps.Keys(object)) {
			field, ok := w.lookup(fields, key)
			if !ok {
				delete(object, key)
				ignored := Ignored{Path: join(path, key)}
				if root {
					ignored.Hint = w.Retired[key]
				}
				*out = append(*out, ignored)
				continue
			}
			w.walk(object[key], field, join(path, key), false, out)
		}
	case reflect.Map:
		for _, key := range slices.Sorted(maps.Keys(object)) {
			w.walk(object[key], t.Elem(), join(path, key), false, out)
		}
	case reflect.Slice, reflect.Array:
		list, _ := value.([]any)
		for i, item := range list {
			w.walk(item, t.Elem(), path+"["+strconv.Itoa(i)+"]", false, out)
		}
	}
}

func (w Walker) lookup(fields map[string]reflect.Type, key string) (reflect.Type, bool) {
	if field, ok := fields[key]; ok {
		return field, true
	}
	if w.Tag == "json" {
		for name, field := range fields {
			if strings.EqualFold(name, key) {
				return field, true
			}
		}
	}
	return nil, false
}

// fields are the names t's fields decode from, inline ones flattened.
func (w Walker) fields(t reflect.Type, out map[string]reflect.Type) map[string]reflect.Type {
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() && !f.Anonymous {
			continue
		}
		tag := f.Tag.Get(w.Tag)
		if tag == "" && w.Tag != "json" {
			tag = f.Tag.Get("json")
		}
		parts := strings.Split(tag, ",")
		name, inline := parts[0], slices.Contains(parts[1:], "inline")
		if name == "-" && len(parts) == 1 {
			continue
		}
		embedded := f.Type
		for embedded.Kind() == reflect.Pointer {
			embedded = embedded.Elem()
		}
		if name == "" && (inline || f.Anonymous) && embedded.Kind() == reflect.Struct {
			w.fields(embedded, out)
			continue
		}
		if name == "" {
			name = f.Name
			if w.Tag != "json" {
				name = strings.ToLower(name)
			}
		}
		out[name] = f.Type
	}
	return out
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// StripJSON is Strip over a JSON document: it answers the document without
// the ignored fields (raw itself when there are none). Numbers keep their
// exact text.
func (w Walker) StripJSON(raw []byte, shape reflect.Type) ([]byte, []Ignored, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var tree any
	if err := decoder.Decode(&tree); err != nil {
		return nil, nil, err
	}
	ignored := w.Strip(tree, shape)
	if len(ignored) == 0 {
		return raw, nil, nil
	}
	out, err := json.Marshal(tree)
	return out, ignored, err
}
