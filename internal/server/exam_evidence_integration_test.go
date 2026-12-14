//go:build integration

package server_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

// Submit to checking, the evidence step, the scoring claim and the loss of a submitted attempt (design 3.14, PR 10:
// R71, R78, R79). Workers run in the test process under their own application names.

// detachedDisk gives a submitted attempt the teardown row of a disk that is already detached (the state the scoring
// worker waits for).
func detachedDisk(t *testing.T, attempt string) {
	t.Helper()
	ckCleanup(t)
	asOwner(t, "INSERT INTO teardown_jobs (kind, resource_id, attempt_id, detached_at) VALUES ('disk', 'ck-it-"+attempt+"', '"+attempt+"', now())")
}

type evidenceRunner struct {
	server.Runner
	mu       sync.Mutex
	err      error
	onDetach func(id string)
	ids      []string
	bounded  bool
	freed    []string // runner ids Destroy was asked to free
}

func (r *evidenceRunner) Destroy(_ context.Context, id string) error {
	r.mu.Lock()
	r.freed = append(r.freed, id)
	r.mu.Unlock()
	return nil
}

func (r *evidenceRunner) List(context.Context) ([]runnerapi.Machine, error) { return nil, nil }

func (r *evidenceRunner) Detach(ctx context.Context, id string) (runnerapi.Disk, error) {
	r.mu.Lock()
	r.ids = append(r.ids, id)
	_, r.bounded = ctx.Deadline()
	hook, err := r.onDetach, r.err
	r.mu.Unlock()
	if hook != nil {
		hook(id)
	}
	return runnerapi.Disk{ID: id, DetachedAt: time.Now()}, err
}

func (r *evidenceRunner) set(err error) { r.mu.Lock(); r.err = err; r.mu.Unlock() }

func evidenceWorker(t *testing.T, rn server.Runner) (*server.MachineWorker, *repo.Store) {
	t.Helper()
	store, err := repo.Open(context.Background(), apiDBURL(t)+"&application_name=pr10-machine")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return &server.MachineWorker{Store: store, Runner: rn, Batch: 4}, store
}

func evUUID(t *testing.T, s string) pgtype.UUID {
	t.Helper()
	var id pgtype.UUID
	if err := id.Scan(s); err != nil {
		t.Fatal(err)
	}
	return id
}

func learnerOf(t *testing.T, gh string) pgtype.UUID {
	t.Helper()
	return evUUID(t, dbq(t, "SELECT id FROM learners WHERE github_id = "+gh))
}

// submittedExam readies and submits ada's attempt through the store and returns the attempt, machine and runner ids.
func submittedExam(t *testing.T) (attempt, machine, runner string, store *repo.Store) {
	t.Helper()
	ada := examUsers(t, "ada")["ada"]
	ckCleanup(t)
	_, store = sweeperWith(t, &accessRunner{})
	attempt, machine, runner = readyExam(t, ada, 60)
	running(t, attempt, 600, 3600)
	if err := store.SubmitExam(context.Background(), learnerOf(t, "1001")); err != nil {
		t.Fatalf("submit: %v", err)
	}
	return attempt, machine, runner, store
}

