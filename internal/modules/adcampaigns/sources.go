package adcampaigns

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/integrations/tiktok"
)

// Source reads and changes one platform's campaigns for a connected ad account.
type Source interface {
	Platform() string
	AccountType() string
	List(ctx context.Context, acc *ent.ConnectedAccount, from, to time.Time) ([]Row, error)
	Days(ctx context.Context, acc *ent.ConnectedAccount, externalID string, from, to time.Time) ([]Day, error)
	SetActive(ctx context.Context, acc *ent.ConnectedAccount, externalID string, active bool) error
	// End stops a campaign for good on its platform (Google remove, Meta ARCHIVED, TikTok
	// DELETE). There is no undo on any of the three, so the UI confirms first and offers Pause.
	End(ctx context.Context, acc *ent.ConnectedAccount, externalID string) error
}

// deleter is a source whose delete differs from End: Meta archives on End and deletes here.
type deleter interface {
	Delete(ctx context.Context, acc *ent.ConnectedAccount, externalID string) error
}

// --- Google Ads ---

type googleSource struct {
	db     *ent.Client
	keys   *encryption.KeyProvider
	tokens *google.Tokens
	hc     *http.Client
}

func (googleSource) Platform() string    { return Google }
func (googleSource) AccountType() string { return "google_ads_customer" }

func (s googleSource) ads(ctx context.Context, acc *ent.ConnectedAccount) (google.Ads, error) {
	_, extra, err := google.LoadClient(ctx, s.db, s.keys, google.ProviderGoogleAds, google.ProviderGoogleAdsName)
	if err != nil {
		return google.Ads{}, fmt.Errorf("the platform Google Ads client is not configured")
	}
	a, err := s.tokens.Ads(ctx, s.hc, extra, acc)
	if errors.Is(err, google.ErrSignInEnded) {
		return google.Ads{}, err
	}
	if err != nil {
		return google.Ads{}, fmt.Errorf("Google did not renew the access; reconnect Google Ads if this lasts")
	}
	a.LoginCustomerID = ""
	return a, nil
}

func (s googleSource) List(ctx context.Context, acc *ent.ConnectedAccount, from, to time.Time) ([]Row, error) {
	ads, err := s.ads(ctx, acc)
	if err != nil {
		return nil, err
	}
	res, err := ads.CampaignResultsBetween(ctx, acc.ExternalID, from, to)
	if err != nil {
		return nil, err
	}
	cid := google.CustomerDigits(acc.ExternalID)
	out := make([]Row, 0, len(res))
	for _, c := range res {
		status := googleStatus(c.Status, c.PrimaryStatus)
		out = append(out, Row{Platform: Google, ExternalID: c.ID, Name: c.Name, Status: status, PlatformStatus: firstNonEmpty(c.PrimaryStatus, c.Status),
			StatusReasons: humanReasons(c.PrimaryReasons), StatusCodes: c.PrimaryReasons, Fixes: withGoogleLinks(googleFixes(c.PrimaryReasons), cid, c.ID), Objective: humanWord(c.Channel), DailyBudget: c.DailyBudget,
			Impressions: c.Impressions, Clicks: c.Clicks, Conversions: c.Conversions, Spend: c.Cost,
			ManageURL: "https://ads.google.com/aw/campaigns?__e=" + cid + "&campaignId=" + url.QueryEscape(c.ID),
			CanToggle: status != StatusRemoved})
	}
	return out, nil
}

func (s googleSource) Days(ctx context.Context, acc *ent.ConnectedAccount, externalID string, from, to time.Time) ([]Day, error) {
	ads, err := s.ads(ctx, acc)
	if err != nil {
		return nil, err
	}
	days, err := ads.CampaignDays(ctx, acc.ExternalID, "customers/"+google.CustomerDigits(acc.ExternalID)+"/campaigns/"+externalID, from, to)
	if err != nil {
		return nil, err
	}
	out := make([]Day, 0, len(days))
	for _, d := range days {
		out = append(out, Day{Date: d.Date.Format(time.DateOnly), Impressions: d.Impressions, Clicks: d.Clicks, Conversions: d.Conversions, Spend: d.Cost})
	}
	return out, nil
}

