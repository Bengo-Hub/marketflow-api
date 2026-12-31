package contacts

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/chatsession"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/deal"
	"github.com/bengobox/marketflow-api/internal/ent/nurtureenrollment"
	"github.com/bengobox/marketflow-api/internal/ent/scheduledmeeting"
	"github.com/bengobox/marketflow-api/internal/outbox"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// turnedOn is true when an update switches a consent flag from off to on.
func turnedOn(next *bool, current bool) bool {
	return next != nil && *next && !current
}

// nationalSubscriberDigits strips non-digits and returns the last 9 digits — the Kenyan national
// subscriber number, format-agnostic ("0712345678", "254712345678" and "+254 712 345 678" all
// reduce to "712345678"). Mirrors the exact convention pos-api already uses for loyalty phone
// matching (internal/http/handlers/loyalty.go) — reused here rather than reinvented so "the same
// phone" means the same thing fleet-wide.
func nationalSubscriberDigits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteByte(byte(r))
		}
	}
	d := b.String()
	if len(d) > 9 {
		return d[len(d)-9:]
	}
	return d
}

// Service handles contact business logic.
type Service struct {
	client *ent.Client
	logger *zap.Logger
	// removeCalendarEvent removes a meeting's Google Calendar event before an erasure (erase.go);
	// nil leaves the events alone.
	removeCalendarEvent CalendarEventRemover
	// contactLimit holds contacts to the plan's max_contacts (WithContactLimit); nil keeps all.
	contactLimit ContactLimit
	// identityCodes confirms changes to a shared person's email or phone (persons_identity.go);
	// nil turns the feature off.
	identityCodes *IdentityCodes
}

// NewService creates a new contact service.
func NewService(client *ent.Client, logger *zap.Logger) *Service {
	return &Service{
		client: client,
		logger: logger.Named("contacts"),
	}
}

// CreateInput contains the data needed to create a contact.
type CreateInput struct {
	TenantID         uuid.UUID
	Email            *string
	Phone            *string
	FirstName        *string
	LastName         *string
	ContactType      string
	LeadID           *uuid.UUID
	FLPCustomerID    *string
	ProductInterests []string
	Metadata         map[string]any
	// Birthday is set on a new contact. Validate it first (ValidateBirthday).
	Birthday *Birthday
}

// UpdateInput contains the data to update a contact.
type UpdateInput struct {
	Email            *string
	Phone            *string
	FirstName        *string
	LastName         *string
	ContactType      *string
	FLPCustomerID    *string
	TotalCC          *float64
	TotalOrders      *int
	ProductInterests []string
	SubscribedEmail  *bool
	SubscribedSMS    *bool
	// OptedOut says the person turned marketing off: the opt-out is recorded on every channel.
	OptedOut bool
	Metadata map[string]any
	// Birthday replaces the contact's birthday; ClearBirthday removes it.
	Birthday      *Birthday
	ClearBirthday bool
}

// ListInput contains filtering/pagination for listing contacts.
type ListInput struct {
	TenantID    uuid.UUID
	ContactType *string
	Query       *string // optional name/email substring search
	Limit       int
	Offset      int
}

// normalizeEmail lowercases+trims an email for dedup comparison — mirrors EmailEqualFold's
// semantics but as a value we can also persist for a DB-enforced unique index.
func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// findExistingContact runs Create's dedup lookup, extracted so the initial optimistic check and the
// post-constraint-error re-resolve use the exact same logic. The shared person decides first
// (persons phase 3): the person holding this email or phone, then this tenant's contact linked to
// it. That catches a contact whose copied columns still hold an old value after a confirmed
// change. The copied columns (email first, then phone) are the fallback for unlinked contacts.
func (s *Service) findExistingContact(ctx context.Context, tenantID uuid.UUID, email, phone *string) (*ent.Contact, error) {
	if c := s.contactViaPerson(ctx, tenantID, email, phone); c != nil {
		return c, nil
	}
	emailNorm, phoneDigits := "", ""
	if email != nil {
		emailNorm = normalizeEmail(*email)
	}
	if phone != nil {
		phoneDigits = nationalSubscriberDigits(*phone)
	}
	if emailNorm != "" {
		if existing, err := s.client.Contact.Query().
			Where(contact.TenantID(tenantID), contact.EmailNormalizedEQ(emailNorm)).
			First(ctx); err == nil {
			return existing, nil
		}
	}
	if phoneDigits != "" {
		if existing, err := s.client.Contact.Query().
			Where(contact.TenantID(tenantID), contact.PhoneSubscriberDigitsEQ(phoneDigits)).
			First(ctx); err == nil {
			return existing, nil
		}
	}
	return nil, nil
}

