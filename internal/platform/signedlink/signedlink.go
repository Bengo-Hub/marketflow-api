// Package signedlink signs the tokens in MarketFlow's public links (a consent reconfirm page, a
// customer's Year in Review). A token is base64url(payload | expiry | mac): the payload is fixed
// length per use, the expiry is Unix seconds in four bytes, and the mac is the first 16 bytes of
// HMAC-SHA256 over a per-use domain string, the payload and the expiry. The domain keeps a token
// made for one page from opening another.
package signedlink

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"time"
)

const (
	macLen    = 16
	expiryLen = 4
)

// ErrLink is a token that is malformed, forged or expired. Callers answer all of them alike.
var ErrLink = errors.New("this link is not valid any more")

// Signer signs and opens tokens for one kind of link.
type Signer struct {
	key        []byte
	domain     string
	payloadLen int
	now        func() time.Time
}

// New builds a signer for payloads of payloadLen bytes; nil without a key (then nothing can be
// signed and every Open fails).
func New(key []byte, domain string, payloadLen int) *Signer {
	if len(key) == 0 {
		return nil
	}
	return &Signer{key: key, domain: domain, payloadLen: payloadLen, now: time.Now}
}

// WithClock replaces the clock (tests).
func (s *Signer) WithClock(now func() time.Time) *Signer {
	s.now = now
	return s
}

// Sign makes the token for a payload of the signer's length, valid until exp.
func (s *Signer) Sign(payload []byte, exp time.Time) string {
	buf := make([]byte, 0, s.payloadLen+expiryLen+macLen)
	buf = append(buf, payload[:s.payloadLen]...)
	buf = binary.BigEndian.AppendUint32(buf, uint32(exp.Unix()))
	buf = append(buf, s.mac(buf)...)
	return base64.RawURLEncoding.EncodeToString(buf)
}

// Open checks a token and returns its payload.
func (s *Signer) Open(token string) ([]byte, error) {
	if s == nil {
		return nil, ErrLink
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) != s.payloadLen+expiryLen+macLen {
		return nil, ErrLink
	}
	body, sum := raw[:len(raw)-macLen], raw[len(raw)-macLen:]
	if !hmac.Equal(sum, s.mac(body)) {
		return nil, ErrLink
	}
	if s.now().After(time.Unix(int64(binary.BigEndian.Uint32(body[s.payloadLen:])), 0)) {
		return nil, ErrLink
	}
	return body[:s.payloadLen], nil
}

func (s *Signer) mac(body []byte) []byte {
	h := hmac.New(sha256.New, s.key)
	h.Write([]byte(s.domain))
	h.Write(body)
	return h.Sum(nil)[:macLen]
}
