package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

const termOrigin = "https://dojo.test"

type fakeDialer struct {
	url        string // the fake runner's ws URL
	err        error
	calls      atomic.Int32
	id         string
	cols, rows int
}

func (d *fakeDialer) Terminal(ctx context.Context, id string, cols, rows int) (*websocket.Conn, error) {
	d.calls.Add(1)
	d.id, d.cols, d.rows = id, cols, rows
	if d.err != nil {
		return nil, d.err
	}
	c, resp, err := websocket.Dial(ctx, d.url, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	c.SetReadLimit(termReadLimit)
	return c, nil
}

// lockedLabReader lets a test change the row while the relay runs.
type lockedLabReader struct {
	mu  sync.Mutex
	row repo.GetLabViewRow
	ok  bool
	n   int
}

func (l *lockedLabReader) CurrentLab(context.Context, pgtype.UUID) (repo.GetLabViewRow, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.n++
	return l.row, l.ok, nil
}

func (l *lockedLabReader) set(row repo.GetLabViewRow) {
	l.mu.Lock()
	l.row, l.ok = row, true
	l.mu.Unlock()
}

func (l *lockedLabReader) reads() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.n
}

func labRow(state, reason string) repo.GetLabViewRow {
	r := repo.GetLabViewRow{State: state, RunnerID: runnerID}
	if reason != "" {
		r.EndReason = pgtype.Text{String: reason, Valid: true}
	}
	return r
}

func termHandler(rd LabReader, d TerminalDialer, rl *RateLimits, f *fakeSessions) http.Handler {
	if f == nil {
		f = &fakeSessions{row: activeRow(time.Now(), false), learner: repo.Learner{Username: "ada"}}
	}
	return New(fakeReady{}, Auth{Store: f, Labs: &Labs{Reader: rd, Terminals: d, Origin: termOrigin}}, rl, nil, nil)
}

func termReq(mod func(*http.Request)) *http.Request { return termReqAt(terminalPath, mod) }

func termReqAt(path string, mod func(*http.Request)) *http.Request {
	req := httptest.NewRequest(http.MethodGet, path+"?cols=80&rows=24", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: goodToken})
	req.Header.Set("Origin", termOrigin)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	if mod != nil {
		mod(req)
	}
	return req
}

