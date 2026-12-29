package adsetup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/modules/publishing"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/googlevideos"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Videos sent straight to Google Ads (owner, 2026-12-28: videos and sitelinks are always filled to
// Google's advice). Before, approved Studio videos waited for an Approve and then went to the
// business's own YouTube channel, so a business without a channel or without the time to approve kept
// an asset group with no video. Now:
//   - the daily run queues the approved videos that fit a running asset group with room (adVideos);
//   - the hourly step sends the files to Google one after the other, asks until Google has prepared
//     each and puts it in the asset groups (followVideos). It is apart from the daily run because a
//     file takes longer than that run may.
//
// Each video has one record with Undo: out of the asset groups and out of Google's library. Google
// keeps the files as unlisted videos on a channel it manages for the ads account; nothing appears on
// the business's own channel.

// KindAdVideo is the change kind of a video sent to Google Ads.
const KindAdVideo = "google_ad_video"

// KeyVideosPerRun is the service config key for how many videos one daily run queues (1 to 15).
const KeyVideosPerRun = "ads.auto_optimise.video_uploads_per_run"

const (
	defaultVideosPerRun = 3
	// videoSendTime bounds one file, videoSizeMax its size; videoSendsPerTick bounds one hour.
	videoSendTime     = 4 * time.Minute
	videoSizeMax      = 512 << 20
	videoSendsPerTick = 6
	// videoMaxSends is how often one file is sent before MarketFlow gives up on it, videoGiveUp how
	// long it waits for Google.
	videoMaxSends = 3
	videoGiveUp   = 72 * time.Hour
	// videoRefusals in a week stop new videos: the account itself is refused then, not one file.
	videoRefusals = 2
)

// adVideo is how far one video has come. It is kept as the Undo of its record, which is also what
// Undo needs.
type adVideo struct {
	AssetID string `json:"asset_id"`
	Name    string `json:"name"`
	// Panel is the format of the copy to make first (auto_video_shapes.go), "" once AssetID is the
	// file to send. Offer and Photo are what the copy's panel names and shows.
	Panel string `json:"panel,omitempty"`
	Offer string `json:"offer,omitempty"`
	Photo string `json:"photo,omitempty"`
	// Topics are the video's title and the offerings its words name, to match it with an asset group.
	Topics  []string  `json:"topics,omitempty"`
	Upload  string    `json:"upload,omitempty"`   // Google's name for the file
	VideoID string    `json:"video_id,omitempty"` // the YouTube id once Google has prepared it
	Groups  []string  `json:"groups,omitempty"`   // asset groups it was offered to, each once
	Links   []string  `json:"links,omitempty"`    // where it is in use
	Sends   int       `json:"sends,omitempty"`
	Steps   int       `json:"steps,omitempty"`
	Since   time.Time `json:"since"`
	NextAt  time.Time `json:"next_at"`
}

// suits reports an asset group that advertises what the video is about. The video's opening line is
// not asked: a hook such as "Still doing this by hand?" says nothing about what is sold.
func (v adVideo) suits(t *ent.Tenant, g google.AssetGroup) bool {
	about := groupSubject(g, nil)
	return slices.ContainsFunc(v.Topics, func(s string) bool { return fits(t, s, about) })
}

// undo is the record's Undo.
func (v adVideo) undo() map[string]any {
	b, _ := json.Marshal(v)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}

// adVideoOf reads the video of a record.
func adVideoOf(c Change) (adVideo, bool) {
	var v adVideo
	b, err := json.Marshal(c.Undo)
	return v, err == nil && json.Unmarshal(b, &v) == nil && v.AssetID != ""
}

// videoWait is the time to the next look: 1, 1, 2, 4, 8 and then 12 hours. A few minutes less, so an
// hourly tick that comes a little early still counts.
func videoWait(steps int) time.Duration {
	h := 12
	if steps < 6 {
		h = 1 << max(steps-2, 0)
	}
	return time.Duration(h)*time.Hour - 5*time.Minute
}

// adVideoKey is one record per video and shape: a video rendered again is not sent twice.
func adVideoKey(version uuid.UUID, shape string) string {
	return KindAdVideo + ":" + version.String() + ":" + shape
}

// shapeWords is a shape as the owner reads it.
var shapeWords = map[string]string{"landscape": "Wide", "square": "Square", "vertical": "Tall"}

// videoRoom is how many more videos an asset group takes. A group of the Google video test gets none
// of ours: that is what it tests.
func (o *AutoOptimiser) videoRoom(ctx context.Context, a *ent.ConnectedAccount, g google.AssetGroup) int {
	if videoTestGroup(g.Name) {
		return 0
	}
	limit, _ := googlevideos.Limit(ctx, o.H.DB, a.TenantID, a.Metadata, g.CampaignID, true)
	return limit - g.Count["YOUTUBE_VIDEO"]
}

// adVideos is the daily step: it puts videos Google already has in asset groups that came later, and
// queues approved videos for the groups with room.
func (o *AutoOptimiser) adVideos(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, t *ent.Tenant, groups []google.AssetGroup, p Profile) error {
	o.closeVideoOffers(ctx, a)
	rows, err := o.H.DB.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID), payloadIs("kind", KindAdVideo)).
		Order(ent.Desc(auditlog.FieldOccurredAt)).Limit(500).All(ctx)
	if err != nil {
		return err
	}
	known := map[string]string{} // status by key
	var have []shapedVideo       // the videos Google has or gets
	waiting, refused := 0, 0
	for _, r := range rows {
		c := changeOf(r)
		if _, ok := known[c.Key]; ok {
			continue
		}
		known[c.Key] = c.Status
		v, ok := adVideoOf(c)
		if ok && (c.Status == ChangeApproved || c.Status == ChangeApplied) {
			have = append(have, shapedVideo{adVideo: v, shape: c.Key[strings.LastIndex(c.Key, ":")+1:]})
		}
		switch {
		case c.Status == ChangeApproved:
			waiting++
		case c.Status == ChangeFailed && o.now().Sub(c.when()) < 7*24*time.Hour:
			refused++
		case c.Status == ChangeApplied && ok && v.VideoID != "":
			names, err := o.placeVideo(ctx, ads, a, t, groups, &v)
			if err != nil {
				o.Logger.Warn("auto-optimiser: video not added to a new asset group", zap.String("account", a.ID.String()), zap.Error(err))
			}
			if len(names) > 0 {
				c.Points = append(c.Points, "Also added to "+quotedList(names)+" on "+o.now().UTC().Format("2 Jan 2006"))
			}
			if len(names) > 0 || err != nil {
				o.keepVideo(ctx, r, c, v)
			}
		}
	}
	room := 0
	var open []google.AssetGroup
	for _, g := range groups {
		if n := o.videoRoom(ctx, a, g); n > 0 {
			open, room = append(open, g), max(room, n)
		}
	}
	perRun := defaultVideosPerRun
	if n, err := strconv.Atoi(strings.TrimSpace(svcconfig.Value(ctx, o.H.DB, a.TenantID, KeyVideosPerRun))); err == nil && n >= 1 && n <= googlevideos.GoogleMax {
		perRun = n
	}
	n := min(room-waiting, perRun)
	if n <= 0 || (refused >= videoRefusals && !ownerRetry(ctx)) {
		return nil
	}
	return o.queueVideos(ctx, a, t, open, p, known, have, n)
}

