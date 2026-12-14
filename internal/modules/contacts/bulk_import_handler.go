package contacts

import (
	"fmt"
	"net/http"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

type bulkImportRowRequest struct {
	ExternalRef    string         `json:"external_ref"`
	ID             *uuid.UUID     `json:"id,omitempty"`
	Email          *string        `json:"email"`
	Phone          *string        `json:"phone"`
	FirstName      *string        `json:"first_name"`
	LastName       *string        `json:"last_name"`
	ContactType    string         `json:"contact_type"`
	LifecycleStage string         `json:"lifecycle_stage"`
	Metadata       map[string]any `json:"metadata"`
	// SubscribedEmail is the person's own email opt-in (a newsletter signup).
	SubscribedEmail bool `json:"subscribed_email"`
	// Birthday is {"month","day","year"?} or a "DD/MM", "DD/MM/YYYY", "YYYY-MM-DD" or "MM-DD"
	// string. An invalid one fails only its row.
	Birthday BirthdayField `json:"birthday" swaggertype:"object"`
	// AltPhone is a second phone number, kept in metadata.alt_phone.
	AltPhone string `json:"alt_phone"`
}

// MaxBulkImportRows is the most contacts one bulk-import request may carry.
const MaxBulkImportRows = 1000

type bulkImportRequest struct {
	Contacts []bulkImportRowRequest `json:"contacts"`
	// UpdateExisting fills the empty fields (birthday, first and last name, email, alt phone) of
	// contacts a row matches by phone or email, never replacing a value; those rows report
	// "updated".
	UpdateExisting bool `json:"update_existing"`
}

// BulkImport handles POST /api/v1/contacts/bulk-import.
// Upserts a batch of contacts (dedup by phone then email, same rule as Create), so a migration
// can re-run the same payload safely. Each row may optionally carry a caller-supplied `id` for a
// stable crm_contact_id downstream services can reuse as a foreign key — the response always
// reports the ACTUAL id used per row (existing contacts win over a requested id).
//
//	@Summary      Bulk import/upsert contacts
//	@Tags         Contacts
//	@Accept       json
//	@Produce      json
//	@Param        X-Tenant-ID  header  string              true  "Tenant UUID"
//	@Param        request      body    bulkImportRequest   true  "Contacts to import"
//	@Success      200          {object}  BulkImportResult
//	@Security     bearerAuth
//	@Router       /contacts/bulk-import [post]
func (h *Handler) BulkImport(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	var req bulkImportRequest
	if err := httpapi.DecodeJSON(r, &req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}
	if len(req.Contacts) == 0 {
		httpapi.Error(w, http.StatusBadRequest, "empty_batch", "contacts array is required and must be non-empty", nil)
		return
	}
	// One request upserts row by row inside the request, so an unbounded batch could hold a
	// connection for minutes. Callers send larger files in chunks (marketflow-ui sends 500).
	if len(req.Contacts) > MaxBulkImportRows {
		httpapi.Error(w, http.StatusRequestEntityTooLarge, "batch_too_large",
			fmt.Sprintf("send at most %d contacts per request", MaxBulkImportRows), nil)
		return
	}

	rows := make([]BulkImportRow, 0, len(req.Contacts))
	for _, c := range req.Contacts {
		invalid := ""
		if c.Birthday.Err != nil {
			invalid = c.Birthday.Err.Error()
		}
		rows = append(rows, BulkImportRow{
			Birthday:        c.Birthday.Value,
			AltPhone:        c.AltPhone,
			Invalid:         invalid,
			ExternalRef:     c.ExternalRef,
			ID:              c.ID,
			Email:           c.Email,
			Phone:           c.Phone,
			FirstName:       c.FirstName,
			LastName:        c.LastName,
			ContactType:     c.ContactType,
			LifecycleStage:  c.LifecycleStage,
			Metadata:        c.Metadata,
			SubscribedEmail: c.SubscribedEmail,
		})
	}

	// A signed-in user's own import stops at the plan's contact limit and says so; a service's
	// sync or migration (internal route, service key) keeps every row (owner, 2026-12-02).
	claims, _ := authclient.ClaimsFromContext(r.Context())
	stopAtLimit := claims == nil || !claims.IsService
	result, err := h.service.BulkImport(r.Context(), tenantID, rows, BulkImportOptions{
		StopAtLimit:    stopAtLimit,
		UpdateExisting: req.UpdateExisting,
	})
	if err != nil {
		h.logger.Error("bulk import failed", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "bulk_import_failed", "failed to bulk import contacts", nil)
		return
	}

	httpapi.JSON(w, http.StatusOK, result)
}
