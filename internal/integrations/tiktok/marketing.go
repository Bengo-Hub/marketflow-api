package tiktok

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Marketing API calls Run ads makes once TikTok approves the app (run_ads.tiktok_mode = api).
// Request shapes follow TikTok API for Business v1.3 (business-api.tiktok.com/portal/docs, read
// 2026-12-01; plan section M): a TRAFFIC campaign with no campaign budget, one ad group holding
// the lifetime budget over the run, the approved video uploaded to the ad account, and one ad
// (or a Smart Creative ad when ads.tiktok.smart_creative is on).

// NewClientTimeout is NewClient with another request timeout (video uploads need minutes).
func NewClientTimeout(d time.Duration) *Client {
	c := NewClient()
	c.httpClient = &http.Client{Timeout: d}
	return c
}

// ScheduleLayout is TikTok's schedule time format, always UTC+0.
const ScheduleLayout = "2006-01-02 15:04:05"

// CreateTrafficCampaign makes a TRAFFIC campaign without a campaign budget
// (BUDGET_MODE_INFINITE), so the ad group's lifetime budget is the only one. requestID makes a
// retry within 10 seconds a no-op on TikTok's side.
func (c *Client) CreateTrafficCampaign(ctx context.Context, token, advertiserID, name, requestID string) (string, error) {
	body := map[string]any{
		"advertiser_id":  advertiserID,
		"campaign_name":  name,
		"objective_type": "TRAFFIC",
		"budget_mode":    "BUDGET_MODE_INFINITE",
	}
	if requestID != "" {
		body["request_id"] = requestID
	}
	var out struct {
		CampaignID string `json:"campaign_id"`
	}
	if err := c.call(ctx, http.MethodPost, "/campaign/create/", token, nil, body, &out); err != nil {
		return "", err
	}
	if out.CampaignID == "" {
		return "", fmt.Errorf("tiktok returned no campaign_id")
	}
	return out.CampaignID, nil
}

// AdGroupSpec is one website traffic ad group with a lifetime budget.
type AdGroupSpec struct {
	AdvertiserID string
	CampaignID   string
	Name         string
	// Budget is the lifetime budget in the ad account's currency (BUDGET_MODE_TOTAL).
	Budget      float64
	Start, End  time.Time
	LocationIDs []string
	RequestID   string
}

// Body is the /adgroup/create/ request, as TikTok's own example for a website ad group: automatic
// placement, CLICK on CPC with no bid cap, smooth pacing, lifetime budget on a start and end.
func (s AdGroupSpec) Body() map[string]any {
	b := map[string]any{
		"advertiser_id":       s.AdvertiserID,
		"campaign_id":         s.CampaignID,
		"adgroup_name":        s.Name,
		"promotion_type":      "WEBSITE",
		"placement_type":      "PLACEMENT_TYPE_AUTOMATIC",
		"location_ids":        s.LocationIDs,
		"budget_mode":         "BUDGET_MODE_TOTAL",
		"budget":              s.Budget,
		"schedule_type":       "SCHEDULE_START_END",
		"schedule_start_time": s.Start.UTC().Format(ScheduleLayout),
		"schedule_end_time":   s.End.UTC().Format(ScheduleLayout),
		"optimization_goal":   "CLICK",
		"billing_event":       "CPC",
		"bid_type":            "BID_TYPE_NO_BID",
		"pacing":              "PACING_MODE_SMOOTH",
		"operation_status":    "ENABLE",
	}
	if s.RequestID != "" {
		b["request_id"] = s.RequestID
	}
	return b
}

// CreateAdGroup makes the ad group and returns its id.
func (c *Client) CreateAdGroup(ctx context.Context, token string, s AdGroupSpec) (string, error) {
	var out struct {
		AdgroupID string `json:"adgroup_id"`
	}
	if err := c.call(ctx, http.MethodPost, "/adgroup/create/", token, nil, s.Body(), &out); err != nil {
		return "", err
	}
	if out.AdgroupID == "" {
		return "", fmt.Errorf("tiktok returned no adgroup_id")
	}
	return out.AdgroupID, nil
}

// AdGroupState is an ad group's delivery state.
type AdGroupState struct {
	ID              string `json:"adgroup_id"`
	OperationStatus string `json:"operation_status"`
	SecondaryStatus string `json:"secondary_status"`
}

