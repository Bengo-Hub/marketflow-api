package gbp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Location reads the profile's public details.
func (c Client) Location(ctx context.Context, tenant string) (Location, error) {
	tok, loc, err := c.location(ctx, tenant)
	if err != nil {
		return Location{}, err
	}
	var out Location
	u := c.Hosts.or(c.Hosts.BusinessInfo, businessInfoBase) + "/" + infoName(loc) + "?readMask=" + url.QueryEscape(locationReadMask)
	err = googleErr(c.do(ctx, tok, http.MethodGet, u, nil, &out))
	return out, err
}

// UpdateLocation changes the set fields and returns the profile as Google now holds it.
// Description is at most 750 characters and the website must be https. Special hours and
// services are added to what the profile has; Google needs the whole phoneNumbers object, so the
// other numbers already on the profile are kept.
func (c Client) UpdateLocation(ctx context.Context, tenant string, in LocationUpdate) (Location, error) {
	body := map[string]any{}
	var mask []string
	if in.Description != nil {
		d := strings.TrimSpace(*in.Description)
		if len([]rune(d)) > 750 {
			return Location{}, invalid("description is at most 750 characters")
		}
		body["profile"] = map[string]any{"description": d}
		mask = append(mask, "profile.description")
	}
	if in.RegularHours != nil {
		for _, p := range in.RegularHours {
			if !weekDays[p.OpenDay] || !weekDays[p.CloseDay] || p.OpenTime.Hours > 24 || p.CloseTime.Hours > 24 {
				return Location{}, invalid("regular_hours needs MONDAY to SUNDAY days and times of day")
			}
		}
		body["regularHours"] = map[string]any{"periods": in.RegularHours}
		mask = append(mask, "regularHours")
	}
	if in.WebsiteURI != nil {
		u, err := url.Parse(strings.TrimSpace(*in.WebsiteURI))
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return Location{}, invalid("website_uri must be an https link")
		}
		body["websiteUri"] = u.String()
		mask = append(mask, "websiteUri")
	}
	days, err := toSpecialPeriods(in.SpecialHours)
	if err != nil {
		return Location{}, err
	}
	if err := checkServices(in.Services); err != nil {
		return Location{}, err
	}
	if in.PrimaryPhone != nil && strings.TrimSpace(*in.PrimaryPhone) == "" {
		return Location{}, invalid("primary_phone is empty")
	}
	merge := in.PrimaryPhone != nil || len(days) > 0 || len(in.Services) > 0
	if len(mask) == 0 && !merge {
		return Location{}, invalid("nothing to update")
	}
	tok, loc, err := c.location(ctx, tenant)
	if err != nil {
		return Location{}, err
	}
	var current details
	if merge {
		if current, err = c.getDetails(ctx, tok, loc); err != nil {
			return Location{}, googleErr(err)
		}
	}
	if len(days) > 0 {
		if in.RegularHours == nil && (current.RegularHours == nil || len(current.RegularHours.Periods) == 0) {
			return Location{}, invalid("Google needs regular hours before special hours")
		}
		body["specialHours"] = map[string]any{"specialHourPeriods": mergeSpecial(current, days, time.Now())}
		mask = append(mask, "specialHours")
	}
	if len(in.Services) > 0 {
		items, err := mergeServices(current, in.Services)
		if err != nil {
			return Location{}, err
		}
		body["serviceItems"] = items
		mask = append(mask, "serviceItems")
	}
	if in.PrimaryPhone != nil {
		numbers := map[string]any{"primaryPhone": strings.TrimSpace(*in.PrimaryPhone)}
		if current.PhoneNumbers != nil && len(current.PhoneNumbers.AdditionalPhones) > 0 {
			numbers["additionalPhones"] = current.PhoneNumbers.AdditionalPhones
		}
		body["phoneNumbers"] = numbers
		mask = append(mask, "phoneNumbers")
	}
	raw, err := c.patchDetails(ctx, tok, loc, body, mask)
	if err != nil {
		return Location{}, googleErr(err)
	}
	var out Location
	if len(raw) > 0 {
		err = json.Unmarshal(raw, &out)
	}
	return out, err
}

