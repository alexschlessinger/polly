package schema

import (
	"encoding"
	"encoding/json"
	"reflect"
)

type copyVisit struct {
	mapValue  reflect.Value
	sliceData uintptr
	sliceLen  int
}

// DeepCopyMap returns a deep copy of input normalized to canonical JSON-tree
// container types ([]string becomes []any, custom types fall back to JSON
// round-trip). Cyclic or unmarshalable trees fall back to a shallow copy
// instead of recursing indefinitely.
func DeepCopyMap(input map[string]any) map[string]any {
	if input == nil {
		return nil
	}
	if copied, ok := copyCanonicalValue(input, make(map[copyVisit]bool)); ok {
		return copied.(map[string]any)
	}
	out := make(map[string]any, len(input))
	for key, value := range input {
		out[key] = value
	}
	return out
}

func copyCanonicalValue(value any, active map[copyVisit]bool) (any, bool) {
	switch v := value.(type) {
	case map[string]any:
		if v == nil {
			return nil, true
		}
		visit := copyVisit{mapValue: reflect.ValueOf(v)}
		if active[visit] {
			return nil, false
		}
		active[visit] = true
		defer delete(active, visit)
		out := make(map[string]any, len(v))
		for key, item := range v {
			copied, ok := copyCanonicalValue(item, active)
			if !ok {
				return nil, false
			}
			out[key] = copied
		}
		return out, true
	case []any:
		if v == nil {
			return nil, true
		}
		visit := copyVisit{sliceData: reflect.ValueOf(v).Pointer(), sliceLen: len(v)}
		if active[visit] {
			return nil, false
		}
		active[visit] = true
		defer delete(active, visit)
		out := make([]any, len(v))
		for i, item := range v {
			copied, ok := copyCanonicalValue(item, active)
			if !ok {
				return nil, false
			}
			out[i] = copied
		}
		return out, true
	case []string:
		// Keep the JSON round trip's canonical container shape, including
		// schema unions and required-property lists supplied by Go callers.
		if v == nil {
			return nil, true
		}
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = item
		}
		return out, true
	case nil, bool, string, float64:
		return v, true
	default:
		// Typed containers and custom JSON marshalers are uncommon schema
		// leaves. Normalize those alone, rather than serializing every schema.
		if raw, err := json.Marshal(value); err == nil {
			var out any
			if json.Unmarshal(raw, &out) == nil {
				return out, true
			}
		}
		return nil, false
	}
}

// SnapshotMap returns a deep copy of input preserving concrete Go container
// types (so reflect.DeepEqual matches both []string and decoded []any trees).
// Custom marshalers, cyclic containers, and non-JSON leaf types return
// (nil, false) because their serialized form cannot be verified structurally.
func SnapshotMap(input map[string]any) (map[string]any, bool) {
	if input == nil {
		return nil, true
	}
	v, ok := snapshotValue(reflect.ValueOf(input), make(map[copyVisit]bool))
	if !ok {
		return nil, false
	}
	return v.Interface().(map[string]any), true
}

func snapshotValue(v reflect.Value, active map[copyVisit]bool) (reflect.Value, bool) {
	if !v.IsValid() {
		return v, true
	}
	if v.CanInterface() {
		if _, custom := v.Interface().(json.Marshaler); custom {
			return reflect.Value{}, false
		}
		if _, custom := v.Interface().(encoding.TextMarshaler); custom {
			return reflect.Value{}, false
		}
	}
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return reflect.Zero(v.Type()), true
		}
		inner, ok := snapshotValue(v.Elem(), active)
		if !ok {
			return reflect.Value{}, false
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(inner)
		return out, true
	case reflect.Map:
		if v.IsNil() {
			return reflect.Zero(v.Type()), true
		}
		if v.Type().Key().Kind() != reflect.String {
			return reflect.Value{}, false
		}
		visit := copyVisit{mapValue: v}
		if active[visit] {
			return reflect.Value{}, false
		}
		active[visit] = true
		defer delete(active, visit)
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		iter := v.MapRange()
		for iter.Next() {
			value, ok := snapshotValue(iter.Value(), active)
			if !ok {
				return reflect.Value{}, false
			}
			out.SetMapIndex(iter.Key(), value)
		}
		return out, true
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() {
			return reflect.Zero(v.Type()), true
		}
		if v.Kind() == reflect.Slice {
			visit := copyVisit{sliceData: v.Pointer(), sliceLen: v.Len()}
			if active[visit] {
				return reflect.Value{}, false
			}
			active[visit] = true
			defer delete(active, visit)
		}
		var out reflect.Value
		if v.Kind() == reflect.Slice {
			out = reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		} else {
			out = reflect.New(v.Type()).Elem()
		}
		for i := 0; i < v.Len(); i++ {
			value, ok := snapshotValue(v.Index(i), active)
			if !ok {
				return reflect.Value{}, false
			}
			out.Index(i).Set(value)
		}
		return out, true
	case reflect.Bool, reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
		return v, true
	default:
		return reflect.Value{}, false
	}
}
