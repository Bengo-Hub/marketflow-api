package marketingos

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
)

// A Forever business that saves the shared competitors and complaints unchanged keeps inheriting
// them (an empty stored list), and the save answers with the shared lists, as GET shows them: the
// page drew the stored empty list and the lists looked deleted (owner, 2026-12-03).
func TestPutSettingsAnswersWithTheInheritedLists(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db)
	if _, err := db.Tenant.UpdateOneID(tid).SetBusinessType("flp").Save(ctx); err != nil {
		t.Fatal(err)
	}
	tn, _ := db.Tenant.Get(ctx, tid)
	shared := shareddefaults.SharedCompetitorNames(tn, nil)
	complaints := shareddefaults.SharedComplaints(tn, nil)
	if len(shared) == 0 || len(complaints) == 0 {
		t.Skip("no shared Forever lists in this build")
	}
	h := NewHandler(NewService(db, nil, zap.NewNop()), zap.NewNop())
	body, _ := json.Marshal(map[string]any{"competitors": shared, "customer_complaints": complaints})
	req := httptest.NewRequest(http.MethodPut, "/api/v1/tenant/os-settings", strings.NewReader(string(body)))
	req.Header.Set("X-Tenant-ID", tid.String())
	rec := httptest.NewRecorder()
	h.PutSettings(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var got Settings
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Competitors, shared) || !slices.Equal(got.CustomerComplaints, complaints) {
		t.Fatalf("answer lists = %v / %v", got.Competitors, got.CustomerComplaints)
	}
	if !slices.Contains(got.Inherited, CompetitorsKey) || !slices.Contains(got.Inherited, CustomerComplaintsKey) {
		t.Fatalf("inherited = %v", got.Inherited)
	}
	tn, _ = db.Tenant.Get(ctx, tid)
	if len(readStrings(tn.Metadata, CompetitorsKey)) != 0 {
		t.Fatalf("stored competitors = %v, want empty (still shared)", tn.Metadata[CompetitorsKey])
	}
}
