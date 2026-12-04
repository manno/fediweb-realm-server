// Package server wires the realm's HTTP API: anonymous sessions, event ingestion,
// an ActivityPub-shaped outbox, dereferenceable AS2 objects and an SSE feed.
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"fediweb/realm/as2"
	"fediweb/realm/config"
	"fediweb/realm/nickname"
	"fediweb/realm/session"
	"fediweb/realm/store"
	"fediweb/realm/token"
)

const apJSON = "application/activity+json; charset=utf-8"

// Realm is the realm server. Other packages (federation) register routes on Mux,
// merge fields into ActorExtensions and use Store / Sessions / IssueSession.
type Realm struct {
	Config   config.Config
	URIs     as2.URIs
	Store    store.Store
	Sessions *session.Store
	Mux      *http.ServeMux
	// Log is where the realm and its parts log; New sets slog.Default().
	Log *slog.Logger

	// ActorExtensions are merged into GET /actor (publicKey, endpoints.sharedInbox, ...).
	ActorExtensions map[string]any
	// Portals and PlaceName are filled in by the federation package for GET /api/map.
	Portals   []PortalInfo
	PlaceName func(uri string) string
	// Peers lists the realms this one is federated with (actor URIs), for GET /api/map.
	Peers []string
	// Resume, when set (by the identity package), turns the {resume} of POST /sessions into
	// a signed-in profile. A failed resume falls back to an anonymous session.
	Resume func(resume, siteID, origin string) (*session.Profile, error)
	// SignResume (identity package) makes a resume token, e.g. for someone arriving signed in
	// through a portal on a site of another origin.
	SignResume func(p session.Profile, origin string) string
	// OnDirectMessage (identity package) sees Create activities sent to the realm's inbox by
	// non-peers, e.g. a sign-in code. sender is the signer's actor document. true = handled.
	OnDirectMessage func(sender, activity map[string]any) bool
	// Handle is the realm actor's fediverse handle, "name@host" (set by the federation package).
	Handle string
	// Fediverse, set by the federation package, lets other parts of the realm (groups) have
	// fediverse actors of their own that accounts can follow. nil without federation.
	Fediverse Fediverse

	sites    map[string]config.Site
	ipMu     sync.Mutex
	ipWin    map[string]*window
	done     chan struct{}
	closeOne sync.Once
}

// Fediverse makes extra actors of this realm followable (see federation.LocalActor).
type Fediverse interface {
	// AddActor: id is the actor document the caller serves; username its WebFinger name
	// (letters, digits, _); dataID names its key and followers in the realm's data directory.
	AddActor(id, username, dataID string) (FediActor, error)
}

// FediActor is one followable actor: merge Fields into its document, route POSTs to its
// inbox to Inbox, and Publish what its followers should get.
type FediActor interface {
	Fields() map[string]any
	Inbox(w http.ResponseWriter, r *http.Request)
	Followers() int
	Publish(activity map[string]any)
}

type window struct {
	start time.Time
	count int
}

// New builds a realm. st may be nil (memory store).
func New(cfg config.Config, st store.Store) (*Realm, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	if st == nil {
		st = store.NewMemory(0)
	}
	r := &Realm{
		Config:          cfg,
		URIs:            as2.URIs{Base: cfg.BaseURL},
		Store:           st,
		Sessions:        session.New(0),
		Mux:             http.NewServeMux(),
		Log:             slog.Default(),
		ActorExtensions: map[string]any{},
		sites:           map[string]config.Site{},
		ipWin:           map[string]*window{},
		done:            make(chan struct{}),
	}
	for _, s := range cfg.Sites {
		r.sites[s.ID] = s
	}
	r.routes()
	go r.sweep()
	return r, nil
}

// Handler is the full HTTP handler (mux wrapped in CORS, requests logged at debug level).
func (r *Realm) Handler() http.Handler { return r.logRequests(cors(r.Mux)) }

// Close ends open SSE streams and background work.
func (r *Realm) Close() { r.closeOne.Do(func() { close(r.done) }) }

func (r *Realm) sweep() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-r.done:
			return
		case <-t.C:
			r.Sessions.Sweep()
		}
	}
}

// ---- sessions & auth ------------------------------------------------------------

