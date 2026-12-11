package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/kibanyadev/dojo/internal/runner/activity"
)

func TestExecProxiesOutputAndExitStatus(t *testing.T) {
	h := newHarness(t, nil)
	c := h.connect(t)
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	s.Stdout, s.Stderr = &stdout, &stderr
	err = s.Run("check.sh")
	var ee *ssh.ExitError
	if !errors.As(err, &ee) || ee.ExitStatus() != 3 {
		t.Fatalf("want exit status 3, got %v", err)
	}
	if stdout.String() != "out:check.sh" || stderr.String() != "err" {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestShellInputIsActivity(t *testing.T) {
	h := newHarness(t, nil)
	c := h.connect(t)
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RequestPty("screen-256color", 40, 120, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	in, _ := s.StdinPipe()
	out, _ := s.StdoutPipe()
	if err := s.Shell(); err != nil {
		t.Fatal(err)
	}
	if e := h.tracker.Snapshot(); len(e) != 1 || e[0].Sessions != 1 {
		t.Fatalf("an open connection is a session: %+v", e)
	}
	before := h.tracker.Snapshot()[0].LastActivityAt
	time.Sleep(5 * time.Millisecond)
	_, _ = io.WriteString(in, "hi")
	_ = in.Close()
	got, _ := io.ReadAll(out)
	if string(got) != "HI" {
		t.Fatalf("got %q", got)
	}
	if !h.tracker.Snapshot()[0].LastActivityAt.After(before) {
		t.Error("input bytes must count as activity")
	}
	_ = c.Close()
	waitFor(t, func() bool { return h.tracker.Snapshot()[0].Sessions == 0 })
}

func TestPtyIsNormalized(t *testing.T) {
	h := newHarness(t, nil)
	tests := []struct {
		name, term string
		cols, rows int
		wt         string
		wc, wr     uint32
	}{
		{"allowed term and size", "tmux", 100, 30, "tmux", 100, 30},
		{"unknown term", "evil-term", 100, 30, "xterm-256color", 100, 30},
		{"too small", "xterm", 1, 1, "xterm", 10, 5},
		{"too big", "xterm", 5000, 5000, "xterm", 500, 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := h.connect(t)
			s, _ := c.NewSession()
			if err := s.RequestPty(tt.term, tt.rows, tt.cols, ssh.TerminalModes{}); err != nil {
				t.Fatal(err)
			}
			h.machine.mu.Lock()
			p := h.machine.pty
			h.machine.mu.Unlock()
			if p.Term != tt.wt || p.Cols != tt.wc || p.Rows != tt.wr {
				t.Fatalf("machine got %+v", p)
			}
		})
	}
}

func TestSftpSubsystemOnly(t *testing.T) {
	h := newHarness(t, nil)
	c := h.connect(t)
	s, _ := c.NewSession()
	if err := s.RequestSubsystem("sftp"); err != nil {
		t.Fatalf("sftp refused: %v", err)
	}
	s2, _ := c.NewSession()
	if err := s2.RequestSubsystem("netconf"); err == nil {
		t.Fatal("another subsystem accepted")
	}
	if h.machine.seen("subsystem") != 1 {
		t.Fatal("a refused subsystem must not reach the machine")
	}
}

func TestRefusals(t *testing.T) {
	h := newHarness(t, nil)
	c := h.connect(t)
	t.Run("direct-tcpip", func(t *testing.T) {
		if _, err := c.Dial("tcp", "127.0.0.1:22"); err == nil {
			t.Fatal("forwarding accepted")
		}
	})
	t.Run("tcpip-forward", func(t *testing.T) {
		if ln, err := c.Listen("tcp", "127.0.0.1:0"); err == nil {
			_ = ln.Close()
			t.Fatal("remote forward accepted")
		}
	})
	t.Run("other channel type", func(t *testing.T) {
		if _, _, err := c.OpenChannel("x11", nil); err == nil {
			t.Fatal("x11 channel accepted")
		}
	})
	t.Run("session requests", func(t *testing.T) {
		for _, typ := range []string{"env", "auth-agent-req@openssh.com", "x11-req", "no-more-sessions@openssh.com", "break"} {
			s := newSession(t, c)
			ok, err := s.SendRequest(typ, true, ssh.Marshal(oneString{"x"}))
			if err != nil || ok {
				t.Errorf("%s: ok=%v err=%v", typ, ok, err)
			}
			_ = s.Close()
		}
		s := newSession(t, c)
		defer s.Close()
		if err := s.Setenv("A", "b"); err == nil {
			t.Error("env accepted")
		}
		if err := agent.RequestAgentForwarding(s); err == nil {
			t.Error("agent forwarding accepted")
		}
		if h.machine.seen("env")+h.machine.seen("x11-req")+h.machine.seen("auth-agent-req@openssh.com") != 0 {
			t.Error("a refused request reached the machine")
		}
	})
	t.Run("second command on one channel", func(t *testing.T) {
		s := newSession(t, c)
		defer s.Close()
		if err := s.Shell(); err != nil {
			t.Fatal(err)
		}
		if ok, _ := s.SendRequest("exec", true, ssh.Marshal(oneString{"x"})); ok {
			t.Fatal("exec after shell accepted")
		}
	})
	t.Run("oversized exec", func(t *testing.T) {
		s := newSession(t, c)
		defer s.Close()
		if ok, _ := s.SendRequest("exec", true, ssh.Marshal(oneString{strings.Repeat("a", maxCommand+1)})); ok {
			t.Fatal("65 KiB command accepted")
		}
	})
	t.Run("unknown signal", func(t *testing.T) {
		s := newSession(t, c)
		defer s.Close()
		if ok, _ := s.SendRequest("signal", true, ssh.Marshal(oneString{"BOGUS"})); ok {
			t.Fatal("bad signal accepted")
		}
	})
	t.Run("channel cap", func(t *testing.T) {
		var open []*ssh.Session
		defer func() {
			for _, s := range open {
				_ = s.Close()
			}
		}()
		var refused bool
		for i := 0; i < maxChannels+2; i++ {
			s, err := c.NewSession()
			if err != nil {
				refused = true
				break
			}
			open = append(open, s)
		}
		if !refused {
			t.Fatal("no channel was refused")
		}
	})
}

func TestAuthRefusals(t *testing.T) {
	other := newSigner(t)
	tests := []struct {
		name  string
		user  string
		set   func(*harness)
		keys  []ssh.Signer
		reads int // ReadFile calls expected
	}{
		{"wrong key", testID, nil, []ssh.Signer{other}, 1},
		{"empty learner.pub", testID, func(h *harness) { h.ctl.content = nil }, nil, 1},
		{"garbage learner.pub", testID, func(h *harness) { h.ctl.content = []byte("not a key") }, nil, 1},
		{"unreadable learner.pub", testID, func(h *harness) { h.ctl.err = errors.New("boom") }, nil, 1},
		{"unknown machine", "6f1d2c7a-9e10-4a53-9b8e-0b0a8f5e3c9b", nil, nil, 0},
		{"not a uuid", "root", nil, nil, 0},
		{"upper-case uuid", strings.ToUpper(testID), nil, nil, 0},
		{"empty user", "", nil, nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, nil)
			if tt.set != nil {
				tt.set(h)
			}
			keys := tt.keys
			if keys == nil {
				keys = []ssh.Signer{h.learner}
			}
			_, err := h.dial(tt.user, keys...)
			if err == nil {
				t.Fatal("connection accepted")
			}
			if !strings.Contains(err.Error(), "unable to authenticate") {
				t.Fatalf("unexpected error: %v", err)
			}
			if h.ctl.readCount() != tt.reads {
				t.Fatalf("ReadFile calls = %d, want %d", h.ctl.readCount(), tt.reads)
			}
			if len(h.tracker.Snapshot()) != 0 {
				t.Fatal("a refused connection must not open a session")
			}
		})
	}
}

