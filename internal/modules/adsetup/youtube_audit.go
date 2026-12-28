package adsetup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// YouTube metadata audit (owner, 2026-12-07; growth plan Phase 2): the videos MarketFlow uploaded
// to a business's channel are checked once a day and what MarketFlow can supply is fixed with Undo.
// YouTube Data API v3 costs (developers.google.com/youtube/v3/determine_quota_cost, read
// 2026-12-07): videos.list and playlists.list 1 unit, videos.update, playlists.insert,
// playlistItems.insert and playlistItems.delete 50, captions.insert 400, out of the project's
// 10,000 a day for the whole platform, reset at midnight Pacific time. Uploads come from the same
// quota, so the audit writes only within its own daily budget (platform svcconfig
// youtube.audit.daily_units, default 2000), counted from the units its changes record.
//
//   - Fixed by MarketFlow (one videos.update, 50 units, Undo puts the old text back): the action
//     link in the description (the lead page about what the video sells, the booking page or the
//     website, tagged youtube/organic; none when the text already opens one of the business's own
//     pages) and tags when the video has none (the caption's hashtags and the business name). A link
//     the audit added earlier to a page about something else is taken out.
//   - Fixed by MarketFlow (50 units, Undo removes it): a video the person put in no playlist goes
//     into the channel's "<business> videos" playlist, made once (50 units more).
//   - Manual steps with YouTube Studio's link: a title that is a placeholder or longer than search
//     shows (70 characters); captions, since MarketFlow has no timed caption file to send yet (the
//     400 unit upload waits for one); chapters and a custom thumbnail on a video over 3 minutes
//     (Shorts have neither).
// A step clears itself once the video passes the check. Gated like the ad improvements
// (adtier.AutoOptimise).

// Change kinds of the YouTube audit.
const (
	KindYouTubeMeta     = "youtube_metadata"
	KindYouTubePlaylist = "youtube_playlist"
	KindYouTubeCheck    = "youtube_check"
)

// YouTube audit settings (platform svcconfig).
const (
	KeyYouTubeDailyUnits   = "youtube.audit.daily_units"    // 0 to 9000, default 2000; 0 stops the writes
	KeyYouTubeVideosPerRun = "youtube.audit.videos_per_run" // 1 to 50, default 20
)

// YouTube Data API costs, in quota units.
const (
	ytUnitsUpdate   = 50
	ytUnitsPlaylist = 50
	ytTitleShown    = 70
	ytShortsMax     = 3 * time.Minute
)

// ytVideo is what videos.list returns for one video (parts snippet, contentDetails, status).
type ytVideo struct {
	ID      string `json:"id"`
	Snippet struct {
		Title       string   `json:"title"`
		Description string   `json:"description"`
		Tags        []string `json:"tags"`
		CategoryID  string   `json:"categoryId"`
		ChannelID   string   `json:"channelId"`
	} `json:"snippet"`
	ContentDetails struct {
		Duration string `json:"duration"`
		Caption  string `json:"caption"`
	} `json:"contentDetails"`
}

// ytAPI is the YouTube Data API base the audit calls (a test points it elsewhere).
func (o *AutoOptimiser) ytAPI() string {
	if o.YouTubeAPI != "" {
		return strings.TrimRight(o.YouTubeAPI, "/")
	}
	return "https://www.googleapis.com/youtube/v3"
}

