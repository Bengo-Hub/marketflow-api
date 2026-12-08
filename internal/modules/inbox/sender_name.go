package inbox

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
)

// SenderName reads the display name of a DM's sender. Meta's message webhooks carry only the
// sender's page-scoped id, so a Messenger message showed as "Someone" in the inbox (2026-12-08).
// Messenger answers GET /{psid}?fields=name, Instagram GET /{igsid}?fields=username,name, both with
// the Page token. An Instagram username is returned with its @.
func (g *Graph) SenderName(ctx context.Context, platform, senderID, token string) (string, error) {
	if senderID == "" {
		return "", fmt.Errorf("sender name: no sender id")
	}
	fields := "name"
	if platform == "instagram" {
		fields = "username,name"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.Base+"/"+url.PathEscape(senderID)+"?"+
		url.Values{"fields": {fields}, "access_token": {token}}.Encode(), nil)
	if err != nil {
		return "", err
	}
	var out struct {
		Name     string `json:"name"`
		Username string `json:"username"`
	}
	if err := g.do(req, &out); err != nil {
		return "", fmt.Errorf("sender name: %w", err)
	}
	if u := strings.TrimSpace(out.Username); u != "" {
		return "@" + strings.TrimPrefix(u, "@"), nil
	}
	return strings.TrimSpace(out.Name), nil
}

// FillSenderName looks up and saves the name of a DM's sender when the webhook left it empty,
// on the item and on its contact when the contact has no first name yet. A failed lookup leaves
// the item as it was: the inbox still shows it, only unnamed.
func FillSenderName(ctx context.Context, db *ent.Client, keys *encryption.KeyProvider, g *Graph, a *ent.Activity) (string, error) {
	if a.ActivityType != "dm" || str(a.Metadata, "sender_name") != "" || g == nil {
		return "", nil
	}
	token, err := accountToken(ctx, db, keys, a.TenantID, a)
	if err != nil {
		return "", err
	}
	name, err := g.SenderName(ctx, str(a.Metadata, "platform"), str(a.Metadata, "sender_id"), token)
	if err != nil || name == "" {
		return "", err
	}
	if err := MergeMetadata(ctx, db, a.ID, map[string]any{"sender_name": name}); err != nil {
		return "", err
	}
	if a.EntityType == "contact" {
		if c, err := db.Contact.Get(ctx, a.EntityID); err == nil && (c.FirstName == nil || *c.FirstName == "") {
			first := strings.TrimPrefix(name, "@")
			_ = db.Contact.UpdateOneID(c.ID).SetFirstName(first).Exec(ctx)
		}
	}
	return name, nil
}