// AdGroups reads a campaign's ad groups and their delivery status.
func (c *Client) AdGroups(ctx context.Context, token, advertiserID, campaignID string) ([]AdGroupState, error) {
	f, _ := json.Marshal(map[string]any{"campaign_ids": []string{campaignID}})
	var out struct {
		List []AdGroupState `json:"list"`
	}
	err := c.call(ctx, http.MethodGet, "/adgroup/get/", token, url.Values{"advertiser_id": {advertiserID}, "filtering": {string(f)},
		"fields": {`["adgroup_id","operation_status","secondary_status"]`}}, nil, &out)
	return out.List, err
}

// UploadedVideo is what /file/video/ad/upload/ returned for the one video.
type UploadedVideo struct {
	VideoID  string `json:"video_id"`
	CoverURL string `json:"video_cover_url"`
}

// UploadVideo sends the video file (UPLOAD_BY_FILE, multipart with its MD5 as video_signature;
// UPLOAD_BY_URL is advised only under 10 MB). fileName must be new in the ad account.
func (c *Client) UploadVideo(ctx context.Context, token, advertiserID, fileName string, data []byte) (UploadedVideo, error) {
	sum := md5.Sum(data)
	var out []UploadedVideo // TikTok answers an array holding one object
	err := c.multipart(ctx, "/file/video/ad/upload/", token, map[string]string{
		"advertiser_id": advertiserID, "file_name": fileName, "upload_type": "UPLOAD_BY_FILE",
		"video_signature": hex.EncodeToString(sum[:]),
	}, "video_file", fileName, data, &out)
	if err != nil {
		return UploadedVideo{}, err
	}
	if len(out) == 0 || out[0].VideoID == "" {
		return UploadedVideo{}, fmt.Errorf("tiktok returned no video_id")
	}
	return out[0], nil
}

// VideoCover reads a video's cover URL, which the upload may leave out while TikTok still
// processes the file.
func (c *Client) VideoCover(ctx context.Context, token, advertiserID, videoID string) (string, error) {
	ids, _ := json.Marshal([]string{videoID})
	var out struct {
		List []UploadedVideo `json:"list"`
	}
	if err := c.call(ctx, http.MethodGet, "/file/video/ad/info/", token, url.Values{"advertiser_id": {advertiserID}, "video_ids": {string(ids)}}, nil, &out); err != nil {
		return "", err
	}
	if len(out.List) == 0 {
		return "", nil
	}
	return out.List[0].CoverURL, nil
}

// UploadImageByURL stores an image (the video cover) in the ad account and returns its id.
func (c *Client) UploadImageByURL(ctx context.Context, token, advertiserID, fileName, imageURL string) (string, error) {
	var out struct {
		ImageID string `json:"image_id"`
	}
	err := c.call(ctx, http.MethodPost, "/file/image/ad/upload/", token, nil, map[string]any{
		"advertiser_id": advertiserID, "file_name": fileName, "upload_type": "UPLOAD_BY_URL", "image_url": imageURL}, &out)
	if err == nil && out.ImageID == "" {
		err = fmt.Errorf("tiktok returned no image_id")
	}
	return out.ImageID, err
}

// UploadImage sends an image file (UPLOAD_BY_FILE with its MD5 as image_signature).
func (c *Client) UploadImage(ctx context.Context, token, advertiserID, fileName string, data []byte) (string, error) {
	sum := md5.Sum(data)
	var out struct {
		ImageID string `json:"image_id"`
	}
	err := c.multipart(ctx, "/file/image/ad/upload/", token, map[string]string{
		"advertiser_id": advertiserID, "file_name": fileName, "upload_type": "UPLOAD_BY_FILE",
		"image_signature": hex.EncodeToString(sum[:]),
	}, "image_file", fileName, data, &out)
	if err == nil && out.ImageID == "" {
		err = fmt.Errorf("tiktok returned no image_id")
	}
	return out.ImageID, err
}

// CreateIdentity makes a Custom User identity (the name and square avatar the ad shows).
func (c *Client) CreateIdentity(ctx context.Context, token, advertiserID, displayName, imageID string) (string, error) {
	var out struct {
		IdentityID string `json:"identity_id"`
	}
	err := c.call(ctx, http.MethodPost, "/identity/create/", token, nil, map[string]any{
		"advertiser_id": advertiserID, "display_name": displayName, "image_uri": imageID}, &out)
	if err == nil && out.IdentityID == "" {
		err = fmt.Errorf("tiktok returned no identity_id")
	}
	return out.IdentityID, err
}

