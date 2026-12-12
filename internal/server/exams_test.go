package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/exam/eligibility"
	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

type fakeExams struct {
	rules    repo.ExamRules
	rulesErr error
	start    repo.StartExamPreflightResult
	startErr error
	view     repo.ExamAttemptView
	found    bool
	curErr   error
	putErr   error
	cancelOK bool
	cancel   error

	begin    repo.ExamAttemptView
	beginErr error

	term    repo.ExamTerminalTarget
	termErr error

	pauseErr, resumeErr error
	pausedBy            []pgtype.UUID

	saveErr, submitErr  error
	saveAt              time.Time
	saves               []savedAnswer
	submits             []pgtype.UUID
	defendErr, closeErr error
	defends             []savedDefend
	closes              []bool
	appealErr           error
	appeals             []string

	beginGot []pgtype.UUID
	startGot []repo.StartExamPreflightParams
	putGot   []repo.PutExamPreflightParams
	asked    []pgtype.UUID
}

func (f *fakeExams) ExamRules(_ context.Context, l pgtype.UUID, _ string) (repo.ExamRules, error) {
	f.asked = append(f.asked, l)
	return f.rules, f.rulesErr
}

func (f *fakeExams) StartExamPreflight(_ context.Context, p repo.StartExamPreflightParams) (repo.StartExamPreflightResult, error) {
	f.startGot = append(f.startGot, p)
	return f.start, f.startErr
}

func (f *fakeExams) StartExam(_ context.Context, l pgtype.UUID) (repo.ExamAttemptView, error) {
	f.beginGot = append(f.beginGot, l)
	return f.begin, f.beginErr
}

func (f *fakeExams) CurrentExamAttempt(_ context.Context, l pgtype.UUID) (repo.ExamAttemptView, bool, error) {
	f.asked = append(f.asked, l)
	return f.view, f.found, f.curErr
}

func (f *fakeExams) PutExamPreflight(_ context.Context, p repo.PutExamPreflightParams) (repo.ExamAttemptView, error) {
	f.putGot = append(f.putGot, p)
	return f.view, f.putErr
}

func (f *fakeExams) CancelExam(_ context.Context, l pgtype.UUID) (bool, error) {
	f.asked = append(f.asked, l)
	return f.cancelOK, f.cancel
}

func (f *fakeExams) ExamTerminal(_ context.Context, l pgtype.UUID) (repo.ExamTerminalTarget, error) {
	f.asked = append(f.asked, l)
	return f.term, f.termErr
}

func (f *fakeExams) ExamTerminalStatus(context.Context, pgtype.UUID, pgtype.UUID) (repo.ExamTerminalStatus, error) {
	return repo.ExamTerminalStatus{Found: true, AttemptState: "running"}, nil
}

func (f *fakeExams) PauseExam(_ context.Context, l pgtype.UUID) (pgtype.UUID, error) {
	f.pausedBy = append(f.pausedBy, l)
	return pgtype.UUID{Bytes: [16]byte{9}, Valid: true}, f.pauseErr
}
func (f *fakeExams) ResumeExam(_ context.Context, l pgtype.UUID) (pgtype.UUID, error) {
	f.pausedBy = append(f.pausedBy, l)
	return pgtype.UUID{Bytes: [16]byte{9}, Valid: true}, f.resumeErr
}

type savedAnswer struct {
	learner pgtype.UUID
	item    string
	body    string
}

func (f *fakeExams) SaveExamAnswer(_ context.Context, l pgtype.UUID, item, body string) (time.Time, error) {
	f.saves = append(f.saves, savedAnswer{l, item, body})
	return f.saveAt, f.saveErr
}

func (f *fakeExams) SubmitExam(_ context.Context, l pgtype.UUID) error {
	f.submits = append(f.submits, l)
	return f.submitErr
}

func examsHandler(st *fakeExams, rl *RateLimits) http.Handler {
	f := &fakeSessions{row: activeRow(time.Now(), false), learner: repo.Learner{Username: "ada"}}
	return New(fakeReady{}, Auth{Store: f, Exams: &Exams{Store: st}}, rl, nil, nil)
}

