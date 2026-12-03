package control

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// shellSeen is what the in-process sshd saw of one shell session.
type shellSeen struct {
	mu         sync.Mutex
	term       string
	cols, rows uint32
	command    string
	winch      [][2]uint32
	silent     bool // never answer a global request, like a machine that died without closing the socket
}

func (s *shellSeen) get() (string, uint32, uint32, string, [][2]uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.term, s.cols, s.rows, s.command, append([][2]uint32(nil), s.winch...)
}

// shellSSHD accepts pty-req, window-change and exec, echoes stdin to stdout and exits 7 on "exit\n";
// with drop set it closes the connection when the input is "drop\n" instead.
func shellSSHD(t *testing.T, hostKey ed25519.PrivateKey, authorized ssh.PublicKey, seen *shellSeen) string {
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
				if seen.silent {
					go func() {
						for range reqs {
						}
					}()
				} else {
					go ssh.DiscardRequests(reqs)
				}
				for nch := range chans {
					ch, creqs, err := nch.Accept()
					if err != nil {
						return
					}
					go func() {
						for r := range creqs {
							switch r.Type {
							case "pty-req":
								n := binary.BigEndian.Uint32(r.Payload)
								seen.mu.Lock()
								seen.term = string(r.Payload[4 : 4+n])
								seen.cols = binary.BigEndian.Uint32(r.Payload[4+n:])
								seen.rows = binary.BigEndian.Uint32(r.Payload[8+n:])
								seen.mu.Unlock()
								r.Reply(true, nil)
							case "window-change":
								seen.mu.Lock()
								seen.winch = append(seen.winch, [2]uint32{binary.BigEndian.Uint32(r.Payload), binary.BigEndian.Uint32(r.Payload[4:])})
								seen.mu.Unlock()
							case "exec":
								seen.mu.Lock()
								seen.command = string(r.Payload[4:])
								seen.mu.Unlock()
								r.Reply(true, nil)
								go serveShell(ch, nc)
							default:
								r.Reply(false, nil)
							}
						}
					}()
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func serveShell(ch ssh.Channel, nc net.Conn) {
	buf := make([]byte, 1024)
	for {
		n, err := ch.Read(buf)
		if err != nil {
			return
		}
		switch string(buf[:n]) {
		case "exit\n":
			ch.SendRequest("exit-status", false, []byte{0, 0, 0, 7})
			ch.Close()
			return
		case "drop\n":
			nc.Close()
			return
		}
		ch.Write(buf[:n])
	}
}

func TestShell(t *testing.T) {
	c, pub := newClient(t)
	hk, _ := DeriveHostKey(seed, "m1")
	var seen shellSeen
	addr := shellSSHD(t, hk, pub, &seen)
	sh, err := c.Shell(context.Background(), addr, "m1", 100, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()
	if _, err := io.WriteString(sh, "hello\n"); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 6)
	if _, err := io.ReadFull(sh, got); err != nil || string(got) != "hello\n" {
		t.Fatalf("echo = %q %v", got, err)
	}
	if err := sh.Resize(120, 40); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		term, cols, rows, cmd, winch := seen.get()
		if len(winch) == 1 {
			if term != "xterm-256color" || cols != 100 || rows != 30 || cmd != "bash -l" || winch[0] != [2]uint32{120, 40} {
				t.Fatalf("server saw %q %dx%d %q %v", term, cols, rows, cmd, winch)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("window change never arrived")
		}
		time.Sleep(10 * time.Millisecond)
	}
	io.WriteString(sh, "exit\n")
	if _, err := io.ReadAll(sh); err != nil {
		t.Fatal(err)
	}
	if err := sh.Wait(); err != nil {
		t.Fatalf("a shell that exited with a status is not an error: %v", err)
	}
}

func TestShellWaitReportsABrokenConnection(t *testing.T) {
	c, pub := newClient(t)
	hk, _ := DeriveHostKey(seed, "m1")
	addr := shellSSHD(t, hk, pub, &shellSeen{})
	sh, err := c.Shell(context.Background(), addr, "m1", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()
	io.WriteString(sh, "drop\n")
	_, _ = io.ReadAll(sh)
	if err := sh.Wait(); err == nil {
		t.Fatal("a dropped connection reported as a clean exit")
	}
}

func TestShellRefusals(t *testing.T) {
	c, pub := newClient(t)
	other, _ := DeriveHostKey(seed, "someone-else")
	addr := shellSSHD(t, other, pub, &shellSeen{})
	if _, err := c.Shell(context.Background(), addr, "m1", 80, 24); err == nil || !strings.Contains(err.Error(), "host key") {
		t.Fatalf("want a host key refusal, got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Shell(ctx, addr, "m1", 80, 24); err == nil {
		t.Fatal("a cancelled context opened a shell")
	}
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := l.Addr().String()
	l.Close()
	if _, err := c.Shell(context.Background(), dead, "m1", 80, 24); err == nil {
		t.Fatal("dial to a closed port succeeded")
	}
}

func TestShellCloseIsIdempotent(t *testing.T) {
	c, pub := newClient(t)
	hk, _ := DeriveHostKey(seed, "m1")
	addr := shellSSHD(t, hk, pub, &shellSeen{})
	sh, err := c.Shell(context.Background(), addr, "m1", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	sh.Close()
	sh.Close()
	buf := make([]byte, 1)
	if _, err := sh.Read(buf); err == nil {
		t.Fatal("read after close succeeded")
	}
}

func TestShellKeepAliveClosesASilentMachine(t *testing.T) {
	c, pub := newClient(t)
	c.KeepAlive = 10 * time.Millisecond
	hk, _ := DeriveHostKey(seed, "m1")
	addr := shellSSHD(t, hk, pub, &shellSeen{silent: true})
	sh, err := c.Shell(context.Background(), addr, "m1", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()
	done := make(chan error, 1)
	go func() { done <- sh.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a silent machine reported as a clean exit")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a silent machine never ended the shell")
	}
}

func TestDialKeepAliveClosesASilentMachine(t *testing.T) {
	c, pub := newClient(t)
	c.KeepAlive = 10 * time.Millisecond
	hk, _ := DeriveHostKey(seed, "m1")
	addr := shellSSHD(t, hk, pub, &shellSeen{silent: true})
	cl, err := c.Dial(context.Background(), addr, "m1")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cl.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("a silent machine never ended the connection")
	}
}

func TestKeepAliveKeepsAnAnsweringMachine(t *testing.T) {
	c, pub := newClient(t)
	c.KeepAlive = 10 * time.Millisecond
	hk, _ := DeriveHostKey(seed, "m1")
	addr := shellSSHD(t, hk, pub, &shellSeen{})
	sh, err := c.Shell(context.Background(), addr, "m1", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()
	time.Sleep(300 * time.Millisecond) // many probes
	if _, err := io.WriteString(sh, "hello\n"); err != nil {
		t.Fatalf("an answering machine was dropped: %v", err)
	}
	got := make([]byte, 6)
	if _, err := io.ReadFull(sh, got); err != nil {
		t.Fatal(err)
	}
}
