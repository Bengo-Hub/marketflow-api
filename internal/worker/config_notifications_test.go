package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bengobox/marketflow-api/internal/notifications"
)

// notifCreateMessage is notifications-api's CreateMessageRequest
// (internal/http/handlers/notification.go), decoded strictly so a renamed field fails here.
type notifCreateMessage struct {
	Channel  string         `json:"channel"`
	Tenant   string         `json:"tenant"`
	Template string         `json:"template"`
	Data     map[string]any `json:"data"`
	To       []string       `json:"to"`
	Metadata map[string]any `json:"metadata"`
}

// The worker deployment sets INTERNAL_SERVICE_KEY but no NOTIFICATIONS_API_KEY. Every worker
// email went out without a key and notifications-api refused it with 401 until 2026-12-01, so
// the worker's notifications client must carry the internal service key.
func TestWorkerNotificationsUseTheInternalServiceKey(t *testing.T) {
	t.Setenv("INTERNAL_SERVICE_KEY", "svc-key")
	t.Setenv("NOTIFICATIONS_API_KEY", "")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Notifications.APIKey != "svc-key" {
		t.Fatalf("notifications key = %q, want the internal service key", cfg.Notifications.APIKey)
	}

	var got notifCreateMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/notifications/messages" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-API-Key") != "svc-key" {
			http.Error(w, `{"error":"missing bearer token or API key"}`, http.StatusUnauthorized)
			return
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&got); err != nil {
			t.Errorf("decode: %v", err)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	c := notifications.New(notifications.Config{BaseURL: srv.URL, APIKey: cfg.Notifications.APIKey, AuthToken: cfg.Notifications.Token})
	if err := c.Send(context.Background(), "t1", notifications.Message{
		Channel: notifications.ChannelEmail, Recipient: "owner@example.com", Subject: "New lead", Body: "A new lead came in.",
	}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if got.Tenant != "t1" || got.Template != "broadcast/message" || len(got.To) != 1 || got.Channel != "email" {
		t.Fatalf("request = %+v", got)
	}
}

// A client with neither a key nor a token names the missing setting instead of sending.
func TestSendWithoutKeyIsRefusedLocally(t *testing.T) {
	c := notifications.New(notifications.Config{BaseURL: "http://127.0.0.1:1"})
	err := c.Send(context.Background(), "t1", notifications.Message{Channel: "email", Recipient: "a@b.c", Body: "x"})
	if err == nil {
		t.Fatal("want an error without a key")
	}
}
