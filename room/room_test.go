package room

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"fediweb/realm/config"
	"fediweb/realm/server"
	"fediweb/realm/session"
)

const origin = "http://site.test"

type fixture struct {
	t     *testing.T
	realm *server.Realm
	room  *Room
	srv   *httptest.Server
}

func setup(t *testing.T) *fixture {
	t.Helper()
	r, err := server.New(config.Config{
		BaseURL: "http://realm.test", TokenSecret: "s",
		Sites: []config.Site{{ID: "garden", Origins: []string{origin}}, {ID: "pier", Origins: []string{"http://pier.test"}}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rm := Attach(r)
	srv := httptest.NewServer(r.Handler())
	t.Cleanup(func() { r.Close(); srv.Close() })
	return &fixture{t, r, rm, srv}
}

func (f *fixture) session(site, org string) (string, string) {
	f.t.Helper()
	req, _ := http.NewRequest("POST", f.srv.URL+"/sessions", strings.NewReader(`{"siteId":"`+site+`"}`))
	req.Header.Set("Origin", org)
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 201 {
		f.t.Fatalf("session: %v %v", err, res.Status)
	}
	var b map[string]any
	_ = json.NewDecoder(res.Body).Decode(&b)
	return b["token"].(string), b["sessionId"].(string)
}

type sse struct {
	t   *testing.T
	res *http.Response
	ch  chan [2]string
}

func (f *fixture) open(tok, org string) *sse { return f.openRoom(tok, org, "") }

func (f *fixture) openRoom(tok, org, name string) *sse {
	f.t.Helper()
	req, _ := http.NewRequest("GET", f.srv.URL+"/room?token="+tok+"&name="+url.QueryEscape(name), nil)
	req.Header.Set("Origin", org)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	s := &sse{t: f.t, res: res, ch: make(chan [2]string, 64)}
	if res.StatusCode != 200 {
		return s
	}
	go func() {
		sc := bufio.NewScanner(res.Body)
		name := ""
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "event: ") {
				name = line[7:]
			} else if strings.HasPrefix(line, "data: ") {
				s.ch <- [2]string{name, line[6:]}
			}
		}
		close(s.ch)
	}()
	f.t.Cleanup(func() { res.Body.Close() })
	return s
}

func (s *sse) next(want string) map[string]any {
	s.t.Helper()
	select {
	case ev, ok := <-s.ch:
		if !ok {
			s.t.Fatalf("stream closed, wanted %s", want)
		}
		if ev[0] != want {
			s.t.Fatalf("got event %s %s, wanted %s", ev[0], ev[1], want)
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(ev[1]), &m)
		return m
	case <-time.After(2 * time.Second):
		s.t.Fatalf("no %s event", want)
	}
	return nil
}

func (s *sse) quiet() {
	s.t.Helper()
	select {
	case ev := <-s.ch:
		s.t.Fatalf("unexpected event %v", ev)
	case <-time.After(150 * time.Millisecond):
	}
}

func (f *fixture) post(path, tok, org string, body any) (int, map[string]any) {
	f.t.Helper()
	var b []byte
	if s, isStr := body.(string); isStr {
		b = []byte(s)
	} else {
		b, _ = json.Marshal(body)
	}
	req, _ := http.NewRequest("POST", f.srv.URL+path, bytes.NewReader(b))
	req.Header.Set("Origin", org)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func (f *fixture) setState(tok, id string, state any) int {
	c, _ := f.post("/room/state", tok, origin, map[string]any{"member": id, "state": state})
	return c
}

// skip reads events until one named want arrives (others in between are fine).
func (s *sse) skip(want string) map[string]any {
	s.t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev, ok := <-s.ch:
			if !ok {
				s.t.Fatalf("stream closed, wanted %s", want)
			}
			if ev[0] == want {
				var m map[string]any
				_ = json.Unmarshal([]byte(ev[1]), &m)
				return m
			}
		case <-deadline:
			s.t.Fatalf("no %s event", want)
		}
	}
}

type visitor struct {
	tok, id string
	s       *sse
}

func (f *fixture) visitor(t *testing.T) visitor {
	t.Helper()
	tok, _ := f.session("garden", origin)
	s := f.open(tok, origin)
	h := s.next("hello")
	return visitor{tok, h["you"].(map[string]any)["id"].(string), s}
}

func (f *fixture) reshardReq(v visitor, with ...string) (int, map[string]any) {
	f.t.Helper()
	return f.post("/room/reshard", v.tok, origin, map[string]any{"member": v.id, "with": with})
}

func sizes(f *fixture) []int {
	out := []int{}
	for _, s := range f.room.Shards("garden", "") {
		out = append(out, s.Size)
	}
	return out
}

