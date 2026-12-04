package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"

	"golang.org/x/crypto/ssh"

	"github.com/kibanyadev/dojo/internal/runner/activity"
	"github.com/kibanyadev/dojo/internal/runner/backend"
	"github.com/kibanyadev/dojo/internal/runner/control"
	"github.com/kibanyadev/dojo/internal/runner/docker"
	"github.com/kibanyadev/dojo/internal/runner/gateway"
)

// lister is the part of the backend the gateway's lookup needs.
type lister interface {
	List(ctx context.Context) ([]backend.Instance, error)
}

// labs finds a machine's control SSH address among this scope's instances; labs and exam machines both
// reach the gateway (the exam's `ssh exam` entry, 3.13).
type labs struct{ be lister }

func (l labs) Addr(ctx context.Context, id string) (string, error) {
	insts, err := l.be.List(ctx)
	if err != nil {
		return "", err
	}
	for _, in := range insts {
		if backend.ValidKind(in.Kind) && in.MachineID.String() == id {
			return net.JoinHostPort(in.PrivateIP, "22"), nil
		}
	}
	return "", gateway.ErrNotFound
}

// startGateway serves the SSH gateway on the runner's address on the gateway network (R25) until ctx ends;
// the returned channel closes when it has stopped, and fail gets an error if it stops before ctx ends. Without that network the
// runner starts without a gateway and logs a warning; any other listen error stops the runner.
func startGateway(ctx context.Context, cfg config, dc *docker.Client, be lister, tr gateway.Tracker, fail chan<- error) (<-chan struct{}, error) {
	done := make(chan struct{})
	ln, err := listenGateway(ctx, dc, cfg.GatewayPort)
	if errors.Is(err, errNoNetwork) {
		slog.Warn("ssh gateway disabled: no network labeled dojo.network=gateway", "error", err)
		close(done)
		return done, nil
	}
	if err != nil {
		return nil, fmt.Errorf("gateway listener: %w", err)
	}
	srv, err := newGateway(cfg, be, tr)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	go func() {
		defer close(done)
		err := srv.Serve(ctx, ln)
		if ctx.Err() == nil { // an accept loop that ends on its own is a failure: exit and let compose restart the runner
			fail <- errors.Join(errors.New("ssh gateway stopped"), err)
		}
	}()
	slog.Info("ssh gateway listening", "addr", ln.Addr().String())
	return done, nil
}

func newGateway(cfg config, be lister, tr gateway.Tracker) (*gateway.Server, error) {
	pemKey, err := os.ReadFile(filepath.Join(cfg.SecretsDir, "control_ed25519"))
	if err != nil {
		return nil, fmt.Errorf("read control key: %w", err)
	}
	key, err := ssh.ParsePrivateKey(pemKey)
	if err != nil {
		return nil, fmt.Errorf("parse control key: %w", err)
	}
	seed, err := os.ReadFile(filepath.Join(cfg.SecretsDir, "host-seed"))
	if err != nil {
		return nil, fmt.Errorf("read host seed: %w", err)
	}
	ctl, err := control.NewClient(key, seed)
	if err != nil {
		return nil, err
	}
	hk, err := control.DeriveGatewayKey(seed)
	if err != nil {
		return nil, err
	}
	return gateway.New(gateway.Config{HostKey: hk, Machines: labs{be}, Control: ctl, Tracker: tr})
}

var _ gateway.Tracker = (*activity.Tracker)(nil)
