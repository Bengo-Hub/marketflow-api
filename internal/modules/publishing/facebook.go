package publishing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

// FacebookReels posts a reel to a Facebook Page (Graph meta.GraphVersion, Reels publishing guide):
//  1. POST /{page-id}/video_reels upload_phase=start, which returns video_id and upload_url;
//  2. POST {upload_url} with the file_url header, so Meta pulls the public file and no bytes
//     pass through the pod (the offset and file_size headers say where to resume);
//  3. POST /{page-id}/video_reels upload_phase=finish video_state=PUBLISHED with is_ai_generated;
//  4. GET /{video-id}?fields=status until publishing completes or fails.
type FacebookReels struct {
	Graph string // meta.GraphURL
	HTTP  *http.Client
	// Logger takes what went wrong after a post was already live.
	Logger *zap.Logger
}

// NewFacebookReels uses the platform Graph version (meta.GraphURL).
func NewFacebookReels(graphBase string) *FacebookReels {
	return &FacebookReels{Graph: strings.TrimSuffix(graphBase, "/"), HTTP: &http.Client{Timeout: 60 * time.Second}, Logger: zap.NewNop()}
}

// WithLogger logs to logger.
func (f *FacebookReels) WithLogger(logger *zap.Logger) *FacebookReels {
	f.Logger = logger.Named("publishing.facebook")
	return f
}

// WithProof signs every Graph call with appsecret_proof (needed once "Require app secret" is on
// in the Meta app); secret is meta.PlatformSecret in production.
func (f *FacebookReels) WithProof(secret meta.SecretSource) *FacebookReels {
	f.HTTP.Transport = meta.NewProofTransport(f.HTTP.Transport, secret)
	return f
}

func (*FacebookReels) Platform() string { return Facebook }

func (f *FacebookReels) Start(ctx context.Context, a Account, _ Video, _ Post) (UploadState, error) {
	var out struct {
		VideoID   string `json:"video_id"`
		UploadURL string `json:"upload_url"`
	}
	form := url.Values{"upload_phase": {"start"}, "access_token": {a.Token}}
	if err := f.postForm(ctx, f.Graph+"/"+url.PathEscape(a.ExternalID)+"/video_reels", form, &out); err != nil {
		return UploadState{}, fmt.Errorf("facebook start: %w", err)
	}
	if out.VideoID == "" || out.UploadURL == "" {
		return UploadState{}, fmt.Errorf("facebook start: no video_id or upload_url in the answer")
	}
	return UploadState{SessionURI: out.UploadURL, ExternalID: out.VideoID}, nil
}

func (f *FacebookReels) Upload(ctx context.Context, a Account, v Video, st UploadState) (UploadState, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, st.SessionURI, nil)
	if err != nil {
		return st, err
	}
	// A hosted file (Reels and Instagram publishing guides, "upload a hosted file"): Meta pulls
	// file_url itself, so only Authorization and file_url go. offset and file_size belong to the
	// local-bytes upload; sent with file_url and an empty body they were refused with 422, and no
	// Facebook or Instagram video was ever posted (2026-12-04 Codevertex posts).
	req.Header.Set("Authorization", "OAuth "+a.Token)
	req.Header.Set("file_url", v.URL)
	var out struct {
		Success bool `json:"success"`
	}
	if err := f.do(req, &out); err != nil {
		if !metaCouldNotFetch(err) {
			return st, fmt.Errorf("facebook upload: %w", err)
		}
		// Meta could not pull the file (2026-12-05: our media host's robots.txt, Cloudflare's
		// managed AI-bot list, blocks meta-externalagent), so we send the bytes ourselves to the
		// same upload session (the local-file upload of the same guides).
		return f.uploadBytes(ctx, a, v, st)
	}
	if !out.Success {
		return st, fmt.Errorf("facebook upload: not accepted")
	}
	st.Offset = v.Bytes
	return st, nil
}

// maxUploadBytes caps a video we send to Meta ourselves (Reels allow 1 GB; ours are far smaller).
const maxUploadBytes = 1 << 30

// metaCouldNotFetch reports a hosted-file upload Meta refused because it could not download the
// file (blocked by robots.txt, a 403 or 404 from our host).
func metaCouldNotFetch(err error) bool {
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "fileurlprocessingerror") || strings.Contains(m, "unable to fetch media") || strings.Contains(m, "robots.txt")
}

