package admin

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

const someAttempt = "0192b7c8-0000-7000-8000-0000000000a1"

func attemptPath(suffix string) string {
	return "/learners/" + someID + "/attempts/" + someAttempt + suffix
}

func TestLearnerPageListsAttempts(t *testing.T) {
	at := time.Date(2026, 12, 11, 14, 30, 0, 0, time.UTC)
	e := newEnv(t)
	e.learners.view = LearnerView{ID: someID, Username: "d", Attempts: []AttemptRow{
		{ID: someAttempt, Role: "Support L1", Variant: "v1", State: "published", Result: "not_yet", Started: &at, RetryAfter: &at},
		{ID: "b", Role: "Support L1", State: "lost", Started: &at},
		{ID: "c", Role: "Support L1", State: "submitted", ScoringTries: 5},
		{ID: "d", Role: "Support L1", State: "voided"},
	}}
	body := e.do(http.MethodGet, "/learners/"+someID, signedIn(t, e)).Body.String()
	for _, want := range []string{"11 December 2026, 14:30", "Not yet", "Machine lost, not counted", "Scoring failed", attemptPath("/void")} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if n := strings.Count(body, "/void\""); n != 2 {
		t.Errorf("Void offered %d times, want 2 (published and submitted only)", n)
	}
}

func TestEvidenceLine(t *testing.T) {
	pub := time.Date(2026, 12, 14, 9, 30, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		a    AttemptRow
		want string
	}{
		{"no open row", AttemptRow{State: "published", Published: &pub}, ""},
		{"published", AttemptRow{State: "published", Published: &pub, EvidenceKept: true}, "Evidence kept until 21 December 2026, 10:30."},
		{"pending", AttemptRow{State: "grade_pending", EvidenceKept: true}, "Evidence kept until the result and its appeal window end."},
		{"appealed", AttemptRow{State: "appealed", Published: &pub, EvidenceKept: true}, "Evidence kept until the result and its appeal window end."},
		{"voided", AttemptRow{State: "voided", EvidenceKept: true}, "Evidence is being deleted."},
	} {
		if got := c.a.EvidenceLine(); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestLearnerPageShowsTheEvidenceLine(t *testing.T) {
	pub := time.Date(2026, 12, 14, 9, 30, 0, 0, time.UTC)
	e := newEnv(t)
	e.learners.view = LearnerView{ID: someID, Username: "d", Attempts: []AttemptRow{{ID: someAttempt, Role: "Support L1", State: "published", Published: &pub, EvidenceKept: true}}}
	if body := e.do(http.MethodGet, "/learners/"+someID, signedIn(t, e)).Body.String(); !strings.Contains(body, "Evidence kept until 21 December 2026, 10:30.") {
		t.Fatal("page lacks the evidence line")
	}
}

func TestVoidConfirmPage(t *testing.T) {
	e := newEnv(t)
	e.learners.attempt = AttemptRow{ID: someAttempt, Username: "diego-daw", Role: "Support L1", State: "running"}
	rec := e.do(http.MethodGet, attemptPath("/void"), signedIn(t, e))
	body := rec.Body.String()
	for _, want := range []string{"What will change", "a running machine is destroyed", `name="expected_state" value="running"`, `maxlength="500"`, `name="csrf_token"`, `action="` + attemptPath("/void") + `"`} {
		if rec.Code != 200 || !strings.Contains(body, want) {
			t.Errorf("confirm (%d) lacks %q", rec.Code, want)
		}
	}
	if len(e.learners.voids) != 0 {
		t.Fatal("a GET voided")
	}
}

func TestVoidIsNotOfferedOnLostOrVoided(t *testing.T) {
	for _, state := range []string{"lost", "voided"} {
		e := newEnv(t)
		s := signedIn(t, e)
		e.learners.attempt = AttemptRow{ID: someAttempt, State: state}
		if rec := e.do(http.MethodGet, attemptPath("/void"), s); rec.Code != http.StatusConflict || strings.Contains(rec.Body.String(), "<textarea") {
			t.Errorf("%s GET: %d %s", state, rec.Code, rec.Body.String())
		}
		rec := e.post(attemptPath("/void"), url.Values{csrfField: {pageToken(t, e, s)}, "expected_state": {state}, "reason": {"x"}}, nil, s)
		if rec.Code != http.StatusConflict || len(e.learners.voids) != 0 {
			t.Errorf("%s POST: %d, voids %+v", state, rec.Code, e.learners.voids)
		}
	}
}

func TestVoidPostsAndRedirects(t *testing.T) {
	e := newEnv(t)
	s := signedIn(t, e)
	e.learners.attempt = AttemptRow{ID: someAttempt, State: "grade_pending"}
	rec := e.post(attemptPath("/void"), url.Values{csrfField: {pageToken(t, e, s)}, "expected_state": {"grade_pending"}, "reason": {"  bad seed  "}}, nil, s)
	wantRedirect(t, rec, "/learners/"+someID)
	want := voidCall{"ada", someID, someAttempt, "grade_pending", "bad seed"}
	if len(e.learners.voids) != 1 || e.learners.voids[0] != want {
		t.Fatalf("voids = %+v", e.learners.voids)
	}
}

func TestVoidRefusals(t *testing.T) {
	tests := []struct {
		name   string
		reason string
		err    error
		want   int
	}{
		{"blank reason", "   ", nil, http.StatusBadRequest},
		{"bad reason from the store", "x", errBadVoidReason, http.StatusBadRequest},
		{"stale state", "x", ErrAttemptChanged, http.StatusConflict},
		{"gone", "x", ErrNotFound, http.StatusNotFound},
		{"store failure", "x", errors.New("boom\nforged line"), http.StatusInternalServerError},
	}
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			s := signedIn(t, e)
			e.learners.attempt = AttemptRow{ID: someAttempt, State: "running"}
			e.learners.voidErr = tt.err
			if tt.reason == "   " {
				e.learners.voidErr = errBadVoidReason
			}
			rec := e.post(attemptPath("/void"), url.Values{csrfField: {pageToken(t, e, s)}, "expected_state": {"running"}, "reason": {tt.reason}}, nil, s)
			if rec.Code != tt.want || len(e.learners.voids) != 0 {
				t.Fatalf("got %d, voids %+v", rec.Code, e.learners.voids)
			}
		})
	}
	out := strings.TrimSpace(logs.String())
	if !strings.Contains(out, "attempt void failed") || !strings.Contains(out, "route=") || !strings.Contains(out, "boom forged line") {
		t.Fatalf("store failure log lacks the route or the error on one line: %q", out)
	}
	if strings.Count(out, "\n") != 0 || strings.Contains(out, "forged line\n") {
		t.Fatalf("the failure log is not a single line: %q", out)
	}
}

