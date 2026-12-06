//go:build integration

package server_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// Exam preflight routes (design 3.13, PR 10): rules, the preflight attempt, the CLI report and cancel.

const examDefSQL = "INSERT INTO exam_defs (org_id, role_id, catalog_version, duration_s, pause_s, pass_items, test_out, parts) " +
	"SELECT o.id, r.id, '" + ctVersion + "', 10800, 900, 4, true, " +
	`'[{"code":"ticket","title":"A ticket from Javi"},{"code":"brief","title":"A vague brief"}]'::jsonb ` +
	"FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = 'support-l1'"

const examItemsSQL = "INSERT INTO exam_items (org_id, role_id, code, kind, part, title, position) " +
	"SELECT o.id, r.id, v.code, v.kind, v.part, v.title, v.pos FROM orgs o, roles r, (VALUES " +
	"('fixes', 'machine', 'ticket', 'The fixes', 1), ('reply', 'rubric', 'ticket', 'Your reply', 2), ('brief', 'rubric', 'brief', 'Your questions', 3), " +
	"('update', 'rubric', 'brief', 'Your update', 4), ('handoff', 'rubric', 'brief', 'Your handoff', 5)) AS v(code, kind, part, title, pos) " +
	"WHERE o.slug = 'public' AND r.slug = 'support-l1'"

const examVariantSQL = "INSERT INTO exam_variants (id, org_id, role_id, catalog_version, parts, rubrics, defend, bundle_key, bundle_sha256, bundle_bytes) " +
	"SELECT 'support-l1/day-01', o.id, r.id, '" + ctVersion + "', '{}'::jsonb, '{\"reply\":[\"SECRET-RUBRIC\"]}'::jsonb, '[\"a\",\"b\",\"c\"]'::jsonb, " +
	"'exams/support-l1/day-01/" + examSHA + ".tar.gz', '" + examSHA + "', 1 FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = 'support-l1'"

// examUsers seeds the catalog and the support-l1 exam (one live variant, five items) and signs the learners in. The
// exam rows and the attempts go before the catalog wipe of freshCatalog (cleanups run last in, first out).
func examUsers(t *testing.T, logins ...string) map[string]labUser {
	t.Helper()
	us := labFixture(t, logins...)
	quietMachines(t)
	clean := func() {
		asOwner(t, "DELETE FROM machines")
		asOwner(t, "DELETE FROM role_passes")
		asOwner(t, "DELETE FROM exam_attempts")
		asOwner(t, "DELETE FROM exam_variants")
		asOwner(t, "DELETE FROM exam_defs")
	}
	clean()
	t.Cleanup(clean)
	asOwner(t, examDefSQL)
	asOwner(t, examItemsSQL)
	asOwner(t, examVariantSQL)
	asOwner(t, "UPDATE system_flags SET value = '2'::jsonb WHERE key = 'max_exam_machines'")
	return us
}

// passTickets marks the only support-l1 ticket passed for ada, so the tickets rule holds.
func passTickets(t *testing.T) { setProgress(t, "support-l1/c", "passed", "") }

type examAttempt struct {
	ID        string `json:"id"`
	Role      string `json:"role"`
	RoleTitle string `json:"role_title"`
	State     string `json:"state"`
	TestOut   bool   `json:"test_out"`
	ServerNow string `json:"server_now"`
	Clock     struct {
		StartedAt *string `json:"started_at"`
		PauseS    int     `json:"pause_s"`
	} `json:"clock"`
	Preflight []struct {
		ID, Status, Version string
	} `json:"preflight"`
}

func (u labUser) exam(method, path string, body any) (int, string) {
	return u.c.call(method, path, u.tok, body)
}

func attemptOf(t *testing.T, out string) examAttempt {
	t.Helper()
	var m struct{ Attempt *examAttempt }
	if err := json.Unmarshal([]byte(out), &m); err != nil || m.Attempt == nil {
		t.Fatalf("no attempt in %q (%v)", out, err)
	}
	return *m.Attempt
}

func lineStatus(a examAttempt, id string) string {
	for _, l := range a.Preflight {
		if l.ID == id {
			return l.Status
		}
	}
	return "missing"
}