func examCall(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(CSRFHeader, "1")
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: goodToken})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func preflightView(report string) repo.ExamAttemptView {
	return repo.ExamAttemptView{
		Row:    repo.GetCurrentExamAttemptRow{State: "preflight", RoleSlug: "support-l1", RoleTitle: "Support L1", TimeFactor: 1, PauseS: 900, Preflight: []byte(report)},
		Checks: &repo.ExamServerChecks{Rules: true, HostedLab: true, ExamSlot: false},
		MinCLI: "0.9.0",
	}
}

func TestExamRulesAnswers(t *testing.T) {
	later := time.Date(2027, 2, 21, 10, 0, 0, 0, time.UTC)
	rules := repo.ExamRules{
		Role:  repo.GetExamRoleRow{Slug: "support-l1", Title: "Support L1"},
		Def:   &repo.GetExamDefRow{DurationS: 10800, PauseS: 900, PassItems: 4, TestOut: true, Parts: []byte(`[{"code":"ticket","title":"T"}]`)},
		Items: 5, Ready: true, TimeFactor: 1.5,
		Reasons: []eligibility.Reason{{Code: "tickets_left", Count: 3}, {Code: "retry_wait", RetryAfter: &later}},
	}
	cases := []struct {
		name string
		path string
		st   *fakeExams
		code int
		want []string
	}{
		{"rules", "/v1/exams/support-l1", &fakeExams{rules: rules}, 200, []string{
			`"role":"support-l1"`, `"ready":true`, `"duration_s":10800`, `"pass_items":4`, `"items_total":5`, `"time_factor":1.5`,
			`"parts":[{"code":"ticket","title":"T"}]`, `"test_out_allowed":true`, `"can_start":false`,
			`"reasons":[{"code":"tickets_left","count":3},{"code":"retry_wait","retry_after":"2027-02-21T10:00:00Z"}]`, `"passed":false`, `"current":null`}},
		{"eligible has an empty array", "/v1/exams/support-l1", &fakeExams{rules: repo.ExamRules{Role: rules.Role, Reasons: []eligibility.Reason{}, TimeFactor: 1}}, 200,
			[]string{`"can_start":true`, `"reasons":[]`, `"parts":[]`, `"time_factor":1`}},
		{"no such exam", "/v1/exams/nope", &fakeExams{rulesErr: repo.ErrExamNotFound}, 404, []string{`"not_found"`}},
		{"bad slug", "/v1/exams/Bad_Slug", &fakeExams{}, 404, []string{`"not_found"`}},
		{"error", "/v1/exams/support-l1", &fakeExams{rulesErr: context.DeadlineExceeded}, 500, []string{`"server_error"`}},
	}
	for _, c := range cases {
		rec := examCall(examsHandler(c.st, NewRateLimits(1)), http.MethodGet, c.path, "")
		body := rec.Body.String()
		if rec.Code != c.code || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %s %v", c.name, rec.Code, body, rec.Header())
		}
		for _, w := range c.want {
			if !strings.Contains(body, w) {
				t.Errorf("%s: %s lacks %s", c.name, body, w)
			}
		}
	}
}

// gatedRunner answers Health only when told to, and counts the calls.
type gatedRunner struct {
	calls   atomic.Int32
	release chan struct{}
	key     string
	err     error
}

func (g *gatedRunner) Health(context.Context) (runnerapi.Health, error) {
	g.calls.Add(1)
	<-g.release
	return runnerapi.Health{GatewayHostKey: g.key}, g.err
}

