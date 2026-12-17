// Package wireform is OpenRails' wire form: a response before it is
// marshaled (every time in UTC, every list [] rather than null), and the
// query codec the Go client and the server share (query.go).
package wireform

import (
	"encoding"
	"encoding/json"
	"io"
	"reflect"
	"sync"
	"time"
)

var (
	timeType          = reflect.TypeFor[time.Time]()
	jsonMarshalerType = reflect.TypeFor[json.Marshaler]()
	textMarshalerType = reflect.TypeFor[encoding.TextMarshaler]()
)

// typePlan caches per-reflect.Type normalization metadata so wire-form
// conversion avoids full-graph reflection deep-copies when values are already
// in wire form (UTC timestamps, non-nil slices) and skips scalar subtrees in
// O(1).
type structFieldPlan struct {
	index int
	plan  *typePlan
}

type typePlan struct {
	needsWork  bool
	isTime     bool
	fields     []structFieldPlan // exported struct fields whose types have needsWork
	elemPlan   *typePlan         // for pointer, slice, array, map value
	emptySlice reflect.Value     // cached len=0 cap=0 slice value for non-[]byte slices
}

var (
	planCache sync.Map // reflect.Type -> *typePlan
	planMu    sync.Mutex
)

func planOf(t reflect.Type) *typePlan {
	if cached, ok := planCache.Load(t); ok {
		return cached.(*typePlan)
	}
	planMu.Lock()
	defer planMu.Unlock()
	if cached, ok := planCache.Load(t); ok {
		return cached.(*typePlan)
	}
	visiting := map[reflect.Type]*typePlan{}
	return buildPlan(t, visiting)
}

func buildPlan(t reflect.Type, visiting map[reflect.Type]*typePlan) *typePlan {
	if cached, ok := planCache.Load(t); ok {
		return cached.(*typePlan)
	}
	if inProgress, ok := visiting[t]; ok {
		// Recursive type edge: conservatively visit on the cycle.
		inProgress.needsWork = true
		return inProgress
	}
	p := &typePlan{}
	visiting[t] = p

	switch {
	case t == timeType:
		p.needsWork = true
		p.isTime = true
	case t.Kind() != reflect.Struct && t.Kind() != reflect.Pointer && t.Kind() != reflect.Interface &&
		(t.Implements(jsonMarshalerType) || t.Implements(textMarshalerType)):
		// Non-struct value that marshals itself is left as-is.
	default:
		switch t.Kind() {
		case reflect.Pointer:
			p.elemPlan = buildPlan(t.Elem(), visiting)
			p.needsWork = p.elemPlan.needsWork
		case reflect.Interface:
			p.needsWork = true
		case reflect.Struct:
			for i := range t.NumField() {
				f := t.Field(i)
				if !f.IsExported() {
					continue
				}
				if fp := buildPlan(f.Type, visiting); fp.needsWork {
					p.fields = append(p.fields, structFieldPlan{index: i, plan: fp})
				}
			}
			p.needsWork = len(p.fields) > 0
		case reflect.Slice:
			if t.Elem().Kind() != reflect.Uint8 {
				// Any nil non-[]byte slice must become [].
				p.needsWork = true
				p.elemPlan = buildPlan(t.Elem(), visiting)
				p.emptySlice = reflect.MakeSlice(t, 0, 0)
			}
		case reflect.Array:
			p.elemPlan = buildPlan(t.Elem(), visiting)
			p.needsWork = p.elemPlan.needsWork
		case reflect.Map:
			p.elemPlan = buildPlan(t.Elem(), visiting)
			p.needsWork = p.elemPlan.needsWork
		}
	}

	delete(visiting, t)
	planCache.Store(t, p)
	return p
}

