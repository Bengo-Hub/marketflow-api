package adsetup

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/ent/deal"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/modules/publishing"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/searchthemes"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Google's assets, fed and read back (owner, 2026-12-01, plan section M2; research in the plan's
// "M2 research", read 2026-12-01). Each step is a plan feature (adtier) and a service_config
// switch (platform row, tenant row over it):
//   - search themes towards Google's 50 per asset group, in the words buyers search (themes.go:
//     the vocabulary, the field writer per offering, Keyword Planner's volumes), checked for what
//     Google refuses, with the optimiser's own unfitting themes taken out, one change per batch
//     with Undo (adtier.AutoOptimise, ads.auto_optimise.search_themes);
//   - up to 15 videos per group: MarketFlow's approved Studio videos in every shape it has,
//     uploaded unlisted to the owner's own YouTube channel after one Approve, then linked by the
//     next run (adtier.AssetUploads, ads.auto_optimise.video_uploads);
//   - pictures Google made (asset_group_asset.source AUTOMATICALLY_CREATED) copied into Brand
//     images, tagged Made by Google, after the owner's Approve or on their own when the tenant
//     chose automatic (adtier.GoogleImages, ads.google_images.share approve | auto); Google's own
//     videos are never copied: they live on a Google-owned channel and YouTube's terms forbid
//     downloading them;
//   - an audience signal per asset group without one: a custom segment of the group's own search
//     themes and the services sold, plus the website (adtier.AutoOptimise,
//     ads.auto_optimise.audience_signals), and first of all what leads asked about and the deals won
//     on a plan with adtier.CRMSignals (ads.auto_optimise.crm_signals). Until 2026-12-28 only the
//     CRM gave signals, so a new business or a smaller plan had none (owner). Customer Match lists
//     are not used: Google allows them for targeting only after 90 days and USD 50,000 of spend.

// Change kinds of these steps.
const (
	KindSearchThemes = "google_search_themes"
	KindAudience     = "google_audience_signal"
	KindVideoUpload  = "google_video_upload"
	KindGoogleImages = "google_images_share"
)

// Service config keys.
const (
	KeyAutoThemes      = "ads.auto_optimise.search_themes"    // on (default) or off
	KeyAutoVideoUpload = "ads.auto_optimise.video_uploads"    // on (default) or off
	KeyAutoAudience    = "ads.auto_optimise.audience_signals" // on (default) or off
	KeyAutoCRMSignals  = "ads.auto_optimise.crm_signals"      // on (default) or off
	KeyImagesShare     = "ads.google_images.share"            // approve (default) or auto
)

// Share modes for Google-made images.
const (
	ShareApprove = "approve"
	ShareAuto    = "auto"
)

// metaGoogleImages is the account metadata key listing the Google image assets already offered or
// copied (asset id to state), so a picture is offered once.
const metaGoogleImages = "google_images_seen"

// maxVideos is Google's limit of videos per asset group; a plan without uploads aims for one.
const maxVideos = 15

// GoogleImageStore keeps Google-made pictures in Brand images (brandimages.Service).
type GoogleImageStore interface {
	AddFromGoogle(ctx context.Context, tenantID uuid.UUID, data []byte, g brandimages.GoogleOrigin) (brandimages.View, error)
	DeleteGoogle(ctx context.Context, tenantID uuid.UUID, ids []string) error
}

// has reports a plan feature of the account's tenant.
func (o *AutoOptimiser) has(ctx context.Context, a *ent.ConnectedAccount, feature string) bool {
	return o.H.Gate.Has(ctx, a.TenantID, feature)
}

// ShareMode is the tenant's choice for Google-made images (approve unless set to auto).
func ShareMode(ctx context.Context, db *ent.Client, tid uuid.UUID) string {
	if strings.EqualFold(svcconfig.Value(ctx, db, tid, KeyImagesShare), ShareAuto) {
		return ShareAuto
	}
	return ShareApprove
}

// --- search themes ---

// themeSafe is searchthemes.Safe (also used for the CRM signal's words).
func themeSafe(t string) bool { return searchthemes.Safe(t) }