func rulesBody(t *testing.T, gw *Gateway) string {
	t.Helper()
	rules := repo.ExamRules{Role: repo.GetExamRoleRow{Slug: "support-l1"}, Reasons: []eligibility.Reason{}}
	f := &fakeSessions{row: activeRow(time.Now(), false), learner: repo.Learner{Username: "ada"}}
	h := New(fakeReady{}, Auth{Store: f, Exams: &Exams{Store: &fakeExams{rules: rules}, Gateway: gw}}, NewRateLimits(1), nil, nil)
	rec := examCall(h, http.MethodGet, "/v1/exams/support-l1", "")
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestExamRulesGatewayBlock(t *testing.T) {
	r := &gatedRunner{release: make(chan struct{}), key: "ssh-ed25519 AAAA"}
	gw := &Gateway{Host: "gw.example.com", Port: 2222, Runner: r}
	if body := rulesBody(t, gw); strings.Contains(body, `"gateway"`) {
		t.Fatalf("an uncached request waited for the key or showed it: %s", body)
	}
	waitFor(t, "the refresh to call the runner", func() bool { return r.calls.Load() == 1 })
	close(r.release)
	waitFor(t, "the key to be cached", func() bool { return gw.CachedHostKey() != "" })
	body := rulesBody(t, gw)
	if want := `"gateway":{"host":"gw.example.com","port":2222,"host_key":"ssh-ed25519 AAAA"}`; !strings.Contains(body, want) {
		t.Errorf("%s lacks %s", body, want)
	}
	if strings.Contains(body, `"user"`) || r.calls.Load() != 1 {
		t.Errorf("user in block or extra refresh (%d): %s", r.calls.Load(), body)
	}
	if body := rulesBody(t, nil); strings.Contains(body, `"gateway"`) {
		t.Errorf("no gateway: %s", body)
	}
}

func TestGatewayRefreshIsSingleFlight(t *testing.T) {
	r := &gatedRunner{release: make(chan struct{}), key: "k"}
	gw := &Gateway{Host: "h", Port: 1, Runner: r}
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() { defer wg.Done(); _ = gw.CachedOrRefresh() }()
	}
	wg.Wait()
	waitFor(t, "the refresh to call the runner", func() bool { return r.calls.Load() >= 1 })
	time.Sleep(50 * time.Millisecond)
	if n := r.calls.Load(); n != 1 {
		t.Errorf("%d refreshes started", n)
	}
	close(r.release)
	waitFor(t, "the key", func() bool { return gw.CachedOrRefresh() == "k" })
}

func TestGatewayRefreshBacksOffAfterAFailure(t *testing.T) {
	r := &gatedRunner{release: make(chan struct{}), err: errors.New("down")}
	close(r.release)
	gw := &Gateway{Host: "h", Port: 1, Runner: r}
	gw.CachedOrRefresh()
	waitFor(t, "the failed refresh to finish", func() bool { return r.calls.Load() == 1 && !gw.refreshing.Load() })
	for range 5 {
		gw.CachedOrRefresh()
	}
	time.Sleep(50 * time.Millisecond)
	if n := r.calls.Load(); n != 1 {
		t.Fatalf("%d calls during the backoff", n)
	}
	gw.retryAt.Store(time.Now().Add(-time.Second).UnixNano())
	gw.CachedOrRefresh()
	waitFor(t, "the retry after the backoff", func() bool { return r.calls.Load() == 2 })
}

func TestExamRulesCurrentRef(t *testing.T) {
	id := pgtype.UUID{Bytes: [16]byte{1}, Valid: true}
	st := &fakeExams{rules: repo.ExamRules{Role: repo.GetExamRoleRow{Slug: "support-l1"}, Current: &repo.ExamRef{ID: id, State: "preflight"}}}
	rec := examCall(examsHandler(st, NewRateLimits(1)), http.MethodGet, "/v1/exams/support-l1", "")
	if !strings.Contains(rec.Body.String(), `"current":{"id":"01000000-0000-0000-0000-000000000000","state":"preflight"}`) {
		t.Fatal(rec.Body)
	}
}

func TestExamCurrentIsTheSessionsLearner(t *testing.T) {
	st := &fakeExams{}
	h := examsHandler(st, NewRateLimits(1))
	if rec := examCall(h, http.MethodGet, "/v1/exams/current", ""); rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"attempt":null}` {
		t.Fatalf("none: %d %s", rec.Code, rec.Body)
	}
	if len(st.asked) != 1 || st.asked[0] != activeRow(time.Now(), false).LearnerID {
		t.Fatalf("asked %v", st.asked)
	}
	st.view, st.found = preflightView(""), true
	rec := examCall(h, http.MethodGet, "/v1/exams/current", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"state":"preflight"`) {
		t.Fatalf("found: %d %s", rec.Code, rec.Body)
	}
	st.curErr = context.DeadlineExceeded
	if rec := examCall(h, http.MethodGet, "/v1/exams/current", ""); rec.Code != 500 {
		t.Fatalf("error: %d", rec.Code)
	}
}