// queueVideos logs up to n approved Studio videos of 10 seconds or more (Google's shortest) as on
// their way: newest first, taken in turn by shape so wide, square and tall come before a second of
// any shape. A video already on the business's YouTube channel is left out: fillGroup links it from
// there. A shape the business has no video in is made from one it has (auto_video_shapes.go).
func (o *AutoOptimiser) queueVideos(ctx context.Context, a *ent.ConnectedAccount, t *ent.Tenant, open []google.AssetGroup, p Profile, known map[string]string, have []shapedVideo, n int) error {
	db := o.H.DB
	// The copies made for posts (kind "rendition") are left out: their sides are filled with a blurred
	// picture.
	rows, err := db.CreativeAsset.Query().
		Where(creativeasset.TenantIDEQ(a.TenantID), creativeasset.PurgedAtIsNil(), creativeasset.KindEQ("video"),
			creativeasset.DurationMsGTE(10_000), creativeasset.HasVersionWith(creativeversion.StatusEQ("approved"))).
		WithVersion(func(q *ent.CreativeVersionQuery) { q.WithBrief() }).
		Order(ent.Desc(creativeasset.FieldCreatedAt)).Limit(200).All(ctx)
	if err != nil || len(rows) == 0 {
		return err
	}
	onYouTube, err := publishing.VersionsOnYouTube(ctx, db, a.TenantID)
	if err != nil {
		return err
	}
	byShape := map[string][]videoPick{}
	var bases []shapedVideo
	seen := map[string]bool{}
	now := o.now().UTC()
	for _, r := range rows {
		shape, ver := videoShape(r.Width, r.Height), r.Edges.Version
		key := adVideoKey(r.VersionID, shape)
		if shape == "" || ver == nil || seen[key] {
			continue
		}
		seen[key] = true
		head, _ := ver.Copy["headline"].(string)
		sub, _ := ver.Copy["subline"].(string)
		title := ""
		if ver.Edges.Brief != nil {
			title = ver.Edges.Brief.Title
		}
		v := adVideo{AssetID: r.ID.String(), Name: clip(firstNonEmptyS(strings.TrimSpace(head), strings.TrimSpace(title), "Video"), 80), Since: now, NextAt: now}
		v.Topics = []string{clip(firstNonEmptyS(title, v.Name), 200)}
		named := namedOffers(t.Name, p.Offers, []string{title, head, sub})
		for _, f := range named {
			v.Topics = append(v.Topics, f.Name)
		}
		// Only for a group that advertises the same thing.
		camp, ok := v.campaignFor(t, open)
		if !ok {
			continue
		}
		base := shapedVideo{adVideo: v, shape: shape, version: r.VersionID, width: r.Width, height: r.Height, seconds: r.DurationMs / 1000}
		if len(named) == 1 { // a video about several offerings names none of them on its panel
			base.Offer, base.Photo = named[0].Name, named[0].ImageURL
		}
		bases = append(bases, base)
		if onYouTube[r.VersionID] {
			have = append(have, base)
			continue
		}
		// A record that ended stays as it ended; a refused one goes again when the owner asks.
		if st, ok := known[key]; ok && (st != ChangeFailed || !ownerRetry(ctx)) {
			continue
		}
		have = append(have, base)
		byShape[shape] = append(byShape[shape], videoPick{key: key, version: r.VersionID,
			c: videoRecord(key, camp, v, fmt.Sprintf("%s video, %d seconds long", shapeWords[shape], r.DurationMs/1000))})
	}
	if o.PanelCopy != nil && on(ctx, db, a.TenantID, KeyAutoVideoShapes) {
		for shape, picks := range missingShapes(t, open, have, bases, known) {
			byShape[shape] = append(byShape[shape], picks...)
		}
	}
	for took := true; took && n > 0; {
		took = false
		for _, vs := range videoShapes {
			s := vs.shape
			if len(byShape[s]) == 0 || n == 0 {
				continue
			}
			next := byShape[s][0]
			byShape[s], took = byShape[s][1:], true
			if brandimages.CheckUse(ctx, db, a.TenantID, next.version) != nil {
				continue // a person in it who has not agreed, or no longer
			}
			o.log(ctx, a, next.c)
			n--
		}
	}
	return nil
}

