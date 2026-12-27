// Package council checks model replies against a subset of JSON Schema.
package council

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"
)

type Schema = map[string]any

func decode(raw []byte, dst any) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	return utf8.Valid(raw) && json.Valid(raw) && d.Decode(dst) == nil
}

func Parse(raw []byte) (Schema, string, error) {
	var s Schema
	if !decode(raw, &s) || s == nil {
		return nil, "", fmt.Errorf("--schema must contain a JSON object")
	}
	if err := check(s); err != nil {
		return nil, "", err
	}
	var buf bytes.Buffer
	_ = json.Compact(&buf, raw)
	return s, buf.String(), nil
}

func list(v any) []any {
	if a, ok := v.([]any); ok {
		return a
	}
	return []any{v}
}

func check(s Schema) error {
	for k, v := range s {
		bad := fmt.Errorf("invalid schema keyword %s", k)
		a, _ := v.([]any)
		switch k {
		case "type":
			if len(list(v)) == 0 {
				return bad
			}
			for _, t := range list(v) {
				switch t {
				case "object", "array", "string", "number", "integer", "boolean", "null":
				default:
					return bad
				}
			}
		case "required":
			if a == nil {
				return bad
			}
			for _, x := range a {
				if _, ok := x.(string); !ok {
					return bad
				}
			}
		case "properties":
			p, ok := v.(Schema)
			if !ok {
				return bad
			}
			for _, x := range p {
				if !subschema(x) {
					return bad
				}
			}
		case "items", "additionalProperties":
			if !subschema(v) {
				return bad
			}
		case "enum", "anyOf", "oneOf":
			if len(a) == 0 {
				return bad
			}
			if k != "enum" {
				for _, x := range a {
					if !subschema(x) {
						return bad
					}
				}
			}
		case "minimum", "maximum", "minLength", "maxLength", "minItems", "maxItems":
			n, ok := v.(json.Number)
			if !ok {
				return bad
			}
			r := number(n)
			if r == nil || (k != "minimum" && k != "maximum" && (!r.IsInt() || r.Sign() < 0)) {
				return bad
			}
		}
	}
	return nil
}

func subschema(v any) bool {
	if _, ok := v.(bool); ok {
		return true
	}
	s, ok := v.(Schema)
	return ok && check(s) == nil
}

func number(n json.Number) *big.Rat {
	r, _ := new(big.Rat).SetString(string(n))
	return r
}

// Compare JSON numbers by value, including inside enum objects and arrays.
func equal(x, y any) bool {
	switch a := x.(type) {
	case json.Number:
		b, ok := y.(json.Number)
		return ok && number(b) != nil && number(a) != nil && number(a).Cmp(number(b)) == 0
	case Schema:
		b, ok := y.(Schema)
		return ok && maps.EqualFunc(a, b, equal)
	case []any:
		b, ok := y.([]any)
		return ok && slices.EqualFunc(a, b, equal)
	}
	return reflect.DeepEqual(x, y)
}

func matches(v any, t any) bool {
	switch n := v.(type) {
	case Schema:
		return t == "object"
	case []any:
		return t == "array"
	case string:
		return t == "string"
	case bool:
		return t == "boolean"
	case nil:
		return t == "null"
	case json.Number:
		return t == "number" || t == "integer" && number(n) != nil && number(n).IsInt()
	}
	return false
}

func validate(rule, v any, path string) []string {
	var errs []string
	fail := func(msg string) { errs = append(errs, path+": "+msg) }
	if allow, ok := rule.(bool); ok {
		if !allow {
			fail("not allowed")
		}
		return errs
	}
	s := rule.(Schema)
	if t, ok := s["type"]; ok && !slices.ContainsFunc(list(t), func(t any) bool { return matches(v, t) }) {
		fail(fmt.Sprintf("expected type %v", t))
	}
	if c, ok := s["const"]; ok && !equal(v, c) {
		fail("does not match const")
	}
	if a, ok := s["enum"].([]any); ok && !slices.ContainsFunc(a, func(x any) bool { return equal(v, x) }) {
		fail("not in enum")
	}
	for _, k := range []string{"anyOf", "oneOf"} {
		if a, ok := s[k].([]any); ok {
			count := 0
			for _, sub := range a {
				if len(validate(sub, v, path)) == 0 {
					count++
				}
			}
			if count == 0 || k == "oneOf" && count != 1 {
				fail(fmt.Sprintf("%s matched %d alternatives", k, count))
			}
		}
	}
	bounds := func(n *big.Rat, lo, hi string) {
		for _, k := range []string{lo, hi} {
			if x, ok := s[k].(json.Number); ok {
				if n == nil || k == lo && n.Cmp(number(x)) < 0 || k == hi && n.Cmp(number(x)) > 0 {
					fail(k + " " + string(x))
				}
			}
		}
	}
	switch x := v.(type) {
	case Schema:
		required, _ := s["required"].([]any)
		for _, key := range required {
			if _, ok := x[key.(string)]; !ok {
				fail("missing required property " + key.(string))
			}
		}
		props, _ := s["properties"].(Schema)
		for _, k := range slices.Sorted(maps.Keys(x)) {
			sub, ok := props[k]
			if !ok {
				sub, ok = s["additionalProperties"]
				if !ok {
					continue
				}
				if sub == false {
					fail("additional property " + k + " forbidden by additionalProperties")
					continue
				}
			}
			errs = append(errs, validate(sub, x[k], path+"."+k)...)
		}
	case []any:
		bounds(big.NewRat(int64(len(x)), 1), "minItems", "maxItems")
		if sub, ok := s["items"]; ok {
			for i, e := range x {
				errs = append(errs, validate(sub, e, fmt.Sprintf("%s[%d]", path, i))...)
			}
		}
	case string:
		bounds(big.NewRat(int64(utf8.RuneCountInString(x)), 1), "minLength", "maxLength")
	case json.Number:
		bounds(number(x), "minimum", "maximum")
	}
	return errs
}

// Reply keeps the original JSON (including explicit null) for machine output.
func Reply(s Schema, output string) (json.RawMessage, []string) {
	raw := strings.TrimSpace(output)
	var v any
	if !decode([]byte(raw), &v) {
		if strings.Count(raw, "```") == 2 {
			raw = strings.TrimSpace(strings.Split(raw, "```")[1])
			if strings.HasPrefix(strings.ToLower(raw), "json") {
				raw = strings.TrimSpace(raw[4:])
			}
		} else if !strings.Contains(raw, "```") {
			i, j := strings.IndexAny(raw, "[{"), strings.LastIndexAny(raw, "]}")
			if i >= 0 && j > i {
				raw = raw[i : j+1]
			}
		}
		if !decode([]byte(raw), &v) {
			return nil, []string{"expected a single valid JSON value"}
		}
	}
	return json.RawMessage(raw), validate(s, v, "$")
}
