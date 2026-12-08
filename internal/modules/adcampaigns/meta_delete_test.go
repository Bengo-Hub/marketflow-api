package adcampaigns

import (
	"errors"
	"testing"
)

// A campaign already deleted in Ads Manager counts as deleted, so MarketFlow's record still clears.
func TestMetaGone(t *testing.T) {
	gone := errors.New(`meta delete 400: {"error":{"message":"Unsupported delete request. Object with ID '120251198177840336' does not exist","code":100,"error_subcode":33}}`)
	if !metaGone(gone) {
		t.Fatal("a missing campaign was not treated as gone")
	}
	if metaGone(errors.New(`meta delete 400: {"error":{"message":"(#200) Permissions error","code":200}}`)) {
		t.Fatal("a permission error was treated as gone")
	}
}