// Create creates a new contact with deduplication by email/phone. Dedup is format-agnostic: email
// compares case-insensitively (trimmed+lowercased) and phone compares by national subscriber
// digits (last 9) — a customer entered once as "0712345678" and again as "+254 712 345 678" or
// "254712345678" is the SAME contact, not three. Previously this compared raw, unnormalized
// strings, so any formatting difference across callers (POS till entry vs. checkout autofill vs.
// treasury's Add-Client modal) silently created a new Contact row per format — which then split
// that customer's downstream AR/loyalty history across multiple linked ledgers (see
// arpa.ReconcileSplitCustomerBalances, which explicitly cannot heal a split caused upstream here:
// it refuses to merge across >1 distinct crm_contact_id). The ORIGINAL stored value's format is
// left untouched (never rewritten) — only the comparison is normalized — so this never disturbs
// whatever dialable/display format a phone was first saved in.
//
// Atomicity: the dedup check above is a plain read, not a lock — two concurrent Create calls for
// the SAME phone/email (a POS double-submit, an S2S retry, a loyalty registration racing a
// checkout) can both pass it and both attempt an insert. email_normalized/phone_subscriber_digits
// carry partial unique DB indexes for exactly this reason: the loser's insert is rejected with a
// constraint error, which is caught below and turned into a re-resolve of the winner's row instead
// of an error — making this genuinely atomic create-or-get, not just "usually correct".
func (s *Service) Create(ctx context.Context, in CreateInput) (*ent.Contact, error) {
	emailNorm := ""
	if in.Email != nil {
		emailNorm = normalizeEmail(*in.Email)
	}
	phoneDigits := ""
	if in.Phone != nil {
		phoneDigits = nationalSubscriberDigits(*in.Phone)
	}

	if existing, _ := s.findExistingContact(ctx, in.TenantID, in.Email, in.Phone); existing != nil {
		s.logger.Info("contact already exists, returning existing", zap.String("id", existing.ID.String()))
		return existing, nil
	}

	// Link to the one person behind these details instead of making another copy of them for this
	// tenant (owner, 7 December 2026). A tenant that already links to the person gets its contact.
	link, err := s.resolvePerson(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("create contact: %w", err)
	}
	if link.PersonID != uuid.Nil {
		if existing, qerr := s.client.Contact.Query().
			Where(contact.TenantID(in.TenantID), contact.PersonID(link.PersonID)).First(ctx); qerr == nil {
			return existing, nil
		}
	}
	if cm := conflictMeta(link); cm != nil {
		in.Metadata = mergeContactMeta(in.Metadata, cm)
	}

	// A contact typed in by hand never gets here past the limit (the plan gate on POST /contacts);
	// one from POS, ordering, a lead or a sync is kept, flagged, and the owner is told.
	keptOver := s.overLimit(ctx, in.TenantID)
	if keptOver >= 0 {
		in.Metadata = mergeContactMeta(in.Metadata, map[string]any{MetaOverLimit: "max_contacts"})
	}

	// The contact and its crm.contact.created event commit together, so an agent
	// that runs on new contacts never misses one.
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("create contact: begin tx: %w", err)
	}
	builder := tx.Contact.Create().
		SetTenantID(in.TenantID).
		SetContactType(in.ContactType)
	if link.PersonID != uuid.Nil {
		builder.SetPersonID(link.PersonID)
	}

	if in.Email != nil {
		builder.SetNillableEmail(in.Email)
	}
	if emailNorm != "" {
		builder.SetEmailNormalized(emailNorm)
	}
	if in.Phone != nil {
		builder.SetNillablePhone(in.Phone)
	}
	if phoneDigits != "" {
		builder.SetPhoneSubscriberDigits(phoneDigits)
	}
	if in.FirstName != nil {
		builder.SetNillableFirstName(in.FirstName)
	}
	if in.LastName != nil {
		builder.SetNillableLastName(in.LastName)
	}
	if in.LeadID != nil {
		builder.SetNillableLeadID(in.LeadID)
	}
	if in.FLPCustomerID != nil {
		builder.SetNillableFlpCustomerID(in.FLPCustomerID)
	}
	if in.ProductInterests != nil {
		builder.SetProductInterests(in.ProductInterests)
	}
	if in.Metadata != nil {
		builder.SetMetadata(in.Metadata)
	}
	if in.Birthday != nil {
		builder.SetBirthMonth(in.Birthday.Month).SetBirthDay(in.Birthday.Day).SetNillableBirthYear(in.Birthday.Year)
	}

	result, err := builder.Save(ctx)
	if err == nil {
		err = outbox.Enqueue(ctx, tx.OutboxEvent, contactCreatedEvent(result))
	}
	if err == nil {
		err = tx.Commit()
	} else {
		_ = tx.Rollback()
	}
	if err != nil {
		if ent.IsConstraintError(err) {
			if existing, ferr := s.findExistingContact(ctx, in.TenantID, in.Email, in.Phone); ferr == nil && existing != nil {
				s.logger.Info("contact create lost a race, returning the winner",
					zap.String("id", existing.ID.String()))
				return existing, nil
			}
			if link.PersonID != uuid.Nil {
				if existing, qerr := s.client.Contact.Query().
					Where(contact.TenantID(in.TenantID), contact.PersonID(link.PersonID)).First(ctx); qerr == nil {
					return existing, nil
				}
			}
		}
		return nil, fmt.Errorf("create contact: %w", err)
	}

	s.logger.Info("contact created",
		zap.String("id", result.ID.String()),
		zap.String("tenant_id", in.TenantID.String()),
	)
	if keptOver >= 0 {
		s.contactLimit.Kept(in.TenantID, keptOver)
	}

	return result, nil
}