func reasonCodes(t *testing.T, out string) string {
	t.Helper()
	var m struct{ Reasons []struct{ Code string } }
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("reasons in %q: %v", out, err)
	}
	var codes []string
	for _, r := range m.Reasons {
		codes = append(codes, r.Code)
	}
	return strings.Join(codes, ",")
}

const adaID = "(SELECT id FROM learners WHERE github_id = 1001)"

// publishedAttempt inserts a published attempt of ada's for support-l1 as the migration role.
func publishedAttempt(t *testing.T, result, retry string) {
	t.Helper()
	asOwner(t, "INSERT INTO exam_attempts (org_id, learner_id, role_id, state, started_at, deadline, submitted_at, defend_closed_at, result, items_passed, "+
		"published_at, grade_status, retry_after, variant_id, def_snapshot) SELECT l.org_id, l.id, r.id, 'published', now() - interval '4 hours', now() - interval '1 hour', "+
		"now() - interval '1 hour', now() - interval '30 minutes', '"+result+"', 3, now() - interval '20 minutes', 'published', "+retry+", 'support-l1/day-01', '{}'::jsonb "+
		"FROM learners l, roles r WHERE l.github_id = 1001 AND r.slug = 'support-l1'")
	if result == "passed" {
		asOwner(t, "INSERT INTO role_passes (org_id, learner_id, role_id, attempt_id, exam_result) SELECT org_id, learner_id, role_id, id, 'passed' FROM exam_attempts WHERE result = 'passed'")
	}
}

func TestExamRulesObject(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	code, out := ada.exam(http.MethodGet, "/v1/exams/support-l1", nil)
	var rules struct {
		Role, Title    string
		Ready          bool
		TestOutAllowed bool `json:"test_out_allowed"`
		CanStart       bool `json:"can_start"`
		Passed         bool
		DurationS      int     `json:"duration_s"`
		PauseS         int     `json:"pause_s"`
		PassItems      int     `json:"pass_items"`
		ItemsTotal     int     `json:"items_total"`
		TimeFactor     float64 `json:"time_factor"`
		Parts          []map[string]string
		Reasons        []map[string]any
		Current        any
	}
	if code != 200 || json.Unmarshal([]byte(out), &rules) != nil {
		t.Fatalf("rules: %d %s", code, out)
	}
	if rules.Role != "support-l1" || rules.Title != "Support L1" || !rules.Ready || !rules.TestOutAllowed || rules.CanStart || rules.Passed ||
		rules.DurationS != 10800 || rules.PauseS != 900 || rules.PassItems != 4 || rules.ItemsTotal != 5 || rules.TimeFactor != 1 ||
		len(rules.Parts) != 2 || rules.Parts[0]["code"] != "ticket" || rules.Current != nil {
		t.Fatalf("rules: %s", out)
	}
	if len(rules.Reasons) != 1 || rules.Reasons[0]["code"] != "tickets_left" || rules.Reasons[0]["count"] != float64(1) {
		t.Fatalf("reasons: %v", rules.Reasons)
	}
	if strings.Contains(out, "SECRET-RUBRIC") || strings.Contains(out, "rubric") {
		t.Fatalf("rules leak the variant: %s", out)
	}

	// A revisit ticket counts as passed; extra time doubles to 1.5.
	setProgress(t, "support-l1/c", "revisit", "")
	asOwner(t, "UPDATE learners SET extra_time = true WHERE github_id = 1001")
	_, out = ada.exam(http.MethodGet, "/v1/exams/support-l1", nil)
	if reasonCodes(t, out) != "" || !strings.Contains(out, `"can_start":true`) || !strings.Contains(out, `"time_factor":1.5`) || !strings.Contains(out, `"reasons":[]`) {
		t.Fatalf("eligible: %s", out)
	}

	// A retired variant leaves nothing to draw: the exam is not ready.
	asOwner(t, "UPDATE exam_variants SET retired_at = now()")
	_, out = ada.exam(http.MethodGet, "/v1/exams/support-l1", nil)
	if reasonCodes(t, out) != "exam_not_ready" || !strings.Contains(out, `"ready":false`) {
		t.Fatalf("retired: %s", out)
	}
	// A role with an exam flag and no def loaded reads the same, with no numbers.
	_, out = ada.exam(http.MethodGet, "/v1/exams/systems-l2", nil)
	if reasonCodes(t, out) != "exam_not_ready" || !strings.Contains(out, `"ready":false`) || !strings.Contains(out, `"parts":[]`) {
		t.Fatalf("no def: %s", out)
	}
	for _, role := range []string{"foundations", "nope", "Support_L1"} { // no exam, no role, not a slug
		if code, out := ada.exam(http.MethodGet, "/v1/exams/"+role, nil); code != 404 || !strings.Contains(out, "not_found") {
			t.Fatalf("%s: %d %s", role, code, out)
		}
	}
	if code, _ := ada.c.call(http.MethodGet, "/v1/exams/support-l1", "", nil); code != 401 {
		t.Fatalf("anonymous: %d", code)
	}
}

