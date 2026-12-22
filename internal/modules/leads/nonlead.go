package leads

import (
	"fmt"
	"os"
	"regexp"
	"strings"
)

// Not every form submission is a lead (owner, 2026-11-24). A lead is a person interested in the
// tenant's products or services; someone asking for attachment, an internship or a job, or a
// business pitching its own services, is not, and must never be nurtured, alerted on or counted.
// The public lead endpoint and the service API check each submission against keyword lists:
// MF_LEAD_FILTER_ATTACHMENT, MF_LEAD_FILTER_JOB and MF_LEAD_FILTER_SERVICE_OFFER (comma
// separated) replace the platform defaults, and a tenant can add its own words in
// metadata.lead_filter {attachment: [...], job: [...], service_offer: [...]}.

// Non-lead kinds.
const (
	NonLeadAttachment   = "attachment"
	NonLeadJob          = "job"
	NonLeadServiceOffer = "service_offer"
)

// LeadFilter holds the keyword lists, lower case.
type LeadFilter struct {
	Attachment   []string
	Job          []string
	ServiceOffer []string
}

var defaultLeadFilter = LeadFilter{
	Attachment: []string{"attachment application", "industrial attachment", "attachment opportunity", "attachment place",
		"attachment position", "for attachment", "for an attachment", "internship", " intern ", "student attachment"},
	Job: []string{"job opportunity", "vacancy", "vacancies", "employment", "hire me", "my cv", "my resume", "curriculum vitae",
		"interested in joining", "join your team", "looking for a job", "apply for a position", "position of"},
	ServiceOffer: []string{"hi agency owner", "we are a web development company", "we’re a web development company",
		"we're a web development company", "our services include", "white label partner", "seo services", "we offer our services"},
}

// applicantFiller is the words a student puts before "attachment" ("an ICT attachment", "any
// computer science attachment", "a 3 months attachment").
const applicantFiller = `( (a|an|any|some|my|our|his|her|industrial|student|school|college|university|ict|it|computer|science|engineering|\w+ months?|\w+ weeks?))*`

// A phrase list misses the next wording ("apply for my attachments"), so these patterns also read
// how applicants write. They run on lower-case words with the punctuation removed. A file
// attachment ("see my attachment", "thanks for the attachment", "email attachments") is not one.
// codevertex-website's src/config/enquiry-classification.ts and marketflow-ai's
// internal/ai/applicant.go hold the same patterns: change all three together.
var applicantPatterns = []struct {
	kind string
	re   *regexp.Regexp
}{
	{NonLeadAttachment, regexp.MustCompile(`\b(apply|applying|applied|application|request|requesting|looking|seeking|searching|interested|opportunity|chance|place|position|placement|slot|space|vacancy|enquire|inquire|enquiring|inquiring)( \w+){0,2} (for|in|about|on)( (a|an|my|our|his|her|industrial|student|school|college|university|\w+ months?|\w+ weeks?|ict|it))* attachments?\b`)},
	{NonLeadAttachment, regexp.MustCompile(`\battachments? (opportunit(y|ies)|places?|placements?|positions?|vacanc(y|ies)|slots?|program(me)?s?|applications?|students?|intake)\b`)},
	{NonLeadAttachment, regexp.MustCompile(`\b(industrial|student|school|college) attachments?\b`)},
	{NonLeadAttachment, regexp.MustCompile(`\b(intern|internships?|attachee)\b`)},
	// The ways chat visitors ask (17 to 22 Dec 2026): "Can I get an attachment for 3 months", "do
	// you offer computer science attachment", and Swahili ("nataka attachment", "nafasi ya attachment").
	// "the attachment" stays a file ("do you have the attachment I sent"), so only these words may
	// stand between the verb and "attachment".
	{NonLeadAttachment, regexp.MustCompile(`\b(do|does|did) (you|u|ya|your \w+|codevertex|you guys)( \w+){0,2} (offer|take|accept|give|have)` + applicantFiller + ` attachments?\b`)},
	{NonLeadAttachment, regexp.MustCompile(`\b(can|could|may|will) (i|we|my \w+) (get|have|secure|do|be given)` + applicantFiller + ` attachments?\b`)},
	{NonLeadAttachment, regexp.MustCompile(`\battachments? (for|of) (\w+ )?(\d+|one|two|three|four|five|six|a few) (months?|weeks?)\b`)},
	{NonLeadAttachment, regexp.MustCompile(`\b(\d+|one|two|three|four|five|six) (months?|weeks?) attachments?\b`)},
	{NonLeadAttachment, regexp.MustCompile(`\b(computer science|information technology|ict|it|software|engineering|networking|accounting|business|marketing|electrical|data science|cyber ?security|science|technology|tvet|diploma|degree) attachments?\b`)},
	{NonLeadAttachment, regexp.MustCompile(`\b(nafasi ya|nataka|natafuta|naomba|tunaomba|tafuta)( \w+){0,2} attachments?\b|\battachments? (kwenu|kwa kampuni|hapo kwenu)\b`)},
	{NonLeadJob, regexp.MustCompile(`\b(am|i m|im|to|i) (apply|applying) for (a|an|the|any|your)( \w+){0,3} (jobs?|role|position|vacancy)\b`)},
}