type IssueInput struct {
	SiteID    string
	Origin    string
	VisitorID string // reuse a visitor (portal handoff); empty = new anonymous visitor
	Place     string
	// Profile signs the new session in. When nil and VisitorID is reused, the visitor's
	// current profile carries over (local portals keep you signed in).
	Profile *session.Profile
	// Nick is the visitor's pseudonym; empty = keep the reused visitor's, else derive one.
	Nick string
}

type Issued struct {
	Session   session.Session
	Token     string
	ExpiresAt time.Time
}

// IssueSession mints a session + token. Also used for portal handoff arrivals.
func (r *Realm) IssueSession(in IssueInput) (Issued, error) {
	if _, ok := r.sites[in.SiteID]; !ok {
		return Issued{}, fmt.Errorf("unknown site %q", in.SiteID)
	}
	if in.VisitorID != "" {
		if in.Profile == nil {
			in.Profile = r.Sessions.ProfileOf(in.VisitorID)
		}
		if in.Nick == "" {
			in.Nick = r.Sessions.NickOf(in.VisitorID)
		}
	} else {
		in.VisitorID = "anon-" + session.UUID()
	}
	if in.Nick == "" {
		in.Nick = nickname.Of(r.URIs.Visitor(in.VisitorID))
	}
	s := r.Sessions.Create(session.CreateInput{SiteID: in.SiteID, Origin: in.Origin, VisitorID: in.VisitorID, Place: in.Place, Profile: in.Profile, Nick: in.Nick})
	return r.issue(*s), nil
}

func (r *Realm) issue(s session.Session) Issued {
	exp := time.Now().Add(time.Duration(r.Config.TokenTTLSeconds) * time.Second).Truncate(time.Second)
	tok := token.Sign(token.Claims{SID: s.ID, Site: s.SiteID, Origin: s.Origin, Exp: exp.Unix()}, r.Config.TokenSecret)
	return Issued{Session: s, Token: tok, ExpiresAt: exp}
}

// AuthError carries the HTTP status for a failed SessionFromRequest.
type AuthError struct {
	Code int
	Msg  string
}

func (e *AuthError) Error() string { return e.Msg }

// SessionFromRequest resolves the bearer token (or ?token= for EventSource) to a live
// session and enforces that the request comes from the token's origin.
func (r *Realm) SessionFromRequest(req *http.Request) (session.Session, error) {
	tok := ""
	if h := req.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		tok = h[7:]
	} else if req.Method == http.MethodGet {
		tok = req.URL.Query().Get("token")
	}
	if tok == "" {
		return session.Session{}, &AuthError{401, "missing bearer token"}
	}
	c, err := token.Verify(tok, r.Config.TokenSecret, time.Now())
	if err != nil {
		return session.Session{}, &AuthError{401, err.Error()}
	}
	// Browsers send Origin on cross-origin POST and cross-origin EventSource.
	// A missing Origin is accepted for GETs only (same-origin or non-browser clients).
	origin := req.Header.Get("Origin")
	if (origin != "" && origin != c.Origin) || (origin == "" && req.Method != http.MethodGet) {
		return session.Session{}, &AuthError{403, "origin does not match session"}
	}
	s, ok := r.Sessions.Get(c.SID)
	if !ok {
		return session.Session{}, &AuthError{401, "session expired"}
	}
	return s, nil
}

func (r *Realm) ipAllowed(ip string) bool {
	const max, win = 30, time.Minute // 30 new sessions per IP per minute
	r.ipMu.Lock()
	defer r.ipMu.Unlock()
	now := time.Now()
	w := r.ipWin[ip]
	if w == nil || now.Sub(w.start) > win {
		if len(r.ipWin) > 50_000 {
			r.ipWin = map[string]*window{}
		}
		r.ipWin[ip] = &window{start: now, count: 1}
		return true
	}
	w.count++
	return w.count <= max
}

// ---- helpers --------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, code int, ct string, v any) {
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
func ok(w http.ResponseWriter, code int, v any) {
	writeJSON(w, code, "application/json; charset=utf-8", v)
}
func as(w http.ResponseWriter, v any) { writeJSON(w, 200, apJSON, v) }
func fail(w http.ResponseWriter, code int, msg string) {
	ok(w, code, map[string]string{"error": msg})
}
func failAuth(w http.ResponseWriter, err error) {
	if ae, ok := errors.AsType[*AuthError](err); ok {
		fail(w, ae.Code, ae.Msg)
		return
	}
	fail(w, 401, err.Error())
}

const bodyLimit = 16 << 10

