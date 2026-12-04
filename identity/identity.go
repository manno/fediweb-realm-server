// Package identity signs visitors in with their fediverse account (docs/visitor-identity.md).
//
// Servers with the Mastodon OAuth API (Mastodon, GoToSocial, Akkoma/Pleroma, Pixelfed,
// Friendica) sign in by OAuth; others by a code sent as a direct message. The realm runs the whole flow because sites are static pages:
//
//	POST /auth/start {handle, returnTo}  (bearer session)  -> {method: "oauth", url}
//	GET  /auth/callback?code&state                          -> 303 returnTo#signin=<ticket>
//	POST /auth/redeem {token}                               -> signed-in session + {resume}
//	POST /sessions {siteId, resume}                         -> signed-in session again (30 days)
//	POST /auth/signout                  (bearer session)    -> session is anonymous again
//
// The OAuth access token is used once (verify_credentials), then revoked and forgotten: the
// realm never posts as anyone. Everything is in memory; resume tokens are self-contained
// (HMAC-signed profile), so a restart doesn't sign people out.
package identity

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"fediweb/realm/server"
	"fediweb/realm/session"
)

const (
	pendingTTL        = 10 * time.Minute
	ticketTTL         = 2 * time.Minute
	resumeTTL         = 30 * 24 * time.Hour
	maxBody           = 1 << 20
	startsPerIPPerMin = 10
)

type Options struct {
	// Secret signs resume tokens (use the realm's token secret).
	Secret string
	// Scheme for WebFinger and instance URLs: "https" (default); tests use "http".
	Scheme string
	// AllowPrivate lets the realm talk to loopback/private addresses. Tests only.
	AllowPrivate bool
	// AppName is the OAuth client name people see on their server's consent page.
	AppName string
	// Logger for sign-in events; nil: the realm's logger.
	Logger *slog.Logger
}

type Identity struct {
	realm  *server.Realm
	o      Options
	client *http.Client

	mu      sync.Mutex
	apps    map[string]app // instance base URL -> registered OAuth client
	pending map[string]*pending
	codes   map[string]*codeSignIn // "4F7K2Q" (no dash) -> sign-in waiting for a direct message
	hostWin map[string]*window
	tickets map[string]*ticket
	ipWin   map[string]*window
}

type app struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	scope        string
}

type pending struct {
	sessionID, siteID, origin, returnTo string
	base, actor, user, domain           string
	verifier, scope                     string
	exp                                 time.Time
}

type ticket struct {
	profile        session.Profile
	siteID, origin string
	exp            time.Time
}

type window struct {
	start time.Time
	n     int
}

// Attach mounts the /auth endpoints on the realm and lets POST /sessions take {resume}.
func Attach(r *server.Realm, o Options) *Identity {
	if o.Scheme == "" {
		o.Scheme = "https"
	}
	if o.AppName == "" {
		o.AppName = "fediweb realm " + r.Config.Name
	}
	if o.Logger == nil {
		o.Logger = r.Log
	}
	o.Logger = o.Logger.With("component", "identity")
	if o.Secret == "" {
		o.Secret = r.Config.TokenSecret
	}
	id := &Identity{realm: r, o: o, apps: map[string]app{}, pending: map[string]*pending{},
		tickets: map[string]*ticket{}, ipWin: map[string]*window{}, codes: map[string]*codeSignIn{},
		hostWin: map[string]*window{}}
	id.client = guardedClient(o.AllowPrivate)
	m := r.Mux
	m.HandleFunc("POST /auth/start", id.start)
	m.HandleFunc("GET /auth/callback", id.callback)
	m.HandleFunc("POST /auth/redeem", id.redeem)
	m.HandleFunc("POST /auth/signout", id.signout)
	m.HandleFunc("POST /auth/code", id.pollCode)
	r.Resume = id.resume
	r.SignResume = id.signResume
	r.OnDirectMessage = id.onDirect
	return id
}

// ---- POST /auth/start ----------------------------------------------------------------

var handleRe = regexp.MustCompile(`^@?([A-Za-z0-9_.\-]{1,64})@([A-Za-z0-9.\-]{1,253}(?::[0-9]{1,5})?)$`)