// runYouTube audits the channel's recent MarketFlow uploads.
func (o *AutoOptimiser) runYouTube(ctx context.Context, a *ent.ConnectedAccount) error {
	if !o.has(ctx, a, adtier.AutoOptimise) {
		return nil
	}
	if o.YouTubeToken == nil {
		return errors.New("the YouTube token source is not configured")
	}
	tok, err := o.YouTubeToken(ctx, a)
	if err != nil || tok == "" {
		return errors.New("the YouTube channel needs to be connected again")
	}
	t, err := o.H.DB.Tenant.Get(ctx, a.TenantID)
	if err != nil {
		return err
	}
	limit := 20
	if n, err := strconv.Atoi(strings.TrimSpace(svcconfig.Value(ctx, o.H.DB, uuid.Nil, KeyYouTubeVideosPerRun))); err == nil && n >= 1 && n <= 50 {
		limit = n
	}
	jobs, err := o.H.DB.PublishJob.Query().Where(publishjob.TenantIDEQ(a.TenantID), publishjob.ConnectedAccountIDEQ(a.ID),
		publishjob.PlatformEQ("youtube"), publishjob.StatusEQ("published"), publishjob.ExternalIDNEQ(""),
		publishjob.PublishedAtGTE(o.now().Add(-90*24*time.Hour))).
		Order(ent.Desc(publishjob.FieldPublishedAt)).Limit(limit).All(ctx)
	if err != nil || len(jobs) == 0 {
		return err
	}
	ids := make([]string, 0, len(jobs))
	for _, j := range jobs {
		ids = append(ids, j.ExternalID)
	}
	videos, err := o.ytVideos(ctx, tok, ids)
	if err != nil {
		return err
	}
	pageFor, added := o.leadPageOf(ctx, t), o.ytLinksAdded(ctx, a)
	var published []publishedPage
	if len(added) > 0 {
		published = o.publishedPages(ctx, t)
	}
	var errs []error
	for _, j := range jobs {
		v, ok := videos[j.ExternalID]
		if !ok {
			continue // removed from YouTube
		}
		about := subject(nil, v.Snippet.Title, j.Caption)
		link := o.destination(ctx, t, pageFor, about, "", "youtube", "organic")
		if !o.ytWrongLink(ctx, a, tok, t, v, about, added[v.ID], link, published) {
			if err := o.ytMetadata(ctx, a, tok, t, j, v, link); err != nil {
				errs = append(errs, err)
			}
		}
		if err := o.ytPlaylist(ctx, a, tok, t, j, v); err != nil {
			errs = append(errs, err)
		}
		o.ytChecks(ctx, a, v)
	}
	return errors.Join(errs...)
}

// ytUnitsLeft is what the audit may still spend today: the daily budget less the units of every
// tenant's YouTube changes since midnight Pacific time.
func (o *AutoOptimiser) ytUnitsLeft(ctx context.Context) int {
	budget := 2000
	if n, err := strconv.Atoi(strings.TrimSpace(svcconfig.Value(ctx, o.H.DB, uuid.Nil, KeyYouTubeDailyUnits))); err == nil && n >= 0 && n <= 9000 {
		budget = n
	}
	pt, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		pt = time.FixedZone("PT", -8*3600)
	}
	now := o.now().In(pt)
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, pt)
	rows, err := o.H.DB.AuditLog.Query().Where(auditlog.EventEQ(EventOptimise), auditlog.OccurredAtGTE(day), payloadIs("platform", "youtube")).
		Limit(2000).All(ctx)
	if err != nil {
		return 0 // unsure: spend nothing
	}
	spent := 0
	for _, r := range rows {
		c := changeOf(r)
		spent += c.Units
		// A record tried again keeps only its latest units; its earlier tries spent as well.
		if c.LastAt != nil && !c.LastAt.Before(day) {
			for _, at := range c.Attempts {
				if !at.At.Before(day) && at.Status != "checked" {
					spent += ytUnitsUpdate
				}
			}
		}
	}
	return budget - spent
}

// ytLinkPoint starts the line of a change that names the link it added.
const ytLinkPoint = "Added the link people act on: "