func decodeBody(w http.ResponseWriter, req *http.Request) (map[string]any, error) {
	var m map[string]any
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, bodyLimit)).Decode(&m); err != nil {
		return nil, errors.New("body must be a JSON object")
	}
	return m, nil
}

func clientIP(req *http.Request) string {
	// X-Forwarded-For is trusted as-is, which assumes a reverse proxy sets it. Without one,
	// clients can pick their own IP and dodge the per-IP limits.
	if f := req.Header.Get("X-Forwarded-For"); f != "" {
		return strings.TrimSpace(strings.Split(f, ",")[0])
	}
	h, _, err := net.SplitHostPort(req.RemoteAddr)
	if err != nil {
		return req.RemoteAddr
	}
	return h
}

// cors reflects any origin: no cookies are used and write endpoints enforce origin themselves.
func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if o := req.Header.Get("Origin"); o != "" {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", o)
			h.Add("Vary", "Origin")
			if req.Method == http.MethodOptions {
				h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
				h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, Last-Event-ID")
				h.Set("Access-Control-Max-Age", "600")
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, req)
	})
}

// ---- routes ---------------------------------------------------------------------

func (r *Realm) routes() {
	m := r.Mux
	m.HandleFunc("POST /sessions", r.postSession)
	m.HandleFunc("POST /sessions/refresh", r.refreshSession)
	m.HandleFunc("POST /events", r.postEvent)
	m.HandleFunc("GET /actor", r.getActor)
	m.HandleFunc("GET /outbox", r.getOutbox)
	m.HandleFunc("GET /activities/{id}", r.getActivity)
	m.HandleFunc("GET /visitors/{vid}", r.getVisitor)
	m.HandleFunc("GET /sites/{sid}", r.getSite)
	m.HandleFunc("GET /sites/{sid}/places/{key}", r.getThing("Place"))
	m.HandleFunc("GET /sites/{sid}/objects/{key}", r.getThing("Object"))
	m.HandleFunc("GET /stream", r.stream)
	m.HandleFunc("GET /api/presence", r.getPresence)
	m.HandleFunc("GET /api/map", r.getMap)
	m.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		ok(w, 200, map[string]any{"ok": true, "sessions": r.Sessions.Len(), "outbox": r.Store.OutboxCount()})
	})
}

// POST /sessions {siteId}: anonymous session locked to a registered site origin.
func (r *Realm) postSession(w http.ResponseWriter, req *http.Request) {
	body, err := decodeBody(w, req)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	siteID, _ := body["siteId"].(string)
	if siteID == "" {
		fail(w, 400, "siteId is required")
		return
	}
	site, found := r.sites[siteID]
	if !found {
		fail(w, 404, "unknown site")
		return
	}
	origin := req.Header.Get("Origin")
	if origin == "" || !SiteHasOrigin(site, origin) {
		fail(w, 403, "origin not registered for this site")
		return
	}
	if !r.ipAllowed(clientIP(req)) {
		fail(w, 429, "too many sessions")
		return
	}
	var profile *session.Profile
	resumeErr := ""
	if resume, _ := body["resume"].(string); resume != "" && r.Resume != nil {
		if profile, err = r.Resume(resume, siteID, origin); err != nil {
			profile, resumeErr = nil, err.Error()
		}
	}
	is, _ := r.IssueSession(IssueInput{SiteID: siteID, Origin: origin, Profile: profile})
	out := r.SessionJSON(is)
	if resumeErr != "" {
		out["resumeError"] = resumeErr
	}
	ok(w, 201, out)
}

// SessionJSON is the body POST /sessions answers with; others that mint sessions reuse it.
func (r *Realm) SessionJSON(is Issued) map[string]any {
	out := map[string]any{
		"token":     is.Token,
		"expiresAt": is.ExpiresAt.UTC().Format(time.RFC3339),
		"sessionId": is.Session.ID,
		"visitor":   r.URIs.Visitor(is.Session.VisitorID),
		"nick":      is.Session.Nick,
		"realm":     r.URIs.Actor(),
		"stream":    r.URIs.Stream(),
	}
	if is.Session.Profile != nil {
		out["profile"] = is.Session.Profile
	}
	return out
}

// SiteHasOrigin reports whether origin is one of the site's registered browser origins.
func SiteHasOrigin(site config.Site, origin string) bool {
	return slices.Contains(site.Origins, origin)
}

