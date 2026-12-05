//go:build integration

package server_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kibanyadev/dojo/internal/server"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

// The pause and resume routes (design 3.13, PR 13b, R56). The routes run in the compose API, whose runner knows none of
// these machines, so a route's runner step fails there and is left to the sweeper; the access paths run in the test
// process against a recording runner.

func pauseCode(t *testing.T, u labUser, verb string) (int, string) {
	t.Helper()
	return u.exam("POST", "/v1/exams/current/"+verb, nil)
}

func TestExamPauseRoutes(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	attempt := preflightFor(t, ada)
	if code, out := pauseCode(t, ada, "pause"); code != 409 || !strings.Contains(out, "exam_not_running") {
		t.Fatalf("pause in preflight: %d %s", code, out)
	}
	if code, out := pauseCode(t, ada, "resume"); code != 409 || !strings.Contains(out, "exam_not_paused") {
		t.Fatalf("resume in preflight: %d %s", code, out)
	}
	startExam(t, ada)
	asOwner(t, "UPDATE machines SET state = 'ready', step = 'key', instance_id = 'inst-'||id, ready_at = now() WHERE attempt_id = '"+attempt+"'")
	running(t, attempt, 60, 3600)

	if code, out := pauseCode(t, ada, "resume"); code != 409 || !strings.Contains(out, "exam_not_paused") {
		t.Fatalf("resume of a running attempt: %d %s", code, out)
	}
	before := dbq(t, "SELECT extract(epoch FROM deadline)::bigint FROM exam_attempts WHERE id = '"+attempt+"'")
	code, out := pauseCode(t, ada, "pause")
	if code != 200 || attemptOf(t, out).State != "paused" {
		t.Fatalf("pause: %d %s", code, out)
	}
	if got := dbq(t, "SELECT state||'|'||pause_used||'|'||(paused_at IS NOT NULL) FROM exam_attempts WHERE id = '"+attempt+"'"); got != "paused|true|true" {
		t.Fatalf("after pause: %s", got)
	}
	if code, out := pauseCode(t, ada, "pause"); code != 409 || !strings.Contains(out, "exam_not_running") {
		t.Fatalf("pause while paused: %d %s", code, out)
	}

	asOwner(t, "UPDATE exam_attempts SET paused_at = paused_at - interval '120 seconds' WHERE id = '"+attempt+"'")
	code, out = pauseCode(t, ada, "resume")
	if code != 200 || attemptOf(t, out).State != "running" {
		t.Fatalf("resume: %d %s", code, out)
	}
	if got := dbq(t, "SELECT (extract(epoch FROM deadline)::bigint - "+before+") BETWEEN 120 AND 125 AND paused_s BETWEEN 120 AND 125 AND paused_at IS NULL FROM exam_attempts WHERE id = '"+attempt+"'"); got != "t" {
		t.Fatalf("deadline did not move by the time paused: %s", dbq(t, "SELECT deadline||'|'||paused_s FROM exam_attempts WHERE id = '"+attempt+"'"))
	}
	if code, out := pauseCode(t, ada, "pause"); code != 409 || !strings.Contains(out, "pause_used") {
		t.Fatalf("second pause: %d %s", code, out)
	}
	if got := dbq(t, "SELECT state FROM exam_attempts WHERE id = '"+attempt+"'"); got != "running" {
		t.Fatalf("a refused pause moved the attempt: %s", got)
	}
	asOwner(t, "UPDATE exam_attempts SET pause_used = false, deadline = now() - interval '5 seconds' WHERE id = '"+attempt+"'")
	if code, out := pauseCode(t, ada, "pause"); code != 409 || !strings.Contains(out, "exam_not_running") {
		t.Fatalf("pause past the deadline: %d %s", code, out)
	}
}

func pausedAttempt(t *testing.T, u labUser, access string) (attempt, runner string) {
	t.Helper()
	attempt, machine, runner := readyExam(t, u, 60)
	asOwner(t, "UPDATE exam_attempts SET state = 'paused', started_at = now() - interval '1 hour', deadline = now() + interval '2 hours', paused_at = now() - interval '1 minute', pause_used = true, access = '"+access+"' WHERE id = '"+attempt+"'")
	asOwner(t, "UPDATE machines SET state = 'running' WHERE id = '"+machine+"'")
	return attempt, runner
}

func addKey(t *testing.T, key string) {
	t.Helper()
	asOwner(t, "INSERT INTO cli_tokens (org_id, learner_id, token_hash, device_name, os, cli_version, ssh_public_key) SELECT org_id, id, decode(repeat('7a', 32), 'hex'), 'd', 'linux', '1', '"+key+"' FROM learners WHERE github_id = 1001")
	t.Cleanup(func() { asOwner(t, "DELETE FROM cli_tokens WHERE ssh_public_key = '"+key+"'") })
}

