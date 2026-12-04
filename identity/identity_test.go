package identity_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"fediweb/realm/config"
	"fediweb/realm/identity"
	"fediweb/realm/server"
)

const site = "http://garden.test"

// fakeMastodon speaks just enough of the Mastodon API: WebFinger, OAuth metadata, app
// registration, token exchange (with PKCE), verify_credentials and revoke.
type fakeMastodon struct {
	*httptest.Server
	host string

	mu        sync.Mutex
	apps      map[string]url.Values // client_id -> registration form
	challenge map[string]string     // code -> PKCE challenge
	uri       string                // what verify_credentials claims (default: alice's actor)
	revoked   int
}

func newFakeMastodon(t *testing.T) *fakeMastodon {
	f := &fakeMastodon{apps: map[string]url.Values{}, challenge: map[string]string{}}
	mux := http.NewServeMux()
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	f.host = strings.TrimPrefix(f.URL, "http://")
	actor := f.URL + "/users/alice"
	mux.HandleFunc("GET /.well-known/webfinger", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("resource") != "acct:alice@"+f.host {
			http.NotFound(w, r)
			return
		}
		js(w, map[string]any{"subject": "acct:alice@" + f.host, "links": []map[string]string{
			{"rel": "http://webfinger.net/rel/profile-page", "type": "text/html", "href": f.URL + "/@alice"},
			{"rel": "self", "type": "application/activity+json", "href": actor}}})
	})
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		js(w, map[string]any{"scopes_supported": []string{"read", "profile", "write"}})
	})
	mux.HandleFunc("POST /api/v1/apps", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		id := "client-" + string(rune('a'+len(f.apps)))
		f.apps[id] = r.PostForm
		f.mu.Unlock()
		js(w, map[string]any{"client_id": id, "client_secret": "secret-" + id})
	})
	mux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		ch, ok := f.challenge[r.PostForm.Get("code")]
		app := f.apps[r.PostForm.Get("client_id")]
		f.mu.Unlock()
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if !ok || app == nil || r.PostForm.Get("client_secret") != "secret-"+r.PostForm.Get("client_id") ||
			r.PostForm.Get("redirect_uri") != app.Get("redirect_uris") ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != ch {
			http.Error(w, `{"error":"invalid_grant"}`, 400)
			return
		}
		js(w, map[string]any{"access_token": "tok-alice", "token_type": "Bearer"})
	})
	mux.HandleFunc("GET /api/v1/accounts/verify_credentials", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-alice" {
			http.Error(w, "{}", 401)
			return
		}
		f.mu.Lock()
		uri := f.uri
		f.mu.Unlock()
		if uri == "" {
			uri = actor
		}
		js(w, map[string]any{"username": "alice", "acct": "alice", "display_name": "Alice 🌻", "uri": uri,
			"url": f.URL + "/@alice", "avatar": f.URL + "/a.gif", "avatar_static": f.URL + "/a.png"})
	})
	mux.HandleFunc("POST /oauth/revoke", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.revoked++
		f.mu.Unlock()
		js(w, map[string]any{})
	})
	return f
}