func TestPostExamAttempts(t *testing.T) {
	view := preflightView("")
	cases := []struct {
		name string
		body string
		st   *fakeExams
		code int
		want string
		test bool
	}{
		{"created", `{}`, &fakeExams{start: repo.StartExamPreflightResult{Attempt: view, Created: true}}, 201, `"state":"preflight"`, false},
		{"empty body", ``, &fakeExams{start: repo.StartExamPreflightResult{Attempt: view, Created: true}}, 201, `"attempt"`, false},
		{"test out", `{"test_out":true}`, &fakeExams{start: repo.StartExamPreflightResult{Attempt: view, Created: true}}, 201, `"attempt"`, true},
		{"already open", `{}`, &fakeExams{start: repo.StartExamPreflightResult{Attempt: view}}, 200, `"attempt"`, false},
		{"unknown field", `{"x":1}`, &fakeExams{}, 400, `"bad_request"`, false},
		{"not json", `nope`, &fakeExams{}, 400, `"bad_request"`, false},
		{"not eligible", `{}`, &fakeExams{startErr: &repo.ExamNotEligibleError{Reasons: []eligibility.Reason{{Code: "tickets_left", Count: 2}}}}, 403,
			`{"error":"exam_not_eligible","reasons":[{"code":"tickets_left","count":2}]}`, false},
		{"no such exam", `{}`, &fakeExams{startErr: repo.ErrExamNotFound}, 404, `"not_found"`, false},
		{"learner gone", `{}`, &fakeExams{startErr: repo.ErrLearnerGone}, 401, `"unauthenticated"`, false},
		{"error", `{}`, &fakeExams{startErr: errors.New("boom")}, 500, `"server_error"`, false},
		{"canceled meanwhile", `{}`, &fakeExams{startErr: repo.ErrExamAttemptGone}, 404, `"not_found"`, false},
	}
	{
		// A bearer call with no body and no Content-Type at all: the body is optional.
		st := &fakeExams{start: repo.StartExamPreflightResult{Attempt: view, Created: true}}
		f := &fakeSessions{cli: activeCLI(time.Now(), false), learner: repo.Learner{Username: "ada"}}
		h := New(fakeReady{}, Auth{Store: f, Exams: &Exams{Store: st}}, NewRateLimits(1), nil, nil)
		req := httptest.NewRequest(http.MethodPost, "/v1/exams/support-l1/attempts", nil)
		req.Header.Set("Authorization", "Bearer "+goodCLIToken)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 201 || len(st.startGot) != 1 {
			t.Errorf("no header: %d %s", rec.Code, rec.Body)
		}
	}
	for _, c := range cases {
		rec := examCall(examsHandler(c.st, NewRateLimits(1)), http.MethodPost, "/v1/exams/support-l1/attempts", c.body)
		if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.want) || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %s", c.name, rec.Code, rec.Body)
		}
		if c.code != 400 {
			if len(c.st.startGot) != 1 || c.st.startGot[0].Role != "support-l1" || c.st.startGot[0].TestOut != c.test ||
				c.st.startGot[0].LearnerID != activeRow(time.Now(), false).LearnerID {
				t.Errorf("%s: store got %+v", c.name, c.st.startGot)
			}
		} else if len(c.st.startGot) != 0 {
			t.Errorf("%s: the store was called for a refused request", c.name)
		}
	}
}

