package consentreconfirm

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"time"

	"github.com/google/uuid"
)

// A confirm link carries the contact id and an expiry, signed with the service's HMAC key (the
// env encryption key, like the autopilot cancel links). The link is single use because the answer
// is recorded on the contact and a second answer is refused.

const (
	linkDomain   = "marketflow/consent-reconfirm/v1"
	linkMACLen   = 16
	linkTokenLen = 16 + 4 + linkMACLen
)

// ErrLink is a link that is malformed, forged or expired. Callers answer all of them alike.
var ErrLink = errors.New("this link is not valid any more")

// Links signs and opens confirm links.
type Links struct {
	key []byte
	now func() time.Time
}

// NewLinks builds the signer; nil without a key (then nothing can be sent).
func NewLinks(key []byte) *Links {
	if len(key) == 0 {
		return nil
	}
	return &Links{key: key, now: time.Now}
}

// Sign makes the token for a contact, valid until exp.
func (l *Links) Sign(contactID uuid.UUID, exp time.Time) string {
	buf := make([]byte, 0, linkTokenLen)
	buf = append(buf, contactID[:]...)
	buf = binary.BigEndian.AppendUint32(buf, uint32(exp.Unix()))
	buf = append(buf, l.mac(buf)...)
	return base64.RawURLEncoding.EncodeToString(buf)
}

// Open checks a token and returns its contact id.
func (l *Links) Open(token string) (uuid.UUID, error) {
	if l == nil {
		return uuid.Nil, ErrLink
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) != linkTokenLen {
		return uuid.Nil, ErrLink
	}
	body, sum := raw[:linkTokenLen-linkMACLen], raw[linkTokenLen-linkMACLen:]
	if !hmac.Equal(sum, l.mac(body)) {
		return uuid.Nil, ErrLink
	}
	if l.now().After(time.Unix(int64(binary.BigEndian.Uint32(body[16:20])), 0)) {
		return uuid.Nil, ErrLink
	}
	id, _ := uuid.FromBytes(body[:16])
	return id, nil
}

func (l *Links) mac(body []byte) []byte {
	h := hmac.New(sha256.New, l.key)
	h.Write([]byte(linkDomain))
	h.Write(body)
	return h.Sum(nil)[:linkMACLen]
}
