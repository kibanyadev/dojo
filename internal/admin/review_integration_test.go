//go:build integration

package admin_test

import (
	"net/http"
	"strings"
	"testing"
)

const reviewVariant = "zz-it-role/rv1"

const reviewSnapshot = `{"items":[{"code":"fix","kind":"machine","part":"box","title":"Fix the box"},` +
	`{"code":"reply","kind":"rubric","part":"ticket","title":"Reply to the ticket"}],` +
	`"variant":{"parts":{"ticket":{"from":"Sam","body":"The printer on floor 2 is down"}}}}`

// seedReview gives learner a an older grade_pending attempt with results, an answer and defend rows,
// learner b a newer one, and learner a a voided one and a published Not yet with an open appeal.
func seedReview(t *testing.T, a, b string) (older, newer, voided, appealed string) {
	t.Helper()
	clean := func() {
		psqlAsOwner(t, "DELETE FROM exam_attempts WHERE learner_id IN ('"+a+"', '"+b+"')")
		psqlAsOwner(t, "DELETE FROM exam_variants WHERE id = '"+reviewVariant+"'")
	}
	clean()
	t.Cleanup(clean)
	psqlAsOwner(t, "INSERT INTO exam_variants (id, org_id, role_id, catalog_version, parts, rubrics, defend, bundle_key, bundle_sha256, bundle_bytes) "+
		"SELECT '"+reviewVariant+"', o.id, r.id, '0123456789ab', '{}', '{}', '[1,2,3]', 'exams/"+reviewVariant+"/'||repeat('a', 64)||'.tar.gz', repeat('a', 64), 10 "+
		"FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = 'zz-it-role'")
	row := func(learner, state, extra, vals string) string {
		return strings.Fields(psqlAsOwner(t, "INSERT INTO exam_attempts (org_id, learner_id, role_id, variant_id, def_snapshot, state, started_at, deadline, submitted_at, access"+extra+") "+
			"SELECT l.org_id, l.id, r.id, '"+reviewVariant+"', '"+reviewSnapshot+"', '"+state+"', now() - interval '5 hours', now() + interval '1 hour', "+
			map[string]string{"older": "NULL", "newer": "now() - interval '1 hour'"}[vals]+", 'open'"+
			" FROM learners l, roles r WHERE l.id = '"+learner+"' AND r.slug = 'zz-it-role' RETURNING id"))[0]
	}
	older = row(a, "running", "", "older")
	newer = row(b, "grade_pending", "", "newer")
	voided = strings.Fields(psqlAsOwner(t, "INSERT INTO exam_attempts (org_id, learner_id, role_id, state, voided_at, access) "+
		"SELECT l.org_id, l.id, r.id, 'voided', now(), 'open' FROM learners l, roles r WHERE l.id = '"+a+"' AND r.slug = 'zz-it-role' RETURNING id"))[0]
	appealed = strings.Fields(psqlAsOwner(t, "INSERT INTO exam_attempts (org_id, learner_id, role_id, variant_id, def_snapshot, state, started_at, deadline, submitted_at, result, items_passed, grade_status, published_at, retry_after, access) "+
		"SELECT l.org_id, l.id, r.id, '"+reviewVariant+"', '"+reviewSnapshot+"', 'published', now() - interval '2 days', now() - interval '2 days', now() - interval '2 days', 'not_yet', 0, 'published', now() - interval '1 day', now() + interval '6 days', 'open' "+
		"FROM learners l, roles r WHERE l.id = '"+a+"' AND r.slug = 'zz-it-role' RETURNING id"))[0]
	psqlAsOwner(t, "INSERT INTO exam_appeals (attempt_id, reason) VALUES ('"+appealed+"', 'The reviewer missed my second paragraph')")
	psqlAsOwner(t, "INSERT INTO exam_item_results (org_id, attempt_id, item_code, passed, rubric_result, learner_summary, internal_output) "+
		"SELECT org_id, id, 'fix', true, '{}', 'Both fixes hold', E'{\"id\":\"c1\",\"label\":\"Service is up\",\"passed\":true,\"reason\":\"\"}\\n{\"id\":\"c2\",\"label\":\"Port closed\",\"passed\":false,\"reason\":\"still_open\"}' FROM exam_attempts WHERE id = '"+older+"'")
	psqlAsOwner(t, "INSERT INTO exam_item_results (org_id, attempt_id, item_code, passed, rubric_result, learner_summary) "+
		"SELECT org_id, id, 'reply', true, '{\"criteria\":[{\"id\":\"k1\",\"text\":\"Names the cause\",\"required\":true,\"met\":true,\"evidence\":\"the fuser is worn\"}]}', 'Clear reply' FROM exam_attempts WHERE id = '"+older+"'")
	psqlAsOwner(t, "INSERT INTO exam_artifacts (org_id, attempt_id, item_code, body) SELECT org_id, id, 'reply', 'Hello <b>team</b>, the fuser is worn' FROM exam_attempts WHERE id = '"+older+"'")
	psqlAsOwner(t, "UPDATE exam_attempts SET state = 'grade_pending', submitted_at = now() - interval '3 hours' WHERE id = '"+older+"'")
	psqlAsOwner(t, "INSERT INTO exam_defense (org_id, attempt_id, position, question, answer) SELECT org_id, id, 1, 'Why that fix?', 'Because it is safe' FROM exam_attempts WHERE id = '"+older+"'")
	return older, newer, voided, appealed
}

func TestReviewQueueListsOnlyWaitingPassesOldestFirst(t *testing.T) {
	a, b := seedLearners(t)
	older, newer, voided, appealed := seedReview(t, a, b)
	br := signedInBrowser(t)
	resp, body := br.admin(http.MethodGet, "/review")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	io, in := strings.Index(body, "/review/attempts/"+older), strings.Index(body, "/review/attempts/"+newer)
	if io < 0 || in < 0 || io > in {
		t.Errorf("order: older at %d, newer at %d", io, in)
	}
	appeals := strings.Index(body, `id="appeals"`)
	if strings.Contains(body, voided) || strings.Index(body, appealed) < appeals || appeals < 0 {
		t.Error("a voided attempt is listed, or the appeal is not under Appeals")
	}
	if !strings.Contains(body, "The reviewer missed my second paragraph") || strings.Contains(body, "zz-it-one") {
		t.Error("appeal reason missing, or a username shown in the queue")
	}
}

func TestReviewAttemptPageReadsStoredResultsAndWritesOneAuditRow(t *testing.T) {
	a, b := seedLearners(t)
	older, _, _, _ := seedReview(t, a, b)
	br := signedInBrowser(t)
	audits := func() string {
		return psqlAsOwner(t, "SELECT count(*) FROM admin_audit WHERE action = 'exam.review.view' AND target_type = 'exam_attempt' AND target_id = '"+older+"'")
	}
	if n := audits(); n != "0" {
		t.Fatalf("audit rows before the view: %s", n)
	}
	resp, body := br.admin(http.MethodGet, "/review/attempts/"+older)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	for _, want := range []string{"zz-it-one", "ZZ IT Role", "Fix the box", "Service is up", "Port closed", "still_open", "Both fixes hold",
		"The printer on floor 2 is down", "Hello &lt;b&gt;team&lt;/b&gt;", "Names the cause", "the fuser is worn", "Why that fix?", "Because it is safe"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if n := audits(); n != "1" {
		t.Errorf("audit rows after one view: %s, want 1", n)
	}
	resp, _ = br.admin(http.MethodGet, "/review/attempts/0192b7c8-0000-7000-8000-0000000000ff")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown attempt: %d", resp.StatusCode)
	}
}
