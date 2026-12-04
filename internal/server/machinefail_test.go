package server

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

// failRec is what the fake store keeps of the failure writes (design 3.11, PR 18).
type failRec struct {
	fails        []string // "reason|detail"
	failedEvents []string // "reason|detail"
	restarts     int
	marks        []string
	failOK       bool // when true FailMachine and RestartMachine report a lost guard
}

func (f *fakeMachineStore) FailMachine(_ context.Context, _ repo.MachineLease, reason, detail string) (bool, error) {
	f.log.add("fail:" + reason)
	f.fails = append(f.fails, reason+"|"+detail)
	return !f.failOK, nil
}
func (f *fakeMachineStore) RestartMachine(_ context.Context, _ repo.MachineLease, _ time.Duration) (bool, error) {
	f.log.add("restart")
	f.restarts++
	return !f.failOK, nil
}
func (f *fakeMachineStore) MarkMachineFailure(_ context.Context, _ repo.MachineLease, detail string) (bool, error) {
	f.log.add("mark:" + detail)
	f.marks = append(f.marks, detail)
	return true, nil
}
func (f *fakeMachineStore) RecordLabFailed(_ context.Context, _ pgtype.UUID, _, reason, detail string) error {
	f.failedEvents = append(f.failedEvents, reason+"|"+detail)
	return nil
}

// errRunner overrides single runner calls of the fake with errors, or with a setup result.
type errRunner struct {
	*fakeMachineRunner
	create, assign, setup, keys error
	out                         string
}

func (r *errRunner) Create(ctx context.Context, id, kind string) (runnerapi.Instance, error) {
	if r.create != nil {
		r.log.add("create")
		return runnerapi.Instance{}, r.create
	}
	return r.fakeMachineRunner.Create(ctx, id, kind)
}
func (r *errRunner) Assign(ctx context.Context, id string, o runnerapi.Owner) error {
	if r.assign != nil {
		r.log.add("assign")
		return r.assign
	}
	return r.fakeMachineRunner.Assign(ctx, id, o)
}
func (r *errRunner) Setup(ctx context.Context, id string, s []byte) (runnerapi.ExecResult, error) {
	if r.setup != nil {
		r.log.add("setup")
		return runnerapi.ExecResult{}, r.setup
	}
	res, err := r.fakeMachineRunner.Setup(ctx, id, s)
	res.Output = r.out
	return res, err
}
func (r *errRunner) SetKeys(ctx context.Context, id string, k []string) error {
	if r.keys != nil {
		r.log.add("keys")
		return r.keys
	}
	return r.fakeMachineRunner.SetKeys(ctx, id, k)
}

func failWorker(l repo.MachineLease) (*MachineWorker, *fakeMachineStore, *errRunner, *machineLog) {
	w, st, rn, log := newMachineWorker(l)
	er := &errRunner{fakeMachineRunner: rn}
	w.Runner = er
	return w, st, er, log
}

func TestRunnerErrorRestartsTheMachine(t *testing.T) {
	boom := fmt.Errorf("%w: down", runnerapi.ErrBackend)
	for _, tc := range []struct {
		name string
		step string
		set  func(*errRunner)
		want []string
	}{
		{"create", "machine", func(r *errRunner) { r.create = boom }, []string{"create", "destroy", "restart"}},
		{"assign", "boot", func(r *errRunner) { r.assign = boom }, []string{"assign", "destroy", "restart"}},
		{"setup runner error", "boot", func(r *errRunner) { r.setup = boom }, []string{"assign:r/t", "setup", "destroy", "restart"}},
		{"setup timeout", "boot", func(r *errRunner) { r.setup = runnerapi.ErrTimeout }, []string{"assign:r/t", "setup", "destroy", "restart"}},
		{"keys", "setup", func(r *errRunner) { r.keys = boom }, []string{"keys", "destroy", "restart"}},
	} {
		w, st, rn, log := failWorker(mlease("preparing", tc.step))
		tc.set(rn)
		n, err := w.Tick(context.Background())
		if err != nil || n != 1 || !reflect.DeepEqual(log.calls, tc.want) {
			t.Fatalf("%s: moved %d err %v calls %q, want %q", tc.name, n, err, log.calls, tc.want)
		}
		if len(st.moves) != 0 || len(st.fails) != 0 {
			t.Fatalf("%s: advance %+v fail %v", tc.name, st.moves, st.fails)
		}
	}
}

