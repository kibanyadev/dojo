package admin

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

const formJSON = `{"state":"grade_pending","items":{"fix":{"passed":true,"override":null}}}`

func reviewPost(e *env, path string, s *http.Cookie, kv ...string) (code int, loc, body string) {
	form := url.Values{csrfField: {pageToken(e.t, e, s)}}
	for i := 0; i < len(kv); i += 2 {
		form.Set(kv[i], kv[i+1])
	}
	rec := e.post(path, form, nil, s)
	return rec.Code, rec.Header().Get("Location"), rec.Body.String()
}

func TestOverrideWithNoteCallsTheStoreAndRedirects(t *testing.T) {
	e := newEnv(t)
	s := signedIn(t, e)
	code, loc, _ := reviewPost(e, "/review/attempts/"+someID+"/items/fix", s, "passed", "false", "note", "  too thin  ", "expected", formJSON)
	if code != http.StatusSeeOther || loc != "/review/attempts/"+someID {
		t.Errorf("%d %q", code, loc)
	}
	want := "override|ada|" + someID + "|fix|false|too thin|" + formJSON
	if len(e.review.acts) != 1 || e.review.acts[0] != want {
		t.Errorf("acts = %v", e.review.acts)
	}
}

func TestOverrideClearSendsNoDecisionAndNoNote(t *testing.T) {
	e := newEnv(t)
	s := signedIn(t, e)
	reviewPost(e, "/review/attempts/"+someID+"/items/fix", s, "passed", "clear", "note", "ignored", "expected", formJSON)
	want := "override|ada|" + someID + "|fix|nil||" + formJSON
	if len(e.review.acts) != 1 || e.review.acts[0] != want {
		t.Errorf("acts = %v", e.review.acts)
	}
}

func TestOverrideRefusals(t *testing.T) {
	for _, tt := range []struct{ name, passed, note string }{
		{"missing note", "true", ""},
		{"blank note", "false", "   "},
		{"long note", "true", strings.Repeat("n", 1001)},
		{"no decision", "", "x"},
		{"unknown decision", "maybe", "x"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			s := signedIn(t, e)
			code, _, _ := reviewPost(e, "/review/attempts/"+someID+"/items/fix", s, "passed", tt.passed, "note", tt.note, "expected", formJSON)
			if code != http.StatusBadRequest || len(e.review.acts) != 0 {
				t.Errorf("%d, acts %v", code, e.review.acts)
			}
		})
	}
}

