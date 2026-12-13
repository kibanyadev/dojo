//go:build integration

package admin_test

import (
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/kibanyadev/dojo/internal/admin"
)

const actionsVariant = "zz-it-role/av1"

const actionsSnapshot = `{"items":[{"code":"fix","kind":"machine","part":"box","title":"Fix the box"},` +
	`{"code":"reply","kind":"rubric","part":"ticket","title":"Reply to the ticket"}],"pass_items":1,` +
	`"variant":{"parts":{"ticket":{"body":"The printer is down"}}}}`

var expectedInput = regexp.MustCompile(`name="expected" value="([^"]*)"`)

// actionsAttempt inserts an attempt of learner with both items scored (fix, reply) and returns its id.
// final is the state it ends in, after the results exist.
func actionsAttempt(t *testing.T, learner, final string, fix, reply bool) string {
	t.Helper()
	id := strings.Fields(psqlAsOwner(t, "INSERT INTO exam_attempts (org_id, learner_id, role_id, variant_id, def_snapshot, state, started_at, deadline, submitted_at, access) "+
		"SELECT l.org_id, l.id, r.id, '"+actionsVariant+"', '"+actionsSnapshot+"', 'running', now() - interval '5 hours', now() + interval '1 hour', NULL, 'open' "+
		"FROM learners l, roles r WHERE l.id = '"+learner+"' AND r.slug = 'zz-it-role' RETURNING id"))[0]
	for code, v := range map[string]bool{"fix": fix, "reply": reply} {
		psqlAsOwner(t, "INSERT INTO exam_item_results (org_id, attempt_id, item_code, passed, rubric_result, learner_summary) "+
			"SELECT org_id, id, '"+code+"', "+map[bool]string{true: "true", false: "false"}[v]+", '{}', 'summary' FROM exam_attempts WHERE id = '"+id+"'")
	}
	switch final {
	case "grade_pending":
		psqlAsOwner(t, "UPDATE exam_attempts SET state = 'grade_pending', submitted_at = now() - interval '3 hours', defend_closed_at = now() WHERE id = '"+id+"'")
	case "published":
		psqlAsOwner(t, "UPDATE exam_attempts SET state = 'published', submitted_at = now() - interval '3 hours', result = 'not_yet', items_passed = 0, grade_status = 'published', "+
			"published_at = now() - interval '1 day', retry_after = now() + interval '6 days' WHERE id = '"+id+"'")
	}
	return id
}

func actionsCleanup(t *testing.T, a, b string) {
	t.Helper()
	clean := func() {
		psqlAsOwner(t, "DELETE FROM role_passes WHERE learner_id IN ('"+a+"', '"+b+"'); DELETE FROM exam_attempts WHERE learner_id IN ('"+a+"', '"+b+"'); "+
			"DELETE FROM exam_variants WHERE id = '"+actionsVariant+"'")
	}
	clean()
	psqlAsOwner(t, "INSERT INTO exam_variants (id, org_id, role_id, catalog_version, parts, rubrics, defend, bundle_key, bundle_sha256, bundle_bytes) "+
		"SELECT '"+actionsVariant+"', o.id, r.id, '0123456789ab', '{}', '{}', '[1,2,3]', 'exams/"+actionsVariant+"/'||repeat('a', 64)||'.tar.gz', repeat('a', 64), 10 "+
		"FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = 'zz-it-role'")
	t.Cleanup(clean)
}

func (b *operatorBrowser) expected(attempt string) string {
	b.t.Helper()
	_, body := b.admin(http.MethodGet, "/review/attempts/"+attempt)
	m := expectedInput.FindStringSubmatch(body)
	if m == nil {
		b.t.Fatalf("no expected field: %s", body)
	}
	return html.UnescapeString(m[1])
}

func (b *operatorBrowser) post(path string, form url.Values) (int, string, string) {
	b.t.Helper()
	req, err := http.NewRequest(http.MethodPost, adminURL(b.t)+path, strings.NewReader(form.Encode()))
	if err != nil {
		b.t.Fatal(err)
	}
	req.Host = admin.Host
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Location"), string(body)
}

func a1Count(t *testing.T, sql string) string { t.Helper(); return psqlAsOwner(t, sql) }

func a1Audit(t *testing.T, action, target string) string {
	return a1Count(t, "SELECT count(*) FROM admin_audit WHERE action = '"+action+"' AND target_id = '"+target+"'")
}