// Get retrieves a contact by ID within a tenant.
func (s *Service) Get(ctx context.Context, tenantID, contactID uuid.UUID) (*ent.Contact, error) {
	result, err := s.client.Contact.Query().
		Where(
			contact.ID(contactID),
			contact.TenantID(tenantID),
		).
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("get contact: %w", err)
	}
	return result, nil
}

// List retrieves contacts with filtering and pagination.
func (s *Service) List(ctx context.Context, in ListInput) ([]*ent.Contact, int, error) {
	query := s.client.Contact.Query().
		Where(contact.TenantID(in.TenantID))

	if in.ContactType != nil {
		query = query.Where(contact.ContactTypeEQ(*in.ContactType))
	}
	if in.Query != nil {
		if m := matchQuery(*in.Query); m != nil {
			query = query.Where(m)
		}
	}

	total, err := query.Clone().Count(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("count contacts: %w", err)
	}

	if in.Limit <= 0 {
		in.Limit = 20
	}
	if in.Limit > 100 {
		in.Limit = 100
	}

	results, err := query.
		Order(ent.Desc(contact.FieldCreatedAt)).
		Limit(in.Limit).
		Offset(in.Offset).
		All(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("list contacts: %w", err)
	}

	return results, total, nil
}

// Update updates a contact.
func (s *Service) Update(ctx context.Context, tenantID, contactID uuid.UUID, in UpdateInput) (*ent.Contact, error) {
	existing, err := s.Get(ctx, tenantID, contactID)
	if err != nil {
		return nil, err
	}

	changed := changedIdentityFields(existing, in)

	// A tenant's edit never changes the shared person (owner, 7 December 2026: changing an
	// existing email or phone needs the customer's confirmation). A linked contact whose email or
	// phone changes links instead to whoever holds the new details; the old person stays as it is
	// for every other tenant.
	var relink *linkResult
	if existing.PersonID != nil && (slices.Contains(changed, "email") || slices.Contains(changed, "phone")) {
		next := CreateInput{TenantID: tenantID, Email: existing.Email, Phone: existing.Phone, FirstName: existing.FirstName, LastName: existing.LastName}
		if in.Email != nil {
			next.Email = in.Email
		}
		if in.Phone != nil {
			next.Phone = in.Phone
		}
		r, lerr := s.resolvePerson(ctx, next)
		if lerr != nil {
			return nil, fmt.Errorf("update contact: %w", lerr)
		}
		relink = &r
	}

	// The update and its crm.contact.updated event commit together.
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("update contact: begin tx: %w", err)
	}
	builder := tx.Contact.UpdateOne(existing)
	if relink != nil {
		if relink.PersonID == uuid.Nil {
			builder.ClearPersonID()
		} else {
			builder.SetPersonID(relink.PersonID)
		}
		if cm := conflictMeta(*relink); cm != nil {
			if in.Metadata == nil {
				in.Metadata = mergeContactMeta(existing.Metadata, cm)
			} else {
				in.Metadata = mergeContactMeta(in.Metadata, cm)
			}
		}
	}

	// Recompute the normalized dedup columns whenever email/phone changes — otherwise a manual
	// edit could silently leave email_normalized/phone_subscriber_digits stale, letting a future
	// Create's dedup check (or the unique index) miss or wrongly block on the OLD value.
	if in.Email != nil {
		builder.SetNillableEmail(in.Email)
		if norm := normalizeEmail(*in.Email); norm != "" {
			builder.SetEmailNormalized(norm)
		} else {
			builder.ClearEmailNormalized()
		}
	}
	if in.Phone != nil {
		builder.SetNillablePhone(in.Phone)
		if digits := nationalSubscriberDigits(*in.Phone); digits != "" {
			builder.SetPhoneSubscriberDigits(digits)
		} else {
			builder.ClearPhoneSubscriberDigits()
		}
	}
	if in.FirstName != nil {
		builder.SetNillableFirstName(in.FirstName)
	}
	if in.LastName != nil {
		builder.SetNillableLastName(in.LastName)
	}
	if in.ContactType != nil {
		builder.SetContactType(*in.ContactType)
	}
	if in.FLPCustomerID != nil {
		builder.SetNillableFlpCustomerID(in.FLPCustomerID)
	}
	if in.TotalCC != nil {
		builder.SetTotalCc(*in.TotalCC)
	}
	if in.TotalOrders != nil {
		builder.SetTotalOrders(*in.TotalOrders)
	}
	if in.ProductInterests != nil {
		builder.SetProductInterests(in.ProductInterests)
	}
	if in.SubscribedEmail != nil {
		builder.SetSubscribedEmail(*in.SubscribedEmail)
	}
	if in.SubscribedSMS != nil {
		builder.SetSubscribedSms(*in.SubscribedSMS)
	}
	switch {
	case in.Birthday != nil:
		builder.SetBirthMonth(in.Birthday.Month).SetBirthDay(in.Birthday.Day)
		if in.Birthday.Year != nil {
			builder.SetBirthYear(*in.Birthday.Year)
		} else {
			builder.ClearBirthYear()
		}
	case in.ClearBirthday:
		builder.ClearBirthMonth().ClearBirthDay().ClearBirthYear()
	}
	meta := in.Metadata
	// Ticking "subscribed" is the business recording that this person agreed to marketing: keep
	// when and how, which the broadcast engine needs (KDPA s.37) to treat the consent as recorded.
	if turnedOn(in.SubscribedEmail, existing.SubscribedEmail) || turnedOn(in.SubscribedSMS, existing.SubscribedSms) {
		if meta == nil {
			meta = map[string]any{}
			for k, v := range existing.Metadata {
				meta[k] = v
			}
		}
		if src, _ := meta["consent_source"].(string); src == "" || src == "legacy_unverified" {
			meta["consent_source"] = "recorded_by_staff"
			meta["consent_at"] = time.Now().UTC().Format(time.RFC3339)
		}
	}
	// Turning a channel off is the person saying no: keep when, or the default would turn it on again.
	if in.OptedOut || in.SubscribedEmail != nil || in.SubscribedSMS != nil {
		if off := newlyOff(existing, in, MarketingDefaultOn(ctx, s.client, tenantID)); len(off) > 0 {
			base := meta
			if base == nil {
				base = existing.Metadata
			}
			meta = withOptOut(base, off, time.Now())
		}
	}
	if meta != nil {
		builder.SetMetadata(meta)
	}

	result, err := builder.Save(ctx)
	if err == nil && len(changed) > 0 {
		err = outbox.Enqueue(ctx, tx.OutboxEvent, contactUpdatedEvent(result, changed))
	}
	if err == nil {
		err = tx.Commit()
	} else {
		_ = tx.Rollback()
	}
	if err != nil {
		if ent.IsConstraintError(err) {
			return nil, fmt.Errorf("update contact: email or phone already belongs to another contact for this tenant: %w", err)
		}
		return nil, fmt.Errorf("update contact: %w", err)
	}

	return result, nil
}

