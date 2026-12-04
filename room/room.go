// Package room is the live layer of a site: who is on it right now, relayed between those
// visitors while they are there. The realm does not know what a site does with it.
//
//	GET  /room?token=<session token>&name=<room>   SSE: hello, join, state, update, leave,
//	                                                message, shards
//	POST /room/state   {member, state}             opaque JSON object ≤ 1 KB, latest wins
//	POST /room/send    {member, to?, data}         opaque JSON ≤ 16 KB to one member or all
//	POST /room/reshard {member, with?}             "find more people": move to a fuller shard
//
// Joining is rate limited per visitor and room (JoinBurst, then one per JoinEvery; 429 with
// Retry-After beyond that): every join is a "join" for the others, so a client that rejoins
// in a loop (an outdated page, a bug) would otherwise flood everyone's room with arrivals.
//
// A room belongs to one site. Its name ("" = the site's room, or anything the site likes:
// "/blog/hello/", "kitchen") is the site's business; the realm doesn't parse it. A member is
// one open stream (one tab) and shows the visitor's identity: the fediverse display name and
// avatar when signed in, else the pseudonym (docs/visitor-identity.md).
//
// State and messages are opaque (docs/realm-boundaries.md): a game may put an avatar's
// position in its state, a blog a "reading" flag, a call its WebRTC offers in messages. The
// realm keeps only each member's latest state in memory and passes it and messages only to the
// members of the same shard. Nothing of it is stored, put in the outbox, counted in presence or
// federated. When the stream closes the member is gone.
//
// Shards (like an MMO's): a room is split into shards of at most the site's roomShardSize
// members (default 9); a member sees only their own shard. Newcomers go to the fullest shard
// with room. Thin shards merge into another one that has room for all of them, but only once
// that has been possible for Grace (10 minutes), so nobody is moved in the middle of
// something; a member can ask for it right away ("find more people"), and take along members
// of their shard they're together with (`with`, e.g. a group the page decided on), so a
// conversation is never split. Merges always move whole shards.
package room

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"sync"
	"time"

	"fediweb/realm/server"
	"fediweb/realm/session"
)

const (
	// MaxMembers per room, over all shards; later visitors get 503. Not load-tested.
	MaxMembers = 1000
	// DefaultShardSize applies when the site config has no roomShardSize.
	DefaultShardSize = 9
	// DefaultGrace is how long a merge must have been possible before shards merge on their own.
	DefaultGrace = 10 * time.Minute
	// MinStateGap drops state updates that come faster than this per member (~20/s).
	MinStateGap = 45 * time.Millisecond
	// MaxState is the largest state object.
	MaxState = 1 << 10
	// MaxMessage is the largest message payload (an SDP offer is a few KB).
	MaxMessage = 16 << 10
	// MessagesPerSecond per member, averaged over a 10 s window.
	MessagesPerSecond = 20
	// JoinBurst joins of one visitor to one room may come at once; after that one per JoinEvery.
	JoinBurst = 5
	JoinEvery = 20 * time.Second
	bodyLimit = 4 << 10
	buffer    = 512
)

var nameRe = regexp.MustCompile(`^[A-Za-z0-9._~/:-]{0,80}$`)

// Member is what other visitors see.
type Member struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Anonymous bool            `json:"anonymous"`
	Handle    string          `json:"handle,omitempty"`
	Avatar    string          `json:"avatar,omitempty"`
	URL       string          `json:"url,omitempty"`
	State     json.RawMessage `json:"state,omitempty"`
}

// ShardInfo describes a shard: N is its number in the room (1, 2, ...), for people.
type ShardInfo struct {
	ID   string `json:"id"`
	N    int    `json:"n"`
	Size int    `json:"size"`
}

type shard struct {
	id        string
	n         int
	members   map[string]*member
	thinSince time.Time // since when it could merge into another shard (zero = can't)
}

func (sh *shard) info() ShardInfo { return ShardInfo{ID: sh.id, N: sh.n, Size: len(sh.members)} }

// liveRoom is one named room of one site.
type liveRoom struct {
	site, name string
	members    map[string]*member // all shards, by member id
	shards     map[string]*shard
}

type member struct {
	Member
	sessionID string
	room      *liveRoom
	sh        *shard
	out       chan event
	gone      chan struct{}
	dropOnce  sync.Once
	lastState time.Time
	msgStart  time.Time
	msgCount  int
}