// R3 and 3.11: at most 2 fresh machines per start. The second failure ends start_failed with the error code,
// never a third machine, and nothing is destroyed here: the stopping row's destroy does it.
func TestTriesExhaustedEndsStartFailed(t *testing.T) {
	for tries, wantRestart := range map[int]bool{0: true, 1: false} {
		l := mlease("preparing", "machine")
		l.Tries = tries
		w, st, rn, log := failWorker(l)
		rn.create = runnerapi.ErrTimeout
		_, _ = w.Tick(context.Background())
		if wantRestart {
			if st.restarts != 1 || len(st.fails) != 0 {
				t.Fatalf("tries %d: restarts %d fails %v", tries, st.restarts, st.fails)
			}
			continue
		}
		if st.restarts != 0 || !reflect.DeepEqual(st.fails, []string{"start_failed|timeout"}) || !reflect.DeepEqual(log.calls, []string{"create", "fail:start_failed"}) {
			t.Fatalf("tries %d: restarts %d fails %v calls %q", tries, st.restarts, st.fails, log.calls)
		}
	}
}

func TestSetupFailureStopsWithoutRestart(t *testing.T) {
	w, st, rn, log := failWorker(mlease("preparing", "boot"))
	rn.exit, rn.out = 3, "boom\x00 \x1b[31mred\x1b[0m\r\nlast line"
	n, err := w.Tick(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("moved %d err %v", n, err)
	}
	if st.restarts != 0 || len(st.moves) != 0 || strings.Contains(strings.Join(log.calls, ","), "destroy") {
		t.Fatalf("restarts %d moves %+v calls %q", st.restarts, st.moves, log.calls)
	}
	want := "setup|setup.sh exited with code 3\nboom [31mred[0m\nlast line"
	if len(st.fails) != 1 || st.fails[0] != want {
		t.Fatalf("fails %q, want %q", st.fails, want)
	}
}

func TestSanitizeDetail(t *testing.T) {
	long := strings.Repeat("x", 20000) + "END"
	got := sanitizeDetail("a\x00b\x1b[0m\u202eevil\x7f\u0085\xffz\r\ttab\nok", 100)
	if want := "ab[0mevil�z\ttab\nok"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if g := sanitizeDetail("a\u200bb\u200ec\u200fd\u061ce\ufefff", 100); g != "abcdef" {
		t.Fatalf("zero-width and directional marks kept: %q", g)
	}
	if g := sanitizeDetail(long, 16384); utf8.RuneCountInString(g) != 16384 || !strings.HasSuffix(g, "xEND") {
		t.Fatalf("cap: %d runes, suffix %q", utf8.RuneCountInString(g), g[len(g)-4:])
	}
	// The cap counts characters, not bytes, and never splits one.
	if g := sanitizeDetail(strings.Repeat("é", 50), 10); g != strings.Repeat("é", 10) || !utf8.ValidString(g) {
		t.Fatalf("multibyte cap: %q", g)
	}
	if d := setupFailureDetail(3, long); utf8.RuneCountInString(d) > maxFailureDetail || !strings.HasPrefix(d, "setup.sh exited with code 3\n") {
		t.Fatalf("detail: %d runes", utf8.RuneCountInString(d))
	}
}

// A lease that ran out in step boot or setup is never resumed (R3): setup.sh is not idempotent. Steps machine
// and the start resume. A pending restart (a failed destroy marked the row) goes on from the destroy.
func TestReclaimedLeaseRestartsInsteadOfResuming(t *testing.T) {
	for _, tc := range []struct {
		step    string
		detail  string
		reclaim bool
		want    []string
	}{
		{"boot", "", true, []string{"destroy", "restart"}},
		{"setup", "", true, []string{"destroy", "restart"}},
		{"machine", "", true, []string{"create", "advance:preparing/boot"}},
		{"", "", true, []string{"advance:preparing/machine"}},
		{"boot", "", false, []string{"assign:r/t", "setup:#!/bin/sh\necho SETUP", "advance:preparing/setup"}},
		{"machine", "backend_error", true, []string{"destroy", "restart"}},
	} {
		l := mlease("preparing", tc.step)
		l.Reclaimed, l.Detail = tc.reclaim, tc.detail
		w, _, _, log := newMachineWorker(l)
		if _, err := w.Tick(context.Background()); err != nil || !reflect.DeepEqual(log.calls, tc.want) {
			t.Fatalf("step %q detail %q: calls %q err %v, want %q", tc.step, tc.detail, log.calls, err, tc.want)
		}
	}
	// An interrupted second machine has no tries left.
	l := mlease("preparing", "boot")
	l.Reclaimed, l.Tries = true, 1
	w, st, _, log := newMachineWorker(l)
	_, _ = w.Tick(context.Background())
	if !reflect.DeepEqual(st.fails, []string{"start_failed|interrupted"}) || len(log.calls) != 1 {
		t.Fatalf("fails %v calls %q", st.fails, log.calls)
	}
}

