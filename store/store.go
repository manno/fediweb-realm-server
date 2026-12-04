// Package store keeps activities in memory. Other packages (federation delivery,
// management UI) code against Store so a SQLite implementation can slot in later.
package store

import (
	"sync"

	"fediweb/realm/as2"
)

type Item struct {
	// Seq is monotonic; used as SSE event id and for paging.
	Seq    int64
	SiteID string
	// Federated=false means a private interaction: never in /outbox, never delivered to peers.
	Federated bool
	// ReceivedFrom is set by the federation module for activities from a peer realm.
	ReceivedFrom string
	Activity     as2.Activity
}

type AppendInput struct {
	SiteID       string
	Federated    bool
	ReceivedFrom string
	Activity     as2.Activity
}

type Store interface {
	Append(AppendInput) Item
	Get(id string) (Item, bool)
	// OutboxPage returns local federated activities, newest first, 1-based page.
	OutboxPage(page, size int) []Item
	OutboxCount() int
	// Since returns all items (incl. private and received) with Seq > after, oldest first.
	Since(after int64, limit int) []Item
	// OnAppend registers a listener, called synchronously after each append. Returns unsubscribe.
	OnAppend(func(Item)) func()
}

type Memory struct {
	mu        sync.RWMutex
	items     []Item
	outbox    []int64 // seqs of local federated items
	byID      map[string]Item
	seq       int64
	max       int
	listeners map[int]func(Item)
	nextL     int
}

// NewMemory keeps at most max items (default 10,000).
func NewMemory(max int) *Memory {
	if max <= 0 {
		max = 10_000
	}
	return &Memory{byID: map[string]Item{}, max: max, listeners: map[int]func(Item){}}
}

func (m *Memory) Append(in AppendInput) Item {
	m.mu.Lock()
	m.seq++
	it := Item{Seq: m.seq, SiteID: in.SiteID, Federated: in.Federated, ReceivedFrom: in.ReceivedFrom, Activity: in.Activity}
	m.items = append(m.items, it)
	if it.Federated && it.ReceivedFrom == "" {
		m.outbox = append(m.outbox, it.Seq)
	}
	m.byID[it.Activity.ID()] = it
	if len(m.items) > m.max {
		dropped := m.items[0]
		m.items = m.items[1:]
		delete(m.byID, dropped.Activity.ID())
		if len(m.outbox) > 0 && m.outbox[0] == dropped.Seq {
			m.outbox = m.outbox[1:]
		}
	}
	ls := make([]func(Item), 0, len(m.listeners))
	for _, l := range m.listeners {
		ls = append(ls, l)
	}
	m.mu.Unlock()
	for _, l := range ls {
		func() {
			defer func() { _ = recover() }() // a broken listener must not break ingestion
			l(it)
		}()
	}
	return it
}

func (m *Memory) Get(id string) (Item, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	it, ok := m.byID[id]
	return it, ok
}

func (m *Memory) bySeq(seq int64) Item {
	// items are seq-ordered and contiguous
	return m.items[seq-m.items[0].Seq]
}

func (m *Memory) OutboxPage(page, size int) []Item {
	m.mu.RLock()
	defer m.mu.RUnlock()
	end := len(m.outbox) - (page-1)*size
	if page < 1 || end <= 0 {
		return nil
	}
	start := max(0, end-size)
	out := make([]Item, 0, end-start)
	for i := end - 1; i >= start; i-- {
		out = append(out, m.bySeq(m.outbox[i]))
	}
	return out
}

func (m *Memory) OutboxCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.outbox)
}

func (m *Memory) Since(after int64, limit int) []Item {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 {
		limit = 500
	}
	i := len(m.items)
	for i > 0 && m.items[i-1].Seq > after {
		i--
	}
	j := min(len(m.items), i+limit)
	return append([]Item(nil), m.items[i:j]...)
}

func (m *Memory) OnAppend(f func(Item)) func() {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := m.nextL
	m.nextL++
	m.listeners[id] = f
	return func() {
		m.mu.Lock()
		delete(m.listeners, id)
		m.mu.Unlock()
	}
}