func TestVoidRefusesCrossSiteRequests(t *testing.T) {
	for name, hdr := range map[string]map[string]string{
		"cross-site fetch metadata": {"Sec-Fetch-Site": "cross-site"},
		"same-site fetch metadata":  {"Sec-Fetch-Site": "same-site"},
		"other-port origin":         {"Origin": "http://127.0.0.1:9999"},
		"foreign origin":            {"Origin": "https://evil.example"},
		"null origin alone":         {"Origin": "null"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			s := signedIn(t, e)
			e.learners.attempt = AttemptRow{ID: someAttempt, State: "running"}
			rec := e.post(attemptPath("/void"), url.Values{csrfField: {pageToken(t, e, s)}, "expected_state": {"running"}, "reason": {"x"}}, hdr, s)
			if rec.Code != http.StatusForbidden || len(e.learners.voids) != 0 {
				t.Fatalf("got %d, voids %+v", rec.Code, e.learners.voids)
			}
		})
	}
}

func TestLearnerPageLinksToAllAttempts(t *testing.T) {
	e := newEnv(t)
	s := signedIn(t, e)
	e.learners.view = LearnerView{ID: someID, Username: "d", MoreAttempts: true, Attempts: []AttemptRow{{ID: someAttempt, Role: "Support L1", State: "running"}}}
	body := e.do(http.MethodGet, "/learners/"+someID, s).Body.String()
	if !strings.Contains(body, `href="/learners/`+someID+`?attempts=all"`) || !strings.Contains(body, "Show all attempts") {
		t.Fatalf("no show-all link: %s", body)
	}
	if e.learners.viewAll {
		t.Fatal("the default page asked for every attempt")
	}

	e.learners.view.MoreAttempts = false
	body = e.do(http.MethodGet, "/learners/"+someID+"?attempts=all&reason=case+7", s).Body.String()
	if !e.learners.viewAll || strings.Contains(body, "Show all attempts") {
		t.Fatalf("all=%v, page: %s", e.learners.viewAll, body)
	}
}

func TestOperatorHistoryNamesAVoid(t *testing.T) {
	e := newEnv(t)
	at := time.Date(2026, 12, 11, 14, 30, 0, 0, time.UTC)
	e.learners.view = LearnerView{ID: someID, Username: "d", History: []HistoryRow{{At: at, Operator: "ada", Action: VoidAction, Reason: "answers were reset"}}}
	body := e.do(http.MethodGet, "/learners/"+someID, signedIn(t, e)).Body.String()
	for _, want := range []string{"Voided an exam attempt", "answers were reset"} {
		if !strings.Contains(body, want) {
			t.Errorf("history lacks %q", want)
		}
	}
}

func TestVoidRoutesNeedASessionAndCSRF(t *testing.T) {
	e := newEnv(t)
	wantRedirect(t, e.do(http.MethodGet, attemptPath("/void")), "/signin")
	s := signedIn(t, e)
	e.learners.attempt = AttemptRow{ID: someAttempt, State: "running"}
	rec := e.post(attemptPath("/void"), url.Values{"expected_state": {"running"}, "reason": {"x"}}, nil, s)
	if rec.Code != http.StatusForbidden || len(e.learners.voids) != 0 {
		t.Fatalf("no csrf: %d, voids %+v", rec.Code, e.learners.voids)
	}
}

func TestAttemptLabels(t *testing.T) {
	for _, tt := range []struct {
		a    AttemptRow
		want string
	}{
		{AttemptRow{State: "grade_pending"}, "Waiting for review"},
		{AttemptRow{State: "preflight"}, "Preflight"},
		{AttemptRow{State: "submitted", ScoringTries: 4}, "Submitted"},
		{AttemptRow{State: "submitted", ScoringTries: 5}, "Scoring failed"},
		{AttemptRow{State: "lost"}, "Machine lost, not counted"},
	} {
		if got := tt.a.StateLabel(); got != tt.want {
			t.Errorf("%+v: %q, want %q", tt.a, got, tt.want)
		}
	}
}