func (s googleSource) SetActive(ctx context.Context, acc *ent.ConnectedAccount, externalID string, active bool) error {
	ads, err := s.ads(ctx, acc)
	if err != nil {
		return err
	}
	return ads.SetCampaignStatus(ctx, acc.ExternalID, externalID, active)
}

func (s googleSource) End(ctx context.Context, acc *ent.ConnectedAccount, externalID string) error {
	ads, err := s.ads(ctx, acc)
	if err != nil {
		return err
	}
	return checkGone(ads.RemoveCampaign(ctx, acc.ExternalID, externalID), "REMOVED", func() (string, error) {
		return ads.CampaignStatus(ctx, acc.ExternalID, externalID)
	})
}

func googleStatus(status, primary string) string {
	switch {
	case status == "REMOVED":
		return StatusRemoved
	case status == "PAUSED" || primary == "PAUSED":
		return StatusPaused
	case primary == "ENDED":
		return StatusCompleted
	case primary == "PENDING":
		return StatusInReview
	case primary == "NOT_ELIGIBLE":
		return StatusNotDelivering
	}
	return StatusActive
}

// --- Meta ---

type metaSource struct {
	db     *ent.Client // settings only; nil in tests
	keys   *encryption.KeyProvider
	client *meta.Client
}

func (metaSource) Platform() string    { return Meta }
func (metaSource) AccountType() string { return "meta_ad_account" }

func (s metaSource) token(ctx context.Context, acc *ent.ConnectedAccount) (string, error) {
	if acc.TokenCiphertext == "" || s.keys == nil {
		return "", fmt.Errorf("this Meta ad account needs connecting again")
	}
	return s.keys.Decrypt(ctx, acc.TokenCiphertext)
}

func (s metaSource) List(ctx context.Context, acc *ent.ConnectedAccount, from, to time.Time) ([]Row, error) {
	tok, err := s.token(ctx, acc)
	if err != nil {
		return nil, err
	}
	cs, err := s.client.ListCampaigns(ctx, tok, acc.ExternalID, from, to)
	if err != nil {
		return nil, err
	}
	act := strings.TrimPrefix(acc.ExternalID, "act_")
	out := make([]Row, 0, len(cs))
	for _, c := range cs {
		out = append(out, metaRow(act, c))
	}
	s.lookInside(ctx, tok, act, out)
	s.stopAtLimit(ctx, tok, acc.ExternalID, out)
	return out, nil
}

// metaRow is one campaign of the ad account act as the list shows it, by its own status.
func metaRow(act string, c meta.AccountCampaign) Row {
	r := Row{Platform: Meta, ExternalID: c.ID, Name: c.Name, Status: metaStatus(c), PlatformStatus: c.EffectiveStatus,
		Objective: humanWord(strings.TrimPrefix(c.Objective, "OUTCOME_")), DailyBudget: meta.Num(c.DailyBudget) / 100,
		StartDate: dateOf(c.StartTime), EndDate: dateOf(c.StopTime),
		ManageURL: "https://adsmanager.facebook.com/adsmanager/manage/campaigns?act=" + act + "&selected_campaign_ids=" + url.QueryEscape(c.ID),
		CanToggle: c.Status == "ACTIVE" || c.Status == "PAUSED"}
	for _, in := range c.Insights.Data {
		r.Impressions += int64(meta.Num(in.Impressions))
		r.Clicks += int64(meta.Num(in.Clicks))
		r.Spend += meta.Num(in.Spend)
		leads, conv := in.Results()
		r.Conversions += float64(leads + conv)
		if in.Currency != "" {
			r.Currency = in.Currency
		}
	}
	// One that has ended needs no advice to resume it.
	if r.Status != StatusCompleted {
		link, label := metaFixPage(c.EffectiveStatus, act, c.ID)
		r.Fixes = statusFixes(metaStatusFixes, c.EffectiveStatus, link, label)
	}
	return r
}

