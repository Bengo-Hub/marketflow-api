package signedlink

import (
	"testing"
	"time"
)

func TestSignOpen(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s := New([]byte("key"), "test/v1", 3).WithClock(func() time.Time { return now })
	tok := s.Sign([]byte{1, 2, 3}, now.Add(time.Hour))

	got, err := s.Open(tok)
	if err != nil || len(got) != 3 || got[0] != 1 || got[2] != 3 {
		t.Fatalf("open = %v, %v", got, err)
	}
	if _, err := New([]byte("key"), "other/v1", 3).Open(tok); err == nil {
		t.Fatal("a token opened under another domain")
	}
	if _, err := New([]byte("other"), "test/v1", 3).Open(tok); err == nil {
		t.Fatal("a token opened under another key")
	}
	late := New([]byte("key"), "test/v1", 3).WithClock(func() time.Time { return now.Add(2 * time.Hour) })
	if _, err := late.Open(tok); err == nil {
		t.Fatal("an expired token opened")
	}
	if _, err := s.Open(tok[:len(tok)-2]); err == nil {
		t.Fatal("a cut token opened")
	}
	var none *Signer
	if _, err := none.Open(tok); err == nil {
		t.Fatal("a nil signer opened a token")
	}
	if New(nil, "test/v1", 3) != nil {
		t.Fatal("a signer without a key")
	}
}