func TestExamRulesReasonsInOrder(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	publishedAttempt(t, "not_yet", "now() + interval '3 days'")
	code, out := ada.exam(http.MethodGet, "/v1/exams/support-l1", nil)
	if code != 200 || reasonCodes(t, out) != "tickets_left,retry_wait" || !strings.Contains(out, `"retry_after":"`) {
		t.Fatalf("not yet: %d %s", code, out)
	}
	asOwner(t, "UPDATE exam_attempts SET retry_after = now() - interval '1 minute'")
	passTickets(t)
	if _, out = ada.exam(http.MethodGet, "/v1/exams/support-l1", nil); reasonCodes(t, out) != "" {
		t.Fatalf("retry date past: %s", out)
	}
	asOwner(t, "DELETE FROM exam_attempts")
	publishedAttempt(t, "passed", "NULL")
	_, out = ada.exam(http.MethodGet, "/v1/exams/support-l1", nil)
	if reasonCodes(t, out) != "passed" || !strings.Contains(out, `"passed":true`) || !strings.Contains(out, `"can_start":false`) {
		t.Fatalf("passed: %s", out)
	}
	// An advanced role needs a Supporter, and none exists in v1.
	asOwner(t, "DELETE FROM role_passes")
	asOwner(t, "DELETE FROM exam_attempts")
	asOwner(t, "UPDATE roles SET advanced = true WHERE slug = 'support-l1'")
	if _, out = ada.exam(http.MethodGet, "/v1/exams/support-l1", nil); reasonCodes(t, out) != "supporter_only" {
		t.Fatalf("advanced: %s", out)
	}
}

func TestExamAttemptStartAndRepeat(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	code, out := ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{})
	if code != 403 || !strings.Contains(out, `"error":"exam_not_eligible"`) || reasonCodes(t, out) != "tickets_left" || !strings.Contains(out, `"count":1`) {
		t.Fatalf("tickets left: %d %s", code, out)
	}
	if n := asOwner(t, "SELECT count(*) FROM exam_attempts"); strings.TrimSpace(n) != "0" {
		t.Fatalf("a refused start wrote %s rows", n)
	}

	// Test out skips the tickets rule where the exam allows it, and is recorded.
	code, out = ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{"test_out": true})
	a := attemptOf(t, out)
	if code != 201 || a.State != "preflight" || !a.TestOut || a.Role != "support-l1" || a.RoleTitle != "Support L1" || a.Clock.StartedAt != nil || a.Clock.PauseS != 900 {
		t.Fatalf("created: %d %s", code, out)
	}
	if got := strings.TrimSpace(asOwner(t, "SELECT state||'/'||test_out||'/'||access||'/'||(variant_id IS NULL)||'/'||(def_snapshot IS NULL) FROM exam_attempts")); got != "preflight/true/open/true/true" {
		t.Fatalf("row: %s", got)
	}
	if time.Since(mustParse(t, a.ServerNow)) > time.Minute {
		t.Fatalf("server_now %s", a.ServerNow)
	}
	// Server lines: rules ok, no lab, exam slot open (2 slots); CLI lines unknown.
	for id, want := range map[string]string{"rules": "ok", "hosted_lab": "ok", "exam_slot": "ok", "cli_version": "unknown", "ssh": "unknown", "local_lab": "unknown"} {
		if got := lineStatus(a, id); got != want {
			t.Errorf("line %s = %s, want %s: %s", id, got, want, out)
		}
	}
	if strings.Contains(out, "SECRET-RUBRIC") || strings.Contains(out, `"parts"`) || strings.Contains(out, `"machine"`) {
		t.Fatalf("object too wide: %s", out)
	}

	// A repeat answers with the same attempt and writes nothing, whatever the body asks.
	code, out = ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{"test_out": false})
	if again := attemptOf(t, out); code != 200 || again.ID != a.ID || !again.TestOut {
		t.Fatalf("repeat: %d %s", code, out)
	}
	// The current attempt is the same one.
	code, out = ada.exam(http.MethodGet, "/v1/exams/current", nil)
	if cur := attemptOf(t, out); code != 200 || cur.ID != a.ID {
		t.Fatalf("current: %d %s", code, out)
	}
	// The rules object points at it.
	if _, out = ada.exam(http.MethodGet, "/v1/exams/support-l1", nil); !strings.Contains(out, `"current":{"id":"`+a.ID+`","state":"preflight"}`) {
		t.Fatalf("rules current: %s", out)
	}
	// Another role while one is open names it: the open attempt reason, with the role.
	code, out = ada.exam(http.MethodPost, "/v1/exams/systems-l2/attempts", map[string]any{})
	if code != 403 || reasonCodes(t, out) != "exam_not_ready,open_attempt" || !strings.Contains(out, `"role":"support-l1"`) {
		t.Fatalf("other role: %d %s", code, out)
	}
	for _, c := range []struct {
		role string
		body any
		code int
	}{{"foundations", map[string]any{}, 404}, {"nope", map[string]any{}, 404}, {"support-l1", map[string]any{"x": 1}, 400}} {
		if code, out := ada.exam(http.MethodPost, "/v1/exams/"+c.role+"/attempts", c.body); code != c.code {
			t.Errorf("%s %v: %d %s", c.role, c.body, code, out)
		}
	}
	if n := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM exam_attempts")); n != "1" {
		t.Fatalf("attempts: %s", n)
	}
}

