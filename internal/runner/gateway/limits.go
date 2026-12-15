package gateway

import (
	"sync"
	"time"
)

// Limits are the connection caps of R42; a zero field takes its default.
type Limits struct {
	Authenticated        int // open authenticated connections in all
	Unauthenticated      int // connections still in the handshake, in all
	PerIPPerMinute       int // new connections from one client IP in a minute
	PerIPUnauthenticated int // connections from one client IP still in the handshake
	PerMachine           int // open connections on one machine, shared with the terminal
}

func (l Limits) withDefaults() Limits {
	for _, f := range []struct {
		p *int
		d int
	}{{&l.Authenticated, 256}, {&l.Unauthenticated, 64}, {&l.PerIPPerMinute, 30}, {&l.PerIPUnauthenticated, 4}, {&l.PerMachine, 4}} {
		if *f.p <= 0 {
			*f.p = f.d
		}
	}
	return l
}

// slots is a counting semaphore that never blocks.
type slots chan struct{}

func newSlots(n int) slots { return make(slots, n) }

func (s slots) tryAcquire() bool {
	select {
	case s <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s slots) release() { <-s }

// ipRate counts new connections per client IP in fixed one-minute windows; expired entries are dropped
// as the map grows, so it holds at most the IPs seen in the last minute.
type ipRate struct {
	mu   sync.Mutex
	now  func() time.Time
	max  int
	m    map[string]*window
	last time.Time // last sweep of expired entries
}

type window struct {
	start time.Time
	n     int
}

func newIPRate(max int, now func() time.Time) *ipRate {
	return &ipRate{now: now, max: max, m: map[string]*window{}}
}

func (r *ipRate) allow(ip string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	at := r.now()
	if len(r.m) >= 1024 && at.Sub(r.last) >= time.Second { // at most one sweep a second under a flood
		r.last = at
		for k, w := range r.m {
			if at.Sub(w.start) >= time.Minute {
				delete(r.m, k)
			}
		}
	}
	w := r.m[ip]
	if w == nil || at.Sub(w.start) >= time.Minute {
		w = &window{start: at}
		r.m[ip] = w
	}
	w.n++
	return w.n <= r.max
}

// ipConns counts open handshakes per client IP; an entry exists only while it holds a connection.
type ipConns struct {
	mu  sync.Mutex
	max int
	m   map[string]int
}

func newIPConns(max int) *ipConns { return &ipConns{max: max, m: map[string]int{}} }

func (c *ipConns) acquire(ip string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m[ip] >= c.max {
		return false
	}
	c.m[ip]++
	return true
}

func (c *ipConns) release(ip string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m[ip] <= 1 {
		delete(c.m, ip)
		return
	}
	c.m[ip]--
}