// --- videos ---

// videoShape is landscape, square or vertical by the picture's sides.
func videoShape(w, h int) string {
	switch {
	case w <= 0 || h <= 0:
		return ""
	case w*10 >= h*12:
		return "landscape"
	case h*10 >= w*12:
		return "vertical"
	}
	return "square"
}

// uploadCandidate is an approved Studio video not on YouTube yet.
type uploadCandidate struct {
	AssetID uuid.UUID
	Shape   string
	Seconds int
	Name    string
}

// uploadCandidates are the tenant's approved Studio videos of 10 seconds or more that were never
// sent to YouTube, newest first, taken in turn by shape so a batch covers landscape, square and
// vertical before a second of any shape.
func (o *AutoOptimiser) uploadCandidates(ctx context.Context, tid uuid.UUID, n int) ([]uploadCandidate, error) {
	rows, err := o.H.DB.CreativeAsset.Query().
		Where(creativeasset.TenantIDEQ(tid), creativeasset.PurgedAtIsNil(), creativeasset.KindIn("video", "rendition"),
			creativeasset.DurationMsGTE(10_000), creativeasset.HasVersionWith(creativeversion.StatusEQ("approved"))).
		WithVersion().Order(ent.Desc(creativeasset.FieldCreatedAt)).Limit(200).All(ctx)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	// One video once: a version already on YouTube in any shape is skipped (the fill step links
	// every published YouTube video already), and one file per version goes in a batch.
	onYouTube, err := publishing.VersionsOnYouTube(ctx, o.H.DB, tid)
	if err != nil {
		return nil, err
	}
	byShape := map[string][]uploadCandidate{}
	var order []string
	picked := map[uuid.UUID]bool{}
	for _, r := range rows {
		if onYouTube[r.VersionID] || picked[r.VersionID] {
			continue
		}
		picked[r.VersionID] = true
		s := videoShape(r.Width, r.Height)
		if s == "" {
			continue
		}
		name := "video"
		if r.Edges.Version != nil {
			if h, _ := r.Edges.Version.Copy["headline"].(string); strings.TrimSpace(h) != "" {
				name = strings.TrimSpace(h)
			}
		}
		if _, ok := byShape[s]; !ok {
			order = append(order, s)
		}
		byShape[s] = append(byShape[s], uploadCandidate{AssetID: r.ID, Shape: s, Seconds: r.DurationMs / 1000, Name: clip(name, 60)})
	}
	sort.SliceStable(order, func(i, j int) bool { return shapeRank(order[i]) < shapeRank(order[j]) })
	var out []uploadCandidate
	for len(out) < n {
		took := false
		for _, s := range order {
			if len(byShape[s]) > 0 && len(out) < n {
				out, byShape[s], took = append(out, byShape[s][0]), byShape[s][1:], true
			}
		}
		if !took {
			break
		}
	}
	return out, nil
}

// shapeRank puts landscape first: Google asks for horizontal videos most.
func shapeRank(s string) int { return map[string]int{"landscape": 0, "square": 1, "vertical": 2}[s] }

// fingerprint is a short stable id of a list of ids.
func fingerprint(ids []string) string {
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	h := fnv.New64a()
	_, _ = io.WriteString(h, strings.Join(sorted, ","))
	return strconv.FormatUint(h.Sum64(), 36)
}

// pendingOfKind reports an open approval of a kind on the account.
func (o *AutoOptimiser) pendingOfKind(ctx context.Context, a *ent.ConnectedAccount, kind string) bool {
	n, err := o.H.DB.AuditLog.Query().Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID),
		payloadIs("kind", kind), payloadIs("status", ChangePending)).Count(ctx)
	return err != nil || n > 0
}

// youTubeChannel is the tenant's connected YouTube channel, nil without one.
func (o *AutoOptimiser) youTubeChannel(ctx context.Context, tid uuid.UUID) *ent.ConnectedAccount {
	yt, err := o.H.DB.ConnectedAccount.Query().Where(connectedaccount.TenantIDEQ(tid), connectedaccount.AccountTypeEQ("youtube_channel"),
		connectedaccount.StatusEQ("active")).First(ctx)
	if err != nil {
		return nil
	}
	return yt
}

