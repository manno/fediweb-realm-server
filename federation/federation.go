// Package federation connects realm servers: static peering, HTTP-signed outbox → inbox
// delivery, portals with handoff tokens (Travel at the origin realm, Arrive with origin at
// the destination), a "recently here" feed, and WebFinger + Follow so Mastodon-style
// servers can follow a realm.
package federation

import (
	"bytes"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"crypto/rand"
)

const (
	apAccept   = `application/activity+json, application/ld+json; profile="https://www.w3.org/ns/activitystreams"`
	apJSON     = "application/activity+json"
	handoffTTL = 120 * time.Second
	maxBody    = 256 << 10
)

var retryDelays = []time.Duration{time.Second, 5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute}

// ---- what the host realm server provides ----

// Entry is one stored activity. Source is "" for local activities, else the peer actor id.
type Entry struct {
	Seq       int64
	Activity  Activity
	Federated bool // false = private interaction, never leaves the realm
	Source    string
}

type Store interface {
	// Append stores an activity. source is "" for local ones, else the peer actor id it came from.
	// Returns false if an activity with that id already exists.
	Append(a Activity, source string) bool
	OnAppend(fn func(Entry)) (unsubscribe func())
	// Recent returns up to n federated entries (local and from peers), newest first.
	Recent(n int) []Entry
}

type Session struct {
	ID      string
	Visitor string // visitor actor URI
	Name    string // the visitor's pseudonym ("Velvet Finch"), "" = derive from Visitor
	// Profile is the signed-in visitor's fediverse profile (JSON object), nil when anonymous.
	// It only crosses a federated portal when the visitor asks for it ({"asMe": true}).
	Profile map[string]any
	Place   string // current place URI, "" if none
	// Extra is merged into the portal arrival response (e.g. a bearer token for the new session).
	Extra map[string]any
}

type Sessions interface {
	// Current returns the caller's session, from the request (bearer token) or the JSON body.
	Current(r *http.Request, body map[string]any) (*Session, bool)
	// Create starts a session for a visitor arriving through a portal at placeURI. visitor is
	// the visitor URI to keep for a portal inside this realm, "" for a new anonymous visitor.
	// carry is what the visitor brings from the origin realm.
	Create(r *http.Request, placeURI, visitor string, carry Carry) (*Session, error)
	LeavePlace(sessionID string)
}

// Carry is what a visitor brings through a portal.
type Carry struct {
	Name    string         // pseudonym ("" = derive one)
	Profile map[string]any // signed-in profile vouched for by the origin realm, nil = anonymous
	From    string         // origin realm actor
}

type Place struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Places interface {
	Get(uri string) (Place, bool)
}

type Portal struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	From        string `json:"from"`        // local place URI
	TargetRealm string `json:"targetRealm"` // peer actor URI, or this realm's own actor for a local portal
	TargetPlace string `json:"targetPlace"` // place URI on the target realm
	TargetSite  string `json:"targetSite"`  // web page the visitor is sent to
	TargetName  string `json:"targetName,omitempty"`
}

type Options struct {
	ID       string // short id for data files
	Name     string // display name of the realm
	Username string // WebFinger: acct:<Username>@<host>
	BaseURL  string
	DataDir  string
	Key      *rsa.PrivateKey
	Store    Store
	Sessions Sessions
	Places   Places
	Peers    []string // actor URIs of peered realms
	Portals  []Portal
	Client   *http.Client
	Logger   *slog.Logger // nil: slog.Default() with a realm attribute
	// OnDirect sees Create activities from servers that aren't peers (e.g. a person's direct
	// message to the realm). sender is the signer's actor document. Return true if handled;
	// otherwise the inbox refuses the activity as before.
	OnDirect func(sender map[string]any, activity Activity) bool
}

type Federation struct {
	o       Options
	base    string
	actorID string
	keyID   string
	host    string
	peers   map[string]bool
	portals map[string][]Portal // by id; several sites of one realm may reuse an id
	state   *fileState
	client  *http.Client
	log     *slog.Logger
	cacheMu sync.Mutex
	actors  map[string]cachedActor
	notesMu sync.Mutex
	notes   map[string]map[string]any
	localMu sync.Mutex
	locals  map[string]*LocalActor // by WebFinger username
}

type cachedActor struct {
	actor map[string]any
	at    time.Time
}

