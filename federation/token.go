package federation

// Portal handoff tokens: a compact JWS (RS256) signed with the origin realm's actor key,
// so the destination realm verifies it with the public key it already knows for that peer.

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

type HandoffClaims struct {
	Iss    string   `json:"iss"`
	Aud    string   `json:"aud"`
	Sub    string   `json:"sub,omitempty"`
	JTI    string   `json:"jti"`
	Iat    int64    `json:"iat"`
	Exp    int64    `json:"exp"`
	Origin PlaceRef `json:"origin"`
	Target string   `json:"target"`
	Travel string   `json:"travel,omitempty"`
	// Nick is the visitor's pseudonym, so the trip reads as one person on both realms.
	Nick string `json:"nick,omitempty"`
	// Profile: the signed-in visitor's fediverse profile, only when they chose to travel as
	// themselves. The destination realm trusts it because it trusts its peer.
	Profile map[string]any `json:"profile,omitempty"`
}

type tokenHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
	Kid string `json:"kid"`
}

var b64u = base64.RawURLEncoding

func SignHandoff(c HandoffClaims, key *rsa.PrivateKey, kid string) (string, error) {
	h, _ := json.Marshal(tokenHeader{"RS256", "JWT", kid})
	p, _ := json.Marshal(c)
	input := b64u.EncodeToString(h) + "." + b64u.EncodeToString(p)
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(nil, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return input + "." + b64u.EncodeToString(sig), nil
}

type decodedToken struct {
	header tokenHeader
	claims HandoffClaims
	input  string
	sig    []byte
}

func decodeHandoff(t string) (*decodedToken, error) {
	parts := strings.Split(t, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed token")
	}
	d := &decodedToken{input: parts[0] + "." + parts[1]}
	hb, err1 := b64u.DecodeString(parts[0])
	pb, err2 := b64u.DecodeString(parts[1])
	sig, err3 := b64u.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return nil, errors.New("malformed token")
	}
	if json.Unmarshal(hb, &d.header) != nil || json.Unmarshal(pb, &d.claims) != nil {
		return nil, errors.New("malformed token")
	}
	d.sig = sig
	return d, nil
}

func (d *decodedToken) verify(pub *rsa.PublicKey) bool {
	if d.header.Alg != "RS256" {
		return false
	}
	sum := sha256.Sum256([]byte(d.input))
	return rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], d.sig) == nil
}
