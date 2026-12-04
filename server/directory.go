package server

import (
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"fediweb/realm/as2"
)

// Read-only directory endpoints for dashboards (fediweb-realm-viewer):
//
//	GET /api/presence  how many are connected per site, and who is in which announced place
//	GET /api/map       the realm's sites, known places, portals and federated peer realms
//
// Both only reveal what the outbox already makes public: anonymous visitor URIs and the
// places of their last public arrival. Private zones never set a place, so they never show.
// Visitors whose page didn't announce anything are only counted, per site, never listed.

// PortalInfo describes a portal for GET /api/map. URIs are AS2 ids.
type PortalInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	From        string `json:"from"`        // local place URI
	TargetRealm string `json:"targetRealm"` // peer actor URI
	TargetPlace string `json:"targetPlace"` // place URI on the peer
	TargetName  string `json:"targetName,omitempty"`
	TargetSite  string `json:"targetSite,omitempty"` // web page the visitor is sent to
}

// PeerInfo is a federated realm in GET /api/map. Base is where its API lives (the actor
// URI without "/actor"), so a viewer can load the peer's own /api/map and /api/presence.
type PeerInfo struct {
	Actor string `json:"actor"`
	Base  string `json:"base,omitempty"`
}

type placeRef struct {
	ID   string `json:"id"`
	Site string `json:"site"`
	Key  string `json:"key"`
	Name string `json:"name"`
}

type presenceEntry struct {
	Visitor  string    `json:"visitor"`
	Site     string    `json:"site"`
	Place    placeRef  `json:"place"`
	Since    time.Time `json:"since"`
	LastSeen time.Time `json:"lastSeen"`
}

type mapPlace struct {
	placeRef
	Arrivals  int        `json:"arrivals"`
	LastVisit *time.Time `json:"lastVisit,omitempty"`
}

type mapSite struct {
	ID     string            `json:"id"`
	URI    string            `json:"uri"`
	Name   string            `json:"name"`
	URL    string            `json:"url,omitempty"`
	Links  map[string]string `json:"links,omitempty"`
	Places []mapPlace        `json:"places"`
}

// ParsePlace splits one of this realm's place URIs into site id and place key.
func (r *Realm) ParsePlace(uri string) (site, key string, ok bool) {
	prefix := r.Config.BaseURL + "/sites/"
	if !strings.HasPrefix(uri, prefix) {
		return "", "", false
	}
	parts := strings.Split(uri[len(prefix):], "/")
	if len(parts) != 3 || parts[1] != "places" {
		return "", "", false
	}
	site, err1 := url.PathUnescape(parts[0])
	key, err2 := url.QueryUnescape(parts[2])
	if _, known := r.sites[site]; err1 != nil || err2 != nil || !known || key == "" {
		return "", "", false
	}
	return site, key, true
}

// learnedNames collects display names from local activities (location / origin names).
func (r *Realm) learnedNames() map[string]string {
	names := map[string]string{}
	for _, it := range r.Store.Since(0, 1<<30) {
		if it.ReceivedFrom != "" || !it.Federated {
			continue
		}
		for _, k := range []string{"location", "origin"} {
			if m, ok := it.Activity[k].(map[string]any); ok {
				id, _ := m["id"].(string)
				if n, _ := m["name"].(string); id != "" && n != "" {
					names[id] = n
				}
			}
		}
	}
	return names
}

func (r *Realm) placeRef(site, key string, learned map[string]string) placeRef {
	id := r.URIs.Place(site, key)
	name := ""
	if r.PlaceName != nil {
		name = r.PlaceName(id)
	}
	if name == "" || name == key {
		if n := learned[id]; n != "" {
			name = n
		}
	}
	if name == "" {
		name = key
	}
	return placeRef{ID: id, Site: site, Key: key, Name: name}
}

// ConnectedWithin is how recently a session must have been seen to count as connected. The SDK
// pings every 4 minutes while its tab is visible.
const ConnectedWithin = 5 * time.Minute

