package main

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

// Requests arrive as decoded JSON objects (numbers are float64). These
// helpers read their fields with defaults.

// badRequest is raised (panicked) by request accessors when a required field
// is missing or has the wrong type; Handle turns it into an error reply.
type badRequest struct{ msg string }

func (b badRequest) Error() string { return "bad request: " + b.msg }

func num(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// isInt reports whether v is an integral number (not a bool).
func isInt(v any) bool {
	f, ok := num(v)
	if _, isBool := v.(bool); isBool {
		return false
	}
	return ok && f == math.Trunc(f) && !math.IsInf(f, 0)
}

// isNumber reports whether v is a number (not a bool).
func isNumber(v any) bool {
	_, ok := num(v)
	return ok
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case []string:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	if f, ok := num(v); ok {
		return f != 0
	}
	return true
}

// valueText is a request value as text: strings as they are, None, True
// and False, whole floats with ".0" (2.0), other numbers as the shortest
// form, anything else as JSON. Replies and logs depend on this exact text.
func valueText(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1e16 {
			return strconv.FormatFloat(x, 'f', 1, 64)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	case int, int64, int32:
		return fmt.Sprint(x)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func getStr(req map[string]any, key, def string) string {
	v, ok := req[key]
	if !ok {
		return def
	}
	return valueText(v)
}

func getFloat(req map[string]any, key string, def float64) float64 {
	v, ok := req[key]
	if !ok {
		return def
	}
	f, ok := num(v)
	if !ok {
		if s, isStr := v.(string); isStr {
			if p, err := strconv.ParseFloat(s, 64); err == nil {
				return p
			}
		}
		panic(badRequest{fmt.Sprintf("%s must be a number", key)})
	}
	return f
}

func mustFloat(req map[string]any, key string) float64 {
	if _, ok := req[key]; !ok {
		panic(badRequest{fmt.Sprintf("'%s'", key)})
	}
	return getFloat(req, key, 0)
}

// strList is [str(n) for n in v or []].
func strList(v any) []string {
	out := []string{}
	switch x := v.(type) {
	case []any:
		for _, n := range x {
			out = append(out, valueText(n))
		}
	case []string:
		out = append(out, x...)
	}
	return out
}

func sizeMap(v any) map[string]int64 {
	out := map[string]int64{}
	switch x := v.(type) {
	case map[string]any:
		for k, n := range x {
			f, ok := num(n)
			if !ok {
				panic(badRequest{"disk sizes must be numbers"})
			}
			out[k] = int64(f)
		}
	case map[string]int64:
		for k, n := range x {
			out[k] = n
		}
	}
	return out
}

// toMap turns a struct into its JSON object form.
func toMap(v any) map[string]any {
	b, err := json.Marshal(v)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}
