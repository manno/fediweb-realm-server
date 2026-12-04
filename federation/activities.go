package federation

import (
	"fmt"
	"net/url"
	"slices"
	"strings"

	"fediweb/realm/as2"
	"fediweb/realm/nickname"
)

const (
	AS2    = "https://www.w3.org/ns/activitystreams"
	SEC    = "https://w3id.org/security/v1"
	Public = "https://www.w3.org/ns/activitystreams#Public"
)

// Activity is plain AS2 JSON, same as the realm server's as2.Activity.
type Activity = map[string]any

// PlaceRef is an embedded AS2 Place. RealmName is our only non-AS2 field (cosmetic).
type PlaceRef struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Name      string `json:"name,omitempty"`
	RealmName string `json:"realmName,omitempty"`
}

func placeRef(p Place, realmName string) PlaceRef {
	return PlaceRef{ID: p.ID, Type: "Place", Name: p.Name, RealmName: realmName}
}

func (p PlaceRef) asMap() map[string]any {
	m := map[string]any{"id": p.ID, "type": "Place"}
	if p.Name != "" {
		m["name"] = p.Name
	}
	if p.RealmName != "" {
		m["realmName"] = p.RealmName
	}
	return m
}

func anonymousVisitor(id, name string) map[string]any {
	return visitorActor(id, name, nil)
}

func nickOf(id, name string) string {
	if name == "" {
		return nickname.Of(id)
	}
	return name
}

// visitorActor: the visitor by name, handle and avatar when profile (a signed-in fediverse
// profile) is set, else anonymous under their pseudonym.
func visitorActor(id, name string, profile map[string]any) map[string]any {
	var p *as2.Signed
	if profile != nil {
		p = &as2.Signed{Name: str(profile, "name"), Handle: str(profile, "handle"), Avatar: str(profile, "avatar"), URL: str(profile, "url")}
	}
	return as2.PersonActor(id, nickOf(id, name), p)
}

// who names an activity's actor: "Velvet Finch, an anonymous visitor", or a real name for
// an actor that isn't anonymous.
func who(actor any) string {
	m, _ := actor.(map[string]any)
	name := str(m, "name")
	if name != "" && m["anonymous"] != true && name != "An anonymous visitor" {
		return name
	}
	if name == "" || name == "An anonymous visitor" {
		id := idOf(actor)
		if id == "" {
			return "An anonymous visitor"
		}
		name = nickname.Of(id)
	}
	return name + ", an anonymous visitor,"
}

// idOf returns the id of a link-or-object value.
func idOf(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case map[string]any:
		s, _ := t["id"].(string)
		return s
	}
	return ""
}

func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }

func nameOf(v any) string {
	if m, ok := v.(map[string]any); ok {
		if n := str(m, "name"); n != "" {
			return n
		}
	}
	id := idOf(v)
	if id == "" {
		return "?"
	}
	last := id[strings.LastIndex(id, "/")+1:]
	if u, err := url.PathUnescape(last); err == nil {
		return u
	}
	return last
}

func realmSuffix(v any) string {
	if m, ok := v.(map[string]any); ok {
		if r := str(m, "realmName"); r != "" {
			return " (" + r + ")"
		}
	}
	return ""
}

// Describe gives a one-line summary, stored as AS2 `summary` (widget + Mastodon notes).
func Describe(a Activity) string {
	who := who(a["actor"])
	switch a["type"] {
	case "Arrive":
		where := nameOf(a["location"]) + realmSuffix(a["location"])
		if a["origin"] != nil {
			return fmt.Sprintf("%s arrived at %s from %s%s", who, where, nameOf(a["origin"]), realmSuffix(a["origin"]))
		}
		return fmt.Sprintf("%s arrived at %s", who, where)
	case "Travel":
		return fmt.Sprintf("%s stepped through a portal from %s%s to %s%s", who,
			nameOf(a["origin"]), realmSuffix(a["origin"]), nameOf(a["target"]), realmSuffix(a["target"]))
	case "Interact":
		if r, ok := a["result"].(map[string]any); ok {
			if on, ok := r["on"].(bool); ok {
				state := "off"
				if on {
					state = "on"
				}
				return fmt.Sprintf("%s turned %s %s", who, nameOf(a["object"]), state)
			}
		}
		if str(a, "action") == "sign" {
			return fmt.Sprintf("%s signed %s", who, nameOf(a["object"]))
		}
		return fmt.Sprintf("%s interacted with %s", who, nameOf(a["object"]))
	}
	return fmt.Sprintf("%s did %v", who, a["type"])
}

func isPublic(a Activity) bool {
	for _, k := range []string{"to", "cc"} {
		switch v := a[k].(type) {
		case []any:
			for _, x := range v {
				if x == Public {
					return true
				}
			}
		case []string:
			if slices.Contains(v, Public) {
				return true
			}
		case string:
			if v == Public {
				return true
			}
		}
	}
	return false
}

func sameOrigin(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && ua.Scheme == ub.Scheme && ua.Host == ub.Host && ua.Host != ""
}