// ytLinksAdded are the links the audit put under the channel's videos, by video id.
func (o *AutoOptimiser) ytLinksAdded(ctx context.Context, a *ent.ConnectedAccount) map[string]string {
	rows, err := o.H.DB.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID),
			payloadIs("kind", KindYouTubeMeta), payloadIs("status", ChangeApplied)).
		Order(ent.Desc(auditlog.FieldOccurredAt)).Limit(200).All(ctx)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for _, r := range rows {
		c := changeOf(r)
		id, _ := c.Undo["video_id"].(string)
		for _, p := range c.Points {
			if l, ok := strings.CutPrefix(p, ytLinkPoint); ok && id != "" && out[id] == "" {
				out[id] = l
			}
		}
	}
	return out
}

// ytWrongLink takes out a link the audit itself added when that lead page is about something else
// than the video, and puts the right one in its place when the text has none. Until 28 December
// 2026 the newest lead page went under every video, so a tech hub video opened a page about a
// Forever product. It reports whether it changed the video.
func (o *AutoOptimiser) ytWrongLink(ctx context.Context, a *ent.ConnectedAccount, tok string, t *ent.Tenant, v ytVideo, about, added, link string, published []publishedPage) bool {
	i := slices.IndexFunc(published, func(p publishedPage) bool { return added != "" && hasLink(added, p.URL) })
	if i < 0 || fits(t, published[i].about(), about) || hasLink(link, published[i].URL) {
		return false
	}
	var kept []string
	for _, line := range strings.Split(v.Snippet.Description, "\n") {
		if !strings.HasSuffix(strings.TrimSpace(line), ": "+added) {
			kept = append(kept, line)
		}
	}
	desc := strings.TrimRight(strings.Join(kept, "\n"), " \n")
	key := "yt_wrong_link:" + v.ID
	if desc == strings.TrimRight(v.Snippet.Description, " \n") || o.settled(ctx, a, key) || o.ytUnitsLeft(ctx) < ytUnitsUpdate {
		return false
	}
	c := Change{Kind: KindYouTubeMeta, Key: key, CampaignName: clip(v.Snippet.Title, 80), Units: ytUnitsUpdate,
		Title:  "Corrected the link of \"" + clip(firstNonBlank(v.Snippet.Title, v.ID), 60) + "\"",
		Points: []string{"Taken out, it is about something else: " + added},
		Links:  []Link{{Label: "Open in YouTube Studio", URL: "https://studio.youtube.com/video/" + v.ID + "/edit"}}}
	if link != "" && !o.opensOurPage(desc) {
		desc += "\n\n" + ctaWord(t) + ": " + link
		c.Points = append(c.Points, ytLinkPoint+link)
	}
	if err := o.ytUpdateSnippet(ctx, tok, v, desc, v.Snippet.Tags); err != nil {
		c.Status, c.Error = ChangeFailed, clip(safeErr(err), 300)
		o.log(ctx, a, c)
		return false
	}
	c.Status = ChangeApplied
	c.Undo = map[string]any{"video_id": v.ID, "description": v.Snippet.Description, "tags": v.Snippet.Tags}
	o.log(ctx, a, c)
	return true
}

