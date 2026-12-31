package adsetup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// The Google video test (owner, 2026-12-07). Google's help says it makes no videos for an asset
// group that has an active video of the advertiser's. To see what Google makes when it may, a
// second asset group goes into the same campaign: the same final URL, texts, pictures, logos and
// signals as the first, but none of our videos. The budget is the campaign's and stays as it is.
// After a few days the campaign's assets page shows what Google made in each group. It is an
// optimiser change with Undo (remove the test group), made only when the owner asks for it.

// KindVideoTest is the change kind of a video test group.
const KindVideoTest = "google_video_test"

// videoTestLinks are the group's links without its videos.
func videoTestLinks(links []google.GroupLink) []google.GroupLink {
	var out []google.GroupLink
	for _, l := range links {
		if l.FieldType != "YOUTUBE_VIDEO" {
			out = append(out, l)
		}
	}
	return out
}

// videoTestName names the test group after the group it copies.
func videoTestName(name string) string {
	return strings.TrimSpace(name) + " (no videos of ours, Google video test)"
}

// videoTestGroup reports a test group by its name.
func videoTestGroup(name string) bool { return strings.Contains(name, "Google video test") }

// VideoTest handles POST /api/v1/ads-setup/{id}/video-test {campaign_id}: the Google video test on
// one Performance Max campaign of this connected account. The campaign's first asset group with a
// video of ours is copied without the videos. Owner or admin only.
// @Summary Add a test ad group without our videos to a Google campaign
// @Tags Ads
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Connected Google Ads account id"
// @Param body body VideoTestInput true "The campaign"
// @Success 200 {object} Change
// @Success 202 {object} Change
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 403 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /ads-setup/{id}/video-test [post]
func (h *Handler) VideoTest(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	if !h.canManage(r.Context(), tid) || h.Auto == nil {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can run this", nil)
		return
	}
	var in VideoTestInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil || !digitsOnly(in.CampaignID) {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "a numeric campaign_id is required", nil)
		return
	}
	_, a, ok := h.load(w, r)
	if !ok {
		return
	}
	if a.AccountType != typeGoogle {
		httpapi.Error(w, http.StatusBadRequest, "google_only", "the video test runs on Google Ads accounts", nil)
		return
	}
	ads, err := h.googleAds(r.Context(), a)
	if err != nil {
		httpapi.Error(w, http.StatusConflict, "reconnect", "connect the Google Ads account again in Settings, Integrations", nil)
		return
	}
	c, finished, err := inTime(h, w, r, a, "video test", func(ctx context.Context) (Change, error) {
		groups, err := ads.AssetGroups(ctx, a.ExternalID)
		if err != nil {
			h.Logger.Warn("video test", zap.String("campaign", in.CampaignID), zap.Error(err))
			return Change{}, err
		}
		g, found := videoTestSource(groups, in.CampaignID)
		if !found {
			return Change{}, errNoVideoGroup
		}
		c, err := h.Auto.VideoTestGroup(ctx, ads, a, g)
		if err != nil && !errors.Is(err, errNotNow) {
			h.Logger.Warn("video test", zap.String("campaign", in.CampaignID), zap.Error(err))
		}
		return c, err
	})
	switch {
	case !finished:
		httpapi.JSON(w, http.StatusAccepted, Change{CampaignID: in.CampaignID, Kind: KindVideoTest, Working: true})
	case errors.Is(err, errBusy):
		httpapi.Error(w, http.StatusConflict, "still_working", err.Error(), nil)
	case errors.Is(err, errNoVideoGroup):
		httpapi.Error(w, http.StatusConflict, "no_video_group", err.Error(), nil)
	case errors.Is(err, errNotNow):
		httpapi.Error(w, http.StatusConflict, "not_now", strings.TrimPrefix(err.Error(), errNotNow.Error()+": "), nil)
	case err != nil:
		httpapi.Error(w, http.StatusBadGateway, "platform_refused", "Google did not answer: "+safeErr(err), nil)
	default:
		httpapi.JSON(w, http.StatusOK, c)
	}
}

var errNoVideoGroup = errors.New("this campaign has no running ad group with a video of yours to compare with")

// VideoTestInput names the campaign of a video test.
type VideoTestInput struct {
	CampaignID string `json:"campaign_id"`
}

// videoTestSource is the campaign's first asset group holding a video of ours, which the test copies.
func videoTestSource(groups []google.AssetGroup, campaignID string) (google.AssetGroup, bool) {
	for _, g := range groups {
		if g.CampaignID == campaignID && g.Count["YOUTUBE_VIDEO"] > 0 && !videoTestGroup(g.Name) {
			return g, true
		}
	}
	return google.AssetGroup{}, false
}

// VideoTestGroup makes the test group for one asset group of a campaign and logs it. A test made
// before for the same group is not made again.
func (o *AutoOptimiser) VideoTestGroup(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, g google.AssetGroup) (Change, error) {
	key := KindVideoTest + ":" + g.ID
	c := Change{CampaignID: g.CampaignID, CampaignName: g.CampaignName, Kind: KindVideoTest, Key: key, AssetGroupID: g.ID,
		Title:  "Added a test ad group without our videos to \"" + g.CampaignName + "\"",
		Points: []string{"Same link, texts, pictures and logo as \"" + g.Name + "\"", "Shows which videos Google makes when the group has none of ours", "The campaign budget is unchanged"}}
	if o.settled(ctx, a, key) {
		return c, fmt.Errorf("%w: a video test was already made for this ad group", errNotNow)
	}
	// The link is read from the campaign's own groups, whatever their serving state: the
	// account-wide read only sees enabled groups of enabled campaigns.
	groups, err := ads.CampaignGroups(ctx, a.ExternalID, g.CampaignID)
	if err != nil {
		return c, err
	}
	final, state := "", "not found in the campaign"
	for _, s := range groups {
		if s.ID != g.ID {
			continue
		}
		state = "status " + s.Status
		for _, u := range s.FinalURLs {
			if strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://") {
				final = u
				break
			}
		}
	}
	if final == "" {
		return c, fmt.Errorf("%w: the ad group has no link to copy (%s)", errNotNow, state)
	}
	cp, err := ads.ReadGroupCopy(ctx, a.ExternalID, g.ID)
	if err != nil {
		return c, err
	}
	cp.Links = videoTestLinks(cp.Links)
	rn, err := ads.CreateGroupCopy(ctx, a.ExternalID, g.CampaignID, videoTestName(g.Name), final, cp)
	if err != nil {
		c.Status, c.Error = ChangeFailed, safeErr(err)
		o.log(ctx, a, c)
		return c, nil
	}
	c.Status, c.Undo = ChangeApplied, map[string]any{"new_group": rn}
	c.Points = append(c.Points, "New ad group: "+google.GroupIDOf(rn))
	o.log(ctx, a, c)
	return c, nil
}
