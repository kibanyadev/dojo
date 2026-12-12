//go:build integration

package server_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// POST /v1/exams/attempts/{id}/appeal (design 3.14, R85, PR 17): the route, the trigger as the route shows it, the
// attempt object's appeal fields and the corrected E2 through the sender's ref branch.

const appealRoute = "/v1/exams/attempts/"

// appealPublished makes the learner's attempt published with passed of 5 items held (4 are needed).
func appealPublished(t *testing.T, u labUser, passed int) string {
	t.Helper()
	asOwner(t, "DELETE FROM role_passes")
	asOwner(t, "DELETE FROM machines")
	asOwner(t, "DELETE FROM exam_attempts")
	a, _, _ := readyExam(t, u, 60)
	asOwner(t, "UPDATE exam_attempts SET state = 'submitted', started_at = now() - interval '4 hours', deadline = now() - interval '1 hour', submitted_at = now() - interval '10 minutes', submit_reason = 'learner', defend_closed_at = now() WHERE id = '"+a+"'")
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'submitted' WHERE attempt_id = '"+a+"'")
	asOwner(t, "INSERT INTO exam_item_results (org_id, attempt_id, item_code, passed, learner_summary) "+
		"SELECT a.org_id, a.id, i->>'code', (n <= "+itoa(passed)+"), 'summary' FROM exam_attempts a, jsonb_array_elements(a.def_snapshot->'items') WITH ORDINALITY AS t(i, n) WHERE a.id = '"+a+"'")
	if out, err := egAPI(t, "SELECT publish_attempt('"+a+"')"); err != nil || out != "published" {
		t.Fatalf("publish: %v %q", err, out)
	}
	return a
}

type appealObj struct {
	Attempt struct {
		State  string
		Result map[string]any
		Appeal map[string]any
	}
	Error string
}

func appealCall(t *testing.T, u labUser, id string, body any) (int, appealObj) {
	t.Helper()
	code, out := u.exam(http.MethodPost, appealRoute+id+"/appeal", body)
	var o appealObj
	if err := json.Unmarshal([]byte(out), &o); err != nil {
		t.Fatalf("appeal body %q: %v", out, err)
	}
	return code, o
}

func appealSetup(t *testing.T, logins ...string) map[string]labUser {
	t.Helper()
	was := dbq(t, "SELECT value FROM system_flags WHERE key = 'pass_review_required'")
	t.Cleanup(func() {
		asOwner(t, "UPDATE system_flags SET value = '"+was+"'::jsonb WHERE key = 'pass_review_required'")
	})
	us := examUsers(t, logins...)
	t.Cleanup(func() { asOwner(t, "UPDATE system_flags SET value = '2'::jsonb WHERE key = 'max_exam_machines'") })
	asOwner(t, "UPDATE system_flags SET value = '5'::jsonb WHERE key = 'max_exam_machines'")
	asOwner(t, "UPDATE system_flags SET value = 'false'::jsonb WHERE key = 'pass_review_required'")
	return us
}

func TestExamAppealRouteRefusals(t *testing.T) {
	us := appealSetup(t, "ada", "bob")
	ada, bob := us["ada"], us["bob"]
	id := appealPublished(t, ada, 2)
	const missing = "00000000-0000-4000-8000-000000000000"

	for name, c := range map[string]struct {
		body any
		code int
		err  string
	}{
		"empty":        {map[string]any{"reason": ""}, 400, "bad_request"},
		"blank":        {map[string]any{"reason": " \n "}, 400, "bad_request"},
		"missing":      {map[string]any{}, 400, "bad_request"},
		"too long":     {map[string]any{"reason": strings.Repeat("a", 1001)}, 400, "bad_request"},
		"control char": {map[string]any{"reason": "a\x07b"}, 400, "bad_request"},
		"tab":          {map[string]any{"reason": "a\tb"}, 400, "bad_request"},
	} {
		if code, o := appealCall(t, ada, id, c.body); code != c.code || o.Error != c.err {
			t.Errorf("%s: %d %+v", name, code, o)
		}
	}
	if got := dbq(t, "SELECT count(*) FROM exam_appeals"); got != "0" {
		t.Fatalf("a refused appeal wrote: %s", got)
	}
	if code, o := appealCall(t, bob, id, map[string]any{"reason": "mine"}); code != 404 || o.Error != "not_found" {
		t.Errorf("not the learner's: %d %+v", code, o)
	}
	if code, o := appealCall(t, ada, missing, map[string]any{"reason": "x"}); code != 404 || o.Error != "not_found" {
		t.Errorf("unknown attempt: %d %+v", code, o)
	}
	if code, o := appealCall(t, ada, "nope", map[string]any{"reason": "x"}); code != 404 || o.Error != "not_found" {
		t.Errorf("bad id: %d %+v", code, o)
	}
	if got := dbq(t, "SELECT state FROM exam_attempts WHERE id = '"+id+"'"); got != "published" {
		t.Fatalf("a refusal moved the attempt: %s", got)
	}
}