// GET /api/presence: per site, how many sessions were seen within ConnectedWithin
// ("connected", announced or not), and the visitors whose last public arrival is still their
// place, newest first. Announcing is the site's choice (docs/realm-boundaries.md), so a quiet
// page is counted but not listed. The SDK sends no "leave", so a closed tab stays until the
// session idles out; clients should judge freshness by lastSeen.
func (r *Realm) getPresence(w http.ResponseWriter, _ *http.Request) {
	learned := r.learnedNames()
	out := []presenceEntry{}
	connected := map[string]int{}
	for _, s := range r.Sessions.List() {
		if time.Since(s.LastSeen) <= ConnectedWithin {
			connected[s.SiteID]++
		}
		if s.CurrentPlace == "" {
			continue
		}
		out = append(out, presenceEntry{
			Visitor: r.URIs.Visitor(s.VisitorID), Site: s.SiteID,
			Place: r.placeRef(s.SiteID, s.CurrentPlace, learned),
			Since: s.PlaceSince.UTC(), LastSeen: s.LastSeen.UTC(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	ok(w, 200, map[string]any{
		"realm": r.Config.Name, "actor": r.URIs.Actor(),
		"generatedAt": time.Now().UTC().Format(time.RFC3339), "connected": connected, "visitors": out,
	})
}

// GET /api/map: sites with every place seen in local public activities or used by a portal.
func (r *Realm) getMap(w http.ResponseWriter, _ *http.Request) {
	learned := r.learnedNames()
	type stat struct {
		arrivals int
		last     time.Time
	}
	stats := map[string]map[string]*stat{} // site -> key -> stat
	touch := func(uri string) *stat {
		site, key, found := r.ParsePlace(uri)
		if !found {
			return nil
		}
		if stats[site] == nil {
			stats[site] = map[string]*stat{}
		}
		if stats[site][key] == nil {
			stats[site][key] = &stat{}
		}
		return stats[site][key]
	}
	for _, it := range r.Store.Since(0, 1<<30) {
		if it.ReceivedFrom != "" || !it.Federated {
			continue
		}
		for _, k := range []string{"location", "origin"} {
			st := touch(idOf(it.Activity[k]))
			if st == nil || k != "location" || it.Activity.Type() != "Arrive" {
				continue
			}
			st.arrivals++
			if p, err := time.Parse(time.RFC3339, str(it.Activity, "published")); err == nil && p.After(st.last) {
				st.last = p
			}
		}
	}
	for _, p := range r.Portals {
		touch(p.From)
	}
	sites := []mapSite{}
	for _, s := range r.Config.Sites {
		name := s.Name
		if name == "" {
			name = s.ID
		}
		ms := mapSite{ID: s.ID, URI: r.URIs.Site(s.ID), Name: name, URL: s.URL, Links: s.Links, Places: []mapPlace{}}
		for key, st := range stats[s.ID] {
			mp := mapPlace{placeRef: r.placeRef(s.ID, key, learned), Arrivals: st.arrivals}
			if !st.last.IsZero() {
				t := st.last.UTC()
				mp.LastVisit = &t
			}
			ms.Places = append(ms.Places, mp)
		}
		sort.Slice(ms.Places, func(i, j int) bool { return ms.Places[i].Key < ms.Places[j].Key })
		sites = append(sites, ms)
	}
	portals := r.Portals
	if portals == nil {
		portals = []PortalInfo{}
	}
	peers := []PeerInfo{}
	for _, a := range r.Peers {
		p := PeerInfo{Actor: a}
		if base, ok := strings.CutSuffix(a, "/actor"); ok {
			p.Base = base
		}
		peers = append(peers, p)
	}
	ok(w, 200, map[string]any{
		"realm": r.Config.Name, "actor": r.URIs.Actor(), "outbox": r.URIs.Outbox(), "stream": r.URIs.Stream(),
		"presence": r.Config.BaseURL + "/api/presence", "sites": sites, "portals": portals, "peers": peers,
	})
}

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

func str(a as2.Activity, k string) string { s, _ := a[k].(string); return s }