func TestKeyIsReadOncePerConnection(t *testing.T) {
	h := newHarness(t, nil)
	c, err := h.dial(testID, newSigner(t), newSigner(t), h.learner)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if h.ctl.readCount() != 1 {
		t.Fatalf("ReadFile calls = %d, want 1 for three offered keys", h.ctl.readCount())
	}
}

func TestOnlyPublicKeyAuth(t *testing.T) {
	h := newHarness(t, nil)
	cfg := &ssh.ClientConfig{User: testID, HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 2 * time.Second, //nolint:gosec // in-process test server
		Auth: []ssh.AuthMethod{ssh.Password("x"), ssh.KeyboardInteractive(func(_, _ string, q []string, _ []bool) ([]string, error) { return make([]string, len(q)), nil })}}
	if _, err := ssh.Dial("tcp", h.addr, cfg); err == nil {
		t.Fatal("password or keyboard-interactive accepted")
	}
	cfg.Auth = nil
	if _, err := ssh.Dial("tcp", h.addr, cfg); err == nil {
		t.Fatal("none auth accepted")
	}
}

func TestMaxKeyOffers(t *testing.T) {
	h := newHarness(t, nil)
	offer := func(wrong int) error {
		var signers []ssh.Signer
		for i := 0; i < wrong; i++ {
			signers = append(signers, newSigner(t))
		}
		c, err := h.dial(testID, append(signers, h.learner)...)
		if err == nil {
			_ = c.Close()
		}
		return err
	}
	if err := offer(maxKeyOffers - 1); err != nil {
		t.Fatalf("the last allowed offer was refused: %v", err)
	}
	if err := offer(maxKeyOffers); err == nil {
		t.Fatal("the offer past maxKeyOffers must be refused, even with the right key")
	}
	if err := offer(10); err == nil {
		t.Fatal("many wrong keys then the right one must be refused")
	}
}

