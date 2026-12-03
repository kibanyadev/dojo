package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGatewayHostKey(t *testing.T) {
	dir := t.TempDir()
	if _, err := gatewayHostKey(dir); err == nil || !strings.Contains(err.Error(), "host seed") {
		t.Fatalf("missing seed: %v", err)
	}
	seed := filepath.Join(dir, "host-seed")
	if err := os.WriteFile(seed, make([]byte, 31), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := gatewayHostKey(dir); err == nil {
		t.Fatal("short seed accepted")
	}
	if err := os.WriteFile(seed, make([]byte, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	k, err := gatewayHostKey(dir)
	if err != nil || !strings.HasPrefix(k, "ssh-ed25519 AAAA") || strings.Count(k, " ") != 1 || strings.HasSuffix(k, "\n") {
		t.Fatalf("key = %q, %v", k, err)
	}
}