func (s metaSource) Days(ctx context.Context, acc *ent.ConnectedAccount, externalID string, from, to time.Time) ([]Day, error) {
	tok, err := s.token(ctx, acc)
	if err != nil {
		return nil, err
	}
	ins, err := s.client.CampaignDays(ctx, tok, externalID, from, to)
	if err != nil {
		return nil, err
	}
	out := make([]Day, 0, len(ins))
	for _, in := range ins {
		leads, conv := in.Results()
		out = append(out, Day{Date: in.Date, Impressions: int64(meta.Num(in.Impressions)), Clicks: int64(meta.Num(in.Clicks)),
			Conversions: float64(leads + conv), Spend: meta.Num(in.Spend)})
	}
	return out, nil
}

func (s metaSource) SetActive(ctx context.Context, acc *ent.ConnectedAccount, externalID string, active bool) error {
	tok, err := s.token(ctx, acc)
	if err != nil {
		return err
	}
	status := "PAUSED"
	if active {
		status = "ACTIVE"
	}
	_, err = s.client.UpdateCampaign(ctx, tok, externalID, meta.CampaignInput{Status: status})
	return err
}

// End archives the campaign on Meta: it stops delivering and keeps its results for reports.
func (s metaSource) End(ctx context.Context, acc *ent.ConnectedAccount, externalID string) error {
	tok, err := s.token(ctx, acc)
	if err != nil {
		return err
	}
	return metaRefusal(s.client.ArchiveCampaign(ctx, tok, acc.ExternalID, externalID))
}

// Pace waits until Meta takes another change of the campaign (one every 30 seconds).
func (s metaSource) Pace(ctx context.Context, _ *ent.ConnectedAccount, externalID string) error {
	return s.client.WaitEdit(ctx, externalID, 4*time.Second)
}

// Delete removes the campaign on Meta. One already deleted there (for example in Ads Manager)
// counts as done, so MarketFlow's record can still be cleared; Meta's status or the account's own
// list decides that, never the wording of an error (meta.RemoveCampaign).
func (s metaSource) Delete(ctx context.Context, acc *ent.ConnectedAccount, externalID string) error {
	tok, err := s.token(ctx, acc)
	if err != nil {
		return err
	}
	return metaRefusal(s.client.RemoveCampaign(ctx, tok, acc.ExternalID, externalID))
}

func metaStatus(c meta.AccountCampaign) string {
	if t, err := time.Parse("2006-01-02T15:04:05-0700", c.StopTime); err == nil && t.Before(time.Now()) {
		return StatusCompleted
	}
	switch c.EffectiveStatus {
	case "ACTIVE":
		return StatusActive
	case "PAUSED", "CAMPAIGN_PAUSED", "ADSET_PAUSED":
		return StatusPaused
	case "IN_PROCESS", "PENDING_REVIEW", "PREAPPROVED", "PENDING_BILLING_INFO":
		return StatusInReview
	case "WITH_ISSUES", "DISAPPROVED":
		return StatusNotDelivering
	case "DELETED", "ARCHIVED":
		return StatusRemoved
	}
	return strings.ToLower(c.EffectiveStatus)
}

// --- TikTok ---

type tiktokSource struct {
	db     *ent.Client // run_ads.tiktok_mode
	keys   *encryption.KeyProvider
	client *tiktok.Client
}

func (tiktokSource) Platform() string    { return TikTok }
func (tiktokSource) AccountType() string { return "tiktok_advertiser" }

func (s tiktokSource) token(ctx context.Context, acc *ent.ConnectedAccount) (string, error) {
	if acc.TokenCiphertext == "" || s.keys == nil {
		return "", fmt.Errorf("this TikTok ad account needs connecting again")
	}
	return s.keys.Decrypt(ctx, acc.TokenCiphertext)
}