func TestTerminalRefusalsInTheDesignOrder(t *testing.T) {
	suspended := &fakeSessions{row: activeRow(time.Now(), true)}
	bearer := &fakeSessions{cli: activeCLI(time.Now(), false)}
	cases := []struct {
		name      string
		f         *fakeSessions
		mod       func(*http.Request)
		lab       repo.GetLabViewRow
		found     bool
		dialErr   error
		burst     int // 0 = no limiter
		code      int
		body      string
		wantReads int
		wantDials int32
	}{
		{name: "no cookie", mod: func(r *http.Request) { r.Header.Del("Cookie") }, code: 401, body: "unauthenticated"},
		{name: "bearer", f: bearer, mod: func(r *http.Request) {
			r.Header.Del("Cookie")
			r.Header.Set("Authorization", "Bearer "+goodCLIToken)
		}, code: 403, body: "forbidden"},
		{name: "suspended beats a bad origin", f: suspended, mod: func(r *http.Request) { r.Header.Set("Origin", "https://evil.test") }, code: 403, body: "account_suspended"},
		{name: "wrong origin", mod: func(r *http.Request) { r.Header.Set("Origin", "https://evil.test") }, code: 403, body: "csrf_rejected"},
		{name: "no origin", mod: func(r *http.Request) { r.Header.Del("Origin") }, code: 403, body: "csrf_rejected"},
		{name: "origin with a path", mod: func(r *http.Request) { r.Header.Set("Origin", termOrigin+"/") }, code: 403, body: "csrf_rejected"},
		{name: "cross-site fetch", mod: func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }, code: 403, body: "csrf_rejected"},
		{name: "same-site fetch", mod: func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") }, code: 403, body: "csrf_rejected"},
		{name: "budget beats a bad query", mod: func(r *http.Request) { r.URL.RawQuery = "cols=1" }, burst: -1, code: 429, body: "rate_limited"},
		{name: "not an upgrade", mod: func(r *http.Request) { r.Header.Del("Upgrade") }, code: 400, body: "bad_request"},
		{name: "no size", mod: func(r *http.Request) { r.URL.RawQuery = "" }, code: 400, body: "bad_request"},
		{name: "cols too small", mod: func(r *http.Request) { r.URL.RawQuery = "cols=9&rows=24" }, code: 400, body: "bad_request"},
		{name: "cols too big", mod: func(r *http.Request) { r.URL.RawQuery = "cols=501&rows=24" }, code: 400, body: "bad_request"},
		{name: "rows too small", mod: func(r *http.Request) { r.URL.RawQuery = "cols=80&rows=4" }, code: 400, body: "bad_request"},
		{name: "rows too big", mod: func(r *http.Request) { r.URL.RawQuery = "cols=80&rows=201" }, code: 400, body: "bad_request"},
		{name: "rows not a number", mod: func(r *http.Request) { r.URL.RawQuery = "cols=80&rows=x" }, code: 400, body: "bad_request"},
		{name: "no lab", code: 404, body: "not_found", wantReads: 1},
		{name: "destroyed lab", lab: labRow("destroyed", "stopped"), found: true, code: 404, body: "not_found", wantReads: 1},
		{name: "failed lab", lab: labRow("failed", "lost"), found: true, code: 404, body: "not_found", wantReads: 1},
		{name: "queued", lab: repo.GetLabViewRow{State: "queued"}, found: true, code: 409, body: "lab_not_ready", wantReads: 1},
		{name: "preparing", lab: labRow("preparing", ""), found: true, code: 409, body: "lab_not_ready", wantReads: 1},
		{name: "stopping", lab: labRow("stopping", "idle"), found: true, code: 409, body: "lab_not_ready", wantReads: 1},
		{name: "runner full", lab: labRow("ready", ""), found: true, dialErr: runnerapi.ErrFull, code: 503, body: "terminal_full", wantReads: 1, wantDials: 1},
		{name: "runner down", lab: labRow("running", ""), found: true, dialErr: runnerapi.ErrUnavailable, code: 502, body: "runner_unavailable", wantReads: 1, wantDials: 1},
		{name: "machine gone at the runner", lab: labRow("ready", ""), found: true, dialErr: runnerapi.ErrNotFound, code: 502, body: "runner_unavailable", wantReads: 1, wantDials: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rd := &lockedLabReader{row: c.lab, ok: c.found}
			d := &fakeDialer{err: c.dialErr}
			rl := testLimits(5)
			if c.burst != 0 {
				rl.Terminal = newMemLimiter(1, time.Hour, 10, time.Now)
				rl.Terminal.Allow("learner:" + activeRow(time.Now(), false).LearnerID.String()) // spend the one token
			}
			rec := httptest.NewRecorder()
			termHandler(rd, d, rl, c.f).ServeHTTP(rec, termReq(c.mod))
			if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.body) {
				t.Fatalf("got %d %s", rec.Code, rec.Body)
			}
			if c.code == 429 && rec.Header().Get("Retry-After") == "" {
				t.Error("429 without Retry-After")
			}
			if rd.reads() != c.wantReads || d.calls.Load() != c.wantDials {
				t.Errorf("lab reads %d (want %d), dials %d (want %d)", rd.reads(), c.wantReads, d.calls.Load(), c.wantDials)
			}
		})
	}
}

func TestTerminalBadOriginSpendsNoBudget(t *testing.T) {
	rl := testLimits(5)
	rl.Terminal = newMemLimiter(1, time.Hour, 10, time.Now)
	rd := &lockedLabReader{}
	h := termHandler(rd, &fakeDialer{}, rl, nil)
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, termReq(func(r *http.Request) { r.Header.Set("Origin", "https://evil.test") }))
		if rec.Code != 403 {
			t.Fatalf("attempt %d: %d", i, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, termReq(nil))
	if rec.Code != 404 { // past the budget, no lab
		t.Fatalf("a refused origin spent the budget: %d %s", rec.Code, rec.Body)
	}
}

func TestTerminalWithoutAConfiguredOriginRefusesEverything(t *testing.T) {
	f := &fakeSessions{row: activeRow(time.Now(), false)}
	h := New(fakeReady{}, Auth{Store: f, Labs: &Labs{Reader: &lockedLabReader{}, Terminals: &fakeDialer{}}}, testLimits(5), nil, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, termReq(func(r *http.Request) { r.Header.Del("Origin") }))
	if rec.Code != 403 {
		t.Fatalf("%d", rec.Code)
	}
}

func TestTerminalWithoutARunnerIsNotFound(t *testing.T) {
	f := &fakeSessions{row: activeRow(time.Now(), false)}
	h := New(fakeReady{}, Auth{Store: f, Labs: &Labs{Reader: &lockedLabReader{}, Origin: termOrigin}}, testLimits(5), nil, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, termReq(nil))
	if rec.Code != 404 {
		t.Fatalf("%d", rec.Code)
	}
}