// Site returns a registered site.
func (r *Realm) Site(id string) (config.Site, bool) {
	s, ok := r.sites[id]
	return s, ok
}

// ClientIP is the request's client address (X-Forwarded-For first, see clientIP).
func ClientIP(req *http.Request) string { return clientIP(req) }

// POST /sessions/refresh: valid token -> fresh token, same session and visitor.
func (r *Realm) refreshSession(w http.ResponseWriter, req *http.Request) {
	s, err := r.SessionFromRequest(req)
	if err != nil {
		failAuth(w, err)
		return
	}
	r.Sessions.Touch(s.ID)
	is := r.issue(s)
	ok(w, 200, map[string]any{"token": is.Token, "expiresAt": is.ExpiresAt.UTC().Format(time.RFC3339), "sessionId": s.ID})
}

// POST /events: arrive | interact | private.
func (r *Realm) postEvent(w http.ResponseWriter, req *http.Request) {
	s, err := r.SessionFromRequest(req)
	if err != nil {
		failAuth(w, err)
		return
	}
	body, err := decodeBody(w, req)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	ev, err := as2.ParseEvent(body)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	rl := r.Config.RateLimit
	if !r.Sessions.Consume(s.ID, rl.Events, time.Duration(rl.WindowSeconds)*time.Second) {
		fail(w, 429, "slow down")
		return
	}
	act := as2.Build(r.URIs, r.Config.ExtensionNamespace, ev,
		as2.Author{VisitorID: s.VisitorID, Name: s.Nick, SiteID: s.SiteID, CurrentPlace: s.CurrentPlace, Signed: Signed(s.Profile)},
		session.UUID(), time.Now())
	if ev.Type == "arrive" {
		r.Sessions.SetPlace(s.ID, ev.Place)
	}
	it := r.Store.Append(store.AppendInput{SiteID: s.SiteID, Federated: ev.Type != "private", Activity: act})
	ok(w, 202, map[string]any{"id": act.ID(), "federated": it.Federated, "seq": it.Seq})
}

func (r *Realm) getActor(w http.ResponseWriter, _ *http.Request) {
	a := map[string]any{
		"@context":          []any{as2.NS, "https://w3id.org/security/v1"},
		"id":                r.URIs.Actor(),
		"type":              "Service",
		"preferredUsername": r.Config.Name,
		"name":              r.Config.Name,
		"inbox":             r.URIs.Inbox(),
		"outbox":            r.URIs.Outbox(),
	}
	maps.Copy(a, r.ActorExtensions)
	as(w, a)
}

// GET /outbox[?page=n]: OrderedCollection / OrderedCollectionPage, newest first.
func (r *Realm) getOutbox(w http.ResponseWriter, req *http.Request) {
	size := r.Config.OutboxPageSize
	total := r.Store.OutboxCount()
	last := max(1, (total+size-1)/size)
	ob := r.URIs.Outbox()
	ctx := as2.Context(r.Config.ExtensionNamespace)
	if !req.URL.Query().Has("page") {
		as(w, map[string]any{
			"@context": ctx, "id": ob, "type": "OrderedCollection", "totalItems": total,
			"first": ob + "?page=1", "last": fmt.Sprintf("%s?page=%d", ob, last),
		})
		return
	}
	page, err := strconv.Atoi(req.URL.Query().Get("page"))
	if err != nil || page < 1 {
		fail(w, 400, "page must be a positive integer")
		return
	}
	items := []as2.Activity{}
	for _, it := range r.Store.OutboxPage(page, size) {
		items = append(items, it.Activity.WithoutContext())
	}
	p := map[string]any{
		"@context": ctx, "id": fmt.Sprintf("%s?page=%d", ob, page), "type": "OrderedCollectionPage",
		"partOf": ob, "totalItems": total, "orderedItems": items,
	}
	if page < last {
		p["next"] = fmt.Sprintf("%s?page=%d", ob, page+1)
	}
	if page > 1 {
		p["prev"] = fmt.Sprintf("%s?page=%d", ob, page-1)
	}
	as(w, p)
}

func (r *Realm) getActivity(w http.ResponseWriter, req *http.Request) {
	it, found := r.Store.Get(r.URIs.Activity(req.PathValue("id")))
	if !found || !it.Federated { // private activities are not dereferenceable
		fail(w, 404, "not found")
		return
	}
	as(w, it.Activity)
}