func (s tiktokSource) List(ctx context.Context, acc *ent.ConnectedAccount, from, to time.Time) ([]Row, error) {
	tok, err := s.token(ctx, acc)
	if err != nil {
		return nil, err
	}
	cs, err := s.client.ListCampaigns(ctx, acc.ExternalID, tok)
	if err != nil {
		return nil, err
	}
	rep, err := s.client.CampaignReport(ctx, acc.ExternalID, tok, from, to, false, "")
	if err != nil {
		rep = nil // the list still shows; results need the Reporting permission
	}
	byID := map[string]tiktokRow{}
	for _, r := range rep {
		byID[r.CampaignID] = tiktokRow{r.Impressions, r.Clicks, float64(r.Conversions), r.Spend}
	}
	out := make([]Row, 0, len(cs))
	for _, c := range cs {
		m := byID[c.ID]
		r := Row{Platform: TikTok, ExternalID: c.ID, Name: c.Name, Status: tiktokStatus(c), PlatformStatus: firstNonEmpty(c.SecondaryStatus, c.OperationStatus),
			Objective: humanWord(c.Objective), DailyBudget: budgetIfDaily(c), StartDate: dateOf(c.CreateTime),
			Impressions: m.impressions, Clicks: m.clicks, Conversions: m.conversions, Spend: m.spend,
			ManageURL: "https://ads.tiktok.com/i18n/perf/campaign?aadvid=" + url.QueryEscape(acc.ExternalID) + "&keyword=" + url.QueryEscape(c.ID),
			CanToggle: c.OperationStatus != "DELETE"}
		r.Fixes = statusFixes(tiktokStatusFixes, c.SecondaryStatus, r.ManageURL, "Open in TikTok Ads Manager")
		out = append(out, r)
	}
	return out, nil
}

type tiktokRow struct {
	impressions, clicks int64
	conversions, spend  float64
}

func budgetIfDaily(c tiktok.AdCampaign) float64 {
	if c.BudgetMode == "BUDGET_MODE_DAY" {
		return c.Budget
	}
	return 0
}

func (s tiktokSource) Days(ctx context.Context, acc *ent.ConnectedAccount, externalID string, from, to time.Time) ([]Day, error) {
	tok, err := s.token(ctx, acc)
	if err != nil {
		return nil, err
	}
	rep, err := s.client.CampaignReport(ctx, acc.ExternalID, tok, from, to, true, externalID)
	if err != nil {
		return nil, err
	}
	out := make([]Day, 0, len(rep))
	for _, r := range rep {
		out = append(out, Day{Date: r.Day, Impressions: r.Impressions, Clicks: r.Clicks, Conversions: float64(r.Conversions), Spend: r.Spend})
	}
	return out, nil
}

func (s tiktokSource) SetActive(ctx context.Context, acc *ent.ConnectedAccount, externalID string, active bool) error {
	tok, err := s.token(ctx, acc)
	if err != nil {
		return err
	}
	op := "DISABLE"
	if active {
		op = "ENABLE"
	}
	return s.client.UpdateCampaignStatus(ctx, acc.ExternalID, tok, externalID, op)
}

// End deletes the campaign on TikTok (/campaign/status/update/ with DELETE); its past results stay
// in TikTok's reports.
func (s tiktokSource) End(ctx context.Context, acc *ent.ConnectedAccount, externalID string) error {
	tok, err := s.token(ctx, acc)
	if err != nil {
		return err
	}
	return checkGone(s.client.UpdateCampaignStatus(ctx, acc.ExternalID, tok, externalID, "DELETE"), "DELETE", func() (string, error) {
		return s.client.CampaignStatus(ctx, acc.ExternalID, tok, externalID)
	})
}

func tiktokStatus(c tiktok.AdCampaign) string {
	switch {
	case c.OperationStatus == "DELETE" || strings.Contains(c.SecondaryStatus, "DELETE"):
		return StatusRemoved
	case c.OperationStatus == "DISABLE":
		return StatusPaused
	case strings.Contains(c.SecondaryStatus, "NOT_DELIVER") || strings.Contains(c.SecondaryStatus, "BUDGET_EXCEED"):
		return StatusNotDelivering
	}
	return StatusActive
}

// --- helpers ---

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// humanWord turns PERFORMANCE_MAX into "Performance max".
func humanWord(s string) string {
	s = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), "_", " "))
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func humanReasons(rs []string) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, humanWord(r))
	}
	return out
}

// dateOf is the day of a platform's time, "" without one. Meta gives a campaign that has no ad set yet
// the start time zero, 1 January 1970.
func dateOf(s string) string {
	if len(s) >= 10 && !strings.HasPrefix(s, "1970-01-01") {
		return s[:10]
	}
	return ""
}