// closeVideoOffers closes the approvals of the way before: MarketFlow sends the videos itself now.
func (o *AutoOptimiser) closeVideoOffers(ctx context.Context, a *ent.ConnectedAccount) {
	rows, err := o.H.DB.AuditLog.Query().Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID),
		payloadIs("kind", KindVideoUpload), payloadIs("status", ChangePending)).Limit(20).All(ctx)
	if err != nil {
		return
	}
	for _, r := range rows {
		o.settle(ctx, r, changeOf(r), ChangeResolved, "Not needed any more: MarketFlow now sends your approved videos to Google Ads by itself.")
	}
}

// followVideos is the hourly step over every account: it sends queued files and follows up on those
// Google is preparing.
func (o *AutoOptimiser) followVideos(ctx context.Context) {
	db := o.H.DB
	if !on(ctx, db, uuid.Nil, KeyAutoOptimise) {
		return
	}
	rows, err := db.AuditLog.Query().Where(auditlog.ScopeEQ("tenant"), auditlog.EventEQ(EventOptimise),
		payloadIs("kind", KindAdVideo), payloadIs("status", ChangeApproved)).Order(ent.Asc(auditlog.FieldOccurredAt)).Limit(500).All(ctx)
	if err != nil {
		o.Logger.Warn("auto-optimiser: videos on their way", zap.Error(err))
		return
	}
	sends := 0
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		c := changeOf(row)
		v, ok := adVideoOf(c)
		if !ok || row.SubjectID == nil || o.now().Before(v.NextAt) || (v.Upload == "" && sends >= videoSendsPerTick) {
			continue
		}
		if o.Claim != nil && !o.Claim(ctx, fmt.Sprintf("marketflow:ads-video:%s:%d", row.ID, v.Steps), 30*time.Minute) {
			continue // another worker has it
		}
		if v.Upload == "" {
			sends++
		}
		if why := o.videoTurn(ctx, row, c, v); why != nil {
			o.Logger.Warn("auto-optimiser: video for Google Ads", zap.String("record", row.ID.String()), zap.Error(why))
		}
	}
}

