// Package fedtest is a minimal host for the federation package's own tests: just enough
// (actor, outbox, places, anonymous sessions, arrivals) to run two federated realms in one
// test. The realm server (package server, with federation/realmfed) is the real host.
package fedtest

import (
	"fediweb/realm/nickname"
	"log/slog"
	"maps"

	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"fediweb/realm/federation"
)

//go:embed configs
var ConfigFS embed.FS

type PlaceConfig struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Config struct {
	ID       string              `json:"id"`
	Name     string              `json:"name"`
	Username string              `json:"username"`
	Summary  string              `json:"summary"`
	BaseURL  string              `json:"baseUrl"`
	Port     int                 `json:"port"`
	Theme    map[string]string   `json:"theme"`
	Peers    []string            `json:"peers"`
	Places   []PlaceConfig       `json:"places"`
	Portals  []federation.Portal `json:"portals"` // From is a place slug here
	DataDir  string              `json:"-"`
	Logger   *slog.Logger        `json:"-"`
}

func LoadConfig(path string) (Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if err != nil {
		b, err = fs.ReadFile(ConfigFS, path)
	}
	if err != nil {
		return c, err
	}
	return c, json.Unmarshal(b, &c)
}

type Realm struct {
	Config Config
	Fed    *federation.Federation
	Store  *MemStore
	Mux    *http.ServeMux
	srv    *http.Server
}

type places struct {
	base string
	list []federation.Place
}

func (p *places) uri(slug string) string { return p.base + "/places/" + slug }
func (p *places) Get(k string) (federation.Place, bool) {
	for _, pl := range p.list {
		if pl.ID == k || pl.ID == p.uri(k) {
			return pl, true
		}
	}
	return federation.Place{}, false
}

type session struct{ id, visitor, place string }

type sessions struct {
	base string
	mu   sync.Mutex
	m    map[string]*session
}

func (s *sessions) new(place string) *session {
	x := &session{id: newID(), visitor: s.base + "/visitors/" + newID(), place: place}
	s.mu.Lock()
	s.m[x.id] = x
	s.mu.Unlock()
	return x
}

func (s *sessions) get(id string) (*session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	x, ok := s.m[id]
	return x, ok
}