// changedIdentityFields lists the identity fields an update really changes, compared the way
// dedup compares them (email case-insensitive, phone by subscriber digits).
func changedIdentityFields(existing *ent.Contact, in UpdateInput) []string {
	deref := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	var changed []string
	if in.Email != nil && normalizeEmail(*in.Email) != normalizeEmail(deref(existing.Email)) {
		changed = append(changed, "email")
	}
	if in.Phone != nil && nationalSubscriberDigits(*in.Phone) != nationalSubscriberDigits(deref(existing.Phone)) {
		changed = append(changed, "phone")
	}
	if in.FirstName != nil && *in.FirstName != deref(existing.FirstName) {
		changed = append(changed, "first_name")
	}
	if in.LastName != nil && *in.LastName != deref(existing.LastName) {
		changed = append(changed, "last_name")
	}
	return changed
}

// GetMany loads the contacts of one tenant by id. Ids that do not exist or belong to another
// tenant are left out.
func (s *Service) GetMany(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]*ent.Contact, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.client.Contact.Query().
		Where(contact.IDIn(ids...), contact.TenantID(tenantID)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("get contacts: %w", err)
	}
	return rows, nil
}

// MergeResult reports what Merge repointed.
type MergeResult struct {
	SurvivorID uuid.UUID   `json:"survivor_id"`
	MergedIDs  []uuid.UUID `json:"merged_ids"`
	DealsMoved int         `json:"deals_moved"`
	ChatsMoved int         `json:"chats_moved"`
}

