package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

func (f *fakeExams) AppealExam(_ context.Context, _, attempt pgtype.UUID, reason string) error {
	f.appeals = append(f.appeals, attempt.String()+"|"+reason)
	return f.appealErr
}

const appealPath = "/v1/exams/attempts/00000000-0000-4000-8000-000000000001/appeal"

func TestExamAppealRoute(t *testing.T) {
	published := preflightView("")
	published.Row.State = "appealed"
	published.Checks = nil
	cases := []struct {
		name, path, body string
		st               *fakeExams
		code             int
		want             string
		calls            int
	}{
		{"sent", appealPath, `{"reason":"  Part two was marked wrong\n "}`, &fakeExams{view: published, found: true}, 201, `"attempt"`, 1},
		{"line break kept", appealPath, `{"reason":"a\nb"}`, &fakeExams{view: published, found: true}, 201, `"attempt"`, 1},
		{"largest", appealPath, `{"reason":"` + strings.Repeat("é", 1000) + `"}`, &fakeExams{view: published, found: true}, 201, `"attempt"`, 1},
		{"empty", appealPath, `{"reason":""}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"blank", appealPath, `{"reason":" \n "}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"missing", appealPath, `{}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"too long", appealPath, `{"reason":"` + strings.Repeat("a", 1001) + `"}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"tab", appealPath, `{"reason":"a\tb"}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"nul", appealPath, `{"reason":"a\u0000"}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"unknown field", appealPath, `{"reason":"a","x":1}`, &fakeExams{}, 400, `"bad_request"`, 0},
		{"bad id", "/v1/exams/attempts/nope/appeal", `{"reason":"a"}`, &fakeExams{}, 404, `"not_found"`, 0},
		{"not theirs", appealPath, `{"reason":"a"}`, &fakeExams{appealErr: repo.ErrAppealNotFound}, 404, `"not_found"`, 1},
		{"closed", appealPath, `{"reason":"a"}`, &fakeExams{appealErr: repo.ErrAppealClosed}, 409, `"appeal_closed"`, 1},
		{"exists", appealPath, `{"reason":"a"}`, &fakeExams{appealErr: repo.ErrAppealExists}, 409, `"appeal_exists"`, 1},
		{"error", appealPath, `{"reason":"a"}`, &fakeExams{appealErr: errors.New("boom")}, 500, `"server_error"`, 1},
	}
	for _, c := range cases {
		rec := examCall(examsHandler(c.st, NewRateLimits(1)), http.MethodPost, c.path, c.body)
		if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.want) || rec.Header().Get("Cache-Control") != "no-store" || len(c.st.appeals) != c.calls {
			t.Errorf("%s: %d %s (%d calls)", c.name, rec.Code, rec.Body, len(c.st.appeals))
		}
	}
	st := &fakeExams{view: published, found: true}
	examCall(examsHandler(st, NewRateLimits(1)), http.MethodPost, appealPath, `{"reason":"  Part two\n "}`)
	if len(st.appeals) != 1 || !strings.HasSuffix(st.appeals[0], "|Part two") {
		t.Errorf("reason is trimmed: %v", st.appeals)
	}
}

func TestExamAppealRouteWritesBudget(t *testing.T) {
	st := &fakeExams{view: preflightView(""), found: true}
	h := examsHandler(st, testLimits(1))
	if rec := examCall(h, http.MethodPost, appealPath, `{"reason":"a"}`); rec.Code != 201 {
		t.Fatalf("first: %d %s", rec.Code, rec.Body)
	}
	if rec := examCall(h, http.MethodPost, appealPath, `{"reason":"a"}`); rec.Code != 429 {
		t.Errorf("second: %d, want the writes budget (1)", rec.Code)
	}
}

func publishedNotYet(state string, at time.Time) repo.ExamAttemptView {
	v := preflightView("")
	v.Row.State = state
	v.Checks = nil
	v.Result = &repo.ExamResult{Result: "not_yet", ItemsPassed: 1, PassItems: 2, PublishedAt: pgtype.Timestamptz{Time: at, Valid: true}, Items: []repo.ExamResultItem{}}
	return v
}

