//go:build integration

package server_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// The published result in the attempt object (design 3.13, PR 15b).
func TestExamCurrentServesThePublishedResult(t *testing.T) {
	was := dbq(t, "SELECT value FROM system_flags WHERE key = 'pass_review_required'")
	t.Cleanup(func() {
		asOwner(t, "UPDATE system_flags SET value = '"+was+"'::jsonb WHERE key = 'pass_review_required'")
	})
	us := examUsers(t, "ada", "bob")
	t.Cleanup(func() { asOwner(t, "UPDATE system_flags SET value = '2'::jsonb WHERE key = 'max_exam_machines'") })
	asOwner(t, "UPDATE system_flags SET value = '5'::jsonb WHERE key = 'max_exam_machines'")
	asOwner(t, "UPDATE system_flags SET value = 'false'::jsonb WHERE key = 'pass_review_required'")

	published := func(u labUser, passed int) string {
		a, _, _ := readyExam(t, u, 60)
		asOwner(t, "UPDATE exam_attempts SET state = 'submitted', started_at = now() - interval '4 hours', deadline = now() - interval '1 hour', submitted_at = now() - interval '10 minutes', submit_reason = 'learner', defend_closed_at = now() WHERE id = '"+a+"'")
		asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'submitted' WHERE attempt_id = '"+a+"'")
		asOwner(t, "INSERT INTO exam_item_results (org_id, attempt_id, item_code, passed, learner_summary, rubric_result, internal_output, override_note) "+
			"SELECT a.org_id, a.id, i->>'code', (n <= "+itoa(passed)+"), 'summary of '||(i->>'code'), '{\"why\":\"SECRET-RUBRIC\"}'::jsonb, 'SECRET-INTERNAL', NULL "+
			"FROM exam_attempts a, jsonb_array_elements(a.def_snapshot->'items') WITH ORDINALITY AS t(i, n) WHERE a.id = '"+a+"'")
		if out, err := egAPI(t, "SELECT publish_attempt('"+a+"')"); err != nil || out != "published" {
			t.Fatalf("publish: %v %q", err, out)
		}
		return a
	}
	read := func(u labUser) (map[string]any, string) {
		code, out := u.exam(http.MethodGet, "/v1/exams/current", nil)
		var m struct {
			Attempt struct {
				State  string
				Result map[string]any
			}
		}
		if err := json.Unmarshal([]byte(out), &m); err != nil || code != 200 {
			t.Fatalf("current: %d %s", code, out)
		}
		if strings.Contains(out, "SECRET") {
			t.Fatalf("a rubric or internal text reached the learner: %s", out)
		}
		return m.Attempt.Result, m.Attempt.State
	}

	published(us["ada"], 5)
	res, state := read(us["ada"])
	if state != "published" || res["result"] != "passed" || res["items_passed"] != 5.0 || res["pass_items"] != 4.0 || res["retry_after"] != nil || res["published_at"] == nil {
		t.Fatalf("passed: %s %v", state, res)
	}

	bob := published(us["bob"], 2)
	res, _ = read(us["bob"])
	items, _ := res["items"].([]any)
	first, _ := items[0].(map[string]any)
	if res["result"] != "not_yet" || res["items_passed"] != 2.0 || res["retry_after"] == nil || len(items) != 5 ||
		first["code"] != "fixes" || first["title"] != "The fixes" || first["passed"] != true || first["summary"] != "summary of fixes" {
		t.Fatalf("not_yet: %v", res)
	}
	if last, _ := items[4].(map[string]any); last["passed"] != false || len(first) != 4 {
		t.Fatalf("item shape: %v %v", last, first)
	}

	// An item with no exam_item_results row reads as not passed with an empty summary.
	asOwner(t, "DELETE FROM exam_item_results WHERE attempt_id = '"+bob+"' AND item_code = 'fixes'")
	res, _ = read(us["bob"])
	if items, _ = res["items"].([]any); len(items) != 5 {
		t.Fatalf("missing row: %v", res)
	}
	if first, _ = items[0].(map[string]any); first["code"] != "fixes" || first["passed"] != false || first["summary"] != "" {
		t.Fatalf("missing row item: %v", first)
	}

	// An appealed attempt stays readable, and a published one older than the 7 days is gone.
	asOwner(t, "UPDATE exam_attempts SET state = 'appealed' WHERE id = '"+bob+"'")
	if res, state = read(us["bob"]); state != "appealed" || res["result"] != "not_yet" {
		t.Fatalf("appealed: %s %v", state, res)
	}
	asOwner(t, "UPDATE exam_attempts SET state = 'published' WHERE id = '"+bob+"'")
	asOwner(t, "UPDATE exam_attempts SET published_at = now() - interval '8 days' WHERE id = '"+bob+"'")
	if code, out := us["bob"].exam(http.MethodGet, "/v1/exams/current", nil); code != 200 || !strings.Contains(out, `"attempt":null`) {
		t.Fatalf("old published: %d %s", code, out)
	}
}
