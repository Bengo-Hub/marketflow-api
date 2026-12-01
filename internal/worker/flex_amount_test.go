package worker

import (
	"encoding/json"
	"testing"
)

// treasury.payment.succeeded carries amount as a decimal string; a number still works.
func TestFlexAmount(t *testing.T) {
	for in, want := range map[string]float64{`"1500.00"`: 1500, `1500.5`: 1500.5, `null`: 0, `""`: 0, `" 20 "`: 20} {
		var v struct {
			Amount flexAmount `json:"amount"`
		}
		if err := json.Unmarshal([]byte(`{"amount":`+in+`}`), &v); err != nil || float64(v.Amount) != want {
			t.Errorf("%s: got %v, %v; want %v", in, v.Amount, err, want)
		}
	}
	var v struct {
		Amount flexAmount `json:"amount"`
	}
	if err := json.Unmarshal([]byte(`{"amount":"abc"}`), &v); err == nil {
		t.Error("abc: want an error")
	}
}