func TestA1OverrideWritesTheOverrideAndOneAuditRow(t *testing.T) {
	a, b := seedLearners(t)
	br := signedInBrowser(t)
	actionsCleanup(t, a, b)
	id := actionsAttempt(t, b, "grade_pending", true, false)
	tok := br.csrf()
	exp := br.expected(id)
	path := "/review/attempts/" + id + "/items/reply"

	if code, _, _ := br.post(path, url.Values{"passed": {"true"}, "note": {"x"}, "expected": {exp}}); code != http.StatusForbidden {
		t.Errorf("no token: %d", code)
	}
	if code, _, _ := br.post(path, url.Values{"csrf_token": {tok}, "passed": {"true"}, "note": {"  "}, "expected": {exp}}); code != http.StatusBadRequest {
		t.Errorf("missing note: %d", code)
	}
	if n := a1Count(t, "SELECT count(*) FROM exam_item_results WHERE attempt_id = '"+id+"' AND override_passed IS NOT NULL"); n != "0" || a1Audit(t, "exam.override", id) != "0" {
		t.Fatalf("a refused request wrote: %s overrides", n)
	}
	code, loc, _ := br.post(path, url.Values{"csrf_token": {tok}, "passed": {"true"}, "note": {"reads fine to me"}, "expected": {exp}})
	if code != http.StatusSeeOther || loc != "/review/attempts/"+id {
		t.Fatalf("override: %d %q", code, loc)
	}
	if got := a1Count(t, "SELECT override_passed::text || '|' || override_note FROM exam_item_results WHERE attempt_id = '"+id+"' AND item_code = 'reply'"); got != "true|reads fine to me" {
		t.Errorf("row = %q", got)
	}
	if n := a1Audit(t, "exam.override", id); n != "1" {
		t.Errorf("override audit rows: %s", n)
	}
	if reason := a1Count(t, "SELECT reason FROM admin_audit WHERE action = 'exam.override' AND target_id = '"+id+"'"); reason != "reads fine to me" {
		t.Errorf("reason = %q", reason)
	}
	// The old form is stale now: the override changed an item.
	code, _, body := br.post(path, url.Values{"csrf_token": {tok}, "passed": {"false"}, "note": {"again"}, "expected": {exp}})
	if code != http.StatusConflict || !strings.Contains(body, "changed since you opened it") {
		t.Errorf("stale override: %d", code)
	}
	if n := a1Audit(t, "exam.override", id); n != "1" {
		t.Errorf("stale override wrote an audit row: %s", n)
	}
}

func TestA1PublishWithFreshExpectedAndStale(t *testing.T) {
	a, b := seedLearners(t)
	br := signedInBrowser(t)
	actionsCleanup(t, a, b)
	stale := actionsAttempt(t, b, "grade_pending", true, false)
	tok := br.csrf()
	old := br.expected(stale)
	psqlAsOwner(t, "UPDATE exam_item_results SET override_passed = false, overridden_by = (SELECT id FROM operators WHERE github_id = 1001), override_note = 'other operator' WHERE attempt_id = '"+stale+"' AND item_code = 'fix'")
	code, _, body := br.post("/review/attempts/"+stale+"/publish", url.Values{"csrf_token": {tok}, "expected": {old}})
	if code != http.StatusConflict || !strings.Contains(body, "This attempt changed since you opened it. Nothing was written.") {
		t.Fatalf("stale publish: %d", code)
	}
	if st := a1Count(t, "SELECT state FROM exam_attempts WHERE id = '"+stale+"'"); st != "grade_pending" || a1Audit(t, "exam.publish", stale) != "0" {
		t.Errorf("stale publish wrote: state %s", st)
	}
	code, loc, _ := br.post("/review/attempts/"+stale+"/publish", url.Values{"csrf_token": {tok}, "expected": {br.expected(stale)}})
	if code != http.StatusSeeOther || loc != "/review/attempts/"+stale {
		t.Fatalf("fresh publish: %d %q", code, loc)
	}
	if got := a1Count(t, "SELECT state || '|' || result FROM exam_attempts WHERE id = '"+stale+"'"); got != "published|not_yet" {
		t.Errorf("attempt = %q", got)
	}
	if n := a1Audit(t, "exam.publish", stale); n != "1" {
		t.Errorf("publish audit rows: %s", n)
	}
	_, page := br.admin(http.MethodGet, "/review/attempts/"+stale)
	if !strings.Contains(page, "You published this result") {
		t.Error("the page does not say who published")
	}
}

