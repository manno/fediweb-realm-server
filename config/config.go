// Package config holds realm server settings.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Site is a client-side website registered with this realm.
type Site struct {
	// ID is the short, URL-safe id the client SDK passes when opening a session.
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	// Origins are the exact browser origins allowed to open sessions, e.g. "https://example.org".
	Origins []string `json:"origins"`
	// URL is the site's public page. Optional; dashboards read it from GET /api/map.
	URL string `json:"url,omitempty"`
	// Links the site publishes about itself, passed through to GET /api/map untouched, e.g.
	// "world": a world.json that map viewers can draw. The realm doesn't read them.
	Links map[string]string `json:"links,omitempty"`
	// World is the old name of links.world, still read from older configs.
	World string `json:"world,omitempty"`
	// RoomShardSize is the most visitors one shard of the live room holds; more open another
	// shard. 0 = the default (9).
	RoomShardSize int `json:"roomShardSize,omitempty"`
}

// Portal connects a place on one site of this realm to a place on another site of the same
// realm. Stepping through needs no federation: the realm hands the visitor over to the
// target site and they keep their anonymous id. Portals to other realms live in the
// "federation" section instead.
type Portal struct {
	// ID is what the site's world.json names in a zone's "portal". Unique per From.Site.
	ID   string   `json:"id"`
	Name string   `json:"name,omitempty"`
	From PlaceRef `json:"from"`
	To   PlaceRef `json:"to"`
}

// PlaceRef names a place by site id and place key (the zone id the SDK sends).
type PlaceRef struct {
	Site  string `json:"site"`
	Place string `json:"place"`
	// Name is the place's display name, optional (otherwise learned from arrivals).
	Name string `json:"name,omitempty"`
}

// Group is persistent shared data of this realm: an ActivityPub Group actor that visitors
// signed in with a fediverse account write to from the group's sites (package group,
// docs/realm-boundaries.md). The realm admin defines groups here; no API creates them.
type Group struct {
	ID      string `json:"id"`
	Name    string `json:"name,omitempty"`
	Summary string `json:"summary,omitempty"`
	// Sites whose pages may read and write it; "*" = every site of this realm.
	Sites []string `json:"sites"`
	// Kinds of items it takes: "Note" (text) and/or "Data" (opaque JSON). Default ["Note"].
	Kinds []string `json:"kinds,omitempty"`
	// Visibility: "public" (default: anyone may read, and it federates later) or "realm"
	// (only pages of its sites read it).
	Visibility string `json:"visibility,omitempty"`
	// Moderators are fediverse actor URLs that may remove any item.
	Moderators []string    `json:"moderators,omitempty"`
	Limits     GroupLimits `json:"limits"`
	// Peers are realms (actor URLs) that may follow and write on behalf of their visitors.
	// Not read yet: groups do not span realms.
	Peers []string `json:"peers,omitempty"`
}

// GroupLimits: 0 means the default.
type GroupLimits struct {
	PerPersonDay  int `json:"perPersonDay,omitempty"`  // writes (new or changed items) per person per day, default 50
	MinGapSeconds int `json:"minGapSeconds,omitempty"` // between two writes of one person, default 2
	MaxItems      int `json:"maxItems,omitempty"`      // the oldest go when there are more, default 1000
	MaxText       int `json:"maxText,omitempty"`       // characters of a Note, default 500
	MaxData       int `json:"maxData,omitempty"`       // bytes of a Data item's JSON, default 2048
}

// AllowsSite: may pages of this site use the group?
func (g Group) AllowsSite(site string) bool {
	for _, s := range g.Sites {
		if s == "*" || s == site {
			return true
		}
	}
	return false
}

// Takes reports whether the group accepts items of this kind ("Note", "Data").
func (g Group) Takes(kind string) bool {
	return slices.Contains(g.Kinds, kind)
}

type RateLimit struct {
	Events        int `json:"events"`
	WindowSeconds int `json:"windowSeconds"`
}

type Config struct {
	// BaseURL is the public base URL, no trailing slash. All AS2 ids hang off it.
	BaseURL string `json:"baseUrl"`
	Name    string `json:"name"`
	Addr    string `json:"addr"`
	// TokenSecret signs session tokens. Random per process when empty (tokens die on restart).
	TokenSecret     string `json:"-"`
	TokenTTLSeconds int    `json:"tokenTtlSeconds"`
	// ExtensionNamespace is the JSON-LD namespace of the fediweb AS2 terms (Interact, action, ...).
	// Federating realms must agree on it, so keep the default.
	ExtensionNamespace string    `json:"extensionNamespace"`
	OutboxPageSize     int       `json:"outboxPageSize"`
	RateLimit          RateLimit `json:"rateLimit"`
	Sites              []Site    `json:"sites"`
	Portals            []Portal  `json:"portals,omitempty"`
	Groups             []Group   `json:"groups,omitempty"`
	// PageImages mounts GET /api/page-images (package pageimages), an optional helper for
	// sites that can't read other pages' HTML themselves. Off by default.
	PageImages bool `json:"pageImages,omitempty"`
}

// Group returns the configured group with that id.
func (c *Config) Group(id string) (Group, bool) {
	for _, g := range c.Groups {
		if g.ID == id {
			return g, true
		}
	}
	return Group{}, false
}

// Site returns the registered site with that id.
func (c *Config) Site(id string) (Site, bool) {
	for _, s := range c.Sites {
		if s.ID == id {
			return s, true
		}
	}
	return Site{}, false
}

