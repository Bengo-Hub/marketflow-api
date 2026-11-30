package publishing

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// tiktokAuditServer answers creator_info with every privacy level and records the init body;
// refuse makes init answer TikTok's unaudited refusal.
func tiktokAuditServer(t *testing.T, refuse bool, init *map[string]map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/post/publish/creator_info/query/":
			_, _ = w.Write([]byte(`{"data":{"privacy_level_options":["PUBLIC_TO_EVERYONE","FOLLOWER_OF_CREATOR","SELF_ONLY"],"max_video_post_duration_sec":600},"error":{"code":"ok"}}`))
		case "/v2/post/publish/video/init/":
			_ = json.NewDecoder(r.Body).Decode(init)
			if refuse {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":"unaudited_client_can_only_post_to_private_accounts","message":"Please review our integration guidelines"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"publish_id":"p_1"},"error":{"code":"ok"}}`))
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestTikTokUnauditedForcesSelfOnly(t *testing.T) {
	var init map[string]map[string]any
	srv := tiktokAuditServer(t, false, &init)
	// FILE_UPLOAD with no upload_url in the answer: Start stops after init, which is what is read.
	tt := NewTikTokDirect(srv.URL, "PUBLIC_TO_EVERYONE", false)
	tt.Audited = func(context.Context) bool { return false }
	ctx := context.Background()
	v := Video{URL: srv.URL + "/v.mp4", Bytes: 1000, DurationMS: 20000}

	// The person chose Everyone with comments off: the post goes as Only me, comments still off.
	p := Post{Caption: "x", TikTok: &TikTokOptions{PrivacyLevel: "PUBLIC_TO_EVERYONE", AllowComment: false, AllowDuet: true, AllowStitch: true, BrandOrganic: true}}
	if _, err := tt.Start(ctx, Account{Token: "tok"}, v, p); err != nil && !strings.Contains(err.Error(), "upload_url") {
		t.Fatal(err)
	}
	pi := init["post_info"]
	if pi["privacy_level"] != "SELF_ONLY" || pi["disable_comment"] != true || pi["brand_organic_toggle"] != true {
		t.Fatalf("post_info: %v", pi)
	}
	// A job without choices (the autopilot) also goes as Only me, whatever the fallback says.
	init = nil
	if _, err := tt.Start(ctx, Account{Token: "tok"}, v, Post{Caption: "y"}); err != nil && !strings.Contains(err.Error(), "upload_url") {
		t.Fatal(err)
	}
	if init["post_info"]["privacy_level"] != "SELF_ONLY" {
		t.Fatalf("autopilot post_info: %v", init["post_info"])
	}
	// Branded content cannot be private, so it is refused before TikTok is asked.
	init = nil
	_, err := tt.Start(ctx, Account{Token: "tok"}, v, Post{TikTok: &TikTokOptions{PrivacyLevel: "PUBLIC_TO_EVERYONE", BrandContent: true}})
	if err == nil || !strings.Contains(err.Error(), "reviewed MarketFlow") || init != nil {
		t.Fatalf("branded: %v %v", err, init)
	}

	// Once audited, the person's choice goes through unchanged.
	tt.Audited = func(context.Context) bool { return true }
	init = nil
	_, _ = tt.Start(ctx, Account{Token: "tok"}, v, p)
	if init["post_info"]["privacy_level"] != "PUBLIC_TO_EVERYONE" {
		t.Fatalf("audited post_info: %v", init["post_info"])
	}
}

func TestTikTokUnauditedRefusalHasAClearReason(t *testing.T) {
	var init map[string]map[string]any
	srv := tiktokAuditServer(t, true, &init)
	tt := NewTikTokDirect(srv.URL, "", false)
	_, err := tt.Start(context.Background(), Account{Token: "tok"}, Video{Bytes: 1000, DurationMS: 1000}, Post{})
	if err == nil || !strings.Contains(err.Error(), "Private account") || strings.Contains(err.Error(), "unaudited_client") {
		t.Fatalf("refusal: %v", err)
	}
	if got := tiktokPlain("FAILED: unaudited_client_can_only_post_to_private_accounts"); !strings.Contains(got, "private TikTok account") {
		t.Fatal(got)
	}
	if got := tiktokPlain("spam_risk_too_many_posts"); got != "spam_risk_too_many_posts" {
		t.Fatal(got)
	}
	info := unauditedOptions(CreatorInfo{PrivacyLevels: []string{"PUBLIC_TO_EVERYONE", "SELF_ONLY"}})
	if len(info.PrivacyLevels) != 1 || info.PrivacyLevels[0] != "SELF_ONLY" || !info.Unaudited || info.Note == "" {
		t.Fatalf("dialog options: %+v", info)
	}
	if TikTokAudited(context.Background(), nil) {
		t.Fatal("no config must mean not audited")
	}
}

// Flipping publishing.tiktok.audited to true is the whole switch-over: the person's audience and
// branded content go through as chosen, and a post without choices (the autopilot) takes
// publishing.tiktok.default_privacy, else the configured fallback.
func TestTikTokAuditedSwitchOver(t *testing.T) {
	var init map[string]map[string]any
	srv := tiktokAuditServer(t, false, &init)
	tt := NewTikTokDirect(srv.URL, "", false)
	tt.Audited = func(context.Context) bool { return true }
	ctx := context.Background()
	v := Video{URL: srv.URL + "/v.mp4", Bytes: 1000, DurationMS: 20000}
	start := func(p Post) map[string]any {
		t.Helper()
		init = nil
		if _, err := tt.Start(ctx, Account{Token: "tok"}, v, p); err != nil && !strings.Contains(err.Error(), "upload_url") {
			t.Fatal(err)
		}
		return init["post_info"]
	}
	pi := start(Post{TikTok: &TikTokOptions{PrivacyLevel: "FOLLOWER_OF_CREATOR", BrandContent: true, AllowComment: true}})
	if pi["privacy_level"] != "FOLLOWER_OF_CREATOR" || pi["brand_content_toggle"] != true || pi["disable_comment"] != false {
		t.Fatalf("audited choice: %v", pi)
	}
	if pi := start(Post{Caption: "auto"}); pi["privacy_level"] != "SELF_ONLY" {
		t.Fatalf("no default privacy keeps the fallback: %v", pi)
	}
	tt.DefaultPrivacy = func(context.Context) string { return "PUBLIC_TO_EVERYONE" }
	if pi := start(Post{Caption: "auto"}); pi["privacy_level"] != "PUBLIC_TO_EVERYONE" {
		t.Fatalf("autopilot after audit: %v", pi)
	}
	// Before the audit the default privacy is ignored: still Only me.
	tt.Audited = func(context.Context) bool { return false }
	if pi := start(Post{Caption: "auto"}); pi["privacy_level"] != "SELF_ONLY" {
		t.Fatalf("unaudited autopilot: %v", pi)
	}
	if TikTokDefaultPrivacy(ctx, nil) != "" {
		t.Fatal("no config means no default privacy")
	}
}
