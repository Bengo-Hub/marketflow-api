package worker

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/providersetting"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// Google Calendar has no ConnectedAccount row: a tenant's connection is its google_calendar/oauth
// settings, and the card showed "Connected" for as long as they were active, even after Google
// dropped the grant (17 December 2026: a failed Search Console connect revoked Codevertex's whole
// Google grant and the Calendar card still said connected). So the daily check renews each
// tenant's Calendar refresh token like checkGoogle does for YouTube: invalid_grant marks the
// refresh_token row expired, the card asks for a reconnect, and the admins are told once. The
// daily use also keeps a quiet calendar's token from lapsing after six months unused.
const (
	calendarProvider = "google_calendar"
	calendarName     = "oauth"
	// calendarNoticeName and calendarNoticeType are how the reconnect notice lists it:
	// "- Google Calendar (meeting bookings) has stopped working".
	calendarNoticeName = "Google Calendar"
	calendarNoticeType = "meeting_bookings"
)

// calendarTokens renews tenants' Google Calendar refresh tokens for the daily check.
type calendarTokens struct {
	OAuth google.OAuth
	// Client loads the platform Calendar OAuth client (a field so tests need not write it).
	Client func(ctx context.Context) (google.Client, error)
}

func newCalendarTokens(j *ConnectedTokenHealth) *calendarTokens {
	return &calendarTokens{Client: func(ctx context.Context) (google.Client, error) {
		c, _, err := google.LoadClient(ctx, j.db, j.keys, calendarProvider, calendarName)
		return c, err
	}}
}

// checkGoogleCalendar renews every connected tenant's Calendar token and lists the revoked ones.
// No platform Calendar client means nothing can be connected, so nothing is checked. Google down
// or slow is left for the next run.
func (j *ConnectedTokenHealth) checkGoogleCalendar(ctx context.Context, notices map[uuid.UUID][]tokenNotice) (int, error) {
	client, err := j.calendar.Client(ctx)
	if err != nil {
		return 0, nil
	}
	checked := 0
	var after uuid.UUID
	for batch := 0; batch < tokenHealthMaxBatches; batch++ {
		q := j.db.ProviderSetting.Query().
			Where(
				providersetting.TenantIDNEQ("platform"),
				providersetting.ProviderTypeEQ(calendarProvider),
				providersetting.ProviderNameEQ(calendarName),
				providersetting.KeyEQ("refresh_token"),
				providersetting.IsActiveEQ(true),
				providersetting.StatusEQ("active"),
			).
			Order(ent.Asc(providersetting.FieldID)).
			Limit(tokenHealthBatch)
		if after != uuid.Nil {
			q = q.Where(providersetting.IDGT(after))
		}
		rows, err := q.All(ctx)
		if err != nil {
			return checked, err
		}
		for _, row := range rows {
			after = row.ID
			if ctx.Err() != nil {
				return checked, ctx.Err()
			}
			tenantID, perr := uuid.Parse(row.TenantID)
			if perr != nil {
				continue
			}
			refresh, err := j.keys.SettingValue(ctx, j.db, row)
			if err != nil || refresh == "" {
				continue
			}
			checked++
			_, err = j.calendar.OAuth.Refresh(ctx, client, refresh)
			var te *google.TokenError
			if err == nil || !errors.As(err, &te) || !te.Revoked() {
				if err != nil {
					j.logger.Warn("google calendar token not renewed", zap.String("tenant", row.TenantID), zap.Error(err))
				}
				continue
			}
			if uerr := j.db.ProviderSetting.UpdateOneID(row.ID).
				Where(providersetting.StatusEQ("active")).
				SetStatus(calendarExpired).Exec(ctx); uerr != nil && !ent.IsNotFound(uerr) {
				j.logger.Warn("google calendar token not marked expired", zap.String("tenant", row.TenantID), zap.Error(uerr))
				continue
			}
			notices[tenantID] = append(notices[tenantID], tokenNotice{Name: calendarNoticeName, Type: calendarNoticeType, Expired: true})
		}
		if len(rows) < tokenHealthBatch {
			break
		}
	}
	return checked, nil
}

// calendarExpired is the refresh_token row's status once Google refused it. Connecting again
// rewrites the row as active (integrations upsertTenantKV).
const calendarExpired = "expired"