func TestPostExamStart(t *testing.T) {
	view := repo.ExamAttemptView{Row: repo.GetCurrentExamAttemptRow{State: "preparing", RoleSlug: "support-l1", RoleTitle: "Support L1", TimeFactor: 1.5, PauseS: 900}}
	cases := []struct {
		name  string
		body  string
		st    *fakeExams
		code  int
		want  string
		calls int
	}{
		{"preparing", `{"confirm_time":true}`, &fakeExams{begin: view}, 202, `"state":"preparing"`, 1},
		{"no confirmation", `{"confirm_time":false}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"missing confirmation", `{}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"no body", ``, &fakeExams{}, 400, `"bad_request"`, 0},
		{"unknown field", `{"confirm_time":true,"x":1}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"not json", `nope`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"not in preflight", `{"confirm_time":true}`, &fakeExams{beginErr: repo.ErrNotPreflight}, 409, `"not_preflight"`, 1},
		{"a lab is open", `{"confirm_time":true}`, &fakeExams{beginErr: repo.ErrLabActive}, 409, `"lab_open"`, 1},
		{"no slot", `{"confirm_time":true}`, &fakeExams{beginErr: repo.ErrExamFull}, 503, `"exam_full"`, 1},
		{"not eligible now", `{"confirm_time":true}`, &fakeExams{beginErr: &repo.ExamNotEligibleError{Reasons: []eligibility.Reason{{Code: "tickets_left", Count: 1}}}}, 403,
			`{"error":"exam_not_eligible","reasons":[{"code":"tickets_left","count":1}]}`, 1},
		{"no such exam", `{"confirm_time":true}`, &fakeExams{beginErr: repo.ErrExamNotFound}, 404, `"not_found"`, 1},
		{"canceled meanwhile", `{"confirm_time":true}`, &fakeExams{beginErr: repo.ErrExamAttemptGone}, 404, `"not_found"`, 1},
		{"learner gone", `{"confirm_time":true}`, &fakeExams{beginErr: repo.ErrLearnerGone}, 401, `"unauthenticated"`, 1},
		{"error", `{"confirm_time":true}`, &fakeExams{beginErr: errors.New("boom")}, 500, `"server_error"`, 1},
	}
	for _, c := range cases {
		rec := examCall(examsHandler(c.st, NewRateLimits(1)), http.MethodPost, "/v1/exams/current/start", c.body)
		if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.want) || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %s", c.name, rec.Code, rec.Body)
		}
		if len(c.st.beginGot) != c.calls || (c.calls == 1 && c.st.beginGot[0] != activeRow(time.Now(), false).LearnerID) {
			t.Errorf("%s: store got %v, want %d call for the session's learner", c.name, c.st.beginGot, c.calls)
		}
	}
}

func TestPutExamPreflightValidation(t *testing.T) {
	st := &fakeExams{view: preflightView(`{"cli_version":"1.0.0","ssh":"ok","local_lab":false}`)}
	cases := []struct {
		name, body string
		code       int
	}{
		{"ok", `{"cli_version":"1.0.0","ssh":"ok","local_lab":false}`, 200},
		{"failed ssh", `{"cli_version":"1.0.0","ssh":"failed","local_lab":true}`, 200},
		{"skipped ssh", `{"cli_version":"dev","ssh":"skipped","local_lab":false}`, 200},
		{"missing version", `{"ssh":"ok","local_lab":false}`, 400},
		{"missing ssh", `{"cli_version":"1.0.0","local_lab":false}`, 400},
		{"missing local_lab", `{"cli_version":"1.0.0","ssh":"ok"}`, 400},
		{"bad ssh value", `{"cli_version":"1.0.0","ssh":"maybe","local_lab":false}`, 400},
		{"bad version", `{"cli_version":"1 0 0\n","ssh":"ok","local_lab":false}`, 400},
		{"long version", `{"cli_version":"` + strings.Repeat("1", 33) + `","ssh":"ok","local_lab":false}`, 400},
		{"unknown field", `{"cli_version":"1.0.0","ssh":"ok","local_lab":false,"x":1}`, 400},
		{"key on a cookie call", `{"cli_version":"1.0.0","ssh":"ok","local_lab":false,"ssh_public_key":"ssh-ed25519 AAAA"}`, 400},
		{"empty", ``, 400},
	}
	for _, c := range cases {
		before := len(st.putGot)
		rec := examCall(examsHandler(st, NewRateLimits(1)), http.MethodPut, "/v1/exams/current/preflight", c.body)
		if rec.Code != c.code {
			t.Errorf("%s: %d %s", c.name, rec.Code, rec.Body)
		}
		if called := len(st.putGot) > before; called != (c.code == 200) {
			t.Errorf("%s: store called = %v", c.name, called)
		}
	}
	if got := st.putGot[0].Report; got.CLIVersion != "1.0.0" || got.SSH != "ok" || got.LocalLab || got.ReportedAt == "" {
		t.Fatalf("report %+v", got)
	}
}

func TestPutExamPreflightErrors(t *testing.T) {
	body := `{"cli_version":"1.0.0","ssh":"ok","local_lab":false}`
	for _, c := range []struct {
		err  error
		code int
		want string
	}{
		{repo.ErrNotPreflight, 409, `"not_preflight"`}, {repo.ErrLearnerGone, 401, `"unauthenticated"`}, {errors.New("boom"), 500, `"server_error"`},
	} {
		rec := examCall(examsHandler(&fakeExams{putErr: c.err}, NewRateLimits(1)), http.MethodPut, "/v1/exams/current/preflight", body)
		if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%v: %d %s", c.err, rec.Code, rec.Body)
		}
	}
}

func TestDeleteExamCurrent(t *testing.T) {
	for _, c := range []struct {
		name string
		st   *fakeExams
		code int
	}{
		{"canceled", &fakeExams{cancelOK: true}, 204}, {"none is still 204", &fakeExams{}, 204},
		{"started", &fakeExams{cancel: repo.ErrExamStarted}, 409}, {"error", &fakeExams{cancel: errors.New("boom")}, 500},
	} {
		rec := examCall(examsHandler(c.st, NewRateLimits(1)), http.MethodDelete, "/v1/exams/current", "")
		if rec.Code != c.code || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %s", c.name, rec.Code, rec.Body)
		}
		if c.code == 409 && !strings.Contains(rec.Body.String(), `"exam_started"`) {
			t.Errorf("%s: %s", c.name, rec.Body)
		}
	}
}

func TestExamRoutesNeedASessionAndCSRF(t *testing.T) {
	st := &fakeExams{}
	h := examsHandler(st, NewRateLimits(1))
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/v1/exams/support-l1"}, {http.MethodGet, "/v1/exams/current"}, {http.MethodPost, "/v1/exams/support-l1/attempts"},
		{http.MethodPut, "/v1/exams/current/preflight"}, {http.MethodDelete, "/v1/exams/current"},
		{http.MethodPost, "/v1/exams/current/start"},
	} {
		req := httptest.NewRequest(c.method, c.path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Errorf("%s %s anonymous: %d", c.method, c.path, rec.Code)
		}
		if c.method == http.MethodGet {
			continue
		}
		req = httptest.NewRequest(c.method, c.path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: SessionCookie, Value: goodToken})
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 403 || !strings.Contains(rec.Body.String(), "csrf_rejected") {
			t.Errorf("%s %s without the CSRF header: %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
	if len(st.asked)+len(st.startGot)+len(st.putGot)+len(st.beginGot) != 0 {
		t.Fatal("the store was reached without a session")
	}
}

func TestExamRoutesAreOutWithoutAStore(t *testing.T) {
	f := &fakeSessions{row: activeRow(time.Now(), false), learner: repo.Learner{Username: "ada"}}
	h := New(fakeReady{}, Auth{Store: f}, NewRateLimits(1), nil, nil)
	if rec := examCall(h, http.MethodGet, "/v1/exams/current", ""); rec.Code != 404 {
		t.Fatalf("%d", rec.Code)
	}
}

func TestExamRoutesTakeTheBudgets(t *testing.T) {
	st := &fakeExams{}
	rl := NewRateLimits(1)
	rl.Read = newMemLimiter(1, time.Hour, 100, time.Now)
	h := examsHandler(st, rl)
	examCall(h, http.MethodGet, "/v1/exams/current", "")
	if rec := examCall(h, http.MethodGet, "/v1/exams/support-l1", ""); rec.Code != 429 {
		t.Fatalf("read budget on the rules: %d", rec.Code)
	}
	rl = NewRateLimits(1)
	rl.Write = newMemLimiter(1, time.Hour, 100, time.Now)
	h = examsHandler(st, rl)
	examCall(h, http.MethodDelete, "/v1/exams/current", "")
	for _, c := range []struct{ method, path, body string }{
		{http.MethodDelete, "/v1/exams/current", ""}, {http.MethodPost, "/v1/exams/support-l1/attempts", `{}`},
		{http.MethodPut, "/v1/exams/current/preflight", `{}`}, {http.MethodPost, "/v1/exams/current/start", `{"confirm_time":true}`},
	} {
		if rec := examCall(h, c.method, c.path, c.body); rec.Code != 429 {
			t.Errorf("write budget on %s %s: %d", c.method, c.path, rec.Code)
		}
	}
}

func TestExamAttemptObjectPreflight(t *testing.T) {
	now := time.Date(2027, 2, 14, 10, 42, 5, 0, time.UTC)
	report := `{"cli_version":"0.9.1","ssh":"failed","local_lab":true}`
	b, _ := json.Marshal(examAttemptObject(preflightView(report), now))
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["server_now"] != "2027-02-14T10:42:05Z" || m["state"] != "preflight" || m["role"] != "support-l1" || m["time_factor"] != float64(1) {
		t.Fatalf("object: %s", b)
	}
	for _, k := range []string{"machine", "parts"} {
		if _, ok := m[k]; ok {
			t.Errorf("%s must not be drawn yet", k)
		}
	}
	for _, k := range []string{"defend", "result", "submitted_at", "submit_reason"} {
		if v, ok := m[k]; !ok || v != nil {
			t.Errorf("%s = %v, want null", k, v)
		}
	}
	clock := m["clock"].(map[string]any)
	if clock["started_at"] != nil || clock["pause_s"] != float64(900) || clock["pause_used"] != false || clock["pause_ends_at"] != nil {
		t.Fatalf("clock: %v", clock)
	}
	want := `[{"id":"rules","status":"ok"},{"id":"hosted_lab","status":"ok"},{"id":"exam_slot","status":"failed"},` +
		`{"id":"cli_version","status":"ok","version":"0.9.1"},{"id":"ssh","status":"warn"},{"id":"local_lab","status":"warn"}]`
	if got, _ := json.Marshal(m["preflight"]); string(got) != want {
		t.Fatalf("preflight %s\nwant %s", got, want)
	}
}

func TestExamPreflightLinesWithoutAReport(t *testing.T) {
	got, _ := json.Marshal(examPreflightLines(preflightView("")))
	want := `[{"id":"rules","status":"ok"},{"id":"hosted_lab","status":"ok"},{"id":"exam_slot","status":"failed"},` +
		`{"id":"cli_version","status":"unknown"},{"id":"ssh","status":"unknown"},{"id":"local_lab","status":"unknown"}]`
	if string(got) != want {
		t.Fatalf("%s", got)
	}
	v := preflightView(`{"cli_version":"0.8.0","ssh":"skipped","local_lab":false}`)
	got, _ = json.Marshal(examPreflightLines(v))
	if !strings.Contains(string(got), `{"id":"cli_version","status":"warn","version":"0.8.0"}`) ||
		!strings.Contains(string(got), `{"id":"ssh","status":"skipped"}`) || !strings.Contains(string(got), `{"id":"local_lab","status":"ok"}`) {
		t.Fatalf("%s", got)
	}
}

func TestExamAttemptObjectOtherStates(t *testing.T) {
	now := time.Date(2027, 2, 14, 10, 0, 0, 0, time.UTC)
	at := pgtype.Timestamptz{Time: now, Valid: true}
	paused := repo.ExamAttemptView{Row: repo.GetCurrentExamAttemptRow{State: "paused", PausedAt: at, StartedAt: at, Deadline: at, PauseS: 900, TimeFactor: 1.5}}
	o := examAttemptObject(paused, now)
	if o.Clock.PauseEndsAt == nil || *o.Clock.PauseEndsAt != "2027-02-14T10:15:00Z" || o.TimeFactor != 1.5 || o.Preflight != nil {
		t.Fatalf("paused: %+v", o)
	}
	for state, want := range map[string]string{"grade_pending": `{"result":"pending"}`, "voided": `{"result":"voided"}`,
		"lost": `{"lost_at":"2027-02-14T10:00:00Z","result":"not_counted"}`, "running": `null`} {
		o := examAttemptObject(repo.ExamAttemptView{Row: repo.GetCurrentExamAttemptRow{State: state, LostAt: at}}, now)
		if got, _ := json.Marshal(o.Result); string(got) != want {
			t.Errorf("%s result %s, want %s", state, got, want)
		}
	}
}

func TestExamAttemptObjectPublishedResult(t *testing.T) {
	now := time.Date(2027, 2, 14, 10, 0, 0, 0, time.UTC)
	at := pgtype.Timestamptz{Time: now, Valid: true}
	res := &repo.ExamResult{Result: "not_yet", ItemsPassed: 3, PassItems: 4, PublishedAt: at, RetryAfter: at,
		Items: []repo.ExamResultItem{{Code: "fixes", Title: "The fixes", Passed: true, Summary: "ok"}}}
	want := `{"items":[{"code":"fixes","title":"The fixes","passed":true,"summary":"ok"}],"items_passed":3,"pass_items":4,` +
		`"published_at":"2027-02-14T10:00:00Z","result":"not_yet","retry_after":"2027-02-14T10:00:00Z"}`
	for state, want := range map[string]string{"published": `{"appeal_until":"2027-02-21T10:00:00Z",` + want[1:], "appealed": `{"appeal_until":null,` + want[1:]} {
		o := examAttemptObject(repo.ExamAttemptView{Row: repo.GetCurrentExamAttemptRow{State: state}, Result: res}, now)
		if got, _ := json.Marshal(o.Result); string(got) != want {
			t.Errorf("%s: %s", state, got)
		}
	}
	passed := &repo.ExamResult{Result: "passed", Items: []repo.ExamResultItem{}}
	o := examAttemptObject(repo.ExamAttemptView{Row: repo.GetCurrentExamAttemptRow{State: "published"}, Result: passed}, now)
	if got, _ := json.Marshal(o.Result); !strings.Contains(string(got), `"retry_after":null`) || !strings.Contains(string(got), `"items":[]`) {
		t.Errorf("passed: %s", got)
	}
}

func TestVersionAtLeast(t *testing.T) {
	for _, c := range []struct {
		have, min string
		want      bool
	}{
		{"1.2.3", "1.2.3", true}, {"1.2.4", "1.2.3", true}, {"1.10.0", "1.9.9", true}, {"1.2.2", "1.2.3", false}, {"0.9.0", "1.0.0", false},
		{"v1.2.3", "1.2.3", true}, {"1.2.3-rc1", "1.2.3", true}, {"1.2.3+dev", "1.2.3", true}, {"2.0.0", "0.0.0", true},
		{"dev", "0.0.0", false}, {"1.2", "0.0.0", false}, {"1.2.3", "garbage", true}, {"1.2.x", "1.0.0", false},
	} {
		if got := versionAtLeast(c.have, c.min); got != c.want {
			t.Errorf("%q >= %q: %v, want %v", c.have, c.min, got, c.want)
		}
	}
}

type savedDefend struct {
	n      int
	answer string
}

func (f *fakeExams) SaveExamDefend(_ context.Context, _ pgtype.UUID, n int, answer string) (time.Time, error) {
	f.defends = append(f.defends, savedDefend{n, answer})
	return f.saveAt, f.defendErr
}

func (f *fakeExams) CloseExamDefendByLearner(_ context.Context, _ pgtype.UUID, skipped bool) error {
	f.closes = append(f.closes, skipped)
	return f.closeErr
}