func TestReviewWritesNeedTheCSRFToken(t *testing.T) {
	e := newEnv(t)
	s := signedIn(t, e)
	for _, p := range []string{"/review/attempts/" + someID + "/items/fix", "/review/attempts/" + someID + "/publish", "/review/appeals/" + someID} {
		rec := e.post(p, url.Values{"passed": {"true"}, "note": {"x"}, "decision": {"upheld"}, "expected": {formJSON}}, nil, s)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
	if len(e.review.acts) != 0 {
		t.Errorf("acts = %v", e.review.acts)
	}
}

func TestPublishPassesExpectedAndShowsTheStalePage(t *testing.T) {
	e := newEnv(t)
	s := signedIn(t, e)
	code, loc, _ := reviewPost(e, "/review/attempts/"+someID+"/publish", s, "expected", formJSON)
	if code != http.StatusSeeOther || loc != "/review/attempts/"+someID || e.review.acts[0] != "publish|ada|"+someID+"|"+formJSON {
		t.Errorf("%d %q %v", code, loc, e.review.acts)
	}
	e.review.actErr = ErrAttemptChanged
	code, _, body := reviewPost(e, "/review/attempts/"+someID+"/publish", s, "expected", formJSON)
	if code != http.StatusConflict || !strings.Contains(body, "This attempt changed since you opened it. Nothing was written.") {
		t.Errorf("%d %s", code, body)
	}
}

func TestResolveChecksDecisionAndNote(t *testing.T) {
	e := newEnv(t)
	s := signedIn(t, e)
	for _, kv := range [][]string{{"decision", "maybe", "note", "x"}, {"decision", "upheld", "note", " "}} {
		code, _, _ := reviewPost(e, "/review/appeals/"+someID, s, append(kv, "expected", formJSON)...)
		if code != http.StatusBadRequest {
			t.Errorf("%v: %d", kv, code)
		}
	}
	if len(e.review.acts) != 0 {
		t.Fatalf("acts = %v", e.review.acts)
	}
	code, loc, _ := reviewPost(e, "/review/appeals/"+someID, s, "decision", "overturned", "note", "You were right", "expected", formJSON)
	if code != http.StatusSeeOther || loc != "/review" || e.review.acts[0] != "resolve|ada|"+someID+"|overturned|You were right|"+formJSON {
		t.Errorf("%d %q %v", code, loc, e.review.acts)
	}
	e.review.actErr = ErrAttemptChanged
	if code, _, _ := reviewPost(e, "/review/appeals/"+someID, s, "decision", "upheld", "note", "x", "expected", formJSON); code != http.StatusConflict {
		t.Errorf("stale: %d", code)
	}
}

func TestResolveEntriesWriteOneVoidRowPerId(t *testing.T) {
	ids := []string{"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}
	got := resolveEntries(someID, "overturned", "ok", "passed", ids)
	if len(got) != 3 || got[0].Action != ResolveAction || got[0].TargetID != someID {
		t.Fatalf("%+v", got)
	}
	for i, id := range ids {
		if g := got[i+1]; g.Action != VoidAction || g.TargetType != "exam_attempt" || g.TargetID != id || g.Reason != "Overturn of an earlier attempt" {
			t.Errorf("void row %d: %+v", i, g)
		}
	}
	for _, e := range got {
		if _, _, err := e.validate(Operator{ID: someID, Login: "ada"}); err != nil {
			t.Errorf("%s: %v", e.Action, err)
		}
	}
	if up := resolveEntries(someID, "upheld", "ok", "not_yet", nil); len(up) != 1 {
		t.Errorf("upheld wrote %d rows", len(up))
	}
}

func TestOverrideEntryHandlesRepeatAndClear(t *testing.T) {
	yes := true
	f := reviewForm{State: "appealed", Items: map[string]formItem{"fix": {Passed: true, Override: &yes}}}
	same := overrideEntry(someID, "fix", &yes, "again", f)
	if _, _, err := same.validate(Operator{ID: someID, Login: "ada"}); err != nil || same.Reason != "again" {
		t.Errorf("repeat: %v %+v", err, same)
	}
	clr := overrideEntry(someID, "fix", nil, "", f)
	if _, _, err := clr.validate(Operator{ID: someID, Login: "ada"}); err != nil {
		t.Errorf("clear: %v", err)
	}
}

func TestAttemptPageOffersTheActions(t *testing.T) {
	e := newEnv(t)
	e.review.a = ReviewAttempt{ID: someID, LearnerID: someID, Username: "zed", Role: "Support", State: "grade_pending", PassItems: 1, Form: formJSON,
		Items: []ReviewItem{{Code: "fix", Title: "Fix", Kind: "machine", Scored: true, Passed: true}}}
	body := e.do(http.MethodGet, "/review/attempts/"+someID, signedIn(t, e)).Body.String()
	for _, want := range []string{`action="/review/attempts/` + someID + `/items/fix"`, `action="/review/attempts/` + someID + `/publish"`, "Publish: pass", "&#34;state&#34;:&#34;grade_pending&#34;"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	e.review.a.Items[0].Passed = false
	if body := e.do(http.MethodGet, "/review/attempts/"+someID, signedIn(t, e)).Body.String(); !strings.Contains(body, "Publish: not yet") {
		t.Error("no not-yet label")
	}
	e.review.a.State, e.review.a.AppealState, e.review.a.AppealID, e.review.a.AppealReason = "appealed", "open", someID, "why"
	body = e.do(http.MethodGet, "/review/attempts/"+someID, signedIn(t, e)).Body.String()
	if !strings.Contains(body, `action="/review/appeals/`+someID+`"`) || strings.Contains(body, "/publish") || !strings.Contains(body, "the learner reads this note") {
		t.Error("appeal form missing or publish shown")
	}
}

func TestActionErrShowsOnlyFunctionMessages(t *testing.T) {
	fn := actionErr(&pgconn.PgError{Code: "23514", Message: "defend is not closed"})
	if !strings.Contains(fn.Error(), "defend is not closed") {
		t.Errorf("function message lost: %v", fn)
	}
	if tbl := actionErr(&pgconn.PgError{Code: "23514", Message: "violates items_passed", ConstraintName: "exam_attempts_items_passed_check"}); strings.Contains(tbl.Error(), "items_passed") && errors.As(tbl, new(notAllowed)) {
		t.Errorf("table constraint text reaches the page: %v", tbl)
	}
	if !errors.Is(actionErr(&pgconn.PgError{Code: "22023"}), errBadForm) {
		t.Error("22023 is not a bad form")
	}
	if noteOK("a\x00b") || !noteOK("ok") {
		t.Error("noteOK")
	}
	if itemCodeShape.MatchString("a\x00") || !itemCodeShape.MatchString("reply") {
		t.Error("itemCodeShape")
	}
}
