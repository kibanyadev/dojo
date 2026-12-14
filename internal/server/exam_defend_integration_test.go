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

	"github.com/kibanyadev/dojo/internal/server/repo"
)

// The defend routes (design 3.13, PR 14b, R59). Few write calls on purpose: the writes budget is 10 a minute.

func defendCode(u labUser, n, answer string) (int, string) {
	return u.exam(http.MethodPut, "/v1/exams/current/defend/"+n, map[string]any{"answer": answer})
}

// openDefend writes an attempt's authored questions and defend_opened_at, as the diff step or the sweeper's fallback
// does (R81); the compose workers are quiet on the attempts a test makes.
func openDefend(t *testing.T, attempt string) {
	t.Helper()
	asOwner(t, "INSERT INTO exam_defense (org_id, attempt_id, position, question) SELECT a.org_id, a.id, n, coalesce(a.def_snapshot->'variant'->'defend'->>(n - 1), 'q') FROM exam_attempts a, generate_series(1, 3) n WHERE a.id = '"+attempt+"'")
	asOwner(t, "UPDATE exam_attempts SET defend_opened_at = now() WHERE id = '"+attempt+"'")
}

func TestExamDefendRoutes(t *testing.T) {
	us := examUsers(t, "ada", "bob")
	ada, bob := us["ada"], us["bob"]
	if code, out := defendCode(ada, "1", "x"); code != 409 || !strings.Contains(out, "defend_closed") {
		t.Fatalf("save with no attempt: %d %s", code, out)
	}
	adaS := openMachineStream(t, "ada")
	attempt := runningExam(t, ada)
	if code, out := defendCode(ada, "1", "x"); code != 409 || !strings.Contains(out, "defend_closed") {
		t.Fatalf("save while running: %d %s", code, out)
	}
	if code, out := ada.exam(http.MethodPost, "/v1/exams/current/submit", map[string]any{"confirm": true}); code != 200 || !strings.Contains(out, `"defend":{"preparing":true}`) {
		t.Fatalf("submit: %d %s", code, out)
	}
	if code, out := defendCode(ada, "1", "x"); code != 409 || !strings.Contains(out, "defend_closed") {
		t.Fatalf("save while preparing: %d %s", code, out)
	}
	if code, out := ada.exam(http.MethodPost, "/v1/exams/current/defend/close", map[string]any{"skipped": true}); code != 409 || !strings.Contains(out, "defend_closed") {
		t.Fatalf("close while preparing: %d %s", code, out)
	}
	openDefend(t, attempt)
	if _, out := ada.exam(http.MethodGet, "/v1/exams/current", nil); !strings.Contains(out, `"defend":{"questions":["a","b","c"],"answers":["","",""]`) {
		t.Fatalf("defend after the questions exist: %s", out)
	}
	if evs := examEvents(adaS, time.Second); len(evs) == 0 || !strings.Contains(evs[len(evs)-1], `"state":"submitted"`) {
		t.Fatalf("submit events: %v", evs)
	}

	if code, out := defendCode(ada, "2", "because of the spooler"); code != 200 || !strings.Contains(out, `"saved_at"`) {
		t.Fatalf("save: %d %s", code, out)
	}
	if code, _ := defendCode(ada, "2", "because of the spooler, restarted"); code != 200 {
		t.Fatalf("overwrite: %d", code)
	}
	if code, _ := defendCode(ada, "3", strings.Repeat("é", 2000)); code != 200 {
		t.Fatalf("2000 characters: %d", code)
	}
	for n, want := range map[string]int{"0": 404, "4": 404, "x": 404} {
		if code, _ := defendCode(ada, n, "x"); code != want {
			t.Errorf("question %s: %d", n, code)
		}
	}
	if code, out := defendCode(ada, "1", strings.Repeat("a", 2001)); code != 400 || !strings.Contains(out, "bad_request") {
		t.Fatalf("too long: %d %s", code, out)
	}
	code, out := ada.exam(http.MethodGet, "/v1/exams/current", nil)
	var got struct {
		Attempt struct {
			Defend struct {
				Questions, Answers []string
				ClosesAt           string `json:"closes_at"`
				Closed             bool
			}
		}
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 200 {
		t.Fatalf("read: %d %s", code, out)
	}
	d := got.Attempt.Defend
	closes, err := time.Parse(time.RFC3339, d.ClosesAt)
	if len(d.Answers) != 3 || d.Answers[0] != "" || d.Answers[1] != "because of the spooler, restarted" || d.Closed || err != nil || time.Until(closes) < 29*time.Minute {
		t.Fatalf("defend read back: %+v (%v)", d, err)
	}
	if strings.Contains(out, "SECRET-RUBRIC") {
		t.Fatalf("a rubric reached the learner: %s", out)
	}
	if evs := examEvents(adaS, time.Second); len(evs) != 0 {
		t.Fatalf("drafts sent exam events: %v", evs)
	}

	for name, body := range map[string]any{"no body": nil, "no field": map[string]any{}, "unknown field": map[string]any{"skipped": true, "x": 1}} {
		if code, out := ada.exam(http.MethodPost, "/v1/exams/current/defend/close", body); code != 400 || !strings.Contains(out, "bad_request") {
			t.Fatalf("%s: %d %s", name, code, out)
		}
	}
	code, out = ada.exam(http.MethodPost, "/v1/exams/current/defend/close", map[string]any{"skipped": false})
	if code != 200 || !strings.Contains(out, `"closed":true`) {
		t.Fatalf("close: %d %s", code, out)
	}
	if got := dbq(t, "SELECT (defend_closed_at IS NOT NULL)||'|'||defend_skipped||'|'||state FROM exam_attempts WHERE id = '"+attempt+"'"); got != "true|false|submitted" {
		t.Fatalf("after close: %s", got)
	}
	if evs := examEvents(adaS, time.Second); len(evs) != 1 || !strings.Contains(evs[0], `"state":"submitted"`) {
		t.Fatalf("close events: %v", evs)
	}
	if code, out := defendCode(ada, "1", "late"); code != 409 || !strings.Contains(out, "defend_closed") {
		t.Fatalf("save after close: %d %s", code, out)
	}
	if code, out := ada.exam(http.MethodPost, "/v1/exams/current/defend/close", map[string]any{"skipped": true}); code != 409 || !strings.Contains(out, "defend_closed") {
		t.Fatalf("second close: %d %s", code, out)
	}
	if got := dbq(t, "SELECT string_agg(answer, '|' ORDER BY position) FROM exam_defense WHERE attempt_id = '"+attempt+"'"); !strings.HasPrefix(got, "|because of the spooler, restarted|") {
		t.Fatalf("answers after refused calls: %s", got)
	}

	// A skip, and a window that ran out without anyone closing it.
	bobA := runningExam(t, bob)
	if code, _ := bob.exam(http.MethodPost, "/v1/exams/current/submit", map[string]any{"confirm": true}); code != 200 {
		t.Fatalf("bob submit: %d", code)
	}
	openDefend(t, bobA)
	asOwner(t, "UPDATE exam_attempts SET submitted_at = now() - interval '31 minutes', defend_opened_at = now() - interval '5 minutes' WHERE id = '"+bobA+"'")
	if code, out := defendCode(bob, "1", "kept: the window runs from the questions, not from submit"); code != 200 {
		t.Fatalf("save with submit 31 minutes ago and questions 5 minutes ago: %d %s", code, out)
	}
	asOwner(t, "UPDATE exam_attempts SET defend_opened_at = now() - interval '31 minutes' WHERE id = '"+bobA+"'")
	if code, out := defendCode(bob, "1", "late"); code != 409 || !strings.Contains(out, "defend_closed") {
		t.Fatalf("save past 30 minutes: %d %s", code, out)
	}
	if code, out := bob.exam(http.MethodPost, "/v1/exams/current/defend/close", map[string]any{"skipped": true}); code != 409 || !strings.Contains(out, "defend_closed") {
		t.Fatalf("close past 30 minutes: %d %s", code, out)
	}
	asOwner(t, "UPDATE exam_attempts SET defend_opened_at = now() - interval '5 minutes' WHERE id = '"+bobA+"'")
	if code, out := bob.exam(http.MethodPost, "/v1/exams/current/defend/close", map[string]any{"skipped": true}); code != 200 || !strings.Contains(out, `"closed":true`) {
		t.Fatalf("skip: %d %s", code, out)
	}
	if got := dbq(t, "SELECT defend_skipped::text FROM exam_attempts WHERE id = '"+bobA+"'"); got != "true" {
		t.Fatalf("skipped: %s", got)
	}
}

// A close takes the learner then the attempt like every exam transaction: a save racing the sweeper's close either
// lands before it or is refused after it, never after.
func TestSaveDefendRefusesAfterTheSweeperClose(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	attempt := runningExam(t, ada)
	if code, _ := ada.exam(http.MethodPost, "/v1/exams/current/submit", map[string]any{"confirm": true}); code != 200 {
		t.Fatalf("submit: %d", code)
	}
	openDefend(t, attempt)
	_, store := sweeperWith(t, &accessRunner{})
	learner := uuidOf(t, "SELECT learner_id FROM exam_attempts WHERE id = '"+attempt+"'")
	ctx := context.Background()
	if _, err := store.SaveExamDefend(ctx, learner, 1, "kept"); err != nil {
		t.Fatal(err)
	}
	asOwner(t, "UPDATE exam_attempts SET defend_closed_at = now() WHERE id = '"+attempt+"'")
	if _, err := store.SaveExamDefend(ctx, learner, 1, "after"); !errors.Is(err, repo.ErrExamDefendClosed) {
		t.Fatalf("save after close: %v", err)
	}
	if err := store.CloseExamDefendByLearner(ctx, learner, false); !errors.Is(err, repo.ErrExamDefendClosed) {
		t.Fatalf("close after close: %v", err)
	}
	if got := dbq(t, "SELECT answer FROM exam_defense WHERE attempt_id = '"+attempt+"' AND position = 1"); got != "kept" {
		t.Fatalf("answer: %s", got)
	}
}
