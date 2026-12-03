// Package activity is the runner's in-memory measure of learner activity per machine (technical design
// 3.12, R29 and R30): a session opening and the bytes the learner sends count, output never does.
package activity

import (
	"sort"
	"sync"
	"time"
)

// Entry is one machine's activity.
type Entry struct {
	ID             string
	Sessions       int // open now
	FirstSessionAt time.Time
	LastActivityAt time.Time
}

// Tracker is safe for concurrent use.
type Tracker struct {
	now func() time.Time
	mu  sync.Mutex
	m   map[string]*Entry
}

// New returns a tracker reading time from now (time.Now when nil).
func New(now func() time.Time) *Tracker {
	if now == nil {
		now = time.Now
	}
	return &Tracker{now: now, m: map[string]*Entry{}}
}

// Open records a session opening on the machine: it counts as activity. It never refuses.
func (t *Tracker) Open(id string) { t.TryOpen(id, 0) }

// TryOpen is Open that refuses, and records nothing, when the machine already has limit open sessions;
// a limit of 0 or less means no limit.
func (t *Tracker) TryOpen(id string, limit int) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	at := t.now().UTC()
	e := t.m[id]
	if e == nil {
		e = &Entry{ID: id, FirstSessionAt: at}
		t.m[id] = e
	}
	if limit > 0 && e.Sessions >= limit {
		return false
	}
	e.Sessions++
	e.LastActivityAt = at
	return true
}

// Close records a session ending. It is not activity, and an unknown machine or one with no open session is ignored.
func (t *Tracker) Close(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e := t.m[id]; e != nil && e.Sessions > 0 {
		e.Sessions--
	}
}

// Input records bytes the learner sent. Zero bytes and a machine with no entry (never opened, or
// already forgotten) are ignored.
func (t *Tracker) Input(id string, n int) {
	if n <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if e := t.m[id]; e != nil {
		e.LastActivityAt = t.now().UTC()
	}
}

// Forget drops the machine's entry, when it is destroyed.
func (t *Tracker) Forget(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.m, id)
}

// Retain drops every entry whose machine is not in live.
func (t *Tracker) Retain(live map[string]bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id := range t.m {
		if !live[id] {
			delete(t.m, id)
		}
	}
}

// Snapshot returns a copy of every entry, ordered by id.
func (t *Tracker) Snapshot() []Entry {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]Entry, 0, len(t.m))
	for _, e := range t.m {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
