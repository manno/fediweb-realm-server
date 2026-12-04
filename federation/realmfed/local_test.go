package realmfed_test

import (
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"fediweb/realm/as2/eventschema"
	"fediweb/realm/config"
	"fediweb/realm/federation/realmfed"
	"fediweb/realm/server"
)

// One realm, two sites on different origins, portals both ways with the same id: no peers,
// no remote key fetch, and the visitor keeps their anonymous id.
func TestLocalPortalBetweenSitesOfOneRealm(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	base := "http://" + l.Addr().String()
	cfg := config.Config{BaseURL: base, Name: "magic",
		Sites: []config.Site{
			{ID: "meadow-site", Name: "Meadow", Origins: []string{siteA}, URL: siteA + "/"},
			{ID: "harbor-site", Name: "Harbor", Origins: []string{siteB}, URL: siteB + "/"},
		},
		Portals: []config.Portal{
			{ID: "ferry", Name: "Ferry to Harbor", From: config.PlaceRef{Site: "meadow-site", Place: "/gate", Name: "Ferry gate"},
				To: config.PlaceRef{Site: "harbor-site", Place: "/pier", Name: "Pier"}},
			{ID: "ferry", Name: "Ferry to Meadow", From: config.PlaceRef{Site: "harbor-site", Place: "/pier"},
				To: config.PlaceRef{Site: "meadow-site", Place: "/gate"}},
		},
	}
	r, err := server.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := realmfed.Attach(r, realmfed.Config{DataDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: r.Handler()}
	go srv.Serve(l)
	t.Cleanup(func() { r.Close(); srv.Close() })

	_, s := call(t, "POST", base+"/sessions", map[string]any{"siteId": "meadow-site"}, "", siteA)
	tok := s["token"].(string)
	call(t, "POST", base+"/events", map[string]any{"type": "arrive", "place": "/gate"}, tok, siteA)

	st, enter := call(t, "POST", base+"/portal/ferry/enter", map[string]any{}, tok, siteA)
	if st != 200 {
		t.Fatalf("enter: %d %v", st, enter)
	}
	travel := enter["travel"].(map[string]any)
	if travel["target"].(map[string]any)["name"] != "Pier" || !strings.HasPrefix(enter["url"].(string), siteB+"/#handoff=") {
		t.Fatalf("travel %v url %v", travel, enter["url"])
	}
	nick := s["nick"].(string)
	if got := travel["summary"]; got != nick+", an anonymous visitor, stepped through a portal from Ferry gate to Pier" {
		t.Fatalf("summary %q", got)
	}
	dest, _ := url.Parse(enter["url"].(string))
	q, _ := url.ParseQuery(dest.Fragment)

	// A page on an origin the harbor site didn't register can't redeem it.
	if st, _ := call(t, "POST", base+"/portal/arrive", map[string]any{"token": q.Get("handoff")}, "", "http://evil.test"); st != 403 {
		t.Fatalf("arrive from an unregistered origin: %d", st)
	}
	_, s2 := call(t, "POST", base+"/sessions", map[string]any{"siteId": "meadow-site"}, "", siteA)
	call(t, "POST", base+"/events", map[string]any{"type": "arrive", "place": "/gate"}, s2["token"].(string), siteA)
	_, enter2 := call(t, "POST", base+"/portal/ferry/enter", map[string]any{}, s2["token"].(string), siteA)
	dest2, _ := url.Parse(enter2["url"].(string))
	q2, _ := url.ParseQuery(dest2.Fragment)

	st, arr := call(t, "POST", base+"/portal/arrive", map[string]any{"token": q2.Get("handoff")}, "", siteB)
	if st != 200 {
		t.Fatalf("arrive: %d %v", st, arr)
	}
	if arr["visitor"] != s2["visitor"] || arr["siteId"] != "harbor-site" {
		t.Fatalf("visitor should be kept: %v vs %v", arr["visitor"], s2["visitor"])
	}
	if st, _ := call(t, "POST", base+"/portal/arrive", map[string]any{"token": q2.Get("handoff")}, "", siteB); st != 409 {
		t.Fatalf("second use: %d", st)
	}
	arrive := arr["arrive"].(map[string]any)
	if arrive["summary"] != s2["nick"].(string)+", an anonymous visitor, arrived at Pier from Ferry gate" || arr["nick"] != s2["nick"] {
		t.Fatalf("arrive summary %q", arrive["summary"])
	}
	htok := arr["token"].(string)
	if st, _ := call(t, "POST", base+"/events", map[string]any{"type": "arrive", "place": "/pier"}, htok, siteB); st != 202 {
		t.Fatalf("harbor event: %d", st)
	}
	// The way back uses the harbor site's "ferry".
	st, back := call(t, "POST", base+"/portal/ferry/enter", map[string]any{}, htok, siteB)
	if st != 200 || !strings.HasPrefix(back["url"].(string), siteA+"/#handoff=") {
		t.Fatalf("back: %d %v", st, back)
	}

	_, m := call(t, "GET", base+"/api/map", nil, "", "")
	_, recent := call(t, "GET", base+"/api/recent?limit=50", nil, "", "")
	for def, v := range map[string]any{"TravelActivity": travel, "ArriveActivity": arrive, "MapResponse": m, "RecentResponse": recent} {
		b, _ := json.Marshal(v)
		if err := eventschema.Validate(def, b); err != nil {
			t.Errorf("%s does not match the schema: %v\n%s", def, err, b)
		}
	}
	if ps := m["portals"].([]any); len(ps) != 2 || ps[0].(map[string]any)["targetRealm"] != base+"/actor" {
		t.Fatalf("map portals: %v", ps)
	}
}