func New(o Options) (*Federation, error) {
	if o.Key == nil || o.Store == nil {
		return nil, fmt.Errorf("federation: Key and Store are required")
	}
	base := strings.TrimRight(o.BaseURL, "/")
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("federation: bad BaseURL %q", o.BaseURL)
	}
	if o.Username == "" {
		o.Username = "realm"
	}
	f := &Federation{
		o: o, base: base, actorID: base + "/actor", keyID: base + "/actor#main-key", host: u.Host,
		peers: map[string]bool{}, portals: map[string][]Portal{}, state: loadState(o.DataDir, o.ID),
		client: o.Client, log: o.Logger, actors: map[string]cachedActor{}, notes: map[string]map[string]any{},
		locals: map[string]*LocalActor{},
	}
	if f.client == nil {
		f.client = &http.Client{Timeout: 10 * time.Second}
	}
	if f.log == nil {
		f.log = slog.Default().With("realm", o.ID)
	}
	for _, p := range o.Peers {
		f.peers[p] = true
	}
	for _, p := range o.Portals {
		f.portals[p.ID] = append(f.portals[p.ID], p)
	}
	o.Store.OnAppend(func(e Entry) {
		if e.Source == "" && e.Federated {
			go f.fanOut(e.Activity)
		}
	})
	return f, nil
}

func (f *Federation) ActorID() string          { return f.actorID }
func (f *Federation) IsPeer(actor string) bool { return f.peers[actor] }

// isLocal reports whether a portal leads to another site of this same realm: no peer,
// no remote key fetch, and the visitor keeps their anonymous id.
func (f *Federation) isLocal(p Portal) bool { return p.TargetRealm == f.actorID }

// ActorFields must be merged into the realm's /actor document.
func (f *Federation) ActorFields() map[string]any {
	return map[string]any{
		"preferredUsername":         f.o.Username,
		"inbox":                     f.base + "/inbox",
		"followers":                 f.base + "/followers",
		"endpoints":                 map[string]any{"sharedInbox": f.base + "/inbox"},
		"publicKey":                 map[string]any{"id": f.keyID, "owner": f.actorID, "publicKeyPem": publicKeyPEM(f.o.Key)},
		"manuallyApprovesFollowers": false,
		"discoverable":              true,
	}
}

// ---- fetching remote actors ----

func (f *Federation) signedGet(u string) (map[string]any, error) {
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", apAccept)
	if err := SignRequest(req, nil, f.keyID, f.o.Key); err != nil {
		return nil, err
	}
	res, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		return nil, fmt.Errorf("GET %s -> %d", u, res.StatusCode)
	}
	var m map[string]any
	return m, json.NewDecoder(io.LimitReader(res.Body, maxBody)).Decode(&m)
}

func (f *Federation) fetchActor(id string, fresh bool) (map[string]any, error) {
	f.cacheMu.Lock()
	c, ok := f.actors[id]
	f.cacheMu.Unlock()
	if ok && !fresh && time.Since(c.at) < time.Hour {
		return c.actor, nil
	}
	a, err := f.signedGet(id)
	if err != nil {
		return nil, err
	}
	f.cacheMu.Lock()
	f.actors[id] = cachedActor{a, time.Now()}
	// A key URL may serve a stub of its actor (GoToSocial: /users/x/main-key answers with the
	// actor's id and key but no inbox). Only a full document may stand in for the actor.
	if aid := str(a, "id"); aid != "" && aid != id && str(a, "inbox") != "" {
		f.actors[aid] = cachedActor{a, time.Now()}
	}
	f.cacheMu.Unlock()
	return a, nil
}

func (f *Federation) fetchKey(keyID string, fresh bool) (*rsa.PublicKey, string, error) {
	a, err := f.fetchActor(strings.SplitN(keyID, "#", 2)[0], fresh)
	if err != nil {
		return nil, "", err
	}
	var keys []map[string]any
	switch pk := a["publicKey"].(type) {
	case map[string]any:
		keys = append(keys, pk)
	case []any:
		for _, k := range pk {
			if m, ok := k.(map[string]any); ok {
				keys = append(keys, m)
			}
		}
	}
	if len(keys) == 0 {
		return nil, "", fmt.Errorf("actor has no public key")
	}
	k := keys[0]
	for _, x := range keys {
		if str(x, "id") == keyID {
			k = x
		}
	}
	pub, err := ParsePublicKeyPEM(str(k, "publicKeyPem"))
	return pub, str(a, "id"), err
}

// PeerName returns the display name of a peer realm (cached), or its host.
func (f *Federation) PeerName(actor string) string {
	if a, err := f.fetchActor(actor, false); err == nil && str(a, "name") != "" {
		return str(a, "name")
	}
	if u, err := url.Parse(actor); err == nil {
		return u.Host
	}
	return actor
}

