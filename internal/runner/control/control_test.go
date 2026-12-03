package control

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"
)

var seed = bytes.Repeat([]byte{7}, SeedSize)

func TestDeriveHostKey(t *testing.T) {
	a1, err := DeriveHostKey(seed, "m-a")
	if err != nil {
		t.Fatal(err)
	}
	a2, _ := DeriveHostKey(seed, "m-a")
	b, _ := DeriveHostKey(seed, "m-b")
	other, _ := DeriveHostKey(bytes.Repeat([]byte{8}, SeedSize), "m-a")
	if !bytes.Equal(a1, a2) {
		t.Error("same seed and id must give the same key")
	}
	if bytes.Equal(a1, b) || bytes.Equal(a1, other) {
		t.Error("different id or seed must give a different key")
	}
	if _, err := DeriveHostKey(seed[:31], "m"); err == nil {
		t.Error("short seed accepted")
	}
	if _, err := DeriveHostKey(seed, ""); err == nil {
		t.Error("empty id accepted")
	}
	pem, err := HostKeyPEM(a1)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.ParsePrivateKey(pem)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := ssh.NewPublicKey(a1.Public())
	if !bytes.Equal(s.PublicKey().Marshal(), want.Marshal()) {
		t.Error("PEM does not round-trip")
	}
}