// The trigger's refusals read as appeal_closed. A different learner than the refusals test: the write budget is 10 a minute.
func TestExamAppealRouteClosed(t *testing.T) {
	us := appealSetup(t, "cy")
	ada := us["cy"]
	id := appealPublished(t, ada, 2)
	asOwner(t, "UPDATE exam_attempts SET published_at = now() - interval '8 days' WHERE id = '"+id+"'")
	if code, o := appealCall(t, ada, id, map[string]any{"reason": "late"}); code != 409 || o.Error != "appeal_closed" {
		t.Errorf("past the window: %d %+v", code, o)
	}
	asOwner(t, "UPDATE exam_attempts SET published_at = now() - interval '6 days 23 hours' WHERE id = '"+id+"'")
	pass := appealPublished(t, ada, 5)
	if code, o := appealCall(t, ada, pass, map[string]any{"reason": "a pass"}); code != 409 || o.Error != "appeal_closed" {
		t.Errorf("a pass: %d %+v", code, o)
	}
	nope := appealPublished(t, ada, 2)
	erOK(t, "void_attempt('"+nope+"', 'test void', 'published')")
	if code, o := appealCall(t, ada, nope, map[string]any{"reason": "voided"}); code != 409 || o.Error != "appeal_closed" {
		t.Errorf("voided: %d %+v", code, o)
	}
	if got := dbq(t, "SELECT count(*) FROM exam_appeals"); got != "0" {
		t.Fatalf("a refused appeal wrote: %s", got)
	}
}

