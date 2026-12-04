package federation

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"time"
)

// Mount registers the federation routes on mux (Go 1.22 patterns).
func (f *Federation) Mount(mux *http.ServeMux) {
	mux.HandleFunc("POST /inbox", f.handleInbox)
	mux.HandleFunc("POST /portal/{id}/enter", f.handleEnterPortal)
	mux.HandleFunc("POST /portal/arrive", f.handleArrive)
	mux.HandleFunc("OPTIONS /portal/", corsPreflight)
	mux.HandleFunc("GET /.well-known/webfinger", f.handleWebFinger)
	mux.HandleFunc("GET /followers", f.handleFollowers)
	mux.HandleFunc("GET /notes/{key}", f.handleNote)
	mux.HandleFunc("GET /api/recent", f.handleRecent)
	mux.HandleFunc("GET /api/recent/stream", f.handleRecentStream)
	mux.HandleFunc("OPTIONS /api/", corsPreflight)
}

func corsPreflight(w http.ResponseWriter, _ *http.Request) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, POST")
	h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
	w.WriteHeader(http.StatusNoContent)
}

func writeJSON(w http.ResponseWriter, status int, v any, contentType ...string) {
	ct := "application/json"
	if len(contentType) > 0 {
		ct = contentType[0]
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func readJSON(r *http.Request) ([]byte, map[string]any, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return nil, nil, err
	}
	if len(raw) > maxBody {
		return nil, nil, errStatus(413, "body too large")
	}
	m := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &m); err != nil {
			return raw, nil, errStatus(400, "invalid JSON")
		}
	}
	return raw, m, nil
}

func statusOf(err error, def int) int {
	if he, ok := err.(*httpError); ok {
		return he.status
	}
	return def
}

// ---- inbox ----

func (f *Federation) handleInbox(w http.ResponseWriter, r *http.Request) {
	raw, activity, err := readJSON(r)
	if err != nil {
		writeErr(w, statusOf(err, 400), err.Error())
		return
	}
	signer, err := VerifyRequest(r, raw, f.fetchKey)
	if err != nil {
		f.log.Info("inbox: signature rejected", "err", err)
		writeErr(w, statusOf(err, 401), err.Error())
		return
	}
	actor := idOf(activity["actor"])
	if actor == "" || !sameOrigin(actor, signer) {
		writeErr(w, 403, "activity actor must belong to the signing server")
		return
	}
	typ, _ := activity["type"].(string)

	// Follow / Undo Follow are open to anyone: that's how Mastodon subscribes.
	if typ == "Follow" && idOf(activity["object"]) == f.actorID {
		fa, err := f.fetchActor(signer, false)
		if err != nil {
			writeErr(w, 502, "cannot fetch follower")
			return
		}
		fl := Follower{ID: signer, Inbox: inboxOf(fa)}
		f.state.mu.Lock()
		kept := f.state.Followers[:0]
		for _, x := range f.state.Followers {
			if x.ID != fl.ID {
				kept = append(kept, x)
			}
		}
		f.state.Followers = append(kept, fl)
		f.state.save()
		f.state.mu.Unlock()
		f.log.Info("new follower", "follower", signer)
		accept := Activity{"@context": AS2, "id": f.base + "/accepts/" + newID(), "type": "Accept", "actor": f.actorID, "object": activity}
		go f.deliver(signer, str(fa, "inbox"), accept, 0)
		writeJSON(w, 202, map[string]bool{"ok": true})
		return
	}
	if obj, ok := activity["object"].(map[string]any); typ == "Undo" && ok && obj["type"] == "Follow" {
		f.state.mu.Lock()
		kept := f.state.Followers[:0]
		for _, x := range f.state.Followers {
			if x.ID != actor {
				kept = append(kept, x)
			}
		}
		f.state.Followers = kept
		f.state.save()
		f.state.mu.Unlock()
		f.log.Info("unfollowed", "follower", actor)
		writeJSON(w, 202, map[string]bool{"ok": true})
		return
	}

	// Direct messages to the realm (sign-in codes) may come from anyone.
	if typ == "Create" && !f.peers[signer] && f.o.OnDirect != nil {
		if sender, err := f.fetchActor(signer, false); err == nil && f.o.OnDirect(sender, activity) {
			writeJSON(w, 202, map[string]bool{"ok": true})
			return
		}
	}
	// Everything else only from peered realms (trust = static peer list).
	if !f.peers[signer] {
		f.log.Info("inbox: activity from non-peer ignored", "type", typ, "from", signer)
		writeErr(w, 403, "not a peer of this realm")
		return
	}
	if !sameOrigin(str(activity, "id"), signer) {
		writeErr(w, 400, "activity id must be on the sender's origin")
		return
	}
	if f.o.Store.Append(activity, signer) {
		f.log.Info("inbox: received", "type", typ, "from", f.PeerName(signer))
	}
	writeJSON(w, 202, map[string]bool{"ok": true})
}

