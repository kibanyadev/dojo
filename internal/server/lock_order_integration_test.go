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

	"github.com/kibanyadev/dojo/internal/exam/score"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

// Issue #361: the lock order of design 3.13 (learner, attempt, machine) against delete_learner, which locks the
// learner first and then the attempts and the machines. Each test parks delete_learner's transaction holding the
// learner row, starts the path under test and waits until it is blocked on a lock, then lets the delete go on. A path
// that took the attempt or the machine before the learner holds it while it waits, so the delete's next step closes
// a cycle and Postgres aborts one side with 40P01; a path that takes the learner first waits with nothing held.

const lockOrderApp = "lockorder361-work"

// lockOrderRace runs work while a delete_learner transaction holds the learner and then finishes the delete. It
// returns the delete's error and work's.
func lockOrderRace(t *testing.T, learner string, work func(ctx context.Context, url string) error) (delErr, workErr error) {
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
	deleter, probe := owner("lockorder361-delete"), owner("lockorder361-probe")
	tx, err := deleter.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, "SELECT 1 FROM learners WHERE id = $1 FOR UPDATE", learner); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- work(ctx, apiDBURL(t)+"&application_name="+lockOrderApp) }()
	for blocked := false; !blocked; {
		if ctx.Err() != nil {
			t.Fatal("the path under test never blocked behind the learner lock")
		}
		if err := probe.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE application_name = $1 AND wait_event_type = 'Lock')", lockOrderApp).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	var deleted bool
	delErr = tx.QueryRow(ctx, "SELECT delete_learner($1)", learner).Scan(&deleted)
	if delErr == nil {
		delErr = tx.Commit(ctx)
	}
	return delErr, <-done
}

func noDeadlock(t *testing.T, name string, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
		t.Errorf("%s: deadlock: %v", name, err)
	} else if err != nil {
		t.Errorf("%s: %v", name, err)
	}
}

func lockOrderStore(ctx context.Context, url string) (*repo.Store, error) {
	return repo.Open(ctx, url)
}

func TestOpenHostedSessionLocksLearnerBeforeMachine(t *testing.T) {
	l := machinesLearner(t)
	runner := strings.TrimSpace(dbq(t, "SELECT gen_random_uuid()"))
	asOwner(t, machineSQL(l, "kind, item_id, state, step, runner_id, ready_at", "'lab', 'a/b', 'ready', 'key', '"+runner+"', now()"))
	var opened bool
	delErr, workErr := lockOrderRace(t, l, func(ctx context.Context, url string) error {
		store, err := lockOrderStore(ctx, url)
		if err != nil {
			return err
		}
		defer store.Close()
		now := time.Now()
		opened, err = store.OpenHostedSession(ctx, runner, now, now)
		return err
	})
	noDeadlock(t, "delete_learner", delErr)
	noDeadlock(t, "OpenHostedSession", workErr)
	if opened {
		t.Error("a session opened for a learner deleted first")
	}
	if got := dbq(t, "SELECT count(*) FROM machines WHERE runner_id = '"+runner+"'"); got != "0" {
		t.Errorf("the machine outlived its learner: %s", got)
	}
}

func TestOpenExamSessionLocksLearnerBeforeAttempt(t *testing.T) {
	l := guardsFixture(t)
	egReset(t, l)
	id := egAttempt(t, l, egPrep, egPrepV)
	runner := strings.TrimSpace(dbq(t, "SELECT gen_random_uuid()"))
	asOwner(t, machineSQL(l, "kind, state, attempt_id, step, runner_id, ready_at", "'exam', 'ready', '"+id+"', 'key', '"+runner+"', now()"))
	var opened bool
	delErr, workErr := lockOrderRace(t, l, func(ctx context.Context, url string) error {
		store, err := lockOrderStore(ctx, url)
		if err != nil {
			return err
		}
		defer store.Close()
		now := time.Now()
		opened, err = store.OpenHostedSession(ctx, runner, now, now)
		return err
	})
	noDeadlock(t, "delete_learner", delErr)
	noDeadlock(t, "OpenHostedSession", workErr)
	if opened {
		t.Error("a session opened for a learner deleted first")
	}
}

func TestFinishExamScoreLocksLearnerBeforeAttempt(t *testing.T) {
	l := guardsFixture(t)
	id := scoreSeed(t, l, map[string]string{"reply": "cause"})
	_, store := scoreWorker(t, score.Standin{})
	leases, err := store.LeaseExamScores(context.Background(), 1)
	if err != nil || len(leases) != 1 {
		t.Fatalf("lease: %v %v", leases, err)
	}
	if got := leases[0].Attempt.String(); got != id {
		t.Fatalf("leased %s, want the seeded attempt %s", got, id)
	}
	results := []score.ItemResult{
		{Code: "fixes", Passed: true, RubricResult: []byte(`{}`)},
		{Code: "reply", Passed: true, RubricResult: []byte(`{}`)},
		{Code: "brief", Passed: false, RubricResult: []byte(`{}`)},
	}
	var wrote bool
	delErr, workErr := lockOrderRace(t, l, func(ctx context.Context, url string) error {
		s, err := lockOrderStore(ctx, url)
		if err != nil {
			return err
		}
		defer s.Close()
		wrote, err = s.FinishExamScore(ctx, leases[0], results)
		return err
	})
	noDeadlock(t, "delete_learner", delErr)
	noDeadlock(t, "FinishExamScore", workErr)
	if wrote {
		t.Error("a score was written for a learner deleted first")
	}
	if got := dbq(t, "SELECT count(*) FROM exam_item_results WHERE attempt_id = '"+id+"'"); got != "0" {
		t.Errorf("item rows outlived the attempt: %s", got)
	}
}
