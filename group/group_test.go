package group_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fediweb/realm/as2/eventschema"
	"fediweb/realm/config"
	"fediweb/realm/group"
	"fediweb/realm/server"
	"fediweb/realm/session"
)

const site, other = "http://hill.test", "http://pier.test"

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

type fixture struct {
	r     *server.Realm
	g     *group.Groups
	url   string
	clock time.Time
	alice *session.Profile
	bob   *session.Profile
	mod   *session.Profile
}

func setup(t *testing.T, groups ...config.Group) *fixture {
	t.Helper()
	r, err := server.New(config.Config{BaseURL: "http://realm.test", Name: "magic", Sites: []config.Site{
		{ID: "hill", Origins: []string{site}}, {ID: "pier", Origins: []string{other}}}, Groups: groups}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{r: r, g: group.Attach(r), clock: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
	f.g.SetClock(func() time.Time { return f.clock })
	srv := httptest.NewServer(r.Handler())
	t.Cleanup(func() { r.Close(); srv.Close() })
	f.url = srv.URL
	p := func(n string) *session.Profile {
		return &session.Profile{Actor: "https://social.test/users/" + n, Handle: n + "@social.test", Name: strings.ToUpper(n[:1]) + n[1:], Method: "oauth", VerifiedAt: time.Now()}
	}
	f.alice, f.bob, f.mod = p("alice"), p("bob"), p("carol")
	return f
}

func (f *fixture) sess(t *testing.T, siteID string, p *session.Profile) string {
	t.Helper()
	origin := map[string]string{"hill": site, "pier": other}[siteID]
	_, s := call(t, "POST", f.url+"/sessions", map[string]any{"siteId": siteID}, "", origin)
	if p != nil {
		f.r.Sessions.SetProfile(s["sessionId"].(string), p)
	}
	return s["token"].(string)
}

var guestbook = config.Group{ID: "hill-guestbook", Name: "Guestbook", Sites: []string{"hill"},
	Moderators: []string{"https://social.test/users/carol"}, Limits: config.GroupLimits{PerPersonDay: 5, MinGapSeconds: 20, MaxItems: 300}}

func TestNotesModerationAndOutbox(t *testing.T) {
	f := setup(t, guestbook)
	items := f.url + "/groups/hill-guestbook/items"
	tok := f.sess(t, "hill", f.alice)
	if st, _ := call(t, "POST", items, map[string]any{"type": "Data", "data": 1}, tok, site); st != 400 {
		t.Fatalf("Data in a Note group: %d", st)
	}
	if st, _ := call(t, "POST", items, map[string]any{"content": "x", "context": "no spaces"}, tok, site); st != 400 {
		t.Fatalf("bad context: %d", st)
	}
	st, it := call(t, "POST", items, map[string]any{"content": "<b>hello</b>", "context": "main"}, tok, site)
	if st != 201 || it["type"] != "Note" || it["site"] != "hill" {
		t.Fatalf("note: %d %v", st, it)
	}
	// AS2: the item, the Group actor and its outbox with the Announce of the Create.
	_, o := call(t, "GET", f.url+"/groups/hill-guestbook/items/"+it["id"].(string), nil, "", "")
	if o["type"] != "Note" || o["content"] != "<p>&lt;b&gt;hello&lt;/b&gt;</p>" || o["attributedTo"] != f.alice.Actor || o["audience"] != "http://realm.test/groups/hill-guestbook" {
		t.Fatalf("AS2 note: %v", o)
	}
	_, a := call(t, "GET", f.url+"/groups/hill-guestbook", nil, "", "")
	if a["type"] != "Group" || a["outbox"] != "http://realm.test/groups/hill-guestbook/outbox" || a["fw:write"] != "signed-in" {
		t.Fatalf("actor: %v", a)
	}
	_, ob := call(t, "GET", f.url+"/groups/hill-guestbook/outbox", nil, "", "")
	ann := ob["orderedItems"].([]any)[0].(map[string]any)
	if ann["type"] != "Announce" || ann["actor"] != a["id"] || ann["object"].(map[string]any)["type"] != "Create" {
		t.Fatalf("outbox: %v", ob)
	}
	if st, _ := call(t, "POST", f.url+"/groups/hill-guestbook/inbox", map[string]any{"type": "Create"}, "", ""); st != 501 {
		t.Fatalf("inbox: %d", st)
	}
	// A moderator removes anyone's item; the Delete is announced.
	if st, _ := call(t, "DELETE", items+"/"+it["id"].(string), nil, f.sess(t, "hill", f.mod), site); st != 200 {
		t.Fatalf("moderator removes: %d", st)
	}
	_, ob = call(t, "GET", f.url+"/groups/hill-guestbook/outbox", nil, "", "")
	if d := ob["orderedItems"].([]any)[0].(map[string]any)["object"].(map[string]any); d["type"] != "Delete" || d["actor"] != f.mod.Actor {
		t.Fatalf("delete announced: %v", d)
	}
	// Per-day limit: 5, every 20 s.
	for range 5 {
		f.clock = f.clock.Add(21 * time.Second)
		call(t, "POST", items, map[string]any{"content": "n"}, tok, site)
	}
	f.clock = f.clock.Add(time.Hour)
	if st, out := call(t, "POST", items, map[string]any{"content": "more"}, tok, site); st != 429 || !strings.Contains(out["error"].(string), "today") {
		t.Fatalf("over the day: %d %v", st, out)
	}
	f.clock = f.clock.Add(24 * time.Hour)
	if st, _ := call(t, "POST", items, map[string]any{"content": "next day"}, tok, site); st != 201 {
		t.Fatalf("next day: %d", st)
	}
}

func TestDataByKeyAndMaxItems(t *testing.T) {
	f := setup(t, config.Group{ID: "scores", Sites: []string{"*"}, Kinds: []string{"Data"}, Limits: config.GroupLimits{MaxItems: 3, MaxData: 64}})
	items := f.url + "/groups/scores/items"
	tok := f.sess(t, "pier", f.alice)
	if st, _ := call(t, "POST", items, map[string]any{"type": "Note", "content": "hi"}, tok, other); st != 400 {
		t.Fatalf("Note in a Data group: %d", st)
	}
	if st, _ := call(t, "POST", items, map[string]any{"type": "Data", "data": strings.Repeat("x", 80)}, tok, other); st != 400 {
		t.Fatalf("too big: %d", st)
	}
	if st, _ := call(t, "POST", items, map[string]any{"type": "Data", "data": nil}, tok, other); st != 400 {
		t.Fatalf("null: %d", st)
	}
	st, a := call(t, "POST", items, map[string]any{"type": "Data", "data": map[string]any{"ms": 900}, "context": "race", "key": "best"}, tok, other)
	if st != 201 {
		t.Fatalf("first: %d %v", st, a)
	}
	f.clock = f.clock.Add(3 * time.Second)
	st, b := call(t, "POST", items, map[string]any{"type": "Data", "data": map[string]any{"ms": 800}, "context": "race", "key": "best"}, tok, other)
	if st != 200 || b["id"] != a["id"] || b["updated"] == nil || b["data"].(map[string]any)["ms"] != float64(800) {
		t.Fatalf("update by key: %d %v", st, b)
	}
	// Bob's "best" is his own; another context is another item.
	call(t, "POST", items, map[string]any{"type": "Data", "data": map[string]any{"ms": 700}, "context": "race", "key": "best"}, f.sess(t, "hill", f.bob), site)
	_, l := call(t, "GET", items+"?context=race", nil, "", "")
	if err := eventschema.Validate("GroupItemsResponse", l); err != nil {
		t.Fatalf("schema: %v", err)
	}
	if l["total"] != float64(2) {
		t.Fatalf("two scores: %v", l)
	}
	if _, l := call(t, "GET", items+"?author=alice@social.test", nil, "", ""); l["total"] != float64(1) {
		t.Fatalf("by author: %v", l)
	}
	// maxItems 3: the oldest goes.
	for i := range 2 {
		f.clock = f.clock.Add(3 * time.Second)
		call(t, "POST", items, map[string]any{"type": "Data", "data": i, "context": "votes"}, tok, other)
	}
	_, l = call(t, "GET", items, nil, "", "")
	if l["total"] != float64(3) {
		t.Fatalf("capped at 3: %v", l)
	}
	for _, it := range l["items"].([]any) {
		if it.(map[string]any)["id"] == a["id"] {
			t.Fatal("alice's best (the oldest change) should be gone")
		}
	}
	f.g.RemoveActor(f.bob.Actor)
	if _, l := call(t, "GET", items+"?context=race", nil, "", ""); l["total"] != float64(0) {
		t.Fatalf("bob removed: %v", l)
	}
}

func TestRealmVisibility(t *testing.T) {
	f := setup(t, config.Group{ID: "lamp", Sites: []string{"hill"}, Kinds: []string{"Data"}, Visibility: "realm"})
	for _, p := range []string{"", "/items", "/outbox"} {
		if st, _ := call(t, "GET", f.url+"/groups/lamp"+p, nil, "", ""); st != 401 {
			t.Fatalf("anonymous read of %q: %d", p, st)
		}
	}
	if st, _ := call(t, "GET", f.url+"/groups/lamp/items", nil, f.sess(t, "pier", nil), other); st != 403 {
		t.Fatalf("other site reads: %d", st)
	}
	if st, _ := call(t, "GET", f.url+"/groups/lamp/items", nil, f.sess(t, "hill", nil), site); st != 200 {
		t.Fatalf("own site reads: %d", st)
	}
	if _, idx := call(t, "GET", f.url+"/groups", nil, "", ""); len(idx["groups"].([]any)) != 0 {
		t.Fatalf("realm groups aren't listed: %v", idx)
	}
}

func TestStream(t *testing.T) {
	f := setup(t, guestbook)
	req, _ := http.NewRequest("GET", f.url+"/groups/hill-guestbook/stream?context=main", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	lines := make(chan string, 32)
	go func() {
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	next := func(prefix string) string {
		t.Helper()
		for {
			select {
			case l := <-lines:
				if strings.HasPrefix(l, prefix) {
					return l
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("no %q", prefix)
			}
		}
	}
	next(": connected")
	tok := f.sess(t, "hill", f.alice)
	call(t, "POST", f.url+"/groups/hill-guestbook/items", map[string]any{"content": "elsewhere", "context": "other"}, tok, site)
	f.clock = f.clock.Add(time.Minute)
	_, it := call(t, "POST", f.url+"/groups/hill-guestbook/items", map[string]any{"content": "here", "context": "main"}, tok, site)
	if ev := next("event:"); ev != "event: item" {
		t.Fatal(ev)
	}
	if d := next("data:"); !strings.Contains(d, `"here"`) {
		t.Fatalf("only context main: %s", d)
	}
	call(t, "DELETE", f.url+"/groups/hill-guestbook/items/"+it["id"].(string), nil, tok, site)
	if ev := next("event:"); ev != "event: remove" {
		t.Fatal(ev)
	}
}

func TestConfig(t *testing.T) {
	sites := []config.Site{{ID: "hill", Origins: []string{site}}}
	for _, g := range []config.Group{
		{ID: "x", Sites: []string{"nowhere"}},
		{ID: "x"},
		{ID: "X y", Sites: []string{"hill"}},
		{ID: "x", Sites: []string{"hill"}, Kinds: []string{"Image"}},
		{ID: "x", Sites: []string{"hill"}, Visibility: "secret"},
		{ID: "x", Sites: []string{"hill"}, Moderators: []string{"carol@social.test"}},
	} {
		c := config.Config{Sites: sites, Groups: []config.Group{g}}
		if err := c.Normalize(); err == nil {
			t.Errorf("%+v should fail", g)
		}
	}
	c := config.Config{Sites: sites, Groups: []config.Group{{ID: "x", Sites: []string{"*"}}}}
	if err := c.Normalize(); err != nil || c.Groups[0].Kinds[0] != "Note" || c.Groups[0].Limits.MaxText != 500 || c.Groups[0].Visibility != "public" {
		t.Fatalf("defaults: %v %+v", err, c.Groups[0])
	}
}
