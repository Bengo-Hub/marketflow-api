package leads

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

type fakeLimit struct{ block, over bool }

func (f fakeLimit) NewLead(context.Context, uuid.UUID, bool) (bool, bool, int) { return f.block, f.over, 50 }
func (f fakeLimit) Kept(uuid.UUID, int)                                         {}

// A refused lead is a *LimitError (402 body); a kept one is flagged over_plan_limit; no limit or
// room changes nothing.
func TestCheckLimit(t *testing.T) {
	ctx := context.Background()
	s := &Service{}
	in := CreateInput{TenantID: uuid.New()}
	if kept, err := s.checkLimit(ctx, &in); kept != -1 || err != nil || in.Metadata != nil {
		t.Fatalf("no limit: %d %v %v", kept, err, in.Metadata)
	}
	s.WithLeadLimit(fakeLimit{block: true, over: true})
	var le *LimitError
	if _, err := s.checkLimit(ctx, &in); !errors.As(err, &le) || le.Limit != 50 || le.Body()["code"] != "usage_limit_exceeded" {
		t.Fatalf("blocked: %v", err)
	}
	s.WithLeadLimit(fakeLimit{over: true})
	in.Metadata = map[string]any{"utm": "x"}
	if kept, err := s.checkLimit(ctx, &in); kept != 50 || err != nil || in.Metadata[MetaOverLimit] != "max_leads" || in.Metadata["utm"] != "x" {
		t.Fatalf("kept: %d %v %v", kept, err, in.Metadata)
	}
	s.WithLeadLimit(fakeLimit{})
	in = CreateInput{TenantID: uuid.New()}
	if kept, err := s.checkLimit(ctx, &in); kept != -1 || err != nil || in.Metadata != nil {
		t.Fatalf("room: %d %v", kept, err)
	}
}
