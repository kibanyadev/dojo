package control

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"
)

// TailSize is how much output an Exec returns: the last 16 KiB of stdout and stderr together.
const TailSize = 16 << 10

// DefaultDialTimeout bounds the TCP connect and the SSH handshake.
const DefaultDialTimeout = 5 * time.Second

// ErrTimeout is returned when the script outlives its timeout; the session is closed.
var ErrTimeout = errors.New("control: script timed out")

// Client runs scripts with the runner's control key and checks each machine against its derived host key.
type Client struct {
	key         ssh.Signer
	seed        []byte
	DialTimeout time.Duration
	KeepAlive   time.Duration // Shell and Dial probe the machine this often; zero means 15 s
}

// NewClient returns a Client for the runner's control key and host-key seed.
func NewClient(controlKey ssh.Signer, hostSeed []byte) (*Client, error) {
	if controlKey == nil {
		return nil, errors.New("control: nil control key")
	}
	if len(hostSeed) != SeedSize {
		return nil, fmt.Errorf("control: host seed is %d bytes, want %d", len(hostSeed), SeedSize)
	}
	return &Client{key: controlKey, seed: append([]byte(nil), hostSeed...), DialTimeout: DefaultDialTimeout}, nil
}

// Result is a finished script. Output is the tail, cut on a UTF-8 boundary, NUL bytes shown as U+FFFD.
type Result struct {
	ExitCode int
	Output   []byte
	Duration time.Duration
}

// Exec dials addr (host:port) as root, pins the host key derived for machineID, pipes script to `bash -s` and
// waits at most timeout. A non-zero exit is a Result, not an error.
func (c *Client) Exec(ctx context.Context, addr, machineID string, script []byte, timeout time.Duration) (Result, error) {
	return c.tailRun(ctx, addr, machineID, "bash -s", script, timeout)
}

// tailRun runs command with stdout and stderr together in one TailSize tail.
func (c *Client) tailRun(ctx context.Context, addr, machineID, command string, stdin []byte, timeout time.Duration) (Result, error) {
	tail := &tailBuffer{max: TailSize}
	code, d, err := c.run(ctx, addr, machineID, command, stdin, timeout, tail, tail)
	if err != nil {
		return Result{}, err
	}
	return Result{ExitCode: code, Output: tail.bytes(), Duration: d}, nil
}

// run pipes stdin to command and returns its exit code once stdout and stderr are written.
func (c *Client) run(ctx context.Context, addr, machineID, command string, stdin []byte, timeout time.Duration,
	stdout, stderr io.Writer) (int, time.Duration, error) {
	hk, err := DeriveHostKey(c.seed, machineID)
	if err != nil {
		return 0, 0, err
	}
	pub, err := ssh.NewPublicKey(hk.Public().(ed25519.PublicKey))
	if err != nil {
		return 0, 0, err
	}
	if timeout <= 0 {
		return 0, 0, errors.New("control: timeout must be positive")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()

	d := net.Dialer{Timeout: c.DialTimeout}
	nc, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return 0, 0, wrapCtx(ctx, fmt.Errorf("control: dial: %w", err))
	}
	// From here to the end of the call, the end of ctx closes the socket: that unblocks the handshake, the
	// channel open, the exec request, the stdin write and the wait, whatever the server stops answering.
	stop := context.AfterFunc(ctx, func() { _ = nc.Close() })
	defer func() { stop(); _ = nc.Close() }()
	conn, err := c.handshake(ctx, nc, addr, pub)
	if err != nil {
		return 0, 0, err
	}
	sess, err := conn.NewSession()
	if err != nil {
		return 0, 0, wrapCtx(ctx, fmt.Errorf("control: session: %w", err))
	}
	sess.Stdout, sess.Stderr = stdout, stderr
	sess.Stdin = bytes.NewReader(stdin)

	done := make(chan error, 1)
	go func() { done <- sess.Run(command) }()
	err = <-done
	took := time.Since(start)
	if ctx.Err() != nil {
		return 0, 0, wrapCtx(ctx, ctx.Err())
	}
	var exit *ssh.ExitError
	switch {
	case err == nil:
		return 0, took, nil
	case errors.As(err, &exit):
		return exit.ExitStatus(), took, nil
	default:
		return 0, 0, wrapCtx(ctx, fmt.Errorf("control: run: %w", err))
	}
}

