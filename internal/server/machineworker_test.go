package server

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/catalog"
	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

type machineLog struct{ calls []string }

func (m *machineLog) add(s string) { m.calls = append(m.calls, s) }

type fakeMachineStore struct {
	log       *machineLog
	leases    []repo.MachineLease
	moves     []repo.MachineMove
	advance   bool // what AdvanceMachine reports
	end       repo.MachineEnd
	key       string
	events    []string
	leaseNs   []int
	logLease  bool
	sha       string // overrides the bundle hash ItemBundle reports
	examRef   repo.ExamBundleRef
	examErr   error
	detach    bool // what DetachExam reports
	detachErr error
	writeErrs map[string]error // ctx.Err() each write saw, by call name
	failRec                    // failure writes, see machinefail_test.go
}

func (f *fakeMachineStore) LeaseMachines(_ context.Context, n int) ([]repo.MachineLease, error) {
	f.leaseNs = append(f.leaseNs, n)
	if f.logLease {
		f.log.add("lease")
	}
	n = min(n, len(f.leases))
	out := f.leases[:n]
	f.leases = f.leases[n:]
	return out, nil
}
func (f *fakeMachineStore) AdvanceMachine(_ context.Context, m repo.MachineMove) (bool, error) {
	f.log.add("advance:" + m.State + "/" + m.Step)
	f.moves = append(f.moves, m)
	return f.advance, nil
}
func (f *fakeMachineStore) sawCtx(ctx context.Context, name string) {
	if f.writeErrs == nil {
		f.writeErrs = map[string]error{}
	}
	f.writeErrs[name] = ctx.Err()
}
func (f *fakeMachineStore) LoseCheckingMachine(ctx context.Context, _ repo.MachineLease) (bool, error) {
	f.log.add("lost")
	f.sawCtx(ctx, "lost")
	return true, nil
}
func (f *fakeMachineStore) EndMachine(ctx context.Context, _ repo.MachineLease) (repo.MachineEnd, error) {
	f.log.add("end")
	f.sawCtx(ctx, "end")
	return f.end, nil
}
func (f *fakeMachineStore) DetachExam(ctx context.Context, _ repo.MachineLease) (bool, error) {
	f.log.add("detached")
	f.sawCtx(ctx, "detached")
	return f.detach, f.detachErr
}
func (f *fakeMachineStore) ItemBundle(context.Context, pgtype.UUID, string) (repo.MachineBundle, error) {
	if f.sha != "" {
		return repo.MachineBundle{Key: "k", SHA256: f.sha}, nil
	}
	return repo.MachineBundle{Key: "k", SHA256: machineTestBundle.SHA256}, nil
}
func (f *fakeMachineStore) ExamBundle(context.Context, pgtype.UUID) (repo.ExamBundleRef, error) {
	return f.examRef, f.examErr
}
func (f *fakeMachineStore) LearnerKey(context.Context, pgtype.UUID) (string, error) {
	return f.key, nil
}
func (f *fakeMachineStore) RecordLabEvent(_ context.Context, _ pgtype.UUID, typ, item string) error {
	f.events = append(f.events, typ+" "+item)
	return nil
}

type fakeMachineRunner struct {
	log      *machineLog
	exit     int
	destroy  error
	detach   error
	slow     time.Duration // how long Detach and Destroy take
	keysSent [][]string
	kinds    []string
}

