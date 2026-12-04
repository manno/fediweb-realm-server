package realmfed_test

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"fediweb/realm/federation"
	"fediweb/realm/federation/realmfed"
	"fediweb/realm/identity"
	"fediweb/realm/session"
)

// A signed-in visitor crosses a federated portal as themselves only when they ask for it.
func TestTravelAsMe(t *testing.T) {
	la, _ := net.Listen("tcp", "127.0.0.1:0")
	lb, _ := net.Listen("tcp", "127.0.0.1:0")
	A, B := "http://"+la.Addr().String(), "http://"+lb.Addr().String()
	portal := realmfed.PortalConfig{ID: "ferry", Name: "Ferry", TargetRealm: B + "/actor",
		TargetPlace: B + "/sites/harbor-site/places/pier", TargetSite: siteB + "/", TargetName: "Pier"}
	portal.From.Site, portal.From.Place = "meadow-site", "/gate"
	a := start(t, "meadow", "meadow-site", siteA, la, A, realmfed.Config{Peers: []string{B + "/actor"}, Portals: []realmfed.PortalConfig{portal}})
	b := start(t, "harbor", "harbor-site", siteB, lb, B, realmfed.Config{Peers: []string{A + "/actor"}})
	identity.Attach(a.realm, identity.Options{})
	identity.Attach(b.realm, identity.Options{})

	trip := func(asMe bool) map[string]any {
		_, s := call(t, "POST", A+"/sessions", map[string]any{"siteId": "meadow-site"}, "", siteA)
		a.realm.Sessions.SetProfile(s["sessionId"].(string), &session.Profile{Actor: "https://social.test/users/alice",
			Handle: "alice@social.test", Name: "Alice", Method: "oauth", VerifiedAt: time.Now()})
		tok := s["token"].(string)
		call(t, "POST", A+"/events", map[string]any{"type": "arrive", "place": "/gate"}, tok, siteA)
		st, enter := call(t, "POST", A+"/portal/ferry/enter", map[string]any{"asMe": asMe}, tok, siteA)
		if st != 200 {
			t.Fatalf("enter: %d %v", st, enter)
		}
		dest, _ := url.Parse(enter["url"].(string))
		q, _ := url.ParseQuery(dest.Fragment)
		st, arr := call(t, "POST", B+"/portal/arrive", map[string]any{"token": q.Get("handoff")}, "", siteB)
		if st != 200 {
			t.Fatalf("arrive: %d %v", st, arr)
		}
		if arr["nick"] != s["nick"] {
			t.Fatalf("pseudonym lost: %v vs %v", arr["nick"], s["nick"])
		}
		return arr
	}

	arr := trip(false)
	if arr["profile"] != nil || arr["resume"] != nil {
		t.Fatalf("travelled as themselves without asking: %v", arr)
	}
	if got := arr["arrive"].(map[string]any)["summary"]; got != arr["nick"].(string)+", an anonymous visitor, arrived at pier (harbor) from /gate (meadow)" {
		t.Fatalf("anonymous trip summary: %v", got)
	}
	arr = trip(true)
	p, _ := arr["profile"].(map[string]any)
	if p == nil || p["name"] != "Alice" || p["via"] != A+"/actor" || arr["resume"] == nil {
		t.Fatalf("profile should cross: %v", arr)
	}
	// A signed-in visitor travels as themselves, so activities name them by their profile name.
	arrive := arr["arrive"].(map[string]any)
	if act := arrive["actor"].(map[string]any); act["name"] != "Alice" || act["handle"] != "alice@social.test" || act["anonymous"] != nil {
		t.Fatalf("arrive actor: %v", act)
	}
	if got := arrive["summary"]; got != "Alice arrived at pier (harbor) from /gate (meadow)" {
		t.Fatalf("arrive summary: %v", got)
	}
	// The resume token works on the destination realm.
	st, again := call(t, "POST", B+"/sessions", map[string]any{"siteId": "harbor-site", "resume": arr["resume"]}, "", siteB)
	if st != 201 || again["profile"] == nil {
		t.Fatalf("resume on destination: %d %v", st, again)
	}
}

