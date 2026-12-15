// Package gateway is the learner-facing SSH server of the runner (technical design 3.12, R25 to R29, R42).
// It authenticates a learner by the key on the machine, then proxies session channels to the machine as root.
package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/kibanyadev/dojo/internal/sshkey"
)

const (
	learnerKeyPath   = "/usr/local/lib/dojo/learner.pub"
	maxChannels      = 4
	maxCommand       = 64 << 10
	lookupTimeout    = 10 * time.Second
	keepAliveEvery   = 30 * time.Second
	keepAliveMissing = 3
)

// ErrNotFound is what Machines.Addr returns for a machine that is unknown or has ended.
var ErrNotFound = errors.New("gateway: machine not found")

// Machines finds a lab by its runner id.
type Machines interface {
	// Addr returns the host:port of the machine's control SSH, or ErrNotFound.
	Addr(ctx context.Context, id string) (string, error)
}

// Control reads the learner key and opens the onward connection; *control.Client implements it.
type Control interface {
	ReadFile(ctx context.Context, addr, machineID, path string) ([]byte, error)
	Dial(ctx context.Context, addr, machineID string) (*ssh.Client, error)
}

// Tracker is the shared activity tracker (R29, R42); *activity.Tracker implements it.
type Tracker interface {
	TryOpen(id string, limit int) bool
	Close(id string)
	Input(id string, n int)
	// Attach registers the connection's cancel, called when the machine is destroyed; detach removes it.
	Attach(id string, cancel func()) (detach func())
}

// Config wires a Server. Zero timeouts and limits take the contract's values.
type Config struct {
	HostKey          ed25519.PrivateKey
	Machines         Machines
	Control          Control
	Tracker          Tracker
	Log              *slog.Logger
	HandshakeTimeout time.Duration // default 10 s
	KeepAlive        time.Duration // default 30 s
	StartTimeout     time.Duration // reply wait for a forwarded request; default 15 s
	Limits           Limits        // R42; zero fields take the contract values
	Now              func() time.Time
}

// Server is the gateway. Serve it on a listener bound to the runner's gateway-network address (R25).
type Server struct {
	cfg    Config
	ssh    *ssh.ServerConfig
	unauth slots
	auth   slots
	rate   *ipRate
	perIP  *ipConns
}

// New builds a Server.
func New(cfg Config) (*Server, error) {
	if len(cfg.HostKey) != ed25519.PrivateKeySize || cfg.Machines == nil || cfg.Control == nil || cfg.Tracker == nil {
		return nil, errors.New("gateway: host key, machines, control and tracker are required")
	}
	signer, err := ssh.NewSignerFromKey(cfg.HostKey)
	if err != nil {
		return nil, err
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.HandshakeTimeout <= 0 {
		cfg.HandshakeTimeout = 10 * time.Second
	}
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = 15 * time.Second
	}
	if cfg.KeepAlive <= 0 {
		cfg.KeepAlive = keepAliveEvery
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	cfg.Limits = cfg.Limits.withDefaults()
	sc := &ssh.ServerConfig{MaxAuthTries: 3} // no password or keyboard-interactive callback: public key only
	sc.AddHostKey(signer)
	return &Server{cfg: cfg, ssh: sc, unauth: newSlots(cfg.Limits.Unauthenticated), auth: newSlots(cfg.Limits.Authenticated),
		rate: newIPRate(cfg.Limits.PerIPPerMinute, cfg.Now), perIP: newIPConns(cfg.Limits.PerIPUnauthenticated)}, nil
}

// Serve accepts until ctx ends or the listener fails, then closes every connection and waits for them.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait() // runs after cancel, which closes every connection
	defer cancel()
	go func() { <-ctx.Done(); _ = ln.Close() }()
	backoff := time.Duration(0)
	for {
		nc, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if !transient(err) {
				return err
			}
			backoff = min(max(backoff*2, 5*time.Millisecond), time.Second)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
			}
			continue
		}
		backoff = 0
		wg.Add(1)
		go func() { defer wg.Done(); s.handle(ctx, nc) }()
	}
}