// videoTurn reads the account of one queued video and takes its next step.
func (o *AutoOptimiser) videoTurn(ctx context.Context, row *ent.AuditLog, c Change, v adVideo) error {
	db := o.H.DB
	now := o.now().UTC()
	v.Steps++
	v.NextAt = now.Add(videoWait(v.Steps))
	// Kept first: a worker that stops halfway comes back at the next turn, not at once.
	o.keepVideo(ctx, row, c, v)
	over := now.Sub(v.Since) > videoGiveUp
	a, err := db.ConnectedAccount.Query().Where(connectedaccount.IDEQ(*row.SubjectID), connectedaccount.StatusEQ("active")).Only(ctx)
	if err != nil || !on(ctx, db, a.TenantID, KeyAutoOptimise) || !on(ctx, db, a.TenantID, KeyAutoVideoUpload) || !o.has(ctx, a, adtier.AssetUploads) {
		if over {
			o.endVideo(ctx, row, c, v, ChangeResolved, "Not sent: the account is not connected, or sending videos is off or not on the plan.")
		}
		return err
	}
	t, err := db.Tenant.Get(ctx, a.TenantID)
	if err != nil {
		return err
	}
	ads, err := o.H.googleAds(ctx, a)
	if err != nil {
		if over {
			o.endVideo(ctx, row, c, v, ChangeFailed, safeErr(err))
		}
		return err
	}
	return o.stepVideo(ctx, ads, a, t, row, c, v)
}

// errVideoGone is a video that must not go to Google any more.
var errVideoGone = errors.New("the video was deleted, or it is not approved any more")

