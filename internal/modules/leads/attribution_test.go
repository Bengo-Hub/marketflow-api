package leads

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent/lead"
)

func noJitter(int64) int64 { return 0 }

// The wait doubles from base to cap; jitter adds at most a fifth.
func TestClickBackoff(t *testing.T) {
	base, cap := 10*time.Minute, time.Hour
	want := []time.Duration{10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour, time.Hour}
	for i, w := range want {
		if got := clickBackoff(i+1, base, cap, noJitter); got != w {
			t.Fatalf("try %d: %v, want %v", i+1, got, w)
		}
	}
	maxJitter := func(n int64) int64 { return n - 1 }
	if got := clickBackoff(10, base, cap, maxJitter); got > cap+cap/5 || got < cap {
		t.Fatalf("jittered %v", got)
	}
}

// A found click sets ad_campaign, the utm fallback and the campaign record; a click the platform
// does not know yet is retried later with backoff, and given up after max attempts.
func TestResolveAdClicks(t *testing.T) {
	svc, client := newLeadsTestService(t)
	ctx := context.Background()
	tid := seedLeadsTenant(t, client)
	cleanActivities(t, client, tid)
	t.Cleanup(func() { _, _ = client.Lead.Delete().Where(lead.TenantID(tid)).Exec(context.Background()) })

	known, err := svc.Capture(ctx, CreateInput{TenantID: tid, Source: "booking", LeadType: "customer",
		Email: strp("martin@example.com"), Phone: strp("0712000001"), Metadata: map[string]any{"gclid": "known"}})
	if err != nil {
		t.Fatal(err)
	}
	unknown, err := svc.Capture(ctx, CreateInput{TenantID: tid, Source: "booking", LeadType: "customer",
		Email: strp("later@example.com"), Phone: strp("0712000002"), Metadata: map[string]any{"gclid": "unknown"}})
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	resolve := func(_ context.Context, _ uuid.UUID, gclid string, _ time.Time) (AdClick, bool, error) {
		calls[gclid]++
		if gclid == "known" {
			return AdClick{Platform: ClickPlatformG, AccountID: "acc", ExternalID: "2345", Name: "Codevertex PMax"}, true, nil
		}
		return AdClick{}, false, errors.New("not visible yet")
	}
	now := time.Now().UTC()
	n, err := svc.resolveAdClicks(ctx, resolve, now, noJitter)
	if err != nil || n != 1 {
		t.Fatalf("resolved %d err %v", n, err)
	}
	l := client.Lead.GetX(ctx, known.Lead.ID)
	ac, _ := l.Metadata[MetaAdCampaign].(map[string]any)
	if ac["external_id"] != "2345" || l.UtmSource == nil || *l.UtmSource != "google" || l.UtmCampaign == nil || *l.UtmCampaign != "Codevertex PMax" {
		t.Fatalf("known lead not attributed: %+v", l.Metadata)
	}

	// Not due yet: the unknown click is not asked again at once; the known one never again.
	if _, err := svc.resolveAdClicks(ctx, resolve, now.Add(time.Minute), noJitter); err != nil {
		t.Fatal(err)
	}
	if calls["unknown"] != 1 || calls["known"] != 1 {
		t.Fatalf("calls %v", calls)
	}
	// Due each time after the longest wait, until max attempts.
	at := now
	for i := 0; i < defaultAttributionAttempts+2; i++ {
		at = at.Add(defaultAttributionCap + time.Minute)
		if _, err := svc.resolveAdClicks(ctx, resolve, at, noJitter); err != nil {
			t.Fatal(err)
		}
	}
	if calls["unknown"] != defaultAttributionAttempts {
		t.Fatalf("asked %d times, want %d", calls["unknown"], defaultAttributionAttempts)
	}
	u := client.Lead.GetX(ctx, unknown.Lead.ID)
	look, _ := u.Metadata[MetaClickLookup].(map[string]any)
	if look["gave_up"] != true || look["last_error"] != "not visible yet" {
		t.Fatalf("lookup state %v", look)
	}
}