// fakeSSHD serves one handler for "bash -s" with the script on stdin.
func fakeSSHD(t *testing.T, hostKey ed25519.PrivateKey, authorized ssh.PublicKey, run func(cmd, script string, out io.Writer, stderr io.Writer, ch ssh.Channel) uint32) string {
	t.Helper()
	signer, err := ssh.NewSignerFromKey(hostKey)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(c ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if c.User() == "root" && bytes.Equal(k.Marshal(), authorized.Marshal()) {
			return nil, nil
		}
		return nil, errors.New("denied")
	}}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer nc.Close()
				_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nch := range chans {
					ch, creqs, err := nch.Accept()
					if err != nil {
						return
					}
					go func() {
						for r := range creqs {
							if r.Type != "exec" {
								r.Reply(false, nil)
								continue
							}
							if len(r.Payload) < 4 {
								r.Reply(false, nil)
								continue
							}
							r.Reply(true, nil)
							script, _ := io.ReadAll(ch)
							code := run(string(r.Payload[4:]), string(script), ch, ch.Stderr(), ch)
							ch.SendRequest("exit-status", false, []byte{byte(code >> 24), byte(code >> 16), byte(code >> 8), byte(code)})
							ch.Close()
							return
						}
					}()
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func newClient(t *testing.T) (*Client, ssh.PublicKey) {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	s, _ := ssh.NewSignerFromKey(priv)
	c, err := NewClient(s, seed)
	if err != nil {
		t.Fatal(err)
	}
	c.DialTimeout = 2 * time.Second
	return c, s.PublicKey()
}

func TestExec(t *testing.T) {
	c, pub := newClient(t)
	hk, _ := DeriveHostKey(seed, "m1")
	addr := fakeSSHD(t, hk, pub, func(cmd, script string, out, errw io.Writer, _ ssh.Channel) uint32 {
		if cmd != "bash -s" {
			return 99
		}
		io.WriteString(out, "got:"+script)
		io.WriteString(errw, "")
		if strings.Contains(script, "fail") {
			return 3
		}
		return 0
	})
	tests := []struct {
		name, script, out string
		code              int
	}{
		{"ok", "echo hi", "got:echo hi", 0},
		{"non-zero is a result", "fail", "got:fail", 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, err := c.Exec(context.Background(), addr, "m1", []byte(tc.script), 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if r.ExitCode != tc.code || string(r.Output) != tc.out {
				t.Errorf("got %d %q, want %d %q", r.ExitCode, r.Output, tc.code, tc.out)
			}
		})
	}
}

func TestExecRefusesWrongHostKey(t *testing.T) {
	c, pub := newClient(t)
	other, _ := DeriveHostKey(seed, "someone-else")
	addr := fakeSSHD(t, other, pub, func(string, string, io.Writer, io.Writer, ssh.Channel) uint32 { return 0 })
	_, err := c.Exec(context.Background(), addr, "m1", []byte("x"), 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "host key") {
		t.Fatalf("want a host key refusal, got %v", err)
	}
	// A key that is not derived from our seed at all is refused too.
	_, rogue, _ := ed25519.GenerateKey(rand.Reader)
	addr = fakeSSHD(t, rogue, pub, func(string, string, io.Writer, io.Writer, ssh.Channel) uint32 { return 0 })
	if _, err = c.Exec(context.Background(), addr, "m1", []byte("x"), 5*time.Second); err == nil {
		t.Fatal("rogue host key accepted")
	}
}

func TestExecTailAndSanitizing(t *testing.T) {
	c, pub := newClient(t)
	hk, _ := DeriveHostKey(seed, "m1")
	addr := fakeSSHD(t, hk, pub, func(_, _ string, out, _ io.Writer, _ ssh.Channel) uint32 {
		chunk := strings.Repeat("a", 1000) + "é"
		for range 200 { // ~200 KB
			io.WriteString(out, chunk)
		}
		io.WriteString(out, "\x00END")
		return 0
	})
	r, err := c.Exec(context.Background(), addr, "m1", nil, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Output) > TailSize || len(r.Output) < TailSize-4 {
		t.Errorf("tail is %d bytes, want about %d", len(r.Output), TailSize)
	}
	if !utf8.Valid(r.Output) || bytes.IndexByte(r.Output, 0) >= 0 {
		t.Error("tail must be valid UTF-8 with no NUL")
	}
	if !strings.HasSuffix(string(r.Output), "�END") {
		t.Errorf("tail must end with the last output, got %q", r.Output[len(r.Output)-10:])
	}
}

func TestExecTimeoutKillsSession(t *testing.T) {
	c, pub := newClient(t)
	hk, _ := DeriveHostKey(seed, "m1")
	released := make(chan struct{})
	addr := fakeSSHD(t, hk, pub, func(_, _ string, _ io.Writer, _ io.Writer, ch ssh.Channel) uint32 {
		for { // until the client goes away
			if _, err := ch.SendRequest("keepalive", true, nil); err != nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		close(released)
		return 0
	})
	start := time.Now()
	errc := make(chan error, 1)
	go func() {
		_, err := c.Exec(context.Background(), addr, "m1", []byte("sleep"), 300*time.Millisecond)
		errc <- err
	}()
	var err error
	select {
	case err = <-errc:
	case <-time.After(3 * time.Second):
		t.Fatal("Exec blocked past its timeout")
	}
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("want ErrTimeout, got %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Error("timeout took too long")
	}
	select {
	case <-released:
	case <-time.After(3 * time.Second):
		t.Error("server side never saw the connection close")
	}
}

func TestExecDialFailures(t *testing.T) {
	c, _ := newClient(t)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	if _, err := c.Exec(context.Background(), addr, "m1", nil, time.Second); err == nil {
		t.Error("closed port must fail")
	}
	// A listener that never speaks: the handshake deadline, not the script timeout, ends it.
	silent, _ := net.Listen("tcp", "127.0.0.1:0")
	t.Cleanup(func() { silent.Close() })
	c.DialTimeout = 200 * time.Millisecond
	start := time.Now()
	if _, err := c.Exec(context.Background(), silent.Addr().String(), "m1", nil, 10*time.Second); err == nil {
		t.Error("silent server must fail")
	}
	if time.Since(start) > 3*time.Second {
		t.Error("handshake not bounded by DialTimeout")
	}
	if _, err := c.Exec(context.Background(), addr, "m1", nil, 0); err == nil {
		t.Error("zero timeout accepted")
	}
}

func TestWriteFile(t *testing.T) {
	c, pub := newClient(t)
	hk, _ := DeriveHostKey(seed, "m1")
	var cmd, got string
	addr := fakeSSHD(t, hk, pub, func(c, script string, _, _ io.Writer, _ ssh.Channel) uint32 {
		cmd, got = c, script
		return 0
	})
	const path = "/usr/local/lib/dojo/learner.pub"
	data := []byte("ssh-ed25519 AAAA\n")
	if err := c.WriteFile(context.Background(), addr, "m1", path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if got != string(data) {
		t.Errorf("content %q", got)
	}
	for _, want := range []string{"set -e", "mktemp -p /usr/local/lib/dojo", "chown 0:0", "chmod 644", "mv -f \"$t\" " + path} {
		if !strings.Contains(cmd, want) {
			t.Errorf("command %q lacks %q", cmd, want)
		}
	}
	if strings.Index(cmd, "cat >") > strings.Index(cmd, "mv -f") {
		t.Error("rename must come after the write")
	}
}

// The data travels on stdin only: interpolated into the command it would be shell-parsed.
func TestWriteFileCommandNeverCarriesTheData(t *testing.T) {
	c, pub := newClient(t)
	hk, _ := DeriveHostKey(seed, "m1")
	var cmd, got string
	addr := fakeSSHD(t, hk, pub, func(c, script string, _, _ io.Writer, _ ssh.Channel) uint32 {
		cmd, got = c, script
		return 0
	})
	data := []byte("ssh-ed25519 ZZZZmarker $(touch /pwned); `id` '\"\n")
	if err := c.WriteFile(context.Background(), addr, "m1", "/usr/local/lib/dojo/learner.pub", data, 0o644); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cmd, "ZZZZmarker") || strings.Contains(cmd, "pwned") {
		t.Errorf("command carries the data: %q", cmd)
	}
	if got != string(data) {
		t.Errorf("stdin = %q", got)
	}
}

func TestWriteFileRefusals(t *testing.T) {
	c, _ := newClient(t)
	c.DialTimeout = 50 * time.Millisecond
	ok := "/usr/local/lib/dojo/learner.pub"
	tests := []struct {
		name, path string
		data       []byte
		mode       os.FileMode
	}{
		{"path outside", "/etc/passwd", nil, 0o644},
		{"traversal", ok + "/../../x", nil, 0o644},
		{"shell text", ok + "; id", nil, 0o644},
		{"mode", ok, nil, 0o777},
		{"oversize", ok, make([]byte, MaxFileSize+1), 0o644},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// 127.0.0.1:1 refuses at once; a dial error would not say "control: path/mode/file".
			err := c.WriteFile(context.Background(), "127.0.0.1:1", "m1", tc.path, tc.data, tc.mode)
			if err == nil || strings.Contains(err.Error(), "dial") {
				t.Fatalf("want refusal before dialing, got %v", err)
			}
		})
	}
}

