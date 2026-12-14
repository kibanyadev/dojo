package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/kibanyadev/dojo/internal/flags"
	"github.com/kibanyadev/dojo/internal/runnerapi"
)

// Runner is the API's view of the machine runner (design 3.11, the 1.2 adapter rule): one method per
// route of the runner API, errors typed as runnerapi.Err*. The machine worker and the labs routes
// depend on this interface, never on the HTTP client.
type Runner interface {
	Health(ctx context.Context) (runnerapi.Health, error)
	List(ctx context.Context) ([]runnerapi.Machine, error)
	Create(ctx context.Context, id, kind string) (runnerapi.Instance, error)
	Assign(ctx context.Context, id string, o runnerapi.Owner) error
	Setup(ctx context.Context, id string, script []byte) (runnerapi.ExecResult, error)
	SetKeys(ctx context.Context, id string, keys []string) error
	Destroy(ctx context.Context, id string) error
	Detach(ctx context.Context, id string) (runnerapi.Disk, error)
	Disconnect(ctx context.Context, id string) error
	CheckDisk(ctx context.Context, id string, spec []byte) ([]byte, error)
	DeleteDisk(ctx context.Context, id string) error
	ListDisks(ctx context.Context) ([]runnerapi.Disk, error)
	Sessions(ctx context.Context) ([]runnerapi.Session, error)
	Terminal(ctx context.Context, id string, cols, rows int) (*websocket.Conn, error)
}

var _ Runner = (*runnerapi.Client)(nil)

// ParseRunner builds the runner adapter from DOJO_RUNNER_URL, DOJO_RUNNER_CA, DOJO_RUNNER_CERT and
// DOJO_RUNNER_KEY. An http:// URL is refused; pre and pro require a runner; locally an unset URL
// returns nil, which leaves the hosted routes out and hosted_open false.
func ParseRunner(get func(string) string) (Runner, error) {
	url := strings.TrimSpace(get("DOJO_RUNNER_URL"))
	if url == "" {
		if env := get("DOJO_ENV"); env == "pre" || env == "pro" {
			return nil, fmt.Errorf("DOJO_RUNNER_URL is required in %s", env)
		}
		return nil, nil
	}
	if !strings.HasPrefix(url, "https://") {
		return nil, fmt.Errorf("DOJO_RUNNER_URL must be an https:// URL, got %q", url)
	}
	ca, cert, key := get("DOJO_RUNNER_CA"), get("DOJO_RUNNER_CERT"), get("DOJO_RUNNER_KEY")
	if ca == "" || cert == "" || key == "" {
		return nil, errors.New("DOJO_RUNNER_CA, DOJO_RUNNER_CERT and DOJO_RUNNER_KEY are required with DOJO_RUNNER_URL")
	}
	cfg, exp, err := runnerapi.ClientConfig(ca, cert, key)
	if err != nil {
		return nil, fmt.Errorf("runner TLS: %w", err)
	}
	c, err := runnerapi.NewClient(url, cfg)
	if err != nil {
		return nil, fmt.Errorf("DOJO_RUNNER_URL: %w", err)
	}
	slog.Info("runner configured", "url", url, "cert_expires_at", exp.UTC().Format(time.RFC3339))
	return c, nil
}

// NewHostedOpen reads system_flags.hosted_labs_open through a cache of ttl. Anything but a stored true
// reads as closed: a missing row, a malformed value or a database error stops starts and never opens them.
func NewHostedOpen(r SystemFlagReader, ttl time.Duration) func(context.Context) bool {
	c := &flagCache{ttl: ttl}
	load := func(ctx context.Context) (bool, error) {
		raw, err := r.GetSystemFlag(ctx, "hosted_labs_open")
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		v, ok := flags.Decode("hosted_labs_open", raw)
		if !ok {
			slog.Warn("hosted_labs_open is malformed: reading it as closed")
			return false, nil
		}
		return v.Bool, nil
	}
	return func(ctx context.Context) bool {
		open, err := c.enabled(ctx, load)
		if err != nil {
			slog.Warn("reading hosted_labs_open failed: reading it as closed", "error", err)
			return false
		}
		return open
	}
}

// Gateway is what the lab object announces of the SSH gateway (R43): the address learners dial and the
// runner's host key, read from its health on first use and again after a failure (R28).
type Gateway struct {
	Host   string
	Port   int
	Runner interface {
		Health(ctx context.Context) (runnerapi.Health, error)
	}
	mu     sync.Mutex
	key    string
	cached atomic.Pointer[string]

	refreshing atomic.Bool
	retryAt    atomic.Int64 // unix nanoseconds before which a failed refresh is not tried again
}

// refreshBackoff is how long a failed background refresh waits, so a down runner is not hammered.
const refreshBackoff = 15 * time.Second

// ParseGateway reads DOJO_GATEWAY_ADDR (host:port): required in pre and pro, localhost:2222 locally.
func ParseGateway(get func(string) string, r Runner) (*Gateway, error) {
	addr := strings.TrimSpace(get("DOJO_GATEWAY_ADDR"))
	if addr == "" {
		if env := get("DOJO_ENV"); env == "pre" || env == "pro" {
			return nil, fmt.Errorf("DOJO_GATEWAY_ADDR is required in %s", env)
		}
		addr = "localhost:2222"
	}
	host, ps, err := net.SplitHostPort(addr)
	port, perr := strconv.Atoi(ps)
	if err != nil || host == "" || perr != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("DOJO_GATEWAY_ADDR must be host:port, got %q", addr)
	}
	return &Gateway{Host: host, Port: port, Runner: r}, nil
}

// HostKey returns the cached gateway host key, asking the runner while none is cached. A failure or an
// empty key returns "" and is retried on the next call.
func (g *Gateway) HostKey(ctx context.Context) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.key != "" {
		return g.key
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	h, err := g.Runner.Health(cctx)
	if err != nil {
		slog.Warn("gateway host key unavailable", "error", err)
		return ""
	}
	g.key = h.GatewayHostKey
	if g.key != "" {
		k := g.key
		g.cached.Store(&k)
	}
	return g.key
}

// CachedHostKey returns the host key a lab or attempt answer already fetched, or "" while none is cached.
// It never waits on the runner or on HostKey's lock, so a route that only wants the key when it is free stays fast.
func (g *Gateway) CachedHostKey() string {
	if k := g.cached.Load(); k != nil {
		return *k
	}
	return ""
}

// CachedOrRefresh returns the cached host key. With none cached it starts one background refresh and returns
// "" at once; the next call finds the key. Concurrent calls start at most one refresh (it is bounded by
// HostKey's own timeout), and after a failure none starts for refreshBackoff.
func (g *Gateway) CachedOrRefresh() string {
	if k := g.CachedHostKey(); k != "" {
		return k
	}
	if time.Now().UnixNano() < g.retryAt.Load() || !g.refreshing.CompareAndSwap(false, true) {
		return ""
	}
	go func() {
		defer g.refreshing.Store(false)
		if g.HostKey(context.Background()) == "" {
			g.retryAt.Store(time.Now().Add(refreshBackoff).UnixNano())
		}
	}()
	return ""
}
