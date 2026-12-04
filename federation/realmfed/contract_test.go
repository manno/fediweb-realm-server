package realmfed_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"fediweb/realm/as2/eventschema"
	"fediweb/realm/federation/realmfed"
)

// samples collects every JSON document the realms emit during the contract test, keyed by
// the schema definition it must satisfy.
type samples struct {
	mu   sync.Mutex
	defs map[string][]json.RawMessage
}

func (s *samples) add(def string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.defs[def] = append(s.defs[def], b)
}

type sseEvent struct {
	Event string
	Data  json.RawMessage
}

// sse reads an event stream in the background until the test ends.
func sse(t *testing.T, u, origin string) func() []sseEvent {
	t.Helper()
	req, _ := http.NewRequest("GET", u, nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 {
		t.Fatalf("GET %s: %d", u, res.StatusCode)
	}
	t.Cleanup(func() { res.Body.Close() })
	var mu sync.Mutex
	var got []sseEvent
	go func() {
		sc := bufio.NewScanner(res.Body)
		cur := sseEvent{Event: "message"}
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if cur.Data != nil {
					mu.Lock()
					got = append(got, cur)
					mu.Unlock()
				}
				cur = sseEvent{Event: "message"}
			case strings.HasPrefix(line, "event: "):
				cur.Event = line[7:]
			case strings.HasPrefix(line, "data: "):
				cur.Data = json.RawMessage(line[6:])
			}
		}
	}()
	return func() []sseEvent {
		mu.Lock()
		defer mu.Unlock()
		return append([]sseEvent(nil), got...)
	}
}

// TestEmittedEventsMatchSchema drives two federated realms through every event type and
// validates what they actually put on the wire against fediweb-realm-sdk/events.schema.json.
// With FEDIWEB_SAMPLES_OUT=<dir> it also writes the documents to <dir>/realm-events.json,
// which fediweb-realm-viewer tests against (make schema-samples in fediweb-dev).
func TestEmittedEventsMatchSchema(t *testing.T) {
	la, _ := net.Listen("tcp", "127.0.0.1:0")
	lb, _ := net.Listen("tcp", "127.0.0.1:0")
	A, B := "http://"+la.Addr().String(), "http://"+lb.Addr().String()
	portal := realmfed.PortalConfig{ID: "ferry", Name: "Ferry to Harbor", TargetRealm: B + "/actor",
		TargetPlace: B + "/sites/harbor-site/places/pier", TargetSite: siteB + "/", TargetName: "Pier"}
	portal.From.Site, portal.From.Place = "meadow-site", "/gate"
	start(t, "meadow", "meadow-site", siteA, la, A, realmfed.Config{Peers: []string{B + "/actor"}, Portals: []realmfed.PortalConfig{portal}})
	start(t, "harbor", "harbor-site", siteB, lb, B, realmfed.Config{Peers: []string{A + "/actor"},
		PlaceNames: map[string]string{B + "/sites/harbor-site/places/pier": "Pier"}})

	s := &samples{defs: map[string][]json.RawMessage{}}

	_, sess := call(t, "POST", A+"/sessions", map[string]any{"siteId": "meadow-site"}, "", siteA)
	tok := sess["token"].(string)
	streamA := sse(t, A+"/stream?token="+url.QueryEscape(tok), siteA)
	publicB := sse(t, B+"/stream", "")
	recentA := sse(t, A+"/api/recent/stream", "")
	recentB := sse(t, B+"/api/recent/stream", "")

	events := []map[string]any{
		{"type": "arrive", "place": "/meadow"},
		{"type": "interact", "object": "guestbook", "action": "sign", "name": "Guestbook"},
		{"type": "private", "object": "diary", "action": "read", "name": "Diary"},
		{"type": "interact", "object": "bench"},
		{"type": "arrive", "place": "/gate", "name": "Ferry Gate"},
	}
	for _, ev := range events {
		s.add("ClientEvent", ev)
		if st, body := call(t, "POST", A+"/events", ev, tok, siteA); st != 202 {
			t.Fatalf("POST /events %v: %d %v", ev, st, body)
		}
	}

	st, enter := call(t, "POST", A+"/portal/ferry/enter", map[string]any{}, tok, siteA)
	if st != 200 {
		t.Fatalf("enter: %d %v", st, enter)
	}
	s.add("TravelActivity", enter["travel"])
	dest, _ := url.Parse(enter["url"].(string))
	q, _ := url.ParseQuery(dest.Fragment)
	st, arr := call(t, "POST", B+"/portal/arrive", map[string]any{"token": q.Get("handoff")}, "", siteB)
	if st != 200 {
		t.Fatalf("portal arrive: %d %v", st, arr)
	}
	s.add("ArriveActivity", arr["arrive"])
	for _, ev := range []map[string]any{
		{"type": "arrive", "place": "/lighthouse", "name": "Lighthouse"},
		{"type": "interact", "object": "lantern", "action": "toggle", "place": "/lighthouse"},
	} {
		s.add("ClientEvent", ev)
		if st, _ := call(t, "POST", B+"/events", ev, arr["token"].(string), siteB); st != 202 {
			t.Fatalf("POST /events at harbor: %d", st)
		}
	}

	// local public: 4 + Travel at A; the portal Arrive and 2 events at B
	waitFor(t, "A's stream", func() bool { return len(streamA()) >= 6 })
	waitFor(t, "B's public stream", func() bool { return len(publicB()) >= 3 })
	waitFor(t, "federated feeds", func() bool { return len(recentA()) >= 7 && len(recentB()) >= 7 })

	kinds := map[string]bool{}
	for _, e := range streamA() {
		kinds[e.Event] = true
		s.add("RealmActivity", e.Data)
	}
	if !kinds["activity"] || !kinds["private"] {
		t.Fatalf("expected activity and private SSE events, got %v", kinds)
	}
	for _, e := range publicB() {
		s.add("RealmActivity", e.Data)
	}
	for _, e := range append(recentA(), recentB()...) {
		s.add("FeedItem", e.Data)
	}

	for _, base := range []string{A, B} {
		_, coll := call(t, "GET", base+"/outbox", nil, "", "")
		s.add("OutboxCollection", coll)
		for next, _ := coll["first"].(string); next != ""; {
			_, page := call(t, "GET", next, nil, "", "")
			s.add("OutboxPage", page)
			next, _ = page["next"].(string)
		}
		_, recent := call(t, "GET", base+"/api/recent?limit=50", nil, "", "")
		s.add("RecentResponse", recent)
		_, pres := call(t, "GET", base+"/api/presence", nil, "", "")
		s.add("PresenceResponse", pres)
		_, m := call(t, "GET", base+"/api/map", nil, "", "")
		s.add("MapResponse", m)
	}

	n := 0
	for def, docs := range s.defs {
		for i, d := range docs {
			n++
			if err := eventschema.Validate(def, d); err != nil {
				t.Errorf("%s #%d does not match the schema:\n%s\n%v", def, i, d, err)
			}
		}
	}
	t.Logf("validated %d documents against %d definitions", n, len(s.defs))

	if dir := os.Getenv("FEDIWEB_SAMPLES_OUT"); dir != "" {
		b, _ := json.MarshalIndent(s.defs, "", "  ")
		out := filepath.Join(dir, "realm-events.json")
		if err := os.WriteFile(out, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(os.Stderr, "wrote %s\n", out)
	}
}
