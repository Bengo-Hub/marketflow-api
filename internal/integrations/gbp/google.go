package gbp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Google's Business Profile hosts (references read 2026-12-08 and 2026-12-20): Account Management
// v1, Business Information v1, My Business v4 (reviews, posts, photos), Notifications v1 and
// Business Profile Performance v1.
const (
	accountMgmtBase   = "https://mybusinessaccountmanagement.googleapis.com/v1"
	businessInfoBase  = "https://mybusinessbusinessinformation.googleapis.com/v1"
	myBusinessV4Base  = "https://mybusiness.googleapis.com/v4"
	notificationsBase = "https://mybusinessnotifications.googleapis.com/v1"
	performanceBase   = "https://businessprofileperformance.googleapis.com/v1"
)

// locationReadMask is what the presence profile and the optimiser compare and merge.
const locationReadMask = "name,title,profile,regularHours,specialHours,phoneNumbers,websiteUri,categories,serviceItems,openInfo,metadata"

// Hosts are the Google hosts the API calls. The zero value is Google's own; tests set a fake.
type Hosts struct {
	AccountMgmt, BusinessInfo, V4, Notifications, Performance string
}

func (h Hosts) or(v, def string) string {
	if v != "" {
		return strings.TrimSuffix(v, "/")
	}
	return def
}

// API makes Business Profile calls with an access token the caller already holds.
type API struct {
	HTTP  *http.Client
	Hosts Hosts
}