// hangServer completes the SSH handshake and authentication, then stalls at the given stage.
func hangServer(t *testing.T, hostKey ed25519.PrivateKey, authorized ssh.PublicKey, stage string) string {
	t.Helper()
	signer, _ := ssh.NewSignerFromKey(hostKey)
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if bytes.Equal(k.Marshal(), authorized.Marshal()) {
			return nil, nil
		}
		return nil, errors.New("denied")
	}}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stall := make(chan struct{})
	t.Cleanup(func() { ln.Close(); close(stall) })
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer nc.Close()
				_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nch := range chans {
					if stage == "channel-open" {
						<-stall // never answer the channel open
						return
					}
					ch, creqs, err := nch.Accept()
					if err != nil {
						return
					}
					go func() {
						for r := range creqs {
							if stage == "exec" {
								continue // never answer the exec request
							}
							r.Reply(true, nil)
							if stage == "exit-status" {
								io.Copy(io.Discard, ch) // run, read the script, never send exit-status
								<-stall
							}
						}
					}()
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func TestExecTimeoutBoundsEveryStage(t *testing.T) {
	for _, stage := range []string{"channel-open", "exec", "exit-status"} {
		t.Run(stage, func(t *testing.T) {
			c, pub := newClient(t)
			hk, _ := DeriveHostKey(seed, "m1")
			addr := hangServer(t, hk, pub, stage)
			errc := make(chan error, 1)
			start := time.Now()
			go func() {
				_, err := c.Exec(context.Background(), addr, "m1", []byte("x"), 300*time.Millisecond)
				errc <- err
			}()
			select {
			case err := <-errc:
				if !errors.Is(err, ErrTimeout) {
					t.Fatalf("want ErrTimeout, got %v", err)
				}
				if d := time.Since(start); d > 2*time.Second {
					t.Errorf("returned after %v", d)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Exec still blocked 3s after a 300ms timeout")
			}
		})
	}
}

func TestExecSilentServerIsErrTimeout(t *testing.T) {
	c, _ := newClient(t)
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { silent.Close() })
	errc := make(chan error, 1)
	go func() {
		_, err := c.Exec(context.Background(), silent.Addr().String(), "m1", nil, 300*time.Millisecond)
		errc <- err
	}()
	select {
	case err := <-errc:
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("want ErrTimeout, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Exec blocked past its timeout")
	}
}

func TestDeriveGatewayKey(t *testing.T) {
	g, err := DeriveGatewayKey(seed)
	if err != nil {
		t.Fatal(err)
	}
	got, err := AuthorizedKey(g)
	if err != nil {
		t.Fatal(err)
	}
	const want = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIJIUo/EmLW1UoNRYRqsu1IF42RUbyp4rk3JjvZo2xcu9"
	if got != want {
		t.Errorf("gateway key = %s, want %s", got, want)
	}
	g2, _ := DeriveGatewayKey(seed)
	other, _ := DeriveGatewayKey(bytes.Repeat([]byte{8}, SeedSize))
	m, _ := DeriveHostKey(seed, "m-a")
	if !bytes.Equal(g, g2) || bytes.Equal(g, other) || bytes.Equal(g, m) {
		t.Error("gateway key must be stable, seed-bound and distinct from a machine key")
	}
	if _, err := DeriveGatewayKey(seed[:31]); err == nil {
		t.Error("short seed accepted")
	}
}

func TestReadFile(t *testing.T) {
	c, pub := newClient(t)
	hk, _ := DeriveHostKey(seed, "m1")
	const path = "/usr/local/lib/dojo/learner.pub"
	var cmd string
	addr := fakeSSHD(t, hk, pub, func(c, _ string, out, _ io.Writer, _ ssh.Channel) uint32 {
		cmd = c
		io.WriteString(out, "ssh-ed25519 AAAA\n")
		return 0
	})
	got, err := c.ReadFile(context.Background(), addr, "m1", path)
	if err != nil || string(got) != "ssh-ed25519 AAAA\n" {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, want := range []string{"set -e", "wc -c < " + path, "-le 16384", "cat " + path} {
		if !strings.Contains(cmd, want) {
			t.Errorf("command %q lacks %q", cmd, want)
		}
	}
}

func TestReadFileFailures(t *testing.T) {
	const path = "/usr/local/lib/dojo/learner.pub"
	tests := []struct {
		name string
		code uint32
		out  int
	}{
		{"missing file", 1, 0},
		{"oversize (the fixed command exits non-zero)", 1, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, pub := newClient(t)
			hk, _ := DeriveHostKey(seed, "m1")
			addr := fakeSSHD(t, hk, pub, func(_, _ string, out, _ io.Writer, _ ssh.Channel) uint32 {
				out.Write(bytes.Repeat([]byte("a"), tc.out))
				return tc.code
			})
			if _, err := c.ReadFile(context.Background(), addr, "m1", path); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

func TestReadFileRefusals(t *testing.T) {
	c, _ := newClient(t)
	c.DialTimeout = 50 * time.Millisecond
	for _, p := range []string{"/etc/shadow", "/usr/local/lib/dojo/learner.pub; id", "/usr/local/lib/dojo/../../../etc/passwd", ""} {
		_, err := c.ReadFile(context.Background(), "127.0.0.1:1", "m1", p)
		if err == nil || strings.Contains(err.Error(), "dial") {
			t.Errorf("%q: want refusal before dialing, got %v", p, err)
		}
	}
}

func TestDial(t *testing.T) {
	c, pub := newClient(t)
	hk, _ := DeriveHostKey(seed, "m1")
	addr := fakeSSHD(t, hk, pub, func(cmd, script string, out, errw io.Writer, _ ssh.Channel) uint32 {
		io.WriteString(out, "dialed")
		return 0
	})
	cl, err := c.Dial(context.Background(), addr, "m1")
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	s, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.Output("x")
	if err != nil || string(out) != "dialed" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if _, err := c.Dial(context.Background(), addr, "other-machine"); err == nil {
		t.Error("a machine whose host key does not match the derived one must be refused")
	}
	if _, err := c.Dial(context.Background(), "127.0.0.1:1", "m1"); err == nil {
		t.Error("an unreachable address must fail")
	}
}
