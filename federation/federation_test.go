package federation_test

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"fediweb/realm/federation"
	"fediweb/realm/federation/internal/fedtest"
)

type env struct {
	A, B, F   string
	ra, rb    *fedtest.Realm
	fakeKey   *rsa.PrivateKey
	fakeActor map[string]any
	inboxMu   sync.Mutex
	fakeInbox []received
}

type received struct {
	signer   string
	activity map[string]any
}

func listen(t *testing.T) (net.Listener, string) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l, "http://" + l.Addr().String()
}

func setup(t *testing.T) *env {
	t.Helper()
	e := &env{}
	la, A := listen(t)
	lb, B := listen(t)
	lf, F := listen(t)
	e.A, e.B, e.F = A, B, F
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	mk := func(file, self, peer string, l net.Listener) *fedtest.Realm {
		cfg, err := fedtest.LoadConfig(file)
		if err != nil {
			t.Fatal(err)
		}
		fix := func(s string) string {
			s = strings.ReplaceAll(s, "http://localhost:4001", map[bool]string{true: self, false: peer}[cfg.ID == "meadow"])
			return strings.ReplaceAll(s, "http://localhost:4002", map[bool]string{true: self, false: peer}[cfg.ID == "harbor"])
		}
		cfg.BaseURL = self
		for i := range cfg.Peers {
			cfg.Peers[i] = fix(cfg.Peers[i])
		}
		for i := range cfg.Portals {
			p := &cfg.Portals[i]
			p.TargetRealm, p.TargetPlace, p.TargetSite = fix(p.TargetRealm), fix(p.TargetPlace), fix(p.TargetSite)
		}
		cfg.DataDir = t.TempDir()
		cfg.Logger = quiet
		r, err := fedtest.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		go r.Serve(l)
		t.Cleanup(func() { r.Close() })
		return r
	}
	e.ra = mk("configs/realm-a.json", A, B, la)
	e.rb = mk("configs/realm-b.json", B, A, lb)

	// A Mastodon-like server with one user, alice.
	e.fakeKey, _ = rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKIXPublicKey(&e.fakeKey.PublicKey)
	e.fakeActor = map[string]any{
		"@context": federation.AS2, "id": F + "/users/alice", "type": "Person", "preferredUsername": "alice",
		"inbox": F + "/users/alice/inbox",
		"publicKey": map[string]any{"id": F + "/users/alice#main-key", "owner": F + "/users/alice",
			"publicKeyPem": string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /users/alice", func(w http.ResponseWriter, _ *http.Request) { json.NewEncoder(w).Encode(e.fakeActor) })
	mux.HandleFunc("POST /users/alice/inbox", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		signer, err := federation.VerifyRequest(r, raw, func(kid string, _ bool) (*rsa.PublicKey, string, error) {
			res, err := http.Get(strings.Split(kid, "#")[0])
			if err != nil {
				return nil, "", err
			}
			defer res.Body.Close()
			var a map[string]any
			json.NewDecoder(res.Body).Decode(&a)
			pk := a["publicKey"].(map[string]any)
			k, err := federation.ParsePublicKeyPEM(pk["publicKeyPem"].(string))
			return k, a["id"].(string), err
		})
		if err != nil {
			signer = "INVALID: " + err.Error()
		}
		var act map[string]any
		json.Unmarshal(raw, &act)
		e.inboxMu.Lock()
		e.fakeInbox = append(e.fakeInbox, received{signer, act})
		e.inboxMu.Unlock()
		w.WriteHeader(202)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(lf)
	t.Cleanup(func() { srv.Close() })
	return e
}

func post(t *testing.T, u string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	res, err := http.Post(u, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var m map[string]any
	json.NewDecoder(res.Body).Decode(&m)
	return res.StatusCode, m
}

func get(t *testing.T, u string) map[string]any {
	t.Helper()
	res, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var m map[string]any
	json.NewDecoder(res.Body).Decode(&m)
	return m
}

func recent(t *testing.T, base string) []map[string]any {
	var out []map[string]any
	for _, i := range get(t, base+"/api/recent?limit=50")["items"].([]any) {
		out = append(out, i.(map[string]any))
	}
	return out
}

func findRecent(t *testing.T, base, id string) map[string]any {
	for _, i := range recent(t, base) {
		if i["activity"].(map[string]any)["id"] == id {
			return i
		}
	}
	return nil
}

func waitFor(t *testing.T, what string, fn func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(30 * time.Millisecond) {
		if fn() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func session(t *testing.T, base string) map[string]any {
	_, s := post(t, base+"/api/sessions", map[string]any{})
	return s
}

func (e *env) signedPost(t *testing.T, u string, activity any) int {
	b, _ := json.Marshal(activity)
	req, _ := http.NewRequest("POST", u, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/activity+json")
	if err := federation.SignRequest(req, b, e.F+"/users/alice#main-key", e.fakeKey); err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func TestArrivalsReachPeer(t *testing.T) {
	e := setup(t)
	s := session(t, e.A)
	_, r := post(t, e.A+"/api/arrive", map[string]any{"sessionId": s["sessionId"], "place": "garden"})
	a := r["activity"].(map[string]any)
	if _, hasX := a["x"]; hasX {
		t.Fatal("coordinates must not be federated")
	}
	var got map[string]any
	waitFor(t, "arrival at peer", func() bool { got = findRecent(t, e.B, a["id"].(string)); return got != nil })
	if got["source"] != "peer" || got["sourceName"] != "Meadow" {
		t.Fatalf("unexpected feed item %v", got)
	}
}

func TestPortalHandoff(t *testing.T) {
	e := setup(t)
	s := session(t, e.A)
	if st, _ := post(t, e.A+"/portal/ferry-to-harbor/enter", map[string]any{"sessionId": s["sessionId"]}); st != 409 {
		t.Fatalf("must stand at the gate first, got %d", st)
	}
	post(t, e.A+"/api/arrive", map[string]any{"sessionId": s["sessionId"], "place": "gate"})
	st, enter := post(t, e.A+"/portal/ferry-to-harbor/enter", map[string]any{"sessionId": s["sessionId"]})
	if st != 200 {
		t.Fatalf("enter: %d %v", st, enter)
	}
	travel := enter["travel"].(map[string]any)
	if travel["type"] != "Travel" || travel["target"].(map[string]any)["name"] != "Pier" {
		t.Fatalf("bad travel %v", travel)
	}
	u, _ := url.Parse(enter["url"].(string))
	if "http://"+u.Host != e.B {
		t.Fatalf("redirect goes to %s", u)
	}
	q, _ := url.ParseQuery(u.Fragment)
	token := q.Get("handoff")

	st, arr := post(t, e.B+"/portal/arrive", map[string]any{"token": token})
	if st != 200 {
		t.Fatalf("arrive: %d %v", st, arr)
	}
	arrive := arr["arrive"].(map[string]any)
	origin := arrive["origin"].(map[string]any)
	if arrive["type"] != "Arrive" || origin["id"] != e.A+"/places/gate" || origin["realmName"] != "Meadow" {
		t.Fatalf("bad arrive %v", arrive)
	}
	if arrive["inReplyTo"] != travel["id"] {
		t.Fatal("Arrive must point at the Travel")
	}
	if arr["visitor"] == s["visitor"] {
		t.Fatal("destination realm must mint its own visitor id")
	}
	if st, _ := post(t, e.B+"/portal/arrive", map[string]any{"token": token}); st != 409 {
		t.Fatalf("replay must fail, got %d", st)
	}
	waitFor(t, "Travel at Harbor", func() bool { return findRecent(t, e.B, travel["id"].(string)) != nil })
	waitFor(t, "Arrive at Meadow", func() bool { return findRecent(t, e.A, arrive["id"].(string)) != nil })
}

func TestHandoffTokenChecks(t *testing.T) {
	e := setup(t)
	keyA, _ := federation.LoadOrCreateKey(e.ra.Config.DataDir, "meadow")
	kid := e.A + "/actor#main-key"
	now := time.Now().Unix()
	good := federation.HandoffClaims{Iss: e.A + "/actor", Aud: e.B + "/actor", JTI: fmt.Sprint(now), Iat: now, Exp: now + 60,
		Target: e.B + "/places/pier", Origin: federation.PlaceRef{ID: e.A + "/places/gate", Name: "Ferry Gate"}}
	try := func(c federation.HandoffClaims, key *rsa.PrivateKey, kid string) int {
		tok, _ := federation.SignHandoff(c, key, kid)
		st, _ := post(t, e.B+"/portal/arrive", map[string]any{"token": tok})
		return st
	}
	wrongAud := good
	wrongAud.Aud = e.F + "/actor"
	expired := good
	expired.Exp = now - 1
	foreign := good
	foreign.Iss = e.F + "/users/alice"
	cases := []struct {
		name string
		st   int
		want int
	}{
		{"wrong audience", try(wrongAud, keyA, kid), 403},
		{"expired", try(expired, keyA, kid), 401},
		{"forged signature", try(good, e.fakeKey, kid), 401},
		{"non-peer issuer", try(foreign, e.fakeKey, e.F+"/users/alice#main-key"), 403},
		{"valid", try(good, keyA, kid), 200},
	}
	for _, c := range cases {
		if c.st != c.want {
			t.Errorf("%s: got %d want %d", c.name, c.st, c.want)
		}
	}
}

func TestInboxRejectsUnsignedAndNonPeers(t *testing.T) {
	e := setup(t)
	act := map[string]any{"id": e.F + "/a/1", "type": "Arrive", "actor": e.F + "/users/alice", "location": e.A + "/places/garden"}
	b, _ := json.Marshal(act)
	res, _ := http.Post(e.A+"/inbox", "application/activity+json", bytes.NewReader(b))
	if res.StatusCode != 401 {
		t.Errorf("unsigned: %d", res.StatusCode)
	}
	if st := e.signedPost(t, e.A+"/inbox", act); st != 403 {
		t.Errorf("non-peer: %d", st)
	}
	act["actor"] = e.B + "/visitors/x"
	if st := e.signedPost(t, e.A+"/inbox", act); st != 403 {
		t.Errorf("spoofed actor: %d", st)
	}
	if findRecent(t, e.A, e.F+"/a/1") != nil {
		t.Error("rejected activity was stored")
	}
}

func TestMastodonStyleFollow(t *testing.T) {
	e := setup(t)
	host := strings.TrimPrefix(e.A, "http://")
	wf := get(t, e.A+"/.well-known/webfinger?resource=acct:meadow@"+host)
	self := wf["links"].([]any)[0].(map[string]any)["href"].(string)
	if self != e.A+"/actor" {
		t.Fatalf("webfinger self = %s", self)
	}
	actor := get(t, self)
	if !strings.Contains(actor["publicKey"].(map[string]any)["publicKeyPem"].(string), "PUBLIC KEY") || actor["inbox"] != e.A+"/inbox" {
		t.Fatalf("actor lacks key/inbox: %v", actor)
	}
	follow := map[string]any{"@context": federation.AS2, "id": e.F + "/follows/1", "type": "Follow", "actor": e.F + "/users/alice", "object": self}
	if st := e.signedPost(t, e.A+"/inbox", follow); st != 202 {
		t.Fatalf("follow: %d", st)
	}
	find := func(typ string) *received {
		e.inboxMu.Lock()
		defer e.inboxMu.Unlock()
		for i := range e.fakeInbox {
			if e.fakeInbox[i].activity["type"] == typ {
				return &e.fakeInbox[i]
			}
		}
		return nil
	}
	waitFor(t, "Accept", func() bool { return find("Accept") != nil })
	if acc := find("Accept"); acc.signer != e.A+"/actor" || acc.activity["object"].(map[string]any)["id"] != follow["id"] {
		t.Fatalf("bad Accept: %+v", acc)
	}
	s := session(t, e.A)
	post(t, e.A+"/api/arrive", map[string]any{"sessionId": s["sessionId"], "place": "library"})
	waitFor(t, "Create Note", func() bool { return find("Create") != nil })
	c := find("Create")
	note := c.activity["object"].(map[string]any)
	if c.signer != e.A+"/actor" || note["type"] != "Note" || !strings.Contains(note["content"].(string), "arrived at Library") {
		t.Fatalf("bad Create: %+v", c)
	}
	if get(t, note["id"].(string))["id"] != note["id"] {
		t.Fatal("note must be dereferenceable")
	}
	undo := map[string]any{"id": e.F + "/undo/1", "type": "Undo", "actor": e.F + "/users/alice", "object": follow}
	if st := e.signedPost(t, e.A+"/inbox", undo); st != 202 {
		t.Fatalf("undo: %d", st)
	}
	if n := get(t, e.A+"/followers")["totalItems"].(float64); n != 0 {
		t.Fatalf("followers after undo = %v", n)
	}
}