// offerUploads lists approved Studio videos for one Approve: they go to the owner's YouTube channel
// unlisted, so the next run can add them to the asset groups that have room.
func (o *AutoOptimiser) offerUploads(ctx context.Context, a *ent.ConnectedAccount, groups []google.AssetGroup) error {
	room := 0
	var camp google.AssetGroup
	for _, g := range groups {
		if r := maxVideos - g.Count["YOUTUBE_VIDEO"]; r > room {
			room, camp = r, g
		}
	}
	if room <= 0 || o.pendingOfKind(ctx, a, KindVideoUpload) {
		return nil
	}
	yt := o.youTubeChannel(ctx, a.TenantID)
	if yt == nil {
		return nil // the setup checklist already asks to connect the channel
	}
	// Videos already uploaded and waiting to be linked count against the room.
	waiting, _ := o.H.DB.PublishJob.Query().Where(publishjob.TenantIDEQ(a.TenantID), publishjob.PlatformEQ("youtube"),
		publishjob.StatusIn("pending", "uploading", "processing"), func(s *entsql.Selector) {
			s.Where(sqljson.ValueEQ(publishjob.FieldMetadata, "google_ads", sqljson.Path("purpose")))
		}).Count(ctx)
	room -= waiting
	if room <= 0 {
		return nil
	}
	cands, err := o.uploadCandidates(ctx, a.TenantID, room)
	if err != nil || len(cands) == 0 {
		return err
	}
	ids := make([]string, 0, len(cands))
	var points []string
	var media []Media
	for _, c := range cands {
		ids = append(ids, c.AssetID.String())
		points = append(points, fmt.Sprintf("%s (%s, %d s)", c.Name, c.Shape, c.Seconds))
		media = append(media, Media{Label: c.Shape + ", " + strconv.Itoa(c.Seconds) + " s"})
	}
	n := len(cands)
	label := fmt.Sprintf("Upload %d videos to my YouTube channel (unlisted)", n)
	if n == 1 {
		label = "Upload 1 video to my YouTube channel (unlisted)"
	}
	o.log(ctx, a, Change{CampaignID: camp.CampaignID, CampaignName: camp.CampaignName, Kind: KindVideoUpload,
		Key: KindVideoUpload + ":" + fingerprint(ids), Status: ChangePending, ApproveLabel: label, Media: media,
		Title:  fmt.Sprintf("%d of your approved videos can go to Google: the ad group holds %d of %d videos", n, maxVideos-room-waiting, maxVideos),
		Points: append(points, "They go to your YouTube channel as unlisted videos (only people with the link see them), then MarketFlow adds them to your asset groups."),
		Undo:   map[string]any{"asset_ids": ids, "youtube_account": yt.ID.String()}})
	return nil
}