// Merge folds one or more duplicate contacts into a single survivor, the fix for contacts split
// by the old exact-string phone/email dedup (see Create's normalization above). In one
// transaction it:
//   - carries onto the survivor whatever it lacks from the duplicates (email, phone, names, FLP
//     id, lead, account, metadata keys such as the imported customer code legacy_contact_id) and
//     adds up their order totals;
//   - repoints marketflow's own references (deals, chat sessions, scheduled meetings, nurture
//     enrollments);
//   - hard deletes the duplicates (2026-10-06: soft-marked duplicates stayed in every list, and
//     their customer code never reached the survivor);
//   - queues crm.contact.merged, so treasury and pos (which own their crm_contact_id rows) repoint
//     and fold their records, e.g. treasury's customer_balances.
func (s *Service) Merge(ctx context.Context, tenantID, survivorID uuid.UUID, duplicateIDs []uuid.UUID) (*MergeResult, error) {
	merged := make([]uuid.UUID, 0, len(duplicateIDs))
	for _, id := range duplicateIDs {
		if id != survivorID {
			merged = append(merged, id)
		}
	}
	if len(merged) == 0 {
		return nil, fmt.Errorf("no distinct duplicate contact ids to merge")
	}

	survivor, err := s.client.Contact.Query().
		Where(contact.ID(survivorID), contact.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("load survivor contact: %w", err)
	}
	if into, ok := survivor.Metadata["merged_into"]; ok {
		return nil, fmt.Errorf("survivor contact was itself already merged into %v — merge into that contact instead", into)
	}
	dups, err := s.client.Contact.Query().
		Where(contact.IDIn(merged...), contact.TenantID(tenantID)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("load duplicate contacts: %w", err)
	}
	if len(dups) != len(merged) {
		return nil, fmt.Errorf("one or more duplicate contact ids do not belong to this tenant")
	}

	event := contactMergedEvent(survivorID, tenantID, merged)

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("contact merge: begin tx: %w", err)
	}
	rollback := func(e error) (*MergeResult, error) {
		_ = tx.Rollback()
		return nil, e
	}

	dealsMoved, chatsMoved, err := repointContactRefs(ctx, tx, merged, survivorID)
	if err != nil {
		return rollback(err)
	}

	// Delete before carrying identity over: the duplicates still hold the email/phone unique keys
	// the survivor may take from them.
	if _, err := tx.Contact.Delete().Where(contact.IDIn(merged...), contact.TenantID(tenantID)).Exec(ctx); err != nil {
		return rollback(fmt.Errorf("delete merged contacts: %w", err))
	}
	if err := applyMergedIdentity(tx.Contact.UpdateOneID(survivorID), survivor, dups).Exec(ctx); err != nil {
		return rollback(fmt.Errorf("carry merged identity onto survivor: %w", err))
	}

	// In the transaction: a merge treasury and pos never hear about leaves their rows pointing
	// at a contact that no longer exists.
	if err := outbox.Enqueue(ctx, tx.OutboxEvent, event); err != nil {
		return rollback(err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("contact merge: commit: %w", err)
	}

	s.logger.Info("contacts merged",
		zap.String("survivor_id", survivorID.String()),
		zap.Int("merged_count", len(merged)),
		zap.Int("deals_moved", dealsMoved),
		zap.Int("chats_moved", chatsMoved),
	)
	return &MergeResult{SurvivorID: survivorID, MergedIDs: merged, DealsMoved: dealsMoved, ChatsMoved: chatsMoved}, nil
}

