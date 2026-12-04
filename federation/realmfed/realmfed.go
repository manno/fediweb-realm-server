// Package realmfed attaches the federation package to the realm server (realm/server):
// it maps server.Realm's store, sessions and place URIs onto federation's interfaces,
// mounts the federation routes on realm.Mux and adds the key etc. to /actor.
package realmfed

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"

	"fediweb/realm/as2"
	"fediweb/realm/federation"
	"fediweb/realm/server"
	"fediweb/realm/session"
	"fediweb/realm/store"
)

// Config is the "federation" section of the realm config file (REALM_CONFIG).
type Config struct {
	ID       string         `json:"id,omitempty"`       // data file prefix; defaults to the realm name
	Username string         `json:"username,omitempty"` // WebFinger acct:<username>@host; defaults to the realm name
	DataDir  string         `json:"dataDir,omitempty"`  // key + followers; default "data"
	Peers    []string       `json:"peers,omitempty"`    // actor URIs of peered realms
	Portals  []PortalConfig `json:"portals,omitempty"`
	// PlaceNames gives display names for place URIs (otherwise learned from arrivals, else the key).
	PlaceNames map[string]string `json:"placeNames,omitempty"`
}

type PortalConfig struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	From struct {
		Site  string `json:"site"`
		Place string `json:"place"` // place key, as the site's SDK sends it
	} `json:"from"`
	TargetRealm string `json:"targetRealm"`
	TargetPlace string `json:"targetPlace"`
	TargetSite  string `json:"targetSite"`
	TargetName  string `json:"targetName,omitempty"`
}

// ConfigFromEnv reads the "federation" section of $REALM_CONFIG (empty Config if none).
func ConfigFromEnv() (Config, error) {
	var file struct {
		Federation Config `json:"federation"`
	}
	if p := os.Getenv("REALM_CONFIG"); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			return Config{}, err
		}
		if err := json.Unmarshal(b, &file); err != nil {
			return Config{}, fmt.Errorf("%s: %w", p, err)
		}
	}
	return file.Federation, nil
}

// Attach wires federation into realm and mounts its routes on realm.Mux.
// It logs through realm.Log.
func Attach(realm *server.Realm, cfg Config) (*federation.Federation, error) {
	if cfg.ID == "" {
		cfg.ID = realm.Config.Name
	}
	if cfg.Username == "" {
		cfg.Username = realm.Config.Name
	}
	if cfg.DataDir == "" {
		cfg.DataDir = "data"
	}
	key, err := federation.LoadOrCreateKey(cfg.DataDir, cfg.ID)
	if err != nil {
		return nil, err
	}
	pl := &places{realm: realm, names: map[string]string{}}
	maps.Copy(pl.names, cfg.PlaceNames)
	// Learn display names from local arrivals (the SDK may send `name`).
	realm.Store.OnAppend(func(it store.Item) {
		if loc, ok := it.Activity["location"].(map[string]any); ok && it.ReceivedFrom == "" {
			id, _ := loc["id"].(string)
			if name, _ := loc["name"].(string); id != "" && name != "" {
				pl.set(id, name)
			}
		}
	})
	portals := make([]federation.Portal, 0, len(cfg.Portals)+len(realm.Config.Portals))
	// Local portals (top-level "portals"): both ends are sites of this realm.
	for _, p := range realm.Config.Portals {
		target, _ := realm.Config.Site(p.To.Site)
		to := realm.URIs.Place(p.To.Site, p.To.Place)
		if p.From.Name != "" {
			pl.set(realm.URIs.Place(p.From.Site, p.From.Place), p.From.Name)
		}
		if p.To.Name != "" {
			pl.set(to, p.To.Name)
		}
		portals = append(portals, federation.Portal{
			ID: p.ID, Name: p.Name, From: realm.URIs.Place(p.From.Site, p.From.Place),
			TargetRealm: realm.URIs.Actor(), TargetPlace: to, TargetSite: target.URL, TargetName: p.To.Name,
		})
	}
	for _, p := range cfg.Portals {
		portals = append(portals, federation.Portal{
			ID: p.ID, Name: p.Name, From: realm.URIs.Place(p.From.Site, p.From.Place),
			TargetRealm: p.TargetRealm, TargetPlace: p.TargetPlace, TargetSite: p.TargetSite, TargetName: p.TargetName,
		})
	}
	for _, p := range portals {
		realm.Portals = append(realm.Portals, server.PortalInfo{ID: p.ID, Name: p.Name, From: p.From,
			TargetRealm: p.TargetRealm, TargetPlace: p.TargetPlace, TargetName: p.TargetName, TargetSite: p.TargetSite})
	}
	realm.PlaceName = func(uri string) string {
		pl.mu.Lock()
		defer pl.mu.Unlock()
		return pl.names[uri]
	}
	fed, err := federation.New(federation.Options{
		ID: cfg.ID, Name: realm.Config.Name, Username: cfg.Username, BaseURL: realm.Config.BaseURL, DataDir: cfg.DataDir,
		Key: key, Store: &storeAdapter{realm: realm, places: pl}, Sessions: &sessions{realm}, Places: pl,
		Peers: cfg.Peers, Portals: portals, Logger: realm.Log.With("component", "federation"),
		OnDirect: func(sender map[string]any, a federation.Activity) bool {
			return realm.OnDirectMessage != nil && realm.OnDirectMessage(sender, a)
		},
	})
	if err != nil {
		return nil, err
	}
	realm.Peers = append([]string(nil), cfg.Peers...)
	if u, err := url.Parse(realm.Config.BaseURL); err == nil {
		realm.Handle = cfg.Username + "@" + u.Host
	}
	realm.Fediverse = fediverse{fed}
	fed.Mount(realm.Mux)
	maps.Copy(realm.ActorExtensions, fed.ActorFields())
	return fed, nil
}