func mustParse(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func TestExamAttemptTestOutNeedsTheExamToAllowIt(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	asOwner(t, "UPDATE exam_defs SET test_out = false")
	code, out := ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{"test_out": true})
	if code != 403 || reasonCodes(t, out) != "tickets_left" {
		t.Fatalf("%d %s", code, out)
	}
	passTickets(t)
	code, out = ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{"test_out": true})
	if a := attemptOf(t, out); code != 201 || a.TestOut {
		t.Fatalf("test_out recorded where the exam does not allow it: %d %s", code, out)
	}
}

func TestExamAttemptRaceMakesOne(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	passTickets(t)
	var wg sync.WaitGroup
	codes := make(chan int, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _ := ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{})
			codes <- code
		}()
	}
	wg.Wait()
	close(codes)
	created := 0
	for c := range codes {
		switch c {
		case 201:
			created++
		case 200:
		default:
			t.Errorf("status %d", c)
		}
	}
	if n := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM exam_attempts")); created != 1 || n != "1" {
		t.Fatalf("created=%d rows=%s", created, n)
	}
}

func TestExamAttemptRefusedWhileRetryDateAhead(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	passTickets(t)
	publishedAttempt(t, "not_yet", "now() + interval '2 days'")
	code, out := ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{})
	if code != 403 || reasonCodes(t, out) != "retry_wait" {
		t.Fatalf("%d %s", code, out)
	}
	asOwner(t, "UPDATE exam_attempts SET retry_after = now() - interval '1 second'")
	if code, out = ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{}); code != 201 {
		t.Fatalf("after the date: %d %s", code, out)
	}
}

func TestExamCurrentWindow(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	code, out := ada.exam(http.MethodGet, "/v1/exams/current", nil)
	if code != 200 || strings.TrimSpace(out) != `{"attempt":null}` {
		t.Fatalf("none: %d %s", code, out)
	}
	// A published attempt stays current for 7 days, then is gone.
	publishedAttempt(t, "not_yet", "now() + interval '1 day'")
	if _, out = ada.exam(http.MethodGet, "/v1/exams/current", nil); attemptOf(t, out).State != "published" {
		t.Fatalf("published: %s", out)
	}
	asOwner(t, "UPDATE exam_attempts SET published_at = now() - interval '8 days'")
	if _, out = ada.exam(http.MethodGet, "/v1/exams/current", nil); strings.TrimSpace(out) != `{"attempt":null}` {
		t.Fatalf("old published: %s", out)
	}
	// An open attempt wins over a newer published one.
	asOwner(t, "UPDATE exam_attempts SET published_at = now(), retry_after = now() - interval '1 minute'")
	passTickets(t)
	_, out = ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{})
	if a := attemptOf(t, out); a.State != "preflight" {
		t.Fatalf("open: %s", out)
	}
	if _, out = ada.exam(http.MethodGet, "/v1/exams/current", nil); attemptOf(t, out).State != "preflight" {
		t.Fatalf("current: %s", out)
	}
}

