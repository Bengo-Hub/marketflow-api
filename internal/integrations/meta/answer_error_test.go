package meta

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// lockedAnswer is what Meta sends, with status 200, for every change to an ad account whose owner it
// asks to confirm it is really them (seen in production on 2026-12-28).
const lockedAnswer = `{"error":{"message":"This request requires the user to take a pending action","code":31,"error_subcode":3858385,` +
	`"error_user_title":"Confirm it is you","error_user_msg":"We think someone may have tried to access your account without permission."}}`

// An error Meta sends with a success status is an error for every call, not a change that was made.
func TestAnErrorWithASuccessStatusIsAnError(t *testing.T) {
	deleteCheckWait, editGap = time.Millisecond, time.Millisecond
	deletes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes++
		}
		_, _ = w.Write([]byte(lockedAnswer))
	}))
	defer srv.Close()
	c := NewClient("").WithBaseURL(srv.URL)
	ctx := context.Background()
	for name, call := range map[string]func() error{
		"delete":  func() error { return c.RemoveCampaign(ctx, "tok", "1", "120") },
		"archive": func() error { return c.ArchiveCampaign(ctx, "tok", "1", "121") },
		"status":  func() error { return c.SetStatus(ctx, "tok", "122", "PAUSED") },
		"ad":      func() error { _, err := c.CreateAd(ctx, "tok", "1", "n", "as", "cr"); return err },
		"spend":   func() error { _, _, err := c.LifetimeSpend(ctx, "tok", "123"); return err },
	} {
		err := call()
		if !NeedsPerson(err) || !strings.Contains(err.Error(), "without permission") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if deletes != 1 {
		t.Errorf("a locked account was sent %d deletes, want 1", deletes)
	}
	if NeedsPerson(nil) || NeedsPerson(&GraphError{Code: 100}) {
		t.Error("another answer read as a lock")
	}
	if err := answerErr(http.StatusOK, []byte(`{"data":[]}`)); err != nil {
		t.Errorf("a good answer: %v", err)
	}
}