// ---- portals ----

func (f *Federation) handleEnterPortal(w http.ResponseWriter, r *http.Request) {
	candidates, ok := f.portals[r.PathValue("id")]
	if !ok {
		writeErr(w, 404, "no such portal")
		return
	}
	_, body, err := readJSON(r)
	if err != nil {
		writeErr(w, statusOf(err, 400), err.Error())
		return
	}
	if f.o.Sessions == nil || f.o.Places == nil {
		writeErr(w, 501, "portals need Sessions and Places")
		return
	}
	s, ok := f.o.Sessions.Current(r, body)
	if !ok {
		writeErr(w, 401, "unknown session")
		return
	}
	// Sites of one realm may each have a portal with the same id: use the one the visitor stands in.
	portal := candidates[0]
	for _, p := range candidates {
		if p.From == s.Place {
			portal = p
		}
	}
	from, ok := f.o.Places.Get(portal.From)
	if !ok || s.Place != from.ID {
		name := portal.From
		if ok {
			name = from.Name
		}
		writeErr(w, 409, "walk to "+name+" before using this portal")
		return
	}
	local := f.isLocal(portal)
	if !local && !f.peers[portal.TargetRealm] {
		writeErr(w, 403, "portal target is not a peered realm")
		return
	}
	target := PlaceRef{ID: portal.TargetPlace, Type: "Place", Name: portal.TargetName}
	switch {
	case local:
		if target.Name == "" {
			if p, ok := f.o.Places.Get(portal.TargetPlace); ok {
				target.Name = p.Name
			}
		}
	default:
		if peer, err := f.fetchActor(portal.TargetRealm, false); err == nil {
			target.RealmName = str(peer, "name")
		}
		if target.Name == "" {
			if p, err := f.signedGet(portal.TargetPlace); err == nil {
				target.Name = str(p, "name")
			}
		}
	}
	now := time.Now().UTC()
	origin := placeRef(from, f.o.Name)
	if local {
		origin.RealmName = "" // same realm: no realm names in the summaries
	}
	travel := Activity{
		"@context":   AS2,
		"id":         f.base + "/activities/" + newID(),
		"type":       "Travel",
		"actor":      visitorActor(s.Visitor, s.Name, carryProfile(body, s)),
		"origin":     origin.asMap(),
		"target":     target.asMap(),
		"instrument": map[string]any{"type": "Link", "name": portal.Name, "href": portal.TargetSite},
		"published":  now.Format(time.RFC3339Nano),
		"to":         []any{Public},
	}
	travel["summary"] = Describe(travel)
	token, err := SignHandoff(HandoffClaims{
		Iss: f.actorID, Aud: portal.TargetRealm, Sub: s.Visitor, JTI: newID(),
		Iat: now.Unix(), Exp: now.Add(handoffTTL).Unix(),
		Origin: origin, Target: portal.TargetPlace, Travel: travel["id"].(string),
		Nick:    nickOf(s.Visitor, s.Name),
		Profile: carryProfile(body, s),
	}, f.o.Key, f.keyID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	f.o.Store.Append(travel, "")
	f.o.Sessions.LeavePlace(s.ID)
	// The token rides in the fragment so it never reaches server logs or Referer headers.
	dest, err := url.Parse(portal.TargetSite)
	if err != nil {
		writeErr(w, 500, "bad targetSite")
		return
	}
	dest.Fragment = "handoff=" + token
	writeJSON(w, 200, map[string]any{"url": dest.String(), "travel": travel})
}

// carryProfile: the profile goes along only when the visitor asked ({"asMe": true}).
func carryProfile(body map[string]any, s *Session) map[string]any {
	if as, _ := body["asMe"].(bool); as && s.Profile != nil {
		return s.Profile
	}
	return nil
}

func (f *Federation) handleArrive(w http.ResponseWriter, r *http.Request) {
	_, body, err := readJSON(r)
	if err != nil {
		writeErr(w, statusOf(err, 400), err.Error())
		return
	}
	tok, err := decodeHandoff(str(body, "token"))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	c := tok.claims
	local := c.Iss == f.actorID // a portal between two sites of this realm
	switch {
	case !local && !f.peers[c.Iss]:
		writeErr(w, 403, "token not issued by a peered realm")
		return
	case c.Aud != f.actorID:
		writeErr(w, 403, "token is for another realm")
		return
	case c.Exp <= time.Now().Unix():
		writeErr(w, 401, "token expired")
		return
	}
	kid := tok.header.Kid
	if kid == "" {
		kid = c.Iss + "#main-key"
	}
	pub, owner := &f.o.Key.PublicKey, f.actorID
	if !local {
		// Refetch once on a mismatch: the origin realm may have restarted with a new key.
		for _, fresh := range []bool{false, true} {
			pub, owner, err = f.fetchKey(kid, fresh)
			if err != nil {
				writeErr(w, 502, "cannot reach origin realm: "+err.Error())
				return
			}
			if owner == c.Iss && tok.verify(pub) {
				break
			}
		}
	}
	if owner != c.Iss || !tok.verify(pub) {
		writeErr(w, 401, "bad token signature")
		return
	}
	// single use
	f.state.mu.Lock()
	now := time.Now().Unix()
	for k, exp := range f.state.UsedJTI {
		if exp < now {
			delete(f.state.UsedJTI, k)
		}
	}
	if _, used := f.state.UsedJTI[c.JTI]; used {
		f.state.mu.Unlock()
		writeErr(w, 409, "token already used")
		return
	}
	f.state.UsedJTI[c.JTI] = c.Exp
	f.state.save()
	f.state.mu.Unlock()

	place, ok := f.o.Places.Get(c.Target)
	if !ok {
		writeErr(w, 404, "portal target place does not exist here")
		return
	}
	if c.Origin.RealmName == "" && !local {
		c.Origin.RealmName = f.PeerName(c.Iss)
	}
	c.Origin.Type = "Place"
	// Across realms the visitor gets a fresh local anonymous id. The link to the origin
	// realm is only `inReplyTo` (the Travel id), so realms don't learn each other's visitor ids.
	// Inside one realm the visitor keeps their id.
	keep := ""
	if local {
		keep = c.Sub
	}
	carry := Carry{Name: c.Nick, From: c.Iss}
	if !local {
		carry.Profile = c.Profile
	}
	s, err := f.o.Sessions.Create(r, place.ID, keep, carry)
	if err != nil {
		writeErr(w, statusOf(err, 500), err.Error())
		return
	}
	loc := placeRef(place, f.o.Name)
	if local {
		loc.RealmName = ""
	}
	arrive := Activity{
		"@context":  AS2,
		"id":        f.base + "/activities/" + newID(),
		"type":      "Arrive",
		"actor":     visitorActor(s.Visitor, s.Name, s.Profile),
		"location":  loc.asMap(),
		"origin":    c.Origin.asMap(),
		"inReplyTo": c.Travel,
		"published": time.Now().UTC().Format(time.RFC3339Nano),
		"to":        []any{Public},
	}
	arrive["summary"] = Describe(arrive)
	f.o.Store.Append(arrive, "")
	resp := map[string]any{"sessionId": s.ID, "visitor": s.Visitor, "place": place, "origin": c.Origin, "arrive": arrive}
	maps.Copy(resp, s.Extra)
	writeJSON(w, 200, resp)
}

// ---- discovery ----

func (f *Federation) handleWebFinger(w http.ResponseWriter, r *http.Request) {
	res := r.URL.Query().Get("resource")
	if la := f.localByResource(res); la != nil {
		writeJSON(w, 200, map[string]any{
			"subject": fmt.Sprintf("acct:%s@%s", la.Username, f.host), "aliases": []string{la.ID},
			"links": []map[string]string{{"rel": "self", "type": apJSON, "href": la.ID}},
		}, "application/jrd+json")
		return
	}
	subject := fmt.Sprintf("acct:%s@%s", f.o.Username, f.host)
	if res != subject && res != f.actorID {
		writeErr(w, 404, "unknown resource")
		return
	}
	writeJSON(w, 200, map[string]any{
		"subject": subject, "aliases": []string{f.actorID},
		"links": []map[string]string{
			{"rel": "self", "type": apJSON, "href": f.actorID},
			{"rel": "http://webfinger.net/rel/profile-page", "type": "text/html", "href": f.base + "/"},
		},
	}, "application/jrd+json")
}

func (f *Federation) handleFollowers(w http.ResponseWriter, _ *http.Request) {
	f.state.mu.Lock()
	n := len(f.state.Followers)
	f.state.mu.Unlock()
	writeJSON(w, 200, map[string]any{"@context": AS2, "id": f.base + "/followers", "type": "OrderedCollection", "totalItems": n}, apJSON)
}

func (f *Federation) handleNote(w http.ResponseWriter, r *http.Request) {
	f.notesMu.Lock()
	note, ok := f.notes[r.PathValue("key")]
	f.notesMu.Unlock()
	if !ok {
		writeErr(w, 404, "not found")
		return
	}
	out := map[string]any{"@context": AS2}
	maps.Copy(out, note)
	writeJSON(w, 200, out, apJSON)
}

// Followers returns a copy of the current followers.
func (f *Federation) Followers() []Follower {
	f.state.mu.Lock()
	defer f.state.mu.Unlock()
	return append([]Follower(nil), f.state.Followers...)
}