// approveUploads queues the unlisted uploads of an approved batch on the owner's YouTube channel.
func (o *AutoOptimiser) approveUploads(ctx context.Context, a *ent.ConnectedAccount, c Change) (Change, error) {
	ytID, err := uuid.Parse(fmt.Sprint(c.Undo["youtube_account"]))
	if err != nil {
		return c, errNotNow
	}
	yt, err := o.H.DB.ConnectedAccount.Query().Where(connectedaccount.IDEQ(ytID), connectedaccount.TenantIDEQ(a.TenantID),
		connectedaccount.StatusEQ("active")).Only(ctx)
	if err != nil {
		return c, errors.New("connect your YouTube channel again in Settings, Integrations")
	}
	now := o.now().UTC()
	queued := 0
	for _, s := range strsOf(c.Undo["asset_ids"]) {
		id, err := uuid.Parse(s)
		if err != nil {
			continue
		}
		asset, err := o.H.DB.CreativeAsset.Query().Where(creativeasset.IDEQ(id), creativeasset.TenantIDEQ(a.TenantID), creativeasset.PurgedAtIsNil()).
			WithVersion().Only(ctx)
		if err != nil {
			continue
		}
		caption := ""
		if v := asset.Edges.Version; v != nil {
			h, _ := v.Copy["headline"].(string)
			sub, _ := v.Copy["subline"].(string)
			caption = strings.TrimSpace(h + "\n" + sub)
		}
		if caption == "" {
			caption = "Video"
		}
		// Approved earlier, then posted from the Studio meanwhile: the channel has it already.
		if on, err := publishing.OnYouTube(ctx, o.H.DB, a.TenantID, yt.ID, asset.ID); err != nil {
			return c, err
		} else if on != nil {
			continue
		}
		_, err = o.H.DB.PublishJob.Create().SetTenantID(a.TenantID).SetAssetID(asset.ID).SetConnectedAccountID(yt.ID).
			SetPlatform("youtube").SetCaption(caption).SetScheduledAt(now).
			SetDedupeKey("gads:" + asset.ID.String() + ":" + yt.ID.String()).
			SetMetadata(map[string]any{"ai_generated": true, "made_for_kids": false, "allow_comments": true,
				"planned_at": now.Format(time.RFC3339), "purpose": "google_ads",
				"youtube": map[string]any{"privacy": "unlisted", "keep_shape": true}}).Save(ctx)
		if err != nil && !ent.IsConstraintError(err) {
			return c, err
		}
		queued++
	}
	if queued == 0 {
		return c, errors.New("none of these videos can be uploaded any more")
	}
	c.Status = ChangeApproved
	c.Points = append(c.Points, fmt.Sprintf("%d uploads started on %s UTC; MarketFlow adds them to the asset groups once YouTube has them", queued, now.Format("2 Jan 2006 15:04")))
	return c, nil
}

// --- Google-made images ---

// seenImages is the account's record of Google image assets already handled.
func seenImages(a *ent.ConnectedAccount) map[string]string {
	out := map[string]string{}
	if m, ok := a.Metadata[metaGoogleImages].(map[string]any); ok {
		for k, v := range m {
			out[k] = fmt.Sprint(v)
		}
	}
	return out
}

func (o *AutoOptimiser) markImages(ctx context.Context, a *ent.ConnectedAccount, ids []string, state string) {
	seen := seenImages(a)
	for _, id := range ids {
		seen[id] = state
	}
	m := map[string]any{}
	for k, v := range seen {
		m[k] = v
	}
	if a.Metadata == nil {
		a.Metadata = map[string]any{}
	}
	a.Metadata[metaGoogleImages] = m
	if err := googleads.PatchMetadata(ctx, o.H.DB, a.ID, map[string]any{metaGoogleImages: m}); err != nil {
		o.Logger.Debug("google images: state not kept", zap.Error(err))
	}
}

// maxImageBatch bounds the pictures offered or copied in one run.
const maxImageBatch = 20

// shareImages offers the pictures Google made for one Approve, or copies them now in automatic mode.
func (o *AutoOptimiser) shareImages(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount) error {
	if o.H.Images == nil || o.pendingOfKind(ctx, a, KindGoogleImages) {
		return nil
	}
	rows, err := ads.GeneratedImages(ctx, a.ExternalID)
	if err != nil {
		return err
	}
	seen := seenImages(a)
	var fresh []google.AssetRow
	took := map[string]bool{}
	for _, r := range rows {
		if seen[r.ID] != "" || took[r.ID] || len(fresh) >= maxImageBatch {
			continue
		}
		took[r.ID] = true
		fresh = append(fresh, r)
	}
	if len(fresh) == 0 {
		return nil
	}
	ids := make([]string, 0, len(fresh))
	list := make([]map[string]any, 0, len(fresh))
	media := make([]Media, 0, len(fresh))
	for _, r := range fresh {
		ids = append(ids, r.ID)
		list = append(list, map[string]any{"id": r.ID, "url": r.ImageURL, "campaign_id": r.CampaignID, "campaign_name": r.CampaignName})
		media = append(media, Media{URL: r.ImageURL, Label: r.CampaignName})
	}
	n := len(fresh)
	c := Change{CampaignID: fresh[0].CampaignID, CampaignName: fresh[0].CampaignName, Kind: KindGoogleImages,
		Key: KindGoogleImages + ":" + fingerprint(ids), Media: media,
		Title:  fmt.Sprintf("Google made %d pictures for your campaigns", n),
		Points: []string{"Copied into Settings, Marketing context, Brand images, tagged Made by Google with the campaign they came from."},
		Undo:   map[string]any{"assets": list}}
	if ShareMode(ctx, o.H.DB, a.TenantID) == ShareAuto {
		c = o.copyImages(ctx, a, c)
		o.log(ctx, a, c)
		return nil
	}
	c.Status, c.ApproveLabel = ChangePending, fmt.Sprintf("Add %d Google-made pictures to Brand images", n)
	if n == 1 {
		c.ApproveLabel = "Add 1 Google-made picture to Brand images"
	}
	o.markImages(ctx, a, ids, "offered")
	o.log(ctx, a, c)
	return nil
}

