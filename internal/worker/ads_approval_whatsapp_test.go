package worker

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/modules/adsetup"
)

func TestWhatsAppAdApprovalCodeIsSingleUseAndBoundToTheBusiness(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	ctx := context.Background()
	mine, other := uuid.New(), uuid.New()
	change := uuid.New()
	var got []string
	h := &WhatsAppAssistantHandler{rdb: rdb, logger: zap.NewNop()}
	h.WithAdApprovals(func(_ context.Context, tid, cid uuid.UUID, who string) (adsetup.Change, error) {
		got = append(got, tid.String()+" "+cid.String()+" "+who)
		return adsetup.Change{Title: "Raise a budget", Status: adsetup.ChangeApplied}, nil
	})
	tenants := []assistantTenant{{ID: mine, Name: "Mine"}}

	code, err := newAdCode(ctx, rdb, mine, change.String())
	if err != nil || len(code) != 6 || code[0] != 'G' {
		t.Fatalf("%v %q", err, code)
	}
	if ttl := mr.TTL(adCodeKey(code)); ttl != adCodeTTL {
		t.Fatalf("ttl %v", ttl)
	}
	// Plain chat and marketflow-ai's own codes go on to the assistant.
	for _, text := range []string{"hello", "YES 4821", "YES GZZZZZ"} {
		if handled, _ := h.adApprovalReply(ctx, waInbound{Text: text}, "+254700000000", tenants); handled {
			t.Fatalf("%q was taken", text)
		}
	}
	// A business the person cannot approve for: refused, the code kept for its owner.
	otherCode, _ := newAdCode(ctx, rdb, other, uuid.NewString())
	if handled, _ := h.adApprovalReply(ctx, waInbound{Text: "yes " + otherCode}, "+254700000000", tenants); !handled || len(got) != 0 || !mr.Exists(adCodeKey(otherCode)) {
		t.Fatal("approved for another business")
	}
	if handled, err := h.adApprovalReply(ctx, waInbound{Text: " Yes " + code + "."}, "+254700000000", tenants); !handled || err != nil {
		t.Fatalf("%v %v", handled, err)
	}
	if len(got) != 1 || got[0] != mine.String()+" "+change.String()+" WhatsApp +254700000000" {
		t.Fatalf("%v", got)
	}
	if handled, _ := h.adApprovalReply(ctx, waInbound{Text: "YES " + code}, "+254700000000", tenants); handled || len(got) != 1 {
		t.Fatal("a code was used twice")
	}
}