// termRig runs the API handler and a scripted runner on real sockets and counts live handlers.
type termRig struct {
	api    *httptest.Server
	rd     *lockedLabReader
	dial   *fakeDialer
	active atomic.Int32
	runner chan *websocket.Conn // the runner's end of the stream
	sess   *toggleSessions
	path   string
}

const otherToken = "c" // a second cookie value (repeated tokenLen times) for another session of the same learner

// toggleSessions is a session store whose sessions can be ended or suspended while a stream is open. Each token
// is its own session, found by its hash; dbErr makes every lookup fail with a database error.
type toggleSessions struct {
	*fakeSessions
	mu    sync.Mutex
	state map[string]sessState // by token hash
	dbErr error
}

type sessState struct{ gone, suspended bool }

func (s *toggleSessions) GetActiveSession(_ context.Context, h []byte) (repo.GetActiveSessionRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dbErr != nil {
		return repo.GetActiveSessionRow{}, s.dbErr
	}
	st := s.state[string(h)]
	if st.gone || (string(h) != string(HashToken(goodToken)) && string(h) != string(HashToken(strings.Repeat(otherToken, tokenLen)))) {
		return repo.GetActiveSessionRow{}, pgx.ErrNoRows
	}
	return *activeRow(time.Now(), st.suspended), nil
}

// set ends or suspends the stream's own session (goodToken).
func (s *toggleSessions) set(gone, suspended bool) { s.setToken(goodToken, gone, suspended) }

func (s *toggleSessions) setToken(token string, gone, suspended bool) {
	s.mu.Lock()
	s.state[string(HashToken(token))] = sessState{gone, suspended}
	s.mu.Unlock()
}

func (s *toggleSessions) failWith(err error) {
	s.mu.Lock()
	s.dbErr = err
	s.mu.Unlock()
}

func newTermRig(t *testing.T, script func(c *websocket.Conn)) *termRig {
	t.Helper()
	return newTermRigWith(t, script, terminalPath, func(g *termRig) Auth {
		return Auth{Store: g.sess, Labs: &Labs{Reader: g.rd, Terminals: g.dial, Origin: termOrigin}}
	})
}

// newTermRigWith builds the rig around the Auth mount returns (the lab or the exam terminal), served at path.
func newTermRigWith(t *testing.T, script func(c *websocket.Conn), path string, mount func(g *termRig) Auth) *termRig {
	t.Helper()
	g := &termRig{rd: &lockedLabReader{}, runner: make(chan *websocket.Conn, 1), path: path}
	g.rd.set(labRow("ready", ""))
	rs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		c.SetReadLimit(termReadLimit)
		g.runner <- c
		if script == nil {
			script = func(c *websocket.Conn) { _, _, _ = c.Read(context.Background()) }
		}
		script(c)
	}))
	t.Cleanup(rs.Close)
	g.dial = &fakeDialer{url: "ws" + strings.TrimPrefix(rs.URL, "http")}
	g.sess = &toggleSessions{fakeSessions: &fakeSessions{learner: repo.Learner{Username: "ada"}}, state: map[string]sessState{}}
	h := New(fakeReady{}, mount(g), testLimits(5), nil, nil)
	g.api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.active.Add(1)
		defer g.active.Add(-1)
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(g.api.Close)
	return g
}

func (g *termRig) open(t *testing.T) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{"Origin": {termOrigin}, "Cookie": {SessionCookie + "=" + goodToken}}
	c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(g.api.URL, "http")+g.path+"?cols=100&rows=30",
		&websocket.DialOptions{HTTPHeader: hdr})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
	return c
}

func (g *termRig) settled(t *testing.T) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); g.active.Load() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("handler still running after the stream ended: a goroutine or connection leaked")
		}
	}
}

func read(t *testing.T, c *websocket.Conn) (websocket.MessageType, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	mt, b, err := c.Read(ctx)
	return mt, string(b), err
}

func echo(c *websocket.Conn) {
	for {
		mt, b, err := c.Read(context.Background())
		if err != nil {
			return
		}
		if mt == websocket.MessageBinary {
			_ = c.Write(context.Background(), mt, b)
		}
	}
}

