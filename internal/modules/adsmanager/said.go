package adsmanager

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

// Said is what Meta itself answered when an ad stopped, word for word. A Remedy explains it and lists
// steps in MarketFlow's words; this stands beside it so the owner can check one against the other
// (owner, 2027-01-01: "can marketflow really check the root errors via api integration with meta and
// show real errors?", after an ad that showed only MarketFlow's explanation).
type Said struct {
	By string `json:"by"` // the platform that answered
	// Step is what MarketFlow was doing, in plain words, "" when it was not kept.
	Step  string `json:"step,omitempty"`
	Title string `json:"title,omitempty"`
	// Message is the text Meta writes for people, or its text for developers when it has no other.
	Message string `json:"message"`
	Code    int    `json:"code,omitempty"`
	Subcode int    `json:"subcode,omitempty"`
	// TraceID is what Meta's support asks for.
	TraceID string     `json:"trace_id,omitempty"`
	At      *time.Time `json:"at,omitempty"`
}

const byMeta = "Meta"

// stepWords are what MarketFlow was doing at each stage of a launch.
var stepWords = map[string]string{
	StageCampaign: "making the campaign",
	StageAdSet:    "making the ad set",
	StageVideo:    "sending the video",
	StageCreative: "putting the ad together",
	StageAd:       "making the ad",
	StageExtras:   "making the other versions of the ad",
	StageReview:   "reading Meta's review",
	StageFunding:  "switching the ad on",
}

// saidBy is Meta's answer in an error, nil when the error is not one: a request that never arrived, or
// something MarketFlow found out itself.
func saidBy(err error, stage string, now time.Time) *Said {
	var ge *meta.GraphError
	if !errors.As(err, &ge) || strings.TrimSpace(ge.Message) == "" {
		return nil
	}
	s := &Said{By: byMeta, Step: stepWords[stage], Title: ge.Title, Message: ge.ForPeople, Code: ge.Code, Subcode: ge.Subcode, TraceID: ge.TraceID}
	if s.Message == "" {
		s.Message = ge.Message
	}
	if !now.IsZero() {
		at := now.UTC()
		s.At = &at
	}
	return s
}

// graphWords is GraphError.Error inside a longer text.
var graphWords = regexp.MustCompile(`(?s)\b\d{3} \(code (\d+)\): (.+)$`)

// saidIn finds Meta's answer in the error text of a launch that stopped before the answer was kept by
// itself (2027-01-01). Code and words are in it; the rest was never stored.
func saidIn(why string) *Said {
	m := graphWords.FindStringSubmatch(why)
	if m == nil {
		return nil
	}
	code, _ := strconv.Atoi(m[1])
	return &Said{By: byMeta, Code: code, Message: strings.TrimSpace(m[2])}
}

// saidInReview is why Meta does not run an ad it has read.
func saidInReview(r *meta.AdReview, now time.Time) *Said {
	why := r.Why()
	if len(why) == 0 {
		return nil
	}
	at := now.UTC()
	s := &Said{By: byMeta, Step: stepWords[StageReview], Message: strings.Join(why, "\n"), At: &at}
	if len(r.Issues) > 0 {
		s.Code = r.Issues[0].Code
	}
	return s
}
