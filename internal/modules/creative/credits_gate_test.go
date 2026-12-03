package creative

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

func TestCheckCredits(t *testing.T) {
	ctx := context.Background()
	tid := uuid.New()
	bal := func(n int, known bool) CreditBalanceFunc {
		return func(context.Context, uuid.UUID) (int, bool) { return n, known }
	}
	cases := []struct {
		name string
		fn   CreditBalanceFunc
		want error
	}{
		{"off", nil, nil},
		{"empty", bal(0, true), ErrCreditsExhausted},
		{"some left", bal(3, true), nil},
		{"unlimited", bal(-1, true), nil},
		{"unknown fails open", bal(0, false), nil},
	}
	for _, c := range cases {
		s := (&Service{}).WithCreditBalance(c.fn)
		if err := s.checkCredits(ctx, tid); !errors.Is(err, c.want) {
			t.Fatalf("%s: got %v, want %v", c.name, err, c.want)
		}
	}
}

func TestAICreditBalance(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/internal/credits/balance" || r.Header.Get("X-API-Key") != "k" || r.URL.Query().Get("tenant_id") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"balance":0,"exhausted":true}`))
	}))
	defer srv.Close()
	n, known := AICreditBalance(srv.URL, "k")(context.Background(), uuid.New())
	if n != 0 || !known {
		t.Fatalf("balance = %d known=%v", n, known)
	}
	if n, known := AICreditBalance(srv.URL, "wrong")(context.Background(), uuid.New()); known || n != -1 {
		t.Fatalf("a refused read must be unknown: %d %v", n, known)
	}
	if AICreditBalance("", "k") != nil {
		t.Fatal("no ai URL turns the check off")
	}
}
