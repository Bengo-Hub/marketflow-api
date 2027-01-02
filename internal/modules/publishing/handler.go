package publishing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/Bengo-Hub/pagination"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/modules/publishing/postingplan"
	"github.com/bengobox/marketflow-api/internal/platform/compliance"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Handler serves /api/v1/publishing: schedule an approved video to connected accounts, the
// calendar, cancel and retry. The worker does the posting.
type Handler struct {
	Store  *EntStore
	Logger *zap.Logger
	// CanPost gates scheduling, cancelling and retrying (a post goes out under the tenant's
	// name); nil allows every signed-in tenant user.
	CanPost func(ctx context.Context, tenantID uuid.UUID) bool
	// OnJobDone runs after a job is cancelled from the calendar (the worker covers the rest).
	OnJobDone func(ctx context.Context, jobID string)
	// OnAssetCheck runs the same check by video, after a job record is deleted.
	OnAssetCheck func(ctx context.Context, assetID uuid.UUID) error
	// CanDelete gates deleting a published post from the platform (owner 2026-11-14: the
	// approving roles, owner and admin); nil falls back to CanPost.
	CanDelete func(ctx context.Context, tenantID uuid.UUID) bool
	// Reframer starts a vertical platform's 9:16 copy early (prewarm.go); nil leaves it to the
	// worker's first try.
	Reframer Reframer
	// Deleters are the platform adapters that can delete a post, by platform. A platform with
	// none answers delete_unsupported with its manual steps.
	Deleters map[string]Deleter
	// Tokens loads the connected account with its decrypted token; nil uses Store.
	Tokens Accounts
	// WhatsApp holds the checks the WhatsApp approve and post route needs (whatsapp_publish.go).
	WhatsApp WhatsAppPublishDeps
	// Caption is the version's whole post caption (creative.PostKit: words, contacts, lead page link
	// and PPB line); nil keeps the words only. It makes the ad's lead page when it has none.
	Caption func(ctx context.Context, tenantID, versionID uuid.UUID) (string, error)
	// Preset is Caption with the post's extras (hashtags, YouTube playlist name, teaser series
	// time); when set the post plan uses it instead of Caption.
	Preset func(ctx context.Context, tenantID, versionID uuid.UUID) (PlanPreset, error)
	// CheckCaption passes a new post's caption through the compliance gate (creative.CheckCaption);
	// reason is why the person goes ahead with a doubt. nil checks nothing.
	CheckCaption func(ctx context.Context, tenantID, versionID uuid.UUID, by *uuid.UUID, caption, reason string) error
	// LeadPage makes the ad's lead page when it has none, before any post; nil skips it.
	LeadPage func(ctx context.Context, tenantID, versionID uuid.UUID)
	// Kick asks the worker to run now; nil leaves it to its next tick.
	Kick func()
	// TikTokInfo reads creator_info for the publish dialog; nil calls TikTok's own API.
	TikTokInfo TikTokCreatorInfoFunc
	// YouTubeAPIBase is the Data API base for the playlists list; "" is YouTube's own (tests set it).
	YouTubeAPIBase string
	// UploadCharge prices and charges posting an owner's own upload (upload_charge.go); nil
	// charges nothing.
	UploadCharge *UploadCharge
	// HasFeature is subscriptions ConsumerHasFeature, for the plan features of single channels
	// (Business Profile posts); nil allows them.
	HasFeature func(ctx context.Context, tenantID, feature string) bool
	// now is the clock of the TikTok webhook signature check (tests set it).
	now func() time.Time
}

// allowed answers 403 when the caller may not post for the tenant.
func (h *Handler) allowed(w http.ResponseWriter, r *http.Request, tid uuid.UUID) bool {
	if h.CanPost != nil && !h.CanPost(r.Context(), tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can post", nil)
		return false
	}
	return true
}

func NewHandler(store *EntStore, logger *zap.Logger) *Handler {
	return &Handler{Store: store, Logger: logger.Named("publishing.handler")}
}

