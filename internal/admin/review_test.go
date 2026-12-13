package admin

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

type fakeReview struct {
	q     ReviewQueue
	spend ExamSpend
	a     ReviewAttempt
	err   error
	views []string
	// actErr is returned by the three writes; acts records each call as "kind args".
	actErr error
	acts   []string
}

func (f *fakeReview) Override(_ context.Context, op Operator, id, item string, passed *bool, note, expected string) error {
	p := "nil"
	if passed != nil {
		p = map[bool]string{true: "true", false: "false"}[*passed]
	}
	f.acts = append(f.acts, strings.Join([]string{"override", op.Login, id, item, p, note, expected}, "|"))
	return f.actErr
}

func (f *fakeReview) Publish(_ context.Context, op Operator, id, expected string) error {
	f.acts = append(f.acts, strings.Join([]string{"publish", op.Login, id, expected}, "|"))
	return f.actErr
}

func (f *fakeReview) Resolve(_ context.Context, op Operator, id, decision, note, expected string) error {
	f.acts = append(f.acts, strings.Join([]string{"resolve", op.Login, id, decision, note, expected}, "|"))
	return f.actErr
}

func (f *fakeReview) ExamSpend(context.Context) (ExamSpend, error) { return f.spend, nil }

func (f *fakeReview) Queue(context.Context) (ReviewQueue, error) { return f.q, f.err }

func (f *fakeReview) Attempt(_ context.Context, op Operator, id string) (ReviewAttempt, error) {
	if f.err != nil {
		return ReviewAttempt{}, f.err
	}
	f.views = append(f.views, op.Login+" "+id)
	return f.a, nil
}

func TestReviewPagesNeedASession(t *testing.T) {
	e := newEnv(t)
	for _, p := range []string{"/review", "/review/attempts/" + someID} {
		wantRedirect(t, e.do(http.MethodGet, p), "/signin")
	}
}

func TestQueuePageListsPassesAndAppeals(t *testing.T) {
	e := newEnv(t)
	pub := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	e.review.q = ReviewQueue{
		Passes:  []QueueAttempt{{ID: "a1", Role: "Support", Variant: "v1", Submitted: pub, WaitingS: 7500, Passed: 3, Total: 5}},
		Appeals: []QueueAppeal{{AttemptID: "a2", Role: "Ops", Published: &pub, WaitingS: 600, Reason: "<b>unfair</b>"}},
	}
	rec := e.do(http.MethodGet, "/review", signedIn(t, e))
	body := rec.Body.String()
	for _, want := range []string{"Passes to confirm", "Support", "2 h 5 min", "3 of 5", "/review/attempts/a1", "Appeals", "/review/attempts/a2", "&lt;b&gt;unfair&lt;/b&gt;"} {
		if rec.Code != 200 || !strings.Contains(body, want) {
			t.Errorf("%d, queue lacks %q", rec.Code, want)
		}
	}
	if len(e.review.views) != 0 {
		t.Error("the queue opened an attempt")
	}
}

func TestAttemptPageShowsCriteriaMessageAndChecks(t *testing.T) {
	e := newEnv(t)
	yes := false
	e.review.a = ReviewAttempt{ID: someID, LearnerID: someID, Username: "zed", Role: "Support", State: "grade_pending", YouPublished: true,
		Items: []ReviewItem{
			{Code: "reply", Title: "Reply", Kind: "rubric", Scored: true, Passed: true, Summary: "Good reply", Message: "The printer is down", Answer: "<i>hi</i>",
				Override: &yes, OverrideBy: "ada", Note: "too vague",
				Criteria: []Criterion{{Text: "Names the cause", Required: true, Met: true, Evidence: "it is the fuser"}}},
			{Code: "fix", Title: "Fix", Kind: "machine", Scored: true, Summary: "One fix missing", Checks: []Check{{ID: "c1", Label: "Service is up", Reason: "not_running"}}},
		},
		Defend: []DefendAnswer{{Question: "Why?", Answer: "because"}}, AppealReason: "please", AppealState: "open"}
	rec := e.do(http.MethodGet, "/review/attempts/"+someID, signedIn(t, e))
	body := rec.Body.String()
	for _, want := range []string{"Names the cause", "it is the fuser", "The printer is down", "&lt;i&gt;hi&lt;/i&gt;", "Service is up", "not_running",
		"Overridden to Not yet by ada: too vague", "Written by the learner", "You published this result", "because", "please", "State: open"} {
		if rec.Code != 200 || !strings.Contains(body, want) {
			t.Errorf("%d, page lacks %q", rec.Code, want)
		}
	}
	if len(e.review.views) != 1 || !strings.HasSuffix(e.review.views[0], someID) {
		t.Errorf("views = %v", e.review.views)
	}
}