func (f *fakeMachineRunner) Health(context.Context) (runnerapi.Health, error) {
	return runnerapi.Health{}, nil
}
func (f *fakeMachineRunner) List(context.Context) ([]runnerapi.Machine, error) { return nil, nil }
func (f *fakeMachineRunner) Create(_ context.Context, id, kind string) (runnerapi.Instance, error) {
	f.log.add("create")
	f.kinds = append(f.kinds, kind)
	return runnerapi.Instance{ID: id, InstanceID: "inst-1", PrivateIP: "10.213.0.2"}, nil
}
func (f *fakeMachineRunner) Assign(_ context.Context, _ string, o runnerapi.Owner) error {
	f.log.add("assign:" + o.ItemID + o.AttemptID)
	return nil
}
func (f *fakeMachineRunner) Setup(_ context.Context, _ string, script []byte) (runnerapi.ExecResult, error) {
	f.log.add("setup:" + strings.TrimSpace(string(script)))
	return runnerapi.ExecResult{ExitCode: f.exit}, nil
}
func (f *fakeMachineRunner) SetKeys(_ context.Context, _ string, keys []string) error {
	f.log.add("keys")
	f.keysSent = append(f.keysSent, keys)
	return nil
}
func (f *fakeMachineRunner) Sessions(context.Context) ([]runnerapi.Session, error) { return nil, nil }
func (f *fakeMachineRunner) Terminal(context.Context, string, int, int) (*websocket.Conn, error) {
	return nil, runnerapi.ErrUnavailable
}
func (f *fakeMachineRunner) Destroy(context.Context, string) error {
	time.Sleep(f.slow)
	f.log.add("destroy")
	return f.destroy
}
func (f *fakeMachineRunner) Detach(context.Context, string) (runnerapi.Disk, error) {
	time.Sleep(f.slow)
	f.log.add("detach")
	return runnerapi.Disk{}, f.detach
}
func (f *fakeMachineRunner) Disconnect(context.Context, string) error {
	f.log.add("disconnect")
	return nil
}
func (f *fakeMachineRunner) DeleteDisk(context.Context, string) error { return nil }
func (f *fakeMachineRunner) CheckDisk(context.Context, string, []byte) ([]byte, error) {
	return nil, runnerapi.ErrUnavailable
}
func (f *fakeMachineRunner) ListDisks(context.Context) ([]runnerapi.Disk, error) {
	return nil, nil
}

type fakeMachineBundles struct {
	max  *int64
	data []byte
	err  error
}

func (f fakeMachineBundles) Get(_ context.Context, _ string, max int64) ([]byte, error) {
	if f.max != nil {
		*f.max = max
	}
	if f.err != nil {
		return nil, f.err
	}
	if f.data != nil {
		return f.data, nil
	}
	return machineTestBundle.Data, nil
}

var machineTestBundle = func() *catalog.Bundle {
	tree := fstest.MapFS{
		"r/t/ticket.yaml": {Data: []byte("id: r/t\ntitle: T\nrole: r\norder: 1\nest_minutes: 5\ntags: [a]\nbrief: b\nhints: [h]\n")},
		"r/t/setup.sh":    {Data: []byte("#!/bin/sh\necho SETUP\n")},
		"r/t/check.sh":    {Data: []byte("#!/bin/sh\nexit 0\n")},
	}
	b, err := catalog.BuildBundle(tree, "r/t")
	if err != nil {
		panic(err)
	}
	return b
}()

func muid(b byte) pgtype.UUID { return pgtype.UUID{Bytes: [16]byte{15: b}, Valid: true} }

func mlease(state, step string) repo.MachineLease {
	return repo.MachineLease{ID: muid(1), RunnerID: muid(2), OrgID: muid(3), LearnerID: muid(4), ItemID: "r/t", State: state, Step: step}
}

func newMachineWorker(l repo.MachineLease) (*MachineWorker, *fakeMachineStore, *fakeMachineRunner, *machineLog) {
	log := &machineLog{}
	st := &fakeMachineStore{log: log, leases: []repo.MachineLease{l}, advance: true}
	rn := &fakeMachineRunner{log: log}
	return &MachineWorker{Store: st, Runner: rn, Bundles: fakeMachineBundles{}, Batch: 4}, st, rn, log
}

// The four steps run in order, one per tick, each calling the runner as the design says.
func TestMachineWorkerStepOrder(t *testing.T) {
	for _, tc := range []struct {
		step string
		want []string
	}{
		{"", []string{"advance:preparing/machine"}},
		{"machine", []string{"create", "advance:preparing/boot"}},
		{"boot", []string{"assign:r/t", "setup:#!/bin/sh\necho SETUP", "advance:preparing/setup"}},
		{"setup", []string{"keys", "advance:ready/key"}},
	} {
		w, st, _, log := newMachineWorker(mlease("preparing", tc.step))
		st.key = "ssh-ed25519 AAAA"
		if n, err := w.Tick(context.Background()); err != nil || n != 1 {
			t.Fatalf("%q: %d %v", tc.step, n, err)
		}
		if !reflect.DeepEqual(log.calls, tc.want) {
			t.Fatalf("%q: calls %q, want %q", tc.step, log.calls, tc.want)
		}
	}
}

func TestMachineWorkerBootStoresInstance(t *testing.T) {
	w, st, _, _ := newMachineWorker(mlease("preparing", "machine"))
	_, _ = w.Tick(context.Background())
	if m := st.moves[0]; m.InstanceID != "inst-1" || m.PrivateIP != "10.213.0.2" {
		t.Fatalf("move %+v", m)
	}
}