// uploadBytes reads the video from our storage and posts its bytes to the upload session with
// offset 0 and file_size, as the guides' local-file upload does.
func (f *FacebookReels) uploadBytes(ctx context.Context, a Account, v Video, st UploadState) (UploadState, error) {
	client := &http.Client{Timeout: 10 * time.Minute, Transport: f.HTTP.Transport}
	get, err := http.NewRequestWithContext(ctx, http.MethodGet, v.URL, nil)
	if err != nil {
		return st, err
	}
	// Our own storage: a plain client, never the Graph proof transport.
	src, err := (&http.Client{Timeout: 10 * time.Minute}).Do(get)
	if err != nil {
		return st, fmt.Errorf("facebook upload: read the video: %w", err)
	}
	defer src.Body.Close()
	if src.StatusCode != http.StatusOK {
		return st, fmt.Errorf("facebook upload: read the video: status %d", src.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(src.Body, maxUploadBytes+1))
	if err != nil {
		return st, fmt.Errorf("facebook upload: read the video: %w", err)
	}
	if len(data) == 0 || len(data) > maxUploadBytes {
		return st, fmt.Errorf("facebook upload: the video is empty or over 1 GB")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, st.SessionURI, bytes.NewReader(data))
	if err != nil {
		return st, err
	}
	req.Header.Set("Authorization", "OAuth "+a.Token)
	req.Header.Set("offset", "0")
	req.Header.Set("file_size", strconv.Itoa(len(data)))
	req.Header.Set("Content-Type", "application/octet-stream")
	var out struct {
		Success bool `json:"success"`
	}
	up := &FacebookReels{Graph: f.Graph, HTTP: client}
	if err := up.do(req, &out); err != nil {
		return st, fmt.Errorf("facebook upload (bytes): %w", err)
	}
	if !out.Success {
		return st, fmt.Errorf("facebook upload (bytes): not accepted")
	}
	st.Offset = int64(len(data))
	return st, nil
}

func (f *FacebookReels) Finish(ctx context.Context, a Account, p Post, st UploadState) (UploadState, error) {
	form := url.Values{
		"upload_phase":    {"finish"},
		"video_id":        {st.ExternalID},
		"video_state":     {"PUBLISHED"},
		"description":     {p.Caption},
		"is_ai_generated": {strconv.FormatBool(p.AIGenerated)},
		"access_token":    {a.Token},
	}
	var out struct {
		Success bool `json:"success"`
	}
	if err := f.postForm(ctx, f.Graph+"/"+url.PathEscape(a.ExternalID)+"/video_reels", form, &out); err != nil {
		return st, fmt.Errorf("facebook finish: %w", err)
	}
	if !out.Success {
		return st, fmt.Errorf("facebook finish: not accepted")
	}
	return st, nil
}

func (f *FacebookReels) Status(ctx context.Context, a Account, st UploadState) (Result, error) {
	u := f.Graph + "/" + url.PathEscape(st.ExternalID) + "?fields=status,permalink_url&access_token=" + url.QueryEscape(a.Token)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return Result{}, err
	}
	var out struct {
		Status struct {
			VideoStatus     string `json:"video_status"`
			PublishingPhase struct {
				Status        string `json:"status"`
				PublishStatus string `json:"publish_status"`
			} `json:"publishing_phase"`
			ProcessingPhase struct {
				Status string `json:"status"`
				Errors []struct {
					Message string `json:"message"`
				} `json:"errors"`
			} `json:"processing_phase"`
		} `json:"status"`
		PermalinkURL string `json:"permalink_url"`
	}
	if err := f.do(req, &out); err != nil {
		return Result{}, fmt.Errorf("facebook status: %w", err)
	}
	s := out.Status
	switch {
	case s.VideoStatus == "error" || s.VideoStatus == "upload_failed" || s.VideoStatus == "expired" ||
		s.ProcessingPhase.Status == "error" || s.PublishingPhase.Status == "error":
		msg := "Facebook could not process the video"
		if len(s.ProcessingPhase.Errors) > 0 {
			msg = s.ProcessingPhase.Errors[0].Message
		}
		return Result{Done: true, Error: msg, ExternalID: st.ExternalID}, nil
	case s.PublishingPhase.PublishStatus == "published" || s.PublishingPhase.Status == "completed":
		link := out.PermalinkURL
		if link != "" && !strings.HasPrefix(link, "http") {
			link = "https://www.facebook.com" + link
		}
		return Result{Done: true, Published: true, ExternalID: st.ExternalID, Permalink: link}, nil
	}
	return Result{ExternalID: st.ExternalID}, nil
}