func TestAttemptPageUnknownIs404(t *testing.T) {
	e := newEnv(t)
	e.review.err = ErrNotFound
	if rec := e.do(http.MethodGet, "/review/attempts/"+someID, signedIn(t, e)); rec.Code != 404 {
		t.Errorf("code %d", rec.Code)
	}
}

func TestParseChecksSkipsBadLines(t *testing.T) {
	got := parseChecks("{\"id\":\"a\",\"label\":\"A\",\"passed\":true,\"reason\":\"\"}\nnot json\n\n{\"id\":\"b\",\"label\":\"B\",\"passed\":false,\"reason\":\"missing\"}")
	if len(got) != 2 || got[0].Label != "A" || !got[0].Passed || got[1].Reason != "missing" {
		t.Errorf("%+v", got)
	}
}

func TestFirstRunes(t *testing.T) {
	if got := firstRunes(strings.Repeat("é", 130), 120); len([]rune(got)) != 123 || !strings.HasSuffix(got, "...") {
		t.Errorf("len %d", len([]rune(got)))
	}
	if firstRunes("short", 120) != "short" {
		t.Error("short text changed")
	}
}

func TestAttemptPageMarksAnUnreadableResult(t *testing.T) {
	e := newEnv(t)
	e.review.a = ReviewAttempt{ID: someID, LearnerID: someID, Username: "zed", State: "grade_pending",
		Items: []ReviewItem{{Code: "fix", Title: "Fix", Kind: "machine", Scored: true, Unreadable: true}}}
	rec := e.do(http.MethodGet, "/review/attempts/"+someID, signedIn(t, e))
	if !strings.Contains(rec.Body.String(), "The stored result could not be read.") {
		t.Errorf("%d, no unreadable marker", rec.Code)
	}
}

func TestQueueAndFlagsPagesShowTheSpendAlarmOnlyAtOrOverIt(t *testing.T) {
	tests := []struct {
		name  string
		spend ExamSpend
		want  bool
	}{
		{"below", ExamSpend{Seconds: 999*3600 + 3599, AlarmH: 1000}, false},
		{"at", ExamSpend{Seconds: 1000 * 3600, AlarmH: 1000}, true},
		{"over", ExamSpend{Seconds: 1203*3600 + 5, AlarmH: 1000}, true},
		{"off", ExamSpend{Seconds: 9999 * 3600, AlarmH: 0}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.review.spend, e.flags.spend = tt.spend, tt.spend
			e.flags.listed = []FlagRow{flagRow("hosted_labs_open", "true")}
			for _, p := range []string{"/review", "/flags"} {
				body := e.do(http.MethodGet, p, signedIn(t, e)).Body.String()
				if got := strings.Contains(body, "Exam machines used"); got != tt.want {
					t.Errorf("%s: banner shown = %v, want %v", p, got, tt.want)
				}
				if !strings.Contains(body, "Exam reviewer tokens this month") {
					t.Errorf("%s: tokens missing", p)
				}
			}
			if tt.want {
				body := e.do(http.MethodGet, "/review", signedIn(t, e)).Body.String()
				if !strings.Contains(body, "Exam machines used "+strconv.FormatInt(tt.spend.Hours(), 10)+" hours this month, over the alarm at 1000.") {
					t.Errorf("banner text: %s", body)
				}
			}
		})
	}
}
