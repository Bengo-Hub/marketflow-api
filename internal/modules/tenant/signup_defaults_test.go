package tenant

import "testing"

func TestSignupDefaultsFillOnlyEmptyValues(t *testing.T) {
	remote := &authTenant{Slug: "254200048988", Metadata: map[string]any{"whatsapp_number": "0712 345 678"}}
	remote.Owner = &struct {
		FirstName string `json:"first_name"`
		LastName  string `json:"last_name"`
		Email     string `json:"email"`
		Phone     string `json:"phone"`
	}{Email: "fbo@example.com"}
	if wa := signupWhatsApp(remote); wa == "" {
		t.Fatal("the number the sign-up form sent is used")
	}
	out := withSignupDefaults(map[string]any{"org_size": "1-5"}, remote, remote.Slug, true)
	if out["contact_email"] != "fbo@example.com" {
		t.Fatalf("contact email: %v", out["contact_email"])
	}
	if w := out["socials"].(map[string]any)["website"]; w != "https://marketflow.codevertexafrica.com/p/254200048988" {
		t.Fatalf("website: %v", w)
	}
	own := withSignupDefaults(map[string]any{"contact_email": "me@shop.ke", "socials": map[string]any{"website": "https://shop.ke"}}, remote, remote.Slug, true)
	if own["contact_email"] != "me@shop.ke" || own["socials"].(map[string]any)["website"] != "https://shop.ke" {
		t.Fatalf("the business's own values are kept: %v", own)
	}
	generic := withSignupDefaults(nil, remote, "shop", false)
	if _, ok := generic["socials"]; ok {
		t.Fatal("only a Forever business gets its /p page as website")
	}
}
