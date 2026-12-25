package consentreconfirm

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestLinksOpenTokensSentBeforeSignedlink builds a token the way token.go did before it moved to
// signedlink (contact id, expiry, a 16 byte mac over the domain and both) and checks it still
// opens, so links already in people's inboxes keep working.
func TestLinksOpenTokensSentBeforeSignedlink(t *testing.T) {
	key := []byte("secret")
	id := uuid.New()
	exp := time.Now().Add(time.Hour)

	body := append([]byte{}, id[:]...)
	body = binary.BigEndian.AppendUint32(body, uint32(exp.Unix()))
	h := hmac.New(sha256.New, key)
	h.Write([]byte("marketflow/consent-reconfirm/v1"))
	h.Write(body)
	old := base64.RawURLEncoding.EncodeToString(append(body, h.Sum(nil)[:16]...))

	l := NewLinks(key)
	got, err := l.Open(old)
	if err != nil || got != id {
		t.Fatalf("old token: %v, %v", got, err)
	}
	if l.Sign(id, exp) != old {
		t.Fatal("Sign no longer makes the same token")
	}
	if NewLinks(nil) != nil {
		t.Fatal("links without a key")
	}
	var none *Links
	if _, err := none.Open(old); err == nil {
		t.Fatal("nil links opened a token")
	}
}