func TestSubmitMovesTheMachineToCheckingAndWritesTheTeardownRow(t *testing.T) {
	us := examUsers(t, "ada", "bob", "cy")
	ckCleanup(t)
	asOwner(t, "UPDATE system_flags SET value = '5'::jsonb WHERE key = 'max_exam_machines'")
	s, store := sweeperWith(t, &accessRunner{})
	adaA, adaM, adaR := readyExam(t, us["ada"], 60)
	bobA, bobM, bobR := readyExam(t, us["bob"], 60)
	cyA, cyM, _ := readyExam(t, us["cy"], 60)
	running(t, adaA, 600, 3600)
	running(t, bobA, 600, 3600)
	asOwner(t, "UPDATE machines SET state = 'paused' WHERE id = '"+cyM+"'")
	asOwner(t, "UPDATE exam_attempts SET state = 'running', started_at = now() - interval '10 minutes', deadline = now() + interval '1 hour' WHERE id = '"+cyA+"'")

	if err := store.SubmitExam(context.Background(), learnerOf(t, "1001")); err != nil {
		t.Fatalf("submit: %v", err)
	}
	asOwner(t, "UPDATE exam_attempts SET deadline = now() - interval '1 second' WHERE id = '"+bobA+"'")
	if res := sweep(t, s); res.Submitted != 1 {
		t.Fatalf("deadline submit: %+v", res)
	}
	if err := store.SubmitExam(context.Background(), learnerOf(t, "1003")); err != nil {
		t.Fatalf("submit paused: %v", err)
	}
	for _, c := range []struct{ machine, attempt, runner string }{{adaM, adaA, adaR}, {bobM, bobA, bobR}} {
		if got := dbq(t, "SELECT state||'|'||coalesce(end_reason, '-')||'|'||(lease_until IS NULL) FROM machines WHERE id = '"+c.machine+"'"); got != "checking|-|true" {
			t.Errorf("machine %s: %s", c.machine, got)
		}
		if got := dbq(t, "SELECT kind||'|'||resource_id||'|'||attempt_id||'|'||(detached_at IS NULL)||'|'||tries FROM teardown_jobs WHERE attempt_id = '"+c.attempt+"'"); got != "disk|"+c.runner+"|"+c.attempt+"|true|0" {
			t.Errorf("teardown row of %s: %s", c.attempt, got)
		}
	}
	if got := dbq(t, "SELECT state FROM machines WHERE id = '"+cyM+"'"); got != "checking" {
		t.Errorf("paused machine: %s", got)
	}
	if got := dbq(t, "SELECT count(*) FROM exam_defense WHERE attempt_id IN ('"+adaA+"', '"+bobA+"', '"+cyA+"')"); got != "0" {
		t.Errorf("a submit writes no defend rows (R81): %s", got)
	}
	// A repeat inserts nothing and the claim of the scorer finds no detached disk yet.
	if err := store.SubmitExam(context.Background(), learnerOf(t, "1001")); !errors.Is(err, repo.ErrExamNotRunning) {
		t.Fatalf("second submit: %v", err)
	}
	if got := dbq(t, "SELECT count(*) FROM teardown_jobs WHERE attempt_id IN ('"+adaA+"', '"+bobA+"', '"+cyA+"') AND detached_at IS NULL"); got != "3" {
		t.Errorf("open rows: %s", got)
	}
}

// A deadline submit after the machine was already gone inserts no row (R78).
func TestSubmitOfAGoneMachineInsertsNoRow(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	ckCleanup(t)
	s, _ := sweeperWith(t, &accessRunner{})
	attempt, machine, _ := readyExam(t, ada, 60)
	running(t, attempt, 3600, -10)
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'expired' WHERE id = '"+machine+"'")
	if res := sweep(t, s); res.Submitted != 1 {
		t.Fatalf("pass: %+v", res)
	}
	if got := dbq(t, "SELECT count(*) FROM teardown_jobs WHERE attempt_id = '"+attempt+"'"); got != "0" {
		t.Fatalf("rows: %s", got)
	}
	// Step 7 then moves the submitted attempt to lost and keeps submitted_at.
	if res := sweep(t, s); res.Lost != 1 {
		t.Fatalf("second pass: %+v", res)
	}
	if got := dbq(t, "SELECT state||'|'||(submitted_at IS NOT NULL)||'|'||(lost_at IS NOT NULL)||'|'||access FROM exam_attempts WHERE id = '"+attempt+"'"); got != "lost|true|true|closed" {
		t.Fatalf("attempt: %s", got)
	}
	if res := sweep(t, s); res.Lost != 0 {
		t.Fatalf("lost twice: %+v", res)
	}
}

// R71: the row is there before the runner is asked to detach, so PR 9's orphan sweep can never adopt a live disk.
func TestTheTeardownRowExistsBeforeTheRunnerDetaches(t *testing.T) {
	attempt, machine, runner, _ := submittedExam(t)
	var atDetach string
	rn := &evidenceRunner{onDetach: func(id string) {
		atDetach = dbq(t, "SELECT resource_id||'|'||attempt_id||'|'||(detached_at IS NULL) FROM teardown_jobs WHERE resource_id = '"+id+"'")
	}}
	w, _ := evidenceWorker(t, rn)
	if n, err := w.Tick(context.Background()); err != nil || n != 1 {
		t.Fatalf("tick: %d %v", n, err)
	}
	if want := runner + "|" + attempt + "|true"; atDetach != want {
		t.Fatalf("row at detach time: %q, want %q", atDetach, want)
	}
	if !rn.bounded {
		t.Error("the detach call has no deadline")
	}
	if got := dbq(t, "SELECT state||'|'||end_reason FROM machines WHERE id = '"+machine+"'"); got != "stopping|submitted" {
		t.Errorf("machine: %s", got)
	}
	if got := dbq(t, "SELECT (detached_at IS NOT NULL)||'|'||(done_at IS NULL) FROM teardown_jobs WHERE attempt_id = '"+attempt+"'"); got != "true|true" {
		t.Errorf("row after: %s", got)
	}
	if got := dbq(t, "SELECT state FROM exam_attempts WHERE id = '"+attempt+"'"); got != "submitted" {
		t.Errorf("attempt: %s", got)
	}
}