func TestTwoVisitorsSeeEachOthersState(t *testing.T) {
	f := setup(t)
	clock := time.Now()
	f.room.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	tokA, _ := f.session("garden", origin)
	tokB, sidB := f.session("garden", origin)

	a := f.open(tokA, origin)
	helloA := a.next("hello")
	meA := helloA["you"].(map[string]any)
	if len(helloA["members"].([]any)) != 0 || meA["anonymous"] != true || meA["name"] == "" || helloA["room"] != "" {
		t.Fatalf("hello A: %v", helloA)
	}
	// The realm keeps whatever object the page sends, without looking inside.
	if c := f.setState(tokA, meA["id"].(string), map[string]any{"x": 3.14159, "y": 4, "place": "/core", "mood": "curious"}); c != 204 {
		t.Fatalf("state: %d", c)
	}

	// B signs in before joining: shows by fediverse display name and avatar, sees A's state.
	f.realm.Sessions.SetProfile(sidB, &session.Profile{Handle: "bea@social.test", Name: "Bea", Avatar: "https://social.test/bea.png"})
	b := f.open(tokB, origin)
	helloB := b.next("hello")
	meB := helloB["you"].(map[string]any)
	ms := helloB["members"].([]any)
	if len(ms) != 1 || ms[0].(map[string]any)["id"] != meA["id"] || ms[0].(map[string]any)["state"].(map[string]any)["x"] != 3.14159 {
		t.Fatalf("B should see A with state: %v", helloB)
	}
	join := a.next("join")
	if join["id"] != meB["id"] || join["name"] != "Bea" || join["anonymous"] != false || join["avatar"] != "https://social.test/bea.png" {
		t.Fatalf("join: %v", join)
	}
	if _, has := join["x"]; has {
		t.Fatal("members carry no coordinates of their own")
	}

	f.setState(tokA, meA["id"].(string), map[string]any{"reading": true})
	st := b.next("state")
	if st["id"] != meA["id"] || st["state"].(map[string]any)["reading"] != true || st["state"].(map[string]any)["x"] != nil {
		t.Fatalf("state replaces, not merges: %v", st)
	}
	a.quiet() // nobody hears their own state

	// B signs out: the others learn the new name with the next state.
	f.realm.Sessions.SetProfile(sidB, nil)
	f.setState(tokB, meB["id"].(string), map[string]any{})
	if up := a.next("update"); up["id"] != meB["id"] || up["anonymous"] != true || up["name"] == "Bea" || up["avatar"] != nil {
		t.Fatalf("update: %v", up)
	}
	a.next("state")

	// B leaves: A sees it, and the room forgets B.
	b.res.Body.Close()
	if lv := a.next("leave"); lv["id"] != meB["id"] {
		t.Fatalf("leave: %v", lv)
	}
	if n := len(f.room.Members("garden", "")); n != 1 {
		t.Fatalf("members after leave: %d", n)
	}
}

func TestRoomsArePerSiteAndNameAndChecked(t *testing.T) {
	f := setup(t)
	tokA, _ := f.session("garden", origin)
	tokK, _ := f.session("garden", origin)
	tokP, _ := f.session("pier", "http://pier.test")
	a := f.open(tokA, origin)
	idA := a.next("hello")["you"].(map[string]any)["id"].(string)
	p := f.open(tokP, "http://pier.test")
	if ms := p.next("hello")["members"].([]any); len(ms) != 0 {
		t.Fatalf("pier sees garden: %v", ms)
	}
	k := f.openRoom(tokK, origin, "/kitchen")
	if h := k.next("hello"); h["room"] != "/kitchen" || len(h["members"].([]any)) != 0 {
		t.Fatalf("a named room is its own: %v", h)
	}
	a.quiet()
	if n := len(f.room.Members("garden", "/kitchen")); n != 1 {
		t.Fatal(n)
	}

	// Another site's session can't use a garden member, nor can a wrong origin; bad bodies fail.
	if c, _ := f.post("/room/state", tokP, "http://pier.test", map[string]any{"member": idA, "state": map[string]any{}}); c != 404 {
		t.Fatalf("foreign state: %d", c)
	}
	if c, _ := f.post("/room/state", tokA, "http://evil.test", map[string]any{"member": idA, "state": map[string]any{}}); c != 401 {
		t.Fatalf("wrong origin: %d", c)
	}
	for body, want := range map[string]int{
		`{"member":"` + idA + `","state":[1,2]}`:                                     400,
		`{"member":"` + idA + `","state":"x"}`:                                       400,
		`{"member":"` + idA + `"}`:                                                   400,
		`{"member":"` + idA + `","state":{"s":"` + strings.Repeat("a", 1100) + `"}}`: 413,
	} {
		if c, _ := f.post("/room/state", tokA, origin, body); c != want {
			t.Fatalf("%.60s: %d, want %d", body, c, want)
		}
	}
	// No token, no room; a bad name neither.
	if s := f.open("nope", origin); s.res.StatusCode != 401 {
		t.Fatalf("no token: %d", s.res.StatusCode)
	}
	if s := f.openRoom(tokA, origin, "a b"); s.res.StatusCode != 400 {
		t.Fatalf("bad name: %d", s.res.StatusCode)
	}
}