func (c *Client) handshake(ctx context.Context, nc net.Conn, addr string, want ssh.PublicKey) (*ssh.Client, error) {
	cfg := &ssh.ClientConfig{
		User:              "root",
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(c.key)},
		HostKeyAlgorithms: []string{ssh.KeyAlgoED25519},
		HostKeyCallback: func(_ string, _ net.Addr, got ssh.PublicKey) error {
			if got.Type() != want.Type() || subtle.ConstantTimeCompare(got.Marshal(), want.Marshal()) != 1 {
				return errors.New("control: host key does not match the derived key")
			}
			return nil
		},
	}
	// The deadline bounds the handshake; it is cleared once the connection is up.
	dl := time.Now().Add(c.DialTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(dl) {
		dl = d
	}
	_ = nc.SetDeadline(dl)
	sc, chans, reqs, err := ssh.NewClientConn(nc, addr, cfg)
	if err != nil {
		var ne net.Error
		if dl, ok := ctx.Deadline(); ok && errors.As(err, &ne) && ne.Timeout() && !time.Now().Before(dl) {
			return nil, ErrTimeout // the socket deadline is the context's and fired a moment before ctx.Err()
		}
		return nil, wrapCtx(ctx, fmt.Errorf("control: handshake: %w", err))
	}
	_ = nc.SetDeadline(time.Time{})
	return ssh.NewClient(sc, chans, reqs), nil
}

func wrapCtx(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ErrTimeout
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// tailBuffer keeps the last max bytes written, safe for the two writers of one session.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, b := range p {
		if b == 0 {
			t.buf = append(t.buf, "�"...)
		} else {
			t.buf = append(t.buf, b)
		}
	}
	if over := len(t.buf) - 2*t.max; over > 0 { // trim in batches, not per write
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) bytes() []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	b := t.buf
	if len(b) > t.max {
		b = b[len(b)-t.max:]
		for len(b) > 0 && !utf8.RuneStart(b[0]) {
			b = b[1:]
		}
	}
	return append([]byte(nil), b...)
}

func pemEncode(b *pem.Block) []byte { return pem.EncodeToMemory(b) }

// Dial opens a control SSH connection to the machine as root, pinned to its derived host key, and returns it
// for the caller to use and close. ctx bounds only the dial and the handshake.
func (c *Client) Dial(ctx context.Context, addr, machineID string) (*ssh.Client, error) {
	hk, err := DeriveHostKey(c.seed, machineID)
	if err != nil {
		return nil, err
	}
	pub, err := ssh.NewPublicKey(hk.Public().(ed25519.PublicKey))
	if err != nil {
		return nil, err
	}
	d := net.Dialer{Timeout: c.DialTimeout}
	nc, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, wrapCtx(ctx, fmt.Errorf("control: dial: %w", err))
	}
	cl, err := c.handshake(ctx, nc, addr, pub)
	if err != nil {
		_ = nc.Close()
		return nil, err
	}
	c.keepAlive(cl)
	return cl, nil
}

// DefaultKeepAlive and KeepAliveMisses: a silent machine is dropped after about a minute (3.12, R24).
const (
	DefaultKeepAlive = 15 * time.Second
	KeepAliveMisses  = 3
)

// keepAlive probes the machine with keepalive@openssh.com until cl closes, and closes cl after
// KeepAliveMisses probes in a row with no answer, so a machine that died silently ends its streams.
func (c *Client) keepAlive(cl *ssh.Client) {
	every := c.KeepAlive
	if every <= 0 {
		every = DefaultKeepAlive
	}
	done := make(chan struct{})
	go func() { _ = cl.Wait(); close(done) }()
	go func() {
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
					if missed++; missed >= KeepAliveMisses {
						_ = cl.Close()
						return
					}
					continue
				}
			}
			p := make(chan struct{})
			pending = p
			go func() { _, _, _ = cl.SendRequest("keepalive@openssh.com", true, nil); close(p) }()
		}
	}()
}
