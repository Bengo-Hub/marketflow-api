package adsmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/tiktok"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// TikTok in Run ads through the Marketing API (owner 2026-12-01), used while run_ads.tiktok_mode
// is "api" (set it once TikTok approves the Marketing API app; no deploy needed). One confirmed
// plan makes, on the business's own TikTok ad account:
//   - a TRAFFIC campaign with no campaign budget (TikTok's USD 50 campaign minimum never applies);
//   - one ad group holding the plan's total as a lifetime budget from now to the end of the run
//     (BUDGET_MODE_TOTAL, SCHEDULE_START_END; the shared budget check already holds it to TikTok's
//     USD 20 a day, so the lifetime budget is at least USD 20 x days), automatic placement, the
//     business's country, CLICK on CPC with no bid cap;
//   - the approved video uploaded to the ad account with its cover, a Custom User identity (the
//     business name and logo, made once per ad account and kept on the connection);
//   - one ad to the ad's own destination (creative/ad_destination.go through AdLink, UTM tagged)
//     with a call to action, or a Smart Creative ad when ads.tiktok.smart_creative is on (TikTok
//     mixes up to five texts and three calls to action); the account's pixel tracks the visit.
// Every id is saved on the campaign row as it is made, so confirming the same plan again after a
// failure resumes where it stopped and never makes a second campaign. Pause and resume are the
// Campaigns page's (adcampaigns tiktokSource.SetActive). Request shapes and sources: plan M.

// Config keys (tenant row over platform row).
const (
	// KeyTikTokSmartCreative: "on" (default) makes the ad a Smart Creative ad, "off" one ad.
	KeyTikTokSmartCreative = "ads.tiktok.smart_creative"
	// KeyTikTokTargeting: "on" (default) keeps the ad group broad so TikTok's automatic targeting
	// picks the audience; the plan says so. MarketFlow sets no interest or age limits either way.
	KeyTikTokTargeting = "ads.tiktok.smart_targeting"
	// KeyTikTokLocations: JSON {"KE": "192950", ...}, the TikTok location id of each country the
	// ad group targets (TikTok's ids are GeoNames ids; /tool/region/ lists them).
	KeyTikTokLocations = "ads.tiktok.location_ids"
)

// DefaultTikTokLocations are GeoNames country ids (TikTok's own example: 6252001 is the United
// States). An admin adds a country with ads.tiktok.location_ids.
var DefaultTikTokLocations = map[string]string{
	"KE": "192950", "UG": "226074", "TZ": "149590", "RW": "49518", "ET": "337996", "NG": "2328926",
	"GH": "2300660", "ZA": "953987", "US": "6252001", "GB": "2635167",
}

// TikTokAPI is what Run ads needs to create TikTok campaigns.
type TikTokAPI struct {
	Client *tiktok.Client
	Keys   *encryption.KeyProvider
	// Token reads an advertiser's access token (the stored one, decrypted, when nil).
	Token func(ctx context.Context, acc *ent.ConnectedAccount) (string, error)
	// MaxVideoBytes caps the download of the approved video (200 MB when 0).
	MaxVideoBytes int64
	// Download fetches the approved video (a public-only client with a long timeout; RunAds.Fetch
	// when nil).
	Download *http.Client
	// Wait sleeps between the bounded cover reads (time.After when nil; tests return at once).
	Wait func(ctx context.Context, d time.Duration) error
}

func (t *TikTokAPI) token(ctx context.Context, acc *ent.ConnectedAccount) (string, error) {
	if t.Token != nil {
		return t.Token(ctx, acc)
	}
	if acc.TokenCiphertext == "" || t.Keys == nil {
		return "", errors.New("the TikTok ad account needs connecting again")
	}
	return t.Keys.Decrypt(ctx, acc.TokenCiphertext)
}

