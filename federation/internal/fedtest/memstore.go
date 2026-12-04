package fedtest

import (
	"sync"

	"fediweb/realm/federation"
)

// MemStore is an in-memory federation.Store for the test realm. The realm server has its
// own store.
type MemStore struct {
	mu        sync.Mutex
	seq       int64
	entries   []federation.Entry
	byID      map[string]int64
	listeners map[int]func(federation.Entry)
	nextL     int
	limit     int
}

func NewMemStore() *MemStore {
	return &MemStore{byID: map[string]int64{}, listeners: map[int]func(federation.Entry){}, limit: 1000}
}

func (s *MemStore) Append(a federation.Activity, source string) bool {
	id, _ := a["id"].(string)
	s.mu.Lock()
	if _, dup := s.byID[id]; id == "" || dup {
		s.mu.Unlock()
		return false
	}
	s.seq++
	e := federation.Entry{Seq: s.seq, Activity: a, Federated: true, Source: source}
	s.entries = append(s.entries, e)
	s.byID[id] = e.Seq
	if len(s.entries) > s.limit {
		delete(s.byID, s.entries[0].Activity["id"].(string))
		s.entries = s.entries[1:]
	}
	ls := make([]func(federation.Entry), 0, len(s.listeners))
	for _, l := range s.listeners {
		ls = append(ls, l)
	}
	s.mu.Unlock()
	for _, l := range ls {
		l(e)
	}
	return true
}

func (s *MemStore) OnAppend(fn func(federation.Entry)) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.nextL
	s.nextL++
	s.listeners[k] = fn
	return func() { s.mu.Lock(); delete(s.listeners, k); s.mu.Unlock() }
}

func (s *MemStore) Recent(n int) []federation.Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []federation.Entry{}
	for i := len(s.entries) - 1; i >= 0 && len(out) < n; i-- {
		out = append(out, s.entries[i])
	}
	return out
}

// Get returns a stored activity by id.
func (s *MemStore) Get(id string) (federation.Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.entries {
		if e.Activity["id"] == id {
			return e, true
		}
	}
	return federation.Entry{}, false
}

// Local returns local activities, newest first (the outbox).
func (s *MemStore) Local(n int) []federation.Activity {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []federation.Activity{}
	for i := len(s.entries) - 1; i >= 0 && len(out) < n; i-- {
		if s.entries[i].Source == "" {
			out = append(out, s.entries[i].Activity)
		}
	}
	return out
}
