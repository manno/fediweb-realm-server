// Package session tracks anonymous-first visitor sessions.
package session

import (
	"crypto/rand"
	"fmt"
	"sync"
	"time"
)

// Session: VisitorID is separate from the session ID so a later login/profile can attach
// to the visitor without changing activity shapes.
type Session struct {
	ID        string
	VisitorID string
	// Nick is the visitor's public pseudonym ("Velvet Finch"). It follows the visitor through
	// portals, also to peered realms, so a trip reads as one person.
	Nick      string
	SiteID    string
	Origin    string
	CreatedAt time.Time
	LastSeen  time.Time
	// CurrentPlace is the place key of the last arrive ("" if none).
	CurrentPlace string
	// PlaceSince is when CurrentPlace was last set.
	PlaceSince time.Time
	// Profile is set when the visitor signed in with a fediverse account (nil = anonymous).
	// VisitorID stays an anonymous per-visit id either way, so public activities don't link
	// visits of the same person (see docs/visitor-identity.md).
	Profile *Profile

	windowStart time.Time
	windowCount int
}

// Profile is a signed-in visitor's fediverse identity, copied from their home server.
type Profile struct {
	// Actor is the ActivityPub actor URL on their home server (the identity key).
	Actor string `json:"actor"`
	// Handle is "user@host".
	Handle string `json:"handle"`
	Name   string `json:"name,omitempty"`
	Avatar string `json:"avatar,omitempty"`
	// URL is their profile page.
	URL string `json:"url,omitempty"`
	// Method is how they proved the account: "oauth" or "code" (a direct message to the realm).
	Method     string    `json:"method"`
	VerifiedAt time.Time `json:"verifiedAt"`
	// Via is the peered realm that vouched for this profile when it came through a portal.
	Via string `json:"via,omitempty"`
}

type CreateInput struct {
	SiteID string
	Origin string
	// VisitorID reuses an identity (e.g. portal handoff). Empty = new anonymous visitor.
	VisitorID string
	Place     string
	// Profile signs the session in (nil = anonymous).
	Profile *Profile
	Nick    string
}

type Store struct {
	mu       sync.Mutex
	sessions map[string]*Session
	idle     time.Duration
}

// New drops sessions idle longer than idle (default 2 hours).
func New(idle time.Duration) *Store {
	if idle <= 0 {
		idle = 2 * time.Hour
	}
	return &Store{sessions: map[string]*Session{}, idle: idle}
}

func uuid() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// UUID is exported for other packages that need random ids.
func UUID() string { return uuid() }

func (s *Store) Create(in CreateInput) *Session {
	now := time.Now()
	vid := in.VisitorID
	if vid == "" {
		vid = "anon-" + uuid()
	}
	ss := &Session{ID: uuid(), VisitorID: vid, Nick: in.Nick, SiteID: in.SiteID, Origin: in.Origin, CreatedAt: now, LastSeen: now, CurrentPlace: in.Place, Profile: in.Profile, windowStart: now}
	if in.Place != "" {
		ss.PlaceSince = now
	}
	s.mu.Lock()
	s.sessions[ss.ID] = ss
	s.mu.Unlock()
	return ss
}

// Get returns a copy of the session.
func (s *Store) Get(id string) (Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[id]
	if !ok {
		return Session{}, false
	}
	return *ss, true
}

func (s *Store) SetPlace(id, place string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[id]
	if ok {
		ss.CurrentPlace = place
		ss.PlaceSince = time.Now()
	}
	return ok
}

func (s *Store) Touch(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ss, ok := s.sessions[id]; ok {
		ss.LastSeen = time.Now()
	}
}

// ProfileOf returns the profile of a live session of that visitor (nil if none or anonymous).
func (s *Store) ProfileOf(vid string) *Profile {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ss := range s.sessions {
		if ss.VisitorID == vid && ss.Profile != nil {
			p := *ss.Profile
			return &p
		}
	}
	return nil
}

// NickOf returns the pseudonym of a live session of that visitor ("" if none).
func (s *Store) NickOf(vid string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ss := range s.sessions {
		if ss.VisitorID == vid && ss.Nick != "" {
			return ss.Nick
		}
	}
	return ""
}

// SetProfile signs a session in (p != nil) or out (p == nil).
func (s *Store) SetProfile(id string, p *Profile) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[id]
	if ok {
		ss.Profile = p
	}
	return ok
}

func (s *Store) HasVisitor(vid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ss := range s.sessions {
		if ss.VisitorID == vid {
			return true
		}
	}
	return false
}

// Consume spends one event from the session's budget; false = over the limit.
func (s *Store) Consume(id string, events int, window time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[id]
	if !ok {
		return false
	}
	now := time.Now()
	ss.LastSeen = now
	if now.Sub(ss.windowStart) >= window {
		ss.windowStart, ss.windowCount = now, 0
	}
	ss.windowCount++
	return ss.windowCount <= events
}

func (s *Store) Sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for id, ss := range s.sessions {
		if now.Sub(ss.LastSeen) > s.idle {
			delete(s.sessions, id)
		}
	}
}

// List returns copies of all live sessions.
func (s *Store) List() []Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Session, 0, len(s.sessions))
	for _, ss := range s.sessions {
		out = append(out, *ss)
	}
	return out
}

func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}
