package gbp

import (
	"fmt"
	"net/http"
	"testing"
)

// A switched-off API is named so the admin knows which one to enable; an approval wait (quota 0)
// and other refusals are not reported as switched off.
func TestDisabledAPI(t *testing.T) {
	off := &APIError{StatusCode: http.StatusForbidden, Status: "PERMISSION_DENIED", Message: "My Business Account Management API has not been used in project 8045456297 before or it is disabled. Enable it by visiting https://console.developers.google.com/apis/api/mybusinessaccountmanagement.googleapis.com/overview?project=8045456297 then retry."}
	if api, ok := DisabledAPI(fmt.Errorf("discover: %w", off)); !ok || api != "mybusinessaccountmanagement.googleapis.com" {
		t.Fatalf("got %q %v", api, ok)
	}
	quota := &APIError{StatusCode: http.StatusTooManyRequests, Message: "Quota exceeded, limit: 0"}
	if _, ok := DisabledAPI(quota); ok {
		t.Fatal("quota 0 is an approval wait, not a switched-off API")
	}
	if _, ok := DisabledAPI(&APIError{StatusCode: http.StatusForbidden, Message: "caller lacks permission"}); ok {
		t.Fatal("a plain permission refusal is not a switched-off API")
	}
}