func TestTerminalRelaysBothWaysAndPassesTheSizeAndTheLabsMachine(t *testing.T) {
	g := newTermRig(t, echo)
	c := g.open(t)
	ctx := context.Background()
	if err := c.Write(ctx, websocket.MessageBinary, []byte("echo ok\n")); err != nil {
		t.Fatal(err)
	}
	if mt, s, err := read(t, c); err != nil || mt != websocket.MessageBinary || s != "echo ok\n" {
		t.Fatalf("got %v %q %v", mt, s, err)
	}
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":120,"rows":40}`)); err != nil {
		t.Fatal(err)
	}
	if g.dial.cols != 100 || g.dial.rows != 30 || g.dial.id != uuidText(runnerID) {
		t.Errorf("dialed %s %dx%d", g.dial.id, g.dial.cols, g.dial.rows)
	}
	_ = c.Close(websocket.StatusNormalClosure, "")
	g.settled(t)
}

func TestTerminalForwardsAResizeFrameUnchanged(t *testing.T) {
	got := make(chan string, 1)
	g := newTermRig(t, func(c *websocket.Conn) {
		mt, b, err := c.Read(context.Background())
		if err == nil && mt == websocket.MessageText {
			got <- string(b)
		}
		_, _, _ = c.Read(context.Background())
	})
	c := g.open(t)
	const frame = `{"type":"resize","cols":120,"rows":40}`
	_ = c.Write(context.Background(), websocket.MessageText, []byte(frame))
	select {
	case s := <-got:
		if s != frame {
			t.Fatalf("runner got %q", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the runner never got the resize")
	}
	_ = c.Close(websocket.StatusNormalClosure, "")
	g.settled(t)
}

func TestTerminalClosesWhenTheRunnerEnds(t *testing.T) {
	cases := []struct {
		name       string
		runner     func(c *websocket.Conn)
		row        repo.GetLabViewRow
		wantCode   websocket.StatusCode
		wantReason string
		wantFrame  string
	}{
		{"shell exit", func(c *websocket.Conn) { _ = c.Close(websocket.StatusNormalClosure, "") }, labRow("running", ""), 1000, "", ""},
		{"runner break, lab alive", func(c *websocket.Conn) { _ = c.Close(4002, "runner") }, labRow("ready", ""), 4002, "runner", ""},
		{"runner break, lab idle-stopped", func(c *websocket.Conn) { _ = c.Close(4002, "runner") }, labRow("stopping", "idle"), 4000, "idle", `{"type":"closed","reason":"idle"}`},
		{"stream dropped, lab out of quota", func(c *websocket.Conn) { c.CloseNow() }, labRow("destroyed", "quota"), 4000, "quota", `{"type":"closed","reason":"quota"}`},
		{"stream dropped, lab expired", func(c *websocket.Conn) { c.CloseNow() }, labRow("stopping", "expired"), 4000, "expired", `{"type":"closed","reason":"expired"}`},
		{"stream dropped, lab lost", func(c *websocket.Conn) { c.CloseNow() }, labRow("failed", "lost"), 4000, "lost", `{"type":"closed","reason":"lost"}`},
		{"learner stop", func(c *websocket.Conn) { c.CloseNow() }, labRow("stopping", "canceled"), 4000, "stopped", `{"type":"closed","reason":"stopped"}`},
		{"other reason reads as ended", func(c *websocket.Conn) { c.CloseNow() }, labRow("destroyed", "setup"), 4000, "ended", `{"type":"closed","reason":"ended"}`},
		{"stream dropped, lab alive", func(c *websocket.Conn) { c.CloseNow() }, labRow("running", ""), 4002, "runner", ""},
		{"runner protocol error", func(c *websocket.Conn) { _ = c.Close(4001, "protocol") }, labRow("ready", ""), 4001, "protocol", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newTermRig(t, nil)
			c := g.open(t)
			rc := <-g.runner
			g.rd.set(tc.row)
			go tc.runner(rc)
			var frame string
			for {
				mt, s, err := read(t, c)
				if err != nil {
					if websocket.CloseStatus(err) != tc.wantCode {
						t.Fatalf("closed with %v, want %d", err, tc.wantCode)
					}
					if tc.wantReason != "" && !strings.Contains(err.Error(), tc.wantReason) {
						t.Errorf("reason: %v, want %q", err, tc.wantReason)
					}
					break
				}
				if mt == websocket.MessageText {
					frame = s
				}
			}
			if frame != tc.wantFrame {
				t.Errorf("closed frame %q, want %q", frame, tc.wantFrame)
			}
			g.settled(t)
		})
	}
}

func TestTerminalClosesBothHopsOnAClientProtocolError(t *testing.T) {
	cases := map[string]struct {
		mt websocket.MessageType
		b  []byte
	}{
		"input over 16 KiB":         {websocket.MessageBinary, make([]byte, maxInputFrame+1)},
		"text that is not a resize": {websocket.MessageText, []byte(`{"type":"input","data":"x"}`)},
		"resize out of bounds":      {websocket.MessageText, []byte(`{"type":"resize","cols":9,"rows":24}`)},
		"text that is not JSON":     {websocket.MessageText, []byte(`ls`)},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			g := newTermRig(t, echo)
			c := g.open(t)
			rc := <-g.runner
			if err := c.Write(context.Background(), tc.mt, tc.b); err != nil {
				t.Fatal(err)
			}
			if _, _, err := read(t, c); websocket.CloseStatus(err) != 4001 {
				t.Fatalf("client close: %v, want 4001", err)
			}
			_ = rc // the runner's script returns when its end breaks; settled proves the API released it
			g.settled(t)
		})
	}
}

