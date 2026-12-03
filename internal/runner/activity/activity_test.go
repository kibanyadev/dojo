package activity

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)} }

func TestOpenInputClose(t *testing.T) {
	c := newClock()
	tr := New(c.now)
	start := c.now()
	tr.Open("m1")
	c.add(time.Minute)
	tr.Open("m1")
	c.add(time.Minute)
	tr.Input("m1", 3)
	got := tr.Snapshot()
	if len(got) != 1 || got[0].Sessions != 2 || !got[0].FirstSessionAt.Equal(start) || !got[0].LastActivityAt.Equal(start.Add(2*time.Minute)) {
		t.Fatalf("snapshot = %+v", got)
	}
	c.add(time.Minute)
	tr.Close("m1")
	tr.Close("m1")
	tr.Close("m1") // never below zero
	got = tr.Snapshot()
	if got[0].Sessions != 0 || !got[0].LastActivityAt.Equal(start.Add(2*time.Minute)) {
		t.Fatalf("close must not count as activity or go negative: %+v", got[0])
	}
}

func TestInputIgnored(t *testing.T) {
	c := newClock()
	tr := New(c.now)
	tr.Input("ghost", 5) // no entry: nothing created
	if len(tr.Snapshot()) != 0 {
		t.Fatal("input created an entry")
	}
	tr.Open("m1")
	last := tr.Snapshot()[0].LastActivityAt
	c.add(time.Minute)
	tr.Input("m1", 0)
	tr.Input("m1", -1)
	if !tr.Snapshot()[0].LastActivityAt.Equal(last) {
		t.Fatal("empty input counted")
	}
}

func TestForgetAndRetain(t *testing.T) {
	tr := New(newClock().now)
	for _, id := range []string{"a", "b", "c"} {
		tr.Open(id)
	}
	tr.Forget("a")
	tr.Input("a", 1) // forgotten stays gone
	tr.Retain(map[string]bool{"b": true})
	got := tr.Snapshot()
	if len(got) != 1 || got[0].ID != "b" {
		t.Fatalf("snapshot = %+v", got)
	}
}

func TestSnapshotIsACopy(t *testing.T) {
	tr := New(newClock().now)
	tr.Open("m1")
	s := tr.Snapshot()
	s[0].Sessions = 99
	if tr.Snapshot()[0].Sessions != 1 {
		t.Fatal("snapshot aliases the tracker")
	}
}

func TestDefaultClock(t *testing.T) {
	tr := New(nil)
	tr.Open("m1")
	if time.Since(tr.Snapshot()[0].FirstSessionAt) > time.Minute {
		t.Fatal("default clock not used")
	}
}

func TestConcurrent(t *testing.T) {
	tr := New(nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprint(i % 3)
			for j := 0; j < 200; j++ {
				tr.Open(id)
				tr.Input(id, 1)
				_ = tr.Snapshot()
				tr.Close(id)
				if j%50 == 0 {
					tr.Forget(id)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestTryOpenLimit(t *testing.T) {
	c := newClock()
	tr := New(c.now)
	for i := 0; i < 2; i++ {
		if !tr.TryOpen("m1", 2) {
			t.Fatalf("open %d refused under the limit", i)
		}
	}
	c.add(time.Minute)
	at := tr.Snapshot()[0].LastActivityAt
	if tr.TryOpen("m1", 2) {
		t.Fatal("open over the limit accepted")
	}
	got := tr.Snapshot()[0]
	if got.Sessions != 2 || !got.LastActivityAt.Equal(at) {
		t.Fatalf("a refused open must record nothing: %+v", got)
	}
	if !tr.TryOpen("m2", 2) {
		t.Fatal("limit is per machine")
	}
	tr.Close("m1")
	if !tr.TryOpen("m1", 2) {
		t.Fatal("a closed session must free its slot")
	}
	tr.Open("m1") // Open never refuses
	if tr.Snapshot()[0].Sessions != 3 {
		t.Fatal("Open must not refuse")
	}
}
