package configdocument

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// Ignored is a field a configuration document names that OpenRails does not
// read. A stale one is dropped and the document loads without it; Hint names
// what replaced a retired key or where a misplaced one belongs. One that
// looks like a typo refuses its document: Meant is the key at its level it
// nearly spells, Empties the guarded object dropping it would leave empty;
// so does a removed key, Replaced naming what replaced it.
type Ignored struct {
	Path     string
	Hint     string
	Meant    string
	Empties  string
	Replaced string
}

// Refuses reports whether the field refuses its document rather than being
// dropped.
func (i Ignored) Refuses() bool { return i.Meant != "" || i.Empties != "" || i.Replaced != "" }

// Reason is why the field is ignored or refused, for a log line, a finding or
// an error.
func (i Ignored) Reason() string {
	switch {
	case i.Replaced != "":
		return "removed: " + i.Replaced
	case i.Meant != "":
		return "unknown field; did you mean " + strconv.Quote(i.Meant) + "?"
	case i.Empties != "":
		return "unknown field; dropping it would leave " + i.Empties + " empty, which matches everything"
	case i.Hint != "":
		return i.Hint + "; ignored"
	}
	return "unknown field, ignored"
}

// Refusal is the error a document with a refusing field answers, naming each;
// nil when every field is stale.
func Refusal(ignored []Ignored) error {
	var parts []string
	for _, field := range ignored {
		if field.Refuses() {
			parts = append(parts, field.Path+": "+field.Reason())
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return errors.New(strings.Join(parts, "; "))
}

// Stale are the fields that are dropped, not refused.
func Stale(ignored []Ignored) []Ignored {
	var out []Ignored
	for _, field := range ignored {
		if !field.Refuses() {
			out = append(out, field)
		}
	}
	return out
}

// NearMiss is the key of known that key nearly spells, "" for none: equal
// but for case, underscores and hyphens; a known key with an "s" added or
// dropped; or at most two edits (insert, delete, substitute or swap two
// neighbours) away.
func NearMiss(key string, known []string) string {
	squash := func(s string) string {
		return strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(s))
	}
	best, bestDistance := "", 3
	for _, k := range slices.Sorted(slices.Values(known)) {
		switch {
		case k == key:
			return ""
		case squash(k) == squash(key), k+"s" == key, key+"s" == k:
			return k
		}
		if d := editDistance(key, k); d < bestDistance {
			best, bestDistance = k, d
		}
	}
	return best
}

// editDistance is the optimal string alignment distance between a and b.
func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	d := make([][]int, len(ra)+1)
	for i := range d {
		d[i] = make([]int, len(rb)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(ra); i++ {
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(ra)][len(rb)]
}

// Walker finds the fields a document's shape does not name.
type Walker struct {
	// Tag names fields: "json", or "yaml" (a field without one takes its json
	// name). JSON names match case-insensitively, as encoding/json does.
	Tag string
	// Retired are paths the document no longer takes (a root key, or
	// "billing_policy.levels[].x" with a list's items as []), with what
	// replaced them: dropped, the document loads.
	Retired map[string]string
	// Removed are paths whose meaning changed, with what replaced them:
	// naming one refuses the document.
	Removed map[string]string
	// Flat answers the keys an object of a type with its own decoder takes
	// (a flat PSP document); ok false leaves the object to that decoder.
	Flat func(t reflect.Type, object map[string]any) (keys []string, ok bool)
	// Guarded are types whose empty object means "everything" (a routing
	// rule's match): one emptied by a drop refuses its document.
	Guarded []reflect.Type
}

// Strip removes from tree (a decoded document: maps, lists, scalars) each key
// shape does not name, and answers them in path order. Types that decode
// themselves are left whole, unless Flat names their keys.
func (w Walker) Strip(tree any, shape reflect.Type) []Ignored {
	var out []Ignored
	w.walk(tree, shape, "", &out)
	return out
}

var (
	jsonUnmarshaler = reflect.TypeFor[json.Unmarshaler]()
	textUnmarshaler = reflect.TypeFor[interface{ UnmarshalText([]byte) error }]()
)

func (w Walker) walk(value any, t reflect.Type, path string, out *[]Ignored) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	object, isObject := value.(map[string]any)
	if w.Flat != nil && isObject {
		if keys, ok := w.Flat(t, object); ok {
			for _, key := range slices.Sorted(maps.Keys(object)) {
				if !slices.Contains(keys, key) {
					delete(object, key)
					full := join(path, key)
					ignored := Ignored{Path: full}
					ignored.Hint, ignored.Replaced = w.Retired[pattern(full)], w.Removed[pattern(full)]
					if ignored.Replaced == "" {
						if dot := strings.LastIndexByte(path, '.'); dot >= 0 {
							ignored.Replaced = w.Removed[path[:dot]+".*."+key]
						}
					}
					if ignored.Hint == "" && ignored.Replaced == "" {
						ignored.Meant = NearMiss(key, keys)
					}
					*out = append(*out, ignored)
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
		dropped := len(*out)
		for _, key := range slices.Sorted(maps.Keys(object)) {
			field, ok := w.lookup(fields, key)
			if !ok {
				delete(object, key)
				ignored := Ignored{Path: join(path, key)}
				ignored.Hint, ignored.Replaced = w.Retired[pattern(ignored.Path)], w.Removed[pattern(ignored.Path)]
				if ignored.Hint == "" && ignored.Replaced == "" {
					ignored.Meant = NearMiss(key, slices.Collect(maps.Keys(fields)))
				}
				*out = append(*out, ignored)
				continue
			}
			w.walk(object[key], field, join(path, key), out)
		}
		if len(object) == 0 && slices.Contains(w.Guarded, t) {
			for i := dropped; i < len(*out); i++ {
				if parent, _, _ := strings.Cut(strings.TrimPrefix((*out)[i].Path, path+"."), "."); join(path, parent) == (*out)[i].Path {
					(*out)[i].Empties = path
				}
			}
		}
	case reflect.Map:
		for _, key := range slices.Sorted(maps.Keys(object)) {
			w.walk(object[key], t.Elem(), join(path, key), out)
		}
	case reflect.Slice, reflect.Array:
		list, _ := value.([]any)
		for i, item := range list {
			w.walk(item, t.Elem(), path+"["+strconv.Itoa(i)+"]", out)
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

// pattern is path with each list index as [].
func pattern(path string) string {
	var b strings.Builder
	for i := 0; i < len(path); i++ {
		b.WriteByte(path[i])
		if path[i] == '[' {
			for i+1 < len(path) && path[i+1] != ']' {
				i++
			}
		}
	}
	return b.String()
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
