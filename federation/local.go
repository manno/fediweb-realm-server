package federation

import (
	"fmt"
	"net/http"
	"strings"
)

// LocalActor is another followable actor of this realm besides the realm actor itself, e.g. a
// group: its own key, its own followers, its own inbox (which its owner mounts and hands to
// Inbox). Fediverse accounts follow it like any account (WebFinger acct:<Username>@host),
// and Publish sends its activities to them, signed with its key.
type LocalActor struct {
	f        *Federation
	ID       string
	Username string
	keyID    string
	signer   signer
	state    *fileState
}

// AddActor makes id (an actor document the caller serves) followable. dataID names its key and
// followers files in the realm's data directory. Usernames: letters, digits and _ (what
// Mastodon and GoToSocial accept); WebFinger also answers for the name with - instead of _.
func (f *Federation) AddActor(id, username, dataID string) (*LocalActor, error) {
	key, err := LoadOrCreateKey(f.o.DataDir, f.o.ID+"-"+dataID)
	if err != nil {
		return nil, err
	}
	a := &LocalActor{f: f, ID: id, Username: username, keyID: id + "#main-key", state: loadState(f.o.DataDir, f.o.ID+"-"+dataID)}
	a.signer = signer{a.keyID, key}
	f.localMu.Lock()
	f.locals[strings.ToLower(username)] = a
	f.localMu.Unlock()
	return a, nil
}

// localByResource finds a local actor for a WebFinger resource (acct:name@host or its id).
func (f *Federation) localByResource(res string) *LocalActor {
	f.localMu.Lock()
	defer f.localMu.Unlock()
	if name, ok := strings.CutPrefix(res, "acct:"); ok {
		name, host, _ := strings.Cut(name, "@")
		if !strings.EqualFold(host, f.host) {
			return nil
		}
		name = strings.ToLower(name)
		if a := f.locals[name]; a != nil {
			return a
		}
		return f.locals[strings.ReplaceAll(name, "-", "_")]
	}
	for _, a := range f.locals {
		if a.ID == res {
			return a
		}
	}
	return nil
}

// Fields go into the actor's document: key, username, followers and follow policy.
func (a *LocalActor) Fields() map[string]any {
	return map[string]any{
		"preferredUsername":         a.Username,
		"publicKey":                 map[string]any{"id": a.keyID, "owner": a.ID, "publicKeyPem": publicKeyPEM(a.signer.key)},
		"manuallyApprovesFollowers": false,
		"discoverable":              true,
	}
}

// Followers is how many accounts follow the actor.
func (a *LocalActor) Followers() int {
	a.state.mu.Lock()
	defer a.state.mu.Unlock()
	return len(a.state.Followers)
}

// Inbox handles POST to the actor's inbox: signed Follow and Undo Follow from anyone. Other
// activities are acknowledged and dropped (writes from other realms come later).
func (a *LocalActor) Inbox(w http.ResponseWriter, r *http.Request) {
	f := a.f
	log := f.log.With("actor", a.Username)
	raw, activity, err := readJSON(r)
	if err != nil {
		writeErr(w, statusOf(err, 400), err.Error())
		return
	}
	signerID, err := VerifyRequest(r, raw, f.fetchKey)
	if err != nil {
		log.Info("inbox: signature rejected", "err", err)
		writeErr(w, statusOf(err, 401), err.Error())
		return
	}
	actor := idOf(activity["actor"])
	if actor == "" || !sameOrigin(actor, signerID) {
		writeErr(w, 403, "activity actor must belong to the signing server")
		return
	}
	typ, _ := activity["type"].(string)
	switch {
	case typ == "Follow" && idOf(activity["object"]) == a.ID:
		fa, err := f.fetchActor(actor, false)
		if err != nil {
			writeErr(w, 502, "cannot fetch follower")
			return
		}
		a.setFollower(Follower{ID: actor, Inbox: inboxOf(fa)}, true)
		log.Info("new follower", "follower", actor)
		accept := Activity{"@context": AS2, "id": a.ID + "/accepts/" + newID(), "type": "Accept", "actor": a.ID, "object": activity}
		go f.deliverAs(a.signer, actor, str(fa, "inbox"), accept, 0) // empty: resolved on delivery
	case typ == "Undo":
		if obj, ok := activity["object"].(map[string]any); ok && obj["type"] == "Follow" {
			a.setFollower(Follower{ID: actor}, false)
			log.Info("unfollowed", "follower", actor)
		}
	default:
		log.Info("inbox: activity ignored", "type", typ, "from", actor)
	}
	writeJSON(w, 202, map[string]bool{"ok": true})
}

func (a *LocalActor) setFollower(fl Follower, add bool) {
	a.state.mu.Lock()
	defer a.state.mu.Unlock()
	kept := a.state.Followers[:0]
	for _, x := range a.state.Followers {
		if x.ID != fl.ID {
			kept = append(kept, x)
		}
	}
	if add {
		kept = append(kept, fl)
	}
	a.state.Followers = kept
	a.state.save()
}

// Publish sends activity (by this actor) to every follower's inbox once, signed with its key,
// retrying like the realm's own deliveries. It returns at once.
func (a *LocalActor) Publish(activity map[string]any) {
	if idOf(activity["actor"]) != a.ID {
		a.f.log.Warn("not publishing an activity by another actor", "actor", a.Username, "by", idOf(activity["actor"]))
		return
	}
	if _, ok := activity["@context"]; !ok {
		activity["@context"] = AS2
	}
	a.state.mu.Lock()
	inboxes := map[string]string{}
	for _, fl := range a.state.Followers {
		inboxes[fl.Inbox] = fl.ID
	}
	a.state.mu.Unlock()
	for inbox, id := range inboxes {
		go a.f.deliverAs(a.signer, id, inbox, activity, 0)
	}
}

func (a *LocalActor) String() string { return fmt.Sprintf("%s (%s)", a.Username, a.ID) }
