package learning

import (
	"context"
	"encoding/json"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
)

// What the business's own posts got on each platform. The worker's post results job reads the
// figures and keeps them on the publish job (metadata.results), so no new schema and no extra
// table: the calendar entry stays when its video is deleted, and its figures and its play with it.

const (
	// PostResultsKey is the publish job metadata key of a post's own figures.
	PostResultsKey = "results"
	// PostResultsNextKey is when the figures are due to be read again (RFC 3339, UTC).
	PostResultsNextKey = "results_next"
)

// PostFigures are what the platform says a published post got so far. A figure the platform does
// not give stays 0.
type PostFigures struct {
	Views    int64     `json:"views,omitempty"`
	Likes    int64     `json:"likes"`
	Comments int64     `json:"comments"`
	Shares   int64     `json:"shares,omitempty"`
	At       time.Time `json:"at,omitzero"`
	// Play is the play its video or poster follows, MadeAt when that was made.
	Play   string    `json:"play,omitempty"`
	MadeAt time.Time `json:"made_at,omitzero"`
	// Tries counts the reads that failed since the last good one.
	Tries int `json:"tries,omitempty"`
}

// Actions is everything people did with the post.
func (f PostFigures) Actions() int64 { return f.Likes + f.Comments + f.Shares }

// FiguresOf reads a publish job's figures, the zero value when there are none.
func FiguresOf(meta map[string]any) PostFigures {
	var f PostFigures
	raw, ok := meta[PostResultsKey]
	if !ok {
		return f
	}
	b, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(b, &f) != nil {
		return PostFigures{}
	}
	return f
}

// SavePostFigures stores a post's figures and when they are due again with one atomic jsonb merge,
// so the publisher's own keys stay.
func SavePostFigures(ctx context.Context, db *ent.Client, jobID uuid.UUID, f PostFigures, next time.Time) error {
	patch, err := json.Marshal(map[string]any{PostResultsKey: f, PostResultsNextKey: next.UTC().Format(time.RFC3339)})
	if err != nil {
		return err
	}
	// A JSON null is not SQL NULL: merged as it is, it would turn the metadata into a list.
	col := publishjob.FieldMetadata
	value := entsql.ExprFunc(func(b *entsql.Builder) {
		b.WriteString("((CASE WHEN jsonb_typeof(" + col + ") = 'object' THEN " + col + " ELSE '{}'::jsonb END) || ")
		b.Arg(string(patch))
		b.WriteString("::jsonb)")
	})
	return db.PublishJob.Update().Where(publishjob.IDEQ(jobID)).
		Modify(func(u *entsql.UpdateBuilder) { u.Set(publishjob.FieldMetadata, value) }).Exec(ctx)
}

// PostResult is one published post with its figures.
type PostResult struct {
	Platform string
	PostFigures
}

// PostResults reads the figures of the business's posts published from since up to before.
func PostResults(ctx context.Context, db *ent.Client, tenantID uuid.UUID, since, before time.Time) ([]PostResult, error) {
	jobs, err := db.PublishJob.Query().
		Where(publishjob.TenantIDEQ(tenantID), publishjob.StatusEQ("published"),
			publishjob.PublishedAtGTE(since), publishjob.PublishedAtLT(before),
			func(s *entsql.Selector) {
				s.Where(sqljson.HasKey(publishjob.FieldMetadata, sqljson.Path(PostResultsKey)))
			}).
		Limit(maxMetricRows).All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]PostResult, 0, len(jobs))
	for _, j := range jobs {
		if f := FiguresOf(j.Metadata); !f.At.IsZero() {
			out = append(out, PostResult{Platform: j.Platform, PostFigures: f})
		}
	}
	return out, nil
}