type event struct {
	name string
	data any
}

// Room relays live state and messages between the visitors of each site.
type Room struct {
	realm   *server.Realm
	mu      sync.Mutex
	rooms   map[string]*liveRoom   // site + "\x00" + name
	members map[string]*member     // every member of every room, by id
	joins   map[string]*joinBucket // visitor + site + room -> recent joins
	now     func() time.Time
	// Grace: how long thin shards wait before they merge on their own (default 10 minutes).
	Grace time.Duration
}

// Attach mounts the room routes on the realm and starts merging thin shards in the background.
func Attach(r *server.Realm) *Room {
	rm := &Room{realm: r, rooms: map[string]*liveRoom{}, members: map[string]*member{}, joins: map[string]*joinBucket{}, now: time.Now, Grace: DefaultGrace}
	r.Mux.HandleFunc("GET /room", rm.stream)
	r.Mux.HandleFunc("POST /room/state", rm.state)
	r.Mux.HandleFunc("POST /room/send", rm.send)
	r.Mux.HandleFunc("POST /room/reshard", rm.reshard)
	go func() {
		t := time.NewTicker(20 * time.Second)
		defer t.Stop()
		for range t.C {
			rm.Rebalance()
		}
	}()
	return rm
}

func key(site, name string) string { return site + "\x00" + name }

// Members returns a copy of the members of a site's room (tests, dashboards).
func (rm *Room) Members(site, name string) []Member {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	out := []Member{}
	if lr := rm.rooms[key(site, name)]; lr != nil {
		for _, m := range lr.members {
			out = append(out, m.Member)
		}
	}
	return out
}

// Shards lists a room's shards, biggest first.
func (rm *Room) Shards(site, name string) []ShardInfo {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	out := []ShardInfo{}
	for _, sh := range rm.rooms[key(site, name)].sorted() {
		out = append(out, sh.info())
	}
	return out
}

// sorted: a room's shards, biggest first (ties: lower number first). Caller holds rm.mu.
func (lr *liveRoom) sorted() []*shard {
	if lr == nil {
		return nil
	}
	out := make([]*shard, 0, len(lr.shards))
	for _, sh := range lr.shards {
		out = append(out, sh)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i].members) != len(out[j].members) {
			return len(out[i].members) > len(out[j].members)
		}
		return out[i].n < out[j].n
	})
	return out
}

func (rm *Room) shardSize(site string) int {
	if s, ok := rm.realm.Site(site); ok && s.RoomShardSize > 0 {
		return s.RoomShardSize
	}
	return DefaultShardSize
}

func identity(s session.Session) Member {
	m := Member{Name: s.Nick, Anonymous: true}
	if p := s.Profile; p != nil {
		m.Anonymous = false
		m.Name, m.Handle, m.Avatar, m.URL = p.Name, p.Handle, p.Avatar, p.URL
		if m.Name == "" {
			m.Name = p.Handle
		}
	}
	if m.Name == "" {
		m.Name = "someone"
	}
	return m
}

func sameIdentity(a, b Member) bool {
	return a.Name == b.Name && a.Anonymous == b.Anonymous && a.Handle == b.Handle && a.Avatar == b.Avatar && a.URL == b.URL
}

// push queues an event for one member; a member that can't keep up is dropped.
func (m *member) push(ev event) {
	select {
	case m.out <- ev:
	default:
		m.dropOnce.Do(func() { close(m.gone) })
	}
}

// broadcast sends to every member of the shard except skip. Caller holds rm.mu.
func broadcast(sh *shard, skip string, ev event) {
	for id, m := range sh.members {
		if id != skip {
			m.push(ev)
		}
	}
}

// tellShards tells everyone in the room how many shards there are now. Caller holds rm.mu.
func tellShards(lr *liveRoom, skip string) {
	for _, m := range lr.members {
		if m.ID != skip {
			m.push(event{"shards", map[string]any{"count": len(lr.shards), "shard": m.sh.info()}})
		}
	}
}

// helloFor is the snapshot a member gets on joining and on moving to another shard.
func (rm *Room) helloFor(m *member, reshard bool) event {
	others := make([]Member, 0, len(m.sh.members))
	for _, o := range m.sh.members {
		if o != m {
			others = append(others, o.Member)
		}
	}
	h := map[string]any{"you": m.Member, "room": m.room.name, "members": others,
		"shard": m.sh.info(), "shards": len(m.room.shards), "shardSize": rm.shardSize(m.room.site)}
	if reshard {
		h["reshard"] = true
	}
	return event{"hello", h}
}