// stepVideo sends the file, or asks Google about it and puts it in the asset groups.
func (o *AutoOptimiser) stepVideo(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, t *ent.Tenant, row *ent.AuditLog, c Change, v adVideo) error {
	now := o.now().UTC()
	over := now.Sub(v.Since) > videoGiveUp
	// later keeps the record waiting with what happened, or ends it when it has waited long enough.
	later := func(err error, last bool) error {
		if last || over || finalRefusal(err) {
			o.endVideo(ctx, row, c, v, ChangeFailed, safeErr(err))
			return err
		}
		c.Attempts = foldAttempt(c.Attempts, Attempt{At: now, Status: ChangeFailed, Error: safeErr(err)})
		o.keepVideo(ctx, row, c, v)
		return err
	}
	// Read first: this also renews a sign-in Google refuses, which an upload cannot do.
	groups, err := ads.AssetGroups(ctx, a.ExternalID)
	if err != nil {
		return later(err, false)
	}
	if v.Upload == "" {
		if len(groups) == 0 {
			if over {
				o.endVideo(ctx, row, c, v, ChangeResolved, "Not sent: no campaign with ad groups is running.")
			}
			return nil
		}
		if v.Panel != "" {
			made, err := o.shapeVideo(ctx, a, v)
			switch {
			case errors.Is(err, creative.ErrPanelPending) && !over:
				return nil // the next turn finds it done
			case errors.Is(err, errVideoGone):
				o.endVideo(ctx, row, c, v, ChangeResolved, "Not sent: "+err.Error()+".")
				return nil
			case err != nil:
				return later(err, errors.Is(err, creative.ErrPanelRefused))
			}
			v.AssetID, v.Panel = made, ""
			o.keepVideo(ctx, row, c, v)
		}
		v.Sends++
		sctx, cancel := context.WithTimeout(ctx, videoSendTime)
		name, err := o.sendVideo(sctx, ads, a, t, v)
		cancel()
		if errors.Is(err, errVideoGone) {
			o.endVideo(ctx, row, c, v, ChangeResolved, "Not sent: "+err.Error()+".")
			return nil
		}
		if err != nil {
			return later(err, v.Sends >= videoMaxSends)
		}
		v.Upload = name
		c.Points = append(c.Points, "Google has the file since "+now.Format("2 Jan 2006 15:04")+" UTC")
		o.keepVideo(ctx, row, c, v)
		return nil
	}
	ups, err := ads.VideoUploads(ctx, a.ExternalID, []string{v.Upload})
	if err != nil {
		return later(err, false)
	}
	up, ok := ups[v.Upload]
	switch {
	case !ok || up.Waiting():
		if over {
			return later(errors.New("Google has not finished preparing the video after 3 days"), true)
		}
		return nil
	case up.State != google.VideoProcessed || up.VideoID == "":
		return later(errors.New("Google did not accept the video ("+strings.ToLower(up.State)+")"), true)
	}
	v.VideoID = up.VideoID
	names, err := o.placeVideo(ctx, ads, a, t, groups, &v)
	if err != nil && len(names) == 0 {
		return later(err, false)
	}
	if len(names) == 0 {
		o.endVideo(ctx, row, c, v, ChangeApplied, "Google has the video. MarketFlow adds it as soon as an ad group about it has room.")
		return nil
	}
	c.Title = "Added your video \"" + v.Name + "\" to " + quotedList(names)
	o.endVideo(ctx, row, c, v, ChangeApplied, "https://youtu.be/"+v.VideoID)
	return err
}

// sendVideo streams one stored video to Google and answers Google's name for it.
func (o *AutoOptimiser) sendVideo(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, t *ent.Tenant, v adVideo) (string, error) {
	id, err := uuid.Parse(v.AssetID)
	if err != nil {
		return "", errVideoGone
	}
	asset, err := o.H.DB.CreativeAsset.Query().Where(creativeasset.IDEQ(id), creativeasset.TenantIDEQ(a.TenantID), creativeasset.PurgedAtIsNil(),
		creativeasset.HasVersionWith(creativeversion.StatusEQ("approved"))).Only(ctx)
	if ent.IsNotFound(err) {
		return "", errVideoGone
	}
	if err != nil {
		return "", err
	}
	if err := brandimages.CheckUse(ctx, o.H.DB, a.TenantID, asset.VersionID); errors.Is(err, brandimages.ErrFaceUse) {
		return "", errVideoGone
	} else if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.URL, nil)
	if err != nil {
		return "", err
	}
	// The picture reader's connections without its time limit, which is meant for pictures: ctx
	// bounds the whole transfer.
	hc := http.Client{}
	if o.H.Fetch != nil {
		hc.Transport = o.H.Fetch.Transport
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("read video: no answer from storage: %w", err)
	}
	defer resp.Body.Close()
	size := resp.ContentLength
	if size <= 0 {
		size = asset.Bytes
	}
	if resp.StatusCode != http.StatusOK || size <= 0 {
		return "", fmt.Errorf("read video: storage answered %d", resp.StatusCode)
	}
	if size > videoSizeMax {
		return "", errors.New("the video file is too large to send")
	}
	return ads.UploadVideo(ctx, a.ExternalID, v.Name, t.Name, size, resp.Body)
}

