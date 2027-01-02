package publishing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/modules/audit"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// AuditAudienceChanged records a posted video's made-for-kids setting changed from the calendar.
const AuditAudienceChanged = "publishing.audience_changed"

// AudienceSetter changes a posted video's made-for-kids setting on its platform (YouTube).
type AudienceSetter interface {
	SetMadeForKids(ctx context.Context, a Account, externalID string, kids bool) error
}

// youtubeStatus is the part of videos.status that videos.update rewrites. YouTube resets any
// status field left out of an update, so the current values are read first and sent back with
// only selfDeclaredMadeForKids changed (videos.update reference, read 2026-12-01).
type youtubeStatus struct {
	PrivacyStatus           string `json:"privacyStatus"`
	Embeddable              *bool  `json:"embeddable,omitempty"`
	License                 string `json:"license,omitempty"`
	PublicStatsViewable     *bool  `json:"publicStatsViewable,omitempty"`
	PublishAt               string `json:"publishAt,omitempty"`
	SelfDeclaredMadeForKids bool   `json:"selfDeclaredMadeForKids"`
	ContainsSyntheticMedia  *bool  `json:"containsSyntheticMedia,omitempty"`
}

// SetMadeForKids reads the video's status (videos.list part=status) and writes it back with the
// audience changed (videos.update part=status). It needs youtube.force-ssl, as delete does.
// YouTube turns comments and notifications off on a video made for kids and back on per the
// channel's defaults when it is not.
func (y *YouTubeShorts) SetMadeForKids(ctx context.Context, a Account, externalID string, kids bool) error {
	if externalID == "" {
		return errors.New("youtube audience: no platform id stored for this post")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, y.APIBase+"/videos?part=status&id="+url.QueryEscape(externalID), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
	resp, err := y.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("youtube audience: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return fmt.Errorf("youtube audience: %w", googleError(resp))
	}
	var list struct {
		Items []struct {
			Status youtubeStatus `json:"status"`
		} `json:"items"`
	}
	err = json.NewDecoder(resp.Body).Decode(&list)
	resp.Body.Close()
	if err != nil {
		return fmt.Errorf("youtube audience: %w", err)
	}
	if len(list.Items) == 0 {
		return ErrAlreadyGone
	}
	st := list.Items[0].Status
	st.SelfDeclaredMadeForKids = kids
	body, _ := json.Marshal(map[string]any{"id": externalID, "status": st})
	up, err := http.NewRequestWithContext(ctx, http.MethodPut, y.APIBase+"/videos?part=status", bytes.NewReader(body))
	if err != nil {
		return err
	}
	up.Header.Set("Authorization", "Bearer "+a.Token)
	up.Header.Set("Content-Type", "application/json; charset=UTF-8")
	res, err := y.HTTP.Do(up)
	if err != nil {
		return fmt.Errorf("youtube audience: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("youtube audience: %w", googleError(res))
	}
	return nil
}

// AudienceInput is the body of POST /publishing/jobs/{id}/audience.
type AudienceInput struct {
	MadeForKids *bool `json:"made_for_kids"`
}

// SetAudience handles POST /api/v1/publishing/jobs/{id}/audience: a published YouTube video's
// "made for kids" setting is changed on YouTube and recorded on the post. Repeating it is safe.
// @Summary Change a posted YouTube video's audience (made for kids)
// @Tags Publishing
// @Accept json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Job UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /publishing/jobs/{id}/audience [post]
func (h *Handler) SetAudience(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok || !h.allowed(w, r, tid) {
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid id", nil)
		return
	}
	var in AudienceInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil || in.MadeForKids == nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "made_for_kids is required", nil)
		return
	}
	ctx := r.Context()
	row, err := h.Store.DB.PublishJob.Query().Where(publishjob.IDEQ(id), publishjob.TenantIDEQ(tid)).Only(ctx)
	if err != nil {
		h.fail(w, err)
		return
	}
	if row.Platform != YouTube || row.Status != StatusPublished {
		httpapi.Error(w, http.StatusConflict, "conflict", "only a published YouTube video has an audience setting", nil)
		return
	}
	setter, _ := h.Deleters[YouTube].(AudienceSetter)
	if setter == nil {
		httpapi.Error(w, http.StatusConflict, "conflict", "changing the audience from MarketFlow is not available; change it in YouTube Studio", nil)
		return
	}
	tokens := h.Tokens
	if tokens == nil {
		tokens = h.Store
	}
	acct, accErr := tokens.Account(ctx, tid.String(), row.ConnectedAccountID.String())
	// The same permission as deleting (youtube.force-ssl): an older connection must reconnect.
	if info := deleteInfoFor(row.Platform, row.ExternalID, accErr == nil, acct.Scopes); !info.CanDelete {
		httpapi.Error(w, http.StatusConflict, "reconnect_required",
			"connect YouTube again under Connected accounts so MarketFlow may change the video, or set the audience in YouTube Studio", nil)
		return
	}
	if err := setter.SetMadeForKids(ctx, acct, row.ExternalID, *in.MadeForKids); err != nil {
		if errors.Is(err, ErrAlreadyGone) {
			httpapi.Error(w, http.StatusConflict, "gone", "the video is no longer on YouTube", nil)
			return
		}
		h.Logger.Warn("youtube audience change failed", zap.String("job", id.String()), zap.Error(err))
		httpapi.Error(w, http.StatusBadGateway, "platform_error", "YouTube could not change the audience: "+err.Error(), nil)
		return
	}
	b, _ := json.Marshal(map[string]any{"made_for_kids": *in.MadeForKids})
	value := entsql.ExprFunc(func(bd *entsql.Builder) {
		bd.WriteString("(COALESCE(" + publishjob.FieldMetadata + ", '{}'::jsonb) || ")
		bd.Arg(string(b))
		bd.WriteString("::jsonb)")
	})
	if _, err := h.Store.DB.PublishJob.Update().Where(publishjob.IDEQ(id), publishjob.TenantIDEQ(tid)).
		Modify(func(ub *entsql.UpdateBuilder) { ub.Set(publishjob.FieldMetadata, value) }).Save(ctx); err != nil {
		h.fail(w, err)
		return
	}
	by := ""
	if u := userOf(r); u != nil {
		by = u.String()
	}
	audit.Tenant(ctx, h.Store.DB, h.Logger, tid, AuditAudienceChanged, "publish_job", &id, map[string]any{
		"platform": row.Platform, "external_id": row.ExternalID, "made_for_kids": *in.MadeForKids,
		"changed_by": by, "at": time.Now().UTC().Format(time.RFC3339),
	})
	h.writeJob(w, r, tid, id)
}