func TestTerminalClientReadLimit(t *testing.T) {
	g := newTermRig(t, echo)
	c := g.open(t)
	c.SetReadLimit(1 << 20)
	// Between the library's 32 KiB default and our 64 KiB: read, then refused as a protocol error, not as too big.
	_ = c.Write(context.Background(), websocket.MessageText, make([]byte, 40<<10))
	if _, _, err := read(t, c); websocket.CloseStatus(err) != 4001 {
		t.Fatalf("40 KiB text: got %v, want 4001", err)
	}
	g = newTermRig(t, echo)
	c = g.open(t)
	c.SetReadLimit(1 << 20)
	_ = c.Write(context.Background(), websocket.MessageBinary, make([]byte, termReadLimit+1))
	if _, _, err := read(t, c); websocket.CloseStatus(err) != websocket.StatusMessageTooBig {
		t.Fatalf("got %v, want 1009", err)
	}
	g.settled(t)
}

func TestTerminalClientGoneClosesTheRunnerSide(t *testing.T) {
	ended := make(chan error, 1)
	g := newTermRig(t, func(c *websocket.Conn) {
		_, _, err := c.Read(context.Background())
		ended <- err
	})
	c := g.open(t)
	<-g.runner
	c.CloseNow() // the browser tab vanishes
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("runner read succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the runner stream stayed open after the client left")
	}
	g.settled(t)
}

func TestTerminalDropsAClientThatAnswersNoPings(t *testing.T) {
	oldE, oldP := termPingEvery, termPongWithin
	termPingEvery, termPongWithin = 20*time.Millisecond, 60*time.Millisecond
	t.Cleanup(func() { termPingEvery, termPongWithin = oldE, oldP })
	g := newTermRig(t, echo)
	c := g.open(t) // never reads, so the library never answers a ping
	_ = c
	g.settled(t)
}

func TestTerminalKeepsAClientThatAnswers(t *testing.T) {
	oldE, oldP := termPingEvery, termPongWithin
	termPingEvery, termPongWithin = 20*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { termPingEvery, termPongWithin = oldE, oldP })
	g := newTermRig(t, echo)
	c := g.open(t)
	go func() { // reading answers the pings
		for {
			if _, _, err := c.Read(context.Background()); err != nil {
				return
			}
		}
	}()
	time.Sleep(300 * time.Millisecond)
	if g.active.Load() != 1 {
		t.Fatal("a client that answers pings was dropped")
	}
	c.CloseNow()
	g.settled(t)
}

func TestTerminalClosesWhenTheRowEndsUnderASilentStream(t *testing.T) {
	old := termWatchEvery
	termWatchEvery = 20 * time.Millisecond
	t.Cleanup(func() { termWatchEvery = old })
	other := labRow("preparing", "")
	other.ID = pgtype.UUID{Bytes: [16]byte{9}, Valid: true}
	cases := []struct {
		name, reason string
		row          repo.GetLabViewRow
	}{
		{"idle stop", "idle", labRow("stopping", "idle")},
		{"destroyed after a quota stop", "quota", labRow("destroyed", "quota")},
		{"a newer lab took its place", "ended", other},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newTermRig(t, nil) // the runner never says anything
			c := g.open(t)
			<-g.runner
			time.Sleep(60 * time.Millisecond)
			if g.active.Load() != 1 {
				t.Fatal("a live lab's stream was closed")
			}
			g.rd.set(tc.row)
			var frame string
			for {
				mt, s, err := read(t, c)
				if err != nil {
					if websocket.CloseStatus(err) != 4000 {
						t.Fatalf("closed with %v, want 4000", err)
					}
					break
				}
				if mt == websocket.MessageText {
					frame = s
				}
			}
			if want := `{"type":"closed","reason":"` + tc.reason + `"}`; frame != want {
				t.Errorf("frame %q, want %q", frame, want)
			}
			g.settled(t)
		})
	}
}

