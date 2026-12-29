package leads

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	entcontact "github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/deal"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/nurtureenrollment"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
	"github.com/bengobox/marketflow-api/internal/modules/deals"
	"github.com/bengobox/marketflow-api/internal/platform/adconversions"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// A lead who buys is a customer (owner's plan of 2026-12-26, phase 6). Only a person could say so
// before: 2,051 sales had reached the CRM by 29 December and not one lead was converted, so the
// reports, the ad accounts and the follow-up after a sale never heard of them.

// service_config keys (platform row, a tenant row overrides) and the fallback.
const (
	// KeyConvertOnSale is "off" to leave a lead's status to people.
	KeyConvertOnSale = "leads.convert_on_sale"
	// KeySaleWindow is how old a lead may be for a sale to count as its result.
	KeySaleWindow = "leads.convert_on_sale_window"

	defaultSaleWindow = 90 * 24 * time.Hour
	// saleGrace lets a sale that carries only its day match a lead made later that day.
	saleGrace = 24 * time.Hour
)

const (
	// MetaSale is the purchase that converted the lead: {ref, source, amount, currency, at}.
	MetaSale = "sale"
	// ExitConverted is the exit reason of a follow-up that ended because the lead bought, the same
	// one the follow-up itself writes when it finds the lead converted at its next step.
	ExitConverted = "lead_converted"
)

// Where a sale came from.
const (
	SalePOS     = "pos"
	SaleOrder   = "order"
	SalePayment = "payment"
	SaleDeal    = "deal"
)

// Buyer is who bought: the CRM contact, or the email and phone given at the payment.
type Buyer struct {
	ContactID    uuid.UUID
	Email, Phone string
}

// Sale is one purchase.
type Sale struct {
	Ref      string // "pos:<order>", "ordering:<order>", "payment:<intent>", "deal:<deal>"
	Source   string
	Amount   float64
	Currency string
	At       time.Time
	// Reported: the ad accounts hear of this sale from its own event.
	Reported bool
}

// ConvertOnSale marks the buyer's lead converted, and returns it; nil when they have no open one.
// Only their newest lead counts, so a later purchase never converts an older enquiry. It is safe to
// call again for the same sale.
func (s *Service) ConvertOnSale(ctx context.Context, tenantID uuid.UUID, b Buyer, sale Sale) (*ent.Lead, error) {
	// A free item is not a purchase; a won deal without a value is.
	if sale.Amount <= 0 && sale.Source != SaleDeal {
		return nil, nil
	}
	if strings.EqualFold(svcconfig.Value(ctx, s.client, tenantID, KeyConvertOnSale), "off") {
		return nil, nil
	}
	l, err := s.leadOfBuyer(ctx, tenantID, b, sale.At)
	if err != nil {
		return nil, fmt.Errorf("lead of a sale: %w", err)
	}
	if l == nil {
		return nil, nil
	}
	// The link lets later purchases be credited to the same ad.
	if b.ContactID != uuid.Nil {
		if err := s.client.Contact.Update().Where(entcontact.ID(b.ContactID), entcontact.TenantID(tenantID), entcontact.LeadIDIsNil()).
			SetLeadID(l.ID).Exec(ctx); err != nil {
			return nil, fmt.Errorf("lead of a sale: link contact: %w", err)
		}
	}
	return s.convert(ctx, l, sale)
}

// DealWon converts the lead of a deal a person marked won, or its contact's lead when the deal was
// made by hand.
func (s *Service) DealWon(ctx context.Context, d *ent.Deal) error {
	sale := Sale{Ref: "deal:" + d.ID.String(), Source: SaleDeal, Currency: d.Currency, At: time.Now()}
	if d.Value != nil {
		sale.Amount = *d.Value
	}
	if d.LeadID == nil {
		if d.ContactID == nil {
			return nil
		}
		_, err := s.ConvertOnSale(ctx, d.TenantID, Buyer{ContactID: *d.ContactID}, sale)
		return err
	}
	l, err := s.client.Lead.Query().Where(lead.ID(*d.LeadID), lead.TenantID(d.TenantID)).Only(ctx)
	if ent.IsNotFound(err) || err == nil && l.Status == "converted" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lead of a won deal: %w", err)
	}
	_, err = s.convert(ctx, l, sale)
	return err
}

