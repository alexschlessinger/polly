package tools

import (
	"encoding/json"
	"errors"
)

var errNotNumeric = errors.New("not a number")

func asFloat64(v any) (float64, error) {
	switch n := v.(type) {
	case float64:
		return n, nil
	case int:
		return float64(n), nil
	case int64:
		return float64(n), nil
	case json.Number:
		return n.Float64()
	default:
		return 0, errNotNumeric
	}
}

// Args wraps map[string]any with typed accessors for tool arguments.
// JSON unmarshals numbers as float64, so direct type assertions on int
// will panic. Use Args helpers instead.
//
// Usage: args := tools.Args(rawArgs)
type Args map[string]any

// String returns the string value for key, or empty string if missing or wrong type.
func (a Args) String(key string) string {
	v, _ := a[key].(string)
	return v
}

// Int returns the integer value for key, handling float64 (from JSON),
// int, and int64 types. Returns defaultValue if missing or wrong type.
func (a Args) Int(key string, defaultValue int) int {
	switch v := a[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	default:
		return defaultValue
	}
}

// Float returns the float64 value for key. Returns defaultValue if missing or wrong type.
func (a Args) Float(key string, defaultValue float64) float64 {
	if f, err := asFloat64(a[key]); err == nil {
		return f
	}
	return defaultValue
}

// Bool returns the boolean value for key, or false if missing or wrong type.
func (a Args) Bool(key string) bool {
	v, _ := a[key].(bool)
	return v
}

// StringSlice returns a deduplicated string slice for key,
// handling both []any (from JSON) and []string. Skips empty strings.
func (a Args) StringSlice(key string) []string {
	var items []string
	switch v := a[key].(type) {
	case []any:
		items = make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				items = append(items, s)
			}
		}
	case []string:
		items = v
	default:
		return nil
	}
	return appendUniqueStrings(make([]string, 0, len(items)), items)
}