func TestExamPreflightReport(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	passTickets(t)
	body := map[string]any{"cli_version": "1.2.0", "ssh": "ok", "local_lab": false}
	if code, out := ada.exam(http.MethodPut, "/v1/exams/current/preflight", body); code != 409 || !strings.Contains(out, "not_preflight") {
		t.Fatalf("no attempt: %d %s", code, out)
	}
	ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{})

	key := newKey(t)
	body["ssh_public_key"] = key
	code, out := ada.exam(http.MethodPut, "/v1/exams/current/preflight", body)
	a := attemptOf(t, out)
	if code != 200 || a.State != "preflight" || lineStatus(a, "cli_version") != "ok" || lineStatus(a, "ssh") != "ok" || lineStatus(a, "local_lab") != "ok" {
		t.Fatalf("report: %d %s", code, out)
	}
	if !strings.Contains(out, `"version":"1.2.0"`) {
		t.Fatalf("version missing: %s", out)
	}
	// The key lands on the calling token only (R10).
	if got := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM cli_tokens WHERE ssh_public_key = '"+strings.Join(strings.Fields(key)[:2], " ")+"'")); got != "1" {
		t.Fatalf("stored keys: %s (key %q)", got, key)
	}
	if got := strings.TrimSpace(asOwner(t, "SELECT preflight->>'cli_version' || '/' || (preflight->>'ssh') || '/' || (preflight->>'local_lab') FROM exam_attempts")); got != "1.2.0/ok/false" {
		t.Fatalf("stored report: %s", got)
	}

	// Under the minimum version, a failed SSH handshake and a local lab warn; none blocks (R60).
	asOwner(t, `UPDATE system_flags SET value = '"1.5.0"'::jsonb WHERE key = 'min_cli_version'`)
	t.Cleanup(func() { asOwner(t, `UPDATE system_flags SET value = '"0.0.0"'::jsonb WHERE key = 'min_cli_version'`) })
	code, out = ada.exam(http.MethodPut, "/v1/exams/current/preflight", map[string]any{"cli_version": "1.2.0", "ssh": "failed", "local_lab": true})
	a = attemptOf(t, out)
	if code != 200 || lineStatus(a, "cli_version") != "warn" || lineStatus(a, "ssh") != "warn" || lineStatus(a, "local_lab") != "warn" || lineStatus(a, "rules") != "ok" {
		t.Fatalf("warn: %d %s", code, out)
	}
	if _, out = ada.exam(http.MethodPut, "/v1/exams/current/preflight", map[string]any{"cli_version": "1.5.0", "ssh": "skipped", "local_lab": false}); lineStatus(attemptOf(t, out), "ssh") != "skipped" {
		t.Fatalf("skipped: %s", out)
	}

	for name, b := range map[string]map[string]any{
		"bad key":     {"cli_version": "1.2.0", "ssh": "ok", "local_lab": false, "ssh_public_key": "ssh-rsa AAAA nope"},
		"bad ssh":     {"cli_version": "1.2.0", "ssh": "maybe", "local_lab": false},
		"no version":  {"ssh": "ok", "local_lab": false},
		"bad version": {"cli_version": "x y", "ssh": "ok", "local_lab": false},
	} {
		want := 400
		if code, out := ada.exam(http.MethodPut, "/v1/exams/current/preflight", b); code != want {
			t.Errorf("%s: %d %s", name, code, out)
		}
	}
	// Once the attempt has moved on, a report is refused.
	asOwner(t, "UPDATE exam_attempts SET state = 'preparing', variant_id = 'support-l1/day-01', def_snapshot = '{}'::jsonb")
	if code, out := ada.exam(http.MethodPut, "/v1/exams/current/preflight", map[string]any{"cli_version": "1.2.0", "ssh": "ok", "local_lab": false}); code != 409 || !strings.Contains(out, "not_preflight") {
		t.Fatalf("preparing: %d %s", code, out)
	}
}