func TestStateIsThrottled(t *testing.T) {
	f := setup(t)
	clock := time.Now()
	f.room.now = func() time.Time { return clock }
	a, b := f.visitor(t), f.visitor(t)
	a.s.next("join")
	f.setState(a.tok, a.id, map[string]any{"n": 1})
	f.setState(a.tok, a.id, map[string]any{"n": 2}) // same instant: dropped
	if st := b.s.next("state"); st["state"].(map[string]any)["n"] != 1.0 {
		t.Fatalf("first: %v", st)
	}
	b.s.quiet()
	clock = clock.Add(MinStateGap)
	f.setState(a.tok, a.id, map[string]any{"n": 3})
	if st := b.s.next("state"); st["state"].(map[string]any)["n"] != 3.0 {
		t.Fatalf("later: %v", st)
	}
}

func TestSendToOneOrEveryone(t *testing.T) {
	f := setup(t)
	clock := time.Now()
	f.room.now = func() time.Time { clock = clock.Add(time.Millisecond); return clock }
	a, b, c := f.visitor(t), f.visitor(t), f.visitor(t)
	// To one: only they get it, marked direct (e.g. a WebRTC offer).
	if code, _ := f.post("/room/send", a.tok, origin, map[string]any{"member": a.id, "to": b.id, "data": map[string]any{"sdp": "v=0"}}); code != 204 {
		t.Fatalf("send to one: %d", code)
	}
	m := b.s.skip("message")
	if m["from"] != a.id || m["direct"] != true || m["data"].(map[string]any)["sdp"] != "v=0" {
		t.Fatalf("direct: %v", m)
	}
	// To everyone else (e.g. a chat line).
	f.post("/room/send", a.tok, origin, map[string]any{"member": a.id, "data": "hello all"})
	for _, v := range []visitor{b, c} {
		if m := v.s.skip("message"); m["data"] != "hello all" || m["direct"] != nil {
			t.Fatalf("broadcast: %v", m)
		}
	}
	a.s.skip("join") // b and c
	a.s.skip("join")
	a.s.quiet()
	// As someone else: 404. To someone not in the room (or yourself): 409. Too big: 413.
	if code, _ := f.post("/room/send", c.tok, origin, map[string]any{"member": a.id, "data": 1}); code != 404 {
		t.Fatalf("as someone else: %d", code)
	}
	for _, to := range []string{"m-nobody", a.id} {
		if code, _ := f.post("/room/send", a.tok, origin, map[string]any{"member": a.id, "to": to, "data": 1}); code != 409 {
			t.Fatalf("to %s: %d", to, code)
		}
	}
	if code, _ := f.post("/room/send", a.tok, origin, map[string]any{"member": a.id, "data": strings.Repeat("x", MaxMessage+1)}); code != 413 {
		t.Fatalf("too big: %d", code)
	}
	// Rate: MessagesPerSecond over 10 s.
	var last int
	for i := range MessagesPerSecond*10 + 1 {
		last, _ = f.post("/room/send", b.tok, origin, map[string]any{"member": b.id, "to": c.id, "data": i})
	}
	if last != 429 {
		t.Fatalf("rate limit: %d", last)
	}
}