var ctaTypes = map[string]bool{"BOOK": true, "ORDER": true, "SHOP": true, "LEARN_MORE": true, "SIGN_UP": true, "CALL": true}

// localPost is a post in Google's form.
type localPost struct {
	Summary      string `json:"summary,omitempty"`
	TopicType    string `json:"topicType"`
	CallToAction *struct {
		ActionType string `json:"actionType"`
		URL        string `json:"url,omitempty"`
	} `json:"callToAction,omitempty"`
	Media []struct {
		MediaFormat string `json:"mediaFormat,omitempty"`
		SourceURL   string `json:"sourceUrl"`
	} `json:"media,omitempty"`
	Event *postEvent `json:"event,omitempty"`
	Offer *struct {
		CouponCode      string `json:"couponCode,omitempty"`
		RedeemOnlineURL string `json:"redeemOnlineUrl,omitempty"`
		TermsConditions string `json:"termsConditions,omitempty"`
	} `json:"offer,omitempty"`
}

type postEvent struct {
	Title    string `json:"title"`
	Schedule struct {
		StartDate gDate      `json:"startDate"`
		StartTime *TimeOfDay `json:"startTime,omitempty"`
		EndDate   gDate      `json:"endDate"`
		EndTime   *TimeOfDay `json:"endTime,omitempty"`
	} `json:"schedule"`
}

func gDayTime(v string) (gDate, *TimeOfDay, error) {
	if t, err := time.Parse("2006-01-02", v); err == nil {
		return gDate{t.Year(), int(t.Month()), t.Day()}, nil, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return gDate{}, nil, err
	}
	return gDate{t.Year(), int(t.Month()), t.Day()}, &TimeOfDay{Hours: t.Hour(), Minutes: t.Minute()}, nil
}

// toLocalPost checks a post and builds Google's form.
func toLocalPost(in PostInput) (localPost, error) {
	p := localPost{TopicType: strings.ToUpper(strings.TrimSpace(in.TopicType)), Summary: strings.TrimSpace(in.Summary)}
	switch p.TopicType {
	case "STANDARD", "OFFER", "EVENT":
	default:
		return p, invalid("topic_type must be STANDARD, OFFER or EVENT")
	}
	if len([]rune(p.Summary)) > 1500 {
		return p, invalid("summary is at most 1500 characters")
	}
	if p.TopicType == "STANDARD" && p.Summary == "" {
		return p, invalid("a STANDARD post needs a summary")
	}
	if in.MediaURL != "" {
		if u, err := url.Parse(in.MediaURL); err != nil || u.Scheme != "https" {
			return p, invalid("media_url must be a public https link")
		}
		p.Media = append(p.Media, struct {
			MediaFormat string `json:"mediaFormat,omitempty"`
			SourceURL   string `json:"sourceUrl"`
		}{MediaFormat: "PHOTO", SourceURL: in.MediaURL})
	}
	if in.CTA != nil && p.TopicType != "OFFER" { // Google ignores the button on offers
		at := strings.ToUpper(in.CTA.ActionType)
		if !ctaTypes[at] {
			return p, invalid("cta.action_type is not one Google accepts")
		}
		p.CallToAction = &struct {
			ActionType string `json:"actionType"`
			URL        string `json:"url,omitempty"`
		}{ActionType: at}
		if at != "CALL" {
			if u, err := url.Parse(in.CTA.URL); err != nil || u.Scheme != "https" {
				return p, invalid("cta.url must be an https link")
			}
			p.CallToAction.URL = in.CTA.URL
		}
	}
	if p.TopicType == "EVENT" || p.TopicType == "OFFER" {
		if in.Event == nil || strings.TrimSpace(in.Event.Title) == "" {
			return p, invalid("an %s post needs event.title, start and end", strings.ToLower(p.TopicType))
		}
		ev := &postEvent{Title: strings.TrimSpace(in.Event.Title)}
		var err error
		if ev.Schedule.StartDate, ev.Schedule.StartTime, err = gDayTime(in.Event.Start); err != nil {
			return p, invalid("event.start must be a date or an RFC 3339 time")
		}
		if ev.Schedule.EndDate, ev.Schedule.EndTime, err = gDayTime(in.Event.End); err != nil {
			return p, invalid("event.end must be a date or an RFC 3339 time")
		}
		// Google wants all four values: a date alone runs from midnight to the last minute.
		if ev.Schedule.StartTime == nil {
			ev.Schedule.StartTime = &TimeOfDay{}
		}
		if ev.Schedule.EndTime == nil {
			ev.Schedule.EndTime = &TimeOfDay{Hours: 23, Minutes: 59}
		}
		p.Event = ev
	}
	if p.TopicType == "OFFER" && in.Offer != nil {
		p.Offer = &struct {
			CouponCode      string `json:"couponCode,omitempty"`
			RedeemOnlineURL string `json:"redeemOnlineUrl,omitempty"`
			TermsConditions string `json:"termsConditions,omitempty"`
		}{CouponCode: in.Offer.Coupon, RedeemOnlineURL: in.Offer.RedeemURL, TermsConditions: in.Offer.Terms}
	}
	return p, nil
}

