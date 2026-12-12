package control

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"net"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// CheckCommand is the one command a checker runs for the control key (R73).
const CheckCommand = "/usr/local/bin/dojo-check"

// CheckerKeyLine is the checker's control.pub line: the runner's key restricted to dojo-check (R73).
func CheckerKeyLine(pub ssh.PublicKey) []byte {
	return []byte(`restrict,command="` + CheckCommand + `" ` + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))) + "\n")
}

// MaxAnswer is the largest answer dojo-check prints (3.14, checks.MaxAnswerBytes); StderrTail is how much of
// its stderr a Check keeps.
const (
	MaxAnswer  = 16 << 10
	StderrTail = 1 << 10
)

// CheckResult is one dojo-check run. Answer is its stdout from the first byte, at most MaxAnswer of it, with Over
// set when it printed more; Stderr is the last StderrTail bytes of its stderr, never part of the answer.
type CheckResult struct {
	ExitCode int
	Answer   []byte
	Over     bool
	Stderr   []byte
	Duration time.Duration
}

// Check sends req on stdin to dojo-check on a checker pinned to the host key derived for checkerID.
func (c *Client) Check(ctx context.Context, addr, checkerID string, req []byte, timeout time.Duration) (CheckResult, error) {
	out, errw := &headBuffer{max: MaxAnswer}, &tailBuffer{max: StderrTail}
	code, d, err := c.run(ctx, addr, checkerID, CheckCommand, req, timeout, out, errw)
	if err != nil {
		return CheckResult{}, err
	}
	return CheckResult{ExitCode: code, Answer: out.buf, Over: out.over, Stderr: errw.bytes(), Duration: d}, nil
}

// headBuffer keeps the first max bytes written and records whether more came; one writer only.
type headBuffer struct {
	max  int
	buf  []byte
	over bool
}

func (h *headBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if room := h.max - len(h.buf); n > room {
		h.over, p = true, p[:room]
	}
	h.buf = append(h.buf, p...)
	return n, nil
}

// Ping completes an SSH handshake and login with the pinned host key and runs nothing.
func (c *Client) Ping(ctx context.Context, addr, id string) error {
	hk, err := DeriveHostKey(c.seed, id)
	if err != nil {
		return err
	}
	pub, err := ssh.NewPublicKey(hk.Public().(ed25519.PublicKey))
	if err != nil {
		return err
	}
	d := net.Dialer{Timeout: c.DialTimeout}
	nc, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return wrapCtx(ctx, fmt.Errorf("control: dial: %w", err))
	}
	defer func() { _ = nc.Close() }()
	cl, err := c.handshake(ctx, nc, addr, pub)
	if err != nil {
		return err
	}
	return cl.Close()
}
