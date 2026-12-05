package server

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

const (
	idOwned  = "018f0000-0000-7000-8000-000000000001"
	idOrphan = "018f0000-0000-7000-8000-000000000002"
	idOther  = "018f0000-0000-7000-8000-000000000003"
)

type fakeReconcileStore struct {
	locked     bool // the lock is free
	lockHeld   bool // fn is running
	owned      map[string]struct{}
	lost       []repo.LostMachine
	gotPresent []string
	gotAge     time.Duration
	loseCalls  int
	lostIDs    []string // what LostRunnerIDs reports
	gotOnly    []string
	orderLog   *[]string // shared with the runner: "destroy:<id>" and "lose"
	cand, held int
	events     []string
	inLock     []string // what ran while the lock was held
	ownedErr   error
}

func (f *fakeReconcileStore) WithReconcileLock(ctx context.Context, fn func(context.Context) error) (bool, error) {
	if !f.locked {
		return false, nil
	}
	f.lockHeld = true
	defer func() { f.lockHeld = false }()
	return true, fn(ctx)
}
func (f *fakeReconcileStore) OwnedRunnerIDs(context.Context) (map[string]struct{}, error) {
	f.inLock = append(f.inLock, fmt.Sprintf("owned:%v", f.lockHeld))
	return f.owned, f.ownedErr
}
func (f *fakeReconcileStore) CountLostCandidates(context.Context, []string, time.Duration) (int, int, error) {
	return f.cand, f.held, nil
}
func (f *fakeReconcileStore) LostRunnerIDs(context.Context, []string, time.Duration) ([]string, error) {
	return f.lostIDs, nil
}
func (f *fakeReconcileStore) LoseMachines(_ context.Context, present []string, age time.Duration, only []string) ([]repo.LostMachine, error) {
	f.loseCalls++
	f.gotPresent, f.gotAge, f.gotOnly = present, age, only
	if f.orderLog != nil {
		*f.orderLog = append(*f.orderLog, "lose")
	}
	return f.lost, nil
}
func (f *fakeReconcileStore) RecordLabFailed(_ context.Context, _ pgtype.UUID, item, reason, detail string) error {
	f.events = append(f.events, fmt.Sprintf("%s|%s|%s|lockHeld=%v", item, reason, detail, f.lockHeld))
	return nil
}

type fakeListRunner struct {
	*fakeMachineRunner
	list       []runnerapi.Machine
	listErr    error
	destroyed  []string
	destroyErr map[string]error
	orderLog   *[]string
}

func (f *fakeListRunner) List(context.Context) ([]runnerapi.Machine, error) { return f.list, f.listErr }
func (f *fakeListRunner) Destroy(_ context.Context, id string) error {
	f.destroyed = append(f.destroyed, id)
	if f.orderLog != nil {
		*f.orderLog = append(*f.orderLog, "destroy:"+id)
	}
	return f.destroyErr[id]
}

func newReconciler(owned []string, listed ...string) (*Reconciler, *fakeReconcileStore, *fakeListRunner) {
	st := &fakeReconcileStore{locked: true, owned: map[string]struct{}{}}
	for _, o := range owned {
		st.owned[o] = struct{}{}
	}
	rn := &fakeListRunner{fakeMachineRunner: &fakeMachineRunner{log: &machineLog{}}, destroyErr: map[string]error{}}
	for _, id := range listed {
		rn.list = append(rn.list, runnerapi.Machine{ID: id, InstanceID: "i-" + id[len(id)-1:], Kind: "lab"})
	}
	return &Reconciler{Store: st, Runner: rn}, st, rn
}

func TestReconcileDestroysOnlyOrphans(t *testing.T) {
	r, st, rn := newReconciler([]string{idOwned}, idOwned, idOrphan, idOther)
	res, err := r.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{idOrphan, idOther}; !reflect.DeepEqual(rn.destroyed, want) {
		t.Fatalf("destroyed %v, want %v", rn.destroyed, want)
	}
	if res.Destroyed != 2 || res.Skipped {
		t.Fatalf("result %+v", res)
	}
	got := append([]string(nil), st.gotPresent...)
	sort.Strings(got)
	if want := []string{idOwned, idOrphan, idOther}; !reflect.DeepEqual(got, want) {
		t.Fatalf("present %v", got)
	}
}

func TestReconcileLeavesAnOwnedInstanceAlone(t *testing.T) {
	r, _, rn := newReconciler([]string{idOwned}, idOwned)
	if _, err := r.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rn.destroyed) != 0 {
		t.Fatalf("destroyed an owned instance: %v", rn.destroyed)
	}
}