// CreatePost publishes a post. Google refuses product posts through the API.
func (c Client) CreatePost(ctx context.Context, tenant string, in PostInput) (Post, error) {
	p, err := toLocalPost(in)
	if err != nil {
		return Post{}, err
	}
	tok, loc, err := c.location(ctx, tenant)
	if err != nil {
		return Post{}, err
	}
	var out Post
	err = googleErr(c.do(ctx, tok, http.MethodPost, c.v4()+"/"+loc+"/localPosts", p, &out))
	return out, err
}

// Posts reads one page of posts (up to 100).
func (c Client) Posts(ctx context.Context, tenant, pageToken string) (PostPage, error) {
	tok, loc, err := c.location(ctx, tenant)
	if err != nil {
		return PostPage{}, err
	}
	q := url.Values{"pageSize": {"100"}}
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	out := PostPage{}
	if err := c.do(ctx, tok, http.MethodGet, c.v4()+"/"+loc+"/localPosts?"+q.Encode(), nil, &out); err != nil {
		return PostPage{}, googleErr(err)
	}
	if out.LocalPosts == nil {
		out.LocalPosts = []Post{}
	}
	return out, nil
}

// DeletePost removes a post by its id (Post.ID).
func (c Client) DeletePost(ctx context.Context, tenant, postID string) error {
	if postID == "" || strings.Contains(postID, "/") {
		return invalid("post id is invalid")
	}
	tok, loc, err := c.location(ctx, tenant)
	if err != nil {
		return err
	}
	return googleErr(c.do(ctx, tok, http.MethodDelete, c.v4()+"/"+loc+"/localPosts/"+postID, nil, nil))
}

var photoCategories = map[string]bool{"COVER": true, "PROFILE": true, "EXTERIOR": true, "INTERIOR": true, "PRODUCT": true,
	"AT_WORK": true, "FOOD_AND_DRINK": true, "MENU": true, "COMMON_AREA": true, "ROOMS": true, "TEAMS": true, "ADDITIONAL": true}

// AddPhoto adds a photo from a public https link. Category defaults to ADDITIONAL; Google needs
// at least 250 px on the short side and 10 KB, except for PROFILE and COVER.
func (c Client) AddPhoto(ctx context.Context, tenant, sourceURL, category, description string) (Photo, error) {
	if u, err := url.Parse(sourceURL); err != nil || u.Scheme != "https" || u.Host == "" {
		return Photo{}, invalid("source_url must be a public https link")
	}
	category = strings.ToUpper(strings.TrimSpace(category))
	if category == "" {
		category = "ADDITIONAL"
	}
	if !photoCategories[category] {
		return Photo{}, invalid("category is not one Google accepts")
	}
	tok, loc, err := c.location(ctx, tenant)
	if err != nil {
		return Photo{}, err
	}
	in := map[string]any{"mediaFormat": "PHOTO", "sourceUrl": sourceURL, "description": description,
		"locationAssociation": map[string]string{"category": category}}
	var out Photo
	err = googleErr(c.do(ctx, tok, http.MethodPost, c.v4()+"/"+loc+"/media", in, &out))
	return out, err
}

