package server

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

type fakeSweepStore struct {
	work    repo.ExamSweepWork
	locked  bool
	log     []string
	failOn  string
	outcome string
}

func (f *fakeSweepStore) step(name string) (bool, error) {
	f.log = append(f.log, name)
	if f.failOn == name {
		return false, errors.New("boom")
	}
	return true, nil
}
func (f *fakeSweepStore) PickExamSweep(context.Context, int) (repo.ExamSweepWork, bool, error) {
	f.log = append(f.log, "pick")
	return f.work, f.locked, nil
}
func (f *fakeSweepStore) StartExamClockDue(context.Context, repo.ExamDue) (bool, error) {
	return f.step("clock")
}
func (f *fakeSweepStore) ResumeExamDue(context.Context, repo.ExamDue) (bool, error) {
	return f.step("resume")
}
func (f *fakeSweepStore) SubmitExamDue(context.Context, repo.ExamDue) (bool, error) {
	return f.step("deadline")
}
func (f *fakeSweepStore) OpenExamDefendDue(context.Context, repo.ExamDue) (bool, error) {
	return f.step("defend_open")
}
func (f *fakeSweepStore) CloseExamDefend(context.Context, repo.ExamDue) (bool, error) {
	return f.step("defend")
}
func (f *fakeSweepStore) PublishExam(context.Context, repo.ExamDue) (string, error) {
	_, err := f.step("publish")
	return f.outcome, err
}
func (f *fakeSweepStore) LoseExamDue(context.Context, repo.ExamDue) (bool, error) {
	return f.step("lost")
}

// fakeAccessStore serves the view in v and records into log; onRecord runs inside RecordExamAccess (a hook for races).
type fakeAccessStore struct {
	log      *[]string
	v        repo.ExamAccessView
	missing  bool
	onRecord func()
}

func (f *fakeAccessStore) ExamAccessView(context.Context, pgtype.UUID, pgtype.UUID) (repo.ExamAccessView, bool, error) {
	*f.log = append(*f.log, "view")
	return f.v, !f.missing, nil
}
func (f *fakeAccessStore) LearnerKey(context.Context, pgtype.UUID) (string, error) {
	return "ssh-ed25519 AAAA", nil
}
func (f *fakeAccessStore) RecordExamAccess(_ context.Context, v repo.ExamAccessView, access string) (bool, error) {
	if f.onRecord != nil {
		f.onRecord()
	}
	*f.log = append(*f.log, "record:"+v.State+":"+access)
	return true, nil
}

type accessRunner struct {
	Runner
	log     *[]string
	keysErr error
	discErr error
	onKeys  func(keys []string)
}

func (r accessRunner) SetKeys(_ context.Context, _ string, keys []string) error {
	*r.log = append(*r.log, "keys:"+string(rune('0'+len(keys))))
	if r.onKeys != nil {
		r.onKeys(keys)
	}
	return r.keysErr
}
func (r accessRunner) Disconnect(context.Context, string) error {
	*r.log = append(*r.log, "disconnect")
	return r.discErr
}

func TestAFailedDisconnectStillRecordsTheKeyGone(t *testing.T) {
	var log []string
	acc := &ExamAccess{Store: &fakeAccessStore{log: &log, v: repo.ExamAccessView{State: "paused", Access: "open", RunnerID: "r"}}, Runner: accessRunner{log: &log, discErr: errors.New("down")}}
	if _, err := acc.Sync(context.Background(), repo.ExamDue{}); err == nil {
		t.Fatal("want the disconnect error")
	}
	if want := []string{"view", "keys:0", "disconnect", "record:paused:closed"}; !reflect.DeepEqual(log, want) {
		t.Fatalf("log %v", log)
	}
}

func due(n int) []repo.ExamDue { return make([]repo.ExamDue, n) }

func TestSweepRunsEveryStepInOrder(t *testing.T) {
	st := &fakeSweepStore{locked: true, outcome: "published", work: repo.ExamSweepWork{Start: due(1), Resume: due(1), Deadline: due(2), DefendOpen: due(1), Defend: due(1), Publish: due(1), Lost: due(1)}}
	res, err := (&ExamSweeper{Store: st}).Pass(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"pick", "clock", "resume", "deadline", "deadline", "defend_open", "defend", "publish", "lost"}
	if !reflect.DeepEqual(st.log, want) {
		t.Fatalf("order %v", st.log)
	}
	if res != (ExamSweepResult{Started: 1, Resumed: 1, Submitted: 2, DefendOpened: 1, Closed: 1, Published: 1, Lost: 1}) {
		t.Fatalf("result %+v", res)
	}
}

func TestSweepSkipsWhenAnotherTaskHoldsTheLock(t *testing.T) {
	st := &fakeSweepStore{work: repo.ExamSweepWork{Deadline: due(1)}}
	res, err := (&ExamSweeper{Store: st}).Pass(context.Background())
	if err != nil || !res.Skipped || len(st.log) != 1 {
		t.Fatalf("%+v %v %v", res, err, st.log)
	}
}

