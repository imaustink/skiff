// Package plistutil turns JSON values from resources into plist values and
// back, for MacDefaults and MacLaunchService.
package plistutil

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"

	"howett.net/plist"
)

// FromJSON converts a JSON value to the Go value the plist encoder writes,
// with typ (string, bool, integer, real, date, data, array, dict) forcing a
// type where JSON is ambiguous. Whole numbers become integers.
func FromJSON(raw []byte, typ string) (any, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return convert(v, typ)
}

func convert(v any, typ string) (any, error) {
	switch typ {
	case "string":
		if s, ok := v.(string); ok {
			return s, nil
		}
		return fmt.Sprint(v), nil
	case "bool":
		switch b := v.(type) {
		case bool:
			return b, nil
		case string:
			return b == "true" || b == "YES" || b == "1", nil
		}
		return nil, fmt.Errorf("%v is not a bool", v)
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return nil, fmt.Errorf("%v is not a number", v)
		}
		return n.Int64()
	case "real":
		n, ok := v.(json.Number)
		if !ok {
			return nil, fmt.Errorf("%v is not a number", v)
		}
		return n.Float64()
	case "date":
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("date must be an RFC 3339 string")
		}
		return time.Parse(time.RFC3339, s)
	case "data":
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("data must be a base64 string")
		}
		return base64.StdEncoding.DecodeString(s)
	}
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, nil
		}
		return x.Float64()
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			c, err := convert(e, "")
			if err != nil {
				return nil, err
			}
			out[i] = c
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			c, err := convert(e, "")
			if err != nil {
				return nil, err
			}
			out[k] = c
		}
		return out, nil
	case nil:
		return nil, fmt.Errorf("null is not a plist value")
	}
	return v, nil
}

// Fragment is v as the XML `defaults write` accepts in place of a typed
// value: <string>x</string>, <array>…</array>, and so on.
func Fragment(v any) (string, error) {
	b, err := plist.MarshalIndent(v, plist.XMLFormat, "")
	if err != nil {
		return "", err
	}
	s := string(b)
	start := strings.Index(s, `<plist version="1.0">`)
	end := strings.LastIndex(s, "</plist>")
	if start < 0 || end < 0 {
		return "", fmt.Errorf("unexpected plist encoding")
	}
	return strings.TrimSpace(s[start+len(`<plist version="1.0">`) : end]), nil
}

// Decode parses a whole plist document (`defaults export`) into a map.
func Decode(b []byte) (map[string]any, error) {
	var m map[string]any
	if len(bytes.TrimSpace(b)) == 0 {
		return map[string]any{}, nil
	}
	if _, err := plist.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// Encode writes v as an XML plist document.
func Encode(v any) ([]byte, error) { return plist.MarshalIndent(v, plist.XMLFormat, "\t") }

// Equal compares plist values loosely enough for what `defaults export`
// gives back: integer widths and int/uint differ, and a bool written as 1
// can come back as true.
func Equal(a, b any) bool {
	return reflect.DeepEqual(norm(a), norm(b))
}

func norm(v any) any {
	switch x := v.(type) {
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		var f float64
		fmt.Sscan(fmt.Sprint(x), &f)
		return f
	case float32:
		return float64(x)
	case float64:
		if x == math.Trunc(x) {
			return x
		}
		return x
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = norm(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = norm(e)
		}
		return out
	case time.Time:
		return x.UTC().Truncate(time.Second)
	}
	return v
}