// ScheduleInput is the body of POST /publishing/jobs.
type ScheduleInput struct {
	AssetID     string    `json:"asset_id"`
	AccountIDs  []string  `json:"connected_account_ids"`
	Caption     string    `json:"caption"`
	ScheduledAt time.Time `json:"scheduled_at"` // zero means now
	// BestTime moves each platform's post to its next best-time window at or after ScheduledAt
	// (or now), in the tenant's time zone (postingplan).
	BestTime    bool `json:"best_time,omitempty"`
	MadeForKids bool `json:"made_for_kids"`
	// AllowComments is the post dialog's "Allow comments" tick; unset keeps comments on.
	AllowComments *bool `json:"allow_comments,omitempty"`
	// AIGenerated is the person's tick for this post (each platform's own AI label); unset follows
	// the business's setting (owner, 2026-11-25).
	AIGenerated *bool `json:"ai_generated,omitempty"`
	// TikTok is required when a TikTok account is picked: the privacy level (no default, as
	// TikTok's posting guidelines require), the interactions and the commercial content
	// disclosure the person chose.
	TikTok *TikTokOptions `json:"tiktok,omitempty"`
	// TikTokConsent is the person agreeing to TikTok's Music Usage Confirmation (and the Branded
	// Content Policy when branded content is on) shown under the TikTok options.
	TikTokConsent bool `json:"tiktok_consent"`
	// YouTube is the playlists a YouTube post goes into (picked, or one new one named); optional.
	YouTube *YouTubeOptions `json:"youtube,omitempty"`
	// OverrideReason is why the caption is right as it is, after a compliance_review answer that
	// says may_override.
	OverrideReason string `json:"override_reason,omitempty"`
}

// tiktokPrivacyLevels are the privacy_level values TikTok defines.
var tiktokPrivacyLevels = []string{"PUBLIC_TO_EVERYONE", "MUTUAL_FOLLOW_FRIENDS", "FOLLOWER_OF_CREATOR", "SELF_ONLY"}

// checkTikTokChoice says what is wrong with the TikTok choices ("" when they are complete).
func checkTikTokChoice(o *TikTokOptions, consent bool) string {
	switch {
	case o == nil || o.PrivacyLevel == "":
		return "choose who can see the TikTok post"
	case !slices.Contains(tiktokPrivacyLevels, o.PrivacyLevel):
		return "unknown TikTok privacy level " + o.PrivacyLevel
	case o.BrandContent && o.PrivacyLevel == "SELF_ONLY":
		return "branded content cannot be private on TikTok; choose another audience"
	case !consent:
		return "agree to TikTok's Music Usage Confirmation to post to TikTok"
	}
	return ""
}

// JobView is one calendar entry.
type JobView struct {
	ID          string     `json:"id"`
	AssetID     string     `json:"asset_id"`
	AccountID   string     `json:"connected_account_id"`
	Platform    string     `json:"platform"`
	Caption     string     `json:"caption"`
	PlannedAt   time.Time  `json:"planned_at"`
	Status      string     `json:"status"`
	Permalink   string     `json:"permalink,omitempty"`
	Error       string     `json:"error,omitempty"`
	Attempts    int        `json:"attempts"`
	PublishedAt *time.Time `json:"published_at,omitempty"`
	// CanDeleteOnPlatform: a published post the platform's API lets MarketFlow delete, with the
	// account's current permissions. When false on a published post, DeleteReason and DeleteSteps
	// say how to delete it on the platform instead.
	CanDeleteOnPlatform bool       `json:"can_delete_on_platform"`
	DeleteReason        string     `json:"delete_unavailable_reason,omitempty"`
	DeleteSteps         []string   `json:"delete_steps,omitempty"`
	DeleteHelpURL       string     `json:"delete_help_url,omitempty"`
	DeletedAt           *time.Time `json:"deleted_at,omitempty"`
	DeletedBy           string     `json:"deleted_by,omitempty"`
	// MadeForKids is a YouTube post's audience as sent (or last changed from the calendar).
	MadeForKids *bool `json:"made_for_kids,omitempty"`
	// Preparing: the post is waiting for its 9:16 copy to finish encoding (no try used yet).
	Preparing bool `json:"preparing,omitempty"`
	// WaitingInTikTok: the video is in the Inbox of the person's TikTok app and they finish the post
	// there (status stays processing). It can be cancelled, which only stops the waiting.
	WaitingInTikTok bool `json:"waiting_in_tiktok,omitempty"`
}

const maxAccountsPerPost = 10

