package google

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// With partialFailure the results line up with the operations: a refused category comes back as an
// empty result, and AddAccountNegatives reports it apart from the criteria made.
func TestAddAccountNegativesSplitsMadeAndRefused(t *testing.T) {
	ads := fakeAds(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/customerNegativeCriteria:mutate") {
			t.Errorf("path %s", r.URL.Path)
		}
		var body struct {
			Operations     []map[string]any `json:"operations"`
			PartialFailure bool             `json:"partialFailure"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !body.PartialFailure || len(body.Operations) != 2 {
			t.Errorf("body %+v", body)
		}
		_, _ = w.Write([]byte(`{"results":[{"resourceName":"customers/1/customerNegativeCriteria/11"},{}],` +
			`"partialFailureError":{"message":"Mobile app category is invalid. (INVALID_MOBILE_APP_CATEGORY)"}}`))
	})
	made, refused, err := ads.AddAccountNegatives(context.Background(), "1",
		[]Negative{{AppCategory: "60002"}, {AppCategory: "69500"}})
	if err != nil || len(made) != 1 || made[0] != "customers/1/customerNegativeCriteria/11" ||
		len(refused) != 1 || refused[0].AppCategory != "69500" {
		t.Fatalf("made=%v refused=%v err=%v", made, refused, err)
	}

	// Everything refused is not an error: there is just nothing to add.
	all := fakeAds(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{}],"partialFailureError":{"message":"(INVALID_MOBILE_APP_CATEGORY)"}}`))
	})
	made, refused, err = all.AddAccountNegatives(context.Background(), "1", []Negative{{AppCategory: "69500"}})
	if err != nil || len(made) != 0 || len(refused) != 1 {
		t.Fatalf("all refused: made=%v refused=%v err=%v", made, refused, err)
	}
}
