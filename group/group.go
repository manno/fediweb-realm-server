// Package group is the realm's persistent shared data: groups that sites of the realm read
// and write together, e.g. a guestbook, a leaderboard, a lamp's last state, a vote
// (docs/realm-boundaries.md, "Groups").
//
// A group is an ActivityPub Group actor, in the shape Lemmy and FEP-1b12 use: a write is a
// Create (or Update, or Delete) by the visitor's fediverse actor, sent to the group; the group
// checks it and Announces what it accepts in its outbox. Groups are fixed in the realm config
// (config.Group) with their limits. Only visitors signed in with a fediverse account write, so
// every item has an account behind it that can be blocked; anonymous visitors only read.
//
// Items have a context (a page, a book, a topic; the realm doesn't interpret it) and are
//   - Note: text, at most limits.maxText characters;
//   - Data: opaque JSON, at most limits.maxData bytes, with an optional key. A write with the
//     same author, context and key replaces that item (an Update), so it can hold "my best
//     time" or "my vote".
//
// For browsers (bearer session token of one of the group's sites, from that site's origin):
//
//	GET    /groups                              the realm's public groups
//	GET    /groups/{id}/items?context=&limit=   {items: [...]}, newest first
//	POST   /groups/{id}/items {type, content | data, context, key?}   signed in only
//	DELETE /groups/{id}/items/{item}            the author, or a moderator of the group
//	GET    /groups/{id}/stream?context=         SSE: item (new or changed), remove {id}
//
// ActivityPub (application/activity+json): GET /groups/{id} (the Group actor), /outbox,
// /followers, /items/{item}, /posts/{item}. With federation on, a public group is a fediverse
// account (@<id, - as _>@<realm host>, its own key): POST /inbox takes Follow and Undo, and
// followers get each new Note as a post by the group naming its author (/posts/{item}), and a
// Delete when it goes. Writes from other realms (vouched for by their realm) come later.
//
// A group with visibility "realm" needs a session token of one of its sites for every read,
// including the AS2 documents. In memory, like everything else in the realm (PostgreSQL later).
package group

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"maps"
	"slices"

	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"fediweb/realm/as2"
	"fediweb/realm/config"
	"fediweb/realm/server"
	"fediweb/realm/session"
)

const (
	apJSON    = "application/activity+json; charset=utf-8"
	outboxMax = 500 // Announces kept per group
	listMax   = 100
)

// Author is the fediverse account behind an item. Names are public (visitor-identity.md).
type Author struct {
	Actor  string `json:"actor"`
	Name   string `json:"name"`
	Handle string `json:"handle"`
	Avatar string `json:"avatar,omitempty"`
	URL    string `json:"url,omitempty"`
}

