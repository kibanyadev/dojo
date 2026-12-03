//go:build integration

package server_test

import (
	"strings"
	"testing"
	"time"
)

// E4 queued by queue_hours_mail reaches Mailpit once per threshold, however often the function runs.
func TestHoursLowMailGoesOutAtEachThresholdOnce(t *testing.T) {
	l := hostedLearner(t)
	const addr = "hosted-it@example.test"
	asOwner(t, "DELETE FROM hosted_sessions")
	clearInbox(t)
	t.Cleanup(func() { asOwner(t, "DELETE FROM hosted_sessions") })

	const month = "date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'"
	used := func(from, to int) {
		for at := from; at < to; at += 14400 {
			session(t, l, "NULL", month+" + interval '"+itoa(at)+" seconds'", month+" + interval '"+itoa(min(at+14400, to))+" seconds'")
		}
	}
	call := func() { asOwner(t, "SELECT queue_hours_mail('"+l+"', now())") }
	name := time.Now().UTC().Format("January")
	next := time.Now().UTC().AddDate(0, 1, 0)
	reset := "1 " + time.Date(next.Year(), next.Month(), 1, 0, 0, 0, 0, time.UTC).Format("January")

	check := func(subject string, wants ...string) {
		t.Helper()
		waitFor(t, "the E4 mail", func() bool { return len(inboxOf(t, addr)) > 0 })
		msgs := inboxOf(t, addr)
		if len(msgs) != 1 || msgs[0].Subject != subject || msgs[0].From.Address != "hello@dojo.test" {
			t.Fatalf("inbox: %+v", msgs)
		}
		var full struct{ Text, HTML string }
		mailpitGet(t, "/api/v1/message/"+msgs[0].ID, &full)
		for part, body := range map[string]string{"text": full.Text, "html": full.HTML} {
			for _, w := range append(wants, "Local labs on your own computer have no limit.", reset) {
				if !strings.Contains(body, w) {
					t.Errorf("%s part misses %q: %q", part, w, body)
				}
			}
		}
		clearInbox(t)
	}

	used(0, 28800)
	call()
	call()
	check("Most of your hosted hours for "+name+" are used", "8 of your 10 hosted hours", "dojo status --quota", "/app/lab")

	used(28800, 36000)
	call()
	call()
	check("Your hosted hours for "+name+" are used up", "all 10 hosted hours")

	waitFor(t, "both rows marked sent", func() bool {
		return asOwner(t, "SELECT count(*) FROM email_outbox WHERE kind = 'E4' AND ref LIKE '"+l+":%' AND sent_at IS NOT NULL AND to_address IS NULL") == "2"
	})
	if got := asOwner(t, "SELECT count(*) FROM email_log WHERE learner_id = '"+l+"' AND kind = 'E4'"); got != "2" {
		t.Fatalf("email_log rows: %s", got)
	}
	call()
	time.Sleep(12 * time.Second)
	if n := len(inboxOf(t, addr)); n != 0 {
		t.Fatalf("a repeated call sent %d more mails", n)
	}
}
