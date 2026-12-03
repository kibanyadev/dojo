package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

const e4Learner = "01020304-0506-0708-090a-0b0c0d0e0f10"

func TestParseHoursRef(t *testing.T) {
	for _, tt := range []struct {
		ref       string
		ok        bool
		threshold int
	}{
		{e4Learner + ":2027-01:80", true, 80},
		{e4Learner + ":2027-12:100", true, 100},
		{e4Learner + ":2027-01:90", false, 0},
		{e4Learner + ":2027-13:80", false, 0},
		{e4Learner + ":2027-1:80", false, 0},
		{e4Learner + ":2027-01", false, 0},
		{e4Learner + ":2027-01:80:x", false, 0},
		{"short:2027-01:80", false, 0},
		{"", false, 0},
	} {
		l, m, th, err := parseHoursRef(tt.ref)
		if (err == nil) != tt.ok || th != tt.threshold {
			t.Errorf("%q: %v %v %d", tt.ref, l, err, th)
		}
		if tt.ok && (l != e4Learner || m.Format("2006-01") != tt.ref[37:44]) {
			t.Errorf("%q: learner %q month %v", tt.ref, l, m)
		}
	}
}

func TestHoursCopyFollowsTheDoc(t *testing.T) {
	jan := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	d80 := newHoursData(jan, 80, 10, "http://x")
	if hoursSubject(d80) != "Most of your hosted hours for January are used" {
		t.Fatalf("subject: %q", hoursSubject(d80))
	}
	want80 := "You have used 8 of your 10 hosted hours for January. When they run out, your hosted machine stops and you cannot start another until 1 February. " +
		"Local labs on your own computer have no limit. See your hours with dojo status --quota or on http://x/app/lab."
	if got := hoursText(d80); got != want80+"\n" {
		t.Fatalf("80 text: %q", got)
	}
	d100 := newHoursData(time.Date(2027, 12, 1, 0, 0, 0, 0, time.UTC), 100, 10, "http://x")
	if hoursSubject(d100) != "Your hosted hours for December are used up" {
		t.Fatalf("subject: %q", hoursSubject(d100))
	}
	want100 := "You have used all 10 hosted hours for December. Hosted machines are off for you until 1 January, when the hours reset. Local labs on your own computer have no limit."
	if got := hoursText(d100); got != want100+"\n" {
		t.Fatalf("100 text: %q", got)
	}
	for _, d := range []hoursData{d80, d100} {
		html, err := renderHoursHTML(d)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(html, "Local labs on your own computer have no limit.") || strings.Contains(strings.ToLower(html), "pack") ||
			strings.Contains(strings.ToLower(html), "supporter") {
			t.Fatalf("html: %q", html)
		}
	}
	if d := newHoursData(jan, 80, 7, "o"); !strings.Contains(hoursText(d), "used 80 percent of your 7 hosted hours for January.") {
		t.Fatalf("fractional text: %q", hoursText(d))
	}
}

func e4Outbox(t *testing.T, e repo.Email, flags map[string]string) (*fakeMail, error) {
	t.Helper()
	m := &fakeMail{}
	o := &Outbox{Reader: fakeReader{flags: flags}, Mail: m, Domain: "dojo.test", Origin: "http://localhost:8080"}
	return m, o.send(context.Background(), e)
}

func TestSendHoursLow(t *testing.T) {
	learner := pgtype.UUID{Bytes: [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, Valid: true}
	e := repo.Email{ID: uid(1), LearnerID: learner, Kind: "E4", Ref: e4Learner + ":2027-01:80", To: "ada@example.test"}
	flags := map[string]string{"free_hosted_h": "10"}

	m, err := e4Outbox(t, e, flags)
	if err != nil || len(m.sent) != 1 {
		t.Fatalf("send: %v, %d sent", err, len(m.sent))
	}
	if g := m.sent[0]; g.From != "hello@dojo.test" || g.To != "ada@example.test" || g.Subject != "Most of your hosted hours for January are used" ||
		!strings.Contains(g.Text, "8 of your 10") || !strings.Contains(g.HTML, "http://localhost:8080/app/lab") {
		t.Fatalf("message: %+v", g)
	}

	bad := map[string]repo.Email{
		"malformed ref":   {ID: e.ID, LearnerID: learner, Kind: "E4", Ref: "nonsense", To: e.To},
		"other learner":   {ID: e.ID, LearnerID: uid(9), Kind: "E4", Ref: e.Ref, To: e.To},
		"no learner":      {ID: e.ID, Kind: "E4", Ref: e.Ref, To: e.To},
		"unknown variant": {ID: e.ID, LearnerID: learner, Kind: "E4", Ref: e4Learner + ":2027-01:90", To: e.To},
		"empty ref (E4)":  {ID: e.ID, LearnerID: learner, Kind: "E4", To: e.To},
	}
	for name, row := range bad {
		if m, err := e4Outbox(t, row, flags); err == nil || len(m.sent) != 0 {
			t.Errorf("%s: err %v, sent %d", name, err, len(m.sent))
		}
	}
	for name, f := range map[string]map[string]string{"missing flag": nil, "zero": {"free_hosted_h": "0"}, "text": {"free_hosted_h": `"ten"`}} {
		if m, err := e4Outbox(t, e, f); err == nil || len(m.sent) != 0 {
			t.Errorf("%s: err %v, sent %d", name, err, len(m.sent))
		}
	}
}

func TestBadE4RefBacksOffLong(t *testing.T) {
	learner := pgtype.UUID{Bytes: [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, Valid: true}
	flags := map[string]string{"free_hosted_h": "10"}
	for name, e := range map[string]repo.Email{
		"malformed": {ID: uid(1), LearnerID: learner, Kind: "E4", Ref: "nonsense", To: "a@b.test"},
		"mismatch":  {ID: uid(1), LearnerID: uid(9), Kind: "E4", Ref: e4Learner + ":2027-01:80", To: "a@b.test"},
	} {
		_, err := e4Outbox(t, e, flags)
		if got := logSendFailure("x", "E4", err); got != permanentBackoff {
			t.Errorf("%s: backoff %v", name, got)
		}
	}
	_, err := e4Outbox(t, repo.Email{ID: uid(1), LearnerID: learner, Kind: "E4", Ref: e4Learner + ":2027-01:80"}, nil)
	if got := logSendFailure("x", "E4", err); got != transientBackoff {
		t.Errorf("flag problem: backoff %v", got)
	}
}
