package sdktransport

import (
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"

	"github.com/open-rails/openrails/internal/http/wireform"
)

// DecodeParams converts req.In into P, accepting a value of type P, a pointer
// *P, nil (zero value), or url.Values (decoded via wireform.Decode for cached
// read reloads).
func DecodeParams[P any](in any) (P, error) {
	var zero P
	if in == nil {
		return zero, nil
	}
	switch v := in.(type) {
	case P:
		return v, nil
	case *P:
		if v == nil {
			return zero, nil
		}
		return *v, nil
	case url.Values:
		var out P
		if err := wireform.Decode(v, &out); err != nil {
			return zero, err
		}
		return out, nil
	default:
		return zero, fmt.Errorf("openrails: sdktransport: unexpected params type %T (want %T)", in, zero)
	}
}

// WriteResult normalizes value through wireform.Of (UTC timestamps, non-nil
// slices) and stores it into outPtr. When outPtr is *json.RawMessage (used by
// the read cache), value is marshaled to JSON; otherwise value is assigned
// directly with zero JSON overhead.
func WriteResult(outPtr any, value any) error {
	if outPtr == nil {
		return nil
	}
	normalized := wireform.Of(value)
	if rawPtr, ok := outPtr.(*json.RawMessage); ok {
		raw, err := json.Marshal(normalized)
		if err != nil {
			return err
		}
		*rawPtr = raw
		return nil
	}
	dst := reflect.ValueOf(outPtr)
	if dst.Kind() != reflect.Pointer || dst.IsNil() {
		return fmt.Errorf("openrails: sdktransport: outPtr must be a non-nil pointer, got %T", outPtr)
	}
	elem := dst.Elem()
	if normalized == nil {
		elem.SetZero()
		return nil
	}
	src := reflect.ValueOf(normalized)
	if src.Type().AssignableTo(elem.Type()) {
		elem.Set(src)
		return nil
	}
	if elem.Kind() == reflect.Pointer && src.Type().AssignableTo(elem.Type().Elem()) {
		ptr := reflect.New(src.Type())
		ptr.Elem().Set(src)
		elem.Set(ptr)
		return nil
	}
	return fmt.Errorf("openrails: sdktransport: cannot assign %T to %T", normalized, outPtr)
}
