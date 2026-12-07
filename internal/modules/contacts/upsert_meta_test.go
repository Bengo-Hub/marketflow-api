package contacts

import (
	"strings"
	"testing"
	"time"
)

// Hadia's "news and offers" consent reaches the CRM as recorded consent, and a withdrawal
// switches the contact off again.
func TestApplyServiceConsent(t *testing.T) {
	at := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	yes, no := true, false
	out, changed := applyServiceConsent(map[string]any{"hadia_owner_id": "4c1e"}, false, false, &yes, &yes, "hadia", at)
	if !changed || out["consent_source"] != "hadia_consent" || out["consent_at"] != "2026-12-07T09:00:00Z" || out["hadia_owner_id"] != "4c1e" {
		t.Fatalf("opt in: %v changed=%v", out, changed)
	}
	if _, changed := applyServiceConsent(out, true, true, &yes, &yes, "hadia", at); changed {
		t.Fatal("the same choice again must not write")
	}
	out, changed = applyServiceConsent(out, true, true, &no, &no, "hadia", at)
	if !changed || out["consent_source"] != nil || out["consent_at"] != nil {
		t.Fatalf("withdrawal keeps no consent record: %v", out)
	}
	// Turning SMS off while email stays on keeps the email consent record.
	keep := map[string]any{"consent_source": "hadia_consent", "consent_at": "x"}
	out, _ = applyServiceConsent(keep, true, true, nil, &no, "hadia", at)
	if out["consent_source"] != "hadia_consent" {
		t.Fatalf("email consent dropped: %v", out)
	}
}

func TestUpsertMeta(t *testing.T) {
	got, msg := upsertMeta("hadia", map[string]any{"hadia_owner_id": "4c1e"})
	if msg != "" || got["source"] != "hadia" || got["hadia_owner_id"] != "4c1e" {
		t.Fatalf("got %v %q", got, msg)
	}
	for name, in := range map[string]map[string]any{
		"reserved consent key": {"consent_source": "x"},
		"source in metadata":   {"source": "x"},
		"upper case key":       {"Owner": "x"},
		"number value":         {"count": 3},
		"long value":           {"note": strings.Repeat("x", 201)},
	} {
		if _, msg := upsertMeta("", in); msg == "" {
			t.Errorf("%s: should be refused", name)
		}
	}
	if _, msg := upsertMeta("Hadia App", nil); msg == "" {
		t.Error("a source with spaces should be refused")
	}
}

func TestMergeUpsertMeta(t *testing.T) {
	current := map[string]any{"source": "pos", "consent_source": "recorded_by_staff"}
	out, changed := mergeUpsertMeta(current, map[string]any{"source": "hadia", "hadia_owner_id": "4c1e"})
	if !changed || out["source"] != "pos" || out["hadia_owner_id"] != "4c1e" || out["consent_source"] != "recorded_by_staff" {
		t.Fatalf("got %v changed=%v", out, changed)
	}
	if _, changed := mergeUpsertMeta(out, map[string]any{"source": "hadia", "hadia_owner_id": "4c1e"}); changed {
		t.Fatal("a repeat upsert must not write")
	}
	if out, changed := mergeUpsertMeta(nil, map[string]any{"source": "hadia"}); !changed || out["source"] != "hadia" {
		t.Fatal("a contact with no source takes the caller's")
	}
}