func TestExamPreflightServerLines(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	passTickets(t)
	_, out := ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{})
	if lineStatus(attemptOf(t, out), "exam_slot") != "ok" {
		t.Fatalf("slots: %s", out)
	}
	line := func(id string) string {
		_, out := ada.exam(http.MethodGet, "/v1/exams/current", nil)
		return lineStatus(attemptOf(t, out), id)
	}
	// No slots, no exam machine: full.
	asOwner(t, "UPDATE system_flags SET value = '0'::jsonb WHERE key = 'max_exam_machines'")
	if got := line("exam_slot"); got != "failed" {
		t.Fatalf("zero slots: %s", got)
	}
	// A usable warm exam row admits at once, without a free slot.
	asOwner(t, "INSERT INTO machines (kind, state, runner_id, instance_id, private_ip, ready_at, expires_at) "+
		"VALUES ('exam', 'warm', gen_random_uuid(), 'i-exam-warm', '10.0.0.9', now(), now() + interval '1 hour')")
	asOwner(t, "UPDATE system_flags SET value = '1'::jsonb WHERE key = 'max_exam_machines'")
	if got := line("exam_slot"); got != "ok" {
		t.Fatalf("warm row: %s", got)
	}
	// The slots in use are full: not admitted, warm row or not.
	asOwner(t, "INSERT INTO machines (org_id, learner_id, kind, state, attempt_id, runner_id) SELECT l.org_id, l.id, 'exam', 'running', a.id, gen_random_uuid() "+
		"FROM learners l, exam_attempts a WHERE l.github_id = 1001 AND a.learner_id = l.id")
	if got := line("exam_slot"); got != "failed" {
		t.Fatalf("slots in use: %s", got)
	}
	asOwner(t, "DELETE FROM machines")
	// An active hosted lab blocks Start (R61).
	asOwner(t, "UPDATE system_flags SET value = '2'::jsonb WHERE key = 'max_exam_machines'")
	asOwner(t, "INSERT INTO machines (org_id, learner_id, kind, item_id, state) SELECT org_id, id, 'lab', 'foundations/a', 'running' FROM learners WHERE github_id = 1001")
	if got := line("hosted_lab"); got != "failed" {
		t.Fatalf("hosted lab: %s", got)
	}
	asOwner(t, "DELETE FROM machines")
	if got := line("hosted_lab"); got != "ok" {
		t.Fatalf("lab gone: %s", got)
	}
	// A rule that no longer holds blocks too: a retry date set after the attempt was made.
	asOwner(t, "INSERT INTO exam_attempts (org_id, learner_id, role_id, state, started_at, deadline, submitted_at, defend_closed_at, result, items_passed, published_at, grade_status, retry_after, variant_id, def_snapshot) "+
		"SELECT l.org_id, l.id, r.id, 'published', now(), now(), now(), now(), 'not_yet', 1, now(), 'published', now() + interval '1 day', 'support-l1/day-01', '{}'::jsonb FROM learners l, roles r WHERE l.github_id = 1001 AND r.slug = 'support-l1'")
	if got := line("rules"); got != "failed" {
		t.Fatalf("rules: %s", got)
	}
}

func TestExamCancel(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	passTickets(t)
	if code, _ := ada.exam(http.MethodDelete, "/v1/exams/current", nil); code != 204 {
		t.Fatalf("nothing to cancel: %d", code)
	}
	ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{})
	if code, _ := ada.exam(http.MethodDelete, "/v1/exams/current", nil); code != 204 {
		t.Fatalf("cancel preflight: %d", code)
	}
	if n := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM exam_attempts")); n != "0" {
		t.Fatalf("attempts after cancel: %s", n)
	}
	if code, _ := ada.exam(http.MethodDelete, "/v1/exams/current", nil); code != 204 {
		t.Fatalf("repeat cancel: %d", code)
	}
	// The learner may start again at once.
	if code, out := ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{}); code != 201 {
		t.Fatalf("start again: %d %s", code, out)
	}
	// A running attempt cannot be canceled, and nothing changes.
	asOwner(t, "UPDATE exam_attempts SET state = 'preparing', variant_id = 'support-l1/day-01', def_snapshot = '{}'::jsonb")
	asOwner(t, "UPDATE exam_attempts SET state = 'running', started_at = now(), deadline = now() + interval '3 hours', variant_id = 'support-l1/day-01', def_snapshot = '{}'::jsonb")
	code, out := ada.exam(http.MethodDelete, "/v1/exams/current", nil)
	if code != 409 || !strings.Contains(out, `"exam_started"`) {
		t.Fatalf("running: %d %s", code, out)
	}
	if got := strings.TrimSpace(asOwner(t, "SELECT state FROM exam_attempts")); got != "running" {
		t.Fatalf("state %s", got)
	}
}