func TestExamAttemptObjectAppeal(t *testing.T) {
	now := time.Date(2027, 2, 14, 10, 0, 0, 0, time.UTC)
	at := now.Add(-24 * time.Hour)
	resolved := pgtype.Timestamptz{Time: now, Valid: true}
	open := &repo.ExamAppealView{State: "open", Reason: "why", CreatedAt: pgtype.Timestamptz{Time: at, Valid: true}}
	upheld := &repo.ExamAppealView{State: "upheld", Reason: "why", Note: "Checked.", CreatedAt: open.CreatedAt, ResolvedAt: resolved}
	cases := []struct {
		name   string
		state  string
		at     time.Time
		appeal *repo.ExamAppealView
		want   []string
		not    []string
	}{
		{"window open", "published", at, nil, []string{`"appeal_until":"2027-02-20T10:00:00Z"`, `"appeal":null`}, nil},
		{"window closed", "published", now.Add(-8 * 24 * time.Hour), nil, []string{`"appeal_until":null`}, nil},
		{"open appeal", "appealed", at, open, []string{`"appeal":{"state":"open","reason":"why","created_at":"2027-02-13T10:00:00Z","resolved_at":null}`, `"appeal_until":null`}, []string{`"note"`}},
		{"upheld", "published", at, upheld, []string{`"appeal_until":null`, `"state":"upheld"`, `"note":"Checked."`, `"resolved_at":"2027-02-14T10:00:00Z"`}, nil},
	}
	for _, c := range cases {
		v := publishedNotYet(c.state, c.at)
		v.Appeal = c.appeal
		b, _ := json.Marshal(examAttemptObject(v, now))
		for _, w := range c.want {
			if !strings.Contains(string(b), w) {
				t.Errorf("%s: missing %s in %s", c.name, w, b)
			}
		}
		for _, w := range c.not {
			if strings.Contains(string(b), w) {
				t.Errorf("%s: unexpected %s in %s", c.name, w, b)
			}
		}
	}
	pass := publishedNotYet("published", at)
	pass.Result.Result = "passed"
	b, _ := json.Marshal(examAttemptObject(pass, now))
	if !strings.Contains(string(b), `"appeal_until":null`) {
		t.Errorf("a pass has no appeal window: %s", b)
	}
}

func appealMail() repo.ExamMail {
	return repo.ExamMail{State: "published", Result: "passed", RoleTitle: "Support L1", ItemsPassed: 4, PassItems: 4,
		Items: []repo.ExamMailItem{{Title: "A"}, {Title: "B"}, {Title: "C"}, {Title: "D"}, {Title: "E"}}}
}

func appealSend(t *testing.T, kind, ref string, em repo.ExamMail, a repo.GetExamAppealMailRow, aerr error) (*fakeMail, error) {
	t.Helper()
	e := examRow(kind)
	e.Ref = ref
	m := &fakeMail{}
	o := &Outbox{Reader: fakeReader{exam: em, appeal: a, appealErr: aerr}, Mail: m, Domain: "dojo.test", Origin: "http://localhost:8080"}
	return m, o.send(context.Background(), e)
}

func TestSendCorrectedE2(t *testing.T) {
	ref := examAttempt.String() + ":appeal"
	m, err := appealSend(t, "E2", ref, appealMail(), repo.GetExamAppealMailRow{State: "overturned", ResolutionNote: "Part two held.\nSorry."}, nil)
	if err != nil || len(m.sent) != 1 {
		t.Fatalf("send: %v, %d", err, len(m.sent))
	}
	want := "We reviewed your appeal of your Support L1 work day and changed the result: you passed, 4 of 5 items held, 4 were needed.\n\n" +
		"The reviewer's note: Part two held.\nSorry.\n\n" +
		"Your track record now shows Support L1, verified by Stack Dojo: http://localhost:8080/app/record.\n"
	if g := m.sent[0]; g.From != "hello@dojo.test" || g.Subject != "Support L1: your appeal changed the result" || g.Text != want {
		t.Errorf("message: %q\n%q", g.Subject, g.Text)
	}
}