// Schedule handles POST /api/v1/publishing/jobs. Only an approved video may be posted; every
// account is checked (tenant, active, a platform that takes organic posts, its switch on) and
// preflighted before any row is written, so a bad request posts nothing. A repeat of the same
// asset and account returns the existing job (dedupe_key), never a second post.
// @Summary Schedule an approved video to connected accounts
// @Tags Publishing
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param request body ScheduleInput true "Post"
// @Success 201 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /publishing/jobs [post]
func (h *Handler) Schedule(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok || !h.allowed(w, r, tid) {
		return
	}
	var in ScheduleInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	assetID, err := uuid.Parse(in.AssetID)
	if err != nil || len(in.AccountIDs) == 0 || len(in.AccountIDs) > maxAccountsPerPost {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("asset_id and 1 to %d connected_account_ids are required", maxAccountsPerPost), nil)
		return
	}
	now := time.Now().UTC()
	when := in.ScheduledAt.UTC()
	if when.IsZero() || when.Before(now) {
		when = now
	}
	if when.After(now.AddDate(0, 6, 0)) {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "a post can be scheduled up to 6 months ahead", nil)
		return
	}
	ctx := r.Context()

	// owner is the business whose video it is: this one, or the source of a live share of it
	// (videoshare: the file is linked, never copied).
	owner, share, err := assetOwner(ctx, h.Store.DB, tid, assetID)
	if err != nil {
		h.fail(w, err)
		return
	}
	asset, err := h.Store.DB.CreativeAsset.Query().
		Where(creativeasset.IDEQ(assetID), creativeasset.TenantIDEQ(owner), creativeasset.KindIn("video", "image"), creativeasset.PurgedAtIsNil()).
		Only(ctx)
	if ent.IsNotFound(err) && uploadMediaDeleted(ctx, h.Store.DB, owner, assetID) {
		httpapi.Error(w, http.StatusGone, "media_deleted", mediaDeletedText, nil)
		return
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	// An approved poster posts as a picture to Facebook and Instagram (owner, 2026-12-03).
	photo := asset.Kind == "image"
	version, err := h.Store.DB.CreativeVersion.Query().
		Where(creativeversion.IDEQ(asset.VersionID), creativeversion.TenantIDEQ(owner), creativeversion.StatusEQ("approved")).
		Only(ctx)
	if ent.IsNotFound(err) {
		httpapi.Error(w, http.StatusConflict, "not_approved", "approve the video before posting it", nil)
		return
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	if err := brandimages.CheckUse(ctx, h.Store.DB, owner, asset.VersionID); err != nil {
		h.useRefused(w, err)
		return
	}
	// Posting any video makes sure its ad has a lead page (owner, 2026-11-25); a shared video's
	// ad is the source's, which this business never changes.
	if h.LeadPage != nil && share == nil {
		h.LeadPage(ctx, tid, asset.VersionID)
	}
	fps, _ := asset.Metadata["fps"].(float64)
	video := Video{URL: asset.URL, Bytes: asset.Bytes, DurationMS: asset.DurationMs, Width: asset.Width, Height: asset.Height, FPS: fps}
	// The owner's AI label choice covers posts scheduled by hand too (owner 2026-11-14).
	post := Post{Caption: strings.TrimSpace(in.Caption), AIGenerated: aiLabelOn(ctx, h.Store.DB, tid), MadeForKids: in.MadeForKids,
		DisableComments: in.AllowComments != nil && !*in.AllowComments}
	if photo {
		post.Media = MediaPhoto
	}
	if in.AIGenerated != nil {
		post.AIGenerated = *in.AIGenerated
	}
	yt, err := in.YouTube.clean()
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_playlists", err.Error(), nil)
		return
	}

	type target struct {
		acc      *ent.ConnectedAccount
		platform string
		caption  string
	}
	targets := make([]target, 0, len(in.AccountIDs))
	seen := map[uuid.UUID]bool{}
	for _, raw := range in.AccountIDs {
		aid, err := uuid.Parse(raw)
		if err != nil || seen[aid] {
			continue
		}
		seen[aid] = true
		acc, err := h.Store.DB.ConnectedAccount.Query().
			Where(connectedaccount.IDEQ(aid), connectedaccount.TenantIDEQ(tid), connectedaccount.StatusEQ("active")).
			Only(ctx)
		if err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_account", "one of the accounts is not connected or was disconnected", nil)
			return
		}
		platform := PlatformForAccountType(acc.AccountType)
		if platform == "" {
			httpapi.Error(w, http.StatusBadRequest, "invalid_account", fmt.Sprintf("%s cannot take an organic post", acc.DisplayName), nil)
			return
		}
		if platform == TikTok {
			if msg := checkTikTokChoice(in.TikTok, in.TikTokConsent); msg != "" {
				httpapi.Error(w, http.StatusBadRequest, "tiktok_options_required", msg, nil)
				return
			}
		}
		// Business Profile posts follow the plan (marketflow_gbp_posts, decision 272).
		if platform == GoogleBusiness && h.HasFeature != nil && !h.HasFeature(ctx, tid.String(), FeatureGBPPosts) {
			authclient.WriteFeatureLocked(w, FeatureGBPPosts, "/settings/billing")
			return
		}
		if !h.Store.Enabled(ctx, platform) {
			httpapi.Error(w, http.StatusConflict, "platform_disabled", fmt.Sprintf("posting to %s is not switched on yet", title(platform)), nil)
			return
		}
		// Each platform's caption carries its own short link and CTA line (owner, 2026-11-29).
		pp := post
		pp.Caption = h.Store.CaptionFor(ctx, tid, asset.VersionID, platform, post.Caption)
		posted := postedAs(platform, video, post.Media, h.Store.CanReframe, h.Store.CanFitPhoto)
		if problems := Preflight(platform, posted, pp, acc.Scopes, 0); len(problems) > 0 {
			httpapi.Error(w, http.StatusBadRequest, "preflight_failed", title(platform)+": "+strings.Join(problems, "; "), map[string]any{"platform": platform, "problems": problems})
			return
		}
		targets = append(targets, target{acc, platform, pp.Caption})
	}
	if len(targets) == 0 {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "no valid connected_account_ids", nil)
		return
	}
	if !h.captionPasses(w, r, tid, asset.VersionID, post.Caption, in.OverrideReason) {
		return
	}
	// An owner's own upload costs AI credits per platform on a plan without it (upload_charge.go),
	// charged once every account has passed its checks and before any post is written.
	platforms := make([]string, 0, len(targets))
	for _, t := range targets {
		platforms = append(platforms, t.platform)
	}
	if !h.chargeUpload(w, ctx, tid, version, asset.ID, platforms) {
		return
	}

	var plan *postingplan.Settings
	if in.BestTime {
		s := postingplan.Load(ctx, h.Store.DB, tid)
		plan = &s
	}
	out := make([]JobView, 0, len(targets))
	for _, t := range targets {
		if t.platform == YouTube {
			// The channel has this video already (any shape): that post stands, never a second.
			existing, err := OnYouTube(ctx, h.Store.DB, tid, t.acc.ID, asset.ID)
			if err != nil {
				h.fail(w, err)
				return
			}
			if existing != nil {
				out = append(out, view(existing))
				continue
			}
		}
		key := asset.ID.String() + ":" + t.acc.ID.String()
		at := when
		if plan != nil {
			// "Post at best time": the platform's next window at or after the chosen time.
			at = plan.BestTime(t.platform, when).UTC().Truncate(time.Second)
		}
		md := map[string]any{
			"ai_generated":   post.AIGenerated,
			"made_for_kids":  post.MadeForKids,
			"allow_comments": !post.DisableComments,
			"planned_at":     at.Format(time.RFC3339),
		}
		if plan != nil {
			md["best_time"] = true
		}
		if photo {
			md["media"] = MediaPhoto
		}
		if share != nil {
			// The worker reads the source's file through the share and stops the post if the
			// share has ended before it starts.
			md[metaShareID] = share.ID.String()
			md[metaSourceTenant] = owner.String()
		}
		if t.platform == YouTube && yt != nil {
			md["youtube"] = yt
		}
		if t.platform == TikTok && in.TikTok != nil {
			md["tiktok"] = in.TikTok
			md["tiktok_consent_at"] = now.Format(time.RFC3339)
		}
		c := h.Store.DB.PublishJob.Create().
			SetTenantID(tid).
			SetAssetID(asset.ID).
			SetConnectedAccountID(t.acc.ID).
			SetPlatform(t.platform).
			SetCaption(t.caption).
			SetScheduledAt(at).
			SetDedupeKey(key).
			SetMetadata(md)
		if u := userOf(r); u != nil {
			c.SetCreatedBy(*u)
		}
		row, err := c.Save(ctx)
		if ent.IsConstraintError(err) {
			row, err = h.Store.DB.PublishJob.Query().Where(publishjob.DedupeKeyEQ(key), publishjob.TenantIDEQ(tid)).Only(ctx)
		}
		if err != nil {
			h.fail(w, err)
			return
		}
		out = append(out, view(row))
	}
	// A vertical platform's 9:16 copy starts now rather than at the worker's first try.
	if !photo {
		h.prewarm(owner, asset.ID, video)
	}
	httpapi.JSON(w, http.StatusCreated, map[string]any{"data": out})
}