func TestSweepFailedRowDoesNotStopTheOthers(t *testing.T) {
	st := &fakeSweepStore{locked: true, failOn: "deadline", work: repo.ExamSweepWork{Deadline: due(1), Defend: due(1)}}
	res, err := (&ExamSweeper{Store: st}).Pass(context.Background())
	if err != nil || res.Submitted != 0 || res.Closed != 1 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestAccessRunsLastAndASlowRunnerDoesNotStarveTheDatabaseSteps(t *testing.T) {
	st := &fakeSweepStore{locked: true, outcome: "published", work: repo.ExamSweepWork{Access: due(1), Deadline: due(1), Defend: due(1), Publish: due(1), Lost: due(1)}}
	var log []string
	acc := &ExamAccess{Store: &fakeAccessStore{log: &log, v: repo.ExamAccessView{State: "paused", Access: "closed", RunnerID: "r"}}, Runner: accessRunner{log: &log}}
	res, err := (&ExamSweeper{Store: st, Access: acc}).Pass(context.Background())
	if err != nil || res.Synced != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if want := []string{"pick", "deadline", "defend", "publish", "lost"}; !reflect.DeepEqual(st.log, want) {
		t.Fatalf("order %v", st.log)
	}
}

func TestAccessFailingRowIsRetriedOnceThenBackedOff(t *testing.T) {
	st := &fakeSweepStore{locked: true, work: repo.ExamSweepWork{Access: due(1)}}
	var log []string
	acc := &ExamAccess{Store: &fakeAccessStore{log: &log, v: repo.ExamAccessView{State: "paused", RunnerID: "r"}}, Runner: accessRunner{log: &log, keysErr: errors.New("down")}}
	sw := &ExamSweeper{Store: st, Access: acc}
	calls := func() int {
		n := 0
		for _, l := range log {
			if l == "keys:0" {
				n++
			}
		}
		return n
	}
	for i, want := range []int{1, 2, 2, 3, 3} { // pass 1 fails and pass 2 retries; pass 3 is held; pass 4 retries and pass 5 is held
		if _, err := sw.Pass(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := calls(); got != want {
			t.Fatalf("pass %d: %d runner calls, want %d", i+1, got, want)
		}
	}
}

func TestAccessSyncReadsStateAgainAndSendsNothingToARunningAttempt(t *testing.T) {
	// The pick said paused; step 2 resumed it, so the re-read says running and open.
	var log []string
	a := &ExamAccess{Store: &fakeAccessStore{log: &log, v: repo.ExamAccessView{State: "running", Access: "open", RunnerID: "r"}}, Runner: accessRunner{log: &log}}
	moved, err := a.Sync(context.Background(), repo.ExamDue{State: "paused", Access: "closed"})
	if err != nil || moved {
		t.Fatalf("%v %v", moved, err)
	}
	if want := []string{"view"}; !reflect.DeepEqual(log, want) {
		t.Fatalf("sent %v", log)
	}
}

func TestAccessSyncSkipsAGoneAttemptAndAMachineWithoutARunner(t *testing.T) {
	var log []string
	a := &ExamAccess{Store: &fakeAccessStore{log: &log, missing: true}, Runner: accessRunner{log: &log}}
	if moved, err := a.Sync(context.Background(), repo.ExamDue{}); err != nil || moved {
		t.Fatalf("%v %v", moved, err)
	}
	a.Store = &fakeAccessStore{log: &log, v: repo.ExamAccessView{State: "paused"}}
	if moved, err := a.Sync(context.Background(), repo.ExamDue{}); err != nil || moved {
		t.Fatalf("%v %v", moved, err)
	}
	for _, l := range log {
		if l != "view" {
			t.Fatalf("sent %v", log)
		}
	}
}

// A close decided on the paused view records on that view; the store (guarded) decides whether it holds.
func TestAccessCloseRecordsOnTheViewItActedOn(t *testing.T) {
	var log []string
	a := &ExamAccess{Store: &fakeAccessStore{log: &log, v: repo.ExamAccessView{State: "paused", Access: "open", RunnerID: "r"}}, Runner: accessRunner{log: &log}}
	if moved, err := a.Sync(context.Background(), repo.ExamDue{}); err != nil || !moved {
		t.Fatalf("%v %v", moved, err)
	}
	if want := []string{"view", "keys:0", "disconnect", "record:paused:closed"}; !reflect.DeepEqual(log, want) {
		t.Fatalf("paused: %v", log)
	}
}

func TestAccessOpensOnlyARunningClosedAttempt(t *testing.T) {
	var log []string
	a := &ExamAccess{Store: &fakeAccessStore{log: &log, v: repo.ExamAccessView{State: "running", Access: "closed", RunnerID: "r"}}, Runner: accessRunner{log: &log}}
	if moved, err := a.Sync(context.Background(), repo.ExamDue{}); err != nil || !moved {
		t.Fatalf("%v %v", moved, err)
	}
	if want := []string{"view", "keys:1", "record:running:open"}; !reflect.DeepEqual(log, want) {
		t.Fatalf("running closed: %v", log)
	}
}

func TestAccessRecordsNothingWhenTheRunnerFails(t *testing.T) {
	var log []string
	a := &ExamAccess{Store: &fakeAccessStore{log: &log, v: repo.ExamAccessView{State: "paused", RunnerID: "r"}}, Runner: accessRunner{log: &log, keysErr: errors.New("down")}}
	if _, err := a.Sync(context.Background(), repo.ExamDue{}); err == nil {
		t.Fatal("no error")
	}
	if want := []string{"view", "keys:0"}; !reflect.DeepEqual(log, want) {
		t.Fatalf("log %v", log)
	}
}

func TestAccessWithoutARunnerDoesNothing(t *testing.T) {
	if _, err := (*ExamAccess)(nil).Sync(context.Background(), repo.ExamDue{}); err != nil {
		t.Fatal(err)
	}
	if _, err := (&ExamAccess{}).Sync(context.Background(), repo.ExamDue{}); err != nil {
		t.Fatal(err)
	}
}