func TestTerminalClosesWhenTheSessionEnds(t *testing.T) {
	old := termWatchEvery
	termWatchEvery = 20 * time.Millisecond
	t.Cleanup(func() { termWatchEvery = old })
	cases := []struct {
		name            string
		gone, suspended bool
	}{
		{"signed out or revoked", true, false},
		{"suspended", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newTermRig(t, nil)
			c := g.open(t)
			<-g.runner
			time.Sleep(60 * time.Millisecond)
			if g.active.Load() != 1 {
				t.Fatal("a live session's stream was closed")
			}
			g.sess.set(tc.gone, tc.suspended)
			var frame string
			for {
				mt, s, err := read(t, c)
				if err != nil {
					if websocket.CloseStatus(err) != 4000 {
						t.Fatalf("closed with %v, want 4000", err)
					}
					break
				}
				if mt == websocket.MessageText {
					frame = s
				}
			}
			if want := `{"type":"closed","reason":"signed_out"}`; frame != want {
				t.Errorf("frame %q, want %q", frame, want)
			}
			g.settled(t)
		})
	}
}

func TestTerminalStaysOpenWhenTheSessionRecheckFails(t *testing.T) {
	old := termWatchEvery
	termWatchEvery = 20 * time.Millisecond
	t.Cleanup(func() { termWatchEvery = old })
	g := newTermRig(t, nil)
	c := g.open(t)
	<-g.runner
	g.sess.failWith(errors.New("db down"))
	time.Sleep(150 * time.Millisecond) // several watch ticks, all failing
	if g.active.Load() != 1 {
		t.Fatal("a database error on the re-check closed the stream")
	}
	g.sess.failWith(nil)
	g.sess.set(true, false)
	if _, _, err := drain(t, c); websocket.CloseStatus(err) != 4000 {
		t.Fatalf("after the database recovered, closed with %v, want 4000", err)
	}
	g.settled(t)
}

func TestTerminalIgnoresARevokedSessionThatIsNotItsOwn(t *testing.T) {
	old := termWatchEvery
	termWatchEvery = 20 * time.Millisecond
	t.Cleanup(func() { termWatchEvery = old })
	g := newTermRig(t, nil)
	c := g.open(t)
	<-g.runner
	g.sess.setToken(strings.Repeat(otherToken, tokenLen), true, false)
	time.Sleep(150 * time.Millisecond)
	if g.active.Load() != 1 {
		t.Fatal("revoking another session closed this stream")
	}
	g.sess.set(true, false)
	if frame, _, err := drain(t, c); websocket.CloseStatus(err) != 4000 || frame != `{"type":"closed","reason":"signed_out"}` {
		t.Fatalf("own session revoked: frame %q, err %v", frame, err)
	}
	g.settled(t)
}

func TestExamTerminalClosesWhenTheSessionEnds(t *testing.T) {
	old := termWatchEvery
	termWatchEvery = 20 * time.Millisecond
	t.Cleanup(func() { termWatchEvery = old })
	st := &fakeExams{term: repo.ExamTerminalTarget{RunnerID: "r1"}}
	g := newTermRigWith(t, nil, examTerminalPath, func(g *termRig) Auth {
		return Auth{Store: g.sess, Exams: &Exams{Store: st, Terminals: g.dial, Origin: termOrigin}}
	})
	c := g.open(t)
	<-g.runner
	time.Sleep(60 * time.Millisecond)
	if g.active.Load() != 1 {
		t.Fatal("a live session's exam stream was closed")
	}
	g.sess.set(true, false)
	if frame, _, err := drain(t, c); websocket.CloseStatus(err) != 4000 || frame != `{"type":"closed","reason":"signed_out"}` {
		t.Fatalf("frame %q, err %v", frame, err)
	}
	g.settled(t)
}

// drain reads until the stream closes and returns the last text frame and the close error.
func drain(t *testing.T, c *websocket.Conn) (frame string, mt websocket.MessageType, err error) {
	t.Helper()
	for {
		var s string
		mt, s, err = read(t, c)
		if err != nil {
			return frame, mt, err
		}
		if mt == websocket.MessageText {
			frame = s
		}
	}
}