func TestPerMachineLimit(t *testing.T) {
	h := newHarness(t, nil)
	for i := 0; i < defaultPerMachine; i++ {
		h.connect(t)
	}
	c, err := h.dial(testID, h.learner)
	if err == nil {
		// the key check passes: the refusal is the gateway closing the connection right after
		s, serr := c.NewSession()
		if serr == nil {
			serr = s.Run("x")
		}
		_ = c.Close()
		if serr == nil {
			t.Fatal("a fifth connection on one machine was served")
		}
	}
	if got := h.tracker.Snapshot()[0].Sessions; got != defaultPerMachine {
		t.Fatalf("sessions = %d", got)
	}
}

func TestHandshakeTimeout(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.HandshakeTimeout = 100 * time.Millisecond })
	nc, err := net.Dial("tcp", h.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = nc.Close() }()
	_ = nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 1024)
	for {
		if _, err := nc.Read(buf); err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				t.Fatal("the gateway kept a silent connection open")
			}
			return
		}
	}
}

func TestMachineEndClosesLearnerConnection(t *testing.T) {
	h := newHarness(t, nil)
	c := h.connect(t)
	s, _ := c.NewSession()
	if err := s.Shell(); err != nil {
		t.Fatal(err)
	}
	h.machine.dropConnections()
	done := make(chan struct{})
	go func() { _ = c.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the learner's connection stayed open after the machine's ended")
	}
	waitFor(t, func() bool { return h.tracker.Snapshot()[0].Sessions == 0 })
}

type deadConn struct {
	ssh.Conn
	pings  chan struct{}
	closed chan struct{}
}

func (d *deadConn) SendRequest(string, bool, []byte) (bool, []byte, error) {
	d.pings <- struct{}{}
	<-d.closed // never answers
	return false, nil, io.EOF
}
func (d *deadConn) Close() error { close(d.closed); return nil }

func TestKeepAliveClosesAfterThreeMissed(t *testing.T) {
	d := &deadConn{pings: make(chan struct{}, 10), closed: make(chan struct{})}
	done := make(chan struct{})
	defer close(done)
	go keepAlive(done, d, 10*time.Millisecond, 3)
	select {
	case <-d.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("an unanswered connection was never closed")
	}
	if len(d.pings) != 1 {
		t.Fatalf("pings = %d: unanswered pings must not pile up", len(d.pings))
	}
}

func TestNewValidates(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("empty config accepted")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for i := 0; i < 300; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met")
}

