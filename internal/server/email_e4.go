package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kibanyadev/dojo/internal/mail"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

// hoursData is what E4 says: the threshold reached (80 or 100), the hours it stands for, the allowance, and the
// month and the day the hours reset (design 3.12).
type hoursData struct {
	Threshold int
	Used      string
	Allowance string
	Month     string
	Reset     string
	Link      string
}

// errBadRef marks an E4 row whose ref cannot name a mail; no retry can fix it, so it backs off for the long wait.
var errBadRef = errors.New("bad E4 ref")

// parseHoursRef reads the E4 ref <learner id>:<YYYY-MM>:<80|100>. Anything else is an error, so a malformed
// row never sends a mail.
func parseHoursRef(ref string) (learner string, month time.Time, threshold int, err error) {
	parts := strings.Split(ref, ":")
	if len(parts) != 3 {
		return "", time.Time{}, 0, errBadRef
	}
	if len(parts[0]) != 36 || len(parts[1]) != 7 {
		return "", time.Time{}, 0, errBadRef
	}
	month, err = time.Parse("2006-01", parts[1])
	if err != nil {
		return "", time.Time{}, 0, fmt.Errorf("%w month", errBadRef)
	}
	switch parts[2] {
	case "80":
		threshold = 80
	case "100":
		threshold = 100
	default:
		return "", time.Time{}, 0, fmt.Errorf("%w threshold", errBadRef)
	}
	return parts[0], month, threshold, nil
}

// hoursUnit is "hour" for one and "hours" otherwise.
func hoursUnit(n string) string {
	if n == "1" {
		return "hour"
	}
	return "hours"
}

func newHoursData(month time.Time, threshold, allowanceH int, origin string) hoursData {
	used := "" // empty when the threshold is not a whole number of hours: the copy then says the percent
	if allowanceH*threshold%100 == 0 {
		used = strconv.Itoa(allowanceH * threshold / 100)
	}
	return hoursData{
		Threshold: threshold,
		Used:      used,
		Allowance: strconv.Itoa(allowanceH),
		Month:     month.Format("January"),
		Reset:     "1 " + month.AddDate(0, 1, 0).Format("January"),
		Link:      origin + "/app/lab",
	}
}

func hoursSubject(d hoursData) string {
	if d.Threshold == 100 {
		return "Your hosted hours for " + d.Month + " are used up"
	}
	return "Most of your hosted hours for " + d.Month + " are used"
}

// hoursParagraphs is the body, one string per paragraph, shared by the text and HTML parts.
func hoursParagraphs(d hoursData) []string {
	if d.Threshold == 100 {
		return []string{"You have used all " + d.Allowance + " hosted " + hoursUnit(d.Allowance) + " for " + d.Month +
			". Hosted machines are off for you until " + d.Reset + ", when the hours reset. Local labs on your own computer have no limit."}
	}
	amount := d.Used
	if amount == "" {
		amount = strconv.Itoa(d.Threshold) + " percent"
	}
	return []string{"You have used " + amount + " of your " + d.Allowance + " hosted " + hoursUnit(d.Allowance) + " for " + d.Month +
		". When they run out, your hosted machine stops and you cannot start another until " + d.Reset +
		". Local labs on your own computer have no limit. See your hours with dojo status --quota or on " + d.Link + "."}
}

func hoursText(d hoursData) string { return strings.Join(hoursParagraphs(d), "\n\n") + "\n" }

var hoursHTML = template.Must(template.New("e4").Parse(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>{{.Subject}}</title></head>
<body style="margin:0;padding:0;background:#ffffff;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0"><tr><td align="center" style="padding:24px 16px;">
<table role="presentation" width="560" cellpadding="0" cellspacing="0" border="0" style="max-width:560px;width:100%;"><tr><td style="font-family:Arial,Helvetica,sans-serif;font-size:16px;line-height:24px;color:#1a1a1a;">
{{range .Paragraphs}}<p style="margin:0 0 16px;">{{.}}</p>
{{end}}</td></tr></table>
</td></tr></table>
</body>
</html>
`))

func renderHoursHTML(d hoursData) (string, error) {
	var b bytes.Buffer
	err := hoursHTML.Execute(&b, struct {
		Subject    string
		Paragraphs []string
	}{hoursSubject(d), hoursParagraphs(d)})
	return b.String(), err
}

// loadFreeHostedH reads free_hosted_h; a missing, malformed or non-positive value is an error.
func loadFreeHostedH(ctx context.Context, r OutboxReader) (int, error) {
	raw, err := r.GetSystemFlag(ctx, "free_hosted_h")
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, errors.New("free_hosted_h is not set")
	}
	if err != nil {
		return 0, err
	}
	var h int
	if err := json.Unmarshal(raw, &h); err != nil || h <= 0 {
		return 0, errors.New("free_hosted_h is not a positive number")
	}
	return h, nil
}

// sendHoursLow renders and sends E4, from hello@. The month and threshold come from the ref, the allowance
// from free_hosted_h now. A ref that does not parse or names another learner sends nothing.
func (o *Outbox) sendHoursLow(ctx context.Context, e repo.Email) error {
	learner, month, threshold, err := parseHoursRef(e.Ref)
	if err != nil {
		return fmt.Errorf("%w: %w", errTemplate, err)
	}
	if !e.LearnerID.Valid || e.LearnerID.String() != strings.ToLower(learner) {
		return fmt.Errorf("%w: %w: ref does not match its learner", errTemplate, errBadRef)
	}
	h, err := loadFreeHostedH(ctx, o.Reader)
	if err != nil {
		return fmt.Errorf("%w: %w", errTemplate, err)
	}
	d := newHoursData(month, threshold, h, o.Origin)
	html, err := renderHoursHTML(d)
	if err != nil {
		return fmt.Errorf("%w: render: %w", errTemplate, err)
	}
	return o.Mail.Send(ctx, mail.Message{From: "hello@" + o.Domain, To: e.To, Subject: hoursSubject(d), Text: hoursText(d), HTML: html})
}
