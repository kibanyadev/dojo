package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/mail"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

// examDate is the day-first form of every exam mail date, in the learner's zone (UTC when unset or unknown).
func examDate(t time.Time, zone string) string {
	return t.In(zoneOrUTC(zone)).Format("2 January 2006, 15:04")
}

// examBlocks is the body of E2 (result "passed") or E3 ("not_yet") as paragraphs of lines (design 3.13).
func examBlocks(m repo.ExamMail, result, origin string) (subject string, blocks [][]string) {
	score := fmt.Sprintf("%d of %d items held, %d were needed.", m.ItemsPassed, len(m.Items), m.PassItems)
	if result == "passed" {
		return "You passed " + m.RoleTitle, [][]string{
			{"You passed the " + m.RoleTitle + " work day: " + score},
			{"Your track record now shows " + m.RoleTitle + ", verified by Stack Dojo: " + origin + "/app/record."},
		}
	}
	lines := make([]string, 0, len(m.Items))
	for _, it := range m.Items {
		if it.Passed {
			lines = append(lines, it.Title+": held")
		} else {
			lines = append(lines, strings.TrimSpace(it.Title+": not yet. "+it.Summary))
		}
	}
	return m.RoleTitle + ": not yet", [][]string{
		{"Your " + m.RoleTitle + " work day: " + score},
		lines,
		{"You can take it again from " + examDate(m.RetryAfter, m.TimeZone) + ". Practice meanwhile: " + origin + "/app/practice."},
	}
}

func blocksText(blocks [][]string) string {
	ps := make([]string, 0, len(blocks))
	for _, b := range blocks {
		if len(b) > 0 {
			ps = append(ps, strings.Join(b, "\n"))
		}
	}
	return strings.Join(ps, "\n\n") + "\n"
}

var blocksHTML = template.Must(template.New("blocks").Parse(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>{{.Subject}}</title></head>
<body style="margin:0;padding:0;background:#ffffff;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0"><tr><td align="center" style="padding:24px 16px;">
<table role="presentation" width="560" cellpadding="0" cellspacing="0" border="0" style="max-width:560px;width:100%;"><tr><td style="font-family:Arial,Helvetica,sans-serif;font-size:16px;line-height:24px;color:#1a1a1a;">
{{range .Blocks}}{{if .}}<p style="margin:0 0 16px;">{{range $i, $l := .}}{{if $i}}<br>{{end}}{{$l}}{{end}}</p>
{{end}}{{end}}</td></tr></table>
</td></tr></table>
</body>
</html>
`))

// renderBlocksHTML is the one plain layout of the mails with no persona.
func renderBlocksHTML(subject string, blocks [][]string) (string, error) {
	var b bytes.Buffer
	err := blocksHTML.Execute(&b, struct {
		Subject string
		Blocks  [][]string
	}{subject, blocks})
	return b.String(), err
}

// sendExamResult renders and sends E2 or E3 from hello@. The ref is the attempt id; the attempt must belong to the
// row's learner, be published and have the result the kind names, or nothing is sent (a void or an appeal
// that came after the row was queued leaves it unsent, retried hourly).
func (o *Outbox) sendExamResult(ctx context.Context, e repo.Email) error {
	var attempt pgtype.UUID
	if err := attempt.Scan(e.Ref); err != nil || !e.LearnerID.Valid || len(e.Ref) != 36 {
		return fmt.Errorf("%w: %w: %s ref", errTemplate, errBadRef, e.Kind)
	}
	m, err := o.Reader.GetExamMail(ctx, attempt, e.LearnerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %w: no such attempt", errTemplate, errBadRef)
	}
	if err != nil {
		return fmt.Errorf("%w: load attempt: %w", errTemplate, err)
	}
	result := map[string]string{"E2": "passed", "E3": "not_yet"}[e.Kind]
	if m.State != "published" || m.Result != result {
		return fmt.Errorf("%w: %w: attempt is not a published %s", errTemplate, errBadRef, strconv.Quote(result))
	}
	subject, blocks := examBlocks(m, result, o.Origin)
	html, err := renderBlocksHTML(subject, blocks)
	if err != nil {
		return fmt.Errorf("%w: render: %w", errTemplate, err)
	}
	return o.Mail.Send(ctx, mail.Message{From: "hello@" + o.Domain, To: e.To, Subject: subject, Text: blocksText(blocks), HTML: html})
}
