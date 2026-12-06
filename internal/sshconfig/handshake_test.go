package sshconfig

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// gatewayServer is an in-process SSH server that refuses every login, like the gateway does for a stranger.
func gatewayServer(t *testing.T) (Endpoint, ssh.PublicKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
		return nil, errors.New("refused")
	}}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if conn, chans, reqs, err := ssh.NewServerConn(c, cfg); err == nil {
					go ssh.DiscardRequests(reqs)
					go func() {
						for range chans {
						}
					}()
					_ = conn.Wait()
				}
			}()
		}
	}()
	key := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	return Endpoint{Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, HostKey: key}, signer.PublicKey()
}

func TestHandshakeOKWhenTheKeyMatchesAndLoginIsRefused(t *testing.T) {
	ep, _ := gatewayServer(t)
	if err := ep.Handshake(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestHandshakeWrongHostKey(t *testing.T) {
	ep, _ := gatewayServer(t)
	other, _ := gatewayServer(t)
	ep.HostKey = other.HostKey
	if err := ep.Handshake(context.Background()); !errors.Is(err, ErrHostKeyMismatch) {
		t.Fatalf("got %v", err)
	}
}

func TestHandshakeUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	ep, _ := gatewayServer(t)
	ep.Port = port
	err = ep.Handshake(context.Background())
	if err == nil || errors.Is(err, ErrHostKeyMismatch) {
		t.Fatalf("got %v", err)
	}
}

func TestHandshakeSilentServerTimesOut(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
		}
	}()
	ep, _ := gatewayServer(t)
	ep.Port = ln.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := ep.Handshake(ctx); err == nil || errors.Is(err, ErrHostKeyMismatch) {
		t.Fatalf("got %v", err)
	}
}

func TestEndpointValidate(t *testing.T) {
	good := Endpoint{Host: "gw.example.com", Port: 2222, HostKey: gwKey}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, e := range map[string]Endpoint{
		"host":   {Host: "a b", Port: 2222, HostKey: gwKey},
		"port":   {Host: "gw", Port: 0, HostKey: gwKey},
		"key":    {Host: "gw", Port: 22, HostKey: "ssh-rsa AAAA"},
		"option": {Host: "-oProxyCommand=x", Port: 22, HostKey: gwKey},
	} {
		if e.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