func TestExamCancelPreparingStopsItsMachine(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	passTickets(t)
	ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{})
	asOwner(t, "UPDATE exam_attempts SET state = 'preparing', variant_id = 'support-l1/day-01', def_snapshot = '{}'::jsonb")
	asOwner(t, "INSERT INTO machines (org_id, learner_id, kind, state, attempt_id, runner_id, step) SELECT l.org_id, l.id, 'exam', 'preparing', a.id, gen_random_uuid(), 'boot' "+
		"FROM learners l, exam_attempts a WHERE l.github_id = 1001 AND a.learner_id = l.id")
	if code, out := ada.exam(http.MethodDelete, "/v1/exams/current", nil); code != 204 {
		t.Fatalf("cancel preparing: %d %s", code, out)
	}
	if n := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM exam_attempts")); n != "0" {
		t.Fatalf("attempts: %s", n)
	}
	// The row stays until its destroy (R20): stopping, canceled, no attempt, still the learner's.
	if got := strings.TrimSpace(asOwner(t, "SELECT state||'/'||end_reason||'/'||(attempt_id IS NULL)||'/'||(learner_id IS NOT NULL) FROM machines")); got != "stopping/canceled/true/true" {
		t.Fatalf("machine: %s", got)
	}
}

func TestExamEventsGoToTheOwnersStream(t *testing.T) {
	us := examUsers(t, "ada", "bob")
	passTickets(t)
	ada := us["ada"]
	adaS, bobS := openMachineStream(t, "ada"), openMachineStream(t, "bob")
	events := func(s *sseStream, within time.Duration) []string {
		var out []string
		end := time.After(within)
		for {
			select {
			case ev, ok := <-s.events:
				if !ok {
					return out
				}
				if ev.name == "exam" {
					out = append(out, ev.data)
				}
			case <-end:
				return out
			}
		}
	}
	_, out := ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{})
	id := attemptOf(t, out).ID
	if got := events(adaS, 1500*time.Millisecond); len(got) != 1 || got[0] != `{"id":"`+id+`","state":"preflight"}` {
		t.Fatalf("create: %v", got)
	}
	// A repeat start writes nothing and sends nothing.
	ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{})
	if got := events(adaS, 500*time.Millisecond); len(got) != 0 {
		t.Fatalf("repeat: %v", got)
	}
	ada.exam(http.MethodPut, "/v1/exams/current/preflight", map[string]any{"cli_version": "1.0.0", "ssh": "ok", "local_lab": false})
	if got := events(adaS, 1500*time.Millisecond); len(got) != 1 || got[0] != `{"id":"`+id+`","state":"preflight"}` {
		t.Fatalf("report: %v", got)
	}
	ada.exam(http.MethodDelete, "/v1/exams/current", nil)
	if got := events(adaS, 1500*time.Millisecond); len(got) != 1 || got[0] != `{"id":"`+id+`","state":"canceled"}` {
		t.Fatalf("cancel: %v", got)
	}
	if got := events(bobS, 500*time.Millisecond); len(got) != 0 {
		t.Fatalf("bob got ada's events: %v", got)
	}
}