func newShard(lr *liveRoom) *shard {
	used := map[int]bool{}
	for _, sh := range lr.shards {
		used[sh.n] = true
	}
	n := 1
	for used[n] {
		n++
	}
	sh := &shard{id: "s-" + session.UUID()[:8], n: n, members: map[string]*member{}}
	lr.shards[sh.id] = sh
	return sh
}

// joinBucket is a token bucket of joins: JoinBurst tokens, one more every JoinEvery.
type joinBucket struct {
	tokens float64
	at     time.Time
}

// fill brings the bucket up to now.
func (b *joinBucket) fill(now time.Time) {
	b.tokens += float64(now.Sub(b.at)) / float64(JoinEvery)
	if b.tokens > JoinBurst {
		b.tokens = JoinBurst
	}
	b.at = now
}

// errTooOften: the visitor joined this room too often lately; wait is until the next try.
type errTooOften struct{ wait time.Duration }

func (e errTooOften) Error() string { return "joining too often: try again later" }

// allowJoin takes a join from the visitor's bucket for this room. Caller holds rm.mu.
func (rm *Room) allowJoin(s session.Session, name string) error {
	who := s.VisitorID
	if who == "" {
		who = s.ID
	}
	k := who + "\x00" + key(s.SiteID, name)
	now := rm.now()
	b := rm.joins[k]
	if b == nil {
		b = &joinBucket{tokens: JoinBurst, at: now}
		rm.joins[k] = b
	}
	b.fill(now)
	if b.tokens < 1 {
		return errTooOften{time.Duration((1 - b.tokens) * float64(JoinEvery))}
	}
	b.tokens--
	return nil
}

func (rm *Room) join(s session.Session, name string) (*member, event, error) {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if err := rm.allowJoin(s, name); err != nil {
		return nil, event{}, err
	}
	k := key(s.SiteID, name)
	lr := rm.rooms[k]
	if lr == nil {
		lr = &liveRoom{site: s.SiteID, name: name, members: map[string]*member{}, shards: map[string]*shard{}}
		rm.rooms[k] = lr
	}
	if len(lr.members) >= MaxMembers {
		return nil, event{}, fmt.Errorf("the room is full")
	}
	// The fullest shard with room, so people end up together; else a new one.
	var sh *shard
	for _, c := range lr.sorted() {
		if len(c.members) < rm.shardSize(s.SiteID) {
			sh = c
			break
		}
	}
	fresh := sh == nil
	if fresh {
		sh = newShard(lr)
	}
	m := &member{Member: identity(s), sessionID: s.ID, room: lr, sh: sh, out: make(chan event, buffer), gone: make(chan struct{})}
	m.ID = "m-" + session.UUID()[:13]
	broadcast(sh, m.ID, event{"join", m.Member})
	sh.members[m.ID] = m
	lr.members[m.ID] = m
	rm.members[m.ID] = m
	hello := rm.helloFor(m, false)
	if fresh {
		tellShards(lr, m.ID) // the newcomer has it in hello
	}
	return m, hello, nil
}

func (rm *Room) leave(m *member) {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if rm.members[m.ID] != m {
		return
	}
	lr := m.room
	delete(rm.members, m.ID)
	delete(lr.members, m.ID)
	delete(m.sh.members, m.ID)
	broadcast(m.sh, "", event{"leave", map[string]string{"id": m.ID}})
	if len(m.sh.members) == 0 {
		delete(lr.shards, m.sh.id)
		tellShards(lr, "")
	}
	if len(lr.members) == 0 {
		delete(rm.rooms, key(lr.site, lr.name))
	}
}

// ---- shards (caller holds rm.mu) ----------------------------------------------------------

// moveMembers moves members from one shard to another: the old shard sees them leave, the new
// one sees them join (with their state), and they get a fresh hello.
func (rm *Room) moveMembers(ms []*member, to *shard) {
	if len(ms) == 0 {
		return
	}
	lr, from := ms[0].room, ms[0].sh
	for _, m := range ms {
		delete(from.members, m.ID)
	}
	for _, m := range ms {
		broadcast(from, "", event{"leave", map[string]string{"id": m.ID}})
		broadcast(to, "", event{"join", m.Member})
	}
	for _, m := range ms {
		m.sh = to
		to.members[m.ID] = m
	}
	emptied := len(from.members) == 0
	if emptied {
		delete(lr.shards, from.id)
	}
	for _, m := range ms {
		m.push(rm.helloFor(m, true))
	}
	to.thinSince = time.Time{}
	if emptied {
		tellShards(lr, "")
	}
}

