package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"fediweb/realm/config"
	"fediweb/realm/token"
)

const siteOrigin = "http://site.test"

func testConfig() config.Config {
	return config.Config{
		BaseURL:        "http://realm.test",
		TokenSecret:    "test-secret",
		OutboxPageSize: 2,
		RateLimit:      config.RateLimit{Events: 5, WindowSeconds: 60},
		Sites:          []config.Site{{ID: "garden", Origins: []string{siteOrigin}}},
	}
}

type harness struct {
	t     *testing.T
	realm *Realm
	h     http.Handler
	sess  map[string]any
}

func (h *harness) do(method, path string, body any, headers map[string]string) (int, map[string]any, http.Header) {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Header()
}

func (h *harness) get(path string) (int, map[string]any) {
	c, b, _ := h.do("GET", path, nil, nil)
	return c, b
}

func (h *harness) send(ev any, origin, tok string) (int, map[string]any) {
	if tok == "" {
		tok = h.sess["token"].(string)
	}
	c, b, _ := h.do("POST", "/events", ev, map[string]string{"Origin": origin, "Authorization": "Bearer " + tok})
	return c, b
}

func newRealm(t *testing.T) *harness {
	t.Helper()
	r, err := New(testConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return &harness{t: t, realm: r, h: r.Handler()}
}

func setup(t *testing.T) *harness {
	h := newRealm(t)
	code, body, _ := h.do("POST", "/sessions", map[string]any{"siteId": "garden"}, map[string]string{"Origin": siteOrigin})
	if code != 201 {
		t.Fatalf("session: %d %v", code, body)
	}
	h.sess = body
	return h
}

func eq[T comparable](t *testing.T, got, want T, msg ...string) {
	t.Helper()
	if got != want {
		t.Fatalf("%v: got %v, want %v", msg, got, want)
	}
}

func TestSessionLockedToRegisteredOrigins(t *testing.T) {
	h := newRealm(t)
	c, _, _ := h.do("POST", "/sessions", map[string]any{"siteId": "garden"}, map[string]string{"Origin": "http://evil.test"})
	eq(t, c, 403)
	c, _, _ = h.do("POST", "/sessions", map[string]any{"siteId": "garden"}, nil)
	eq(t, c, 403)
	c, _, _ = h.do("POST", "/sessions", map[string]any{"siteId": "nope"}, map[string]string{"Origin": siteOrigin})
	eq(t, c, 404)
}

func TestTokenShortLivedAndBound(t *testing.T) {
	h := setup(t)
	tok := h.sess["token"].(string)
	c, err := token.Verify(tok, "test-secret", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	eq(t, c.Site, "garden")
	eq(t, c.Origin, siteOrigin)
	if c.Exp-time.Now().Unix() > 15*60+1 {
		t.Fatal("token lives too long")
	}
	_, err = token.Verify(tok, "test-secret", time.Now().Add(16*time.Minute))
	eq(t, err, token.ErrExpired)
	_, err = token.Verify(tok+"x", "test-secret", time.Now())
	if err == nil {
		t.Fatal("tampered token accepted")
	}
}

func TestOutboxHasArriveAndInteractNotPrivate(t *testing.T) {
	h := setup(t)
	c, _ := h.send(map[string]any{"type": "arrive", "place": "/about", "name": "About"}, siteOrigin, "")
	eq(t, c, 202)
	c, _ = h.send(map[string]any{"type": "interact", "object": "lamp", "action": "toggle"}, siteOrigin, "")
	eq(t, c, 202)
	c, priv := h.send(map[string]any{"type": "private", "object": "diary", "action": "read"}, siteOrigin, "")
	eq(t, c, 202)
	eq(t, priv["federated"], any(false))

	code, coll, hdr := h.do("GET", "/outbox", nil, nil)
	eq(t, code, 200)
	if !strings.HasPrefix(hdr.Get("Content-Type"), "application/activity+json") {
		t.Fatal(hdr.Get("Content-Type"))
	}
	eq(t, coll["type"], any("OrderedCollection"))
	eq(t, coll["totalItems"], any(float64(2)))
	eq(t, coll["first"], any("http://realm.test/outbox?page=1"))

	_, page := h.get("/outbox?page=1")
	eq(t, page["type"], any("OrderedCollectionPage"))
	items := page["orderedItems"].([]any)
	interact, arrive := items[0].(map[string]any), items[1].(map[string]any) // newest first
	eq(t, arrive["type"], any("Arrive"))
	actor := arrive["actor"].(map[string]any)
	eq(t, actor["id"], h.sess["visitor"])
	eq(t, actor["name"], h.sess["nick"])
	eq(t, actor["anonymous"], any(true))
	loc := arrive["location"].(map[string]any)
	eq(t, loc["id"], any("http://realm.test/sites/garden/places/%2Fabout"))
	eq(t, loc["name"], any("About"))
	eq(t, arrive["to"].([]any)[0], any("https://www.w3.org/ns/activitystreams#Public"))
	if _, has := arrive["@context"]; has {
		t.Fatal("embedded items should not repeat @context")
	}
	eq(t, interact["type"], any("Interact"))
	eq(t, interact["object"].(map[string]any)["id"], any("http://realm.test/sites/garden/objects/lamp"))
	eq(t, interact["location"].(map[string]any)["id"], loc["id"], "interaction inherits current place")
	eq(t, interact["action"], any("toggle"))

	last := func(s string) string { return s[strings.LastIndex(s, "/")+1:] }
	c, _ = h.get("/activities/" + last(priv["id"].(string)))
	eq(t, c, 404, "private not dereferenceable")
	c, a := h.get("/activities/" + last(arrive["id"].(string)))
	eq(t, c, 200)
	eq(t, a["type"], any("Arrive"))

	c, place := h.get("/sites/garden/places/%2Fabout")
	eq(t, c, 200)
	eq(t, place["id"], loc["id"])
	eq(t, place["name"], any("/about"))
}

func TestOutboxPaging(t *testing.T) {
	h := setup(t)
	for _, p := range []string{"a", "b", "c"} {
		h.send(map[string]any{"type": "arrive", "place": p}, siteOrigin, "")
	}
	_, c := h.get("/outbox")
	eq(t, c["last"], any("http://realm.test/outbox?page=2"))
	_, p1 := h.get("/outbox?page=1")
	eq(t, len(p1["orderedItems"].([]any)), 2)
	eq(t, p1["next"], any("http://realm.test/outbox?page=2"))
	_, p2 := h.get("/outbox?page=2")
	items := p2["orderedItems"].([]any)
	eq(t, len(items), 1)
	if !strings.HasSuffix(items[0].(map[string]any)["location"].(map[string]any)["id"].(string), "/places/a") {
		t.Fatal("oldest item should be on the last page")
	}
	if _, has := p2["next"]; has {
		t.Fatal("last page has next")
	}
	eq(t, p2["prev"], any("http://realm.test/outbox?page=1"))
	code, _ := h.get("/outbox?page=0")
	eq(t, code, 400)
}

func TestEventValidationOriginAndRateLimit(t *testing.T) {
	h := setup(t)
	c, b := h.send(map[string]any{"type": "arrive", "place": "hall", "x": 3, "y": 4}, siteOrigin, "")
	eq(t, c, 400)
	if !strings.Contains(b["error"].(string), "unexpected field") {
		t.Fatal(b)
	}
	for _, bad := range []map[string]any{{"type": "dance"}, {"type": "arrive"}, {"type": "interact", "object": "<script>"}, {"type": "arrive", "place": "hall", "extra": 1}} {
		c, _ = h.send(bad, siteOrigin, "")
		eq(t, c, 400)
	}
	c, _ = h.send(map[string]any{"type": "arrive", "place": "hall"}, "http://evil.test", "")
	eq(t, c, 403)
	c, _ = h.send(map[string]any{"type": "arrive", "place": "hall"}, siteOrigin, "garbage")
	eq(t, c, 401)
	var codes []int
	for range 6 {
		c, _ = h.send(map[string]any{"type": "arrive", "place": "hall"}, siteOrigin, "")
		codes = append(codes, c)
	}
	eq(t, codes[4], 202)
	eq(t, codes[5], 429)
}

func TestRefreshKeepsVisitor(t *testing.T) {
	h := setup(t)
	c, r, _ := h.do("POST", "/sessions/refresh", nil, map[string]string{"Origin": siteOrigin, "Authorization": "Bearer " + h.sess["token"].(string)})
	eq(t, c, 200)
	eq(t, r["sessionId"], h.sess["sessionId"])
	v := h.sess["visitor"].(string)
	c, visitor := h.get("/visitors/" + v[strings.LastIndex(v, "/")+1:])
	eq(t, c, 200)
	eq(t, visitor["type"], any("Person"))
	eq(t, visitor["anonymous"], any(true))
}

func TestActorAndExtensions(t *testing.T) {
	h := newRealm(t)
	h.realm.ActorExtensions["publicKey"] = map[string]any{"id": "http://realm.test/actor#main-key", "publicKeyPem": "PEM"}
	_, a := h.get("/actor")
	eq(t, a["type"], any("Service"))
	eq(t, a["outbox"], any("http://realm.test/outbox"))
	eq(t, a["inbox"], any("http://realm.test/inbox"))
	eq(t, a["publicKey"].(map[string]any)["publicKeyPem"], any("PEM"))
}

func TestCORSPreflight(t *testing.T) {
	h := newRealm(t)
	c, _, hdr := h.do("OPTIONS", "/events", nil, map[string]string{"Origin": siteOrigin, "Access-Control-Request-Method": "POST"})
	eq(t, c, 204)
	eq(t, hdr.Get("Access-Control-Allow-Origin"), siteOrigin)
	if !strings.Contains(hdr.Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Fatal(hdr)
	}
}

type sseEvent struct {
	ID, Event string
	Data      map[string]any
}

func readEvents(t *testing.T, u string, n int, headers map[string]string) []sseEvent {
	t.Helper()
	req, _ := http.NewRequest("GET", u, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	eq(t, res.StatusCode, 200)
	sc := bufio.NewScanner(res.Body)
	var out []sseEvent
	cur := sseEvent{}
	for len(out) < n && sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if cur.Data != nil {
				out = append(out, cur)
			}
			cur = sseEvent{}
		case strings.HasPrefix(line, "id: "):
			cur.ID = line[4:]
		case strings.HasPrefix(line, "event: "):
			cur.Event = line[7:]
		case strings.HasPrefix(line, "data: "):
			_ = json.Unmarshal([]byte(line[6:]), &cur.Data)
		}
	}
	return out
}

func TestSSEStream(t *testing.T) {
	h := setup(t)
	srv := httptest.NewServer(h.h)
	defer srv.Close()
	tok := url.QueryEscape(h.sess["token"].(string))

	pubC := make(chan []sseEvent)
	privC := make(chan []sseEvent)
	go func() { pubC <- readEvents(t, srv.URL+"/stream", 2, nil) }()
	go func() {
		privC <- readEvents(t, srv.URL+"/stream?token="+tok, 3, map[string]string{"Origin": siteOrigin})
	}()
	time.Sleep(150 * time.Millisecond)
	h.send(map[string]any{"type": "arrive", "place": "hall"}, siteOrigin, "")
	h.send(map[string]any{"type": "private", "object": "diary"}, siteOrigin, "")
	h.send(map[string]any{"type": "interact", "object": "lamp"}, siteOrigin, "")

	pub := <-pubC
	eq(t, len(pub), 2)
	eq(t, pub[0].Data["type"], any("Arrive"))
	eq(t, pub[1].Data["type"], any("Interact"))
	eq(t, pub[0].Event, "activity")
	priv := <-privC
	eq(t, len(priv), 3)
	eq(t, priv[0].Event+","+priv[1].Event+","+priv[2].Event, "activity,private,activity")

	replay := readEvents(t, srv.URL+"/stream", 1, map[string]string{"Last-Event-ID": pub[0].ID})
	eq(t, replay[0].Data["type"], any("Interact"))

	req, _ := http.NewRequest("GET", srv.URL+"/stream?token="+tok, nil)
	req.Header.Set("Origin", "http://evil.test")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	eq(t, res.StatusCode, 403)
	h.realm.Close() // ends open streams so srv.Close doesn't wait
}

func TestPresenceAndMap(t *testing.T) {
	h := setup(t)
	h.realm.Portals = []PortalInfo{{ID: "ferry", Name: "Ferry", From: "http://realm.test/sites/garden/places/%2Fgate",
		TargetRealm: "http://peer.test/actor", TargetPlace: "http://peer.test/sites/pier/places/%2Fdock"}}

	_, pres := h.get("/api/presence")
	eq(t, len(pres["visitors"].([]any)), 0, "no place yet")
	eq(t, pres["connected"].(map[string]any)["garden"], any(float64(1)), "counted without announcing")

	h.send(map[string]any{"type": "arrive", "place": "/pond", "name": "Pond"}, siteOrigin, "")
	h.send(map[string]any{"type": "private", "object": "diary"}, siteOrigin, "")
	h.send(map[string]any{"type": "arrive", "place": "/about", "name": "About"}, siteOrigin, "")

	c, pres := h.get("/api/presence")
	eq(t, c, 200)
	vs := pres["visitors"].([]any)
	eq(t, len(vs), 1)
	v := vs[0].(map[string]any)
	eq(t, v["visitor"], h.sess["visitor"])
	eq(t, v["site"], any("garden"))
	pl := v["place"].(map[string]any)
	eq(t, pl["key"], any("/about"))
	eq(t, pl["name"], any("About"))
	eq(t, pl["id"], any("http://realm.test/sites/garden/places/%2Fabout"))

	c, m := h.get("/api/map")
	eq(t, c, 200)
	eq(t, m["stream"], any("http://realm.test/stream"))
	sites := m["sites"].([]any)
	eq(t, len(sites), 1)
	site := sites[0].(map[string]any)
	eq(t, site["id"], any("garden"))
	places := site["places"].([]any)
	got := map[string]map[string]any{}
	for _, p := range places {
		got[p.(map[string]any)["key"].(string)] = p.(map[string]any)
	}
	eq(t, len(got), 3, "pond, about and the portal's place")
	eq(t, got["/pond"]["name"], any("Pond"))
	eq(t, got["/pond"]["arrivals"], any(float64(1)))
	eq(t, got["/gate"]["arrivals"], any(float64(0)))
	if _, has := got["/gate"]["lastVisit"]; has {
		t.Fatal("unvisited place has lastVisit")
	}
	portals := m["portals"].([]any)
	eq(t, portals[0].(map[string]any)["targetPlace"], any("http://peer.test/sites/pier/places/%2Fdock"))
}

func TestParsePlace(t *testing.T) {
	h := newRealm(t)
	site, key, ok := h.realm.ParsePlace("http://realm.test/sites/garden/places/%2Fa%20b")
	eq(t, ok, true)
	eq(t, site, "garden")
	eq(t, key, "/a b")
	for _, bad := range []string{"http://other.test/sites/garden/places/x", "http://realm.test/sites/nope/places/x", "http://realm.test/sites/garden/objects/x"} {
		if _, _, ok := h.realm.ParsePlace(bad); ok {
			t.Fatalf("parsed %s", bad)
		}
	}
}