func TestEvidenceStepRetriesAFailedDetach(t *testing.T) {
	attempt, machine, _, _ := submittedExam(t)
	rn := &evidenceRunner{err: runnerapi.ErrUnavailable}
	w, _ := evidenceWorker(t, rn)
	free := func() { asOwner(t, "UPDATE machines SET lease_until = NULL WHERE id = '"+machine+"'") }
	for _, e := range []error{runnerapi.ErrUnavailable, runnerapi.ErrTimeout} {
		rn.set(e)
		if n, err := w.Tick(context.Background()); err != nil || n != 0 {
			t.Fatalf("%v: tick %d %v", e, n, err)
		}
		if got := dbq(t, "SELECT state||'|'||(lease_until > now())||'|'||(SELECT detached_at IS NULL FROM teardown_jobs WHERE attempt_id = '"+attempt+"') FROM machines WHERE id = '"+machine+"'"); got != "checking|true|true" {
			t.Fatalf("%v: %s", e, got)
		}
		free()
	}
	rn.set(nil)
	if n, err := w.Tick(context.Background()); err != nil || n != 1 {
		t.Fatalf("retry: %d %v", n, err)
	}
	if got := dbq(t, "SELECT state||'|'||end_reason FROM machines WHERE id = '"+machine+"'"); got != "stopping|submitted" {
		t.Fatalf("machine: %s", got)
	}
	if len(rn.ids) != 3 {
		t.Fatalf("detach calls: %v", rn.ids)
	}
}

// A void that moved the machine to stopping during checking still lets the detach record itself: the row is due and
// the disk is deleted.
func TestEvidenceStepRecordsTheDetachAfterAVoid(t *testing.T) {
	attempt, machine, _, _ := submittedExam(t)
	rn := &evidenceRunner{onDetach: func(string) {
		if out, err := egAdmin(t, "SELECT void_attempt('"+attempt+"', 'operator correction', 'submitted')"); err != nil || strings.TrimSpace(out) != "t" {
			t.Errorf("void: %v %q", err, out)
		}
	}}
	w, _ := evidenceWorker(t, rn)
	if n, err := w.Tick(context.Background()); err != nil || n != 0 {
		t.Fatalf("tick: %d %v", n, err)
	}
	if got := dbq(t, "SELECT state||'|'||end_reason FROM machines WHERE id = '"+machine+"'"); got != "stopping|voided" {
		t.Errorf("machine: %s", got)
	}
	if got := dbq(t, "SELECT (detached_at IS NOT NULL)||'|'||(done_at IS NULL) FROM teardown_jobs WHERE attempt_id = '"+attempt+"'"); got != "true|true" {
		t.Errorf("row: %s", got)
	}
}

// delete_learner between the runner's detach and the evidence transaction: the transaction waits behind the learner
// lock, finds learner, attempt and machine gone, and still records the detach on the orphaned row.
func TestEvidenceStepAfterDeleteLearnerStillRecordsTheDetach(t *testing.T) {
	attempt, machine, runner, _ := submittedExam(t)
	var lease repo.MachineLease
	lease.ID, lease.RunnerID = evUUID(t, machine), evUUID(t, runner)
	lease.LearnerID, lease.AttemptID = learnerOf(t, "1001"), evUUID(t, attempt)
	var moved bool
	delErr, workErr := lockOrderRace(t, dbq(t, "SELECT id FROM learners WHERE github_id = 1001"), func(ctx context.Context, url string) error {
		store, err := repo.Open(ctx, url)
		if err != nil {
			return err
		}
		defer store.Close()
		moved, err = store.DetachExam(ctx, lease)
		return err
	})
	noDeadlock(t, "delete_learner", delErr)
	noDeadlock(t, "DetachExam", workErr)
	if moved {
		t.Error("a machine of a deleted learner moved")
	}
	if got := dbq(t, "SELECT (attempt_id IS NULL)||'|'||(detached_at IS NOT NULL)||'|'||(done_at IS NULL) FROM teardown_jobs WHERE resource_id = '"+runner+"'"); got != "true|true|true" {
		t.Errorf("row: %s", got)
	}
}