// ytMetadata adds the action link and tags in one videos.update. A description that already opens
// one of the business's own MarketFlow pages (the ad's lead page goes out with the post) gets none.
func (o *AutoOptimiser) ytMetadata(ctx context.Context, a *ent.ConnectedAccount, tok string, t *ent.Tenant, j *ent.PublishJob, v ytVideo, link string) error {
	key := "yt_meta:" + v.ID
	needLink := link != "" && !hasLink(v.Snippet.Description, link) && !o.opensOurPage(v.Snippet.Description)
	needTags := len(v.Snippet.Tags) == 0
	if !needLink && !needTags {
		return nil
	}
	if o.settled(ctx, a, key) || o.pending(ctx, a, key) {
		return nil
	}
	if o.ytUnitsLeft(ctx) < ytUnitsUpdate {
		return nil // today's audit budget is spent; the next day tries again
	}
	desc, tags := v.Snippet.Description, v.Snippet.Tags
	c := Change{Kind: KindYouTubeMeta, Key: key, CampaignName: clip(v.Snippet.Title, 80), Units: ytUnitsUpdate,
		Title: "Description and tags of \"" + clip(firstNonBlank(v.Snippet.Title, v.ID), 60) + "\"",
		Links: []Link{{Label: "Open in YouTube Studio", URL: "https://studio.youtube.com/video/" + v.ID + "/edit"}}}
	if needLink {
		desc = strings.TrimRight(desc, " \n") + "\n\n" + ctaWord(t) + ": " + link
		c.Points = append(c.Points, ytLinkPoint+link)
	}
	if needTags {
		tags = videoTags(j.Caption, t.Name)
		if len(tags) > 0 {
			c.Points = append(c.Points, "Added tags: "+strings.Join(tags, ", "))
		}
	}
	if len(c.Points) == 0 {
		return nil
	}
	if utf8.RuneCountInString(desc) > 5000 {
		c.Status, c.Steps = ChangeManual, []string{"The description is at YouTube's 5,000 character limit; shorten it and add " + link + " near the top."}
		c.Units = 0
		o.log(ctx, a, c)
		return nil
	}
	if err := o.ytUpdateSnippet(ctx, tok, v, desc, tags); err != nil {
		c.Status, c.Error = ChangeFailed, clip(safeErr(err), 300)
		o.log(ctx, a, c)
		return nil
	}
	c.Status = ChangeApplied
	c.Undo = map[string]any{"video_id": v.ID, "description": v.Snippet.Description, "tags": v.Snippet.Tags}
	o.log(ctx, a, c)
	return nil
}

// ytPlaylist puts a video the person put in no playlist into the business's playlist.
func (o *AutoOptimiser) ytPlaylist(ctx context.Context, a *ent.ConnectedAccount, tok string, t *ent.Tenant, j *ent.PublishJob, v ytVideo) error {
	if yt, _ := j.Metadata["youtube"].(map[string]any); yt != nil {
		if ids, _ := yt["playlist_ids"].([]any); len(ids) > 0 {
			return nil
		}
		if s, _ := yt["new_playlist"].(string); strings.TrimSpace(s) != "" {
			return nil
		}
		if p, _ := yt["privacy"].(string); p == "unlisted" || p == "private" {
			return nil // an unlisted upload for Google Ads stays out of public playlists
		}
	}
	key := "yt_playlist:" + v.ID
	if o.settled(ctx, a, key) || o.pending(ctx, a, key) {
		return nil
	}
	name := clip(strings.TrimSpace(t.Name)+" videos", 150)
	plID, made, err := o.ytBusinessPlaylist(ctx, tok, name)
	units := 0
	if made {
		units += ytUnitsPlaylist
	}
	c := Change{Kind: KindYouTubePlaylist, Key: key, CampaignName: clip(v.Snippet.Title, 80),
		Title:  "Added \"" + clip(firstNonBlank(v.Snippet.Title, v.ID), 60) + "\" to the playlist " + name,
		Points: []string{"Viewers who finish one video see the next from the same playlist, which keeps them on your channel."}}
	if err != nil {
		if errors.Is(err, errYTBudget) {
			return nil
		}
		c.Status, c.Error, c.Units = ChangeFailed, clip(safeErr(err), 300), units
		o.log(ctx, a, c)
		return nil
	}
	if o.ytUnitsLeft(ctx)-units < ytUnitsPlaylist {
		return nil
	}
	itemID, err := o.ytPost(ctx, tok, "/playlistItems?part=snippet", map[string]any{"snippet": map[string]any{
		"playlistId": plID, "resourceId": map[string]any{"kind": "youtube#video", "videoId": v.ID}}})
	if err != nil {
		c.Status, c.Error, c.Units = ChangeFailed, clip(safeErr(err), 300), units
		o.log(ctx, a, c)
		return nil
	}
	c.Status, c.Units = ChangeApplied, units+ytUnitsPlaylist
	c.Undo = map[string]any{"playlist_item_id": itemID}
	c.Links = []Link{{Label: "Open the playlist", URL: "https://www.youtube.com/playlist?list=" + plID}}
	o.log(ctx, a, c)
	return nil
}