func everyone(sh *shard) []*member {
	out := make([]*member, 0, len(sh.members))
	for _, m := range sh.members {
		out = append(out, m)
	}
	return out
}

// Rebalance merges thin shards whose merge has been possible for Grace. Runs every 20 s.
func (rm *Room) Rebalance() {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	now := rm.now()
	for _, lr := range rm.rooms {
		rm.rebalance(lr, now)
	}
	// Forget join buckets that are full again.
	for k, b := range rm.joins {
		if b.fill(now); b.tokens >= JoinBurst {
			delete(rm.joins, k)
		}
	}
}

func (rm *Room) rebalance(lr *liveRoom, now time.Time) {
	shards, size := lr.sorted(), rm.shardSize(lr.site)
	for _, small := range slices.Backward(shards) { // smallest first

		var target *shard
		for _, t := range shards { // biggest first
			if t != small && len(t.members) >= len(small.members) && len(t.members)+len(small.members) <= size {
				target = t
				break
			}
		}
		if target == nil {
			small.thinSince = time.Time{}
			continue
		}
		if small.thinSince.IsZero() {
			small.thinSince = now
			continue
		}
		if now.Sub(small.thinSince) >= rm.Grace {
			rm.moveMembers(everyone(small), target)
			return // one merge per round; shard sizes changed
		}
	}
}

type reshardBody struct {
	Member string   `json:"member"`
	With   []string `json:"with"`
}

// POST /room/reshard {member, with?}: "find more people" now instead of after the grace
// period. The member's whole shard joins a fuller one if it fits; else the member moves, with
// those members of their shard named in with (whom the site keeps together, e.g. a call).
// 409 when no shard with more people has room.
func (rm *Room) reshard(w http.ResponseWriter, req *http.Request) {
	s, err := rm.realm.SessionFromRequest(req)
	if err != nil {
		fail(w, http.StatusUnauthorized, err.Error())
		return
	}
	var b reshardBody
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, bodyLimit)).Decode(&b); err != nil {
		fail(w, 400, "body must be {member, with?}")
		return
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	m := rm.member(s, b.Member)
	if m == nil {
		fail(w, 404, "not a member of this room (open GET /room first)")
		return
	}
	lr, cur := m.room, m.sh
	size := rm.shardSize(lr.site)
	unit := []*member{m}
	for _, id := range b.With {
		if o := cur.members[id]; o != nil && o != m && len(unit) < size {
			unit = append(unit, o)
		}
	}
	for _, t := range lr.sorted() { // biggest first
		if t == cur {
			continue
		}
		if len(t.members)+len(cur.members) <= size && len(t.members) >= len(cur.members) {
			ms := everyone(cur)
			rm.moveMembers(ms, t)
			ok(w, map[string]any{"shard": t.info(), "moved": len(ms)})
			return
		}
		if len(t.members)+len(unit) <= size && len(t.members) > len(cur.members)-len(unit) {
			rm.moveMembers(unit, t)
			ok(w, map[string]any{"shard": t.info(), "moved": len(unit)})
			return
		}
	}
	fail(w, 409, "you're already where the most people are")
}

func ok(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

// GET /room?token=...&name=...: a live room of the token's site, as server-sent events.
func (rm *Room) stream(w http.ResponseWriter, req *http.Request) {
	s, err := rm.realm.SessionFromRequest(req)
	if err != nil {
		fail(w, http.StatusUnauthorized, err.Error())
		return
	}
	name := req.URL.Query().Get("name")
	if !nameRe.MatchString(name) {
		fail(w, 400, "name: up to 80 of A-Z a-z 0-9 . _ ~ / : -")
		return
	}
	fl, canFlush := w.(http.Flusher)
	if !canFlush {
		fail(w, 500, "streaming unsupported")
		return
	}
	m, hello, err := rm.join(s, name)
	if tooOften, ok := err.(errTooOften); ok {
		w.Header().Set("Retry-After", fmt.Sprint(int(tooOften.wait.Seconds())+1))
		fail(w, http.StatusTooManyRequests, err.Error())
		return
	}
	if err != nil {
		fail(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	defer rm.leave(m)

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	write := func(ev event) {
		b, _ := json.Marshal(ev.data)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, b)
	}
	// No retry hint: a dropped stream means a new member, which the SDK opens itself
	// (with a fresh token), so EventSource's own reconnect is not wanted.
	write(hello)
	fl.Flush()

	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-req.Context().Done():
			return
		case <-m.gone:
			return
		case ev := <-m.out:
			write(ev)
			// Send what else is queued in one flush.
			for more := true; more; {
				select {
				case ev := <-m.out:
					write(ev)
				default:
					more = false
				}
			}
			fl.Flush()
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		}
	}
}

