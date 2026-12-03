package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/crypto/ssh"

	"github.com/kibanyadev/dojo/internal/runner/container"
	"github.com/kibanyadev/dojo/internal/runner/control"
	"github.com/kibanyadev/dojo/internal/runner/docker"
	"github.com/kibanyadev/dojo/internal/runner/routes"
)

// newBackend builds the container backend from the runner's secrets (control key and host-key seed) and its own container name.
func newBackend(cfg config, dc *docker.Client) (*container.Backend, error) {
	self, err := os.Hostname() // the short container id: what the runner joins to each machine network
	if err != nil {
		return nil, err
	}
	return backendFrom(cfg, dc, self)
}

func backendFrom(cfg config, dc *docker.Client, self string) (*container.Backend, error) {
	key, seed, err := controlSecrets(cfg)
	if err != nil {
		return nil, err
	}
	return container.NewDocker(dc, container.Config{Scope: cfg.Scope, Image: cfg.LabImage, Self: self, ControlKey: key, HostSeed: seed})
}

func controlSecrets(cfg config) (ssh.Signer, []byte, error) {
	pemKey, err := os.ReadFile(filepath.Join(cfg.SecretsDir, "control_ed25519"))
	if err != nil {
		return nil, nil, fmt.Errorf("read control key: %w", err)
	}
	key, err := ssh.ParsePrivateKey(pemKey)
	if err != nil {
		return nil, nil, fmt.Errorf("parse control key: %w", err)
	}
	seed, err := os.ReadFile(filepath.Join(cfg.SecretsDir, "host-seed"))
	if err != nil {
		return nil, nil, fmt.Errorf("read host seed: %w", err)
	}
	return key, seed, nil
}

// newShells opens the terminal's shells with the same control key and host-key seed as the backend.
func newShells(cfg config) (routes.ShellOpener, error) {
	key, seed, err := controlSecrets(cfg)
	if err != nil {
		return nil, err
	}
	c, err := control.NewClient(key, seed)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, addr, machineID string, cols, rows int) (routes.Shell, error) {
		sh, err := c.Shell(ctx, addr, machineID, cols, rows)
		if err != nil {
			return nil, err
		}
		return sh, nil
	}, nil
}

// gatewayHostKey is the public gateway host key (R28), derived from the same seed as the machines' keys.
func gatewayHostKey(secretsDir string) (string, error) {
	seed, err := os.ReadFile(filepath.Join(secretsDir, "host-seed")) //nolint:gosec // the runner's own secrets directory
	if err != nil {
		return "", fmt.Errorf("read host seed: %w", err)
	}
	k, err := control.DeriveGatewayKey(seed)
	if err != nil {
		return "", err
	}
	return control.AuthorizedKey(k)
}