// leadOfBuyer is the buyer's newest customer lead from before the sale, or nil when they have none,
// or it is converted already. A lost lead is left alone: a person closed or deleted it.
func (s *Service) leadOfBuyer(ctx context.Context, tenantID uuid.UUID, b Buyer, at time.Time) (*ent.Lead, error) {
	var same []predicate.Lead
	add := func(email, phone *string) {
		if e, p := matchKeys(email, phone); e != "" || p != "" {
			same = append(same, samePerson(e, p))
		}
	}
	add(&b.Email, &b.Phone)
	if b.ContactID != uuid.Nil {
		c, err := s.client.Contact.Query().Where(entcontact.ID(b.ContactID), entcontact.TenantID(tenantID)).Only(ctx)
		if err != nil && !ent.IsNotFound(err) {
			return nil, err
		}
		if c != nil {
			add(c.Email, c.Phone)
			if c.LeadID != nil {
				same = append(same, lead.ID(*c.LeadID))
			}
		}
	}
	if len(same) == 0 {
		return nil, nil
	}
	window := svcconfig.Duration(ctx, s.client, tenantID, KeySaleWindow, defaultSaleWindow, 24*time.Hour, 365*24*time.Hour)
	l, err := s.client.Lead.Query().
		Where(lead.TenantID(tenantID), lead.LeadTypeEQ(customerType), lead.StatusNEQ("lost"),
			lead.CreatedAtGTE(at.Add(-window)), lead.CreatedAtLTE(at.Add(saleGrace)), lead.Or(same...)).
		Order(ent.Desc(lead.FieldCreatedAt), ent.Desc(lead.FieldID)).First(ctx)
	if ent.IsNotFound(err) || err == nil && l.Status == "converted" {
		return nil, nil
	}
	return l, err
}

// convert saves the sale on the lead with its new status (Update tells the ad accounts), ends its
// follow-ups and wins its deal. Once the status is saved the conversion stands: the rest only logs.
func (s *Service) convert(ctx context.Context, l *ent.Lead, sale Sale) (*ent.Lead, error) {
	status, log := "converted", s.logger.With(zap.String("lead", l.ID.String()), zap.String("sale", sale.Ref))
	out, err := s.Update(ctx, l.TenantID, l.ID, UpdateInput{Status: &status, Metadata: map[string]any{MetaSale: map[string]any{
		"ref": sale.Ref, "source": sale.Source, "amount": sale.Amount, "currency": sale.Currency, "at": sale.At.UTC().Format(time.RFC3339)}}})
	if err != nil {
		return nil, fmt.Errorf("convert lead: %w", err)
	}
	log.Info("lead converted by a sale", zap.String("source", sale.Source))
	// "Are you still interested?" must not reach somebody who bought.
	if err := s.client.NurtureEnrollment.Update().
		Where(nurtureenrollment.TenantID(l.TenantID), nurtureenrollment.LeadID(l.ID), nurtureenrollment.StatusEQ("active")).
		SetStatus("cancelled").SetExitReason(ExitConverted).SetCompletedAt(time.Now()).ClearNextStepAt().Exec(ctx); err != nil {
		log.Error("follow-ups of a customer not ended", zap.Error(err))
	}
	if !sale.Reported && sale.Amount > 0 {
		if _, err := adconversions.Enqueue(ctx, s.client, out, adconversions.Conversion{Name: adconversions.Purchase,
			Ref: sale.Ref, Value: sale.Amount, Currency: sale.Currency, Source: sale.Source}); err != nil {
			log.Warn("sale not reported to the ad accounts", zap.Error(err))
		}
	}
	if sale.Source != SaleDeal {
		if err := s.winDeal(ctx, out, sale); err != nil {
			log.Error("deal of a customer not won", zap.Error(err))
		}
	}
	return out, nil
}

// winDeal closes the lead's open deal when the sale covers its value. A smaller sale or a deal
// without a value says nothing about it, so it stays open for a person.
func (s *Service) winDeal(ctx context.Context, l *ent.Lead, sale Sale) error {
	d, err := s.client.Deal.Query().
		Where(deal.TenantID(l.TenantID), deal.LeadID(l.ID), deal.StatusEQ("open"), deal.ValueGT(0), deal.ValueLTE(sale.Amount+0.005),
			deal.CurrencyEqualFold(sale.Currency)).
		Order(ent.Desc(deal.FieldValue), ent.Asc(deal.FieldID)).First(ctx)
	if ent.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = deals.NewService(s.client, s.logger).MarkWon(ctx, l.TenantID, d.ID)
	return err
}