func TestExamAppealRouteSendsAndShowsTheAppeal(t *testing.T) {
	us := appealSetup(t, "ada")
	ada := us["ada"]
	id := appealPublished(t, ada, 2)
	s := openMachineStream(t, "ada")

	code, out := ada.exam(http.MethodGet, "/v1/exams/current", nil)
	if !strings.Contains(out, `"appeal_until":"`) || !strings.Contains(out, `"appeal":null`) || code != 200 {
		t.Fatalf("before: %d %s", code, out)
	}
	until := dbq(t, "SELECT to_char((published_at + interval '7 days') AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"') FROM exam_attempts WHERE id = '"+id+"'")
	if !strings.Contains(out, `"appeal_until":"`+until+`"`) {
		t.Fatalf("appeal_until %s not in %s", until, out)
	}

	code, o := appealCall(t, ada, id, map[string]any{"reason": "  Part two was marked wrong\nlook again  "})
	if code != 201 || o.Attempt.State != "appealed" || o.Attempt.Result["appeal_until"] != nil || o.Attempt.Result["result"] != "not_yet" ||
		o.Attempt.Appeal["state"] != "open" || o.Attempt.Appeal["reason"] != "Part two was marked wrong\nlook again" ||
		o.Attempt.Appeal["created_at"] == nil || o.Attempt.Appeal["resolved_at"] != nil || o.Attempt.Appeal["note"] != nil {
		t.Fatalf("appeal: %d %+v", code, o)
	}
	if got := dbq(t, "SELECT (org_id = (SELECT org_id FROM exam_attempts WHERE id = '"+id+"'))::text||'/'||state||'/'||reason FROM exam_appeals WHERE attempt_id = '"+id+"'"); got != "true/open/Part two was marked wrong\nlook again" {
		t.Fatalf("row: %q", got)
	}
	var seen bool
	for _, ev := range examEvents(s, 2*time.Second) {
		seen = seen || (strings.Contains(ev, `"state":"appealed"`) && strings.Contains(ev, id))
	}
	if !seen {
		t.Errorf("no exam event for the appeal")
	}
	// An appealed attempt stays current however old it is.
	asOwner(t, "UPDATE exam_attempts SET published_at = now() - interval '30 days' WHERE id = '"+id+"'")
	if _, out = ada.exam(http.MethodGet, "/v1/exams/current", nil); !strings.Contains(out, `"state":"appealed"`) || !strings.Contains(out, `"appeal":{"state":"open"`) {
		t.Fatalf("old appealed: %s", out)
	}
	if code, o = appealCall(t, ada, id, map[string]any{"reason": "again"}); code != 409 || o.Error != "appeal_exists" {
		t.Errorf("second appeal: %d %+v", code, o)
	}

	// Upheld: back to published; the note shows only now, and a second appeal is still appeal_exists.
	op := erOperator(t, false)
	appeal := dbq(t, "SELECT id FROM exam_appeals WHERE attempt_id = '"+id+"'")
	asOwner(t, "UPDATE exam_attempts SET published_at = now() - interval '1 day' WHERE id = '"+id+"'")
	erOK(t, erResolve(appeal, "upheld", "'We checked part two.'", op, erExp(t, id)))
	_, out = ada.exam(http.MethodGet, "/v1/exams/current", nil)
	var cur appealObj
	if err := json.Unmarshal([]byte(out), &cur); err != nil || cur.Attempt.State != "published" || cur.Attempt.Appeal["state"] != "upheld" ||
		cur.Attempt.Appeal["note"] != "We checked part two." || cur.Attempt.Appeal["resolved_at"] == nil || cur.Attempt.Result["appeal_until"] != nil {
		t.Fatalf("upheld: %v %s", err, out)
	}
	if code, o = appealCall(t, ada, id, map[string]any{"reason": "again"}); code != 409 || o.Error != "appeal_exists" {
		t.Errorf("appeal after a decision: %d %+v", code, o)
	}
}

// Ownership is read under the lock: of concurrent appeals of one attempt the owner's wins once and every other call
// is a 409 or a 404, never a 500, and the attempt ends appealed with one row.
func TestExamAppealRouteRace(t *testing.T) {
	us := appealSetup(t, "ada", "bob")
	ada, bob := us["ada"], us["bob"]
	id := appealPublished(t, ada, 2)
	var mu sync.Mutex
	got := map[string][]int{}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		who, u := "ada", ada
		if i%3 == 2 {
			who, u = "bob", bob
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, out := u.exam(http.MethodPost, appealRoute+id+"/appeal", map[string]any{"reason": "race"})
			var o appealObj
			_ = json.Unmarshal([]byte(out), &o)
			if code == 409 && o.Error != "appeal_exists" {
				code = -409 // a loser must read the winner's row, not the trigger's refusal
			}
			mu.Lock()
			got[who] = append(got[who], code)
			mu.Unlock()
		}()
	}
	wg.Wait()
	created := 0
	for _, c := range got["ada"] {
		switch c {
		case 201:
			created++
		case 409:
		default:
			t.Errorf("ada got %d", c)
		}
	}
	for _, c := range got["bob"] {
		if c != 404 {
			t.Errorf("bob got %d", c)
		}
	}
	if created != 1 || dbq(t, "SELECT count(*) FROM exam_appeals WHERE attempt_id = '"+id+"'") != "1" || dbq(t, "SELECT state FROM exam_attempts WHERE id = '"+id+"'") != "appealed" {
		t.Fatalf("created %d, codes %v", created, got)
	}
}