// applicantTopics are the form topics that say it outright (the website's contact form).
var applicantTopics = map[string]string{"attachment": NonLeadAttachment, "internship": NonLeadAttachment, "job": NonLeadJob}

var notWord = regexp.MustCompile(`[^\p{L}\p{N}]+`)

// Bounds of VisitorText: the visitor's last turns are enough to tell an applicant from a buyer.
const (
	visitorTextTurns = 10
	visitorTextChars = 4000
)

// VisitorText joins what the visitor wrote in a chat (its "user" turns, the last 10, at most 4000
// characters) for NonLeadKind. A widget form carries only the form fields, so the chat that led to
// it is read too (22 December 2026: "To apply for an attachment" opened the course form and the
// applicant was saved as a course lead).
func VisitorText(messages []map[string]any) string {
	// Newest first, so the cap drops the oldest turns; then back into reading order.
	var turns []string
	size := 0
	for i := len(messages) - 1; i >= 0 && len(turns) < visitorTextTurns; i-- {
		if role, _ := messages[i]["role"].(string); role != "user" {
			continue
		}
		c, _ := messages[i]["content"].(string)
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if size+len(c)+1 > visitorTextChars {
			break
		}
		size += len(c) + 1
		turns = append(turns, c)
	}
	for l, r := 0, len(turns)-1; l < r; l, r = l+1, r-1 {
		turns[l], turns[r] = turns[r], turns[l]
	}
	return strings.Join(turns, "\n")
}

// PlatformLeadFilter is the defaults with the MF_LEAD_FILTER_* overrides.
func PlatformLeadFilter() LeadFilter {
	f := defaultLeadFilter
	if v := splitWords(os.Getenv("MF_LEAD_FILTER_ATTACHMENT")); len(v) > 0 {
		f.Attachment = v
	}
	if v := splitWords(os.Getenv("MF_LEAD_FILTER_JOB")); len(v) > 0 {
		f.Job = v
	}
	if v := splitWords(os.Getenv("MF_LEAD_FILTER_SERVICE_OFFER")); len(v) > 0 {
		f.ServiceOffer = v
	}
	return f
}

// ByKind is the lists keyed by non-lead kind, as metadata.lead_filter keys them (copies).
func (f LeadFilter) ByKind() map[string][]string {
	return map[string][]string{
		NonLeadAttachment:   append([]string{}, f.Attachment...),
		NonLeadJob:          append([]string{}, f.Job...),
		NonLeadServiceOffer: append([]string{}, f.ServiceOffer...),
	}
}

func splitWords(s string) []string {
	var out []string
	for _, w := range strings.Split(s, ",") {
		if w = strings.ToLower(strings.TrimSpace(w)); w != "" {
			out = append(out, w)
		}
	}
	return out
}

// WithTenant adds the tenant's own words (metadata.lead_filter) to the platform lists.
func (f LeadFilter) WithTenant(meta map[string]any) LeadFilter {
	lf, _ := meta["lead_filter"].(map[string]any)
	add := func(base []string, key string) []string {
		list, _ := lf[key].([]any)
		out := append([]string{}, base...)
		for _, v := range list {
			if s, ok := v.(string); ok {
				out = append(out, splitWords(s)...)
			}
		}
		return out
	}
	return LeadFilter{Attachment: add(f.Attachment, "attachment"), Job: add(f.Job, "job"), ServiceOffer: add(f.ServiceOffer, "service_offer")}
}

// NonLeadKind returns why a submission is not a lead, or "" for a real lead. It reads the
// interest, the form answers and the message, notes and topic in metadata.
func (f LeadFilter) NonLeadKind(in CreateInput) string {
	if s, ok := in.Metadata["service"].(string); ok {
		if kind := applicantTopics[strings.ToLower(strings.TrimSpace(s))]; kind != "" {
			return kind
		}
	}
	parts := []string{}
	if in.Interest != nil {
		parts = append(parts, *in.Interest)
	}
	for _, k := range []string{"message", "notes", "topic", "service"} {
		if s, ok := in.Metadata[k].(string); ok {
			parts = append(parts, s)
		}
	}
	for _, v := range in.QualificationAnswers {
		parts = append(parts, fmt.Sprint(v))
	}
	return f.kindOf(strings.Join(parts, " "), true)
}

// ChatKind is NonLeadKind for what a visitor typed in a chat. The job phrases are left out:
// "interested in joining" and "join your team" are also how a network-marketing recruit asks
// (a Forever Living lead), so in free chat text only the applicant patterns name a job seeker.
func (f LeadFilter) ChatKind(said string) string {
	return f.kindOf(said, false)
}

func (f LeadFilter) kindOf(raw string, jobPhrases bool) string {
	text := " " + strings.Join(strings.Fields(strings.ToLower(raw)), " ") + " "
	has := func(words []string) bool {
		for _, w := range words {
			if strings.Contains(text, w) {
				return true
			}
		}
		return false
	}
	switch {
	case has(f.Attachment):
		return NonLeadAttachment
	case jobPhrases && has(f.Job):
		return NonLeadJob
	case has(f.ServiceOffer):
		return NonLeadServiceOffer
	}
	words := notWord.ReplaceAllString(text, " ")
	for _, p := range applicantPatterns {
		if p.re.MatchString(words) {
			return p.kind
		}
	}
	return ""
}
