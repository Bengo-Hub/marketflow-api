package googlevideos

import (
	"reflect"
	"testing"
)

func TestParseAndNumber(t *testing.T) {
	for in, want := range map[string]int{"0": 0, "7": 7, " 15 ": 15} {
		if v, ok := parse(in); !ok || v != want {
			t.Errorf("parse(%q) = %d %v", in, v, ok)
		}
	}
	for _, bad := range []string{"", "16", "-1", "x"} {
		if _, ok := parse(bad); ok {
			t.Errorf("parse(%q) must be refused", bad)
		}
	}
	if v, ok := number(float64(3)); !ok || v != 3 {
		t.Fatal("a JSON number")
	}
	for _, bad := range []any{float64(2.5), float64(20), "3", nil} {
		if _, ok := number(bad); ok {
			t.Errorf("number(%v) must be refused", bad)
		}
	}
}

func TestPickOwnFirstThenChannelEachOnce(t *testing.T) {
	got := Pick(4, []string{"own1", " "}, []string{"c1", "own1", "c2"}, []string{"c3", "c4"})
	if want := []string{"own1", "c1", "c2", "c3"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if len(Pick(0, []string{"a"}, []string{"b"})) != 0 {
		t.Fatal("a limit of 0 links none")
	}
}
