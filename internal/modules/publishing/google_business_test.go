package publishing

import (
	"context"
	"errors"
	"testing"

	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
)

type fakePoster struct {
	got gbp.PostInput
	err error
}

func (f *fakePoster) CreatePost(ctx context.Context, tenant string, in gbp.PostInput) (gbp.Post, error) {
	f.got = in
	if f.err != nil {
		return gbp.Post{}, f.err
	}
	return gbp.Post{Name: "accounts/1/locations/2/localPosts/99", SearchURL: "https://g.page/x"}, nil
}

// The caption's link becomes the button and leaves the words; a booking link books.
func TestGoogleBusinessPostPhoto(t *testing.T) {
	f := &fakePoster{}
	g := NewGoogleBusiness(f)
	res, err := g.PostPhoto(context.Background(), Account{TenantID: "t"}, Video{URL: "https://media/p.jpg"},
		Post{Media: MediaPhoto, Caption: "Fresh aloe gel this week.\nBook here: https://mf.example/book/hadia.\n#aloe"})
	if err != nil || !res.Published || res.ExternalID != "99" {
		t.Fatalf("%+v %v", res, err)
	}
	if f.got.CTA == nil || f.got.CTA.ActionType != "BOOK" || f.got.CTA.URL != "https://mf.example/book/hadia" ||
		f.got.MediaURL != "https://media/p.jpg" || f.got.Summary != "Fresh aloe gel this week.\n#aloe" {
		t.Fatalf("%+v %+v", f.got, f.got.CTA)
	}
	// Waiting for Google fails the post with its reason; an outage is returned for the backoff.
	f.err = &gbp.Error{HTTPStatus: 503, Code: "gbp_not_approved"}
	if res, err := g.PostPhoto(context.Background(), Account{}, Video{}, Post{Caption: "x"}); err != nil || !res.Done || res.Published {
		t.Fatalf("not approved %+v %v", res, err)
	}
	f.err = errors.New("dial tcp")
	if _, err := g.PostPhoto(context.Background(), Account{}, Video{}, Post{Caption: "x"}); err == nil {
		t.Fatal("an outage must be retried")
	}
}

func TestGoogleBusinessPreflight(t *testing.T) {
	if p := Preflight(GoogleBusiness, Video{DurationMS: 10000}, Post{}, nil, 0); len(p) != 1 {
		t.Fatalf("a video: %v", p)
	}
	if p := Preflight(GoogleBusiness, Video{URL: "https://m/p.png"}, Post{Media: MediaPhoto, Caption: "Hi"}, nil, 0); len(p) != 0 {
		t.Fatalf("a poster: %v", p)
	}
	if PlatformForAccountType(AccountGoogleBusiness) != GoogleBusiness {
		t.Fatal("account type")
	}
}