// imageCap bounds one Google picture download.
const imageCap = 5 << 20

// copyImages downloads the change's pictures and keeps them in Brand images; the change becomes
// applied with Undo (the brand images made), or failed with the reason (a plan limit included).
func (o *AutoOptimiser) copyImages(ctx context.Context, a *ent.ConnectedAccount, c Change) Change {
	list, _ := c.Undo["assets"].([]any)
	if list == nil {
		if l, ok := c.Undo["assets"].([]map[string]any); ok {
			for _, x := range l {
				list = append(list, x)
			}
		}
	}
	var made, assetIDs []string
	dup := 0
	var lastErr error
	for _, x := range list {
		m, _ := x.(map[string]any)
		id, u := fmt.Sprint(m["id"]), fmt.Sprint(m["url"])
		assetIDs = append(assetIDs, id)
		data, err := o.download(ctx, u)
		if err != nil {
			lastErr = err
			continue
		}
		v, err := o.H.Images.AddFromGoogle(ctx, a.TenantID, data, brandimages.GoogleOrigin{CampaignID: fmt.Sprint(m["campaign_id"]),
			CampaignName: fmt.Sprint(m["campaign_name"]), AssetID: id})
		if errors.Is(err, brandimages.ErrDuplicate) {
			dup++ // already in Brand images: never copied twice, and never undone with this change
			continue
		}
		if err != nil {
			lastErr = err
			if !errors.Is(err, brandimages.ErrTooSmall) {
				break // a full library or plan limit stops the batch
			}
			continue
		}
		made = append(made, v.ID)
	}
	o.markImages(ctx, a, assetIDs, "copied")
	keep := c.Undo["assets"]
	if len(made) == 0 && dup > 0 && lastErr == nil {
		c.Status, c.Undo = ChangeResolved, map[string]any{"assets": keep}
		c.Title = "Google's pictures are already in Brand images"
		c.Points = []string{fmt.Sprintf("%d were the same as pictures you already have, so nothing was copied.", dup)}
		return c
	}
	if len(made) == 0 {
		c.Status, c.Error = ChangeFailed, "no picture was copied"
		if lastErr != nil {
			c.Error = safeErr(lastErr)
		}
		c.Undo = map[string]any{"assets": keep}
		return c
	}
	c.Status, c.Undo = ChangeApplied, map[string]any{"brand_images": made, "assets": keep}
	c.Title = fmt.Sprintf("Added %d Google-made pictures to Brand images", len(made))
	if dup > 0 {
		c.Points = append(c.Points, fmt.Sprintf("%d were already in Brand images and were not copied again.", dup))
	}
	if lastErr != nil {
		c.Points = append(c.Points, fmt.Sprintf("%d were not copied: %s", len(list)-len(made)-dup, safeErr(lastErr)))
	}
	return c
}

