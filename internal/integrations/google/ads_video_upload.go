package google

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Videos sent straight to Google Ads (owner, 2026-12-28: videos always filled to Google's advice).
// Google keeps the file as an unlisted video on a YouTube channel it manages for the ads account, so
// the business needs no channel of its own. Once processed the video has an id that goes into an asset
// group like any other YouTube video.
// https://developers.google.com/google-ads/api/docs/assets/upload-videos

// States of an uploaded video. The others Google names are PENDING and UPLOADED (on their way),
// FAILED, REJECTED and UNAVAILABLE (over).
const (
	VideoPending   = "PENDING"
	VideoUploaded  = "UPLOADED"
	VideoProcessed = "PROCESSED"
)

// VideoUpload is one video file sent to Google Ads.
type VideoUpload struct {
	Resource string // customers/{customer}/youTubeVideoUploads/{id}
	VideoID  string // the YouTube id, "" until Google has it
	State    string
}

// Waiting says Google has not finished with the video yet.
func (v VideoUpload) Waiting() bool {
	return v.State == VideoPending || v.State == VideoUploaded || v.State == ""
}

// videoText is a title or description Google takes: no < or >, at most max characters.
func videoText(s string, max int) string {
	s = strings.TrimSpace(strings.NewReplacer("<", "", ">", "").Replace(s))
	if utf8.RuneCountInString(s) > max {
		s = strings.TrimSpace(string([]rune(s)[:max]))
	}
	return s
}

// UploadVideo sends one video file (size bytes, read once from file) and answers its resource name.
// The bytes are streamed, so the caller's context is the only limit on how long it may take. Read the
// account first with the same caller: this call does not renew a refused sign-in.
func (a Ads) UploadVideo(ctx context.Context, customerID, title, description string, size int64, file io.Reader) (string, error) {
	if size <= 0 || file == nil {
		return "", errors.New("google ads: a video without bytes")
	}
	cid := CustomerDigits(customerID)
	up := map[string]any{"video_title": cmp.Or(videoText(title, 100), "Video"), "video_privacy": "UNLISTED"}
	if d := videoText(description, 5000); d != "" {
		up["video_description"] = d
	}
	body, err := json.Marshal(map[string]any{"customer_id": cid, "you_tube_video_upload": up})
	if err != nil {
		return "", err
	}
	base := a.Base
	if base == "" {
		base = AdsAPIBase
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/resumable/upload/"+a.Version+"/customers/"+cid+"/youTubeVideoUploads:create", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if a.LoginCustomerID != "" {
		req.Header.Set("login-customer-id", a.LoginCustomerID)
	}
	req.Header.Set("X-Goog-Upload-Protocol", "resumable")
	req.Header.Set("X-Goog-Upload-Command", "start")
	req.Header.Set("X-Goog-Upload-Header-Content-Length", strconv.FormatInt(size, 10))
	head, _, err := a.sendUpload(req)
	if err != nil {
		return "", err
	}
	to := head.Get("X-Goog-Upload-Url")
	// The file and the access token go to Google only.
	if u, perr := url.Parse(to); perr != nil || to == "" || (!strings.HasPrefix(to, base+"/") && (u.Scheme != "https" || !strings.HasSuffix(u.Hostname(), ".googleapis.com"))) {
		return "", errors.New("google ads: no upload address in the answer")
	}
	put, err := http.NewRequestWithContext(ctx, http.MethodPut, to, io.LimitReader(file, size))
	if err != nil {
		return "", err
	}
	put.ContentLength = size
	put.Header.Set("Content-Type", "application/octet-stream")
	put.Header.Set("X-Goog-Upload-Offset", "0")
	put.Header.Set("X-Goog-Upload-Command", "upload, finalize")
	_, data, err := a.sendUpload(put)
	if err != nil {
		return "", err
	}
	var out struct {
		ResourceName string `json:"resourceName"`
	}
	if json.Unmarshal(data, &out) != nil || out.ResourceName == "" {
		return "", errors.New("google ads: the upload has no name in the answer")
	}
	return out.ResourceName, nil
}

// sendUpload sends one request of an upload without the client's time limit, which is meant for short
// calls.
func (a Ads) sendUpload(req *http.Request) (http.Header, []byte, error) {
	req.Header.Set("Authorization", "Bearer "+a.signIn.current(a.AccessToken))
	hc := http.Client{}
	if a.HTTP != nil {
		hc.Transport = a.HTTP.Transport
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return nil, nil, adsRefusal(resp.StatusCode, data)
	}
	return resp.Header, data, nil
}

// VideoUploads reads the state of uploads by resource name. One Google no longer knows is missing.
func (a Ads) VideoUploads(ctx context.Context, customerID string, resources []string) (map[string]VideoUpload, error) {
	out := map[string]VideoUpload{}
	if len(resources) == 0 {
		return out, nil
	}
	quoted := make([]string, len(resources))
	for i, r := range resources {
		quoted[i] = "'" + strings.ReplaceAll(r, "'", "") + "'"
	}
	rows, err := a.search(ctx, customerID, "SELECT you_tube_video_upload.resource_name, you_tube_video_upload.video_id, you_tube_video_upload.state "+
		"FROM you_tube_video_upload WHERE you_tube_video_upload.resource_name IN ("+strings.Join(quoted, ", ")+")")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		m, _ := r["youTubeVideoUpload"].(map[string]any)
		v := VideoUpload{}
		v.Resource, _ = m["resourceName"].(string)
		v.VideoID, _ = m["videoId"].(string)
		v.State, _ = m["state"].(string)
		if v.Resource != "" {
			out[v.Resource] = v
		}
	}
	return out, nil
}

// RemoveVideoUpload deletes an uploaded video from the account's library and from YouTube.
func (a Ads) RemoveVideoUpload(ctx context.Context, customerID, resource string) error {
	return a.do(ctx, http.MethodPost, "/customers/"+CustomerDigits(customerID)+"/youTubeVideoUploads:remove",
		map[string]any{"resourceNames": []string{resource}}, nil)
}
