package federation

// HTTP Signatures (draft-cavage-http-signatures-12), the flavour Mastodon and most
// ActivityPub servers speak: rsa-sha256 over "(request-target) host date digest".

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

const maxClockSkew = 5 * time.Minute

type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return e.msg }

// ErrStatus is an error carrying the HTTP status a handler should answer with, e.g. from
// a Sessions implementation that refuses a request.
func ErrStatus(status int, format string, a ...any) error { return errStatus(status, format, a...) }

func errStatus(status int, format string, a ...any) error {
	return &httpError{status, fmt.Sprintf(format, a...)}
}

func digestHeader(body []byte) string {
	h := sha256.Sum256(body)
	return "SHA-256=" + base64.StdEncoding.EncodeToString(h[:])
}

func signingString(names []string, method, target string, get func(string) string) string {
	lines := make([]string, len(names))
	for i, n := range names {
		if n == "(request-target)" {
			lines[i] = fmt.Sprintf("(request-target): %s %s", strings.ToLower(method), target)
		} else {
			lines[i] = fmt.Sprintf("%s: %s", n, get(n))
		}
	}
	return strings.Join(lines, "\n")
}

// SignRequest adds Date, Digest (when body != nil) and Signature headers to req.
func SignRequest(req *http.Request, body []byte, keyID string, key *rsa.PrivateKey) error {
	req.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
	names := []string{"(request-target)", "host", "date"}
	if body != nil {
		req.Header.Set("Digest", digestHeader(body))
		names = append(names, "digest")
	}
	host := req.URL.Host
	req.Host = host
	get := func(n string) string {
		if n == "host" {
			return host
		}
		return req.Header.Get(n)
	}
	str := signingString(names, req.Method, req.URL.RequestURI(), get)
	sum := sha256.Sum256([]byte(str))
	sig, err := rsa.SignPKCS1v15(nil, key, crypto.SHA256, sum[:])
	if err != nil {
		return err
	}
	req.Header.Set("Signature", fmt.Sprintf(`keyId="%s",algorithm="rsa-sha256",headers="%s",signature="%s"`,
		keyID, strings.Join(names, " "), base64.StdEncoding.EncodeToString(sig)))
	return nil
}

var sigParam = regexp.MustCompile(`(\w+)="([^"]*)"`)

func parseSignatureHeader(h string) map[string]string {
	out := map[string]string{}
	for _, m := range sigParam.FindAllStringSubmatch(h, -1) {
		out[m[1]] = m[2]
	}
	return out
}

// KeyFetcher resolves a keyId to the public key and the actor id that owns it.
type KeyFetcher func(keyID string, fresh bool) (*rsa.PublicKey, string, error)

// VerifyRequest checks the HTTP signature on r (whose body was already read into body)
// and returns the actor id of the signer.
func VerifyRequest(r *http.Request, body []byte, fetch KeyFetcher) (string, error) {
	header := r.Header.Get("Signature")
	if header == "" {
		return "", errStatus(401, "missing Signature header")
	}
	p := parseSignatureHeader(header)
	names := strings.Fields(p["headers"])
	if len(names) == 0 {
		names = []string{"date"}
	}
	has := func(n string) bool {
		return slices.Contains(names, n)
	}
	if len(body) > 0 && !has("digest") {
		return "", errStatus(401, "digest not signed")
	}
	if has("digest") && r.Header.Get("Digest") != digestHeader(body) {
		return "", errStatus(401, "digest mismatch")
	}
	if has("date") {
		t, err := http.ParseTime(r.Header.Get("Date"))
		if err != nil || math.Abs(float64(time.Since(t))) > float64(maxClockSkew) {
			return "", errStatus(401, "date out of range")
		}
	}
	get := func(n string) string {
		if n == "host" {
			return r.Host
		}
		return r.Header.Get(n)
	}
	sum := sha256.Sum256([]byte(signingString(names, r.Method, r.URL.RequestURI(), get)))
	sig, err := base64.StdEncoding.DecodeString(p["signature"])
	if err != nil {
		return "", errStatus(401, "bad signature encoding")
	}
	for _, fresh := range []bool{false, true} { // refetch once in case the sender rotated keys
		pub, owner, err := fetch(p["keyId"], fresh)
		if err != nil {
			return "", errStatus(401, "cannot fetch key: %v", err)
		}
		if rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig) == nil {
			return owner, nil
		}
	}
	return "", errStatus(401, "bad signature")
}

// ParsePublicKeyPEM accepts PKIX ("PUBLIC KEY") and PKCS#1 ("RSA PUBLIC KEY") RSA keys.
func ParsePublicKeyPEM(s string) (*rsa.PublicKey, error) {
	block, _ := pem.Decode([]byte(s))
	if block == nil {
		return nil, errors.New("no PEM block")
	}
	if k, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		if rk, ok := k.(*rsa.PublicKey); ok {
			return rk, nil
		}
		return nil, errors.New("not an RSA key")
	}
	return x509.ParsePKCS1PublicKey(block.Bytes)
}
