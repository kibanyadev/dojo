package server

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

var (
	examLearner = pgtype.UUID{Bytes: [16]byte{7}, Valid: true}
	examAttempt = pgtype.UUID{Bytes: [16]byte{8}, Valid: true}
)

func examRow(kind string) repo.Email {
	return repo.Email{ID: uid(1), LearnerID: examLearner, Kind: kind, Ref: examAttempt.String(), To: "ada@example.test"}
}

func examSend(t *testing.T, e repo.Email, em repo.ExamMail, err error) (*fakeMail, error) {
	t.Helper()
	m := &fakeMail{}
	o := &Outbox{Reader: fakeReader{exam: em, examErr: err}, Mail: m, Domain: "dojo.test", Origin: "http://localhost:8080"}
	return m, o.send(context.Background(), e)
}

func TestSendRolePassed(t *testing.T) {
	em := repo.ExamMail{State: "published", Result: "passed", RoleTitle: "Support L1", ItemsPassed: 2, PassItems: 2,
		Items: []repo.ExamMailItem{{Title: "A", Passed: true}, {Title: "B", Passed: true}}}
	m, err := examSend(t, examRow("E2"), em, nil)
	if err != nil || len(m.sent) != 1 {
		t.Fatalf("send: %v, %d", err, len(m.sent))
	}
	g := m.sent[0]
	if g.From != "hello@dojo.test" || g.Subject != "You passed Support L1" ||
		!strings.Contains(g.Text, "You passed the Support L1 work day: 2 of 2 items held, 2 were needed.") ||
		!strings.Contains(g.Text, "verified by Stack Dojo: http://localhost:8080/app/record.") || !strings.Contains(g.HTML, "<p") {
		t.Fatalf("message: %+v", g)
	}
}

func TestSendNotYet(t *testing.T) {
	retry := time.Date(2026, 12, 11, 13, 30, 0, 0, time.UTC)
	em := repo.ExamMail{State: "published", Result: "not_yet", RoleTitle: "Support L1", ItemsPassed: 1, PassItems: 2,
		RetryAfter: retry, TimeZone: "Europe/Madrid", Items: []repo.ExamMailItem{
			{Title: "Fixes", Passed: true}, {Title: "Reply <b>", Summary: "Missing the apology."}}}
	m, err := examSend(t, examRow("E3"), em, nil)
	if err != nil || len(m.sent) != 1 {
		t.Fatalf("send: %v, %d", err, len(m.sent))
	}
	g := m.sent[0]
	want := "Your Support L1 work day: 1 of 2 items held, 2 were needed.\n\nFixes: held\nReply <b>: not yet. Missing the apology.\n\n" +
		"You can take it again from 11 December 2026, 14:30. Practice meanwhile: http://localhost:8080/app/practice.\n"
	if g.Subject != "Support L1: not yet" || g.Text != want {
		t.Fatalf("message: %q\n%q", g.Subject, g.Text)
	}
	if !strings.Contains(g.HTML, "Reply &lt;b&gt;") || strings.Contains(g.HTML, "<b>") || !strings.Contains(g.HTML, "<br>") {
		t.Fatalf("html: %q", g.HTML)
	}
	em.TimeZone = "Not/AZone"
	m, _ = examSend(t, examRow("E3"), em, nil)
	if !strings.Contains(m.sent[0].Text, "11 December 2026, 13:30.") {
		t.Fatalf("unknown zone reads as UTC: %q", m.sent[0].Text)
	}
}

func TestSendExamMailRefusals(t *testing.T) {
	pass := repo.ExamMail{State: "published", Result: "passed", RoleTitle: "R"}
	notYet := repo.ExamMail{State: "published", Result: "not_yet", RoleTitle: "R"}
	noLearner := examRow("E2")
	noLearner.LearnerID = pgtype.UUID{}
	badRef := examRow("E2")
	badRef.Ref = "nonsense"
	for name, c := range map[string]struct {
		e   repo.Email
		em  repo.ExamMail
		err error
	}{
		"E2 for a not yet": {examRow("E2"), notYet, nil},
		"E3 for a pass":    {examRow("E3"), pass, nil},
		"voided":           {examRow("E2"), repo.ExamMail{State: "voided", RoleTitle: "R"}, nil},
		"no learner":       {noLearner, pass, nil},
		"bad ref":          {badRef, pass, nil},
		"no such attempt":  {examRow("E2"), repo.ExamMail{}, pgx.ErrNoRows},
		"read failed":      {examRow("E2"), repo.ExamMail{}, errors.New("db down")},
	} {
		if m, err := examSend(t, c.e, c.em, c.err); err == nil || len(m.sent) != 0 {
			t.Errorf("%s: err %v, sent %d", name, err, len(m.sent))
		}
	}
}
