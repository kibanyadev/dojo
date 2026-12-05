package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

func examTermHandler(st *fakeExams, d TerminalDialer) http.Handler {
	f := &fakeSessions{row: activeRow(time.Now(), false), learner: repo.Learner{Username: "ada"}}
	return New(fakeReady{}, Auth{Store: f, Exams: &Exams{Store: st, Terminals: d, Origin: termOrigin}}, testLimits(5), nil, nil)
}

func TestExamTerminalAnswers(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		dial  error
		code  int
		body  string
		dials int32
	}{
		{"no attempt", repo.ErrExamTerminalNone, nil, 404, "not_found", 0},
		{"machine not ready", repo.ErrExamNotReady, nil, 409, "exam_not_ready", 0},
		{"paused", repo.ErrExamPaused, nil, 409, "exam_paused", 0},
		{"store failure", errors.New("db down"), nil, 500, "server_error", 0},
		{"runner down", nil, errors.New("down"), 502, "runner_unavailable", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := &fakeExams{termErr: c.err, term: repo.ExamTerminalTarget{RunnerID: "r1"}}
			d := &fakeDialer{err: c.dial}
			rec := httptest.NewRecorder()
			examTermHandler(st, d).ServeHTTP(rec, termReqAt(examTerminalPath, nil))
			if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.body) {
				t.Fatalf("got %d %s", rec.Code, rec.Body)
			}
			if d.calls.Load() != c.dials {
				t.Errorf("dials %d, want %d", d.calls.Load(), c.dials)
			}
		})
	}
}

func TestExamTerminalNeedsACookieAndTheOrigin(t *testing.T) {
	h := examTermHandler(&fakeExams{}, &fakeDialer{})
	for name, mod := range map[string]func(*http.Request){
		"origin": func(r *http.Request) { r.Header.Set("Origin", "https://evil.test") },
		"cookie": func(r *http.Request) { r.Header.Del("Cookie") },
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, termReqAt(examTerminalPath, mod))
		if rec.Code != 403 && rec.Code != 401 {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
}

func TestExamEndReason(t *testing.T) {
	for _, c := range []struct {
		st   repo.ExamTerminalStatus
		want string
	}{
		{repo.ExamTerminalStatus{Found: true, AttemptState: "running", MachineState: "running"}, ""},
		{repo.ExamTerminalStatus{Found: true, AttemptState: "preparing", MachineState: "ready"}, ""},
		{repo.ExamTerminalStatus{}, "ended"},
		{repo.ExamTerminalStatus{Found: true, AttemptState: "paused", MachineState: "running"}, "paused"},
		{repo.ExamTerminalStatus{Found: true, AttemptState: "submitted", MachineState: "stopping", EndReason: "submitted"}, "submitted"},
		{repo.ExamTerminalStatus{Found: true, AttemptState: "voided"}, "voided"},
		{repo.ExamTerminalStatus{Found: true, AttemptState: "lost"}, "ended"},
		{repo.ExamTerminalStatus{Found: true, AttemptState: "running", MachineState: "stopping", EndReason: "lost"}, "lost"},
		{repo.ExamTerminalStatus{Found: true, AttemptState: "running", MachineState: "stopping", EndReason: "expired"}, "expired"},
		{repo.ExamTerminalStatus{Found: true, AttemptState: "running", MachineState: "stopping", EndReason: "weird"}, "ended"},
	} {
		if got := examEndReason(c.st); got != c.want {
			t.Errorf("%+v: %q, want %q", c.st, got, c.want)
		}
	}
}

func TestExamMachineBlock(t *testing.T) {
	runner := pgtype.UUID{Bytes: [16]byte{1}, Valid: true}
	row := func(state, step, access string) repo.ExamAttemptView {
		return repo.ExamAttemptView{Row: repo.GetCurrentExamAttemptRow{State: "running"},
			Machine: &repo.ExamMachine{State: state, Step: step, Access: access, RunnerID: runner, KeyAuthorized: true}}
	}
	e := &Exams{Gateway: &Gateway{Host: "localhost", Port: 2222, key: "ssh-ed25519 AAAA"}}
	prep := e.object(t.Context(), row("preparing", "boot", "open"))
	if prep.Machine == nil || prep.Machine.SSH != nil || prep.Machine.Steps[0].State != "done" || prep.Machine.Steps[2].State != "active" {
		t.Fatalf("preparing: %+v", prep.Machine)
	}
	ready := e.object(t.Context(), row("ready", "key", "open"))
	if ready.Machine.SSH == nil || ready.Machine.SSH.User != uuidText(runner) || ready.Machine.SSH.Port != 2222 {
		t.Fatalf("ready: %+v", ready.Machine)
	}
	if closed := e.object(t.Context(), row("running", "key", "closed")); closed.Machine.SSH != nil {
		t.Errorf("ssh shown while access is closed")
	}
	if gone := e.object(t.Context(), repo.ExamAttemptView{Row: repo.GetCurrentExamAttemptRow{State: "submitted"}}); gone.Machine != nil {
		t.Errorf("machine block with no machine")
	}
}
