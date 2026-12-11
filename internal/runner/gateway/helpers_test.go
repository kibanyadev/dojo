package gateway

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/kibanyadev/dojo/internal/runner/activity"
)

const testID = "0b0a8f5e-3c9b-4a53-9b8e-5f1d2c7a9e10"

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// fakeMachine is an in-process sshd that records what reaches it.
type fakeMachine struct {
	addr        string
	mu          sync.Mutex
	reqs        []string
	pty         ptyReq
	conn        []ssh.Conn
	rejectStart bool          // refuse shell and exec
	got         chan struct{} // one send per silent start received
}

func (m *fakeMachine) seen(typ string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.reqs {
		if r == typ {
			n++
		}
	}
	return n
}

func (m *fakeMachine) dropConnections() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.conn {
		_ = c.Close()
	}
}

func startMachine(t *testing.T) *fakeMachine {
	t.Helper()
	m := &fakeMachine{got: make(chan struct{}, 64)}
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(newSigner(t))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	m.addr = ln.Addr().String()
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				c, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					return
				}
				m.mu.Lock()
				m.conn = append(m.conn, c)
				m.mu.Unlock()
				go ssh.DiscardRequests(reqs)
				for nch := range chans {
					ch, creqs, err := nch.Accept()
					if err != nil {
						return
					}
					go m.serve(ch, creqs)
				}
			}()
		}
	}()
	return m
}

func (m *fakeMachine) serve(ch ssh.Channel, reqs <-chan *ssh.Request) {
	for r := range reqs {
		m.mu.Lock()
		m.reqs = append(m.reqs, r.Type)
		m.mu.Unlock()
		switch r.Type {
		case "pty-req":
			m.mu.Lock()
			_ = ssh.Unmarshal(r.Payload, &m.pty)
			m.mu.Unlock()
			_ = r.Reply(true, nil)
		case "window-change", "signal":
		case "exec", "shell":
			if m.rejectStart {
				_ = r.Reply(false, nil)
				continue
			}
			if r.Type == "shell" {
				m.shell(ch, r)
				continue
			}
			var s oneString
			_ = ssh.Unmarshal(r.Payload, &s)
			if s.S == "silent" { // a wedged sshd: the channel is accepted and the start is never answered
				select {
				case m.got <- struct{}{}:
				default:
				}
				continue
			}
			_ = r.Reply(true, nil)
			if s.S == "hang" { // like sshd with a command and no pty: the channel stays open after the learner's close
				continue
			}
			_, _ = io.WriteString(ch, "out:"+s.S)
			_, _ = io.WriteString(ch.Stderr(), "err")
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ C uint32 }{3}))
			_ = ch.Close()
		case "subsystem":
			_ = r.Reply(true, nil)
		default:
			_ = r.Reply(false, nil)
		}
	}
}

type fakeControl struct {
	mu      sync.Mutex
	content []byte
	err     error
	reads   int
	machine *fakeMachine
	wrap    func(net.Conn) net.Conn // wraps the onward connection when set
}

func (c *fakeControl) ReadFile(_ context.Context, _, _, path string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads++
	if path != learnerKeyPath {
		return nil, errors.New("unexpected path")
	}
	return c.content, c.err
}

func (c *fakeControl) Dial(_ context.Context, _, _ string) (*ssh.Client, error) {
	cfg := &ssh.ClientConfig{User: "root", HostKeyCallback: ssh.InsecureIgnoreHostKey()} //nolint:gosec // in-process test machine
	if c.wrap == nil {
		return ssh.Dial("tcp", c.machine.addr, cfg)
	}
	nc, err := net.Dial("tcp", c.machine.addr)
	if err != nil {
		return nil, err
	}
	sc, chans, reqs, err := ssh.NewClientConn(c.wrap(nc), c.machine.addr, cfg)
	if err != nil {
		_ = nc.Close()
		return nil, err
	}
	return ssh.NewClient(sc, chans, reqs), nil
}

// freezable is an onward connection that can stop delivering what the machine sends, as a machine that never answers
// does: the gateway sees no reply and no acknowledgment of a channel close. x/crypto's fake always acks, so this is
// the only way to reproduce one.
type freezable struct {
	net.Conn
	frozen atomic.Bool
	closed chan struct{}
	once   sync.Once
}

func newFreezable(c net.Conn) *freezable { return &freezable{Conn: c, closed: make(chan struct{})} }

func (f *freezable) Read(p []byte) (int, error) {
	n, err := f.Conn.Read(p)
	for f.frozen.Load() {
		select {
		case <-f.closed:
			return 0, io.EOF
		case <-time.After(5 * time.Millisecond):
		}
	}
	return n, err
}

func (f *freezable) Close() error {
	f.once.Do(func() { close(f.closed) })
	return f.Conn.Close()
}

func (c *fakeControl) readCount() int { c.mu.Lock(); defer c.mu.Unlock(); return c.reads }

type fakeMachines map[string]string

func (f fakeMachines) Addr(_ context.Context, id string) (string, error) {
	if a, ok := f[id]; ok {
		return a, nil
	}
	return "", ErrNotFound
}

type harness struct {
	addr    string
	machine *fakeMachine
	ctl     *fakeControl
	tracker *activity.Tracker
	learner ssh.Signer
}

// newHarness starts a gateway whose machine holds learner.pub for the returned learner key.
func newHarness(t *testing.T, mut func(*Config)) *harness {
	t.Helper()
	h := &harness{machine: startMachine(t), tracker: activity.New(nil), learner: newSigner(t)}
	h.ctl = &fakeControl{machine: h.machine, content: ssh.MarshalAuthorizedKey(h.learner.PublicKey())}
	_, hk, _ := ed25519.GenerateKey(rand.Reader)
	cfg := Config{HostKey: hk, Machines: fakeMachines{testID: h.machine.addr, strings.ToUpper(testID): h.machine.addr, "root": h.machine.addr}, Control: h.ctl, Tracker: h.tracker,
		HandshakeTimeout: 2 * time.Second, KeepAlive: time.Hour}
	if mut != nil {
		mut(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = s.Serve(ctx, ln); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	h.addr = ln.Addr().String()
	return h
}

func (h *harness) dial(user string, signers ...ssh.Signer) (*ssh.Client, error) {
	return ssh.Dial("tcp", h.addr, &ssh.ClientConfig{User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(signers...)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 3 * time.Second}) //nolint:gosec // in-process test server
}

func (h *harness) connect(t *testing.T) *ssh.Client {
	t.Helper()
	c, err := h.dial(testID, h.learner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// shell echoes its input in upper case until EOF.
func (m *fakeMachine) shell(ch ssh.Channel, r *ssh.Request) {
	_ = r.Reply(true, nil)
	go func() {
		b, _ := io.ReadAll(ch)
		_, _ = ch.Write(bytes.ToUpper(b))
		_ = ch.Close()
	}()
}
