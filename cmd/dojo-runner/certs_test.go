package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func noChown(string, int, int) error { return nil }

func TestCertsFlags(t *testing.T) {
	for _, args := range [][]string{nil, {"-dir", "x", "extra"}, {"-bogus"}} {
		if err := certs(args, &bytes.Buffer{}, noChown); err == nil {
			t.Errorf("args %v accepted", args)
		}
	}
	if err := run([]string{"certs"}, env(nil)); err == nil {
		t.Error("certs without -dir accepted")
	}
}

func TestCertsCLI(t *testing.T) {
	dir := t.TempDir()
	uid := 65532
	args := []string{"-dir", dir, "-api-uid", strconv.Itoa(uid), "-runner-uid", strconv.Itoa(uid)}
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(dir, "api"), 0o700)
		_ = os.Chmod(filepath.Join(dir, "runner"), 0o700)
	})
	var out bytes.Buffer
	if err := certs(args, &out, noChown); err != nil || !strings.Contains(out.String(), "created") {
		t.Fatalf("first run: %v %q", err, out.String())
	}
	out.Reset()
	if err := certs(args, &out, noChown); err != nil || !strings.Contains(out.String(), "nothing to do") {
		t.Fatalf("second run: %v %q", err, out.String())
	}
	_ = os.Chmod(filepath.Join(dir, "runner"), 0o700)
	if err := os.Remove(filepath.Join(dir, "runner", "host-seed")); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := certs(args, &out, noChown); err != nil || !strings.Contains(out.String(), "WARNING") {
		t.Fatalf("lost seed: %v %q", err, out.String())
	}
}