func newSession(t *testing.T, c *ssh.Client) *ssh.Session {
	t.Helper()
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestServesTheConfiguredHostKey(t *testing.T) {
	_, hk, _ := ed25519.GenerateKey(rand.Reader)
	h := newHarness(t, func(c *Config) { c.HostKey = hk })
	want, _ := ssh.NewSignerFromKey(hk)
	var got ssh.PublicKey
	cfg := &ssh.ClientConfig{User: testID, Auth: []ssh.AuthMethod{ssh.PublicKeys(h.learner)}, Timeout: 2 * time.Second,
		HostKeyCallback: func(_ string, _ net.Addr, k ssh.PublicKey) error { got = k; return nil }}
	c, err := ssh.Dial("tcp", h.addr, cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if got == nil || !bytes.Equal(got.Marshal(), want.PublicKey().Marshal()) {
		t.Fatal("the gateway presented another host key")
	}
}

type asUser struct {
	ssh.ConnMetadata
	u string
}

func (a asUser) User() string { return a.u }

type perMachineControl struct{ keys map[string][]byte }

func (p perMachineControl) ReadFile(_ context.Context, _, id, _ string) ([]byte, error) {
	return p.keys[id], nil
}
func (perMachineControl) Dial(context.Context, string, string) (*ssh.Client, error) {
	return nil, errors.New("unused")
}

func TestUserSwitchIsRefused(t *testing.T) {
	const victim = "6f1d2c7a-9e10-4a53-9b8e-0b0a8f5e3c9b"
	attacker, owner := newSigner(t), newSigner(t)
	s, err := New(Config{HostKey: newHostKey(t), Machines: fakeMachines{testID: "a:22", victim: "b:22"}, Tracker: activity.New(nil),
		Control: perMachineControl{keys: map[string][]byte{testID: ssh.MarshalAuthorizedKey(attacker.PublicKey()), victim: ssh.MarshalAuthorizedKey(owner.PublicKey())}}})
	if err != nil {
		t.Fatal(err)
	}
	a := &authState{ctx: context.Background(), s: s}
	if _, err := a.check(asUser{u: testID}, attacker.PublicKey()); err != nil {
		t.Fatalf("the attacker's own machine must accept their key: %v", err)
	}
	// the same connection now claims the victim's machine with the key it just proved for its own
	if _, err := a.check(asUser{u: victim}, attacker.PublicKey()); err == nil {
		t.Fatal("a user switch after the lookup was accepted")
	}
	if a.user != testID {
		t.Fatalf("the lookup user changed to %q", a.user)
	}
}

func newHostKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, k, _ := ed25519.GenerateKey(rand.Reader)
	return k
}

func TestNoGoroutineOutlivesAConnection(t *testing.T) {
	h := newHarness(t, nil)
	cycle := func() {
		c := h.connect(t)
		s := newSession(t, c)
		_ = s.Run("x")
		_ = c.Close()
		waitFor(t, func() bool { return h.tracker.Snapshot()[0].Sessions == 0 })
	}
	cycle() // warm up the machine side and the runtime
	time.Sleep(100 * time.Millisecond)
	base := runtime.NumGoroutine()
	for i := 0; i < 10; i++ {
		cycle()
	}
	waitFor(t, func() bool { return runtime.NumGoroutine() <= base+2 })
}

type flakyListener struct {
	net.Listener
	mu   sync.Mutex
	errs []error
	n    int
}

func (f *flakyListener) Accept() (net.Conn, error) {
	f.mu.Lock()
	if f.n < len(f.errs) {
		err := f.errs[f.n]
		f.n++
		f.mu.Unlock()
		return nil, err
	}
	f.mu.Unlock()
	return f.Listener.Accept()
}

func TestAcceptRetriesTransientErrors(t *testing.T) {
	h := newHarness(t, nil)
	s, _ := New(Config{HostKey: newHostKey(t), Machines: fakeMachines{}, Control: h.ctl, Tracker: h.tracker})
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	fl := &flakyListener{Listener: ln, errs: []error{&net.OpError{Op: "accept", Err: syscall.EMFILE}, &net.OpError{Op: "accept", Err: syscall.ECONNABORTED}}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, fl) }()
	nc, err := net.DialTimeout("tcp", ln.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	if b, err := bufio.NewReader(nc).ReadString('\n'); err != nil || !strings.HasPrefix(b, "SSH-2.0") {
		t.Fatalf("the gateway must keep serving after transient accept errors: %q %v", b, err)
	}
	_ = nc.Close()
	select {
	case err := <-done:
		t.Fatalf("Serve returned early: %v", err)
	default:
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Serve = %v on shutdown", err)
	}
}

func TestAcceptFatalErrorEnds(t *testing.T) {
	h := newHarness(t, nil)
	s, _ := New(Config{HostKey: newHostKey(t), Machines: fakeMachines{}, Control: h.ctl, Tracker: h.tracker})
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	boom := errors.New("boom")
	if err := s.Serve(context.Background(), &flakyListener{Listener: ln, errs: []error{boom}}); !errors.Is(err, boom) {
		t.Fatalf("Serve = %v, want the fatal accept error", err)
	}
}

func TestRejectedStartClosesTheChannel(t *testing.T) {
	h := newHarness(t, nil)
	h.machine.rejectStart = true
	c := h.connect(t)
	for _, typ := range []string{"shell", "exec"} {
		s := newSession(t, c)
		out, _ := s.StdoutPipe()
		var payload []byte
		if typ == "exec" {
			payload = ssh.Marshal(oneString{"x"})
		}
		if ok, _ := s.SendRequest(typ, true, payload); ok {
			t.Fatalf("%s accepted though the machine refused", typ)
		}
		done := make(chan struct{})
		go func() { _, _ = io.ReadAll(out); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: the channel stayed open after the machine refused", typ)
		}
		_ = s.Close()
	}
}

var defaultPerMachine = Limits{}.withDefaults().PerMachine

// The machine may answer a start request, write output, send exit-status and close in one burst.
// The learner must still get the reply first, then data, exit-status and the close, every time.
func TestStartReplyPrecedesChannelCloseUnderBurst(t *testing.T) {
	h := newHarness(t, nil)
	c := h.connect(t)
	for i := range 300 {
		s, err := c.NewSession()
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		var stdout, stderr strings.Builder
		s.Stdout, s.Stderr = &stdout, &stderr
		err = s.Run("check.sh")
		var ee *ssh.ExitError
		if !errors.As(err, &ee) || ee.ExitStatus() != 3 {
			t.Fatalf("exec run %d: want exit status 3, got %v", i, err)
		}
		if stdout.String() != "out:check.sh" || stderr.String() != "err" {
			t.Fatalf("exec run %d: stdout=%q stderr=%q", i, stdout.String(), stderr.String())
		}
		_ = s.Close()

		s, err = c.NewSession()
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		in, _ := s.StdinPipe()
		out, _ := s.StdoutPipe()
		if err := s.Shell(); err != nil {
			t.Fatalf("shell run %d: %v", i, err)
		}
		_ = in.Close()
		if got, _ := io.ReadAll(out); len(got) != 0 {
			t.Fatalf("shell run %d: got %q", i, got)
		}
		_ = s.Close()
	}
}

func TestDestroyClosesLearnerConnections(t *testing.T) {
	h := newHarness(t, nil)
	a, b := h.connect(t), h.connect(t)
	for _, c := range []*ssh.Client{a, b} {
		s, err := c.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
			t.Fatal(err)
		}
		if err := s.Shell(); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, func() bool { s := h.tracker.Snapshot(); return len(s) == 1 && s[0].Sessions == 2 })
	h.tracker.End(testID)
	for _, c := range []*ssh.Client{a, b} {
		done := make(chan struct{})
		go func() { _ = c.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("a destroyed machine left a learner connection open")
		}
	}
	waitFor(t, func() bool { return len(h.tracker.Snapshot()) == 0 })
}

