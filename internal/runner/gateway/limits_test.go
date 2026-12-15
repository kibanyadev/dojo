package gateway

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newClock() *fakeClock { return &fakeClock{t: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)} }

func TestLimitsDefaults(t *testing.T) {
	got := Limits{}.withDefaults()
	if want := (Limits{Authenticated: 256, Unauthenticated: 64, PerIPPerMinute: 30, PerIPUnauthenticated: 4, PerMachine: 4}); got != want {
		t.Fatalf("defaults = %+v, want %+v", got, want)
	}
	if got := (Limits{Authenticated: 5}).withDefaults(); got.Authenticated != 5 || got.Unauthenticated != 64 {
		t.Fatalf("explicit field lost: %+v", got)
	}
}

func TestSlots(t *testing.T) {
	s := newSlots(2)
	got := []bool{s.tryAcquire(), s.tryAcquire(), s.tryAcquire()}
	if !got[0] || !got[1] || got[2] {
		t.Fatalf("a 2-slot semaphore gave %v, want exactly two", got)
	}
	s.release()
	if !s.tryAcquire() {
		t.Fatal("a released slot must be reusable")
	}
}

func TestIPRateWindow(t *testing.T) {
	clk := newClock()
	r := newIPRate(3, clk.now)
	for i := 0; i < 3; i++ {
		if !r.allow("1.1.1.1") {
			t.Fatalf("attempt %d refused", i+1)
		}
	}
	if r.allow("1.1.1.1") {
		t.Fatal("the fourth attempt in a minute must be refused")
	}
	if !r.allow("2.2.2.2") {
		t.Fatal("another IP has its own budget")
	}
	clk.advance(59 * time.Second)
	if r.allow("1.1.1.1") {
		t.Fatal("still inside the minute")
	}
	clk.advance(time.Second)
	if !r.allow("1.1.1.1") {
		t.Fatal("a new minute resets the budget")
	}
}

func TestIPRateDoesNotGrowWithoutBound(t *testing.T) {
	clk := newClock()
	r := newIPRate(30, clk.now)
	for i := 0; i < 5000; i++ {
		r.allow(fmt.Sprintf("10.0.%d.%d", i/250, i%250))
	}
	clk.advance(2 * time.Minute)
	for i := 0; i < 5000; i++ { // a second wave of new IPs; the first wave has expired
		r.allow(fmt.Sprintf("10.1.%d.%d", i/250, i%250))
		clk.advance(time.Millisecond * 2)
	}
	r.mu.Lock()
	n := len(r.m)
	r.mu.Unlock()
	if n > 5000+1024 {
		t.Fatalf("map holds %d entries: expired IPs are kept", n)
	}
	clk.advance(2 * time.Minute)
	for i := 0; i < 2000; i++ { // 2000 more fresh IPs trigger a sweep of the whole second wave
		r.allow(fmt.Sprintf("10.2.%d.%d", i/250, i%250))
	}
	r.mu.Lock()
	n = len(r.m)
	r.mu.Unlock()
	if n > 2100 {
		t.Fatalf("map holds %d entries after a quiet minute, want about 2000", n)
	}
}

// refused reports whether the gateway closes a new TCP connection without sending a byte.
func refused(t *testing.T, addr string) bool {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = nc.Close() }()
	_ = nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	b, err := io.ReadAll(nc)
	if err != nil {
		t.Fatalf("read: %v (a refusal is a clean close)", err)
	}
	return len(b) == 0
}

// holdHandshake opens a connection and waits for the banner, so the gateway is known to be in its handshake.
func holdHandshake(t *testing.T, addr string) net.Conn {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nc.Close() })
	_ = nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := nc.Read(make([]byte, 4)); err != nil {
		t.Fatalf("held connection got no banner: %v", err)
	}
	return nc
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

// served reports whether a new connection reaches the machine; the fake machine's exec exits with status 3.
func served(h *harness) bool {
	c, err := h.dial(testID, h.learner)
	if err != nil {
		return false
	}
	defer func() { _ = c.Close() }()
	s, err := c.NewSession()
	if err != nil {
		return false
	}
	var ee *ssh.ExitError
	return errors.As(s.Run("x"), &ee)
}

func manyIPs(c *Config) { c.Limits.PerIPPerMinute = 10000 }

func TestUnauthenticatedCapRefusesBeforeLookup(t *testing.T) {
	h := newHarness(t, func(c *Config) { manyIPs(c); c.Limits.Unauthenticated = 2; c.HandshakeTimeout = 30 * time.Second })
	a := holdHandshake(t, h.addr)
	holdHandshake(t, h.addr)
	if !refused(t, h.addr) {
		t.Fatal("a third unauthenticated connection got bytes")
	}
	if _, err := h.dial(testID, h.learner); err == nil {
		t.Fatal("a handshake over the cap succeeded")
	}
	if n := h.ctl.readCount(); n != 0 {
		t.Fatalf("machine lookups = %d, want 0 for refused connections", n)
	}
	_ = a.Close() // a freed handshake slot lets the next learner in
	eventually(t, "slot freed by a closed handshake", func() bool {
		c, err := h.dial(testID, h.learner)
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	})
}

