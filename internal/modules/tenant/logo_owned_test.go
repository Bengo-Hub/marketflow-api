package tenant

import (
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// A logo on the business's own website counts as its own; another domain does not.
func TestLogoOwnedForWebsite(t *testing.T) {
	ten := &ent.Tenant{ID: uuid.New(), Slug: "hadia"}
	site := "https://hadiafrica.com/"
	for logo, want := range map[string]bool{
		"https://hadiafrica.com/brand/heirloom/lockup-512.png":                              true,
		"https://cdn.hadiafrica.com/logo.png":                                               true,
		"https://evil.example/hadiafrica.com.png":                                           false,
		"http://hadiafrica.com/logo.png":                                                    false,
		"https://media.codevertexafrica.com/auth/" + ten.ID.String() + "/logos/brand/x.png": true,
		"https://accounts.codevertexafrica.com/images/logo/codevertex.png":                  false,
	} {
		if got := LogoOwnedFor(ten, "codevertex", logo, site); got != want {
			t.Errorf("%s: %v, want %v", logo, got, want)
		}
	}
	if !accountFolderLogo(ten, "https://media.codevertexafrica.com/auth/"+ten.ID.String()+"/logos/brand/old.png") || accountFolderLogo(ten, "https://hadiafrica.com/logo.png") {
		t.Error("account folder detection")
	}
}