func TestReconcileMatchesTheRunnerIDExactly(t *testing.T) {
	// A row for a different machine, or the same id in upper case, does not own the instance.
	r, _, rn := newReconciler([]string{idOther}, idOrphan)
	if _, err := r.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rn.destroyed, []string{idOrphan}) {
		t.Fatalf("destroyed %v", rn.destroyed)
	}
	// An id that is not a canonical UUID is never destroyed: the runner would refuse it and nothing says it is ours.
	r, _, rn = newReconciler(nil, "018F0000-0000-7000-8000-000000000002", "not-an-id")
	if _, err := r.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rn.destroyed) != 0 {
		t.Fatalf("destroyed %v", rn.destroyed)
	}
}

func TestReconcileListFailureDoesNothing(t *testing.T) {
	r, st, rn := newReconciler(nil, idOrphan)
	rn.listErr = fmt.Errorf("%w: down", runnerapi.ErrUnavailable)
	st.lost = []repo.LostMachine{{ItemID: "a/b"}}
	res, err := r.Reconcile(context.Background())
	if !errors.Is(err, runnerapi.ErrUnavailable) {
		t.Fatalf("err %v", err)
	}
	if len(rn.destroyed) != 0 || st.loseCalls != 0 || len(st.events) != 0 || res.Lost != 0 {
		t.Fatalf("did something: destroyed %v lose %d events %v", rn.destroyed, st.loseCalls, st.events)
	}
}

func TestReconcileSkipsWhenTheLockIsTaken(t *testing.T) {
	r, st, rn := newReconciler(nil, idOrphan)
	st.locked = false
	res, err := r.Reconcile(context.Background())
	if err != nil || !res.Skipped {
		t.Fatalf("res %+v err %v", res, err)
	}
	if len(rn.destroyed) != 0 || st.loseCalls != 0 || len(st.inLock) != 0 {
		t.Fatal("worked without the lock")
	}
}

func TestReconcileLosesAfterTwoMinutesAndWritesTheEventAfterTheLock(t *testing.T) {
	r, st, _ := newReconciler([]string{idOwned}, idOwned)
	learner := pgtype.UUID{Bytes: [16]byte{1}, Valid: true}
	exam := pgtype.UUID{Bytes: [16]byte{2}, Valid: true}
	st.lost = []repo.LostMachine{{LearnerID: learner, ItemID: "support-l1/c"}, {ItemID: "pool"}, {LearnerID: learner, AttemptID: exam}}
	res, err := r.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.gotAge != 2*time.Minute {
		t.Fatalf("a row is lost only after %v", st.gotAge)
	}
	if res.Lost != 3 {
		t.Fatalf("lost %d", res.Lost)
	}
	// Only the learner's lab row has a lab.failed (an exam machine has none, a pool row no learner), reason vm, written outside the class 4 lock (R16).
	if want := []string{"support-l1/c|vm|instance_missing|lockHeld=false"}; !reflect.DeepEqual(st.events, want) {
		t.Fatalf("events %v", st.events)
	}
}

func TestReconcileReadsOwnershipInsideTheLockAfterTheList(t *testing.T) {
	r, st, _ := newReconciler(nil, idOrphan)
	if _, err := r.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(st.inLock, []string{"owned:true"}) {
		t.Fatalf("%v", st.inLock)
	}
}

func TestReconcileKeepsGoingAfterAFailedDestroy(t *testing.T) {
	r, _, rn := newReconciler(nil, idOrphan, idOther)
	rn.destroyErr[idOrphan] = fmt.Errorf("%w: busy", runnerapi.ErrBackend)
	res, err := r.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rn.destroyed) != 2 || res.Destroyed != 1 {
		t.Fatalf("destroyed %v res %+v", rn.destroyed, res)
	}
}