func TestUnauthenticatedSlotReleasedOnEveryExit(t *testing.T) {
	h := newHarness(t, func(c *Config) { manyIPs(c); c.Limits.Unauthenticated = 1; c.HandshakeTimeout = 300 * time.Millisecond })
	ok := func(what string) {
		t.Helper()
		eventually(t, what, func() bool {
			c, err := h.dial(testID, h.learner)
			if err == nil {
				_ = c.Close()
			}
			return err == nil
		})
	}
	holdHandshake(t, h.addr) // handshake timeout
	ok("slot freed after a handshake timeout")
	for i := 0; i < 3; i++ { // wrong key: the handshake fails
		wrong, err := h.dial(testID, newSigner(t))
		if err == nil {
			_ = wrong.Close()
			t.Fatal("a wrong key was accepted")
		}
	}
	ok("slot freed after failed authentication")
	nc, err := net.Dial("tcp", h.addr) // client drops mid-handshake
	if err != nil {
		t.Fatal(err)
	}
	_ = nc.Close()
	ok("slot freed after a client that left")
	// The server frees the slot after the client has seen the handshake end, so each dial may retry briefly.
	for i := 0; i < 3; i++ { // a served connection gives the slot back as soon as it authenticates
		ok("slot freed after a served connection")
	}
	var long *ssh.Client
	eventually(t, "an authenticated connection", func() bool {
		c, err := h.dial(testID, h.learner)
		long = c
		return err == nil
	})
	ok("slot freed while an authenticated connection stays open")
	_ = long.Close()
}

func TestAuthenticatedCap(t *testing.T) {
	h := newHarness(t, func(c *Config) { manyIPs(c); c.Limits.Authenticated = 2 })
	a := h.connect(t)
	h.connect(t)
	if served(h) {
		t.Fatal("a connection over the authenticated cap was served")
	}
	_ = a.Close()
	eventually(t, "slot freed by a closed connection", func() bool { return served(h) })
}

func TestAuthenticatedSlotReleasedWhenMachineFull(t *testing.T) {
	h := newHarness(t, func(c *Config) { manyIPs(c); c.Limits.Authenticated = 2; c.Limits.PerMachine = 1 })
	first := h.connect(t)
	for i := 0; i < 5; i++ { // each is refused by the machine limit and must not keep a slot
		if c, err := h.dial(testID, h.learner); err == nil {
			_ = c.Close()
		}
	}
	_ = first.Close()
	eventually(t, "machine freed", func() bool { s := h.tracker.Snapshot(); return len(s) == 0 || s[0].Sessions == 0 })
	for i := 0; i < 2; i++ { // both authenticated slots are free again
		c := h.connect(t)
		_ = c.Close()
		eventually(t, "machine freed", func() bool { s := h.tracker.Snapshot(); return len(s) == 0 || s[0].Sessions == 0 })
	}
}

func TestPerIPRateLimit(t *testing.T) {
	clk := newClock()
	h := newHarness(t, func(c *Config) { c.Limits.PerIPPerMinute = 3; c.Now = clk.now })
	for i := 0; i < 3; i++ {
		c := h.connect(t)
		_ = c.Close()
	}
	if !refused(t, h.addr) {
		t.Fatal("the fourth connection in a minute got bytes")
	}
	if n := h.ctl.readCount(); n != 3 {
		t.Fatalf("machine lookups = %d, want 3", n)
	}
	clk.advance(time.Minute)
	c := h.connect(t)
	_ = c.Close()
}

func TestIPConns(t *testing.T) {
	c := newIPConns(2)
	if !c.acquire("1.1.1.1") {
		t.Fatal("the first connection per IP must be allowed")
	}
	if !c.acquire("1.1.1.1") {
		t.Fatal("the second connection per IP must be allowed under a cap of 2")
	}
	if c.acquire("1.1.1.1") {
		t.Fatal("the third connection per IP must be refused under a cap of 2")
	}
	if !c.acquire("2.2.2.2") {
		t.Fatal("another IP has its own cap")
	}
	c.release("1.1.1.1")
	if !c.acquire("1.1.1.1") {
		t.Fatal("a released slot must be reusable")
	}
	c.release("1.1.1.1")
	c.release("1.1.1.1")
	c.release("2.2.2.2")
	c.mu.Lock()
	n := len(c.m)
	c.mu.Unlock()
	if n != 0 {
		t.Fatalf("map holds %d entries after every release", n)
	}
}

func TestPerIPUnauthenticatedCap(t *testing.T) {
	h := newHarness(t, func(c *Config) {
		manyIPs(c)
		c.Limits.Unauthenticated = 10
		c.Limits.PerIPUnauthenticated = 2
		c.HandshakeTimeout = 30 * time.Second
	})
	a := holdHandshake(t, h.addr)
	holdHandshake(t, h.addr)
	if !refused(t, h.addr) {
		t.Fatal("a third handshake from one IP got bytes")
	}
	if n := h.ctl.readCount(); n != 0 {
		t.Fatalf("machine lookups = %d, want 0 for refused connections", n)
	}
	_ = a.Close()
	eventually(t, "per-IP slot freed by a closed handshake", func() bool {
		c, err := h.dial(testID, h.learner)
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	})
}

func TestPerIPCapDoesNotLeakGlobalSlot(t *testing.T) {
	h := newHarness(t, func(c *Config) {
		manyIPs(c)
		c.Limits.Unauthenticated = 2
		c.Limits.PerIPUnauthenticated = 1
		c.HandshakeTimeout = 30 * time.Second
	})
	a := holdHandshake(t, h.addr)
	for i := 0; i < 5; i++ { // each is refused by the per-IP cap and must not take a global slot
		if !refused(t, h.addr) {
			t.Fatal("a second handshake from one IP got bytes")
		}
	}
	_ = a.Close()
	eventually(t, "slot freed", func() bool {
		c, err := h.dial(testID, h.learner)
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	})
}