func TestExamRoutesWithACookieSession(t *testing.T) {
	examUsers(t, "ada")
	passTickets(t)
	b := newBrowser(t)
	if resp := b.signIn("ada", "", "age=on&terms=on", false); resp.Header.Get("Location") != "/app" {
		t.Fatal("sign-in")
	}
	if code, body := b.getJSON("/v1/exams/support-l1"); code != 200 || !strings.Contains(body, `"can_start":true`) {
		t.Fatalf("rules: %d %s", code, body)
	}
	post := func(csrf bool) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, apiURL(t)+"/v1/exams/support-l1/attempts", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		if csrf {
			req.Header.Set("X-Dojo-Csrf", "1")
		}
		resp, err := b.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}
	if code, _ := post(false); code != 403 {
		t.Fatalf("without CSRF: %d", code)
	}
	if n := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM exam_attempts")); n != "0" {
		t.Fatalf("a CSRF refusal wrote %s rows", n)
	}
	if code, body := post(true); code != 201 {
		t.Fatalf("with CSRF: %d %s", code, body)
	}
	if code, body := b.getJSON("/v1/exams/current"); code != 200 || !strings.Contains(body, `"state":"preflight"`) {
		t.Fatalf("current: %d %s", code, body)
	}
}

// R66: a learner deleted mid-exam leaves a tombstone, and a new learner of the same GitHub id waits it out.
func TestExamTombstoneBlocksRecreatedLearner(t *testing.T) {
	us := examUsers(t, "ada")
	ada := us["ada"]
	t.Cleanup(func() { asOwner(t, "DELETE FROM exam_tombstones") })
	asOwner(t, "DELETE FROM exam_tombstones")
	passTickets(t)
	if code, out := ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{}); code != 201 {
		t.Fatalf("start: %d %s", code, out)
	}
	asOwner(t, "UPDATE exam_attempts SET state = 'running', started_at = now(), deadline = now() + interval '3 hours', variant_id = 'support-l1/day-01', def_snapshot = '{}'::jsonb")
	if got := asOwner(t, "SELECT delete_learner("+adaID+")"); got != "t" {
		t.Fatalf("delete_learner: %q", got)
	}
	signUp(t, "ada")
	again := labUser{ada.c, cliToken(t, ada.c, "ada")}
	passTickets(t)
	code, out := again.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{})
	if code != 403 || reasonCodes(t, out) != "retry_wait" {
		t.Fatalf("recreated learner: %d %s", code, out)
	}
	want := asOwner(t, "SELECT to_char(retry_after AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI') FROM exam_tombstones WHERE github_id = 1001")
	if !strings.Contains(out, `"retry_after":"`+want) {
		t.Fatalf("the refusal should carry the tombstone date %s: %s", want, out)
	}
	asOwner(t, "UPDATE exam_tombstones SET retry_after = now() - interval '1 second' WHERE github_id = 1001")
	if code, out = again.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{}); code != 201 {
		t.Fatalf("elapsed tombstone: %d %s", code, out)
	}
}

func TestExamRulesSkipTicketsForAnOpenTestOutAttempt(t *testing.T) {
	us := examUsers(t, "ada", "bob")
	ada, bob := us["ada"], us["bob"]
	rulesOf := func(u labUser) (bool, string) {
		code, out := u.exam(http.MethodGet, "/v1/exams/support-l1", nil)
		var r struct {
			CanStart bool `json:"can_start"`
		}
		if code != 200 || json.Unmarshal([]byte(out), &r) != nil {
			t.Fatalf("rules: %d %s", code, out)
		}
		return r.CanStart, reasonCodes(t, out)
	}
	if can, codes := rulesOf(ada); can || codes != "tickets_left" {
		t.Fatalf("before test out: can_start=%v reasons=%q", can, codes)
	}
	if code, out := ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{"test_out": true}); code != 201 {
		t.Fatalf("test out attempt: %d %s", code, out)
	}
	if can, codes := rulesOf(ada); !can || codes != "" {
		t.Fatalf("with a test out attempt: can_start=%v reasons=%q", can, codes)
	}
	if can, codes := rulesOf(bob); can || codes != "tickets_left" {
		t.Fatalf("learner without an attempt: can_start=%v reasons=%q", can, codes)
	}
	if code, out := ada.exam(http.MethodDelete, "/v1/exams/current", nil); code != 204 {
		t.Fatalf("cancel: %d %s", code, out)
	}
	if can, codes := rulesOf(ada); can || codes != "tickets_left" {
		t.Fatalf("after cancel: can_start=%v reasons=%q", can, codes)
	}
}