// authorize plays the person clicking "Allow" on their server: it remembers the PKCE
// challenge for a code and returns the realm callback URL the browser would be sent to.
func (f *fakeMastodon) authorize(t *testing.T, authURL, code string) string {
	u, err := url.Parse(authURL)
	if err != nil || u.Host != f.host || u.Path != "/oauth/authorize" {
		t.Fatalf("authorize url %q", authURL)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("scope") != "profile" || q.Get("response_type") != "code" {
		t.Fatalf("authorize params %v", q)
	}
	f.mu.Lock()
	f.challenge[code] = q.Get("code_challenge")
	f.mu.Unlock()
	return q.Get("redirect_uri") + "?" + url.Values{"code": {code}, "state": {q.Get("state")}}.Encode()
}

func js(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

type env struct {
	base  string
	realm *server.Realm
	m     *fakeMastodon
}

func newEnv(t *testing.T) *env {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	base := "http://" + l.Addr().String()
	r, err := server.New(config.Config{BaseURL: base, Name: "magic",
		Sites: []config.Site{{ID: "garden", Origins: []string{site}, URL: site + "/home"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	identity.Attach(r, identity.Options{Scheme: "http", AllowPrivate: true})
	srv := &http.Server{Handler: r.Handler()}
	go srv.Serve(l)
	t.Cleanup(func() { r.Close(); srv.Close() })
	return &env{base: base, realm: r, m: newFakeMastodon(t)}
}

func call(t *testing.T, method, u string, body any, tok, origin string) (int, map[string]any) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, u, rd)
	req.Header.Set("Content-Type", "application/json")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(res.Body).Decode(&m)
	return res.StatusCode, m
}

// follow GETs u without following redirects and returns the Location.
func follow(t *testing.T, u string) (int, string) {
	t.Helper()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode, res.Header.Get("Location")
}

func fragment(t *testing.T, loc, key string) string {
	t.Helper()
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	q, _ := url.ParseQuery(u.Fragment)
	return q.Get(key)
}

func (e *env) session(t *testing.T) map[string]any {
	st, s := call(t, "POST", e.base+"/sessions", map[string]any{"siteId": "garden"}, "", site)
	if st != 201 {
		t.Fatalf("session: %d %v", st, s)
	}
	return s
}

func TestSignInWithMastodon(t *testing.T) {
	e := newEnv(t)
	s := e.session(t)
	tok := s["token"].(string)
	if s["profile"] != nil {
		t.Fatal("new sessions are anonymous")
	}

	st, start := call(t, "POST", e.base+"/auth/start", map[string]any{"handle": "@alice@" + e.m.host, "returnTo": site + "/garden?x=1#old"}, tok, site)
	if st != 200 || start["method"] != "oauth" || start["actor"] != e.m.URL+"/users/alice" {
		t.Fatalf("start: %d %v", st, start)
	}
	if len(e.m.apps) != 1 || e.m.apps["client-a"].Get("redirect_uris") != e.base+"/auth/callback" || e.m.apps["client-a"].Get("scopes") != "profile" {
		t.Fatalf("app registration %v", e.m.apps)
	}
	cb := e.m.authorize(t, start["url"].(string), "code-1")
	st, loc := follow(t, cb)
	if st != 303 || !strings.HasPrefix(loc, site+"/garden?x=1#signin=") {
		t.Fatalf("callback: %d %q", st, loc)
	}
	// The state is single use.
	if st, _ := follow(t, cb); st != 400 {
		t.Fatalf("second callback: %d", st)
	}
	ticket := fragment(t, loc, "signin")

	if st, _ := call(t, "POST", e.base+"/auth/redeem", map[string]any{"token": ticket}, "", "http://evil.test"); st != 403 {
		t.Fatalf("redeem from another origin: %d", st)
	}
	// ...and the failed attempt used it up, so sign in again (the app registration is cached).
	_, start = call(t, "POST", e.base+"/auth/start", map[string]any{"handle": "alice@" + e.m.host}, tok, site)
	_, loc = follow(t, e.m.authorize(t, start["url"].(string), "code-2"))
	if !strings.HasPrefix(loc, site+"/home#signin=") || len(e.m.apps) != 1 {
		t.Fatalf("default returnTo / app cache: %q %d", loc, len(e.m.apps))
	}
	st, in := call(t, "POST", e.base+"/auth/redeem", map[string]any{"token": fragment(t, loc, "signin")}, "", site)
	if st != 201 {
		t.Fatalf("redeem: %d %v", st, in)
	}
	p := in["profile"].(map[string]any)
	if p["name"] != "Alice 🌻" || p["handle"] != "alice@"+e.m.host || p["actor"] != e.m.URL+"/users/alice" ||
		p["avatar"] != e.m.URL+"/a.png" || p["method"] != "oauth" || in["resume"] == nil {
		t.Fatalf("redeemed %v", in)
	}
	if st, _ := call(t, "POST", e.base+"/auth/redeem", map[string]any{"token": fragment(t, loc, "signin")}, "", site); st != 401 {
		t.Fatalf("second redeem: %d", st)
	}

	// Signed-in visitors act under their profile name. Only anonymous visitors use the pseudonym.
	if st, _ := call(t, "POST", e.base+"/events", map[string]any{"type": "arrive", "place": "/pond"}, in["token"].(string), site); st != 202 {
		t.Fatalf("event: %d", st)
	}
	_, page := call(t, "GET", e.base+"/outbox?page=1", nil, "", "")
	actor := page["orderedItems"].([]any)[0].(map[string]any)["actor"].(map[string]any)
	icon, _ := actor["icon"].(map[string]any)
	if actor["name"] != "Alice 🌻" || actor["handle"] != "alice@"+e.m.host || actor["anonymous"] != nil || icon["url"] != e.m.URL+"/a.png" {
		t.Fatalf("public actor %v", actor)
	}

	// A reload resumes the sign-in.
	st, again := call(t, "POST", e.base+"/sessions", map[string]any{"siteId": "garden", "resume": in["resume"]}, "", site)
	if st != 201 || again["profile"].(map[string]any)["name"] != "Alice 🌻" {
		t.Fatalf("resume: %d %v", st, again)
	}
	_, bad := call(t, "POST", e.base+"/sessions", map[string]any{"siteId": "garden", "resume": in["resume"].(string) + "x"}, "", site)
	if bad["profile"] != nil || bad["resumeError"] == nil || bad["token"] == nil {
		t.Fatalf("tampered resume should give an anonymous session: %v", bad)
	}

	// Sign out.
	if st, _ := call(t, "POST", e.base+"/auth/signout", map[string]any{}, again["token"].(string), site); st != 200 {
		t.Fatalf("signout: %d", st)
	}
	if ss, _ := e.realm.Sessions.Get(again["sessionId"].(string)); ss.Profile != nil {
		t.Fatal("still signed in")
	}
	waitRevoked(t, e.m) // the access token is used once, then revoked in the background
}

func waitRevoked(t *testing.T, m *fakeMastodon) {
	for range 100 {
		m.mu.Lock()
		n := m.revoked
		m.mu.Unlock()
		if n > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("access token was never revoked")
}

func TestSignInRefusesAnotherAccount(t *testing.T) {
	e := newEnv(t)
	tok := e.session(t)["token"].(string)
	e.m.uri = e.m.URL + "/users/mallory"
	_, start := call(t, "POST", e.base+"/auth/start", map[string]any{"handle": "alice@" + e.m.host}, tok, site)
	_, loc := follow(t, e.m.authorize(t, start["url"].(string), "code-1"))
	if fragment(t, loc, "signin") != "" || !strings.Contains(fragment(t, loc, "signin-error"), "different account") {
		t.Fatalf("callback %q", loc)
	}
}

func TestStartChecks(t *testing.T) {
	e := newEnv(t)
	tok := e.session(t)["token"].(string)
	for _, c := range []struct {
		body map[string]any
		tok  string
		want int
	}{
		{map[string]any{"handle": "alice@" + e.m.host}, "", 401},
		{map[string]any{"handle": "not a handle"}, tok, 400},
		{map[string]any{"handle": "alice@" + e.m.host, "returnTo": "http://evil.test/"}, tok, 400},
		{map[string]any{"handle": "nobody@" + e.m.host}, tok, 404},
	} {
		if st, out := call(t, "POST", e.base+"/auth/start", c.body, c.tok, site); st != c.want {
			t.Errorf("%v: %d %v, want %d", c.body, st, out, c.want)
		}
	}
}

func TestPrivateAddressesAreRefused(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	base := "http://" + l.Addr().String()
	r, _ := server.New(config.Config{BaseURL: base, Name: "magic", Sites: []config.Site{{ID: "garden", Origins: []string{site}}}}, nil)
	identity.Attach(r, identity.Options{Scheme: "http"}) // AllowPrivate off, like production
	srv := &http.Server{Handler: r.Handler()}
	go srv.Serve(l)
	t.Cleanup(func() { r.Close(); srv.Close() })
	m := newFakeMastodon(t)
	_, s := call(t, "POST", base+"/sessions", map[string]any{"siteId": "garden"}, "", site)
	if st, out := call(t, "POST", base+"/auth/start", map[string]any{"handle": "alice@" + m.host}, s["token"].(string), site); st != 404 || !strings.Contains(out["error"].(string), "not public") {
		t.Fatalf("start against loopback: %d %v", st, out)
	}
}