// repointContactRefs points marketflow's own references to the contacts in merged (deals, chat
// sessions, scheduled meetings, nurture enrollments) at survivor, so the merged contacts can be
// deleted.
func repointContactRefs(ctx context.Context, tx *ent.Tx, merged []uuid.UUID, survivor uuid.UUID) (deals, chats int, err error) {
	if deals, err = tx.Deal.Update().Where(deal.ContactIDIn(merged...)).SetContactID(survivor).Save(ctx); err != nil {
		return 0, 0, fmt.Errorf("repoint deals: %w", err)
	}
	if chats, err = tx.ChatSession.Update().Where(chatsession.ContactIDIn(merged...)).SetContactID(survivor).Save(ctx); err != nil {
		return 0, 0, fmt.Errorf("repoint chat sessions: %w", err)
	}
	if _, err = tx.ScheduledMeeting.Update().Where(scheduledmeeting.ContactIDIn(merged...)).SetContactID(survivor).Save(ctx); err != nil {
		return 0, 0, fmt.Errorf("repoint scheduled meetings: %w", err)
	}
	if _, err = tx.NurtureEnrollment.Update().Where(nurtureenrollment.ContactIDIn(merged...)).SetContactID(survivor).Save(ctx); err != nil {
		return 0, 0, fmt.Errorf("repoint nurture enrollments: %w", err)
	}
	return deals, chats, nil
}

func uuidsToStrings(ids []uuid.UUID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}

// Delete removes a contact.
// Delete permanently removes a contact row. Plain and uncascaded by design — this package owns
// contact IDENTITY only, never financial/order history, so it has nothing else of its own to
// clean up. A caller that owns downstream records keyed on this contact (treasury's
// customer_balances/AR ledger, pos-api's LoyaltyAccount/CustomerBalanceCache) is responsible for
// its OWN pre-checks and cleanup before calling this — see treasury-api's customer-delete
// orchestration, which is the only caller expected to invoke DeleteInternal directly.
func (s *Service) Delete(ctx context.Context, tenantID, contactID uuid.UUID) error {
	// The delete and its crm.contact.deleted event commit together. An id that matched nothing
	// (already gone, or another tenant's) emits nothing.
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("delete contact: begin tx: %w", err)
	}
	// Deleting a customer removes this tenant's link only (owner, 7 December 2026): every other
	// tenant linking the same person keeps it. The person goes once no tenant links to it.
	var personID *uuid.UUID
	if c, gerr := tx.Contact.Query().Where(contact.ID(contactID), contact.TenantID(tenantID)).
		Select(contact.FieldPersonID).Only(ctx); gerr == nil {
		personID = c.PersonID
	}
	n, err := tx.Contact.Delete().
		Where(
			contact.ID(contactID),
			contact.TenantID(tenantID),
		).
		Exec(ctx)
	if err == nil && n > 0 {
		err = dropUnlinkedPerson(ctx, tx, personID)
	}
	if err == nil && n > 0 {
		err = outbox.Enqueue(ctx, tx.OutboxEvent, contactDeletedEvent(contactID, tenantID))
	}
	if err == nil {
		err = tx.Commit()
	} else {
		_ = tx.Rollback()
	}
	if err != nil {
		return fmt.Errorf("delete contact: %w", err)
	}
	return nil
}
