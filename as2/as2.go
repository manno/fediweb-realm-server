// Package as2 builds ActivityStreams 2.0 shaped JSON for the realm.
package as2

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	NS     = "https://www.w3.org/ns/activitystreams"
	Public = NS + "#Public"
)

// Activity is plain AS2 JSON. A map keeps it open for extensions and for activities
// received from peers.
type Activity map[string]any

func (a Activity) ID() string   { s, _ := a["id"].(string); return s }
func (a Activity) Type() string { s, _ := a["type"].(string); return s }

// WithoutContext returns a shallow copy minus @context (for embedding in collections).
func (a Activity) WithoutContext() Activity {
	out := make(Activity, len(a))
	for k, v := range a {
		if k != "@context" {
			out[k] = v
		}
	}
	return out
}

// URIs is where every AS2 id on this realm comes from.
type URIs struct{ Base string }

func esc(s string) string { return url.PathEscape(s) }

func (u URIs) Actor() string            { return u.Base + "/actor" }
func (u URIs) Inbox() string            { return u.Base + "/inbox" } // served by federation
func (u URIs) Outbox() string           { return u.Base + "/outbox" }
func (u URIs) Stream() string           { return u.Base + "/stream" }
func (u URIs) Visitor(id string) string { return u.Base + "/visitors/" + esc(id) }
func (u URIs) Site(id string) string    { return u.Base + "/sites/" + esc(id) }
func (u URIs) Place(site, key string) string {
	return u.Site(site) + "/places/" + url.QueryEscape(key) // QueryEscape also escapes '/'
}
func (u URIs) Object(site, key string) string {
	return u.Site(site) + "/objects/" + url.QueryEscape(key)
}
func (u URIs) Activity(id string) string { return u.Base + "/activities/" + esc(id) }

// Context is the JSON-LD context. AS2 has Arrive but no interact verb, so Interact and
// action are extension terms. Some interactions could later map to core AS2 verbs.
func Context(ns string) []any {
	return []any{NS, map[string]any{"fw": ns, "Interact": "fw:Interact", "action": "fw:action", "anonymous": "fw:anonymous", "handle": "fw:handle", "on": "fw:on"}}
}

// ---- client events --------------------------------------------------------------

// Event is what the browser SDK sends: only the fields below, nothing else (allowed).
type Event struct {
	Type   string `json:"type"` // arrive | interact | private
	Place  string `json:"place,omitempty"`
	Object string `json:"object,omitempty"`
	Action string `json:"action,omitempty"`
	Name   string `json:"name,omitempty"`
	// On is result.on: the state a toggle was left in. nil when the event has no result.
	On *bool `json:"-"`
}

var (
	keyRe    = regexp.MustCompile(`^[A-Za-z0-9._~/:-]{1,200}$`)
	actionRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)
	nameRe   = regexp.MustCompile(`^[^\x00-\x1f]{1,120}$`)
)

var allowed = map[string]map[string]bool{
	"arrive":   {"type": true, "place": true, "name": true},
	"interact": {"type": true, "object": true, "place": true, "action": true, "name": true, "result": true},
	"private":  {"type": true, "object": true, "place": true, "action": true, "name": true, "result": true},
}

// ParseEvent validates a decoded JSON body.
func ParseEvent(body map[string]any) (Event, error) {
	var ev Event
	t, _ := body["type"].(string)
	al, ok := allowed[t]
	if !ok {
		return ev, fmt.Errorf("type must be one of arrive, interact, private")
	}
	for k := range body {
		if !al[k] {
			return ev, fmt.Errorf("unexpected field: %s", k)
		}
	}
	str := func(k string, re *regexp.Regexp, required bool) (string, error) {
		v, present := body[k]
		if !present {
			if required {
				return "", fmt.Errorf("%s is required", k)
			}
			return "", nil
		}
		s, ok := v.(string)
		if !ok || !re.MatchString(s) {
			return "", fmt.Errorf("%s is invalid", k)
		}
		return s, nil
	}
	ev.Type = t
	var err error
	if ev.Name, err = str("name", nameRe, false); err != nil {
		return ev, err
	}
	if t == "arrive" {
		ev.Place, err = str("place", keyRe, true)
		return ev, err
	}
	if ev.Object, err = str("object", keyRe, true); err != nil {
		return ev, err
	}
	if ev.Place, err = str("place", keyRe, false); err != nil {
		return ev, err
	}
	if ev.Action, err = str("action", actionRe, false); err != nil {
		return ev, err
	}
	if r, present := body["result"]; present {
		m, ok := r.(map[string]any)
		on, isBool := m["on"].(bool)
		if !ok || len(m) != 1 || !isBool {
			return ev, fmt.Errorf("result must be {\"on\": true|false}")
		}
		ev.On = &on
	}
	return ev, nil
}

