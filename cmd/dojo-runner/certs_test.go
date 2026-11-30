package main

import (
	"bytes"
	"testing"
)

func TestCertsFlags(t *testing.T) {
	for _, args := range [][]string{nil, {"-dir", "x", "extra"}, {"-bogus"}} {
		if err := certs(args, &bytes.Buffer{}, nil); err == nil {
			t.Errorf("args %v accepted", args)
		}
	}
	if err := run([]string{"certs"}, env(nil)); err == nil {
		t.Error("certs without -dir accepted")
	}
}