// A destroy that fails leaves the old instance in place: the row is marked so the next lease starts again at
// the destroy, and nothing else is written.
func TestFailedDestroyDuringRestartMarksTheRow(t *testing.T) {
	w, st, rn, log := failWorker(mlease("preparing", "boot"))
	rn.assign = runnerapi.ErrBackend
	rn.destroy = errors.New("down")
	n, err := w.Tick(context.Background())
	if err != nil || n != 0 || st.restarts != 0 || !reflect.DeepEqual(st.marks, []string{"backend_error"}) {
		t.Fatalf("moved %d err %v restarts %d marks %v calls %q", n, err, st.restarts, st.marks, log.calls)
	}
}

// A pool row has no learner and no restart: a runner error ends it start_failed and the refill makes another.
func TestPoolRowCreateErrorEndsStartFailed(t *testing.T) {
	l := mlease("creating", "")
	l.LearnerID = pgtype.UUID{}
	w, st, rn, log := failWorker(l)
	rn.create = runnerapi.ErrBackend
	_, _ = w.Tick(context.Background())
	if !reflect.DeepEqual(st.fails, []string{"start_failed|backend_error"}) || st.restarts != 0 || len(st.failedEvents) != 0 ||
		!reflect.DeepEqual(log.calls, []string{"create", "fail:start_failed"}) {
		t.Fatalf("fails %v restarts %d calls %q", st.fails, st.restarts, log.calls)
	}
}

// Errors that are not the runner's (storage, a bad bundle, the database) never cost the learner a machine.
func TestAPISideErrorsDoNotFailTheMachine(t *testing.T) {
	w, st, _, log := failWorker(mlease("preparing", "boot"))
	w.Bundles = fakeMachineBundles{err: errors.New("storage down")}
	_, _ = w.Tick(context.Background())
	if len(log.calls) != 0 || st.restarts != 0 || len(st.fails) != 0 || len(st.marks) != 0 {
		t.Fatalf("calls %q restarts %d fails %v", log.calls, st.restarts, st.fails)
	}
}

// A shutdown cancels the call in flight: that is not the machine's fault.
func TestCanceledContextDoesNotFailTheMachine(t *testing.T) {
	w, st, rn, log := failWorker(mlease("preparing", "machine"))
	ctx, cancel := context.WithCancel(context.Background())
	rn.create = context.Canceled
	cancel()
	_, _ = w.Tick(ctx)
	if st.restarts != 0 || len(st.fails) != 0 || len(log.calls) > 1 {
		t.Fatalf("calls %q restarts %d fails %v", log.calls, st.restarts, st.fails)
	}
}

// A stopping row that is gone ends failed only after the destroy, and writes lab.failed once with the reason
// of 3.8 (setup, vm, or other with the queue_timeout detail). A pool row writes none.
func TestStoppingWritesLabFailedAfterDestroy(t *testing.T) {
	for _, tc := range []struct {
		reason, detail, want string
	}{
		{"setup", "setup.sh exited with code 3\nsecret tail", "setup|setup.sh exited with code 3"},
		{"start_failed", "timeout", "vm|timeout"},
		{"lost", "", "vm|"},
		{"queue_timeout", "", "other|queue_timeout"},
	} {
		w, st, _, log := newMachineWorker(mlease("stopping", ""))
		st.end = repo.MachineEnd{Ended: true, LearnerID: muid(4), ItemID: "r/t", State: "failed", EndReason: tc.reason, Detail: tc.detail}
		_, _ = w.Tick(context.Background())
		if !reflect.DeepEqual(log.calls, []string{"destroy", "end"}) || !reflect.DeepEqual(st.failedEvents, []string{tc.want}) || len(st.events) != 0 {
			t.Fatalf("%s: calls %q failed events %v events %v", tc.reason, log.calls, st.failedEvents, st.events)
		}
	}
	// The destroy failed: still stopping, no final write, no event.
	w, st, rn, log := newMachineWorker(mlease("stopping", ""))
	st.end = repo.MachineEnd{Ended: true, LearnerID: muid(4), State: "failed", EndReason: "setup"}
	rn.destroy = errors.New("down")
	_, _ = w.Tick(context.Background())
	if !reflect.DeepEqual(log.calls, []string{"destroy"}) || len(st.failedEvents) != 0 {
		t.Fatalf("calls %q failed events %v", log.calls, st.failedEvents)
	}
	// The row ended by someone else (the guarded end wrote nothing), and a pool row: no event.
	for _, e := range []repo.MachineEnd{{}, {Ended: true, State: "failed", EndReason: "start_failed"}} {
		w, st, _, _ = newMachineWorker(mlease("stopping", ""))
		st.end = e
		_, _ = w.Tick(context.Background())
		if len(st.failedEvents) != 0 {
			t.Fatalf("end %+v wrote %v", e, st.failedEvents)
		}
	}
	// The event detail never exceeds 512 characters.
	if _, d := labFailure("start_failed", strings.Repeat("x", 600)); len(d) != maxEventDetail {
		t.Fatalf("event detail %d", len(d))
	}
}
