package server

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type fakeExpirer struct {
	calls atomic.Int32
	err   error
}

func (f *fakeExpirer) ExpireLabs(context.Context) (int, error) {
	f.calls.Add(1)
	return 1, f.err
}

func TestRunExpirySweepsAtStartup(t *testing.T) {
	f := &fakeExpirer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { RunExpiry(ctx, f, time.Hour); close(done) }()
	deadline := time.After(2 * time.Second)
	for f.calls.Load() < 1 {
		select {
		case <-deadline:
			t.Fatal("no sweep at startup")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	<-done
}

func TestRunExpirySweepsOnEveryTickAndStopsWithContext(t *testing.T) {
	f := &fakeExpirer{err: errors.New("db down")}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { RunExpiry(ctx, f, 5*time.Millisecond); close(done) }()
	deadline := time.After(2 * time.Second)
	for f.calls.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("only %d sweeps: an error must not stop the loop", f.calls.Load())
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunExpiry did not stop with its context")
	}
}

func TestParseExpiryInterval(t *testing.T) {
	get := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if d, err := ParseExpiryInterval(get(nil)); err != nil || d != 10*time.Minute {
		t.Fatalf("default: %v %v", d, err)
	}
	if d, err := ParseExpiryInterval(get(map[string]string{"DOJO_EXPIRY_INTERVAL_SECONDS": "3600"})); err != nil || d != time.Hour {
		t.Fatalf("set: %v %v", d, err)
	}
	for _, bad := range []string{"0", "3601", "x"} {
		if _, err := ParseExpiryInterval(get(map[string]string{"DOJO_EXPIRY_INTERVAL_SECONDS": bad})); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}