func (id *Identity) start(w http.ResponseWriter, req *http.Request) {
	s, err := id.realm.SessionFromRequest(req)
	if err != nil {
		fail(w, 401, err.Error())
		return
	}
	if !id.allow(server.ClientIP(req)) {
		fail(w, 429, "too many sign-in attempts, try again in a minute")
		return
	}
	var body struct{ Handle, ReturnTo, Method string }
	if err := json.NewDecoder(io.LimitReader(req.Body, 4096)).Decode(&body); err != nil {
		fail(w, 400, "body must be {handle, returnTo, method?}")
		return
	}
	m := handleRe.FindStringSubmatch(strings.TrimSpace(body.Handle))
	if m == nil {
		fail(w, 400, "handle must look like alice@mastodon.social")
		return
	}
	user, domain := m[1], strings.ToLower(m[2])
	returnTo, err := id.returnURL(body.ReturnTo, s)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), 15*time.Second)
	defer cancel()

	actor, err := id.webfinger(ctx, user, domain)
	if err != nil {
		fail(w, 404, fmt.Sprintf("can't find %s@%s: %v", user, domain, err))
		return
	}
	au, _ := url.Parse(actor)
	base := au.Scheme + "://" + au.Host
	if body.Method == "code" {
		id.startCode(w, s, actor, user, domain)
		return
	}
	a, err := id.app(ctx, base)
	if err != nil {
		// Lemmy, Misskey, Hubzilla, ...: no Mastodon-style OAuth, so prove it with a direct message.
		id.o.Logger.Info("sign-in: no Mastodon-style OAuth, offering a code", "server", base, "err", err)
		id.startCode(w, s, actor, user, domain)
		return
	}
	verifier := random(32)
	sum := sha256.Sum256([]byte(verifier))
	state := random(24)
	p := &pending{sessionID: s.ID, siteID: s.SiteID, origin: s.Origin, returnTo: returnTo,
		base: base, actor: actor, user: user, domain: domain, verifier: verifier, scope: a.scope,
		exp: time.Now().Add(pendingTTL)}
	id.mu.Lock()
	id.sweepLocked()
	if len(id.pending) > 10_000 {
		id.mu.Unlock()
		fail(w, 503, "too many sign-ins in progress")
		return
	}
	id.pending[state] = p
	id.mu.Unlock()

	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {a.ClientID},
		"redirect_uri":          {id.redirectURI()},
		"scope":                 {a.scope},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	writeJSON(w, 200, map[string]any{"method": "oauth", "url": base + "/oauth/authorize?" + q.Encode(),
		"instance": au.Host, "actor": actor})
}

// returnURL: where to send the browser after sign-in. Must be on the session's origin.
func (id *Identity) returnURL(raw string, s session.Session) (string, error) {
	if raw == "" {
		if site, ok := id.realm.Site(s.SiteID); ok && site.URL != "" && strings.HasPrefix(site.URL, s.Origin) {
			return site.URL, nil
		}
		return s.Origin + "/", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme+"://"+u.Host != s.Origin || u.User != nil {
		return "", errors.New("returnTo must be a page on this site")
	}
	u.Fragment = ""
	return u.String(), nil
}

func (id *Identity) redirectURI() string { return id.realm.Config.BaseURL + "/auth/callback" }

// ---- GET /auth/callback ---------------------------------------------------------------

func (id *Identity) callback(w http.ResponseWriter, req *http.Request) {
	q := req.URL.Query()
	id.mu.Lock()
	p := id.pending[q.Get("state")]
	delete(id.pending, q.Get("state"))
	id.mu.Unlock()
	if p == nil || time.Now().After(p.exp) {
		http.Error(w, "This sign-in link has expired. Go back to the site and try again.", 400)
		return
	}
	back := func(key, val string) {
		http.Redirect(w, req, p.returnTo+"#"+key+"="+url.QueryEscape(val), http.StatusSeeOther)
	}
	if q.Get("error") != "" || q.Get("code") == "" {
		back("signin-error", "Sign-in was cancelled.")
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), 15*time.Second)
	defer cancel()
	prof, err := id.finish(ctx, p, q.Get("code"))
	if err != nil {
		id.o.Logger.Info("sign-in failed", "handle", p.user+"@"+p.domain, "err", err)
		back("signin-error", "Sign-in failed: "+err.Error())
		return
	}
	t := random(24)
	id.mu.Lock()
	id.tickets[t] = &ticket{profile: *prof, siteID: p.siteID, origin: p.origin, exp: time.Now().Add(ticketTTL)}
	id.mu.Unlock()
	id.o.Logger.Info("signed in", "handle", prof.Handle, "method", prof.Method)
	back("signin", t)
}