// R78 end to end: a machine lost while checking, before its disk is detached, loses the attempt, and its row is due.
func TestALostCheckingMachineLosesTheSubmittedAttempt(t *testing.T) {
	attempt, machine, runner, store := submittedExam(t)
	s, _ := sweeperWith(t, &accessRunner{})
	asOwner(t, "UPDATE machines SET updated_at = now() - interval '10 minutes' WHERE id = '"+machine+"'")
	lost, err := store.LoseMachines(context.Background(), nil, time.Minute, []string{runner})
	if err != nil || len(lost) != 1 {
		t.Fatalf("lose: %v %v", lost, err)
	}
	if got := dbq(t, "SELECT state||'|'||end_reason FROM machines WHERE id = '"+machine+"'"); got != "failed|lost" {
		t.Fatalf("machine: %s", got)
	}
	if res := sweep(t, s); res.Lost != 1 {
		t.Fatalf("sweep: %+v", res)
	}
	if got := dbq(t, "SELECT state||'|'||(submitted_at IS NOT NULL)||'|'||(provisional_result IS NULL) FROM exam_attempts WHERE id = '"+attempt+"'"); got != "lost|true|true" {
		t.Fatalf("attempt: %s", got)
	}
	if got := dbq(t, "SELECT count(*) FROM inbox_items WHERE ref = '"+attempt+":lost'"); got != "1" {
		t.Errorf("inbox: %s", got)
	}
	// The row is due now: the lease of PR 9's worker would take it.
	if got := dbq(t, "SELECT count(*) FROM teardown_jobs tj JOIN exam_attempts ea ON ea.id = tj.attempt_id WHERE tj.attempt_id = '"+attempt+"' AND ea.state = 'lost' AND tj.done_at IS NULL"); got != "1" {
		t.Errorf("due row: %s", got)
	}
}

// Once the disk is detached the instance's end is the normal path: a machine that ends lost afterwards changes nothing.
func TestADetachedDiskIsNeverLost(t *testing.T) {
	attempt, machine, _, _ := submittedExam(t)
	s, _ := sweeperWith(t, &accessRunner{})
	asOwner(t, "UPDATE teardown_jobs SET detached_at = now() WHERE attempt_id = '"+attempt+"'")
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'lost' WHERE id = '"+machine+"'")
	if res := sweep(t, s); res.Lost != 0 {
		t.Fatalf("sweep: %+v", res)
	}
	if got := dbq(t, "SELECT state FROM exam_attempts WHERE id = '"+attempt+"'"); got != "submitted" {
		t.Fatalf("attempt: %s", got)
	}
}

// The evidence step and the sweeper's loss race on one attempt: both lock the attempt first, so exactly one order
// happens and the guard never refuses (R78).
func TestEvidenceStepRacesTheLossOfTheAttempt(t *testing.T) {
	for i := 0; i < 5; i++ {
		t.Run(itoa(i), func(t *testing.T) {
			attempt, machine, runner, store := submittedExam(t)
			s, _ := sweeperWith(t, &accessRunner{})
			asOwner(t, "UPDATE machines SET state = 'failed', end_reason = 'lost', ended_at = now(), runner_id = NULL, instance_id = NULL WHERE id = '"+machine+"'")
			lease := repo.MachineLease{ID: evUUID(t, machine), RunnerID: evUUID(t, runner), LearnerID: learnerOf(t, "1001"), AttemptID: evUUID(t, attempt)}
			var wg sync.WaitGroup
			var detErr, loseErr error
			wg.Add(2)
			go func() { defer wg.Done(); _, detErr = store.DetachExam(context.Background(), lease) }()
			go func() { defer wg.Done(); _, loseErr = s.Pass(context.Background()) }()
			wg.Wait()
			if detErr != nil || loseErr != nil {
				t.Fatalf("round %d: detach %v, sweep %v", i, detErr, loseErr)
			}
			state := dbq(t, "SELECT state FROM exam_attempts WHERE id = '"+attempt+"'")
			detached := dbq(t, "SELECT detached_at IS NOT NULL FROM teardown_jobs WHERE attempt_id = '"+attempt+"'")
			if (state != "lost" && state != "submitted") || detached != "t" {
				t.Fatalf("round %d: %s, detached %s", i, state, detached)
			}
			if state == "lost" {
				return
			}
			if res := sweep(t, s); res.Lost != 0 {
				t.Fatalf("round %d: lost after the detach: %+v", i, res)
			}
		})
	}
}

