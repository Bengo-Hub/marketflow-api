// Package adinterests finds the interests a Meta ad's audience starts from (owner, 2026-12-28:
// audience signals on every platform where they apply). marketflow-ai's free field writer names them
// for the ad's own offering (field meta_interests) and Meta's interest search keeps the ones its
// targeting knows. The answer stays on the video's version, so the Boost form, the launch and the
// optimiser use the same list and the search runs once per ad.
package adinterests

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/platform/fieldsuggest"
	"github.com/bengobox/marketflow-api/internal/platform/postcaption"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Field is the writer's field.
const Field = "meta_interests"

// Key switches the interests of Meta ads (platform row, tenant row over it): on (default) or off.
const Key = "ads.meta.audience_interests"

// kept is the version metadata key of the interests found.
const kept = "meta_interests"

const (
	writerWait = 15 * time.Second
	searchWait = 10 * time.Second
	atOnce     = 4 // searches at the same time
)

// Finder finds an ad's interests. A nil Finder finds none.
type Finder struct {
	DB     *ent.Client
	Meta   *meta.Client
	Writer *fieldsuggest.Client
	Logger *zap.Logger
}

// On reports whether the tenant's Meta ads get interests.
func On(ctx context.Context, db *ent.Client, tid uuid.UUID) bool {
	return !strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, db, tid, Key)), "off")
}

// For is the interests of the ad made from v, found with the ad account's token; nil when they are
// off or cannot be found now. It never fails an ad: without interests Meta finds the audience alone.
func (f *Finder) For(ctx context.Context, v *ent.CreativeVersion, token string) []meta.Interest {
	if f == nil || v == nil || f.DB == nil || f.Meta == nil || token == "" || !On(ctx, f.DB, v.TenantID) {
		return nil
	}
	if list, ok := Kept(v); ok {
		return list
	}
	form, ok := f.form(ctx, v)
	if !ok {
		return nil // nothing says what the ad is about, so no guess is made
	}
	wctx, cancel := context.WithTimeout(ctx, writerWait)
	res, err := f.Writer.Suggest(wctx, v.TenantID, Field, form)
	cancel()
	if err != nil || len(res.Items) == 0 {
		f.debug("interests not written", v, err)
		return nil
	}
	list, asked := f.known(ctx, token, res.Items)
	if !asked {
		return nil // Meta answered no search: ask again next time
	}
	f.keep(ctx, v, list)
	return list
}

// Kept is the list already found for a version. False when it was never found.
func Kept(v *ent.CreativeVersion) ([]meta.Interest, bool) {
	raw, ok := v.Metadata[kept]
	if !ok {
		return nil, false
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, false
	}
	list := []meta.Interest{}
	return list, json.Unmarshal(b, &list) == nil
}

// form is what the writer reads about the ad (data, never instructions).
func (f *Finder) form(ctx context.Context, v *ent.CreativeVersion) (map[string]string, bool) {
	form := map[string]string{"ad_words": postcaption.Words(v.Copy)}
	if b, err := f.DB.CreativeBrief.Get(ctx, v.BriefID); err == nil && b.TenantID == v.TenantID {
		name, _ := b.Offering["name"].(string)
		about, _ := b.Offering["description"].(string)
		form["ad_name"], form["audience"] = b.Title, b.Audience
		form["offer"] = strings.Trim(strings.TrimSpace(name)+": "+strings.TrimSpace(about), ": ")
		if form["offer"] == "" {
			form["offer"] = b.Title
		}
	}
	return form, strings.TrimSpace(form["offer"]+form["ad_words"]) != ""
}

// known keeps the words Meta's targeting has under the same name, in the writer's order. False when
// no search was answered.
func (f *Finder) known(ctx context.Context, token string, words []string) ([]meta.Interest, bool) {
	ctx, cancel := context.WithTimeout(ctx, searchWait)
	defer cancel()
	if len(words) > meta.MaxInterests {
		words = words[:meta.MaxInterests]
	}
	found, answered := make([]meta.Interest, len(words)), make([]bool, len(words))
	sem := make(chan struct{}, atOnce)
	var wg sync.WaitGroup
	for i, w := range words {
		wg.Add(1)
		go func(i int, w string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			list, err := f.Meta.SearchInterests(ctx, token, w, 5)
			if err != nil {
				return
			}
			answered[i] = true
			for _, x := range list {
				if strings.EqualFold(x.PlainName(), strings.TrimSpace(w)) {
					found[i] = x
					return
				}
			}
		}(i, w)
	}
	wg.Wait()
	out, seen, asked := []meta.Interest{}, map[string]bool{}, false
	for i, x := range found {
		asked = asked || answered[i]
		if x.ID != "" && !seen[x.ID] {
			seen[x.ID] = true
			out = append(out, x)
		}
	}
	return out, asked
}

// keep stores the list on the version (jsonb ||, other keys kept).
func (f *Finder) keep(ctx context.Context, v *ent.CreativeVersion, list []meta.Interest) {
	b, err := json.Marshal(map[string]any{kept: list})
	if err != nil {
		return
	}
	value := entsql.ExprFunc(func(q *entsql.Builder) {
		q.WriteString("(COALESCE(" + creativeversion.FieldMetadata + ", '{}'::jsonb) || ")
		q.Arg(string(b))
		q.WriteString("::jsonb)")
	})
	if _, err := f.DB.CreativeVersion.Update().Where(creativeversion.IDEQ(v.ID), creativeversion.TenantIDEQ(v.TenantID)).
		Modify(func(u *entsql.UpdateBuilder) { u.Set(creativeversion.FieldMetadata, value) }).Save(ctx); err != nil {
		f.debug("interests not kept on the version", v, err)
	}
}

func (f *Finder) debug(msg string, v *ent.CreativeVersion, err error) {
	if f.Logger != nil {
		f.Logger.Info(msg, zap.String("version_id", v.ID.String()), zap.Error(err))
	}
}