// Of is v in wire form (every time in UTC, every nil non-[]byte slice as []).
// v itself is not modified. Values already in wire form are returned without
// cloning.
func Of(v any) any {
	if v == nil {
		return nil
	}
	rv := reflect.ValueOf(v)
	p := planOf(rv.Type())
	if !p.needsWork {
		return v
	}
	out, changed := normalize(rv, p)
	if !changed {
		return v
	}
	if !out.IsValid() {
		return nil
	}
	return out.Interface()
}

// EncodeJSON writes v in wire form as JSON (with a trailing newline, matching
// json.NewEncoder) to w.
func EncodeJSON(w io.Writer, v any) error {
	return json.NewEncoder(w).Encode(Of(v))
}

// normalize returns v in wire form and whether a copy was required. When
// changed is false, the caller keeps the original value untouched (zero
// allocations).
func normalize(v reflect.Value, p *typePlan) (reflect.Value, bool) {
	if !v.IsValid() || !p.needsWork {
		return v, false
	}
	if p.isTime {
		ts, _ := reflect.TypeAssert[time.Time](v)
		if ts.Location() == time.UTC {
			return v, false
		}
		return reflect.ValueOf(ts.UTC()), true
	}
	t := v.Type()
	switch t.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return v, false
		}
		elem, changed := normalize(v.Elem(), p.elemPlan)
		if !changed {
			return v, false
		}
		out := reflect.New(t.Elem())
		out.Elem().Set(elem)
		return out, true

	case reflect.Interface:
		if v.IsNil() {
			return v, false
		}
		inner := v.Elem()
		elem, changed := normalize(inner, planOf(inner.Type()))
		if !changed {
			return v, false
		}
		out := reflect.New(t).Elem()
		out.Set(elem)
		return out, true

	case reflect.Struct:
		var out reflect.Value
		changed := false
		for _, fp := range p.fields {
			nf, fChanged := normalize(v.Field(fp.index), fp.plan)
			if !fChanged {
				continue
			}
			if !changed {
				out = reflect.New(t).Elem()
				out.Set(v)
				changed = true
			}
			out.Field(fp.index).Set(nf)
		}
		if !changed {
			return v, false
		}
		return out, true

	case reflect.Slice:
		if v.IsNil() {
			return p.emptySlice, true
		}
		if !p.elemPlan.needsWork || v.Len() == 0 {
			return v, false
		}
		var out reflect.Value
		changed := false
		for i := range v.Len() {
			ev, eChanged := normalize(v.Index(i), p.elemPlan)
			if !eChanged {
				continue
			}
			if !changed {
				out = reflect.MakeSlice(t, v.Len(), v.Len())
				reflect.Copy(out, v)
				changed = true
			}
			out.Index(i).Set(ev)
		}
		if !changed {
			return v, false
		}
		return out, true

	case reflect.Array:
		var out reflect.Value
		changed := false
		for i := range v.Len() {
			ev, eChanged := normalize(v.Index(i), p.elemPlan)
			if !eChanged {
				continue
			}
			if !changed {
				out = reflect.New(t).Elem()
				out.Set(v)
				changed = true
			}
			out.Index(i).Set(ev)
		}
		if !changed {
			return v, false
		}
		return out, true

	case reflect.Map:
		// A nil map stays null: an optional object that is absent.
		if v.IsNil() || v.Len() == 0 {
			return v, false
		}
		var out reflect.Value
		changed := false
		for it := v.MapRange(); it.Next(); {
			val := it.Value()
			nv, vChanged := normalize(val, p.elemPlan)
			if !vChanged {
				if changed {
					out.SetMapIndex(it.Key(), val)
				}
				continue
			}
			if !changed {
				out = reflect.MakeMapWithSize(t, v.Len())
				for prev := v.MapRange(); prev.Next(); {
					out.SetMapIndex(prev.Key(), prev.Value())
				}
				changed = true
			}
			out.SetMapIndex(it.Key(), nv)
		}
		if !changed {
			return v, false
		}
		return out, true
	}
	return v, false
}