// APIError is a Google refusal, typed so the approval case, a busy API and everything else can
// be told apart.
type APIError struct {
	StatusCode int
	Status     string // PERMISSION_DENIED, RESOURCE_EXHAUSTED, ...
	Message    string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("google api %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("google api returned status %d", e.StatusCode)
}

// DisabledAPI names the Business Profile API switched off in the platform's Cloud project
// (a 403 SERVICE_DISABLED), so the connect can say which one a platform admin must enable,
// which is a different fix from waiting on Google's approval.
func DisabledAPI(err error) (string, bool) {
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusForbidden {
		return "", false
	}
	m := strings.ToLower(ae.Message)
	if ae.Status != "SERVICE_DISABLED" && !strings.Contains(m, "has not been used") && !strings.Contains(m, "is disabled") {
		return "", false
	}
	for _, f := range strings.FieldsFunc(m, func(r rune) bool { return r == '/' || r == ' ' || r == '?' }) {
		if strings.HasSuffix(f, ".googleapis.com") {
			return f, true
		}
	}
	return "a Business Profile API", true
}

// isNotApproved is Google refusing because the Cloud project has no Business Profile API access
// yet: the API is not enabled, or its quota is 0 until Google approves the request.
func isNotApproved(err error) bool {
	var ae *APIError
	if !errors.As(err, &ae) {
		return false
	}
	m := strings.ToLower(ae.Message)
	switch {
	case ae.StatusCode == http.StatusForbidden && (ae.Status == "SERVICE_DISABLED" ||
		strings.Contains(m, "has not been used") || strings.Contains(m, "is disabled")):
		return true
	case ae.StatusCode == http.StatusTooManyRequests && strings.Contains(m, "quota") &&
		(strings.Contains(m, "limit: 0") || strings.Contains(m, "limit '0'") || strings.Contains(m, "of 0")):
		return true
	}
	return false
}

func (a API) client() *http.Client {
	if a.HTTP != nil {
		return a.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// once makes one authenticated call and decodes a JSON answer into out.
func (a API) once(ctx context.Context, token, method, u string, body []byte, out any) error {
	var payload io.Reader
	if body != nil {
		payload = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, payload)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var e struct {
			Error struct {
				Message string `json:"message"`
				Status  string `json:"status"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		return &APIError{StatusCode: resp.StatusCode, Status: e.Error.Status, Message: e.Error.Message}
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}

// GoogleAccount is a Business Profile account (accounts/{id}).
type GoogleAccount struct {
	Name        string `json:"name"`
	AccountName string `json:"accountName"`
	Type        string `json:"type"`
}

// PickLocation is a location as the choose-location list shows it.
type PickLocation struct {
	Name     string `json:"name"` // locations/{id}
	Title    string `json:"title"`
	Metadata struct {
		PlaceID      string `json:"placeId"`
		MapsURI      string `json:"mapsUri"`
		NewReviewURI string `json:"newReviewUri"`
	} `json:"metadata"`
	StorefrontAddress *struct {
		AddressLines []string `json:"addressLines"`
		Locality     string   `json:"locality"`
	} `json:"storefrontAddress,omitempty"`
}

// Accounts lists the Business Profile accounts the person can manage.
func (a API) Accounts(ctx context.Context, token string) ([]GoogleAccount, error) {
	var out struct {
		Accounts []GoogleAccount `json:"accounts"`
	}
	err := a.do(ctx, token, http.MethodGet, a.Hosts.or(a.Hosts.AccountMgmt, accountMgmtBase)+"/accounts", nil, &out)
	return out.Accounts, err
}

// Locations lists an account's locations with their Place IDs (up to 100).
func (a API) Locations(ctx context.Context, token, account string) ([]PickLocation, error) {
	q := url.Values{"readMask": {"name,title,metadata,storefrontAddress"}, "pageSize": {"100"}}
	var out struct {
		Locations []PickLocation `json:"locations"`
	}
	u := a.Hosts.or(a.Hosts.BusinessInfo, businessInfoBase) + "/" + strings.Trim(account, "/") + "/locations?" + q.Encode()
	err := a.do(ctx, token, http.MethodGet, u, nil, &out)
	return out.Locations, err
}

// SubscribeReviews asks Google to post the account's new and updated reviews to a Pub/Sub topic
// ("projects/{project}/topics/{topic}"). One setting covers every location of the account.
func (a API) SubscribeReviews(ctx context.Context, token, account, topic string) error {
	name := strings.Trim(account, "/") + "/notificationSetting"
	u := a.Hosts.or(a.Hosts.Notifications, notificationsBase) + "/" + name + "?updateMask=pubsubTopic,notificationTypes"
	body := map[string]any{"name": name, "pubsubTopic": topic, "notificationTypes": []string{"NEW_REVIEW", "UPDATED_REVIEW"}}
	return a.do(ctx, token, http.MethodPatch, u, body, nil)
}

// googleReview is a review as Google's v4 API returns it.
type googleReview struct {
	Name       string `json:"name"`
	ReviewID   string `json:"reviewId"`
	Comment    string `json:"comment"`
	StarRating string `json:"starRating"`
	CreateTime string `json:"createTime"`
	UpdateTime string `json:"updateTime"`
	Reviewer   struct {
		DisplayName string `json:"displayName"`
	} `json:"reviewer"`
	ReviewReply *struct {
		Comment    string `json:"comment"`
		UpdateTime string `json:"updateTime"`
	} `json:"reviewReply,omitempty"`
}

type googleReviewPage struct {
	Reviews          []googleReview `json:"reviews"`
	AverageRating    float64        `json:"averageRating"`
	TotalReviewCount int            `json:"totalReviewCount"`
	NextPageToken    string         `json:"nextPageToken"`
}

func (a API) listReviews(ctx context.Context, token, location, pageToken string) (googleReviewPage, error) {
	q := url.Values{"pageSize": {"50"}, "orderBy": {"updateTime desc"}}
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	var out googleReviewPage
	err := a.do(ctx, token, http.MethodGet, a.v4()+"/"+location+"/reviews?"+q.Encode(), nil, &out)
	return out, err
}

func (a API) getReview(ctx context.Context, token, name string) (googleReview, error) {
	var out googleReview
	err := a.do(ctx, token, http.MethodGet, a.v4()+"/"+strings.Trim(name, "/"), nil, &out)
	return out, err
}

func (a API) replyToReview(ctx context.Context, token, name, comment string) error {
	return a.do(ctx, token, http.MethodPut, a.v4()+"/"+name+"/reply", map[string]string{"comment": comment}, nil)
}

func (a API) v4() string { return a.Hosts.or(a.Hosts.V4, myBusinessV4Base) }

// infoName turns accounts/{a}/locations/{l} into the locations/{l} Business Information and
// Performance expect.
func infoName(location string) string {
	if i := strings.Index(location, "locations/"); i >= 0 {
		return location[i:]
	}
	return location
}

func (a API) getDetails(ctx context.Context, token, location string) (details, error) {
	var out details
	u := a.Hosts.or(a.Hosts.BusinessInfo, businessInfoBase) + "/" + infoName(location) + "?readMask=" + url.QueryEscape(locationReadMask)
	err := a.do(ctx, token, http.MethodGet, u, nil, &out)
	return out, err
}

func (a API) patchDetails(ctx context.Context, token, location string, body map[string]any, mask []string) (json.RawMessage, error) {
	var out json.RawMessage
	u := a.Hosts.or(a.Hosts.BusinessInfo, businessInfoBase) + "/" + infoName(location) + "?updateMask=" + url.QueryEscape(strings.Join(mask, ","))
	err := a.do(ctx, token, http.MethodPatch, u, body, &out)
	return out, err
}

func (a API) fetchDailyMetrics(ctx context.Context, token, location string, metrics []string, from, to time.Time) (map[string][]DayValue, error) {
	q := url.Values{}
	for _, m := range metrics {
		q.Add("dailyMetrics", m)
	}
	setDate := func(prefix string, t time.Time) {
		q.Set(prefix+".year", strconv.Itoa(t.Year()))
		q.Set(prefix+".month", strconv.Itoa(int(t.Month())))
		q.Set(prefix+".day", strconv.Itoa(t.Day()))
	}
	setDate("dailyRange.startDate", from)
	setDate("dailyRange.endDate", to)
	var raw struct {
		Multi []struct {
			Series []struct {
				DailyMetric string `json:"dailyMetric"`
				TimeSeries  struct {
					DatedValues []struct {
						Date  gDate  `json:"date"`
						Value string `json:"value"` // int64 as text, left out when 0
					} `json:"datedValues"`
				} `json:"timeSeries"`
			} `json:"dailyMetricTimeSeries"`
		} `json:"multiDailyMetricTimeSeries"`
	}
	u := a.Hosts.or(a.Hosts.Performance, performanceBase) + "/" + infoName(location) + ":fetchMultiDailyMetricsTimeSeries?" + q.Encode()
	if err := a.do(ctx, token, http.MethodGet, u, nil, &raw); err != nil {
		return nil, err
	}
	out := map[string][]DayValue{}
	for _, m := range raw.Multi {
		for _, s := range m.Series {
			for _, dv := range s.TimeSeries.DatedValues {
				n, _ := strconv.ParseInt(dv.Value, 10, 64)
				out[s.DailyMetric] = append(out[s.DailyMetric], DayValue{
					Date: fmt.Sprintf("%04d-%02d-%02d", dv.Date.Year, dv.Date.Month, dv.Date.Day), Value: n})
			}
		}
	}
	return out, nil
}

func (a API) fetchKeywords(ctx context.Context, token, location string, from, to time.Time, pageToken string) (KeywordPage, error) {
	q := url.Values{
		"monthlyRange.startMonth.year":  {strconv.Itoa(from.Year())},
		"monthlyRange.startMonth.month": {strconv.Itoa(int(from.Month()))},
		"monthlyRange.endMonth.year":    {strconv.Itoa(to.Year())},
		"monthlyRange.endMonth.month":   {strconv.Itoa(int(to.Month()))},
		"pageSize":                      {"100"},
	}
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	var raw struct {
		Counts []struct {
			SearchKeyword string `json:"searchKeyword"`
			InsightsValue struct {
				Value     string `json:"value"`
				Threshold string `json:"threshold"`
			} `json:"insightsValue"`
		} `json:"searchKeywordsCounts"`
		NextPageToken string `json:"nextPageToken"`
	}
	u := a.Hosts.or(a.Hosts.Performance, performanceBase) + "/" + infoName(location) + "/searchkeywords/impressions/monthly?" + q.Encode()
	if err := a.do(ctx, token, http.MethodGet, u, nil, &raw); err != nil {
		return KeywordPage{}, err
	}
	out := KeywordPage{Keywords: []Keyword{}, NextPageToken: raw.NextPageToken}
	for _, k := range raw.Counts {
		kc := Keyword{Keyword: k.SearchKeyword}
		if k.InsightsValue.Value != "" {
			kc.Value, _ = strconv.ParseInt(k.InsightsValue.Value, 10, 64)
		} else {
			kc.Value, _ = strconv.ParseInt(k.InsightsValue.Threshold, 10, 64)
			kc.Below = true
		}
		out.Keywords = append(out.Keywords, kc)
	}
	return out, nil
}
