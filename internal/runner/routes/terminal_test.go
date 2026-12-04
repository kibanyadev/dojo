package routes

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/runner/activity"
)

// fakeShell is a shell whose output the test writes and whose input and size it reads.
type fakeShell struct {
	out                 *io.PipeReader
	outW                *io.PipeWriter
	mu                  sync.Mutex
	in                  bytes.Buffer
	cols                int
	rows                int
	waitErr             error
	writeErr, resizeErr error
	blockWrite          bool
	closed              chan struct{}
	once                sync.Once
}

func newFakeShell() *fakeShell {
	r, w := io.Pipe()
	return &fakeShell{out: r, outW: w, closed: make(chan struct{})}
}

func (s *fakeShell) Read(p []byte) (int, error) { return s.out.Read(p) }
func (s *fakeShell) Write(p []byte) (int, error) {
	if s.blockWrite {
		<-s.closed // a stuck pty: only closing the shell frees it
		return 0, io.ErrClosedPipe
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	s.in.Write(p)
	return len(p), nil
}
func (s *fakeShell) Resize(c, r int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.resizeErr != nil {
		return s.resizeErr
	}
	s.cols, s.rows = c, r
	return nil
}
func (s *fakeShell) Wait() error { return s.waitErr }
func (s *fakeShell) Close() error {
	s.once.Do(func() { close(s.closed); _ = s.outW.Close() })
	return nil
}
func (s *fakeShell) input() string    { s.mu.Lock(); defer s.mu.Unlock(); return s.in.String() }
func (s *fakeShell) size() (int, int) { s.mu.Lock(); defer s.mu.Unlock(); return s.cols, s.rows }

type termEnv struct {
	f       *fakeBackend
	tr      *activity.Tracker
	srv     *httptest.Server
	id      uuid.UUID
	shell   *fakeShell
	more    []*fakeShell // handed to the next opens before shell, one per terminal
	opened  int
	dialErr error
}

func newTermEnv(t *testing.T, tweak func(*http.Server), opts ...func(*Config)) *termEnv {
	t.Helper()
	e := &termEnv{f: newFake(), tr: activity.New(nil), shell: newFakeShell(), id: uuid.New()}
	e.f.add(e.id)
	cfg := Config{Name: "container", Backend: e.f, Scope: "dojo-it", Log: quiet, Activity: e.tr,
		Shells: func(_ context.Context, addr, id string, cols, rows int) (Shell, error) {
			e.opened++
			if e.dialErr != nil {
				return nil, e.dialErr
			}
			if addr != "10.213.0.3:22" || id != e.id.String() || cols != 80 || rows != 24 {
				t.Errorf("shell opened with %s %s %dx%d", addr, id, cols, rows)
			}
			if len(e.more) > 0 {
				sh := e.more[0]
				e.more = e.more[1:]
				return sh, nil
			}
			return e.shell, nil
		}}
	for _, o := range opts {
		o(&cfg)
	}
	h := New(cfg)
	e.srv = httptest.NewUnstartedServer(h)
	if tweak != nil {
		tweak(e.srv.Config)
	}
	e.srv.Start()
	t.Cleanup(e.srv.Close)
	return e
}

func (e *termEnv) url(q string) string {
	return "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/v1/machines/" + e.id.String() + "/terminal" + q
}

func (e *termEnv) dial(t *testing.T) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, e.url("?cols=80&rows=24"), nil)
	if err != nil {
		t.Fatal(err)
	}
	closeBody(resp)
	t.Cleanup(func() { _ = c.CloseNow() })
	return c
}

func readCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 5*time.Second)
}

