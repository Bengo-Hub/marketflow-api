package google

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// KeywordIdea is one phrase people search, with Google's average monthly searches in the
// requested country and language.
type KeywordIdea struct {
	Text    string
	Monthly int64
	Compete string // LOW, MEDIUM, HIGH or UNSPECIFIED
}

// maxIdeaSeeds is Keyword Planner's limit on seed keywords per request.
const maxIdeaSeeds = 20

// KeywordIdeas asks Keyword Planner (KeywordPlanIdeaService.GenerateKeywordIdeas) which phrases
// people search around the seeds and the page, in one country (CountryGeoTarget) and English
// (languageConstants/1000). It is the market research behind the search themes: real monthly
// search counts, not guesses. Up to 20 seeds are sent; url may be "". No seed and no url asks
// nothing.
func (a Ads) KeywordIdeas(ctx context.Context, customerID, country string, seeds []string, url string) ([]KeywordIdea, error) {
	if len(seeds) > maxIdeaSeeds {
		seeds = seeds[:maxIdeaSeeds]
	}
	if len(seeds) == 0 && url == "" {
		return nil, nil
	}
	body := map[string]any{"language": "languageConstants/1000", "keywordPlanNetwork": "GOOGLE_SEARCH", "includeAdultKeywords": false,
		"pageSize": 200}
	if g := CountryGeoTarget(country); g > 0 {
		body["geoTargetConstants"] = []string{"geoTargetConstants/" + strconv.FormatInt(g, 10)}
	}
	switch {
	case len(seeds) > 0 && url != "":
		body["keywordAndUrlSeed"] = map[string]any{"keywords": seeds, "url": url}
	case len(seeds) > 0:
		body["keywordSeed"] = map[string]any{"keywords": seeds}
	default:
		body["urlSeed"] = map[string]any{"url": url}
	}
	var out struct {
		Results []struct {
			Text    string `json:"text"`
			Metrics struct {
				Monthly any    `json:"avgMonthlySearches"` // int64 sent as a JSON string
				Compete string `json:"competition"`
			} `json:"keywordIdeaMetrics"`
		} `json:"results"`
	}
	if err := a.do(ctx, http.MethodPost, "/customers/"+CustomerDigits(customerID)+":generateKeywordIdeas", body, &out); err != nil {
		return nil, fmt.Errorf("google ads keyword ideas: %w", err)
	}
	ideas := make([]KeywordIdea, 0, len(out.Results))
	for _, r := range out.Results {
		t := strings.TrimSpace(r.Text)
		if t == "" {
			continue
		}
		ideas = append(ideas, KeywordIdea{Text: t, Monthly: int64Of(r.Metrics.Monthly), Compete: r.Metrics.Compete})
	}
	return ideas, nil
}
