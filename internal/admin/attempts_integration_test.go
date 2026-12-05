//go:build integration

package admin_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

const attemptVariant = "zz-it-role/v1"

// seedAttempts gives learner id a running attempt with a running exam machine and a lost one. It
// returns their ids.
func seedAttempts(t *testing.T, learner string) (running, lost string) {
	t.Helper()
	clean := func() {
		psqlAsOwner(t, "DELETE FROM machines WHERE learner_id = '"+learner+"'")
		psqlAsOwner(t, "DELETE FROM inbox_items WHERE learner_id = '"+learner+"' AND kind = 'exam'")
		psqlAsOwner(t, "DELETE FROM exam_attempts WHERE learner_id = '"+learner+"'")
		psqlAsOwner(t, "DELETE FROM exam_variants WHERE id = '"+attemptVariant+"'")
	}
	clean()
	t.Cleanup(clean)
	psqlAsOwner(t, "INSERT INTO exam_variants (id, org_id, role_id, catalog_version, parts, rubrics, defend, bundle_key, bundle_sha256, bundle_bytes) "+
		"SELECT '"+attemptVariant+"', o.id, r.id, '0123456789ab', '{}', '{}', '[1,2,3]', 'exams/"+attemptVariant+"/'||repeat('a', 64)||'.tar.gz', repeat('a', 64), 10 "+
		"FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = 'zz-it-role'")
	row := func(state, extra string) string {
		return strings.Fields(psqlAsOwner(t, "INSERT INTO exam_attempts (org_id, learner_id, role_id, variant_id, def_snapshot, state, started_at, deadline, access"+extra+") "+
			"SELECT l.org_id, l.id, r.id, '"+attemptVariant+"', '{}', '"+state+"', now() - interval '1 hour', now() + interval '3 hours', '"+
			map[bool]string{true: "closed", false: "open"}[state == "lost"]+"'"+map[bool]string{true: ", now()", false: ""}[extra != ""]+
			" FROM learners l, roles r WHERE l.id = '"+learner+"' AND r.slug = 'zz-it-role' RETURNING id"))[0]
	}
	lost = row("lost", ", lost_at")
	running = row("running", "")
	psqlAsOwner(t, "INSERT INTO machines (org_id, learner_id, kind, state, attempt_id, expires_at) "+
		"SELECT org_id, learner_id, 'exam', 'running', '"+running+"', now() + interval '4 hours' FROM exam_attempts WHERE id = '"+running+"'")
	return running, lost
}

func TestVoidAttemptEndToEnd(t *testing.T) {
	id1, _ := seedLearners(t)
	running, lost := seedAttempts(t, id1)
	b := signedInBrowser(t)
	path := func(a string) string { return "/learners/" + id1 + "/attempts/" + a + "/void" }

	_, body := b.admin(http.MethodGet, "/learners/"+id1)
	for _, want := range []string{"Exam attempts", "Machine lost, not counted", path(running)} {
		if !strings.Contains(body, want) {
			t.Errorf("learner page lacks %q", want)
		}
	}
	if strings.Contains(body, path(lost)) {
		t.Error("Void is offered on a lost attempt")
	}
	if resp, _ := b.admin(http.MethodGet, path(lost)); resp.StatusCode != http.StatusConflict {
		t.Errorf("void page of a lost attempt: %d", resp.StatusCode)
	}

	form := func(state, reason string) url.Values {
		return url.Values{"csrf_token": {b.csrf()}, "expected_state": {state}, "reason": {reason}}
	}
	for name, f := range map[string]url.Values{"stale state": form("paused", "x"), "no reason": form("running", " "), "too long": form("running", strings.Repeat("r", 501))} {
		if resp := b.postForm(path(running), f, nil); resp.StatusCode < 400 {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
	}
	if got := psqlAsOwner(t, "SELECT count(*) FROM admin_audit WHERE action = 'exam.void'"); got != "0" {
		t.Fatalf("a refusal wrote %s audit rows", got)
	}

	resp := b.postForm(path(running), form("running", "answers were reset"), nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/learners/"+id1 {
		t.Fatalf("void: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if got := psqlAsOwner(t, "SELECT state || '|' || (voided_at IS NOT NULL)::text FROM exam_attempts WHERE id = '"+running+"'"); got != "voided|true" {
		t.Fatalf("attempt = %q", got)
	}
	if got := psqlAsOwner(t, "SELECT (state IN ('stopping', 'destroyed'))::text || '|' || end_reason FROM machines WHERE attempt_id = '"+running+"'"); got != "true|voided" {
		t.Fatalf("machine = %q", got)
	}
	if got := psqlAsOwner(t, "SELECT count(*) FROM inbox_items WHERE learner_id = '"+id1+"' AND kind = 'exam' AND ref = '"+running+":void'"); got != "1" {
		t.Fatalf("inbox items = %s", got)
	}
	if got := psqlAsOwner(t, "SELECT operator_login || '|' || target_type || '|' || target_id || '|' || reason || '|' || (before->>'state') || '|' || (after->>'state') FROM admin_audit WHERE action = 'exam.void'"); got != "ada|exam_attempt|"+running+"|answers were reset|running|voided" {
		t.Fatalf("audit row = %q", got)
	}
	if resp := b.postForm(path(running), form("running", "again"), nil); resp.StatusCode != http.StatusConflict {
		t.Errorf("second void: %d", resp.StatusCode)
	}
	if got := psqlAsOwner(t, "SELECT count(*) FROM admin_audit WHERE action = 'exam.void'"); got != "1" {
		t.Fatalf("audit rows = %s", got)
	}
}