func (t *TikTokAPI) wait(ctx context.Context, d time.Duration) error {
	if t.Wait != nil {
		return t.Wait(ctx, d)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// tiktokTarget is what planning found for the api mode.
type tiktokTarget struct {
	landing  string
	location string
	smart    bool
	pixel    string
	logoURL  string
	identity string // the account's saved Custom User identity, "" before the first run
}

// TikTokSmartCreativeOn reads ads.tiktok.smart_creative (on unless set to off).
func TikTokSmartCreativeOn(ctx context.Context, db *ent.Client, tid uuid.UUID) bool {
	switch strings.ToLower(svcconfig.Value(ctx, db, tid, KeyTikTokSmartCreative)) {
	case "off", "false", "no", "0":
		return false
	}
	return true
}

// TikTokLocation is the TikTok location id of a country, from ads.tiktok.location_ids over the
// defaults ("" when unknown).
func TikTokLocation(ctx context.Context, db *ent.Client, tid uuid.UUID, country string) string {
	country = strings.ToUpper(strings.TrimSpace(country))
	if v := svcconfig.Value(ctx, db, tid, KeyTikTokLocations); v != "" {
		var m map[string]string
		if json.Unmarshal([]byte(v), &m) == nil {
			for k, id := range m {
				if strings.EqualFold(k, country) && strings.TrimSpace(id) != "" {
					return strings.TrimSpace(id)
				}
			}
		}
	}
	return DefaultTikTokLocations[country]
}

// planTikTokAPI fills the api mode's part of the TikTok plan: where the ad goes, the country,
// Smart Creative, the pixel and what is still missing.
func (h *Handler) planTikTokAPI(ctx context.Context, tid uuid.UUID, pc *planCtx, pp *PlatformPlan, c PlatformChoice) {
	tt := &tiktokTarget{}
	pc.tiktokAPI = tt
	tt.landing = h.landingURLFor(ctx, pc, "tiktok")
	pp.Goal, pp.Link = "clicks to your page", tt.landing
	if tt.landing == "" {
		pp.Setup = append(pp.Setup, PlanStep{Label: "Add your website link to your business profile", Path: "/settings/profile"})
	}
	auto := h.Gate.Has(ctx, tid, adtier.AutoOptimise)
	tt.smart = auto && TikTokSmartCreativeOn(ctx, h.DB, tid)
	if c.SmartCreative != nil && auto {
		tt.smart = *c.SmartCreative
	}
	pp.SmartCreative = &tt.smart
	if !auto {
		pp.Notes = append(pp.Notes, "Smart Creative comes with the "+adtier.LockOf(adtier.AutoOptimise).Plan+" plan.")
	} else if !strings.EqualFold(svcconfig.Value(ctx, h.DB, tid, KeyTikTokTargeting), "off") {
		// No interests or ages are set, so TikTok finds the audience itself (its automatic targeting).
		pp.Notes = append(pp.Notes, "TikTok finds the people most likely to click; no interests or ages limit who sees the ad.")
	}
	pp.Area = wholeCountry
	if pc.area == AreaNear {
		pp.Notes = append(pp.Notes, "TikTok ads made here show in the whole country; to keep them near "+pc.city+", change the location in TikTok Ads Manager.")
	}
	country := countryCodes(pc.tenant)[0]
	if tt.location = TikTokLocation(ctx, h.DB, tid, country); tt.location == "" {
		pp.Blockers = append(pp.Blockers, "TikTok's location id for "+country+" is not set (platform setting "+KeyTikTokLocations+")")
	}
	if acc := pc.tiktok; acc != nil {
		tt.identity = str(acc.Metadata["tiktok_identity_id"])
		if tok, err := h.RunAds.TikTok.token(ctx, acc); err == nil {
			if px, err := h.RunAds.TikTok.Client.Pixels(ctx, tok, acc.ExternalID); err == nil {
				tt.pixel = tiktok.ChoosePixel(px).ID
			}
		}
	}
	tt.logoURL = shareddefaults.Str(pc.tenant, "logo_url")
	if tt.identity == "" && !strings.HasPrefix(tt.logoURL, "https://") && !strings.HasPrefix(tt.logoURL, "http://") {
		pp.Setup = append(pp.Setup, PlanStep{Label: "Add your logo to your business profile (TikTok shows it beside your name on the ad)", Path: "/settings/profile"})
	}
	if tt.smart {
		pp.Notes = append(pp.Notes, "Smart Creative is on: TikTok mixes your ad's texts and calls to action with the video and shows the best mix.")
	}
	if pc.tiktok != nil && tt.pixel == "" {
		pp.Notes = append(pp.Notes, "This TikTok ad account has no pixel, so TikTok counts clicks only. Ads setup can add one.")
	}
}

// tiktokTexts are the ad texts (100 characters, no emoji): the headline, the subline, both
// together and the call to action, from the approved copy only.
func tiktokTexts(pc *planCtx) []string {
	c := pc.version.Copy
	var out []string
	for _, s := range []string{str(c["headline"]), strings.TrimSpace(str(c["headline"]) + " " + str(c["subline"])), str(c["subline"]), str(c["cta"])} {
		s = clip(strings.Join(strings.Fields(noEmoji(s)), " "), 100)
		if s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		out = append(out, clip(noEmoji(pc.tenant.Name), 100))
	}
	return out
}

// noEmoji drops symbols TikTok refuses in ad texts and names.
func noEmoji(s string) string {
	return strings.Map(func(r rune) rune {
		if r > 0xFFFF || unicode.Is(unicode.So, r) || (r >= 0x2600 && r <= 0x27BF) || r == 0xFE0F || r == 0x200D {
			return -1
		}
		return r
	}, s)
}

// tiktokCTAs are the calls to action: Book now for a booking page, else Learn more, then the
// alternatives Smart Creative may try.
func tiktokCTAs(landing string) []string {
	if strings.Contains(landing, "/book/") {
		return []string{"BOOK_NOW", "LEARN_MORE", "CONTACT_US"}
	}
	return []string{"LEARN_MORE", "SIGN_UP", "CONTACT_US"}
}

// requestID is a stable 64-bit number for TikTok's request_id (idempotent for 10 seconds).
func requestID(parts ...string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(strings.Join(parts, "|")))
	return strconv.FormatUint(h.Sum64()>>1, 10)
}

// launchTikTok creates the campaign, ad group, video, identity and ad of one confirmed plan.
func (h *Handler) launchTikTok(ctx context.Context, tid uuid.UUID, pc *planCtx, pp PlatformPlan, runKey string) PlatformResult {
	res := PlatformResult{Platform: "tiktok"}
	api, acc, tt := h.RunAds.TikTok, pc.tiktok, pc.tiktokAPI
	if api == nil || acc == nil || tt == nil {
		res.Status, res.Message = "failed", "the TikTok ad account is not ready"
		return res
	}
	row, err := h.runRow(ctx, tid, pc, pp, runKey, "tiktok")
	if err != nil {
		res.Status, res.Message = "failed", "the campaign could not be recorded"
		return res
	}
	res.CampaignID = row.ID.String()
	st := nested(row.Metadata, "tiktok")
	if str(st["ad_done"]) == "true" {
		res.Status, res.External, res.Message = "created", str(st["campaign_id"]), "The TikTok campaign was already created for this plan."
		return res
	}
	adv := acc.ExternalID
	name := clip("MarketFlow "+noEmoji(firstNonEmpty(str(pc.version.Copy["headline"]), pc.tenant.Name)), 80) + " " + runKey[:8]
	save := func(k, v string) {
		st[k] = v
		h.saveRunRow(ctx, row.ID, "draft", map[string]any{k: v, "name": name, "mode": "api"})
	}
	fail := func(step string, err error) PlatformResult {
		msg := "TikTok did not answer while " + step + "; confirm again to carry on"
		var ae *tiktok.APIError
		if errors.As(err, &ae) {
			msg = "TikTok refused " + step + ": " + ae.Message
		} else if err != nil {
			h.Logger.Warn("tiktok run ads", zap.String("step", step), zap.Error(err))
		}
		h.saveRunRow(ctx, row.ID, CampaignFailed, map[string]any{"error": msg, "name": name, "mode": "api"})
		res.Status, res.Message = "failed", msg
		return res
	}
	tok, err := api.token(ctx, acc)
	if err != nil {
		return fail("reading the ad account", err)
	}

	campaignID := str(st["campaign_id"])
	if campaignID == "" {
		// A campaign made by an earlier try that did not get saved carries the run in its name.
		if list, err := api.Client.ListCampaigns(ctx, adv, tok); err == nil {
			for _, c := range list {
				if c.Name == name && c.OperationStatus != "DELETE" {
					campaignID = c.ID
				}
			}
		} else {
			return fail("listing campaigns", err)
		}
	}
	if campaignID == "" {
		if campaignID, err = api.Client.CreateTrafficCampaign(ctx, tok, adv, name, requestID(runKey, "campaign")); err != nil {
			return fail("the campaign", err)
		}
	}
	save("campaign_id", campaignID)
	res.External = campaignID

	adgroupID := str(st["adgroup_id"])
	if adgroupID == "" {
		if groups, err := api.Client.AdGroups(ctx, tok, adv, campaignID); err == nil && len(groups) > 0 {
			adgroupID = groups[0].ID
		}
	}
	if adgroupID == "" {
		start := h.RunAds.now().UTC().Add(5 * time.Minute)
		spec := tiktok.AdGroupSpec{AdvertiserID: adv, CampaignID: campaignID, Name: name, Budget: float64(pp.AccountTotal),
			Start: start, End: start.AddDate(0, 0, pp.Days), LocationIDs: []string{tt.location}, RequestID: requestID(runKey, "adgroup")}
		if adgroupID, err = api.Client.CreateAdGroup(ctx, tok, spec); err != nil {
			return fail("the ad group", err)
		}
	}
	save("adgroup_id", adgroupID)

	videoID, coverID := str(st["video_id"]), str(st["cover_id"])
	coverURL := ""
	if videoID == "" {
		data, err := h.download(ctx, api.Download, pc.asset.URL, api.MaxVideoBytes)
		if err != nil {
			return fail("downloading the approved video", err)
		}
		up, err := api.Client.UploadVideo(ctx, tok, adv, "marketflow-"+runKey[:12]+".mp4", data)
		if err != nil {
			return fail("the video upload", err)
		}
		videoID, coverURL = up.VideoID, up.CoverURL
		save("video_id", videoID)
	}
	if coverID == "" {
		// TikTok may still be processing the video: read its cover a few times with backoff.
		for i, d := 0, 2*time.Second; coverURL == "" && i < 4; i, d = i+1, d*2 {
			if i > 0 {
				if err := api.wait(ctx, d); err != nil {
					return fail("reading the video cover", err)
				}
			}
			coverURL, _ = api.Client.VideoCover(ctx, tok, adv, videoID)
		}
		if coverURL == "" {
			return fail("reading the video cover", errors.New("no cover yet"))
		}
		if coverID, err = api.Client.UploadImageByURL(ctx, tok, adv, "marketflow-cover-"+runKey[:12]+".jpg", coverURL); err != nil {
			return fail("the video cover", err)
		}
		save("cover_id", coverID)
	}

	identity := firstNonEmpty(str(st["identity_id"]), firstNonEmpty(tt.identity, str(acc.Metadata["tiktok_identity_id"])))
	if identity == "" {
		logo, err := h.fetchImage(ctx, tt.logoURL, 1, 98, 98)
		if err != nil {
			return fail("preparing the logo", err)
		}
		img, err := api.Client.UploadImage(ctx, tok, adv, "marketflow-logo-"+runKey[:12]+".jpg", logo)
		if err != nil {
			return fail("the logo upload", err)
		}
		if identity, err = api.Client.CreateIdentity(ctx, tok, adv, clip(noEmoji(pc.tenant.Name), 100), img); err != nil {
			return fail("the ad identity", err)
		}
		h.keepIdentity(ctx, acc, identity)
	}
	save("identity_id", identity)

	spec := tiktok.AdSpec{AdvertiserID: adv, AdgroupID: adgroupID, Name: name, IdentityID: identity, VideoID: videoID, CoverID: coverID,
		Texts: tiktokTexts(pc), CTAs: tiktokCTAs(tt.landing), LandingURL: tt.landing, DisplayName: clip(noEmoji(pc.tenant.Name), 40), PixelID: tt.pixel}
	if tt.smart {
		err = api.Client.CreateSmartAd(ctx, tok, spec)
	} else {
		var ids []string
		if ids, err = api.Client.CreateAd(ctx, tok, spec); err == nil && len(ids) > 0 {
			save("ad_id", ids[0])
		}
	}
	if err != nil {
		return fail("the ad", err)
	}
	status := ""
	if groups, err := api.Client.AdGroups(ctx, tok, adv, campaignID); err == nil {
		for _, g := range groups {
			if g.ID == adgroupID {
				status = firstNonEmpty(g.SecondaryStatus, g.OperationStatus)
			}
		}
	}
	h.saveRunRow(ctx, row.ID, CampaignActive, map[string]any{"ad_done": "true", "smart_creative": tt.smart, "adgroup_status": status,
		"advertiser_id": adv, "name": name, "created_at": h.RunAds.now().UTC().Format(time.RFC3339)})
	res.Status = "created"
	res.Message = "TikTok campaign created. TikTok reviews the ad, usually within a day, and it runs once the ad account has funds."
	if status != "" {
		res.Message += " TikTok's status: " + humanStatus(status) + "."
	}
	return res
}

func humanStatus(s string) string {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "ADGROUP_STATUS_"), "STATUS_")
	return strings.ToLower(strings.ReplaceAll(s, "_", " "))
}

// keepIdentity saves the Custom User identity on the connection, so later runs reuse it.
func (h *Handler) keepIdentity(ctx context.Context, acc *ent.ConnectedAccount, id string) {
	// Only this key is written: a spending limit saved on the account meanwhile stays.
	if err := googleads.PatchMetadata(ctx, h.DB, acc.ID, map[string]any{"tiktok_identity_id": id}); err != nil {
		h.Logger.Warn("tiktok identity not kept", zap.Error(err))
		return
	}
	if acc.Metadata == nil {
		acc.Metadata = map[string]any{}
	}
	acc.Metadata["tiktok_identity_id"] = id
}

// download reads a public file up to max bytes (200 MB when 0).
func (h *Handler) download(ctx context.Context, hc *http.Client, src string, max int64) ([]byte, error) {
	if max <= 0 {
		max = 200 << 20
	}
	if hc == nil {
		hc = h.RunAds.Fetch
	}
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Minute}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the video answered %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("the video is larger than %d MB", max>>20)
	}
	return b, nil
}