func Defaults() Config {
	return Config{
		BaseURL:            "http://localhost:8080",
		Name:               "localrealm",
		Addr:               "127.0.0.1:8080",
		TokenTTLSeconds:    15 * 60,
		ExtensionNamespace: "https://fediweb.manno.name/ns#",
		OutboxPageSize:     20,
		RateLimit:          RateLimit{Events: 30, WindowSeconds: 10},
	}
}

var (
	siteID   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	linkName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
)

// Normalize fills gaps, validates sites and canonicalises origins.
func (c *Config) Normalize() error {
	d := Defaults()
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	if c.BaseURL == "" {
		c.BaseURL = d.BaseURL
	}
	if c.Name == "" {
		c.Name = d.Name
	}
	if c.Addr == "" {
		c.Addr = d.Addr
	}
	if c.TokenTTLSeconds <= 0 {
		c.TokenTTLSeconds = d.TokenTTLSeconds
	}
	if c.ExtensionNamespace == "" {
		c.ExtensionNamespace = d.ExtensionNamespace
	}
	if c.OutboxPageSize <= 0 {
		c.OutboxPageSize = d.OutboxPageSize
	}
	if c.RateLimit.Events <= 0 || c.RateLimit.WindowSeconds <= 0 {
		c.RateLimit = d.RateLimit
	}
	if c.TokenSecret == "" {
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		c.TokenSecret = hex.EncodeToString(b)
	}
	for i := range c.Sites {
		s := &c.Sites[i]
		if !siteID.MatchString(s.ID) {
			return fmt.Errorf("invalid site id %q", s.ID)
		}
		for j, o := range s.Origins {
			u, err := url.Parse(o)
			if err != nil || u.Scheme == "" || u.Host == "" {
				return fmt.Errorf("site %s: invalid origin %q", s.ID, o)
			}
			s.Origins[j] = u.Scheme + "://" + u.Host
		}
		if s.World != "" {
			if s.Links == nil {
				s.Links = map[string]string{}
			}
			if s.Links["world"] == "" {
				s.Links["world"] = s.World
			}
			s.World = ""
		}
		for k, v := range s.Links {
			u, err := url.Parse(v)
			if !linkName.MatchString(k) || err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
				return fmt.Errorf("site %s: link %q: a name (a-z, 0-9, -) and an http(s) URL", s.ID, k)
			}
		}
	}
	type portalKey struct{ site, id string }
	seen := map[portalKey]bool{}
	for _, p := range c.Portals {
		if p.ID == "" || p.From.Place == "" || p.To.Place == "" {
			return fmt.Errorf("portal %q: id, from.place and to.place are required", p.ID)
		}
		for _, end := range []string{p.From.Site, p.To.Site} {
			if _, ok := c.Site(end); !ok {
				return fmt.Errorf("portal %q: unknown site %q", p.ID, end)
			}
		}
		k := portalKey{p.From.Site, p.ID}
		if seen[k] {
			return fmt.Errorf("portal %q: defined twice for site %s", p.ID, p.From.Site)
		}
		seen[k] = true
	}
	return c.normalizeGroups()
}

func (c *Config) normalizeGroups() error {
	seen := map[string]bool{}
	for i := range c.Groups {
		g := &c.Groups[i]
		if !siteID.MatchString(g.ID) {
			return fmt.Errorf("invalid group id %q", g.ID)
		}
		if seen[g.ID] {
			return fmt.Errorf("group %q: defined twice", g.ID)
		}
		seen[g.ID] = true
		if g.Name == "" {
			g.Name = g.ID
		}
		if len(g.Sites) == 0 {
			return fmt.Errorf("group %q: sites is required (site ids, or \"*\" for all)", g.ID)
		}
		for _, s := range g.Sites {
			if _, ok := c.Site(s); s != "*" && !ok {
				return fmt.Errorf("group %q: unknown site %q", g.ID, s)
			}
		}
		if len(g.Kinds) == 0 {
			g.Kinds = []string{"Note"}
		}
		for _, k := range g.Kinds {
			if k != "Note" && k != "Data" {
				return fmt.Errorf("group %q: kind %q (Note or Data)", g.ID, k)
			}
		}
		switch g.Visibility {
		case "":
			g.Visibility = "public"
		case "public", "realm":
		default:
			return fmt.Errorf("group %q: visibility %q (public or realm)", g.ID, g.Visibility)
		}
		for _, m := range g.Moderators {
			if u, err := url.Parse(m); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
				return fmt.Errorf("group %q: moderator %q is not an actor URL", g.ID, m)
			}
		}
		l := &g.Limits
		def := func(v *int, d, most int) {
			if *v <= 0 {
				*v = d
			}
			*v = min(*v, most)
		}
		def(&l.PerPersonDay, 50, 100000)
		def(&l.MinGapSeconds, 2, 3600)
		def(&l.MaxItems, 1000, 100000)
		def(&l.MaxText, 500, 5000)
		def(&l.MaxData, 2048, 16384)
	}
	return nil
}

// FromEnv reads REALM_CONFIG (JSON file) plus REALM_BASE_URL, REALM_ADDR / PORT, REALM_SECRET.
func FromEnv() (Config, error) {
	c := Defaults()
	if p := os.Getenv("REALM_CONFIG"); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			return c, err
		}
		if err := json.Unmarshal(b, &c); err != nil {
			return c, fmt.Errorf("%s: %w", p, err)
		}
	}
	if v := os.Getenv("REALM_BASE_URL"); v != "" {
		c.BaseURL = v
	}
	if v := os.Getenv("REALM_ADDR"); v != "" {
		c.Addr = v
	} else if v := os.Getenv("PORT"); v != "" {
		if _, err := strconv.Atoi(v); err == nil {
			c.Addr = "127.0.0.1:" + v
		}
	}
	c.TokenSecret = os.Getenv("REALM_SECRET")
	return c, c.Normalize()
}