// Author is who the realm attributes an event to.
type Author struct {
	VisitorID string
	// Name is the visitor's public pseudonym; when set the actor is an embedded Person.
	Name   string
	SiteID string
	// CurrentPlace is used as location for interactions that don't name one.
	CurrentPlace string
	// Signed is set for a visitor signed in with a fediverse account: activities then carry
	// their name, handle and avatar instead of the pseudonym (docs/visitor-identity.md).
	Signed *Signed
}

// Signed is the public part of a signed-in visitor's fediverse profile.
type Signed struct {
	Name, Handle, Avatar, URL string
}

// actor: the visitor URI, a signed-in Person, or an anonymous Person with the pseudonym.
func actor(u URIs, who Author) any {
	if who.Signed != nil {
		return PersonActor(u.Visitor(who.VisitorID), who.Name, who.Signed)
	}
	if who.Name == "" {
		return u.Visitor(who.VisitorID)
	}
	return map[string]any{"id": u.Visitor(who.VisitorID), "type": "Person", "name": who.Name, "anonymous": true}
}

// PersonActor is the embedded actor for a visitor: with a signed-in profile it carries their
// name (falling back to the handle), handle, profile URL and avatar; otherwise the pseudonym
// nick, marked anonymous.
func PersonActor(id, nick string, p *Signed) map[string]any {
	if p == nil || p.Handle == "" {
		return map[string]any{"id": id, "type": "Person", "name": nick, "anonymous": true}
	}
	name := p.Name
	if name == "" {
		name = p.Handle
	}
	m := map[string]any{"id": id, "type": "Person", "name": name, "handle": p.Handle}
	if strings.HasPrefix(p.URL, "https://") || strings.HasPrefix(p.URL, "http://") {
		m["url"] = p.URL
	}
	if strings.HasPrefix(p.Avatar, "https://") || strings.HasPrefix(p.Avatar, "http://") {
		m["icon"] = map[string]any{"type": "Image", "url": p.Avatar}
	}
	return m
}

// Build turns a validated client event into an AS2 activity.
func Build(u URIs, ns string, ev Event, who Author, id string, now time.Time) Activity {
	a := Activity{
		"@context":  Context(ns),
		"id":        u.Activity(id),
		"actor":     actor(u, who),
		"generator": u.Site(who.SiteID),
		"published": now.UTC().Format(time.RFC3339Nano),
	}
	named := func(m map[string]any) map[string]any {
		if ev.Name != "" {
			m["name"] = ev.Name
		}
		return m
	}
	if ev.Type == "arrive" {
		a["type"] = "Arrive"
		a["location"] = named(map[string]any{"id": u.Place(who.SiteID, ev.Place), "type": "Place"})
		a["to"] = []string{Public}
		return a
	}
	a["type"] = "Interact"
	a["object"] = named(map[string]any{"id": u.Object(who.SiteID, ev.Object), "type": "Object"})
	place := ev.Place
	if place == "" {
		place = who.CurrentPlace
	}
	if place != "" {
		a["location"] = map[string]any{"id": u.Place(who.SiteID, place), "type": "Place"}
	}
	if ev.Action != "" {
		a["action"] = ev.Action
	}
	if ev.On != nil {
		a["result"] = map[string]any{"on": *ev.On}
	}
	if ev.Type == "private" {
		a["to"] = []string{} // addressed to nobody: stays on this realm
	} else {
		a["to"] = []string{Public}
	}
	return a
}
