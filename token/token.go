// Package token signs and verifies short-lived visitor session tokens (HMAC-SHA256).
package token

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Claims are bound to one session, one site and one browser origin.
type Claims struct {
	SID    string `json:"sid"`
	Site   string `json:"site"`
	Origin string `json:"origin"`
	Exp    int64  `json:"exp"` // unix seconds
}

var (
	ErrMalformed    = errors.New("token malformed")
	ErrBadSignature = errors.New("token bad_signature")
	ErrExpired      = errors.New("token expired")
)

var b64 = base64.RawURLEncoding

func mac(body, secret string) []byte {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(body))
	return m.Sum(nil)
}

func Sign(c Claims, secret string) string {
	j, _ := json.Marshal(c)
	body := b64.EncodeToString(j)
	return body + "." + b64.EncodeToString(mac(body, secret))
}

func Verify(tok, secret string, now time.Time) (Claims, error) {
	var c Claims
	body, sig, ok := strings.Cut(tok, ".")
	if !ok || strings.Contains(sig, ".") {
		return c, ErrMalformed
	}
	given, err := b64.DecodeString(sig)
	if err != nil || !hmac.Equal(given, mac(body, secret)) {
		return c, ErrBadSignature
	}
	raw, err := b64.DecodeString(body)
	if err != nil || json.Unmarshal(raw, &c) != nil {
		return c, ErrMalformed
	}
	if c.Exp <= now.Unix() {
		return c, ErrExpired
	}
	return c, nil
}