// Item is one Note or Data item of a group, as browsers see it.
type Item struct {
	ID        string          `json:"id"`
	URI       string          `json:"uri"`
	Group     string          `json:"group"`
	Type      string          `json:"type"` // Note | Data
	Context   string          `json:"context"`
	Content   string          `json:"content,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
	Key       string          `json:"key,omitempty"`
	Site      string          `json:"site"` // written from a page of this site
	Author    Author          `json:"author"`
	Published time.Time       `json:"published"`
	Updated   *time.Time      `json:"updated,omitempty"`
}

type entry struct {
	seq      int64
	activity map[string]any
}

type state struct {
	cfg    config.Group
	items  []*Item // oldest change first
	outbox []entry // oldest first
	seq    int64
	writes map[string][]time.Time // actor -> recent writes
	subs   map[*sub]struct{}
	fed    server.FediActor // nil: the group isn't followable (no federation, or visibility realm)
}

type sub struct {
	context string // "" with all = every context
	all     bool
	ch      chan event
	gone    chan struct{}
	once    sync.Once
}

type event struct {
	name string
	data any
}

// Groups serves the realm's configured groups.
type Groups struct {
	realm  *server.Realm
	mu     sync.Mutex
	groups map[string]*state
	now    func() time.Time
}

var (
	contextRe = regexp.MustCompile(`^[A-Za-z0-9._~/:-]{0,80}$`)
	keyRe     = regexp.MustCompile(`^[A-Za-z0-9._~/:-]{1,80}$`)
)

// Attach mounts the group routes on the realm.
func Attach(r *server.Realm) *Groups {
	g := &Groups{realm: r, groups: map[string]*state{}, now: time.Now}
	for _, c := range r.Config.Groups {
		st := &state{cfg: c, writes: map[string][]time.Time{}, subs: map[*sub]struct{}{}}
		// A public group is a fediverse account others can follow: @<id with _>@<realm host>.
		if r.Fediverse != nil && c.Visibility == "public" {
			a, err := r.Fediverse.AddActor(g.uri(c.ID), strings.ReplaceAll(c.ID, "-", "_"), "group-"+c.ID)
			if err != nil {
				r.Log.Warn("group not followable", "group", c.ID, "err", err)
			} else {
				st.fed = a
			}
		}
		g.groups[c.ID] = st
	}
	m := r.Mux
	m.HandleFunc("GET /groups", g.index)
	m.HandleFunc("GET /groups/{id}", g.actor)
	m.HandleFunc("GET /groups/{id}/outbox", g.outbox)
	m.HandleFunc("GET /groups/{id}/followers", g.followers)
	m.HandleFunc("POST /groups/{id}/inbox", g.inbox)
	m.HandleFunc("GET /groups/{id}/items", g.list)
	m.HandleFunc("POST /groups/{id}/items", g.add)
	m.HandleFunc("GET /groups/{id}/items/{item}", g.object)
	m.HandleFunc("GET /groups/{id}/posts/{item}", g.post)
	m.HandleFunc("DELETE /groups/{id}/items/{item}", g.remove)
	m.HandleFunc("GET /groups/{id}/stream", g.stream)
	return g
}

// SetClock replaces time.Now (tests).
func (g *Groups) SetClock(now func() time.Time) { g.now = now }

func (g *Groups) uri(id string, rest ...string) string {
	return g.realm.Config.BaseURL + "/groups/" + id + strings.Join(rest, "")
}

// find looks the group up and checks read access: a "realm" group needs a session of one of
// its sites.
func (g *Groups) find(w http.ResponseWriter, req *http.Request) (*state, bool) {
	st, ok := g.groups[req.PathValue("id")]
	if !ok {
		fail(w, 404, "no such group")
		return nil, false
	}
	if st.cfg.Visibility == "realm" {
		s, err := g.realm.SessionFromRequest(req)
		if err != nil {
			failAuth(w, err)
			return nil, false
		}
		if !st.cfg.AllowsSite(s.SiteID) {
			fail(w, 403, "this group is for pages of other sites")
			return nil, false
		}
	}
	return st, true
}

// ---- reads ----------------------------------------------------------------------

func (g *Groups) index(w http.ResponseWriter, _ *http.Request) {
	out := []map[string]any{}
	for _, c := range g.realm.Config.Groups {
		if c.Visibility != "public" {
			continue
		}
		out = append(out, map[string]any{"id": c.ID, "uri": g.uri(c.ID), "name": c.Name, "summary": c.Summary,
			"sites": c.Sites, "kinds": c.Kinds, "visibility": c.Visibility})
	}
	writeJSON(w, 200, "", map[string]any{"groups": out})
}

func (g *Groups) actor(w http.ResponseWriter, req *http.Request) {
	st, ok := g.find(w, req)
	if !ok {
		return
	}
	c := st.cfg
	ctx := as2.Context(g.realm.Config.ExtensionNamespace)
	a := map[string]any{
		"@context":          append([]any{ctx[0], "https://w3id.org/security/v1"}, ctx[1:]...),
		"id":                g.uri(c.ID),
		"type":              "Group",
		"preferredUsername": c.ID,
		"name":              c.Name,
		"inbox":             g.uri(c.ID, "/inbox"),
		"outbox":            g.uri(c.ID, "/outbox"),
		"followers":         g.uri(c.ID, "/followers"),
		"attributedTo":      g.realm.URIs.Actor(),
		"fw:sites":          c.Sites,
		"fw:kinds":          c.Kinds,
		"fw:write":          "signed-in",
		"fw:visibility":     c.Visibility,
	}
	if c.Summary != "" {
		a["summary"] = html.EscapeString(c.Summary)
	}
	if len(c.Moderators) > 0 {
		a["fw:moderators"] = c.Moderators
	}
	// url must stay on the realm's host: GoToSocial refuses actors whose url is elsewhere
	// ("mismatch account URI hosts"). The sites go into profile fields instead.
	a["url"] = g.uri(c.ID)
	var fields []map[string]any
	for _, sid := range c.Sites {
		if site, ok := g.realm.Config.Site(sid); ok && site.URL != "" && len(fields) < 4 {
			u := html.EscapeString(site.URL)
			name := site.Name
			if name == "" {
				name = sid
			}
			fields = append(fields, map[string]any{"type": "PropertyValue", "name": name,
				"value": `<a href="` + u + `" rel="me nofollow noopener" target="_blank">` + u + `</a>`})
		}
	}
	if len(fields) > 0 {
		a["attachment"] = fields
		a["@context"] = append(a["@context"].([]any), map[string]any{"schema": "http://schema.org#",
			"PropertyValue": "schema:PropertyValue", "value": "schema:value"})
	}
	if st.fed != nil {
		maps.Copy(a, st.fed.Fields())
	}
	writeJSON(w, 200, apJSON, a)
}

// GET /groups/{id}/outbox: the group's Announces, newest first (the last 500).
func (g *Groups) outbox(w http.ResponseWriter, req *http.Request) {
	st, ok := g.find(w, req)
	if !ok {
		return
	}
	limit := atoi(req.URL.Query().Get("limit"), 50, listMax)
	g.mu.Lock()
	items := make([]any, 0, min(limit, len(st.outbox)))
	for i := len(st.outbox) - 1; i >= 0 && len(items) < limit; i-- {
		items = append(items, st.outbox[i].activity)
	}
	total := len(st.outbox)
	g.mu.Unlock()
	writeJSON(w, 200, apJSON, map[string]any{
		"@context": as2.Context(g.realm.Config.ExtensionNamespace), "id": g.uri(st.cfg.ID, "/outbox"),
		"type": "OrderedCollection", "totalItems": total, "orderedItems": items})
}

func (g *Groups) followers(w http.ResponseWriter, req *http.Request) {
	st, ok := g.find(w, req)
	if !ok {
		return
	}
	n := 0
	if st.fed != nil {
		n = st.fed.Followers()
	}
	writeJSON(w, 200, apJSON, map[string]any{"@context": as2.NS, "id": g.uri(st.cfg.ID, "/followers"),
		"type": "OrderedCollection", "totalItems": n})
}

func (g *Groups) inbox(w http.ResponseWriter, req *http.Request) {
	st, ok := g.groups[req.PathValue("id")]
	if !ok {
		fail(w, 404, "no such group")
		return
	}
	if st.fed == nil {
		fail(w, 501, "this group isn't followable")
		return
	}
	// Follow and Undo Follow from fediverse accounts; writes from other realms come later.
	st.fed.Inbox(w, req)
}

// GET /groups/{id}/items?context=&limit=&author=: newest change first. Without context, items
// of every context.
func (g *Groups) list(w http.ResponseWriter, req *http.Request) {
	st, ok := g.find(w, req)
	if !ok {
		return
	}
	q := req.URL.Query()
	ctx, all := q.Get("context"), !q.Has("context")
	if !contextRe.MatchString(ctx) {
		fail(w, 400, "bad context")
		return
	}
	items, total := g.items(st, ctx, all, q.Get("author"), atoi(q.Get("limit"), 30, listMax))
	writeJSON(w, 200, "", map[string]any{"group": st.cfg.ID, "context": ctx, "total": total, "items": items})
}

// items: newest change first, at most limit, of one context (or all), optionally one author
// (actor URL or handle). total counts all that match.
func (g *Groups) items(st *state, ctx string, all bool, author string, limit int) ([]Item, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := []Item{}
	total := 0
	for _, it := range slices.Backward(st.items) {

		if (!all && it.Context != ctx) || (author != "" && it.Author.Actor != author && it.Author.Handle != author) {
			continue
		}
		total++
		if len(out) < limit {
			out = append(out, *it)
		}
	}
	return out, total
}

// GET /groups/{id}/items/{item}: the item as an AS2 object.
func (g *Groups) object(w http.ResponseWriter, req *http.Request) {
	st, ok := g.find(w, req)
	if !ok {
		return
	}
	g.mu.Lock()
	var found *Item
	for _, it := range st.items {
		if it.ID == req.PathValue("item") {
			c := *it
			found = &c
		}
	}
	g.mu.Unlock()
	if found == nil {
		fail(w, 404, "no such item")
		return
	}
	o := g.as2(found)
	o["@context"] = as2.Context(g.realm.Config.ExtensionNamespace)
	writeJSON(w, 200, apJSON, o)
}

// as2 turns an item into its AS2 object (Note, or fw:Data).
func (g *Groups) as2(it *Item) map[string]any {
	o := map[string]any{
		"id": it.URI, "attributedTo": it.Author.Actor, "audience": g.uri(it.Group),
		"to": []string{as2.Public}, "published": it.Published.Format(time.RFC3339),
		"fw:context": it.Context, "fw:site": g.realm.URIs.Site(it.Site),
	}
	if it.Updated != nil {
		o["updated"] = it.Updated.Format(time.RFC3339)
	}
	if it.Type == "Note" {
		o["type"] = "Note"
		o["content"] = "<p>" + strings.ReplaceAll(html.EscapeString(it.Content), "\n", "<br>") + "</p>"
		o["source"] = map[string]string{"content": it.Content, "mediaType": "text/plain"}
	} else {
		o["type"] = "fw:Data"
		o["fw:data"] = it.Data
		if it.Key != "" {
			o["fw:key"] = it.Key
		}
	}
	if g.groups[it.Group].cfg.Visibility == "realm" {
		o["to"] = []string{g.uri(it.Group, "/followers")}
	}
	return o
}

// ---- writes ---------------------------------------------------------------------

func (g *Groups) writer(w http.ResponseWriter, req *http.Request) (*state, session.Session, bool) {
	st, ok := g.groups[req.PathValue("id")]
	if !ok {
		fail(w, 404, "no such group")
		return nil, session.Session{}, false
	}
	s, err := g.realm.SessionFromRequest(req)
	if err != nil {
		failAuth(w, err)
		return nil, s, false
	}
	if !st.cfg.AllowsSite(s.SiteID) {
		fail(w, 403, "this group is for pages of other sites")
		return nil, s, false
	}
	return st, s, true
}

// Write is one write from a browser: POST /groups/{id}/items.
type Write struct {
	Type    string          `json:"type"`
	Content string          `json:"content"`
	Data    json.RawMessage `json:"data"`
	Context string          `json:"context"`
	Key     string          `json:"key"`
}

func (g *Groups) add(w http.ResponseWriter, req *http.Request) {
	st, s, ok := g.writer(w, req)
	if !ok {
		return
	}
	var in Write
	l := st.cfg.Limits
	if err := json.NewDecoder(io.LimitReader(req.Body, int64(l.MaxData)+int64(l.MaxText)*4+4096)).Decode(&in); err != nil {
		fail(w, 400, "body must be {type, content | data, context, key?}")
		return
	}
	it, code, msg := g.write(st, s, in)
	if code >= 400 {
		fail(w, code, msg)
		return
	}
	writeJSON(w, code, "", it)
}

// write checks and applies one write: 201 for a new item, 200 for an Update by key, or an
// error status and message.
func (g *Groups) write(st *state, s session.Session, in Write) (Item, int, string) {
	c := st.cfg
	if s.Profile == nil {
		return Item{}, 403, "sign in with your fediverse account to write here"
	}
	if in.Type == "" {
		in.Type = "Note"
	}
	if !c.Takes(in.Type) {
		return Item{}, 400, fmt.Sprintf("this group takes %s items", strings.Join(c.Kinds, " and "))
	}
	if !contextRe.MatchString(in.Context) {
		return Item{}, 400, "context: up to 80 of A-Z a-z 0-9 . _ ~ / : -"
	}
	it := &Item{Type: in.Type, Context: in.Context, Group: c.ID, Site: s.SiteID}
	switch in.Type {
	case "Note":
		it.Content = clean(in.Content)
		if it.Content == "" {
			return Item{}, 400, "write something first"
		}
		if len([]rune(it.Content)) > c.Limits.MaxText {
			return Item{}, 400, "at most " + strconv.Itoa(c.Limits.MaxText) + " characters"
		}
		if in.Key != "" {
			return Item{}, 400, "notes have no key"
		}
	case "Data":
		d := strings.TrimSpace(string(in.Data))
		if d == "" || d == "null" || !json.Valid([]byte(d)) {
			return Item{}, 400, "data: any JSON value but null"
		}
		if len(d) > c.Limits.MaxData {
			return Item{}, 400, "data: at most " + strconv.Itoa(c.Limits.MaxData) + " bytes"
		}
		if in.Key != "" && !keyRe.MatchString(in.Key) {
			return Item{}, 400, "key: up to 80 of A-Z a-z 0-9 . _ ~ / : -"
		}
		it.Data, it.Key = json.RawMessage(d), in.Key
	}
	p := s.Profile
	it.Author = Author{Actor: p.Actor, Name: p.Name, Handle: p.Handle, Avatar: p.Avatar, URL: p.URL}
	if it.Author.Name == "" {
		it.Author.Name = p.Handle
	}
	t := g.now()
	now := t.UTC().Truncate(time.Second)

	g.mu.Lock()
	defer g.mu.Unlock()
	if code, msg := st.allow(p.Actor, t); code != 0 {
		return Item{}, code, msg
	}
	verb := "Create"
	if it.Key != "" {
		for i, old := range st.items {
			if old.Author.Actor == p.Actor && old.Key == it.Key && old.Context == it.Context {
				it.ID, it.URI, it.Published, it.Updated = old.ID, old.URI, old.Published, &now
				st.items = append(st.items[:i:i], st.items[i+1:]...)
				verb = "Update"
				break
			}
		}
	}
	if verb == "Create" {
		it.ID = session.UUID()
		it.URI = g.uri(c.ID, "/items/", it.ID)
		it.Published = now
	}
	st.items = append(st.items, it)
	if over := len(st.items) - c.Limits.MaxItems; over > 0 {
		for _, gone := range st.items[:over] {
			g.announce(st, "Delete", g.uri(c.ID), gone.URI, now)
			st.publish(event{"remove", map[string]string{"id": gone.ID, "context": gone.Context}}, gone.Context)
			g.toFollowers(st, gone, "Delete")
		}
		st.items = append([]*Item(nil), st.items[over:]...)
	}
	g.announce(st, verb, p.Actor, g.as2(it), now)
	st.publish(event{"item", *it}, it.Context)
	if verb == "Create" {
		g.toFollowers(st, it, "Create")
	}
	if verb == "Update" {
		return *it, 200, ""
	}
	return *it, 201, ""
}

// allow applies the group's per-person limits and records the write. Under g.mu.
func (st *state) allow(actor string, now time.Time) (int, string) {
	l := st.cfg.Limits
	recent := st.writes[actor][:0]
	for _, t := range st.writes[actor] {
		if now.Sub(t) < 24*time.Hour {
			recent = append(recent, t)
		}
	}
	st.writes[actor] = recent
	switch {
	case len(recent) >= l.PerPersonDay:
		return 429, "that's enough for today"
	case len(recent) > 0 && now.Sub(recent[len(recent)-1]) < time.Duration(l.MinGapSeconds)*time.Second:
		return 429, "slow down a little"
	}
	st.writes[actor] = append(recent, now)
	return 0, ""
}

func (g *Groups) remove(w http.ResponseWriter, req *http.Request) {
	st, s, ok := g.writer(w, req)
	if !ok {
		return
	}
	if code, msg := g.delete(st, s, req.PathValue("item")); code != 200 {
		fail(w, code, msg)
		return
	}
	writeJSON(w, 200, "", map[string]bool{"ok": true})
}

// delete removes an item for its author or a moderator of the group.
func (g *Groups) delete(st *state, s session.Session, id string) (int, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, it := range st.items {
		if it.ID != id {
			continue
		}
		if s.Profile == nil || (s.Profile.Actor != it.Author.Actor && !st.moderator(s.Profile.Actor)) {
			return 403, "only the author or a moderator can remove an item"
		}
		st.items = append(st.items[:i:i], st.items[i+1:]...)
		g.announce(st, "Delete", s.Profile.Actor, it.URI, g.now().UTC().Truncate(time.Second))
		st.publish(event{"remove", map[string]string{"id": it.ID, "context": it.Context}}, it.Context)
		g.toFollowers(st, it, "Delete")
		return 200, ""
	}
	return 404, "no such item"
}

func (st *state) moderator(actor string) bool {
	return slices.Contains(st.cfg.Moderators, actor)
}

// RemoveActor drops everything an account wrote in every group (e.g. their server sent Delete
// for it, or the realm admin blocked them).
func (g *Groups) RemoveActor(actor string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now().UTC().Truncate(time.Second)
	for _, st := range g.groups {
		kept := st.items[:0]
		for _, it := range st.items {
			if it.Author.Actor == actor {
				g.announce(st, "Delete", actor, it.URI, now)
				st.publish(event{"remove", map[string]string{"id": it.ID, "context": it.Context}}, it.Context)
				g.toFollowers(st, it, "Delete")
				continue
			}
			kept = append(kept, it)
		}
		st.items = kept
	}
}

// announce records the inner activity (Create / Update / Delete by actor) and the group's
// Announce of it in the outbox. Under g.mu.
func (g *Groups) announce(st *state, verb, actor string, object any, at time.Time) {
	st.seq++
	id := g.uri(st.cfg.ID, "/activities/", strconv.FormatInt(st.seq, 10))
	to := []string{as2.Public}
	if st.cfg.Visibility == "realm" {
		to = []string{g.uri(st.cfg.ID, "/followers")}
	}
	inner := map[string]any{"id": id + "#" + strings.ToLower(verb), "type": verb, "actor": actor,
		"object": object, "audience": g.uri(st.cfg.ID), "to": to, "published": at.Format(time.RFC3339)}
	if verb == "Delete" {
		inner["object"] = map[string]any{"id": object, "type": "Tombstone"}
	}
	st.outbox = append(st.outbox, entry{st.seq, map[string]any{
		"id": id, "type": "Announce", "actor": g.uri(st.cfg.ID), "object": inner,
		"to": to, "cc": []string{g.uri(st.cfg.ID, "/followers")}, "published": at.Format(time.RFC3339)}})
	if len(st.outbox) > outboxMax {
		st.outbox = append([]entry(nil), st.outbox[len(st.outbox)-outboxMax:]...)
	}
}

// ---- followers ------------------------------------------------------------------

// followerPost is how a Note item looks to the group's fediverse followers: a post by the
// group itself, naming the author. Mastodon and GoToSocial accept posts only from the actor
// whose server serves them, so the author's own post would be refused; and the group doesn't
// pass on Data items, which mean nothing outside their sites.
func (g *Groups) followerPost(st *state, it *Item) map[string]any {
	c := st.cfg
	a := it.Author
	by := html.EscapeString(a.Name)
	if a.URL != "" {
		by = `<a href="` + html.EscapeString(a.URL) + `" rel="nofollow noopener">` + by + `</a>`
	}
	if a.Handle != "" {
		by += " (" + html.EscapeString("@"+a.Handle) + ")"
	}
	text := "<p>" + strings.ReplaceAll(html.EscapeString(it.Content), "\n", "<br>") + "</p>"
	o := map[string]any{
		"id": g.uri(c.ID, "/posts/", it.ID), "type": "Note", "attributedTo": g.uri(c.ID),
		"content":   "<p>" + by + " in " + html.EscapeString(c.Name) + ":</p>" + text,
		"published": it.Published.Format(time.RFC3339),
		"to":        []string{as2.Public}, "cc": []string{g.uri(c.ID, "/followers")},
		"url": g.uri(c.ID, "/posts/", it.ID), // same host as id, or fediverse servers refuse it
	}
	return o
}

// toFollowers tells the group's followers about a new or removed Note. Under g.mu.
func (g *Groups) toFollowers(st *state, it *Item, verb string) {
	if st.fed == nil || it.Type != "Note" {
		return
	}
	post := g.followerPost(st, it)
	act := map[string]any{"id": post["id"].(string) + "#" + strings.ToLower(verb), "type": verb,
		"actor": g.uri(st.cfg.ID), "to": post["to"], "cc": post["cc"]}
	if verb == "Delete" {
		act["object"] = map[string]any{"id": post["id"], "type": "Tombstone"}
	} else {
		act["object"], act["published"] = post, post["published"]
	}
	st.fed.Publish(act)
}

// GET /groups/{id}/posts/{item}: a Note item as the group's post to its followers.
func (g *Groups) post(w http.ResponseWriter, req *http.Request) {
	st, ok := g.find(w, req)
	if !ok {
		return
	}
	g.mu.Lock()
	var found *Item
	for _, it := range st.items {
		if it.ID == req.PathValue("item") && it.Type == "Note" {
			c := *it
			found = &c
		}
	}
	g.mu.Unlock()
	if found == nil {
		fail(w, 404, "no such post")
		return
	}
	o := g.followerPost(st, found)
	o["@context"] = as2.NS
	writeJSON(w, 200, apJSON, o)
}

// ---- live -----------------------------------------------------------------------

// publish hands an event to the group's live listeners. Under g.mu; never blocks: a listener
// that can't keep up is dropped (its browser reconnects and lists again).
func (st *state) publish(ev event, context string) {
	for s := range st.subs {
		if !s.all && s.context != context {
			continue
		}
		select {
		case s.ch <- ev:
		default:
			s.once.Do(func() { close(s.gone) })
			delete(st.subs, s)
		}
	}
}

// GET /groups/{id}/stream[?context=][&token=]: item and remove events as they happen.
func (g *Groups) stream(w http.ResponseWriter, req *http.Request) {
	st, ok := g.find(w, req)
	if !ok {
		return
	}
	q := req.URL.Query()
	s := &sub{context: q.Get("context"), all: !q.Has("context"), ch: make(chan event, 64), gone: make(chan struct{})}
	if !contextRe.MatchString(s.context) {
		fail(w, 400, "bad context")
		return
	}
	fl, canFlush := w.(http.Flusher)
	if !canFlush {
		fail(w, 500, "streaming unsupported")
		return
	}
	g.mu.Lock()
	st.subs[s] = struct{}{}
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(st.subs, s)
		g.mu.Unlock()
	}()
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	fmt.Fprint(w, "retry: 3000\n: connected\n\n")
	fl.Flush()
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-req.Context().Done():
			return
		case <-s.gone:
			return
		case ev := <-s.ch:
			b, _ := json.Marshal(ev.data)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, b)
			fl.Flush()
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		}
	}
}

// ---- helpers --------------------------------------------------------------------

func atoi(s string, def, most int) int {
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return def
	}
	return min(n, most)
}

// clean: plain text, control characters out, runs of blank lines squeezed, trimmed.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || r == ' ' || r == ' ' || (r >= '‪' && r <= '‮') || (r >= '⁦' && r <= '⁩') {
			return -1
		}
		return r
	}, strings.ReplaceAll(s, "\r\n", "\n"))
	for strings.Contains(s, "\n\n\n") {
		s = strings.ReplaceAll(s, "\n\n\n", "\n\n")
	}
	return strings.TrimSpace(s)
}

func writeJSON(w http.ResponseWriter, code int, ctype string, v any) {
	if ctype == "" {
		ctype = "application/json; charset=utf-8"
	}
	w.Header().Set("Content-Type", ctype)
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, "", map[string]string{"error": msg})
}

func failAuth(w http.ResponseWriter, err error) {
	if ae, ok := err.(*server.AuthError); ok {
		fail(w, ae.Code, ae.Msg)
		return
	}
	fail(w, 401, err.Error())
}
