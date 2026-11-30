package adsetup

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// InternalLeadReady handles POST /api/v1/internal/ads/lead-ready (service key): the lead-ready
// fixes on one Google Ads account now, for changes the owner approved (approved skips the clicks
// threshold). Body: {"tenant_slug","customer_id","campaign_id","approved","lead_page_url"}. The
// answer is the account's newest logged changes, read back after the run.
func (h *Handler) InternalLeadReady(w http.ResponseWriter, r *http.Request) {
	if h.Auto == nil {
		httpapi.Error(w, http.StatusServiceUnavailable, "unavailable", "the auto-optimiser is not configured", nil)
		return
	}
	var in struct {
		TenantSlug  string `json:"tenant_slug"`
		CustomerID  string `json:"customer_id"`
		CampaignID  string `json:"campaign_id"`
		Approved    bool   `json:"approved"`
		LeadPageURL string `json:"lead_page_url"`
		PrivacyURL  string `json:"privacy_url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&in); err != nil || in.TenantSlug == "" || in.CustomerID == "" {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "tenant_slug and customer_id are required", nil)
		return
	}
	if (in.LeadPageURL != "" && !httpsURL(in.LeadPageURL)) || (in.PrivacyURL != "" && !httpsURL(in.PrivacyURL)) {
		httpapi.Error(w, http.StatusBadRequest, "invalid_url", "lead_page_url must be an https link", nil)
		return
	}
	if in.CampaignID != "" && !digitsOnly(in.CampaignID) {
		httpapi.Error(w, http.StatusBadRequest, "invalid_campaign", "invalid campaign id", nil)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), accountBudget)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(accountBudget + 10*time.Second))
	t, err := h.DB.Tenant.Query().Where(tenant.SlugEQ(in.TenantSlug)).Only(ctx)
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "tenant not found", nil)
		return
	}
	a, err := h.DB.ConnectedAccount.Query().Where(connectedaccount.TenantIDEQ(t.ID), connectedaccount.AccountTypeEQ(typeGoogle),
		connectedaccount.ExternalIDIn(in.CustomerID, dashed(in.CustomerID)), connectedaccount.StatusEQ("active")).First(ctx)
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "no active Google Ads account with that customer id", nil)
		return
	}
	changes, runErr := h.Auto.RunLeadReady(ctx, a, LeadReadyOptions{CampaignID: in.CampaignID, Approved: in.Approved, LeadPageURL: in.LeadPageURL, PrivacyURL: in.PrivacyURL})
	out := map[string]any{"changes": changes, "read_back": h.Auto.ReadBack(ctx, a, in.CampaignID)}
	if runErr != nil {
		out["error"] = safeErr(runErr)
	}
	httpapi.JSON(w, http.StatusOK, out)
}

// GoogleLeadForm handles POST /api/v1/public/google-lead-form/{account_id}: Google's lead form
// webhook (payload schema 3). The google_key must equal the account's secret; a test lead is
// answered and dropped. Each Google lead makes one MarketFlow lead (a fixed id from Google's
// lead_id), source google_ad, with the click id for the conversion back to Google.
func (h *Handler) GoogleLeadForm(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "account_id"))
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "unknown form", nil)
		return
	}
	var in struct {
		LeadID     string `json:"lead_id"`
		GoogleKey  string `json:"google_key"`
		IsTest     bool   `json:"is_test"`
		GclID      string `json:"gcl_id"`
		CampaignID any    `json:"campaign_id"`
		FormID     any    `json:"form_id"`
		Columns    []struct {
			ColumnID    string `json:"column_id"`
			StringValue string `json:"string_value"`
		} `json:"user_column_data"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	ctx := r.Context()
	a, err := h.DB.ConnectedAccount.Query().Where(connectedaccount.IDEQ(id), connectedaccount.AccountTypeEQ(typeGoogle)).Only(ctx)
	secret, _ := a.Metadata[metaLeadFormKey].(string)
	if err != nil || secret == "" || subtle.ConstantTimeCompare([]byte(secret), []byte(in.GoogleKey)) != 1 {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "invalid key", nil)
		return
	}
	if in.IsTest || h.CreateLead == nil {
		httpapi.JSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	lead := GoogleLead{TenantID: a.TenantID, GoogleLeadID: in.LeadID, Gclid: in.GclID}
	for _, c := range in.Columns {
		v := strings.TrimSpace(c.StringValue)
		switch c.ColumnID {
		case "FULL_NAME":
			lead.Name = v
		case "FIRST_NAME":
			lead.Name = strings.TrimSpace(v + " " + lead.Name)
		case "LAST_NAME":
			lead.Name = strings.TrimSpace(lead.Name + " " + v)
		case "EMAIL":
			lead.Email = v
		case "PHONE_NUMBER":
			lead.Phone = v
		}
	}
	if err := h.CreateLead(ctx, lead); err != nil {
		h.Logger.Warn("google lead form lead not saved", zap.String("account", a.ID.String()), zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "not_saved", "the lead was not saved", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"ok": true})
}

// GoogleLead is one lead from a Google lead form.
type GoogleLead struct {
	TenantID            uuid.UUID
	GoogleLeadID, Gclid string
	Name, Email, Phone  string
}