func (id *Identity) finish(ctx context.Context, p *pending, code string) (*session.Profile, error) {
	id.mu.Lock()
	a, ok := id.apps[p.base]
	id.mu.Unlock()
	if !ok {
		return nil, errors.New("app registration lost, try again")
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	err := id.postForm(ctx, p.base+"/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "client_id": {a.ClientID},
		"client_secret": {a.ClientSecret}, "redirect_uri": {id.redirectURI()},
		"code_verifier": {p.verifier}, "scope": {p.scope},
	}, &tok)
	if err != nil || tok.AccessToken == "" {
		return nil, fmt.Errorf("token exchange: %v", err)
	}
	defer func() { // we only needed the token once
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = id.postForm(ctx, p.base+"/oauth/revoke", url.Values{"token": {tok.AccessToken},
				"client_id": {a.ClientID}, "client_secret": {a.ClientSecret}}, nil)
		}()
	}()
	var acct struct {
		Username     string `json:"username"`
		Acct         string `json:"acct"`
		DisplayName  string `json:"display_name"`
		Avatar       string `json:"avatar"`
		AvatarStatic string `json:"avatar_static"`
		URL          string `json:"url"`
		URI          string `json:"uri"`
	}
	r, _ := http.NewRequestWithContext(ctx, "GET", p.base+"/api/v1/accounts/verify_credentials", nil)
	r.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	if err := id.doJSON(r, &acct); err != nil {
		return nil, fmt.Errorf("verify_credentials: %v", err)
	}
	// The account behind the token must be the one the handle resolved to. Newer servers
	// give its actor URL (uri); otherwise the local username on that same server must match.
	switch {
	case acct.URI != "" && acct.URI != p.actor:
		return nil, fmt.Errorf("signed in as a different account (%s)", acct.URI)
	case acct.URI == "" && !strings.EqualFold(acct.Username, p.user):
		return nil, fmt.Errorf("signed in as a different account (%s)", acct.Username)
	}
	name := strings.TrimSpace(acct.DisplayName)
	if name == "" {
		name = acct.Username
	}
	return &session.Profile{
		Actor: p.actor, Handle: p.user + "@" + p.domain, Name: truncate(name, 80),
		Avatar: httpURL(firstNonEmpty(acct.AvatarStatic, acct.Avatar)), URL: httpURL(acct.URL),
		Method: "oauth", VerifiedAt: time.Now().UTC().Truncate(time.Second),
	}, nil
}

// ---- POST /auth/redeem, /auth/signout ---------------------------------------------------

func (id *Identity) redeem(w http.ResponseWriter, req *http.Request) {
	var body struct{ Token string }
	if err := json.NewDecoder(io.LimitReader(req.Body, 4096)).Decode(&body); err != nil || body.Token == "" {
		fail(w, 400, "body must be {token}")
		return
	}
	id.mu.Lock()
	t := id.tickets[body.Token]
	delete(id.tickets, body.Token)
	id.mu.Unlock()
	if t == nil || time.Now().After(t.exp) {
		fail(w, 401, "sign-in token expired or already used")
		return
	}
	if req.Header.Get("Origin") != t.origin {
		fail(w, 403, "sign-in token belongs to another site")
		return
	}
	prof := t.profile
	is, err := id.realm.IssueSession(server.IssueInput{SiteID: t.siteID, Origin: t.origin, Profile: &prof})
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	out := id.realm.SessionJSON(is)
	out["resume"] = id.signResume(prof, t.origin)
	writeJSON(w, 201, out)
}

func (id *Identity) signout(w http.ResponseWriter, req *http.Request) {
	s, err := id.realm.SessionFromRequest(req)
	if err != nil {
		fail(w, 401, err.Error())
		return
	}
	id.realm.Sessions.SetProfile(s.ID, nil)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// ---- resume tokens: "<base64url json>.<base64url hmac>" ---------------------------------

type resumeClaims struct {
	P   session.Profile `json:"p"`
	O   string          `json:"o"`
	Exp int64           `json:"exp"`
}

func (id *Identity) mac(b []byte) []byte {
	h := hmac.New(sha256.New, []byte("resume:"+id.o.Secret))
	h.Write(b)
	return h.Sum(nil)
}

func (id *Identity) signResume(p session.Profile, origin string) string {
	b, _ := json.Marshal(resumeClaims{P: p, O: origin, Exp: time.Now().Add(resumeTTL).Unix()})
	return base64.RawURLEncoding.EncodeToString(b) + "." + base64.RawURLEncoding.EncodeToString(id.mac(b))
}

func (id *Identity) resume(tok, _ /*siteID*/, origin string) (*session.Profile, error) {
	body, sig, ok := strings.Cut(tok, ".")
	b, err1 := base64.RawURLEncoding.DecodeString(body)
	s, err2 := base64.RawURLEncoding.DecodeString(sig)
	if !ok || err1 != nil || err2 != nil || !hmac.Equal(s, id.mac(b)) {
		return nil, errors.New("invalid resume token")
	}
	var c resumeClaims
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, errors.New("invalid resume token")
	}
	if time.Now().Unix() > c.Exp {
		return nil, errors.New("sign-in expired")
	}
	if c.O != origin {
		return nil, errors.New("resume token belongs to another site")
	}
	return &c.P, nil
}

// ---- talking to the person's home server ------------------------------------------------