type stateBody struct {
	Member string          `json:"member"`
	State  json.RawMessage `json:"state"`
}

// POST /room/state {member, state}: this member's state now, a JSON object the realm doesn't
// look into. Relayed to the others in the shard; joiners get it with the member.
func (rm *Room) state(w http.ResponseWriter, req *http.Request) {
	s, err := rm.realm.SessionFromRequest(req)
	if err != nil {
		fail(w, http.StatusUnauthorized, err.Error())
		return
	}
	var b stateBody
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, MaxState+512)).Decode(&b); err != nil {
		fail(w, 400, "body must be {member, state}")
		return
	}
	st := bytes.TrimSpace(b.State)
	if len(st) == 0 || st[0] != '{' {
		fail(w, 400, "state must be a JSON object")
		return
	}
	if len(st) > MaxState {
		fail(w, 413, "state too large")
		return
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, st); err != nil {
		fail(w, 400, "state must be a JSON object")
		return
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	m := rm.member(s, b.Member)
	if m == nil {
		fail(w, 404, "not a member of this room (open GET /room first)")
		return
	}
	now := rm.now()
	if now.Sub(m.lastState) < MinStateGap {
		w.WriteHeader(http.StatusNoContent) // too fast: dropped, the next one will do
		return
	}
	m.lastState = now
	// Signed in or out since joining: tell the others who this is now.
	if id := identity(s); !sameIdentity(id, m.Member) {
		id.ID, id.State = m.ID, m.State
		m.Member = id
		broadcast(m.sh, "", event{"update", m.Member})
	}
	m.State = json.RawMessage(compact.Bytes())
	broadcast(m.sh, m.ID, event{"state", map[string]any{"id": m.ID, "state": m.State}})
	w.WriteHeader(http.StatusNoContent)
}

type sendBody struct {
	Member string          `json:"member"`
	To     string          `json:"to"`
	Data   json.RawMessage `json:"data"`
}

// POST /room/send {member, to?, data}: pass data (any JSON; the realm doesn't look inside) to
// one member of the same shard, or to all the others when to is empty.
func (rm *Room) send(w http.ResponseWriter, req *http.Request) {
	s, err := rm.realm.SessionFromRequest(req)
	if err != nil {
		fail(w, http.StatusUnauthorized, err.Error())
		return
	}
	var b sendBody
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, MaxMessage+512)).Decode(&b); err != nil || len(b.Data) == 0 {
		fail(w, 400, "body must be {member, to?, data}")
		return
	}
	if len(b.Data) > MaxMessage {
		fail(w, 413, "message too large")
		return
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	m := rm.member(s, b.Member)
	if m == nil {
		fail(w, 404, "not a member of this room (open GET /room first)")
		return
	}
	var to *member
	if b.To != "" {
		if to = m.sh.members[b.To]; to == nil || to == m {
			fail(w, 409, "not in your shard of the room")
			return
		}
	}
	now := rm.now()
	if now.Sub(m.msgStart) > 10*time.Second {
		m.msgStart, m.msgCount = now, 0
	}
	if m.msgCount++; m.msgCount > MessagesPerSecond*10 {
		fail(w, 429, "slow down")
		return
	}
	if to != nil {
		to.push(event{"message", map[string]any{"from": m.ID, "data": b.Data, "direct": true}})
	} else {
		broadcast(m.sh, m.ID, event{"message", map[string]any{"from": m.ID, "data": b.Data}})
	}
	w.WriteHeader(http.StatusNoContent)
}

// member finds the caller's own member by id. Caller holds rm.mu.
func (rm *Room) member(s session.Session, id string) *member {
	m := rm.members[id]
	if m == nil || m.sessionID != s.ID || m.room.site != s.SiteID {
		return nil
	}
	return m
}

func fail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
