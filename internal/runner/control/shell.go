package control

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"

	"golang.org/x/crypto/ssh"
)

// Shell is a pty session running `bash -l` as root on a machine (technical design 3.12). Unlike Exec it
// outlives the call that opened it: Close ends it.
type Shell struct {
	io.Reader // the pty output
	io.Writer // the pty input
	sess      *ssh.Session
	conn      *ssh.Client
	nc        net.Conn
	once      sync.Once
}

// Shell dials addr as root, pins the host key derived for machineID and starts the shell on a pty of
// cols by rows. ctx bounds the setup only.
func (c *Client) Shell(ctx context.Context, addr, machineID string, cols, rows int) (*Shell, error) {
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
	stop := context.AfterFunc(ctx, func() { _ = nc.Close() })
	conn, err := c.handshake(ctx, nc, addr, pub)
	if err == nil {
		var s *Shell
		if s, err = startShell(ctx, conn, nc, cols, rows); err == nil {
			c.keepAlive(conn)
			if !stop() { // ctx ended while setting up: the socket is already closed
				_ = s.Close()
				return nil, wrapCtx(ctx, errors.New("control: setup interrupted"))
			}
			return s, nil
		}
		_ = conn.Close()
	}
	stop()
	_ = nc.Close()
	return nil, err
}

func startShell(ctx context.Context, conn *ssh.Client, nc net.Conn, cols, rows int) (*Shell, error) {
	sess, err := conn.NewSession()
	if err != nil {
		return nil, wrapCtx(ctx, fmt.Errorf("control: session: %w", err))
	}
	if err := sess.RequestPty("xterm-256color", rows, cols, ssh.TerminalModes{ssh.ECHO: 1, ssh.TTY_OP_ISPEED: 38400, ssh.TTY_OP_OSPEED: 38400}); err != nil {
		return nil, wrapCtx(ctx, fmt.Errorf("control: pty: %w", err))
	}
	in, err := sess.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("control: stdin: %w", err)
	}
	out, err := sess.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("control: stdout: %w", err)
	}
	if err := sess.Start("bash -l"); err != nil {
		return nil, wrapCtx(ctx, fmt.Errorf("control: start: %w", err))
	}
	return &Shell{Reader: out, Writer: in, sess: sess, conn: conn, nc: nc}, nil
}

// Resize tells the pty its new size.
func (s *Shell) Resize(cols, rows int) error { return s.sess.WindowChange(rows, cols) }

// Wait returns nil when the shell exited with a status and an error when the connection broke first.
func (s *Shell) Wait() error {
	var exit *ssh.ExitError
	if err := s.sess.Wait(); err != nil && !errors.As(err, &exit) {
		return err
	}
	return nil
}

// Close ends the session and the connection; it is safe to call more than once.
func (s *Shell) Close() error {
	s.once.Do(func() { _ = s.sess.Close(); _ = s.conn.Close(); _ = s.nc.Close() })
	return nil
}