var errYTBudget = errors.New("the YouTube audit's daily budget is spent")

// ytBusinessPlaylist finds the channel's playlist by its name or makes it (public).
func (o *AutoOptimiser) ytBusinessPlaylist(ctx context.Context, tok, name string) (id string, made bool, err error) {
	var out struct {
		Items []struct {
			ID      string `json:"id"`
			Snippet struct {
				Title string `json:"title"`
			} `json:"snippet"`
		} `json:"items"`
	}
	if err := o.ytGet(ctx, tok, "/playlists?part=snippet&mine=true&maxResults=50", &out); err != nil {
		return "", false, err
	}
	for _, p := range out.Items {
		if strings.EqualFold(strings.TrimSpace(p.Snippet.Title), name) {
			return p.ID, false, nil
		}
	}
	if o.ytUnitsLeft(ctx) < 2*ytUnitsPlaylist {
		return "", false, errYTBudget
	}
	id, err = o.ytPost(ctx, tok, "/playlists?part=snippet,status", map[string]any{
		"snippet": map[string]any{"title": name}, "status": map[string]any{"privacyStatus": "public"}})
	return id, err == nil, err
}

// ytChecks logs what only the owner can do as steps, and clears a step the video now passes.
func (o *AutoOptimiser) ytChecks(ctx context.Context, a *ent.ConnectedAccount, v ytVideo) {
	studio := "https://studio.youtube.com/video/" + v.ID
	long := isoDuration(v.ContentDetails.Duration) > ytShortsMax
	title := strings.TrimSpace(v.Snippet.Title)
	checks := []struct {
		name, title string
		fail        bool
		steps       []string
		link        string
	}{
		{"title", "A clearer title for \"" + clip(firstNonBlank(title, v.ID), 60) + "\"",
			title == "" || strings.EqualFold(title, "New video") || utf8.RuneCountInString(title) > ytTitleShown,
			[]string{"Search shows about 70 characters of a title; put the offer and the place first, in plain words.", "Edit the title in YouTube Studio and press Save."},
			studio + "/edit"},
		{"captions", "Captions for \"" + clip(firstNonBlank(title, v.ID), 60) + "\"",
			strings.EqualFold(v.ContentDetails.Caption, "false"),
			[]string{"Open Subtitles in YouTube Studio for this video.", "Check YouTube's automatic captions, fix any wrong words (prices, names, places) and press Publish."},
			studio + "/translations"},
		{"chapters", "Chapters for \"" + clip(firstNonBlank(title, v.ID), 60) + "\"",
			long && !chapterLine.MatchString(v.Snippet.Description),
			[]string{"Add a list of times and titles to the description, starting with 0:00, at least 3 of them, each 10 seconds or longer.", "YouTube turns the list into chapters."},
			studio + "/edit"},
		{"thumbnail", "A custom thumbnail for \"" + clip(firstNonBlank(title, v.ID), 60) + "\"",
			long,
			[]string{"Upload a picture with the product and a few big words; a channel needs phone verification to use custom thumbnails.", "This step clears when you dismiss it, since YouTube does not tell apps which thumbnail is custom."},
			studio + "/edit"},
	}
	for _, ch := range checks {
		key := "yt_check:" + v.ID + ":" + ch.name
		if !ch.fail {
			o.resolve(ctx, a, key, "The video now passes this check.")
			continue
		}
		if o.settled(ctx, a, key) || o.pending(ctx, a, key) {
			continue
		}
		o.log(ctx, a, Change{Kind: KindYouTubeCheck, Key: key, Status: ChangeManual, Title: ch.title, CampaignName: clip(title, 80),
			Steps: ch.steps, Links: []Link{{Label: "Open in YouTube Studio", URL: ch.link}}})
	}
}

