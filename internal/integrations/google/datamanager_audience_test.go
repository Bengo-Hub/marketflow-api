package google

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func sha(s string) string {
	b := sha256.Sum256([]byte(s))
	return hex.EncodeToString(b[:])
}

func TestNormaliseIdentifiers(t *testing.T) {
	for in, want := range map[string]string{
		" Jane.Doe+ads@Gmail.com ": "janedoe@gmail.com",
		"j.o.e@googlemail.com":     "joe@googlemail.com",
		"Jane.Doe+x@Example.co.ke": "jane.doe+x@example.co.ke", // dots and plus kept off Gmail
		"jane doe@example.com":     "janedoe@example.com",      // intermediate whitespace trimmed
		"not-an-email":             "",
		"a@b":                      "",
	} {
		if got := NormaliseEmail(in); got != want {
			t.Errorf("email %q: %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"0712 345 678":      "+254712345678",
		"+254 712-345678":   "+254712345678",
		"254712345678":      "+254712345678",
		"712345678":         "+254712345678",
		"(800)555-0100":     "+2548005550100", // a local number takes the business's country code
		"+1 (800) 555-0100": "+18005550100",
		"0044 20 7946 0000": "+442079460000",
		"12":                "",
	} {
		if got := NormalisePhone(in, "254"); got != want {
			t.Errorf("phone %q: %q, want %q", in, got, want)
		}
	}
	if HashHex("janedoe@gmail.com") != sha("janedoe@gmail.com") || HashHex("") != "" || len(HashHex("x")) != 64 {
		t.Fatal("hash")
	}
}

// dmFake records each request (path, login-account header, body) and answers in turn.
type dmFake struct {
	mu      sync.Mutex
	reqs    []dmReq
	answers []func(http.ResponseWriter)
}

type dmReq struct {
	Method, Path, Login string
	Body                map[string]any
}

func (f *dmFake) server(t *testing.T) (DataManager, *int) {
	slept := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		f.mu.Lock()
		f.reqs = append(f.reqs, dmReq{Method: r.Method, Path: r.URL.Path, Login: r.Header.Get("login-account"), Body: body})
		var a func(http.ResponseWriter)
		if len(f.answers) > 0 {
			a, f.answers = f.answers[0], f.answers[1:]
		}
		f.mu.Unlock()
		if a == nil {
			_, _ = io.WriteString(w, `{"requestId":"r1"}`)
			return
		}
		a(w)
	}))
	t.Cleanup(srv.Close)
	return DataManager{HTTP: srv.Client(), Base: srv.URL, AccessToken: "tok",
		Sleep: func(context.Context, time.Duration) { slept++ }}, &slept
}

func TestCreateUserListShape(t *testing.T) {
	f := &dmFake{answers: []func(http.ResponseWriter){answer(200, `{"name":"accountTypes/GOOGLE_ADS/accounts/1234567890/userLists/555","id":"555"}`)}}
	dm, _ := f.server(t)
	l, err := dm.CreateUserList(context.Background(), "123-456-7890", "999", "MarketFlow customers (consented)", "why", 45)
	if err != nil || l.ID != "555" {
		t.Fatalf("%v %+v", err, l)
	}
	r := f.reqs[0]
	if r.Method != http.MethodPost || r.Path != "/accountTypes/GOOGLE_ADS/accounts/1234567890/userLists" || r.Login != "accountTypes/GOOGLE_ADS/accounts/999" {
		t.Fatalf("request %+v", r)
	}
	info, _ := r.Body["ingestedUserListInfo"].(map[string]any)
	keys, _ := info["uploadKeyTypes"].([]any)
	src, _ := info["contactIdInfo"].(map[string]any)
	if r.Body["displayName"] != "MarketFlow customers (consented)" || r.Body["membershipDuration"] != "3888000s" ||
		len(keys) != 1 || keys[0] != "CONTACT_ID" || src["dataSourceType"] != "DATA_SOURCE_TYPE_FIRST_PARTY" {
		t.Fatalf("body %v", r.Body)
	}
}