func TestSendCorrectedE2Refusals(t *testing.T) {
	ref := examAttempt.String() + ":appeal"
	notPass := appealMail()
	notPass.Result = "not_yet"
	voided := appealMail()
	voided.State = "voided"
	for name, c := range map[string]struct {
		kind, ref string
		em        repo.ExamMail
		a         repo.GetExamAppealMailRow
		aerr      error
	}{
		"upheld":          {"E2", ref, appealMail(), repo.GetExamAppealMailRow{State: "upheld"}, nil},
		"open":            {"E2", ref, appealMail(), repo.GetExamAppealMailRow{State: "open"}, nil},
		"void":            {"E2", ref, appealMail(), repo.GetExamAppealMailRow{State: "void"}, nil},
		"no appeal":       {"E2", ref, appealMail(), repo.GetExamAppealMailRow{}, pgx.ErrNoRows},
		"read failed":     {"E2", ref, appealMail(), repo.GetExamAppealMailRow{}, errors.New("db down")},
		"not a pass":      {"E2", ref, notPass, repo.GetExamAppealMailRow{State: "overturned"}, nil},
		"voided attempt":  {"E2", ref, voided, repo.GetExamAppealMailRow{State: "overturned"}, nil},
		"E3 with suffix":  {"E3", ref, notPass, repo.GetExamAppealMailRow{State: "overturned"}, nil},
		"other suffix":    {"E2", examAttempt.String() + ":lost", appealMail(), repo.GetExamAppealMailRow{State: "overturned"}, nil},
		"short attempt":   {"E2", "abc:appeal", appealMail(), repo.GetExamAppealMailRow{State: "overturned"}, nil},
		"double suffix":   {"E2", ref + ":appeal", appealMail(), repo.GetExamAppealMailRow{State: "overturned"}, nil},
		"only the suffix": {"E2", ":appeal", appealMail(), repo.GetExamAppealMailRow{State: "overturned"}, nil},
	} {
		if m, err := appealSend(t, c.kind, c.ref, c.em, c.a, c.aerr); err == nil || len(m.sent) != 0 {
			t.Errorf("%s: err %v, sent %d", name, err, len(m.sent))
		}
	}
	// A bad ref backs off like a bad E2.
	_, err := appealSend(t, "E2", ref, appealMail(), repo.GetExamAppealMailRow{State: "upheld"}, nil)
	if !errors.Is(err, errBadRef) {
		t.Errorf("want errBadRef, got %v", err)
	}
}

func TestSendNotYetAppealLine(t *testing.T) {
	pub := time.Date(2027, 2, 14, 10, 0, 0, 0, time.UTC)
	em := repo.ExamMail{State: "published", Result: "not_yet", RoleTitle: "Support L1", RoleSlug: "support-l1", PublishedAt: pub,
		RetryAfter: pub.Add(7 * 24 * time.Hour), TimeZone: "Europe/Madrid", Items: []repo.ExamMailItem{{Title: "A"}}}
	for name, c := range map[string]struct {
		now  time.Time
		want bool
	}{
		"open":      {pub.Add(time.Minute), true},
		"last hour": {pub.Add(7*24*time.Hour - time.Second), true},
		"closed":    {pub.Add(7 * 24 * time.Hour), false},
	} {
		m := &fakeMail{}
		o := &Outbox{Reader: fakeReader{exam: em}, Mail: m, Domain: "dojo.test", Origin: "http://localhost:8080", Now: func() time.Time { return c.now }}
		if err := o.send(context.Background(), examRow("E3")); err != nil || len(m.sent) != 1 {
			t.Fatalf("%s: %v", name, err)
		}
		line := "Think a part was marked wrong? You can appeal once, until 21 February 2027, 11:00: http://localhost:8080/app/exam/support-l1/result."
		retry := "Practice meanwhile: http://localhost:8080/app/practice.\n\n" + line + "\n"
		if got := strings.HasSuffix(m.sent[0].Text, retry); got != c.want || (!c.want && strings.Contains(m.sent[0].Text, "appeal")) {
			t.Errorf("%s: %q", name, m.sent[0].Text)
		}
	}
}
