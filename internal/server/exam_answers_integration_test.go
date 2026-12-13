//go:build integration

package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

// The answer and submit routes (design 3.13, PR 14, R57). Few write calls on purpose: the writes budget is 10 a minute.

const examMessages = `{"ticket":{"from":{"name":"Javi","role":"Reception"},"body":"The printer on floor 2"},` +
	`"brief":{"from":{"name":"Lucia","role":"Marketing"},"body":"A vague brief"}}`

func answerCode(u labUser, item, body string) (int, string) {
	return u.exam(http.MethodPut, "/v1/exams/current/answers/"+item, map[string]any{"body": body})
}

func runningExam(t *testing.T, u labUser) string {
	t.Helper()
	asOwner(t, "UPDATE exam_variants SET parts = '"+examMessages+"'::jsonb")
	attempt, _, _ := readyExam(t, u, 60)
	running(t, attempt, 600, 3600)
	return attempt
}

func TestExamAnswerRoutes(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	if code, out := answerCode(ada, "reply", "x"); code != 409 || !strings.Contains(out, "exam_not_running") {
		t.Fatalf("save with no attempt: %d %s", code, out)
	}
	attempt := runningExam(t, ada)

	code, out := ada.exam(http.MethodGet, "/v1/exams/current", nil)
	var got struct {
		Attempt struct {
			Parts []struct {
				Code  string
				Title string
				From  struct{ Name string }
				Body  string
				Items []struct {
					Code, Kind string
					Body       *string
					SavedAt    *string `json:"saved_at"`
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 200 || len(got.Attempt.Parts) != 2 {
		t.Fatalf("parts: %d %s", code, out)
	}
	if p := got.Attempt.Parts[0]; p.Code != "ticket" || p.From.Name != "Javi" || p.Body != "The printer on floor 2" || len(p.Items) != 2 || p.Items[0].Kind != "machine" || p.Items[0].Body != nil || *p.Items[1].Body != "" || p.Items[1].SavedAt != nil {
		t.Fatalf("first part: %+v", p)
	}
	if strings.Contains(out, "SECRET-RUBRIC") {
		t.Fatalf("a rubric reached the learner: %s", out)
	}

	if code, out := answerCode(ada, "reply", "first"); code != 200 || !strings.Contains(out, `"saved_at"`) {
		t.Fatalf("save: %d %s", code, out)
	}
	if code, _ := answerCode(ada, "reply", "second"); code != 200 {
		t.Fatalf("overwrite: %d", code)
	}
	if got := dbq(t, "SELECT count(*)||'|'||min(body) FROM exam_artifacts WHERE attempt_id = '"+attempt+"'"); got != "1|second" {
		t.Fatalf("artifacts: %s", got)
	}
	if code, out := ada.exam(http.MethodGet, "/v1/exams/current", nil); code != 200 || !strings.Contains(out, `"body":"second","saved_at"`) {
		t.Fatalf("saved body not read back: %d %s", code, out)
	}
	for item, want := range map[string]int{"fixes": 404, "nope": 404, "Bad_Item": 404} {
		if code, out := answerCode(ada, item, "x"); code != want || !strings.Contains(out, "not_found") {
			t.Errorf("item %s: %d %s", item, code, out)
		}
	}
	if code, out := answerCode(ada, "reply", strings.Repeat("a", 20001)); code != 400 || !strings.Contains(out, "bad_request") {
		t.Fatalf("too long: %d %s", code, out)
	}
	if code, _ := answerCode(ada, "brief", strings.Repeat("é", 12288)); code != 200 {
		t.Fatalf("24576 bytes: %d", code)
	}
	if code, out := answerCode(ada, "brief", strings.Repeat("世", 20000)); code != 400 || !strings.Contains(out, "bad_request") {
		t.Fatalf("20000 three-byte characters: %d %s", code, out)
	}

	asOwner(t, "UPDATE exam_attempts SET state = 'paused', paused_at = now() WHERE id = '"+attempt+"'")
	if code, out := answerCode(ada, "reply", "while paused"); code != 409 || !strings.Contains(out, "exam_not_running") {
		t.Fatalf("paused: %d %s", code, out)
	}
	asOwner(t, "UPDATE exam_attempts SET state = 'running', paused_at = NULL, deadline = now() - interval '2 seconds' WHERE id = '"+attempt+"'")
	if code, out := answerCode(ada, "reply", "late"); code != 409 || !strings.Contains(out, "exam_not_running") {
		t.Fatalf("past the deadline: %d %s", code, out)
	}
	if got := dbq(t, "SELECT body FROM exam_artifacts WHERE attempt_id = '"+attempt+"' AND item_code = 'reply'"); got != "second" {
		t.Fatalf("a refused save changed the answer: %s", got)
	}
}

func TestExamSubmitRoute(t *testing.T) {
	us := examUsers(t, "ada", "bob")
	ada, bob := us["ada"], us["bob"]
	t.Cleanup(func() { asOwner(t, "UPDATE system_flags SET value = '2'::jsonb WHERE key = 'max_exam_machines'") })
	asOwner(t, "UPDATE system_flags SET value = '5'::jsonb WHERE key = 'max_exam_machines'")
	adaS := openMachineStream(t, "ada")
	attempt := runningExam(t, ada)
	machine := dbq(t, "SELECT id FROM machines WHERE attempt_id = '"+attempt+"'")
	if code, _ := answerCode(ada, "reply", "my reply"); code != 200 {
		t.Fatalf("save: %d", code)
	}
	for name, body := range map[string]any{"no body": nil, "not confirmed": map[string]any{"confirm": false}, "unknown field": map[string]any{"confirm": true, "x": 1}} {
		if code, out := ada.exam(http.MethodPost, "/v1/exams/current/submit", body); code != 400 || !strings.Contains(out, "bad_request") {
			t.Fatalf("%s: %d %s", name, code, out)
		}
	}
	code, out := ada.exam(http.MethodPost, "/v1/exams/current/submit", map[string]any{"confirm": true})
	if code != 200 || attemptOf(t, out).State != "submitted" {
		t.Fatalf("submit: %d %s", code, out)
	}
	if got := dbq(t, "SELECT state||'|'||submit_reason||'|'||(SELECT count(*) FROM exam_defense WHERE attempt_id = a.id)||'|'||(SELECT state||'/'||coalesce(end_reason, '-') FROM machines WHERE id = '"+machine+"') FROM exam_attempts a WHERE id = '"+attempt+"'"); got != "submitted|learner|3|checking/-" {
		t.Fatalf("after submit: %s", got)
	}
	if evs := examEvents(adaS, time.Second); len(evs) == 0 || !strings.Contains(evs[len(evs)-1], `"state":"submitted"`) {
		t.Fatalf("exam events after submit: %v", evs)
	}
	if code, out := ada.exam(http.MethodPost, "/v1/exams/current/submit", map[string]any{"confirm": true}); code != 409 || !strings.Contains(out, "exam_not_running") {
		t.Fatalf("second submit: %d %s", code, out)
	}
	if code, out := answerCode(ada, "reply", "after"); code != 409 || !strings.Contains(out, "exam_not_running") {
		t.Fatalf("save after submit: %d %s", code, out)
	}
	if got := dbq(t, "SELECT body FROM exam_artifacts WHERE attempt_id = '"+attempt+"'"); got != "my reply" {
		t.Fatalf("answer after submit: %s", got)
	}

	bobA := runningExam(t, bob)
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'lost' WHERE attempt_id = '"+bobA+"'")
	if code, out := bob.exam(http.MethodPost, "/v1/exams/current/submit", map[string]any{"confirm": true}); code != 409 || !strings.Contains(out, "exam_machine_lost") {
		t.Fatalf("lost submit: %d %s", code, out)
	}
	if got := dbq(t, "SELECT state FROM exam_attempts WHERE id = '"+bobA+"'"); got != "lost" {
		t.Fatalf("bob: %s", got)
	}
}

// A save takes the learner then the attempt like every exam transaction, and a pause that commits first is seen: the
// save waits for it and then refuses, leaving the answer as it was.
func TestSaveWaitsForAPauseAndRefusesAfterIt(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	attempt := runningExam(t, ada)
	_, store := sweeperWith(t, &accessRunner{})
	learner := uuidOf(t, "SELECT learner_id FROM exam_attempts WHERE id = '"+attempt+"'")
	ctx := context.Background()
	if _, err := store.SaveExamAnswer(ctx, learner, "reply", "kept"); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, apiDBURL(t)+"&application_name=pr14-locks")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SELECT 1 FROM learners WHERE id = $1 FOR UPDATE", learner); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := store.SaveExamAnswer(ctx, learner, "reply", "after the pause"); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("the save finished while the learner row was held: %v", err)
	case <-time.After(700 * time.Millisecond):
	}
	if _, err := tx.Exec(ctx, "SELECT 1 FROM exam_attempts WHERE id = $1 FOR UPDATE NOWAIT", attempt); err != nil {
		t.Fatalf("the save took the attempt lock before the learner's: %v", err)
	}
	if _, err := tx.Exec(ctx, "UPDATE exam_attempts SET state = 'paused', paused_at = now() WHERE id = $1", attempt); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, repo.ErrExamNotRunning) {
			t.Fatalf("save after the pause: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the save never finished")
	}
	if got := dbq(t, "SELECT body FROM exam_artifacts WHERE attempt_id = '"+attempt+"'"); got != "kept" {
		t.Fatalf("answer: %s", got)
	}
}