// The stand-in uses the session id in the body; the real server uses its bearer token.
func (s *sessions) Current(_ *http.Request, body map[string]any) (*federation.Session, bool) {
	id, _ := body["sessionId"].(string)
	x, ok := s.get(id)
	if !ok {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return &federation.Session{ID: x.id, Visitor: x.visitor, Place: x.place}, true
}

func (s *sessions) Create(_ *http.Request, place, _ string, carry federation.Carry) (*federation.Session, error) {
	x := s.new(place)
	return &federation.Session{ID: x.id, Visitor: x.visitor, Name: carry.Name, Place: place}, nil
}

func (s *sessions) LeavePlace(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if x, ok := s.m[id]; ok {
		x.place = ""
	}
}

func newID() string {
	// reuse federation's uuid generator via a throwaway activity id would be odd; keep a local one
	return fmt.Sprintf("%x", time.Now().UnixNano()) + randHex(8)
}

// New builds the stand-in realm. Call Serve(listener) to start it.
func New(cfg Config) (*Realm, error) {
	base := strings.TrimRight(cfg.BaseURL, "/")
	cfg.BaseURL = base
	pl := &places{base: base}
	for _, p := range cfg.Places {
		pl.list = append(pl.list, federation.Place{ID: pl.uri(p.ID), Name: p.Name})
	}
	portals := make([]federation.Portal, len(cfg.Portals))
	for i, p := range cfg.Portals {
		p.From = pl.uri(p.From)
		portals[i] = p
	}
	key, err := federation.LoadOrCreateKey(cfg.DataDir, cfg.ID)
	if err != nil {
		return nil, err
	}
	store := NewMemStore()
	ss := &sessions{base: base, m: map[string]*session{}}
	fed, err := federation.New(federation.Options{
		ID: cfg.ID, Name: cfg.Name, Username: cfg.Username, BaseURL: base, DataDir: cfg.DataDir,
		Key: key, Store: store, Sessions: ss, Places: pl, Peers: cfg.Peers, Portals: portals, Logger: cfg.Logger,
	})
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	fed.Mount(mux)
	r := &Realm{Config: cfg, Fed: fed, Store: store, Mux: mux}
	r.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	ap := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/activity+json")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		json.NewEncoder(w).Encode(v)
	}
	jsonOut := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /actor", func(w http.ResponseWriter, _ *http.Request) {
		a := map[string]any{"@context": []string{federation.AS2, federation.SEC}, "id": fed.ActorID(), "type": "Service",
			"name": cfg.Name, "summary": cfg.Summary, "url": base + "/", "outbox": base + "/outbox"}
		maps.Copy(a, fed.ActorFields())
		ap(w, a)
	})
	mux.HandleFunc("GET /outbox", func(w http.ResponseWriter, _ *http.Request) {
		items := store.Local(50)
		ap(w, map[string]any{"@context": federation.AS2, "id": base + "/outbox", "type": "OrderedCollection", "totalItems": len(items), "orderedItems": items})
	})
	mux.HandleFunc("GET /places/{slug}", func(w http.ResponseWriter, q *http.Request) {
		p, ok := pl.Get(q.PathValue("slug"))
		if !ok {
			jsonOut(w, 404, map[string]string{"error": "no such place"})
			return
		}
		ap(w, map[string]any{"@context": federation.AS2, "id": p.ID, "type": "Place", "name": p.Name, "attributedTo": fed.ActorID()})
	})
	mux.HandleFunc("GET /visitors/{id}", func(w http.ResponseWriter, q *http.Request) {
		ap(w, map[string]any{"@context": federation.AS2, "id": base + q.URL.Path, "type": "Person", "name": nickname.Of(base + q.URL.Path), "anonymous": true})
	})
	mux.HandleFunc("GET /activities/{id}", func(w http.ResponseWriter, q *http.Request) {
		e, ok := store.Get(base + q.URL.Path)
		if !ok {
			jsonOut(w, 404, map[string]string{"error": "not found"})
			return
		}
		ap(w, e.Activity)
	})
	mux.HandleFunc("GET /api/realm", func(w http.ResponseWriter, _ *http.Request) {
		var ps []map[string]string
		for i, p := range pl.list {
			ps = append(ps, map[string]string{"slug": cfg.Places[i].ID, "id": p.ID, "name": p.Name})
		}
		var pts []map[string]string
		for _, p := range portals {
			pts = append(pts, map[string]string{"id": p.ID, "from": p.From, "name": p.Name, "targetSite": p.TargetSite})
		}
		jsonOut(w, 200, map[string]any{"name": cfg.Name, "actor": fed.ActorID(), "theme": cfg.Theme, "places": ps, "portals": pts, "peers": cfg.Peers})
	})
	mux.HandleFunc("POST /api/sessions", func(w http.ResponseWriter, _ *http.Request) {
		x := ss.new("")
		jsonOut(w, 200, map[string]string{"sessionId": x.id, "visitor": x.visitor})
	})
	mux.HandleFunc("POST /api/arrive", func(w http.ResponseWriter, q *http.Request) {
		var body struct{ SessionID, Place string }
		json.NewDecoder(q.Body).Decode(&body)
		x, ok := ss.get(body.SessionID)
		if !ok {
			jsonOut(w, 404, map[string]string{"error": "unknown session"})
			return
		}
		p, ok := pl.Get(body.Place)
		if !ok {
			jsonOut(w, 404, map[string]string{"error": "unknown place"})
			return
		}
		ss.mu.Lock()
		prevID := x.place
		x.place = p.ID
		ss.mu.Unlock()
		if prevID == p.ID {
			jsonOut(w, 200, map[string]bool{"unchanged": true})
			return
		}
		a := federation.Activity{"@context": federation.AS2, "id": base + "/activities/" + newID(), "type": "Arrive",
			"actor":     map[string]any{"id": x.visitor, "type": "Person", "name": nickname.Of(x.visitor), "anonymous": true},
			"location":  map[string]any{"id": p.ID, "type": "Place", "name": p.Name, "realmName": cfg.Name},
			"published": time.Now().UTC().Format(time.RFC3339Nano), "to": []any{federation.Public}}
		if prev, ok := pl.Get(prevID); ok && prevID != "" {
			a["origin"] = map[string]any{"id": prev.ID, "type": "Place", "name": prev.Name, "realmName": cfg.Name}
		}
		a["summary"] = federation.Describe(a)
		store.Append(a, "")
		jsonOut(w, 200, map[string]any{"activity": a})
	})
	return r, nil
}

func (r *Realm) Serve(l net.Listener) error {
	return r.srv.Serve(l)
}

func (r *Realm) Close() error {
	return r.srv.Close()
}