// ---- places: realm-server place URIs are <base>/sites/<site>/places/<QueryEscape(key)> ----

type places struct {
	realm *server.Realm
	mu    sync.Mutex
	names map[string]string
}

func (p *places) set(uri, name string) { p.mu.Lock(); p.names[uri] = name; p.mu.Unlock() }

func (p *places) parse(uri string) (site, key string, ok bool) {
	prefix := p.realm.Config.BaseURL + "/sites/"
	if !strings.HasPrefix(uri, prefix) {
		return "", "", false
	}
	parts := strings.Split(uri[len(prefix):], "/")
	if len(parts) != 3 || parts[1] != "places" {
		return "", "", false
	}
	site, err1 := url.PathUnescape(parts[0])
	key, err2 := url.QueryUnescape(parts[2])
	if err1 != nil || err2 != nil || site == "" || key == "" {
		return "", "", false
	}
	for _, s := range p.realm.Config.Sites {
		if s.ID == site {
			return site, key, true
		}
	}
	return "", "", false
}

func (p *places) Get(uri string) (federation.Place, bool) {
	_, key, ok := p.parse(uri)
	if !ok {
		return federation.Place{}, false
	}
	p.mu.Lock()
	name := p.names[uri]
	p.mu.Unlock()
	if name == "" {
		name = key
	}
	return federation.Place{ID: uri, Name: name}, true
}

// ---- sessions: reuse the realm server's bearer-token auth ----

type sessions struct{ realm *server.Realm }

func (s *sessions) Current(r *http.Request, _ map[string]any) (*federation.Session, bool) {
	ss, err := s.realm.SessionFromRequest(r)
	if err != nil {
		return nil, false
	}
	out := &federation.Session{ID: ss.ID, Visitor: s.realm.URIs.Visitor(ss.VisitorID), Name: ss.Nick}
	if ss.Profile != nil {
		b, _ := json.Marshal(ss.Profile)
		_ = json.Unmarshal(b, &out.Profile)
	}
	if ss.CurrentPlace != "" {
		out.Place = s.realm.URIs.Place(ss.SiteID, ss.CurrentPlace)
	}
	return out, true
}