// A close that failed halfway (keys cleared, the disconnect failed) leaves access open; the resume must not leave the
// attempt running and open with empty keys, a row the sweeper never picks. It marks access closed, and the open that
// follows writes the key the learner has now, which is also how a key added during the pause reaches the machine.
func TestResumeAfterAPartialCloseWritesTheKeyBack(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	attempt, runner := pausedAttempt(t, ada, "open")
	addKey(t, "ssh-ed25519 AAAAlater")
	rn := &accessRunner{}
	s, store := sweeperWith(t, rn)
	learner := uuidOf(t, "SELECT learner_id FROM exam_attempts WHERE id = '"+attempt+"'")

	if _, err := store.ResumeExam(context.Background(), learner); err != nil {
		t.Fatal(err)
	}
	if got := dbq(t, "SELECT state||'|'||access FROM exam_attempts WHERE id = '"+attempt+"'"); got != "running|closed" {
		t.Fatalf("after resume: %s", got)
	}
	if res := sweep(t, s); res.Synced != 1 {
		t.Fatalf("the sweeper did not pick the closed running attempt: %+v", res)
	}
	if len(rn.log) != 1 || rn.log[0] != "keys:"+runner+":ssh-ed25519 AAAAlater" {
		t.Fatalf("runner log: %v", rn.log)
	}
	if got := dbq(t, "SELECT state||'|'||access FROM exam_attempts WHERE id = '"+attempt+"'"); got != "running|open" {
		t.Fatalf("after open: %s", got)
	}
}

func TestResumeThroughTheSharedAccess(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	attempt, runner := pausedAttempt(t, ada, "closed")
	rn := &accessRunner{}
	_, store := sweeperWith(t, rn)
	acc := &server.ExamAccess{Store: store, Runner: rn}
	learner := uuidOf(t, "SELECT learner_id FROM exam_attempts WHERE id = '"+attempt+"'")
	id := uuidOf(t, "SELECT '"+attempt+"'::uuid")
	if _, err := store.ResumeExam(context.Background(), learner); err != nil {
		t.Fatal(err)
	}
	if moved, err := acc.Sync(context.Background(), repo.ExamDue{Attempt: id, Learner: learner}); err != nil || !moved {
		t.Fatalf("sync: %v %v", moved, err)
	}
	if len(rn.log) != 1 || rn.log[0] != "keys:"+runner+":" {
		t.Fatalf("no key yet, the open sends empty keys once: %v", rn.log)
	}
	if got := dbq(t, "SELECT state||'|'||access FROM exam_attempts WHERE id = '"+attempt+"'"); got != "running|open" {
		t.Fatalf("after resume: %s", got)
	}
	// A key added now reaches the machine only at the next open (a resume), never mid-run.
	addKey(t, "ssh-ed25519 AAAAmid")
	if moved, err := acc.Sync(context.Background(), repo.ExamDue{Attempt: id, Learner: learner}); err != nil || moved || len(rn.log) != 1 {
		t.Fatalf("a running open attempt was touched: %v %v %v", moved, err, rn.log)
	}
}

// Every exam transaction takes the learner (KEY SHARE) before the attempt: with the learner row held, a pause or a
// resume waits there and the attempt row is still free.
func TestPauseAndResumeLockTheLearnerFirst(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	attempt, _, _ := readyExam(t, ada, 60)
	running(t, attempt, 60, 3600)
	_, store := sweeperWith(t, &accessRunner{})
	learner := uuidOf(t, "SELECT learner_id FROM exam_attempts WHERE id = '"+attempt+"'")
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, apiDBURL(t)+"&application_name=pr13b-locks")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)

	for _, step := range []struct {
		name string
		do   func() error
		want string
	}{
		{"pause", func() error { _, err := store.PauseExam(ctx, learner); return err }, "paused"},
		{"resume", func() error { _, err := store.ResumeExam(ctx, learner); return err }, "running"},
	} {
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, "SELECT 1 FROM learners WHERE id = $1 FOR UPDATE", learner); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- step.do() }()
		select {
		case err := <-done:
			t.Fatalf("%s finished while the learner row was held: %v", step.name, err)
		case <-time.After(700 * time.Millisecond):
		}
		if _, err := tx.Exec(ctx, "SELECT 1 FROM exam_attempts WHERE id = $1 FOR UPDATE NOWAIT", attempt); err != nil {
			t.Fatalf("%s took the attempt lock before the learner's: %v", step.name, err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", step.name, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s never finished", step.name)
		}
		if got := dbq(t, "SELECT state FROM exam_attempts WHERE id = '"+attempt+"'"); got != step.want {
			t.Fatalf("after %s: %s", step.name, got)
		}
	}
}