// youTubeAct undoes one of the audit's fixes or dismisses a step.
func (o *AutoOptimiser) youTubeAct(ctx context.Context, a *ent.ConnectedAccount, c Change, action string) (Change, error) {
	switch {
	case action == "dismiss":
		if c.Status != ChangeManual && c.Status != ChangeFailed && c.Status != ChangePending {
			return c, errNotNow
		}
		c.Status = ChangeDismissed
		return c, nil
	case action == "undo" && (c.Kind == KindYouTubeMeta || c.Kind == KindYouTubePlaylist):
		if c.Status != ChangeApplied || len(c.Undo) == 0 {
			return c, errNotNow
		}
		if o.ytUnitsLeft(ctx) < ytUnitsUpdate {
			return c, fmt.Errorf("%w: YouTube's daily limit for MarketFlow is used up; Undo works again after midnight Pacific time", errNotNow)
		}
		if o.YouTubeToken == nil {
			return c, errors.New("the YouTube channel needs to be connected again")
		}
		tok, err := o.YouTubeToken(ctx, a)
		if err != nil || tok == "" {
			return c, errors.New("the YouTube channel needs to be connected again")
		}
		if c.Kind == KindYouTubeMeta {
			id, _ := c.Undo["video_id"].(string)
			vs, err := o.ytVideos(ctx, tok, []string{id})
			if err != nil {
				return c, err
			}
			v, ok := vs[id]
			if !ok {
				return c, fmt.Errorf("%w: the video is no longer on YouTube", errNotNow)
			}
			desc, _ := c.Undo["description"].(string)
			if err := o.ytUpdateSnippet(ctx, tok, v, desc, strsOf(c.Undo["tags"])); err != nil {
				return c, err
			}
		} else {
			item, _ := c.Undo["playlist_item_id"].(string)
			if err := o.ytDelete(ctx, tok, "/playlistItems?id="+url.QueryEscape(item)); err != nil {
				return c, err
			}
		}
		c.Status, c.CanUndo, c.Units = ChangeUndone, false, c.Units+ytUnitsUpdate
		c.Points = append(c.Points, "undone on "+o.now().UTC().Format("2 Jan 2006 15:04")+" UTC")
		return c, nil
	}
	return c, errors.New("nothing to do with this change")
}

// --- YouTube Data API calls ---

func (o *AutoOptimiser) ytVideos(ctx context.Context, tok string, ids []string) (map[string]ytVideo, error) {
	out := map[string]ytVideo{}
	for start := 0; start < len(ids); start += 50 {
		end := min(start+50, len(ids))
		var page struct {
			Items []ytVideo `json:"items"`
		}
		if err := o.ytGet(ctx, tok, "/videos?part=snippet,contentDetails&id="+url.QueryEscape(strings.Join(ids[start:end], ",")), &page); err != nil {
			return nil, err
		}
		for _, v := range page.Items {
			out[v.ID] = v
		}
	}
	return out, nil
}

// ytUpdateSnippet sends the video's snippet back with a new description and tags; YouTube needs
// the title and category in every snippet update.
func (o *AutoOptimiser) ytUpdateSnippet(ctx context.Context, tok string, v ytVideo, desc string, tags []string) error {
	snip := map[string]any{"title": v.Snippet.Title, "categoryId": firstNonBlank(v.Snippet.CategoryID, "22"), "description": desc, "tags": tags}
	if tags == nil {
		snip["tags"] = []string{}
	}
	return o.ytSend(ctx, tok, http.MethodPut, "/videos?part=snippet", map[string]any{"id": v.ID, "snippet": snip}, nil)
}

func (o *AutoOptimiser) ytGet(ctx context.Context, tok, path string, out any) error {
	return o.ytSend(ctx, tok, http.MethodGet, path, nil, out)
}

