package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/integrations/tiktok"
	"github.com/bengobox/marketflow-api/internal/platform/adconversions"
)

func TestMayWorkLater(t *testing.T) {
	lost := &url.Error{Op: "Post", URL: "https://graph.example", Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"nothing":                 {nil, false},
		"meta did not answer":     {fmt.Errorf("meta capi: %w", meta.WithoutAddress(lost)), true},
		"meta temporary":          {fmt.Errorf("meta capi: %w", &meta.GraphError{Status: 500, Code: 2}), true},
		"meta server error page":  {&meta.GraphError{Status: 502}, true},
		"meta refuses the event":  {&meta.GraphError{Status: 400, Code: 100}, false},
		"meta token ended":        {&meta.GraphError{Status: 401, Code: 190}, false},
		"facebook wants a person": {&meta.GraphError{Status: 200, Code: 31}, false},
		"google busy":             {&google.DataManagerError{Status: 503, Code: "UNAVAILABLE"}, true},
		"google minute limit":     {&google.DataManagerError{Status: 429, QuotaLimit: "IngestionMutateRequestsPerMinutePerProject"}, true},
		"google day limit":        {&google.DataManagerError{Status: 429, QuotaLimit: "IngestionMutateRequestsPerDayPerProject"}, false},
		"google refuses":          {&google.DataManagerError{Status: 400, Code: "INVALID_ARGUMENT"}, false},
		"google sign-in ended":    {fmt.Errorf("token: %w", &google.TokenError{Status: 400, Code: "invalid_grant"}), false},
		"one of two accounts":     {errors.Join(&google.AdsError{Status: 403}, fmt.Errorf("b: %w", &google.AdsError{Status: 500})), true},
		"both accounts refused":   {errors.Join(&google.AdsError{Status: 403}, &google.AdsError{Status: 400}), false},
		"tiktok too many calls":   {fmt.Errorf("tiktok event Lead: %w", &tiktok.APIError{Code: 40100}), true},
		"tiktok no permission":    {&tiktok.APIError{Code: 40001}, false},
		"out of time":             {fmt.Errorf("x: %w", context.DeadlineExceeded), true},
		"worker stops":            {context.Canceled, true},
		"answer cut off":          {fmt.Errorf("x: %w", io.ErrUnexpectedEOF), true},
		"our own words":           {errors.New("the ad account needs connecting again"), false},
	} {
		if got := mayWorkLater(c.err); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// TikTok's server fails once: the conversion stays in the queue and goes out the next time, under the
// same id. A refusal is final, and so is an event without an id, which would count twice.
func TestConversionIsSentAgain(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "conv")
	key, err := encryption.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keys := encryption.NewKeyProvider(nil, key)
	sealed, err := keys.Encrypt(ctx, "tt-token")
	if err != nil {
		t.Fatal(err)
	}
	db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("tiktok").SetAccountType("tiktok_advertiser").
		SetExternalID("adv-" + uuid.NewString()[:8]).SetDisplayName("Shop").SetStatus("active").SetTokenCiphertext(sealed).
		SetMetadata(map[string]any{}).SaveX(ctx)
	t.Cleanup(func() { _, _ = db.ConnectedAccount.Delete().Where(connectedaccount.TenantID(tid)).Exec(ctx) })

	status, answer, tracked := http.StatusOK, `{"code":0,"data":{}}`, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pixel/list/" {
			_, _ = io.WriteString(w, `{"code":0,"data":{"pixels":[{"pixel_id":"1","pixel_code":"C1","activity_status":"ACTIVE"}]}}`)
			return
		}
		tracked++
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	h := &ConversionsHandler{db: db, keys: keys, logger: zap.NewNop(), http: srv.Client(), tiktokBase: srv.URL}
	ev := &ConversionEvent{TenantID: tid.String(), EventName: adconversions.NewLead, OccurredAt: "2026-12-31T08:00:00Z",
		ConversionID: "c-9", Ttclid: "click", Email: "a@b.co"}

	status, answer = http.StatusBadGateway, "<html>bad gateway</html>"
	if err := h.send(ctx, ev); err == nil {
		t.Fatal("a failing server must keep the conversion in the queue")
	}
	noID := *ev
	noID.ConversionID = ""
	if err := h.send(ctx, &noID); err != nil {
		t.Fatalf("without an id it must not be sent twice: %v", err)
	}
	status, answer = http.StatusOK, `{"code":40001,"message":"no permission"}`
	if err := h.send(ctx, ev); err != nil {
		t.Fatalf("a refusal is final: %v", err)
	}
	answer = `{"code":0,"data":{}}`
	if err := h.send(ctx, ev); err != nil || tracked != 4 {
		t.Fatalf("the next try goes through: %v after %d calls", err, tracked)
	}
}
