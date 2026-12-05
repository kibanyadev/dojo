//go:build integration

package server_test

import (
	"strings"
	"testing"
	"time"
)

// E2 and E3 queued by publish_attempt reach Mailpit once, with the doc's wording and dates in the learner's zone.
func TestExamResultMailsReachMailpit(t *testing.T) {
	l := guardsFixture(t)
	// This test needs the compose API's sender, which guardsFixture quiets.
	asOwner(t, "DROP TRIGGER IF EXISTS it_guards_quiet_outbox ON email_outbox")
	asOwner(t, "UPDATE system_flags SET value = 'false'::jsonb WHERE key = 'pass_review_required'")
	asOwner(t, "UPDATE learners SET time_zone = 'Europe/Madrid' WHERE id = '"+l+"'")
	clearInbox(t)

	get := func(subject string) (text, html, from string) {
		t.Helper()
		waitFor(t, "the "+subject+" mail", func() bool { return len(inboxOf(t, egEmail)) > 0 })
		msgs := inboxOf(t, egEmail)
		if len(msgs) != 1 || msgs[0].Subject != subject {
			t.Fatalf("inbox: %+v", msgs)
		}
		var full struct{ Text, HTML string }
		mailpitGet(t, "/api/v1/message/"+msgs[0].ID, &full)
		clearInbox(t)
		return full.Text, full.HTML, msgs[0].From.Address
	}
	sent := func(id string) {
		t.Helper()
		waitFor(t, "the row marked sent", func() bool {
			return asOwner(t, "SELECT count(*) FROM email_outbox WHERE ref = '"+id+"' AND sent_at IS NOT NULL AND to_address IS NULL") == "1"
		})
		if got := asOwner(t, "SELECT count(*) FROM email_log WHERE learner_id = '"+l+"' AND kind IN ('E2', 'E3')"); got == "0" {
			t.Fatalf("no email_log row")
		}
	}

	id := egScored(t, l, true, true, false)
	if out, err := egPublish(t, id); err != nil || out != "published" {
		t.Fatalf("publish: %v %q", err, out)
	}
	text, html, from := get("You passed T")
	if from != "hello@dojo.test" || !strings.Contains(text, "You passed the T work day: 2 of 3 items held, 2 were needed.") ||
		!strings.Contains(text, "verified by Stack Dojo") || !strings.Contains(html, "/app/record") {
		t.Fatalf("E2 from %s: %q / %q", from, text, html)
	}
	sent(id)

	id = egScored(t, l, true, false, false)
	if out, err := egPublish(t, id); err != nil || out != "published" {
		t.Fatalf("publish: %v %q", err, out)
	}
	retry := asOwner(t, "SELECT to_char(retry_after AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"') FROM exam_attempts WHERE id = '"+id+"'")
	at, err := time.Parse(time.RFC3339, retry)
	if err != nil {
		t.Fatal(err)
	}
	madrid, err := time.LoadLocation("Europe/Madrid")
	if err != nil {
		t.Fatal(err)
	}
	text, html, _ = get("T: not yet")
	for _, w := range []string{"1 of 3 items held, 2 were needed.", "fixes: held", "reply: not yet. S", "You can take it again from " + at.In(madrid).Format("2 January 2006, 15:04") + ".", "/app/practice"} {
		if !strings.Contains(text, w) || !strings.Contains(html, strings.ReplaceAll(w, "'", "&#39;")) {
			t.Errorf("E3 misses %q: %q / %q", w, text, html)
		}
	}
	sent(id)
	time.Sleep(6 * time.Second)
	if n := len(inboxOf(t, egEmail)); n != 0 {
		t.Fatalf("a second mail went out: %d", n)
	}
}