func sessionsOf(h *harness) int { return h.tracker.Sessions(testID) }

// The fake machine is built on x/crypto, which always answers a channel close, so it cannot reproduce OpenSSH holding
// the close until a no-pty command exits; the integration test (TestRunnerDisconnectClosesEveryConnection) does.
// These pin what the grace must never break: the session count falls when the connection ends, nothing is left
// running, and a closed hung channel does not drop the connection.
func TestHangingCommandDoesNotHoldTheSessionOpen(t *testing.T) {
	h := newHarness(t, nil)
	c := h.connect(t)
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start("hang"); err != nil {
		t.Fatal(err)
	}
	if sessionsOf(h) != 1 {
		t.Fatalf("sessions = %d", sessionsOf(h))
	}
	_ = c.Close() // the learner goes away; the machine's command never ends
	deadline := time.Now().Add(closeGrace + 2*time.Second)
	for sessionsOf(h) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("a hanging command kept the session open past the grace")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Closing one hung command's channel never drops the connection: another channel on it keeps working, after the grace too.
func TestClosedHungChannelLeavesTheConnectionAndItsOtherChannels(t *testing.T) {
	h := newHarness(t, nil)
	c := h.connect(t)
	hung, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := hung.Start("hang"); err != nil {
		t.Fatal(err)
	}
	other, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	_ = hung.Close()
	time.Sleep(closeGrace + 500*time.Millisecond)
	if sessionsOf(h) != 1 {
		t.Fatalf("sessions = %d, the connection must stay counted while it is open", sessionsOf(h))
	}
	out, err := other.Output("still-here")
	if err != nil || !strings.Contains(string(out), "out:still-here") {
		var ee *ssh.ExitError
		if !errors.As(err, &ee) { // the fake exits with status 3 after its output
			t.Fatalf("the other channel broke: %q %v", out, err)
		}
	}
}

func TestHangingChannelsReleaseTheirGoroutines(t *testing.T) {
	h := newHarness(t, nil)
	base := runtime.NumGoroutine()
	for i := 0; i < 3; i++ {
		c, err := h.dial(testID, h.learner)
		if err != nil {
			t.Fatal(err)
		}
		for j := 0; j < 2; j++ {
			s, err := c.NewSession()
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Start("hang"); err != nil {
				t.Fatal(err)
			}
			_ = s.Close()
		}
		_ = c.Close()
	}
	deadline := time.Now().Add(closeGrace + 5*time.Second)
	for sessionsOf(h) != 0 || runtime.NumGoroutine() > base+6 {
		if time.Now().After(deadline) {
			t.Fatalf("sessions %d, goroutines %d (base %d)", sessionsOf(h), runtime.NumGoroutine(), base)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// newSessionEventually opens a session, retrying while the gateway still holds the channel slots of closed channels.
func newSessionEventually(t *testing.T, c *ssh.Client) *ssh.Session {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		s, err := c.NewSession()
		if err == nil {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("the slot was not freed: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A machine that accepts the channel and never answers the start request must fail fast for the learner past the
// deadline, and its slot frees once the machine side drains, on a connection that stays open.
func TestUnansweredStartFailsFast(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.StartTimeout = 300 * time.Millisecond })
	c := h.connect(t)
	for i := 0; i < maxChannels+1; i++ { // more than the connection's channel slots
		s := newSessionEventually(t, c)
		begin := time.Now()
		if err := s.Start("silent"); err == nil {
			t.Fatalf("attempt %d: the start of a silent machine succeeded", i)
		}
		if d := time.Since(begin); d > 3*time.Second {
			t.Fatalf("attempt %d: the learner waited %v", i, d)
		}
		_ = s.Close()
	}
	s := newSessionEventually(t, c)
	if _, err := s.Output("ok"); err != nil {
		var ee *ssh.ExitError
		if !errors.As(err, &ee) { // the fake exits with status 3 after its output
			t.Fatalf("the connection broke: %v", err)
		}
	}
}

// The learner closing its channel while a start waits ends the wait at once, long before any deadline.
func TestLearnerLeavingDuringStartEndsTheWait(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.StartTimeout = time.Hour })
	c := h.connect(t)
	for i := 0; i < maxChannels+1; i++ {
		s := newSessionEventually(t, c)
		started := make(chan error, 1)
		go func() { started <- s.Start("silent") }()
		select {
		case <-h.machine.got: // the request is in flight
		case <-time.After(3 * time.Second):
			t.Fatalf("attempt %d: the machine never saw the start", i)
		}
		_ = s.Close()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatalf("attempt %d: Start did not return after the learner closed", i)
		}
	}
}

// A machine that never acknowledges the close keeps the abandoned channels' slots held: the learner still fails fast,
// the channel beyond maxChannels is rejected rather than leaked, and nothing outlives the connection.
func TestSilentMachineThatNeverAcksIsBounded(t *testing.T) {
	var cur atomic.Pointer[freezable]
	h := newHarness(t, func(c *Config) { c.StartTimeout = 300 * time.Millisecond })
	h.ctl.wrap = func(nc net.Conn) net.Conn { f := newFreezable(nc); cur.Store(f); return f }
	base := runtime.NumGoroutine()
	for loop := 0; loop < 3; loop++ {
		c, err := h.dial(testID, h.learner)
		if err != nil {
			t.Fatal(err)
		}
		sessions := make([]*ssh.Session, maxChannels)
		for i := range sessions {
			if sessions[i], err = c.NewSession(); err != nil {
				t.Fatal(err)
			}
		}
		cur.Load().frozen.Store(true) // from here the machine's answers, and its acks of a close, never arrive
		errs := make(chan error, maxChannels)
		for _, s := range sessions {
			go func() { errs <- s.Start("silent") }()
		}
		for range sessions {
			select {
			case err := <-errs:
				if err == nil {
					t.Fatal("the start of a silent machine succeeded")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the learner was not failed fast")
			}
		}
		if _, err := c.NewSession(); err == nil {
			t.Fatal("a channel beyond maxChannels was accepted while the abandoned ones are held")
		}
		_ = c.Close()
		deadline := time.Now().Add(closeGrace + 5*time.Second)
		for sessionsOf(h) != 0 || runtime.NumGoroutine() > base+8 {
			if time.Now().After(deadline) {
				t.Fatalf("loop %d: sessions %d, goroutines %d (base %d)", loop, sessionsOf(h), runtime.NumGoroutine(), base)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}
