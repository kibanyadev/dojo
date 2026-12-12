//go:build integration

package admin_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/admin"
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

// The state moves (a pause) after the handler read it and before void_attempt takes its lock: the void must
// refuse and write nothing, not void the newer state.
func TestVoidRefusesAStateThatMovedAfterTheRead(t *testing.T) {
	id1, _ := seedLearners(t)
	running, _ := seedAttempts(t, id1)
	seedOperator(t, "1001", "ada", false)
	opID := psqlAsOwner(t, "SELECT id FROM operators WHERE github_login = 'ada'")
	store := admin.PGLearners{Pool: adminPool(t)}

	held := make(chan struct{})
	go func() {
		defer close(held)
		sql := "BEGIN; SELECT 1 FROM exam_attempts WHERE id = '" + running + "' FOR UPDATE; SELECT pg_sleep(3); " +
			"UPDATE exam_attempts SET state = 'paused', paused_at = now() WHERE id = '" + running + "'; COMMIT"
		psqlAsOwner(t, sql)
	}()
	time.Sleep(time.Second)
	err := store.VoidAttempt(context.Background(), admin.Operator{ID: opID, Login: "ada"}, id1, running, "running", "stale form")
	<-held
	if !errors.Is(err, admin.ErrAttemptChanged) {
		t.Fatalf("void of a moved attempt: %v", err)
	}
	if got := psqlAsOwner(t, "SELECT state FROM exam_attempts WHERE id = '"+running+"'"); got != "paused" {
		t.Fatalf("attempt state = %q, want paused", got)
	}
	if got := psqlAsOwner(t, "SELECT count(*) FROM admin_audit WHERE action = 'exam.void'"); got != "0" {
		t.Fatalf("a refused void wrote %s audit rows", got)
	}
}

func TestVoidRefusesCrossSiteRequestsAndWritesNothing(t *testing.T) {
	id1, _ := seedLearners(t)
	running, _ := seedAttempts(t, id1)
	b := signedInBrowser(t)
	path := "/learners/" + id1 + "/attempts/" + running + "/void"
	form := url.Values{"csrf_token": {b.csrf()}, "expected_state": {"running"}, "reason": {"x"}}
	for name, hdr := range map[string]map[string]string{
		"cross-site":   {"Sec-Fetch-Site": "cross-site"},
		"other origin": {"Origin": "http://127.0.0.1:9999"},
		"null origin":  {"Origin": "null"},
	} {
		if resp := b.postForm(path, form, hdr); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
	}
	if got := psqlAsOwner(t, "SELECT (SELECT state FROM exam_attempts WHERE id = '"+running+"') || '|' || (SELECT count(*) FROM admin_audit WHERE action = 'exam.void')"); got != "running|0" {
		t.Fatalf("state|audit after refused posts = %q", got)
	}
}

func TestLearnerPageReachesOlderAttemptsAndShowsTheirAudit(t *testing.T) {
	id1, id2 := seedLearners(t)
	running, _ := seedAttempts(t, id1)
	psqlAsOwner(t, "INSERT INTO exam_attempts (org_id, learner_id, role_id, variant_id, def_snapshot, state, started_at, deadline, access, lost_at) "+
		"SELECT l.org_id, l.id, r.id, '"+attemptVariant+"', '{}', 'lost', now() - interval '1 day', now() - interval '20 hours', 'closed', now() "+
		"FROM learners l, roles r, generate_series(1, 25) WHERE l.id = '"+id1+"' AND r.slug = 'zz-it-role'")
	b := signedInBrowser(t)
	page := "/learners/" + id1

	_, body := b.admin(http.MethodGet, page)
	if n := strings.Count(body, "Machine lost, not counted"); n != 20 || !strings.Contains(body, "Show all attempts") || !strings.Contains(body, page+"?attempts=all") {
		t.Fatalf("newest page: %d lost rows, link %v", n, strings.Contains(body, "Show all attempts"))
	}
	_, body = b.admin(http.MethodGet, page+"?attempts=all")
	if n := strings.Count(body, "Machine lost, not counted"); n != 26 || strings.Contains(body, "Show all attempts") {
		t.Fatalf("all attempts: %d lost rows, link %v", n, strings.Contains(body, "Show all attempts"))
	}

	resp := b.postForm(page+"/attempts/"+running+"/void", url.Values{"csrf_token": {b.csrf()}, "expected_state": {"running"}, "reason": {"answers were reset"}}, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("void: %d", resp.StatusCode)
	}
	_, body = b.admin(http.MethodGet, page)
	for _, want := range []string{"Voided an exam attempt", "answers were reset"} {
		if !strings.Contains(body, want) {
			t.Errorf("operator history lacks %q", want)
		}
	}
	_, body = b.admin(http.MethodGet, "/learners/"+id2)
	if strings.Contains(body, "answers were reset") {
		t.Error("another learner's page shows this learner's void")
	}
}

