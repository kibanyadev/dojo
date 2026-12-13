package server

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

func submittedView(closed bool) repo.ExamAttemptView {
	v := preflightView("")
	v.Row.State = "submitted"
	v.Checks = nil
	v.Defend = &repo.ExamDefend{Questions: []string{"q1", "q2", "q3"}, Answers: []string{"a1", "", ""},
		ClosesAt: time.Date(2027, 2, 14, 13, 12, 0, 0, time.UTC), Closed: closed}
	return v
}

func TestExamAttemptObjectDrawsDefend(t *testing.T) {
	rec := examCall(examsHandler(&fakeExams{view: submittedView(false), found: true}, NewRateLimits(1)), http.MethodGet, "/v1/exams/current", "")
	want := `"defend":{"questions":["q1","q2","q3"],"answers":["a1","",""],"closes_at":"2027-02-14T13:12:00Z","closed":false}`
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), want) {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	rec = examCall(examsHandler(&fakeExams{view: runningWorkView(), found: true}, NewRateLimits(1)), http.MethodGet, "/v1/exams/current", "")
	if !strings.Contains(rec.Body.String(), `"defend":null`) {
		t.Errorf("running attempt: %s", rec.Body)
	}
}

func TestExamAttemptObjectDefendPreparing(t *testing.T) {
	v := submittedView(false)
	v.Defend = &repo.ExamDefend{Questions: []string{}, Answers: []string{}, Preparing: true}
	rec := examCall(examsHandler(&fakeExams{view: v, found: true}, NewRateLimits(1)), http.MethodGet, "/v1/exams/current", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"defend":{"preparing":true}`) {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

func TestExamSaveDefendAnswers(t *testing.T) {
	saved := time.Date(2027, 2, 14, 10, 41, 2, 0, time.UTC)
	cases := []struct {
		name, n, body string
		st            *fakeExams
		code          int
		want          string
		calls         int
	}{
		{"saved", "2", `{"answer":"why"}`, &fakeExams{saveAt: saved}, 200, `"saved_at":"2027-02-14T10:41:02Z"`, 1},
		{"empty draft", "1", `{"answer":""}`, &fakeExams{saveAt: saved}, 200, `"saved_at"`, 1},
		{"largest", "3", `{"answer":"` + strings.Repeat("a", 2000) + `"}`, &fakeExams{saveAt: saved}, 200, `"saved_at"`, 1},
		{"too long", "1", `{"answer":"` + strings.Repeat("a", 2001) + `"}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"nul", "1", `{"answer":"a\u0000"}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"no answer", "1", `{}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"unknown field", "1", `{"answer":"a","x":1}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"zero", "0", `{"answer":"a"}`, &fakeExams{}, 404, `"not_found"`, 0},
		{"four", "4", `{"answer":"a"}`, &fakeExams{}, 404, `"not_found"`, 0},
		{"two digits", "12", `{"answer":"a"}`, &fakeExams{}, 404, `"not_found"`, 0},
		{"closed", "1", `{"answer":"a"}`, &fakeExams{defendErr: repo.ErrExamDefendClosed}, 409, `"defend_closed"`, 1},
		{"learner gone", "1", `{"answer":"a"}`, &fakeExams{defendErr: repo.ErrLearnerGone}, 401, `"unauthenticated"`, 1},
		{"error", "1", `{"answer":"a"}`, &fakeExams{defendErr: errors.New("boom")}, 500, `"server_error"`, 1},
	}
	for _, c := range cases {
		rec := examCall(examsHandler(c.st, NewRateLimits(1)), http.MethodPut, "/v1/exams/current/defend/"+c.n, c.body)
		if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.want) || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %s", c.name, rec.Code, rec.Body)
		}
		if len(c.st.defends) != c.calls {
			t.Errorf("%s: %d saves", c.name, len(c.st.defends))
		}
	}
}

func TestExamCloseDefendAnswers(t *testing.T) {
	cases := []struct {
		name, body string
		st         *fakeExams
		code       int
		want       string
		calls      int
	}{
		{"sent", `{"skipped":false}`, &fakeExams{view: submittedView(true), found: true}, 200, `"closed":true`, 1},
		{"skipped", `{"skipped":true}`, &fakeExams{view: submittedView(true), found: true}, 200, `"closed":true`, 1},
		{"no body", ``, &fakeExams{}, 400, `"bad_request"`, 0},
		{"no field", `{}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"unknown field", `{"skipped":true,"x":1}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"closed", `{"skipped":true}`, &fakeExams{closeErr: repo.ErrExamDefendClosed}, 409, `"defend_closed"`, 1},
		{"learner gone", `{"skipped":true}`, &fakeExams{closeErr: repo.ErrLearnerGone}, 401, `"unauthenticated"`, 1},
		{"error", `{"skipped":true}`, &fakeExams{closeErr: errors.New("boom")}, 500, `"server_error"`, 1},
		{"closed but unreadable", `{"skipped":true}`, &fakeExams{}, 500, `"server_error"`, 1},
	}
	for _, c := range cases {
		rec := examCall(examsHandler(c.st, NewRateLimits(1)), http.MethodPost, "/v1/exams/current/defend/close", c.body)
		if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.want) || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %s", c.name, rec.Code, rec.Body)
		}
		if len(c.st.closes) != c.calls {
			t.Errorf("%s: closes %v", c.name, c.st.closes)
		}
	}
}

// Defend drafts spend the exam saves budget, never the writes; the close spends the writes.
func TestExamDefendBudgets(t *testing.T) {
	rl := testLimits(1)
	rl.ExamSaves = newMemLimiter(2, time.Minute, 100, (&clock{t: time.Unix(1000, 0)}).now)
	h := examsHandler(&fakeExams{view: submittedView(true), found: true}, rl)
	for i, want := range []int{200, 200, 429} {
		if rec := examCall(h, http.MethodPut, "/v1/exams/current/defend/1", `{"answer":"a"}`); rec.Code != want {
			t.Errorf("save %d: %d", i, rec.Code)
		}
	}
	if rec := examCall(h, http.MethodPost, "/v1/exams/current/defend/close", `{"skipped":false}`); rec.Code != 200 {
		t.Errorf("close: %d %s", rec.Code, rec.Body)
	}
	if rec := examCall(h, http.MethodPost, "/v1/exams/current/defend/close", `{"skipped":false}`); rec.Code != 429 {
		t.Errorf("second close on a write budget of 1: %d", rec.Code)
	}
}
