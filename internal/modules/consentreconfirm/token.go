package consentreconfirm

import (
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/platform/signedlink"
)

// A confirm link carries the contact id and an expiry, signed with the service's HMAC key (the
// env encryption key, like the autopilot cancel links). The link is single use because the answer
// is recorded on the contact and a second answer is refused. The token format is signedlink's,
// so links already sent keep opening.

const linkDomain = "marketflow/consent-reconfirm/v1"

// ErrLink is a link that is malformed, forged or expired. Callers answer all of them alike.
var ErrLink = signedlink.ErrLink

// Links signs and opens confirm links.
type Links struct {
	s *signedlink.Signer
}

// NewLinks builds the signer; nil without a key (then nothing can be sent).
func NewLinks(key []byte) *Links {
	s := signedlink.New(key, linkDomain, len(uuid.UUID{}))
	if s == nil {
		return nil
	}
	return &Links{s: s}
}

// Sign makes the token for a contact, valid until exp.
func (l *Links) Sign(contactID uuid.UUID, exp time.Time) string {
	return l.s.Sign(contactID[:], exp)
}

// Open checks a token and returns its contact id.
func (l *Links) Open(token string) (uuid.UUID, error) {
	if l == nil {
		return uuid.Nil, ErrLink
	}
	raw, err := l.s.Open(token)
	if err != nil {
		return uuid.Nil, ErrLink
	}
	id, _ := uuid.FromBytes(raw)
	return id, nil
}
