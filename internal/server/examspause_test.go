package server

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

func pausedView(state string) repo.ExamAttemptView {
	v := preflightView("")
	v.Row.State = state
	return v
}

func TestExamPauseAndResumeAnswers(t *testing.T) {
	cases := []struct {
		name, path string
		st         *fakeExams
		code       int
		want       string
	}{
		{"pause", "pause", &fakeExams{view: pausedView("paused"), found: true}, 200, `"state":"paused"`},
		{"pause used", "pause", &fakeExams{pauseErr: repo.ErrPauseUsed}, 409, `"pause_used"`},
		{"no pause", "pause", &fakeExams{pauseErr: repo.ErrNoPause}, 409, `"no_pause"`},
		{"pause not running", "pause", &fakeExams{pauseErr: repo.ErrExamNotRunning}, 409, `"exam_not_running"`},
		{"pause learner gone", "pause", &fakeExams{pauseErr: repo.ErrLearnerGone}, 401, `"unauthenticated"`},
		{"pause error", "pause", &fakeExams{pauseErr: errors.New("boom")}, 500, `"server_error"`},
		{"pause then no row", "pause", &fakeExams{}, 500, `"server_error"`},
		{"resume", "resume", &fakeExams{view: pausedView("running"), found: true}, 200, `"state":"running"`},
		{"resume not paused", "resume", &fakeExams{resumeErr: repo.ErrExamNotPaused}, 409, `"exam_not_paused"`},
		{"resume error", "resume", &fakeExams{resumeErr: errors.New("boom")}, 500, `"server_error"`},
	}
	for _, c := range cases {
		rec := examCall(examsHandler(c.st, NewRateLimits(1)), http.MethodPost, "/v1/exams/current/"+c.path, "")
		if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.want) || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %s", c.name, rec.Code, rec.Body)
		}
		if len(c.st.pausedBy) != 1 || c.st.pausedBy[0] != activeRow(time.Now(), false).LearnerID {
			t.Errorf("%s: asked for %v, not the session's learner", c.name, c.st.pausedBy)
		}
	}
}

// The runner step runs after the commit and its failure never fails the route: the sweeper retries it.
func TestExamPauseSyncsAccessAndSurvivesARunnerFailure(t *testing.T) {
	for _, down := range []bool{false, true} {
		var log []string
		r := accessRunner{log: &log}
		if down {
			r.keysErr = errors.New("down")
		}
		acc := &ExamAccess{Store: &fakeAccessStore{log: &log, v: repo.ExamAccessView{State: "paused", Access: "open", RunnerID: "r"}}, Runner: r}
		st := &fakeExams{view: pausedView("paused"), found: true}
		h := New(fakeReady{}, Auth{Store: &fakeSessions{row: activeRow(time.Now(), false), learner: repo.Learner{Username: "ada"}}, Exams: &Exams{Store: st, Access: acc}}, NewRateLimits(1), nil, nil)
		rec := examCall(h, http.MethodPost, "/v1/exams/current/pause", "")
		if rec.Code != 200 {
			t.Fatalf("down=%v: %d %s", down, rec.Code, rec.Body)
		}
		want := "view keys:0 disconnect record:paused:closed"
		if down {
			want = "view keys:0"
		}
		if got := strings.Join(log, " "); got != want {
			t.Errorf("down=%v: runner log %q, want %q", down, got, want)
		}
	}
}
