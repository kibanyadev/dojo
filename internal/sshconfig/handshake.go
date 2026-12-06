package sshconfig

import (
	"context"
	"errors"
	"net"
	"strconv"
	"time"

	"golang.org/x/crypto/ssh"
)

// ErrHostKeyMismatch means the server answered with a host key other than the advertised one.
var ErrHostKeyMismatch = errors.New("the gateway host key is not the advertised one")

// handshakeTimeout bounds the whole dial and key exchange.
const handshakeTimeout = 10 * time.Second

// Handshake dials the gateway and runs the SSH key exchange, checking the host key against the advertised
// one. It sends no credentials: the handshake is ok once the key is verified, whether the server then
// refuses authentication (what the gateway does for a stranger) or not. Only an unreachable server, a failed
// exchange or a different host key is an error; the last is ErrHostKeyMismatch.
func (e Endpoint) Handshake(ctx context.Context) error {
	want, _, _, _, err := ssh.ParseAuthorizedKey([]byte(e.HostKey))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(e.Host, strconv.Itoa(e.Port)))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	verified, mismatch := false, false
	cfg := &ssh.ClientConfig{
		User:              "dojo-check",
		Auth:              []ssh.AuthMethod{},
		HostKeyAlgorithms: []string{ssh.KeyAlgoED25519},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if string(key.Marshal()) != string(want.Marshal()) {
				mismatch = true
				return ErrHostKeyMismatch
			}
			verified = true
			return nil
		},
	}
	c, chans, reqs, err := ssh.NewClientConn(conn, net.JoinHostPort(e.Host, strconv.Itoa(e.Port)), cfg)
	if err == nil {
		go ssh.DiscardRequests(reqs)
		go func() {
			for ch := range chans {
				_ = ch.Reject(ssh.Prohibited, "")
			}
		}()
		return c.Close()
	}
	switch {
	case mismatch:
		return ErrHostKeyMismatch
	case verified:
		return nil
	}
	return err
}
