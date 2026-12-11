package server

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

func runningWorkView() repo.ExamAttemptView {
	v := preflightView("")
	v.Row.State = "running"
	v.Checks = nil
	saved := time.Date(2027, 2, 14, 10, 40, 0, 0, time.UTC)
	v.Work = &repo.ExamWork{
		Parts:    []byte(`[{"code":"ticket","title":"A ticket from Javi"},{"code":"brief","title":"A brief"}]`),
		Items:    []byte(`[{"code":"fixes","kind":"machine","part":"ticket","title":"The fixes"},{"code":"reply","kind":"rubric","part":"ticket","title":"Your reply"},{"code":"brief","kind":"rubric","part":"brief","title":"Your questions"}]`),
		Messages: []byte(`{"ticket":{"from":{"name":"Javi","role":"Reception"},"body":"The printer"},"brief":{"from":{"name":"Lucia","role":"Marketing"},"body":"A vague brief"}}`),
		Answers:  map[string]repo.ExamAnswer{"reply": {Body: "Restarted the spooler", SavedAt: saved}},
	}
	return v
}

func TestExamAttemptObjectDrawsThePartsWhileRunning(t *testing.T) {
	st := &fakeExams{view: runningWorkView(), found: true}
	rec := examCall(examsHandler(st, NewRateLimits(1)), http.MethodGet, "/v1/exams/current", "")
	body := rec.Body.String()
	for _, want := range []string{
		`"parts":[{"code":"ticket","title":"A ticket from Javi","from":{"name":"Javi","role":"Reception"},"body":"The printer","items":[`,
		`{"code":"fixes","kind":"machine","title":"The fixes"}`,
		`{"code":"reply","kind":"rubric","title":"Your reply","body":"Restarted the spooler","saved_at":"2027-02-14T10:40:00Z"}`,
		`{"code":"brief","kind":"rubric","title":"Your questions","body":""}`,
	} {
		if rec.Code != 200 || !strings.Contains(body, want) {
			t.Errorf("missing %s in %d %s", want, rec.Code, body)
		}
	}
	v := runningWorkView()
	v.Row.State = "paused"
	v.Work = nil
	rec = examCall(examsHandler(&fakeExams{view: v, found: true}, NewRateLimits(1)), http.MethodGet, "/v1/exams/current", "")
	if strings.Contains(rec.Body.String(), `"parts"`) {
		t.Errorf("a paused attempt shows its parts: %s", rec.Body)
	}
}

func TestExamSaveAnswerAnswers(t *testing.T) {
	saved := time.Date(2027, 2, 14, 10, 41, 2, 500, time.UTC)
	cases := []struct {
		name, path, body string
		st               *fakeExams
		code             int
		want             string
		calls            int
	}{
		{"saved", "reply", `{"body":"hello"}`, &fakeExams{saveAt: saved}, 200, `"saved_at":"2027-02-14T10:41:02.0000005Z"`, 1},
		{"empty body is a save", "reply", `{"body":""}`, &fakeExams{saveAt: saved}, 200, `"saved_at"`, 1},
		{"largest", "reply", `{"body":"` + strings.Repeat("a", 20000) + `"}`, &fakeExams{saveAt: saved}, 200, `"saved_at"`, 1},
		{"too many characters", "reply", `{"body":"` + strings.Repeat("a", 20001) + `"}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"too many bytes", "reply", `{"body":"` + strings.Repeat("a", 200000) + `"}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"largest in bytes", "reply", `{"body":"` + strings.Repeat("é", 12288) + `"}`, &fakeExams{saveAt: saved}, 200, `"saved_at"`, 1},
		{"largest three-byte", "reply", `{"body":"` + strings.Repeat("世", 8192) + `"}`, &fakeExams{saveAt: saved}, 200, `"saved_at"`, 1},
		{"one byte over", "reply", `{"body":"` + strings.Repeat("é", 12288) + `a"}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"20000 three-byte characters", "reply", `{"body":"` + strings.Repeat("世", 20000) + `"}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"nul", "reply", `{"body":"a\u0000b"}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"no body", "reply", `{}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"null body", "reply", `{"body":null}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"unknown field", "reply", `{"body":"a","x":1}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"bad item", "Bad_Item", `{"body":"a"}`, &fakeExams{}, 404, `"not_found"`, 0},
		{"not a rubric item", "fixes", `{"body":"a"}`, &fakeExams{saveErr: repo.ErrExamItemNotFound}, 404, `"not_found"`, 1},
		{"not running", "reply", `{"body":"a"}`, &fakeExams{saveErr: repo.ErrExamNotRunning}, 409, `"exam_not_running"`, 1},
		{"learner gone", "reply", `{"body":"a"}`, &fakeExams{saveErr: repo.ErrLearnerGone}, 401, `"unauthenticated"`, 1},
		{"error", "reply", `{"body":"a"}`, &fakeExams{saveErr: errors.New("boom")}, 500, `"server_error"`, 1},
	}
	for _, c := range cases {
		rec := examCall(examsHandler(c.st, NewRateLimits(1)), http.MethodPut, "/v1/exams/current/answers/"+c.path, c.body)
		if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.want) || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %s", c.name, rec.Code, rec.Body)
		}
		if len(c.st.saves) != c.calls {
			t.Errorf("%s: %d saves", c.name, len(c.st.saves))
		}
		if c.calls == 1 && (c.st.saves[0].item != c.path || c.st.saves[0].learner != activeRow(time.Now(), false).LearnerID) {
			t.Errorf("%s: saved %+v", c.name, c.st.saves[0])
		}
	}
}