// Sign-in by direct message: a server without Mastodon-style OAuth (think Lemmy).
func TestSignInByDirectMessage(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	mux := http.NewServeMux()
	lemmy := httptest.NewServer(mux)
	t.Cleanup(lemmy.Close)
	host := strings.TrimPrefix(lemmy.URL, "http://")
	actor := lemmy.URL + "/u/alice"
	mux.HandleFunc("GET /.well-known/webfinger", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"links": []map[string]string{{"rel": "self", "type": "application/activity+json", "href": actor}}})
	})
	mux.HandleFunc("GET /u/alice", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/activity+json")
		json.NewEncoder(w).Encode(map[string]any{"id": actor, "type": "Person", "preferredUsername": "alice", "name": "Alice &amp; co",
			"icon": map[string]any{"type": "Image", "url": lemmy.URL + "/pictrs/alice.png"}, "url": actor, "inbox": actor + "/inbox",
			"publicKey": map[string]any{"id": actor + "#main-key", "owner": actor,
				"publicKeyPem": string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))}})
	})
	// no /api/v1/apps: 404, so the realm offers a code

	l, _ := net.Listen("tcp", "127.0.0.1:0")
	base := "http://" + l.Addr().String()
	n := start(t, "magic", "garden", siteA, l, base, realmfed.Config{})
	identity.Attach(n.realm, identity.Options{Scheme: "http", AllowPrivate: true})

	_, s := call(t, "POST", base+"/sessions", map[string]any{"siteId": "garden"}, "", siteA)
	tok := s["token"].(string)
	st, start := call(t, "POST", base+"/auth/start", map[string]any{"handle": "alice@" + host}, tok, siteA)
	u, _ := url.Parse(base)
	if st != 200 || start["method"] != "code" || start["to"] != "@magic@"+u.Host || start["actor"] != actor {
		t.Fatalf("start: %d %v", st, start)
	}
	code := start["code"].(string)
	poll := func() (int, map[string]any) {
		return call(t, "POST", base+"/auth/code", map[string]any{"code": code}, tok, siteA)
	}
	if st, p := poll(); st != 200 || p["status"] != "waiting" {
		t.Fatalf("poll before message: %d %v", st, p)
	}

	dm := func(from string, content string) int {
		note := map[string]any{"id": lemmy.URL + "/note/" + content[:3], "type": "ChatMessage", "attributedTo": from,
			"content": "<p>" + content + "</p>", "to": []string{base + "/actor"}}
		b, _ := json.Marshal(map[string]any{"@context": "https://www.w3.org/ns/activitystreams", "id": lemmy.URL + "/create/" + content[:3],
			"type": "Create", "actor": from, "object": note, "to": []string{base + "/actor"}})
		req, _ := http.NewRequest("POST", base+"/inbox", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/activity+json")
		if err := federation.SignRequest(req, b, actor+"#main-key", key); err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if st := dm(actor, "hello there"); st != 403 {
		t.Fatalf("a message without a code is refused like before: %d", st)
	}
	if st := dm(actor, "@magic "+strings.ToLower(code)); st != 202 {
		t.Fatalf("message with the code: %d", st)
	}
	st, p := poll()
	if st != 200 || p["status"] != "ok" {
		t.Fatalf("poll after message: %d %v", st, p)
	}
	st, in := call(t, "POST", base+"/auth/redeem", map[string]any{"token": p["token"]}, "", siteA)
	prof, _ := in["profile"].(map[string]any)
	if st != 201 || prof["name"] != "Alice & co" || prof["handle"] != "alice@"+host || prof["method"] != "code" ||
		prof["avatar"] != lemmy.URL+"/pictrs/alice.png" || in["resume"] == nil {
		t.Fatalf("redeem: %d %v", st, in)
	}
	if st, _ := poll(); st != 410 {
		t.Fatalf("code is used up: %d", st)
	}
}
