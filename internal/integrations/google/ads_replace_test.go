package google

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestReplaceGroupCalls(t *testing.T) {
	type op = map[string]map[string]any
	var mutate struct {
		Ops []map[string]op `json:"mutateOperations"`
	}
	var status struct {
		Operations []map[string]any `json:"operations"`
	}
	var queries []string
	ads := fakeAds(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "googleAds:search"):
			var q struct{ Query string }
			_ = json.NewDecoder(r.Body).Decode(&q)
			queries = append(queries, q.Query)
			switch {
			case strings.Contains(q.Query, "FROM asset_group_asset"):
				_, _ = w.Write([]byte(`{"results":[{"assetGroupAsset":{"asset":"customers/1/assets/11","fieldType":"HEADLINE"}},` +
					`{"assetGroupAsset":{"asset":"customers/1/assets/12","fieldType":"LOGO"}},{"assetGroupAsset":{"asset":"customers/1/assets/13","fieldType":"BUSINESS_NAME"}}]}`))
			case strings.Contains(q.Query, "FROM asset_group_signal"):
				_, _ = w.Write([]byte(`{"results":[{"assetGroupSignal":{"searchTheme":{"text":"school software"}}},{"assetGroupSignal":{"audience":{"audience":"customers/1/audiences/5"}}}]}`))
			case strings.Contains(q.Query, "asset_group.primary_status"):
				_, _ = w.Write([]byte(`{"results":[{"assetGroup":{"id":"88","primaryStatus":"ELIGIBLE"}}]}`))
			}
		case strings.HasSuffix(r.URL.Path, "/customers/1/googleAds:mutate"):
			_ = json.NewDecoder(r.Body).Decode(&mutate)
			_, _ = w.Write([]byte(`{"mutateOperationResponses":[{"assetGroupResult":{"resourceName":"customers/1/assetGroups/88"}}]}`))
		case strings.HasSuffix(r.URL.Path, "/customers/1/assetGroups:mutate"):
			_ = json.NewDecoder(r.Body).Decode(&status)
			_, _ = w.Write([]byte(`{"results":[{"resourceName":"customers/1/assetGroups/44"}]}`))
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	})
	ctx := context.Background()
	cp, err := ads.ReadGroupCopy(ctx, "1", "44")
	if err != nil || len(cp.Links) != 3 || len(cp.SearchThemes) != 1 || len(cp.Audiences) != 1 {
		t.Fatalf("copy %+v %v", cp, err)
	}
	if !strings.Contains(queries[0], "WHERE asset_group.id = 44 AND asset_group_asset.status != 'REMOVED'") {
		t.Fatalf("query %s", queries[0])
	}
	rn, err := ads.CreateGroupCopy(ctx, "1", "7", "Asset Group 1 (lead page)", "https://mf.example/book/codevertex", cp)
	if err != nil || rn != "customers/1/assetGroups/88" {
		t.Fatalf("create %q %v", rn, err)
	}
	g := mutate.Ops[0]["assetGroupOperation"]["create"]
	if g["resourceName"] != "customers/1/assetGroups/-1" || g["campaign"] != "customers/1/campaigns/7" || g["status"] != "ENABLED" ||
		g["finalUrls"].([]any)[0] != "https://mf.example/book/codevertex" {
		t.Fatalf("group %v", g)
	}
	links, signals := 0, 0
	for _, o := range mutate.Ops[1:] {
		if l := o["assetGroupAssetOperation"]["create"]; l != nil {
			links++
			if l["assetGroup"] != "customers/1/assetGroups/-1" {
				t.Fatalf("link %v", l)
			}
		}
		if s := o["assetGroupSignalOperation"]["create"]; s != nil {
			signals++
		}
	}
	if links != 3 || signals != 2 || len(mutate.Ops) != 6 {
		t.Fatalf("links %d signals %d ops %d", links, signals, len(mutate.Ops))
	}
	if _, err := ads.CreateGroupCopy(ctx, "1", "7", "x", "https://a.example", GroupCopy{Links: []GroupLink{{Asset: "customers/2/assets/1", FieldType: "HEADLINE"}}}); err == nil {
		t.Fatal("an asset of another account was copied")
	}
	if st, err := ads.AssetGroupPrimaryStatus(ctx, "1", "88"); err != nil || st != "ELIGIBLE" {
		t.Fatalf("status %q %v", st, err)
	}
	if err := ads.SetAssetGroupStatus(ctx, "1", "44", "PAUSED"); err != nil {
		t.Fatal(err)
	}
	u, _ := status.Operations[0]["update"].(map[string]any)
	if status.Operations[0]["updateMask"] != "status" || u["resourceName"] != "customers/1/assetGroups/44" || u["status"] != "PAUSED" {
		t.Fatalf("pause %v", status.Operations)
	}
	if err := ads.RemoveAssetGroup(ctx, "1", "customers/1/assetGroups/88"); err != nil || status.Operations[0]["remove"] != "customers/1/assetGroups/88" {
		t.Fatalf("remove %v %v", err, status.Operations)
	}
	if GroupIDOf("customers/1/assetGroups/88") != "88" {
		t.Fatal("group id")
	}
}