func TestMachineWorkerReadyWritesLabStartedOnce(t *testing.T) {
	w, st, rn, _ := newMachineWorker(mlease("preparing", "setup"))
	st.key = "ssh-ed25519 AAAA"
	_, _ = w.Tick(context.Background())
	if !reflect.DeepEqual(st.events, []string{"lab.started r/t"}) || !st.moves[0].KeyAuthorized ||
		!reflect.DeepEqual(rn.keysSent, [][]string{{"ssh-ed25519 AAAA"}}) {
		t.Fatalf("events %v moves %+v keys %v", st.events, st.moves, rn.keysSent)
	}
	// The guarded write lost to a concurrent change: no event.
	w, st, _, _ = newMachineWorker(mlease("preparing", "setup"))
	st.advance = false
	_, _ = w.Tick(context.Background())
	if len(st.events) != 0 {
		t.Fatalf("event written for a write that did not land: %v", st.events)
	}
}

func TestMachineWorkerNoKeySkipsTheKey(t *testing.T) {
	w, st, rn, _ := newMachineWorker(mlease("preparing", "setup"))
	_, _ = w.Tick(context.Background())
	if st.moves[0].KeyAuthorized || !reflect.DeepEqual(rn.keysSent, [][]string{{}}) || st.moves[0].State != "ready" {
		t.Fatalf("moves %+v keys %v", st.moves, rn.keysSent)
	}
}

func TestMachineWorkerPoolRowGoesWarm(t *testing.T) {
	l := mlease("creating", "")
	l.LearnerID = pgtype.UUID{}
	w, st, _, log := newMachineWorker(l)
	_, _ = w.Tick(context.Background())
	if !reflect.DeepEqual(log.calls, []string{"create", "advance:warm/"}) || len(st.events) != 0 {
		t.Fatalf("calls %q events %v", log.calls, st.events)
	}
}

func TestMachineWorkerStoppingDestroysThenEnds(t *testing.T) {
	w, st, _, log := newMachineWorker(mlease("stopping", ""))
	st.end = repo.MachineEnd{Ended: true, LearnerID: muid(4), ItemID: "r/t", State: "destroyed"}
	_, _ = w.Tick(context.Background())
	if !reflect.DeepEqual(log.calls, []string{"destroy", "end"}) || !reflect.DeepEqual(st.events, []string{"lab.stopped r/t"}) {
		t.Fatalf("calls %q events %v", log.calls, st.events)
	}
	// A failed destroy leaves the row stopping: no final write, no event.
	w, st, rn, log := newMachineWorker(mlease("stopping", ""))
	rn.destroy = errors.New("down")
	if n, _ := w.Tick(context.Background()); n != 0 || !reflect.DeepEqual(log.calls, []string{"destroy"}) || len(st.events) != 0 {
		t.Fatalf("calls %q events %v", log.calls, st.events)
	}
	// A pool row ending destroyed has no learner: no event. A failed final state has no lab.stopped.
	for _, e := range []repo.MachineEnd{{Ended: true, State: "destroyed"}, {Ended: true, LearnerID: muid(4), ItemID: "r/t", State: "failed"}} {
		w, st, _, _ = newMachineWorker(mlease("stopping", ""))
		st.end = e
		_, _ = w.Tick(context.Background())
		if len(st.events) != 0 {
			t.Fatalf("end %+v wrote %v", e, st.events)
		}
	}
}

func TestParseMachine(t *testing.T) {
	every, batch, err := ParseMachine(envOf(nil))
	if err != nil || every.Seconds() != 1 || batch != 4 {
		t.Fatalf("%v %d %v", every, batch, err)
	}
	if _, _, err := ParseMachine(envOf(map[string]string{"DOJO_MACHINE_BATCH": "0"})); err == nil {
		t.Fatal("batch 0 accepted")
	}
}

