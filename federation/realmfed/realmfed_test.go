package realmfed_test

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"

	"fediweb/realm/config"
	"fediweb/realm/federation/realmfed"
	"fediweb/realm/server"
)

const siteA, siteB = "http://meadow-site.test", "http://harbor-site.test"

type node struct {
	base  string
	realm *server.Realm
}

func start(t *testing.T, name, site, origin string, l net.Listener, base string, fc realmfed.Config) node {
	cfg := config.Config{BaseURL: base, Name: name, Sites: []config.Site{{ID: site, Name: name, Origins: []string{origin}}}}
	r, err := server.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	fc.DataDir = t.TempDir()
	if _, err := realmfed.Attach(r, fc); err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: r.Handler()}
	go srv.Serve(l)
	t.Cleanup(func() { r.Close(); srv.Close() })
	return node{base, r}
}

func call(t *testing.T, method, u string, body any, token, origin string) (int, map[string]any) {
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
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var m map[string]any
	json.NewDecoder(res.Body).Decode(&m)
	return res.StatusCode, m
}

func inRecent(t *testing.T, base, id string) map[string]any {
	_, m := call(t, "GET", base+"/api/recent?limit=50", nil, "", "")
	for _, i := range m["items"].([]any) {
		it := i.(map[string]any)
		if it["activity"].(map[string]any)["id"] == id {
			return it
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

func TestTwoRealmServersWithPortal(t *testing.T) {
	la, _ := net.Listen("tcp", "127.0.0.1:0")
	lb, _ := net.Listen("tcp", "127.0.0.1:0")
	A, B := "http://"+la.Addr().String(), "http://"+lb.Addr().String()
	portal := realmfed.PortalConfig{ID: "ferry", Name: "Ferry to Harbor", TargetRealm: B + "/actor",
		TargetPlace: B + "/sites/harbor-site/places/pier", TargetSite: siteB + "/", TargetName: "Pier"}
	portal.From.Site, portal.From.Place = "meadow-site", "/gate"
	a := start(t, "meadow", "meadow-site", siteA, la, A, realmfed.Config{Peers: []string{B + "/actor"}, Portals: []realmfed.PortalConfig{portal}})
	start(t, "harbor", "harbor-site", siteB, lb, B, realmfed.Config{Peers: []string{A + "/actor"},
		PlaceNames: map[string]string{B + "/sites/harbor-site/places/pier": "Pier"}})

	// actor + webfinger
	_, actor := call(t, "GET", A+"/actor", nil, "", "")
	if actor["inbox"] != A+"/inbox" || actor["publicKey"] == nil {
		t.Fatalf("actor missing federation fields: %v", actor)
	}
	u, _ := url.Parse(A)
	if st, wf := call(t, "GET", A+"/.well-known/webfinger?resource=acct:meadow@"+u.Host, nil, "", ""); st != 200 || wf["subject"] == nil {
		t.Fatalf("webfinger: %d %v", st, wf)
	}

	st, s := call(t, "POST", A+"/sessions", map[string]any{"siteId": "meadow-site"}, "", siteA)
	if st != 201 {
		t.Fatalf("session: %d %v", st, s)
	}
	tok := s["token"].(string)
	if st, _ := call(t, "POST", A+"/events", map[string]any{"type": "arrive", "place": "/gate", "name": "Ferry Gate"}, tok, siteA); st != 202 {
		t.Fatalf("arrive: %d", st)
	}
	_, priv := call(t, "POST", A+"/events", map[string]any{"type": "private", "object": "diary"}, tok, siteA)

	if st, _ := call(t, "POST", A+"/portal/ferry/enter", map[string]any{}, "", siteA); st != 401 {
		t.Fatalf("portal without token: %d", st)
	}
	st, enter := call(t, "POST", A+"/portal/ferry/enter", map[string]any{}, tok, siteA)
	if st != 200 {
		t.Fatalf("enter: %d %v", st, enter)
	}
	travel := enter["travel"].(map[string]any)
	if travel["origin"].(map[string]any)["name"] != "Ferry Gate" || travel["target"].(map[string]any)["name"] != "Pier" {
		t.Fatalf("travel names: %v", travel)
	}
	dest, _ := url.Parse(enter["url"].(string))
	q, _ := url.ParseQuery(dest.Fragment)

	st, arr := call(t, "POST", B+"/portal/arrive", map[string]any{"token": q.Get("handoff")}, "", siteB)
	if st != 200 || arr["token"] == nil {
		t.Fatalf("arrive via portal: %d %v", st, arr)
	}
	arrive := arr["arrive"].(map[string]any)
	if arrive["inReplyTo"] != travel["id"] || arrive["origin"].(map[string]any)["realmName"] != "meadow" {
		t.Fatalf("bad arrive %v", arrive)
	}
	// The visitor is a new anonymous id on Harbor but keeps their pseudonym.
	if arr["visitor"] == s["visitor"] || arr["nick"] != s["nick"] || arrive["actor"].(map[string]any)["name"] != s["nick"] {
		t.Fatalf("pseudonym should cross the portal: %v %v vs %v", arr["nick"], arrive["actor"], s["nick"])
	}
	if want := s["nick"].(string) + ", an anonymous visitor, arrived at Pier (harbor) from Ferry Gate (meadow)"; arrive["summary"] != want {
		t.Fatalf("summary %q, want %q", arrive["summary"], want)
	}
	// the new Harbor session works with the realm server's own API
	if st, _ := call(t, "POST", B+"/events", map[string]any{"type": "arrive", "place": "/lighthouse"}, arr["token"].(string), siteB); st != 202 {
		t.Fatalf("event with handoff session: %d", st)
	}

	waitFor(t, "Travel at Harbor", func() bool {
		it := inRecent(t, B, travel["id"].(string))
		return it != nil && it["sourceName"] == "meadow"
	})
	waitFor(t, "Arrive at Meadow", func() bool { return inRecent(t, A, arrive["id"].(string)) != nil })
	time.Sleep(200 * time.Millisecond)
	if inRecent(t, B, priv["id"].(string)) != nil {
		t.Fatal("private interaction was federated")
	}
	if it, ok := a.realm.Store.Get(arrive["id"].(string)); !ok || it.ReceivedFrom != B+"/actor" {
		t.Fatalf("received activity not marked: %+v", it)
	}
	// presence: the portal visitor is at Harbor's lighthouse now, not at Meadow's gate
	_, pres := call(t, "GET", A+"/api/presence", nil, "", "")
	if n := len(pres["visitors"].([]any)); n != 0 {
		t.Fatalf("traveller still present at Meadow: %v", pres)
	}
	_, pres = call(t, "GET", B+"/api/presence", nil, "", "")
	if vs := pres["visitors"].([]any); len(vs) != 1 || vs[0].(map[string]any)["place"].(map[string]any)["key"] != "/lighthouse" {
		t.Fatalf("Harbor presence: %v", pres)
	}
	// map: portal and its named origin place
	_, m := call(t, "GET", A+"/api/map", nil, "", "")
	ps := m["portals"].([]any)
	if len(ps) != 1 || ps[0].(map[string]any)["targetPlace"] != B+"/sites/harbor-site/places/pier" {
		t.Fatalf("map portals: %v", m)
	}
	if peers := m["peers"].([]any); len(peers) != 1 || peers[0].(map[string]any)["base"] != B || peers[0].(map[string]any)["actor"] != B+"/actor" {
		t.Fatalf("map peers: %v", m["peers"])
	}
	places := m["sites"].([]any)[0].(map[string]any)["places"].([]any)
	if len(places) != 1 || places[0].(map[string]any)["name"] != "Ferry Gate" {
		t.Fatalf("map places: %v", places)
	}
	// received activities are not in the local outbox
	_, page := call(t, "GET", A+"/outbox?page=1", nil, "", "")
	for _, x := range page["orderedItems"].([]any) {
		if x.(map[string]any)["id"] == arrive["id"] {
			t.Fatal("peer activity leaked into the outbox")
		}
	}
}
