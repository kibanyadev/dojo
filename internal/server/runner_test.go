package server

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestParseRunnerConfig(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{"local without a runner is fine", map[string]string{"DOJO_ENV": "local"}, ""},
		{"pre requires one", map[string]string{"DOJO_ENV": "pre"}, "DOJO_RUNNER_URL is required in pre"},
		{"pro requires one", map[string]string{"DOJO_ENV": "pro"}, "DOJO_RUNNER_URL is required in pro"},
		{"http refused", map[string]string{"DOJO_ENV": "local", "DOJO_RUNNER_URL": "http://runner:8443", "DOJO_RUNNER_CA": "a", "DOJO_RUNNER_CERT": "b", "DOJO_RUNNER_KEY": "c"}, "https"},
		{"files required", map[string]string{"DOJO_ENV": "local", "DOJO_RUNNER_URL": "https://runner:8443"}, "DOJO_RUNNER_CA, DOJO_RUNNER_CERT and DOJO_RUNNER_KEY are required"},
		{"unreadable files", map[string]string{"DOJO_ENV": "local", "DOJO_RUNNER_URL": "https://runner:8443", "DOJO_RUNNER_CA": "/nope/ca", "DOJO_RUNNER_CERT": "/nope/c", "DOJO_RUNNER_KEY": "/nope/k"}, "runner TLS"},
	}
	for _, tc := range tests {
		r, err := ParseRunner(envOf(tc.env))
		switch {
		case tc.wantErr == "" && (err != nil || r != nil):
			t.Errorf("%s: %v %v", tc.name, r, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%s: %v, want %q", tc.name, err, tc.wantErr)
		}
	}
}

type fakeFlags struct {
	val   string
	err   error
	reads int
}

func (f *fakeFlags) GetSystemFlag(_ context.Context, key string) ([]byte, error) {
	f.reads++
	if key != "hosted_labs_open" {
		return nil, errors.New("unexpected key " + key)
	}
	if f.err != nil {
		return nil, f.err
	}
	return []byte(f.val), nil
}

func TestHostedOpenReadsTheFlagClosedOnAnythingElse(t *testing.T) {
	tests := []struct {
		name string
		f    fakeFlags
		want bool
	}{
		{"true", fakeFlags{val: "true"}, true},
		{"false", fakeFlags{val: "false"}, false},
		{"missing row", fakeFlags{err: pgx.ErrNoRows}, false},
		{"malformed", fakeFlags{val: `"yes"`}, false},
		{"not json", fakeFlags{val: `{`}, false},
		{"database down", fakeFlags{err: errors.New("down")}, false},
	}
	for _, tc := range tests {
		if got := NewHostedOpen(&tc.f, 0)(context.Background()); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

func TestHostedOpenIsCached(t *testing.T) {
	f := &fakeFlags{val: "true"}
	open := NewHostedOpen(f, 30*time.Second)
	for i := 0; i < 3; i++ {
		if !open(context.Background()) {
			t.Fatal("closed")
		}
	}
	if f.reads != 1 {
		t.Fatalf("reads %d", f.reads)
	}
}