// The bundle is read under the catalog cap, and a bundle that is too large, unreadable or whose hash is not the
// catalog's never reaches the machine: no assign, no setup, no row write.
func TestMachineWorkerBundleChecks(t *testing.T) {
	for _, tc := range []struct {
		name string
		sha  string
		b    fakeMachineBundles
	}{
		{"too large", "", fakeMachineBundles{err: errors.New("storage: object too large")}},
		{"sha mismatch", strings.Repeat("0", 64), fakeMachineBundles{}},
		{"not a bundle", "", fakeMachineBundles{data: []byte("junk")}},
	} {
		var max int64
		tc.b.max = &max
		w, st, _, log := newMachineWorker(mlease("preparing", "boot"))
		st.sha, w.Bundles = tc.sha, tc.b
		if n, _ := w.Tick(context.Background()); n != 0 || len(st.moves) != 0 || len(log.calls) != 0 {
			t.Fatalf("%s: moved %d, moves %+v, runner calls %q", tc.name, n, st.moves, log.calls)
		}
		if max != catalog.MaxBundleBytes {
			t.Fatalf("%s: read under a cap of %d, want %d", tc.name, max, catalog.MaxBundleBytes)
		}
	}
}

// Each row is leased right before it is worked, one at a time, so a slow call on one row cannot run the
// lease of the next out; nothing is leased once the queue is empty.
func TestMachineWorkerLeasesOneRowPerStep(t *testing.T) {
	w, st, _, log := newMachineWorker(mlease("preparing", ""))
	st.leases = []repo.MachineLease{mlease("preparing", ""), mlease("preparing", ""), mlease("preparing", "")}
	st.logLease = true
	if n, err := w.Tick(context.Background()); err != nil || n != 3 {
		t.Fatalf("%d %v", n, err)
	}
	want := []string{"lease", "advance:preparing/machine", "lease", "advance:preparing/machine", "lease", "advance:preparing/machine", "lease"}
	if !reflect.DeepEqual(log.calls, want) {
		t.Fatalf("calls %q, want %q", log.calls, want)
	}
	for _, n := range st.leaseNs {
		if n != 1 {
			t.Fatalf("leased %d at once: %v", n, st.leaseNs)
		}
	}
}

// The evidence step (R71): the runner detaches, then one write records it; a gone machine and a failure write nothing.
func TestMachineWorkerCheckingDetachesThenRecords(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		want    []string
		moved   int
		wantErr bool
	}{
		{"detached", nil, []string{"detach", "detached"}, 1, false},
		{"gone ends lost", runnerapi.ErrNotFound, []string{"detach", "destroy", "lost"}, 1, false},
		{"runner down", runnerapi.ErrUnavailable, []string{"detach"}, 0, true},
	} {
		w, st, rn, log, _ := newExamWorker(t, examLease("checking", ""))
		st.detach, rn.detach = true, tc.err
		n, err := w.Tick(context.Background())
		if err != nil || n != tc.moved {
			t.Fatalf("%s: %d %v", tc.name, n, err)
		}
		if !reflect.DeepEqual(log.calls, tc.want) {
			t.Fatalf("%s: calls %q, want %q", tc.name, log.calls, tc.want)
		}
	}
}

func TestMachineWorkerCheckingWriteFailureKeepsTheLease(t *testing.T) {
	w, st, _, log, _ := newExamWorker(t, examLease("checking", ""))
	st.detachErr = errors.New("db down")
	if n, err := w.Tick(context.Background()); err != nil || n != 0 {
		t.Fatalf("%d %v", n, err)
	}
	if !reflect.DeepEqual(log.calls, []string{"detach", "detached"}) {
		t.Fatalf("calls %q", log.calls)
	}
}

// A runner call may take most of its bound; the write that records it gets a bound of its own (the step's, made
// before the call, would be spent). Detach and Destroy take longer than machineWriteTimeout here, in fake time.
func TestMachineWorkerWritesAfterASlowRunnerCall(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lease repo.MachineLease
		det   error
		write string
	}{
		{"detach", examLease("checking", ""), nil, "detached"},
		{"stop", examLease("stopping", ""), nil, "end"},
		{"gone destroy", examLease("checking", ""), runnerapi.ErrNotFound, "lost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, st, rn, _, _ := newExamWorker(t, tc.lease)
				st.detach, rn.detach, rn.slow = true, tc.det, 2*machineWriteTimeout
				st.end = repo.MachineEnd{Ended: true, State: "destroyed"}
				if n, err := w.Tick(context.Background()); err != nil || n != 1 {
					t.Fatalf("tick %d %v", n, err)
				}
				if err, ok := st.writeErrs[tc.write]; !ok || err != nil {
					t.Fatalf("write %q saw ctx error %v (called %v)", tc.write, err, ok)
				}
			})
		})
	}
}