func (r *Realm) getVisitor(w http.ResponseWriter, req *http.Request) {
	vid := req.PathValue("vid")
	if !r.Sessions.HasVisitor(vid) {
		fail(w, 404, "not found")
		return
	}
	name := r.Sessions.NickOf(vid)
	if name == "" {
		name = nickname.Of(r.URIs.Visitor(vid))
	}
	p := as2.PersonActor(r.URIs.Visitor(vid), name, Signed(r.Sessions.ProfileOf(vid)))
	p["@context"] = as2.Context(r.Config.ExtensionNamespace)
	as(w, p)
}

// Signed is the public part of a signed-in profile for activities, nil when anonymous.
func Signed(p *session.Profile) *as2.Signed {
	if p == nil {
		return nil
	}
	return &as2.Signed{Name: p.Name, Handle: p.Handle, Avatar: p.Avatar, URL: p.URL}
}

func (r *Realm) getSite(w http.ResponseWriter, req *http.Request) {
	s, found := r.sites[req.PathValue("sid")]
	if !found {
		fail(w, 404, "not found")
		return
	}
	name := s.Name
	if name == "" {
		name = s.ID
	}
	site := map[string]any{
		"@context": as2.Context(r.Config.ExtensionNamespace), "id": r.URIs.Site(s.ID),
		"type": "Service", "name": name, "attributedTo": r.URIs.Actor(),
	}
	if len(s.Origins) > 0 {
		site["url"] = s.Origins[0]
	}
	as(w, site)
}

func (r *Realm) getThing(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		sid, key := req.PathValue("sid"), req.PathValue("key")
		if _, found := r.sites[sid]; !found {
			fail(w, 404, "not found")
			return
		}
		id := r.URIs.Place(sid, key)
		if kind == "Object" {
			id = r.URIs.Object(sid, key)
		}
		as(w, map[string]any{
			"@context": as2.Context(r.Config.ExtensionNamespace), "id": id,
			"type": kind, "name": key, "attributedTo": r.URIs.Site(sid),
		})
	}
}

// GET /stream[?site=<id>][&token=<session token>]
// Public: federated activities (event: activity), optionally one site. With a token:
// also that site's private interactions (event: private). Last-Event-ID replays.
func (r *Realm) stream(w http.ResponseWriter, req *http.Request) {
	privateSite := ""
	if req.URL.Query().Get("token") != "" {
		s, err := r.SessionFromRequest(req)
		if err != nil {
			failAuth(w, err)
			return
		}
		privateSite = s.SiteID
	}
	siteFilter := req.URL.Query().Get("site")
	if _, found := r.sites[siteFilter]; siteFilter != "" && !found {
		fail(w, 404, "unknown site")
		return
	}
	fl, canFlush := w.(http.Flusher)
	if !canFlush {
		fail(w, 500, "streaming unsupported")
		return
	}
	lastID := req.Header.Get("Last-Event-ID")
	if lastID == "" {
		lastID = req.URL.Query().Get("lastEventId")
	}

	visible := func(it store.Item) bool {
		return (it.Federated || (privateSite != "" && it.SiteID == privateSite)) &&
			(siteFilter == "" || it.SiteID == siteFilter)
	}
	// Listener must not block ingestion: buffer and drop the client if it can't keep up.
	ch := make(chan store.Item, 256)
	overflow := make(chan struct{})
	var once sync.Once
	off := r.Store.OnAppend(func(it store.Item) {
		if !visible(it) {
			return
		}
		select {
		case ch <- it:
		default:
			once.Do(func() { close(overflow) })
		}
	})
	defer off()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	fmt.Fprint(w, "retry: 3000\n: connected\n\n")

	var sent int64
	write := func(it store.Item) {
		if it.Seq <= sent {
			return // already delivered via replay
		}
		sent = it.Seq
		ev := "activity"
		if !it.Federated {
			ev = "private"
		}
		b, _ := json.Marshal(it.Activity)
		fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", it.Seq, ev, b)
	}
	if n, err := strconv.ParseInt(lastID, 10, 64); err == nil {
		for _, it := range r.Store.Since(n, 0) {
			if visible(it) {
				write(it)
			}
		}
	}
	fl.Flush()

	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-req.Context().Done():
			return
		case <-r.done:
			return
		case <-overflow:
			return
		case it := <-ch:
			write(it)
			fl.Flush()
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		}
	}
}