// captionPasses passes a caption a person wrote or changed through the compliance gate, before
// anything is charged or written; false means the refusal is already answered (409
// compliance_review with the findings, 503 compliance_unavailable).
func (h *Handler) captionPasses(w http.ResponseWriter, r *http.Request, tid, versionID uuid.UUID, caption, reason string) bool {
	if h.CheckCaption == nil {
		return true
	}
	compliance.Request(w)
	err := h.CheckCaption(r.Context(), tid, versionID, userOf(r), caption, reason)
	if err != nil && !compliance.Write(w, err) {
		h.fail(w, err)
	}
	return err == nil
}

// AccountView is one account the publish dialog can post to.
type AccountView struct {
	ID          string `json:"id"`
	Platform    string `json:"platform"`
	DisplayName string `json:"display_name"`
	Enabled     bool   `json:"enabled"`         // the platform switch is on
	NeedsReauth bool   `json:"needs_reconnect"` // a required permission is missing
	// NeedsReconnectToDelete: the account can post but was connected before MarketFlow asked to
	// delete posts; reconnecting grants it (owner 2026-11-14).
	NeedsReconnectToDelete bool `json:"needs_reconnect_to_delete"`
	// PictureURL is the account's own picture (Page picture, channel thumbnail, TikTok avatar,
	// Instagram profile picture), the same one Settings > Integrations shows.
	PictureURL string `json:"picture_url,omitempty"`
}