// ytPost sends a body and returns the new resource's id.
func (o *AutoOptimiser) ytPost(ctx context.Context, tok, path string, body any) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	if err := o.ytSend(ctx, tok, http.MethodPost, path, body, &out); err != nil {
		return "", err
	}
	if out.ID == "" {
		return "", errors.New("youtube: no id in the answer")
	}
	return out.ID, nil
}

func (o *AutoOptimiser) ytDelete(ctx context.Context, tok, path string) error {
	return o.ytSend(ctx, tok, http.MethodDelete, path, nil, nil)
}

func (o *AutoOptimiser) ytSend(ctx context.Context, tok, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, o.ytAPI()+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	}
	hc := o.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 40 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("youtube: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var ge struct {
			Error struct {
				Message string `json:"message"`
				Errors  []struct {
					Reason string `json:"reason"`
				} `json:"errors"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &ge) == nil && ge.Error.Message != "" {
			if len(ge.Error.Errors) > 0 && ge.Error.Errors[0].Reason != "" {
				return fmt.Errorf("YouTube said %s: %s", ge.Error.Errors[0].Reason, ge.Error.Message)
			}
			return fmt.Errorf("YouTube said: %s", ge.Error.Message)
		}
		return fmt.Errorf("YouTube answered %d", resp.StatusCode)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("youtube: %w", err)
		}
	}
	return nil
}

// --- helpers ---

// hasLink reports a description that already carries the link (its address without the query).
func hasLink(desc, link string) bool {
	base := link
	if i := strings.IndexAny(base, "?#"); i >= 0 {
		base = base[:i]
	}
	base = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(base, "https://"), "http://"), "/")
	return base != "" && strings.Contains(strings.ToLower(desc), strings.ToLower(base))
}

// ctaWord is the words before the link: "Book" for a booking page, else "Find out more".
func ctaWord(t *ent.Tenant) string {
	if on, set := t.Metadata["booking_enabled"].(bool); set && on {
		return "Book or ask us"
	}
	return "Find out more"
}

var (
	hashtag     = regexp.MustCompile(`#([\p{L}\p{N}_]{2,40})`)
	chapterLine = regexp.MustCompile(`(?m)^\s*0?0:00\b`)
)

// videoTags are the caption's hashtags and the business name, within YouTube's 500 characters.
func videoTags(caption, business string) []string {
	seen := map[string]bool{}
	var out []string
	total := 0
	add := func(s string) {
		s = strings.Join(strings.Fields(strings.NewReplacer("<", "", ">", "", ",", " ").Replace(s)), " ")
		k := strings.ToLower(s)
		if s == "" || seen[k] || total+utf8.RuneCountInString(s)+1 > 450 || len(out) >= 15 {
			return
		}
		seen[k] = true
		out = append(out, s)
		total += utf8.RuneCountInString(s) + 1
	}
	add(business)
	for _, m := range hashtag.FindAllStringSubmatch(caption, -1) {
		add(m[1])
	}
	return out
}

// isoDuration reads YouTube's ISO 8601 duration (PT1M30S).
func isoDuration(s string) time.Duration {
	s = strings.TrimPrefix(strings.ToUpper(s), "P")
	var d time.Duration
	days, rest, ok := strings.Cut(s, "T")
	if !ok {
		rest, days = days, ""
	}
	if n, err := strconv.Atoi(strings.TrimSuffix(days, "D")); err == nil && strings.HasSuffix(days, "D") {
		d += time.Duration(n) * 24 * time.Hour
	}
	num := ""
	for _, r := range rest {
		switch {
		case r >= '0' && r <= '9':
			num += string(r)
		default:
			n, _ := strconv.Atoi(num)
			num = ""
			switch r {
			case 'H':
				d += time.Duration(n) * time.Hour
			case 'M':
				d += time.Duration(n) * time.Minute
			case 'S':
				d += time.Duration(n) * time.Second
			}
		}
	}
	return d
}