// The mail side: E3 carries the appeal line while the window is open, and the corrected E2 goes once through the
// <attempt id>:appeal branch only for an overturned appeal of a published pass.
func TestExamAppealMails(t *testing.T) {
	l := guardsFixture(t)
	asOwner(t, "DROP TRIGGER IF EXISTS it_guards_quiet_outbox ON email_outbox")
	asOwner(t, "UPDATE system_flags SET value = 'false'::jsonb WHERE key = 'pass_review_required'")
	asOwner(t, "UPDATE learners SET time_zone = 'Europe/Madrid' WHERE id = '"+l+"'")
	madrid, err := time.LoadLocation("Europe/Madrid")
	if err != nil {
		t.Fatal(err)
	}
	clearInbox(t)
	get := func(subject string) string {
		t.Helper()
		waitFor(t, "the "+subject+" mail", func() bool { return len(inboxOf(t, egEmail)) > 0 })
		msgs := inboxOf(t, egEmail)
		if len(msgs) != 1 || msgs[0].Subject != subject {
			t.Fatalf("inbox: %+v", msgs)
		}
		var full struct{ Text string }
		mailpitGet(t, "/api/v1/message/"+msgs[0].ID, &full)
		clearInbox(t)
		return full.Text
	}
	quiet := func(what string) {
		t.Helper()
		time.Sleep(7 * time.Second)
		if n := len(inboxOf(t, egEmail)); n != 0 {
			t.Fatalf("%s: %d mails went out", what, n)
		}
	}
	queue := func(kind, ref string) {
		asOwner(t, "INSERT INTO email_outbox (learner_id, to_address, kind, ref) VALUES ('"+l+"', '"+egEmail+"', '"+kind+"', '"+ref+"')")
	}
	op := erOperator(t, false)

	// E3 in the window names the appeal and its end.
	id := egScored(t, l, true, false, false)
	if out, err := egPublish(t, id); err != nil || out != "published" {
		t.Fatalf("publish: %v %q", err, out)
	}
	until, err := time.Parse(time.RFC3339, dbq(t, "SELECT to_char((published_at + interval '7 days') AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"') FROM exam_attempts WHERE id = '"+id+"'"))
	if err != nil {
		t.Fatal(err)
	}
	text := get("T: not yet")
	if line := "Think a part was marked wrong? You can appeal once, until " + until.In(madrid).Format("2 January 2006, 15:04") + ": "; !strings.Contains(text, line) ||
		!strings.Contains(text, "/app/exam/et-role/result.") || strings.Index(text, "Practice meanwhile") > strings.Index(text, "Think a part") {
		t.Fatalf("E3 in the window: %q", text)
	}

	// Overturned: the corrected E2 goes once.
	if out, err := egAPI(t, eaAppeal(id, "Part two was marked wrong")); err != nil {
		t.Fatalf("appeal: %v %s", err, out)
	}
	appeal := dbq(t, "SELECT id FROM exam_appeals WHERE attempt_id = '"+id+"'")
	erOK(t, erOverride(id, "reply", "true", "'Read it again'", op, erExp(t, id)))
	erOK(t, erResolve(appeal, "overturned", "'Part two held up.'", op, erExp(t, id)))
	text = get("T: your appeal changed the result")
	for _, w := range []string{"changed the result: you passed, 2 of 3 items held, 2 were needed.", "The reviewer's note: Part two held up.", "verified by Stack Dojo: "} {
		if !strings.Contains(text, w) {
			t.Errorf("corrected E2 misses %q: %q", w, text)
		}
	}
	waitFor(t, "the row marked sent", func() bool {
		return asOwner(t, "SELECT count(*) FROM email_outbox WHERE ref = '"+id+":appeal' AND kind = 'E2' AND sent_at IS NOT NULL") == "1"
	})
	quiet("after the corrected E2")

	// An upheld appeal sends nothing; a hand-queued corrected E2 for it backs off unsent.
	id = egScored(t, l, true, false, false)
	if out, err := egPublish(t, id); err != nil || out != "published" {
		t.Fatalf("publish: %v %q", err, out)
	}
	get("T: not yet")
	if out, err := egAPI(t, eaAppeal(id, "Part two was marked wrong")); err != nil {
		t.Fatalf("appeal: %v %s", err, out)
	}
	appeal = dbq(t, "SELECT id FROM exam_appeals WHERE attempt_id = '"+id+"'")
	erOK(t, erResolve(appeal, "upheld", "'Checked.'", op, erExp(t, id)))
	queue("E2", id+":appeal")
	quiet("upheld appeal")
	if got := asOwner(t, "SELECT count(*) FROM email_outbox WHERE ref = '"+id+":appeal' AND sent_at IS NULL"); got != "1" {
		t.Fatalf("upheld: row not left unsent: %s", got)
	}

	// A voided attempt's appeal reads void and sends nothing.
	id = egScored(t, l, true, false, false)
	if out, err := egPublish(t, id); err != nil || out != "published" {
		t.Fatalf("publish: %v %q", err, out)
	}
	get("T: not yet")
	if out, err := egAPI(t, eaAppeal(id, "Part two was marked wrong")); err != nil {
		t.Fatalf("appeal: %v %s", err, out)
	}
	erOK(t, "void_attempt('"+id+"', 'test void', 'appealed')")
	queue("E2", id+":appeal")
	quiet("voided appeal")

	// Past the window E3 has no appeal line.
	id = eaPublished(t, l, "not_yet", "8 days")
	queue("E3", id)
	if text = get("T: not yet"); strings.Contains(text, "appeal") {
		t.Fatalf("E3 past the window: %q", text)
	}
}