func TestLearnerPageShowsEvidenceKept(t *testing.T) {
	id1, _ := seedLearners(t)
	running, lost := seedAttempts(t, id1)
	psqlAsOwner(t, "DELETE FROM teardown_jobs WHERE resource_id LIKE 'zz-it-%'")
	t.Cleanup(func() { psqlAsOwner(t, "DELETE FROM teardown_jobs WHERE resource_id LIKE 'zz-it-%'") })
	psqlAsOwner(t, "INSERT INTO teardown_jobs (kind, resource_id, attempt_id) VALUES ('disk', 'zz-it-run', '"+running+"'), ('disk', 'zz-it-lost', '"+lost+"')")
	b := signedInBrowser(t)
	_, body := b.admin(http.MethodGet, "/learners/"+id1)
	for _, want := range []string{"Evidence kept until the result and its appeal window end.", "Evidence is being deleted."} {
		if !strings.Contains(body, want) {
			t.Errorf("learner page lacks %q", want)
		}
	}
	psqlAsOwner(t, "UPDATE teardown_jobs SET done_at = now() WHERE resource_id LIKE 'zz-it-%'")
	if _, body = b.admin(http.MethodGet, "/learners/"+id1); strings.Contains(body, "Evidence") {
		t.Error("a done row still shows evidence")
	}
}

func TestFlagsPageCountsKeptEvidence(t *testing.T) {
	id1, _ := seedLearners(t)
	running, _ := seedAttempts(t, id1)
	psqlAsOwner(t, "DELETE FROM teardown_jobs WHERE resource_id LIKE 'zz-it-%'")
	t.Cleanup(func() { psqlAsOwner(t, "DELETE FROM teardown_jobs WHERE resource_id LIKE 'zz-it-%'") })
	count := func(sql string) string { return psqlAsOwner(t, sql) }
	read := func() (stuck, waiting string) {
		_, body := signedInBrowser(t).admin(http.MethodGet, "/flags")
		for _, p := range strings.Split(body, "<p>") {
			switch {
			case strings.Contains(p, "failed deletions"):
				stuck = strings.Fields(p)[0]
			case strings.Contains(p, "that are not due"):
				waiting = strings.Fields(p)[0]
			}
		}
		return
	}
	s0, w0 := read()
	psqlAsOwner(t, "INSERT INTO teardown_jobs (kind, resource_id, attempt_id, tries, detached_at) VALUES "+
		"('disk', 'zz-it-stuck', NULL, 5, now()), ('disk', 'zz-it-few', NULL, 4, now()), "+
		"('disk', 'zz-it-wait', '"+running+"', 0, now() - interval '22 days'), "+
		"('disk', 'zz-it-young', '"+running+"', 0, now() - interval '20 days'), "+
		"('disk', 'zz-it-orphan', NULL, 0, now() - interval '30 days')")
	psqlAsOwner(t, "INSERT INTO teardown_jobs (kind, resource_id, tries, done_at, detached_at) VALUES ('disk', 'zz-it-done', 9, now(), now() - interval '40 days')")
	s1, w1 := read()
	delta := func(a, b string) string { return count("SELECT " + b + " - " + a) }
	if delta(s0, s1) != "1" || delta(w0, w1) != "1" {
		t.Fatalf("stuck %s -> %s, waiting %s -> %s; want +1 each", s0, s1, w0, w1)
	}
}
