package identity

// Sign-in by direct message, for servers without Mastodon-style OAuth (Lemmy, Misskey,
// Hubzilla, ...) and for anyone who prefers it. The realm shows a short code; the person sends
// it from their account to the realm's handle, e.g. "@realm@realm.example 4F7-K2Q".
// The message arrives as an HTTP-signed Create in the realm's inbox, which proves the account;
// the code proves the browser. The page polls POST /auth/code until it gets a sign-in ticket.

import (
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"fediweb/realm/session"
)

const (
	codeTTL             = 10 * time.Minute
	codeAlphabet        = "ACDEFHJKMNPRTUVWXY34679" // no 0/O, 1/I/L, 2/Z, 5/S, 8/B
	directPerHostPerMin = 60
)

type codeSignIn struct {
	actor, user, domain       string
	sessionID, siteID, origin string
	exp                       time.Time
	ticket                    string // set once the direct message arrived
}

var codeRe = regexp.MustCompile(`(?i)\b([` + codeAlphabet + `]{3})-?([` + codeAlphabet + `]{3})\b`)
var tagRe = regexp.MustCompile(`<[^>]*>`)

func newCode() string {
	b := make([]byte, 6)
	r := random(12)
	for i := range b {
		b[i] = codeAlphabet[int(r[i])%len(codeAlphabet)]
	}
	return string(b)
}

func (id *Identity) startCode(w http.ResponseWriter, s session.Session, actor, user, domain string) {
	if id.realm.Handle == "" {
		writeJSON(w, 422, map[string]any{"method": "unsupported", "error": "this realm can't receive messages (no federation)"})
		return
	}
	code := newCode()
	id.mu.Lock()
	id.sweepLocked()
	n := 0
	for _, c := range id.codes {
		if c.sessionID == s.ID {
			n++
		}
	}
	if n >= 3 || len(id.codes) > 10_000 {
		id.mu.Unlock()
		fail(w, 429, "too many sign-in codes, wait a few minutes")
		return
	}
	id.codes[code] = &codeSignIn{actor: actor, user: user, domain: domain,
		sessionID: s.ID, siteID: s.SiteID, origin: s.Origin, exp: time.Now().Add(codeTTL)}
	id.mu.Unlock()
	shown := code[:3] + "-" + code[3:]
	to := "@" + id.realm.Handle
	writeJSON(w, 200, map[string]any{"method": "code", "code": shown, "to": to, "actor": actor,
		"message": to + " " + shown, "expiresIn": int(codeTTL / time.Second)})
}

// POST /auth/code {code}: "waiting", or a ticket for POST /auth/redeem once the message arrived.
func (id *Identity) pollCode(w http.ResponseWriter, req *http.Request) {
	s, err := id.realm.SessionFromRequest(req)
	if err != nil {
		fail(w, 401, err.Error())
		return
	}
	var body struct{ Code string }
	if err := json.NewDecoder(io.LimitReader(req.Body, 1024)).Decode(&body); err != nil {
		fail(w, 400, "body must be {code}")
		return
	}
	key := strings.ToUpper(strings.ReplaceAll(body.Code, "-", ""))
	id.mu.Lock()
	c := id.codes[key]
	var t string
	if c != nil && c.sessionID == s.ID && c.ticket != "" {
		t = c.ticket
		delete(id.codes, key)
	}
	id.mu.Unlock()
	switch {
	case c == nil || c.sessionID != s.ID || time.Now().After(c.exp):
		fail(w, 410, "this code has expired, ask for a new one")
	case t == "":
		writeJSON(w, 200, map[string]any{"status": "waiting"})
	default:
		writeJSON(w, 200, map[string]any{"status": "ok", "token": t})
	}
}

// onDirect: a Create sent to the realm's inbox by a non-peer. sender is the signer's actor.
func (id *Identity) onDirect(sender, activity map[string]any) bool {
	actor, _ := sender["id"].(string)
	if actor == "" {
		return false
	}
	if u, err := url.Parse(actor); err != nil || !id.allowHost(u.Host) {
		return false
	}
	obj, _ := activity["object"].(map[string]any)
	if obj == nil {
		return false
	}
	if by := idOf(obj["attributedTo"]); by != "" && by != actor {
		return false
	}
	text := html.UnescapeString(tagRe.ReplaceAllString(str(obj, "content")+" "+str(obj, "source"), " "))
	for _, m := range codeRe.FindAllStringSubmatch(text, 5) {
		key := strings.ToUpper(m[1] + m[2])
		id.mu.Lock()
		c := id.codes[key]
		ok := c != nil && c.ticket == "" && c.actor == actor && time.Now().Before(c.exp)
		if ok {
			t := random(24)
			c.ticket = t
			id.tickets[t] = &ticket{profile: profileFromActor(sender, c.user+"@"+c.domain), siteID: c.siteID,
				origin: c.origin, exp: c.exp}
		}
		id.mu.Unlock()
		if ok {
			id.o.Logger.Info("signed in", "handle", c.user+"@"+c.domain, "method", "code")
			return true
		}
	}
	return false
}

func profileFromActor(a map[string]any, handle string) session.Profile {
	name := strings.TrimSpace(html.UnescapeString(tagRe.ReplaceAllString(str(a, "name"), "")))
	if name == "" {
		name = str(a, "preferredUsername")
	}
	return session.Profile{
		Actor: str(a, "id"), Handle: handle, Name: truncate(name, 80),
		Avatar: httpURL(linkHref(a["icon"])), URL: httpURL(linkHref(a["url"])),
		Method: "code", VerifiedAt: time.Now().UTC().Truncate(time.Second),
	}
}

// linkHref: a URL from an AS2 link-ish value ("…", {url|href}, or a list of those).
func linkHref(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case map[string]any:
		if s := linkHref(t["url"]); s != "" {
			return s
		}
		return str(t, "href")
	case []any:
		for _, x := range t {
			if s := linkHref(x); s != "" {
				return s
			}
		}
	}
	return ""
}

func idOf(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case map[string]any:
		return str(t, "id")
	case []any:
		if len(t) > 0 {
			return idOf(t[0])
		}
	}
	return ""
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func (id *Identity) allowHost(host string) bool {
	id.mu.Lock()
	defer id.mu.Unlock()
	now := time.Now()
	w := id.hostWin[host]
	if w == nil || now.Sub(w.start) > time.Minute {
		if len(id.hostWin) > 50_000 {
			id.hostWin = map[string]*window{}
		}
		id.hostWin[host] = &window{start: now, n: 1}
		return true
	}
	w.n++
	return w.n <= directPerHostPerMin
}