// placeVideo puts a prepared video in every running asset group that is about the same thing, has
// room and never had it, and answers their names. A group is tried once: what the owner takes out in
// Google Ads, and what Google refuses there, does not come back.
func (o *AutoOptimiser) placeVideo(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, t *ent.Tenant, groups []google.AssetGroup, v *adVideo) ([]string, error) {
	var names []string
	for _, g := range groups {
		if g.Videos[v.VideoID] || slices.Contains(v.Groups, g.ID) || o.videoRoom(ctx, a, g) <= 0 || !v.suits(t, g) {
			continue
		}
		links, err := ads.AddGroupAssetsLinked(ctx, a.ExternalID, g.ID, []google.GroupAsset{{FieldType: "YOUTUBE_VIDEO", YouTubeID: v.VideoID}})
		if err != nil {
			if finalRefusal(err) {
				v.Groups = append(v.Groups, g.ID)
			}
			return names, err
		}
		v.Groups, v.Links, names = append(v.Groups, g.ID), append(v.Links, links...), append(names, g.Name)
		g.Count["YOUTUBE_VIDEO"]++
	}
	return names, nil
}

// finalRefusal is Google saying no to the request itself, so sending it again changes nothing.
func finalRefusal(err error) bool {
	var e *google.AdsError
	return errors.As(err, &e) && e.Status >= 400 && e.Status < 500 && e.Status != http.StatusTooManyRequests && !passingFault(err.Error())
}

// keepVideo stores how far a video has come.
func (o *AutoOptimiser) keepVideo(ctx context.Context, row *ent.AuditLog, c Change, v adVideo) {
	c.Undo = v.undo()
	if _, err := row.Update().SetPayload(c.payload()).Save(ctx); err != nil {
		o.Logger.Warn("auto-optimiser: video record not updated", zap.String("record", row.ID.String()), zap.Error(err))
	}
}

// endVideo closes a video's record. why is the reason of a refusal, else one more line on the card.
func (o *AutoOptimiser) endVideo(ctx context.Context, row *ent.AuditLog, c Change, v adVideo, status, why string) {
	now := o.now().UTC()
	c.Status, c.LastAt, c.Error = status, &now, ""
	if status == ChangeFailed {
		c.Error, c.Title = why, "Video \""+v.Name+"\" for Google Ads"
	} else {
		c.Points = append(c.Points, why)
	}
	o.keepVideo(ctx, row, c, v)
}

// undoVideo takes a video out of the asset groups and out of Google's library.
func undoVideo(ctx context.Context, ads google.Ads, customerID string, c Change) error {
	v, ok := adVideoOf(c)
	if !ok {
		return errNotNow
	}
	if len(v.Links) > 0 {
		if err := ads.RemoveGroupAssets(ctx, customerID, v.Links); err != nil {
			return err
		}
	}
	// Out of the ads is what counts. A file Google keeps is unlisted and unused.
	_ = ads.RemoveVideoUpload(ctx, customerID, v.Upload)
	return nil
}

// quotedList is one ad group by name, more by number.
func quotedList(names []string) string {
	if len(names) == 1 {
		return "the ad group \"" + names[0] + "\""
	}
	return strconv.Itoa(len(names)) + " ad groups"
}
