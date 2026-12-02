package leadscoring

import (
	"encoding/json"
	"testing"
)

func TestParseAndValidate(t *testing.T) {
	var m map[string]any
	_ = json.Unmarshal([]byte(`{"rules":[{"name":"B","conditions":{"field":"phone","op":"exists"},"score_delta":15,"sort_order":2},`+
		`{"name":"A","conditions":{"field":"source","op":"eq","value":"booking"},"score_delta":35,"sort_order":1},`+
		`{"name":"","conditions":{"field":"email","op":"exists"},"score_delta":5},{"name":"zero","conditions":{"field":"email","op":"exists"},"score_delta":0}]}`), &m)
	rules := Parse(m)
	if len(rules) != 2 || rules[0].Name != "A" || rules[1].Delta != 15 {
		t.Fatalf("parse: %+v", rules)
	}
	if err := Validate(rules); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]Rule{
		{{Name: "x", Delta: 0, Conditions: map[string]any{"field": "phone", "op": "exists"}}},
		{{Name: "x", Delta: 500, Conditions: map[string]any{"field": "phone", "op": "exists"}}},
		{{Name: "x", Delta: 5, Conditions: map[string]any{"field": "salary", "op": "exists"}}},
		{{Name: "x", Delta: 5, Conditions: map[string]any{"field": "phone", "op": "regex"}}},
		{{Name: "", Delta: 5, Conditions: map[string]any{"field": "phone", "op": "exists"}}},
	} {
		if Validate(bad) == nil {
			t.Fatalf("must be refused: %+v", bad)
		}
	}
}