func inboxOf(a map[string]any) string {
	if ep, ok := a["endpoints"].(map[string]any); ok && str(ep, "sharedInbox") != "" {
		return str(ep, "sharedInbox")
	}
	return str(a, "inbox")
}

// ---- outbound delivery ----

// signer is an actor of this realm that signs what it sends: the realm actor or a LocalActor.
type signer struct {
	keyID string
	key   *rsa.PrivateKey
}

// actor is the signing actor's id (the key id without its fragment), for logs.
func (s signer) actor() string {
	id, _, _ := strings.Cut(s.keyID, "#")
	return id
}

func (f *Federation) self() signer { return signer{f.keyID, f.o.Key} }

func (f *Federation) post(inbox string, activity any) (int, error) {
	return f.postAs(f.self(), inbox, activity)
}

func (f *Federation) postAs(as signer, inbox string, activity any) (int, error) {
	body, _ := json.Marshal(activity)
	req, err := http.NewRequest("POST", inbox, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", apJSON)
	if err := SignRequest(req, body, as.keyID, as.key); err != nil {
		return 0, err
	}
	res, err := f.client.Do(req)
	if err != nil {
		return 0, err
	}
	io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	res.Body.Close()
	if res.StatusCode >= 300 {
		return res.StatusCode, fmt.Errorf("POST %s -> %d", inbox, res.StatusCode)
	}
	return res.StatusCode, nil
}

// deliver posts activity to target (actor id; inbox resolved when empty), retrying with backoff.
func (f *Federation) deliver(target, inbox string, activity Activity, attempt int) {
	f.deliverAs(f.self(), target, inbox, activity, attempt)
}

func (f *Federation) deliverAs(as signer, target, inbox string, activity Activity, attempt int) {
	var status int
	var err error
	if inbox == "" {
		var a map[string]any
		if a, err = f.fetchActor(target, false); err == nil {
			inbox = inboxOf(a)
		}
		if err == nil && inbox == "" {
			if a, err = f.fetchActor(target, true); err == nil {
				inbox = inboxOf(a)
			}
		}
		if err == nil && inbox == "" {
			err = fmt.Errorf("%s has no inbox", target)
		}
	}
	if err == nil {
		status, err = f.postAs(as, inbox, activity)
	}
	if err == nil {
		f.log.Debug("delivered", "type", activity["type"], "inbox", inbox, "as", as.actor())
		return
	}
	permanent := status >= 400 && status < 500 && status != 429
	if permanent || attempt >= len(retryDelays) {
		f.log.Error("delivery failed, giving up", "type", activity["type"], "target", target, "as", as.actor(), "err", err)
		return
	}
	f.log.Warn("delivery failed, will retry", "type", activity["type"], "target", target, "as", as.actor(), "retry", attempt+1, "err", err)
	time.AfterFunc(retryDelays[attempt], func() { f.deliverAs(as, target, inbox, activity, attempt+1) })
}

func (f *Federation) fanOut(a Activity) {
	if !isPublic(a) {
		return // private interactions never leave the realm
	}
	for p := range f.peers {
		go f.deliver(p, "", a, 0)
	}
	f.state.mu.Lock()
	inboxes := map[string]string{}
	for _, fl := range f.state.Followers {
		if !f.peers[fl.ID] {
			inboxes[fl.Inbox] = fl.ID
		}
	}
	f.state.mu.Unlock()
	if len(inboxes) == 0 {
		return
	}
	create := f.asCreateNote(a)
	for inbox, id := range inboxes {
		go f.deliver(id, inbox, create, 0)
	}
}

// Mastodon & co. drop Arrive/Travel, so non-peer followers get a public Note instead.
func (f *Federation) asCreateNote(a Activity) Activity {
	sum := sha256.Sum256([]byte(str(a, "id")))
	key := base64.RawURLEncoding.EncodeToString(sum[:])[:22]
	summary := str(a, "summary")
	if summary == "" {
		summary = Describe(a)
	}
	link := idOf(a["location"])
	if link == "" {
		link = idOf(a["target"])
	}
	if link == "" {
		link = f.base
	}
	note := map[string]any{
		"id": f.base + "/notes/" + key, "type": "Note", "attributedTo": f.actorID,
		"content": "<p>" + html.EscapeString(summary) + "</p>", "published": a["published"],
		"to": []string{Public}, "cc": []string{f.base + "/followers"}, "url": link,
	}
	f.notesMu.Lock()
	f.notes[key] = note
	f.notesMu.Unlock()
	return Activity{"@context": AS2, "id": note["id"].(string) + "/activity", "type": "Create", "actor": f.actorID,
		"published": a["published"], "to": note["to"], "cc": note["cc"], "object": note}
}

func newID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