// transient reports an accept error that clears by itself: a descriptor or buffer shortage, an aborted
// connection or a timeout.
func transient(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	for _, e := range []error{syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.ECONNABORTED} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

func (s *Server) handle(ctx context.Context, nc net.Conn) {
	defer func() { _ = nc.Close() }()
	start := time.Now()
	ip, _, _ := net.SplitHostPort(nc.RemoteAddr().String())
	cid := connID()
	log := s.cfg.Log.With("conn", cid, "client_ip", ip)
	if !s.rate.allow(ip) { // refused by closing, before any banner or lookup
		log.Info("gateway connection", "outcome", "rate_limited")
		return
	}
	if !s.perIP.acquire(ip) {
		log.Info("gateway connection", "outcome", "too_many_unauthenticated_from_ip")
		return
	}
	if !s.unauth.tryAcquire() {
		s.perIP.release(ip)
		log.Info("gateway connection", "outcome", "too_many_unauthenticated")
		return
	}
	var once sync.Once
	release := func() { once.Do(func() { s.unauth.release(); s.perIP.release(ip) }) }
	defer release()

	a := &authState{ctx: ctx, s: s}
	cfg := *s.ssh
	cfg.PublicKeyCallback = a.check
	_ = nc.SetDeadline(time.Now().Add(s.cfg.HandshakeTimeout))
	sc, chans, reqs, err := ssh.NewServerConn(nc, &cfg)
	if err != nil {
		log.Info("gateway connection", "outcome", "refused", "runner_id", a.id, "duration_ms", time.Since(start).Milliseconds())
		return
	}
	release()
	_ = nc.SetDeadline(time.Time{})
	id := sc.User()
	if id != a.user { // the user may change between attempts; only the one that was looked up is served
		_ = sc.Close()
		log.Info("gateway connection", "outcome", "refused", "duration_ms", time.Since(start).Milliseconds())
		return
	}
	log = log.With("runner_id", id)
	outcome := s.session(ctx, sc, chans, reqs, a.addr, id, log)
	log.Info("gateway connection", "outcome", outcome, "duration_ms", time.Since(start).Milliseconds())
}

// session serves one authenticated connection and returns its outcome for the log.
func (s *Server) session(ctx context.Context, sc *ssh.ServerConn, chans <-chan ssh.NewChannel, reqs <-chan *ssh.Request, addr, id string, log *slog.Logger) string {
	sctx, stop := context.WithCancel(ctx) // ends with this connection, so nothing outlives it
	defer stop()
	defer func() { _ = sc.Close() }()
	if !s.auth.tryAcquire() {
		return "too_many_connections"
	}
	defer s.auth.release()
	if !s.cfg.Tracker.TryOpen(id, s.cfg.Limits.PerMachine) {
		return "machine_full"
	}
	defer s.cfg.Tracker.Close(id)
	defer s.cfg.Tracker.Attach(id, stop)()
	dctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	onward, err := s.cfg.Control.Dial(dctx, addr, id)
	cancel()
	if err != nil {
		return "machine_unreachable"
	}
	defer func() { _ = onward.Close() }()

	done := make(chan struct{})
	defer close(done)
	go ssh.DiscardRequests(reqs) // every global request, tcpip-forward included, is refused
	go keepAlive(done, sc, s.cfg.KeepAlive, keepAliveMissing)
	go func() { _ = onward.Wait(); _ = sc.Close() }() // a destroyed machine ends the learner's connection
	go func() { <-sctx.Done(); _ = sc.Close() }()

	var wg sync.WaitGroup
	defer wg.Wait()
	var open atomic.Int32
	for nch := range chans {
		switch {
		case nch.ChannelType() != "session":
			_ = nch.Reject(ssh.UnknownChannelType, "not allowed")
		case open.Load() >= maxChannels:
			_ = nch.Reject(ssh.ResourceShortage, "too many channels")
		default:
			open.Add(1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.cfg.Tracker.Input(id, 1)
				proxyChannel(nch, onward, s.cfg.Tracker, id, s.cfg.StartTimeout, func() { open.Add(-1) })
			}()
		}
	}
	return "closed"
}

// authState holds one connection's lookup: the machine is asked once, whatever number of keys are offered.
type authState struct {
	ctx    context.Context
	s      *Server
	id     string
	user   string // the user the lookup was made for; any other is refused
	addr   string
	loaded bool
	offers int // key lookups on this connection; the bound is ours, whatever the library counts
	want   ssh.PublicKey
}

// maxKeyOffers is how many key lookups one connection may make before every further key is refused.
const maxKeyOffers = 3

var errDenied = errors.New("denied") // the only answer to every refusal (R26)

func (a *authState) check(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
	if !a.loaded {
		a.loaded = true
		a.user = c.User()
		a.load(a.user)
	}
	a.offers++
	if a.offers > maxKeyOffers || c.User() != a.user || a.want == nil || key.Type() != a.want.Type() || subtle.ConstantTimeCompare(key.Marshal(), a.want.Marshal()) != 1 {
		return nil, errDenied
	}
	return nil, nil
}

func (a *authState) load(user string) {
	if u, err := uuid.Parse(user); err != nil || u.String() != user {
		return
	}
	a.id = user
	ctx, cancel := context.WithTimeout(a.ctx, lookupTimeout)
	defer cancel()
	addr, err := a.s.cfg.Machines.Addr(ctx, user)
	if err != nil {
		return
	}
	raw, err := a.s.cfg.Control.ReadFile(ctx, addr, user, learnerKeyPath)
	if err != nil {
		return
	}
	line, err := sshkey.Parse(string(raw))
	if err != nil {
		return
	}
	if pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line)); err == nil {
		a.addr, a.want = addr, pub
	}
}

// keepAlive pings the learner every interval and closes the connection after max pings with no answer.
func keepAlive(done <-chan struct{}, c ssh.Conn, every time.Duration, max int) {
	t := time.NewTicker(every)
	defer t.Stop()
	var pending chan struct{}
	missed := 0
	for {
		select {
		case <-done:
			return
		case <-t.C:
		}
		if pending != nil {
			select {
			case <-pending:
				missed = 0
			default:
				if missed++; missed >= max {
					_ = c.Close()
					return
				}
				continue
			}
		}
		p := make(chan struct{})
		pending = p
		go func() { _, _, _ = c.SendRequest("keepalive@openssh.com", true, nil); close(p) }()
	}
}

func connID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