// accountPicture is the picture shown for a connected account: a Facebook Page's picture is
// served by the Graph API from its id, the others were saved on connect.
func accountPicture(a *ent.ConnectedAccount) string {
	if a.AccountType == "facebook_page" {
		return meta.GraphURL + "/" + url.PathEscape(a.ExternalID) + "/picture?type=square"
	}
	p, _ := a.Metadata["picture_url"].(string)
	return p
}

// Accounts handles GET /api/v1/publishing/accounts: the tenant's active accounts that take an
// organic post, with whether each platform is switched on. A tenant has a handful of accounts,
// so the list is bounded at 50 and not paginated.
// @Summary Accounts a video can be posted to
// @Tags Publishing
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /publishing/accounts [get]
func (h *Handler) Accounts(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	types := make([]string, 0, len(accountPlatforms))
	for t := range accountPlatforms {
		types = append(types, t)
	}
	rows, err := h.Store.DB.ConnectedAccount.Query().
		Where(connectedaccount.TenantIDEQ(tid), connectedaccount.StatusEQ("active"), connectedaccount.AccountTypeIn(types...)).
		Order(ent.Asc(connectedaccount.FieldAccountType), ent.Asc(connectedaccount.FieldDisplayName)).
		Limit(50).
		All(r.Context())
	if err != nil {
		h.fail(w, err)
		return
	}
	enabled := map[string]bool{}
	out := make([]AccountView, 0, len(rows))
	for _, a := range rows {
		p := PlatformForAccountType(a.AccountType)
		on, seen := enabled[p]
		if !seen {
			on = h.Store.Enabled(r.Context(), p)
			enabled[p] = on
		}
		out = append(out, AccountView{ID: a.ID.String(), Platform: p, DisplayName: a.DisplayName, Enabled: on,
			NeedsReauth: len(MissingScopes(p, a.Scopes)) > 0, NeedsReconnectToDelete: NeedsReconnectToDelete(p, a.Scopes), PictureURL: accountPicture(a)})
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"data": out})
}