// download reads one Google picture over the public-only client.
func (o *AutoOptimiser) download(ctx context.Context, u string) ([]byte, error) {
	if !strings.HasPrefix(u, "https://") {
		return nil, errors.New("not an https picture")
	}
	hc := o.H.Fetch
	if hc == nil {
		hc = o.HTTP
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("google picture answered %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, imageCap+1))
	if err != nil {
		return nil, err
	}
	if len(b) > imageCap {
		return nil, errors.New("the picture is larger than 5 MB")
	}
	return b, nil
}

// --- audience signal ---

// signalWord is a text as a member of a custom segment: lower case, one line; "" when it cannot be.
func signalWord(s string) string {
	s = strings.ToLower(strings.Join(strings.Fields(strings.ReplaceAll(s, "_", " ")), " "))
	if s == "other" || len([]rune(s)) > 80 {
		return ""
	}
	return s
}

// crmKeywords are what the business's leads asked about in the last year and the deals it won, most
// asked first.
func (o *AutoOptimiser) crmKeywords(ctx context.Context, tid uuid.UUID) []string {
	since := o.now().AddDate(-1, 0, 0)
	counts := map[string]int{}
	var order []string
	bump := func(s string, w int) {
		if s = signalWord(s); s == "" {
			return
		}
		if _, ok := counts[s]; !ok {
			order = append(order, s)
		}
		counts[s] += w
	}
	if interests, err := o.H.DB.Lead.Query().Where(lead.TenantIDEQ(tid), lead.CreatedAtGTE(since), lead.InterestNotNil(), lead.InterestNEQ("")).
		Limit(2000).Select(lead.FieldInterest).Strings(ctx); err == nil {
		for _, s := range interests {
			bump(s, 1)
		}
	}
	if won, err := o.H.DB.Deal.Query().Where(deal.TenantIDEQ(tid), deal.StatusEQ("won")).Limit(200).Select(deal.FieldTitle).Strings(ctx); err == nil {
		for _, s := range won {
			bump(s, 2)
		}
	}
	sort.SliceStable(order, func(i, j int) bool { return counts[order[i]] > counts[order[j]] })
	return order
}

// signalWords are the words of one group's custom segment: the CRM's first, then the group's own
// search themes, then the services; each once, only what Google takes, at most 20.
func signalWords(crm, themes, services []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, list := range [][]string{crm, themes, services} {
		for _, s := range list {
			if s = signalWord(s); s == "" || seen[s] || !themeSafe(s) || len(out) == 20 {
				continue
			}
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// audienceSignals adds an audience signal to each running asset group without one. withCRM puts
// what the business's own customers asked about first.
func (o *AutoOptimiser) audienceSignals(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, groups []google.AssetGroup, p Profile, withCRM bool) error {
	signals, err := ads.Signals(ctx, a.ExternalID, "")
	if err != nil {
		return err
	}
	withAudience, themes := map[string]bool{}, map[string][]string{}
	for _, s := range signals {
		if s.Audience != "" {
			withAudience[s.GroupID] = true
		}
		if s.Theme != "" {
			themes[s.GroupID] = append(themes[s.GroupID], s.Theme)
		}
	}
	var crm []string
	read := false
	for _, g := range groups {
		key := KindAudience + ":" + g.ID
		if withAudience[g.ID] || o.settled(ctx, a, key) {
			continue
		}
		if withCRM && !read {
			crm, read = o.crmKeywords(ctx, a.TenantID), true
		}
		words := signalWords(crm, themes[g.ID], p.Services)
		if len(words) < 3 {
			continue // too little known yet to describe who buys
		}
		s := google.AudienceSignal{Name: clip("MarketFlow audience signal "+g.ID+" "+o.now().UTC().Format("2006-01-02"), 100), Keywords: words}
		if p.Website != "" {
			s.URLs = []string{p.Website}
		}
		title, about := "Added an audience signal to the ad group \"%s\"", "People who search for or browse what this ad group offers:"
		if len(crm) > 0 {
			title, about = "Added an audience signal from your CRM to the ad group \"%s\"", "People who search for or browse what your customers asked about:"
		}
		c := Change{CampaignID: g.CampaignID, CampaignName: g.CampaignName, AssetGroupID: g.ID, Kind: KindAudience, Key: key,
			Title:  fmt.Sprintf(title, g.Name),
			Points: append([]string{about}, words...)}
		sig, err := ads.AddAudienceSignal(ctx, a.ExternalID, g.ID, s)
		if err != nil {
			c.Status, c.Error = ChangeFailed, safeErr(err)
		} else {
			c.Status, c.Undo = ChangeApplied, map[string]any{"signals": []string{sig}}
		}
		o.log(ctx, a, c)
	}
	return nil
}

// --- the run ---

// runAssets is the M2 steps of one account's run, each behind its plan feature and switch.
func (o *AutoOptimiser) runAssets(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, groups []google.AssetGroup, p Profile) []error {
	db := o.H.DB
	var errs []error
	if len(groups) > 0 && on(ctx, db, a.TenantID, KeyAutoThemes) {
		if err := o.searchThemes(ctx, ads, a, groups, p); err != nil {
			errs = append(errs, err)
		}
	}
	if len(groups) > 0 && o.has(ctx, a, adtier.AssetUploads) && on(ctx, db, a.TenantID, KeyAutoVideoUpload) {
		if err := o.offerUploads(ctx, a, groups); err != nil {
			errs = append(errs, err)
		}
	}
	if o.has(ctx, a, adtier.GoogleImages) {
		if err := o.shareImages(ctx, ads, a); err != nil {
			errs = append(errs, err)
		}
	}
	// After the search themes, so a group's new themes feed its signal in the same run.
	if len(groups) > 0 && on(ctx, db, a.TenantID, KeyAutoAudience) {
		withCRM := o.has(ctx, a, adtier.CRMSignals) && on(ctx, db, a.TenantID, KeyAutoCRMSignals)
		if err := o.audienceSignals(ctx, ads, a, groups, p, withCRM); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// handles reports a change kind whose Approve, Dismiss or Undo the optimiser runs itself.
func handles(kind string) bool { return kind == KindVideoUpload || kind == KindGoogleImages }

// Act runs approve, dismiss or undo on a video upload or Google images change.
func (o *AutoOptimiser) Act(ctx context.Context, a *ent.ConnectedAccount, c Change, action string) (Change, error) {
	switch {
	case action == "dismiss" && (c.Status == ChangePending || c.Status == ChangeFailed):
		c.Status = ChangeDismissed
	case action == "approve" && c.Status == ChangePending && c.Kind == KindVideoUpload:
		if !o.has(ctx, a, adtier.AssetUploads) {
			return c, errPlan(adtier.AssetUploads)
		}
		return o.approveUploads(ctx, a, c)
	case action == "approve" && (c.Status == ChangePending || c.Status == ChangeFailed) && c.Kind == KindGoogleImages:
		if !o.has(ctx, a, adtier.GoogleImages) {
			return c, errPlan(adtier.GoogleImages)
		}
		if o.H.Images == nil {
			return c, errNotNow
		}
		out := o.copyImages(ctx, a, c)
		if out.Status == ChangeFailed {
			return c, errors.New(out.Error)
		}
		c = out
	case action == "undo" && c.Status == ChangeApplied && c.Kind == KindGoogleImages:
		if o.H.Images == nil {
			return c, errNotNow
		}
		if err := o.H.Images.DeleteGoogle(ctx, a.TenantID, strsOf(c.Undo["brand_images"])); err != nil {
			return c, err
		}
		c.Status = ChangeUndone
	default:
		return c, errNotNow
	}
	c.Points = append(c.Points, action+" on "+o.now().UTC().Format("2 Jan 2006 15:04")+" UTC")
	return c, nil
}

// PlanError is an action the tenant's plan does not include (402 plan_required).
type PlanError struct{ Lock adtier.Lock }

func (e *PlanError) Error() string {
	return e.Lock.Label + " comes with the " + e.Lock.Plan + " plan"
}

func errPlan(feature string) error { return &PlanError{Lock: adtier.LockOf(feature)} }