func TestShardsFillAndMergeAfterGrace(t *testing.T) {
	f := setup(t)
	clock := time.Now()
	f.room.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	var vs []visitor
	for range 12 {
		vs = append(vs, f.visitor(t))
	}
	if got := sizes(f); len(got) != 2 || got[0] != DefaultShardSize || got[1] != 3 {
		t.Fatalf("9 + 3: %v", got)
	}
	vs[9].s.skip("join") // 10 and 11 joined shard 2 after 9
	vs[9].s.skip("join")
	f.setState(vs[0].tok, vs[0].id, map[string]any{"x": 1})
	vs[9].s.quiet() // state in shard 1 doesn't reach shard 2
	if code, _ := f.post("/room/send", vs[0].tok, origin, map[string]any{"member": vs[0].id, "to": vs[9].id, "data": 1}); code != 409 {
		t.Fatalf("send across shards: %d", code)
	}

	// Five of shard 1 leave: 4 + 3 fit together, but only after the grace period.
	for _, v := range vs[1:6] {
		v.s.res.Body.Close()
	}
	time.Sleep(100 * time.Millisecond)
	if got := sizes(f); got[0] != 4 || got[1] != 3 {
		t.Fatalf("4 + 3: %v", got)
	}
	f.setState(vs[10].tok, vs[10].id, map[string]any{"talking": true})
	f.room.Rebalance() // starts the clock
	clock = clock.Add(DefaultGrace / 2)
	f.room.Rebalance()
	if got := sizes(f); len(got) != 2 {
		t.Fatalf("merged too early: %v", got)
	}
	clock = clock.Add(DefaultGrace)
	f.room.Rebalance()
	if got := sizes(f); len(got) != 1 || got[0] != 7 {
		t.Fatalf("merged: %v", got)
	}
	h := vs[10].s.skip("hello")
	if h["reshard"] != true || len(h["members"].([]any)) != 6 {
		t.Fatalf("reshard hello: %v", h)
	}
	// The ones already there see the newcomers join, state included.
	for {
		j := vs[0].s.skip("join")
		if j["id"] == vs[10].id {
			if j["state"].(map[string]any)["talking"] != true {
				t.Fatalf("state came along: %v", j)
			}
			break
		}
	}
	// And the movers can still message each other.
	if code, _ := f.post("/room/send", vs[10].tok, origin, map[string]any{"member": vs[10].id, "to": vs[11].id, "data": "hi"}); code != 204 {
		t.Fatalf("send after the merge: %d", code)
	}
}

func TestFindMorePeopleTakesAlongWhomYouName(t *testing.T) {
	f := setup(t)
	clock := time.Now()
	f.room.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	var vs []visitor
	for range 15 {
		vs = append(vs, f.visitor(t))
	}
	// 9 + 6. Nobody fits into shard 1 (full): "find more people" from shard 2 says so.
	if c, _ := f.reshardReq(vs[12]); c != 409 {
		t.Fatalf("full: %d", c)
	}
	// Four leave shard 1 (5 left). 13 and 14 are together in shard 2 (the site says so).
	for _, v := range vs[1:5] {
		v.s.res.Body.Close()
	}
	time.Sleep(100 * time.Millisecond)
	// 5 + 6 don't fit, but 14 with 13 do: they move together. A name from another shard is ignored.
	c, out := f.reshardReq(vs[14], vs[13].id, vs[0].id)
	if c != 200 || out["moved"] != 2.0 {
		t.Fatalf("reshard: %d %v", c, out)
	}
	if got := sizes(f); got[0] != 7 || got[1] != 4 {
		t.Fatalf("7 + 4: %v", got)
	}
	vs[13].s.skip("hello")
	// Shard 1 now has more people than shard 2: from shard 1, there's nowhere better.
	if c, _ := f.reshardReq(vs[0]); c != 409 {
		t.Fatalf("already the fullest: %d", c)
	}
	// From shard 2 (4 people), all of shard 2 doesn't fit into 7, one member does.
	c, out = f.reshardReq(vs[9])
	if c != 200 || out["moved"] != 1.0 {
		t.Fatalf("one member: %d %v", c, out)
	}
	if got := sizes(f); got[0] != 8 || got[1] != 3 {
		t.Fatalf("8 + 3: %v", got)
	}
}

func TestJoiningTooOftenIsRefused(t *testing.T) {
	f := setup(t)
	clock := time.Now()
	f.room.now = func() time.Time { return clock }
	watcher := f.visitor(t)
	tok, _ := f.session("garden", origin)
	for range JoinBurst { // a client rejoining in a loop
		s := f.open(tok, origin)
		s.next("hello")
		watcher.s.next("join")
		s.res.Body.Close()
		watcher.s.next("leave")
	}
	s := f.open(tok, origin)
	if s.res.StatusCode != http.StatusTooManyRequests || s.res.Header.Get("Retry-After") == "" {
		t.Fatalf("join %d: %d, Retry-After %q", JoinBurst+1, s.res.StatusCode, s.res.Header.Get("Retry-After"))
	}
	watcher.s.quiet() // nobody sees the refused join
	// Another room of the site is counted on its own; others are not affected.
	f.openRoom(tok, origin, "/kitchen").next("hello")
	f.visitor(t)
	watcher.s.next("join")
	// One more join every JoinEvery.
	clock = clock.Add(JoinEvery)
	f.open(tok, origin).next("hello")
	if s := f.open(tok, origin); s.res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second join after JoinEvery: %d", s.res.StatusCode)
	}
	// Full buckets are forgotten.
	clock = clock.Add(JoinBurst * JoinEvery)
	f.room.Rebalance()
	f.room.mu.Lock()
	n := len(f.room.joins)
	f.room.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d join buckets left", n)
	}
}