// List handles GET /api/v1/publishing/jobs?from=&to=&status=&cursor=&limit=: the calendar,
// ordered by time with keyset pagination on (scheduled_at, id), served by the
// (tenant_id, scheduled_at, id) index. The window is at most 92 days.
// @Summary Publishing calendar
// @Tags Publishing
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param from query string false "RFC3339 start (default: 7 days ago)"
// @Param to query string false "RFC3339 end (default: 30 days ahead)"
// @Param status query string false "Filter by status"
// @Param cursor query string false "next_cursor of the previous page"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /publishing/jobs [get]
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	now := time.Now().UTC()
	from, to := now.AddDate(0, 0, -7), now.AddDate(0, 0, 30)
	if v := q.Get("from"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_request", "from must be RFC3339", nil)
			return
		}
		from = t
	}
	if v := q.Get("to"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_request", "to must be RFC3339", nil)
			return
		}
		to = t
	}
	if !to.After(from) || to.Sub(from) > 92*24*time.Hour {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "the window must be positive and at most 92 days", nil)
		return
	}
	if q.Has("page") {
		// The calendar table: numbered pages with a total and filters (shared pagination).
		h.listPage(w, r, tid, []predicate.PublishJob{publishjob.TenantIDEQ(tid), publishjob.ScheduledAtGTE(from), publishjob.ScheduledAtLT(to)})
		return
	}
	cp := pagination.ParseCursorParams(r)
	query := h.Store.DB.PublishJob.Query().
		Where(publishjob.TenantIDEQ(tid), publishjob.ScheduledAtGTE(from), publishjob.ScheduledAtLT(to))
	if s := q.Get("status"); s != "" {
		query = query.Where(publishjob.StatusEQ(s))
	}
	if cp.Cursor != "" {
		cid, cat, err := pagination.DecodeCursor(cp.Cursor)
		if err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_cursor", "invalid cursor", nil)
			return
		}
		query = query.Where(publishjob.Or(
			publishjob.ScheduledAtGT(cat),
			publishjob.And(publishjob.ScheduledAtEQ(cat), publishjob.IDGT(cid)),
		))
	}
	rows, err := query.Order(ent.Asc(publishjob.FieldScheduledAt), ent.Asc(publishjob.FieldID)).Limit(cp.Limit + 1).All(r.Context())
	if err != nil {
		h.fail(w, err)
		return
	}
	resp := pagination.CursorResponse[JobView]{Data: make([]JobView, 0, len(rows))}
	if len(rows) > cp.Limit {
		rows = rows[:cp.Limit]
		resp.HasMore = true
		last := rows[len(rows)-1]
		resp.NextCursor = pagination.EncodeCursor(last.ID, last.ScheduledAt)
	}
	// can_delete_on_platform needs each published post's account scopes: one query for the page.
	resp.Data = append(resp.Data, h.Store.Views(r.Context(), tid, rows)...)
	httpapi.JSON(w, http.StatusOK, resp)
}

// Cancel handles POST /api/v1/publishing/jobs/{id}/cancel. A job still waiting or uploading
// stops; one the platform already has (processing, published) cannot be taken back here. One that
// waits for the person in the TikTok app only stops waiting.
// @Summary Cancel a scheduled post
// @Tags Publishing
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Job UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /publishing/jobs/{id}/cancel [post]
func (h *Handler) Cancel(w http.ResponseWriter, r *http.Request) {
	h.transition(w, r, []string{StatusPending, StatusUploading, StatusProcessing}, func(u *ent.PublishJobUpdate) *ent.PublishJobUpdate {
		return u.Where(publishjob.Or(publishjob.StatusNEQ(StatusProcessing), inInbox())).SetStatus(StatusCancelled)
	}, "only a post that has not reached the platform can be cancelled")
	// The video may now be fully used (its other posts done): the check is safe to run whether
	// or not this cancel applied, since it reads the jobs' current state.
	if h.OnJobDone != nil {
		h.OnJobDone(r.Context(), chi.URLParam(r, "id"))
	}
}