// The scoring worker claims an attempt only once its disk is detached (R79).
func TestScoringClaimWaitsForTheDetachedDisk(t *testing.T) {
	l := guardsFixture(t)
	ckCleanup(t)
	id := scoreSeed(t, l, map[string]string{"reply": "cause"})
	asOwner(t, "DELETE FROM teardown_jobs WHERE attempt_id = '"+id+"'")
	_, store := scoreWorker(t, nil)
	claim := func() int {
		t.Helper()
		got, err := store.LeaseExamScores(context.Background(), 5)
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}
	if n := claim(); n != 0 {
		t.Fatalf("claimed with no row: %d", n)
	}
	asOwner(t, "INSERT INTO teardown_jobs (kind, resource_id, attempt_id) VALUES ('disk', 'ck-it-"+id+"', '"+id+"')")
	if n := claim(); n != 0 {
		t.Fatalf("claimed before the detach: %d", n)
	}
	asOwner(t, "UPDATE teardown_jobs SET detached_at = now() WHERE attempt_id = '"+id+"'")
	if n := claim(); n != 1 {
		t.Fatalf("claimed after the detach: %d", n)
	}
}

// The expiry and suspension timers leave a checking machine alone and still end a ready one (R71).
func TestTimersSkipACheckingMachine(t *testing.T) {
	us := examUsers(t, "ada", "bob")
	ckCleanup(t)
	asOwner(t, "UPDATE system_flags SET value = '5'::jsonb WHERE key = 'max_exam_machines'")
	_, store := sweeperWith(t, &accessRunner{})
	adaA, adaM, _ := readyExam(t, us["ada"], 60)
	_, bobM, _ := readyExam(t, us["bob"], 60)
	running(t, adaA, 600, 3600)
	if err := store.SubmitExam(context.Background(), learnerOf(t, "1001")); err != nil {
		t.Fatal(err)
	}
	asOwner(t, "UPDATE machines SET expires_at = now() - interval '1 minute' WHERE id IN ('"+adaM+"', '"+bobM+"')")
	asOwner(t, "UPDATE learners SET suspended_at = now() WHERE github_id IN (1001, 1002)")
	t.Cleanup(func() { asOwner(t, "UPDATE learners SET suspended_at = NULL WHERE github_id IN (1001, 1002)") })
	if _, err := store.RunMachineTimers(context.Background(), 50); err != nil {
		t.Fatal(err)
	}
	if got := dbq(t, "SELECT state FROM machines WHERE id = '"+adaM+"'"); got != "checking" {
		t.Errorf("checking machine: %s", got)
	}
	if got := dbq(t, "SELECT state FROM machines WHERE id = '"+bobM+"'"); got != "stopping" {
		t.Errorf("control, a ready machine of the same age: %s", got)
	}
}

// R71, R78: a checking machine whose runner answers 404, with the runner listing nothing (so the reconciler's mass-loss
// guard would never take it), ends lost in the evidence step, the runner frees what it left, and the sweeper loses the
// attempt; the disk row is then due.
func TestEvidenceStepEndsAMachineTheRunnerNoLongerHasAsLost(t *testing.T) {
	attempt, machine, runner, _ := submittedExam(t)
	rn := &evidenceRunner{err: runnerapi.ErrNotFound}
	w, _ := evidenceWorker(t, rn)
	if n, err := w.Tick(context.Background()); err != nil || n != 1 {
		t.Fatalf("tick: %d %v", n, err)
	}
	if got := dbq(t, "SELECT state||'|'||end_reason||'|'||(runner_id IS NULL)||'|'||(lease_until IS NULL) FROM machines WHERE id = '"+machine+"'"); got != "failed|lost|true|true" {
		t.Fatalf("machine: %s", got)
	}
	if len(rn.freed) != 1 || rn.freed[0] != runner {
		t.Fatalf("destroyed: %v, want [%s]", rn.freed, runner)
	}
	if got := dbq(t, "SELECT detached_at IS NULL FROM teardown_jobs WHERE attempt_id = '"+attempt+"'"); got != "t" {
		t.Fatalf("row: %s", got)
	}
	s, _ := sweeperWith(t, &accessRunner{})
	if res := sweep(t, s); res.Lost != 1 {
		t.Fatalf("sweeper: %+v", res)
	}
	if got := dbq(t, "SELECT state||'|'||(submitted_at IS NOT NULL) FROM exam_attempts WHERE id = '"+attempt+"'"); got != "lost|true" {
		t.Fatalf("attempt: %s", got)
	}
	if n, err := w.Tick(context.Background()); err != nil || n != 0 {
		t.Fatalf("second tick: %d %v", n, err)
	}
}