// AdSpec is one single video ad.
type AdSpec struct {
	AdvertiserID string
	AdgroupID    string
	Name         string
	IdentityID   string
	VideoID      string
	CoverID      string
	// Texts are the ad texts: a manual ad takes the first, a Smart Creative ad up to five.
	Texts []string
	// CTAs are call to action enums: a manual ad takes the first, Smart Creative up to three.
	CTAs        []string
	LandingURL  string
	DisplayName string
	PixelID     string
}

// ManualBody is the /ad/create/ request (TikTok's single video example with a Custom User
// identity); the pixel, when the account has one, tracks what visitors do on the page.
func (s AdSpec) ManualBody() map[string]any {
	cr := map[string]any{
		"ad_name":          s.Name,
		"identity_type":    "CUSTOMIZED_USER",
		"identity_id":      s.IdentityID,
		"ad_format":        "SINGLE_VIDEO",
		"video_id":         s.VideoID,
		"image_ids":        []string{s.CoverID},
		"ad_text":          first(s.Texts),
		"call_to_action":   first(s.CTAs),
		"landing_page_url": s.LandingURL,
	}
	if s.DisplayName != "" {
		cr["display_name"] = s.DisplayName
	}
	if s.PixelID != "" {
		cr["tracking_pixel_id"] = s.PixelID
	}
	return map[string]any{"advertiser_id": s.AdvertiserID, "adgroup_id": s.AdgroupID, "creatives": []any{cr}}
}

// SmartBody is the /ad/aco/create/ request: Smart Creative combines the texts and calls to
// action with the video and delivers the best mix (titles 1 to 5, calls to action 1 to 3, no
// duplicates).
func (s AdSpec) SmartBody() map[string]any {
	titles := []map[string]string{}
	for _, t := range upTo(s.Texts, 5) {
		titles = append(titles, map[string]string{"title": t})
	}
	ctas := []map[string]string{}
	for _, c := range upTo(s.CTAs, 3) {
		ctas = append(ctas, map[string]string{"call_to_action": c})
	}
	common := map[string]any{
		"ad_name":           s.Name,
		"identity_type":     "CUSTOMIZED_USER",
		"identity_id":       s.IdentityID,
		"is_smart_creative": true,
	}
	if s.PixelID != "" {
		common["tracking_info"] = map[string]any{"tracking_pixel_id": s.PixelID}
	}
	return map[string]any{
		"advertiser_id": s.AdvertiserID,
		"adgroup_id":    s.AdgroupID,
		"media_info_list": []any{map[string]any{"media_info": map[string]any{
			"video_info": map[string]any{"video_id": s.VideoID},
			"image_info": []any{map[string]any{"web_uri": s.CoverID}},
		}}},
		"title_list":          titles,
		"call_to_action_list": ctas,
		"landing_page_urls":   []any{map[string]any{"landing_page_url": s.LandingURL}},
		"common_material":     common,
	}
}

// CreateAd makes the manual ad and returns its ids.
func (c *Client) CreateAd(ctx context.Context, token string, s AdSpec) ([]string, error) {
	var out struct {
		AdIDs []string `json:"ad_ids"`
	}
	err := c.call(ctx, http.MethodPost, "/ad/create/", token, nil, s.ManualBody(), &out)
	return out.AdIDs, err
}

// CreateSmartAd makes the Smart Creative ad. TikTok returns no ad id (its answer echoes the
// request while it builds the combinations).
func (c *Client) CreateSmartAd(ctx context.Context, token string, s AdSpec) error {
	return c.call(ctx, http.MethodPost, "/ad/aco/create/", token, nil, s.SmartBody(), nil)
}

func (c *Client) multipart(ctx context.Context, path, token string, fields map[string]string, fileField, fileName string, data []byte, out any) error {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			return err
		}
	}
	fw, err := w.CreateFormFile(fileField, fileName)
	if err != nil {
		return err
	}
	if _, err := fw.Write(data); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Access-Token", token)
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var env tiktokResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&env); err != nil {
		return fmt.Errorf("decode tiktok response: %w", err)
	}
	if env.Code != 0 {
		return &APIError{Code: env.Code, Message: env.Message}
	}
	if out == nil || len(env.Data) == 0 {
		return nil
	}
	return json.Unmarshal(env.Data, out)
}

func first(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return v[0]
}

// upTo keeps the first n distinct non-empty values (TikTok refuses duplicates).
func upTo(v []string, n int) []string {
	out, seen := []string{}, map[string]bool{}
	for _, s := range v {
		k := strings.ToLower(strings.TrimSpace(s))
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, strings.TrimSpace(s))
		if len(out) == n {
			break
		}
	}
	return out
}
