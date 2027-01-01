package tenant

import (
	"strings"
	"testing"
)

func TestValidateBusinessAddress(t *testing.T) {
	if err := ValidateBusinessAddress(map[string]any{"business_address": "Pioneer House, Oginga Street, Kisumu CBD", "business_city": "Kisumu"}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateBusinessAddress(map[string]any{"business_address": strings.Repeat("a", 201)}); err == nil {
		t.Fatal("a long address must fail")
	}
	if err := ValidateBusinessAddress(map[string]any{"business_city": 5}); err == nil {
		t.Fatal("a number is not a city")
	}
	if err := ValidateBusinessAddress(map[string]any{"business_address": nil}); err != nil {
		t.Fatal("null clears the field")
	}
	if err := ValidateBusinessAddress(map[string]any{"brand_say": "Code-ver-tex"}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateBusinessAddress(map[string]any{"brand_say": strings.Repeat("a", 61)}); err == nil {
		t.Fatal("a long pronunciation hint must fail")
	}
	for name, ok := range map[string]bool{"Zuri": true, "Mama Njeri": true, "": true, "<b>Zuri</b>": false, strings.Repeat("a", 41): false} {
		if err := ValidateBusinessAddress(map[string]any{"assistant_name": name}); (err == nil) != ok {
			t.Errorf("chat name %q: %v", name, err)
		}
	}
}
