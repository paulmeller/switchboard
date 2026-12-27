package council

import (
	"strings"
	"testing"
)

func TestReplyExtraction(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{` {"ok":true} `, `{"ok":true}`},
		{"Here\n```json\n[1]\n```\nDone", "[1]"},
		{`Answer: {"x":[2]} done`, `{"x":[2]}`},
		{"null", "null"},
		{"bad", ""},
		{"{broken}", ""},
		{"{} {}", ""},
	} {
		raw, errs := Reply(Schema{}, tc.input)
		if string(raw) != tc.want || (len(errs) > 0) != (tc.want == "") {
			t.Errorf("%q: got %s %v", tc.input, raw, errs)
		}
	}
}

func TestValidation(t *testing.T) {
	for _, tc := range []struct{ rule, pass, fail, msg string }{
		{`{"type":["null","integer"]}`, "2.0", "2.5", "type"},
		{`{"type":"boolean"}`, "true", "1", "type"},
		{`{"type":"object","required":["a"]}`, `{"a":null}`, "{}", "missing required"},
		{`{"properties":{"a":{"type":"string"}},"additionalProperties":false}`, `{"a":"ok"}`, `{"b":1}`, "additionalProperties"},
		{`{"additionalProperties":{"type":"number"}}`, `{"x":1}`, `{"x":false}`, "$.x"},
		{`{"enum":[{"a":[1]},false]}`, `{"a":[1.0]}`, "true", "enum"},
		{`{"const":null}`, "null", "false", "const"},
		{`{"type":"array","items":{"properties":{"x":{"items":{"type":"integer"}}}}}`, `[{"x":[1]}]`, `[{"x":[1,false]}]`, "$[0].x[1]"},
		{`{"minItems":1}`, "[1]", "[]", "minItems"},
		{`{"maxItems":1}`, "[1]", "[1,2]", "maxItems"},
		{`{"minLength":2}`, `"éé"`, `"é"`, "minLength"},
		{`{"maxLength":1}`, `"é"`, `"ab"`, "maxLength"},
		{`{"minimum":0.1}`, "1e-1", "0.09", "minimum"},
		{`{"maximum":2}`, "2", "3", "maximum"},
		{`{"anyOf":[{"type":"integer"},{"type":"number"}]}`, "1", "false", "anyOf"},
		{`{"oneOf":[{"type":"number"},{"type":"integer"}]}`, "1.5", "1", "oneOf"},
	} {
		t.Run(tc.msg, func(t *testing.T) {
			s, _, err := Parse([]byte(tc.rule))
			if err != nil {
				t.Fatal(err)
			}
			if _, errs := Reply(s, tc.pass); len(errs) > 0 {
				t.Fatal(errs)
			}
			if _, errs := Reply(s, tc.fail); len(errs) != 1 || !strings.Contains(errs[0], tc.msg) {
				t.Fatalf("unexpected errors %v", errs)
			}
		})
	}
}

func TestInvalidSchema(t *testing.T) {
	for _, rule := range []string{"null", "[]", "{", `{"type":"bad"}`, `{"required":[1]}`, `{"items":42}`, `{"minLength":-1}`, `{"oneOf":[]}`, `{"properties":{"a":{"maximum":"bad"}}}`} {
		if _, _, err := Parse([]byte(rule)); err == nil {
			t.Errorf("accepted %s", rule)
		}
	}
}