// appealSeed gives learner a an appealed Not yet and two later attempts, one published and one running.
func appealSeed(t *testing.T, a, b string) (appealed, appealID string, later []string) {
	t.Helper()
	actionsCleanup(t, a, b)
	appealed = actionsAttempt(t, a, "published", false, false)
	psqlAsOwner(t, "INSERT INTO exam_appeals (attempt_id, reason) VALUES ('"+appealed+"', 'The reviewer missed my second paragraph')")
	appealID = a1Count(t, "SELECT id FROM exam_appeals WHERE attempt_id = '"+appealed+"'")
	later = []string{actionsAttempt(t, a, "published", false, false), actionsAttempt(t, a, "grade_pending", true, true)}
	return
}

func TestA1ResolveOverturnedWritesOneVoidRowPerVoidedAttempt(t *testing.T) {
	a, b := seedLearners(t)
	br := signedInBrowser(t)
	appealed, appealID, later := appealSeed(t, a, b)
	tok := br.csrf()

	code, _, body := br.post("/review/appeals/"+appealID, url.Values{"csrf_token": {tok}, "decision": {"overturned"}, "note": {"You passed"}, "expected": {br.expected(appealed)}})
	if code != http.StatusConflict {
		t.Fatalf("overturn without a supporting override: %d %s", code, body)
	}
	if n := a1Count(t, "SELECT count(*) FROM admin_audit WHERE action IN ('appeal.resolve', 'exam.void')"); n != "0" {
		t.Fatalf("a refused resolve wrote %s audit rows", n)
	}
	if code, _, _ := br.post("/review/attempts/"+appealed+"/items/reply", url.Values{"csrf_token": {tok}, "passed": {"true"}, "note": {"it was right"}, "expected": {br.expected(appealed)}}); code != http.StatusSeeOther {
		t.Fatalf("override during appeal: %d", code)
	}
	code, loc, _ := br.post("/review/appeals/"+appealID, url.Values{"csrf_token": {tok}, "decision": {"overturned"}, "note": {"You passed"}, "expected": {br.expected(appealed)}})
	if code != http.StatusSeeOther || loc != "/review" {
		t.Fatalf("resolve: %d %q", code, loc)
	}
	if got := a1Count(t, "SELECT state FROM exam_appeals WHERE id = '"+appealID+"'"); got != "overturned" {
		t.Errorf("appeal state %q", got)
	}
	if n := a1Audit(t, "appeal.resolve", appealID); n != "1" {
		t.Errorf("resolve rows: %s", n)
	}
	for _, id := range later {
		if st := a1Count(t, "SELECT state FROM exam_attempts WHERE id = '"+id+"'"); st != "voided" {
			t.Errorf("later attempt %s is %s", id, st)
		}
		if n := a1Audit(t, "exam.void", id); n != "1" {
			t.Errorf("void rows for %s: %s", id, n)
		}
	}
	if n := a1Count(t, "SELECT count(*) FROM admin_audit WHERE action = 'exam.void' AND reason = 'Overturn of an earlier attempt'"); n != "2" {
		t.Errorf("void rows: %s, want 2", n)
	}
}

func TestA1ResolveUpheldWritesOnlyTheResolveRow(t *testing.T) {
	a, b := seedLearners(t)
	br := signedInBrowser(t)
	appealed, appealID, _ := appealSeed(t, a, b)
	tok := br.csrf()
	if code, _, _ := br.post("/review/appeals/"+appealID, url.Values{"csrf_token": {tok}, "decision": {"upheld"}, "note": {" "}, "expected": {br.expected(appealed)}}); code != http.StatusBadRequest {
		t.Fatalf("missing note: %d", code)
	}
	code, _, _ := br.post("/review/appeals/"+appealID, url.Values{"csrf_token": {tok}, "decision": {"upheld"}, "note": {"The result stands"}, "expected": {br.expected(appealed)}})
	if code != http.StatusSeeOther {
		t.Fatalf("upheld: %d", code)
	}
	if got := a1Count(t, "SELECT state || '|' || resolution_note FROM exam_appeals WHERE id = '"+appealID+"'"); got != "upheld|The result stands" {
		t.Errorf("appeal = %q", got)
	}
	if a1Audit(t, "appeal.resolve", appealID) != "1" || a1Count(t, "SELECT count(*) FROM admin_audit WHERE action = 'exam.void'") != "0" {
		t.Error("audit rows are wrong")
	}
}