func (s *sessions) Create(r *http.Request, placeURI, visitor string, carry federation.Carry) (*federation.Session, error) {
	pl := &places{realm: s.realm}
	site, key, ok := pl.parse(placeURI)
	if !ok {
		return nil, fmt.Errorf("unknown place %s", placeURI)
	}
	// The new session is locked to the page's origin, which must be one the target site registered.
	st, _ := s.realm.Config.Site(site)
	origin := r.Header.Get("Origin")
	allowed := false
	for _, o := range st.Origins {
		allowed = allowed || o == origin
	}
	switch {
	case origin == "" && len(st.Origins) > 0: // not a browser
		origin = st.Origins[0]
	case !allowed:
		return nil, federation.ErrStatus(403, "origin not registered for this site")
	}
	vid := ""
	if prefix := s.realm.URIs.Visitor(""); strings.HasPrefix(visitor, prefix) {
		vid, _ = url.PathUnescape(visitor[len(prefix):])
	}
	var prof *session.Profile
	if carry.Profile != nil { // vouched for by a peered realm: the visitor chose to travel as themselves
		b, _ := json.Marshal(carry.Profile)
		var p session.Profile
		if json.Unmarshal(b, &p) == nil && p.Actor != "" && p.Handle != "" {
			p.Via = carry.From
			prof = &p
		}
	}
	is, err := s.realm.IssueSession(server.IssueInput{SiteID: site, Origin: origin, Place: key, VisitorID: vid, Nick: carry.Name, Profile: prof})
	if err != nil {
		return nil, err
	}
	extra := map[string]any{"token": is.Token, "expiresAt": is.ExpiresAt, "realm": s.realm.URIs.Actor(), "stream": s.realm.URIs.Stream(), "siteId": site, "nick": is.Session.Nick}
	if p := is.Session.Profile; p != nil { // signed in on arrival: same realm, or chose to travel as themselves
		extra["profile"] = p
		if s.realm.SignResume != nil {
			extra["resume"] = s.realm.SignResume(*p, origin)
		}
	}
	out := &federation.Session{
		ID: is.Session.ID, Visitor: s.realm.URIs.Visitor(is.Session.VisitorID), Name: is.Session.Nick, Place: placeURI,
		Extra: extra,
	}
	if p := is.Session.Profile; p != nil {
		b, _ := json.Marshal(p)
		_ = json.Unmarshal(b, &out.Profile)
	}
	return out, nil
}

func (s *sessions) LeavePlace(id string) { s.realm.Sessions.SetPlace(id, "") }

// ---- store ----

type storeAdapter struct {
	realm  *server.Realm
	places *places
}

func (a *storeAdapter) Append(act federation.Activity, source string) bool {
	if _, dup := a.realm.Store.Get(fmt.Sprint(act["id"])); dup {
		return false
	}
	site := ""
	if source == "" {
		for _, k := range []string{"location", "origin"} {
			if s, _, ok := a.places.parse(idOf(act[k])); ok {
				site = s
				break
			}
		}
	}
	a.realm.Store.Append(store.AppendInput{SiteID: site, Federated: true, ReceivedFrom: source, Activity: as2.Activity(act)})
	return true
}

func entry(it store.Item) federation.Entry {
	return federation.Entry{Seq: it.Seq, Activity: map[string]any(it.Activity), Federated: it.Federated, Source: it.ReceivedFrom}
}

func (a *storeAdapter) OnAppend(fn func(federation.Entry)) func() {
	return a.realm.Store.OnAppend(func(it store.Item) { fn(entry(it)) })
}

func (a *storeAdapter) Recent(n int) []federation.Entry {
	all := a.realm.Store.Since(0, 1<<30)
	out := []federation.Entry{}
	for i := len(all) - 1; i >= 0 && len(out) < n; i-- {
		if all[i].Federated {
			out = append(out, entry(all[i]))
		}
	}
	return out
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

// fediverse lets the realm's groups be followable actors.
type fediverse struct{ fed *federation.Federation }

func (v fediverse) AddActor(id, username, dataID string) (server.FediActor, error) {
	return v.fed.AddActor(id, username, dataID)
}
