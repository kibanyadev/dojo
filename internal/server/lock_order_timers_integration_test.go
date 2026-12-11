//go:build integration

package server_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

// Issue #422: guardedMachine, the exam timers and LoseMachines locked an exam attempt with no learner lock first,
// against delete_learner, which locks the learner and then the attempts and machines (design 3.13). Each test parks
// a delete_learner transaction holding the learner, starts the path and waits until it is blocked on a lock, then
// lets the delete go on. A path that takes the learner first waits with nothing held.

const lo422App = "lockorder422-work"

// lo422Race runs work while a delete_learner transaction holds the learner and then finishes the delete. It fails
// at once if work ends before it ever waited on a lock.
func lo422Race(t *testing.T, learner string, work func(ctx context.Context, store *repo.Store) error) (delErr, workErr error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	owner := func(app string) *pgx.Conn {
		cfg, err := pgx.ParseConfig(apiDBURL(t))
		if err != nil {
			t.Fatal(err)
		}
		cfg.User, cfg.Password = "dojo", envExample(t, "POSTGRES_PASSWORD")
		cfg.RuntimeParams["application_name"] = app
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close(context.Background()) })
		return conn
	}
	deleter, probe := owner("lockorder422-delete"), owner("lockorder422-probe")
	tx, err := deleter.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, "SELECT 1 FROM learners WHERE id = $1 FOR UPDATE", learner); err != nil {
		t.Fatal(err)
	}

	store, err := repo.Open(ctx, apiDBURL(t)+"&application_name="+lo422App)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	done := make(chan error, 1)
	go func() { done <- work(ctx, store) }()
	for blocked := false; !blocked; {
		select {
		case err := <-done:
			t.Fatalf("the path under test ended without waiting on the learner lock: %v", err)
		case <-ctx.Done():
			t.Fatal("the path under test never blocked behind the learner lock")
		case <-time.After(20 * time.Millisecond):
		}
		if err := probe.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE application_name = $1 AND wait_event_type = 'Lock')", lo422App).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
	}

	var deleted bool
	delErr = tx.QueryRow(ctx, "SELECT delete_learner($1)", learner).Scan(&deleted)
	if delErr == nil {
		delErr = tx.Commit(ctx)
	}
	return delErr, <-done
}

func lo422NoDeadlock(t *testing.T, name string, err error, allowed ...error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
		t.Errorf("%s: deadlock: %v", name, err)
		return
	}
	for _, a := range allowed {
		if errors.Is(err, a) {
			return
		}
	}
	if err != nil {
		t.Errorf("%s: %v", name, err)
	}
}

// lo422Exam seeds a preparing attempt of a fresh learner with a held exam machine in state and returns the learner,
// the attempt, the machine and its runner id.
func lo422Exam(t *testing.T, state, cols, vals string) (learner, attempt, machine, runner string) {
	t.Helper()
	learner = guardsFixture(t)
	egReset(t, learner)
	attempt = egAttempt(t, learner, egPrep, egPrepV)
	runner = strings.TrimSpace(dbq(t, "SELECT gen_random_uuid()"))
	machine = strings.Fields(asOwner(t, machineSQL(learner, "kind, state, attempt_id, step, runner_id, instance_id"+cols,
		"'exam', '"+state+"', '"+attempt+"', 'key', '"+runner+"', 'i-lo422'"+vals)+" RETURNING id"))[0]
	return learner, attempt, machine, runner
}

func lo422Gone(t *testing.T, learner string) {
	t.Helper()
	for _, q := range []string{"learners WHERE id", "machines WHERE learner_id", "exam_attempts WHERE learner_id"} {
		if got := dbq(t, "SELECT count(*) FROM "+q+" = '"+learner+"'"); got != "0" {
			t.Errorf("%s outlived the delete: %s", q, got)
		}
	}
}

func TestGuardedMachineLocksLearnerBeforeAttempt(t *testing.T) {
	l, attempt, machine, runner := lo422Exam(t, "preparing", "", "")
	lease := repo.MachineLease{
		ID: machineUUID(t, machine), RunnerID: machineUUID(t, runner), LearnerID: machineUUID(t, l),
		Kind: "exam", AttemptID: machineUUID(t, attempt), State: "preparing", Step: "key",
	}
	var ok bool
	delErr, workErr := lo422Race(t, l, func(ctx context.Context, store *repo.Store) (err error) {
		ok, err = store.FailMachine(ctx, lease, "start_failed", "x")
		return err
	})
	lo422NoDeadlock(t, "delete_learner", delErr)
	lo422NoDeadlock(t, "FailMachine", workErr)
	if ok {
		t.Error("a machine of a deleted learner was failed")
	}
	lo422Gone(t, l)
}

func TestExamTimerLocksLearnerBeforeAttempt(t *testing.T) {
	l, _, _, _ := lo422Exam(t, "preparing", ", expires_at", ", now() - interval '1 minute'")
	delErr, workErr := lo422Race(t, l, func(ctx context.Context, store *repo.Store) error {
		_, err := store.RunMachineTimers(ctx, 10)
		return err
	})
	lo422NoDeadlock(t, "delete_learner", delErr)
	lo422NoDeadlock(t, "RunMachineTimers", workErr)
	lo422Gone(t, l)
}

func TestLoseMachinesLocksLearnerBeforeAttempt(t *testing.T) {
	l, _, machine, runner := lo422Exam(t, "ready", "", "")
	asOwner(t, "UPDATE machines SET updated_at = now() - interval '5 minutes' WHERE id = '"+machine+"'")
	var lost []repo.LostMachine
	delErr, workErr := lo422Race(t, l, func(ctx context.Context, store *repo.Store) (err error) {
		lost, err = store.LoseMachines(ctx, nil, time.Minute, []string{runner})
		return err
	})
	lo422NoDeadlock(t, "delete_learner", delErr)
	lo422NoDeadlock(t, "LoseMachines", workErr)
	if len(lost) != 0 {
		t.Errorf("a machine of a deleted learner was lost: %v", lost)
	}
	lo422Gone(t, l)
}

func TestExamTerminalLocksLearnerBeforeAttempt(t *testing.T) {
	l, attempt, _, _ := lo422Exam(t, "running", "", "")
	asOwner(t, "UPDATE exam_attempts SET state = 'running', started_at = now(), deadline = now() + interval '3 hours' WHERE id = '"+attempt+"'")
	delErr, workErr := lo422Race(t, l, func(ctx context.Context, store *repo.Store) error {
		_, err := store.ExamTerminal(ctx, machineUUID(t, l))
		return err
	})
	lo422NoDeadlock(t, "delete_learner", delErr)
	lo422NoDeadlock(t, "ExamTerminal", workErr, repo.ErrExamTerminalNone)
	lo422Gone(t, l)
}
