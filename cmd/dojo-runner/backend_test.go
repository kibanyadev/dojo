package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kibanyadev/dojo/internal/runner/docker"
)

func TestBackendFromSecrets(t *testing.T) {
	dir := t.TempDir()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	// The same shapes `dojo-runner certs` writes: a PKCS8 PEM control key and 32 raw seed bytes.
	for f, data := range map[string][]byte{"control_ed25519": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), "host-seed": make([]byte, 32)} {
		if err := os.WriteFile(filepath.Join(dir, f), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config{Scope: "dojo", LabImage: "dojo-lab:local", SecretsDir: dir}
	b, err := backendFrom(cfg, docker.New("/nonexistent.sock"), "self")
	if err != nil || b.Name() != "container" {
		t.Fatalf("backend = %v, %v", b, err)
	}
	for file, want := range map[string]string{"control_ed25519": "parse control key", "host-seed": "host seed"} {
		bad := t.TempDir()
		for _, f := range []string{"control_ed25519", "host-seed"} {
			data, _ := os.ReadFile(filepath.Join(cfg.SecretsDir, f))
			if f == file {
				data = []byte("junk")
			}
			if err := os.WriteFile(filepath.Join(bad, f), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		c := cfg
		c.SecretsDir = bad
		if _, err := backendFrom(c, docker.New("/x"), "self"); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("junk %s: err = %v, want %q", file, err, want)
		}
	}
	c := cfg
	c.SecretsDir = filepath.Join(dir, "missing")
	if _, err := backendFrom(c, docker.New("/x"), "self"); err == nil {
		t.Fatal("missing secrets accepted")
	}
}