// Retry handles POST /api/v1/publishing/jobs/{id}/retry: a failed job starts again now, from
// the beginning.
// @Summary Retry a failed post
// @Tags Publishing
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Job UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /publishing/jobs/{id}/retry [post]
func (h *Handler) Retry(w http.ResponseWriter, r *http.Request) {
	h.transition(w, r, []string{StatusFailed}, func(u *ent.PublishJobUpdate) *ent.PublishJobUpdate {
		return u.SetStatus(StatusPending).SetAttempts(0).SetError("").SetExternalID("").SetScheduledAt(time.Now().UTC()).
			Modify(func(ub *entsql.UpdateBuilder) { ub.Set(publishjob.FieldMetadata, clearUploadState) })
	}, "only a failed post can be retried")
}

// clearUploadState drops the stored upload position, so a retried job opens a new session.
var clearUploadState = entsql.Expr("(COALESCE(" + publishjob.FieldMetadata + ", '{}'::jsonb) - 'upload' - 'finished_at')")

func (h *Handler) transition(w http.ResponseWriter, r *http.Request, from []string, apply func(*ent.PublishJobUpdate) *ent.PublishJobUpdate, conflict string) {
	tid, ok := tenantOf(w, r)
	if !ok || !h.allowed(w, r, tid) {
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid id", nil)
		return
	}
	// One conditional UPDATE, so a cancel and the worker's next save cannot both win.
	n, err := apply(h.Store.DB.PublishJob.Update().
		Where(publishjob.IDEQ(id), publishjob.TenantIDEQ(tid), publishjob.StatusIn(from...))).
		Save(r.Context())
	if err != nil {
		h.fail(w, err)
		return
	}
	if n == 0 {
		exists, _ := h.Store.DB.PublishJob.Query().Where(publishjob.IDEQ(id), publishjob.TenantIDEQ(tid)).Exist(r.Context())
		if !exists {
			httpapi.Error(w, http.StatusNotFound, "not_found", "not found", nil)
			return
		}
		httpapi.Error(w, http.StatusConflict, "conflict", conflict, nil)
		return
	}
	row, err := h.Store.DB.PublishJob.Get(r.Context(), id)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, h.Store.Views(r.Context(), tid, []*ent.PublishJob{row})[0])
}

func view(row *ent.PublishJob) JobView {
	planned := row.ScheduledAt
	if v, ok := row.Metadata["planned_at"].(string); ok {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			planned = t
		}
	}
	v := JobView{
		ID: row.ID.String(), AssetID: row.AssetID.String(), AccountID: row.ConnectedAccountID.String(),
		Platform: row.Platform, Caption: row.Caption, PlannedAt: planned, Status: row.Status,
		Permalink: row.Permalink, Error: row.Error, Attempts: row.Attempts, PublishedAt: row.PublishedAt,
	}
	if s, ok := row.Metadata["deleted_at"].(string); ok {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			v.DeletedAt = &t
		}
	}
	v.DeletedBy, _ = row.Metadata["deleted_by"].(string)
	if k, ok := row.Metadata["made_for_kids"].(bool); ok && row.Platform == YouTube {
		v.MadeForKids = &k
	}
	if up, ok := row.Metadata["upload"].(map[string]any); ok && row.Status == StatusPending {
		_, v.Preparing = up["reframe_since"].(string)
	}
	v.WaitingInTikTok = WaitingInTikTok(row)
	return v
}

func tenantOf(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.Header.Get("X-Tenant-ID"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "X-Tenant-ID required", nil)
		return uuid.Nil, false
	}
	return id, true
}

// useRefused answers brandimages.CheckUse.
func (h *Handler) useRefused(w http.ResponseWriter, err error) {
	if errors.Is(err, brandimages.ErrFaceUse) {
		httpapi.Error(w, http.StatusConflict, "consent_ended", err.Error(), nil)
		return
	}
	h.fail(w, err)
}

func userOf(r *http.Request) *uuid.UUID {
	if c, ok := authclient.ClaimsFromContext(r.Context()); ok && c != nil {
		if id, err := uuid.Parse(c.Subject); err == nil {
			return &id
		}
	}
	return nil
}

func (h *Handler) fail(w http.ResponseWriter, err error) {
	switch {
	case ent.IsNotFound(err):
		httpapi.Error(w, http.StatusNotFound, "not_found", "not found", nil)
	case errors.Is(err, ErrDisabled):
		httpapi.Error(w, http.StatusConflict, "platform_disabled", err.Error(), nil)
	default:
		h.Logger.Error("publishing request failed", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "internal_error", "something went wrong", nil)
	}
}