func TestParseReconcile(t *testing.T) {
	get := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if d, err := ParseReconcile(get(nil)); err != nil || d != 60*time.Second {
		t.Fatalf("%v %v", d, err)
	}
	if d, err := ParseReconcile(get(map[string]string{"DOJO_RUNNER_RECONCILE_SECONDS": "5"})); err != nil || d != 5*time.Second {
		t.Fatalf("%v %v", d, err)
	}
	for _, bad := range []string{"0", "-1", "x", "99999"} {
		if _, err := ParseReconcile(get(map[string]string{"DOJO_RUNNER_RECONCILE_SECONDS": bad})); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestMassLossGuard(t *testing.T) {
	for _, tc := range []struct {
		name               string
		listed, cand, held int
		block              bool
	}{
		{"nothing to lose", 5, 0, 5, false},
		{"one lost of one", 1, 1, 2, false},
		{"one lost, list fine", 4, 1, 5, false},
		{"empty list with candidates", 0, 1, 1, true},
		{"empty list, no candidates", 0, 0, 0, false},
		{"three of ten", 7, 3, 10, false},
		{"four of ten: over the bound", 6, 4, 10, true},
		{"two of four: exactly half", 2, 2, 4, false},
		{"three of five: over half", 2, 3, 5, true},
		{"two of three: over half", 1, 2, 3, true},
	} {
		if got := massLoss(tc.listed, tc.cand, tc.held); got != tc.block {
			t.Errorf("%s: massLoss(%d,%d,%d) = %v, want %v", tc.name, tc.listed, tc.cand, tc.held, got, tc.block)
		}
	}
}

func TestReconcileHoldsBackLostMarkingOnAMassLoss(t *testing.T) {
	for _, tc := range []struct {
		name       string
		listed     []string
		cand, held int
	}{
		{"empty list", nil, 2, 2},
		{"over the bound", []string{idOwned}, 4, 20},
		{"over half", []string{idOwned}, 3, 5},
	} {
		r, st, rn := newReconciler([]string{idOwned}, tc.listed...)
		rn.list = append(rn.list, runnerapi.Machine{ID: idOrphan})
		if tc.listed == nil {
			rn.list = nil
		}
		st.cand, st.held = tc.cand, tc.held
		res, err := r.Reconcile(context.Background())
		if err != nil || !res.Blocked || st.loseCalls != 0 || len(st.events) != 0 {
			t.Fatalf("%s: res %+v err %v lose %d events %v", tc.name, res, err, st.loseCalls, st.events)
		}
		if tc.listed != nil && !reflect.DeepEqual(rn.destroyed, []string{idOrphan}) {
			t.Fatalf("%s: orphan destruction must go on: %v", tc.name, rn.destroyed)
		}
	}
}

func TestReconcileLosesBelowTheThresholds(t *testing.T) {
	r, st, _ := newReconciler([]string{idOwned}, idOwned)
	st.cand, st.held = 3, 10
	st.lost = []repo.LostMachine{{ItemID: "a"}, {ItemID: "b"}, {ItemID: "c"}}
	res, err := r.Reconcile(context.Background())
	if err != nil || res.Blocked || st.loseCalls != 1 || res.Lost != 3 {
		t.Fatalf("res %+v err %v lose %d", res, err, st.loseCalls)
	}
}

// A lost row's machine is destroyed by runner id before the row is marked, so the network and volume the dead
// container left are freed while the row still owns the id (#312).
func TestReconcileDestroysALostMachineBeforeMarkingIt(t *testing.T) {
	r, st, rn := newReconciler([]string{idOwned}, idOwned)
	var order []string
	st.orderLog, rn.orderLog = &order, &order
	st.cand, st.held = 2, 10
	st.lostIDs = []string{idOther, idOrphan}
	st.lost = []repo.LostMachine{{ItemID: "a"}, {ItemID: "b"}}
	res, err := r.Reconcile(context.Background())
	if err != nil || res.Lost != 2 || res.Destroyed != 0 {
		t.Fatalf("res %+v err %v", res, err)
	}
	if want := []string{"destroy:" + idOther, "destroy:" + idOrphan, "lose"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("order %v, want %v", order, want)
	}
	if !reflect.DeepEqual(st.gotOnly, []string{idOther, idOrphan}) {
		t.Fatalf("marked %v", st.gotOnly)
	}
}

// A destroy that fails keeps its row held for the next pass; the others still go.
func TestReconcileKeepsALostRowWhoseDestroyFailed(t *testing.T) {
	r, st, rn := newReconciler([]string{idOwned}, idOwned)
	st.cand, st.held = 2, 10
	st.lostIDs = []string{idOther, idOrphan}
	rn.destroyErr[idOther] = fmt.Errorf("%w: busy", runnerapi.ErrBackend)
	if _, err := r.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rn.destroyed) != 2 || !reflect.DeepEqual(st.gotOnly, []string{idOrphan}) {
		t.Fatalf("destroyed %v marked %v", rn.destroyed, st.gotOnly)
	}
}

// A blocked pass destroys no lost machine, since it marks none.
func TestReconcileBlockedPassDestroysNoLostMachine(t *testing.T) {
	r, st, rn := newReconciler([]string{idOwned}, idOwned)
	st.cand, st.held = 4, 20
	st.lostIDs = []string{idOther, idOrphan}
	res, err := r.Reconcile(context.Background())
	if err != nil || !res.Blocked {
		t.Fatalf("res %+v err %v", res, err)
	}
	if len(rn.destroyed) != 0 || st.loseCalls != 0 {
		t.Fatalf("destroyed %v lose %d", rn.destroyed, st.loseCalls)
	}
}
