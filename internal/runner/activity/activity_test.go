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

func TestTryOpenHonorsTheLimit(t *testing.T) {
	tr := New(nil)
	for i := 0; i < 4; i++ {
		if !tr.TryOpen("m", 4) {
			t.Fatalf("open %d refused", i)
		}
	}
	if tr.TryOpen("m", 4) {
		t.Fatal("fifth open accepted")
	}
	if got := tr.Snapshot()[0].Sessions; got != 4 {
		t.Fatalf("sessions = %d, want 4", got)
	}
	tr.Close("m")
	if !tr.TryOpen("m", 4) {
		t.Fatal("open refused after a close")
	}
	if !tr.TryOpen("other", 4) {
		t.Fatal("the limit is per machine")
	}
}

func TestEndCancelsAttachedAndForgets(t *testing.T) {
	tr := New(newClock().now)
	tr.Open("m1")
	tr.Open("m2")
	var a, b, other, detached int
	tr.Attach("m1", func() { a++ })
	tr.Attach("m1", func() { b++ })
	tr.Attach("m2", func() { other++ })
	tr.Attach("m1", func() { detached++ })()
	tr.End("m1")
	tr.End("m1") // a second end finds nothing
	if a != 1 || b != 1 || other != 0 || detached != 0 {
		t.Fatalf("cancels a=%d b=%d other=%d detached=%d", a, b, other, detached)
	}
	got := tr.Snapshot()
	if len(got) != 1 || got[0].ID != "m2" {
		t.Fatalf("snapshot = %+v", got)
	}
	tr.Close("m1") // a session's deferred close after the end is ignored
}

func TestDetachAfterEndIsHarmless(t *testing.T) {
	tr := New(nil)
	detach := tr.Attach("m1", func() {})
	tr.End("m1")
	detach()
	detach()
}

func TestEndRunsCancelsOutsideTheLock(t *testing.T) {
	tr := New(nil)
	tr.Open("m1")
	tr.Attach("m1", func() { tr.Close("m1"); _ = tr.Snapshot() }) // would deadlock under the lock
	tr.End("m1")
}

func TestDisconnectCancelsAttachedAndKeepsTheEntry(t *testing.T) {
	tr := New(newClock().now)
	tr.Open("m1")
	tr.Open("m2")
	var a, b, other int
	tr.Attach("m1", func() { a++ })
	tr.Attach("m1", func() { b++ })
	tr.Attach("m2", func() { other++ })
	tr.Disconnect("m1")
	tr.Disconnect("m1") // nothing left to cancel
	tr.Disconnect("none")
	if a != 1 || b != 1 || other != 0 {
		t.Fatalf("cancels a=%d b=%d other=%d", a, b, other)
	}
	got := tr.Snapshot()
	if len(got) != 2 || got[0].ID != "m1" || got[0].Sessions != 1 || got[0].FirstSessionAt.IsZero() {
		t.Fatalf("snapshot = %+v", got)
	}
	// A stream attached after the disconnect is a new one and is still cancelable.
	var later int
	tr.Attach("m1", func() { later++ })
	tr.Disconnect("m1")
	if later != 1 {
		t.Fatalf("later = %d", later)
	}
}

func TestSessionsCountsOpenSessions(t *testing.T) {
	tr := New(nil)
	if tr.Sessions("m1") != 0 {
		t.Fatal("unknown machine has sessions")
	}
	tr.Open("m1")
	tr.Open("m1")
	if tr.Sessions("m1") != 2 {
		t.Fatalf("sessions = %d", tr.Sessions("m1"))
	}
	tr.Close("m1")
	if tr.Sessions("m1") != 1 {
		t.Fatalf("sessions = %d", tr.Sessions("m1"))
	}
}
