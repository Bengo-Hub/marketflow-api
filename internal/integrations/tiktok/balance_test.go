package tiktok

import (
	"context"
	"testing"
)

// The balance read asks /advertiser/info/ for the balance and currency by name and reads a
// number, a number in a string, or nothing.
func TestAdvertiserBalance(t *testing.T) {
	f := &fakeTikTok{body: `{"code":0,"data":{"list":[{"balance":1250.5,"currency":"KES"}]}}`}
	c := f.client(t)
	ctx := context.Background()
	bal, cur, ok, err := c.AdvertiserBalance(ctx, "tok", "adv1")
	if err != nil || !ok || bal != 1250.5 || cur != "KES" {
		t.Fatalf("balance: %v %s %v %v", bal, cur, ok, err)
	}
	if f.path != "/advertiser/info/" || f.token != "tok" || f.query.Get("advertiser_ids") != `["adv1"]` ||
		f.query.Get("fields") != `["balance","currency"]` {
		t.Fatalf("request: %s %v", f.path, f.query)
	}
	f.body = `{"code":0,"data":{"list":[{"balance":"80.25","currency":"USD"}]}}`
	if bal, _, ok, _ := c.AdvertiserBalance(ctx, "tok", "adv1"); !ok || bal != 80.25 {
		t.Fatalf("string balance: %v %v", bal, ok)
	}
	f.body = `{"code":0,"data":{"list":[{"currency":"USD"}]}}`
	if _, _, ok, err := c.AdvertiserBalance(ctx, "tok", "adv1"); ok || err != nil {
		t.Fatalf("a missing balance is not a balance: %v %v", ok, err)
	}
	f.body = `{"code":40001,"message":"no permission"}`
	if _, _, _, err := c.AdvertiserBalance(ctx, "tok", "adv1"); err == nil {
		t.Fatal("a refusal must come back as an error")
	}
}