func TestExamSubmitAnswers(t *testing.T) {
	submitted := runningWorkView()
	submitted.Row.State = "submitted"
	submitted.Work = nil
	cases := []struct {
		name, body string
		st         *fakeExams
		code       int
		want       string
		calls      int
	}{
		{"submitted", `{"confirm":true}`, &fakeExams{view: submitted, found: true}, 200, `"state":"submitted"`, 1},
		{"not confirmed", `{"confirm":false}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"no body", ``, &fakeExams{}, 400, `"bad_request"`, 0},
		{"unknown field", `{"confirm":true,"x":1}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"not running", `{"confirm":true}`, &fakeExams{submitErr: repo.ErrExamNotRunning}, 409, `"exam_not_running"`, 1},
		{"machine lost", `{"confirm":true}`, &fakeExams{submitErr: repo.ErrExamMachineLost}, 409, `"exam_machine_lost"`, 1},
		{"learner gone", `{"confirm":true}`, &fakeExams{submitErr: repo.ErrLearnerGone}, 401, `"unauthenticated"`, 1},
		{"error", `{"confirm":true}`, &fakeExams{submitErr: errors.New("boom")}, 500, `"server_error"`, 1},
		{"submitted but unreadable", `{"confirm":true}`, &fakeExams{}, 500, `"server_error"`, 1},
	}
	for _, c := range cases {
		rec := examCall(examsHandler(c.st, NewRateLimits(1)), http.MethodPost, "/v1/exams/current/submit", c.body)
		if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.want) || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %s", c.name, rec.Code, rec.Body)
		}
		if len(c.st.submits) != c.calls || (c.calls == 1 && c.st.submits[0] != activeRow(time.Now(), false).LearnerID) {
			t.Errorf("%s: submits %v", c.name, c.st.submits)
		}
	}
}

// Autosave has its own budget (design 3.13: 120 a minute), so typing never spends the 10 a minute of the writes, and a
// submit spends the writes.
func TestExamSavesHaveTheirOwnBudget(t *testing.T) {
	rl := testLimits(1)
	rl.ExamSaves = newMemLimiter(3, time.Minute, 100, (&clock{t: time.Unix(1000, 0)}).now)
	h := examsHandler(&fakeExams{view: runningWorkView(), found: true}, rl)
	for i := range 4 {
		rec := examCall(h, http.MethodPut, "/v1/exams/current/answers/reply", `{"body":"a"}`)
		want := 200
		if i == 3 {
			want = 429
		}
		if rec.Code != want {
			t.Errorf("save %d: %d", i, rec.Code)
		}
	}
	if rec := examCall(h, http.MethodPost, "/v1/exams/current/submit", `{"confirm":true}`); rec.Code != 200 {
		t.Errorf("first submit: %d %s", rec.Code, rec.Body)
	}
	if rec := examCall(h, http.MethodPost, "/v1/exams/current/submit", `{"confirm":true}`); rec.Code != 429 {
		t.Errorf("second submit on a write budget of 1: %d", rec.Code)
	}
}

func TestNewRateLimitsGivesExamSaves120AMinute(t *testing.T) {
	rl := NewRateLimits(1)
	for i := range 120 {
		if ok, _ := rl.ExamSaves.Allow("learner:x"); !ok {
			t.Fatalf("save %d refused", i)
		}
	}
	if ok, _ := rl.ExamSaves.Allow("learner:x"); ok {
		t.Error("121st save allowed")
	}
}