// PhotoCount is how many photos and videos the profile has.
func (c Client) PhotoCount(ctx context.Context, tenant string) (int, error) {
	tok, loc, err := c.location(ctx, tenant)
	if err != nil {
		return 0, err
	}
	var out struct {
		Items []Photo `json:"mediaItems"`
		Total int     `json:"totalMediaItemCount"`
	}
	if err := c.do(ctx, tok, http.MethodGet, c.v4()+"/"+loc+"/media?pageSize=100", nil, &out); err != nil {
		return 0, googleErr(err)
	}
	return max(out.Total, len(out.Items)), nil
}

// DefaultDailyMetrics are read when the caller names none.
var DefaultDailyMetrics = []string{
	"BUSINESS_IMPRESSIONS_DESKTOP_MAPS", "BUSINESS_IMPRESSIONS_DESKTOP_SEARCH",
	"BUSINESS_IMPRESSIONS_MOBILE_MAPS", "BUSINESS_IMPRESSIONS_MOBILE_SEARCH",
	"CALL_CLICKS", "BUSINESS_DIRECTION_REQUESTS", "WEBSITE_CLICKS",
}

var dailyMetrics = map[string]bool{"BUSINESS_IMPRESSIONS_DESKTOP_MAPS": true, "BUSINESS_IMPRESSIONS_DESKTOP_SEARCH": true,
	"BUSINESS_IMPRESSIONS_MOBILE_MAPS": true, "BUSINESS_IMPRESSIONS_MOBILE_SEARCH": true, "BUSINESS_DIRECTION_REQUESTS": true,
	"CALL_CLICKS": true, "WEBSITE_CLICKS": true, "MESSAGING_CLICKS": true, "BUSINESS_BOOKINGS": true, "BUSINESS_FOOD_MENU_CLICKS": true}

// dayRange fills zero dates with the last 28 days.
func dayRange(from, to time.Time) (time.Time, time.Time) {
	if to.IsZero() {
		to = time.Now().UTC().Truncate(24 * time.Hour)
	}
	if from.IsZero() {
		from = to.AddDate(0, 0, -27)
	}
	return from, to
}

// Performance reads daily counts for from..to (at most 180 days; zero dates mean the last 28)
// and the given metrics (none: DefaultDailyMetrics).
func (c Client) Performance(ctx context.Context, tenant string, from, to time.Time, metrics ...string) (Performance, error) {
	from, to = dayRange(from, to)
	if to.Before(from) || to.Sub(from) > 180*24*time.Hour {
		return Performance{}, invalid("the range must run forward and cover at most 180 days")
	}
	if len(metrics) == 0 {
		metrics = DefaultDailyMetrics
	}
	for _, m := range metrics {
		if !dailyMetrics[m] {
			return Performance{}, invalid("metric %q is not one Google offers", m)
		}
	}
	tok, loc, err := c.location(ctx, tenant)
	if err != nil {
		return Performance{}, err
	}
	m, err := c.fetchDailyMetrics(ctx, tok, loc, metrics, from, to)
	if err != nil {
		return Performance{}, googleErr(err)
	}
	return Performance{From: from.Format(time.DateOnly), To: to.Format(time.DateOnly), Metrics: m}, nil
}

// Keywords reads one page of the monthly search terms for the months of from..to (zero dates
// mean the last 28 days).
func (c Client) Keywords(ctx context.Context, tenant string, from, to time.Time, pageToken string) (KeywordPage, error) {
	from, to = dayRange(from, to)
	if to.Before(from) {
		return KeywordPage{}, invalid("the range must run forward")
	}
	tok, loc, err := c.location(ctx, tenant)
	if err != nil {
		return KeywordPage{}, err
	}
	page, err := c.fetchKeywords(ctx, tok, loc, from, to, pageToken)
	return page, googleErr(err)
}