func wantClose(t *testing.T, c *websocket.Conn, code websocket.StatusCode) {
	t.Helper()
	ctx, cancel := readCtx()
	defer cancel()
	for {
		_, _, err := c.Read(ctx)
		if err == nil {
			continue
		}
		if got := websocket.CloseStatus(err); got != code {
			t.Fatalf("close = %d (%v), want %d", got, err, code)
		}
		return
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func sessions(tr *activity.Tracker, id uuid.UUID) int {
	for _, e := range tr.Snapshot() {
		if e.ID == id.String() {
			return e.Sessions
		}
	}
	return 0
}

func TestTerminalRoundTripAndResize(t *testing.T) {
	e := newTermEnv(t, nil)
	c := e.dial(t)
	ctx, cancel := readCtx()
	defer cancel()
	if err := c.Write(ctx, websocket.MessageBinary, []byte("echo ok\n")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "input", func() bool { return e.shell.input() == "echo ok\n" })
	go func() { _, _ = e.shell.outW.Write([]byte("ok\r\n")) }()
	typ, data, err := c.Read(ctx)
	if err != nil || typ != websocket.MessageBinary || string(data) != "ok\r\n" {
		t.Fatalf("read = %v %q %v", typ, data, err)
	}
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":120,"rows":40}`)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "resize", func() bool { c, r := e.shell.size(); return c == 120 && r == 40 })
	if sessions(e.tr, e.id) != 1 {
		t.Fatalf("sessions = %d, want 1", sessions(e.tr, e.id))
	}
	_ = c.Close(websocket.StatusNormalClosure, "")
	eventually(t, "session close", func() bool { return sessions(e.tr, e.id) == 0 })
	select {
	case <-e.shell.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("shell not closed when the page left")
	}
}

func TestTerminalActivityCountsInputOnly(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	tick := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	f := newFake()
	id := uuid.New()
	f.add(id)
	tr := activity.New(tick)
	sh := newFakeShell()
	h := New(Config{Backend: f, Scope: "s", Log: quiet, Activity: tr, Shells: func(context.Context, string, string, int, int) (Shell, error) { return sh, nil }})
	srv := httptest.NewServer(h)
	defer srv.Close()
	ctx, cancel := readCtx()
	defer cancel()
	c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/machines/"+id.String()+"/terminal?cols=80&rows=24", nil)
	if err != nil {
		t.Fatal(err)
	}
	closeBody(resp)
	defer c.CloseNow()
	last := func() time.Time { return tr.Snapshot()[0].LastActivityAt }
	opened := last()
	mu.Lock()
	now = now.Add(time.Minute)
	mu.Unlock()
	go func() { _, _ = sh.outW.Write([]byte("lots of output")) }()
	if _, _, err := c.Read(ctx); err != nil {
		t.Fatal(err)
	}
	if !last().Equal(opened) {
		t.Fatal("output counted as activity")
	}
	if err := c.Write(ctx, websocket.MessageBinary, []byte("x")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "input counted", func() bool { return last().After(opened) })
}

func TestTerminalLimitPerMachine(t *testing.T) {
	e := newTermEnv(t, nil)
	for i := 0; i < MaxSessionsPerMachine; i++ {
		e.tr.Open(e.id.String()) // SSH connections of the gateway count too
	}
	resp, err := getUpgrade(e.srv.URL + "/v1/machines/" + e.id.String() + "/terminal?cols=80&rows=24")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 409 || strings.TrimSpace(string(body)) != `{"error":"full"}` {
		t.Fatalf("got %d %s", resp.StatusCode, body)
	}
	if e.opened != 0 {
		t.Fatal("a refused terminal opened a shell")
	}
	e.tr.Close(e.id.String())
	e.dial(t) // one slot free
}

func TestTerminalRefusals(t *testing.T) {
	e := newTermEnv(t, nil)
	base := e.srv.URL + "/v1/machines/"
	for name, tc := range map[string]struct {
		path string
		code int
		body string
	}{
		"bad id":       {"nope/terminal?cols=80&rows=24", 400, "bad_request"},
		"no size":      {e.id.String() + "/terminal", 400, "bad_request"},
		"cols low":     {e.id.String() + "/terminal?cols=9&rows=24", 400, "bad_request"},
		"cols high":    {e.id.String() + "/terminal?cols=501&rows=24", 400, "bad_request"},
		"rows low":     {e.id.String() + "/terminal?cols=80&rows=4", 400, "bad_request"},
		"rows high":    {e.id.String() + "/terminal?cols=80&rows=201", 400, "bad_request"},
		"cols twice":   {e.id.String() + "/terminal?cols=80&cols=81&rows=24", 400, "bad_request"},
		"rows not int": {e.id.String() + "/terminal?cols=80&rows=x", 400, "bad_request"},
		"unknown":      {uuid.NewString() + "/terminal?cols=80&rows=24", 404, "not_found"},
	} {
		resp, err := getUpgrade(base + tc.path)
		if err != nil {
			t.Fatal(name, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != tc.code || strings.TrimSpace(string(b)) != `{"error":"`+tc.body+`"}` {
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	if sessions(e.tr, e.id) != 0 || e.opened != 0 {
		t.Fatal("a refusal opened a session")
	}
	// A plain GET with a valid query is refused before it takes a slot or opens a shell.
	resp, err := http.Get(e.srv.URL + "/v1/machines/" + e.id.String() + "/terminal?cols=80&rows=24")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 || e.opened != 0 || sessions(e.tr, e.id) != 0 {
		t.Fatalf("non-upgrade = %d, shells opened %d", resp.StatusCode, e.opened)
	}
}

func TestTerminalDialFailureIs502AndReleases(t *testing.T) {
	e := newTermEnv(t, nil)
	e.dialErr = errors.New("ssh: handshake failed")
	resp, err := getUpgrade(e.srv.URL + "/v1/machines/" + e.id.String() + "/terminal?cols=80&rows=24")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 502 || strings.TrimSpace(string(b)) != `{"error":"backend_error"}` {
		t.Fatalf("got %d %s", resp.StatusCode, b)
	}
	if sessions(e.tr, e.id) != 0 {
		t.Fatal("a failed dial kept its session")
	}
}

func TestTerminalProtocolErrorsClose4001(t *testing.T) {
	for name, send := range map[string]func(context.Context, *websocket.Conn) error{
		"oversized input": func(ctx context.Context, c *websocket.Conn) error {
			return c.Write(ctx, websocket.MessageBinary, make([]byte, MaxInputFrame+1))
		},
		"text not json": func(ctx context.Context, c *websocket.Conn) error {
			return c.Write(ctx, websocket.MessageText, []byte("hi"))
		},
		"unknown type": func(ctx context.Context, c *websocket.Conn) error {
			return c.Write(ctx, websocket.MessageText, []byte(`{"type":"input","cols":80,"rows":24}`))
		},
		"cols too small": func(ctx context.Context, c *websocket.Conn) error {
			return c.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":9,"rows":24}`))
		},
		"rows too large": func(ctx context.Context, c *websocket.Conn) error {
			return c.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":80,"rows":201}`))
		},
		"missing size": func(ctx context.Context, c *websocket.Conn) error {
			return c.Write(ctx, websocket.MessageText, []byte(`{"type":"resize"}`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTermEnv(t, nil)
			c := e.dial(t)
			ctx, cancel := readCtx()
			defer cancel()
			_ = send(ctx, c)
			wantClose(t, c, 4001)
			eventually(t, "session released", func() bool { return sessions(e.tr, e.id) == 0 })
		})
	}
}

func TestTerminalFullSizeInputFrameIsAccepted(t *testing.T) {
	e := newTermEnv(t, nil)
	c := e.dial(t)
	ctx, cancel := readCtx()
	defer cancel()
	if err := c.Write(ctx, websocket.MessageBinary, bytes.Repeat([]byte("a"), MaxInputFrame)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "16 KiB input", func() bool { return len(e.shell.input()) == MaxInputFrame })
}

func TestTerminalShellExitCloses1000(t *testing.T) {
	e := newTermEnv(t, nil)
	e.shell.waitErr = nil
	c := e.dial(t)
	_, _ = e.shell.outW.Write([]byte("bye"))
	_ = e.shell.outW.Close()
	ctx, cancel := readCtx()
	defer cancel()
	if _, d, err := c.Read(ctx); err != nil || string(d) != "bye" {
		t.Fatalf("last output = %q %v", d, err)
	}
	wantClose(t, c, websocket.StatusNormalClosure)
	eventually(t, "session released", func() bool { return sessions(e.tr, e.id) == 0 })
}

func TestTerminalBrokenStreamCloses4002(t *testing.T) {
	e := newTermEnv(t, nil)
	e.shell.waitErr = errors.New("ssh: disconnect")
	c := e.dial(t)
	_ = e.shell.outW.Close()
	wantClose(t, c, 4002)
}

func TestTerminalOutlivesServerDeadlines(t *testing.T) {
	e := newTermEnv(t, func(s *http.Server) { s.ReadTimeout, s.WriteTimeout = 150*time.Millisecond, 150*time.Millisecond })
	c := e.dial(t)
	time.Sleep(500 * time.Millisecond)
	ctx, cancel := readCtx()
	defer cancel()
	if err := c.Write(ctx, websocket.MessageBinary, []byte("late")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "late input", func() bool { return e.shell.input() == "late" })
	go func() { _, _ = e.shell.outW.Write([]byte("late out")) }()
	if _, d, err := c.Read(ctx); err != nil || string(d) != "late out" {
		t.Fatalf("read after deadlines = %q %v", d, err)
	}
}

func closeBody(r *http.Response) {
	if r != nil && r.Body != nil {
		_ = r.Body.Close()
	}
}

func TestTerminalShellWriteOrResizeErrorCloses4002(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(*fakeShell)
		send func(context.Context, *websocket.Conn) error
	}{
		"write": {func(s *fakeShell) { s.writeErr = errors.New("broken pipe") },
			func(ctx context.Context, c *websocket.Conn) error {
				return c.Write(ctx, websocket.MessageBinary, []byte("x"))
			}},
		"resize": {func(s *fakeShell) { s.resizeErr = errors.New("channel closed") },
			func(ctx context.Context, c *websocket.Conn) error {
				return c.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":90,"rows":30}`))
			}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTermEnv(t, nil)
			tc.set(e.shell)
			c := e.dial(t)
			ctx, cancel := readCtx()
			defer cancel()
			_ = tc.send(ctx, c)
			wantClose(t, c, 4002)
			eventually(t, "session released", func() bool { return sessions(e.tr, e.id) == 0 })
		})
	}
}

func TestTerminalReadLimitCloses1009(t *testing.T) {
	e := newTermEnv(t, nil)
	c := e.dial(t)
	ctx, cancel := readCtx()
	defer cancel()
	_ = c.Write(ctx, websocket.MessageBinary, make([]byte, MaxReadFrame+1))
	wantClose(t, c, websocket.StatusMessageTooBig)
	eventually(t, "session released", func() bool { return sessions(e.tr, e.id) == 0 })
}

func TestTerminalDropsAPageThatStopsAnswering(t *testing.T) {
	e := newTermEnv(t, nil, func(c *Config) { c.PingEvery, c.PongWithin = 20*time.Millisecond, 100*time.Millisecond })
	e.shell.blockWrite = true // the shell is stuck too: the drop must still free everything
	c := e.dial(t)
	ctx, cancel := readCtx()
	defer cancel()
	// The client never reads, so it never answers a ping.
	if err := c.Write(ctx, websocket.MessageBinary, []byte("x")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-e.shell.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("a silent page kept the shell open")
	}
	eventually(t, "session released", func() bool { return sessions(e.tr, e.id) == 0 })
}

func TestTerminalKeepsAPageThatAnswers(t *testing.T) {
	e := newTermEnv(t, nil, func(c *Config) { c.PingEvery, c.PongWithin = 20*time.Millisecond, 100*time.Millisecond })
	c := e.dial(t)
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	_, _, err := c.Read(ctx) // reading answers the pings; nothing arrives
	if websocket.CloseStatus(err) != -1 {
		t.Fatalf("closed while answering: %v", err)
	}
}

// getUpgrade is a GET that claims to be an upgrade, so it gets past the cheap header check.
func getUpgrade(url string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	return http.DefaultClient.Do(req)
}

func (e *termEnv) destroy(t *testing.T) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodDelete, e.srv.URL+"/v1/machines/"+e.id.String(), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	closeBody(resp)
	return resp.StatusCode
}

func TestTerminalClosesWhenTheMachineIsDestroyed(t *testing.T) {
	e := newTermEnv(t, nil)
	a, b := e.dial(t), e.dial(t)
	eventually(t, "two sessions", func() bool { return sessions(e.tr, e.id) == 2 })
	if got := e.destroy(t); got != http.StatusNoContent {
		t.Fatalf("destroy = %d", got)
	}
	wantClose(t, a, 4002)
	wantClose(t, b, 4002)
	select {
	case <-e.shell.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("shell left open")
	}
	eventually(t, "slots freed", func() bool { return sessions(e.tr, e.id) == 0 })
}

func TestTerminalSurvivesAFailedDestroy(t *testing.T) {
	e := newTermEnv(t, nil)
	c := e.dial(t)
	eventually(t, "a session", func() bool { return sessions(e.tr, e.id) == 1 })
	e.f.err = errDocker
	if got := e.destroy(t); got != http.StatusBadGateway {
		t.Fatalf("destroy = %d", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageBinary, []byte("x")); err != nil {
		t.Fatalf("a failed destroy closed the terminal: %v", err)
	}
	if sessions(e.tr, e.id) != 1 {
		t.Fatal("a failed destroy dropped the session")
	}
}

func (e *termEnv) disconnect(t *testing.T) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/v1/machines/"+e.id.String()+"/disconnect", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	closeBody(resp)
	return resp.StatusCode
}

func TestDisconnectClosesTerminalsAndKeepsTheMachine(t *testing.T) {
	e := newTermEnv(t, nil)
	s1, s2 := newFakeShell(), newFakeShell()
	e.more = []*fakeShell{s1, s2}
	a := e.dial(t)
	eventually(t, "first session", func() bool { return sessions(e.tr, e.id) == 1 })
	b := e.dial(t)
	eventually(t, "two sessions", func() bool { return sessions(e.tr, e.id) == 2 })
	if got := e.disconnect(t); got != http.StatusNoContent {
		t.Fatalf("disconnect = %d", got)
	}
	// 204 means closed: no session is left by the time it answers.
	if n := sessions(e.tr, e.id); n != 0 {
		t.Fatalf("sessions after 204 = %d", n)
	}
	wantClose(t, a, 4002)
	wantClose(t, b, 4002)
	for i, sh := range []*fakeShell{s1, s2} {
		select {
		case <-sh.closed:
		case <-time.After(5 * time.Second):
			t.Fatalf("shell %d left open", i+1)
		}
	}
	if len(e.f.destroyed) != 0 {
		t.Fatalf("disconnect destroyed %v", e.f.destroyed)
	}
	// The machine's activity entry survives (R29): its first session is still recorded.
	if len(e.tr.Snapshot()) != 1 {
		t.Fatal("disconnect forgot the machine")
	}
	// A new terminal still opens: access is the key's business, not this route's.
	c := e.dial(t)
	eventually(t, "a new session", func() bool { return sessions(e.tr, e.id) == 1 })
	_ = c.CloseNow()
}

func TestDisconnectWithNothingOpenIs204(t *testing.T) {
	e := newTermEnv(t, nil)
	if got := e.disconnect(t); got != http.StatusNoContent {
		t.Fatalf("disconnect = %d", got)
	}
}
