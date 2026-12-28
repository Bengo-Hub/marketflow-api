package adsmanager

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/platform/fieldsuggest"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// A headline written for the owner (owner, 2026-12-08: the Digitika boost went out with no
// headline until I typed "Coding class for kids 6–10 in Kisumu"). When a boost has none, the
// field writer in marketflow-ai (meta_ad_headline) writes one from the brief, the ad text, the
// head office city and the business's facts; when the writer is off, slow or refuses, the brief's
// title stands in. Neither ever blocks the launch: a boost with no brief and no writer simply
// goes out as before.

// FieldMetaHeadline is the writer field for a Meta boost headline.
const FieldMetaHeadline = "meta_ad_headline"

// HeadlineMax is the longest headline written for the owner: Meta shows about 40 characters under
// the video before cutting it.
const HeadlineMax = 40

// KeyHeadlineWriterSeconds is the platform setting for how long a boost waits for the writer, in
// seconds (default 20, at most 60); the writer client's own tries stop when it runs out.
const KeyHeadlineWriterSeconds = "ads.meta.headline_writer_timeout_s"

const (
	defaultHeadlineWait = 20 * time.Second
	maxHeadlineWait     = 60 * time.Second
)

// headlineWait is the bounded wait for the writer.
func (h *Handler) headlineWait(ctx context.Context) time.Duration {
	if h.DB == nil {
		return defaultHeadlineWait
	}
	n, err := strconv.Atoi(strings.TrimSpace(svcconfig.Value(ctx, h.DB, uuid.Nil, KeyHeadlineWriterSeconds)))
	if err != nil || n <= 0 {
		return defaultHeadlineWait
	}
	return min(time.Duration(n)*time.Second, maxHeadlineWait)
}

// headlineForm is what the writer reads about this boost (data, never instructions to it).
func (h *Handler) headlineForm(ctx context.Context, tid uuid.UUID, briefTitle, message, objective string) map[string]string {
	form := map[string]string{"brief_title": strings.TrimSpace(briefTitle), "offer": strings.TrimSpace(briefTitle),
		"message": strings.TrimSpace(message), "goal": objective, "cta": boostCTAWords(objective)}
	if h.BusinessCity != nil {
		form["city"] = h.BusinessCity(ctx, tid)
	}
	return form
}

// boostCTAWords is the button a boost of this objective shows, in words.
func boostCTAWords(objective string) string {
	switch objective {
	case GoalWhatsApp, GoalSales, outcomeEngagement, outcomeSales:
		return "Send WhatsApp message"
	case GoalLeads, outcomeLeads:
		return "Sign up"
	}
	return "Learn more"
}

// suggestHeadline asks the writer for a headline within the configured wait; "" when it is off,
// fails or answers nothing usable.
func (h *Handler) suggestHeadline(ctx context.Context, tid uuid.UUID, form map[string]string) string {
	if h.Writer == nil {
		return ""
	}
	cctx, cancel := context.WithTimeout(ctx, h.headlineWait(ctx))
	defer cancel()
	res, err := h.Writer.Suggest(cctx, tid, FieldMetaHeadline, form)
	if err != nil {
		if !errors.Is(err, fieldsuggest.ErrOff) && h.Logger != nil {
			h.Logger.Info("boost headline not written", zap.String("tenant", tid.String()), zap.Error(err))
		}
		return ""
	}
	return clipHeadline(res.Text)
}

// launchHeadline is the headline a boost goes out with: the one typed, else one written for the
// owner, else the brief's title cut to HeadlineMax, else none.
func (h *Handler) launchHeadline(ctx context.Context, tid, versionID uuid.UUID, in BoostInput) string {
	if typed := strings.TrimSpace(in.Headline); typed != "" {
		return typed
	}
	title := ""
	if h.DB != nil {
		title = h.briefTitle(ctx, versionID)
	}
	if s := h.suggestHeadline(ctx, tid, h.headlineForm(ctx, tid, title, in.Message, in.Objective)); s != "" {
		return s
	}
	return clipHeadline(title)
}

// reviewHeadline is the headline the review suggests for the asset's brief, "" when there is none.
func (h *Handler) reviewHeadline(ctx context.Context, tid uuid.UUID, in ReviewInput) string {
	title := ""
	if h.DB != nil {
		if aid, err := uuid.Parse(strings.TrimSpace(in.AssetID)); err == nil {
			if a, err := h.DB.CreativeAsset.Query().Where(creativeasset.IDEQ(aid), creativeasset.TenantIDEQ(tid)).Only(ctx); err == nil {
				title = h.briefTitle(ctx, a.VersionID)
			}
		}
	}
	if s := h.suggestHeadline(ctx, tid, h.headlineForm(ctx, tid, title, in.Message, in.Objective)); s != "" {
		return s
	}
	return clipHeadline(title)
}

// clipHeadline is s on one line, cut to HeadlineMax characters at a word when it can, with no
// dangling punctuation.
func clipHeadline(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	rs := []rune(s)
	if len(rs) <= HeadlineMax {
		return s
	}
	cut := string(rs[:HeadlineMax])
	if i := strings.LastIndex(cut, " "); i > HeadlineMax/2 {
		cut = cut[:i]
	}
	return strings.TrimRight(strings.TrimSpace(cut), ",;:-")
}
