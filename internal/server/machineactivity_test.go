package server

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

const actID = "018f0000-0000-7000-8000-0000000000a1"

type fakeActivityStore struct {
	free     bool // the lock is free
	ready    map[string]bool
	log      []string
	openErr  error
	touchErr error
	ends     []repo.TimerEnding
}

func (f *fakeActivityStore) WithActivityLock(ctx context.Context, fn func(context.Context) error) (bool, error) {
	if !f.free {
		return false, nil
	}
	f.log = append(f.log, "lock")
	return true, fn(ctx)
}
func (f *fakeActivityStore) OpenHostedSession(_ context.Context, id string, _, _ time.Time) (bool, error) {
	f.log = append(f.log, "open:"+id)
	return f.ready[id], f.openErr
}
func (f *fakeActivityStore) TouchMachineActivity(_ context.Context, id string, _ time.Time) error {
	f.log = append(f.log, "touch:"+id)
	return f.touchErr
}
func (f *fakeActivityStore) StopIdleMachines(context.Context, int) ([]repo.TimerEnding, error) {
	f.log = append(f.log, "idle")
	return f.ends, nil
}
func (f *fakeActivityStore) QueueHoursMail(context.Context) error {
	f.log = append(f.log, "mail")
	return nil
}

type fakeSessionsRunner struct {
	*fakeMachineRunner
	out []runnerapi.Session
	err error
}

func (f fakeSessionsRunner) Sessions(context.Context) ([]runnerapi.Session, error) {
	return f.out, f.err
}

func poller(st *fakeActivityStore, out []runnerapi.Session, err error) *ActivityPoller {
	return &ActivityPoller{Store: st, Runner: fakeSessionsRunner{&fakeMachineRunner{}, out, err}}
}

func TestPollOpensReadyAndTouchesRunning(t *testing.T) {
	other := "018f0000-0000-7000-8000-0000000000a2"
	st := &fakeActivityStore{free: true, ready: map[string]bool{actID: true}}
	res, err := poller(st, []runnerapi.Session{{ID: actID, Sessions: 1}, {ID: other, Sessions: 1}}, nil).Poll(context.Background())
	if err != nil || res.Opened != 1 {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	want := []string{"lock", "open:" + actID, "open:" + other, "touch:" + other, "idle", "mail"}
	if !reflect.DeepEqual(st.log, want) {
		t.Fatalf("calls = %v, want %v", st.log, want)
	}
}

func TestPollNeverDecidesIdleAfterAFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		st  *fakeActivityStore
		out []runnerapi.Session
		err error
	}{
		"the runner call fails": {st: &fakeActivityStore{free: true}, err: errors.New("down")},
		"an open fails":         {st: &fakeActivityStore{free: true, openErr: errors.New("db")}, out: []runnerapi.Session{{ID: actID}}},
		"a touch fails":         {st: &fakeActivityStore{free: true, touchErr: errors.New("db")}, out: []runnerapi.Session{{ID: actID}}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := poller(tc.st, tc.out, tc.err).Poll(context.Background()); err == nil {
				t.Fatal("the pass hid its failure")
			}
			for _, c := range tc.st.log {
				if c == "idle" || c == "mail" {
					t.Fatalf("%s ran after a failure: %v", c, tc.st.log)
				}
			}
		})
	}
}

func TestPollSkipsWhenAnotherTaskHoldsTheLock(t *testing.T) {
	st := &fakeActivityStore{}
	res, err := poller(st, []runnerapi.Session{{ID: actID}}, nil).Poll(context.Background())
	if err != nil || !res.Skipped || len(st.log) != 0 {
		t.Fatalf("res = %+v, err = %v, calls = %v", res, err, st.log)
	}
}

func TestPollIgnoresIdsThatAreNotCanonicalUUIDs(t *testing.T) {
	st := &fakeActivityStore{free: true}
	if _, err := poller(st, []runnerapi.Session{{ID: "nope"}, {ID: "018F0000-0000-7000-8000-0000000000A1"}}, nil).Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"lock", "idle", "mail"}; !reflect.DeepEqual(st.log, want) {
		t.Fatalf("calls = %v, want %v", st.log, want)
	}
}

func TestPollCountsIdleStops(t *testing.T) {
	st := &fakeActivityStore{free: true, ends: []repo.TimerEnding{{EndReason: "idle", State: "stopping"}}}
	res, err := poller(st, nil, nil).Poll(context.Background())
	if err != nil || res.Idle != 1 {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

func TestParseActivity(t *testing.T) {
	get := func(v string) func(string) string { return func(string) string { return v } }
	if d, err := ParseActivity(get("")); err != nil || d != 30*time.Second {
		t.Fatalf("default = %v, %v", d, err)
	}
	if d, err := ParseActivity(get("5")); err != nil || d != 5*time.Second {
		t.Fatalf("5 = %v, %v", d, err)
	}
	for _, bad := range []string{"4", "301", "0", "x"} {
		if _, err := ParseActivity(get(bad)); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}