func TestIngestMembersShapeBatchesAndRetries(t *testing.T) {
	f := &dmFake{answers: []func(http.ResponseWriter){answer(503, `{"error":{"status":"UNAVAILABLE","message":"busy"}}`)}}
	dm, slept := f.server(t)
	members := make([]AudienceMember, MaxAudienceMembers+2)
	for i := range members {
		members[i] = AudienceMember{EmailHash: HashHex(NormaliseEmail("p" + string(rune('a'+i%26)) + "@example.com"))}
	}
	members[0] = AudienceMember{EmailHash: HashHex("jane@example.com"), PhoneHash: HashHex("+254712345678")}
	if _, err := dm.IngestMembers(context.Background(), "1234567890", "", "555", members, false); err == nil {
		t.Fatal("sent without the terms accepted")
	}
	res, err := dm.IngestMembers(context.Background(), "1234567890", "", "555", members, true)
	if err != nil || res.Sent != len(members) || len(res.RequestIDs) != 2 || *slept != 1 {
		t.Fatalf("%v %+v slept %d", err, res, *slept)
	}
	if len(f.reqs) != 3 { // one refused by a busy server, then two batches
		t.Fatalf("requests %d", len(f.reqs))
	}
	b := f.reqs[1].Body
	if f.reqs[1].Path != "/audienceMembers:ingest" || b["encoding"] != "HEX" {
		t.Fatalf("%+v", f.reqs[1])
	}
	tos, _ := b["termsOfService"].(map[string]any)
	if tos["customerMatchTermsOfServiceStatus"] != "ACCEPTED" {
		t.Fatalf("terms %v", b["termsOfService"])
	}
	dest := b["destinations"].([]any)[0].(map[string]any)
	op := dest["operatingAccount"].(map[string]any)
	if op["accountType"] != "GOOGLE_ADS" || op["accountId"] != "1234567890" || dest["productDestinationId"] != "555" || dest["loginAccount"] != nil {
		t.Fatalf("destination %v", dest)
	}
	list := b["audienceMembers"].([]any)
	if len(list) != MaxAudienceMembers || len(f.reqs[2].Body["audienceMembers"].([]any)) != 2 {
		t.Fatalf("batches %d", len(list))
	}
	ids := list[0].(map[string]any)["userData"].(map[string]any)["userIdentifiers"].([]any)
	if len(ids) != 2 || ids[0].(map[string]any)["emailAddress"] != sha("jane@example.com") || ids[1].(map[string]any)["phoneNumber"] != sha("+254712345678") {
		t.Fatalf("identifiers %v", ids)
	}
	if strings.Contains(strings.ToLower(jsonOf(b)), "jane@example.com") {
		t.Fatal("a plain email was sent")
	}
}

func jsonOf(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestRemoveMembersAndRefusalNotRetried(t *testing.T) {
	f := &dmFake{answers: []func(http.ResponseWriter){answer(400, `{"error":{"status":"INVALID_ARGUMENT","message":"bad","details":[{"reason":"INVALID_DESTINATION"}]}}`)}}
	dm, slept := f.server(t)
	m := []AudienceMember{{PhoneHash: HashHex("+254712345678")}}
	if _, err := dm.RemoveMembers(context.Background(), "1", "", "555", m); err == nil || *slept != 0 || len(f.reqs) != 1 {
		t.Fatalf("a refusal was retried: %v %d", err, len(f.reqs))
	}
	if _, err := dm.RemoveMembers(context.Background(), "1", "", "555", m); err != nil {
		t.Fatal(err)
	}
	r := f.reqs[1]
	if r.Path != "/audienceMembers:remove" || r.Body["termsOfService"] != nil {
		t.Fatalf("%+v", r)
	}
	if err := dm.DeleteUserList(context.Background(), "1", "", "555"); err != nil || f.reqs[2].Method != http.MethodDelete ||
		f.reqs[2].Path != "/accountTypes/GOOGLE_ADS/accounts/1/userLists/555" {
		t.Fatalf("delete %v %+v", err, f.reqs[2])
	}
}

func TestWithUserList(t *testing.T) {
	custom := []any{map[string]any{"audienceSegments": map[string]any{"segments": []any{
		map[string]any{"customAudience": map[string]any{"customAudience": "customers/1/customAudiences/9"}}}}}}
	next, had := WithUserList(custom, "customers/1/userLists/5")
	if had || len(next[0].(map[string]any)["audienceSegments"].(map[string]any)["segments"].([]any)) != 2 {
		t.Fatalf("%v", next)
	}
	if len(custom[0].(map[string]any)["audienceSegments"].(map[string]any)["segments"].([]any)) != 1 {
		t.Fatal("the old dimensions changed (Undo needs them)")
	}
	if _, had := WithUserList(next, "customers/1/userLists/5"); !had {
		t.Fatal("added twice")
	}
	fresh, _ := WithUserList(nil, "customers/1/userLists/5")
	if !strings.Contains(jsonOf(fresh), `"userList":{"userList":"customers/1/userLists/5"}`) {
		t.Fatalf("%s", jsonOf(fresh))
	}
}