// PostPhoto posts a picture to the Page in one call (Graph API, POST /{page-id}/photos with url
// and caption; Meta pulls the public file), then sets the AI label on the post (POST /{post-id}
// is_ai_generated, since v27.0) and reads its permalink. The post is live by then, so a label or a
// permalink that fails is logged and never makes the job post again.
func (f *FacebookReels) PostPhoto(ctx context.Context, a Account, v Video, p Post) (Result, error) {
	form := url.Values{"url": {v.URL}, "caption": {p.Caption}, "published": {"true"}, "access_token": {a.Token}}
	var out struct {
		ID     string `json:"id"`
		PostID string `json:"post_id"`
	}
	if err := f.postForm(ctx, f.Graph+"/"+url.PathEscape(a.ExternalID)+"/photos", form, &out); err != nil {
		return Result{}, fmt.Errorf("facebook photo: %w", err)
	}
	id := out.PostID
	if id == "" {
		id = out.ID
	}
	if id == "" {
		return Result{}, fmt.Errorf("facebook photo: no post id in the answer")
	}
	if p.AIGenerated {
		if err := f.labelAI(ctx, a, id); err != nil {
			f.Logger.Warn("facebook photo is live without its AI label", zap.String("post", id), zap.Error(err))
		}
	}
	res := Result{Done: true, Published: true, ExternalID: id}
	u := f.Graph + "/" + url.PathEscape(id) + "?fields=permalink_url&access_token=" + url.QueryEscape(a.Token)
	if req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil); err == nil {
		var link struct {
			PermalinkURL string `json:"permalink_url"`
		}
		if f.do(req, &link) == nil {
			res.Permalink = link.PermalinkURL
			if res.Permalink != "" && !strings.HasPrefix(res.Permalink, "http") {
				res.Permalink = "https://www.facebook.com" + res.Permalink
			}
		}
	}
	return res, nil
}

// labelAI marks a published post as AI made, asking once more when the first call fails.
func (f *FacebookReels) labelAI(ctx context.Context, a Account, postID string) error {
	form := url.Values{"is_ai_generated": {"true"}, "access_token": {a.Token}}
	var out struct {
		Success bool `json:"success"`
	}
	u := f.Graph + "/" + url.PathEscape(postID)
	if f.postForm(ctx, u, form, &out) == nil {
		return nil
	}
	return f.postForm(ctx, u, form, &out)
}

func (f *FacebookReels) postForm(ctx context.Context, u string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return f.do(req, out)
}

// do sends the request and decodes the JSON answer; a Graph error becomes the error text.
func (f *FacebookReels) do(req *http.Request, out any) error {
	resp, err := f.HTTP.Do(req)
	if err != nil {
		return meta.WithoutAddress(err) // stored on the post and shown to the owner
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		var ge struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				// UserMsg is Meta's plain explanation, when it sends one (the message may be "Fatal").
				UserMsg string `json:"error_user_msg"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &ge) == nil && ge.Error.Message != "" {
			msg := ge.Error.Message
			if ge.Error.UserMsg != "" && ge.Error.UserMsg != msg {
				msg += " (" + ge.Error.UserMsg + ")"
			}
			return fmt.Errorf("%d %s: %s", resp.StatusCode, ge.Error.Type, msg)
		}
		// rupload.facebook.com answers {"debug_info":{"type":...,"message":...}}.
		var ru struct {
			DebugInfo struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"debug_info"`
		}
		if json.Unmarshal(body, &ru) == nil && ru.DebugInfo.Message != "" {
			return fmt.Errorf("%d %s: %s", resp.StatusCode, ru.DebugInfo.Type, ru.DebugInfo.Message)
		}
		if text := strings.TrimSpace(string(body)); text != "" {
			if len(text) > 300 {
				text = text[:300]
			}
			return fmt.Errorf("status %d: %s", resp.StatusCode, text)
		}
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return json.Unmarshal(body, out)
}