func (id *Identity) webfinger(ctx context.Context, user, domain string) (string, error) {
	u := fmt.Sprintf("%s://%s/.well-known/webfinger?resource=%s", id.o.Scheme, domain,
		url.QueryEscape("acct:"+user+"@"+domain))
	r, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	r.Header.Set("Accept", "application/jrd+json, application/json")
	var jrd struct {
		Links []struct{ Rel, Type, Href string } `json:"links"`
	}
	if err := id.doJSON(r, &jrd); err != nil {
		return "", err
	}
	for _, l := range jrd.Links {
		if l.Rel == "self" && (strings.HasPrefix(l.Type, "application/activity+json") || strings.HasPrefix(l.Type, "application/ld+json")) {
			if au, err := url.Parse(l.Href); err == nil && au.Scheme == id.o.Scheme && au.Host != "" {
				return l.Href, nil
			}
		}
	}
	return "", errors.New("no ActivityPub actor")
}

// app returns this realm's OAuth client on the instance, registering it once.
func (id *Identity) app(ctx context.Context, base string) (app, error) {
	id.mu.Lock()
	a, ok := id.apps[base]
	id.mu.Unlock()
	if ok {
		return a, nil
	}
	// Mastodon 4.3+ has the narrow "profile" scope and says so in its OAuth metadata;
	// everyone else gets "read:accounts".
	scope := "read:accounts"
	var meta struct {
		Scopes []string `json:"scopes_supported"`
	}
	r, _ := http.NewRequestWithContext(ctx, "GET", base+"/.well-known/oauth-authorization-server", nil)
	if id.doJSON(r, &meta) == nil {
		for _, s := range meta.Scopes {
			if s == "profile" {
				scope = "profile"
			}
		}
	}
	// GoToSocial before 0.19 only knows the coarse "read".
	scopes := []string{scope, "read"}
	var err error
	for _, scope = range scopes {
		a = app{}
		err = id.postForm(ctx, base+"/api/v1/apps", url.Values{
			"client_name": {id.o.AppName}, "redirect_uris": {id.redirectURI()},
			"scopes": {scope}, "website": {id.realm.Config.BaseURL},
		}, &a)
		if err == nil && a.ClientID != "" {
			break
		}
	}
	if err != nil {
		return app{}, err
	}
	if a.ClientID == "" {
		return app{}, errors.New("no client_id in app registration")
	}
	a.scope = scope
	id.mu.Lock()
	if len(id.apps) > 5000 {
		id.apps = map[string]app{}
	}
	id.apps[base] = a
	id.mu.Unlock()
	return a, nil
}

func (id *Identity) postForm(ctx context.Context, u string, form url.Values, out any) error {
	r, _ := http.NewRequestWithContext(ctx, "POST", u, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return id.doJSON(r, out)
}

func (id *Identity) doJSON(r *http.Request, out any) error {
	r.Header.Set("User-Agent", "fediweb-realm (+"+id.realm.Config.BaseURL+")")
	if r.Header.Get("Accept") == "" {
		r.Header.Set("Accept", "application/json")
	}
	res, err := id.client.Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	if err != nil {
		return err
	}
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("%s answered HTTP %d", r.URL.Host, res.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

func guardedClient(allowPrivate bool) *http.Client {
	check := func(_, address string, _ syscall.RawConn) error {
		if allowPrivate {
			return nil
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !server.PublicAddr(ip.Unmap()) {
			return errors.New("address is not public")
		}
		return nil
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second, Control: check}
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{Proxy: nil, DialContext: dialer.DialContext,
			TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 8 * time.Second,
			MaxIdleConns: 20, IdleConnTimeout: 60 * time.Second},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 || (req.URL.Scheme != "https" && req.URL.Scheme != "http") {
				return errors.New("bad redirect")
			}
			return nil
		},
	}
}

// ---- small helpers -------------------------------------------------------------------

func (id *Identity) allow(ip string) bool {
	id.mu.Lock()
	defer id.mu.Unlock()
	now := time.Now()
	w := id.ipWin[ip]
	if w == nil || now.Sub(w.start) > time.Minute {
		if len(id.ipWin) > 50_000 {
			id.ipWin = map[string]*window{}
		}
		id.ipWin[ip] = &window{start: now, n: 1}
		return true
	}
	w.n++
	return w.n <= startsPerIPPerMin
}

func (id *Identity) sweepLocked() {
	now := time.Now()
	for k, p := range id.pending {
		if now.After(p.exp) {
			delete(id.pending, k)
		}
	}
	for k, c := range id.codes {
		if now.After(c.exp) {
			delete(id.codes, k)
		}
	}
	for k, t := range id.tickets {
		if now.After(t.exp) {
			delete(id.tickets, k)
		}
	}
}

func random(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func httpURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return ""
	}
	return s
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
